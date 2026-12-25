//! Deterministic fault-injecting git worktree & conformance-gate simulator
//! implementing [`qm_orchestrator::WorktreePreparer`] and
//! [`qm_orchestrator::GateRunner`].

use std::collections::{BTreeMap, VecDeque};
use std::path::{Path, PathBuf};
use std::sync::Mutex;
use std::time::Duration;

use qm_core::{branch_for_task, sanitize_slug, sanitize_worktree_branch, sha256_hex};
use qm_herdr::{BoxFuture, HerdrError, WorktreePrep, REVIEW_WORKTREE_DIR_PREFIX};
use qm_orchestrator::{GateCommandOutput, GateRunner, OrchestratorError, WorktreePreparer};

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SimWorktree {
    pub path: String,
    pub branch: String,
    pub head_sha: String,
    pub dirty: bool,
    pub unmerged: bool,
    pub is_main_checkout: bool,
    pub is_readonly_review: bool,
    pub disappeared: bool,
    pub removed: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RemovedWorktreeRecord {
    pub path: String,
    pub was_dirty: bool,
    pub was_unmerged: bool,
    pub was_main_checkout: bool,
    pub was_readonly_review: bool,
}

#[derive(Debug)]
struct GitInner {
    worktrees: BTreeMap<String, SimWorktree>,
    removed_history: Vec<RemovedWorktreeRecord>,
    locked_index: bool,
    gate_outcomes: VecDeque<(i32, String)>,
    commit_counter: u64,
}

#[derive(Debug)]
pub struct FaultInjectingGit {
    inner: Mutex<GitInner>,
}

impl Default for FaultInjectingGit {
    fn default() -> Self {
        Self::new()
    }
}

impl FaultInjectingGit {
    pub fn new() -> Self {
        Self {
            inner: Mutex::new(GitInner {
                worktrees: BTreeMap::new(),
                removed_history: Vec::new(),
                locked_index: false,
                gate_outcomes: VecDeque::new(),
                commit_counter: 1,
            }),
        }
    }

    pub fn set_locked_index(&self, locked: bool) {
        self.inner.lock().unwrap().locked_index = locked;
    }

    pub fn enqueue_gate_outcome(&self, exit_code: i32, output: impl Into<String>) {
        self.inner
            .lock()
            .unwrap()
            .gate_outcomes
            .push_back((exit_code, output.into()));
    }

    pub fn next_head_sha(&self) -> String {
        let mut g = self.inner.lock().unwrap();
        let n = g.commit_counter;
        g.commit_counter += 1;
        let digest = sha256_hex(format!("sim-commit-{n}").as_bytes());
        digest[..40].to_string()
    }

    pub fn mark_dirty(&self, path: &str, dirty: bool) {
        if let Some(wt) = self.inner.lock().unwrap().worktrees.get_mut(path) {
            if !wt.is_readonly_review {
                wt.dirty = dirty;
            }
        }
    }

    pub fn mark_merged(&self, path: &str, merged: bool) {
        if let Some(wt) = self.inner.lock().unwrap().worktrees.get_mut(path) {
            wt.unmerged = !merged;
        }
    }

    pub fn mark_disappeared(&self, path: &str) {
        if let Some(wt) = self.inner.lock().unwrap().worktrees.get_mut(path) {
            wt.disappeared = true;
        }
    }

    pub fn commit_on_worktree(&self, path: &str) -> Option<String> {
        let sha = self.next_head_sha();
        let mut g = self.inner.lock().unwrap();
        let wt = g.worktrees.get_mut(path)?;
        if wt.is_readonly_review {
            return None;
        }
        wt.head_sha = sha.clone();
        wt.dirty = false;
        wt.unmerged = true;
        Some(sha)
    }

    /// Creates a detached read-only review worktree pinned to `head_sha`,
    /// completely isolated from any dirty edits in the worker's worktree.
    pub fn prepare_readonly_review_worktree(
        &self,
        repo: &str,
        task_id: &str,
        round: i32,
        head_sha: &str,
    ) -> Result<SimWorktree, HerdrError> {
        let mut g = self.inner.lock().unwrap();
        if g.locked_index {
            return Err(HerdrError::Git {
                command: "git worktree add --detach".to_string(),
                stderr: "fatal: Unable to create index.lock: File exists".to_string(),
            });
        }
        let path = format!(
            "/sim/worktrees/{repo}/{REVIEW_WORKTREE_DIR_PREFIX}{}-r{round}",
            sanitize_slug(task_id)
        );
        let wt = SimWorktree {
            path: path.clone(),
            branch: format!("detached@{}", &head_sha[..head_sha.len().min(10)]),
            head_sha: head_sha.to_string(),
            dirty: false,
            unmerged: false,
            is_main_checkout: false,
            is_readonly_review: true,
            disappeared: false,
            removed: false,
        };
        g.worktrees.insert(path, wt.clone());
        Ok(wt)
    }

    /// Attempts to write to a worktree — always fails for detached read-only
    /// reviewer worktrees!
    pub fn try_mutate_worktree(&self, path: &str) -> Result<(), String> {
        let mut g = self.inner.lock().unwrap();
        let wt = g
            .worktrees
            .get_mut(path)
            .ok_or_else(|| format!("worktree {path} not found"))?;
        if wt.is_readonly_review {
            return Err(format!("permission denied: {path} is a read-only review worktree"));
        }
        wt.dirty = true;
        Ok(())
    }

    /// Safe cleanup rail: refuses to remove dirty, unmerged, or main checkouts.
    pub fn safe_cleanup_worktree(&self, path: &str) -> Result<bool, String> {
        let mut g = self.inner.lock().unwrap();
        if g.locked_index {
            return Err("git index.lock held".to_string());
        }
        let Some(wt) = g.worktrees.get_mut(path) else {
            return Ok(false);
        };
        if wt.removed || wt.disappeared {
            return Ok(false);
        }
        if wt.is_main_checkout {
            return Err("preserved: main checkout".to_string());
        }
        if !wt.is_readonly_review && (wt.dirty || wt.unmerged) {
            return Err(format!(
                "preserved: dirty={} unmerged={}",
                wt.dirty, wt.unmerged
            ));
        }
        let rec = RemovedWorktreeRecord {
            path: wt.path.clone(),
            was_dirty: wt.dirty,
            was_unmerged: wt.unmerged,
            was_main_checkout: wt.is_main_checkout,
            was_readonly_review: wt.is_readonly_review,
        };
        wt.removed = true;
        g.removed_history.push(rec);
        Ok(true)
    }

    pub fn worktree(&self, path: &str) -> Option<SimWorktree> {
        self.inner.lock().unwrap().worktrees.get(path).cloned()
    }

    pub fn removed_history(&self) -> Vec<RemovedWorktreeRecord> {
        self.inner.lock().unwrap().removed_history.clone()
    }
}

impl WorktreePreparer for FaultInjectingGit {
    fn prepare(
        &self,
        repo_path: &Path,
        worktree_root: &Path,
        branch_prefix: &str,
        _base_branch: &str,
        task_id: &str,
        task_title: &str,
    ) -> Result<WorktreePrep, HerdrError> {
        let mut g = self.inner.lock().unwrap();
        if g.locked_index {
            return Err(HerdrError::Git {
                command: "git worktree add".to_string(),
                stderr: "fatal: index.lock exists".to_string(),
            });
        }
        let branch = branch_for_task(branch_prefix, task_id, task_title);
        let repo_name = repo_path
            .file_name()
            .and_then(|s| s.to_str())
            .unwrap_or("repo");
        let path = worktree_root
            .join(repo_name)
            .join(sanitize_worktree_branch(&branch));
        let path_str = path.to_string_lossy().to_string();
        if let Some(existing) = g.worktrees.get(&path_str) {
            if !existing.removed && !existing.disappeared {
                return Ok(WorktreePrep {
                    path: PathBuf::from(&existing.path),
                    branch: existing.branch.clone(),
                    reused: true,
                });
            }
        }
        let n = g.commit_counter;
        g.commit_counter += 1;
        let head_sha = sha256_hex(format!("sim-init-{n}").as_bytes())[..40].to_string();
        g.worktrees.insert(
            path_str.clone(),
            SimWorktree {
                path: path_str,
                branch: branch.clone(),
                head_sha,
                dirty: false,
                unmerged: false,
                is_main_checkout: false,
                is_readonly_review: false,
                disappeared: false,
                removed: false,
            },
        );
        Ok(WorktreePrep {
            path,
            branch,
            reused: false,
        })
    }
}

impl GateRunner for FaultInjectingGit {
    fn run_command<'a>(
        &'a self,
        _workdir: &'a Path,
        _cmd: &'a str,
        _timeout: Duration,
    ) -> BoxFuture<'a, Result<GateCommandOutput, OrchestratorError>> {
        Box::pin(async move {
            let mut g = self.inner.lock().unwrap();
            let (exit_code, msg) = g
                .gate_outcomes
                .pop_front()
                .unwrap_or((0, "ok".to_string()));
            let (stdout, stderr) = if exit_code == 0 {
                (msg.into_bytes(), Vec::new())
            } else {
                (Vec::new(), msg.into_bytes())
            };
            Ok(GateCommandOutput {
                exit_code,
                stdout,
                stderr,
                duration_ms: 5,
                timed_out: false,
            })
        })
    }
}
