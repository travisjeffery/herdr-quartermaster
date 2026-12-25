use std::fs;
use std::io::Read;
#[cfg(unix)]
use std::os::unix::process::CommandExt;
use std::path::{Path, PathBuf};
use std::process::{Command, Output, Stdio};
use std::time::{Duration, Instant};

#[cfg(unix)]
extern "C" {
    fn kill(pid: i32, sig: i32) -> i32;
}

use qm_core::{
    branch_for_task, candidate_branch_name, clean_posix_path, is_branch_for_task, require_head_sha,
    sanitize_slug, sanitize_worktree_branch, sha256_hex, truncate_snippet, GitWorktreeState,
    HandoffCheckpoint, WorktreePreserveReason, HANDOFF_MAX_DIFFSTAT_BYTES, HANDOFF_MAX_LIST_ITEMS,
    HANDOFF_MAX_WIP_PATCH_BYTES,
};

use crate::error::HerdrError;

/// Default per-subprocess timeout applied to every `git` command invoked by
/// worktree/branch inspection, preparation, and cleanup.
pub const DEFAULT_GIT_TIMEOUT: Duration = Duration::from_secs(30);

/// Directory-name prefix used for ephemeral detached read-only reviewer
/// worktrees created at an exact `head_sha` (T2.4).
pub const REVIEW_WORKTREE_DIR_PREFIX: &str = ".review-";

/// One entry parsed from `git worktree list --porcelain`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GitWorktree {
    pub path: PathBuf,
    pub head: Option<String>,
    pub branch: Option<String>,
    pub is_bare: bool,
    pub is_detached: bool,
    pub is_prunable: bool,
}

/// Prepared local git worktree for a task dispatch.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WorktreePrep {
    pub path: PathBuf,
    pub branch: String,
    pub reused: bool,
}

/// Read-only inspection of an existing local git checkout/worktree directory.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GitCheckoutInfo {
    pub toplevel: PathBuf,
    pub common_dir: PathBuf,
    pub branch: Option<String>,
    pub is_linked_worktree: bool,
}

/// Inspects `path` (if it exists and lies inside a git checkout/worktree) to
/// resolve its top-level checkout directory, canonical git common directory,
/// current branch (when not detached), and whether it is a linked worktree.
pub fn inspect_git_checkout(path: &Path) -> Option<GitCheckoutInfo> {
    if !path.is_dir() {
        return None;
    }
    let toplevel_raw = run_git(path, &["rev-parse", "--show-toplevel"]).ok()?;
    let toplevel_str = toplevel_raw.trim();
    if toplevel_str.is_empty() {
        return None;
    }
    let toplevel = fs::canonicalize(toplevel_str).unwrap_or_else(|_| PathBuf::from(toplevel_str));

    let common_raw = run_git(&toplevel, &["rev-parse", "--git-common-dir"]).ok()?;
    let common_path = resolve_git_path(&toplevel, common_raw.trim());
    let git_dir_raw = run_git(&toplevel, &["rev-parse", "--git-dir"]).ok()?;
    let git_dir_path = resolve_git_path(&toplevel, git_dir_raw.trim());
    let is_linked_worktree =
        canonical_or_clean_path(&git_dir_path) != canonical_or_clean_path(&common_path);

    let branch = run_git(&toplevel, &["rev-parse", "--abbrev-ref", "HEAD"])
        .ok()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty() && s != "HEAD");

    Some(GitCheckoutInfo {
        toplevel,
        common_dir: common_path,
        branch,
        is_linked_worktree,
    })
}

/// Resolves the canonical git common directory for `repo_path`, if it is a git
/// repository or worktree.
pub fn git_common_dir(repo_path: &Path) -> Option<PathBuf> {
    inspect_git_checkout(repo_path).map(|info| info.common_dir)
}

/// Canonicalizes `path` when possible, otherwise applies lexical POSIX path
/// cleaning so paths can be compared deterministically across symlinks.
pub fn canonical_or_clean_path(path: &Path) -> String {
    canonical_or_clean(path)
}

fn resolve_git_path(base: &Path, raw: &str) -> PathBuf {
    let p = PathBuf::from(raw);
    let joined = if p.is_absolute() { p } else { base.join(p) };
    fs::canonicalize(&joined).unwrap_or(joined)
}

/// Computes `<worktree_root>/<repo_dir_name>/<sanitized_branch>`, matching the
/// desktop's `/data/worktrees/<repo>/<name>` layout.
pub fn worktree_target_path(
    worktree_root: &Path,
    repo_path: &Path,
    branch: &str,
) -> Result<PathBuf, HerdrError> {
    let clean_repo = clean_posix_path(&repo_path.to_string_lossy());
    let repo_name = Path::new(&clean_repo)
        .file_name()
        .and_then(|s| s.to_str())
        .filter(|s| !s.is_empty() && *s != "." && *s != "..")
        .ok_or_else(|| {
            HerdrError::InvalidInput(format!(
                "cannot derive repository directory name from {}",
                repo_path.display()
            ))
        })?;
    Ok(worktree_root
        .join(repo_name)
        .join(sanitize_worktree_branch(branch)))
}

/// Lists git worktrees registered for `repo_path` via `git worktree list --porcelain`.
pub fn list_git_worktrees(repo_path: &Path) -> Result<Vec<GitWorktree>, HerdrError> {
    let out = run_git(repo_path, &["worktree", "list", "--porcelain"])?;
    Ok(parse_worktree_porcelain(&out))
}

/// Parses `git worktree list --porcelain` output into structured entries.
pub fn parse_worktree_porcelain(raw: &str) -> Vec<GitWorktree> {
    let mut entries = Vec::new();
    let mut current: Option<GitWorktree> = None;

    for line in raw.lines() {
        let line = line.trim_end_matches('\r');
        if line.is_empty() {
            if let Some(wt) = current.take() {
                entries.push(wt);
            }
            continue;
        }
        if let Some(path) = line.strip_prefix("worktree ") {
            if let Some(wt) = current.take() {
                entries.push(wt);
            }
            current = Some(GitWorktree {
                path: PathBuf::from(path),
                head: None,
                branch: None,
                is_bare: false,
                is_detached: false,
                is_prunable: false,
            });
            continue;
        }
        if let Some(wt) = current.as_mut() {
            if let Some(head) = line.strip_prefix("HEAD ") {
                wt.head = Some(head.to_string());
            } else if let Some(branch_ref) = line.strip_prefix("branch ") {
                let branch = branch_ref
                    .strip_prefix("refs/heads/")
                    .unwrap_or(branch_ref)
                    .to_string();
                wt.branch = Some(branch);
            } else if line == "bare" {
                wt.is_bare = true;
            } else if line == "detached" {
                wt.is_detached = true;
            } else if line == "prunable" || line.starts_with("prunable ") {
                wt.is_prunable = true;
            }
        }
    }
    if let Some(wt) = current {
        entries.push(wt);
    }
    entries
}

/// Prepares (or reuses) a linked git worktree for `task_id` under
/// `<worktree_root>/<repo_dir>/<sanitized_branch>`.
///
/// Reuses an existing non-prunable linked worktree for the same task instead of
/// creating a duplicate. Never returns the repository's main checkout.
pub fn prepare_task_worktree(
    repo_path: &Path,
    worktree_root: &Path,
    branch_prefix: &str,
    base_branch: &str,
    task_id: &str,
    task_title: &str,
) -> Result<WorktreePrep, HerdrError> {
    if !repo_path.is_dir() {
        return Err(HerdrError::InvalidInput(format!(
            "repository path does not exist or is not a directory: {}",
            repo_path.display()
        )));
    }

    let branch = branch_for_task(branch_prefix, task_id, task_title);
    let target_path = worktree_target_path(worktree_root, repo_path, &branch)?;
    let main_canon = canonical_or_clean(repo_path);
    let target_canon = canonical_or_clean(&target_path);

    let existing = list_git_worktrees(repo_path)?;
    for wt in &existing {
        if wt.is_bare || wt.is_prunable || !wt.path.is_dir() {
            continue;
        }
        let wt_canon = canonical_or_clean(&wt.path);
        if wt_canon == main_canon {
            continue;
        }
        let branch_matches = wt
            .branch
            .as_deref()
            .is_some_and(|b| is_branch_for_task(branch_prefix, task_id, task_title, b));
        let path_matches = wt_canon == target_canon;
        if branch_matches || path_matches {
            return Ok(WorktreePrep {
                path: wt.path.clone(),
                branch: wt.branch.clone().unwrap_or(branch),
                reused: true,
            });
        }
    }

    if let Some(parent) = target_path.parent() {
        fs::create_dir_all(parent).map_err(|source| HerdrError::Io {
            context: format!("create worktree parent directory {}", parent.display()),
            source,
        })?;
    }

    let target_str = target_path.to_string_lossy().to_string();
    if local_branch_exists(repo_path, &branch)? {
        run_git(repo_path, &["worktree", "add", &target_str, &branch])?;
    } else {
        let base_ref = resolve_base_ref(repo_path, base_branch)?;
        run_git(
            repo_path,
            &["worktree", "add", "-b", &branch, &target_str, &base_ref],
        )?;
    }

    Ok(WorktreePrep {
        path: target_path,
        branch,
        reused: false,
    })
}

/// Computes `<worktree_root>/<repo_dir_name>/.review-<sanitized_task_id>-r<round>`
/// for an ephemeral detached read-only reviewer worktree pinned to `head_sha`.
pub fn review_worktree_target_path(
    worktree_root: &Path,
    repo_path: &Path,
    task_id: &str,
    round: i32,
) -> Result<PathBuf, HerdrError> {
    let clean_repo = clean_posix_path(&repo_path.to_string_lossy());
    let repo_name = Path::new(&clean_repo)
        .file_name()
        .and_then(|s| s.to_str())
        .filter(|s| !s.is_empty() && *s != "." && *s != "..")
        .ok_or_else(|| {
            HerdrError::InvalidInput(format!(
                "cannot derive repository directory name from {}",
                repo_path.display()
            ))
        })?;
    let slug = sanitize_slug(task_id);
    let safe_task = if slug.is_empty() { "task" } else { &slug };
    Ok(worktree_root
        .join(repo_name)
        .join(format!("{REVIEW_WORKTREE_DIR_PREFIX}{safe_task}-r{round}")))
}

/// Returns true if `path` matches the `.review-*` ephemeral detached reviewer
/// worktree naming convention.
pub fn is_review_worktree_path(path: &Path) -> bool {
    path.file_name()
        .and_then(|s| s.to_str())
        .is_some_and(|name| name.starts_with(REVIEW_WORKTREE_DIR_PREFIX))
}

