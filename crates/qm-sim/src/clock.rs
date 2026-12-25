//! Deterministic virtual clock implementing both [`qm_core::Clock`] and
//! [`qm_herdr::AsyncClock`]. Sleeping advances virtual time immediately with
//! zero wall-clock latency while emitting seeded bounded jitter.

use std::sync::Mutex;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use qm_core::Clock;
use qm_herdr::{AsyncClock, BoxFuture};

use crate::rng::SeededRng;

/// Default virtual epoch (`2026-12-25T00:00:00Z`).
pub const DEFAULT_SIM_EPOCH_SECS: u64 = 1_798_156_800;

#[derive(Debug)]
struct SimClockInner {
    now: SystemTime,
    rng: SeededRng,
    sleep_calls: u64,
    total_slept: Duration,
    jitter_enabled: bool,
}

#[derive(Debug)]
pub struct SimClock {
    inner: Mutex<SimClockInner>,
}

impl SimClock {
    pub fn new(seed: u64) -> Self {
        Self::at(
            UNIX_EPOCH + Duration::from_secs(DEFAULT_SIM_EPOCH_SECS),
            seed,
        )
    }

    pub fn at(start: SystemTime, seed: u64) -> Self {
        Self {
            inner: Mutex::new(SimClockInner {
                now: start,
                rng: SeededRng::from_seed(seed ^ 0x434c_4f43_4b5f_5349),
                sleep_calls: 0,
                total_slept: Duration::ZERO,
                jitter_enabled: true,
            }),
        }
    }

    pub fn with_jitter(self, enabled: bool) -> Self {
        self.inner.lock().unwrap().jitter_enabled = enabled;
        self
    }

    pub fn advance(&self, dur: Duration) -> SystemTime {
        let mut g = self.inner.lock().unwrap();
        g.now += dur;
        g.now
    }

    pub fn set(&self, ts: SystemTime) {
        self.inner.lock().unwrap().now = ts;
    }

    pub fn sleep_calls(&self) -> u64 {
        self.inner.lock().unwrap().sleep_calls
    }

    pub fn total_slept(&self) -> Duration {
        self.inner.lock().unwrap().total_slept
    }
}

impl Clock for SimClock {
    fn now(&self) -> SystemTime {
        self.inner.lock().unwrap().now
    }
}

impl AsyncClock for SimClock {
    fn sleep<'a>(&'a self, dur: Duration) -> BoxFuture<'a, ()> {
        Box::pin(async move {
            let mut g = self.inner.lock().unwrap();
            g.now += dur;
            g.sleep_calls += 1;
            g.total_slept += dur;
        })
    }

    fn jitter_ms(&self, max_ms: u64) -> u64 {
        if max_ms == 0 {
            return 0;
        }
        let mut g = self.inner.lock().unwrap();
        if !g.jitter_enabled {
            return 0;
        }
        g.rng.gen_range_u64(max_ms + 1)
    }
}
