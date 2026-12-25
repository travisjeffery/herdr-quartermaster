use std::collections::{HashMap, HashSet};
use std::time::{Duration, SystemTime};

use qm_core::{
    is_valid_lease_id, is_valid_lease_resource, parse_rfc3339_utc, sha256_hex, truncate_to_micros,
    ImportReport, LEASE_END_RELEASED, LEASE_END_TTL, LEASE_PURPOSE_MAX_CHARS, LEASE_STATE_EXPIRED,
    LEASE_STATE_HELD, LEASE_STATE_RELEASED, LEASE_TTL_DEFAULT_SECS, LEASE_TTL_MAX_SECS,
    LEASE_TTL_MIN_SECS,
};
use serde_json::{json, Value};
use tokio_postgres::{Config as PgConfig, IsolationLevel, NoTls};

use crate::error::StoreError;
use crate::store::ConnectConfig;
use crate::write::{append_event_tx, WriteStore};

const REPO_LABEL_PREFIX: &str = "repo:";
const BATCH_SIZE: usize = 2_000;

/// Performs a one-time read-only import from a legacy Go `qm_core` database
/// into an initialized, empty Rust v1 `qm` store.
///
/// Legacy connections enforce `default_transaction_read_only=on` and read from
/// a single `REPEATABLE READ` snapshot. All target inserts run in a single
/// transaction so an interrupted or failing import leaves no partial state.
pub async fn import_from_legacy(
    target: &WriteStore,
    legacy_cfg: &ConnectConfig,
) -> Result<ImportReport, StoreError> {
    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&legacy_cfg.host);
    pg_cfg.dbname(&legacy_cfg.dbname);
    pg_cfg.user(&legacy_cfg.user);
    pg_cfg.options("-c default_transaction_read_only=on");

    let (mut src_client, src_conn) =
        pg_cfg
            .connect(NoTls)
            .await
            .map_err(|err| StoreError::CannotConnect {
                host: legacy_cfg.host.clone(),
                dbname: legacy_cfg.dbname.clone(),
                user: legacy_cfg.user.clone(),
                detail: err.to_string(),
            })?;
    let src_driver = tokio::spawn(async move {
        let _ = src_conn.await;
    });

    let src_tx = src_client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin read-only legacy import snapshot",
            source,
        })?;

    let mut dst_client = target.get_conn().await?;
    let dst_tx = dst_client
        .transaction()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin target import transaction",
            source,
        })?;

    // Guard against accidental double-import into a non-empty store.
    let existing_count: i64 = dst_tx
        .query_one(
            "SELECT \
                 (SELECT COUNT(*) FROM qm.tasks) + \
                 (SELECT COUNT(*) FROM qm.leases) + \
                 (SELECT COUNT(*) FROM qm.decisions) + \
                 (SELECT COUNT(*) FROM qm.schedule_runs)",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "check target store is empty before import",
            source,
        })?
        .get(0);
    if existing_count > 0 {
        dst_tx.rollback().await.ok();
        src_tx.rollback().await.ok();
        src_driver.abort();
        return Err(StoreError::Conflict(
            "target qm schema is not empty; import is one-time into a fresh initialized store"
                .to_string(),
        ));
    }

    let mut report = ImportReport::default();

    // 1. Read legacy labels first so we can lift the primary `repo:<key>`
    //    label into first-class `qm.tasks.repo` while keeping any secondary
    //    `repo:*` and non-repo labels intact.
    let label_rows = src_tx
        .query(
            "SELECT task_id, label, created_at \
             FROM qm_core.task_labels \
             ORDER BY task_id ASC, label ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read legacy qm_core.task_labels",
            source,
        })?;

    let mut primary_repo_by_task: HashMap<String, String> = HashMap::new();
    let mut kept_labels: Vec<(String, String, SystemTime)> = Vec::with_capacity(label_rows.len());
    for row in label_rows {
        let task_id: String = row.get(0);
        let label: String = row.get(1);
        let created_at: SystemTime = row.get(2);

        if let Some(suffix) = label.strip_prefix(REPO_LABEL_PREFIX) {
            let trimmed = suffix.trim();
            if !trimmed.is_empty() && !primary_repo_by_task.contains_key(&task_id) {
                primary_repo_by_task.insert(task_id, trimmed.to_string());
                continue;
            }
        }
        kept_labels.push((task_id, label, created_at));
    }

    // 2. Read legacy explicit task holds.
    let hold_rows = src_tx
        .query(
            "SELECT task_id, reason, by_actor, created_at FROM qm_core.task_holds",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read legacy qm_core.task_holds",
            source,
        })?;
    let mut legacy_holds: HashMap<String, (String, String, SystemTime)> =
        HashMap::with_capacity(hold_rows.len());
    for row in hold_rows {
        legacy_holds.insert(row.get(0), (row.get(1), row.get(2), row.get(3)));
    }

    // 3. Read legacy tasks, create close_verdicts for closed tasks, and insert
    //    tasks with parent_id = NULL first so arbitrary row order never trips
    //    the self-referential parent_id foreign key.
    let task_rows = src_tx
        .query(
            "SELECT id, title, description, design, acceptance_criteria, status, priority, \
                    issue_type, task_kind, assignee, parent_id, incarnation, defer_until, \
                    close_reason, closed_at, created_at, updated_at \
             FROM qm_core.tasks \
             ORDER BY created_at ASC, id ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read legacy qm_core.tasks",
            source,
        })?;

    let mut imported_task_ids: HashSet<String> = HashSet::with_capacity(task_rows.len());
    let mut parent_links: Vec<(String, String)> = Vec::new();
    let mut used_verdict_ids: HashSet<String> = HashSet::new();

    let insert_verdict_stmt = dst_tx
        .prepare(
            "INSERT INTO qm.close_verdicts \
                 (id, task_id, kind, actor, reason, evidence, verified_at) \
             VALUES ($1, $2, 'legacy_import', 'legacy_import', $3, $4::text::jsonb, $5)",
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "prepare insert qm.close_verdicts",
            source,
        })?;

    let insert_task_stmt = dst_tx
        .prepare(
            "INSERT INTO qm.tasks ( \
                 id, title, description, design, acceptance_criteria, \
                 status, priority, issue_type, task_kind, repo, parent_id, incarnation, \
                 claimed_by, claim_fencing, claimed_at, claim_expires_at, \
                 hold_reason, hold_by, hold_until, held_at, \
                 close_verdict_id, close_reason, closed_at, created_at, updated_at \
             ) VALUES ( \
                 $1, $2, $3, $4, $5, \
                 $6, $7, $8, $9, $10, NULL, $11, \
                 $12, $13, $14, NULL, \
                 $15, $16, $17, $18, \
                 $19, $20, $21, $22, $23 \
             )",
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "prepare insert qm.tasks",
            source,
        })?;

    for row in &task_rows {
        let id: String = row.get(0);
        let raw_title: String = row.get(1);
        let title = if raw_title.is_empty() {
            id.clone()
        } else {
            raw_title
        };
        let description: String = row.get(2);
        let design: String = row.get(3);
        let acceptance_criteria: String = row.get(4);
        let raw_status: String = row.get(5);
        let priority: i32 = row.get(6);
        let raw_issue_type: String = row.get(7);
        let issue_type = if raw_issue_type.is_empty() {
            "task".to_string()
        } else {
            raw_issue_type
        };
        let task_kind: String = row.get(8);
        let raw_assignee: String = row.get(9);
        let parent_id: Option<String> = row.get(10);
        let incarnation: i32 = row.get(11);
        let defer_until: Option<SystemTime> = row.get(12);
        let close_reason: String = row.get(13);
        let raw_closed_at: Option<SystemTime> = row.get(14);
        let created_at: SystemTime = row.get(15);
        let updated_at: SystemTime = row.get(16);

        let repo = primary_repo_by_task.get(&id).cloned();

        let trimmed_assignee = raw_assignee.trim().to_string();
        let (claimed_by, claim_fencing, claimed_at): (String, i64, Option<SystemTime>) =
            if trimmed_assignee.is_empty() {
                (String::new(), 0, None)
            } else {
                (trimmed_assignee, 1, Some(updated_at))
            };

        let mut status = raw_status;
        let mut hold_reason = String::new();
        let mut hold_by = String::new();
        let mut hold_until: Option<SystemTime> = None;
        let mut held_at: Option<SystemTime> = None;

        if status == "paused" {
            status = "open".to_string();
            hold_reason = "paused".to_string();
            hold_by = "legacy_import".to_string();
            held_at = Some(updated_at);
            report.paused_to_holds += 1;
        }

        if let Some((reason, by_actor, at)) = legacy_holds.get(&id) {
            if !reason.is_empty() {
                hold_reason = reason.clone();
            } else if hold_reason.is_empty() {
                hold_reason = "legacy hold".to_string();
            }
            hold_by = by_actor.clone();
            held_at = Some(*at);
            report.explicit_holds += 1;
        }

        if status != "closed" {
            if let Some(until) = defer_until {
                hold_until = Some(until);
                if held_at.is_none() {
                    held_at = Some(updated_at);
                    if hold_reason.is_empty() {
                        hold_reason = "deferred".to_string();
                    }
                    if hold_by.is_empty() {
                        hold_by = "legacy_import".to_string();
                    }
                }
                report.deferred_to_holds += 1;
            }
        }

        let (close_verdict_id, closed_at): (Option<String>, Option<SystemTime>) =
            if status == "closed" {
                let verdict_id = deterministic_verdict_id(&id, &mut used_verdict_ids);
                let verified_at = raw_closed_at.unwrap_or(updated_at);
                let evidence = json!({
                    "source": "qm_core.tasks",
                    "legacy_task_id": id,
                })
                .to_string();
                dst_tx
                    .execute(
                        &insert_verdict_stmt,
                        &[&verdict_id, &id, &close_reason, &evidence, &verified_at],
                    )
                    .await
                    .map_err(|source| StoreError::Query {
                        context: "insert imported close_verdict",
                        source,
                    })?;
                report.closed_verdicts += 1;
                (Some(verdict_id), Some(verified_at))
            } else {
                (None, None)
            };

        dst_tx
            .execute(
                &insert_task_stmt,
                &[
                    &id,
                    &title,
                    &description,
                    &design,
                    &acceptance_criteria,
                    &status,
                    &priority,
                    &issue_type,
                    &task_kind,
                    &repo,
                    &incarnation,
                    &claimed_by,
                    &claim_fencing,
                    &claimed_at,
                    &hold_reason,
                    &hold_by,
                    &hold_until,
                    &held_at,
                    &close_verdict_id,
                    &close_reason,
                    &closed_at,
                    &created_at,
                    &updated_at,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert imported task",
                source,
            })?;

        imported_task_ids.insert(id.clone());
        if let Some(pid) = parent_id {
            if pid != id {
                parent_links.push((id, pid));
            }
        }
        report.tasks += 1;
    }

    // 4. Link parent_id in pass 2 once every task row exists.
    let link_parent_stmt = dst_tx
        .prepare("UPDATE qm.tasks SET parent_id = $2 WHERE id = $1")
        .await
        .map_err(|source| StoreError::Query {
            context: "prepare parent_id link update",
            source,
        })?;
    for (id, pid) in &parent_links {
        if imported_task_ids.contains(pid) {
            dst_tx
                .execute(&link_parent_stmt, &[id, pid])
                .await
                .map_err(|source| StoreError::Query {
                    context: "link imported task parent_id",
                    source,
                })?;
        }
    }

    // 5. Batch-import task_notes via UNNEST for fast bulk loading (~60k rows).
    let note_rows = src_tx
        .query(
            "SELECT task_id, seq, actor, body, created_at \
             FROM qm_core.task_notes \
             ORDER BY task_id ASC, seq ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read legacy qm_core.task_notes",
            source,
        })?;
    for chunk in note_rows.chunks(BATCH_SIZE) {
        let mut task_ids = Vec::with_capacity(chunk.len());
        let mut seqs = Vec::with_capacity(chunk.len());
        let mut actors = Vec::with_capacity(chunk.len());
        let mut bodies = Vec::with_capacity(chunk.len());
        let mut created_ats = Vec::with_capacity(chunk.len());
        for row in chunk {
            task_ids.push(row.get::<_, String>(0));
            seqs.push(row.get::<_, i32>(1));
            actors.push(row.get::<_, String>(2));
            bodies.push(row.get::<_, String>(3));
            created_ats.push(row.get::<_, SystemTime>(4));
        }
        dst_tx
            .execute(
                "INSERT INTO qm.task_notes (task_id, seq, actor, body, created_at) \
                 SELECT * FROM UNNEST($1::text[], $2::int4[], $3::text[], $4::text[], $5::timestamptz[])",
                &[&task_ids, &seqs, &actors, &bodies, &created_ats],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "bulk insert imported task_notes",
                source,
            })?;
        report.notes += chunk.len() as u64;
    }

    // 6. Batch-import remaining task_labels.
    for chunk in kept_labels.chunks(BATCH_SIZE) {
        let mut task_ids = Vec::with_capacity(chunk.len());
        let mut labels = Vec::with_capacity(chunk.len());
        let mut created_ats = Vec::with_capacity(chunk.len());
        for (tid, lbl, at) in chunk {
            task_ids.push(tid.clone());
            labels.push(lbl.clone());
            created_ats.push(*at);
        }
        dst_tx
            .execute(
                "INSERT INTO qm.task_labels (task_id, label, created_at) \
                 SELECT * FROM UNNEST($1::text[], $2::text[], $3::timestamptz[]) \
                 ON CONFLICT (task_id, label) DO NOTHING",
                &[&task_ids, &labels, &created_ats],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "bulk insert imported task_labels",
                source,
            })?;
        report.labels += chunk.len() as u64;
    }

    // 7. Import task_dependencies (dropping redundant `parent-child` edges).
    let dep_rows = src_tx
        .query(
            "SELECT task_id, depends_on_task_id, depends_on_external, dep_type, created_at \
             FROM qm_core.task_dependencies \
             WHERE dep_type <> 'parent-child' \
             ORDER BY id ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read legacy qm_core.task_dependencies",
            source,
        })?;
    let insert_dep_stmt = dst_tx
        .prepare(
            "INSERT INTO qm.task_dependencies \
                 (task_id, depends_on_task_id, depends_on_external, dep_type, created_at) \
             VALUES ($1, $2, $3, $4, $5) \
             ON CONFLICT DO NOTHING",
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "prepare insert qm.task_dependencies",
            source,
        })?;
    for row in dep_rows {
        let task_id: String = row.get(0);
        let depends_on_task_id: Option<String> = row.get(1);
        let depends_on_external: Option<String> = row.get(2);
        let dep_type: String = row.get(3);
        let created_at: SystemTime = row.get(4);
        dst_tx
            .execute(
                &insert_dep_stmt,
                &[
                    &task_id,
                    &depends_on_task_id,
                    &depends_on_external,
                    &dep_type,
                    &created_at,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert imported task dependency",
                source,
            })?;
        report.dependencies += 1;
    }

    // 8. Import resource_leases -> pure relational qm.leases (decoding
    //    decoding the pre-B2 legacy holder key or the post-B2 `holder.task` key at the import boundary).
    let lease_rows = src_tx
        .query(
            "SELECT resource, lease_id, holder_task_id, fencing, state, \
                    expires_at, lease_json::text, updated_at \
             FROM qm_core.resource_leases \
             ORDER BY resource ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read legacy qm_core.resource_leases",
            source,
        })?;
    for row in lease_rows {
        let resource: String = row.get(0);
        if !is_valid_lease_resource(&resource) {
            continue;
        }
        let col_lease_id: String = row.get(1);
        let col_holder: Option<String> = row.get(2);
        let col_fencing: i64 = row.get(3);
        let col_state: String = row.get(4);
        let col_expires_at: Option<SystemTime> = row.get(5);
        let raw_json: Option<String> = row.get(6);
        let updated_at: SystemTime = row.get(7);

        let parsed: Value = raw_json
            .as_deref()
            .and_then(|s| serde_json::from_str(s).ok())
            .unwrap_or(Value::Null);

        let lease_id = if is_valid_lease_id(&col_lease_id) {
            col_lease_id
        } else if let Some(id) = parsed.get("id").and_then(Value::as_str) {
            if is_valid_lease_id(id) {
                id.to_string()
            } else {
                deterministic_prefixed_id("lse", &resource)
            }
        } else {
            deterministic_prefixed_id("lse", &resource)
        };

        let holder_task_id = col_holder
            .filter(|s| !s.trim().is_empty())
            .or_else(|| {
                parsed
                    .get("holder")
                    .and_then(|h| h.get("task").or_else(|| h.get("bead")))
                    .and_then(Value::as_str)
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .map(ToString::to_string)
            })
            .unwrap_or_else(|| "legacy-unknown".to_string());

        let fencing = col_fencing.max(1);
        let state = match col_state.as_str() {
            LEASE_STATE_HELD | LEASE_STATE_RELEASED | LEASE_STATE_EXPIRED => col_state,
            _ => LEASE_STATE_RELEASED.to_string(),
        };

        let raw_purpose = parsed
            .get("purpose")
            .and_then(Value::as_str)
            .unwrap_or("")
            .trim();
        let purpose: String = raw_purpose
            .chars()
            .filter(|&c| c != '\0')
            .take(LEASE_PURPOSE_MAX_CHARS)
            .collect();

        let ttl_seconds = parsed
            .get("ttl_seconds")
            .and_then(Value::as_i64)
            .unwrap_or(LEASE_TTL_DEFAULT_SECS)
            .clamp(LEASE_TTL_MIN_SECS, LEASE_TTL_MAX_SECS);

        let acquired_at = json_ts(&parsed, "acquired_at").unwrap_or(updated_at);
        let expires_at = col_expires_at
            .or_else(|| json_ts(&parsed, "expires_at"))
            .unwrap_or_else(|| {
                truncate_to_micros(acquired_at + Duration::from_secs(ttl_seconds as u64))
            });
        let renewed_at = json_ts(&parsed, "renewed_at");
        let ended_at = if state == LEASE_STATE_HELD {
            None
        } else {
            Some(json_ts(&parsed, "ended_at").unwrap_or(updated_at))
        };
        let end_reason = if state == LEASE_STATE_HELD {
            String::new()
        } else {
            parsed
                .get("end_reason")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
                .unwrap_or_else(|| {
                    if state == LEASE_STATE_EXPIRED {
                        LEASE_END_TTL.to_string()
                    } else {
                        LEASE_END_RELEASED.to_string()
                    }
                })
        };
        let actor = parsed
            .get("by")
            .and_then(|b| b.get("name"))
            .and_then(Value::as_str)
            .unwrap_or("legacy_import")
            .to_string();

        dst_tx
            .execute(
                "INSERT INTO qm.leases ( \
                     resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                     acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at \
                 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)",
                &[
                    &resource,
                    &lease_id,
                    &holder_task_id,
                    &fencing,
                    &state,
                    &purpose,
                    &ttl_seconds,
                    &acquired_at,
                    &expires_at,
                    &renewed_at,
                    &ended_at,
                    &end_reason,
                    &actor,
                    &updated_at,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert imported lease",
                source,
            })?;
        report.leases += 1;
    }

    // 9. Import decisions (folding in question_cards fallback question).
    let dec_rows = src_tx
        .query(
            "SELECT d.id, d.kind, d.task_id, d.subject, d.class, d.state, \
                    COALESCE(NULLIF(d.question, ''), qc.question, '') AS question, \
                    d.answer, d.answered_by, d.via, d.opened_at, d.resolved_at, \
                    d.deadline_fired_at, d.deadline_outcome, \
                    d.deadline_canceled_at, d.deadline_canceled_by \
             FROM qm_core.decisions d \
             LEFT JOIN qm_core.question_cards qc ON qc.task_id = d.task_id \
             ORDER BY d.opened_at ASC, d.id ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read legacy qm_core.decisions",
            source,
        })?;
    let insert_dec_stmt = dst_tx
        .prepare(
            "INSERT INTO qm.decisions ( \
                 id, kind, task_id, subject, class, state, question, answer, \
                 answered_by, via, opened_at, resolved_at, \
                 deadline_fired_at, deadline_outcome, deadline_canceled_at, deadline_canceled_by \
             ) VALUES ( \
                 $1, $2, $3, $4, $5, $6, $7, $8, \
                 $9, $10, $11, $12, $13, $14, $15, $16 \
             )",
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "prepare insert qm.decisions",
            source,
        })?;
    for row in dec_rows {
        let id: String = row.get(0);
        let kind: String = row.get(1);
        let task_id: Option<String> = row.get(2);
        let subject: String = row.get(3);
        let class: i32 = row.get(4);
        let state: String = row.get(5);
        let raw_question: String = row.get(6);
        let question: String = raw_question.chars().take(2000).collect();
        let answer: String = row.get(7);
        let answered_by: String = row.get(8);
        let via: String = row.get(9);
        let opened_at: SystemTime = row.get(10);
        let resolved_at: Option<SystemTime> = row.get(11);
        let deadline_fired_at: Option<SystemTime> = row.get(12);
        let deadline_outcome: String = row.get(13);
        let deadline_canceled_at: Option<SystemTime> = row.get(14);
        let deadline_canceled_by: String = row.get(15);

        dst_tx
            .execute(
                &insert_dec_stmt,
                &[
                    &id,
                    &kind,
                    &task_id,
                    &subject,
                    &class,
                    &state,
                    &question,
                    &answer,
                    &answered_by,
                    &via,
                    &opened_at,
                    &resolved_at,
                    &deadline_fired_at,
                    &deadline_outcome,
                    &deadline_canceled_at,
                    &deadline_canceled_by,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert imported decision",
                source,
            })?;
        report.decisions += 1;
    }

    // 10. Import review_loops and review_rounds.
    let loop_rows = src_tx
        .query(
            "SELECT task_id, reviewer_task_id, reviewer_role, reviewer_spawned, \
                    spawned_reviewers, pending_resolve_tasks, max_rounds, state, \
                    current_round, last_head_sha, passed_head_sha, notified_head_sha, \
                    skipped_head_sha, skipped_gate, escalated_at, escalated_why, updated_at \
             FROM qm_core.review_loops \
             ORDER BY task_id ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read legacy qm_core.review_loops",
            source,
        })?;
    let insert_loop_stmt = dst_tx
        .prepare(
            "INSERT INTO qm.review_loops ( \
                 task_id, reviewer_task_id, reviewer_role, reviewer_spawned, \
                 spawned_reviewers, pending_resolve_tasks, max_rounds, state, \
                 current_round, last_head_sha, passed_head_sha, notified_head_sha, \
                 skipped_head_sha, skipped_gate, escalated_at, escalated_why, \
                 escalation_reason, updated_at \
             ) VALUES ( \
                 $1, $2, $3, $4, $5, $6, $7, $8, \
                 $9, $10, $11, $12, $13, $14, $15, $16, $17, $18 \
             )",
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "prepare insert qm.review_loops",
            source,
        })?;
    for row in loop_rows {
        let task_id: String = row.get(0);
        let reviewer_task_id: Option<String> = row.get(1);
        let reviewer_role: String = row.get(2);
        let reviewer_spawned: bool = row.get(3);
        let spawned_reviewers: Vec<String> = row.get(4);
        let pending_resolve_tasks: Vec<String> = row.get(5);
        let max_rounds: i32 = row.get(6);
        let state: String = row.get(7);
        let current_round: i32 = row.get(8);
        let last_head_sha: String = row.get(9);
        let passed_head_sha: String = row.get(10);
        let notified_head_sha: String = row.get(11);
        let skipped_head_sha: String = row.get(12);
        let skipped_gate: String = row.get(13);
        let escalated_at: Option<SystemTime> = row.get(14);
        let escalated_why: String = row.get(15);
        let updated_at: SystemTime = row.get(16);
        let parsed_state = qm_core::ReviewLoopStatus::parse(&state)
            .unwrap_or(qm_core::ReviewLoopStatus::Uninitialized);
        let escalation_reason =
            qm_core::EscalationReason::infer_from_legacy_why(parsed_state, &escalated_why)
                .map(qm_core::EscalationReason::as_str)
                .unwrap_or("");

        dst_tx
            .execute(
                &insert_loop_stmt,
                &[
                    &task_id,
                    &reviewer_task_id,
                    &reviewer_role,
                    &reviewer_spawned,
                    &spawned_reviewers,
                    &pending_resolve_tasks,
                    &max_rounds,
                    &state,
                    &current_round,
                    &last_head_sha,
                    &passed_head_sha,
                    &notified_head_sha,
                    &skipped_head_sha,
                    &skipped_gate,
                    &escalated_at,
                    &escalated_why,
                    &escalation_reason,
                    &updated_at,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert imported review_loop",
                source,
            })?;
        report.review_loops += 1;
    }

    let round_rows = src_tx
        .query(
            "SELECT task_id, round, head_sha, pr_url, reviewer_task_id, reviewer_role, \
                    matched_security_paths, requested_at, requested_by, verdict, summary, \
                    findings_json::text, later_items, verdict_at, verdict_by, routed_at, route_result \
             FROM qm_core.review_rounds \
             ORDER BY task_id ASC, round ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read legacy qm_core.review_rounds",
            source,
        })?;
    let insert_round_stmt = dst_tx
        .prepare(
            "INSERT INTO qm.review_rounds ( \
                 task_id, round, head_sha, pr_url, reviewer_task_id, reviewer_role, \
                 matched_security_paths, requested_at, requested_by, verdict, summary, \
                 findings_json, later_items, verdict_at, verdict_by, routed_at, route_result \
             ) VALUES ( \
                 $1, $2, $3, $4, $5, $6, \
                 $7, $8, $9, $10, $11, \
                 $12::text::jsonb, $13, $14, $15, $16, $17 \
             )",
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "prepare insert qm.review_rounds",
            source,
        })?;
    for row in round_rows {
        let task_id: String = row.get(0);
        let round: i32 = row.get(1);
        let head_sha: String = row.get(2);
        let pr_url: String = row.get(3);
        let reviewer_task_id: String = row.get(4);
        let reviewer_role: String = row.get(5);
        let matched_security_paths: Vec<String> = row.get(6);
        let requested_at: SystemTime = row.get(7);
        let requested_by: String = row.get(8);
        let verdict: String = row.get(9);
        let summary: String = row.get(10);
        let findings_json: String = row.get(11);
        let later_items: Vec<String> = row.get(12);
        let verdict_at: Option<SystemTime> = row.get(13);
        let verdict_by: String = row.get(14);
        let routed_at: Option<SystemTime> = row.get(15);
        let route_result: String = row.get(16);

        dst_tx
            .execute(
                &insert_round_stmt,
                &[
                    &task_id,
                    &round,
                    &head_sha,
                    &pr_url,
                    &reviewer_task_id,
                    &reviewer_role,
                    &matched_security_paths,
                    &requested_at,
                    &requested_by,
                    &verdict,
                    &summary,
                    &findings_json,
                    &later_items,
                    &verdict_at,
                    &verdict_by,
                    &routed_at,
                    &route_result,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert imported review_round",
                source,
            })?;
        report.review_rounds += 1;
    }

    // 11. Import schedule_runs.
    let sched_rows = src_tx
        .query(
            "SELECT name, last_eval_at, last_outcome, last_task_id, state_json::text, updated_at \
             FROM qm_core.schedule_runs \
             ORDER BY name ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read legacy qm_core.schedule_runs",
            source,
        })?;
    for row in sched_rows {
        let name: String = row.get(0);
        let last_eval_at: Option<SystemTime> = row.get(1);
        let last_outcome: String = row.get(2);
        let last_task_id: Option<String> = row.get(3);
        let state_json: String = row.get(4);
        let updated_at: SystemTime = row.get(5);

        dst_tx
            .execute(
                "INSERT INTO qm.schedule_runs \
                     (name, last_eval_at, last_outcome, last_task_id, state_json, updated_at) \
                 VALUES ($1, $2, $3, $4, $5::text::jsonb, $6)",
                &[
                    &name,
                    &last_eval_at,
                    &last_outcome,
                    &last_task_id,
                    &state_json,
                    &updated_at,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert imported schedule_run",
                source,
            })?;
        report.schedule_runs += 1;
    }

    // 12. Append a single `store.imported` event summarizing the cutover.
    let summary_payload = serde_json::to_value(&report).unwrap_or_else(|_| json!({}));
    append_event_tx(
        &dst_tx,
        "store.imported",
        "store",
        &legacy_cfg.dbname,
        "legacy_import",
        &summary_payload,
        SystemTime::now(),
    )
    .await?;

    dst_tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit target import transaction",
        source,
    })?;
    src_tx.commit().await.map_err(|source| StoreError::Query {
        context: "finish read-only legacy import snapshot",
        source,
    })?;
    drop(src_client);
    let _ = src_driver.await;

    Ok(report)
}

fn deterministic_verdict_id(task_id: &str, used: &mut HashSet<String>) -> String {
    let mut salt = 0u32;
    loop {
        let input = if salt == 0 {
            format!("qm:legacy_import:verdict:{task_id}")
        } else {
            format!("qm:legacy_import:verdict:{task_id}:{salt}")
        };
        let digest = sha256_hex(input.as_bytes());
        let id = format!("vrd-{}", &digest[..12]);
        if used.insert(id.clone()) {
            return id;
        }
        salt += 1;
    }
}

fn deterministic_prefixed_id(prefix: &str, seed: &str) -> String {
    let digest = sha256_hex(format!("qm:legacy_import:{prefix}:{seed}").as_bytes());
    format!("{prefix}-{}", &digest[..12])
}

fn json_ts(val: &Value, key: &str) -> Option<SystemTime> {
    val.get(key)
        .and_then(Value::as_str)
        .and_then(|raw| parse_rfc3339_utc(raw).ok())
        .map(truncate_to_micros)
}
