use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;

use qm_core::{branch_for_task, clean_posix_path, is_branch_for_task, sanitize_worktree_branch};

use crate::error::HerdrError;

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

fn canonical_or_clean(path: &Path) -> String {
    if let Ok(canon) = fs::canonicalize(path) {
        return clean_posix_path(&canon.to_string_lossy());
    }
    clean_posix_path(&path.to_string_lossy())
}

fn local_branch_exists(repo_path: &Path, branch: &str) -> Result<bool, HerdrError> {
    let full_ref = format!("refs/heads/{branch}");
    let out = git_command(repo_path)
        .args(["show-ref", "--verify", "--quiet", &full_ref])
        .output()
        .map_err(|source| HerdrError::Io {
            context: format!("run git show-ref in {}", repo_path.display()),
            source,
        })?;
    Ok(out.status.success())
}

fn ref_resolves_to_commit(repo_path: &Path, git_ref: &str) -> Result<bool, HerdrError> {
    let spec = format!("{git_ref}^{{commit}}");
    let out = git_command(repo_path)
        .args(["rev-parse", "--verify", "--quiet", &spec])
        .output()
        .map_err(|source| HerdrError::Io {
            context: format!("run git rev-parse in {}", repo_path.display()),
            source,
        })?;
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

fn run_git(repo_path: &Path, args: &[&str]) -> Result<String, HerdrError> {
    let output = git_command(repo_path)
        .args(args)
        .output()
        .map_err(|source| HerdrError::Io {
            context: format!("run git {} in {}", args.join(" "), repo_path.display()),
            source,
        })?;
    if !output.status.success() {
        return Err(HerdrError::Git {
            command: format!("git -C {} {}", repo_path.display(), args.join(" ")),
            stderr: String::from_utf8_lossy(&output.stderr).to_string(),
        });
    }
    Ok(String::from_utf8_lossy(&output.stdout).to_string())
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
}
