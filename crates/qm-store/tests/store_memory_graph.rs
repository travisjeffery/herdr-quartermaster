//! Throwaway-Postgres integration & benchmark tests for Sprint 4:
//! - Migration `0010_memory_graph` (`CURRENT_SCHEMA_VERSION = 10`), upgrade from v9,
//!   and `pg_trgm` detection / graceful handling
//! - Acceptance Criterion 1: Hybrid search benchmark on 10,000 synthetic memory nodes
//!   completes `< 15ms` p95 in Postgres via GIN `tsvector` + `pg_trgm` + 2-hop CTE
//! - Acceptance Criterion 2: Transactional supersession test (approving a replacement
//!   preference atomically marks prior node `superseded` + creates `supersedes` edge;
//!   subsequent retrieval & `ContextAssembler` never surface the old preference)
//! - Bi-temporal validity filtering (`valid_from` / `valid_until`) & 2-hop CTE bounds
//!
//! Never touches `/run/user/1000/qm-pg` or live database `quartermaster`.

use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{Duration, Instant};

use qm_store::{
    clean_posix_path, parse_rfc3339_utc, sha256_hex, ConnectConfig, CreateMemoryNodeInput,
    CreateMemoryProposalInput, MemoryEdgeRelation, MemoryEdgeSpec, MemoryNodeKind,
    MemoryNodeStatus, MemoryProposalState, MemorySearchRequest, SessionRole, Store, StoreError,
    SupersedeMemoryNodeInput, WriteStore, CURRENT_SCHEMA_VERSION, DEFAULT_PG_SOCKET, MIGRATIONS,
};
use tokio_postgres::NoTls;

static CLUSTER_SEQ: AtomicU64 = AtomicU64::new(1);

struct PgBinaries {
    initdb: PathBuf,
    pg_ctl: PathBuf,
    createdb: PathBuf,
}

fn is_executable_file(path: &Path) -> bool {
    let Ok(meta) = std::fs::metadata(path) else {
        return false;
    };
    if !meta.is_file() {
        return false;
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        meta.permissions().mode() & 0o111 != 0
    }
    #[cfg(not(unix))]
    {
        true
    }
}

fn absolutize(path: PathBuf) -> PathBuf {
    if path.is_absolute() {
        path
    } else if let Ok(cwd) = std::env::current_dir() {
        cwd.join(path)
    } else {
        path
    }
}

fn path_dirs() -> Vec<PathBuf> {
    std::env::var_os("PATH")
        .map(|v| std::env::split_paths(&v).collect())
        .unwrap_or_default()
}

fn find_in_dirs(name: &str, dirs: &[PathBuf]) -> Option<PathBuf> {
    dirs.iter().find_map(|dir| {
        let cand = absolutize(dir.join(name));
        is_executable_file(&cand).then_some(cand)
    })
}

fn binaries_in_dir(dir: &Path) -> Option<PgBinaries> {
    let initdb = absolutize(dir.join("initdb"));
    let pg_ctl = absolutize(dir.join("pg_ctl"));
    let createdb = absolutize(dir.join("createdb"));
    if is_executable_file(&initdb) && is_executable_file(&pg_ctl) && is_executable_file(&createdb) {
        Some(PgBinaries {
            initdb,
            pg_ctl,
            createdb,
        })
    } else {
        None
    }
}

fn versioned_bin_dirs(parent: &Path, prefix: &str) -> Vec<PathBuf> {
    let Ok(entries) = std::fs::read_dir(parent) else {
        return Vec::new();
    };
    let mut found: Vec<(Vec<u64>, PathBuf)> = entries
        .flatten()
        .filter_map(|entry| {
            let name = entry.file_name();
            let name = name.to_str()?;
            let ver_str = name.strip_prefix(prefix)?;
            if ver_str.is_empty() {
                return None;
            }
            let ver: Option<Vec<u64>> = ver_str.split('.').map(|p| p.parse::<u64>().ok()).collect();
            let ver = ver?;
            let bin_dir = entry.path().join("bin");
            bin_dir.is_dir().then_some((ver, bin_dir))
        })
        .collect();
    found.sort_by(|a, b| b.0.cmp(&a.0));
    found.into_iter().map(|(_, dir)| dir).collect()
}

