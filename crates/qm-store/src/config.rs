use std::fs;
use std::path::{Path, PathBuf};

use qm_core::{ConfigCheck, QmConfig};
use serde::Deserialize;

use crate::error::{ConfigError, StoreError};

pub const QM_CONFIG_ENV: &str = "QM_CONFIG";
pub const QM_SCHEDULES_DIR_ENV: &str = "QM_SCHEDULES_DIR";
pub const QM_STATE_DIR_ENV: &str = "QM_STATE_DIR";
pub const QM_WORKTREES_DIR_ENV: &str = "QM_WORKTREES_DIR";
pub const HERDR_CONFIG_PATH_ENV: &str = "HERDR_CONFIG_PATH";

/// Reads and parses `config.toml` at `path`.
pub fn load_config_from_path(path: &Path) -> Result<QmConfig, ConfigError> {
    let raw = fs::read_to_string(path).map_err(|source| ConfigError::Io {
        path: path.to_path_buf(),
        source,
    })?;
    QmConfig::parse_str(&raw).map_err(|err| ConfigError::Parse {
        path: Some(path.to_path_buf()),
        detail: err.to_string(),
    })
}

/// Reads and parses `$QM_CONFIG` or `~/.config/quartermaster/config.toml`.
pub fn load_config() -> Result<(PathBuf, QmConfig), ConfigError> {
    let path = default_config_path()?;
    let cfg = load_config_from_path(&path)?;
    Ok((path, cfg))
}

/// Resolves `$QM_CONFIG` when set and non-empty, otherwise `~/.config/quartermaster/config.toml`.
pub fn default_config_path() -> Result<PathBuf, ConfigError> {
    if let Ok(path) = std::env::var(QM_CONFIG_ENV) {
        let trimmed = path.trim();
        if !trimmed.is_empty() {
            return expand_home(trimmed);
        }
    }
    let home = std::env::var_os("HOME").ok_or(ConfigError::HomeUnavailable)?;
    Ok(PathBuf::from(home).join(".config/quartermaster/config.toml"))
}

/// Resolves `$QM_SCHEDULES_DIR` when set and non-empty, otherwise `~/.config/quartermaster/schedules`.
pub fn default_schedules_dir() -> Result<PathBuf, ConfigError> {
    if let Ok(path) = std::env::var(QM_SCHEDULES_DIR_ENV) {
        let trimmed = path.trim();
        if !trimmed.is_empty() {
            return expand_home(trimmed);
        }
    }
    let home = std::env::var_os("HOME").ok_or(ConfigError::HomeUnavailable)?;
    Ok(PathBuf::from(home).join(".config/quartermaster/schedules"))
}

/// Resolves `$QM_STATE_DIR` when set and non-empty, otherwise
/// `$XDG_STATE_HOME/quartermaster` or `~/.local/state/quartermaster`.
pub fn default_state_dir() -> Result<PathBuf, ConfigError> {
    if let Ok(path) = std::env::var(QM_STATE_DIR_ENV) {
        let trimmed = path.trim();
        if !trimmed.is_empty() {
            return expand_home(trimmed);
        }
    }
    if let Ok(xdg) = std::env::var("XDG_STATE_HOME") {
        let trimmed = xdg.trim();
        if !trimmed.is_empty() {
            return Ok(PathBuf::from(trimmed).join("quartermaster"));
        }
    }
    let home = std::env::var_os("HOME").ok_or(ConfigError::HomeUnavailable)?;
    Ok(PathBuf::from(home).join(".local/state/quartermaster"))
}

/// Expands a leading `~` or `~/` path segment against `$HOME`.
pub fn expand_home(raw: &str) -> Result<PathBuf, ConfigError> {
    let trimmed = raw.trim();
    if trimmed == "~" {
        let home = std::env::var_os("HOME").ok_or(ConfigError::HomeUnavailable)?;
        return Ok(PathBuf::from(home));
    }
    if let Some(rest) = trimmed.strip_prefix("~/") {
        let home = std::env::var_os("HOME").ok_or(ConfigError::HomeUnavailable)?;
        return Ok(PathBuf::from(home).join(rest));
    }
    Ok(PathBuf::from(trimmed))
}

/// Resolves a task's repository key via `cfg` and expands any leading `~/`.
pub fn resolve_repo_path(
    cfg: &QmConfig,
    repo_key: Option<&str>,
) -> Result<(String, PathBuf), StoreError> {
    let (label, raw) = cfg.resolve_repo_raw(repo_key)?;
    let expanded = expand_home(&raw)?;
    Ok((label, expanded))
}

