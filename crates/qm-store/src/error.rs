use std::fmt;
use std::path::PathBuf;

/// Structured detail carried by [`StoreError::LeaseHeld`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LeaseHeldInfo {
    pub resource: String,
    pub lease_id: String,
    pub holder: String,
    pub expires_at: String,
    pub purpose: String,
}

/// Errors returned by [`crate::Store`], [`crate::WriteStore`], and config/schedule readers.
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
    LiveWritesRefused {
        host: String,
        dbname: String,
    },
    CloseNotSupported,
    TaskNotFound(String),
    NotFound(String),
    LeaseNotFound(String),
    InvalidStatus(String),
    InvalidInput(String),
    InvalidTransition(String),
    Conflict(String),
    AlreadyClaimed {
        task_id: String,
        assignee: String,
    },
    NotAuthorized(String),
    LeaseHeld(Box<LeaseHeldInfo>),
    KeyConflict {
        family: String,
        key: String,
    },
    Busy(String),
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
            Self::LiveWritesRefused { host, dbname } => write!(
                f,
                "refusing write against live database {dbname:?} (socket={host}): set QM_ALLOW_LIVE_WRITES=1 to override during the strangler period, or target a scratch clone via QM_PG_DB"
            ),
            Self::CloseNotSupported => write!(
                f,
                "closing tasks is not supported here: closing belongs to phase 3's verification chain"
            ),
            Self::TaskNotFound(id) => write!(f, "task not found: {id}"),
            Self::NotFound(what) => write!(f, "not found: {what}"),
            Self::LeaseNotFound(what) => write!(f, "lease not found: {what}"),
            Self::InvalidStatus(status) => write!(
                f,
                "invalid task status {status:?} (expected one of: open, in_progress, blocked, needs_me, paused, closed)"
            ),
            Self::InvalidInput(msg) => write!(f, "invalid input: {msg}"),
            Self::InvalidTransition(msg) => write!(f, "invalid state transition: {msg}"),
            Self::Conflict(msg) => write!(f, "conflict: {msg}"),
            Self::AlreadyClaimed { task_id, assignee } => {
                write!(f, "conflict: task {task_id} is already claimed by {assignee}")
            }
            Self::NotAuthorized(msg) => write!(f, "not authorized: {msg}"),
            Self::LeaseHeld(info) => write!(
                f,
                "lease_held: {} is held by {} until {} ({})",
                info.resource, info.holder, info.expires_at, info.lease_id
            ),
            Self::KeyConflict { family, key } => write!(
                f,
                "key_conflict: key {key:?} was already used in {family} for a different request"
            ),
            Self::Busy(msg) => write!(f, "resource busy: {msg}"),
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
