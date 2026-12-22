use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};

use serde::{Deserialize, Serialize};

use crate::error::ConfigError;
use crate::ids::{
    clean_posix_path, is_valid_herdr_name, normalize_task_id_prefix, MAX_TASK_ID_PREFIX_LEN,
};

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
    pub repo_prefixes: BTreeMap<String, String>,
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

    /// Returns the `[repos]` key whose cleaned path uniquely matches `repo`, or
    /// `None` when none (or more than one) matches. Matches Go's `defaultRepoKey`.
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

    /// Returns the normalized `[repo_prefixes]` alias for `repo_key`, or `None`
    /// when none is configured or valid. Matches Go's `Config.repoIDPrefix`.
    pub fn repo_id_prefix(&self, repo_key: &str) -> Option<String> {
        if repo_key.is_empty() || self.repo_prefixes.is_empty() {
            return None;
        }
        let raw = self.repo_prefixes.get(repo_key)?;
        let norm = normalize_task_id_prefix(raw);
        if norm.is_empty() || norm.len() > MAX_TASK_ID_PREFIX_LEN || !is_valid_herdr_name(&norm) {
            return None;
        }
        Some(norm)
    }

    /// Picks the ID prefix for task creation matching Go's `Config.resolveTaskIDPrefix`:
    /// 1. explicit `--prefix` when non-empty
    /// 2. `[repo_prefixes]` alias for explicit `repo_key` when set (returning `None`
    ///    when unaliased so the store derives from `repo:<key>` and preserves same-repo
    ///    dotted child IDs)
    /// 3. when `repo_key` is empty, `[repo_prefixes]` alias for `default_repo_key`,
    ///    else `default_repo_key`, else `None` (store falls back to `"t"`).
    pub fn resolve_task_id_prefix(
        &self,
        explicit_prefix: Option<&str>,
        repo_key: Option<&str>,
    ) -> Option<String> {
        if let Some(exp) = explicit_prefix {
            if !exp.trim().is_empty() {
                return Some(exp.to_string());
            }
        }
        if let Some(rk) = repo_key.filter(|s| !s.is_empty()) {
            return self.repo_id_prefix(rk);
        }
        let def_key = self.default_repo_key()?;
        if let Some(alias) = self.repo_id_prefix(&def_key) {
            return Some(alias);
        }
        Some(def_key)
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

    #[test]
    fn resolve_task_id_prefix_matches_go_precedence() {
        // Mined from config_test.go:TestRepoPrefixesValidationPrecedenceAndRoutingInvariance
        // and task_cmd_test.go:TestTaskCmdCreateRepoPrefixAndDefaults
        let cfg = QmConfig::parse_str(
            r#"
repo = "/tmp/api"

[repos]
api = "/tmp/api"
herdr-quartermaster = "/tmp/herdr-quartermaster"
docs-site = "/tmp/docs-site"

[repo_prefixes]
api = "api-svc"
herdr-quartermaster = "qm"
"#,
        )
        .unwrap();

        assert_eq!(
            cfg.resolve_task_id_prefix(Some("custom"), Some("herdr-quartermaster")),
            Some("custom".to_string())
        );
        assert_eq!(
            cfg.resolve_task_id_prefix(None, Some("herdr-quartermaster")),
            Some("qm".to_string())
        );
        // Unaliased explicit repo leaves prefix None so WriteStore uses repo:<key>
        assert_eq!(cfg.resolve_task_id_prefix(None, Some("docs-site")), None);
        // Primary repo resolves through its [repo_prefixes] alias
        assert_eq!(
            cfg.resolve_task_id_prefix(None, None),
            Some("api-svc".to_string())
        );

        // Ambiguous or unnamed primary repos return None
        let no_repos = QmConfig::parse_str("repo = \"/src/main\"\n").unwrap();
        assert_eq!(no_repos.default_repo_key(), None);
        let ambiguous = QmConfig::parse_str(
            "repo = \"/src/main\"\n[repos]\na = \"/src/main\"\nb = \"/src/main/\"\n",
        )
        .unwrap();
        assert_eq!(ambiguous.default_repo_key(), None);
    }
}
