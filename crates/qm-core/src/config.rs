use std::collections::BTreeMap;
use std::time::Duration;

use serde::{Deserialize, Serialize};

use crate::cleanup::DEFAULT_CLEANUP_IDLE_GRACE_SECS;
use crate::error::DomainError;
use crate::ids::clean_posix_path;
use crate::telemetry::LoopGuardConfig;
use crate::time::parse_duration_seconds;

/// Default agent kind when `worker_agent` is unset (or legacy `"auto"`, since
/// quota routing is dropped in the Rust reimplementation).
pub const DEFAULT_WORKER_AGENT: &str = "claude";

/// Default base branch when `base_branch` is unset in `config.toml`.
pub const DEFAULT_BASE_BRANCH: &str = "main";

/// Lenient representation of `~/.config/quartermaster/config.toml` capturing the
/// sections needed by the Rust CLI while tolerating unknown keys and tables.
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct QmConfig {
    #[serde(default)]
    pub repo: Option<String>,
    #[serde(default)]
    pub worker_agent: Option<String>,
    #[serde(default)]
    pub base_branch: Option<String>,
    #[serde(default)]
    pub branch_prefix: Option<String>,
    #[serde(default)]
    pub herdr_socket: Option<String>,
    #[serde(default)]
    pub repos: BTreeMap<String, String>,
    #[serde(default)]
    pub profiles: BTreeMap<String, ProfileEntry>,
    #[serde(default)]
    pub store: Option<StoreSection>,
    #[serde(default)]
    pub worktrees: Option<WorktreesSection>,
    #[serde(default)]
    pub cleanup: Option<CleanupSection>,
    #[serde(default)]
    pub loop_guard: Option<LoopGuardSection>,
    #[serde(default)]
    pub agents: BTreeMap<String, AgentSection>,
    #[serde(default)]
    pub roles: BTreeMap<String, RoleSection>,
    #[serde(default)]
    pub schedules: BTreeMap<String, ScheduleConfig>,
    #[serde(default)]
    pub review_gates: BTreeMap<String, ReviewGateSection>,
    #[serde(default)]
    pub desk: Option<DeskSection>,
    #[serde(default)]
    pub assistant: Option<AssistantSection>,
}

/// `[desk]` section of `config.toml` (lenient).
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct DeskSection {
    #[serde(default)]
    pub bind: Option<String>,
    #[serde(default)]
    pub socket_path: Option<String>,
    #[serde(default)]
    pub tailscaled_socket: Option<String>,
    #[serde(default)]
    pub allowed_devices: Vec<String>,
    #[serde(default)]
    pub trust_loopback_proxy_headers: bool,
    #[serde(default)]
    pub auth: Option<DeskAuthSection>,
}

/// `[desk.auth]` section of `config.toml` configuring WebAuthn passkeys &
/// Tailscale device allowlist.
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct DeskAuthSection {
    /// Passkey enforcement policy: `"high_risk"` (default), `"every_send"`, or `"off"`.
    #[serde(default)]
    pub passkey_policy: Option<String>,
    /// Minimum risk class (4..=8) requiring a passkey under `"high_risk"` (default: 7).
    #[serde(default)]
    pub passkey_threshold: Option<u8>,
    /// WebAuthn Relying Party ID (e.g. `"desktop.shire-mizar.ts.net"` or `"localhost"`).
    #[serde(default)]
    pub rp_id: Option<String>,
    /// WebAuthn Relying Party Origin URL (e.g. `"https://desktop.shire-mizar.ts.net:8642"`).
    #[serde(default)]
    pub rp_origin: Option<String>,
    /// Optional device allowlist merged with `[desk].allowed_devices`.
    #[serde(default)]
    pub allowed_devices: Vec<String>,
}

/// `[assistant]` section of `config.toml` (lenient).
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct AssistantSection {
    #[serde(default)]
    pub runner: Option<String>,
    #[serde(default)]
    pub model: Option<String>,
    #[serde(default)]
    pub disposable_sessions: Option<bool>,
    #[serde(default)]
    pub parallel_lanes: Option<usize>,
    #[serde(default)]
    pub rotate_threshold_tokens: Option<u64>,
    #[serde(default)]
    pub context_budget_chars: Option<usize>,
    #[serde(default)]
    pub mcp_mux_url: Option<String>,
    #[serde(default)]
    pub mcp_mux_env_file: Option<String>,
    #[serde(default)]
    pub email_adapter: Option<String>,
    #[serde(default)]
    pub gws_bin: Option<String>,
    #[serde(default)]
    pub gh_bin: Option<String>,
    #[serde(default)]
    pub watch_concurrency: Option<usize>,
    #[serde(default)]
    pub watch_probe_timeout_secs: Option<u64>,
    #[serde(default)]
    pub notify_cooldown_secs: Option<u64>,
    #[serde(default)]
    pub quiet_hours: Option<crate::watches::QuietHoursConfig>,
    #[serde(default)]
    pub notify_send_bin: Option<String>,
    #[serde(default)]
    pub vapid_public_key: Option<String>,
    #[serde(default)]
    pub vapid_private_key_file: Option<String>,
    #[serde(default)]
    pub vapid_subject: Option<String>,
    #[serde(default)]
    pub skills_dir: Option<String>,
    #[serde(default)]
    pub tier2_budget_chars: Option<usize>,
}

/// One deterministic pre-review command gate configured under
/// `[[review_gates.<repo>.commands]]`.
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct ReviewGateCommand {
    /// Short human-readable gate name (e.g. `"cargo-test"`, `"clippy"`).
    pub name: String,
    /// Shell command executed inside the isolated checkout at `head_sha`.
    pub cmd: String,
    /// Optional per-command timeout in seconds (overrides section default).
    #[serde(default)]
    pub timeout_seconds: Option<u64>,
}

