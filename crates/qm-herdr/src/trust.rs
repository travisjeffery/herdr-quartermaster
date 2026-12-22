use std::fs::{self, File, OpenOptions, Permissions};
use std::io::{self, Write};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{SystemTime, UNIX_EPOCH};

use qm_core::clean_posix_path;
use serde_json::Value;

use crate::error::HerdrError;

/// Agent kind identifier for `agy` workers.
pub const AGY_AGENT_KIND: &str = "agy";

/// Top-level JSON array key storing trusted workspace paths in `agy` settings.
pub const AGY_TRUSTED_WORKSPACES_KEY: &str = "trustedWorkspaces";

/// Default path under `$HOME` to the `agy` settings file.
pub const AGY_SETTINGS_REL_PATH: &str = ".gemini/antigravity-cli/settings.json";

/// Optional environment override pointing to the `agy` settings file (primarily
/// for automated tests and isolated invocations).
pub const QM_AGY_SETTINGS_PATH_ENV: &str = "QM_AGY_SETTINGS_PATH";

static TMP_FILE_COUNTER: AtomicU64 = AtomicU64::new(0);

/// Result of seeding an `agy` workspace trust entry during dispatch setup.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum AgyTrustOutcome {
    /// Agent kind was not `agy`; no `agy` settings file was read or modified.
    SkippedNonAgy,
    /// Exact worktree path was already in `trustedWorkspaces`; file left untouched.
    AlreadyTrusted {
        settings_path: PathBuf,
        workspace_path: String,
    },
    /// Added exact worktree path to `trustedWorkspaces` (creating file/list if needed).
    Seeded {
        settings_path: PathBuf,
        workspace_path: String,
    },
}

/// Reports whether `agent_kind` refers to `agy` (case-insensitive, trimmed).
pub fn is_agy_agent_kind(agent_kind: &str) -> bool {
    agent_kind.trim().eq_ignore_ascii_case(AGY_AGENT_KIND)
}

/// Resolves the `agy` settings path: `$QM_AGY_SETTINGS_PATH` when set and
/// non-empty, otherwise `$HOME/.gemini/antigravity-cli/settings.json`.
pub fn resolve_agy_settings_path() -> Result<PathBuf, HerdrError> {
    if let Ok(raw) = std::env::var(QM_AGY_SETTINGS_PATH_ENV) {
        let trimmed = raw.trim();
        if !trimmed.is_empty() {
            return expand_home_path(trimmed);
        }
    }
    let Some(home) = std::env::var_os("HOME").filter(|h| !h.is_empty()) else {
        return Err(HerdrError::AgyTrust {
            path: PathBuf::from(format!("~/{AGY_SETTINGS_REL_PATH}")),
            message: "HOME environment variable is not set".to_string(),
        });
    };
    Ok(PathBuf::from(home).join(AGY_SETTINGS_REL_PATH))
}

fn expand_home_path(raw: &str) -> Result<PathBuf, HerdrError> {
    let trimmed = raw.trim();
    if trimmed == "~" {
        let Some(home) = std::env::var_os("HOME").filter(|h| !h.is_empty()) else {
            return Err(HerdrError::AgyTrust {
                path: PathBuf::from(trimmed),
                message: "HOME environment variable is not set".to_string(),
            });
        };
        return Ok(PathBuf::from(home));
    }
    if let Some(rest) = trimmed.strip_prefix("~/") {
        let Some(home) = std::env::var_os("HOME").filter(|h| !h.is_empty()) else {
            return Err(HerdrError::AgyTrust {
                path: PathBuf::from(trimmed),
                message: "HOME environment variable is not set".to_string(),
            });
        };
        return Ok(PathBuf::from(home).join(rest));
    }
    Ok(PathBuf::from(trimmed))
}

/// Ensures `worktree_path` is trusted for `agy` workers only.
///
/// For any non-`agy` agent kind, returns [`AgyTrustOutcome::SkippedNonAgy`]
/// immediately without resolving, reading, or writing the `agy` settings file.
pub fn ensure_agy_trusted_workspace_for_agent(
    agent_kind: &str,
    worktree_path: &Path,
    settings_path_override: Option<&Path>,
) -> Result<AgyTrustOutcome, HerdrError> {
    if !is_agy_agent_kind(agent_kind) {
        return Ok(AgyTrustOutcome::SkippedNonAgy);
    }
    let settings_path = match settings_path_override {
        Some(path) => path.to_path_buf(),
        None => resolve_agy_settings_path()?,
    };
    ensure_agy_trusted_workspace(&settings_path, worktree_path)
}

