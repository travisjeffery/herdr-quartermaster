//! `store` subcommands for the dedicated PostgreSQL store: WAL archiving
//! (`store wal push`), logical backups (`store backup`) and restore
//! verification (`store restore-verify`).
//!
//! These are faithful ports of the Go implementations that previously lived
//! in `store_ops.go`, `store_wal.go`, `store_backup_manifest.go` and
//! `internal/store/postgres/restore_parity.go` (removed when the repo became
//! Rust-only; the Go source is in git history). Where the Go behaviour and
//! any summary of it disagree, the Go behaviour is what is implemented here.

use std::collections::BTreeMap;
use std::fs;
use std::io::{Read, Write};
use std::os::unix::ffi::OsStrExt;
use std::os::unix::fs::{MetadataExt, PermissionsExt};
use std::path::{Path, PathBuf};
use std::process::{Command, ExitCode, Stdio};
use std::time::{SystemTime, UNIX_EPOCH};

use clap::{Args, Subcommand};
use qm_store::{DomainError, Store};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};

use crate::dispatch::CliError;

pub const IDENTITY_COMMENT_PREFIX: &str = "quartermaster-store:v1:";
const DEFAULT_DATABASE: &str = "quartermaster";
const DEFAULT_PORT: u16 = 5432;
const MIN_PG_MAJOR: i64 = 16;
const MIN_PG_VERSION_NUM: i64 = 160000;
const BACKUP_LOCK_WAIT_MS: i64 = 15000;
const RETENTION_DAILY: usize = 7;
const RETENTION_WEEKLY: usize = 4;
const RETENTION_PRE: usize = 3;
const MAX_SOCKET_PATH: usize = 103;
const SOURCE_PG_BACKUP: &str = "pg_backup";
const SOURCE_PG_RESTORE_VERIFY: &str = "pg_restore_verify";

// ---------------------------------------------------------------------------
// CLI
// ---------------------------------------------------------------------------

#[derive(Debug, Args, Clone, Default)]
pub struct StorePathArgs {
    /// Root directory for versioned PGDATA and backups
    #[arg(long)]
    pub data_dir: Option<String>,
    /// Versioned PostgreSQL data directory
    #[arg(long)]
    pub pgdata: Option<String>,
    /// Managed PostgreSQL config directory
    #[arg(long)]
    pub config_dir: Option<String>,
    /// pg_dump archive directory
    #[arg(long)]
    pub backup_dir: Option<String>,
    /// Continuous WAL archive directory
    #[arg(long)]
    pub archive_dir: Option<String>,
    /// Local Unix socket directory
    #[arg(long)]
    pub socket_dir: Option<String>,
    /// Target database name
    #[arg(long)]
    pub database: Option<String>,
    /// Local Unix socket port number
    #[arg(long)]
    pub port: Option<u16>,
}

#[derive(Debug, Subcommand)]
pub enum StoreCommand {
    /// Continuous WAL archiving helpers
    Wal {
        #[command(subcommand)]
        action: WalCommand,
    },
    /// Take a logical backup (pg_dump) with a row-parity manifest
    Backup {
        #[command(flatten)]
        paths: StorePathArgs,
        /// Optional backup tag (e.g. pre-migration)
        #[arg(long)]
        tag: Option<String>,
        /// PostgreSQL role for pg_dump (default: qm_backup if present, else local owner)
        #[arg(long)]
        user: Option<String>,
        /// Do not update source health
        #[arg(long)]
        no_health: bool,
    },
    /// Restore the latest (or named) backup into a throwaway cluster and verify it
    RestoreVerify {
        #[command(flatten)]
        paths: StorePathArgs,
        /// Specific .dump archive to verify (default: latest in --backup-dir)
        #[arg(long)]
        file: Option<String>,
        /// Skip live schema_migrations head comparison
        #[arg(long)]
        offline: bool,
        /// Do not update source health
        #[arg(long)]
        no_health: bool,
    },
    /// Verify materialized projection tables match replay of qm.events / qm.messages (read-only)
    VerifyProjections,
}

#[derive(Debug, Subcommand)]
pub enum WalCommand {
    /// Archive one WAL file (PostgreSQL archive_command: %p %f)
    Push {
        /// WAL archive directory
        #[arg(long)]
        archive_dir: String,
        /// Path PostgreSQL passes (%p, pg_wal/NAME form)
        path: String,
        /// WAL file name (%f)
        name: String,
    },
}

pub async fn execute(cmd: StoreCommand, as_json: bool) -> Result<ExitCode, CliError> {
    match cmd {
        StoreCommand::Wal {
            action:
                WalCommand::Push {
                    archive_dir,
                    path,
                    name,
                },
        } => {
            // Go storeWALPushCmd: NAME must be a valid WAL name and PATH must
            // be PostgreSQL's matching pg_wal/NAME form.
            if !valid_wal_file_name(&name) || path != format!("pg_wal/{name}") {
                return Err(invalid(
                    "store wal push requires PostgreSQL's matching pg_wal/NAME and NAME arguments",
                ));
            }
            match wal_push(&archive_dir, &path, &name) {
                Ok(outcome) => {
                    if outcome.starts_with("already") {
                        eprintln!("quartermaster: {name} {outcome}");
                    }
                    Ok(ExitCode::SUCCESS)
                }
                Err(err) => Err(invalid(format!("store wal push {name}: {err}"))),
            }
        }
        StoreCommand::Backup {
            paths,
            tag,
            user,
            no_health,
        } => {
            let tag = tag.unwrap_or_default().trim().to_string();
            let user = user.unwrap_or_default().trim().to_string();
            match store_backup(&paths, &tag, &user, !no_health).await {
                Ok(res) => {
                    if as_json {
                        println!(
                            "{}",
                            serde_json::to_string(&res).map_err(|e| invalid(e.to_string()))?
                        );
                    } else {
                        println!(
                            "backup complete: {} ({}, {} tables, {} rows)",
                            res.archive,
                            plain_bytes(res.size_bytes),
                            res.parity_tables,
                            res.parity_rows
                        );
                        if !res.pruned.is_empty() {
                            println!("pruned {} old backup archive(s)", res.pruned.len());
                        }
                    }
                    Ok(ExitCode::SUCCESS)
                }
                Err(err) => {
                    if as_json {
                        println!("{{\"ok\":false,\"error\":{}}}", json_string(&err));
                        Ok(ExitCode::FAILURE)
                    } else {
                        Err(invalid(err))
                    }
                }
            }
        }
        StoreCommand::RestoreVerify {
            paths,
            file,
            offline,
            no_health,
        } => {
            let file = file.unwrap_or_default().trim().to_string();
            let (res, err) = store_restore_verify(&paths, &file, offline, !no_health).await;
            if as_json {
                if let Some(err) = &err {
                    if res.checks.is_empty() {
                        println!("{{\"ok\":false,\"error\":{}}}", json_string(err));
                    } else {
                        println!(
                            "{}",
                            serde_json::to_string(&res).map_err(|e| invalid(e.to_string()))?
                        );
                    }
                    return Ok(ExitCode::FAILURE);
                }
                println!(
                    "{}",
                    serde_json::to_string(&res).map_err(|e| invalid(e.to_string()))?
                );
                return Ok(if res.ok {
                    ExitCode::SUCCESS
                } else {
                    ExitCode::FAILURE
                });
            }
            let failed = write_store_checks(&res.checks);
            if let Some(err) = err {
                return Err(invalid(err));
            }
            println!(
                "the latest backup restores cleanly: {} ({}, {} tables, {} rows)",
                res.archive,
                store_checks_summary(&res.checks, failed),
                res.parity_tables_checked,
                res.parity_rows_checked
            );
            Ok(ExitCode::SUCCESS)
        }
        StoreCommand::VerifyProjections => {
            let store = Store::connect_env().await?;
            let report = store.verify_projections().await?;
            if as_json {
                println!(
                    "{}",
                    serde_json::to_string_pretty(&report).map_err(|e| invalid(e.to_string()))?
                );
            } else {
                for t in &report.tables {
                    let status = if t.ok { "ok" } else { "MISMATCH" };
                    println!(
                        "  [{status}] {:<28} expected={} actual={} mismatches={}",
                        t.table, t.expected_rows, t.actual_rows, t.mismatch_count
                    );
                }
                if report.ok {
                    println!(
                        "All {} materialized projection tables match event replay.",
                        report.tables.len()
                    );
                } else {
                    println!("Found {} projection mismatch(es):", report.mismatches.len());
                    for m in &report.mismatches {
                        println!("  - {} [{}]: {}", m.table, m.key, m.detail);
                    }
                }
            }
            if report.ok {
                Ok(ExitCode::SUCCESS)
            } else {
                Ok(ExitCode::FAILURE)
            }
        }
    }
}

fn invalid(msg: impl Into<String>) -> CliError {
    DomainError::InvalidInput(msg.into()).into()
}

fn json_string(s: &str) -> String {
    serde_json::to_string(s).unwrap_or_else(|_| "\"\"".to_string())
}

// ---------------------------------------------------------------------------
// Small helpers
// ---------------------------------------------------------------------------

fn current_uid() -> u32 {
    fs::metadata("/proc/self").map(|m| m.uid()).unwrap_or(0)
}

fn current_username() -> Result<String, String> {
    if let Ok(u) = std::env::var("USER") {
        if !u.trim().is_empty() {
            return Ok(u.trim().to_string());
        }
    }
    // Fall back to the passwd entry for our uid.
    let uid = current_uid();
    if let Ok(passwd) = fs::read_to_string("/etc/passwd") {
        for line in passwd.lines() {
            let parts: Vec<&str> = line.split(':').collect();
            if parts.len() > 2 && parts[2].parse::<u32>().ok() == Some(uid) {
                return Ok(parts[0].to_string());
            }
        }
    }
    Err("resolve current OS user: empty username".to_string())
}

fn fsync_path(path: &Path) -> Result<(), String> {
    let f = fs::File::open(path).map_err(|e| e.to_string())?;
    f.sync_all().map_err(|e| e.to_string())
}

fn sha256_file(path: &Path) -> Result<(String, i64), String> {
    let mut f = fs::File::open(path).map_err(|e| format!("open {}: {e}", path.display()))?;
    let mut h = Sha256::new();
    let n = std::io::copy(&mut f, &mut h).map_err(|e| format!("hash {}: {e}", path.display()))?;
    Ok((hex::encode(h.finalize()), n as i64))
}

fn random_hex(bytes: usize) -> Result<String, String> {
    let mut buf = vec![0u8; bytes];
    let mut f = fs::File::open("/dev/urandom").map_err(|e| e.to_string())?;
    f.read_exact(&mut buf).map_err(|e| e.to_string())?;
    Ok(hex::encode(buf))
}

/// Go `plainBytes`: a size a person can judge: "412 KB", "18 MB".
pub fn plain_bytes(n: i64) -> String {
    if n < 1024 {
        format!("{n} bytes")
    } else if n < 1024 * 1024 {
        format!("{:.0} KB", n as f64 / 1024.0)
    } else if n < 1024 * 1024 * 1024 {
        format!("{:.1} MB", n as f64 / (1024.0 * 1024.0))
    } else {
        format!("{:.1} GB", n as f64 / (1024.0 * 1024.0 * 1024.0))
    }
}

fn is_hex64(s: &str) -> bool {
    s.len() == 64
        && s.bytes()
            .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
}

fn is_upper_hex(s: &str, len: usize) -> bool {
    s.len() == len
        && s.bytes()
            .all(|b| b.is_ascii_digit() || (b'A'..=b'F').contains(&b))
}

// --- time ------------------------------------------------------------------

/// Days from civil date (Howard Hinnant's algorithm).
fn days_from_civil(y: i64, m: u32, d: u32) -> i64 {
    let y = if m <= 2 { y - 1 } else { y };
    let era = if y >= 0 { y } else { y - 399 } / 400;
    let yoe = y - era * 400;
    let mp = ((m + 9) % 12) as i64;
    let doy = (153 * mp + 2) / 5 + d as i64 - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146097 + doe - 719468
}

fn civil_from_days(z: i64) -> (i64, u32, u32) {
    let z = z + 719468;
    let era = if z >= 0 { z } else { z - 146096 } / 146097;
    let doe = z - era * 146097;
    let yoe = (doe - doe / 1460 + doe / 36524 - doe / 146096) / 365;
    let y = yoe + era * 400;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = (doy - (153 * mp + 2) / 5 + 1) as u32;
    let m = if mp < 10 { mp + 3 } else { mp - 9 } as u32;
    (if m <= 2 { y + 1 } else { y }, m, d)
}

/// ISO 8601 week (year, week) for a civil date.
fn iso_week(y: i64, m: u32, d: u32) -> (i64, u32) {
    let days = days_from_civil(y, m, d);
    // Weekday with Monday=1..Sunday=7; epoch day 0 (1970-01-01) was Thursday.
    let weekday = (days + 3).rem_euclid(7) + 1;
    let thursday = days + (4 - weekday);
    let (iso_year, _, _) = civil_from_days(thursday);
    let jan1 = days_from_civil(iso_year, 1, 1);
    (iso_year, ((thursday - jan1) / 7 + 1) as u32)
}

struct UtcNow {
    secs: i64,
    nanos: u32,
}

fn utc_now() -> UtcNow {
    let dur = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default();
    UtcNow {
        secs: dur.as_secs() as i64,
        nanos: dur.subsec_nanos(),
    }
}

impl UtcNow {
    fn backup_stamp(&self) -> String {
        let (y, m, d, hh, mm, ss) = self.parts();
        format!("{y:04}-{m:02}-{d:02}T{hh:02}-{mm:02}-{ss:02}Z")
    }
    /// Go `time.Time` JSON form (RFC 3339 with nanoseconds, trailing zeros cut).
    fn rfc3339(&self) -> String {
        let (y, m, d, hh, mm, ss) = self.parts();
        let base = format!("{y:04}-{m:02}-{d:02}T{hh:02}:{mm:02}:{ss:02}");
        if self.nanos == 0 {
            return format!("{base}Z");
        }
        let frac = format!("{:09}", self.nanos);
        format!("{base}.{}Z", frac.trim_end_matches('0'))
    }
    fn parts(&self) -> (i64, u32, u32, u32, u32, u32) {
        let days = self.secs.div_euclid(86400);
        let tod = self.secs.rem_euclid(86400);
        let (y, m, d) = civil_from_days(days);
        (
            y,
            m,
            d,
            (tod / 3600) as u32,
            ((tod % 3600) / 60) as u32,
            (tod % 60) as u32,
        )
    }
}

// --- private dirs/files ------------------------------------------------------

/// Go `ensureStorePrivateDir`: create 0700 if missing, enforce owner, chmod 0700.
fn ensure_store_private_dir(dir: &Path, uid: u32) -> Result<(), String> {
    match fs::symlink_metadata(dir) {
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            fs::create_dir_all(dir).map_err(|e| e.to_string())?;
            fs::set_permissions(dir, fs::Permissions::from_mode(0o700)).map_err(|e| e.to_string())
        }
        Err(e) => Err(e.to_string()),
        Ok(md) => {
            if md.file_type().is_symlink() {
                return Err(format!("{} must not be a symlink", dir.display()));
            }
            if !md.is_dir() {
                return Err(format!("{} exists and is not a directory", dir.display()));
            }
            if md.uid() != uid {
                return Err(format!(
                    "{} is owned by uid {}, want {}",
                    dir.display(),
                    md.uid(),
                    uid
                ));
            }
            fs::set_permissions(dir, fs::Permissions::from_mode(0o700)).map_err(|e| e.to_string())
        }
    }
}

/// Go `checkStorePrivateDir`: exists, dir, owner, mode exactly 0700.
fn check_store_private_dir(dir: &Path, uid: u32) -> Result<(), String> {
    let md = fs::symlink_metadata(dir).map_err(|e| e.to_string())?;
    if md.file_type().is_symlink() {
        return Err(format!("{} must not be a symlink", dir.display()));
    }
    if !md.is_dir() {
        return Err(format!("{} is not a directory", dir.display()));
    }
    if md.uid() != uid {
        return Err(format!(
            "{} is owned by uid {}, want {}",
            dir.display(),
            md.uid(),
            uid
        ));
    }
    let perm = md.permissions().mode() & 0o777;
    if perm != 0o700 {
        return Err(format!("{} has mode {perm:04o}, want 0700", dir.display()));
    }
    Ok(())
}

/// Go `writeStorePrivateFile`: temp file in the same dir, 0600, fsync file + dir.
fn write_store_private_file(path: &Path, data: &[u8]) -> Result<(), String> {
    let dir = path.parent().ok_or("path has no parent")?;
    let tmp = dir.join(format!(".qm-pg-{}.tmp", random_hex(6)?));
    let write = (|| -> Result<(), String> {
        let mut f = fs::OpenOptions::new()
            .write(true)
            .create_new(true)
            .open(&tmp)
            .map_err(|e| e.to_string())?;
        fs::set_permissions(&tmp, fs::Permissions::from_mode(0o600)).map_err(|e| e.to_string())?;
        f.write_all(data).map_err(|e| e.to_string())?;
        f.sync_all().map_err(|e| e.to_string())?;
        drop(f);
        fs::rename(&tmp, path).map_err(|e| e.to_string())?;
        fsync_path(dir)
    })();
    if write.is_err() {
        let _ = fs::remove_file(&tmp);
    }
    write
}

// ---------------------------------------------------------------------------
// WAL push (Go store_wal.go)
// ---------------------------------------------------------------------------

/// Go `storeWALFileRE`:
/// `^(?:[0-9A-F]{24}(?:\.partial|\.[0-9A-F]{8}\.backup)?|[0-9A-F]{8}\.history)$`
pub fn valid_wal_file_name(name: &str) -> bool {
    if let Some(hist) = name.strip_suffix(".history") {
        return is_upper_hex(hist, 8);
    }
    if name.len() == 24 {
        return is_upper_hex(name, 24);
    }
    if let Some(base) = name.strip_suffix(".partial") {
        return is_upper_hex(base, 24);
    }
    if let Some(base) = name.strip_suffix(".backup") {
        // .NNNNNNNN.backup where the middle is 8 upper hex and base is a segment
        if let Some((seg, mid)) = base.rsplit_once('.') {
            return is_upper_hex(seg, 24) && is_upper_hex(mid, 8);
        }
        return false;
    }
    false
}

