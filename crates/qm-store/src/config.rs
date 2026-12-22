use std::fs;
use std::path::{Path, PathBuf};

use qm_core::{ConfigCheck, QmConfig};

use crate::error::ConfigError;

pub const QM_CONFIG_ENV: &str = "QM_CONFIG";
pub const QM_SCHEDULES_DIR_ENV: &str = "QM_SCHEDULES_DIR";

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
            return Ok(PathBuf::from(trimmed));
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
            return Ok(PathBuf::from(trimmed));
        }
    }
    let home = std::env::var_os("HOME").ok_or(ConfigError::HomeUnavailable)?;
    Ok(PathBuf::from(home).join(".config/quartermaster/schedules"))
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