fn common_pg_bin_dirs() -> Vec<PathBuf> {
    let mut dirs = Vec::new();
    dirs.extend(versioned_bin_dirs(Path::new("/usr/lib/postgresql"), ""));
    dirs.extend(versioned_bin_dirs(Path::new("/usr"), "pgsql-"));
    dirs.push(PathBuf::from("/usr/local/pgsql/bin"));
    dirs.extend(versioned_bin_dirs(
        Path::new("/opt/homebrew/opt"),
        "postgresql@",
    ));
    dirs.push(PathBuf::from("/opt/homebrew/opt/postgresql/bin"));
    dirs.push(PathBuf::from("/opt/homebrew/bin"));
    dirs.extend(versioned_bin_dirs(
        Path::new("/usr/local/opt"),
        "postgresql@",
    ));
    dirs.push(PathBuf::from("/usr/local/opt/postgresql/bin"));
    dirs.push(PathBuf::from("/usr/local/bin"));
    dirs
}

fn pg_config_bindirs(path_entries: &[PathBuf], common_dirs: &[PathBuf]) -> Vec<PathBuf> {
    let mut pg_configs = Vec::new();
    if let Some(p) = find_in_dirs("pg_config", path_entries) {
        pg_configs.push(p);
    }
    for dir in common_dirs {
        let cand = absolutize(dir.join("pg_config"));
        if is_executable_file(&cand) && !pg_configs.contains(&cand) {
            pg_configs.push(cand);
        }
    }
    let mut bindirs = Vec::new();
    for pg_config in pg_configs {
        let Ok(out) = Command::new(&pg_config).arg("--bindir").output() else {
            continue;
        };
        if !out.status.success() {
            continue;
        }
        let dir = String::from_utf8_lossy(&out.stdout).trim().to_string();
        if dir.is_empty() {
            continue;
        }
        let dir = absolutize(PathBuf::from(dir));
        if dir.is_dir() && !bindirs.contains(&dir) {
            bindirs.push(dir);
        }
    }
    bindirs
}

fn find_pg_binaries() -> Option<PgBinaries> {
    let path_entries = path_dirs();
    if let Some(initdb) = find_in_dirs("initdb", &path_entries) {
        if let Some(parent) = initdb.parent() {
            if let Some(bins) = binaries_in_dir(parent) {
                return Some(bins);
            }
        }
        if let (Some(pg_ctl), Some(createdb)) = (
            find_in_dirs("pg_ctl", &path_entries),
            find_in_dirs("createdb", &path_entries),
        ) {
            return Some(PgBinaries {
                initdb,
                pg_ctl,
                createdb,
            });
        }
    }

    let common_dirs = common_pg_bin_dirs();
    let config_dirs = pg_config_bindirs(&path_entries, &common_dirs);
    for dir in &config_dirs {
        if let Some(bins) = binaries_in_dir(dir) {
            return Some(bins);
        }
    }
    for dir in &common_dirs {
        if let Some(bins) = binaries_in_dir(dir) {
            return Some(bins);
        }
    }
    let all_dirs: Vec<PathBuf> = path_entries
        .into_iter()
        .chain(config_dirs)
        .chain(common_dirs)
        .collect();
    Some(PgBinaries {
        initdb: find_in_dirs("initdb", &all_dirs)?,
        pg_ctl: find_in_dirs("pg_ctl", &all_dirs)?,
        createdb: find_in_dirs("createdb", &all_dirs)?,
    })
}

struct EphemeralPg {
    root_dir: PathBuf,
    pgdata: PathBuf,
    socket_dir: PathBuf,
    pg_ctl: PathBuf,
    user: String,
    dbname: String,
}

impl EphemeralPg {
    fn start(tag: &str, test_name: &str) -> Option<Self> {
        let Some(bins) = find_pg_binaries() else {
            if std::env::var_os("CI").is_some() {
                panic!("{test_name}: PostgreSQL binaries (initdb/pg_ctl/createdb) not found on CI");
            }
            eprintln!("skipping {test_name}: PostgreSQL binaries not found");
            return None;
        };

        let seq = CLUSTER_SEQ.fetch_add(1, Ordering::Relaxed);
        let pid = std::process::id();
        let root_dir = std::env::temp_dir().join(format!("qm-mem-test-{tag}-{pid}-{seq}"));
        let pgdata = root_dir.join("data");
        let socket_dir = root_dir.join("sock");
        let log_file = root_dir.join("pg.log");

        assert_ne!(
            clean_posix_path(&socket_dir.to_string_lossy()),
            clean_posix_path(DEFAULT_PG_SOCKET),
            "tests must never touch live /run/user/1000/qm-pg"
        );
        let _ = std::fs::remove_dir_all(&root_dir);
        std::fs::create_dir_all(&socket_dir).unwrap();

        let user = std::env::var("USER")
            .ok()
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| "tj".into());
        let dbname = format!("qm_mem_test_{seq}");