/// Creates a fresh ephemeral **detached, read-only** git worktree pinned to
/// exact `head_sha` under `<worktree_root>/<repo>/.review-<task>-r<round>`.
///
/// Guarantees review reproducibility against `head_sha` and prevents a
/// reviewer pane from seeing dirty worker files or mutating the checkout.
pub fn prepare_readonly_review_worktree(
    repo_path: &Path,
    worktree_root: &Path,
    task_id: &str,
    round: i32,
    head_sha: &str,
) -> Result<PathBuf, HerdrError> {
    if !repo_path.is_dir() {
        return Err(HerdrError::InvalidInput(format!(
            "repository path does not exist or is not a directory: {}",
            repo_path.display()
        )));
    }
    let sha = require_head_sha(head_sha).map_err(|e| HerdrError::InvalidInput(e.to_string()))?;

    // Verify `head_sha` exists as a commit object in `repo_path`.
    let spec = format!("{sha}^{{commit}}");
    let _ = run_git(repo_path, &["rev-parse", "--verify", "--quiet", &spec])?;

    let target = review_worktree_target_path(worktree_root, repo_path, task_id, round)?;
    if target.exists() {
        let _ = remove_readonly_review_worktree(repo_path, &target)?;
    }

    if let Some(parent) = target.parent() {
        fs::create_dir_all(parent).map_err(|source| HerdrError::Io {
            context: format!("create review worktree parent {}", parent.display()),
            source,
        })?;
    }

    let target_str = target.to_string_lossy().to_string();
    run_git(
        repo_path,
        &["worktree", "add", "--detach", &target_str, &sha],
    )?;

    // Recursively strip write bits so the reviewer cannot mutate the checkout.
    make_tree_readonly(&target)?;

    Ok(target)
}

/// Safely removes an ephemeral `.review-*` detached read-only worktree by
/// restoring owner-write permissions before `git worktree remove`.
///
/// Hard rail: REFUSES any path whose directory name does not start with
/// `.review-` so worker worktrees can NEVER be removed through this path.
pub fn remove_readonly_review_worktree(
    repo_root: &Path,
    worktree_path: &Path,
) -> Result<bool, HerdrError> {
    if !is_review_worktree_path(worktree_path) {
        return Err(HerdrError::InvalidInput(format!(
            "refusing to remove non-review worktree via review cleanup: {}",
            worktree_path.display()
        )));
    }
    if !worktree_path.exists() {
        let _ = prune_worktrees(repo_root);
        return Ok(false);
    }

    make_tree_owner_writable(worktree_path)?;
    let path_str = worktree_path.to_string_lossy().to_string();
    if run_git(repo_root, &["worktree", "remove", "--force", &path_str]).is_err() {
        // If directory was orphaned outside git worktree metadata, remove it
        // cleanly and prune metadata.
        if worktree_path.exists() {
            fs::remove_dir_all(worktree_path).map_err(|source| HerdrError::Io {
                context: format!(
                    "remove orphaned review worktree {}",
                    worktree_path.display()
                ),
                source,
            })?;
        }
        let _ = prune_worktrees(repo_root);
    }
    Ok(true)
}

/// Lists ephemeral `.review-<task>-r*` worktrees registered in `repo_root` for `task_id`.
pub fn list_task_review_worktrees(
    repo_root: &Path,
    task_id: &str,
) -> Result<Vec<PathBuf>, HerdrError> {
    let slug = sanitize_slug(task_id);
    let safe_task = if slug.is_empty() { "task" } else { &slug };
    let prefix = format!("{REVIEW_WORKTREE_DIR_PREFIX}{safe_task}-r");
    let wts = list_git_worktrees(repo_root)?;
    Ok(wts
        .into_iter()
        .filter(|w| {
            w.is_detached
                && w.path
                    .file_name()
                    .and_then(|s| s.to_str())
                    .is_some_and(|name| name.starts_with(&prefix))
        })
        .map(|w| w.path)
        .collect())
}

/// Async wrapper around [`prepare_readonly_review_worktree`].
pub async fn prepare_readonly_review_worktree_async(
    repo_path: PathBuf,
    worktree_root: PathBuf,
    task_id: String,
    round: i32,
    head_sha: String,
) -> Result<PathBuf, HerdrError> {
    tokio::task::spawn_blocking(move || {
        prepare_readonly_review_worktree(&repo_path, &worktree_root, &task_id, round, &head_sha)
    })
    .await
    .map_err(|err| HerdrError::Io {
        context: "join prepare_readonly_review_worktree task".to_string(),
        source: std::io::Error::other(err.to_string()),
    })?
}

/// Async wrapper around [`remove_readonly_review_worktree`].
pub async fn remove_readonly_review_worktree_async(
    repo_root: PathBuf,
    worktree_path: PathBuf,
) -> Result<bool, HerdrError> {
    tokio::task::spawn_blocking(move || remove_readonly_review_worktree(&repo_root, &worktree_path))
        .await
        .map_err(|err| HerdrError::Io {
            context: "join remove_readonly_review_worktree task".to_string(),
            source: std::io::Error::other(err.to_string()),
        })?
}

/// Collects a compact, bounded [`GitWorktreeState`] snapshot (branch, HEAD SHA,
/// ahead/behind vs `base_branch`, dirty file counts + up to 10 dirty paths, and
/// last 3 commit subjects) for embedding in `prime` and dispatch briefs (T2.3).
/// Returns `None` cleanly if `path` is not a git repository or has no commits.
pub fn inspect_git_worktree_state(path: &Path, base_branch: &str) -> Option<GitWorktreeState> {
    let info = inspect_git_checkout(path)?;
    let head_sha = run_git(&info.toplevel, &["rev-parse", "--verify", "HEAD^{commit}"])
        .ok()?
        .trim()
        .to_ascii_lowercase();
    if head_sha.is_empty() {
        return None;
    }
    let head_short: String = head_sha.chars().take(10).collect();

    let main_refs = resolve_main_candidate_refs(&info.toplevel, base_branch).unwrap_or_default();
    let base_ref = main_refs.into_iter().next();
    let (ahead, behind) = if let Some(ref base) = base_ref {
        let range = format!("{base}...HEAD");
        run_git(
            &info.toplevel,
            &["rev-list", "--left-right", "--count", &range],
        )
        .ok()
        .and_then(|raw| {
            let mut parts = raw.split_whitespace();
            let left = parts.next()?.parse::<usize>().ok()?;
            let right = parts.next()?.parse::<usize>().ok()?;
            Some((right, left))
        })
        .unwrap_or((0, 0))
    } else {
        (0, 0)
    };

    let mut staged = 0usize;
    let mut unstaged = 0usize;
    let mut untracked = 0usize;
    let mut dirty_files = Vec::new();
    if let Ok(porcelain) = run_git(
        &info.toplevel,
        &[
            "status",
            "--porcelain=v1",
            "--untracked-files=all",
            "--ignored=no",
        ],
    ) {
        for line in porcelain.lines() {
            if line.len() < 3 {
                continue;
            }
            let bytes = line.as_bytes();
            let x = bytes[0];
            let y = bytes[1];
            if x == b'?' && y == b'?' {
                untracked += 1;
            } else {
                if x != b' ' {
                    staged += 1;
                }
                if y != b' ' {
                    unstaged += 1;
                }
            }
            if dirty_files.len() < 10 {
                dirty_files.push(line.trim_end().to_string());
            }
        }
    }

    let recent_commits = run_git(&info.toplevel, &["log", "-n", "3", "--pretty=format:%h %s"])
        .ok()
        .map(|raw| {
            raw.lines()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
                .collect()
        })
        .unwrap_or_default();

    Some(GitWorktreeState {
        worktree_path: info.toplevel.to_string_lossy().to_string(),
        branch: info.branch,
        head_sha,
        head_short,
        base_ref,
        ahead,
        behind,
        staged,
        unstaged,
        untracked,
        dirty_files,
        recent_commits,
    })
}

/// Async wrapper around [`inspect_git_worktree_state`].
pub async fn inspect_git_worktree_state_async(
    path: PathBuf,
    base_branch: String,
) -> Option<GitWorktreeState> {
    tokio::task::spawn_blocking(move || inspect_git_worktree_state(&path, &base_branch))
        .await
        .ok()
        .flatten()
}

/// Recursively strips write permission bits (`0o222`) from `root` (directories
/// last so children can be traversed and chmodded first).
fn make_tree_readonly(root: &Path) -> Result<(), HerdrError> {
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;

        let mut dirs = Vec::new();
        let mut stack = vec![root.to_path_buf()];
        while let Some(dir) = stack.pop() {
            dirs.push(dir.clone());
            let entries = fs::read_dir(&dir).map_err(|source| HerdrError::Io {
                context: format!("read_dir for readonly chmod {}", dir.display()),
                source,
            })?;
            for entry in entries {
                let entry = entry.map_err(|source| HerdrError::Io {
                    context: format!("read dir entry in {}", dir.display()),
                    source,
                })?;
                let p = entry.path();
                let meta = fs::symlink_metadata(&p).map_err(|source| HerdrError::Io {
                    context: format!("stat {}", p.display()),
                    source,
                })?;
                if meta.file_type().is_symlink() {
                    continue;
                }
                if meta.is_dir() {
                    stack.push(p);
                } else {
                    let mode = meta.permissions().mode() & !0o222;
                    fs::set_permissions(&p, fs::Permissions::from_mode(mode)).map_err(
                        |source| HerdrError::Io {
                            context: format!("chmod readonly {}", p.display()),
                            source,
                        },
                    )?;
                }
            }
        }
        // Chmod directories deepest-first so parent stays traversable/writable until last.
        for dir in dirs.into_iter().rev() {
            let meta = fs::symlink_metadata(&dir).map_err(|source| HerdrError::Io {
                context: format!("stat dir {}", dir.display()),
                source,
            })?;
            let mode = meta.permissions().mode() & !0o222;
            fs::set_permissions(&dir, fs::Permissions::from_mode(mode)).map_err(|source| {
                HerdrError::Io {
                    context: format!("chmod readonly dir {}", dir.display()),
                    source,
                }
            })?;
        }
    }
    #[cfg(not(unix))]
    {
        let _ = root;
    }
    Ok(())
}