fn is_wal_segment(name: &str) -> bool {
    is_upper_hex(name, 24)
}

/// Go `storeWALStoredName`: segments and .partial files are gzip-compressed.
pub fn wal_stored_name(name: &str) -> String {
    if is_wal_segment(name) || name.ends_with(".partial") {
        format!("{name}.gz")
    } else {
        name.to_string()
    }
}

/// Digest (sha256 hex + size) of a file's content, decompressing `.gz` when
/// `compressed` (Go `storeWALDigest`).
fn wal_digest(path: &Path, compressed: bool) -> Result<(String, i64), String> {
    let f = fs::File::open(path).map_err(|e| e.to_string())?;
    let mut h = Sha256::new();
    let n = if compressed {
        let mut gz = flate2::read::GzDecoder::new(f);
        std::io::copy(&mut gz, &mut h).map_err(|e| format!("read {}: {e}", path.display()))?
    } else {
        let mut f = f;
        std::io::copy(&mut f, &mut h).map_err(|e| format!("read {}: {e}", path.display()))?
    };
    Ok((hex::encode(h.finalize()), n as i64))
}

fn wal_content_digest(path: &Path) -> Result<(String, i64), String> {
    wal_digest(path, path.to_string_lossy().ends_with(".gz"))
}

/// Go `storeWALCompareExisting`. Ok(Some(outcome)) when an identical copy is
/// already archived; Ok(None) when nothing is archived under this name.
fn wal_compare_existing(
    archive_dir: &Path,
    name: &str,
    src: &Path,
) -> Result<Option<String>, String> {
    let mut matched = false;
    for cand in [name.to_string(), format!("{name}.gz")] {
        let p = archive_dir.join(&cand);
        let md = match fs::symlink_metadata(&p) {
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => continue,
            Err(e) => return Err(e.to_string()),
            Ok(md) => md,
        };
        if matched {
            return Err(format!(
                "ambiguous archive: both raw and compressed copies of {name} exist"
            ));
        }
        if !md.is_file() {
            return Err(format!(
                "refusing to archive {name}: {} exists and is not a regular file",
                p.display()
            ));
        }
        let (src_digest, src_size) =
            wal_content_digest(src).map_err(|e| format!("hash WAL file: {e}"))?;
        let (got_digest, got_size) = wal_content_digest(&p).map_err(|e| {
            format!(
                "refusing to overwrite {}, which is already archived and unreadable: {e}",
                p.display()
            )
        })?;
        if got_digest != src_digest || got_size != src_size {
            return Err(format!(
                "refusing to overwrite {}: it is already archived with different content (archive shared with another cluster, or a timeline conflict)",
                p.display()
            ));
        }
        fsync_path(&p)?;
        fsync_path(archive_dir)?;
        matched = true;
    }
    if matched {
        Ok(Some("already archived (identical)".to_string()))
    } else {
        Ok(None)
    }
}

/// Go `storeWALPush`.
pub fn wal_push(archive_dir_raw: &str, src_raw: &str, name: &str) -> Result<String, String> {
    if !valid_wal_file_name(name) {
        return Err(format!(
            "refusing to archive {name:?}: not a WAL segment, timeline history or backup history name"
        ));
    }
    let archive_dir = PathBuf::from(archive_dir_raw);
    if !archive_dir.is_absolute() {
        return Err(format!(
            "archive directory {archive_dir_raw:?} must be absolute"
        ));
    }
    check_store_private_dir(&archive_dir, current_uid())
        .map_err(|e| format!("archive directory: {e}"))?;
    let src = PathBuf::from(src_raw);
    let md = fs::metadata(&src).map_err(|e| format!("open WAL file: {e}"))?;
    if !md.is_file() {
        return Err(format!("WAL file {} is not a regular file", src.display()));
    }
    if let Some(outcome) = wal_compare_existing(&archive_dir, name, &src)? {
        return Ok(outcome);
    }

    let stored = wal_stored_name(name);
    let dst = archive_dir.join(&stored);
    let compressed = stored.ends_with(".gz");
    // Temp file: Go os.CreateTemp(archiveDir, ".qm-wal-"+name+"-*.tmp"), 0600.
    let tmp_path = archive_dir.join(format!(".qm-wal-{name}-{}.tmp", random_hex(6)?));
    let result = (|| -> Result<(String, i64), String> {
        let mut src_file = fs::File::open(&src).map_err(|e| format!("open WAL file: {e}"))?;
        let tmp = fs::OpenOptions::new()
            .write(true)
            .create_new(true)
            .open(&tmp_path)
            .map_err(|e| format!("create temp file in archive: {e}"))?;
        fs::set_permissions(&tmp_path, fs::Permissions::from_mode(0o600))
            .map_err(|e| e.to_string())?;
        let mut h = Sha256::new();
        let mut tee = TeeReader {
            inner: &mut src_file,
            hash: &mut h,
        };
        let src_size = if compressed {
            let mut gz = flate2::write::GzEncoder::new(tmp, flate2::Compression::fast());
            let n =
                std::io::copy(&mut tee, &mut gz).map_err(|e| format!("compress {name}: {e}"))?;
            gz.finish().map_err(|e| format!("compress {name}: {e}"))?;
            n as i64
        } else {
            let mut tmp = tmp;
            let n = std::io::copy(&mut tee, &mut tmp).map_err(|e| format!("copy {name}: {e}"))?;
            tmp.sync_all()
                .map_err(|e| format!("fsync archived {name}: {e}"))?;
            n as i64
        };
        if compressed {
            // GzEncoder::finish consumed the file; fsync via a fresh handle.
            fsync_path(&tmp_path).map_err(|e| format!("fsync archived {name}: {e}"))?;
        }
        let src_digest = hex::encode(h.finalize());
        let (got_digest, got_size) = wal_digest(&tmp_path, compressed)
            .map_err(|e| format!("verify archived {name}: {e}"))?;
        if got_digest != src_digest || got_size != src_size {
            return Err(format!(
                "verify archived {name}: copy does not match the source ({got_digest}/{got_size} != {src_digest}/{src_size})"
            ));
        }
        Ok((src_digest, src_size))
    })();
    if let Err(e) = result {
        let _ = fs::remove_file(&tmp_path);
        return Err(e);
    }
    match fs::hard_link(&tmp_path, &dst) {
        Ok(()) => {}
        Err(e) if e.kind() == std::io::ErrorKind::AlreadyExists => {
            let _ = fs::remove_file(&tmp_path);
            if let Some(outcome) = wal_compare_existing(&archive_dir, name, &src)? {
                return Ok(outcome);
            }
            return Err(format!(
                "publish {}: {e} (the archive filesystem must support hard links for non-clobbering writes)",
                dst.display()
            ));
        }
        Err(e) => {
            let _ = fs::remove_file(&tmp_path);
            return Err(format!(
                "publish {}: {e} (the archive filesystem must support hard links for non-clobbering writes)",
                dst.display()
            ));
        }
    }
    let _ = fs::remove_file(&tmp_path);
    fsync_path(&archive_dir).map_err(|e| format!("fsync archive directory: {e}"))?;
    Ok("archived".to_string())
}

struct TeeReader<'a> {
    inner: &'a mut fs::File,
    hash: &'a mut Sha256,
}

impl Read for TeeReader<'_> {
    fn read(&mut self, buf: &mut [u8]) -> std::io::Result<usize> {
        let n = self.inner.read(buf)?;
        self.hash.update(&buf[..n]);
        Ok(n)
    }
}

// ---------------------------------------------------------------------------
// Backup file names, retention (Go store_ops.go)
// ---------------------------------------------------------------------------

