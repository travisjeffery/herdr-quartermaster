use std::collections::HashSet;
use std::sync::{Arc, Mutex};
use std::time::{Duration, UNIX_EPOCH};

use qm_store::{
    is_valid_lease_id, repo_key_from_labels, short_id_with_rng, truncate_to_micros, ConnectConfig,
    CreateTaskInput, LeaseAcquireInput, LeaseActor, LeaseReleaseInput, LeaseRenewInput,
    SetTaskHoldInput, Store, StoreError, WriteStore, DEFAULT_PG_DB, DEFAULT_PG_SOCKET,
    DEFAULT_PG_USER, DEP_BLOCKS, DEP_RELATED, LEASE_END_RELEASED, LEASE_END_TTL,
    LEASE_STATE_EXPIRED, LEASE_STATE_HELD, LEASE_STATE_RELEASED, TASK_KIND_REVIEW_HELPER,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const DEFAULT_SCRATCH_DB: &str = "quartermaster_phase0";
const PHASE0_TEST_LOCK_KEY: i64 = 0x514d_5048_4153_4532;

fn scratch_config() -> ConnectConfig {
    let host = std::env::var("QM_PG_SOCKET")
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_PG_SOCKET.to_string());
    let dbname = std::env::var("QM_PG_DB")
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_SCRATCH_DB.to_string());
    let user = std::env::var("QM_PG_USER")
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_PG_USER.to_string());
    assert_ne!(
        dbname, DEFAULT_PG_DB,
        "write integration tests must never run against the live database"
    );
    ConnectConfig::new(host, dbname, user)
}

/// Exclusive harness over the Phase 0 scratch clone. Tracks every created
/// task, lease resource, and idempotency key, plus event/journal watermarks,
/// and rolls back all test side effects unconditionally when the test finishes
/// so `store_read` and `doctor` snapshot checks always observe a clean clone.
struct ScratchHarness {
    cfg: ConnectConfig,
    reader: Store,
    writer: WriteStore,
    admin: tokio_postgres::Client,
    _admin_task: tokio::task::JoinHandle<()>,
    start_event_seq: i64,
    start_journal_id: i64,
    created_tasks: Vec<String>,
    created_leases: Vec<String>,
    created_idem_keys: Vec<(String, String)>,
}

impl ScratchHarness {
    async fn connect_or_skip(test_name: &str) -> Option<Self> {
        let cfg = scratch_config();
        let writer = match Store::connect_writer(cfg.clone()).await {
            Ok(w) => w,
            Err(StoreError::CannotConnect { detail, .. }) => {
                eprintln!(
                    "skipping {test_name}: could not connect to postgres (host={}, dbname={}): {detail}",
                    cfg.host, cfg.dbname
                );
                return None;
            }
            Err(err) => panic!("{test_name}: unexpected writer connect error: {err}"),
        };
        let reader = Store::connect(cfg.clone())
            .await
            .expect("read-only Store::connect should succeed on scratch clone");

        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&cfg.host);
        pg_cfg.dbname(&cfg.dbname);
        pg_cfg.user(&cfg.user);
        let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect admin client");
        let admin_task = tokio::spawn(async move {
            let _ = conn.await;
        });

        admin
            .execute("SELECT pg_advisory_lock($1)", &[&PHASE0_TEST_LOCK_KEY])
            .await
            .expect("acquire exclusive test lock");

        let start_event_seq: i64 = admin
            .query_one("SELECT COALESCE(MAX(seq), 0) FROM qm_core.events", &[])
            .await
            .expect("read event watermark")
            .get(0);
        let start_journal_id: i64 = admin
            .query_one(
                "SELECT COALESCE(MAX(id), 0) FROM qm_core.journal_entries",
                &[],
            )
            .await
            .expect("read journal watermark")
            .get(0);

        Some(Self {
            cfg,
            reader,
            writer,
            admin,
            _admin_task: admin_task,
            start_event_seq,
            start_journal_id,
            created_tasks: Vec::new(),
            created_leases: Vec::new(),
            created_idem_keys: Vec::new(),
        })
    }

    fn track_task(&mut self, id: impl Into<String>) {
        let id = id.into();
        if !self.created_tasks.iter().any(|existing| existing == &id) {
            self.created_tasks.push(id);
        }
    }

    fn track_lease(&mut self, resource: impl Into<String>) {
        let resource = resource.into();
        if !self
            .created_leases
            .iter()
            .any(|existing| existing == &resource)
        {
            self.created_leases.push(resource);
        }
    }

    fn track_idem_key(&mut self, family: impl Into<String>, key: impl Into<String>) {
        let pair = (family.into(), key.into());
        if !self.created_idem_keys.contains(&pair) {
            self.created_idem_keys.push(pair);
        }
    }

    async fn cleanup(self) {
        let _ = self
            .admin
            .execute(
                "DELETE FROM qm_core.events WHERE seq > $1",
                &[&self.start_event_seq],
            )
            .await;
        let _ = self
            .admin
            .execute(
                "DELETE FROM qm_core.journal_entries WHERE id > $1",
                &[&self.start_journal_id],
            )
            .await;
        for (family, key) in &self.created_idem_keys {
            let _ = self
                .admin
                .execute(
                    "DELETE FROM qm_core.idempotency_keys WHERE family = $1 AND client_key = $2",
                    &[family, key],
                )
                .await;
        }
        for resource in &self.created_leases {
            let _ = self
                .admin
                .execute(
                    "DELETE FROM qm_core.resource_leases WHERE resource = $1",
                    &[resource],
                )
                .await;
        }
        for id in self.created_tasks.iter().rev() {
            let _ = self
                .admin
                .execute("DELETE FROM qm_core.tasks WHERE id = $1", &[id])
                .await;
        }
        let _ = self
            .admin
            .execute("SELECT pg_advisory_unlock($1)", &[&PHASE0_TEST_LOCK_KEY])
            .await;
    }
}