/// Recursively restores owner-write bits (`0o200` on files, `0o700` on dirs)
/// so an ephemeral read-only review worktree can be cleanly removed.
fn make_tree_owner_writable(root: &Path) -> Result<(), HerdrError> {
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;

        let mut stack = vec![root.to_path_buf()];
        while let Some(dir) = stack.pop() {
            if let Ok(meta) = fs::symlink_metadata(&dir) {
                let mode = meta.permissions().mode() | 0o700;
                let _ = fs::set_permissions(&dir, fs::Permissions::from_mode(mode));
            }
            let Ok(entries) = fs::read_dir(&dir) else {
                continue;
            };
            for entry in entries.flatten() {
                let p = entry.path();
                let Ok(meta) = fs::symlink_metadata(&p) else {
                    continue;
                };
                if meta.file_type().is_symlink() {
                    continue;
                }
                if meta.is_dir() {
                    stack.push(p);
                } else {
                    let mode = meta.permissions().mode() | 0o200;
                    let _ = fs::set_permissions(&p, fs::Permissions::from_mode(mode));
                }
            }
        }
    }
    #[cfg(not(unix))]
    {
        let _ = root;
    }
    Ok(())
}

/// Summary of uncommitted changes, untracked files, or in-progress git
/// operations found in a worktree.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct WorktreeDirtySummary {
    pub staged: usize,
    pub unstaged: usize,
    pub untracked: usize,
    pub in_progress_op: Option<String>,
}

impl WorktreeDirtySummary {
    pub fn is_dirty(&self) -> bool {
        self.staged > 0 || self.unstaged > 0 || self.untracked > 0 || self.in_progress_op.is_some()
    }

    pub fn describe(&self) -> String {
        let mut parts = Vec::new();
        if self.staged > 0 {
            parts.push(format!("{} staged", self.staged));
        }
        if self.unstaged > 0 {
            parts.push(format!("{} modified", self.unstaged));
        }
        if self.untracked > 0 {
            parts.push(format!("{} untracked", self.untracked));
        }
        if let Some(ref op) = self.in_progress_op {
            parts.push(format!("{op} in progress"));
        }
        if parts.is_empty() {
            "clean".to_string()
        } else {
            parts.join(", ")
        }
    }
}

/// Read-only cleanup safety inspection of a recorded git worktree path.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum WorktreeInspection {
    /// Linked worktree exists, has no uncommitted/untracked changes, and its
    /// `HEAD` commit is strictly merged into `main_ref`.
    CleanMerged {
        repo_root: PathBuf,
        toplevel: PathBuf,
        checked_out_branch: Option<String>,
        head_sha: String,
        main_ref: String,
    },
    /// Worktree exists and MUST be preserved in place (dirty, unmerged, both,
    /// main checkout, non-worktree directory, or main ref unverifiable).
    Preserve {
        reason: WorktreePreserveReason,
        detail: String,
        repo_root: Option<PathBuf>,
        checked_out_branch: Option<String>,
        main_ref: Option<String>,
        dirty: bool,
        unmerged: bool,
    },
    /// Worktree directory does not exist on disk (already removed).
    AlreadyGone {
        repo_root: Option<PathBuf>,
        prunable: bool,
    },
}

/// Read-only safety check for deleting a local task branch.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum BranchMergeStatus {
    /// Branch exists locally, is not protected or checked out elsewhere, and
    /// its exact commit `oid` is an ancestor of `main_ref`.
    Merged { oid: String, main_ref: String },
    /// Branch exists locally and has commits not merged into `main_ref`.
    Unmerged {
        ahead_count: usize,
        main_ref: String,
    },
    /// Local branch ref does not exist.
    NotFound,
    /// Protected branch (e.g. main/master/base branch) — never delete.
    Protected { reason: String },
    /// Branch is currently checked out in another git worktree — never delete.
    CheckedOutElsewhere { worktree_path: PathBuf },
    /// Could not resolve the repository's main branch ref — fail safe.
    MainRefUnavailable { detail: String },
}

/// Result of attempting safe merged-only local branch deletion.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum BranchDeleteOutcome {
    Deleted { main_ref: String },
    AlreadyGone,
    Preserved { reason: String },
}

/// Inspects a recorded worktree path read-only to decide whether it is
/// provably safe to remove (`CleanMerged`), already gone (`AlreadyGone`), or
/// must be preserved in place (`Preserve`).
///
/// Hard rails:
/// - Never approves removal of the repository's main checkout (`!is_linked_worktree`).
/// - Never approves removal of any worktree with staged, unstaged, untracked
///   files (`git status --porcelain=v1 --untracked-files=all --ignored=no`) or
///   an in-progress merge/rebase/cherry-pick/revert/bisect.
/// - Never approves removal unless the worktree's ACTUAL `HEAD` commit is
///   provably an ancestor (`git merge-base --is-ancestor`) of the repo's main
///   branch (`refs/heads/<base>` or `refs/remotes/origin/<base>`).
pub fn inspect_worktree_for_cleanup(
    worktree_path: &Path,
    repo_path_hint: Option<&Path>,
    base_branch: &str,
) -> Result<WorktreeInspection, HerdrError> {
    if !worktree_path.exists() {
        let mut repo_root = None;
        let mut prunable = false;
        if let Some(hint) = repo_path_hint.filter(|p| p.is_dir()) {
            if let Ok(wts) = list_git_worktrees(hint) {
                let want = canonical_or_clean(worktree_path);
                if let Some(main_wt) = wts.first() {
                    if main_wt.path.is_dir() {
                        repo_root = Some(main_wt.path.clone());
                    }
                }
                if repo_root.is_none() {
                    repo_root = Some(hint.to_path_buf());
                }
                prunable = wts
                    .iter()
                    .any(|w| w.is_prunable && canonical_or_clean(&w.path) == want);
            }
        }
        return Ok(WorktreeInspection::AlreadyGone {
            repo_root,
            prunable,
        });
    }

    if !worktree_path.is_dir() {
        return Ok(WorktreeInspection::Preserve {
            reason: WorktreePreserveReason::NotGitWorktree,
            detail: format!("{} is not a directory", worktree_path.display()),
            repo_root: None,
            checked_out_branch: None,
            main_ref: None,
            dirty: false,
            unmerged: false,
        });
    }

    let Some(info) = inspect_git_checkout(worktree_path) else {
        return Ok(WorktreeInspection::Preserve {
            reason: WorktreePreserveReason::NotGitWorktree,
            detail: format!("{} is not a git worktree", worktree_path.display()),
            repo_root: None,
            checked_out_branch: None,
            main_ref: None,
            dirty: false,
            unmerged: false,
        });
    };

    let wt_canon = canonical_or_clean(worktree_path);
    let top_canon = canonical_or_clean(&info.toplevel);
    if wt_canon != top_canon {
        return Ok(WorktreeInspection::Preserve {
            reason: WorktreePreserveReason::NotGitWorktree,
            detail: format!(
                "{} is a subdirectory of git checkout {}, not a worktree root",
                worktree_path.display(),
                info.toplevel.display()
            ),
            repo_root: None,
            checked_out_branch: info.branch,
            main_ref: None,
            dirty: false,
            unmerged: false,
        });
    }

    if !info.is_linked_worktree {
        return Ok(WorktreeInspection::Preserve {
            reason: WorktreePreserveReason::MainCheckout,
            detail: format!(
                "{} is the repository's main checkout, not a linked worktree",
                worktree_path.display()
            ),
            repo_root: Some(info.toplevel),
            checked_out_branch: info.branch,
            main_ref: None,
            dirty: false,
            unmerged: false,
        });
    }

    let wts = list_git_worktrees(&info.toplevel)?;
    let repo_root = resolve_parent_repo_root(&wts, &wt_canon, repo_path_hint, &info.common_dir)
        .ok_or_else(|| HerdrError::Git {
            command: format!(
                "git -C {} worktree list --porcelain",
                info.toplevel.display()
            ),
            stderr: "cannot locate parent repository root for linked worktree".to_string(),
        })?;

    let registered = wts
        .iter()
        .skip(1)
        .any(|w| canonical_or_clean(&w.path) == wt_canon);
    if !registered {
        return Ok(WorktreeInspection::Preserve {
            reason: WorktreePreserveReason::NotGitWorktree,
            detail: format!(
                "{} is not registered as a linked worktree of {}",
                worktree_path.display(),
                repo_root.display()
            ),
            repo_root: Some(repo_root),
            checked_out_branch: info.branch,
            main_ref: None,
            dirty: false,
            unmerged: false,
        });
    }

    let dirty_summary = inspect_worktree_dirty(&info.toplevel)?;
    let is_dirty = dirty_summary.is_dirty();

    let head_sha = run_git(&info.toplevel, &["rev-parse", "--verify", "HEAD^{commit}"])?
        .trim()
        .to_string();

    let main_refs = resolve_main_candidate_refs(&repo_root, base_branch)?;
    if main_refs.is_empty() {
        return Ok(WorktreeInspection::Preserve {
            reason: WorktreePreserveReason::RepoUnavailable,
            detail: format!(
                "cannot resolve main branch ref ({base_branch:?}) in {} to verify merge status",
                repo_root.display()
            ),
            repo_root: Some(repo_root),
            checked_out_branch: info.branch,
            main_ref: None,
            dirty: is_dirty,
            unmerged: false,
        });
    }

    let mut merged_into: Option<String> = None;
    for candidate in &main_refs {
        if is_commit_ancestor_of(&repo_root, &head_sha, candidate)? {
            merged_into = Some(candidate.clone());
            break;
        }
    }
    let is_unmerged = merged_into.is_none();
    let report_main_ref = merged_into.clone().unwrap_or_else(|| main_refs[0].clone());

    if is_dirty || is_unmerged {
        let (preserve_reason, detail) = match (is_dirty, is_unmerged) {
            (true, true) => {
                let ahead = count_commits_ahead(&repo_root, &report_main_ref, &head_sha)
                    .unwrap_or(1)
                    .max(1);
                let branch_desc = info.branch.as_deref().unwrap_or("detached HEAD");
                (
                    WorktreePreserveReason::Both,
                    format!(
                        "dirty ({}) and unmerged ({ahead} commit(s) on {branch_desc} not merged into {report_main_ref})",
                        dirty_summary.describe()
                    ),
                )
            }
            (true, false) => (
                WorktreePreserveReason::Dirty,
                format!("dirty ({})", dirty_summary.describe()),
            ),
            (false, true) => {
                let ahead = count_commits_ahead(&repo_root, &report_main_ref, &head_sha)
                    .unwrap_or(1)
                    .max(1);
                let branch_desc = info.branch.as_deref().unwrap_or("detached HEAD");
                (
                    WorktreePreserveReason::Unmerged,
                    format!(
                        "unmerged ({ahead} commit(s) on {branch_desc} not merged into {report_main_ref})"
                    ),
                )
            }
            (false, false) => unreachable!(),
        };

        return Ok(WorktreeInspection::Preserve {
            reason: preserve_reason,
            detail,
            repo_root: Some(repo_root),
            checked_out_branch: info.branch,
            main_ref: Some(report_main_ref),
            dirty: is_dirty,
            unmerged: is_unmerged,
        });
    }

    Ok(WorktreeInspection::CleanMerged {
        repo_root,
        toplevel: info.toplevel,
        checked_out_branch: info.branch,
        head_sha,
        main_ref: report_main_ref,
    })
}