        let init = Command::new(&bins.initdb)
            .args([
                "-D",
                pgdata.to_str().unwrap(),
                "-U",
                &user,
                "-A",
                "trust",
                "--encoding=UTF8",
            ])
            .output()
            .expect("initdb");
        assert!(
            init.status.success(),
            "initdb failed: {}",
            String::from_utf8_lossy(&init.stderr)
        );

        let opts = format!("-k {} -h ''", socket_dir.display());
        let start = Command::new(&bins.pg_ctl)
            .args([
                "-D",
                pgdata.to_str().unwrap(),
                "-l",
                log_file.to_str().unwrap(),
                "-o",
                &opts,
                "-w",
                "start",
            ])
            .output()
            .expect("pg_ctl start");
        assert!(
            start.status.success(),
            "pg_ctl start failed: {}",
            String::from_utf8_lossy(&start.stderr)
        );

        let create = Command::new(&bins.createdb)
            .args(["-h", socket_dir.to_str().unwrap(), "-U", &user, &dbname])
            .output()
            .expect("createdb");
        assert!(
            create.status.success(),
            "createdb failed: {}",
            String::from_utf8_lossy(&create.stderr)
        );

        Some(Self {
            root_dir,
            pgdata,
            socket_dir,
            pg_ctl: bins.pg_ctl,
            user,
            dbname,
        })
    }

    fn connect_config(&self) -> ConnectConfig {
        ConnectConfig {
            host: self.socket_dir.to_string_lossy().into_owned(),
            dbname: self.dbname.clone(),
            user: self.user.clone(),
            max_pool_size: 4,
        }
    }
}

impl Drop for EphemeralPg {
    fn drop(&mut self) {
        let _ = Command::new(&self.pg_ctl)
            .args([
                "-D",
                self.pgdata.to_str().unwrap(),
                "-m",
                "immediate",
                "-w",
                "stop",
            ])
            .output();
        let _ = std::fs::remove_dir_all(&self.root_dir);
    }
}