/// `[review_gates.<repo_key>]` (or `[review_gates.default]`) section of `config.toml`.
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct ReviewGateSection {
    /// Require the worker's worktree (when present) to have no uncommitted changes.
    #[serde(default)]
    pub require_clean_worktree: bool,
    /// Run `git diff --check` / `git show --check <head_sha>` to catch whitespace/conflict markers.
    #[serde(default)]
    pub git_diff_check: bool,
    /// Default timeout in seconds for each command gate (default: 300s).
    #[serde(default)]
    pub timeout_seconds: Option<u64>,
    /// Ordered deterministic commands executed before dispatching an LLM reviewer.
    #[serde(default)]
    pub commands: Vec<ReviewGateCommand>,
}

impl ReviewGateSection {
    pub fn is_empty(&self) -> bool {
        !self.require_clean_worktree && !self.git_diff_check && self.commands.is_empty()
    }

    pub fn default_timeout_secs(&self) -> u64 {
        self.timeout_seconds.unwrap_or(300).max(1)
    }
}

/// `[roles.<name>]` section of `config.toml`.
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct RoleSection {
    #[serde(default)]
    pub worktree: Option<bool>,
    #[serde(default)]
    pub agent: Option<String>,
    #[serde(default)]
    pub model: Option<String>,
    #[serde(default)]
    pub brief: Option<String>,
    #[serde(default)]
    pub instructions: Option<String>,
    #[serde(default)]
    pub instructions_file: Option<String>,
}

fn default_true() -> bool {
    true
}

/// `[schedules.<name>]` section of `config.toml`.
#[derive(Debug, Clone, Deserialize, Serialize, PartialEq, Eq)]
pub struct ScheduleConfig {
    #[serde(default = "default_true")]
    pub enabled: bool,
    #[serde(default)]
    pub cron: Option<String>,
    #[serde(default)]
    pub every: Option<String>,
    #[serde(default)]
    pub timezone: Option<String>,
    #[serde(default)]
    pub title: Option<String>,
    #[serde(default)]
    pub description: Option<String>,
    #[serde(default)]
    pub description_file: Option<String>,
    #[serde(default)]
    pub repo: Option<String>,
    #[serde(default)]
    pub role: Option<String>,
    #[serde(default)]
    pub agent: Option<String>,
    #[serde(default)]
    pub model: Option<String>,
    #[serde(default)]
    pub priority: Option<i32>,
    #[serde(default)]
    pub labels: Vec<String>,
    #[serde(default)]
    pub lock: Option<String>,
    #[serde(default)]
    pub auto_dispatch: bool,
}

impl Default for ScheduleConfig {
    fn default() -> Self {
        Self {
            enabled: true,
            cron: None,
            every: None,
            timezone: None,
            title: None,
            description: None,
            description_file: None,
            repo: None,
            role: None,
            agent: None,
            model: None,
            priority: None,
            labels: Vec::new(),
            lock: None,
            auto_dispatch: false,
        }
    }
}

/// `[worktrees]` section of `config.toml`.
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct WorktreesSection {
    #[serde(default)]
    pub directory: Option<String>,
}

/// `[cleanup]` section of `config.toml`.
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct CleanupSection {
    /// Grace window after task close before `idle`/`done` Herdr panes are torn
    /// down (e.g. `"1h"`, `"30m"`, `"0s"`). Defaults to `1h`.
    #[serde(default)]
    pub idle_grace: Option<String>,
}

/// `[loop_guard]` section of `config.toml` tuning hook-driven stall/thrash detection.
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct LoopGuardSection {
    #[serde(default)]
    pub repeat_window: Option<usize>,
    #[serde(default)]
    pub repeat_threshold: Option<usize>,
    #[serde(default)]
    pub consecutive_failure_threshold: Option<u32>,
    #[serde(default)]
    pub max_tool_calls: Option<u64>,
}

impl LoopGuardSection {
    pub fn to_config(&self) -> LoopGuardConfig {
        let defaults = LoopGuardConfig::default();
        LoopGuardConfig {
            repeat_window: self.repeat_window.unwrap_or(defaults.repeat_window),
            repeat_threshold: self.repeat_threshold.unwrap_or(defaults.repeat_threshold),
            consecutive_failure_threshold: self
                .consecutive_failure_threshold
                .unwrap_or(defaults.consecutive_failure_threshold),
            max_tool_calls: self.max_tool_calls.unwrap_or(defaults.max_tool_calls),
        }
    }
}

/// `[agents.<kind>]` section of `config.toml`.
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct AgentSection {
    #[serde(default)]
    pub args: Vec<String>,
    #[serde(default)]
    pub env: Vec<String>,
    #[serde(default)]
    pub model: Option<String>,
}

/// Entry inside `[profiles]`. `default` is a bare prose string while named
/// profiles (`[profiles.own]`, `[profiles.work]`) are tables with `repos` and `text`.
#[derive(Debug, Clone, Deserialize, Serialize, PartialEq, Eq)]
#[serde(untagged)]
pub enum ProfileEntry {
    Text(String),
    Group(ProfileGroup),
}

#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct ProfileGroup {
    #[serde(default)]
    pub repos: Vec<String>,
    #[serde(default)]
    pub text: String,
}

/// `[store]` section of `config.toml`.
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct StoreSection {
    #[serde(default)]
    pub backend: Option<String>,
    #[serde(default)]
    pub data_dir: Option<String>,
    #[serde(default)]
    pub pgdata: Option<String>,
    #[serde(default)]
    pub config_dir: Option<String>,
    #[serde(default)]
    pub backup_dir: Option<String>,
    #[serde(default)]
    pub socket_dir: Option<String>,
    #[serde(default)]
    pub database: Option<String>,
    #[serde(default)]
    pub port: Option<u16>,
}

/// Diagnostic result of checking whether `config.toml` exists and parses cleanly.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ConfigCheck {
    pub path: String,
    pub ok: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
    pub repo_keys: Vec<String>,
    pub profile_names: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub store: Option<StoreSection>,
}