/// Go `storeTagRE`: `^[a-z0-9][a-z0-9._-]{0,47}$`
pub fn valid_backup_tag(tag: &str) -> bool {
    !tag.is_empty()
        && tag.len() <= 48
        && tag.bytes().all(|b| {
            b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'.' | b'_' | b'-')
        })
        && tag
            .as_bytes()
            .first()
            .map(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
            .unwrap_or(false)
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ParsedBackupFile {
    pub name: String,
    /// `YYYY-MM-DDTHH-MM-SSZ` (lexicographic order == chronological order).
    pub timestamp: String,
    pub tag: String,
    pub seq: i64,
}

/// Go `parseBackupFileName` with `storeBackupFileRE`.
pub fn parse_backup_file_name(name: &str) -> Option<ParsedBackupFile> {
    let rest = name.strip_prefix("quartermaster-")?;
    let rest = rest.strip_suffix(".dump")?;
    // Optional .NN seq sits directly before .dump.
    let (rest, seq) = match rest.rsplit_once('.') {
        Some((head, tail)) if !tail.is_empty() && tail.bytes().all(|b| b.is_ascii_digit()) => {
            (head, tail.parse::<i64>().ok()?)
        }
        _ => (rest, 0),
    };
    if rest.len() < 20 {
        return None;
    }
    let (ts, after) = rest.split_at(20);
    if !valid_backup_timestamp(ts) {
        return None;
    }
    let tag = if after.is_empty() {
        String::new()
    } else {
        let t = after.strip_prefix('-')?;
        if !valid_backup_tag(t) {
            return None;
        }
        t.to_string()
    };
    Some(ParsedBackupFile {
        name: name.to_string(),
        timestamp: ts.to_string(),
        tag,
        seq,
    })
}

fn valid_backup_timestamp(ts: &str) -> bool {
    let b = ts.as_bytes();
    if b.len() != 20 || b[19] != b'Z' {
        return false;
    }
    // \d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}Z, and it must be a real date/time
    // (Go time.Parse rejects out-of-range fields).
    let digit = |i: usize| b[i].is_ascii_digit();
    for i in [0, 1, 2, 3, 5, 6, 8, 9, 11, 12, 14, 15, 17, 18] {
        if !digit(i) {
            return false;
        }
    }
    if b[4] != b'-' || b[7] != b'-' || b[10] != b'T' || b[13] != b'-' || b[16] != b'-' {
        return false;
    }
    let num = |i: usize, n: usize| -> i64 { ts[i..i + n].parse().unwrap_or(-1) };
    let (y, mo, d, hh, mi, ss) = (
        num(0, 4),
        num(5, 2),
        num(8, 2),
        num(11, 2),
        num(14, 2),
        num(17, 2),
    );
    if !(1..=12).contains(&mo) || hh > 23 || mi > 59 || ss > 59 {
        return false;
    }
    let leap = (y % 4 == 0 && y % 100 != 0) || y % 400 == 0;
    let dim = [
        31,
        if leap { 29 } else { 28 },
        31,
        30,
        31,
        30,
        31,
        31,
        30,
        31,
        30,
        31,
    ][(mo - 1) as usize];
    d >= 1 && d <= dim
}

fn sort_backups_newest_first(list: &mut [ParsedBackupFile]) {
    list.sort_by(|a, b| {
        b.timestamp
            .cmp(&a.timestamp)
            .then(b.seq.cmp(&a.seq))
            .then(b.name.cmp(&a.name))
    });
}

/// Go `selectBackupsToPrune`: keep 7 daily + 4 weekly + last 3 `pre-` tagged
/// archives (plus keep_name and any custom non-`pre-` tags, never pruned).
pub fn select_backups_to_prune(names: &[String], keep_name: &str) -> Vec<String> {
    let mut regular: Vec<ParsedBackupFile> = Vec::new();
    let mut pre: Vec<ParsedBackupFile> = Vec::new();
    for n in names {
        let Some(pf) = parse_backup_file_name(n) else {
            continue;
        };
        if pf.tag.is_empty() {
            regular.push(pf);
        } else if pf.tag.starts_with("pre-") {
            pre.push(pf);
        }
    }
    sort_backups_newest_first(&mut regular);
    sort_backups_newest_first(&mut pre);

    let mut keep: std::collections::HashSet<&str> = std::collections::HashSet::new();
    if !keep_name.is_empty() {
        keep.insert(keep_name);
    }
    let mut seen_days: std::collections::HashSet<String> = std::collections::HashSet::new();
    let mut seen_weeks: std::collections::HashSet<String> = std::collections::HashSet::new();
    for pf in &regular {
        let day_key = pf.timestamp[..10].to_string();
        if !seen_days.contains(&day_key) && seen_days.len() < RETENTION_DAILY {
            seen_days.insert(day_key);
            keep.insert(pf.name.as_str());
        }
        let (y, mo, d) = (
            pf.timestamp[0..4].parse::<i64>().unwrap_or(0),
            pf.timestamp[5..7].parse::<u32>().unwrap_or(0),
            pf.timestamp[8..10].parse::<u32>().unwrap_or(0),
        );
        let (wy, wk) = iso_week(y, mo, d);
        let week_key = format!("{wy:04}-W{wk:02}");
        if !seen_weeks.contains(&week_key) && seen_weeks.len() < RETENTION_WEEKLY {
            seen_weeks.insert(week_key);
            keep.insert(pf.name.as_str());
        }
    }
    for pf in pre.iter().take(RETENTION_PRE) {
        keep.insert(pf.name.as_str());
    }
    let mut prune: Vec<String> = Vec::new();
    for pf in regular.iter().chain(pre.iter()) {
        if !keep.contains(pf.name.as_str()) {
            prune.push(pf.name.clone());
        }
    }
    prune.sort();
    prune
}

/// Go `pruneStoreBackups`.
fn prune_store_backups(backup_dir: &Path, keep_name: &str) -> Result<Vec<String>, String> {
    let mut names = Vec::new();
    for e in fs::read_dir(backup_dir).map_err(|e| e.to_string())? {
        let e = e.map_err(|e| e.to_string())?;
        let name = e.file_name().to_string_lossy().to_string();
        let is_dir = e.file_type().map(|t| t.is_dir()).unwrap_or(false);
        if is_dir || name.starts_with('.') {
            continue;
        }
        names.push(name);
    }
    let to_prune = select_backups_to_prune(&names, keep_name);
    let mut pruned = Vec::new();
    for name in to_prune {
        let p = backup_dir.join(&name);
        match fs::remove_file(&p) {
            Ok(()) => {}
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
            Err(e) => return Err(e.to_string()),
        }
        pruned.push(p.to_string_lossy().to_string());
        for suffix in [".sha256", ".parity.json"] {
            let side = format!("{}{suffix}", p.to_string_lossy());
            match fs::remove_file(&side) {
                Ok(()) => {}
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
                Err(e) => return Err(e.to_string()),
            }
        }
    }
    Ok(pruned)
}

fn find_latest_backup_archive(backup_dir: &Path) -> Result<PathBuf, String> {
    let mut parsed = Vec::new();
    for e in fs::read_dir(backup_dir)
        .map_err(|e| format!("read backup directory {}: {e}", backup_dir.display()))?
    {
        let e = e.map_err(|e| e.to_string())?;
        let name = e.file_name().to_string_lossy().to_string();
        let is_dir = e.file_type().map(|t| t.is_dir()).unwrap_or(false);
        if is_dir || name.starts_with('.') {
            continue;
        }
        if let Some(pf) = parse_backup_file_name(&name) {
            parsed.push(pf);
        }
    }
    if parsed.is_empty() {
        return Err(format!(
            "no quartermaster-*.dump archives found in {}",
            backup_dir.display()
        ));
    }
    sort_backups_newest_first(&mut parsed);
    Ok(backup_dir.join(&parsed[0].name))
}

// ---------------------------------------------------------------------------
// Paths and binaries (Go resolveStorePathsOn / resolveStoreBinaries)
// ---------------------------------------------------------------------------

#[derive(Debug, Clone)]
#[allow(dead_code)] // fields mirror Go storePaths; not all are read by every verb
pub struct StorePaths {
    pub data_dir: PathBuf,
    pub pgdata: PathBuf,
    pub config_dir: PathBuf,
    pub backup_dir: PathBuf,
    pub socket_dir: PathBuf,
    pub database: String,
    pub port: u16,
}

impl StorePaths {
    fn cluster_meta_path(&self) -> PathBuf {
        self.config_dir.join("cluster.json")
    }
    fn socket_file(&self) -> PathBuf {
        self.socket_dir.join(format!(".s.PGSQL.{}", self.port))
    }
}

#[derive(Debug, Default, Deserialize)]
struct ClusterMeta {
    #[serde(default)]
    installation_id: String,
    #[serde(default)]
    socket_dir: Option<String>,
    #[serde(default)]
    port: Option<u16>,
    #[serde(default)]
    wal_archive: Option<WalArchiveMeta>,
}

#[derive(Debug, Default, Deserialize)]
struct WalArchiveMeta {
    #[serde(default)]
    backup_dir: String,
}

fn load_cluster_meta(path: &Path) -> Result<Option<ClusterMeta>, String> {
    match fs::read(path) {
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(e) => Err(e.to_string()),
        Ok(raw) => {
            let m: ClusterMeta = serde_json::from_slice(&raw)
                .map_err(|e| format!("parse {}: {e}", path.display()))?;
            Ok(Some(m))
        }
    }
}

fn home_dir() -> Result<PathBuf, String> {
    std::env::var_os("HOME")
        .filter(|h| !h.is_empty())
        .map(PathBuf::from)
        .ok_or_else(|| "resolve home directory".to_string())
}

fn abs_path(raw: &str) -> Result<PathBuf, String> {
    let p = PathBuf::from(raw);
    let abs = if p.is_absolute() {
        p
    } else {
        std::env::current_dir().map_err(|e| e.to_string())?.join(p)
    };
    Ok(clean_path(&abs))
}

fn clean_path(p: &Path) -> PathBuf {
    // Lexical clean (no symlink resolution), like Go filepath.Clean/Abs.
    let mut out: Vec<std::ffi::OsString> = Vec::new();
    for comp in p.components() {
        match comp {
            std::path::Component::CurDir => {}
            std::path::Component::ParentDir => {
                out.pop();
            }
            c => out.push(c.as_os_str().to_os_string()),
        }
    }
    let mut res = PathBuf::from("/");
    for part in out {
        res.push(part);
    }
    res
}

fn eval_symlinks_or_clean(p: &Path) -> PathBuf {
    fs::canonicalize(p)
        .map(|c| clean_path(&c))
        .unwrap_or_else(|_| clean_path(p))
}

/// Go `resolveStorePathsOn` (Linux paths), with defaults from the QM config
/// file's `[store]` section; explicit flags override config values.
fn resolve_store_paths(flags: &StorePathArgs, pg_major: i64) -> Result<StorePaths, String> {
    let cfg = qm_store::load_config().map(|(_, c)| c).unwrap_or_default();
    let store_cfg = cfg.store.clone().unwrap_or_default();
    let pick = |flag: &Option<String>, cfgv: &Option<String>| -> String {
        flag.clone()
            .filter(|s| !s.trim().is_empty())
            .or_else(|| cfgv.clone().filter(|s| !s.trim().is_empty()))
            .unwrap_or_default()
            .trim()
            .to_string()
    };
    let home = home_dir()?;

    let data_raw = pick(&flags.data_dir, &store_cfg.data_dir);
    let data_dir = if data_raw.is_empty() {
        let base = std::env::var("XDG_DATA_HOME")
            .ok()
            .filter(|b| Path::new(b).is_absolute())
            .map(PathBuf::from)
            .unwrap_or_else(|| home.join(".local").join("share"));
        base.join("quartermaster").join("pg")
    } else {
        abs_path(&data_raw)?
    };

    let cfg_raw = pick(&flags.config_dir, &store_cfg.config_dir);
    let config_dir = if cfg_raw.is_empty() {
        if let Ok(q) = std::env::var("QUARTERMASTER_CONFIG_DIR") {
            if !q.trim().is_empty() {
                PathBuf::from(q.trim()).join("pg")
            } else {
                home.join(".config").join("quartermaster").join("pg")
            }
        } else {
            home.join(".config").join("quartermaster").join("pg")
        }
    } else {
        abs_path(&cfg_raw)?
    };

    let backup_raw = pick(&flags.backup_dir, &store_cfg.backup_dir);
    let mut backup_dir = if backup_raw.is_empty() {
        data_dir.join("backups")
    } else {
        abs_path(&backup_raw)?
    };

    let socket_raw = pick(&flags.socket_dir, &store_cfg.socket_dir);
    let mut socket_dir = if socket_raw.is_empty() {
        match std::env::var("XDG_RUNTIME_DIR") {
            Ok(rt) if Path::new(&rt).is_absolute() => PathBuf::from(rt).join("qm-pg"),
            _ => PathBuf::from(format!("/tmp/qm-pg-{}", current_uid())),
        }
    } else {
        abs_path(&socket_raw)?
    };

    let major = if pg_major <= 0 { 18 } else { pg_major };
    let pgdata_raw = pick(&flags.pgdata, &store_cfg.pgdata);
    let pgdata = if pgdata_raw.is_empty() {
        data_dir.join(format!("pg{major}"))
    } else {
        abs_path(&pgdata_raw)?
    };

    let database = {
        let d = pick(&flags.database, &store_cfg.database);
        if d.is_empty() {
            DEFAULT_DATABASE.to_string()
        } else {
            d
        }
    };
    let mut port = flags.port.or(store_cfg.port).unwrap_or(0);
    if port == 0 {
        port = DEFAULT_PORT;
    }

    // Go storeEndpointFromMeta: socket/port left unset by flag AND config come
    // from cluster.json in config_dir; a non-default config dir whose
    // cluster.json records neither is an error rather than a silent fallback
    // to the default (live) store.
    let socket_set = flags.socket_dir.is_some() || store_cfg.socket_dir.is_some();
    let port_set = flags.port.is_some() || store_cfg.port.is_some();
    if !socket_set || !port_set {
        if let Some(meta) = load_cluster_meta(&config_dir.join("cluster.json"))? {
            let mut defaulted = false;
            if !socket_set {
                match meta
                    .socket_dir
                    .as_deref()
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                {
                    Some(d) => socket_dir = abs_path(d)?,
                    None => defaulted = true,
                }
            }
            if !port_set {
                match meta.port {
                    Some(p) if p != 0 => port = p,
                    _ => defaulted = true,
                }
            }
            if defaulted {
                let default_cfg_dir = home.join(".config").join("quartermaster").join("pg");
                if eval_symlinks_or_clean(&config_dir) != eval_symlinks_or_clean(&default_cfg_dir) {
                    return Err(format!(
                        "invalid input: the store config in {} records no socket directory or port; set [store] socket_dir and port (or --socket-dir and --port) for that cluster, or re-run `quartermaster store init` with them, rather than falling back to the default store at {}",
                        config_dir.display(),
                        socket_dir.join(format!(".s.PGSQL.{port}")).display()
                    ));
                }
            }
        }
    }

    // Go resolveStoreWALPaths: cluster.json's wal_archive backup_dir wins when
    // --backup-dir was not passed.
    if flags.backup_dir.is_none() {
        if let Some(meta) = load_cluster_meta(&config_dir.join("cluster.json"))? {
            if let Some(wal) = meta.wal_archive {
                if !wal.backup_dir.is_empty() {
                    if !Path::new(&wal.backup_dir).is_absolute() {
                        return Err("recorded backup directory is not absolute".to_string());
                    }
                    backup_dir = clean_path(Path::new(&wal.backup_dir));
                }
            }
        }
    }

    let paths = StorePaths {
        data_dir,
        pgdata,
        config_dir,
        backup_dir,
        socket_dir,
        database,
        port,
    };
    // Go storePaths.Validate.
    if !valid_db_name(&paths.database) {
        return Err(format!("invalid database name {:?}", paths.database));
    }
    if paths.port == 0 {
        return Err(format!("invalid port {} (must be 1-65535)", paths.port));
    }
    let sock = paths.socket_file();
    if sock.as_os_str().as_bytes().len() > MAX_SOCKET_PATH {
        return Err(format!(
            "Unix socket path {:?} is {} bytes (limit {MAX_SOCKET_PATH}); use a shorter --socket-dir",
            sock.display(),
            sock.as_os_str().as_bytes().len()
        ));
    }
    Ok(paths)
}

/// Go `storeDBNameRE`: `^[a-zA-Z_][a-zA-Z0-9_-]{0,62}$`
fn valid_db_name(s: &str) -> bool {
    !s.is_empty()
        && s.len() <= 63
        && s.bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
        && s.as_bytes()
            .first()
            .map(|b| b.is_ascii_alphabetic() || *b == b'_')
            .unwrap_or(false)
}

#[derive(Debug, Clone)]
#[allow(dead_code)] // fields mirror Go storeBinaries
struct StoreBinaries {
    postgres: PathBuf,
    initdb: PathBuf,
    pg_ctl: PathBuf,
    pg_dump: PathBuf,
    pg_restore: PathBuf,
    psql: PathBuf,
    pg_isready: PathBuf,
    pg_config: Option<PathBuf>,
    major: i64,
    version_raw: String,
    zstd: bool,
}

fn find_on_path(name: &str) -> Option<PathBuf> {
    let path_var = std::env::var_os("PATH")?;
    for dir in std::env::split_paths(&path_var) {
        let cand = dir.join(name);
        if is_executable_file(&cand) {
            return Some(cand);
        }
    }
    None
}

fn is_executable_file(p: &Path) -> bool {
    fs::metadata(p)
        .map(|m| m.is_file() && m.permissions().mode() & 0o111 != 0)
        .unwrap_or(false)
}

fn extra_pg_bin_dirs() -> Vec<PathBuf> {
    let mut dirs = Vec::new();
    if let Ok(rd) = fs::read_dir("/usr/lib/postgresql") {
        let mut vers: Vec<i64> = rd
            .flatten()
            .filter_map(|e| e.file_name().to_string_lossy().parse::<i64>().ok())
            .filter(|v| *v >= MIN_PG_MAJOR)
            .collect();
        vers.sort_unstable_by(|a, b| b.cmp(a));
        for v in vers {
            dirs.push(PathBuf::from(format!("/usr/lib/postgresql/{v}/bin")));
        }
    }
    for v in [20, 19, 18, 17, 16] {
        dirs.push(PathBuf::from(format!("/usr/pgsql-{v}/bin")));
    }
    dirs.push(PathBuf::from("/usr/bin"));
    dirs.push(PathBuf::from("/usr/local/bin"));
    dirs
}

/// Go `findPGBin`: preferred dir, then PATH, then standard install locations.
fn find_pg_bin(name: &str, preferred_dir: Option<&Path>) -> Result<PathBuf, String> {
    if let Some(dir) = preferred_dir {
        let cand = dir.join(name);
        if is_executable_file(&cand) {
            return Ok(cand);
        }
    }
    if let Some(p) = find_on_path(name) {
        return Ok(p);
    }
    for dir in extra_pg_bin_dirs() {
        let cand = dir.join(name);
        if is_executable_file(&cand) {
            return Ok(cand);
        }
    }
    Err(format!(
        "PostgreSQL binary {name:?} not found on PATH or standard install locations"
    ))
}

fn parse_pg_major(output: &str) -> Result<i64, String> {
    let mut line = output.trim().lines().next().unwrap_or("").trim();
    if let Some(idx) = line.find(')') {
        line = line[idx + 1..].trim();
    }
    // Go storePGVersionNumRE: (\d+)(?:\.\d+|beta\d*|rc\d*|devel)?
    let digits: String = line.chars().take_while(|c| c.is_ascii_digit()).collect();
    // The regex scans for the first match anywhere, so fall back to scanning.
    let digits = if digits.is_empty() {
        let start = line
            .find(|c: char| c.is_ascii_digit())
            .ok_or_else(|| format!("could not parse PostgreSQL major version from {output:?}"))?;
        line[start..]
            .chars()
            .take_while(|c| c.is_ascii_digit())
            .collect()
    } else {
        digits
    };
    digits
        .parse::<i64>()
        .map_err(|e| format!("parse PostgreSQL major version {digits:?}: {e}"))
}

/// Go `resolveStoreBinaries`.
fn resolve_store_binaries() -> Result<StoreBinaries, String> {
    let postgres = find_pg_bin("postgres", None)?;
    let bin_dir = postgres.parent().map(|p| p.to_path_buf());
    let lookup = |name: &str| find_pg_bin(name, bin_dir.as_deref());
    let initdb = lookup("initdb");
    let pg_ctl = lookup("pg_ctl");
    let pg_dump = lookup("pg_dump");
    let pg_restore = lookup("pg_restore");
    let psql = lookup("psql");
    let pg_isready = lookup("pg_isready");
    let mut missing: Vec<&str> = Vec::new();
    let mut take = |res: Result<PathBuf, String>, name: &'static str| -> PathBuf {
        match res {
            Ok(p) => p,
            Err(_) => {
                missing.push(name);
                PathBuf::new()
            }
        }
    };
    let initdb = take(initdb, "initdb");
    let pg_ctl = take(pg_ctl, "pg_ctl");
    let pg_dump = take(pg_dump, "pg_dump");
    let pg_restore = take(pg_restore, "pg_restore");
    let psql = take(psql, "psql");
    let pg_isready = take(pg_isready, "pg_isready");
    if !missing.is_empty() {
        return Err(format!(
            "missing required PostgreSQL binaries: {}",
            missing.join(", ")
        ));
    }
    let pg_config = lookup("pg_config").ok();
    let out = run_pg_cmd(&postgres, &["--version"])?;
    let version_raw = String::from_utf8_lossy(&out).trim().to_string();
    let major = parse_pg_major(&version_raw)?;
    if major < MIN_PG_MAJOR {
        return Err(format!(
            "PostgreSQL {major} is unsupported ({version_raw}); require PostgreSQL {MIN_PG_MAJOR}+"
        ));
    }
    // Go: zstd support via pg_config --configure; default true when unknown.
    let mut zstd = true;
    if let Some(cfg_bin) = &pg_config {
        if let Ok(cfg_out) = run_pg_cmd(cfg_bin, &["--configure"]) {
            zstd = String::from_utf8_lossy(&cfg_out).contains("--with-zstd");
        }
    }
    Ok(StoreBinaries {
        postgres,
        initdb,
        pg_ctl,
        pg_dump,
        pg_restore,
        psql,
        pg_isready,
        pg_config,
        major,
        version_raw,
        zstd,
    })
}

// --- subprocess helpers -------------------------------------------------------

/// Run a PostgreSQL client binary with all ambient `PG*` environment
/// variables scrubbed (Go `scrubPGEnv`), returning combined output.
fn run_pg_cmd(bin: &Path, args: &[&str]) -> Result<Vec<u8>, String> {
    let mut cmd = Command::new(bin);
    cmd.args(args);
    scrub_pg_env(&mut cmd);
    let out = cmd
        .output()
        .map_err(|e| format!("run {}: {e}", bin.display()))?;
    if out.status.success() {
        Ok(out.stdout)
    } else {
        let mut combined = out.stdout;
        combined.extend_from_slice(&out.stderr);
        Err(format!(
            "{} {} failed: {}",
            bin.display(),
            args.join(" "),
            String::from_utf8_lossy(&combined).trim()
        ))
    }
}

fn scrub_pg_env(cmd: &mut Command) {
    for (key, _) in std::env::vars_os() {
        if key.to_string_lossy().starts_with("PG") {
            cmd.env_remove(&key);
        }
    }
}

/// Go `runPGCmdSplit`: separate stdout/stderr, optional stdin.
fn run_pg_cmd_split(
    bin: &Path,
    args: &[String],
    stdin_data: Option<&str>,
) -> Result<(String, String, bool), String> {
    let mut cmd = Command::new(bin);
    cmd.args(args);
    scrub_pg_env(&mut cmd);
    if stdin_data.is_some() {
        cmd.stdin(Stdio::piped());
    }
    cmd.stdout(Stdio::piped()).stderr(Stdio::piped());
    let mut child = cmd
        .spawn()
        .map_err(|e| format!("run {}: {e}", bin.display()))?;
    if let Some(data) = stdin_data {
        if let Some(mut sin) = child.stdin.take() {
            let _ = sin.write_all(data.as_bytes());
        }
    }
    let out = child
        .wait_with_output()
        .map_err(|e| format!("run {}: {e}", bin.display()))?;
    Ok((
        String::from_utf8_lossy(&out.stdout).to_string(),
        String::from_utf8_lossy(&out.stderr).to_string(),
        out.status.success(),
    ))
}

fn psql_args(socket_dir: &Path, port: u16, database: &str) -> Vec<String> {
    vec![
        "-h".into(),
        socket_dir.to_string_lossy().to_string(),
        "-p".into(),
        port.to_string(),
        "-d".into(),
        database.to_string(),
        "-X".into(),
        "-A".into(),
        "-t".into(),
        "-v".into(),
        "ON_ERROR_STOP=1".into(),
    ]
}

fn non_empty_lines(s: &str) -> Vec<String> {
    s.lines()
        .map(|l| l.trim().to_string())
        .filter(|l| !l.is_empty())
        .collect()
}

fn pg_sql_ident(s: &str) -> String {
    format!("\"{}\"", s.replace('"', "\"\""))
}

fn pg_conf_quote(s: &str) -> String {
    format!("'{}'", s.replace('\\', "\\\\").replace('\'', "''"))
}

/// Go `mkShortTempDir`: 0700 temp dir whose nested socket path fits the limit.
fn mk_short_temp_dir(prefix: &str, port: u16) -> Result<PathBuf, String> {
    for base in [std::env::temp_dir(), PathBuf::from("/tmp")] {
        let cand = base.join(format!("{prefix}{}", random_hex(3)?));
        if cand.exists() {
            continue;
        }
        fs::create_dir(&cand).map_err(|e| e.to_string())?;
        fs::set_permissions(&cand, fs::Permissions::from_mode(0o700)).map_err(|e| e.to_string())?;
        let sock = cand.join("s").join(format!(".s.PGSQL.{port}"));
        if sock.as_os_str().as_bytes().len() <= MAX_SOCKET_PATH {
            return Ok(cand);
        }
        let _ = fs::remove_dir_all(&cand);
        return Err(format!(
            "temp Unix socket path {:?} exceeds {MAX_SOCKET_PATH} bytes",
            sock.display()
        ));
    }
    Err("create temp dir".to_string())
}

// ---------------------------------------------------------------------------
// Postmaster PID + durability preflight (Go store_ops.go)
// ---------------------------------------------------------------------------

/// Go `verifyPostmasterPID`.
fn verify_postmaster_pid(paths: &StorePaths) -> Result<String, String> {
    let pid_path = paths.pgdata.join("postmaster.pid");
    let raw = fs::read_to_string(&pid_path).map_err(|e| {
        format!(
            "cannot read {} (store not running or foreign socket): {e}",
            pid_path.display()
        )
    })?;
    let lines: Vec<&str> = raw.trim_end_matches('\n').split('\n').collect();
    if lines.len() < 5 {
        return Err(format!(
            "malformed {} ({} lines)",
            pid_path.display(),
            lines.len()
        ));
    }
    let pid: i64 = lines[0]
        .trim()
        .parse()
        .map_err(|_| format!("invalid pid {:?} in {}", lines[0], pid_path.display()))?;
    if pid <= 0 {
        return Err(format!(
            "invalid pid {:?} in {}",
            lines[0],
            pid_path.display()
        ));
    }
    // Go syscall.Kill(pid, 0): process existence check.
    let alive = fs::metadata(format!("/proc/{pid}")).is_ok();
    if !alive {
        return Err(format!("postmaster pid {pid} is not running"));
    }
    let pid_data = eval_symlinks_or_clean(Path::new(lines[1].trim()));
    let want_data = eval_symlinks_or_clean(&paths.pgdata);
    if pid_data != want_data {
        return Err(format!(
            "postmaster.pid data dir {:?} != configured PGDATA {:?}",
            pid_data.display(),
            want_data.display()
        ));
    }
    let pid_port: i64 = lines[3].trim().parse().map_err(|_| {
        format!(
            "postmaster.pid port {:?} != configured port {}",
            lines[3].trim(),
            paths.port
        )
    })?;
    if pid_port != paths.port as i64 {
        return Err(format!(
            "postmaster.pid port {:?} != configured port {}",
            lines[3].trim(),
            paths.port
        ));
    }
    let pid_sock = eval_symlinks_or_clean(Path::new(lines[4].trim()));
    let want_sock = eval_symlinks_or_clean(&paths.socket_dir);
    if pid_sock != want_sock {
        return Err(format!(
            "postmaster.pid socket dir {:?} != configured socket dir {:?}",
            pid_sock.display(),
            want_sock.display()
        ));
    }
    Ok(format!(
        "pid={pid} port={pid_port} data={} socket={}",
        pid_data.display(),
        pid_sock.display()
    ))
}