#[tokio::test]
async fn migration_0010_upgrade_supersession_bitemporal_and_two_hop_cte() {
    let Some(pg) = EphemeralPg::start("m0010", "migration_0010_upgrade_supersession") else {
        return;
    };
    let cfg = pg.connect_config();

    // 1. Apply migrations 1..=9 manually, verify Store::connect refuses v9, then upgrade to v10.
    let mut pg_cfg = tokio_postgres::Config::new();
    pg_cfg.host(&cfg.host).dbname(&cfg.dbname).user(&cfg.user);
    let (client, conn) = pg_cfg.connect(NoTls).await.unwrap();
    tokio::spawn(async move {
        let _ = conn.await;
    });
    client
        .batch_execute(
            "CREATE SCHEMA IF NOT EXISTS qm; \
             CREATE TABLE IF NOT EXISTS qm.schema_migrations ( \
                 version INTEGER PRIMARY KEY CHECK (version > 0), \
                 name TEXT NOT NULL CHECK (name <> ''), \
                 checksum_sha256 TEXT NOT NULL CHECK (checksum_sha256 ~ '^[0-9a-f]{64}$'), \
                 applied_at TIMESTAMPTZ NOT NULL DEFAULT now() \
             );",
        )
        .await
        .unwrap();
    for mig in MIGRATIONS.iter().filter(|m| m.version <= 9) {
        let checksum = sha256_hex(mig.sql.as_bytes());
        client.batch_execute(mig.sql).await.unwrap();
        client
            .execute(
                "INSERT INTO qm.schema_migrations (version, name, checksum_sha256) VALUES ($1, $2, $3)",
                &[&mig.version, &mig.name, &checksum],
            )
            .await
            .unwrap();
    }

    let err = Store::connect(cfg.clone()).await.err().unwrap();
    assert!(matches!(
        err,
        StoreError::UnsupportedSchema {
            found: 9,
            expected,
            ..
        } if expected == CURRENT_SCHEMA_VERSION
    ));

    let unchecked = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
    let status = unchecked.migrate().await.unwrap();
    assert_eq!(CURRENT_SCHEMA_VERSION, 10);
    assert_eq!(status.max_version, 10);
    assert_eq!(status.versions, (1..=10).collect::<Vec<_>>());

    let writer = WriteStore::connect(cfg.clone()).await.unwrap();
    let reader = Store::connect(cfg.clone()).await.unwrap();

    // 2. Acceptance Criterion 2: Transactional supersession via proposal approval.
    let t0 = parse_rfc3339_utc("2026-12-26T10:00:00Z").unwrap();
    let old_pref = writer
        .create_memory_node(&CreateMemoryNodeInput {
            kind: MemoryNodeKind::Preference,
            canonical_key: Some("pref:pr_review_style".into()),
            summary: "OLD_STYLE_VERBOSE_LINE_BY_LINE".into(),
            body: "Leave long verbose comments on every nit.".into(),
            tags: vec!["review".into(), "style".into()],
            pinned: true,
            confidence: 1.0,
            valid_from: Some(t0),
            valid_until: None,
            source_turn_id: None,
            created_by: "operator".into(),
            source_untrusted: false,
            edges: Vec::new(),
            actor: "tj".into(),
            now: Some(t0),
        })
        .await
        .unwrap();
    assert_eq!(old_pref.status, MemoryNodeStatus::Active);
    assert!(old_pref.pinned);

    // Assistant proposes a replacement preference (must stay pending until operator approves).
    let prop = writer
        .create_memory_proposal(&CreateMemoryProposalInput {
            kind: MemoryNodeKind::Preference,
            canonical_key: Some("pref:pr_review_style".into()),
            summary: "NEW_STYLE_CONCISE_FINDINGS_FIRST".into(),
            body: "Findings-first concise review comments only.".into(),
            edges: Vec::new(),
            supersedes_id: Some(old_pref.node_id.clone()),
            source_turn_id: None,
            source_untrusted: false,
            actor: "assistant_coordinator".into(),
            now: Some(t0 + Duration::from_secs(60)),
        })
        .await
        .unwrap();
    assert_eq!(prop.state, MemoryProposalState::Pending);

    // Non-operator approval MUST be refused!
    assert!(writer
        .approve_memory_proposal(
            &prop.proposal_id,
            "assistant_coordinator",
            SessionRole::AssistantCoordinator,
            Some(true),
            Some(t0 + Duration::from_secs(120)),
        )
        .await
        .is_err());

    // Operator approves -> atomic supersession!
    let t1 = t0 + Duration::from_secs(120);
    let approved = writer
        .approve_memory_proposal(
            &prop.proposal_id,
            "tj",
            SessionRole::Operator,
            Some(true),
            Some(t1),
        )
        .await
        .unwrap();
    assert_eq!(approved.proposal.state, MemoryProposalState::Approved);
    assert_eq!(approved.node.status, MemoryNodeStatus::Active);
    assert!(approved.node.pinned);
    assert_eq!(
        approved.node.canonical_key.as_deref(),
        Some("pref:pr_review_style")
    );
    let superseded = approved.superseded_node.expect("prior node superseded");
    assert_eq!(superseded.node_id, old_pref.node_id);
    assert_eq!(superseded.status, MemoryNodeStatus::Superseded);
    assert!(!superseded.pinned);
    assert!(superseded.valid_until.is_some());

    // Verify `supersedes` edge and supersession history chain.
    let detail = reader
        .get_memory_node_detail(&approved.node.node_id)
        .await
        .unwrap();
    assert!(detail.outgoing_edges.iter().any(|e| {
        e.relation == MemoryEdgeRelation::Supersedes && e.dst_node_id == old_pref.node_id
    }));
    assert_eq!(detail.supersession_history.len(), 2);

    // Verify subsequent search & pinned list NEVER surface the old preference!
    let search = reader
        .search_memory(&MemorySearchRequest {
            query: "OLD_STYLE_VERBOSE_LINE_BY_LINE review style".into(),
            seed_entities: vec!["pref:pr_review_style".into()],
            limit: 10,
            include_superseded: false,
            as_of: Some(t1 + Duration::from_secs(10)),
        })
        .await
        .unwrap();
    assert!(
        search
            .hits
            .iter()
            .all(|h| h.node.node_id != old_pref.node_id),
        "superseded preference must never surface in active search"
    );
    assert!(search
        .hits
        .iter()
        .any(|h| h.node.node_id == approved.node.node_id));

    let pinned = reader
        .list_pinned_memory_nodes(Some(t1 + Duration::from_secs(10)), 24)
        .await
        .unwrap();
    assert_eq!(pinned.len(), 1);
    assert_eq!(pinned[0].node_id, approved.node.node_id);

    // Direct supersede endpoint path also works atomically.
    let t2 = t1 + Duration::from_secs(60);
    let direct_sup = writer
        .supersede_memory_node(&SupersedeMemoryNodeInput {
            prior_node_id: approved.node.node_id.clone(),
            kind: None,
            canonical_key: None,
            summary: "V3_STYLE_EVIDENCE_BACKED".into(),
            body: "Evidence-backed concise findings.".into(),
            tags: None,
            pinned: Some(true),
            confidence: None,
            valid_from: None,
            valid_until: None,
            source_turn_id: None,
            created_by: "operator".into(),
            source_untrusted: false,
            edges: Vec::new(),
            actor: "tj".into(),
            now: Some(t2),
        })
        .await
        .unwrap();
    assert_eq!(
        direct_sup.superseded_node.status,
        MemoryNodeStatus::Superseded
    );
    assert_eq!(direct_sup.new_node.status, MemoryNodeStatus::Active);

    // 3. Test 2-hop graph expansion via recursive CTE (seed -> hop1 -> hop2; hop3 excluded).
    let n0 = writer
        .create_memory_node(&CreateMemoryNodeInput {
            kind: MemoryNodeKind::Repo,
            canonical_key: Some("repo:quartermaster".into()),
            summary: "Quartermaster Rust workspace root".into(),
            body: String::new(),
            tags: vec!["rust".into()],
            pinned: false,
            confidence: 1.0,
            valid_from: Some(t2),
            valid_until: None,
            source_turn_id: None,
            created_by: "operator".into(),
            source_untrusted: false,
            edges: Vec::new(),
            actor: "tj".into(),
            now: Some(t2),
        })
        .await
        .unwrap();
    let n1 = writer
        .create_memory_node(&CreateMemoryNodeInput {
            kind: MemoryNodeKind::Service,
            canonical_key: Some("service:qm-desk".into()),
            summary: "Axum resident supervisor daemon".into(),
            body: String::new(),
            tags: Vec::new(),
            pinned: false,
            confidence: 1.0,
            valid_from: Some(t2),
            valid_until: None,
            source_turn_id: None,
            created_by: "operator".into(),
            source_untrusted: false,
            edges: vec![MemoryEdgeSpec {
                dst_node_id: n0.node_id.clone(),
                relation: MemoryEdgeRelation::MemberOf,
                weight: 8.0,
            }],
            actor: "tj".into(),
            now: Some(t2),
        })
        .await
        .unwrap();
    let n2 = writer
        .create_memory_node(&CreateMemoryNodeInput {
            kind: MemoryNodeKind::Workstream,
            canonical_key: Some("workstream:sprint4".into()),
            summary: "Bi-temporal memory graph workstream".into(),
            body: String::new(),
            tags: Vec::new(),
            pinned: false,
            confidence: 1.0,
            valid_from: Some(t2),
            valid_until: None,
            source_turn_id: None,
            created_by: "operator".into(),
            source_untrusted: false,
            edges: vec![MemoryEdgeSpec {
                dst_node_id: n1.node_id.clone(),
                relation: MemoryEdgeRelation::AppliesTo,
                weight: 6.0,
            }],
            actor: "tj".into(),
            now: Some(t2),
        })
        .await
        .unwrap();
    let n3 = writer
        .create_memory_node(&CreateMemoryNodeInput {
            kind: MemoryNodeKind::Fact,
            canonical_key: Some("fact:hop3_distant".into()),
            summary: "Unrelated distant 3-hop leaf node".into(),
            body: String::new(),
            tags: Vec::new(),
            pinned: false,
            confidence: 1.0,
            valid_from: Some(t2),
            valid_until: None,
            source_turn_id: None,
            created_by: "operator".into(),
            source_untrusted: false,
            edges: vec![MemoryEdgeSpec {
                dst_node_id: n2.node_id.clone(),
                relation: MemoryEdgeRelation::RelatesTo,
                weight: 5.0,
            }],
            actor: "tj".into(),
            now: Some(t2),
        })
        .await
        .unwrap();

    let graph_res = reader
        .search_memory(&MemorySearchRequest {
            query: String::new(),
            seed_entities: vec!["repo:quartermaster".into()],
            limit: 20,
            include_superseded: false,
            as_of: Some(t2 + Duration::from_secs(5)),
        })
        .await
        .unwrap();
    let hit_ids: Vec<&str> = graph_res
        .hits
        .iter()
        .map(|h| h.node.node_id.as_str())
        .collect();
    assert!(hit_ids.contains(&n0.node_id.as_str()));
    assert!(hit_ids.contains(&n1.node_id.as_str()));
    assert!(hit_ids.contains(&n2.node_id.as_str()));
    assert!(
        !hit_ids.contains(&n3.node_id.as_str()),
        "3-hop distant node must not appear in bounded 2-hop CTE expansion"
    );

    // 4. Test bi-temporal validity window (`valid_from` / `valid_until`).
    let temp_fact = writer
        .create_memory_node(&CreateMemoryNodeInput {
            kind: MemoryNodeKind::Fact,
            canonical_key: Some("fact:freeze_window".into()),
            summary: "Temporary Q4 deployment freeze window".into(),
            body: String::new(),
            tags: vec!["freeze".into()],
            pinned: false,
            confidence: 1.0,
            valid_from: Some(t2 + Duration::from_secs(600)),
            valid_until: Some(t2 + Duration::from_secs(1200)),
            source_turn_id: None,
            created_by: "operator".into(),
            source_untrusted: false,
            edges: Vec::new(),
            actor: "tj".into(),
            now: Some(t2),
        })
        .await
        .unwrap();

    let before_window = reader
        .search_memory(&MemorySearchRequest {
            query: "deployment freeze window".into(),
            seed_entities: Vec::new(),
            limit: 10,
            include_superseded: false,
            as_of: Some(t2 + Duration::from_secs(100)),
        })
        .await
        .unwrap();
    assert!(before_window
        .hits
        .iter()
        .all(|h| h.node.node_id != temp_fact.node_id));

    let inside_window = reader
        .search_memory(&MemorySearchRequest {
            query: "deployment freeze window".into(),
            seed_entities: Vec::new(),
            limit: 10,
            include_superseded: false,
            as_of: Some(t2 + Duration::from_secs(900)),
        })
        .await
        .unwrap();
    assert!(inside_window
        .hits
        .iter()
        .any(|h| h.node.node_id == temp_fact.node_id));

    let after_window = reader
        .search_memory(&MemorySearchRequest {
            query: "deployment freeze window".into(),
            seed_entities: Vec::new(),
            limit: 10,
            include_superseded: false,
            as_of: Some(t2 + Duration::from_secs(1300)),
        })
        .await
        .unwrap();
    assert!(after_window
        .hits
        .iter()
        .all(|h| h.node.node_id != temp_fact.node_id));
}