impl QmConfig {
    pub fn parse_str(raw: &str) -> Result<Self, DomainError> {
        toml::from_str(raw).map_err(|err| DomainError::ParseConfig(err.to_string()))
    }

    pub fn repo_keys(&self) -> Vec<String> {
        self.repos.keys().cloned().collect()
    }

    pub fn profile_names(&self) -> Vec<String> {
        self.profiles.keys().cloned().collect()
    }

    pub fn named_profile_groups(&self) -> Vec<String> {
        self.profiles
            .iter()
            .filter_map(|(k, v)| match v {
                ProfileEntry::Group(_) => Some(k.clone()),
                ProfileEntry::Text(_) => None,
            })
            .collect()
    }

    /// Returns the `[repos]` key whose cleaned path uniquely matches `repo`, or `None`.
    pub fn default_repo_key(&self) -> Option<String> {
        let primary = self.repo.as_deref()?;
        if primary.is_empty() {
            return None;
        }
        let want = clean_posix_path(primary);
        let mut matched: Option<String> = None;
        for (name, path) in &self.repos {
            if clean_posix_path(path) == want {
                if matched.is_some() {
                    return None;
                }
                matched = Some(name.clone());
            }
        }
        matched
    }

    /// Returns the default agent kind from config, falling back to
    /// [`DEFAULT_WORKER_AGENT`] when unset or legacy `"auto"`.
    pub fn default_worker_agent(&self) -> String {
        match self.worker_agent.as_deref().map(str::trim) {
            Some(kind) if !kind.is_empty() && !kind.eq_ignore_ascii_case("auto") => {
                kind.to_ascii_lowercase()
            }
            _ => DEFAULT_WORKER_AGENT.to_string(),
        }
    }

    /// Returns the configured base branch or [`DEFAULT_BASE_BRANCH`].
    pub fn base_branch(&self) -> &str {
        self.base_branch
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(DEFAULT_BASE_BRANCH)
    }

    /// Returns the configured idle/done pane teardown grace window for closed
    /// tasks (`[cleanup].idle_grace`), defaulting to 1 hour.
    pub fn cleanup_idle_grace(&self) -> Result<Duration, DomainError> {
        let Some(raw) = self
            .cleanup
            .as_ref()
            .and_then(|c| c.idle_grace.as_deref())
            .map(str::trim)
            .filter(|s| !s.is_empty())
        else {
            return Ok(Duration::from_secs(DEFAULT_CLEANUP_IDLE_GRACE_SECS));
        };
        parse_cleanup_idle_grace(raw)
    }

    /// Returns the configured branch prefix (empty string when unset).
    pub fn branch_prefix(&self) -> &str {
        self.branch_prefix.as_deref().map(str::trim).unwrap_or("")
    }

    /// Resolves deterministic pre-review conformance gates for `repo_key`,
    /// falling back to `[review_gates.default]` when no repo-specific section
    /// is configured. Returns `None` when no gates are configured.
    pub fn review_gates_for_repo(&self, repo_key: Option<&str>) -> Option<&ReviewGateSection> {
        if let Some(key) = repo_key.map(str::trim).filter(|s| !s.is_empty()) {
            if let Some(section) = self.review_gates.get(key) {
                if !section.is_empty() {
                    return Some(section);
                }
            }
        }
        self.review_gates
            .get("default")
            .filter(|section| !section.is_empty())
    }

    /// Builds agent launch arguments from `[agents.<kind>].args`, applying an
    /// explicit `model_override` (or `[agents.<kind>].model` if configured and
    /// no override was passed). No quota routing or fallback chains apply.
    pub fn agent_args(&self, kind: &str, model_override: Option<&str>) -> Vec<String> {
        let section = self.agents.get(kind);
        let mut args = section.map(|s| s.args.clone()).unwrap_or_default();
        if let Some(model) = model_override.map(str::trim).filter(|s| !s.is_empty()) {
            args = set_model_arg(kind, args, model);
        } else if let Some(model) = section
            .and_then(|s| s.model.as_deref())
            .map(str::trim)
            .filter(|s| !s.is_empty())
        {
            if !has_model_arg(kind, &args) {
                args = set_model_arg(kind, args, model);
            }
        }
        args
    }

    /// Parses `KEY=VALUE` entries from `[agents.<kind>].env` into a deterministic map.
    pub fn agent_env(&self, kind: &str) -> BTreeMap<String, String> {
        let mut out = BTreeMap::new();
        let Some(section) = self.agents.get(kind) else {
            return out;
        };
        for entry in &section.env {
            if let Some((k, v)) = entry.split_once('=') {
                let key = k.trim();
                if !key.is_empty() {
                    out.insert(key.to_string(), v.to_string());
                }
            }
        }
        out
    }

    /// Resolves a task's repository key to `(repo_label, raw_configured_path)`.
    ///
    /// When `repo_key` is `Some`, it must exist in `[repos]`. When `repo_key` is
    /// `None`, falls back to the top-level `repo` path.
    pub fn resolve_repo_raw(
        &self,
        repo_key: Option<&str>,
    ) -> Result<(String, String), DomainError> {
        if let Some(key) = repo_key.map(str::trim).filter(|s| !s.is_empty()) {
            let Some(path) = self.repos.get(key) else {
                return Err(DomainError::InvalidInput(format!(
                    "repository {key:?} is not configured under [repos]"
                )));
            };
            let trimmed = path.trim();
            if trimmed.is_empty() {
                return Err(DomainError::InvalidInput(format!(
                    "configured [repos].{key} path is empty"
                )));
            }
            return Ok((key.to_string(), trimmed.to_string()));
        }

        if let Some(primary) = self
            .repo
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
        {
            let label = self.default_repo_key().unwrap_or_else(|| {
                let clean = clean_posix_path(primary);
                clean
                    .rsplit('/')
                    .find(|seg| !seg.is_empty())
                    .unwrap_or("default")
                    .to_string()
            });
            return Ok((label, primary.to_string()));
        }

        Err(DomainError::InvalidInput(
            "task has no repo set and config has no default `repo` path".to_string(),
        ))
    }