#[derive(Debug, Default, Deserialize)]
struct HerdrConfigWorktrees {
    #[serde(default)]
    worktrees: Option<HerdrWorktreesSection>,
}

#[derive(Debug, Default, Deserialize)]
struct HerdrWorktreesSection {
    #[serde(default)]
    directory: Option<String>,
}

fn read_herdr_worktrees_directory() -> Option<PathBuf> {
    let path = match std::env::var(HERDR_CONFIG_PATH_ENV) {
        Ok(p) if !p.trim().is_empty() => expand_home(&p).ok()?,
        _ => {
            if let Ok(xdg) = std::env::var("XDG_CONFIG_HOME") {
                if !xdg.trim().is_empty() {
                    PathBuf::from(xdg.trim()).join("herdr/config.toml")
                } else {
                    let home = std::env::var_os("HOME")?;
                    PathBuf::from(home).join(".config/herdr/config.toml")
                }
            } else {
                let home = std::env::var_os("HOME")?;
                PathBuf::from(home).join(".config/herdr/config.toml")
            }
        }
    };
    let raw = fs::read_to_string(path).ok()?;
    let parsed: HerdrConfigWorktrees = toml::from_str(&raw).ok()?;
    let dir = parsed.worktrees?.directory?;
    let trimmed = dir.trim();
    if trimmed.is_empty() {
        return None;
    }
    expand_home(trimmed).ok()
}

/// Resolves the local worktree root directory following the desktop's
/// `/data/worktrees/<repo>/` convention:
///
/// 1. `$QM_WORKTREES_DIR` (explicit override, also used in tests)
/// 2. Quartermaster's `[worktrees] directory` in `config.toml`
/// 3. Herdr's `[worktrees] directory` in `$HERDR_CONFIG_PATH` / `~/.config/herdr/config.toml`
/// 4. `/data/worktrees` when present on disk, else `~/.herdr/worktrees`
pub fn resolve_worktree_root(cfg: &QmConfig) -> Result<PathBuf, ConfigError> {
    if let Ok(dir) = std::env::var(QM_WORKTREES_DIR_ENV) {
        let trimmed = dir.trim();
        if !trimmed.is_empty() {
            return expand_home(trimmed);
        }
    }
    if let Some(dir) = cfg
        .worktrees
        .as_ref()
        .and_then(|w| w.directory.as_deref())
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        return expand_home(dir);
    }
    if let Some(dir) = read_herdr_worktrees_directory() {
        return Ok(dir);
    }
    let desktop_default = Path::new("/data/worktrees");
    if desktop_default.is_dir() {
        return Ok(desktop_default.to_path_buf());
    }
    let home = std::env::var_os("HOME").ok_or(ConfigError::HomeUnavailable)?;
    Ok(PathBuf::from(home).join(".herdr/worktrees"))
}

/// Resolves standing instructions for a configured `[roles.<role>]` entry,
/// preferring `instructions_file` (when set) or falling back to inline `instructions`.
pub fn resolve_role_instructions(
    cfg: &QmConfig,
    role: &str,
) -> Result<Option<String>, ConfigError> {
    let Some(section) = cfg.roles.get(role.trim()) else {
        return Ok(None);
    };
    if let Some(ref file_raw) = section.instructions_file {
        let trimmed = file_raw.trim();
        if !trimmed.is_empty() {
            let path = expand_home(trimmed)?;
            let raw =
                fs::read_to_string(&path).map_err(|source| ConfigError::Io { path, source })?;
            let text = raw.trim().to_string();
            return Ok((!text.is_empty()).then_some(text));
        }
    }
    Ok(section
        .instructions
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string))
}

/// Parses the config at `override_path` (or [`default_config_path`]) and returns
/// a structured diagnostic check suitable for `doctor`.
pub fn check_config(override_path: Option<&Path>) -> ConfigCheck {
    let path = match override_path {
        Some(p) => p.to_path_buf(),
        None => match default_config_path() {
            Ok(p) => p,
            Err(err) => {
                return ConfigCheck {
                    path: String::new(),
                    ok: false,
                    error: Some(err.to_string()),
                    repo_keys: Vec::new(),
                    profile_names: Vec::new(),
                    store: None,
                };
            }
        },
    };

    match load_config_from_path(&path) {
        Ok(cfg) => ConfigCheck {
            path: path.display().to_string(),
            ok: true,
            error: None,
            repo_keys: cfg.repo_keys(),
            profile_names: cfg.profile_names(),
            store: cfg.store,
        },
        Err(err) => ConfigCheck {
            path: path.display().to_string(),
            ok: false,
            error: Some(err.to_string()),
            repo_keys: Vec::new(),
            profile_names: Vec::new(),
            store: None,
        },
    }
}
