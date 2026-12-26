//! Throwaway-Postgres integration tests for Migration `0008_approvals_drafts`
//! and `crates/qm-store/src/drafts.rs`.
//!
//! Never touches `/run/user/1000/qm-pg` or live database `quartermaster`.

use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicU64, Ordering};

use qm_store::{
    clean_posix_path, sha256_hex, verify_evidence_artifact_receipt, ApproveDraftInput,
    ConnectConfig, CreateDraftInput, DraftConnector, DraftListFilter, DraftState, EditDraftInput,
    EvidenceArtifactKind, ExternalDeliveryReceiptInput, PasskeyPolicy, PasskeyPolicyConfig,
    PolicyClass, SessionRole, Store, StoreError, WriteStore, CURRENT_SCHEMA_VERSION,
    DEFAULT_PG_SOCKET, DRAFT_SEND_IDEM_FAMILY, MIGRATIONS,
};
use serde_json::json;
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
        let root_dir = std::env::temp_dir().join(format!("qm-draft-test-{tag}-{pid}-{seq}"));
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
        let dbname = format!("qm_draft_test_{seq}");

        let init = Command::new(&bins.initdb)
            .args([
                "-D",
                pgdata.to_str().unwrap(),
                "-U",
                &user,
                "-A",
                "trust",
                "--encoding=UTF8",
                "--no-instructions",
            ])
            .output()
            .expect("spawn initdb");
        assert!(
            init.status.success(),
            "initdb failed: {}",
            String::from_utf8_lossy(&init.stderr)
        );

        let opts = format!(
            "-k {} -h '' -c fsync=off -c synchronous_commit=off",
            socket_dir.display()
        );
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
            .expect("spawn pg_ctl start");
        assert!(
            start.status.success(),
            "pg_ctl start failed: {}",
            String::from_utf8_lossy(&start.stderr)
        );

        let create = Command::new(&bins.createdb)
            .args(["-h", socket_dir.to_str().unwrap(), "-U", &user, &dbname])
            .output()
            .expect("spawn createdb");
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

    async fn admin_client(&self) -> tokio_postgres::Client {
        let mut pg = tokio_postgres::Config::new();
        pg.host(self.socket_dir.to_string_lossy().as_ref());
        pg.dbname(&self.dbname);
        pg.user(&self.user);
        let (client, conn) = pg.connect(NoTls).await.expect("connect admin client");
        tokio::spawn(async move {
            let _ = conn.await;
        });
        client
    }
}

impl Drop for EphemeralPg {
    fn drop(&mut self) {
        let _ = Command::new(&self.pg_ctl)
            .args(["-D", self.pgdata.to_str().unwrap(), "-m", "fast", "stop"])
            .output();
        let _ = std::fs::remove_dir_all(&self.root_dir);
    }
}