    /// Reports whether `role_name` runs inside a git worktree (`true`) or an
    /// isolated worktree-free role directory (`false`).
    ///
    /// Built-in non-coding roles (`reviewer`, `investigator`, `rollout`) default
    /// to `false` unless explicitly overridden with `worktree = true`.
    pub fn role_uses_worktree(&self, role_name: Option<&str>) -> bool {
        let Some(role) = role_name.map(str::trim).filter(|s| !s.is_empty()) else {
            return true;
        };
        if let Some(section) = self.roles.get(role) {
            if let Some(wt) = section.worktree {
                return wt;
            }
        }
        !matches!(role, "reviewer" | "investigator" | "rollout")
    }

    /// Resolves the agent kind for a scheduled or role-scoped dispatch.
    ///
    /// Precedence: explicit CLI override > schedule `agent` > role `agent` >
    /// `default_worker_agent()`. Legacy `"auto"` entries in config fall through
    /// because quota routing is dropped.
    pub fn resolve_agent_for_role(
        &self,
        explicit_agent: Option<&str>,
        schedule_agent: Option<&str>,
        role_name: Option<&str>,
    ) -> Result<String, DomainError> {
        if let Some(explicit) = explicit_agent.map(str::trim).filter(|s| !s.is_empty()) {
            return validate_agent_kind(explicit);
        }
        if let Some(sched) = schedule_agent
            .map(str::trim)
            .filter(|s| !s.is_empty() && !s.eq_ignore_ascii_case("auto"))
        {
            return validate_agent_kind(sched);
        }
        if let Some(role) = role_name.map(str::trim).filter(|s| !s.is_empty()) {
            if let Some(role_agent) = self
                .roles
                .get(role)
                .and_then(|r| r.agent.as_deref())
                .map(str::trim)
                .filter(|s| !s.is_empty() && !s.eq_ignore_ascii_case("auto"))
            {
                return validate_agent_kind(role_agent);
            }
        }
        validate_agent_kind(&self.default_worker_agent())
    }

    /// Resolves effective assistant runtime configuration from `[desk]` and
    /// `[assistant]` config sections, applying Sprint 1 defaults.
    pub fn assistant_config(&self) -> Result<crate::assistant::AssistantConfig, DomainError> {
        let mut cfg = crate::assistant::AssistantConfig::default();
        if let Some(a) = &self.assistant {
            if let Some(runner) = a.runner.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                let parsed = crate::assistant::RunnerKind::parse(runner)?;
                if !parsed.is_model_runner() {
                    return Err(DomainError::InvalidInput(format!(
                        "[assistant].runner must be agy or pi, got {parsed}"
                    )));
                }
                cfg.runner = parsed;
            }
            if let Some(model) = a.model.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                cfg.model = model.to_string();
            }
            if let Some(disposable) = a.disposable_sessions {
                cfg.disposable_sessions = disposable;
            }
            if let Some(lanes) = a.parallel_lanes {
                cfg.parallel_lanes = crate::assistant::AssistantConfig::clamp_parallel_lanes(lanes);
            }
            if let Some(tokens) = a.rotate_threshold_tokens {
                cfg.rotate_threshold_tokens = tokens.max(1_000);
            }
            if let Some(budget) = a.context_budget_chars {
                cfg.context_budget_chars = budget.max(2_000);
            }
            if let Some(url) = a
                .mcp_mux_url
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                cfg.mcp_mux_url = url.to_string();
            }
            if let Some(env_file) = a
                .mcp_mux_env_file
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                cfg.mcp_mux_env_file = Some(env_file.to_string());
            }
            if let Some(adapter) = a
                .email_adapter
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                cfg.email_adapter = adapter.to_ascii_lowercase();
            }
            if let Some(gws) = a
                .gws_bin
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                cfg.gws_bin = gws.to_string();
            }
            if let Some(gh) = a.gh_bin.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                cfg.gh_bin = gh.to_string();
            }
            if let Some(wc) = a.watch_concurrency {
                cfg.watch_concurrency = wc.clamp(1, crate::watches::MAX_WATCH_CONCURRENCY);
            }
            if let Some(wt) = a.watch_probe_timeout_secs {
                cfg.watch_probe_timeout_secs =
                    wt.clamp(1, crate::watches::MAX_WATCH_PROBE_TIMEOUT_SECS);
            }
            if let Some(cd) = a.notify_cooldown_secs {
                cfg.notify_cooldown_secs = cd;
            }
            if let Some(ref qh) = a.quiet_hours {
                qh.validate()?;
                cfg.quiet_hours = Some(qh.clone());
            }
            if let Some(nb) = a
                .notify_send_bin
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                cfg.notify_send_bin = nb.to_string();
            }
            if let Some(vpub) = a
                .vapid_public_key
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                cfg.vapid_public_key = Some(vpub.to_string());
            }
            if let Some(vpriv) = a
                .vapid_private_key_file
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                cfg.vapid_private_key_file = Some(vpriv.to_string());
            }
            if let Some(vsub) = a
                .vapid_subject
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                cfg.vapid_subject = Some(vsub.to_string());
            }
            if let Some(sdir) = a
                .skills_dir
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                cfg.skills_dir = Some(sdir.to_string());
            }
            if let Some(t2) = a.tier2_budget_chars {
                cfg.tier2_budget_chars = t2.clamp(512, 32_000);
            }
        }
        if let Some(d) = &self.desk {
            if let Some(bind) = d.bind.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                cfg.bind_addr = bind.to_string();
            }
            if let Some(sock) = d
                .tailscaled_socket
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                cfg.tailscaled_socket = sock.to_string();
            }
            if !d.allowed_devices.is_empty() {
                cfg.allowed_devices = d
                    .allowed_devices
                    .iter()
                    .map(|s| s.trim().to_string())
                    .filter(|s| !s.is_empty())
                    .collect();
            }
            cfg.trust_loopback_proxy_headers = d.trust_loopback_proxy_headers;
            if let Some(auth) = &d.auth {
                if let Some(raw_policy) = auth
                    .passkey_policy
                    .as_deref()
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                {
                    cfg.passkey_policy = crate::drafts::PasskeyPolicy::parse(raw_policy)?;
                }
                if let Some(thresh) = auth.passkey_threshold {
                    cfg.passkey_high_risk_threshold = thresh.clamp(4, 8);
                }
                if let Some(rp_id) = auth
                    .rp_id
                    .as_deref()
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                {
                    cfg.webauthn_rp_id = rp_id.to_string();
                }
                if let Some(rp_origin) = auth
                    .rp_origin
                    .as_deref()
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                {
                    cfg.webauthn_rp_origin = rp_origin.to_string();
                }
                for dev in &auth.allowed_devices {
                    let trimmed = dev.trim();
                    if !trimmed.is_empty() && !cfg.allowed_devices.iter().any(|d| d == trimmed) {
                        cfg.allowed_devices.push(trimmed.to_string());
                    }
                }
            }
        }
        Ok(cfg)
    }

    /// Resolves an optional model override across CLI > schedule > role.
    pub fn resolve_model_for_role(
        &self,
        explicit_model: Option<&str>,
        schedule_model: Option<&str>,
        role_name: Option<&str>,
    ) -> Option<String> {
        if let Some(m) = explicit_model.map(str::trim).filter(|s| !s.is_empty()) {
            return Some(m.to_string());
        }
        if let Some(m) = schedule_model.map(str::trim).filter(|s| !s.is_empty()) {
            return Some(m.to_string());
        }
        role_name
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .and_then(|r| self.roles.get(r))
            .and_then(|sec| sec.model.as_deref())
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToString::to_string)
    }
}