/// Removes a clean, merged linked git worktree via `git worktree remove`
/// (NEVER passing `--force`). Returns `Ok(true)` if removed or `Ok(false)` if
/// the path was already absent.
pub fn remove_clean_merged_worktree(
    repo_root: &Path,
    worktree_path: &Path,
) -> Result<bool, HerdrError> {
    if !worktree_path.exists() {
        return Ok(false);
    }
    let path_str = worktree_path.to_string_lossy().to_string();
    let _ = run_git(repo_root, &["worktree", "remove", &path_str])?;
    Ok(true)
}

/// Prunes stale/prunable worktree administrative metadata in `repo_root`
/// (`git worktree prune`). Never touches existing directories.
pub fn prune_worktrees(repo_root: &Path) -> Result<(), HerdrError> {
    let _ = run_git(repo_root, &["worktree", "prune"])?;
    Ok(())
}

/// Inspects whether a local branch in `repo_root` is safe to delete:
/// exists locally, is not protected (`main`/`master`/`base_branch`/repo default),
/// is not checked out in any worktree (optionally ignoring `ignoring_worktree`
/// for dry-run previews), and is strictly merged into the repo's main branch.
pub fn inspect_branch_for_deletion(
    repo_root: &Path,
    branch: &str,
    base_branch: &str,
    ignoring_worktree: Option<&Path>,
) -> Result<BranchMergeStatus, HerdrError> {
    let branch = branch.trim();
    if branch.is_empty() || branch == "HEAD" {
        return Ok(BranchMergeStatus::NotFound);
    }

    if is_protected_branch(repo_root, branch, base_branch) {
        return Ok(BranchMergeStatus::Protected {
            reason: format!("branch {branch} is a protected/main branch"),
        });
    }

    if !local_branch_exists(repo_root, branch)? {
        return Ok(BranchMergeStatus::NotFound);
    }

    let ignore_canon = ignoring_worktree.map(canonical_or_clean);
    let wts = list_git_worktrees(repo_root)?;
    for wt in &wts {
        if wt.is_prunable || !wt.path.exists() {
            continue;
        }
        if wt.branch.as_deref() == Some(branch) {
            let wt_canon = canonical_or_clean(&wt.path);
            if ignore_canon.as_deref() != Some(wt_canon.as_str()) {
                return Ok(BranchMergeStatus::CheckedOutElsewhere {
                    worktree_path: wt.path.clone(),
                });
            }
        }
    }

    let main_refs = resolve_main_candidate_refs(repo_root, base_branch)?;
    if main_refs.is_empty() {
        return Ok(BranchMergeStatus::MainRefUnavailable {
            detail: format!(
                "cannot resolve main branch ref ({base_branch:?}) in {}",
                repo_root.display()
            ),
        });
    }

    let full_ref = format!("refs/heads/{branch}");
    let oid = run_git(
        repo_root,
        &["rev-parse", "--verify", &format!("{full_ref}^{{commit}}")],
    )?
    .trim()
    .to_string();

    for candidate in &main_refs {
        if is_commit_ancestor_of(repo_root, &oid, candidate)? {
            return Ok(BranchMergeStatus::Merged {
                oid,
                main_ref: candidate.clone(),
            });
        }
    }

    let primary_main = main_refs[0].clone();
    let ahead_count = count_commits_ahead(repo_root, &primary_main, &oid)
        .unwrap_or(1)
        .max(1);
    Ok(BranchMergeStatus::Unmerged {
        ahead_count,
        main_ref: primary_main,
    })
}

/// Deletes a local task branch ONLY when it is strictly merged into the repo's
/// main branch, not protected, and not checked out in any worktree.
///
/// Uses `git branch -d` first; when the main repo checkout happens to have a
/// different branch checked out as `HEAD` (so `branch -d` compares against the
/// wrong branch even though `branch` is merged into `main`/`origin/main`),
/// re-verifies ancestry and performs an atomic compare-and-swap
/// `git update-ref -d refs/heads/<branch> <verified_oid>`. Never force-deletes
/// unmerged commits.
pub fn delete_merged_branch(
    repo_root: &Path,
    branch: &str,
    base_branch: &str,
) -> Result<BranchDeleteOutcome, HerdrError> {
    let branch = branch.trim();
    match inspect_branch_for_deletion(repo_root, branch, base_branch, None)? {
        BranchMergeStatus::NotFound => Ok(BranchDeleteOutcome::AlreadyGone),
        BranchMergeStatus::Protected { reason } => Ok(BranchDeleteOutcome::Preserved { reason }),
        BranchMergeStatus::CheckedOutElsewhere { worktree_path } => {
            Ok(BranchDeleteOutcome::Preserved {
                reason: format!(
                    "branch {branch} is still checked out at {}",
                    worktree_path.display()
                ),
            })
        }
        BranchMergeStatus::MainRefUnavailable { detail } => {
            Ok(BranchDeleteOutcome::Preserved { reason: detail })
        }
        BranchMergeStatus::Unmerged {
            ahead_count,
            main_ref,
        } => Ok(BranchDeleteOutcome::Preserved {
            reason: format!(
                "branch {branch} has {ahead_count} commit(s) not merged into {main_ref}"
            ),
        }),
        BranchMergeStatus::Merged { oid, main_ref } => {
            // Try plain `git branch -d` first (never `-D`).
            let d_out = run_git_output_with_timeout(
                repo_root,
                &["branch", "-d", branch],
                DEFAULT_GIT_TIMEOUT,
            )?;
            if d_out.status.success() {
                return Ok(BranchDeleteOutcome::Deleted { main_ref });
            }

            // `git branch -d` checks reachability against repo_root's current HEAD
            // (which may be a different branch than main / origin/main). Re-verify
            // that `oid` is strictly an ancestor of `main_ref`, then delete the
            // exact verified OID atomically via compare-and-swap update-ref.
            if !is_commit_ancestor_of(repo_root, &oid, &main_ref)? {
                return Ok(BranchDeleteOutcome::Preserved {
                    reason: format!("branch {branch} is not merged into {main_ref}"),
                });
            }
            let full_ref = format!("refs/heads/{branch}");
            let _ = run_git(repo_root, &["update-ref", "-d", &full_ref, &oid])?;
            Ok(BranchDeleteOutcome::Deleted { main_ref })
        }
    }
}

fn resolve_parent_repo_root(
    wts: &[GitWorktree],
    linked_wt_canon: &str,
    repo_path_hint: Option<&Path>,
    common_dir: &Path,
) -> Option<PathBuf> {
    if let Some(first) = wts.first() {
        if first.path.is_dir() && canonical_or_clean(&first.path) != linked_wt_canon {
            return Some(first.path.clone());
        }
    }
    if let Some(hint) = repo_path_hint.filter(|p| p.is_dir()) {
        if canonical_or_clean(hint) != linked_wt_canon
            && git_common_dir(hint)
                .is_some_and(|cd| canonical_or_clean(&cd) == canonical_or_clean(common_dir))
        {
            return Some(hint.to_path_buf());
        }
    }
    if common_dir.is_dir() {
        return Some(common_dir.to_path_buf());
    }
    None
}

fn inspect_worktree_dirty(worktree_path: &Path) -> Result<WorktreeDirtySummary, HerdrError> {
    let status = run_git(
        worktree_path,
        &[
            "status",
            "--porcelain=v1",
            "--untracked-files=all",
            "--ignored=no",
        ],
    )?;

    let mut summary = WorktreeDirtySummary::default();
    for line in status.lines() {
        if line.len() < 2 {
            continue;
        }
        let bytes = line.as_bytes();
        let x = bytes[0] as char;
        let y = bytes[1] as char;
        if x == '?' && y == '?' {
            summary.untracked += 1;
            continue;
        }
        if x == '!' && y == '!' {
            continue;
        }
        if x != ' ' {
            summary.staged += 1;
        }
        if y != ' ' {
            summary.unstaged += 1;
        }
    }

    if let Ok(git_dir_raw) = run_git(worktree_path, &["rev-parse", "--git-dir"]) {
        let git_dir = resolve_git_path(worktree_path, git_dir_raw.trim());
        for (marker, label) in [
            ("MERGE_HEAD", "merge"),
            ("REBASE_HEAD", "rebase"),
            ("rebase-merge", "rebase"),
            ("rebase-apply", "rebase"),
            ("CHERRY_PICK_HEAD", "cherry-pick"),
            ("REVERT_HEAD", "revert"),
            ("BISECT_LOG", "bisect"),
        ] {
            if git_dir.join(marker).exists() {
                summary.in_progress_op = Some(label.to_string());
                break;
            }
        }
    }

    Ok(summary)
}

fn resolve_main_candidate_refs(
    repo_root: &Path,
    base_branch: &str,
) -> Result<Vec<String>, HerdrError> {
    let mut candidates = Vec::new();
    let trimmed = base_branch.trim();
    if !trimmed.is_empty() {
        let local = format!("refs/heads/{trimmed}");
        if ref_resolves_to_commit(repo_root, &local)? {
            candidates.push(local);
        }
        let remote = format!("refs/remotes/origin/{trimmed}");
        if ref_resolves_to_commit(repo_root, &remote)? {
            candidates.push(remote);
        }
    }

    if candidates.is_empty() {
        if let Ok(sym) = run_git(
            repo_root,
            &["symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"],
        ) {
            let sym_ref = sym.trim();
            if !sym_ref.is_empty() && ref_resolves_to_commit(repo_root, sym_ref)? {
                candidates.push(sym_ref.to_string());
            }
        }
    }

    if candidates.is_empty() {
        for fallback in [
            "refs/heads/main",
            "refs/remotes/origin/main",
            "refs/heads/master",
            "refs/remotes/origin/master",
        ] {
            if ref_resolves_to_commit(repo_root, fallback)? {
                candidates.push(fallback.to_string());
            }
        }
    }

    Ok(candidates)
}