/// Ensures the exact absolute path of `worktree_path` appears in the
/// `trustedWorkspaces` array of `settings_path`.
///
/// - Creates parent directories and a minimal valid JSON file if `settings_path`
///   does not exist yet.
/// - No-ops without touching the file if the exact path is already present.
/// - When adding a new entry to an existing file, splices only the new entry
///   so all pre-existing `trustedWorkspaces` entries and unrelated settings
///   content are preserved byte-for-byte.
/// - Validates the resulting JSON before atomically replacing the target file.
/// - Surfaces a clear [`HerdrError::AgyTrust`] naming `settings_path` and the
///   problem on any parse, schema, or I/O failure, leaving the file unmodified.
pub fn ensure_agy_trusted_workspace(
    settings_path: &Path,
    worktree_path: &Path,
) -> Result<AgyTrustOutcome, HerdrError> {
    let exact_path = normalize_exact_abs_path(worktree_path, settings_path)?;
    let target_path = resolve_write_target(settings_path)?;

    let parent = target_path.parent().ok_or_else(|| HerdrError::AgyTrust {
        path: settings_path.to_path_buf(),
        message: "settings path has no parent directory".to_string(),
    })?;

    // Serialize concurrent dispatch updates by locking the parent directory fd
    // on Unix (no stray lock files created in the settings directory).
    let _dir_lock = lock_settings_parent_dir(parent, settings_path)?;

    let existing_bytes = match fs::read(&target_path) {
        Ok(bytes) => Some(bytes),
        Err(err) if err.kind() == io::ErrorKind::NotFound => None,
        Err(err) => {
            return Err(HerdrError::AgyTrust {
                path: settings_path.to_path_buf(),
                message: format!("cannot read settings file: {err}"),
            });
        }
    };

    let Some(bytes) = existing_bytes else {
        let serialized =
            serde_json::to_string(&exact_path).map_err(|err| HerdrError::AgyTrust {
                path: settings_path.to_path_buf(),
                message: format!("cannot serialize workspace path: {err}"),
            })?;
        let created =
            format!("{{\n  \"{AGY_TRUSTED_WORKSPACES_KEY}\": [\n    {serialized}\n  ]\n}}\n");
        validate_updated_json(&created, None, &exact_path, settings_path)?;
        write_file_atomically(&target_path, settings_path, created.as_bytes(), None)?;
        return Ok(AgyTrustOutcome::Seeded {
            settings_path: settings_path.to_path_buf(),
            workspace_path: exact_path,
        });
    };

    let existing_perms = fs::metadata(&target_path).ok().map(|m| m.permissions());
    let raw = String::from_utf8(bytes).map_err(|err| HerdrError::AgyTrust {
        path: settings_path.to_path_buf(),
        message: format!("settings file is not valid UTF-8: {err}"),
    })?;

    let parsed: Value = serde_json::from_str(&raw).map_err(|err| HerdrError::AgyTrust {
        path: settings_path.to_path_buf(),
        message: format!("invalid JSON: {err}"),
    })?;

    let Some(orig_map) = parsed.as_object() else {
        return Err(HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: format!(
                "expected top-level JSON object, found {}",
                json_type_name(&parsed)
            ),
        });
    };

    if let Some(existing_val) = orig_map.get(AGY_TRUSTED_WORKSPACES_KEY) {
        let Some(arr) = existing_val.as_array() else {
            return Err(HerdrError::AgyTrust {
                path: settings_path.to_path_buf(),
                message: format!(
                    "\"{AGY_TRUSTED_WORKSPACES_KEY}\" must be a JSON array, found {}",
                    json_type_name(existing_val)
                ),
            });
        };
        if arr.iter().any(|v| v.as_str() == Some(exact_path.as_str())) {
            return Ok(AgyTrustOutcome::AlreadyTrusted {
                settings_path: settings_path.to_path_buf(),
                workspace_path: exact_path,
            });
        }
    }

    let updated =
        splice_trusted_workspace(&raw, &exact_path).map_err(|msg| HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: msg,
        })?;

    validate_updated_json(&updated, Some(&parsed), &exact_path, settings_path)?;
    write_file_atomically(
        &target_path,
        settings_path,
        updated.as_bytes(),
        existing_perms,
    )?;

    Ok(AgyTrustOutcome::Seeded {
        settings_path: settings_path.to_path_buf(),
        workspace_path: exact_path,
    })
}

fn normalize_exact_abs_path(
    worktree_path: &Path,
    settings_path: &Path,
) -> Result<String, HerdrError> {
    if worktree_path.as_os_str().is_empty() {
        return Err(HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: "worktree path must not be empty".to_string(),
        });
    }
    let abs = if let Ok(canon) = fs::canonicalize(worktree_path) {
        canon
    } else if worktree_path.is_absolute() {
        worktree_path.to_path_buf()
    } else {
        let cwd = std::env::current_dir().map_err(|err| HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: format!("cannot resolve current working directory: {err}"),
        })?;
        cwd.join(worktree_path)
    };
    let clean = clean_posix_path(&abs.to_string_lossy());
    if !clean.starts_with('/') {
        return Err(HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: format!(
                "worktree path {} did not resolve to an absolute path",
                worktree_path.display()
            ),
        });
    }
    Ok(clean)
}

fn resolve_write_target(settings_path: &Path) -> Result<PathBuf, HerdrError> {
    match fs::symlink_metadata(settings_path) {
        Ok(meta) if meta.file_type().is_symlink() => {
            fs::canonicalize(settings_path).map_err(|err| HerdrError::AgyTrust {
                path: settings_path.to_path_buf(),
                message: format!("cannot resolve symlink target: {err}"),
            })
        }
        Ok(meta) if meta.is_dir() => Err(HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: "settings path is a directory, expected a JSON file".to_string(),
        }),
        Ok(_) => Ok(settings_path.to_path_buf()),
        Err(err) if err.kind() == io::ErrorKind::NotFound => Ok(settings_path.to_path_buf()),
        Err(err) => Err(HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: format!("cannot inspect settings file: {err}"),
        }),
    }
}

