use std::time::SystemTime;

use qm_core::{
    format_system_time_rfc3339, sha256_hex, SchemaMigration, SchemaStatus, CURRENT_SCHEMA_VERSION,
};
use tokio_postgres::Client;

use crate::error::StoreError;

pub struct EmbeddedMigration {
    pub version: i32,
    pub name: &'static str,
    pub sql: &'static str,
}

pub const MIGRATIONS: &[EmbeddedMigration] = &[
    EmbeddedMigration {
        version: 1,
        name: "0001_initial",
        sql: include_str!("../migrations/0001_initial.sql"),
    },
    EmbeddedMigration {
        version: 2,
        name: "0002_messages",
        sql: include_str!("../migrations/0002_messages.sql"),
    },
    EmbeddedMigration {
        version: 3,
        name: "0003_projections",
        sql: include_str!("../migrations/0003_projections.sql"),
    },
    EmbeddedMigration {
        version: 4,
        name: "0004_state_integrity",
        sql: include_str!("../migrations/0004_state_integrity.sql"),
    },
    EmbeddedMigration {
        version: 5,
        name: "0005_verification_harness",
        sql: include_str!("../migrations/0005_verification_harness.sql"),
    },
    EmbeddedMigration {
        version: 6,
        name: "0006_frontier",
        sql: include_str!("../migrations/0006_frontier.sql"),
    },
    EmbeddedMigration {
        version: 7,
        name: "0007_assistant_core",
        sql: include_str!("../migrations/0007_assistant_core.sql"),
    },
    EmbeddedMigration {
        version: 8,
        name: "0008_approvals_drafts",
        sql: include_str!("../migrations/0008_approvals_drafts.sql"),
    },
    EmbeddedMigration {
        version: 9,
        name: "0009_watches_notifications",
        sql: include_str!("../migrations/0009_watches_notifications.sql"),
    },
    EmbeddedMigration {
        version: 10,
        name: "0010_memory_graph",
        sql: include_str!("../migrations/0010_memory_graph.sql"),
    },
];

/// Applies any unapplied Rust-owned migrations to the target database, verifying
/// SHA-256 checksums for migrations already recorded in `qm.schema_migrations`.
pub async fn run_migrations(client: &mut Client) -> Result<SchemaStatus, StoreError> {
    client
        .batch_execute(
            "CREATE SCHEMA IF NOT EXISTS qm; \
             CREATE TABLE IF NOT EXISTS qm.schema_migrations ( \
                 version INTEGER PRIMARY KEY CHECK (version > 0), \
                 name TEXT NOT NULL CHECK (name <> ''), \
                 checksum_sha256 TEXT NOT NULL CHECK (checksum_sha256 ~ '^[0-9a-f]{64}$'), \
                 applied_at TIMESTAMPTZ NOT NULL DEFAULT now() \
             );",
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "bootstrap qm.schema_migrations",
            source,
        })?;

    for mig in MIGRATIONS {
        let checksum = sha256_hex(mig.sql.as_bytes());
        let existing = client
            .query_opt(
                "SELECT name, checksum_sha256 FROM qm.schema_migrations WHERE version = $1",
                &[&mig.version],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "check applied migration",
                source,
            })?;

        if let Some(row) = existing {
            let applied_name: String = row.get(0);
            let applied_checksum: String = row.get(1);
            if applied_name != mig.name || applied_checksum != checksum {
                return Err(StoreError::MigrationChecksumMismatch {
                    version: mig.version,
                    expected_name: mig.name.to_string(),
                    found_name: applied_name,
                    expected_checksum: checksum,
                    found_checksum: applied_checksum,
                });
            }
            continue;
        }

        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin migration transaction",
                source,
            })?;
        tx.batch_execute(mig.sql)
            .await
            .map_err(|source| StoreError::Query {
                context: "apply migration sql",
                source,
            })?;
        tx.execute(
            "INSERT INTO qm.schema_migrations (version, name, checksum_sha256) \
             VALUES ($1, $2, $3)",
            &[&mig.version, &mig.name, &checksum],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "record applied migration",
            source,
        })?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit migration transaction",
            source,
        })?;
    }

    read_schema_status_from_client(client).await
}

pub(crate) async fn read_schema_status_from_client(
    client: &mut Client,
) -> Result<SchemaStatus, StoreError> {
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin read-only transaction",
            source,
        })?;
    let rows = tx
        .query(
            "SELECT version, name, checksum_sha256, applied_at \
             FROM qm.schema_migrations \
             ORDER BY version ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read qm.schema_migrations",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;

    let mut migrations = Vec::with_capacity(rows.len());
    let mut versions = Vec::with_capacity(rows.len());
    for row in rows {
        let version: i32 = row.get(0);
        let applied_at: SystemTime = row.get(3);
        versions.push(version);
        migrations.push(SchemaMigration {
            version,
            name: row.get(1),
            checksum_sha256: row.get(2),
            applied_at: format_system_time_rfc3339(applied_at),
        });
    }
    let max_version = versions.iter().copied().max().unwrap_or(0);
    Ok(SchemaStatus {
        versions,
        migrations,
        max_version,
        expected_version: CURRENT_SCHEMA_VERSION,
    })
}

pub fn validate_schema_status(status: &SchemaStatus) -> Result<(), StoreError> {
    if status.max_version != CURRENT_SCHEMA_VERSION {
        return Err(StoreError::UnsupportedSchema {
            found: status.max_version,
            expected: CURRENT_SCHEMA_VERSION,
            versions: status.versions.clone(),
        });
    }
    Ok(())
}