macro_rules! run_with_scratch {
    ($name:expr, |$h:ident| $body:block) => {{
        #[allow(unused_mut)]
        if let Some(mut $h) = ScratchHarness::connect_or_skip($name).await {
            let result: Result<(), String> = async { $body }.await;
            $h.cleanup().await;
            if let Err(msg) = result {
                panic!("{} failed: {msg}", $name);
            }
        }
    }};
}

fn check(cond: bool, msg: impl Into<String>) -> Result<(), String> {
    if cond {
        Ok(())
    } else {
        Err(msg.into())
    }
}

fn is_short_suffix(id: &str, expected_prefix: &str) -> bool {
    let Some(rest) = id.strip_prefix(&format!("{expected_prefix}-")) else {
        return false;
    };
    rest.len() == 5
        && rest
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
}

#[tokio::test]
async fn writer_connection_separation_and_live_guard() {
    run_with_scratch!("writer_connection_separation_and_live_guard", |h| {
        check(
            h.reader.is_read_only().await.map_err(|e| e.to_string())?,
            "Store must remain forced read-only",
        )?;
        check(
            !h.writer.is_read_only().await.map_err(|e| e.to_string())?,
            "WriteStore must NOT set default_transaction_read_only=on",
        )?;

        // Live database writes are refused unless QM_ALLOW_LIVE_WRITES=1.
        let live_cfg = ConnectConfig::new(h.cfg.host.clone(), DEFAULT_PG_DB, h.cfg.user.clone());
        if std::env::var("QM_ALLOW_LIVE_WRITES").ok().as_deref() != Some("1") {
            let err = Store::connect_writer(live_cfg)
                .await
                .err()
                .ok_or("expected LiveWritesRefused for quartermaster")?;
            check(
                matches!(err, StoreError::LiveWritesRefused { .. }),
                format!("unexpected error for live db: {err}"),
            )?;
        }

        // Existing 32 live execution plan digests still verify 100%.
        let digests = h
            .reader
            .verify_execution_plan_digests()
            .await
            .map_err(|e| e.to_string())?;
        check(
            digests.total == 32 && digests.matched == 32 && digests.ok(),
            format!("unexpected digest check: {digests:?}"),
        )?;
        Ok(())
    });
}