#[derive(Debug, Default, Deserialize)]
struct DurabilitySnapshot {
    #[serde(default)]
    fsync: String,
    #[serde(default)]
    synchronous_commit: String,
    #[serde(default)]
    full_page_writes: String,
    #[serde(default)]
    data_checksums: String,
    #[serde(default)]
    server_version_num: i64,
    #[serde(default)]
    server_version: String,
    #[serde(default)]
    listen_addresses: String,
    #[serde(default)]
    data_directory: String,
    #[serde(default)]
    database_comment: String,
    #[serde(default)]
    has_store_identity: bool,
    #[serde(default)]
    can_read_store_identity: bool,
    #[serde(default)]
    has_qm_backup_role: bool,
    #[serde(default)]
    qm_backup_can_connect: bool,
    #[serde(default)]
    current_user: String,
    // Filled by the follow-up identity query, not the first snapshot query.
    #[serde(skip)]
    identity_row_count: i64,
    #[serde(skip)]
    identity_id: String,
}

const DURABILITY_QUERY: &str = r#"
SELECT json_build_object(
    'fsync', current_setting('fsync'),
    'synchronous_commit', current_setting('synchronous_commit'),
    'full_page_writes', current_setting('full_page_writes'),
    'data_checksums', current_setting('data_checksums'),
    'server_version_num', current_setting('server_version_num')::int,
    'server_version', current_setting('server_version'),
    'listen_addresses', current_setting('listen_addresses'),
    'ssl', current_setting('ssl'),
    'ssl_min_protocol_version', CASE
        WHEN current_setting('is_superuser') = 'on'
          OR pg_has_role(current_user, 'pg_read_all_settings', 'USAGE')
        THEN current_setting('ssl_min_protocol_version')
        ELSE ''
    END,
    'data_directory', CASE
        WHEN current_setting('is_superuser') = 'on'
          OR pg_has_role(current_user, 'pg_read_all_settings', 'USAGE')
        THEN current_setting('data_directory')
        ELSE ''
    END,
    'database_comment', COALESCE((
        SELECT shobj_description(d.oid, 'pg_database')
        FROM pg_database d
        WHERE d.datname = current_database()
    ), ''),
    'has_store_identity', EXISTS (
        SELECT 1
        FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'qm_core'
          AND c.relname = 'store_identity'
          AND c.relkind IN ('r', 'p', 'v', 'm')
    ),
    'can_read_store_identity', CASE
        WHEN EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_core')
         AND has_schema_privilege(current_user, 'qm_core', 'USAGE')
         AND EXISTS (
             SELECT 1
             FROM pg_class c
             JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = 'qm_core'
               AND c.relname = 'store_identity'
               AND c.relkind IN ('r', 'p', 'v', 'm')
         )
        THEN has_table_privilege(current_user, 'qm_core.store_identity', 'SELECT')
        ELSE false
    END,
    'has_qm_backup_role', EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_backup'),
    'qm_backup_can_connect', CASE
        WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qm_backup')
        THEN has_database_privilege('qm_backup', current_database(), 'CONNECT')
        ELSE false
    END,
    'current_user', current_user
)::text;"#;

const IDENTITY_QUERY: &str = r#"
SELECT json_build_object(
    'count', (SELECT count(*) FROM qm_core.store_identity),
    'installation_id', COALESCE((SELECT installation_id FROM qm_core.store_identity WHERE id = 1), ''),
    'history_lineage', COALESCE((SELECT history_lineage FROM qm_core.store_identity WHERE id = 1), '')
)::text;"#;

/// Go `queryStoreDurability` (via psql subprocess).
fn query_store_durability(
    psql: &Path,
    paths: &StorePaths,
    role: &str,
) -> Result<DurabilitySnapshot, String> {
    let mut args = psql_args(&paths.socket_dir, paths.port, &paths.database);
    if !role.is_empty() {
        args.push("-U".into());
        args.push(role.to_string());
    }
    let mut qargs = args.clone();
    qargs.push("-c".into());
    qargs.push(DURABILITY_QUERY.into());
    let (stdout, stderr, ok) = run_pg_cmd_split(psql, &qargs, None)?;
    if !ok {
        return Err(format!(
            "durability preflight query failed: {}",
            stderr.trim()
        ));
    }
    let mut snap: DurabilitySnapshot = serde_json::from_str(stdout.trim())
        .map_err(|e| format!("parse durability snapshot: {e} (raw={:?})", stdout.trim()))?;
    if snap.has_store_identity && snap.can_read_store_identity {
        let mut iargs = args;
        iargs.push("-c".into());
        iargs.push(IDENTITY_QUERY.into());
        let (out, err_str, ok) = run_pg_cmd_split(psql, &iargs, None)?;
        if !ok {
            return Err(format!("query qm_core.store_identity: {}", err_str.trim()));
        }
        let v: serde_json::Value = serde_json::from_str(out.trim())
            .map_err(|e| format!("parse qm_core.store_identity: {e}"))?;
        snap.identity_row_count = v.get("count").and_then(|c| c.as_i64()).unwrap_or(0);
        snap.identity_id = v
            .get("installation_id")
            .and_then(|c| c.as_str())
            .unwrap_or("")
            .to_string();
    }
    Ok(snap)
}

#[derive(Debug, Clone, Serialize)]
pub struct CheckResult {
    pub name: String,
    pub ok: bool,
    pub detail: String,
}

/// Go `evaluateStoreDurability` with the backup policy
/// (require_identity_table = false).
fn evaluate_store_durability(
    snap: &DurabilitySnapshot,
    expected_pgdata: &Path,
    expected_installation_id: &str,
) -> Vec<CheckResult> {
    let mut checks = Vec::new();
    let mut add = |name: &str, ok: bool, detail: String| {
        checks.push(CheckResult {
            name: name.to_string(),
            ok,
            detail,
        })
    };
    add(
        "fsync",
        snap.fsync == "on",
        format!("fsync={:?} (require \"on\")", snap.fsync),
    );
    let sync_ok = matches!(
        snap.synchronous_commit.as_str(),
        "on" | "remote_write" | "remote_apply"
    );
    add(
        "synchronous_commit",
        sync_ok,
        format!(
            "synchronous_commit={:?} (require on|remote_write|remote_apply)",
            snap.synchronous_commit
        ),
    );
    add(
        "full_page_writes",
        snap.full_page_writes == "on",
        format!(
            "full_page_writes={:?} (require \"on\")",
            snap.full_page_writes
        ),
    );
    add(
        "data_checksums",
        snap.data_checksums == "on",
        format!("data_checksums={:?} (require \"on\")", snap.data_checksums),
    );
    add(
        "server_version",
        snap.server_version_num >= MIN_PG_VERSION_NUM,
        format!(
            "server_version_num={} ({}; require >= {MIN_PG_VERSION_NUM})",
            snap.server_version_num, snap.server_version
        ),
    );
    let mut listen_ok = true;
    for tok in snap.listen_addresses.split(',') {
        let addr = tok.trim();
        if addr.is_empty() {
            continue;
        }
        if addr == "*" {
            listen_ok = false;
            break;
        }
        if let Ok(ip) = addr.parse::<std::net::IpAddr>() {
            if ip.is_unspecified() {
                listen_ok = false;
                break;
            }
        }
    }
    if snap.listen_addresses.is_empty() {
        add(
            "listen_addresses",
            true,
            "local Unix socket only (listen_addresses='')".to_string(),
        );
    } else if listen_ok {
        add(
            "listen_addresses",
            true,
            format!(
                "explicit bind list {:?} (no wildcard)",
                snap.listen_addresses
            ),
        );
    } else {
        add(
            "listen_addresses",
            false,
            format!(
                "wildcard listen_addresses={:?} is forbidden",
                snap.listen_addresses
            ),
        );
    }
    if !snap.data_directory.is_empty() {
        let got = eval_symlinks_or_clean(Path::new(&snap.data_directory));
        let want = eval_symlinks_or_clean(expected_pgdata);
        if got != want {
            add(
                "data_directory",
                false,
                format!(
                    "server data_directory {:?} != configured PGDATA {:?} (foreign instance)",
                    got.display(),
                    want.display()
                ),
            );
        } else {
            add("data_directory", true, got.display().to_string());
        }
    }
    if snap.has_store_identity && snap.can_read_store_identity {
        if snap.identity_row_count != 1 || snap.identity_id.trim().is_empty() {
            add(
                "store_identity",
                false,
                format!(
                    "qm_core.store_identity invalid (rows={}, installation_id={:?})",
                    snap.identity_row_count, snap.identity_id
                ),
            );
        } else if !expected_installation_id.is_empty()
            && snap.identity_id != expected_installation_id
        {
            add(
                "store_identity",
                false,
                format!(
                    "qm_core.store_identity installation_id={:?} != expected {:?}",
                    snap.identity_id, expected_installation_id
                ),
            );
        } else {
            add(
                "store_identity",
                true,
                format!(
                    "qm_core.store_identity verified (installation_id={})",
                    snap.identity_id
                ),
            );
        }
    } else {
        let comment = snap.database_comment.trim();
        match comment.strip_prefix(IDENTITY_COMMENT_PREFIX) {
            Some(rest) if !rest.trim().is_empty() => {
                let comment_id = rest.trim();
                if !expected_installation_id.is_empty() && comment_id != expected_installation_id {
                    add(
                        "store_identity",
                        false,
                        format!(
                            "database ownership marker {comment_id:?} != expected {expected_installation_id:?}"
                        ),
                    );
                } else {
                    add(
                        "store_identity",
                        true,
                        format!(
                            "database ownership marker verified (installation_id={comment_id})"
                        ),
                    );
                }
            }
            _ => {
                add(
                    "store_identity",
                    false,
                    "database lacks Quartermaster ownership marker (refusing foreign PostgreSQL instance)".to_string(),
                );
            }
        }
    }
    checks
}

// ---------------------------------------------------------------------------
// Row-parity snapshots (Go internal/store/postgres/restore_parity.go)
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct TableDigest {
    pub rows: i64,
    pub sha256: String,
}

#[derive(Debug, Clone, Default)]
#[allow(dead_code)] // schemas mirrors Go BackupParitySnapshot
pub struct ParitySnapshot {
    pub installation_id: String,
    pub database_installation_id: String,
    pub history_lineage: String,
    pub schema_head: Option<i64>,
    pub schema_epoch: Option<i64>,
    pub schemas: Vec<String>,
    pub table_count: i64,
    pub total_rows: i64,
    pub tables_sha256: String,
    pub tables: BTreeMap<String, TableDigest>,
}

/// Go `ComputeBackupTablesSHA256`.
pub fn compute_tables_sha256(tables: &BTreeMap<String, TableDigest>) -> String {
    let mut h = Sha256::new();
    for (name, d) in tables {
        h.update((name.len() as u64).to_be_bytes());
        h.update(name.as_bytes());
        h.update((d.rows as u64).to_be_bytes());
        h.update((d.sha256.len() as u64).to_be_bytes());
        h.update(d.sha256.as_bytes());
    }
    hex::encode(h.finalize())
}

async fn pg_connect(
    socket_dir: &Path,
    port: u16,
    database: &str,
    user: &str,
) -> Result<tokio_postgres::Client, String> {
    let mut cfg = tokio_postgres::Config::new();
    cfg.host_path(socket_dir);
    cfg.port(port);
    cfg.dbname(database);
    cfg.user(user);
    cfg.application_name("quartermaster-backup-parity");
    let (client, connection) = cfg
        .connect(tokio_postgres::NoTls)
        .await
        .map_err(|e| format!("connect local postgres for parity snapshot: {e}"))?;
    tokio::spawn(async move {
        let _ = connection.await;
    });
    Ok(client)
}

/// Go `CollectBackupParitySnapshot`, inside an already-open transaction on
/// `client`.
async fn collect_parity_in_tx(
    client: &mut tokio_postgres::Client,
) -> Result<ParitySnapshot, String> {
    for stmt in [
        "SET LOCAL TimeZone = 'UTC'",
        "SET LOCAL DateStyle = 'ISO, YMD'",
        "SET LOCAL IntervalStyle = 'postgres'",
        "SET LOCAL extra_float_digits = 1",
        "SET LOCAL bytea_output = 'hex'",
    ] {
        client
            .execute(stmt, &[])
            .await
            .map_err(|e| format!("prepare parity digest session: {e}"))?;
    }
    let rows = client
        .query(
            "SELECT n.nspname, c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace \
             WHERE n.nspname IN ('qm_core', 'qm_auth') AND c.relkind IN ('r', 'p') AND NOT c.relispartition \
             ORDER BY 1, 2",
            &[],
        )
        .await
        .map_err(|e| format!("list qm_core/qm_auth tables: {e}"))?;
    let mut names: Vec<(String, String)> = Vec::new();
    for r in &rows {
        names.push((r.get(0), r.get(1)));
    }
    let mut tables: BTreeMap<String, TableDigest> = BTreeMap::new();
    let mut total_rows: i64 = 0;
    let mut has_identity = false;
    let mut has_migrations = false;
    for (nsp, rel) in &names {
        let full = format!("{nsp}.{rel}");
        if full == "qm_core.store_identity" {
            has_identity = true;
        }
        if full == "qm_core.schema_migrations" {
            has_migrations = true;
        }
        let sql = format!(
            "SELECT _qm_row::text FROM {}.{} AS _qm_row ORDER BY _qm_row::text COLLATE \"C\"",
            pg_sql_ident(nsp),
            pg_sql_ident(rel)
        );
        let trows = client
            .query(sql.as_str(), &[])
            .await
            .map_err(|e| format!("digest {full}: {e}"))?;
        let mut h = Sha256::new();
        let mut n: i64 = 0;
        for r in &trows {
            let text: String = r.get(0);
            h.update((text.len() as u64).to_be_bytes());
            h.update(text.as_bytes());
            n += 1;
        }
        tables.insert(
            full,
            TableDigest {
                rows: n,
                sha256: hex::encode(h.finalize()),
            },
        );
        total_rows += n;
    }
    let mut snap = ParitySnapshot {
        schemas: vec!["qm_core".to_string(), "qm_auth".to_string()],
        table_count: tables.len() as i64,
        total_rows,
        tables_sha256: compute_tables_sha256(&tables),
        tables,
        ..Default::default()
    };
    let comment_row = client
        .query_one(
            "SELECT COALESCE(shobj_description(d.oid, 'pg_database'), '') FROM pg_database d WHERE d.datname = current_database()",
            &[],
        )
        .await
        .map_err(|e| format!("read database ownership marker: {e}"))?;
    let db_comment: String = comment_row.get(0);
    if let Some(rest) = db_comment.trim().strip_prefix(IDENTITY_COMMENT_PREFIX) {
        snap.database_installation_id = rest.trim().to_string();
    }
    if has_identity {
        let row = client
            .query_opt(
                "SELECT installation_id, history_lineage, schema_epoch FROM qm_core.store_identity WHERE id = 1",
                &[],
            )
            .await
            .map_err(|e| format!("read qm_core.store_identity: {e}"))?;
        if let Some(r) = row {
            snap.installation_id = r.get::<_, Option<String>>(0).unwrap_or_default();
            snap.history_lineage = r.get::<_, Option<String>>(1).unwrap_or_default();
            snap.schema_epoch = r.get::<_, Option<i64>>(2);
        }
    }
    if has_migrations {
        let row = client
            .query_one(
                "SELECT COALESCE(MAX(version), 0)::bigint FROM qm_core.schema_migrations",
                &[],
            )
            .await
            .map_err(|e| format!("read qm_core.schema_migrations head: {e}"))?;
        snap.schema_head = Some(row.get::<_, i64>(0));
    }
    Ok(snap)
}

/// Go `CollectBackupParityFromLocal`: standalone REPEATABLE READ READ ONLY tx.
async fn collect_parity_from_local(
    socket_dir: &Path,
    port: u16,
    database: &str,
    user: &str,
) -> Result<ParitySnapshot, String> {
    let mut client = pg_connect(socket_dir, port, database, user).await?;
    client
        .batch_execute(
            "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY; SET LOCAL lock_timeout = '15s'",
        )
        .await
        .map_err(|e| format!("begin read-only parity transaction: {e}"))?;
    let res = collect_parity_in_tx(&mut client).await;
    let _ = client.batch_execute("ROLLBACK").await;
    res
}

// --- parity manifest -----------------------------------------------------------

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ParityManifest {
    pub format: String,
    pub version: i64,
    pub archive_name: String,
    pub archive_sha256: String,
    pub archive_size_bytes: i64,
    pub database: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub installation_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub database_installation_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub history_lineage: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub schema_head: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub schema_epoch: Option<i64>,
    pub schemas: Vec<String>,
    pub table_count: i64,
    pub total_rows: i64,
    pub tables_sha256: String,
    pub tables: BTreeMap<String, TableDigest>,
    pub captured_at: String,
}

impl ParityManifest {
    /// Go `NewBackupParityManifest`.
    fn from_snapshot(
        archive_name: &str,
        archive_sha256: &str,
        archive_size: i64,
        database: &str,
        snap: &ParitySnapshot,
        captured_at: &UtcNow,
    ) -> Self {
        ParityManifest {
            format: "quartermaster-store-backup-parity/v1".to_string(),
            version: 1,
            archive_name: archive_name.to_string(),
            archive_sha256: archive_sha256.trim().to_lowercase(),
            archive_size_bytes: archive_size,
            database: database.to_string(),
            installation_id: snap.installation_id.clone(),
            database_installation_id: snap.database_installation_id.clone(),
            history_lineage: snap.history_lineage.clone(),
            schema_head: snap.schema_head,
            schema_epoch: snap.schema_epoch,
            schemas: vec!["qm_core".to_string(), "qm_auth".to_string()],
            table_count: snap.tables.len() as i64,
            total_rows: snap.total_rows,
            tables_sha256: compute_tables_sha256(&snap.tables),
            tables: snap.tables.clone(),
            captured_at: captured_at.rfc3339(),
        }
    }

