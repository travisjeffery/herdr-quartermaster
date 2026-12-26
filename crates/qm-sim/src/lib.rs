//! Deterministic Simulation Testing (DST) harness for Quartermaster (T2.1).
//!
//! Provides a seeded PRNG ([`SeededRng`]), virtual async clock ([`SimClock`]),
//! deterministic ID/token source ([`SimIdSource`]), fault-injecting Herdr and
//! git fakes ([`FaultInjectingHerdr`], [`FaultInjectingGit`]), an in-memory
//! reference store ([`SimStore`]), and [`SimWorld`] to run thousands of
//! randomized interleavings with crash injection, clock jumps, and global
//! invariant assertions after every step.

pub mod assistant_world;
pub mod clock;
pub mod draft_world;
pub mod git;
pub mod herdr;
pub mod ids;
pub mod memory_world;
pub mod rng;
pub mod store;
pub mod watch_world;
pub mod world;

pub use assistant_world::{SimAssistantAction, SimAssistantWorld};
pub use clock::{SimClock, DEFAULT_SIM_EPOCH_SECS};
pub use draft_world::{SimDraftAction, SimDraftChallenge, SimDraftWorld, SimExternalDelivery};
pub use git::{FaultInjectingGit, RemovedWorktreeRecord, SimWorktree};
pub use herdr::{FaultInjectingHerdr, InjectedHerdrFault, SimPane};
pub use ids::SimIdSource;
pub use memory_world::{SimMemoryAction, SimMemoryWorld};
pub use rng::SeededRng;
pub use store::{
    SimCleanupProj, SimDispatch, SimEvent, SimReviewLoop, SimReviewRound, SimStore, SimTask,
    SimVerificationProj,
};
pub use watch_world::{SimAutomatedWake, SimDeliveredNotification, SimWatchAction, SimWatchWorld};
pub use world::{SimAction, SimWorld};