fn lock_settings_parent_dir(
    parent: &Path,
    settings_path: &Path,
) -> Result<Option<File>, HerdrError> {
    if !parent.as_os_str().is_empty() && !parent.exists() {
        fs::create_dir_all(parent).map_err(|err| HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: format!("cannot create parent directory {}: {err}", parent.display()),
        })?;
    }

    #[cfg(unix)]
    {
        let dir_path = if parent.as_os_str().is_empty() {
            Path::new(".")
        } else {
            parent
        };
        let dir = File::open(dir_path).map_err(|err| HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: format!(
                "cannot open parent directory {} for locking: {err}",
                dir_path.display()
            ),
        })?;
        dir.lock().map_err(|err| HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: format!(
                "cannot acquire directory lock on {}: {err}",
                dir_path.display()
            ),
        })?;
        Ok(Some(dir))
    }

    #[cfg(not(unix))]
    {
        let _ = settings_path;
        Ok(None)
    }
}

fn validate_updated_json(
    updated: &str,
    original: Option<&Value>,
    expected_path: &str,
    settings_path: &Path,
) -> Result<(), HerdrError> {
    let parsed: Value = serde_json::from_str(updated).map_err(|err| HerdrError::AgyTrust {
        path: settings_path.to_path_buf(),
        message: format!("post-edit JSON validation failed: {err}"),
    })?;
    let Some(new_map) = parsed.as_object() else {
        return Err(HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: "post-edit JSON validation failed: root is not an object".to_string(),
        });
    };
    let Some(new_arr) = new_map
        .get(AGY_TRUSTED_WORKSPACES_KEY)
        .and_then(Value::as_array)
    else {
        return Err(HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: format!(
                "post-edit JSON validation failed: \"{AGY_TRUSTED_WORKSPACES_KEY}\" is not an array"
            ),
        });
    };

    if let Some(orig) = original {
        let orig_map = orig
            .as_object()
            .expect("original settings validated as JSON object");
        let expected_key_count =
            orig_map.len() + usize::from(!orig_map.contains_key(AGY_TRUSTED_WORKSPACES_KEY));
        if new_map.len() != expected_key_count {
            return Err(HerdrError::AgyTrust {
                path: settings_path.to_path_buf(),
                message: "post-edit JSON validation failed: top-level key set changed unexpectedly"
                    .to_string(),
            });
        }
        for (k, v) in orig_map {
            if k == AGY_TRUSTED_WORKSPACES_KEY {
                continue;
            }
            if new_map.get(k) != Some(v) {
                return Err(HerdrError::AgyTrust {
                    path: settings_path.to_path_buf(),
                    message: format!(
                        "post-edit JSON validation failed: unrelated key {k:?} changed unexpectedly"
                    ),
                });
            }
        }
        let mut expected_arr = orig_map
            .get(AGY_TRUSTED_WORKSPACES_KEY)
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        expected_arr.push(Value::String(expected_path.to_string()));
        if new_arr != &expected_arr {
            return Err(HerdrError::AgyTrust {
                path: settings_path.to_path_buf(),
                message: format!(
                    "post-edit JSON validation failed: \"{AGY_TRUSTED_WORKSPACES_KEY}\" contents did not match expected list"
                ),
            });
        }
    } else if new_arr != &[Value::String(expected_path.to_string())] {
        return Err(HerdrError::AgyTrust {
            path: settings_path.to_path_buf(),
            message: format!(
                "post-edit JSON validation failed: new \"{AGY_TRUSTED_WORKSPACES_KEY}\" entry mismatch"
            ),
        });
    }

    Ok(())
}

fn write_file_atomically(
    target_path: &Path,
    display_path: &Path,
    bytes: &[u8],
    existing_perms: Option<Permissions>,
) -> Result<(), HerdrError> {
    let parent = target_path
        .parent()
        .filter(|p| !p.as_os_str().is_empty())
        .unwrap_or_else(|| Path::new("."));
    let file_name = target_path
        .file_name()
        .and_then(|s| s.to_str())
        .unwrap_or("settings.json");

    let mut created_tmp: Option<(PathBuf, File)> = None;
    let pid = std::process::id();
    for attempt in 0..16 {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let seq = TMP_FILE_COUNTER.fetch_add(1, Ordering::Relaxed);
        let tmp_path = parent.join(format!(".{file_name}.qm-tmp-{pid}-{nanos}-{seq}-{attempt}"));

        let mut opts = OpenOptions::new();
        opts.write(true).create_new(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::{OpenOptionsExt, PermissionsExt};
            let mode = existing_perms
                .as_ref()
                .map(|p| p.mode() & 0o7777)
                .unwrap_or(0o600);
            opts.mode(mode);
        }

        match opts.open(&tmp_path) {
            Ok(file) => {
                created_tmp = Some((tmp_path, file));
                break;
            }
            Err(err) if err.kind() == io::ErrorKind::AlreadyExists => continue,
            Err(err) => {
                return Err(HerdrError::AgyTrust {
                    path: display_path.to_path_buf(),
                    message: format!("cannot create temporary file {}: {err}", tmp_path.display()),
                });
            }
        }
    }

    let (tmp_path, mut tmp_file) = created_tmp.ok_or_else(|| HerdrError::AgyTrust {
        path: display_path.to_path_buf(),
        message: "cannot allocate unique temporary file for atomic replace".to_string(),
    })?;

    let write_res = (|| -> io::Result<()> {
        tmp_file.write_all(bytes)?;
        tmp_file.sync_all()?;
        Ok(())
    })();
    drop(tmp_file);

    if let Err(err) = write_res {
        let _ = fs::remove_file(&tmp_path);
        return Err(HerdrError::AgyTrust {
            path: display_path.to_path_buf(),
            message: format!("cannot write temporary settings file: {err}"),
        });
    }

    if let Some(perms) = existing_perms {
        if let Err(err) = fs::set_permissions(&tmp_path, perms) {
            let _ = fs::remove_file(&tmp_path);
            return Err(HerdrError::AgyTrust {
                path: display_path.to_path_buf(),
                message: format!("cannot preserve settings file permissions: {err}"),
            });
        }
    }

    if let Err(err) = fs::rename(&tmp_path, target_path) {
        let _ = fs::remove_file(&tmp_path);
        return Err(HerdrError::AgyTrust {
            path: display_path.to_path_buf(),
            message: format!("cannot atomically replace settings file: {err}"),
        });
    }

    Ok(())
}