// Translated from internal/store/postgres/tasks_test.go:
// TestPostgresTaskStore/RepoPrefixedIDs, ExplicitID, IDCollisionRetry
#[tokio::test]
async fn create_id_generation_prefix_resolution_children_and_collision_retry() {
    run_with_scratch!(
        "create_id_generation_prefix_resolution_children_and_collision_retry",
        |h| {
            // 1. Default repo-less task gets `t-<short>`
            let repoless = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Phase2 repoless".to_string(),
                    priority: Some(2),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&repoless.id);
            check(
                is_short_suffix(&repoless.id, "t"),
                format!("repoless id = {}, want t-<short>", repoless.id),
            )?;

            // 2. Repo labels normalize to `<normalized-repo>-<short>`
            let org_a = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Org A".to_string(),
                    labels: vec!["repo:Org_A.Widgets".to_string()],
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&org_a.id);
            check(
                is_short_suffix(&org_a.id, "org-a-widgets"),
                format!("org_a id = {}", org_a.id),
            )?;
            check(
                org_a.repo.as_deref() == Some("Org_A.Widgets"),
                format!("org_a repo = {:?}", org_a.repo),
            )?;

            // 3. Explicit prefix wins over repo label and normalizes
            let explicit_pref = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Explicit prefix".to_string(),
                    id_prefix: Some("  42 Main Space!! ".to_string()),
                    labels: vec!["repo:ignored".to_string()],
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&explicit_pref.id);
            check(
                is_short_suffix(&explicit_pref.id, "main-space"),
                format!("explicit_pref id = {}", explicit_pref.id),
            )?;

            // 4. Unusable prefix + unusable repo falls back to `t`
            let unusable = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Unusable".to_string(),
                    id_prefix: Some("123 ---".to_string()),
                    labels: vec!["repo:___".to_string()],
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&unusable.id);
            check(
                is_short_suffix(&unusable.id, "t"),
                format!("unusable id = {}", unusable.id),
            )?;

            // 5. Long prefix stays within 32-byte Herdr agent name limit
            let long = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Long".to_string(),
                    labels: vec![format!("repo:{}", "abcdefghij".repeat(6))],
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&long.id);
            check(
                long.id.len() <= 32,
                format!("long id {} exceeds 32 bytes", long.id),
            )?;

            // 6. Same-repo children take dotted IDs, inherit repo label, get parent-child dep
            let c1 = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Child 1".to_string(),
                    parent: Some(org_a.id.clone()),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&c1.id);
            let c2 = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Child 2".to_string(),
                    parent: Some(org_a.id.clone()),
                    labels: vec!["repo:Org_A.Widgets".to_string()],
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&c2.id);
            check(
                c1.id == format!("{}.1", org_a.id) && c2.id == format!("{}.2", org_a.id),
                format!("child ids = {}, {}", c1.id, c2.id),
            )?;
            check(
                c1.labels.iter().any(|l| l == "repo:Org_A.Widgets"),
                format!("child did not inherit parent repo label: {:?}", c1.labels),
            )?;
            check(
                c1.dependencies
                    .iter()
                    .any(|d| d.depends_on == org_a.id && d.dep_type == "parent-child"),
                format!("child missing parent-child dep: {:?}", c1.dependencies),
            )?;

            // Grandchild
            let grand = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Grandchild".to_string(),
                    parent: Some(c1.id.clone()),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&grand.id);
            check(
                grand.id == format!("{}.1", c1.id),
                format!("grandchild id = {}", grand.id),
            )?;

            // Cross-repo child gets its own prefix while parent_id points to parent
            let cross = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Cross".to_string(),
                    parent: Some(org_a.id.clone()),
                    labels: vec!["repo:org-b-widgets".to_string()],
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&cross.id);
            check(
                is_short_suffix(&cross.id, "org-b-widgets"),
                format!("cross child id = {}", cross.id),
            )?;
            check(
                cross.parent_id.as_deref() == Some(org_a.id.as_str()),
                format!("cross child parent = {:?}", cross.parent_id),
            )?;

            // Primary-repo parent (no repo: label, prefix from default_repo_key)
            let primary_parent = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Primary parent".to_string(),
                    default_repo_key: Some("main-ws".to_string()),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&primary_parent.id);
            check(
                is_short_suffix(&primary_parent.id, "main-ws")
                    && repo_key_from_labels(&primary_parent.labels).is_none(),
                format!(
                    "primary parent = {} labels={:?}",
                    primary_parent.id, primary_parent.labels
                ),
            )?;
            let same_primary_child = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Explicit primary child".to_string(),
                    parent: Some(primary_parent.id.clone()),
                    labels: vec!["repo:main-ws".to_string()],
                    default_repo_key: Some("main-ws".to_string()),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&same_primary_child.id);
            check(
                same_primary_child.id == format!("{}.1", primary_parent.id),
                format!("same_primary_child = {}", same_primary_child.id),
            )?;

            // 7. Explicit ID & collision/validation rules
            let seeded = h
                .writer
                .create_task(&CreateTaskInput {
                    explicit_id: Some("p2seed-7qk".to_string()),
                    title: "Seeded".to_string(),
                    priority: Some(1),
                    labels: vec!["next".to_string()],
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&seeded.id);
            check(
                seeded.id == "p2seed-7qk",
                format!("seeded id = {}", seeded.id),
            )?;
            let dup = h
                .writer
                .create_task(&CreateTaskInput {
                    explicit_id: Some("p2seed-7qk".to_string()),
                    title: "Again".to_string(),
                    ..Default::default()
                })
                .await
                .expect_err("duplicate explicit id must fail");
            check(
                matches!(dup, StoreError::Conflict(_)),
                format!("dup explicit err = {dup:?}"),
            )?;
            let bad_child = h
                .writer
                .create_task(&CreateTaskInput {
                    explicit_id: Some("p2seed-x".to_string()),
                    title: "Child with id".to_string(),
                    parent: Some("p2seed-7qk".to_string()),
                    ..Default::default()
                })
                .await
                .expect_err("child with explicit id must fail");
            check(
                matches!(bad_child, StoreError::InvalidInput(_)),
                format!("child explicit err = {bad_child:?}"),
            )?;

            // 8. Deterministic short-ID collision retry via savepoint
            let fill_seq = Arc::new(Mutex::new((0usize, vec![0u8, 0u8, 1u8])));
            let make_gen = || {
                let state = Arc::clone(&fill_seq);
                move || {
                    short_id_with_rng(|buf| {
                        let mut guard = state.lock().unwrap();
                        let idx = guard.0.min(guard.1.len() - 1);
                        let v = guard.1[idx];
                        guard.0 += 1;
                        buf.fill(v);
                        Ok(())
                    })
                }
            };
            let col_a = h
                .writer
                .create_task_with_short_id(
                    &CreateTaskInput {
                        title: "Collision A".to_string(),
                        id_prefix: Some("p2col".to_string()),
                        ..Default::default()
                    },
                    make_gen(),
                )
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&col_a.id);
            let col_b = h
                .writer
                .create_task_with_short_id(
                    &CreateTaskInput {
                        title: "Collision B".to_string(),
                        id_prefix: Some("p2col".to_string()),
                        ..Default::default()
                    },
                    make_gen(),
                )
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&col_b.id);
            check(
                col_a.id == "p2col-00000" && col_b.id == "p2col-11111",
                format!("collision retry ids = {}, {}", col_a.id, col_b.id),
            )?;

            // 9. Concurrent dotted child creation serializes via advisory lock
            let mut handles = Vec::new();
            for i in 0..8 {
                let w = h.writer.clone();
                let parent_id = col_a.id.clone();
                handles.push(tokio::spawn(async move {
                    w.create_task(&CreateTaskInput {
                        title: format!("kid {i}"),
                        parent: Some(parent_id),
                        ..Default::default()
                    })
                    .await
                }));
            }
            let mut kid_ids = Vec::new();
            for jh in handles {
                let created = jh.await.unwrap().map_err(|e| e.to_string())?;
                h.track_task(&created.id);
                kid_ids.push(created.id);
            }
            let unique: HashSet<&String> = kid_ids.iter().collect();
            check(
                unique.len() == 8,
                format!("duplicate concurrent child ids: {kid_ids:?}"),
            )?;
            for i in 1..=8 {
                let want = format!("{}.{i}", col_a.id);
                check(
                    kid_ids.contains(&want),
                    format!("missing expected child {want} in {kid_ids:?}"),
                )?;
            }

            Ok(())
        }
    );
}

