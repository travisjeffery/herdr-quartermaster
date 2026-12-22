use std::fmt;

/// Errors returned by `qm-compat` canonicalization, parsing, and digest operations.
#[derive(Debug)]
pub enum Error {
    Json(serde_json::Error),
    NonFiniteFloat(f64),
    InvalidTimestamp(String),
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Error::Json(err) => write!(f, "json error: {err}"),
            Error::NonFiniteFloat(v) => write!(f, "json: unsupported float value: {v}"),
            Error::InvalidTimestamp(s) => write!(f, "invalid RFC 3339 timestamp: {s:?}"),
        }
    }
}

impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Error::Json(err) => Some(err),
            Error::NonFiniteFloat(_) | Error::InvalidTimestamp(_) => None,
        }
    }
}

impl From<serde_json::Error> for Error {
    fn from(err: serde_json::Error) -> Self {
        Error::Json(err)
    }
}