    /// Serializes exactly like Go `json.MarshalIndent(m, "", "  ")` + "\n":
    /// struct field order, two-space indent, tables sorted by name.
    fn to_go_json(&self) -> String {
        let mut s = String::new();
        s.push_str("{\n");
        let mut fields: Vec<String> = Vec::new();
        let kv = |k: &str, v: String| format!("  \"{k}\": {v}");
        fields.push(kv("format", json_string(&self.format)));
        fields.push(kv("version", self.version.to_string()));
        fields.push(kv("archive_name", json_string(&self.archive_name)));
        fields.push(kv("archive_sha256", json_string(&self.archive_sha256)));
        fields.push(kv(
            "archive_size_bytes",
            self.archive_size_bytes.to_string(),
        ));
        fields.push(kv("database", json_string(&self.database)));
        if !self.installation_id.is_empty() {
            fields.push(kv("installation_id", json_string(&self.installation_id)));
        }
        if !self.database_installation_id.is_empty() {
            fields.push(kv(
                "database_installation_id",
                json_string(&self.database_installation_id),
            ));
        }
        if !self.history_lineage.is_empty() {
            fields.push(kv("history_lineage", json_string(&self.history_lineage)));
        }
        if let Some(v) = self.schema_head {
            fields.push(kv("schema_head", v.to_string()));
        }
        if let Some(v) = self.schema_epoch {
            fields.push(kv("schema_epoch", v.to_string()));
        }
        fields.push(kv(
            "schemas",
            format!(
                "[\n{}\n  ]",
                self.schemas
                    .iter()
                    .map(|x| format!("    {}", json_string(x)))
                    .collect::<Vec<_>>()
                    .join(",\n")
            ),
        ));
        fields.push(kv("table_count", self.table_count.to_string()));
        fields.push(kv("total_rows", self.total_rows.to_string()));
        fields.push(kv("tables_sha256", json_string(&self.tables_sha256)));
        if self.tables.is_empty() {
            fields.push(kv("tables", "{}".to_string()));
        } else {
            let entries: Vec<String> = self
                .tables
                .iter()
                .map(|(name, d)| {
                    format!(
                        "    {}: {{\n      \"rows\": {},\n      \"sha256\": {}\n    }}",
                        json_string(name),
                        d.rows,
                        json_string(&d.sha256)
                    )
                })
                .collect();
            fields.push(kv("tables", format!("{{\n{}\n  }}", entries.join(",\n"))));
        }
        fields.push(kv("captured_at", json_string(&self.captured_at)));
        s.push_str(&fields.join(",\n"));
        s.push_str("\n}\n");
        s
    }

    /// Go `BackupParityManifest.Validate`.
    pub fn validate(
        &self,
        archive_name: &str,
        archive_sha256: &str,
        archive_size: i64,
        database: &str,
    ) -> Result<(), String> {
        let bad = |m: String| -> String { format!("invalid input: {m}") };
        if self.format != "quartermaster-store-backup-parity/v1" {
            return Err(bad(format!(
                "unsupported parity manifest format {:?} (want \"quartermaster-store-backup-parity/v1\")",
                self.format
            )));
        }
        if self.version != 1 {
            return Err(bad(format!(
                "unsupported parity manifest version {} (want 1)",
                self.version
            )));
        }
        if self.captured_at.trim().is_empty() {
            return Err(bad("parity manifest missing captured_at".to_string()));
        }
        if self.archive_name.trim().is_empty() || self.archive_name != archive_name {
            return Err(bad(format!(
                "parity manifest archive_name {:?} != {:?}",
                self.archive_name, archive_name
            )));
        }
        let want_sha = archive_sha256.trim().to_lowercase();
        if !is_hex64(&self.archive_sha256) || self.archive_sha256 != want_sha {
            return Err(bad(format!(
                "parity manifest archive_sha256 {:?} != verified archive {:?}",
                self.archive_sha256, want_sha
            )));
        }
        if self.archive_size_bytes <= 0 || self.archive_size_bytes != archive_size {
            return Err(bad(format!(
                "parity manifest archive_size_bytes {} != actual {}",
                self.archive_size_bytes, archive_size
            )));
        }
        if !database.is_empty() && self.database != database {
            return Err(bad(format!(
                "parity manifest database {:?} != expected {:?}",
                self.database, database
            )));
        }
        if self.schemas != vec!["qm_core".to_string(), "qm_auth".to_string()] {
            return Err(bad(format!(
                "parity manifest schemas {:?} != [\"qm_core\", \"qm_auth\"]",
                self.schemas
            )));
        }
        if self.table_count != self.tables.len() as i64 {
            return Err(bad(format!(
                "parity manifest table_count {} != len(tables) {}",
                self.table_count,
                self.tables.len()
            )));
        }
        let mut sum: i64 = 0;
        for (name, d) in &self.tables {
            if !valid_parity_table_name(name) {
                return Err(bad(format!(
                    "parity manifest contains out-of-scope table {name:?}"
                )));
            }
            if d.rows < 0 {
                return Err(bad(format!(
                    "parity manifest table {name} has negative row count {}",
                    d.rows
                )));
            }
            if !is_hex64(&d.sha256) {
                return Err(bad(format!(
                    "parity manifest table {name} has invalid sha256 {:?}",
                    d.sha256
                )));
            }
            sum += d.rows;
        }
        if self.total_rows != sum {
            return Err(bad(format!(
                "parity manifest total_rows {} != sum(tables.rows) {}",
                self.total_rows, sum
            )));
        }
        let want_tables = compute_tables_sha256(&self.tables);
        if !is_hex64(&self.tables_sha256) || self.tables_sha256 != want_tables {
            return Err(bad(format!(
                "parity manifest tables_sha256 {:?} != computed {:?}",
                self.tables_sha256, want_tables
            )));
        }
        Ok(())
    }
}

/// Go `validBackupParityTableName`.
pub fn valid_parity_table_name(name: &str) -> bool {
    let Some((schema, rel)) = name.split_once('.') else {
        return false;
    };
    !rel.is_empty() && !rel.contains('.') && (schema == "qm_core" || schema == "qm_auth")
}

#[derive(Debug, Clone, Default, Serialize)]
pub struct ParityTableMismatch {
    pub table: String,
    pub manifest_rows: i64,
    pub restored_rows: i64,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub manifest_sha256: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub restored_sha256: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub missing: String,
}

#[derive(Debug, Default)]
pub struct ParityDiff {
    pub ok: bool,
    pub metadata_mismatches: Vec<String>,
    pub table_mismatches: Vec<ParityTableMismatch>,
}

impl ParityDiff {
    pub fn error_summary(&self) -> String {
        if self.ok {
            return String::new();
        }
        let mut parts: Vec<String> = self.metadata_mismatches.clone();
        for m in &self.table_mismatches {
            match m.missing.as_str() {
                "restored" => parts.push(format!(
                    "{} missing in restored database (manifest rows={})",
                    m.table, m.manifest_rows
                )),
                "manifest" => parts.push(format!(
                    "{} unexpected in restored database (restored rows={})",
                    m.table, m.restored_rows
                )),
                _ => {
                    if m.manifest_rows != m.restored_rows {
                        parts.push(format!(
                            "{} row count mismatch (restored={}, manifest={})",
                            m.table, m.restored_rows, m.manifest_rows
                        ));
                    } else {
                        parts.push(format!(
                            "{} content digest mismatch (rows={}, restored={}, manifest={})",
                            m.table,
                            m.restored_rows,
                            short_digest(&m.restored_sha256),
                            short_digest(&m.manifest_sha256)
                        ));
                    }
                }
            }
        }
        if parts.is_empty() {
            "backup row-parity mismatch".to_string()
        } else {
            parts.join("; ")
        }
    }
}

fn short_digest(s: &str) -> &str {
    if s.len() > 12 {
        &s[..12]
    } else {
        s
    }
}

fn fmt_opt_i64(p: Option<i64>) -> String {
    p.map(|v| v.to_string())
        .unwrap_or_else(|| "none".to_string())
}

/// Go `CompareBackupParity`.
pub fn compare_backup_parity(manifest: &ParityManifest, restored: &ParitySnapshot) -> ParityDiff {
    let mut diff = ParityDiff::default();
    if manifest.installation_id != restored.installation_id {
        diff.metadata_mismatches.push(format!(
            "installation_id mismatch (restored={:?}, manifest={:?})",
            restored.installation_id, manifest.installation_id
        ));
    }
    if manifest.history_lineage != restored.history_lineage {
        diff.metadata_mismatches.push(format!(
            "history_lineage mismatch (restored={:?}, manifest={:?})",
            restored.history_lineage, manifest.history_lineage
        ));
    }
    if manifest.schema_head != restored.schema_head {
        diff.metadata_mismatches.push(format!(
            "schema_head mismatch (restored={}, manifest={})",
            fmt_opt_i64(restored.schema_head),
            fmt_opt_i64(manifest.schema_head)
        ));
    }
    if manifest.schema_epoch != restored.schema_epoch {
        diff.metadata_mismatches.push(format!(
            "schema_epoch mismatch (restored={}, manifest={})",
            fmt_opt_i64(restored.schema_epoch),
            fmt_opt_i64(manifest.schema_epoch)
        ));
    }
    let mut all: std::collections::BTreeSet<&str> = std::collections::BTreeSet::new();
    for k in manifest.tables.keys() {
        all.insert(k.as_str());
    }
    for k in restored.tables.keys() {
        all.insert(k.as_str());
    }
    for name in all {
        let want = manifest.tables.get(name);
        let have = restored.tables.get(name);
        match (want, have) {
            (Some(w), None) => diff.table_mismatches.push(ParityTableMismatch {
                table: name.to_string(),
                manifest_rows: w.rows,
                manifest_sha256: w.sha256.clone(),
                missing: "restored".to_string(),
                ..Default::default()
            }),
            (None, Some(h)) => diff.table_mismatches.push(ParityTableMismatch {
                table: name.to_string(),
                restored_rows: h.rows,
                restored_sha256: h.sha256.clone(),
                missing: "manifest".to_string(),
                ..Default::default()
            }),
            (Some(w), Some(h)) if w != h => diff.table_mismatches.push(ParityTableMismatch {
                table: name.to_string(),
                manifest_rows: w.rows,
                restored_rows: h.rows,
                manifest_sha256: w.sha256.clone(),
                restored_sha256: h.sha256.clone(),
                ..Default::default()
            }),
            _ => {}
        }
    }
    if diff.table_mismatches.is_empty() && manifest.tables_sha256 != restored.tables_sha256 {
        diff.metadata_mismatches.push(format!(
            "tables_sha256 mismatch (restored={}, manifest={})",
            restored.tables_sha256, manifest.tables_sha256
        ));
    }
    diff.ok = diff.metadata_mismatches.is_empty() && diff.table_mismatches.is_empty();
    diff
}

/// Go `readAndVerifyBackupParityManifest` (32 MiB cap, strict decode).
fn read_and_verify_parity_manifest(
    archive_path: &Path,
    archive_sha256: &str,
    database: &str,
) -> Result<(PathBuf, ParityManifest), String> {
    let parity_path = PathBuf::from(format!("{}.parity.json", archive_path.to_string_lossy()));
    let arch = fs::metadata(archive_path)
        .map_err(|e| format!("stat backup archive {}: {e}", archive_path.display()))?;
    if !arch.is_file() {
        return Err(format!(
            "backup archive {} is not a regular file",
            archive_path.display()
        ));
    }
    let md = fs::symlink_metadata(&parity_path).map_err(|e| {
        if e.kind() == std::io::ErrorKind::NotFound {
            format!(
                "missing backup row-parity manifest {} (take a fresh 'quartermaster store backup' to generate one)",
                parity_path.display()
            )
        } else {
            format!("open backup parity manifest {}: {e}", parity_path.display())
        }
    })?;
    if md.file_type().is_symlink() {
        return Err(format!(
            "refusing symlink backup parity manifest {}",
            parity_path.display()
        ));
    }
    if !md.is_file() {
        return Err(format!(
            "backup parity manifest {} is not a regular file",
            parity_path.display()
        ));
    }
    const MAX_MANIFEST: u64 = 32 << 20;
    if md.len() > MAX_MANIFEST {
        return Err(format!(
            "backup parity manifest {} exceeds {MAX_MANIFEST} byte limit",
            parity_path.display()
        ));
    }
    let raw = fs::read(&parity_path)
        .map_err(|e| format!("read backup parity manifest {}: {e}", parity_path.display()))?;
    // Go uses a strict decoder (DisallowUnknownFields, no trailing data);
    // serde's deny_unknown_fields gives the same fail-closed behaviour.
    let manifest: ParityManifest = serde_json::from_slice(&raw).map_err(|e| {
        format!(
            "parse backup parity manifest {}: {e}",
            parity_path.display()
        )
    })?;
    manifest
        .validate(
            &archive_path
                .file_name()
                .unwrap_or_default()
                .to_string_lossy(),
            archive_sha256,
            arch.len() as i64,
            database,
        )
        .map_err(|e| {
            format!(
                "invalid backup parity manifest {}: {e}",
                parity_path.display()
            )
        })?;
    Ok((parity_path, manifest))
}

// ---------------------------------------------------------------------------
// Source health (qm_core.source_health upsert)
// ---------------------------------------------------------------------------

async fn record_health(
    paths: &StorePaths,
    source: &str,
    error: Option<&str>,
) -> Result<(), String> {
    let user = current_username()?;
    let client = pg_connect(&paths.socket_dir, paths.port, &paths.database, &user)
        .await
        .map_err(|e| e.to_string())?;
    match error {
        None => {
            client
                .execute(
                    "INSERT INTO qm_core.source_health (source, state, last_ok_at, last_error_at, last_error, consecutive_failures, bookmark_frozen, updated_at) \
                     VALUES ($1, 'healthy', now(), NULL, '', 0, false, now()) \
                     ON CONFLICT (source) DO UPDATE SET state = 'healthy', last_ok_at = now(), last_error_at = NULL, last_error = '', consecutive_failures = 0, bookmark_frozen = false, updated_at = now()",
                    &[&source],
                )
                .await
                .map_err(|e| e.to_string())?;
        }
        Some(err) => {
            let truncated: String = err.chars().take(240).collect();
            client
                .execute(
                    "INSERT INTO qm_core.source_health (source, state, last_ok_at, last_error_at, last_error, consecutive_failures, bookmark_frozen, updated_at) \
                     VALUES ($1, 'degraded', NULL, now(), $2, 1, false, now()) \
                     ON CONFLICT (source) DO UPDATE SET state = 'degraded', last_error_at = now(), last_error = $2, consecutive_failures = qm_core.source_health.consecutive_failures + 1, updated_at = now()",
                    &[&source, &truncated],
                )
                .await
                .map_err(|e| e.to_string())?;
        }
    }
    Ok(())
}

// ---------------------------------------------------------------------------
// store backup (Go storeBackup)
// ---------------------------------------------------------------------------

#[derive(Debug, Serialize)]
pub struct BackupResult {
    pub ok: bool,
    pub archive: String,
    pub sha256_file: String,
    pub sha256: String,
    pub parity_manifest_file: String,
    pub parity_tables: i64,
    pub parity_rows: i64,
    pub parity_tables_sha256: String,
    pub size_bytes: i64,
    pub database: String,
    pub user: String,
    pub compression: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub tag: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub pruned: Vec<String>,
    pub created_at: String,
}

async fn store_backup(
    flags: &StorePathArgs,
    tag: &str,
    explicit_user: &str,
    record_health_flag: bool,
) -> Result<BackupResult, String> {
    let now = utc_now();
    let res = store_backup_inner(flags, tag, explicit_user, &now).await;
    if record_health_flag {
        match &res {
            Ok(_) => {
                // Health needs resolved paths; resolve again cheaply.
                if let Ok(bins) = resolve_store_binaries() {
                    if let Ok(paths) = resolve_store_paths(flags, bins.major) {
                        if let Err(herr) = record_health(&paths, SOURCE_PG_BACKUP, None).await {
                            eprintln!(
                                "quartermaster: warning: record {SOURCE_PG_BACKUP} health: {herr}"
                            );
                        }
                    }
                }
            }
            Err(err) => {
                if let Ok(bins) = resolve_store_binaries() {
                    if let Ok(paths) = resolve_store_paths(flags, bins.major) {
                        let _ = record_health(&paths, SOURCE_PG_BACKUP, Some(err)).await;
                    }
                }
            }
        }
    }
    res
}