fn json_type_name(val: &Value) -> &'static str {
    match val {
        Value::Null => "null",
        Value::Bool(_) => "boolean",
        Value::Number(_) => "number",
        Value::String(_) => "string",
        Value::Array(_) => "array",
        Value::Object(_) => "object",
    }
}

/// Surgically inserts `exact_path` into `trustedWorkspaces` in a validated JSON
/// object string without altering a single byte of any pre-existing entry or
/// unrelated setting.
fn splice_trusted_workspace(raw: &str, exact_path: &str) -> Result<String, String> {
    let serialized =
        serde_json::to_string(exact_path).map_err(|e| format!("cannot serialize path: {e}"))?;

    let mut scanner = JsonScanner::new(raw);
    scanner.skip_ws();
    let obj_open = scanner.expect_byte(b'{')?;
    scanner.skip_ws();

    let mut trusted_member: Option<ObjectMember> = None;
    let mut last_member: Option<ObjectMember> = None;

    let obj_close = if scanner.peek() == Some(b'}') {
        scanner.expect_byte(b'}')?
    } else {
        loop {
            scanner.skip_ws();
            let key_span = scanner.scan_string()?;
            let decoded_key: String = serde_json::from_str(&raw[key_span.0..key_span.1])
                .map_err(|e| format!("invalid JSON key string: {e}"))?;
            scanner.skip_ws();
            let colon_pos = scanner.expect_byte(b':')?;
            let val_span = scanner.skip_value()?;

            let member = ObjectMember {
                key_span,
                colon_pos,
                val_span,
            };
            if decoded_key == AGY_TRUSTED_WORKSPACES_KEY {
                trusted_member = Some(member);
            }
            last_member = Some(member);

            scanner.skip_ws();
            match scanner.peek() {
                Some(b',') => {
                    scanner.pos += 1;
                }
                Some(b'}') => {
                    break scanner.expect_byte(b'}')?;
                }
                _ => return Err("expected ',' or '}' in top-level JSON object".to_string()),
            }
        }
    };

    if let Some(member) = trusted_member {
        return splice_into_existing_array(raw, obj_open, obj_close, member, &serialized);
    }

    // `trustedWorkspaces` key is absent: add it cleanly to the root object.
    let Some(last) = last_member else {
        // Empty root object `{}` (preserve leading/trailing whitespace outside braces).
        let nl = detect_newline(raw);
        let mut out = String::with_capacity(raw.len() + serialized.len() + 64);
        out.push_str(&raw[..=obj_open]);
        out.push_str(&format!(
            "{nl}  \"{AGY_TRUSTED_WORKSPACES_KEY}\": [{nl}    {serialized}{nl}  ]{nl}"
        ));
        out.push_str(&raw[obj_close..]);
        return Ok(out);
    };

    let insertion = if let Some((nl, key_indent)) =
        multiline_indent_between(raw, obj_open, last.key_span.0)
    {
        let indent_unit = if key_indent.is_empty() {
            "  "
        } else {
            key_indent
        };
        let elem_indent = format!("{key_indent}{indent_unit}");
        format!(
            ",{nl}{key_indent}\"{AGY_TRUSTED_WORKSPACES_KEY}\": [{nl}{elem_indent}{serialized}{nl}{key_indent}]"
        )
    } else {
        let sp = if raw[last.colon_pos + 1..last.val_span.0].contains(' ') {
            " "
        } else {
            ""
        };
        format!(",{sp}\"{AGY_TRUSTED_WORKSPACES_KEY}\":{sp}[{serialized}]")
    };

    let mut out = String::with_capacity(raw.len() + insertion.len());
    out.push_str(&raw[..last.val_span.1]);
    out.push_str(&insertion);
    out.push_str(&raw[last.val_span.1..]);
    Ok(out)
}

