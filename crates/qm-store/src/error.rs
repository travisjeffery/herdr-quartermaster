use std::fmt;
use std::path::PathBuf;

use qm_core::{format_system_time_rfc3339, DomainError, TransitionError};

/// Structured detail carried by [`StoreError::LeaseHeld`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LeaseHeldInfo {
    pub resource: String,
    pub lease_id: String,
    pub holder: String,
    pub expires_at: String,
    pub purpose: String,
}

/// Structured detail carried by [`StoreError::AlreadyClaimed`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AlreadyClaimedInfo {
    pub task_id: String,
    pub claimed_by: String,
    pub fencing: i64,
    pub expires_at: Option<String>,
}

/// Errors returned by [`crate::Store`], [`crate::WriteStore`], migrations, and the legacy importer.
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
    MigrationChecksumMismatch {
        version: i32,
        expected_name: String,
        found_name: String,
        expected_checksum: String,
        found_checksum: String,
    },
    Domain(DomainError),
    TaskNotFound(String),
    NotFound(String),
    LeaseNotFound(String),
    InvalidTransition(String),
    Conflict(String),
    AlreadyClaimed(Box<AlreadyClaimedInfo>),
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
                "unsupported qm schema version: max version is {found}, expected {expected} (applied: {versions:?}); run `quartermaster-rs init` to initialize"
            ),
            Self::MigrationChecksumMismatch {
                version,
                expected_name,
                found_name,
                expected_checksum,
                found_checksum,
            } => write!(
                f,
                "migration {version} checksum mismatch: expected {expected_name} ({expected_checksum}), found {found_name} ({found_checksum})"
            ),
            Self::Domain(err) => write!(f, "{err}"),
            Self::TaskNotFound(id) => write!(f, "task not found: {id}"),
            Self::NotFound(what) => write!(f, "not found: {what}"),
            Self::LeaseNotFound(what) => write!(f, "lease not found: {what}"),
            Self::InvalidTransition(msg) => write!(f, "invalid state transition: {msg}"),
            Self::Conflict(msg) => write!(f, "conflict: {msg}"),
            Self::AlreadyClaimed(info) => match &info.expires_at {
                Some(exp) => write!(
                    f,
                    "conflict: task {} is already claimed by {} (fencing {}, expires {})",
                    info.task_id, info.claimed_by, info.fencing, exp
                ),
                None => write!(
                    f,
                    "conflict: task {} is already claimed by {} (fencing {})",
                    info.task_id, info.claimed_by, info.fencing
                ),
            },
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
            Self::Domain(err) => Some(err),
            Self::Query { source, .. } => Some(source),
            Self::Config(err) => Some(err),
            Self::Io { source, .. } => Some(source),
            _ => None,
        }
    }
}

impl From<DomainError> for StoreError {
    fn from(err: DomainError) -> Self {
        Self::Domain(err)
    }
}

impl From<ConfigError> for StoreError {
    fn from(err: ConfigError) -> Self {
        Self::Config(err)
    }
}

impl From<TransitionError> for StoreError {
    fn from(err: TransitionError) -> Self {
        match err {
            TransitionError::CloseNotSupported => Self::Domain(DomainError::CloseNotSupported),
            TransitionError::InvalidInput(msg) => Self::Domain(DomainError::InvalidInput(msg)),
            TransitionError::AlreadyClosed { task_id, action } => {
                Self::InvalidTransition(format!("cannot {action} closed task {task_id}"))
            }
            TransitionError::InvalidTransition(msg) | TransitionError::InvariantViolation(msg) => {
                Self::InvalidTransition(msg)
            }
            TransitionError::AlreadyClaimed {
                task_id,
                holder,
                fencing,
                expires_at,
            } => Self::AlreadyClaimed(Box::new(AlreadyClaimedInfo {
                task_id,
                claimed_by: holder,
                fencing,
                expires_at: expires_at.map(format_system_time_rfc3339),
            })),
            TransitionError::FencingMismatch {
                task_id,
                expected,
                actual,
            } => Self::Conflict(format!(
                "claim fencing mismatch on {task_id}: expected {expected}, found {actual}"
            )),
        }
    }
}

/// Errors returned while locating or reading `config.toml` from disk.
#[derive(Debug)]
pub enum ConfigError {
    HomeUnavailable,
    Io {
        path: PathBuf,
        source: std::io::Error,
    },
    Parse {
        path: Option<PathBuf>,
        detail: String,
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
                detail,
            } => write!(f, "cannot parse config {}: {detail}", path.display()),
            Self::Parse { path: None, detail } => write!(f, "cannot parse config: {detail}"),
        }
    }
}

impl std::error::Error for ConfigError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Io { source, .. } => Some(source),
            _ => None,
        }
    }
}