async fn store_backup_inner(
    flags: &StorePathArgs,
    tag: &str,
    explicit_user: &str,
    now: &UtcNow,
) -> Result<BackupResult, String> {
    if !tag.is_empty() && !valid_backup_tag(tag) {
        return Err(format!(
            "invalid backup tag {tag:?} (must match ^[a-z0-9][a-z0-9._-]{{0,47}}$)"
        ));
    }
    let bins = resolve_store_binaries()?;
    let paths = resolve_store_paths(flags, bins.major)?;
    let uid = current_uid();
    ensure_store_private_dir(&paths.backup_dir, uid).map_err(|e| {
        format!(
            "prepare backup directory {}: {e}",
            paths.backup_dir.display()
        )
    })?;
    check_store_private_dir(&paths.socket_dir, uid)
        .map_err(|e| format!("socket directory check failed: {e}"))?;
    verify_postmaster_pid(&paths).map_err(|e| format!("postmaster.pid check failed: {e}"))?;

    let meta_path = paths.cluster_meta_path();
    let meta =
        load_cluster_meta(&meta_path).map_err(|e| format!("cluster metadata check failed: {e}"))?;
    let mut expected_id = String::new();
    if let Some(m) = &meta {
        expected_id = m.installation_id.trim().to_string();
        if expected_id.is_empty() {
            return Err(format!(
                "cluster metadata {} has empty installation_id",
                meta_path.display()
            ));
        }
    }

    let snap = query_store_durability(&bins.psql, &paths, explicit_user)?;
    for c in evaluate_store_durability(&snap, &paths.pgdata, &expected_id) {
        if !c.ok {
            return Err(format!(
                "backup durability/ownership preflight failed ({}): {}",
                c.name, c.detail
            ));
        }
    }

    let dump_user = if !explicit_user.is_empty() {
        explicit_user.to_string()
    } else if snap.has_qm_backup_role && snap.qm_backup_can_connect {
        "qm_backup".to_string()
    } else {
        snap.current_user.clone()
    };
    let compression = if bins.zstd { "zstd" } else { "gzip" };

    let ts = now.backup_stamp();
    let mut base_name = format!("quartermaster-{ts}");
    if !tag.is_empty() {
        base_name += &format!("-{tag}");
    }
    let mut final_path = paths.backup_dir.join(format!("{base_name}.dump"));
    let mut seq = 1;
    while fs::symlink_metadata(&final_path).is_ok() {
        final_path = paths.backup_dir.join(format!("{base_name}.{seq:02}.dump"));
        seq += 1;
    }
    let final_name = final_path
        .file_name()
        .unwrap_or_default()
        .to_string_lossy()
        .to_string();
    let tmp_path = paths.backup_dir.join(format!(
        ".{}.{}.tmp",
        final_name,
        random_hex(6).map_err(|e| format!("generate staging suffix: {e}"))?
    ));

    // Snapshot + parity + dump (Go WithExportedBackupSnapshot): one
    // REPEATABLE READ READ ONLY transaction exports its snapshot, the parity
    // snapshot is collected in that transaction, then pg_dump runs against
    // the exported snapshot while the transaction stays open.
    let parity_snap =
        match backup_snapshot_and_dump(&paths, &bins, &dump_user, &tmp_path, compression).await {
            Ok(snap) => snap,
            Err(e) => {
                let _ = fs::remove_file(&tmp_path);
                return Err(e);
            }
        };

    // fsync archive, enforce 0600, compute SHA-256, then atomically rename.
    let prep = (|| -> Result<(String, i64), String> {
        let f = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&tmp_path)
            .map_err(|e| format!("open staging archive: {e}"))?;
        fs::set_permissions(&tmp_path, fs::Permissions::from_mode(0o600))
            .map_err(|e| e.to_string())?;
        f.sync_all()
            .map_err(|e| format!("fsync staging archive: {e}"))?;
        drop(f);
        sha256_file(&tmp_path).map_err(|e| format!("hash staging archive: {e}"))
    })();
    let (digest, size_bytes) = match prep {
        Ok(v) => v,
        Err(e) => {
            let _ = fs::remove_file(&tmp_path);
            return Err(e);
        }
    };

    // Write and fsync the companion manifests BEFORE renaming the dump into
    // place (Go order).
    let manifest = ParityManifest::from_snapshot(
        &final_name,
        &digest,
        size_bytes,
        &paths.database,
        &parity_snap,
        now,
    );
    let parity_path = PathBuf::from(format!("{}.parity.json", final_path.to_string_lossy()));
    let sha_path = PathBuf::from(format!("{}.sha256", final_path.to_string_lossy()));
    let publish = (|| -> Result<(), String> {
        write_store_private_file(&parity_path, manifest.to_go_json().as_bytes()).map_err(|e| {
            format!(
                "write backup parity manifest {}: {e}",
                parity_path.display()
            )
        })?;
        let sha_line = format!("{digest}  {final_name}\n");
        write_store_private_file(&sha_path, sha_line.as_bytes())
            .map_err(|e| format!("write sha256 manifest: {e}"))?;
        fs::rename(&tmp_path, &final_path).map_err(|e| format!("publish backup archive: {e}"))?;
        fsync_path(&paths.backup_dir)?;
        Ok(())
    })();
    if let Err(e) = publish {
        let _ = fs::remove_file(&tmp_path);
        let _ = fs::remove_file(&parity_path);
        let _ = fs::remove_file(&sha_path);
        return Err(e);
    }

    let pruned = prune_store_backups(&paths.backup_dir, &final_name)
        .map_err(|e| format!("prune old backups: {e}"))?;

    Ok(BackupResult {
        ok: true,
        archive: final_path.to_string_lossy().to_string(),
        sha256_file: sha_path.to_string_lossy().to_string(),
        sha256: digest,
        parity_manifest_file: parity_path.to_string_lossy().to_string(),
        parity_tables: manifest.table_count,
        parity_rows: manifest.total_rows,
        parity_tables_sha256: manifest.tables_sha256.clone(),
        size_bytes,
        database: paths.database.clone(),
        user: dump_user,
        compression: compression.to_string(),
        tag: tag.to_string(),
        pruned,
        created_at: now.rfc3339(),
    })
}

async fn backup_snapshot_and_dump(
    paths: &StorePaths,
    bins: &StoreBinaries,
    dump_user: &str,
    tmp_path: &Path,
    compression: &str,
) -> Result<ParitySnapshot, String> {
    let mut client = pg_connect(&paths.socket_dir, paths.port, &paths.database, dump_user).await?;
    client
        .batch_execute("BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY")
        .await
        .map_err(|e| format!("begin backup snapshot transaction: {e}"))?;
    let result =
        backup_snapshot_and_dump_tx(&mut client, paths, bins, dump_user, tmp_path, compression)
            .await;
    let _ = client.batch_execute("ROLLBACK").await;
    result
}

async fn backup_snapshot_and_dump_tx(
    client: &mut tokio_postgres::Client,
    paths: &StorePaths,
    bins: &StoreBinaries,
    dump_user: &str,
    tmp_path: &Path,
    compression: &str,
) -> Result<ParitySnapshot, String> {
    client
        .execute("SET LOCAL idle_in_transaction_session_timeout = 0", &[])
        .await
        .map_err(|e| {
            format!("clear idle_in_transaction_session_timeout for backup snapshot: {e}")
        })?;
    client
        .execute("SET LOCAL lock_timeout = '15s'", &[])
        .await
        .map_err(|e| format!("set lock_timeout for backup snapshot: {e}"))?;
    let row = client
        .query_one("SELECT pg_export_snapshot()", &[])
        .await
        .map_err(|e| format!("export backup snapshot: {e}"))?;
    let snapshot_id: String = row.get(0);
    let snapshot_id = snapshot_id.trim().to_string();
    if snapshot_id.is_empty() {
        return Err("pg_export_snapshot returned an empty snapshot id".to_string());
    }
    let snap = collect_parity_in_tx(client).await?;
    let dump_args: Vec<String> = vec![
        "-h".into(),
        paths.socket_dir.to_string_lossy().to_string(),
        "-p".into(),
        paths.port.to_string(),
        "-U".into(),
        dump_user.to_string(),
        "--format=custom".into(),
        format!("--compress={compression}"),
        format!("--lock-wait-timeout={BACKUP_LOCK_WAIT_MS}"),
        format!("--snapshot={snapshot_id}"),
        format!("--file={}", tmp_path.to_string_lossy()),
        paths.database.clone(),
    ];
    let (stdout, stderr, ok) = run_pg_cmd_split(&bins.pg_dump, &dump_args, None)?;
    if !ok {
        let combined = format!("{stdout}{stderr}");
        return Err(format!("pg_dump failed: {}", combined.trim()));
    }
    Ok(snap)
}

// ---------------------------------------------------------------------------
// store restore-verify (Go storeRestoreVerify)
// ---------------------------------------------------------------------------

#[derive(Debug, Default, Serialize)]
pub struct RestoreVerifyResult {
    pub ok: bool,
    pub archive: String,
    pub sha256: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub parity_manifest_file: String,
    pub parity_tables_checked: i64,
    pub parity_rows_checked: i64,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub parity_tables_sha256: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub parity_mismatches: Vec<ParityTableMismatch>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub live_schema_version: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub restored_schema_version: Option<i64>,
    pub validated_constraints: i64,
    pub auth_commits_checked: i64,
    pub views_checked: i64,
    pub checks: Vec<CheckResult>,
    pub verified_at: String,
}

/// Go `writeStoreChecks`: only failures are printed. Returns failure count.
fn write_store_checks(checks: &[CheckResult]) -> i64 {
    let mut failed = 0;
    for c in checks {
        if c.ok {
            continue;
        }
        failed += 1;
        println!("  failed: {}: {}", c.name.replace('_', " "), c.detail);
    }
    failed
}

/// Go `storeChecksSummary`.
fn store_checks_summary(checks: &[CheckResult], failed: i64) -> String {
    if failed == 0 {
        format!(
            "{} {} passed",
            checks.len(),
            if checks.len() == 1 { "check" } else { "checks" }
        )
    } else {
        format!(
            "{} of {} {} failed",
            failed,
            checks.len(),
            if checks.len() == 1 { "check" } else { "checks" }
        )
    }
}

/// Go `verifyArchiveSHA256`.
fn verify_archive_sha256(archive_path: &Path) -> Result<String, String> {
    let sha_path = PathBuf::from(format!("{}.sha256", archive_path.to_string_lossy()));
    let raw = fs::read_to_string(&sha_path)
        .map_err(|e| format!("read sha256 manifest {}: {e}", sha_path.display()))?;
    let fields: Vec<&str> = raw.split_whitespace().collect();
    if fields.len() < 2 {
        return Err(format!("malformed sha256 manifest {}", sha_path.display()));
    }
    let want_hex = fields[0].to_lowercase();
    if !is_hex64(&want_hex) {
        return Err(format!(
            "invalid sha256 digest {:?} in {}",
            fields[0],
            sha_path.display()
        ));
    }
    let want_name = Path::new(fields[1].trim_start_matches('*'))
        .file_name()
        .unwrap_or_default()
        .to_string_lossy()
        .to_string();
    let base = archive_path
        .file_name()
        .unwrap_or_default()
        .to_string_lossy()
        .to_string();
    if want_name != base {
        return Err(format!(
            "sha256 manifest {} names {:?}, want {:?}",
            sha_path.display(),
            want_name,
            base
        ));
    }
    let (got_hex, _) = sha256_file(archive_path)?;
    if got_hex != want_hex {
        return Err(format!(
            "sha256 mismatch for {}: got {got_hex}, manifest has {want_hex}",
            archive_path.display()
        ));
    }
    Ok(got_hex)
}

/// Go `querySchemaMigrationHead` via psql. Returns (has_table, head).
fn query_schema_migration_head(
    psql: &Path,
    socket_dir: &Path,
    port: u16,
    database: &str,
) -> Result<(bool, i64), String> {
    let check_sql = "SELECT json_build_object('exists', EXISTS (\n        SELECT 1\n        FROM pg_class c\n        JOIN pg_namespace n ON n.oid = c.relnamespace\n        WHERE n.nspname = 'qm_core'\n          AND c.relname = 'schema_migrations'\n          AND c.relkind IN ('r', 'p')\n    ))::text;";
    let mut args = psql_args(socket_dir, port, database);
    args.push("-c".into());
    args.push(check_sql.into());
    let (out, stderr, ok) = run_pg_cmd_split(psql, &args, None)?;
    if !ok {
        return Err(format!("check schema_migrations: {}", stderr.trim()));
    }
    let v: serde_json::Value = serde_json::from_str(out.trim())
        .map_err(|e| format!("parse schema_migrations existence {:?}: {e}", out.trim()))?;
    if !v.get("exists").and_then(|x| x.as_bool()).unwrap_or(false) {
        return Ok((false, 0));
    }
    let mut vargs = psql_args(socket_dir, port, database);
    vargs.push("-c".into());
    vargs.push("SELECT COALESCE(MAX(version), 0) FROM qm_core.schema_migrations;".into());
    let (vout, verr, ok) = run_pg_cmd_split(psql, &vargs, None)?;
    if !ok {
        return Err(format!("query schema_migrations head: {}", verr.trim()));
    }
    let head: i64 = vout.trim().parse().map_err(|_| {
        format!(
            "parse schema_migrations head {:?}: invalid integer",
            vout.trim()
        )
    })?;
    Ok((true, head))
}

async fn store_restore_verify(
    flags: &StorePathArgs,
    archive_override: &str,
    offline: bool,
    record_health_flag: bool,
) -> (RestoreVerifyResult, Option<String>) {
    let now = utc_now();
    let mut res = RestoreVerifyResult {
        verified_at: now.rfc3339(),
        ..Default::default()
    };
    let (res2, err, paths) = restore_verify_inner(flags, archive_override, offline, &mut res).await;
    let (mut res, err, paths) = match err {
        None => (res2, None, paths),
        Some((name, e)) => {
            let mut r = res2;
            if !name.is_empty() {
                r.checks.push(CheckResult {
                    name,
                    ok: false,
                    detail: e.clone(),
                });
            }
            r.ok = false;
            (r, Some(e), paths)
        }
    };
    if record_health_flag {
        if let Some(paths) = &paths {
            match &err {
                None => {
                    if let Err(herr) = record_health(paths, SOURCE_PG_RESTORE_VERIFY, None).await {
                        eprintln!(
                            "quartermaster: warning: record {SOURCE_PG_RESTORE_VERIFY} health: {herr}"
                        );
                    }
                }
                Some(e) => {
                    let _ = record_health(paths, SOURCE_PG_RESTORE_VERIFY, Some(e)).await;
                }
            }
        }
    }
    res.ok = err.is_none() && res.ok;
    (res, err)
}

/// Returns (result, Option<(check_name, error)>, Option<paths>).
async fn restore_verify_inner(
    flags: &StorePathArgs,
    archive_override: &str,
    offline: bool,
    res: &mut RestoreVerifyResult,
) -> (
    RestoreVerifyResult,
    Option<(String, String)>,
    Option<StorePaths>,
) {
    let mut out = std::mem::take(res);
    macro_rules! fail {
        ($name:expr, $err:expr, $paths:expr) => {
            return (out, Some(($name.to_string(), $err)), $paths)
        };
    }
    let bins = match resolve_store_binaries() {
        Ok(b) => b,
        Err(e) => fail!("binaries", e, None),
    };
    let paths = match resolve_store_paths(flags, bins.major) {
        Ok(p) => p,
        Err(e) => fail!("paths", e, None),
    };
    let paths_opt = || -> Option<StorePaths> {
        // Rebuild an owned copy for the caller (StorePaths is Clone).
        Some(paths.clone())
    };

    let archive_path = if archive_override.is_empty() {
        match find_latest_backup_archive(&paths.backup_dir) {
            Ok(p) => p,
            Err(e) => fail!("select_archive", e, paths_opt()),
        }
    } else {
        match abs_path(archive_override) {
            Ok(p) => p,
            Err(e) => fail!("select_archive", e, paths_opt()),
        }
    };
    out.archive = archive_path.to_string_lossy().to_string();

    let digest = match verify_archive_sha256(&archive_path) {
        Ok(d) => d,
        Err(e) => fail!("sha256", e, paths_opt()),
    };
    out.sha256 = digest.clone();
    out.checks.push(CheckResult {
        name: "sha256".to_string(),
        ok: true,
        detail: format!("verified {digest}"),
    });

    let (parity_path, manifest) =
        match read_and_verify_parity_manifest(&archive_path, &digest, &paths.database) {
            Ok(v) => v,
            Err(e) => {
                out.parity_manifest_file =
                    format!("{}.parity.json", archive_path.to_string_lossy());
                fail!("parity_manifest", e, paths_opt())
            }
        };
    out.parity_manifest_file = parity_path.to_string_lossy().to_string();
    out.parity_tables_sha256 = manifest.tables_sha256.clone();
    out.checks.push(CheckResult {
        name: "parity_manifest".to_string(),
        ok: true,
        detail: format!(
            "loaded {} ({} table(s), {} row(s), sha256={})",
            parity_path
                .file_name()
                .unwrap_or_default()
                .to_string_lossy(),
            manifest.table_count,
            manifest.total_rows,
            manifest.tables_sha256
        ),
    });

    // Live schema_migrations head (online only).
    let mut live_checked = false;
    let mut live_has = false;
    let mut live_version: i64 = 0;
    if !offline && check_store_private_dir(&paths.socket_dir, current_uid()).is_ok() {
        let ready_args: Vec<String> = vec![
            "-h".into(),
            paths.socket_dir.to_string_lossy().to_string(),
            "-p".into(),
            paths.port.to_string(),
            "-d".into(),
            paths.database.clone(),
        ];
        if run_pg_cmd_split(&bins.pg_isready, &ready_args, None)
            .map(|(_, _, ok)| ok)
            .unwrap_or(false)
        {
            match query_schema_migration_head(
                &bins.psql,
                &paths.socket_dir,
                paths.port,
                &paths.database,
            ) {
                Ok((has, v)) => {
                    live_checked = true;
                    live_has = has;
                    live_version = v;
                    if has {
                        out.live_schema_version = Some(v);
                    }
                }
                Err(e) => fail!("live_schema_migrations", e, paths_opt()),
            }
        }
    }

    // Throwaway cluster + checks; the helper always stops and removes it.
    let throwaway = run_throwaway_verify(
        &bins,
        &paths,
        &archive_path,
        &manifest,
        offline,
        live_checked,
        live_has,
        live_version,
        &mut out,
    )
    .await;
    if let Err((name, e)) = throwaway {
        fail!(name, e, paths_opt());
    }
    out.ok = true;
    (out, None, paths_opt())
}

#[allow(clippy::too_many_arguments)]
async fn run_throwaway_verify(
    bins: &StoreBinaries,
    paths: &StorePaths,
    archive_path: &Path,
    manifest: &ParityManifest,
    offline: bool,
    live_checked: bool,
    live_has: bool,
    live_version: i64,
    res: &mut RestoreVerifyResult,
) -> Result<(), (String, String)> {
    let tmp_dir =
        mk_short_temp_dir("qmv", DEFAULT_PORT).map_err(|e| ("throwaway_tempdir".to_string(), e))?;
    let result = run_throwaway_verify_inner(
        bins,
        paths,
        archive_path,
        manifest,
        offline,
        live_checked,
        live_has,
        live_version,
        res,
        &tmp_dir,
    )
    .await;
    let _ = fs::remove_dir_all(&tmp_dir);
    result
}

