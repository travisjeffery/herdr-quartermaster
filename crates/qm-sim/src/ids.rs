//! Deterministic [`qm_core::IdSource`] driven by [`SeededRng`].

use std::sync::Mutex;

use qm_core::{
    mint_session_token_with_rng, short_id_with_rng, DomainError, IdSource, TASK_ID_PREFIX,
};

use crate::rng::SeededRng;

#[derive(Debug)]
pub struct SimIdSource {
    rng: Mutex<SeededRng>,
}

impl SimIdSource {
    pub fn new(seed: u64) -> Self {
        Self {
            rng: Mutex::new(SeededRng::from_seed(seed ^ 0x4944_534f_5552_4345)),
        }
    }
}

impl IdSource for SimIdSource {
    fn next_task_id(&self) -> Result<String, DomainError> {
        let mut rng = self.rng.lock().unwrap();
        let short = short_id_with_rng(|buf| {
            rng.fill_bytes(buf);
            Ok(())
        })?;
        Ok(format!("{TASK_ID_PREFIX}-{short}"))
    }

    fn next_protocol_id(&self, kind: &str) -> Result<String, DomainError> {
        let mut rng = self.rng.lock().unwrap();
        let mut buf = [0u8; 6];
        rng.fill_bytes(&mut buf);
        let mut hex = String::with_capacity(12);
        for b in buf {
            use std::fmt::Write as _;
            let _ = write!(hex, "{b:02x}");
        }
        Ok(format!("{kind}-{hex}"))
    }

    fn next_session_token(&self) -> Result<String, DomainError> {
        let mut rng = self.rng.lock().unwrap();
        mint_session_token_with_rng(|buf| {
            rng.fill_bytes(buf);
            Ok(())
        })
    }
}