fn is_protected_branch(repo_root: &Path, branch: &str, base_branch: &str) -> bool {
    let b = branch.trim();
    if b.is_empty() || b == "HEAD" || b == "main" || b == "master" {
        return true;
    }
    let base = base_branch.trim();
    if !base.is_empty() && b == base {
        return true;
    }
    if let Ok(sym) = run_git(
        repo_root,
        &["symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"],
    ) {
        if let Some(default_name) = sym.trim().strip_prefix("refs/remotes/origin/") {
            if b == default_name {
                return true;
            }
        }
    }
    false
}

fn is_commit_ancestor_of(
    repo_root: &Path,
    ancestor: &str,
    descendant: &str,
) -> Result<bool, HerdrError> {
    let out = run_git_output_with_timeout(
        repo_root,
        &["merge-base", "--is-ancestor", ancestor, descendant],
        DEFAULT_GIT_TIMEOUT,
    )?;
    match out.status.code() {
        Some(0) => Ok(true),
        Some(1) => Ok(false),
        _ => Err(HerdrError::Git {
            command: format!(
                "git -C {} merge-base --is-ancestor {ancestor} {descendant}",
                repo_root.display()
            ),
            stderr: String::from_utf8_lossy(&out.stderr).to_string(),
        }),
    }
}

fn count_commits_ahead(
    repo_root: &Path,
    base_ref: &str,
    head_ref: &str,
) -> Result<usize, HerdrError> {
    let range = format!("{base_ref}..{head_ref}");
    let out = run_git(repo_root, &["rev-list", "--count", &range])?;
    Ok(out.trim().parse::<usize>().unwrap_or(0))
}

fn canonical_or_clean(path: &Path) -> String {
    if let Ok(canon) = fs::canonicalize(path) {
        return clean_posix_path(&canon.to_string_lossy());
    }
    clean_posix_path(&path.to_string_lossy())
}

fn local_branch_exists(repo_path: &Path, branch: &str) -> Result<bool, HerdrError> {
    let full_ref = format!("refs/heads/{branch}");
    let out = run_git_output_with_timeout(
        repo_path,
        &["show-ref", "--verify", "--quiet", &full_ref],
        DEFAULT_GIT_TIMEOUT,
    )?;
    Ok(out.status.success())
}

fn ref_resolves_to_commit(repo_path: &Path, git_ref: &str) -> Result<bool, HerdrError> {
    let spec = format!("{git_ref}^{{commit}}");
    let out = run_git_output_with_timeout(
        repo_path,
        &["rev-parse", "--verify", "--quiet", &spec],
        DEFAULT_GIT_TIMEOUT,
    )?;
    Ok(out.status.success())
}

fn resolve_base_ref(repo_path: &Path, base_branch: &str) -> Result<String, HerdrError> {
    let trimmed = base_branch.trim();
    if !trimmed.is_empty() {
        if ref_resolves_to_commit(repo_path, trimmed)? {
            return Ok(trimmed.to_string());
        }
        let remote = format!("origin/{trimmed}");
        if ref_resolves_to_commit(repo_path, &remote)? {
            return Ok(remote);
        }
    }
    if ref_resolves_to_commit(repo_path, "HEAD")? {
        return Ok("HEAD".to_string());
    }
    Err(HerdrError::Git {
        command: format!("git -C {} rev-parse HEAD", repo_path.display()),
        stderr: format!(
            "cannot resolve base branch {trimmed:?} or HEAD (repository has no commits?)"
        ),
    })
}

fn git_command(repo_path: &Path) -> Command {
    let mut cmd = Command::new("git");
    cmd.arg("-C")
        .arg(repo_path)
        // Ensure ambient git hook env vars never redirect worktree operations.
        .env_remove("GIT_DIR")
        .env_remove("GIT_WORK_TREE")
        .env_remove("GIT_INDEX_FILE")
        .env_remove("GIT_COMMON_DIR");
    cmd
}

/// Spawns `cmd` with piped stdout/stderr and enforces an explicit wall-clock
/// `timeout`. If the child does not exit before the deadline, it is killed and
/// reaped immediately and [`HerdrError::GitTimeout`] is returned.
pub(crate) fn run_command_with_timeout(
    cmd: &mut Command,
    command_label: String,
    timeout: Duration,
) -> Result<Output, HerdrError> {
    cmd.stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    // Place the child in its own process group so a timeout kills the entire
    // subprocess tree (including any git hooks or shell helpers holding stdout/
    // stderr pipe FDs open).
    #[cfg(unix)]
    cmd.process_group(0);

    let mut child = cmd.spawn().map_err(|source| HerdrError::Io {
        context: format!("spawn {command_label}"),
        source,
    })?;
    let child_pid = child.id();

    let mut stdout_pipe = child.stdout.take();
    let mut stderr_pipe = child.stderr.take();

    let stdout_thread = std::thread::spawn(move || {
        let mut buf = Vec::new();
        if let Some(ref mut pipe) = stdout_pipe {
            let _ = pipe.read_to_end(&mut buf);
        }
        buf
    });
    let stderr_thread = std::thread::spawn(move || {
        let mut buf = Vec::new();
        if let Some(ref mut pipe) = stderr_pipe {
            let _ = pipe.read_to_end(&mut buf);
        }
        buf
    });

    let kill_tree = |child: &mut std::process::Child| {
        #[cfg(unix)]
        if let Ok(pgid) = i32::try_from(child_pid) {
            if pgid > 0 {
                // SAFETY: sending SIGKILL to the newly created process group
                // (-pgid) created via `process_group(0)` only targets this
                // child and its descendants.
                unsafe {
                    kill(-pgid, 9);
                }
            }
        }
        let _ = child.kill();
        let _ = child.wait();
    };

    let deadline = Instant::now() + timeout;
    let mut sleep_ms = 1u64;
    let status = loop {
        match child.try_wait() {
            Ok(Some(status)) => break status,
            Ok(None) => {
                let now = Instant::now();
                if now >= deadline {
                    kill_tree(&mut child);
                    let _ = stdout_thread.join();
                    let _ = stderr_thread.join();
                    return Err(HerdrError::GitTimeout {
                        command: command_label,
                        timeout,
                    });
                }
                let remaining = deadline.saturating_duration_since(now);
                std::thread::sleep(Duration::from_millis(sleep_ms).min(remaining));
                sleep_ms = (sleep_ms * 2).min(10);
            }
            Err(source) => {
                kill_tree(&mut child);
                let _ = stdout_thread.join();
                let _ = stderr_thread.join();
                return Err(HerdrError::Io {
                    context: format!("wait for {command_label}"),
                    source,
                });
            }
        }
    };

    let stdout = stdout_thread.join().unwrap_or_default();
    let stderr = stderr_thread.join().unwrap_or_default();
    Ok(Output {
        status,
        stdout,
        stderr,
    })
}

fn run_git_output_with_timeout(
    repo_path: &Path,
    args: &[&str],
    timeout: Duration,
) -> Result<Output, HerdrError> {
    let mut cmd = git_command(repo_path);
    cmd.args(args);
    let label = format!("git -C {} {}", repo_path.display(), args.join(" "));
    run_command_with_timeout(&mut cmd, label, timeout)
}

/// Runs `git -C <repo_path> <args...>` with an explicit timeout, returning
/// stdout on success or [`HerdrError::GitTimeout`] / [`HerdrError::Git`].
pub fn run_git_with_timeout(
    repo_path: &Path,
    args: &[&str],
    timeout: Duration,
) -> Result<String, HerdrError> {
    let output = run_git_output_with_timeout(repo_path, args, timeout)?;
    if !output.status.success() {
        return Err(HerdrError::Git {
            command: format!("git -C {} {}", repo_path.display(), args.join(" ")),
            stderr: String::from_utf8_lossy(&output.stderr).to_string(),
        });
    }
    Ok(String::from_utf8_lossy(&output.stdout).to_string())
}

fn run_git(repo_path: &Path, args: &[&str]) -> Result<String, HerdrError> {
    run_git_with_timeout(repo_path, args, DEFAULT_GIT_TIMEOUT)
}

// ---------------------------------------------------------------------------
// Async-safe wrappers (`tokio::task::spawn_blocking`) so Tokio worker threads
// are never blocked by git subprocesses during cleanup, dispatch, or reconcile.
// ---------------------------------------------------------------------------

/// Runs `git -C <repo_path> <args...>` off the Tokio worker pool with an
/// explicit timeout.
pub async fn run_git_async(
    repo_path: PathBuf,
    args: Vec<String>,
    timeout: Duration,
) -> Result<String, HerdrError> {
    tokio::task::spawn_blocking(move || {
        let arg_refs: Vec<&str> = args.iter().map(String::as_str).collect();
        run_git_with_timeout(&repo_path, &arg_refs, timeout)
    })
    .await
    .map_err(|err| HerdrError::Protocol(format!("git blocking task panicked/cancelled: {err}")))?
}

/// Async-safe wrapper for [`inspect_git_checkout`].
pub async fn inspect_git_checkout_async(path: PathBuf) -> Option<GitCheckoutInfo> {
    tokio::task::spawn_blocking(move || inspect_git_checkout(&path))
        .await
        .ok()
        .flatten()
}

/// Async-safe wrapper for [`git_common_dir`].
pub async fn git_common_dir_async(repo_path: PathBuf) -> Option<PathBuf> {
    tokio::task::spawn_blocking(move || git_common_dir(&repo_path))
        .await
        .ok()
        .flatten()
}

/// Async-safe wrapper for [`list_git_worktrees`].
pub async fn list_git_worktrees_async(repo_path: PathBuf) -> Result<Vec<GitWorktree>, HerdrError> {
    tokio::task::spawn_blocking(move || list_git_worktrees(&repo_path))
        .await
        .map_err(|err| {
            HerdrError::Protocol(format!(
                "list_git_worktrees blocking task panicked/cancelled: {err}"
            ))
        })?
}

/// Async-safe wrapper for [`prepare_task_worktree`].
pub async fn prepare_task_worktree_async(
    repo_path: PathBuf,
    worktree_root: PathBuf,
    branch_prefix: String,
    base_branch: String,
    task_id: String,
    task_title: String,
) -> Result<WorktreePrep, HerdrError> {
    tokio::task::spawn_blocking(move || {
        prepare_task_worktree(
            &repo_path,
            &worktree_root,
            &branch_prefix,
            &base_branch,
            &task_id,
            &task_title,
        )
    })
    .await
    .map_err(|err| {
        HerdrError::Protocol(format!(
            "prepare_task_worktree blocking task panicked/cancelled: {err}"
        ))
    })?
}