#[allow(clippy::too_many_arguments)]
async fn run_throwaway_verify_inner(
    bins: &StoreBinaries,
    paths: &StorePaths,
    archive_path: &Path,
    manifest: &ParityManifest,
    offline: bool,
    live_checked: bool,
    live_has: bool,
    live_version: i64,
    res: &mut RestoreVerifyResult,
    tmp_dir: &Path,
) -> Result<(), (String, String)> {
    let tmp_data = tmp_dir.join("d");
    let tmp_sock = tmp_dir.join("s");
    let tmp_log = tmp_dir.join("postgres.log");
    fs::create_dir_all(&tmp_data).map_err(|e| ("throwaway_init".to_string(), e.to_string()))?;
    fs::create_dir_all(&tmp_sock).map_err(|e| ("throwaway_init".to_string(), e.to_string()))?;
    fs::set_permissions(&tmp_data, fs::Permissions::from_mode(0o700))
        .map_err(|e| ("throwaway_init".to_string(), e.to_string()))?;
    fs::set_permissions(&tmp_sock, fs::Permissions::from_mode(0o700))
        .map_err(|e| ("throwaway_init".to_string(), e.to_string()))?;

    let init_args: Vec<String> = vec![
        "--data-checksums".into(),
        "--encoding=UTF8".into(),
        "--locale=C.UTF-8".into(),
        "--auth-local=peer".into(),
        "--auth-host=reject".into(),
        "--no-instructions".into(),
        "-D".into(),
        tmp_data.to_string_lossy().to_string(),
    ];
    let (out_s, err_s, ok) = run_pg_cmd_split(&bins.initdb, &init_args, None)
        .map_err(|e| ("throwaway_initdb".to_string(), e))?;
    if !ok {
        return Err((
            "throwaway_initdb".to_string(),
            format!(
                "throwaway initdb failed: {}",
                format!("{out_s}{err_s}").trim()
            ),
        ));
    }

    let pg_opts = format!(
        "-c listen_addresses='' -c unix_socket_directories={} -c unix_socket_permissions=0700 -c port={} -c fsync=on -c synchronous_commit=on -c full_page_writes=on -c shared_buffers=32MB -c max_connections=16",
        pg_conf_quote(&tmp_sock.to_string_lossy()),
        DEFAULT_PORT
    );
    let mut pg_stopped = false;
    let body = run_throwaway_started(
        bins,
        paths,
        archive_path,
        manifest,
        offline,
        live_checked,
        live_has,
        live_version,
        res,
        &tmp_data,
        &tmp_sock,
        &tmp_log,
        &pg_opts,
        &mut pg_stopped,
    )
    .await;
    if !pg_stopped {
        let stop_args: Vec<String> = vec![
            "-D".into(),
            tmp_data.to_string_lossy().to_string(),
            "-m".into(),
            "fast".into(),
            "-w".into(),
            "-t".into(),
            "30".into(),
            "stop".into(),
        ];
        let _ = run_pg_cmd_split(&bins.pg_ctl, &stop_args, None);
    }
    body
}

#[allow(clippy::too_many_arguments)]
async fn run_throwaway_started(
    bins: &StoreBinaries,
    paths: &StorePaths,
    archive_path: &Path,
    manifest: &ParityManifest,
    offline: bool,
    live_checked: bool,
    live_has: bool,
    live_version: i64,
    res: &mut RestoreVerifyResult,
    tmp_data: &Path,
    tmp_sock: &Path,
    tmp_log: &Path,
    pg_opts: &str,
    pg_stopped: &mut bool,
) -> Result<(), (String, String)> {
    let start_args: Vec<String> = vec![
        "-D".into(),
        tmp_data.to_string_lossy().to_string(),
        "-l".into(),
        tmp_log.to_string_lossy().to_string(),
        "-w".into(),
        "-t".into(),
        "30".into(),
        "-o".into(),
        pg_opts.to_string(),
        "start".into(),
    ];
    let (out_s, err_s, ok) = run_pg_cmd_split(&bins.pg_ctl, &start_args, None)
        .map_err(|e| ("throwaway_start".to_string(), e))?;
    if !ok {
        let log_tail = fs::read_to_string(tmp_log).unwrap_or_default();
        return Err((
            "throwaway_start".to_string(),
            format!(
                "start throwaway postgres: {}\n{}",
                format!("{out_s}{err_s}").trim(),
                log_tail.trim()
            ),
        ));
    }

    let bootstrap = build_throwaway_bootstrap_sql(&paths.database);
    let mut bargs = psql_args(tmp_sock, DEFAULT_PORT, "postgres");
    bargs.retain(|a| a != "-A" && a != "-t");
    bargs.push("-q".into());
    let (_, stderr, ok) = run_pg_cmd_split(&bins.psql, &bargs, Some(&bootstrap))
        .map_err(|e| ("throwaway_bootstrap".to_string(), e))?;
    if !ok {
        return Err((
            "throwaway_bootstrap".to_string(),
            format!("bootstrap throwaway roles/db: {}", stderr.trim()),
        ));
    }

    let restore_args: Vec<String> = vec![
        "--exit-on-error".into(),
        "--single-transaction".into(),
        "-h".into(),
        tmp_sock.to_string_lossy().to_string(),
        "-p".into(),
        DEFAULT_PORT.to_string(),
        "-d".into(),
        paths.database.clone(),
        archive_path.to_string_lossy().to_string(),
    ];
    let (out_s, err_s, ok) = run_pg_cmd_split(&bins.pg_restore, &restore_args, None)
        .map_err(|e| ("pg_restore".to_string(), e))?;
    if !ok {
        return Err((
            "pg_restore".to_string(),
            format!("pg_restore failed: {}", format!("{out_s}{err_s}").trim()),
        ));
    }
    res.checks.push(CheckResult {
        name: "pg_restore".to_string(),
        ok: true,
        detail: "pg_restore --exit-on-error --single-transaction succeeded".to_string(),
    });

    // 1. schema_migrations head.
    let (restored_has, restored_ver) =
        query_schema_migration_head(&bins.psql, tmp_sock, DEFAULT_PORT, &paths.database)
            .map_err(|e| ("schema_migrations".to_string(), e))?;
    if restored_has {
        res.restored_schema_version = Some(restored_ver);
        if !offline && !live_checked {
            return Err((
                "schema_migrations".to_string(),
                "live PostgreSQL unavailable for schema_migrations head comparison; pass --offline to verify archive standalone".to_string(),
            ));
        }
        if live_has && restored_ver != live_version {
            return Err((
                "schema_migrations".to_string(),
                format!(
                    "restored schema_migrations head ({restored_ver}) != live head ({live_version})"
                ),
            ));
        }
        if !offline && live_checked && !live_has {
            return Err((
                "schema_migrations".to_string(),
                format!(
                    "restored archive has qm_core.schema_migrations (head {restored_ver}) but live database does not"
                ),
            ));
        }
        if live_has {
            res.checks.push(CheckResult {
                name: "schema_migrations".to_string(),
                ok: true,
                detail: format!("restored head {restored_ver} matches live head {live_version}"),
            });
        } else {
            res.checks.push(CheckResult {
                name: "schema_migrations".to_string(),
                ok: true,
                detail: format!("restored head {restored_ver} (offline mode)"),
            });
        }
    } else if live_has {
        return Err((
            "schema_migrations".to_string(),
            format!(
                "live database has qm_core.schema_migrations (head {live_version}) but restored archive does not"
            ),
        ));
    } else {
        res.checks.push(CheckResult {
            name: "schema_migrations".to_string(),
            ok: true,
            detail: "no qm_core.schema_migrations table in archive (pre-migration cluster)"
                .to_string(),
        });
    }

    // 2. Constraints.
    let validated = verify_restored_constraints(&bins.psql, tmp_sock, &paths.database)
        .map_err(|e| ("constraints".to_string(), e))?;
    res.validated_constraints = validated;
    res.checks.push(CheckResult {
        name: "constraints".to_string(),
        ok: true,
        detail: format!("{validated} FK/CHECK constraint(s) valid, 0 violations"),
    });

    // 3. Auth hash chain.
    let commits = verify_restored_auth_hash_chain(&bins.psql, tmp_sock, &paths.database)
        .map_err(|e| ("auth_hash_chain".to_string(), e))?;
    if commits >= 0 {
        res.auth_commits_checked = commits;
        res.checks.push(CheckResult {
            name: "auth_hash_chain".to_string(),
            ok: true,
            detail: format!("{commits} commit(s) verified gap-free with intact state_root chain"),
        });
    } else {
        res.auth_commits_checked = 0;
        res.checks.push(CheckResult {
            name: "auth_hash_chain".to_string(),
            ok: true,
            detail: "no qm_auth.commits table in archive (pre-migration cluster)".to_string(),
        });
    }

    // 4. qm_views under qm_readonly.
    let views = verify_restored_views_readonly(&bins.psql, tmp_sock, &paths.database)
        .map_err(|e| ("qm_views_readonly".to_string(), e))?;
    if views >= 0 {
        res.views_checked = views;
        res.checks.push(CheckResult {
            name: "qm_views_readonly".to_string(),
            ok: true,
            detail: format!("{views} view(s) executed cleanly under qm_readonly"),
        });
    } else {
        res.views_checked = 0;
        res.checks.push(CheckResult {
            name: "qm_views_readonly".to_string(),
            ok: true,
            detail: "no qm_views schema in archive (pre-migration cluster)".to_string(),
        });
    }

    // 5. Row parity against the backup-time manifest.
    let user = current_username().map_err(|e| ("row_parity".to_string(), e))?;
    let restored = collect_parity_from_local(tmp_sock, DEFAULT_PORT, &paths.database, &user)
        .await
        .map_err(|e| {
            (
                "row_parity".to_string(),
                format!("collect restored row-parity snapshot: {e}"),
            )
        })?;
    let diff = compare_backup_parity(manifest, &restored);
    res.parity_tables_checked = restored.table_count;
    res.parity_rows_checked = restored.total_rows;
    if !diff.ok {
        res.parity_mismatches = diff.table_mismatches.clone();
        return Err((
            "row_parity".to_string(),
            format!(
                "row-level parity mismatch against {}: {}",
                manifest.archive_name,
                diff.error_summary()
            ),
        ));
    }
    res.checks.push(CheckResult {
        name: "row_parity".to_string(),
        ok: true,
        detail: format!(
            "{} table(s), {} row(s) matched backup-time manifest (sha256={})",
            restored.table_count, restored.total_rows, restored.tables_sha256
        ),
    });

    // Explicit clean stop (Go's throwaway_stop check).
    let stop_args: Vec<String> = vec![
        "-D".into(),
        tmp_data.to_string_lossy().to_string(),
        "-m".into(),
        "fast".into(),
        "-w".into(),
        "-t".into(),
        "30".into(),
        "stop".into(),
    ];
    let (out_s, err_s, ok) = run_pg_cmd_split(&bins.pg_ctl, &stop_args, None)
        .map_err(|e| ("throwaway_stop".to_string(), e))?;
    if !ok {
        return Err((
            "throwaway_stop".to_string(),
            format!(
                "stop throwaway postgres: {}",
                format!("{out_s}{err_s}").trim()
            ),
        ));
    }
    *pg_stopped = true;
    res.checks.push(CheckResult {
        name: "throwaway_stop".to_string(),
        ok: true,
        detail: "throwaway postgres stopped cleanly via fast shutdown".to_string(),
    });
    Ok(())
}

// ---------------------------------------------------------------------------
// Throwaway bootstrap + restored-cluster verifications (Go store_ops.go)
// ---------------------------------------------------------------------------

/// Go `buildThrowawayBootstrapSQL`, verbatim statements.
fn build_throwaway_bootstrap_sql(database: &str) -> String {
    // (role, login?) in Go order.
    let roles: [(&str, &str, bool); 6] = [
        ("qm_owner", "NOLOGIN", false),
        ("qm_authority", "LOGIN", true),
        ("qm_app", "LOGIN", true),
        ("qm_worker", "LOGIN", true),
        ("qm_backup", "LOGIN", true), // BYPASSRLS instead of NOBYPASSRLS
        ("qm_readonly", "LOGIN", true),
    ];
    let mut b = String::from("DO $$\nBEGIN\n");
    for (role, login, _) in roles {
        let rls = if role == "qm_backup" {
            "BYPASSRLS"
        } else {
            "NOBYPASSRLS"
        };
        b.push_str(&format!(
            "    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '{role}') THEN\n        CREATE ROLE {role} {login} NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT {rls};\n    ELSE\n        ALTER ROLE {role} {login} NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT {rls};\n    END IF;\n"
        ));
    }
    b.push_str("END\n$$;\n");
    b.push_str("ALTER ROLE qm_readonly SET default_transaction_read_only = on;\n");
    b.push_str("ALTER ROLE qm_readonly SET statement_timeout = '5s';\n");
    b.push_str("ALTER ROLE qm_readonly SET idle_in_transaction_session_timeout = '10s';\n");
    b.push_str("ALTER ROLE qm_readonly SET lock_timeout = '1s';\n");
    b.push_str("ALTER ROLE qm_readonly SET work_mem = '8MB';\n");
    b.push_str("ALTER ROLE qm_readonly SET temp_file_limit = '64MB';\n");
    b.push_str("ALTER ROLE qm_readonly SET search_path = qm_views, pg_catalog;\n");
    b.push_str("ALTER ROLE qm_backup SET default_transaction_read_only = on;\n");
    let db = pg_sql_ident(database);
    b.push_str(&format!("CREATE DATABASE {db} ENCODING 'UTF8';\n"));
    b.push_str(&format!("REVOKE ALL ON DATABASE {db} FROM PUBLIC;\n"));
    b.push_str(&format!(
        "GRANT CONNECT, TEMP ON DATABASE {db} TO qm_authority, qm_app, qm_worker;\n"
    ));
    b.push_str(&format!(
        "GRANT CONNECT ON DATABASE {db} TO qm_backup, qm_readonly;\n"
    ));
    b
}

/// Go `verifyRestoredConstraints`. Returns total constraint count.
fn verify_restored_constraints(
    psql: &Path,
    socket_dir: &Path,
    database: &str,
) -> Result<i64, String> {
    let sql = r#"
DO $$
DECLARE
    rec RECORD;
BEGIN
    FOR rec IN
        SELECT n.nspname, cl.relname, c.conname, c.convalidated
        FROM pg_constraint c
        JOIN pg_class cl ON cl.oid = c.conrelid
        JOIN pg_namespace n ON n.oid = cl.relnamespace
        WHERE c.contype IN ('c', 'f')
          AND n.nspname NOT IN ('pg_catalog', 'information_schema')
          AND n.nspname NOT LIKE 'pg_toast%'
        ORDER BY n.nspname, cl.relname, c.conname
    LOOP
        IF NOT rec.convalidated THEN
            EXECUTE format('ALTER TABLE %I.%I VALIDATE CONSTRAINT %I', rec.nspname, rec.relname, rec.conname);
        END IF;
    END LOOP;
END
$$;
SELECT json_build_object(
    'total', count(*),
    'unvalidated', count(*) FILTER (WHERE NOT c.convalidated)
)::text
FROM pg_constraint c
JOIN pg_class cl ON cl.oid = c.conrelid
JOIN pg_namespace n ON n.oid = cl.relnamespace
WHERE c.contype IN ('c', 'f')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND n.nspname NOT LIKE 'pg_toast%';"#;
    let args = psql_args(socket_dir, DEFAULT_PORT, database);
    let (out, stderr, ok) = run_pg_cmd_split(psql, &args, Some(sql))?;
    if !ok {
        return Err(format!("constraint validation failed: {}", stderr.trim()));
    }
    let lines = non_empty_lines(&out);
    let last = lines
        .last()
        .ok_or_else(|| "constraint validation returned no output".to_string())?;
    let v: serde_json::Value = serde_json::from_str(last)
        .map_err(|e| format!("parse constraint validation stats: {e}"))?;
    let total = v.get("total").and_then(|x| x.as_i64()).unwrap_or(0);
    let unvalidated = v.get("unvalidated").and_then(|x| x.as_i64()).unwrap_or(0);
    if unvalidated > 0 {
        return Err(format!("{unvalidated} unvalidated FK/CHECK constraint(s)"));
    }
    Ok(total)
}