/// Validates an explicit agent kind name (rejects empty values, invalid syntax,
/// and legacy `"auto"` quota routing).
pub fn validate_agent_kind(raw: &str) -> Result<String, DomainError> {
    let trimmed = raw.trim().to_ascii_lowercase();
    if trimmed.is_empty() {
        return Err(DomainError::InvalidInput(
            "agent kind must be non-empty".to_string(),
        ));
    }
    if trimmed == "auto" {
        return Err(DomainError::InvalidInput(
            "agent kind \"auto\" is not supported (quota routing is dropped); pass an explicit kind such as claude, codex, muse, pi, or agy"
                .to_string(),
        ));
    }
    let bytes = trimmed.as_bytes();
    if !bytes[0].is_ascii_lowercase()
        || !bytes
            .iter()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'_' | b'-'))
    {
        return Err(DomainError::InvalidInput(format!(
            "invalid agent kind {raw:?} (expected lowercase ASCII identifier)"
        )));
    }
    Ok(trimmed)
}

fn model_flag_names(kind: &str) -> &'static [&'static str] {
    if kind == "codex" {
        &["--model", "-m"]
    } else {
        &["--model"]
    }
}

fn has_model_arg(kind: &str, args: &[String]) -> bool {
    let flags = model_flag_names(kind);
    args.iter().any(|tok| {
        flags
            .iter()
            .any(|f| tok == f || tok.starts_with(&format!("{f}=")))
    })
}

/// Replaces any existing `--model` (or `-m` for codex) flag in `args` with
/// `["--model", model]`, or appends it if none was present.
pub fn set_model_arg(kind: &str, args: Vec<String>, model: &str) -> Vec<String> {
    let flags = model_flag_names(kind);
    let mut out = Vec::with_capacity(args.len() + 2);
    let mut inserted = false;
    let mut i = 0;
    while i < args.len() {
        let tok = &args[i];
        let exact = flags.iter().any(|f| tok == f);
        let with_eq = flags.iter().any(|f| tok.starts_with(&format!("{f}=")));
        if !exact && !with_eq {
            out.push(tok.clone());
            i += 1;
            continue;
        }
        if exact && i + 1 < args.len() {
            i += 2;
        } else {
            i += 1;
        }
        if !inserted {
            out.push("--model".to_string());
            out.push(model.to_string());
            inserted = true;
        }
    }
    if !inserted {
        out.push("--model".to_string());
        out.push(model.to_string());
    }
    out
}

/// Extracts an explicit `--model` (or `-m` for `codex`) value from a running
/// process's `argv` slice (skipping `argv[0]`). Returns the last non-empty
/// model value when repeated.
pub fn extract_model_from_argv(kind: &str, argv: &[String]) -> Option<String> {
    let flags = model_flag_names(kind);
    let mut found: Option<String> = None;
    let mut i = 1;
    while i < argv.len() {
        let tok = argv[i].as_str();
        if flags.contains(&tok) {
            if let Some(val) = argv.get(i + 1) {
                let trimmed = val.trim();
                if !trimmed.is_empty() && !trimmed.starts_with('-') {
                    found = Some(trimmed.to_string());
                    i += 2;
                    continue;
                }
            }
        } else {
            for flag in flags {
                if let Some(rest) = tok.strip_prefix(&format!("{flag}=")) {
                    let trimmed = rest.trim();
                    if !trimmed.is_empty() {
                        found = Some(trimmed.to_string());
                    }
                    break;
                }
            }
        }
        i += 1;
    }
    found
}