/// Async-safe wrapper for [`inspect_worktree_for_cleanup`].
pub async fn inspect_worktree_for_cleanup_async(
    worktree_path: PathBuf,
    repo_path_hint: Option<PathBuf>,
    base_branch: String,
) -> Result<WorktreeInspection, HerdrError> {
    tokio::task::spawn_blocking(move || {
        inspect_worktree_for_cleanup(&worktree_path, repo_path_hint.as_deref(), &base_branch)
    })
    .await
    .map_err(|err| {
        HerdrError::Protocol(format!(
            "inspect_worktree_for_cleanup blocking task panicked/cancelled: {err}"
        ))
    })?
}

/// Async-safe wrapper for [`remove_clean_merged_worktree`].
pub async fn remove_clean_merged_worktree_async(
    repo_root: PathBuf,
    worktree_path: PathBuf,
) -> Result<bool, HerdrError> {
    tokio::task::spawn_blocking(move || remove_clean_merged_worktree(&repo_root, &worktree_path))
        .await
        .map_err(|err| {
            HerdrError::Protocol(format!(
                "remove_clean_merged_worktree blocking task panicked/cancelled: {err}"
            ))
        })?
}

/// Async-safe wrapper for [`prune_worktrees`].
pub async fn prune_worktrees_async(repo_root: PathBuf) -> Result<(), HerdrError> {
    tokio::task::spawn_blocking(move || prune_worktrees(&repo_root))
        .await
        .map_err(|err| {
            HerdrError::Protocol(format!(
                "prune_worktrees blocking task panicked/cancelled: {err}"
            ))
        })?
}

/// Async-safe wrapper for [`inspect_branch_for_deletion`].
pub async fn inspect_branch_for_deletion_async(
    repo_root: PathBuf,
    branch: String,
    base_branch: String,
    ignoring_worktree: Option<PathBuf>,
) -> Result<BranchMergeStatus, HerdrError> {
    tokio::task::spawn_blocking(move || {
        inspect_branch_for_deletion(
            &repo_root,
            &branch,
            &base_branch,
            ignoring_worktree.as_deref(),
        )
    })
    .await
    .map_err(|err| {
        HerdrError::Protocol(format!(
            "inspect_branch_for_deletion blocking task panicked/cancelled: {err}"
        ))
    })?
}

/// Async-safe wrapper for [`delete_merged_branch`].
pub async fn delete_merged_branch_async(
    repo_root: PathBuf,
    branch: String,
    base_branch: String,
) -> Result<BranchDeleteOutcome, HerdrError> {
    tokio::task::spawn_blocking(move || delete_merged_branch(&repo_root, &branch, &base_branch))
        .await
        .map_err(|err| {
            HerdrError::Protocol(format!(
                "delete_merged_branch blocking task panicked/cancelled: {err}"
            ))
        })?
}

// ---------------------------------------------------------------------------
// Speculative multi-candidate worktree helpers (T3.2)
// ---------------------------------------------------------------------------

/// Prepares (or reuses) an isolated linked git worktree for speculative
/// candidate `candidate_index` (1-indexed) under
/// `<worktree_root>/<repo>/<sanitized_branch>-c<index>`.
pub fn prepare_candidate_worktree(
    repo_path: &Path,
    worktree_root: &Path,
    branch_prefix: &str,
    base_branch: &str,
    task_id: &str,
    task_title: &str,
    candidate_index: usize,
) -> Result<WorktreePrep, HerdrError> {
    if !repo_path.is_dir() {
        return Err(HerdrError::InvalidInput(format!(
            "repository path does not exist or is not a directory: {}",
            repo_path.display()
        )));
    }
    if candidate_index == 0 {
        return Err(HerdrError::InvalidInput(
            "candidate_index must be >= 1".to_string(),
        ));
    }

    let branch = candidate_branch_name(branch_prefix, task_id, task_title, candidate_index);
    let target_path = worktree_target_path(worktree_root, repo_path, &branch)?;
    let main_canon = canonical_or_clean(repo_path);
    let target_canon = canonical_or_clean(&target_path);

    let existing = list_git_worktrees(repo_path)?;
    for wt in &existing {
        if wt.is_bare || wt.is_prunable || !wt.path.is_dir() {
            continue;
        }
        let wt_canon = canonical_or_clean(&wt.path);
        if wt_canon == main_canon {
            continue;
        }
        if wt.branch.as_deref() == Some(branch.as_str()) || wt_canon == target_canon {
            return Ok(WorktreePrep {
                path: wt.path.clone(),
                branch: wt.branch.clone().unwrap_or(branch),
                reused: true,
            });
        }
    }

    if let Some(parent) = target_path.parent() {
        fs::create_dir_all(parent).map_err(|source| HerdrError::Io {
            context: format!("create candidate worktree parent {}", parent.display()),
            source,
        })?;
    }

    let target_str = target_path.to_string_lossy().to_string();
    if local_branch_exists(repo_path, &branch)? {
        run_git(repo_path, &["worktree", "add", &target_str, &branch])?;
    } else {
        let base_ref = resolve_base_ref(repo_path, base_branch)?;
        run_git(
            repo_path,
            &["worktree", "add", "-b", &branch, &target_str, &base_ref],
        )?;
    }

    Ok(WorktreePrep {
        path: target_path,
        branch,
        reused: false,
    })
}

/// Async-safe wrapper for [`prepare_candidate_worktree`].
pub async fn prepare_candidate_worktree_async(
    repo_path: PathBuf,
    worktree_root: PathBuf,
    branch_prefix: String,
    base_branch: String,
    task_id: String,
    task_title: String,
    candidate_index: usize,
) -> Result<WorktreePrep, HerdrError> {
    tokio::task::spawn_blocking(move || {
        prepare_candidate_worktree(
            &repo_path,
            &worktree_root,
            &branch_prefix,
            &base_branch,
            &task_id,
            &task_title,
            candidate_index,
        )
    })
    .await
    .map_err(|err| {
        HerdrError::Protocol(format!(
            "prepare_candidate_worktree blocking task panicked/cancelled: {err}"
        ))
    })?
}

/// Reports whether `branch` ends with the speculative candidate suffix `-c<digit>`.
pub fn is_candidate_branch_name(branch: &str) -> bool {
    let trimmed = branch.trim();
    let Some(idx) = trimmed.rfind("-c") else {
        return false;
    };
    let tail = &trimmed[idx + 2..];
    !tail.is_empty() && tail.bytes().all(|b| b.is_ascii_digit())
}

/// Removes an explicitly eliminated losing candidate's linked worktree and
/// deletes its candidate branch using atomic compare-and-swap `update-ref -d`.
///
/// Hard rails:
/// - Refuses main checkouts (must be a linked worktree).
/// - Refuses protected/non-candidate branches (must match `-c<digit>`).
pub fn remove_eliminated_candidate_worktree(
    repo_root: &Path,
    worktree_path: &Path,
    branch: &str,
    base_branch: &str,
) -> Result<(bool, bool), HerdrError> {
    let branch = branch.trim();
    if !branch.is_empty()
        && (is_protected_branch(repo_root, branch, base_branch)
            || !is_candidate_branch_name(branch))
    {
        return Err(HerdrError::InvalidInput(format!(
            "refusing to delete non-candidate or protected branch {branch:?}"
        )));
    }

    let mut worktree_removed = false;
    if worktree_path.exists() {
        let main_canon = canonical_or_clean(repo_root);
        let target_canon = canonical_or_clean(worktree_path);
        if main_canon == target_canon {
            return Err(HerdrError::InvalidInput(format!(
                "refusing to remove main repository checkout {}",
                worktree_path.display()
            )));
        }
        if let Some(info) = inspect_git_checkout(worktree_path) {
            if !info.is_linked_worktree {
                return Err(HerdrError::InvalidInput(format!(
                    "refusing to remove non-linked checkout {}",
                    worktree_path.display()
                )));
            }
        }
        let path_str = worktree_path.to_string_lossy().to_string();
        if run_git(repo_root, &["worktree", "remove", "--force", &path_str]).is_ok() {
            worktree_removed = true;
        } else if worktree_path.exists() {
            fs::remove_dir_all(worktree_path).map_err(|source| HerdrError::Io {
                context: format!(
                    "remove eliminated candidate dir {}",
                    worktree_path.display()
                ),
                source,
            })?;
            let _ = prune_worktrees(repo_root);
            worktree_removed = true;
        }
    }

    let mut branch_deleted = false;
    if !branch.is_empty() && local_branch_exists(repo_root, branch)? {
        let full_ref = format!("refs/heads/{branch}");
        let oid = run_git(
            repo_root,
            &["rev-parse", "--verify", &format!("{full_ref}^{{commit}}")],
        )?
        .trim()
        .to_string();
        run_git(repo_root, &["update-ref", "-d", &full_ref, &oid])?;
        branch_deleted = true;
    }

    Ok((worktree_removed, branch_deleted))
}

/// Async-safe wrapper for [`remove_eliminated_candidate_worktree`].
pub async fn remove_eliminated_candidate_worktree_async(
    repo_root: PathBuf,
    worktree_path: PathBuf,
    branch: String,
    base_branch: String,
) -> Result<(bool, bool), HerdrError> {
    tokio::task::spawn_blocking(move || {
        remove_eliminated_candidate_worktree(&repo_root, &worktree_path, &branch, &base_branch)
    })
    .await
    .map_err(|err| {
        HerdrError::Protocol(format!(
            "remove_eliminated_candidate_worktree blocking task panicked/cancelled: {err}"
        ))
    })?
}

/// Computes `git diff --stat <base_ref>...<head_sha>` for comparative review briefs.
pub fn diffstat_against_base(
    repo_root: &Path,
    base_branch: &str,
    head_sha: &str,
) -> Option<String> {
    let base_ref = resolve_base_ref(repo_root, base_branch).ok()?;
    let range = format!("{base_ref}...{head_sha}");
    let out = run_git(repo_root, &["diff", "--stat", &range]).ok()?;
    let trimmed = out.trim();
    if trimmed.is_empty() {
        None
    } else {
        Some(truncate_snippet(trimmed, HANDOFF_MAX_DIFFSTAT_BYTES))
    }
}

/// Async-safe wrapper for [`diffstat_against_base`].
pub async fn diffstat_against_base_async(
    repo_root: PathBuf,
    base_branch: String,
    head_sha: String,
) -> Option<String> {
    tokio::task::spawn_blocking(move || diffstat_against_base(&repo_root, &base_branch, &head_sha))
        .await
        .ok()
        .flatten()
}