#[tokio::test]
async fn migration_0008_upgrades_v7_to_v8_and_enforces_i1_check_constraints() {
    let Some(cluster) = EphemeralPg::start("mig8", "migration_0008_check") else {
        return;
    };
    let cfg = cluster.connect_config();
    let admin = cluster.admin_client().await;

    // 1. Apply migrations 1..=7 to simulate existing v7 cluster.
    admin
        .batch_execute(
            "CREATE SCHEMA qm; \
             CREATE TABLE qm.schema_migrations ( \
                 version INTEGER PRIMARY KEY CHECK (version > 0), \
                 name TEXT NOT NULL CHECK (name <> ''), \
                 checksum_sha256 TEXT NOT NULL CHECK (checksum_sha256 ~ '^[0-9a-f]{64}$'), \
                 applied_at TIMESTAMPTZ NOT NULL DEFAULT now() \
             );",
        )
        .await
        .unwrap();
    for mig in &MIGRATIONS[..7] {
        let checksum = sha256_hex(mig.sql.as_bytes());
        admin.batch_execute(mig.sql).await.unwrap();
        admin
            .execute(
                "INSERT INTO qm.schema_migrations (version, name, checksum_sha256) VALUES ($1, $2, $3)",
                &[&mig.version, &mig.name, &checksum],
            )
            .await
            .unwrap();
    }

    // Store::connect refuses v7 when CURRENT_SCHEMA_VERSION > 7.
    let err = Store::connect(cfg.clone()).await.err().unwrap();
    assert!(matches!(
        err,
        StoreError::UnsupportedSchema {
            found: 7,
            expected,
            ..
        } if expected == CURRENT_SCHEMA_VERSION
    ));

    // Upgrade v7 -> CURRENT_SCHEMA_VERSION.
    let unchecked = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
    let status = unchecked.migrate().await.unwrap();
    assert_eq!(status.max_version, CURRENT_SCHEMA_VERSION);
    assert_eq!(
        status.versions,
        (1..=CURRENT_SCHEMA_VERSION).collect::<Vec<_>>()
    );

    // 2. Verify DB CHECK constraints directly:
    // (a) `admitter` connector is structurally forbidden at SQL level.
    let admitter_err = admin
        .execute(
            "INSERT INTO qm.draft_actions ( \
                 draft_id, connector, action_kind, risk_class, state, target_summary, \
                 payload_json, payload_sha256, expires_at \
             ) VALUES ( \
                 'drf-000000000001', 'admitter', 'request_access', 5, 'pending_review', \
                 'aws', '{}'::jsonb, repeat('a', 64), now() + interval '1 day' \
             )",
            &[],
        )
        .await;
    assert!(admitter_err.is_err(), "admitter connector must fail CHECK");

    // (b) Invariant I1 CHECK constraint: cannot insert/update `sending` or `sent`
    //     without approved_at AND approved_digest == payload_sha256.
    let bad_sending = admin
        .execute(
            "INSERT INTO qm.draft_actions ( \
                 draft_id, connector, action_kind, risk_class, state, target_summary, \
                 payload_json, payload_sha256, approved_digest, approved_at, expires_at \
             ) VALUES ( \
                 'drf-000000000002', 'slack', 'post_message', 5, 'sending', \
                 '#general', '{}'::jsonb, repeat('a', 64), repeat('b', 64), now(), now() + interval '1 day' \
             )",
            &[],
        )
        .await;
    assert!(
        bad_sending.is_err(),
        "sending with mismatched approved_digest must fail CHECK constraint"
    );

    let bad_sent_no_ts = admin
        .execute(
            "INSERT INTO qm.draft_actions ( \
                 draft_id, connector, action_kind, risk_class, state, target_summary, \
                 payload_json, payload_sha256, approved_digest, approved_at, expires_at \
             ) VALUES ( \
                 'drf-000000000003', 'slack', 'post_message', 5, 'sent', \
                 '#general', '{}'::jsonb, repeat('a', 64), repeat('a', 64), NULL, now() + interval '1 day' \
             )",
            &[],
        )
        .await;
    assert!(
        bad_sent_no_ts.is_err(),
        "sent with NULL approved_at must fail CHECK constraint"
    );

    // (c) Class 9 can never enter approved/sending/sent even with matching digest.
    let bad_class9 = admin
        .execute(
            "INSERT INTO qm.draft_actions ( \
                 draft_id, connector, action_kind, risk_class, state, target_summary, \
                 payload_json, payload_sha256, approved_digest, approved_at, expires_at \
             ) VALUES ( \
                 'drf-000000000004', 'slack', 'post_message', 9, 'approved', \
                 '#general', '{}'::jsonb, repeat('a', 64), repeat('a', 64), now(), now() + interval '1 day' \
             )",
            &[],
        )
        .await;
    assert!(
        bad_class9.is_err(),
        "risk_class 9 must never be allowed in approved/sending/sent"
    );
}