/// Maps a task ID onto Herdr's agent-name alphabet (`[a-z][a-z0-9_-]{0,31}`).
pub fn agent_name_for_task(task_id: &str) -> String {
    let mut out = String::with_capacity(task_id.len());
    for ch in task_id.trim().chars() {
        let lower = ch.to_ascii_lowercase();
        if lower.is_ascii_lowercase() || lower.is_ascii_digit() || matches!(lower, '_' | '-') {
            out.push(lower);
        } else {
            out.push('-');
        }
    }
    let trimmed = out.trim_matches('-');
    let mut name = if trimmed.is_empty() {
        "task".to_string()
    } else if !trimmed.as_bytes()[0].is_ascii_lowercase() {
        format!("t-{trimmed}")
    } else {
        trimmed.to_string()
    };
    if name.len() > 32 {
        name.truncate(32);
        while name.ends_with('-') && name.len() > 1 {
            name.pop();
        }
    }
    name
}

/// Maps a task ID and review round onto a distinct Herdr agent name
/// (`rev-<base>-r<round>`, within `[a-z][a-z0-9_-]{0,31}`) guaranteed never to
/// collide with the worker's [`agent_name_for_task`].
pub fn reviewer_agent_name_for_task(task_id: &str, round: i32) -> String {
    let base = agent_name_for_task(task_id);
    let r = round.max(1);
    let suffix = format!("-r{r}");
    let prefix = "rev-";
    let max_base = 32usize.saturating_sub(prefix.len() + suffix.len());
    let mut clipped = base;
    if clipped.len() > max_base {
        clipped.truncate(max_base);
        while clipped.ends_with('-') && clipped.len() > 1 {
            clipped.pop();
        }
    }
    if clipped.is_empty() {
        clipped = "task".to_string();
    }
    format!("{prefix}{clipped}{suffix}")
}

/// Splits a schedule markdown body at the first `## Acceptance` (or
/// `## Acceptance Criteria`) heading so scheduled tasks populate first-class
/// `acceptance_criteria` for Phase 3 verification.
pub fn split_schedule_acceptance(markdown: &str) -> (String, String) {
    let mut desc_lines: Vec<&str> = Vec::new();
    let mut acc_lines: Vec<&str> = Vec::new();
    let mut in_acceptance = false;

    for line in markdown.lines() {
        let trimmed = line.trim();
        if !in_acceptance {
            let lower = trimmed.to_ascii_lowercase();
            if lower == "## acceptance" || lower == "## acceptance criteria" {
                in_acceptance = true;
                continue;
            }
            desc_lines.push(line);
        } else if trimmed.starts_with("## ") {
            in_acceptance = false;
            desc_lines.push(line);
        } else {
            acc_lines.push(line);
        }
    }

    (
        desc_lines.join("\n").trim().to_string(),
        acc_lines.join("\n").trim().to_string(),
    )
}

/// Collapses any run of non-alphanumeric characters to `-` in lowercase.
pub fn sanitize_slug(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    let mut prev_dash = false;
    for ch in raw.chars() {
        if ch.is_ascii_alphanumeric() {
            out.push(ch.to_ascii_lowercase());
            prev_dash = false;
        } else if !prev_dash && !out.is_empty() {
            out.push('-');
            prev_dash = true;
        }
    }
    while out.ends_with('-') {
        out.pop();
    }
    out
}

/// Maps a branch name onto Herdr's worktree directory slug convention.
pub fn sanitize_worktree_branch(branch: &str) -> String {
    let slug = sanitize_slug(branch);
    if slug.is_empty() {
        "worktree".to_string()
    } else {
        slug
    }
}

/// Computes the deterministic git branch name for a task (`<prefix><agent_name>-<slug>`).
pub fn branch_for_task(prefix: &str, task_id: &str, title: &str) -> String {
    let mut slug = sanitize_slug(title);
    if slug.len() > 28 {
        slug.truncate(28);
        if let Some(pos) = slug.rfind('-') {
            if pos > 0 {
                slug.truncate(pos);
            }
        }
    }
    let stem = format!("{}{}", prefix.trim(), agent_name_for_task(task_id));
    if slug.is_empty() {
        stem
    } else {
        format!("{stem}-{slug}")
    }
}

/// Reports whether `head` is a branch created for `task_id` (without colliding
/// with a sub-task whose stem adds a numeric segment, e.g. `backend-x-7`).
pub fn is_branch_for_task(prefix: &str, task_id: &str, title: &str, head: &str) -> bool {
    let stem = format!("{}{}", prefix.trim(), agent_name_for_task(task_id));
    if head == stem || head == branch_for_task(prefix, task_id, title) {
        return true;
    }
    let Some(rest) = head.strip_prefix(&format!("{stem}-")) else {
        return false;
    };
    let first_seg = rest.split('-').next().unwrap_or("");
    first_seg.parse::<u64>().is_err()
}

/// Reports whether `agent_name` matches a reviewer agent name generated by
/// [`reviewer_agent_name_for_task`] for `task_id` (e.g. `rev-t-abc123-r1`).
pub fn is_verify_agent_name_for_task(agent_name: &str, task_id: &str) -> bool {
    let trimmed = agent_name.trim();
    let Some(pos) = trimmed.rfind("-r") else {
        return false;
    };
    let round_str = &trimmed[pos + 2..];
    let Ok(round) = round_str.parse::<i32>() else {
        return false;
    };
    if round < 1 {
        return false;
    }
    trimmed == reviewer_agent_name_for_task(task_id, round)
}

