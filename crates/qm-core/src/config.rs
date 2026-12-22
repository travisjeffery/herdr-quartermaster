use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};

use crate::error::DomainError;
use crate::ids::clean_posix_path;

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
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_live_config_leniently_and_resolves_default_repo() {
        let cfg = QmConfig::parse_str(
            r#"
repo = "/workspace/app/"
unknown_top_level = 123

[repos]
app = "/workspace/app"
infra = "/workspace/infra"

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
    }
}