#[tokio::test]
async fn draft_store_lifecycle_idempotency_receipt_and_crash_recovery() {
    let Some(cluster) = EphemeralPg::start("life", "draft_store_lifecycle") else {
        return;
    };
    let cfg = cluster.connect_config();
    WriteStore::connect_unchecked(cfg.clone())
        .await
        .unwrap()
        .migrate()
        .await
        .unwrap();

    let writer = WriteStore::connect(cfg.clone()).await.unwrap();
    let reader = Store::connect(cfg.clone()).await.unwrap();

    // 1. Create a Class 5 Slack draft (no task_id -> exercises nullable task_id on external_delivery artifact).
    let d1 = writer
        .create_draft(&CreateDraftInput {
            connector: DraftConnector::Slack,
            action_kind: "post_message".into(),
            risk_class: PolicyClass::Class5,
            target_summary: "DM @alice".into(),
            payload_json: json!({ "channel": "D123", "text": "hello v1" }),
            rationale: "quick update".into(),
            source_turn_id: None,
            task_id: None,
            actor: "assistant".into(),
            expires_at: None,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(d1.state, DraftState::PendingReview);
    assert_eq!(d1.revision, 1);

    // 2. Edit bumps revision and changes payload_sha256.
    let d1_v2 = writer
        .edit_draft(&EditDraftInput {
            draft_id: d1.draft_id.clone(),
            expected_revision: 1,
            target_summary: None,
            payload_json: Some(json!({ "channel": "D123", "text": "hello v2" })),
            rationale: None,
            actor: "travis".into(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(d1_v2.revision, 2);
    assert_ne!(d1_v2.payload_sha256, d1.payload_sha256);

    // Stale digest approve fails.
    let stale_err = writer
        .approve_draft(&ApproveDraftInput {
            draft_id: d1.draft_id.clone(),
            expected_revision: 2,
            expected_digest: d1.payload_sha256.clone(),
            actor: "travis".into(),
            actor_role: SessionRole::Operator,
            via: "desk_pwa".into(),
            webauthn_challenge_id: None,
            webauthn_verified: false,
            passkey_policy: PasskeyPolicyConfig::default(),
            now: None,
        })
        .await
        .unwrap_err();
    assert!(matches!(stale_err, StoreError::InvalidTransition(_)));

    // 3. Valid approve -> begin_draft_execute -> complete_draft_sent.
    let approved = writer
        .approve_draft(&ApproveDraftInput {
            draft_id: d1.draft_id.clone(),
            expected_revision: 2,
            expected_digest: d1_v2.payload_sha256.clone(),
            actor: "travis".into(),
            actor_role: SessionRole::Operator,
            via: "desk_pwa".into(),
            webauthn_challenge_id: None,
            webauthn_verified: false,
            passkey_policy: PasskeyPolicyConfig::default(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(approved.state, DraftState::Approved);
    assert_eq!(approved.approved_digest, d1_v2.payload_sha256);

    let begin = writer
        .begin_draft_execute(&d1.draft_id, "lse-0123456789ab", "qm-desk")
        .await
        .unwrap();
    assert_eq!(begin.draft.state, DraftState::Sending);
    assert_eq!(begin.send_fencing, 1);
    assert_eq!(begin.idempotency_key, format!("{}:r2", d1.draft_id));

    // Verify write-ahead idempotency key is persisted in qm.idempotency_keys.
    let admin = cluster.admin_client().await;
    let idem_count: i64 = admin
        .query_one(
            "SELECT count(*) FROM qm.idempotency_keys WHERE family = $1 AND client_key = $2",
            &[&DRAFT_SEND_IDEM_FAMILY, &begin.idempotency_key],
        )
        .await
        .unwrap()
        .get(0);
    assert_eq!(idem_count, 1);

    let (sent, artifact) = writer
        .complete_draft_sent(
            &d1.draft_id,
            1,
            &ExternalDeliveryReceiptInput {
                external_id: "1700000000.000100".into(),
                external_url: Some("https://slack.example/archives/D123/p1700000000000100".into()),
                summary: "posted to DM @alice".into(),
                response_json: json!({ "ok": true, "ts": "1700000000.000100" }),
                actor: "qm-desk".into(),
                duration_ms: 42,
                now: None,
            },
        )
        .await
        .unwrap();
    assert_eq!(sent.state, DraftState::Sent);
    assert_eq!(
        sent.delivery_artifact_id.as_deref(),
        Some(artifact.artifact_id.as_str())
    );
    assert_eq!(artifact.kind, EvidenceArtifactKind::ExternalDelivery);
    assert!(verify_evidence_artifact_receipt(&artifact).unwrap());

    // Fetch artifact back via read-only Store.
    let fetched_art = reader
        .get_evidence_artifact(&artifact.artifact_id)
        .await
        .unwrap();
    assert_eq!(fetched_art.artifact_id, artifact.artifact_id);
    assert!(verify_evidence_artifact_receipt(&fetched_art).unwrap());

    // 4. Crash recovery on a second draft left in `sending`.
    let d2 = writer
        .create_draft(&CreateDraftInput {
            connector: DraftConnector::Gmail,
            action_kind: "send_email".into(),
            risk_class: PolicyClass::Class7,
            target_summary: "bob@example.com".into(),
            payload_json: json!({ "to": "bob@example.com", "subject": "Hi", "body": "Test" }),
            rationale: "follow up".into(),
            source_turn_id: None,
            task_id: None,
            actor: "assistant".into(),
            expires_at: None,
            now: None,
        })
        .await
        .unwrap();
    writer
        .approve_draft(&ApproveDraftInput {
            draft_id: d2.draft_id.clone(),
            expected_revision: 1,
            expected_digest: d2.payload_sha256.clone(),
            actor: "travis".into(),
            actor_role: SessionRole::Operator,
            via: "desk_pwa_webauthn".into(),
            webauthn_challenge_id: Some("chl-test-1".into()),
            webauthn_verified: true,
            passkey_policy: PasskeyPolicyConfig::new(PasskeyPolicy::HighRisk, 7),
            now: None,
        })
        .await
        .unwrap();
    writer
        .begin_draft_execute(&d2.draft_id, "lse-fedcba987654", "qm-desk")
        .await
        .unwrap();

    // Simulate supervisor crash & startup recovery.
    let recovered = writer
        .mark_in_flight_drafts_uncertain("supervisor restarted mid-send", "qm-desk")
        .await
        .unwrap();
    assert_eq!(recovered.len(), 1);
    assert_eq!(recovered[0].draft_id, d2.draft_id);
    assert_eq!(recovered[0].state, DraftState::SendUncertain);

    // Invariant I2: cannot re-enter Sending directly from SendUncertain.
    let retry_err = writer
        .begin_draft_execute(&d2.draft_id, "lse-111111111111", "qm-desk")
        .await
        .unwrap_err();
    assert!(matches!(retry_err, StoreError::InvalidTransition(_)));

    // Reconcile confirmed not sent -> returns to PendingReview at revision 2.
    let reopened = writer
        .reconcile_draft_confirmed_not_sent(&d2.draft_id, "travis", "absent from Sent folder")
        .await
        .unwrap();
    assert_eq!(reopened.state, DraftState::PendingReview);
    assert_eq!(reopened.revision, 2);
    assert!(reopened.approved_at.is_none());

    // List drafts filters work.
    let open = reader
        .list_drafts(&DraftListFilter::default())
        .await
        .unwrap();
    assert_eq!(open.len(), 1);
    assert_eq!(open[0].draft_id, d2.draft_id);

    // 5. WebAuthn credentials + operator sessions round-trip.
    let cred = writer
        .save_webauthn_credential("cred-1", "YubiKey 5", &json!({ "k": "v" }))
        .await
        .unwrap();
    assert_eq!(cred.label, "YubiKey 5");
    assert_eq!(reader.list_webauthn_credentials().await.unwrap().len(), 1);

    let sess = writer
        .create_desk_auth_session(
            "raw-tok-abc",
            "cred-1",
            "desktop",
            "travis@example.com",
            3600,
        )
        .await
        .unwrap();
    assert_eq!(sess.credential_id, "cred-1");
    assert!(reader
        .lookup_desk_auth_session("raw-tok-abc")
        .await
        .unwrap()
        .is_some());
    assert!(writer
        .revoke_desk_auth_session("raw-tok-abc")
        .await
        .unwrap());
    assert!(reader
        .lookup_desk_auth_session("raw-tok-abc")
        .await
        .unwrap()
        .is_none());
}
