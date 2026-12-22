//! Postgres access against the existing Quartermaster store,
//! unchanged: same schema (the Go migration chain, frozen at 16),
//! same roles and row-level security, same digest obligations.
//!
//! tokio-postgres + deadpool-postgres rather than sqlx: sqlx's
//! compile-time-checked queries need a live database (or a prepared
//! offline cache) at build time, which fights this repo's
//! build-from-anywhere release flow. The differential and
//! store-behaviour tests carry the safety instead.