/// Checks whether a worktree basename, branch name, or workspace label plainly
/// identifies a different v1 Quartermaster task ID (`t-<6 base36>`) than
/// `expected_task_id`.
pub fn detect_foreign_task_id(
    text: &str,
    expected_task_id: &str,
    branch_prefix: &str,
) -> Option<String> {
    let trimmed = text.trim();
    if trimmed.is_empty() {
        return None;
    }
    let lower = trimmed.to_ascii_lowercase();
    let expected_raw = expected_task_id.trim().to_ascii_lowercase();
    let expected_agent = agent_name_for_task(expected_task_id);

    let is_expected = |candidate: &str| candidate == expected_raw || candidate == expected_agent;

    // 1. Direct prefixed forms: start of string, after '/', after configured
    //    branch_prefix (raw or sanitized), after `rev-`, `qm-gauge-`, or `qm-`.
    let mut candidates: Vec<&str> = vec![lower.as_str()];
    if let Some((_, tail)) = lower.rsplit_once('/') {
        candidates.push(tail);
    }
    let raw_prefix = branch_prefix.trim().to_ascii_lowercase();
    if !raw_prefix.is_empty() {
        if let Some(rest) = lower.strip_prefix(&raw_prefix) {
            candidates.push(rest);
        }
        let clean_prefix = sanitize_slug(&raw_prefix);
        if !clean_prefix.is_empty() {
            let dash_prefix = format!("{clean_prefix}-");
            if let Some(rest) = lower.strip_prefix(&dash_prefix) {
                candidates.push(rest);
            }
        }
    }
    for marker in ["rev-", "qm-gauge-", "qm-"] {
        if let Some(rest) = lower.strip_prefix(marker) {
            candidates.push(rest);
        }
    }

    for cand in candidates {
        if let Some(tid) = extract_leading_v1_task_id(cand) {
            if !is_expected(tid) {
                return Some(tid.to_string());
            }
            return None;
        }
    }

    // 2. Embedded digit-bearing v1 task IDs (e.g. `other-t-7k9m2p-fix` even if
    //    branch_prefix changed). Requiring at least one digit avoids false
    //    positives on English words such as `fix-t-shirts` or `t-mobile`.
    for (idx, _) in lower.match_indices("t-") {
        let preceded_by_boundary =
            idx == 0 || matches!(lower.as_bytes()[idx - 1], b'-' | b'/' | b'_' | b' ' | b'\t');
        if !preceded_by_boundary {
            continue;
        }
        if let Some(tid) = extract_leading_v1_task_id(&lower[idx..]) {
            let short = &tid[2..];
            if short.bytes().any(|b| b.is_ascii_digit()) && !is_expected(tid) {
                return Some(tid.to_string());
            }
        }
    }

    None
}

fn extract_leading_v1_task_id(s: &str) -> Option<&str> {
    let rest = s.strip_prefix("t-")?;
    if rest.len() < 6 {
        return None;
    }
    let short = &rest[..6];
    if !short
        .bytes()
        .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
    {
        return None;
    }
    if rest.len() > 6 {
        let next = rest.as_bytes()[6];
        if !matches!(next, b'-' | b'/' | b'_' | b' ' | b'\t') {
            return None;
        }
    }
    Some(&s[..8])
}

/// Parses a non-negative cleanup idle/done grace window duration (e.g. `"1h"`,
/// `"30m"`, `"0s"`, `"0"`).
pub fn parse_cleanup_idle_grace(raw: &str) -> Result<Duration, DomainError> {
    let trimmed = raw.trim();
    if trimmed == "0" {
        return Ok(Duration::ZERO);
    }
    let secs = parse_duration_seconds(trimmed)
        .map_err(|e| DomainError::InvalidInput(format!("cleanup idle_grace: {e}")))?;
    if secs < 0 {
        return Err(DomainError::InvalidInput(format!(
            "cleanup idle_grace must be non-negative: {raw:?}"
        )));
    }
    Ok(Duration::from_secs(secs as u64))
}

