use std::collections::HashSet;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use qm_store::{
    clean_posix_path, is_valid_lease_id, short_id_with_rng, truncate_to_micros, ClaimTaskInput,
    ConnectConfig, CreateTaskInput, DomainError, LeaseAcquireInput, LeaseReleaseInput,
    LeaseRenewInput, SetHoldInput, Store, StoreError, UnclaimTaskInput, WriteStore,
    CURRENT_SCHEMA_VERSION, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER, DEP_BLOCKS,
    DEP_DISCOVERED_FROM, DEP_RELATED, LEASE_END_RELEASED, LEASE_END_TTL, LEASE_STATE_EXPIRED,
    LEASE_STATE_HELD, LEASE_STATE_RELEASED, TASK_KIND_REVIEW_HELPER,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const DEFAULT_WRITE_TEST_DB: &str = "quartermaster_v1_write_test";
const LEGACY_FIXTURE_DB: &str = "quartermaster_phase0";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const WRITE_TEST_LOCK_KEY: i64 = 0x514d_5631_5752_4954;

fn scratch_socket_or_skip(test_name: &str) -> Option<(String, String)> {
    let host = match std::env::var("QM_PG_SOCKET") {
        Ok(v) if !v.trim().is_empty() => v.trim().to_string(),
        _ => {
            eprintln!(
                "skipping {test_name}: QM_PG_SOCKET not set (refusing default live socket {DEFAULT_PG_SOCKET})"
            );
            return None;
        }
    };
    assert_ne!(
        clean_posix_path(&host),
        clean_posix_path(DEFAULT_PG_SOCKET),
        "integration tests must never target the live postgres socket {DEFAULT_PG_SOCKET}"
    );
    let user = std::env::var("QM_PG_USER")
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_PG_USER.to_string());
    Some((host, user))
}

async fn ensure_database(host: &str, user: &str, dbname: &str) -> Result<bool, String> {
    assert_ne!(dbname, DEFAULT_PG_DB);
    assert_ne!(dbname, LEGACY_FIXTURE_DB);
    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(host);
    pg_cfg.dbname("postgres");
    pg_cfg.user(user);
    let (client, conn) = match pg_cfg.connect(NoTls).await {
        Ok(pair) => pair,
        Err(_) => return Ok(false),
    };
    let driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    client
        .execute("SELECT pg_advisory_lock($1)", &[&CREATE_DB_LOCK_KEY])
        .await
        .map_err(|e| e.to_string())?;
    let exists = client
        .query_opt("SELECT 1 FROM pg_database WHERE datname = $1", &[&dbname])
        .await
        .map_err(|e| e.to_string())?;
    if exists.is_none() {
        client
            .batch_execute(&format!("CREATE DATABASE \"{dbname}\""))
            .await
            .map_err(|e| e.to_string())?;
    }
    let _ = client
        .execute("SELECT pg_advisory_unlock($1)", &[&CREATE_DB_LOCK_KEY])
        .await;
    drop(client);
    let _ = driver.await;
    Ok(true)
}

struct FreshV1Harness {
    cfg: ConnectConfig,
    legacy_cfg: ConnectConfig,
    reader: Store,
    writer: WriteStore,
    admin: tokio_postgres::Client,
    _driver: tokio::task::JoinHandle<()>,
}

impl FreshV1Harness {
    async fn connect_fresh_or_skip(test_name: &str) -> Option<Self> {
        let (host, user) = scratch_socket_or_skip(test_name)?;
        if !ensure_database(&host, &user, DEFAULT_WRITE_TEST_DB)
            .await
            .expect("ensure write test database")
        {
            eprintln!("skipping {test_name}: could not connect to scratch postgres at {host}");
            return None;
        }

        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&host);
        pg_cfg.dbname(DEFAULT_WRITE_TEST_DB);
        pg_cfg.user(&user);
        let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect write admin");
        let driver = tokio::spawn(async move {
            let _ = conn.await;
        });

        admin
            .execute("SELECT pg_advisory_lock($1)", &[&WRITE_TEST_LOCK_KEY])
            .await
            .expect("acquire exclusive write test lock");
        admin
            .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
            .await
            .expect("reset qm schema");

        let cfg = ConnectConfig::new(host.clone(), DEFAULT_WRITE_TEST_DB, user.clone());
        let legacy_cfg = ConnectConfig::new(host, LEGACY_FIXTURE_DB, user);

        let writer = WriteStore::connect_unchecked(cfg.clone())
            .await
            .expect("connect unchecked writer");
        writer.migrate().await.expect("run v1 migration");
        let writer = WriteStore::connect(cfg.clone())
            .await
            .expect("connect schema-verified writer");
        let reader = Store::connect(cfg.clone())
            .await
            .expect("connect read-only Store");