/// Go `verifyRestoredAuthHashChain`. Returns -1 when qm_auth tables are absent.
fn verify_restored_auth_hash_chain(
    psql: &Path,
    socket_dir: &Path,
    database: &str,
) -> Result<i64, String> {
    let check_sql = "SELECT json_build_object('exists',\n        EXISTS (\n            SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace\n            WHERE n.nspname = 'qm_auth' AND c.relname = 'commits' AND c.relkind IN ('r', 'p')\n        ) AND EXISTS (\n            SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace\n            WHERE n.nspname = 'qm_auth' AND c.relname = 'installations' AND c.relkind IN ('r', 'p')\n        )\n    )::text;";
    let mut args = psql_args(socket_dir, DEFAULT_PORT, database);
    args.push("-c".into());
    args.push(check_sql.into());
    let (out, stderr, ok) = run_pg_cmd_split(psql, &args, None)?;
    if !ok {
        return Err(format!("check qm_auth tables: {}", stderr.trim()));
    }
    let v: serde_json::Value = serde_json::from_str(out.trim())
        .map_err(|e| format!("parse qm_auth existence {:?}: {e}", out.trim()))?;
    if !v.get("exists").and_then(|x| x.as_bool()).unwrap_or(false) {
        return Ok(-1);
    }
    let verify_sql = r#"
WITH ordered AS (
    SELECT installation_id,
           commit_pos,
           prev_state_root,
           new_state_root,
           LAG(commit_pos) OVER (PARTITION BY installation_id ORDER BY commit_pos) AS prev_pos,
           LAG(new_state_root) OVER (PARTITION BY installation_id ORDER BY commit_pos) AS expected_prev_root
    FROM qm_auth.commits
),
chain_violations AS (
    SELECT installation_id || ':' || commit_pos::text || ':' ||
           CASE
               WHEN prev_pos IS NOT NULL AND commit_pos <> prev_pos + 1 THEN 'commit_pos_gap'
               WHEN prev_pos IS NOT NULL AND prev_state_root <> expected_prev_root THEN 'prev_state_root_mismatch'
               WHEN new_state_root = '' THEN 'empty_new_state_root'
           END AS msg
    FROM ordered
    WHERE (prev_pos IS NOT NULL AND commit_pos <> prev_pos + 1)
       OR (prev_pos IS NOT NULL AND prev_state_root <> expected_prev_root)
       OR new_state_root = ''
),
inst_summary AS (
    SELECT i.installation_id,
           i.commit_pos AS inst_commit_pos,
           i.state_root AS inst_state_root,
           count(c.commit_pos) AS commit_count,
           MIN(c.commit_pos) AS min_pos,
           MAX(c.commit_pos) AS max_pos,
           (SELECT c2.new_state_root
            FROM qm_auth.commits c2
            WHERE c2.installation_id = i.installation_id
              AND c2.commit_pos = i.commit_pos) AS head_root
    FROM qm_auth.installations i
    LEFT JOIN qm_auth.commits c ON c.installation_id = i.installation_id
    GROUP BY i.installation_id, i.commit_pos, i.state_root
),
inst_violations AS (
    SELECT installation_id || ':' ||
           CASE
               WHEN inst_commit_pos > 0 AND commit_count = 0 THEN 'missing_commits_for_nonzero_commit_pos'
               WHEN inst_commit_pos > 0 AND min_pos NOT IN (0, 1) THEN 'non_genesis_start_pos_' || min_pos::text
               WHEN inst_commit_pos > 0 AND max_pos <> inst_commit_pos THEN 'max_commit_pos_mismatch_' || max_pos::text || '_vs_' || inst_commit_pos::text
               WHEN inst_commit_pos = 0 AND COALESCE(max_pos, 0) > 0 THEN 'unexpected_commits_for_zero_commit_pos'
               WHEN inst_commit_pos > 0 AND inst_state_root <> '' AND COALESCE(head_root, '') <> inst_state_root THEN 'head_state_root_mismatch'
           END AS msg
    FROM inst_summary
    WHERE (inst_commit_pos > 0 AND commit_count = 0)
       OR (inst_commit_pos > 0 AND min_pos NOT IN (0, 1))
       OR (inst_commit_pos > 0 AND max_pos <> inst_commit_pos)
       OR (inst_commit_pos = 0 AND COALESCE(max_pos, 0) > 0)
       OR (inst_commit_pos > 0 AND inst_state_root <> '' AND COALESCE(head_root, '') <> inst_state_root)
),
all_violations AS (
    SELECT msg FROM chain_violations
    UNION ALL
    SELECT msg FROM inst_violations
)
SELECT json_build_object(
    'commits', (SELECT count(*) FROM qm_auth.commits),
    'violations', COALESCE((SELECT json_agg(msg ORDER BY msg) FROM all_violations), '[]'::json)
)::text;"#;
    let args = psql_args(socket_dir, DEFAULT_PORT, database);
    let (out, stderr, ok) = run_pg_cmd_split(psql, &args, Some(verify_sql))?;
    if !ok {
        return Err(format!(
            "verify qm_auth.commits hash chain: {}",
            stderr.trim()
        ));
    }
    let lines = non_empty_lines(&out);
    let last = lines
        .last()
        .ok_or_else(|| "verify qm_auth.commits returned no output".to_string())?;
    let v: serde_json::Value = serde_json::from_str(last)
        .map_err(|e| format!("parse qm_auth.commits verification result: {e}"))?;
    let commits = v.get("commits").and_then(|x| x.as_i64()).unwrap_or(0);
    let violations: Vec<String> = v
        .get("violations")
        .and_then(|x| x.as_array())
        .map(|arr| {
            arr.iter()
                .filter_map(|x| x.as_str().map(|s| s.to_string()))
                .collect()
        })
        .unwrap_or_default();
    if !violations.is_empty() {
        return Err(format!(
            "qm_auth.commits hash chain violations: {}",
            violations.join(", ")
        ));
    }
    Ok(commits)
}

/// Go `verifyRestoredViewsReadonly`. Returns -1 when qm_views is absent.
fn verify_restored_views_readonly(
    psql: &Path,
    socket_dir: &Path,
    database: &str,
) -> Result<i64, String> {
    let mut args = psql_args(socket_dir, DEFAULT_PORT, database);
    args.push("-c".into());
    args.push(
        "SELECT json_build_object('exists', EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_views'))::text;".into(),
    );
    let (out, stderr, ok) = run_pg_cmd_split(psql, &args, None)?;
    if !ok {
        return Err(format!("check qm_views schema: {}", stderr.trim()));
    }
    let v: serde_json::Value = serde_json::from_str(out.trim())
        .map_err(|e| format!("parse qm_views existence {:?}: {e}", out.trim()))?;
    if !v.get("exists").and_then(|x| x.as_bool()).unwrap_or(false) {
        return Ok(-1);
    }
    let priv_sql = "\nSELECT json_build_object(\n    'qm_core_usage', CASE WHEN EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_core')\n                          THEN has_schema_privilege('qm_readonly', 'qm_core', 'USAGE') ELSE false END,\n    'qm_auth_usage', CASE WHEN EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'qm_auth')\n                          THEN has_schema_privilege('qm_readonly', 'qm_auth', 'USAGE') ELSE false END\n)::text;";
    let mut pargs = psql_args(socket_dir, DEFAULT_PORT, database);
    pargs.push("-c".into());
    pargs.push(priv_sql.into());
    let (pout, perr, ok) = run_pg_cmd_split(psql, &pargs, None)?;
    if !ok {
        return Err(format!(
            "check qm_readonly schema privileges: {}",
            perr.trim()
        ));
    }
    let pv: serde_json::Value = serde_json::from_str(pout.trim())
        .map_err(|e| format!("parse qm_readonly privilege check: {e}"))?;
    let core_usage = pv
        .get("qm_core_usage")
        .and_then(|x| x.as_bool())
        .unwrap_or(false);
    let auth_usage = pv
        .get("qm_auth_usage")
        .and_then(|x| x.as_bool())
        .unwrap_or(false);
    if core_usage || auth_usage {
        return Err(format!(
            "qm_readonly privilege violation: qm_core_usage={core_usage} qm_auth_usage={auth_usage}"
        ));
    }
    let mut largs = psql_args(socket_dir, DEFAULT_PORT, database);
    largs.push("-c".into());
    largs.push(
        "SELECT viewname FROM pg_views WHERE schemaname = 'qm_views' ORDER BY viewname;".into(),
    );
    let (vout, verr, ok) = run_pg_cmd_split(psql, &largs, None)?;
    if !ok {
        return Err(format!("list qm_views: {}", verr.trim()));
    }
    let views = non_empty_lines(&vout);
    if views.is_empty() {
        return Ok(0);
    }
    let mut probe = String::from("BEGIN READ ONLY;\nSET LOCAL ROLE qm_readonly;\n");
    for v in &views {
        probe.push_str(&format!(
            "SELECT count(*) FROM (SELECT * FROM qm_views.{} LIMIT 1) _q;\n",
            pg_sql_ident(v)
        ));
    }
    probe.push_str("COMMIT;\n");
    let mut qargs = psql_args(socket_dir, DEFAULT_PORT, database);
    qargs.retain(|a| a != "-A" && a != "-t");
    qargs.push("-q".into());
    let (_, stderr, ok) = run_pg_cmd_split(psql, &qargs, Some(&probe))?;
    if !ok {
        return Err(format!(
            "execute qm_views under qm_readonly: {}",
            stderr.trim()
        ));
    }
    Ok(views.len() as i64)
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn backup_file_name_parse_valid() {
        let pf = parse_backup_file_name("quartermaster-2026-12-22T19-40-11Z.dump").unwrap();
        assert_eq!(pf.timestamp, "2026-12-22T19-40-11Z");
        assert_eq!(pf.tag, "");
        assert_eq!(pf.seq, 0);

        let pf = parse_backup_file_name("quartermaster-2026-12-22T19-40-11Z-pre-migration.dump")
            .unwrap();
        assert_eq!(pf.tag, "pre-migration");
        assert_eq!(pf.seq, 0);

        let pf =
            parse_backup_file_name("quartermaster-2026-12-22T19-40-11Z-pre-x.03.dump").unwrap();
        assert_eq!(pf.tag, "pre-x");
        assert_eq!(pf.seq, 3);
    }

    #[test]
    fn backup_file_name_parse_invalid() {
        for bad in [
            "quartermaster-2026-13-22T19-40-11Z.dump", // month 13
            "quartermaster-2026-12-22T25-40-11Z.dump", // hour 25
            "quartermaster-2026-02-30T19-40-11Z.dump", // Feb 30
            "quartermaster-2026-12-22T19-40-11Z-Bad_Tag.dump",
            "quartermaster-2026-12-22T19-40-11Z-.dump",
            "other-2026-12-22T19-40-11Z.dump",
            "quartermaster-2026-12-22T19-40-11Z.dump.sha256",
            "quartermaster-latest.dump",
            ".quartermaster-2026-12-22T19-40-11Z.dump.tmp",
        ] {
            assert!(parse_backup_file_name(bad).is_none(), "{bad}");
        }
    }

    fn name(day: &str, tag: &str, seq: i64) -> String {
        let mut s = format!("quartermaster-{day}T10-00-00Z");
        if !tag.is_empty() {
            s += &format!("-{tag}");
        }
        if seq > 0 {
            s += &format!(".{seq:02}");
        }
        s + ".dump"
    }

    #[test]
    fn prune_keeps_seven_days_and_four_weeks() {
        // Ten consecutive days of untagged backups: newest 7 days kept by the
        // daily rule; older ones survive only if first in their ISO week
        // while fewer than 4 weeks are kept.
        let mut names: Vec<String> = (1..=10)
            .map(|d| name(&format!("2026-12-{d:02}"), "", 0))
            .collect();
        let pruned = select_backups_to_prune(&names, "");
        // Days 10..=4 kept (7 distinct days). Days 3,2,1: 2026-12-01..03 are
        // ISO week 49; Dec 4 (Thu) is also week 49 and is the first of that
        // week in newest-first order, so week 49 is already seen; days 1-3
        // get pruned unless a week slot remains for an earlier week - they
        // are all week 49, so all three are pruned.
        assert_eq!(pruned.len(), 3, "{pruned:?}");
        names.push(name("2026-12-10", "", 2));
        // keepName forces retention.
        let keep = name("2026-12-01", "", 0);
        let pruned2 = select_backups_to_prune(&names, &keep);
        assert!(!pruned2.contains(&keep));
    }

    #[test]
    fn prune_pre_tags_and_custom_tags() {
        let mut names: Vec<String> = (1..=5)
            .map(|d| name(&format!("2026-12-{d:02}"), "pre-migration", 0))
            .collect();
        names.push(name("2026-11-01", "release-freeze", 0));
        let pruned = select_backups_to_prune(&names, "");
        // Only newest 3 pre- kept; custom tag never pruned.
        assert_eq!(pruned.len(), 2, "{pruned:?}");
        assert!(pruned.iter().all(|p| p.contains("pre-migration")));
    }

    #[test]
    fn wal_names() {
        assert!(valid_wal_file_name("0000000100000000000000AB"));
        assert!(valid_wal_file_name("0000000100000000000000AB.partial"));
        assert!(valid_wal_file_name(
            "0000000100000000000000AB.00000028.backup"
        ));
        assert!(valid_wal_file_name("00000002.history"));
        for bad in [
            "0000000100000000000000ab", // lowercase hex
            "0000000100000000000000A",  // short segment
            "0000000100000000000000AB.gz",
            "00000002.history.gz",
            "foo",
            "0000000100000000000000AB.backup",
            // Go storeWALFileRE does not admit .backup.partial (the spec
            // summary said it did; the Go regex wins).
            "0000000100000000000000AB.00000028.backup.partial",
            "",
        ] {
            assert!(!valid_wal_file_name(bad), "{bad}");
        }
        assert_eq!(
            wal_stored_name("0000000100000000000000AB"),
            "0000000100000000000000AB.gz"
        );
        assert_eq!(
            wal_stored_name("0000000100000000000000AB.partial"),
            "0000000100000000000000AB.partial.gz"
        );
        assert_eq!(wal_stored_name("00000002.history"), "00000002.history");
        assert_eq!(
            wal_stored_name("0000000100000000000000AB.00000028.backup"),
            "0000000100000000000000AB.00000028.backup"
        );
    }

    #[test]
    fn tables_sha256_known_vector() {
        // Expected value computed once from the Go algorithm
        // (ComputeBackupTablesSHA256) for these fixed inputs.
        let mut tables = BTreeMap::new();
        tables.insert(
            "qm_core.tasks".to_string(),
            TableDigest {
                rows: 2,
                sha256: "aa".repeat(32),
            },
        );
        tables.insert(
            "qm_auth.commits".to_string(),
            TableDigest {
                rows: 0,
                sha256: "00".repeat(32),
            },
        );
        assert_eq!(
            compute_tables_sha256(&tables),
            "c1ee3e20d22c9e40a54c17aacc03f1720c783c0230f39a7a4bd6f107f686191a"
        );
    }

    fn sample_manifest() -> ParityManifest {
        let mut tables = BTreeMap::new();
        tables.insert(
            "qm_core.tasks".to_string(),
            TableDigest {
                rows: 3,
                sha256: "ab".repeat(32),
            },
        );
        let tables_sha = compute_tables_sha256(&tables);
        ParityManifest {
            format: "quartermaster-store-backup-parity/v1".to_string(),
            version: 1,
            archive_name: "quartermaster-2026-12-22T19-40-11Z.dump".to_string(),
            archive_sha256: "cd".repeat(32),
            archive_size_bytes: 1234,
            database: "quartermaster".to_string(),
            schemas: vec!["qm_core".to_string(), "qm_auth".to_string()],
            table_count: 1,
            total_rows: 3,
            tables_sha256: tables_sha,
            tables,
            captured_at: "2026-12-22T19:40:11.223422703Z".to_string(),
            ..Default::default()
        }
    }

    #[test]
    fn manifest_validate_accepts_and_rejects() {
        let m = sample_manifest();
        let name = m.archive_name.clone();
        let sha = m.archive_sha256.clone();
        assert!(m.validate(&name, &sha, 1234, "quartermaster").is_ok());

        let mut bad = m.clone();
        bad.tables_sha256 = "ef".repeat(32);
        assert!(bad.validate(&name, &sha, 1234, "quartermaster").is_err());

        let mut bad = m.clone();
        bad.total_rows = 99;
        assert!(bad.validate(&name, &sha, 1234, "quartermaster").is_err());

        let mut bad = m.clone();
        bad.format = "other/v9".to_string();
        assert!(bad.validate(&name, &sha, 1234, "quartermaster").is_err());

        let mut bad = m.clone();
        bad.tables.insert(
            "public.evil".to_string(),
            TableDigest {
                rows: 0,
                sha256: "ab".repeat(32),
            },
        );
        bad.table_count = 2;
        bad.tables_sha256 = compute_tables_sha256(&bad.tables);
        assert!(bad.validate(&name, &sha, 1234, "quartermaster").is_err());

        assert!(m.validate(&name, &sha, 999, "quartermaster").is_err());
        assert!(m
            .validate("other.dump", &sha, 1234, "quartermaster")
            .is_err());
        assert!(m.validate(&name, &sha, 1234, "otherdb").is_err());
    }

    #[test]
    fn manifest_go_json_shape() {
        let m = sample_manifest();
        let s = m.to_go_json();
        assert!(s.starts_with(
            "{\n  \"format\": \"quartermaster-store-backup-parity/v1\",\n  \"version\": 1,"
        ));
        assert!(s.contains("\n  \"tables\": {\n    \"qm_core.tasks\": {\n      \"rows\": 3,"));
        assert!(s.ends_with("}\n"));
        // Round-trips through the strict reader shape.
        let back: ParityManifest = serde_json::from_str(&s).unwrap();
        assert_eq!(back.archive_sha256, m.archive_sha256);
        assert_eq!(back.tables, m.tables);
    }

    #[test]
    fn compare_parity_diffs() {
        let m = sample_manifest();
        let mut snap = ParitySnapshot {
            schemas: vec!["qm_core".to_string(), "qm_auth".to_string()],
            table_count: 1,
            total_rows: 3,
            tables: m.tables.clone(),
            tables_sha256: m.tables_sha256.clone(),
            ..Default::default()
        };
        let diff = compare_backup_parity(&m, &snap);
        assert!(diff.ok, "{}", diff.error_summary());

        snap.tables.insert(
            "qm_core.extra".to_string(),
            TableDigest {
                rows: 1,
                sha256: "ab".repeat(32),
            },
        );
        snap.tables_sha256 = compute_tables_sha256(&snap.tables);
        let diff = compare_backup_parity(&m, &snap);
        assert!(!diff.ok);
        assert_eq!(diff.table_mismatches.len(), 1);
        assert_eq!(diff.table_mismatches[0].missing, "manifest");

        let mut snap2 = ParitySnapshot {
            tables_sha256: m.tables_sha256.clone(),
            ..Default::default()
        };
        let diff = compare_backup_parity(&m, &snap2);
        assert!(!diff.ok);
        assert_eq!(diff.table_mismatches[0].missing, "restored");
        snap2.installation_id = "different".to_string();
        let diff = compare_backup_parity(&m, &snap2);
        assert!(!diff.metadata_mismatches.is_empty());
    }

    #[test]
    fn plain_bytes_matches_go() {
        assert_eq!(plain_bytes(512), "512 bytes");
        assert_eq!(plain_bytes(2048), "2 KB");
        assert_eq!(plain_bytes(16 * 1024 * 1024), "16.0 MB");
        assert_eq!(plain_bytes(3 * 1024 * 1024 * 1024), "3.0 GB");
    }

    #[test]
    fn iso_week_sanity() {
        assert_eq!(iso_week(2026, 12, 22), (2026, 52));
        assert_eq!(iso_week(2027, 1, 1), (2026, 53));
        assert_eq!(iso_week(2026, 1, 1), (2026, 1));
    }
}