// ---------------------------------------------------------------------------
// Rich checkpoint/resume handoff helpers (T3.4)
// ---------------------------------------------------------------------------

/// Captures a structured [`HandoffCheckpoint`] (branch, 40-char HEAD SHA,
/// worktree path, diffstat, untracked files, bounded WIP patch + SHA-256)
/// from an existing git worktree directory.
pub fn capture_handoff_git_snapshot(workdir: &Path) -> Result<HandoffCheckpoint, HerdrError> {
    let Some(info) = inspect_git_checkout(workdir) else {
        return Err(HerdrError::InvalidInput(format!(
            "{} is not a git worktree",
            workdir.display()
        )));
    };
    let head_sha = run_git(&info.toplevel, &["rev-parse", "--verify", "HEAD^{commit}"])
        .ok()
        .map(|s| s.trim().to_ascii_lowercase())
        .filter(|s| s.len() == 40);

    let diffstat = run_git(&info.toplevel, &["diff", "--stat", "HEAD"])
        .ok()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .map(|s| truncate_snippet(&s, HANDOFF_MAX_DIFFSTAT_BYTES));

    let untracked_files: Vec<String> = run_git(
        &info.toplevel,
        &["ls-files", "--others", "--exclude-standard"],
    )
    .ok()
    .map(|raw| {
        raw.lines()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .take(HANDOFF_MAX_LIST_ITEMS)
            .map(ToString::to_string)
            .collect()
    })
    .unwrap_or_default();

    let raw_patch = run_git(&info.toplevel, &["diff", "HEAD"]).unwrap_or_default();
    let (wip_patch, wip_patch_sha256, wip_patch_truncated) = if raw_patch.is_empty() {
        (None, None, false)
    } else {
        let digest = sha256_hex(raw_patch.as_bytes());
        if raw_patch.len() > HANDOFF_MAX_WIP_PATCH_BYTES {
            let mut end = HANDOFF_MAX_WIP_PATCH_BYTES;
            while end > 0 && !raw_patch.is_char_boundary(end) {
                end -= 1;
            }
            (Some(raw_patch[..end].to_string()), Some(digest), true)
        } else {
            (Some(raw_patch), Some(digest), false)
        }
    };

    Ok(HandoffCheckpoint {
        branch: info.branch,
        head_sha,
        worktree_path: Some(clean_posix_path(&info.toplevel.to_string_lossy())),
        diffstat,
        untracked_files,
        wip_patch,
        wip_patch_sha256,
        wip_patch_truncated,
        failing_tests: Vec::new(),
        receipt_ids: Vec::new(),
    })
}

/// Async-safe wrapper for [`capture_handoff_git_snapshot`].
pub async fn capture_handoff_git_snapshot_async(
    workdir: PathBuf,
) -> Result<HandoffCheckpoint, HerdrError> {
    tokio::task::spawn_blocking(move || capture_handoff_git_snapshot(&workdir))
        .await
        .map_err(|err| {
            HerdrError::Protocol(format!(
                "capture_handoff_git_snapshot blocking task panicked/cancelled: {err}"
            ))
        })?
}

/// Safely applies a [`HandoffCheckpoint`]'s WIP patch onto a clean continuation
/// worktree. Never overwrites dirty changes and degrades cleanly (returning
/// `Ok((false, reason))`) when a patch is truncated or conflicts with HEAD.
pub fn apply_handoff_checkpoint_to_worktree(
    worktree_path: &Path,
    checkpoint: &HandoffCheckpoint,
) -> Result<(bool, String), HerdrError> {
    let Some(ref patch) = checkpoint.wip_patch else {
        return Ok((false, "handoff has no WIP patch to apply".to_string()));
    };
    if patch.is_empty() {
        return Ok((false, "handoff WIP patch is empty".to_string()));
    }
    if checkpoint.wip_patch_truncated {
        return Ok((
            false,
            "handoff WIP patch was truncated (>64 KiB); inspect source branch/worktree manually"
                .to_string(),
        ));
    }
    if let Some(ref expected_sha) = checkpoint.wip_patch_sha256 {
        let actual = sha256_hex(patch.as_bytes());
        if &actual != expected_sha {
            return Ok((
                false,
                "handoff WIP patch SHA-256 mismatch; skipped auto-apply".to_string(),
            ));
        }
    }

    let dirty = inspect_worktree_dirty(worktree_path)?;
    if dirty.is_dirty() {
        return Ok((
            false,
            format!(
                "continuation worktree already has local changes ({}); skipped auto-apply to avoid clobbering",
                dirty.describe()
            ),
        ));
    }

    // Write patch to a temporary file inside the system temp dir and apply cleanly.
    let nanos = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_nanos())
        .unwrap_or(0);
    let patch_file =
        std::env::temp_dir().join(format!("qm-handoff-{}-{nanos}.patch", std::process::id()));
    fs::write(&patch_file, patch.as_bytes()).map_err(|source| HerdrError::Io {
        context: format!("write temp handoff patch {}", patch_file.display()),
        source,
    })?;
    let patch_path_str = patch_file.to_string_lossy().to_string();

    let apply_res = run_git(worktree_path, &["apply", "--3way", &patch_path_str])
        .or_else(|_| run_git(worktree_path, &["apply", &patch_path_str]));
    let _ = fs::remove_file(&patch_file);

    match apply_res {
        Ok(_) => Ok((
            true,
            "applied handoff WIP patch cleanly to continuation worktree".to_string(),
        )),
        Err(err) => Ok((
            false,
            format!("could not cleanly auto-apply handoff WIP patch: {err}"),
        )),
    }
}