fn splice_into_existing_array(
    raw: &str,
    obj_open: usize,
    obj_close: usize,
    member: ObjectMember,
    serialized: &str,
) -> Result<String, String> {
    let (arr_start, arr_end) = member.val_span;
    let mut scanner = JsonScanner::new_at(raw, arr_start);
    let arr_open = scanner.expect_byte(b'[')?;
    scanner.skip_ws();

    let mut elems: Vec<(usize, usize)> = Vec::new();
    let mut commas: Vec<usize> = Vec::new();

    let arr_close = if scanner.peek() == Some(b']') {
        scanner.expect_byte(b']')?
    } else {
        loop {
            let span = scanner.skip_value()?;
            elems.push(span);
            scanner.skip_ws();
            match scanner.peek() {
                Some(b',') => {
                    commas.push(scanner.pos);
                    scanner.pos += 1;
                }
                Some(b']') => {
                    break scanner.expect_byte(b']')?;
                }
                _ => return Err("expected ',' or ']' in trustedWorkspaces array".to_string()),
            }
        }
    };

    if arr_close + 1 != arr_end {
        return Err("internal array span mismatch for trustedWorkspaces".to_string());
    }

    if let Some(&(last_start, last_end)) = elems.last() {
        let insertion =
            if let Some((nl, elem_indent)) = multiline_indent_between(raw, arr_open, last_start) {
                format!(",{nl}{elem_indent}{serialized}")
            } else {
                let sep = if let Some(&last_comma) = commas.last() {
                    let between = &raw[last_comma + 1..last_start];
                    if between.bytes().all(|b| b == b' ' || b == b'\t') {
                        between
                    } else {
                        " "
                    }
                } else if raw[member.colon_pos + 1..arr_start].contains(' ') {
                    " "
                } else {
                    ""
                };
                format!(",{sep}{serialized}")
            };

        let mut out = String::with_capacity(raw.len() + insertion.len());
        out.push_str(&raw[..last_end]);
        out.push_str(&insertion);
        out.push_str(&raw[last_end..]);
        return Ok(out);
    }

    // Empty `trustedWorkspaces` array (`[]` or `[\n  ]`).
    let interior = if raw[obj_open..obj_close].contains('\n') {
        let nl = detect_newline(raw);
        let key_indent = line_leading_indent(raw, member.key_span.0);
        let indent_unit = if key_indent.is_empty() {
            "  "
        } else {
            key_indent
        };
        let elem_indent = format!("{key_indent}{indent_unit}");
        format!("{nl}{elem_indent}{serialized}{nl}{key_indent}")
    } else {
        serialized.to_string()
    };

    let mut out = String::with_capacity(raw.len() + interior.len());
    out.push_str(&raw[..=arr_open]);
    out.push_str(&interior);
    out.push_str(&raw[arr_close..]);
    Ok(out)
}

#[derive(Debug, Clone, Copy)]
struct ObjectMember {
    key_span: (usize, usize),
    colon_pos: usize,
    val_span: (usize, usize),
}

fn detect_newline(raw: &str) -> &'static str {
    if raw.contains("\r\n") {
        "\r\n"
    } else {
        "\n"
    }
}

/// If `target_pos` starts on its own line (only spaces/tabs since the last `\n`)
/// and there is at least one `\n` between `container_open` and `target_pos`,
/// returns `(newline, indentation_slice)`.
fn multiline_indent_between(
    raw: &str,
    container_open: usize,
    target_pos: usize,
) -> Option<(&'static str, &str)> {
    let slice = &raw[container_open..target_pos];
    let rel_nl = slice.rfind('\n')?;
    let nl_idx = container_open + rel_nl;
    let line_prefix = &raw[nl_idx + 1..target_pos];
    if !line_prefix.bytes().all(|b| b == b' ' || b == b'\t') {
        return None;
    }
    let nl = if nl_idx > 0 && raw.as_bytes()[nl_idx - 1] == b'\r' {
        "\r\n"
    } else {
        "\n"
    };
    Some((nl, line_prefix))
}

fn line_leading_indent(raw: &str, pos: usize) -> &str {
    let line_start = raw[..pos].rfind('\n').map(|i| i + 1).unwrap_or(0);
    let prefix = &raw[line_start..pos];
    let ws_len = prefix
        .bytes()
        .take_while(|&b| b == b' ' || b == b'\t')
        .count();
    &prefix[..ws_len]
}

struct JsonScanner<'a> {
    bytes: &'a [u8],
    pos: usize,
}

impl<'a> JsonScanner<'a> {
    fn new(src: &'a str) -> Self {
        Self {
            bytes: src.as_bytes(),
            pos: 0,
        }
    }

    fn new_at(src: &'a str, pos: usize) -> Self {
        Self {
            bytes: src.as_bytes(),
            pos,
        }
    }

    fn peek(&self) -> Option<u8> {
        self.bytes.get(self.pos).copied()
    }

    fn skip_ws(&mut self) {
        while matches!(self.peek(), Some(b' ' | b'\t' | b'\n' | b'\r')) {
            self.pos += 1;
        }
    }

    fn expect_byte(&mut self, expected: u8) -> Result<usize, String> {
        match self.peek() {
            Some(b) if b == expected => {
                let idx = self.pos;
                self.pos += 1;
                Ok(idx)
            }
            other => Err(format!(
                "expected '{}' at byte {}, found {:?}",
                expected as char,
                self.pos,
                other.map(|b| b as char)
            )),
        }
    }

