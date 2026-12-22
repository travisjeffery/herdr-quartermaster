use std::fmt;
use std::path::PathBuf;

/// Errors returned by [`crate::Store`] and config/schedule readers.
#[derive(Debug)]
pub enum StoreError {
    CannotConnect {
        host: String,
        dbname: String,
        user: String,
        detail: String,
    },
    UnsupportedSchema {
        found: i32,
        expected: i32,
        versions: Vec<i32>,
    },
    TaskNotFound(String),
    InvalidStatus(String),
    InvalidInput(String),
    Query {
        context: &'static str,
        source: tokio_postgres::Error,
    },
    Pool(String),
    Config(ConfigError),
    Io {
        path: PathBuf,
        source: std::io::Error,
    },
}

impl fmt::Display for StoreError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::CannotConnect {
                host,
                dbname,
                user,
                detail,
            } => write!(
                f,
                "cannot connect to postgres (socket={host}, db={dbname}, user={user}): {detail}"
            ),
            Self::UnsupportedSchema {
                found,
                expected,
                versions,
            } => write!(
                f,
                "unsupported schema version: max version is {found}, expected {expected} (applied: {versions:?})"
            ),
            Self::TaskNotFound(id) => write!(f, "task not found: {id}"),
            Self::InvalidStatus(status) => write!(
                f,
                "invalid task status {status:?} (expected one of: open, in_progress, blocked, needs_me, paused, closed)"
            ),
            Self::InvalidInput(msg) => write!(f, "invalid input: {msg}"),
            Self::Query { context, source } => write!(f, "{context}: {source}"),
            Self::Pool(detail) => write!(f, "postgres pool error: {detail}"),
            Self::Config(err) => write!(f, "{err}"),
            Self::Io { path, source } => write!(f, "{}: {source}", path.display()),
        }
    }
}

impl std::error::Error for StoreError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Query { source, .. } => Some(source),
            Self::Config(err) => Some(err),
            Self::Io { source, .. } => Some(source),
            _ => None,
        }
    }
}

impl From<ConfigError> for StoreError {
    fn from(err: ConfigError) -> Self {
        Self::Config(err)
    }
}

/// Errors returned while locating or parsing `config.toml`.
#[derive(Debug)]
pub enum ConfigError {
    HomeUnavailable,
    Io {
        path: PathBuf,
        source: std::io::Error,
    },
    Parse {
        path: Option<PathBuf>,
        source: toml::de::Error,
    },
}

impl fmt::Display for ConfigError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::HomeUnavailable => write!(f, "cannot determine HOME directory for default path"),
            Self::Io { path, source } => {
                write!(f, "cannot read config {}: {source}", path.display())
            }
            Self::Parse {
                path: Some(path),
                source,
            } => write!(f, "cannot parse config {}: {source}", path.display()),
            Self::Parse { path: None, source } => write!(f, "cannot parse config: {source}"),
        }
    }
}

impl std::error::Error for ConfigError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::HomeUnavailable => None,
            Self::Io { source, .. } => Some(source),
            Self::Parse { source, .. } => Some(source),
        }
    }
}