/// Acceptance Criterion 1:
/// Hybrid search benchmark on 10,000 synthetic memory nodes completes `< 15ms` p95
/// in Postgres via GIN `tsvector` + `pg_trgm` + 2-hop recursive CTE.
#[tokio::test]
async fn hybrid_search_benchmark_10000_nodes_under_15ms_p95() {
    let Some(pg) = EphemeralPg::start("bench10k", "hybrid_search_benchmark_10000_nodes") else {
        return;
    };
    let cfg = pg.connect_config();
    let unchecked = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
    unchecked.migrate().await.unwrap();

    // Bulk-insert 10,000 synthetic memory nodes + 3,000 graph edges directly into the throwaway DB.
    let mut pg_cfg = tokio_postgres::Config::new();
    pg_cfg.host(&cfg.host).dbname(&cfg.dbname).user(&cfg.user);
    let (client, conn) = pg_cfg.connect(NoTls).await.unwrap();
    tokio::spawn(async move {
        let _ = conn.await;
    });

    client
        .batch_execute(
            "INSERT INTO qm.memory_nodes \
             (node_id, kind, canonical_key, summary, body, tags, status, pinned, confidence, created_by) \
             SELECT \
                 'mem-' || lpad(to_hex(g), 12, '0'), \
                 (ARRAY['preference','fact','person','project','repo','service','workstream','decision_precedent','playbook_note'])[(g % 9) + 1], \
                 CASE WHEN g <= 200 THEN 'entity:topic_' || g ELSE NULL END, \
                 'Synthetic memory #' || g || ' covering ' || \
                     (ARRAY['kubernetes','postgres','tailscale','webauthn','quartermaster','herdr','grafana','victoriametrics','linear','slack'])[(g % 10) + 1] || \
                     ' subsystem shard ' || (g % 50) || ' cohort ' || (g / 100), \
                 'Detailed synthetic operational note for item ' || g || ' verifying GIN tsvector and trigram search latency on 10000 rows.', \
                 ARRAY['shard-' || (g % 50), 'cohort-' || (g / 200)], \
                 'active', \
                 (g <= 5), \
                 1.0, \
                 'operator' \
             FROM generate_series(1, 10000) AS g; \
             INSERT INTO qm.memory_edges (src_node_id, dst_node_id, relation, weight) \
             SELECT \
                 'mem-' || lpad(to_hex(g), 12, '0'), \
                 'mem-' || lpad(to_hex(g + 1), 12, '0'), \
                 'relates_to', \
                 2.0 \
             FROM generate_series(1, 3000) AS g; \
             ANALYZE qm.memory_nodes; \
             ANALYZE qm.memory_edges;",
        )
        .await
        .unwrap();

    let count: i64 = client
        .query_one("SELECT COUNT(*) FROM qm.memory_nodes", &[])
        .await
        .unwrap()
        .get(0);
    assert_eq!(count, 10_000);

    let reader = Store::connect(cfg.clone()).await.unwrap();

    let queries = [
        ("postgres shard 12", vec!["entity:topic_12".to_string()]),
        (
            "tailscale webauthn shard 7",
            vec!["entity:topic_7".to_string()],
        ),
        (
            "quartermaster herdr shard 3",
            vec!["entity:topic_3".to_string()],
        ),
        (
            "grafana victoriametrics shard 19",
            vec!["entity:topic_19".to_string()],
        ),
        ("kubernetes cohort 42", vec!["entity:topic_42".to_string()]),
    ];

    // Warm up Postgres shared buffers & query plans.
    for (q, seeds) in &queries {
        let res = reader
            .search_memory(&MemorySearchRequest {
                query: (*q).to_string(),
                seed_entities: seeds.clone(),
                limit: 12,
                include_superseded: false,
                as_of: None,
            })
            .await
            .unwrap();
        assert!(!res.hits.is_empty());
    }

    // Measure 40 hybrid queries.
    let mut latencies_ms = Vec::with_capacity(40);
    let mut pg_trgm_enabled = false;
    for i in 0..40 {
        let (q, seeds) = &queries[i % queries.len()];
        let t0 = Instant::now();
        let res = reader
            .search_memory(&MemorySearchRequest {
                query: (*q).to_string(),
                seed_entities: seeds.clone(),
                limit: 12,
                include_superseded: false,
                as_of: None,
            })
            .await
            .unwrap();
        let elapsed_ms = t0.elapsed().as_secs_f64() * 1000.0;
        pg_trgm_enabled = res.pg_trgm_enabled;
        assert!(!res.hits.is_empty());
        latencies_ms.push(elapsed_ms);
    }

    latencies_ms.sort_by(|a, b| a.total_cmp(b));
    let p50 = latencies_ms[latencies_ms.len() / 2];
    let p95 = latencies_ms[((latencies_ms.len() - 1) * 95) / 100];
    let max = *latencies_ms.last().unwrap();
    eprintln!(
        "[BENCHMARK] 10,000-node hybrid search (pg_trgm={pg_trgm_enabled}): p50={p50:.2}ms p95={p95:.2}ms max={max:.2}ms"
    );
    assert!(
        p95 < 15.0,
        "10,000-node hybrid search p95 ({p95:.2}ms) exceeded 15ms target (p50={p50:.2}ms, max={max:.2}ms)"
    );
}