    fn scan_string(&mut self) -> Result<(usize, usize), String> {
        let start = self.expect_byte(b'"')?;
        while self.pos < self.bytes.len() {
            match self.bytes[self.pos] {
                b'\\' => {
                    self.pos += 2;
                }
                b'"' => {
                    self.pos += 1;
                    return Ok((start, self.pos));
                }
                _ => {
                    self.pos += 1;
                }
            }
        }
        Err("unterminated JSON string".to_string())
    }

    fn skip_value(&mut self) -> Result<(usize, usize), String> {
        self.skip_ws();
        let start = self.pos;
        match self.peek() {
            Some(b'"') => self.scan_string(),
            Some(b'{') => self.skip_object(),
            Some(b'[') => self.skip_array(),
            Some(_) => {
                while let Some(b) = self.peek() {
                    if matches!(b, b' ' | b'\t' | b'\n' | b'\r' | b',' | b']' | b'}') {
                        break;
                    }
                    self.pos += 1;
                }
                Ok((start, self.pos))
            }
            None => Err("unexpected end of JSON value".to_string()),
        }
    }

    fn skip_object(&mut self) -> Result<(usize, usize), String> {
        let start = self.expect_byte(b'{')?;
        self.skip_ws();
        if self.peek() == Some(b'}') {
            self.pos += 1;
            return Ok((start, self.pos));
        }
        loop {
            self.skip_ws();
            self.scan_string()?;
            self.skip_ws();
            self.expect_byte(b':')?;
            self.skip_value()?;
            self.skip_ws();
            match self.peek() {
                Some(b',') => {
                    self.pos += 1;
                }
                Some(b'}') => {
                    self.pos += 1;
                    return Ok((start, self.pos));
                }
                _ => return Err("expected ',' or '}' in nested JSON object".to_string()),
            }
        }
    }

    fn skip_array(&mut self) -> Result<(usize, usize), String> {
        let start = self.expect_byte(b'[')?;
        self.skip_ws();
        if self.peek() == Some(b']') {
            self.pos += 1;
            return Ok((start, self.pos));
        }
        loop {
            self.skip_value()?;
            self.skip_ws();
            match self.peek() {
                Some(b',') => {
                    self.pos += 1;
                }
                Some(b']') => {
                    self.pos += 1;
                    return Ok((start, self.pos));
                }
                _ => return Err("expected ',' or ']' in nested JSON array".to_string()),
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn make_temp_dir(tag: &str) -> PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let seq = TMP_FILE_COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "qm-agy-trust-{tag}-{}-{nanos}-{seq}",
            std::process::id()
        ));
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn first_seed_creates_missing_parent_dir_and_settings_file() {
        let tmp = make_temp_dir("first-seed");
        let settings = tmp.join("nested/.gemini/antigravity-cli/settings.json");
        let worktree = tmp.join("worktrees/repo/task-branch");
        fs::create_dir_all(&worktree).unwrap();
        let canon = fs::canonicalize(&worktree).unwrap();
        let expected_path = clean_posix_path(&canon.to_string_lossy());

        assert!(!settings.exists());
        let outcome =
            ensure_agy_trusted_workspace_for_agent("agy", &worktree, Some(&settings)).unwrap();
        assert_eq!(
            outcome,
            AgyTrustOutcome::Seeded {
                settings_path: settings.clone(),
                workspace_path: expected_path.clone(),
            }
        );

        let raw = fs::read_to_string(&settings).unwrap();
        let parsed: Value = serde_json::from_str(&raw).unwrap();
        assert_eq!(
            parsed,
            serde_json::json!({
                "trustedWorkspaces": [expected_path]
            })
        );

        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = fs::metadata(&settings).unwrap().permissions().mode() & 0o777;
            assert_eq!(mode, 0o600, "newly created settings.json should be 0600");
        }

        let _ = fs::remove_dir_all(&tmp);
    }

    #[test]
    fn preserves_unrelated_settings_and_existing_entries_byte_for_byte_and_is_idempotent() {
        let tmp = make_temp_dir("preserve-bytes");
        let settings = tmp.join("settings.json");
        let worktree = tmp.join("worktrees/repo/t-new-wt");
        fs::create_dir_all(&worktree).unwrap();
        let expected_path =
            clean_posix_path(&fs::canonicalize(&worktree).unwrap().to_string_lossy());

        // Deliberately non-alphabetical keys, compact nested array, non-normalized
        // float, nested `trustedWorkspaces` inside another object, and NO trailing newline
        // (matching real settings.json formatting).
        let original = concat!(
            "{\n",
            "  \"zetaFlag\": true,\n",
            "  \"alphaNum\": 1.00,\n",
            "  \"compactList\": [1, 2, 3],\n",
            "  \"nested\": {\n",
            "    \"trustedWorkspaces\": [\"/unrelated/nested\"],\n",
            "    \"b\": \"keep\\/escaped\",\n",
            "    \"a\": 42\n",
            "  },\n",
            "  \"trustedWorkspaces\": [\n",
            "    \"/home/tj/Work\",\n",
            "    \"/data/worktrees/herdr-quartermaster/existing-one\"\n",
            "  ],\n",
            "  \"tailKey\": \"untouched\"\n",
            "}"
        );
        fs::write(&settings, original).unwrap();
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            fs::set_permissions(&settings, fs::Permissions::from_mode(0o600)).unwrap();
        }

