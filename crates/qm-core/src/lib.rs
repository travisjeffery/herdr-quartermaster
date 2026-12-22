//! Domain types and rules: task lifecycle, leases, circuit breakers,
//! the review loop state machine, schedule evaluation, and the close
//! verification chain. No I/O lives here; qm-store and qm-herdr are
//! the edges.
