use std::fmt;

/// Pure domain validation and rule errors (no I/O or database concerns).
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum DomainError {
    InvalidInput(String),
    InvalidStatus(String),
    PausedRemoved,
    CloseNotSupported,
    ParseConfig(String),
}

impl fmt::Display for DomainError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::InvalidInput(msg) => write!(f, "invalid input: {msg}"),
            Self::InvalidStatus(status) => write!(
                f,
                "invalid task status {status:?} (expected one of: open, in_progress, blocked, needs_me, closed)"
            ),
            Self::PausedRemoved => write!(
                f,
                "status \"paused\" has been replaced by task holds: use `hold set <id> --reason ...` instead"
            ),
            Self::CloseNotSupported => write!(
                f,
                "closing tasks is not supported here: closing requires a close verdict (phase 3 verification chain)"
            ),
            Self::ParseConfig(msg) => write!(f, "cannot parse config: {msg}"),
        }
    }
}

impl std::error::Error for DomainError {}