        let first = ensure_agy_trusted_workspace(&settings, &worktree).unwrap();
        assert_eq!(
            first,
            AgyTrustOutcome::Seeded {
                settings_path: settings.clone(),
                workspace_path: expected_path.clone(),
            }
        );

        let after_first = fs::read_to_string(&settings).unwrap();
        let expected_text = original.replacen(
            "    \"/data/worktrees/herdr-quartermaster/existing-one\"\n",
            &format!(
                "    \"/data/worktrees/herdr-quartermaster/existing-one\",\n    \"{expected_path}\"\n"
            ),
            1,
        );
        assert_eq!(
            after_first, expected_text,
            "every byte outside the single added entry must be preserved verbatim"
        );

        // Verify valid JSON and exact parsed semantics.
        let parsed: Value = serde_json::from_str(&after_first).unwrap();
        assert_eq!(
            parsed["trustedWorkspaces"],
            serde_json::json!([
                "/home/tj/Work",
                "/data/worktrees/herdr-quartermaster/existing-one",
                expected_path
            ])
        );
        assert_eq!(
            parsed["nested"]["trustedWorkspaces"],
            serde_json::json!(["/unrelated/nested"])
        );

        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = fs::metadata(&settings).unwrap().permissions().mode() & 0o777;
            assert_eq!(mode, 0o600, "existing permissions must be preserved");
        }

        // Re-seeding the exact same worktree is idempotent: no duplicate, no write.
        let mtime_before = fs::metadata(&settings).unwrap().modified().unwrap();
        let second = ensure_agy_trusted_workspace(&settings, &worktree).unwrap();
        assert_eq!(
            second,
            AgyTrustOutcome::AlreadyTrusted {
                settings_path: settings.clone(),
                workspace_path: expected_path,
            }
        );
        assert_eq!(fs::read_to_string(&settings).unwrap(), after_first);
        assert_eq!(
            fs::metadata(&settings).unwrap().modified().unwrap(),
            mtime_before,
            "idempotent re-seed must not rewrite the file"
        );

        let _ = fs::remove_dir_all(&tmp);
    }

    #[test]
    fn adds_trusted_workspaces_to_existing_settings_without_key_preserving_content() {
        let tmp = make_temp_dir("add-missing-key");
        let settings = tmp.join("settings.json");
        let worktree = tmp.join("wt");
        fs::create_dir_all(&worktree).unwrap();
        let expected_path =
            clean_posix_path(&fs::canonicalize(&worktree).unwrap().to_string_lossy());

        let original = "{\n  \"zModel\": \"custom\",\n  \"aNested\": { \"trustedWorkspaces\": [\"/keep\"] }\n}\n";
        fs::write(&settings, original).unwrap();

        let outcome = ensure_agy_trusted_workspace(&settings, &worktree).unwrap();
        assert!(matches!(outcome, AgyTrustOutcome::Seeded { .. }));

        let updated = fs::read_to_string(&settings).unwrap();
        let expected = format!(
            "{{\n  \"zModel\": \"custom\",\n  \"aNested\": {{ \"trustedWorkspaces\": [\"/keep\"] }},\n  \"trustedWorkspaces\": [\n    \"{expected_path}\"\n  ]\n}}\n"
        );
        assert_eq!(updated, expected);

        let _ = fs::remove_dir_all(&tmp);
    }

    #[test]
    fn handles_empty_array_empty_object_single_line_and_crlf_formats() {
        let tmp = make_temp_dir("formats");
        let worktree = tmp.join("wt");
        fs::create_dir_all(&worktree).unwrap();
        let expected_path =
            clean_posix_path(&fs::canonicalize(&worktree).unwrap().to_string_lossy());

        // 1. Empty array in multiline object.
        let s1 = tmp.join("empty-arr.json");
        fs::write(
            &s1,
            "{\n  \"model\": \"x\",\n  \"trustedWorkspaces\": []\n}\n",
        )
        .unwrap();
        ensure_agy_trusted_workspace(&s1, &worktree).unwrap();
        assert_eq!(
            fs::read_to_string(&s1).unwrap(),
            format!(
                "{{\n  \"model\": \"x\",\n  \"trustedWorkspaces\": [\n    \"{expected_path}\"\n  ]\n}}\n"
            )
        );

        // 2. Empty object `{}`.
        let s2 = tmp.join("empty-obj.json");
        fs::write(&s2, "{}").unwrap();
        ensure_agy_trusted_workspace(&s2, &worktree).unwrap();
        assert_eq!(
            fs::read_to_string(&s2).unwrap(),
            format!("{{\n  \"trustedWorkspaces\": [\n    \"{expected_path}\"\n  ]\n}}")
        );

        // 3. Single-line compact JSON with existing array.
        let s3 = tmp.join("compact.json");
        fs::write(&s3, r#"{"b":1,"trustedWorkspaces":["/first"],"a":2}"#).unwrap();
        ensure_agy_trusted_workspace(&s3, &worktree).unwrap();
        assert_eq!(
            fs::read_to_string(&s3).unwrap(),
            format!(r#"{{"b":1,"trustedWorkspaces":["/first","{expected_path}"],"a":2}}"#)
        );

        // 4. CRLF multiline JSON with tab indentation.
        let s4 = tmp.join("crlf.json");
        fs::write(
            &s4,
            "{\r\n\t\"z\": 1,\r\n\t\"trustedWorkspaces\": [\r\n\t\t\"/existing\"\r\n\t]\r\n}\r\n",
        )
        .unwrap();
        ensure_agy_trusted_workspace(&s4, &worktree).unwrap();
        assert_eq!(
            fs::read_to_string(&s4).unwrap(),
            format!(
                "{{\r\n\t\"z\": 1,\r\n\t\"trustedWorkspaces\": [\r\n\t\t\"/existing\",\r\n\t\t\"{expected_path}\"\r\n\t]\r\n}}\r\n"
            )
        );

        let _ = fs::remove_dir_all(&tmp);
    }

    #[test]
    fn non_agy_agent_kinds_write_nothing_and_ignore_unparseable_settings() {
        let tmp = make_temp_dir("non-agy");
        let missing_settings = tmp.join("nonexistent-dir/settings.json");
        let broken_settings = tmp.join("broken.json");
        fs::write(&broken_settings, "{not valid json").unwrap();
        let worktree = tmp.join("wt");
        fs::create_dir_all(&worktree).unwrap();

        for kind in ["claude", "codex", "pi", "muse"] {
            let r1 =
                ensure_agy_trusted_workspace_for_agent(kind, &worktree, Some(&missing_settings))
                    .unwrap();
            assert_eq!(r1, AgyTrustOutcome::SkippedNonAgy);
            assert!(
                !missing_settings.exists() && !missing_settings.parent().unwrap().exists(),
                "non-agy kind {kind} must not create settings file or directory"
            );

            let r2 =
                ensure_agy_trusted_workspace_for_agent(kind, &worktree, Some(&broken_settings))
                    .unwrap();
            assert_eq!(r2, AgyTrustOutcome::SkippedNonAgy);
            assert_eq!(
                fs::read_to_string(&broken_settings).unwrap(),
                "{not valid json"
            );
        }

        let _ = fs::remove_dir_all(&tmp);
    }

    #[test]
    fn unparseable_and_invalid_schema_settings_fail_clearly_without_modifying_file() {
        let tmp = make_temp_dir("errors");
        let worktree = tmp.join("wt");
        fs::create_dir_all(&worktree).unwrap();

        let cases: &[(&str, &[u8], &str)] = &[
            ("bad-json.json", b"{ \"model\": ", "invalid JSON"),
            ("empty.json", b"", "invalid JSON"),
            ("bad-utf8.json", &[0xff, 0xfe, 0x00], "not valid UTF-8"),
            (
                "array-root.json",
                b"[\"/a\"]",
                "expected top-level JSON object",
            ),
            (
                "wrong-list-type.json",
                b"{\"trustedWorkspaces\": \"/not-an-array\"}",
                "\"trustedWorkspaces\" must be a JSON array",
            ),
        ];

        for (name, content, expected_err) in cases {
            let path = tmp.join(name);
            fs::write(&path, content).unwrap();

            let err = ensure_agy_trusted_workspace(&path, &worktree).unwrap_err();
            let msg = err.to_string();
            assert!(
                msg.contains(&path.display().to_string()),
                "{name}: error must name settings file path, got: {msg}"
            );
            assert!(
                msg.contains(expected_err),
                "{name}: error must describe problem {expected_err:?}, got: {msg}"
            );
            assert_eq!(
                fs::read(&path).unwrap(),
                *content,
                "{name}: failed seed must leave file unmodified"
            );
        }

        // Ensure no temporary files were left behind in `tmp`.
        let leftover: Vec<_> = fs::read_dir(&tmp)
            .unwrap()
            .filter_map(|e| e.ok())
            .filter(|e| e.file_name().to_string_lossy().contains(".qm-tmp-"))
            .collect();
        assert!(
            leftover.is_empty(),
            "no temp files should remain: {leftover:?}"
        );

        let _ = fs::remove_dir_all(&tmp);
    }

    #[test]
    fn json_escapes_special_characters_in_workspace_path() {
        let tmp = make_temp_dir("special-chars");
        let settings = tmp.join("settings.json");
        let worktree = tmp.join("dir with spaces & \"quotes\"");
        fs::create_dir_all(&worktree).unwrap();
        let expected_path =
            clean_posix_path(&fs::canonicalize(&worktree).unwrap().to_string_lossy());

        ensure_agy_trusted_workspace(&settings, &worktree).unwrap();
        let parsed: Value = serde_json::from_str(&fs::read_to_string(&settings).unwrap()).unwrap();
        assert_eq!(
            parsed["trustedWorkspaces"],
            serde_json::json!([expected_path])
        );

        // Second call is idempotent even with escaped characters.
        let second = ensure_agy_trusted_workspace(&settings, &worktree).unwrap();
        assert!(matches!(second, AgyTrustOutcome::AlreadyTrusted { .. }));

        let _ = fs::remove_dir_all(&tmp);
    }
}