// Translated from internal/store/postgres/tasks_test.go (RoundTripNotesLabelsDepsMemories)
// and internal/store/postgres/task_events_test.go (EveryKindWithIdentifiersOnly)
#[tokio::test]
async fn lifecycle_round_trip_notes_status_claim_labels_deps_and_events() {
    run_with_scratch!(
        "lifecycle_round_trip_notes_status_claim_labels_deps_and_events",
        |h| {
            let secret = "PRIVATE-MARKER-P2-9f4a";
            let defer0 = truncate_to_micros(UNIX_EPOCH + Duration::from_secs(1_797_800_000));

            let blocker = h
                .writer
                .create_task(&CreateTaskInput {
                    title: format!("Blocker {secret}"),
                    description: secret.to_string(),
                    id_prefix: Some("p2life".to_string()),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&blocker.id);

            let task = h
                .writer
                .create_task(&CreateTaskInput {
                    title: format!("Wire parity {secret}"),
                    issue_type: Some("feature".to_string()),
                    task_kind: Some(TASK_KIND_REVIEW_HELPER.to_string()),
                    priority: Some(1),
                    description: format!("body {secret}"),
                    design: format!("design {secret}"),
                    acceptance_criteria: format!("- works {secret}"),
                    assignee: Some("worker-a".to_string()),
                    labels: vec![
                        "next".to_string(),
                        "repo:main".to_string(),
                        "next".to_string(),
                        " ".to_string(),
                    ],
                    blocked_by: vec![blocker.id.clone()],
                    defer_until: Some(defer0),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.track_task(&task.id);

            // Read back through the read-only Store to verify round-trip fidelity
            let shown = h
                .reader
                .task_detail(&task.id, 20)
                .await
                .map_err(|e| e.to_string())?;
            check(shown.status == "open", format!("status = {}", shown.status))?;
            check(
                shown.priority == 1,
                format!("priority = {}", shown.priority),
            )?;
            check(
                shown.issue_type == "feature",
                format!("issue_type = {}", shown.issue_type),
            )?;
            check(
                shown.task_kind == TASK_KIND_REVIEW_HELPER,
                format!("task_kind = {}", shown.task_kind),
            )?;
            check(
                shown.description == format!("body {secret}"),
                "description mismatch",
            )?;
            check(
                shown.design == format!("design {secret}"),
                "design mismatch",
            )?;
            check(
                shown.acceptance_criteria == format!("- works {secret}"),
                "acceptance mismatch",
            )?;
            check(shown.assignee == "worker-a", "assignee mismatch")?;
            check(
                shown.labels == vec!["next".to_string(), "repo:main".to_string()],
                format!("labels = {:?}", shown.labels),
            )?;
            check(
                shown.defer_until.as_deref() == Some("2026-12-20T20:53:20Z"),
                format!("defer_until = {:?}", shown.defer_until),
            )?;
            check(
                shown.dependencies.len() == 1
                    && shown.dependencies[0].depends_on == blocker.id
                    && shown.dependencies[0].dep_type == DEP_BLOCKS,
                format!("deps = {:?}", shown.dependencies),
            )?;

            // Notes: append 3 notes, read back newest-first in task_detail and ascending in list_notes
            let bodies = [
                "first note",
                "QUESTION: pick\nOPTIONS:\n1. A",
                "PR: https://example.com/pr/1",
            ];
            for (idx, body) in bodies.iter().enumerate() {
                let n = h
                    .writer
                    .add_note(&task.id, "worker-a", body)
                    .await
                    .map_err(|e| e.to_string())?;
                check(
                    n.seq == (idx as i32) + 1 && n.actor == "worker-a" && n.body == *body,
                    format!("note {idx} = {n:?}"),
                )?;
            }
            check(
                matches!(
                    h.writer.add_note(&task.id, "worker-a", "   ").await,
                    Err(StoreError::InvalidInput(_))
                ),
                "blank note must fail",
            )?;
            check(
                matches!(
                    h.writer.add_note("missing-p2-1", "worker-a", "x").await,
                    Err(StoreError::TaskNotFound(_))
                ),
                "note on missing task must fail",
            )?;

            let with_notes = h
                .reader
                .task_detail(&task.id, 2)
                .await
                .map_err(|e| e.to_string())?;
            check(
                with_notes.total_notes == 3 && with_notes.notes.len() == 2,
                format!(
                    "total={} shown={}",
                    with_notes.total_notes,
                    with_notes.notes.len()
                ),
            )?;
            check(
                with_notes.notes[0].seq == 3
                    && with_notes.notes[0].body == bodies[2]
                    && with_notes.notes[1].seq == 2
                    && with_notes.notes[1].body == bodies[1],
                format!("notes not newest-first: {:?}", with_notes.notes),
            )?;

            // Concurrent note appends produce contiguous gap-free seq 4..=11
            let mut note_handles = Vec::new();
            for i in 0..8 {
                let w = h.writer.clone();
                let tid = task.id.clone();
                note_handles.push(tokio::spawn(async move {
                    w.add_note(&tid, "w", &format!("c{i}")).await
                }));
            }
            for jh in note_handles {
                jh.await.unwrap().map_err(|e| e.to_string())?;
            }
            let all_notes = h
                .writer
                .list_notes(&task.id)
                .await
                .map_err(|e| e.to_string())?;
            check(
                all_notes.len() == 11,
                format!("note count = {}", all_notes.len()),
            )?;
            for (i, n) in all_notes.iter().enumerate() {
                check(
                    n.seq == (i as i32) + 1,
                    format!("non-contiguous seq at {i}: {all_notes:?}"),
                )?;
            }

            // Status transitions + close refusal
            for st in ["in_progress", "blocked", "needs_me", "paused", "open"] {
                let upd = h
                    .writer
                    .set_status(&blocker.id, st)
                    .await
                    .map_err(|e| e.to_string())?;
                check(
                    upd.status == st,
                    format!("status = {}, want {st}", upd.status),
                )?;
            }
            let close_err = h
                .writer
                .set_status(&blocker.id, "closed")
                .await
                .expect_err("closing via set_status must be refused");
            check(
                matches!(close_err, StoreError::CloseNotSupported),
                format!("close err = {close_err:?}"),
            )?;
            let after_close_refusal = h
                .reader
                .task_detail(&blocker.id, 0)
                .await
                .map_err(|e| e.to_string())?;
            check(
                after_close_refusal.status == "open",
                "status changed despite close refusal",
            )?;

            // Claim / double-claim / idempotent re-claim / unclaim / concurrent claim race
            let claimed = h
                .writer
                .claim_task(&blocker.id, "worker-b")
                .await
                .map_err(|e| e.to_string())?;
            check(
                claimed.status == "in_progress" && claimed.assignee == "worker-b",
                format!("claimed = {claimed:?}"),
            )?;
            let second_claim = h
                .writer
                .claim_task(&blocker.id, "worker-c")
                .await
                .expect_err("second claim by another actor must fail");
            check(
                matches!(
                    second_claim,
                    StoreError::AlreadyClaimed { ref assignee, .. } if assignee == "worker-b"
                ),
                format!("double-claim err = {second_claim:?}"),
            )?;
            // Re-claim by same actor succeeds
            h.writer
                .claim_task(&blocker.id, "worker-b")
                .await
                .map_err(|e| e.to_string())?;
            let unclaimed = h
                .writer
                .unclaim_task(&blocker.id)
                .await
                .map_err(|e| e.to_string())?;
            check(
                unclaimed.status == "open" && unclaimed.assignee.is_empty(),
                format!("unclaimed = {unclaimed:?}"),
            )?;

            // Concurrent claim race: exactly one winner, one AlreadyClaimed
            let w1 = h.writer.clone();
            let w2 = h.writer.clone();
            let bid1 = blocker.id.clone();
            let bid2 = blocker.id.clone();
            let (r1, r2) = tokio::join!(
                tokio::spawn(async move { w1.claim_task(&bid1, "racer-1").await }),
                tokio::spawn(async move { w2.claim_task(&bid2, "racer-2").await }),
            );
            let r1 = r1.unwrap();
            let r2 = r2.unwrap();
            check(
                (r1.is_ok() && matches!(r2, Err(StoreError::AlreadyClaimed { .. })))
                    || (r2.is_ok() && matches!(r1, Err(StoreError::AlreadyClaimed { .. }))),
                format!("concurrent claim race unexpected: r1={r1:?}, r2={r2:?}"),
            )?;

            // Labels add + remove
            let labels_after_add = h
                .writer
                .set_label(&task.id, "review:required", true)
                .await
                .map_err(|e| e.to_string())?;
            check(
                labels_after_add == vec!["next", "repo:main", "review:required"],
                format!("labels after add = {labels_after_add:?}"),
            )?;
            let labels_after_rm = h
                .writer
                .set_label(&task.id, "next", false)
                .await
                .map_err(|e| e.to_string())?;
            check(
                labels_after_rm == vec!["repo:main", "review:required"],
                format!("labels after remove = {labels_after_rm:?}"),
            )?;

            // Dependencies: idempotent add, cycle detection, self-dep, external dep, remove
            h.writer
                .add_dep(&task.id, &blocker.id, None)
                .await
                .map_err(|e| e.to_string())?;
            check(
                matches!(
                    h.writer
                        .add_dep(&blocker.id, &task.id, Some(DEP_BLOCKS))
                        .await,
                    Err(StoreError::InvalidInput(_))
                ),
                "cycle add_dep must fail",
            )?;
            check(
                matches!(
                    h.writer
                        .add_dep(&task.id, &task.id, Some(DEP_RELATED))
                        .await,
                    Err(StoreError::InvalidInput(_))
                ),
                "self dep must fail",
            )?;
            check(
                matches!(
                    h.writer.add_dep(&task.id, "nope-zzzzz", None).await,
                    Err(StoreError::TaskNotFound(_))
                ),
                "missing dep target must fail with TaskNotFound",
            )?;
            h.writer
                .add_dep(&task.id, &format!("external:{secret}"), Some(DEP_RELATED))
                .await
                .map_err(|e| e.to_string())?;
            check(
                matches!(
                    h.writer.add_dep(&task.id, &blocker.id, Some("bogus")).await,
                    Err(StoreError::InvalidInput(_))
                ),
                "invalid dep type must fail",
            )?;

            let with_deps = h
                .reader
                .task_detail(&task.id, 0)
                .await
                .map_err(|e| e.to_string())?;
            check(
                with_deps.dependencies.len() == 2
                    && with_deps.dependencies[0].depends_on == blocker.id
                    && !with_deps.dependencies[0].is_external
                    && with_deps.dependencies[1].depends_on == format!("external:{secret}")
                    && with_deps.dependencies[1].is_external
                    && with_deps.dependencies[1].dep_type == DEP_RELATED,
                format!("deps = {:?}", with_deps.dependencies),
            )?;

            h.writer
                .remove_dep(&task.id, &blocker.id, Some(DEP_BLOCKS))
                .await
                .map_err(|e| e.to_string())?;
            check(
                matches!(
                    h.writer.remove_dep(&task.id, &blocker.id, None).await,
                    Err(StoreError::NotFound(_))
                ),
                "removing already-removed dep must fail with NotFound",
            )?;

            // Verify migration 0012/0015 deferred triggers appended task.* events
            // with identifiers only (no secret prose leaked into event payloads)
            let events = h
                .writer
                .list_events_after(h.start_event_seq)
                .await
                .map_err(|e| e.to_string())?;
            let kinds: Vec<&str> = events.iter().map(|e| e.kind.as_str()).collect();
            for expected_kind in [
                "task.created",
                "task.status_changed",
                "task.note_added",
                "task.label_added",
                "task.label_removed",
                "task.dep_added",
                "task.dep_removed",
            ] {
                check(
                    kinds.contains(&expected_kind),
                    format!("missing trigger event {expected_kind} in {kinds:?}"),
                )?;
            }
            for ev in &events {
                let raw = serde_json::to_string(&ev.payload).unwrap();
                check(
                    !raw.contains(secret),
                    format!("event seq {} leaked secret prose: {raw}", ev.seq),
                )?;
            }

            Ok(())
        }
    );
}

// Translated from internal/store/postgres/runs_test.go (Holds section)
#[tokio::test]
async fn task_holds_set_get_list_clear_and_validation() {
    run_with_scratch!("task_holds_set_get_list_clear_and_validation", |h| {
        let task = h
            .writer
            .create_task(&CreateTaskInput {
                title: "Hold target".to_string(),
                id_prefix: Some("p2hold".to_string()),
                ..Default::default()
            })
            .await
            .map_err(|e| e.to_string())?;
        h.track_task(&task.id);

        let now = truncate_to_micros(UNIX_EPOCH + Duration::from_secs(1_797_810_000));
        let hold = h
            .writer
            .set_task_hold(&SetTaskHoldInput {
                task_id: task.id.clone(),
                job_id: None,
                reason: "wait for deploy window".to_string(),
                by_actor: "operator".to_string(),
                at: Some(now),
            })
            .await
            .map_err(|e| e.to_string())?;
        check(
            hold.task_id == task.id
                && hold.reason == "wait for deploy window"
                && hold.by_actor == "operator",
            format!("hold = {hold:?}"),
        )?;

        // Status stays open — holds are a separate table from tasks.status
        let detail = h
            .reader
            .task_detail(&task.id, 0)
            .await
            .map_err(|e| e.to_string())?;
        check(
            detail.status == "open",
            format!("hold mutated status to {}", detail.status),
        )?;

        let fetched = h
            .reader
            .get_task_hold(&task.id)
            .await
            .map_err(|e| e.to_string())?;
        check(
            fetched.as_ref() == Some(&hold),
            format!("fetched = {fetched:?}"),
        )?;

        let all = h
            .reader
            .list_task_holds()
            .await
            .map_err(|e| e.to_string())?;
        check(
            all.iter().any(|item| item.task_id == task.id),
            "hold missing from list",
        )?;

        // Upsert updates reason in place
        let updated = h
            .writer
            .set_task_hold(&SetTaskHoldInput {
                task_id: task.id.clone(),
                job_id: None,
                reason: "updated reason".to_string(),
                by_actor: "tj".to_string(),
                at: Some(now),
            })
            .await
            .map_err(|e| e.to_string())?;
        check(
            updated.reason == "updated reason" && updated.by_actor == "tj",
            "upsert mismatch",
        )?;

        let cleared1 = h
            .writer
            .clear_task_hold(&task.id)
            .await
            .map_err(|e| e.to_string())?;
        let cleared2 = h
            .writer
            .clear_task_hold(&task.id)
            .await
            .map_err(|e| e.to_string())?;
        check(
            cleared1 && !cleared2,
            format!("clear = ({cleared1}, {cleared2})"),
        )?;

        check(
            matches!(
                h.writer
                    .set_task_hold(&SetTaskHoldInput {
                        task_id: "no-such-task-p2".to_string(),
                        ..Default::default()
                    })
                    .await,
                Err(StoreError::TaskNotFound(_))
            ),
            "hold on unknown task must return TaskNotFound",
        )?;
        check(
            matches!(
                h.reader.get_task_hold("../evil").await,
                Err(StoreError::InvalidInput(_))
            ),
            "invalid task id on get_task_hold must return InvalidInput",
        )?;

        Ok(())
    });
}

// Translated from leases_test.go:
// TestLeaseConcurrentAcquire, TestLeaseFencingRises, TestLeaseRenewReleaseShow,
// TestLeaseAcquireIdempotent, TestLeaseKeyedRepeatAfterRelease
#[tokio::test]
async fn leases_acquire_block_renew_release_fencing_idempotency_and_journal() {
    run_with_scratch!(
        "leases_acquire_block_renew_release_fencing_idempotency_and_journal",
        |h| {
            // 0. Existing pre-B2 live lease row in clone decodes cleanly
            let live_lease = h
                .reader
                .show_lease("ci:r1a-scratch")
                .await
                .map_err(|e| e.to_string())?;
            check(
                live_lease.holder.task == "backend-pplrz.50.1"
                    && live_lease.fencing == 1
                    && live_lease.state == LEASE_STATE_RELEASED,
                format!("live pre-B2 lease mismatch: {live_lease:?}"),
            )?;

            let t0 = truncate_to_micros(UNIX_EPOCH + Duration::from_secs(1_797_820_000));
            let res_a = "iac:p2-deploy-app";
            let res_race = "iac:p2-race";
            let res_idem = "ci:p2-release";
            let res_idem2 = "ci:p2-other";
            h.track_lease(res_a);
            h.track_lease(res_race);
            h.track_lease(res_idem);
            h.track_lease(res_idem2);
            h.track_idem_key("lease", "p2-release-ci-1");
            h.track_idem_key("lease", "p2-b-1");

            let actor_a = LeaseActor::cli("worker-a", Some("task-a"));
            let actor_b = LeaseActor::cli("worker-b", Some("task-b"));

            // 1. Acquire, same-holder already_held, second-holder blocked
            let l1 = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res_a.to_string(),
                    task: "task-a".to_string(),
                    ttl_seconds: Some(20 * 60),
                    purpose: Some("Roll the app.".to_string()),
                    by: Some(actor_a.clone()),
                    now: Some(t0),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                l1.outcome == "acquired"
                    && is_valid_lease_id(&l1.lease.id)
                    && l1.lease.fencing == 1
                    && l1.lease.ttl_seconds == 1200
                    && l1.lease.state == LEASE_STATE_HELD
                    && l1.lease.holder_seen_at.is_some(),
                format!("l1 = {l1:?}"),
            )?;

            let again = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res_a.to_string(),
                    task: "task-a".to_string(),
                    by: Some(actor_a.clone()),
                    now: Some(t0 + Duration::from_secs(60)),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                again.outcome == "already_held"
                    && again.lease.id == l1.lease.id
                    && again.lease.fencing == 1,
                format!("again = {again:?}"),
            )?;

            let blocked = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res_a.to_string(),
                    task: "task-b".to_string(),
                    by: Some(actor_b.clone()),
                    now: Some(t0 + Duration::from_secs(60)),
                    ..Default::default()
                })
                .await
                .expect_err("second holder must be blocked");
            check(
                matches!(
                    blocked,
                    StoreError::LeaseHeld(ref info)
                        if info.holder == "task-a"
                            && info.lease_id == l1.lease.id
                            && info.purpose == "Roll the app."
                ),
                format!("blocked err = {blocked:?}"),
            )?;

            // 2. Renew extends TTL, preserves fencing; non-holder refused
            let t1 = t0 + Duration::from_secs(15 * 60);
            let r1 = h
                .writer
                .renew_lease(&LeaseRenewInput {
                    lease_id: l1.lease.id.clone(),
                    task: "task-a".to_string(),
                    ttl_seconds: None, // reuse 20m TTL
                    by: Some(actor_a.clone()),
                    now: Some(t1),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                r1.outcome == "renewed"
                    && r1.lease.fencing == 1
                    && r1.lease.renewed_at.is_some()
                    && r1.lease.expires_at != l1.lease.expires_at,
                format!("r1 = {r1:?}"),
            )?;

            let r2 = h
                .writer
                .renew_lease(&LeaseRenewInput {
                    lease_id: l1.lease.id.clone(),
                    task: "task-a".to_string(),
                    ttl_seconds: Some(3600),
                    by: Some(actor_a.clone()),
                    now: Some(t1),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                r2.lease.ttl_seconds == 3600 && r2.lease.fencing == 1,
                format!("r2 = {r2:?}"),
            )?;

            check(
                matches!(
                    h.writer
                        .renew_lease(&LeaseRenewInput {
                            lease_id: l1.lease.id.clone(),
                            task: "task-b".to_string(),
                            now: Some(t1),
                            ..Default::default()
                        })
                        .await,
                    Err(StoreError::NotAuthorized(_))
                ),
                "non-holder renew must fail with NotAuthorized",
            )?;
            check(
                matches!(
                    h.writer
                        .release_lease(&LeaseReleaseInput {
                            lease_id: l1.lease.id.clone(),
                            task: "task-b".to_string(),
                            now: Some(t1),
                            ..Default::default()
                        })
                        .await,
                    Err(StoreError::NotAuthorized(_))
                ),
                "non-holder release must fail with NotAuthorized",
            )?;

            // 3. Release frees resource, double release is idempotent, renew after release fails
            let rel1 = h
                .writer
                .release_lease(&LeaseReleaseInput {
                    lease_id: l1.lease.id.clone(),
                    task: "task-a".to_string(),
                    by: Some(actor_a.clone()),
                    now: Some(t1 + Duration::from_secs(10)),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                rel1.outcome == "released"
                    && rel1.lease.state == LEASE_STATE_RELEASED
                    && rel1.lease.end_reason == LEASE_END_RELEASED,
                format!("rel1 = {rel1:?}"),
            )?;
            let rel2 = h
                .writer
                .release_lease(&LeaseReleaseInput {
                    lease_id: l1.lease.id.clone(),
                    task: "task-a".to_string(),
                    now: Some(t1 + Duration::from_secs(20)),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(rel2.outcome == "already_ended", format!("rel2 = {rel2:?}"))?;
            check(
                matches!(
                    h.writer
                        .renew_lease(&LeaseRenewInput {
                            lease_id: l1.lease.id.clone(),
                            task: "task-a".to_string(),
                            now: Some(t1 + Duration::from_secs(20)),
                            ..Default::default()
                        })
                        .await,
                    Err(StoreError::LeaseNotFound(_))
                ),
                "renew after release must fail",
            )?;

            // 4. Re-acquire increments fencing token (2); superseded id release is already_ended for holder, NotAuthorized for third party
            let l2 = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res_a.to_string(),
                    task: "task-b".to_string(),
                    ttl_seconds: Some(10 * 60),
                    by: Some(actor_b.clone()),
                    now: Some(t1 + Duration::from_secs(30)),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                l2.lease.fencing == 2,
                format!("l2 fencing = {}", l2.lease.fencing),
            )?;

            let sup_ok = h
                .writer
                .release_lease(&LeaseReleaseInput {
                    lease_id: l1.lease.id.clone(),
                    task: "task-a".to_string(),
                    now: Some(t1 + Duration::from_secs(40)),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                sup_ok.outcome == "already_ended" && sup_ok.lease.resource == res_a,
                format!("superseded release = {sup_ok:?}"),
            )?;
            check(
                matches!(
                    h.writer
                        .release_lease(&LeaseReleaseInput {
                            lease_id: l1.lease.id.clone(),
                            task: "task-c".to_string(),
                            now: Some(t1 + Duration::from_secs(40)),
                            ..Default::default()
                        })
                        .await,
                    Err(StoreError::NotAuthorized(_))
                ),
                "third-party release of superseded lease must fail",
            )?;

            // 5. Lazy TTL expiry on renew persists expired state, then re-acquire increments fencing to 3
            let t_expired = t1 + Duration::from_secs(12 * 60);
            check(
                matches!(
                    h.writer
                        .renew_lease(&LeaseRenewInput {
                            lease_id: l2.lease.id.clone(),
                            task: "task-b".to_string(),
                            now: Some(t_expired),
                            ..Default::default()
                        })
                        .await,
                    Err(StoreError::LeaseNotFound(_))
                ),
                "renew past expiry must fail",
            )?;
            let shown_exp = h
                .reader
                .show_lease(res_a)
                .await
                .map_err(|e| e.to_string())?;
            check(
                shown_exp.state == LEASE_STATE_EXPIRED && shown_exp.end_reason == LEASE_END_TTL,
                format!("after lazy expiry on renew: {shown_exp:?}"),
            )?;

            let l3 = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res_a.to_string(),
                    task: "task-c".to_string(),
                    ttl_seconds: Some(10 * 60),
                    now: Some(t_expired + Duration::from_secs(5)),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                l3.lease.fencing == 3,
                format!("l3 fencing = {}", l3.lease.fencing),
            )?;

            // 6. Acquire past TTL while still marked held lazily expires and increments fencing to 4
            let l4 = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res_a.to_string(),
                    task: "task-a".to_string(),
                    ttl_seconds: Some(10 * 60),
                    now: Some(t_expired + Duration::from_secs(15 * 60)),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                l4.lease.fencing == 4,
                format!("l4 fencing = {}", l4.lease.fencing),
            )?;

            // 7. Even if lease_json is cleared, monotonic fencing column bounds next token (5)
            h.admin
                .execute(
                    "UPDATE qm_core.resource_leases SET lease_json = NULL WHERE resource = $1",
                    &[&res_a],
                )
                .await
                .map_err(|e| e.to_string())?;
            let l5 = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res_a.to_string(),
                    task: "task-b".to_string(),
                    ttl_seconds: Some(10 * 60),
                    now: Some(t_expired + Duration::from_secs(30 * 60)),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                l5.lease.fencing == 5,
                format!("l5 fencing = {}", l5.lease.fencing),
            )?;

            // Verify lease event log sequence & mirrored qm_core.events + qm_core.journal_entries
            let lease_events = h
                .reader
                .list_lease_events(res_a)
                .await
                .map_err(|e| e.to_string())?;
            let ev_kinds: Vec<&str> = lease_events.iter().map(|e| e.event.as_str()).collect();
            check(
                ev_kinds
                    == vec![
                        "acquired", "renewed", "renewed", "released", "acquired", "expired",
                        "acquired", "expired", "acquired", "acquired",
                    ],
                format!("lease events = {ev_kinds:?}"),
            )?;

            let proto_events = h
                .writer
                .list_events_after(h.start_event_seq)
                .await
                .map_err(|e| e.to_string())?;
            let journal_rows = h
                .writer
                .list_journal_entries_after(h.start_journal_id)
                .await
                .map_err(|e| e.to_string())?;
            for want in [
                "lease.acquired",
                "lease.renewed",
                "lease.released",
                "lease.expired",
            ] {
                check(
                    proto_events.iter().any(|e| e.kind == want),
                    format!("missing {want} in qm_core.events"),
                )?;
                check(
                    journal_rows
                        .iter()
                        .any(|j| j.kind == "qmp" && j.class == -1 && j.action == want),
                    format!("missing {want} in qm_core.journal_entries"),
                )?;
            }

            // 8. Concurrent acquire race on res_race: one wins, one gets LeaseHeld
            let w1 = h.writer.clone();
            let w2 = h.writer.clone();
            let (ra, rb) = tokio::join!(
                tokio::spawn(async move {
                    w1.acquire_lease(&LeaseAcquireInput {
                        resource: res_race.to_string(),
                        task: "task-a".to_string(),
                        ttl_seconds: Some(45 * 60),
                        purpose: Some("Stack apply, stage 1.".to_string()),
                        now: Some(t0),
                        ..Default::default()
                    })
                    .await
                }),
                tokio::spawn(async move {
                    w2.acquire_lease(&LeaseAcquireInput {
                        resource: res_race.to_string(),
                        task: "task-b".to_string(),
                        ttl_seconds: Some(45 * 60),
                        purpose: Some("Stack apply, stage 1.".to_string()),
                        now: Some(t0),
                        ..Default::default()
                    })
                    .await
                }),
            );
            let ra = ra.unwrap();
            let rb = rb.unwrap();
            check(
                (ra.is_ok() && matches!(rb, Err(StoreError::LeaseHeld(_))))
                    || (rb.is_ok() && matches!(ra, Err(StoreError::LeaseHeld(_)))),
                format!("concurrent lease race unexpected: ra={ra:?}, rb={rb:?}"),
            )?;

            // 9. Idempotency key: repeat returns deduped + live state; different resource returns KeyConflict; failed acquire leaves key free
            let first = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res_idem.to_string(),
                    task: "task-a".to_string(),
                    key: Some("p2-release-ci-1".to_string()),
                    now: Some(t0),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            let dup = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res_idem.to_string(),
                    task: "task-a".to_string(),
                    key: Some("p2-release-ci-1".to_string()),
                    now: Some(t0 + Duration::from_secs(5)),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                dup.deduped
                    && dup.lease.id == first.lease.id
                    && dup.lease.fencing == first.lease.fencing,
                format!("dup = {dup:?}"),
            )?;
            check(
                matches!(
                    h.writer
                        .acquire_lease(&LeaseAcquireInput {
                            resource: res_idem2.to_string(),
                            task: "task-a".to_string(),
                            key: Some("p2-release-ci-1".to_string()),
                            now: Some(t0 + Duration::from_secs(5)),
                            ..Default::default()
                        })
                        .await,
                    Err(StoreError::KeyConflict { .. })
                ),
                "reused key with different resource must return KeyConflict",
            )?;

            // Refused keyed acquire leaves key free
            check(
                matches!(
                    h.writer
                        .acquire_lease(&LeaseAcquireInput {
                            resource: res_idem.to_string(),
                            task: "task-b".to_string(),
                            key: Some("p2-b-1".to_string()),
                            now: Some(t0 + Duration::from_secs(5)),
                            ..Default::default()
                        })
                        .await,
                    Err(StoreError::LeaseHeld(_))
                ),
                "held resource with key must return LeaseHeld",
            )?;
            h.writer
                .release_lease(&LeaseReleaseInput {
                    lease_id: first.lease.id.clone(),
                    task: "task-a".to_string(),
                    now: Some(t0 + Duration::from_secs(10)),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            // Keyed repeat after release reflects current released state
            let after_rel = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res_idem.to_string(),
                    task: "task-a".to_string(),
                    key: Some("p2-release-ci-1".to_string()),
                    now: Some(t0 + Duration::from_secs(15)),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                after_rel.deduped
                    && after_rel.lease.id == first.lease.id
                    && after_rel.lease.state == LEASE_STATE_RELEASED
                    && after_rel.lease.end_reason == LEASE_END_RELEASED,
                format!("keyed repeat after release = {after_rel:?}"),
            )?;
            // Previously refused key is free and succeeds now
            let b_won = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res_idem.to_string(),
                    task: "task-b".to_string(),
                    key: Some("p2-b-1".to_string()),
                    now: Some(t0 + Duration::from_secs(20)),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                b_won.outcome == "acquired" && !b_won.deduped && b_won.lease.fencing == 2,
                format!("b_won = {b_won:?}"),
            )?;

            // 10. Input validation cases from leases_test.go
            check(
                matches!(
                    h.writer
                        .acquire_lease(&LeaseAcquireInput {
                            resource: "IAC:Bad".to_string(),
                            task: "task-a".to_string(),
                            ..Default::default()
                        })
                        .await,
                    Err(StoreError::InvalidInput(_))
                ),
                "uppercase resource must fail",
            )?;
            check(
                matches!(
                    h.writer
                        .acquire_lease(&LeaseAcquireInput {
                            resource: "iac:p2-badttl".to_string(),
                            task: "task-a".to_string(),
                            ttl_seconds: Some(10),
                            ..Default::default()
                        })
                        .await,
                    Err(StoreError::InvalidInput(_))
                ),
                "ttl below 1m must fail",
            )?;
            check(
                matches!(
                    h.reader.show_lease("iac:p2-never-leased").await,
                    Err(StoreError::LeaseNotFound(_))
                ),
                "never leased show must return LeaseNotFound",
            )?;

            Ok(())
        }
    );
}