/// Truncates a task title to a clean word-bounded tab label.
pub fn short_title(title: &str, max_len: usize) -> String {
    let collapsed = title.split_whitespace().collect::<Vec<_>>().join(" ");
    if collapsed.chars().count() <= max_len {
        return collapsed;
    }
    let mut clipped: String = collapsed.chars().take(max_len).collect();
    if let Some(pos) = clipped.rfind(' ') {
        if pos > 0 {
            clipped.truncate(pos);
        }
    }
    clipped
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_live_config_leniently_and_resolves_default_repo() {
        let cfg = QmConfig::parse_str(
            r#"
repo = "/workspace/app/"
worker_agent = "codex"
base_branch = "develop"
branch_prefix = "tj/"
herdr_socket = "/tmp/herdr.sock"
unknown_top_level = 123

[repos]
app = "/workspace/app"
infra = "/workspace/infra"

[worktrees]
directory = "/data/worktrees"

[agents.codex]
args = ["--model", "gpt-6-astra", "--sandbox", "danger-full-access"]
env = ["FOO=bar", "BAZ=1=2"]

[profiles]
default = "Be careful."

[profiles.work]
repos = ["infra"]
text = "Work repos."

[store]
backend = "postgres"
socket_dir = "/run/user/1000/qm-pg"
port = 5432
"#,
        )
        .unwrap();

        assert_eq!(cfg.default_repo_key().as_deref(), Some("app"));
        assert_eq!(cfg.repo_keys(), vec!["app", "infra"]);
        assert_eq!(cfg.named_profile_groups(), vec!["work"]);
        assert_eq!(cfg.default_worker_agent(), "codex");
        assert_eq!(cfg.base_branch(), "develop");
        assert_eq!(cfg.branch_prefix(), "tj/");
        assert_eq!(cfg.herdr_socket.as_deref(), Some("/tmp/herdr.sock"));
        assert_eq!(
            cfg.worktrees.as_ref().and_then(|w| w.directory.as_deref()),
            Some("/data/worktrees")
        );
        assert_eq!(
            cfg.agent_args("codex", None),
            vec!["--model", "gpt-6-astra", "--sandbox", "danger-full-access"]
        );
        assert_eq!(
            cfg.agent_args("codex", Some("custom-model")),
            vec!["--model", "custom-model", "--sandbox", "danger-full-access"]
        );
        let env = cfg.agent_env("codex");
        assert_eq!(env.get("FOO").map(String::as_str), Some("bar"));
        assert_eq!(env.get("BAZ").map(String::as_str), Some("1=2"));
        assert_eq!(
            cfg.resolve_repo_raw(Some("infra")).unwrap(),
            ("infra".to_string(), "/workspace/infra".to_string())
        );
        assert_eq!(
            cfg.resolve_repo_raw(None).unwrap(),
            ("app".to_string(), "/workspace/app/".to_string())
        );
        assert!(cfg.resolve_repo_raw(Some("missing")).is_err());
    }

    #[test]
    fn agent_name_branch_and_kind_validation() {
        assert_eq!(agent_name_for_task("backend-abc.1"), "backend-abc-1");
        assert_eq!(agent_name_for_task("t-0a1b2c"), "t-0a1b2c");
        assert_eq!(
            branch_for_task("tj/", "t-0a1b2c", "Add dispatch + prime support!"),
            "tj/t-0a1b2c-add-dispatch-prime-support"
        );
        assert_eq!(
            sanitize_worktree_branch("tj/t-0a1b2c-add-dispatch"),
            "tj-t-0a1b2c-add-dispatch"
        );
        assert!(is_branch_for_task(
            "tj/",
            "backend-x",
            "Title",
            "tj/backend-x-title"
        ));
        assert!(!is_branch_for_task(
            "tj/",
            "backend-x",
            "Title",
            "tj/backend-x-7-child"
        ));
        assert_eq!(validate_agent_kind("Claude").unwrap(), "claude");
        assert!(validate_agent_kind("auto").is_err());
        assert!(validate_agent_kind("").is_err());
    }

    #[test]
    fn extract_model_and_foreign_task_detection() {
        let agy_argv: Vec<String> = ["agy", "--model", "model-x"]
            .into_iter()
            .map(ToString::to_string)
            .collect();
        assert_eq!(
            extract_model_from_argv("agy", &agy_argv).as_deref(),
            Some("model-x")
        );
        let codex_argv: Vec<String> = ["codex", "-m", "model-y", "--sandbox", "full"]
            .into_iter()
            .map(ToString::to_string)
            .collect();
        assert_eq!(
            extract_model_from_argv("codex", &codex_argv).as_deref(),
            Some("model-y")
        );
        let eq_argv: Vec<String> = ["claude", "--model=model-z"]
            .into_iter()
            .map(ToString::to_string)
            .collect();
        assert_eq!(
            extract_model_from_argv("claude", &eq_argv).as_deref(),
            Some("model-z")
        );
        assert_eq!(extract_model_from_argv("agy", &["agy".to_string()]), None);

        assert!(is_verify_agent_name_for_task("rev-t-abc123-r1", "t-abc123"));
        assert!(!is_verify_agent_name_for_task(
            "rev-t-def456-r1",
            "t-abc123"
        ));
        assert!(!is_verify_agent_name_for_task("t-abc123", "t-abc123"));

        // Foreign task ID detection across prefixes and branches without false positives.
        assert_eq!(
            detect_foreign_task_id("t-def456-other-work", "t-abc123", "tj/").as_deref(),
            Some("t-def456")
        );
        assert_eq!(
            detect_foreign_task_id("tj-t-def456-other-work", "t-abc123", "tj/").as_deref(),
            Some("t-def456")
        );
        assert_eq!(
            detect_foreign_task_id("tj/t-def456-other-work", "t-abc123", "").as_deref(),
            Some("t-def456")
        );
        assert_eq!(
            detect_foreign_task_id("rev-t-def456-r1", "t-abc123", "").as_deref(),
            Some("t-def456")
        );
        assert_eq!(
            detect_foreign_task_id("qm-gauge-t-3x8q1z", "t-abc123", "").as_deref(),
            Some("t-3x8q1z")
        );
        assert_eq!(
            detect_foreign_task_id("other-t-7k9m2p-fix", "t-abc123", "").as_deref(),
            Some("t-7k9m2p")
        );
        // Same task or neutral branch / English slug must NOT be flagged.
        assert_eq!(
            detect_foreign_task_id("t-abc123-add-t-shirts", "t-abc123", "tj/"),
            None
        );
        assert_eq!(
            detect_foreign_task_id("tj-t-abc123-fix", "t-abc123", "tj/"),
            None
        );
        assert_eq!(
            detect_foreign_task_id("tj/dispatch-attach", "t-abc123", "tj/"),
            None
        );
        assert_eq!(
            detect_foreign_task_id("fix-t-shirts", "t-abc123", "tj/"),
            None
        );
    }

    #[test]
    fn cleanup_idle_grace_defaults_to_one_hour_and_parses_overrides() {
        let default_cfg = QmConfig::parse_str("").unwrap();
        assert_eq!(
            default_cfg.cleanup_idle_grace().unwrap(),
            Duration::from_secs(DEFAULT_CLEANUP_IDLE_GRACE_SECS)
        );

        let custom = QmConfig::parse_str(
            r#"
[cleanup]
idle_grace = "30m"
"#,
        )
        .unwrap();
        assert_eq!(
            custom.cleanup_idle_grace().unwrap(),
            Duration::from_secs(1_800)
        );

        let zero = QmConfig::parse_str("[cleanup]\nidle_grace = \"0s\"\n").unwrap();
        assert_eq!(zero.cleanup_idle_grace().unwrap(), Duration::ZERO);
        assert_eq!(parse_cleanup_idle_grace("0").unwrap(), Duration::ZERO);

        let bad = QmConfig::parse_str("[cleanup]\nidle_grace = \"bogus\"\n").unwrap();
        assert!(bad.cleanup_idle_grace().is_err());
    }

    #[test]
    fn desk_trust_loopback_proxy_headers_defaults_false_and_parses_true() {
        let default_cfg = QmConfig::parse_str("").unwrap();
        assert!(
            !default_cfg
                .assistant_config()
                .unwrap()
                .trust_loopback_proxy_headers
        );

        let enabled = QmConfig::parse_str(
            r#"
[desk]
trust_loopback_proxy_headers = true
"#,
        )
        .unwrap();
        assert!(
            enabled
                .assistant_config()
                .unwrap()
                .trust_loopback_proxy_headers
        );
    }
}