        Some(Self {
            cfg,
            legacy_cfg,
            reader,
            writer,
            admin,
            _driver: driver,
        })
    }

    async fn release(self) {
        let _ = self
            .admin
            .execute("SELECT pg_advisory_unlock($1)", &[&WRITE_TEST_LOCK_KEY])
            .await;
    }
}

macro_rules! run_fresh {
    ($name:expr, |$h:ident| $body:block) => {{
        #[allow(unused_mut)]
        if let Some(mut $h) = FreshV1Harness::connect_fresh_or_skip($name).await {
            let result: Result<(), String> = async { $body }.await;
            $h.release().await;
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

fn is_flat_task_id(id: &str) -> bool {
    let Some(rest) = id.strip_prefix("t-") else {
        return false;
    };
    rest.len() == 6
        && rest
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
}

#[tokio::test]
async fn migration_idempotency_checksum_and_full_legacy_import() {
    run_fresh!(
        "migration_idempotency_checksum_and_full_legacy_import",
        |h| {
            // 1. Running migrate() again is idempotent and returns v1.
            let status = h.writer.migrate().await.map_err(|e| e.to_string())?;
            check(
                status.versions == vec![1, 2] && status.max_version == CURRENT_SCHEMA_VERSION,
                format!("unexpected schema status: {status:?}"),
            )?;

            // 2. Checksum tamper detection works cleanly.
            h.admin
                .execute(
                    "UPDATE qm.schema_migrations SET checksum_sha256 = $1 WHERE version = 1",
                    &[&"0".repeat(64)],
                )
                .await
                .map_err(|e| e.to_string())?;
            let tamper_err = h
                .writer
                .migrate()
                .await
                .expect_err("checksum mismatch must fail");
            check(
                matches!(
                    tamper_err,
                    StoreError::MigrationChecksumMismatch { version: 1, .. }
                ),
                format!("expected MigrationChecksumMismatch, got {tamper_err:?}"),
            )?;

            // Restore clean schema before running the real legacy import.
            h.admin
                .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
                .await
                .map_err(|e| e.to_string())?;
            h.writer.migrate().await.map_err(|e| e.to_string())?;

            // 3. Full read-only import of the real quartermaster_phase0 clone.
            let report = h
                .writer
                .import_from_legacy(&h.legacy_cfg)
                .await
                .map_err(|e| e.to_string())?;
            check(
                report.tasks == 2918,
                format!("imported tasks = {}, want 2918", report.tasks),
            )?;
            check(
                report.closed_verdicts == 2884,
                format!("closed_verdicts = {}, want 2884", report.closed_verdicts),
            )?;
            check(
                report.paused_to_holds == 3,
                format!("paused_to_holds = {}, want 3", report.paused_to_holds),
            )?;
            check(
                report.deferred_to_holds == 2,
                format!("deferred_to_holds = {}, want 2", report.deferred_to_holds),
            )?;
            check(
                report.explicit_holds == 1,
                format!("explicit_holds = {}, want 1", report.explicit_holds),
            )?;
            check(
                report.notes == 60376,
                format!("notes = {}, want 60376", report.notes),
            )?;
            check(
                report.leases == 1,
                format!("leases = {}, want 1", report.leases),
            )?;
            check(
                report.decisions == 234,
                format!("decisions = {}, want 234", report.decisions),
            )?;
            check(
                report.review_loops == 220,
                format!("review_loops = {}, want 220", report.review_loops),
            )?;
            check(
                report.review_rounds == 419,
                format!("review_rounds = {}, want 419", report.review_rounds),
            )?;
            check(
                report.schedule_runs == 5,
                format!("schedule_runs = {}, want 5", report.schedule_runs),
            )?;

            // Zero parent-child rows imported into qm.task_dependencies.
            let pc_count: i64 = h
                .admin
                .query_one(
                    "SELECT COUNT(*) FROM qm.task_dependencies WHERE dep_type = 'parent-child'",
                    &[],
                )
                .await
                .map_err(|e| e.to_string())?
                .get(0);
            check(pc_count == 0, format!("found {pc_count} parent-child deps"))?;

            // Second import into non-empty target is refused.
            let dup_err = h
                .writer
                .import_from_legacy(&h.legacy_cfg)
                .await
                .expect_err("second import must be refused");
            check(
                matches!(dup_err, StoreError::Conflict(_)),
                format!("expected Conflict on double import, got {dup_err:?}"),
            )?;

            Ok(())
        }
    );
}

#[tokio::test]
async fn writer_connection_separation_and_live_guard() {
    run_fresh!("writer_connection_separation_and_live_guard", |h| {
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

        // Verify legacy tables (`journal_entries`, `resource_lease_events`) do NOT exist in v1.
        let legacy_tbl: Option<String> = h
            .admin
            .query_one("SELECT to_regclass('qm.journal_entries')::text", &[])
            .await
            .map_err(|e| e.to_string())?
            .get(0);
        check(
            legacy_tbl.is_none(),
            format!("qm.journal_entries should not exist: {legacy_tbl:?}"),
        )?;
        Ok(())
    });
}

#[tokio::test]
async fn create_flat_ids_repo_inheritance_parent_and_collision_retry() {
    run_fresh!(
        "create_flat_ids_repo_inheritance_parent_and_collision_retry",
        |h| {
            // 1. Flat opaque t-<6 base36> IDs with first-class repo column (no redundant repo: label).
            let parent = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Parent task".to_string(),
                    priority: Some(1),
                    repo: Some("backend".to_string()),
                    labels: vec!["next".to_string(), "next".to_string(), " ".to_string()],
                    claimed_by: Some("worker-0".to_string()),
                    actor: "tester".to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                is_flat_task_id(&parent.id),
                format!("expected flat t-<6> id, got {}", parent.id),
            )?;
            check(
                parent.repo.as_deref() == Some("backend"),
                format!("repo = {:?}", parent.repo),
            )?;
            check(
                parent.labels == vec!["next".to_string()],
                format!(
                    "unexpected labels (must not synthesize repo:): {:?}",
                    parent.labels
                ),
            )?;
            check(
                parent.claim.claimed_by == "worker-0"
                    && parent.claim.fencing == 1
                    && parent.claim.claimed_at.is_some(),
                format!("unexpected initial claim: {:?}", parent.claim),
            )?;

            // 2. Child task also gets flat t-<6>, inherits parent's repo when omitted,
            //    sets parent_id, and does NOT create a duplicate parent-child dep row.
            let child = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Child task".to_string(),
                    parent: Some(parent.id.clone()),
                    actor: "tester".to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                is_flat_task_id(&child.id) && child.id != parent.id,
                format!("expected distinct flat id, got {}", child.id),
            )?;
            check(
                child.parent_id.as_deref() == Some(parent.id.as_str()),
                format!("child parent_id = {:?}", child.parent_id),
            )?;
            check(
                child.repo.as_deref() == Some("backend"),
                format!("child did not inherit parent repo: {:?}", child.repo),
            )?;
            check(
                child.dependencies.is_empty(),
                format!(
                    "child should not duplicate parent-child edge: {:?}",
                    child.dependencies
                ),
            )?;

            // 3. Cross-repo child overrides repo while linking parent_id.
            let cross = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Cross-repo child".to_string(),
                    parent: Some(parent.id.clone()),
                    repo: Some("infra".to_string()),
                    actor: "tester".to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                cross.repo.as_deref() == Some("infra")
                    && cross.parent_id.as_deref() == Some(parent.id.as_str()),
                format!("cross child = {:?} {:?}", cross.repo, cross.parent_id),
            )?;

            // 4. Explicit ID works and collides with Conflict.
            let seeded = h
                .writer
                .create_task(&CreateTaskInput {
                    explicit_id: Some("legacy-seed-1".to_string()),
                    title: "Seeded".to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            check(seeded.id == "legacy-seed-1", "explicit id mismatch")?;
            let dup = h
                .writer
                .create_task(&CreateTaskInput {
                    explicit_id: Some("legacy-seed-1".to_string()),
                    title: "Dup".to_string(),
                    ..Default::default()
                })
                .await
                .expect_err("duplicate explicit id must fail");
            check(
                matches!(dup, StoreError::Conflict(_)),
                format!("expected Conflict, got {dup:?}"),
            )?;

            // 5. Savepoint collision retry when generated flat ID collides.
            let fill_seq = Arc::new(Mutex::new((0usize, vec![0u8, 0u8, 1u8])));
            let make_gen = || {
                let state = Arc::clone(&fill_seq);
                move || {
                    let short = short_id_with_rng(|buf| {
                        let mut guard = state.lock().unwrap();
                        let idx = guard.0.min(guard.1.len() - 1);
                        let v = guard.1[idx];
                        guard.0 += 1;
                        buf.fill(v);
                        Ok(())
                    })?;
                    Ok(format!("t-{short}"))
                }
            };
            let col_a = h
                .writer
                .create_task_with_id_gen(
                    &CreateTaskInput {
                        title: "Col A".to_string(),
                        ..Default::default()
                    },
                    make_gen(),
                )
                .await
                .map_err(|e| e.to_string())?;
            let col_b = h
                .writer
                .create_task_with_id_gen(
                    &CreateTaskInput {
                        title: "Col B".to_string(),
                        ..Default::default()
                    },
                    make_gen(),
                )
                .await
                .map_err(|e| e.to_string())?;
            check(
                col_a.id == "t-000000" && col_b.id == "t-111111",
                format!("collision retry ids = {}, {}", col_a.id, col_b.id),
            )?;

            // Verify task.created events landed in canonical qm.events.
            let evs = h
                .reader
                .list_events(0, Some("task"), Some(&parent.id), 10)
                .await
                .map_err(|e| e.to_string())?;
            check(
                evs.len() == 1 && evs[0].kind == "task.created" && evs[0].actor == "tester",
                format!("unexpected parent events: {evs:?}"),
            )?;

            Ok(())
        }
    );
}

#[tokio::test]
async fn notes_status_fenced_claims_labels_deps_and_close_verdict_check() {
    run_fresh!(
        "notes_status_fenced_claims_labels_deps_and_close_verdict_check",
        |h| {
            let secret = "PRIVATE-NOTE-SECRET-99";
            let blocker = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Blocker".to_string(),
                    task_kind: Some(TASK_KIND_REVIEW_HELPER.to_string()),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;

            let task = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Primary task".to_string(),
                    description: "body".to_string(),
                    design: "design".to_string(),
                    acceptance_criteria: "- works".to_string(),
                    blocked_by: vec![blocker.id.clone()],
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;

            // 1. Notes: concurrent appends stay gap-free; events never leak note body prose.
            let n1 = h
                .writer
                .add_note(&task.id, "worker-a", &format!("note 1 {secret}"))
                .await
                .map_err(|e| e.to_string())?;
            check(n1.seq == 1, format!("n1 seq = {}", n1.seq))?;
            check(
                matches!(
                    h.writer.add_note(&task.id, "worker-a", "   ").await,
                    Err(StoreError::Domain(DomainError::InvalidInput(_)))
                ),
                "blank note must fail",
            )?;

            let mut note_handles = Vec::new();
            for i in 0..8 {
                let w = h.writer.clone();
                let tid = task.id.clone();
                note_handles.push(tokio::spawn(async move {
                    w.add_note(&tid, "w", &format!("concurrent {i}")).await
                }));
            }
            for jh in note_handles {
                jh.await.unwrap().map_err(|e| e.to_string())?;
            }
            let all_notes = h
                .reader
                .list_notes(&task.id)
                .await
                .map_err(|e| e.to_string())?;
            check(
                all_notes.len() == 9,
                format!("note count = {}", all_notes.len()),
            )?;
            for (i, n) in all_notes.iter().enumerate() {
                check(n.seq == (i as i32) + 1, "non-contiguous note seq")?;
            }

            let detail = h
                .reader
                .task_detail(&task.id, 3)
                .await
                .map_err(|e| e.to_string())?;
            check(
                detail.total_notes == 9
                    && detail.notes.len() == 3
                    && detail.notes[0].seq == 9
                    && detail.notes[2].seq == 7,
                format!("notes not newest-first: {:?}", detail.notes),
            )?;

            // 2. Status transitions + closed/paused refusals.
            for st in ["in_progress", "blocked", "needs_me", "open"] {
                let upd = h
                    .writer
                    .set_status(&blocker.id, st, "tester")
                    .await
                    .map_err(|e| e.to_string())?;
                check(
                    upd.status == st,
                    format!("status = {}, want {st}", upd.status),
                )?;
            }
            check(
                matches!(
                    h.writer.set_status(&blocker.id, "closed", "tester").await,
                    Err(StoreError::Domain(DomainError::CloseNotSupported))
                ),
                "closed must be refused",
            )?;
            check(
                matches!(
                    h.writer.set_status(&blocker.id, "paused", "tester").await,
                    Err(StoreError::Domain(DomainError::PausedRemoved))
                ),
                "paused must be refused with PausedRemoved",
            )?;

            // 3. Fenced claims: race, idempotent re-claim, TTL expiry takeover, status decoupling, fencing-guarded unclaim.
            let t0 = truncate_to_micros(UNIX_EPOCH + Duration::from_secs(1_800_000_000));
            let mut claim_handles = Vec::new();
            for i in 0..8 {
                let w = h.writer.clone();
                let tid = blocker.id.clone();
                claim_handles.push(tokio::spawn(async move {
                    w.claim_task(&ClaimTaskInput {
                        task_id: tid,
                        actor: format!("racer-{i}"),
                        ttl_seconds: Some(600),
                        now: Some(t0),
                    })
                    .await
                }));
            }
            let mut winners = Vec::new();
            let mut losers = 0usize;
            for jh in claim_handles {
                match jh.await.unwrap() {
                    Ok(t) => winners.push(t),
                    Err(StoreError::AlreadyClaimed(_)) => losers += 1,
                    Err(e) => return Err(format!("unexpected claim race error: {e}")),
                }
            }
            check(
                winners.len() == 1 && losers == 7,
                format!("winners={} losers={}", winners.len(), losers),
            )?;
            let winner = &winners[0];
            check(
                winner.status == "in_progress"
                    && winner.claim.fencing == 1
                    && winner.claim.expires_at.is_some(),
                format!("unexpected winner claim: {:?}", winner.claim),
            )?;

            // Same active holder re-claims: fencing stays 1, TTL extends.
            let t1 = t0 + Duration::from_secs(100);
            let extended = h
                .writer
                .claim_task(&ClaimTaskInput {
                    task_id: blocker.id.clone(),
                    actor: winner.claim.claimed_by.clone(),
                    ttl_seconds: Some(900),
                    now: Some(t1),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                extended.claim.fencing == 1 && extended.claim.expires_at != winner.claim.expires_at,
                format!(
                    "re-claim should keep fencing=1 and extend ttl: {:?}",
                    extended.claim
                ),
            )?;

            // Another actor after expiry (t1 + 900s) takes over and increments fencing -> 2.
            let t_expired = t1 + Duration::from_secs(901);
            let takeover = h
                .writer
                .claim_task(&ClaimTaskInput {
                    task_id: blocker.id.clone(),
                    actor: "new-owner".to_string(),
                    ttl_seconds: None,
                    now: Some(t_expired),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                takeover.claim.claimed_by == "new-owner"
                    && takeover.claim.fencing == 2
                    && takeover.claim.expires_at.is_none(),
                format!("unexpected takeover claim: {:?}", takeover.claim),
            )?;

            // Status decoupling: moving to blocked keeps claim; unclaiming keeps status=blocked & fencing=2!
            let blocked_claimed = h
                .writer
                .set_status(&blocker.id, "blocked", "new-owner")
                .await
                .map_err(|e| e.to_string())?;
            check(
                blocked_claimed.status == "blocked"
                    && blocked_claimed.claim.claimed_by == "new-owner",
                "set_status blocked should preserve claim",
            )?;

            // Wrong fencing on unclaim fails with Conflict.
            let bad_unclaim = h
                .writer
                .unclaim_task(&UnclaimTaskInput {
                    task_id: blocker.id.clone(),
                    actor: "new-owner".to_string(),
                    expected_fencing: Some(1),
                })
                .await
                .expect_err("stale fencing unclaim must fail");
            check(
                matches!(bad_unclaim, StoreError::Conflict(_)),
                format!("expected Conflict, got {bad_unclaim:?}"),
            )?;

            let unclaimed = h
                .writer
                .unclaim_task(&UnclaimTaskInput {
                    task_id: blocker.id.clone(),
                    actor: "new-owner".to_string(),
                    expected_fencing: Some(2),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                unclaimed.status == "blocked"
                    && unclaimed.claim.claimed_by.is_empty()
                    && unclaimed.claim.fencing == 2,
                format!("unclaim on blocked should keep status=blocked & monotonic fencing=2: {unclaimed:?}"),
            )?;

            // Next claim increments fencing 2 -> 3 while keeping status=blocked.
            let reclaimed = h
                .writer
                .claim_task(&ClaimTaskInput {
                    task_id: blocker.id.clone(),
                    actor: "third-owner".to_string(),
                    ttl_seconds: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                reclaimed.status == "blocked" && reclaimed.claim.fencing == 3,
                format!(
                    "reclaim on blocked = {:?} {}",
                    reclaimed.claim, reclaimed.status
                ),
            )?;

            // 4. Labels + Deps (including cycle rejection and parent-child rejection).
            let lbls = h
                .writer
                .set_labels(
                    &task.id,
                    &["urgent".to_string(), "p1".to_string()],
                    true,
                    "tester",
                )
                .await
                .map_err(|e| e.to_string())?;
            check(
                lbls == vec!["p1".to_string(), "urgent".to_string()],
                format!("labels={lbls:?}"),
            )?;
            let lbls2 = h
                .writer
                .set_label(&task.id, "p1", false, "tester")
                .await
                .map_err(|e| e.to_string())?;
            check(
                lbls2 == vec!["urgent".to_string()],
                format!("labels2={lbls2:?}"),
            )?;

            // parent-child dep rejected
            let pc_err = h
                .writer
                .add_dep(&task.id, &blocker.id, Some("parent-child"), "tester")
                .await
                .expect_err("parent-child dep must be rejected");
            check(
                matches!(pc_err, StoreError::Domain(DomainError::InvalidInput(_))),
                format!("unexpected parent-child err: {pc_err:?}"),
            )?;

            // Cycle detection on blocks: task -> blocker already exists, so blocker -> task must fail.
            let cycle_err = h
                .writer
                .add_dep(&blocker.id, &task.id, Some(DEP_BLOCKS), "tester")
                .await
                .expect_err("blocks cycle must fail");
            check(
                matches!(cycle_err, StoreError::Conflict(_)),
                format!("expected Conflict for cycle, got {cycle_err:?}"),
            )?;

            // Related, discovered-from, and external deps succeed.
            h.writer
                .add_dep(&blocker.id, &task.id, Some(DEP_RELATED), "tester")
                .await
                .map_err(|e| e.to_string())?;
            h.writer
                .add_dep(
                    &blocker.id,
                    "external:linear:INF-999",
                    Some(DEP_DISCOVERED_FROM),
                    "tester",
                )
                .await
                .map_err(|e| e.to_string())?;
            h.writer
                .remove_dep(&blocker.id, "external:linear:INF-999", None, "tester")
                .await
                .map_err(|e| e.to_string())?;

            // 5. Structural close proof DB CHECK constraint rejects closing without close_verdict_id.
            let raw_close = h
                .admin
                .execute(
                    "UPDATE qm.tasks SET status = 'closed', closed_at = now() WHERE id = $1",
                    &[&blocker.id],
                )
                .await;
            check(
                raw_close.is_err(),
                "Postgres CHECK constraint must reject closing without close_verdict_id",
            )?;

            // 6. Verify canonical qm.events captured every mutation without leaking secret note prose.
            let all_events = h
                .reader
                .list_events(0, Some("task"), None, 100)
                .await
                .map_err(|e| e.to_string())?;
            let kinds: HashSet<&str> = all_events.iter().map(|e| e.kind.as_str()).collect();
            for expected_kind in [
                "task.created",
                "task.note_added",
                "task.status_changed",
                "task.claimed",
                "task.unclaimed",
                "task.label_added",
                "task.label_removed",
                "task.dep_added",
                "task.dep_removed",
            ] {
                check(
                    kinds.contains(expected_kind),
                    format!("missing event kind {expected_kind} in {kinds:?}"),
                )?;
            }
            for ev in &all_events {
                let raw = serde_json::to_string(ev).unwrap();
                check(
                    !raw.contains(secret),
                    format!("event leaked private note text: {raw}"),
                )?;
            }

            Ok(())
        }
    );
}

#[tokio::test]
async fn unified_holds_and_ready_tasks_view() {
    run_fresh!("unified_holds_and_ready_tasks_view", |h| {
        let task = h
            .writer
            .create_task(&CreateTaskInput {
                title: "Holdable task".to_string(),
                ..Default::default()
            })
            .await
            .map_err(|e| e.to_string())?;

        // Initially ready.
        let ready0 = h
            .reader
            .list_ready_tasks(50)
            .await
            .map_err(|e| e.to_string())?;
        check(
            ready0.iter().any(|t| t.id == task.id),
            "open unheld task must appear in ready_tasks",
        )?;

        // Indefinite hold hides task from ready_tasks.
        let hold1 = h
            .writer
            .set_hold(&SetHoldInput {
                task_id: task.id.clone(),
                reason: "waiting on release window".to_string(),
                by_actor: "tj".to_string(),
                until: None,
                now: None,
            })
            .await
            .map_err(|e| e.to_string())?;
        check(
            hold1.reason == "waiting on release window" && hold1.until.is_none(),
            format!("hold1 = {hold1:?}"),
        )?;
        let ready1 = h
            .reader
            .list_ready_tasks(50)
            .await
            .map_err(|e| e.to_string())?;
        check(
            !ready1.iter().any(|t| t.id == task.id),
            "held task must be excluded from ready_tasks",
        )?;

        // Future timed hold still hides task from ready_tasks.
        let future = SystemTime::now() + Duration::from_secs(3600);
        let hold2 = h
            .writer
            .set_hold(&SetHoldInput {
                task_id: task.id.clone(),
                reason: "deferred 1h".to_string(),
                by_actor: "tj".to_string(),
                until: Some(future),
                now: None,
            })
            .await
            .map_err(|e| e.to_string())?;
        check(hold2.until.is_some(), "expected hold_until")?;
        let ready2 = h
            .reader
            .list_ready_tasks(50)
            .await
            .map_err(|e| e.to_string())?;
        check(
            !ready2.iter().any(|t| t.id == task.id),
            "future-until held task must be excluded from ready_tasks",
        )?;

        // Expired timed hold automatically re-exposes task in ready_tasks.
        let past = SystemTime::now() - Duration::from_secs(60);
        h.writer
            .set_hold(&SetHoldInput {
                task_id: task.id.clone(),
                reason: "expired deferral".to_string(),
                by_actor: "tj".to_string(),
                until: Some(past),
                now: None,
            })
            .await
            .map_err(|e| e.to_string())?;
        let ready3 = h
            .reader
            .list_ready_tasks(50)
            .await
            .map_err(|e| e.to_string())?;
        check(
            ready3.iter().any(|t| t.id == task.id),
            "expired hold_until task must reappear in ready_tasks",
        )?;

        // Clear hold returns true, second clear returns false.
        check(
            h.writer
                .clear_hold(&task.id, "tj")
                .await
                .map_err(|e| e.to_string())?,
            "first clear_hold should return true",
        )?;
        check(
            !h.writer
                .clear_hold(&task.id, "tj")
                .await
                .map_err(|e| e.to_string())?,
            "second clear_hold should return false",
        )?;
        check(
            h.reader
                .get_hold(&task.id)
                .await
                .map_err(|e| e.to_string())?
                .is_none(),
            "hold should be cleared",
        )?;

        let events = h
            .reader
            .list_events(0, Some("task"), Some(&task.id), 20)
            .await
            .map_err(|e| e.to_string())?;
        check(
            events.iter().any(|e| e.kind == "task.held")
                && events.iter().any(|e| e.kind == "task.hold_cleared"),
            format!("missing hold events: {events:?}"),
        )?;

        Ok(())
    });
}

#[tokio::test]
async fn relational_leases_fencing_expiry_superseded_and_versioned_idempotency() {
    run_fresh!(
        "relational_leases_fencing_expiry_superseded_and_versioned_idempotency",
        |h| {
            let res = "iac:v1-stack";
            let t0 = truncate_to_micros(UNIX_EPOCH + Duration::from_secs(1_800_000_000));

            // 1. Concurrent acquire race: 8 tasks -> exactly 1 wins with fencing=1, 7 get LeaseHeld.
            let mut handles = Vec::new();
            for i in 0..8 {
                let w = h.writer.clone();
                handles.push(tokio::spawn(async move {
                    w.acquire_lease(&LeaseAcquireInput {
                        resource: res.to_string(),
                        task_id: format!("t-race0{i}"),
                        ttl_seconds: Some(300),
                        purpose: Some("terraform apply".to_string()),
                        key: None,
                        actor: format!("worker-{i}"),
                        now: Some(t0),
                    })
                    .await
                }));
            }
            let mut acquired = Vec::new();
            let mut held_errs = 0usize;
            for jh in handles {
                match jh.await.unwrap() {
                    Ok(r) => acquired.push(r),
                    Err(StoreError::LeaseHeld(_)) => held_errs += 1,
                    Err(e) => return Err(format!("unexpected lease race error: {e}")),
                }
            }
            check(
                acquired.len() == 1 && held_errs == 7,
                format!("acquired={} held_errs={}", acquired.len(), held_errs),
            )?;
            let first = &acquired[0];
            check(
                first.outcome == "acquired"
                    && is_valid_lease_id(&first.lease.lease_id)
                    && first.lease.fencing == 1
                    && first.lease.state == LEASE_STATE_HELD,
                format!("unexpected first acquire: {first:?}"),
            )?;

            // 2. Idempotent re-acquire by same holder returns already_held without bumping fencing.
            let again = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res.to_string(),
                    task_id: first.lease.holder_task_id.clone(),
                    ttl_seconds: Some(300),
                    purpose: Some("terraform apply".to_string()),
                    key: Some("idem-key-1".to_string()),
                    actor: "worker".to_string(),
                    now: Some(t0 + Duration::from_secs(10)),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                again.outcome == "already_held" && again.lease.fencing == 1 && !again.deduped,
                format!("unexpected already_held: {again:?}"),
            )?;

            // Replay same idempotency key with same params -> deduped=true.
            let replay = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res.to_string(),
                    task_id: first.lease.holder_task_id.clone(),
                    ttl_seconds: Some(300),
                    purpose: Some("terraform apply".to_string()),
                    key: Some("idem-key-1".to_string()),
                    actor: "worker".to_string(),
                    now: Some(t0 + Duration::from_secs(20)),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                replay.deduped && replay.lease.lease_id == first.lease.lease_id,
                format!("expected deduped replay, got {replay:?}"),
            )?;

            // Replay same idempotency key with different TTL -> KeyConflict.
            let conflict = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res.to_string(),
                    task_id: first.lease.holder_task_id.clone(),
                    ttl_seconds: Some(600),
                    purpose: Some("terraform apply".to_string()),
                    key: Some("idem-key-1".to_string()),
                    actor: "worker".to_string(),
                    now: Some(t0 + Duration::from_secs(20)),
                })
                .await
                .expect_err("different params with same idempotency key must conflict");
            check(
                matches!(conflict, StoreError::KeyConflict { .. }),
                format!("expected KeyConflict, got {conflict:?}"),
            )?;

            // 3. Renew preserves fencing=1 and extends expires_at; wrong holder -> NotAuthorized.
            let wrong_renew = h
                .writer
                .renew_lease(&LeaseRenewInput {
                    lease_id: first.lease.lease_id.clone(),
                    task_id: "t-intruder".to_string(),
                    ttl_seconds: Some(600),
                    actor: "intruder".to_string(),
                    now: Some(t0 + Duration::from_secs(60)),
                })
                .await
                .expect_err("wrong holder renew must fail");
            check(
                matches!(wrong_renew, StoreError::NotAuthorized(_)),
                format!("expected NotAuthorized, got {wrong_renew:?}"),
            )?;

            let renewed = h
                .writer
                .renew_lease(&LeaseRenewInput {
                    lease_id: first.lease.lease_id.clone(),
                    task_id: first.lease.holder_task_id.clone(),
                    ttl_seconds: Some(600),
                    actor: "worker".to_string(),
                    now: Some(t0 + Duration::from_secs(60)),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                renewed.outcome == "renewed"
                    && renewed.lease.fencing == 1
                    && renewed.lease.ttl_seconds == 600
                    && renewed.lease.renewed_at.is_some(),
                format!("unexpected renew: {renewed:?}"),
            )?;

            // 4. Lazy TTL expiry on renew commits expired state + lease.expired event before returning LeaseNotFound.
            let t_exp = t0 + Duration::from_secs(700);
            let exp_err = h
                .writer
                .renew_lease(&LeaseRenewInput {
                    lease_id: first.lease.lease_id.clone(),
                    task_id: first.lease.holder_task_id.clone(),
                    ttl_seconds: None,
                    actor: "worker".to_string(),
                    now: Some(t_exp),
                })
                .await
                .expect_err("expired renew must fail");
            check(
                matches!(exp_err, StoreError::LeaseNotFound(_)),
                format!("expected LeaseNotFound on expiry, got {exp_err:?}"),
            )?;
            let shown_expired = h.reader.show_lease(res).await.map_err(|e| e.to_string())?;
            check(
                shown_expired.state == LEASE_STATE_EXPIRED
                    && shown_expired.end_reason == LEASE_END_TTL,
                format!("lazy expiry must commit expired state: {shown_expired:?}"),
            )?;

            // 5. Re-acquire by a new holder increments fencing 1 -> 2.
            let second = h
                .writer
                .acquire_lease(&LeaseAcquireInput {
                    resource: res.to_string(),
                    task_id: "t-second".to_string(),
                    ttl_seconds: Some(300),
                    purpose: Some("stage 2".to_string()),
                    key: None,
                    actor: "worker-2".to_string(),
                    now: Some(t_exp + Duration::from_secs(10)),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                second.outcome == "acquired" && second.lease.fencing == 2,
                format!("expected fencing 2, got {second:?}"),
            )?;

            // 6. Superseded release of first lease_id looks up qm.events: original holder -> already_ended; wrong holder -> NotAuthorized.
            let sup_wrong = h
                .writer
                .release_lease(&LeaseReleaseInput {
                    lease_id: first.lease.lease_id.clone(),
                    task_id: "t-wrong".to_string(),
                    actor: "wrong".to_string(),
                    now: Some(t_exp + Duration::from_secs(20)),
                })
                .await
                .expect_err("wrong holder superseded release must fail");
            check(
                matches!(sup_wrong, StoreError::NotAuthorized(_)),
                format!("expected NotAuthorized, got {sup_wrong:?}"),
            )?;

            let sup_ok = h
                .writer
                .release_lease(&LeaseReleaseInput {
                    lease_id: first.lease.lease_id.clone(),
                    task_id: first.lease.holder_task_id.clone(),
                    actor: "worker".to_string(),
                    now: Some(t_exp + Duration::from_secs(20)),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                sup_ok.outcome == "already_ended" && sup_ok.lease.lease_id == first.lease.lease_id,
                format!("unexpected superseded release: {sup_ok:?}"),
            )?;

            // 7. Release second lease -> released; second release -> already_ended.
            let rel1 = h
                .writer
                .release_lease(&LeaseReleaseInput {
                    lease_id: second.lease.lease_id.clone(),
                    task_id: "t-second".to_string(),
                    actor: "worker-2".to_string(),
                    now: Some(t_exp + Duration::from_secs(30)),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                rel1.outcome == "released"
                    && rel1.lease.state == LEASE_STATE_RELEASED
                    && rel1.lease.end_reason == LEASE_END_RELEASED,
                format!("unexpected release: {rel1:?}"),
            )?;
            let rel2 = h
                .writer
                .release_lease(&LeaseReleaseInput {
                    lease_id: second.lease.lease_id.clone(),
                    task_id: "t-second".to_string(),
                    actor: "worker-2".to_string(),
                    now: Some(t_exp + Duration::from_secs(40)),
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                rel2.outcome == "already_ended",
                format!("expected already_ended on repeat release: {rel2:?}"),
            )?;

            // Verify all lease audit events landed in single canonical qm.events stream.
            let lease_events = h
                .reader
                .list_events(0, Some("lease"), Some(res), 50)
                .await
                .map_err(|e| e.to_string())?;
            let kinds: Vec<&str> = lease_events.iter().map(|e| e.kind.as_str()).collect();
            check(
                kinds
                    == vec![
                        "lease.acquired",
                        "lease.renewed",
                        "lease.expired",
                        "lease.acquired",
                        "lease.released",
                    ],
                format!("unexpected lease event sequence: {kinds:?}"),
            )?;

            Ok(())
        }
    );
}
