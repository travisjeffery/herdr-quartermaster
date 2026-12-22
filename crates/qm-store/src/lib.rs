//! Postgres access against the existing Quartermaster store,
//! unchanged: same schema (the Go migration chain, frozen at 16),
//! same roles and row-level security, same digest obligations.
//!
//! tokio-postgres + deadpool-postgres rather than sqlx: sqlx's
//! compile-time-checked queries need a live database (or a prepared
//! offline cache) at build time, which fights this repo's
//! build-from-anywhere release flow. The differential and
//! store-behaviour tests carry the safety instead.

use tokio_postgres::{Client, Config, Error, NoTls};

pub const DEFAULT_PG_SOCKET: &str = "/run/user/1000/qm-pg";
pub const DEFAULT_PG_USER: &str = "tj";

pub async fn connect(host: &str, user: &str, dbname: &str) -> Result<Client, Error> {
    let mut cfg = Config::new();
    cfg.host(host);
    cfg.user(user);
    cfg.dbname(dbname);

    let (client, connection) = cfg.connect(NoTls).await?;
    tokio::spawn(async move {
        if let Err(err) = connection.await {
            eprintln!("qm-store connection error: {err}");
        }
    });
    Ok(client)
}
