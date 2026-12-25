use std::fmt;
use std::path::PathBuf;
use std::time::Duration;

/// Errors returned by the Herdr Unix-socket client and git worktree manager.
#[derive(Debug)]
pub enum HerdrError {
    SocketNotFound(PathBuf),
    Connect {
        path: PathBuf,
        source: std::io::Error,
    },
    Timeout {
        method: String,
        timeout: Duration,
    },
    Rpc {
        method: String,
        code: String,
        message: String,
    },
    Protocol(String),
    Git {
        command: String,
        stderr: String,
    },
    GitTimeout {
        command: String,
        timeout: Duration,
    },
    InvalidInput(String),
    AgyTrust {
        path: PathBuf,
        message: String,
    },
    Io {
        context: String,
        source: std::io::Error,
    },
}

impl HerdrError {
    /// Returns the structured Herdr RPC error code when this is an [`Self::Rpc`] error.
    pub fn rpc_code(&self) -> Option<&str> {
        match self {
            Self::Rpc { code, .. } => Some(code.as_str()),
            _ => None,
        }
    }

    /// Returns true if this is a structured Herdr RPC error matching `code`.
    pub fn is_rpc_code(&self, want: &str) -> bool {
        self.rpc_code() == Some(want)
    }
}

impl fmt::Display for HerdrError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::SocketNotFound(path) => write!(
                f,
                "herdr socket not found at {} (is herdr running? set HERDR_SOCKET_PATH to override)",
                path.display()
            ),
            Self::Connect { path, source } => {
                write!(f, "cannot connect to herdr socket {}: {source}", path.display())
            }
            Self::Timeout { method, timeout } => write!(
                f,
                "herdr {method} timed out after {}ms",
                timeout.as_millis()
            ),
            Self::Rpc {
                method,
                code,
                message,
            } => write!(f, "herdr {method}: {code}: {message}"),
            Self::Protocol(msg) => write!(f, "herdr protocol error: {msg}"),
            Self::Git { command, stderr } => {
                if stderr.trim().is_empty() {
                    write!(f, "{command} failed")
                } else {
                    write!(f, "{command} failed: {}", stderr.trim())
                }
            }
            Self::GitTimeout { command, timeout } => write!(
                f,
                "git command `{command}` timed out after {}ms",
                timeout.as_millis()
            ),
            Self::InvalidInput(msg) => write!(f, "invalid input: {msg}"),
            Self::AgyTrust { path, message } => write!(
                f,
                "failed to seed agy folder trust in {}: {message}",
                path.display()
            ),
            Self::Io { context, source } => write!(f, "{context}: {source}"),
        }
    }
}

impl std::error::Error for HerdrError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Connect { source, .. } | Self::Io { source, .. } => Some(source),
            _ => None,
        }
    }
}
