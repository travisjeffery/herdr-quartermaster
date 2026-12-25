//! Atomic per-task `<state_dir>/inbox-dirty/<task_id>` sentinel helpers shared
//! by `DispatchService` (clearing stale flags after opening-brief delivery) and
//! `qm-cli` (`msg hook` fast-path steering).

use std::fs;
use std::path::{Path, PathBuf};
use std::time::SystemTime;

use qm_store::{
    default_state_dir, valid_task_id, InboxDirtyLevel, SteerDrainResult, INBOX_DIRTY_DIR_NAME,
};

/// Metadata snapshot of a task's dirty-flag file taken before a DB drain so
/// concurrent message writes arriving mid-drain are never clobbered.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct InboxDirtySnapshot {
    pub level: InboxDirtyLevel,
    pub modified: Option<SystemTime>,
    pub len: u64,
    #[cfg(unix)]
    pub ino: u64,
}

/// Returns `<state_dir>/inbox-dirty/<task_id>` if `task_id` is a safe task ID.
pub fn inbox_dirty_file_path(state_dir: &Path, task_id: &str) -> Option<PathBuf> {
    let trimmed = task_id.trim();
    if !valid_task_id(trimmed) {
        return None;
    }
    Some(state_dir.join(INBOX_DIRTY_DIR_NAME).join(trimmed))
}

/// Reads a task's inbox dirty-flag snapshot without hitting Postgres.
pub fn read_inbox_dirty_snapshot(state_dir: &Path, task_id: &str) -> Option<InboxDirtySnapshot> {
    let path = inbox_dirty_file_path(state_dir, task_id)?;
    let meta = fs::metadata(&path).ok()?;
    let raw = fs::read_to_string(&path).ok()?;
    let level = InboxDirtyLevel::parse(&raw)?;
    #[cfg(unix)]
    let ino = {
        use std::os::unix::fs::MetadataExt;
        meta.ino()
    };
    Some(InboxDirtySnapshot {
        level,
        modified: meta.modified().ok(),
        len: meta.len(),
        #[cfg(unix)]
        ino,
    })
}

/// Atomically arms (or upgrades to `urgent`) `<state_dir>/inbox-dirty/<task_id>`.
/// Best-effort: filesystem errors never fail a durable store write.
pub fn mark_inbox_dirty(state_dir: &Path, task_id: &str, urgent: bool) {
    let Some(path) = inbox_dirty_file_path(state_dir, task_id) else {
        return;
    };
    let Some(dir) = path.parent() else {
        return;
    };
    if fs::create_dir_all(dir).is_err() {
        return;
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(dir, fs::Permissions::from_mode(0o700));
    }
    let existing = read_inbox_dirty_snapshot(state_dir, task_id).map(|s| s.level);
    let incoming = if urgent {
        InboxDirtyLevel::Urgent
    } else {
        InboxDirtyLevel::Normal
    };
    let merged = InboxDirtyLevel::merge(existing, incoming);
    write_inbox_dirty_atomic(dir, &path, merged);
}

/// Best-effort helper using `default_state_dir()` for call sites that do not
/// receive an explicit state directory.
pub fn mark_inbox_dirty_default(task_id: &str, urgent: bool) {
    if let Ok(state_dir) = default_state_dir() {
        mark_inbox_dirty(&state_dir, task_id, urgent);
    }
}

/// Removes a task's dirty-flag file unconditionally (used after dispatch brief delivery).
pub fn clear_inbox_dirty(state_dir: &Path, task_id: &str) {
    if let Some(path) = inbox_dirty_file_path(state_dir, task_id) {
        let _ = fs::remove_file(path);
    }
}

/// Updates or clears the dirty-flag file after a hook drain, refusing to clobber
/// a newer dirty flag written concurrently while the drain transaction ran.
pub fn sync_inbox_dirty_after_drain(
    state_dir: &Path,
    task_id: &str,
    before: Option<&InboxDirtySnapshot>,
    result: &SteerDrainResult,
) {
    let Some(path) = inbox_dirty_file_path(state_dir, task_id) else {
        return;
    };
    if let Some(prev) = before {
        if let Some(current) = read_inbox_dirty_snapshot(state_dir, task_id) {
            if &current != prev {
                // Another writer armed or upgraded the flag mid-drain; leave it intact.
                return;
            }
        }
    }
    if !result.remaining_pending {
        let _ = fs::remove_file(&path);
        return;
    }
    let Some(dir) = path.parent() else {
        return;
    };
    if fs::create_dir_all(dir).is_err() {
        return;
    }
    let next_level = if result.remaining_has_urgent {
        InboxDirtyLevel::Urgent
    } else {
        InboxDirtyLevel::Normal
    };
    write_inbox_dirty_atomic(dir, &path, next_level);
}

fn write_inbox_dirty_atomic(dir: &Path, target: &Path, level: InboxDirtyLevel) {
    let pid = std::process::id();
    let nanos = SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_nanos())
        .unwrap_or(0);
    let tmp = dir.join(format!(".dirty.{pid}.{nanos}.tmp"));
    if fs::write(&tmp, format!("{}\n", level.as_str())).is_err() {
        let _ = fs::remove_file(&tmp);
        return;
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(&tmp, fs::Permissions::from_mode(0o600));
    }
    if fs::rename(&tmp, target).is_err() {
        let _ = fs::remove_file(&tmp);
    }
}
