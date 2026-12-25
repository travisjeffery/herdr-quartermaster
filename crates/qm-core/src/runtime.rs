//! Injectable runtime seams (`Clock` and `IdSource`) for deterministic
//! simulation testing (DST) while keeping `qm-core` zero-I/O.

use std::time::SystemTime;

use crate::error::DomainError;
use crate::ids::{generate_task_id, mint_protocol_id};
use crate::session::mint_session_token;
use crate::time::truncate_to_micros;

/// Injectable wall-clock source shared across `qm-store`, `qm-orchestrator`,
/// and `qm-sim`.
pub trait Clock: Send + Sync {
    /// Returns the current timestamp.
    fn now(&self) -> SystemTime;

    /// Returns the current timestamp truncated to PostgreSQL microsecond precision.
    fn now_micros(&self) -> SystemTime {
        truncate_to_micros(self.now())
    }
}

/// Injectable identifier & token generator so tests and DST simulations can
/// replay identical IDs and session tokens deterministically.
pub trait IdSource: Send + Sync {
    /// Generates a flat opaque task ID (`t-<6 base36>`).
    fn next_task_id(&self) -> Result<String, DomainError>;

    /// Mints a protocol ID of the form `<kind>-<12 lowercase hex>`.
    fn next_protocol_id(&self, kind: &str) -> Result<String, DomainError>;

    /// Mints an opaque per-dispatch session token (`qm_sess_<64 lowercase hex>`).
    fn next_session_token(&self) -> Result<String, DomainError>;
}

/// Production [`Clock`] backed by [`SystemTime::now`].
#[derive(Debug, Default, Clone, Copy)]
pub struct SystemClock;

impl Clock for SystemClock {
    fn now(&self) -> SystemTime {
        SystemTime::now()
    }
}

/// Production [`IdSource`] backed by OS randomness (`getrandom`).
#[derive(Debug, Default, Clone, Copy)]
pub struct RandomIdSource;

impl IdSource for RandomIdSource {
    fn next_task_id(&self) -> Result<String, DomainError> {
        generate_task_id()
    }

    fn next_protocol_id(&self, kind: &str) -> Result<String, DomainError> {
        mint_protocol_id(kind)
    }

    fn next_session_token(&self) -> Result<String, DomainError> {
        mint_session_token()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::ids::valid_task_id;
    use crate::session::is_valid_session_token_format;

    #[test]
    fn system_clock_and_random_id_source_produce_valid_values() {
        let clock = SystemClock;
        let ts = clock.now_micros();
        assert_eq!(ts, truncate_to_micros(ts));

        let ids = RandomIdSource;
        let tid = ids.next_task_id().unwrap();
        assert!(valid_task_id(&tid));

        let evt = ids.next_protocol_id("evt").unwrap();
        assert!(evt.starts_with("evt-"));
        assert_eq!(evt.len(), 16);

        let tok = ids.next_session_token().unwrap();
        assert!(is_valid_session_token_format(&tok));
    }
}