/// Async-safe wrapper for [`apply_handoff_checkpoint_to_worktree`].
pub async fn apply_handoff_checkpoint_to_worktree_async(
    worktree_path: PathBuf,
    checkpoint: HandoffCheckpoint,
) -> Result<(bool, String), HerdrError> {
    tokio::task::spawn_blocking(move || {
        apply_handoff_checkpoint_to_worktree(&worktree_path, &checkpoint)
    })
    .await
    .map_err(|err| {
        HerdrError::Protocol(format!(
            "apply_handoff_checkpoint_to_worktree blocking task panicked/cancelled: {err}"
        ))
    })?
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_worktree_porcelain_output() {
        let raw = "\
worktree /home/tj/src/herdr-quartermaster
HEAD 0123456789abcdef0123456789abcdef01234567
branch refs/heads/main

worktree /data/worktrees/herdr-quartermaster/t-abc123-fix
HEAD fedcba9876543210fedcba9876543210fedcba98
branch refs/heads/tj/t-abc123-fix

worktree /data/worktrees/herdr-quartermaster/stale
HEAD 1111111111111111111111111111111111111111
detached
prunable gitdir file points to non-existent location
";
        let list = parse_worktree_porcelain(raw);
        assert_eq!(list.len(), 3);
        assert_eq!(list[0].branch.as_deref(), Some("main"));
        assert!(!list[0].is_prunable);
        assert_eq!(list[1].branch.as_deref(), Some("tj/t-abc123-fix"));
        assert!(list[2].is_detached);
        assert!(list[2].is_prunable);
    }

    #[test]
    fn computes_desktop_worktree_target_path() {
        let path = worktree_target_path(
            Path::new("/data/worktrees"),
            Path::new("/home/tj/src/herdr-quartermaster/"),
            "tj/t-abc123-dispatch",
        )
        .unwrap();
        assert_eq!(
            path,
            PathBuf::from("/data/worktrees/herdr-quartermaster/tj-t-abc123-dispatch")
        );
    }

    #[test]
    fn run_command_with_timeout_kills_hung_subprocess_and_returns_timeout() {
        let start = Instant::now();
        let mut cmd = Command::new("sh");
        cmd.args(["-c", "sleep 30"]);
        let err = run_command_with_timeout(
            &mut cmd,
            "sh -c sleep 30".to_string(),
            Duration::from_millis(100),
        )
        .expect_err("hung subprocess must time out");
        let elapsed = start.elapsed();
        assert!(
            matches!(err, HerdrError::GitTimeout { timeout, .. } if timeout == Duration::from_millis(100)),
            "expected GitTimeout, got {err:?}"
        );
        assert!(
            elapsed < Duration::from_secs(3),
            "timed-out child must be killed promptly, took {elapsed:?}"
        );
    }

    #[tokio::test]
    async fn run_git_async_times_out_without_blocking_tokio_runtime() {
        let tmp = std::env::temp_dir().join(format!("qm-herdr-git-timeout-{}", std::process::id()));
        let _ = fs::create_dir_all(&tmp);

        // Concurrent Tokio timer task verifies worker threads stay responsive
        // while the hung git subprocess runs on the blocking pool.
        let tick_handle = tokio::spawn(async {
            let mut ticks = 0usize;
            for _ in 0..5 {
                tokio::time::sleep(Duration::from_millis(20)).await;
                ticks += 1;
            }
            ticks
        });

        let start = Instant::now();
        let err = run_git_async(
            tmp.clone(),
            vec![
                "-c".to_string(),
                "alias.hang=!sleep 30".to_string(),
                "hang".to_string(),
            ],
            Duration::from_millis(150),
        )
        .await
        .expect_err("hung git command must time out");
        let elapsed = start.elapsed();

        let ticks = tick_handle.await.expect("tick task completed");
        assert_eq!(ticks, 5);
        assert!(
            matches!(err, HerdrError::GitTimeout { .. }),
            "expected GitTimeout, got {err:?}"
        );
        assert!(
            elapsed < Duration::from_secs(3),
            "git timeout should fire promptly, took {elapsed:?}"
        );
        let _ = fs::remove_dir_all(&tmp);
    }

    #[test]
    fn readonly_review_worktree_pins_head_sha_blocks_writes_and_cleans_up_safely() {
        let base = std::env::temp_dir().join(format!(
            "qm-herdr-ro-review-{}-{}",
            std::process::id(),
            Instant::now().elapsed().as_nanos()
        ));
        let repo = base.join("demo-repo");
        let wt_root = base.join("worktrees");
        fs::create_dir_all(&repo).unwrap();
        fs::create_dir_all(&wt_root).unwrap();

        let git = |dir: &Path, args: &[&str]| {
            let out = Command::new("git")
                .arg("-C")
                .arg(dir)
                .args(args)
                .output()
                .expect("run git");
            assert!(
                out.status.success(),
                "git {:?} failed: {}",
                args,
                String::from_utf8_lossy(&out.stderr)
            );
            String::from_utf8_lossy(&out.stdout).trim().to_string()
        };

        git(&repo, &["init", "-b", "main"]);
        git(&repo, &["config", "user.email", "test@example.com"]);
        git(&repo, &["config", "user.name", "Test"]);
        fs::write(repo.join("README.md"), "v1\n").unwrap();
        git(&repo, &["add", "README.md"]);
        git(&repo, &["commit", "-m", "initial"]);

        let worker_prep =
            prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-ro1234", "ro test").unwrap();
        fs::write(worker_prep.path.join("README.md"), "v2 committed\n").unwrap();
        git(&worker_prep.path, &["add", "README.md"]);
        git(&worker_prep.path, &["commit", "-m", "worker commit"]);
        let head_sha = git(&worker_prep.path, &["rev-parse", "HEAD"]);

        // Leave dirty untracked + modified files in the worker's worktree.
        fs::write(worker_prep.path.join("README.md"), "v3 uncommitted dirty\n").unwrap();
        fs::write(worker_prep.path.join("scratch.txt"), "untracked\n").unwrap();

        // Create detached read-only review worktree pinned to exact `head_sha`.
        let rev_path =
            prepare_readonly_review_worktree(&repo, &wt_root, "t-ro1234", 1, &head_sha).unwrap();
        assert!(is_review_worktree_path(&rev_path));
        assert_eq!(git(&rev_path, &["rev-parse", "HEAD"]), head_sha);
        assert_eq!(
            fs::read_to_string(rev_path.join("README.md")).unwrap(),
            "v2 committed\n",
            "reviewer must see exact committed head_sha without worker's dirty edits"
        );
        assert!(
            !rev_path.join("scratch.txt").exists(),
            "reviewer must not see worker's untracked scratch files"
        );

        // On Unix, verify write permission bits are stripped (and writing fails when non-root).
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let file_mode = fs::metadata(rev_path.join("README.md"))
                .unwrap()
                .permissions()
                .mode();
            assert_eq!(
                file_mode & 0o222,
                0,
                "reviewer files must have no write bits"
            );
            let dir_mode = fs::metadata(&rev_path).unwrap().permissions().mode();
            assert_eq!(dir_mode & 0o222, 0, "reviewer dir must have no write bits");
            if std::env::var("USER").as_deref() != Ok("root") {
                assert!(
                    fs::write(rev_path.join("README.md"), "mutated").is_err(),
                    "reviewer worktree files must be read-only"
                );
                assert!(
                    fs::write(rev_path.join("new-file.txt"), "mutated").is_err(),
                    "reviewer worktree directory must be read-only"
                );
            }
        }

        // list_task_review_worktrees finds it, and remove_readonly_review_worktree refuses worker worktrees.
        let listed = list_task_review_worktrees(&repo, "t-ro1234").unwrap();
        assert_eq!(listed.len(), 1);
        assert!(remove_readonly_review_worktree(&repo, &worker_prep.path).is_err());

        // Safe cleanup removes the read-only review worktree cleanly.
        assert!(remove_readonly_review_worktree(&repo, &rev_path).unwrap());
        assert!(!rev_path.exists());

        // Also test `inspect_git_worktree_state` on the worker worktree.
        let gs = inspect_git_worktree_state(&worker_prep.path, "main").expect("git state");
        assert_eq!(gs.head_sha, head_sha);
        assert_eq!(gs.ahead, 1);
        assert_eq!(gs.behind, 0);
        assert!(gs.is_dirty());
        assert_eq!(gs.unstaged, 1);
        assert_eq!(gs.untracked, 1);
        assert!(!gs.recent_commits.is_empty());
        assert!(gs.recent_commits[0].contains("worker commit"));

        let _ = fs::remove_dir_all(&base);
    }

    #[test]
    fn candidate_worktrees_isolate_branches_and_safely_remove_eliminated_losers() {
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let base =
            std::env::temp_dir().join(format!("qm-cand-wt-test-{}-{nanos}", std::process::id()));
        let repo = base.join("demo");
        let wt_root = base.join("worktrees");
        fs::create_dir_all(&repo).unwrap();

        let git = |dir: &Path, args: &[&str]| {
            let out = Command::new("git")
                .arg("-C")
                .arg(dir)
                .args(args)
                .output()
                .unwrap();
            assert!(
                out.status.success(),
                "git {:?} failed: {}",
                args,
                String::from_utf8_lossy(&out.stderr)
            );
        };
        git(&repo, &["init", "-b", "main"]);
        git(&repo, &["config", "user.name", "Test"]);
        git(&repo, &["config", "user.email", "test@example.com"]);
        fs::write(repo.join("lib.rs"), "pub fn v() -> i32 { 0 }\n").unwrap();
        git(&repo, &["add", "lib.rs"]);
        git(&repo, &["commit", "-m", "initial"]);

        let c1 = prepare_candidate_worktree(
            &repo,
            &wt_root,
            "tj/",
            "main",
            "t-cnd001",
            "Build cache",
            1,
        )
        .unwrap();
        let c2 = prepare_candidate_worktree(
            &repo,
            &wt_root,
            "tj/",
            "main",
            "t-cnd001",
            "Build cache",
            2,
        )
        .unwrap();
        assert!(!c1.reused);
        assert!(!c2.reused);
        assert_ne!(c1.path, c2.path);
        assert!(c1.branch.ends_with("-c1"));
        assert!(c2.branch.ends_with("-c2"));
        assert!(is_candidate_branch_name(&c1.branch));
        assert!(!is_candidate_branch_name("main"));
        assert!(!is_candidate_branch_name("tj/t-cnd001-build-cache"));

        // Re-running reuses existing candidate worktree.
        let c1_reused = prepare_candidate_worktree(
            &repo,
            &wt_root,
            "tj/",
            "main",
            "t-cnd001",
            "Build cache",
            1,
        )
        .unwrap();
        assert!(c1_reused.reused);
        assert_eq!(c1_reused.path, c1.path);

        // Hard rail: refuses removing main checkout or non-candidate branch.
        assert!(remove_eliminated_candidate_worktree(&repo, &repo, "main", "main").is_err());
        assert!(
            remove_eliminated_candidate_worktree(&repo, &c1.path, "tj/regular-branch", "main")
                .is_err()
        );

        // Commit on c1 and verify diffstat_against_base works, then remove eliminated c1.
        fs::write(c1.path.join("lib.rs"), "pub fn v() -> i32 { 42 }\n").unwrap();
        git(&c1.path, &["add", "lib.rs"]);
        git(&c1.path, &["commit", "-m", "candidate 1 impl"]);
        let c1_head = run_git(&c1.path, &["rev-parse", "HEAD"])
            .unwrap()
            .trim()
            .to_string();
        let ds = diffstat_against_base(&repo, "main", &c1_head).expect("diffstat");
        assert!(ds.contains("lib.rs"));

        let (wt_rm, br_del) =
            remove_eliminated_candidate_worktree(&repo, &c1.path, &c1.branch, "main").unwrap();
        assert!(wt_rm);
        assert!(br_del);
        assert!(!c1.path.exists());
        assert!(!local_branch_exists(&repo, &c1.branch).unwrap());
        // Winner c2 remains intact.
        assert!(c2.path.exists());
        assert!(local_branch_exists(&repo, &c2.branch).unwrap());

        let _ = fs::remove_dir_all(&base);
    }

    #[test]
    fn handoff_git_snapshot_captures_and_applies_wip_patch_safely() {
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let base =
            std::env::temp_dir().join(format!("qm-handoff-wt-test-{}-{nanos}", std::process::id()));
        let repo = base.join("demo");
        let wt_root = base.join("worktrees");
        fs::create_dir_all(&repo).unwrap();

        let git = |dir: &Path, args: &[&str]| {
            let out = Command::new("git")
                .arg("-C")
                .arg(dir)
                .args(args)
                .output()
                .unwrap();
            assert!(out.status.success());
        };
        git(&repo, &["init", "-b", "main"]);
        git(&repo, &["config", "user.name", "Test"]);
        git(&repo, &["config", "user.email", "test@example.com"]);
        fs::write(repo.join("app.rs"), "fn main() { println!(\"v1\"); }\n").unwrap();
        git(&repo, &["add", "app.rs"]);
        git(&repo, &["commit", "-m", "init"]);

        let wt1 =
            prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-ho0001", "Source").unwrap();
        fs::write(
            wt1.path.join("app.rs"),
            "fn main() { println!(\"v2 wip\"); }\n",
        )
        .unwrap();
        fs::write(wt1.path.join("notes.tmp"), "scratch\n").unwrap();

        let cp = capture_handoff_git_snapshot(&wt1.path).unwrap();
        assert_eq!(cp.branch.as_deref(), Some(wt1.branch.as_str()));
        assert_eq!(cp.head_sha.as_ref().map(String::len), Some(40));
        assert!(cp.diffstat.as_deref().unwrap_or("").contains("app.rs"));
        assert!(cp.untracked_files.contains(&"notes.tmp".to_string()));
        assert!(cp.wip_patch.as_deref().unwrap_or("").contains("v2 wip"));
        assert!(cp.wip_patch_sha256.is_some());
        assert!(!cp.wip_patch_truncated);

        // Apply onto a fresh clean continuation worktree -> succeeds!
        let wt2 =
            prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-ho0002", "Continue").unwrap();
        let (applied, note) = apply_handoff_checkpoint_to_worktree(&wt2.path, &cp).unwrap();
        assert!(applied, "expected WIP patch apply, got: {note}");
        assert_eq!(
            fs::read_to_string(wt2.path.join("app.rs")).unwrap(),
            "fn main() { println!(\"v2 wip\"); }\n"
        );

        // Applying again to a now-dirty worktree refuses to clobber and returns Ok((false, ...)).
        let (applied_again, skip_note) =
            apply_handoff_checkpoint_to_worktree(&wt2.path, &cp).unwrap();
        assert!(!applied_again);
        assert!(skip_note.contains("already has local changes"));

        // Tampered SHA-256 refuses auto-apply.
        let wt3 =
            prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-ho0003", "Tampered").unwrap();
        let mut bad_cp = cp.clone();
        bad_cp.wip_patch_sha256 = Some("0".repeat(64));
        let (bad_applied, bad_note) =
            apply_handoff_checkpoint_to_worktree(&wt3.path, &bad_cp).unwrap();
        assert!(!bad_applied);
        assert!(bad_note.contains("SHA-256 mismatch"));

        let _ = fs::remove_dir_all(&base);
    }
}
