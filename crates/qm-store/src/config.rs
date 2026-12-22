use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};

use serde::{Deserialize, Serialize};

use crate::error::ConfigError;

pub const QM_CONFIG_ENV: &str = "QM_CONFIG";
pub const QM_SCHEDULES_DIR_ENV: &str = "QM_SCHEDULES_DIR";

/// Lenient representation of `~/.config/quartermaster/config.toml` capturing the
/// sections needed by the Rust CLI while tolerating unknown keys and tables.
#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq, Eq)]
pub struct QmConfig {
    #[serde(default)]
    pub repo: Option<String>,
    #[serde(default)]
    pub repos: BTreeMap<String, String>,
    #[serde(default)]
    pub profiles: BTreeMap<String, ProfileEntry>,
    #[serde(default)]
    pub store: Option<StoreSection>,
}

/// Entry inside `[profiles]`. In Quartermaster's config, `default` is a bare
/// prose string while named profiles (`[profiles.own]`, `[profiles.work]`)
/// are tables with `repos` and `text`.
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

/// Result of checking whether `config.toml` exists and parses cleanly.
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
    pub fn parse_str(raw: &str) -> Result<Self, ConfigError> {
        toml::from_str(raw).map_err(|source| ConfigError::Parse { path: None, source })
    }

    pub fn load_from_path(path: &Path) -> Result<Self, ConfigError> {
        let raw = fs::read_to_string(path).map_err(|source| ConfigError::Io {
            path: path.to_path_buf(),
            source,
        })?;
        toml::from_str(&raw).map_err(|source| ConfigError::Parse {
            path: Some(path.to_path_buf()),
            source,
        })
    }

    pub fn load() -> Result<(PathBuf, Self), ConfigError> {
        let path = default_config_path()?;
        let cfg = Self::load_from_path(&path)?;
        Ok((path, cfg))
    }

    pub fn repo_keys(&self) -> Vec<String> {
        self.repos.keys().cloned().collect()
    }

    /// Top-level keys defined under `[profiles]` (including `default` when set).
    pub fn profile_names(&self) -> Vec<String> {
        self.profiles.keys().cloned().collect()
    }

    /// Named `[profiles.<name>]` table keys, excluding the bare `default` string.
    pub fn named_profile_groups(&self) -> Vec<String> {
        self.profiles
            .iter()
            .filter_map(|(k, v)| match v {
                ProfileEntry::Group(_) => Some(k.clone()),
                ProfileEntry::Text(_) => None,
            })
            .collect()
    }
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

    match QmConfig::load_from_path(&path) {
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

#[cfg(test)]
mod tests {
    use super::*;

    const FIXTURE_CONFIG: &str = r#"
repo = "/workspace/app"
verify_max = 10
linear_workspace = "acme"
coordinator_agent = "default"
worker_backend = "herdr"
coordinator_rules = [
    "Always verify before closing.",
]

[repos]
herdr-quartermaster = "/workspace/herdr-quartermaster"
infra = "/workspace/infra"
edge-suite = "/workspace/edge-suite"

[profiles]
default = "Be careful here. Open the PR and stop there."

[profiles.own]
repos = ["herdr-quartermaster", "edge-suite"]
text = "Personal repos: review and merge when checks are green."

[profiles.work]
repos = ["infra"]
text = "Work repos: open PR and request review."

[store]
backend = "postgres"
data_dir = "/var/lib/quartermaster/pg"
config_dir = "/etc/quartermaster-pg/config"
backup_dir = "/var/backups/quartermaster-pg"
socket_dir = "/run/user/1000/qm-pg"
port = 5432
authority_witness_dir = "/var/lib/quartermaster-pg/witness"

[roles.reviewer]
agent = "reviewer"
effort = "high"

[schedules.daily-distill]
cron = "30 6 * * *"
timezone = "America/New_York"
title = "Daily distillation"
description_file = "~/.config/quartermaster/schedules/daily-distill.md"
auto_dispatch = true

[intake]
enabled = false
max_active = 4
rules = [{ label = "next", limit = 2 }]
"#;

    #[test]
    fn parses_trimmed_live_config_fixture_leniently() {
        let cfg = QmConfig::parse_str(FIXTURE_CONFIG).expect("fixture config should parse");

        assert_eq!(cfg.repo.as_deref(), Some("/workspace/app"));
        assert_eq!(
            cfg.repo_keys(),
            vec!["edge-suite", "herdr-quartermaster", "infra"]
        );
        assert_eq!(cfg.profile_names(), vec!["default", "own", "work"]);
        assert_eq!(cfg.named_profile_groups(), vec!["own", "work"]);

        assert_eq!(
            cfg.profiles.get("default"),
            Some(&ProfileEntry::Text(
                "Be careful here. Open the PR and stop there.".to_string()
            ))
        );
        assert_eq!(
            cfg.profiles.get("own"),
            Some(&ProfileEntry::Group(ProfileGroup {
                repos: vec!["herdr-quartermaster".to_string(), "edge-suite".to_string()],
                text: "Personal repos: review and merge when checks are green.".to_string(),
            }))
        );

        let store = cfg.store.expect("store section should be present");
        assert_eq!(store.backend.as_deref(), Some("postgres"));
        assert_eq!(store.socket_dir.as_deref(), Some("/run/user/1000/qm-pg"));
        assert_eq!(store.port, Some(5432));
    }

    #[test]
    fn accepts_minimal_config_without_store_section() {
        let cfg = QmConfig::parse_str("unknown_top_level = 123\n").expect("minimal config parses");
        assert!(cfg.repos.is_empty());
        assert!(cfg.profiles.is_empty());
        assert!(cfg.store.is_none());
    }

    #[test]
    fn rejects_invalid_toml() {
        let err = QmConfig::parse_str("[repos\nfoo = ").expect_err("broken toml must fail");
        assert!(err.to_string().contains("cannot parse config"));
    }
}
