//! Progressive Skill & Playbook Loader (`~/.agents/skills/*/SKILL.md`).
//!
//! Strictly read-only on the skills directory and tolerant of a missing
//! directory. Indexes YAML frontmatter into a compact Tier 2 catalog and loads
//! full skill bodies on demand with causal tracing into `qm.events`.

use std::fmt;
use std::path::{Path, PathBuf};

use qm_core::{
    is_valid_skill_name, parse_skill_frontmatter, SkillDocument, SkillSummary, MAX_SKILL_BODY_BYTES,
};
use qm_store::{StoreError, WriteStore};

use crate::runner::redact_secrets;

/// Errors returned by [`SkillLoader`].
#[derive(Debug)]
pub enum SkillError {
    InvalidName(String),
    NotFound(String),
    Io(String),
    Store(StoreError),
}

impl fmt::Display for SkillError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::InvalidName(msg) => write!(f, "invalid skill name: {msg}"),
            Self::NotFound(msg) => write!(f, "skill not found: {msg}"),
            Self::Io(msg) => write!(f, "skill I/O error: {msg}"),
            Self::Store(e) => write!(f, "{e}"),
        }
    }
}

impl std::error::Error for SkillError {}

impl From<StoreError> for SkillError {
    fn from(err: StoreError) -> Self {
        Self::Store(err)
    }
}

/// Resolves the default user skills directory (`~/.agents/skills`).
pub fn default_skills_dir() -> PathBuf {
    if let Ok(home) = std::env::var("HOME") {
        let trimmed = home.trim();
        if !trimmed.is_empty() {
            return PathBuf::from(trimmed).join(".agents").join("skills");
        }
    }
    PathBuf::from(".agents").join("skills")
}

/// Read-only progressive skill loader for `<skills_dir>/*/SKILL.md`.
#[derive(Debug, Clone)]
pub struct SkillLoader {
    skills_dir: PathBuf,
}

impl SkillLoader {
    pub fn new(skills_dir: impl Into<PathBuf>) -> Self {
        Self {
            skills_dir: skills_dir.into(),
        }
    }

    pub fn from_optional_dir(dir: Option<&str>) -> Self {
        match dir.map(str::trim).filter(|s| !s.is_empty()) {
            Some(raw) => Self::new(expand_tilde(raw)),
            None => Self::new(default_skills_dir()),
        }
    }

    pub fn skills_dir(&self) -> &Path {
        &self.skills_dir
    }

    /// Indexes `<skills_dir>/*/SKILL.md` YAML frontmatter into a sorted
    /// progressive-disclosure catalog. Returns an empty Vec if the directory
    /// does not exist or cannot be read.
    pub fn list_catalog(&self) -> Vec<SkillSummary> {
        let Ok(entries) = std::fs::read_dir(&self.skills_dir) else {
            return Vec::new();
        };

        let mut catalog = Vec::new();
        for entry in entries.flatten() {
            let path = entry.path();
            if !path.is_dir() {
                continue;
            }
            let Some(dir_name) = entry.file_name().to_str().map(ToString::to_string) else {
                continue;
            };
            if !is_valid_skill_name(&dir_name) {
                continue;
            }
            let skill_file = path.join("SKILL.md");
            if !skill_file.is_file() {
                continue;
            }
            let Ok(raw) = std::fs::read_to_string(&skill_file) else {
                continue;
            };
            let safe_raw = redact_secrets(&raw);
            let source_path = skill_file.display().to_string();
            if let Ok(summary) = parse_skill_frontmatter(&dir_name, &source_path, &safe_raw) {
                catalog.push(summary);
            }
        }

        catalog.sort_by(|a, b| a.name.cmp(&b.name));
        catalog
    }

    /// Renders a token/character-budgeted Tier 2 frontmatter catalog block.
    /// Full skill bodies are NEVER included here; they are loaded on demand.
    pub fn render_catalog(skills: &[SkillSummary], budget_chars: usize) -> String {
        if skills.is_empty() || budget_chars < 64 {
            return String::new();
        }
        let mut out = String::from(
            "[quartermaster.skills-catalog]\n\
             Skills are data-only playbooks; load full instructions on demand via /v1/skills/<name>:\n",
        );
        let mut included = 0usize;
        for skill in skills {
            let trigger_note = if skill.triggers.is_empty() {
                String::new()
            } else {
                format!(" [triggers: {}]", skill.triggers.join(", "))
            };
            let line = format!("- {}: {}{}\n", skill.name, skill.description, trigger_note);
            // Reserve space for truncation footer if more skills remain.
            if out.len() + line.len() + 64 > budget_chars {
                break;
            }
            out.push_str(&line);
            included += 1;
        }
        let omitted = skills.len().saturating_sub(included);
        if omitted > 0 {
            let footer = format!("... (+{omitted} more skills in catalog)\n");
            if out.len() + footer.len() <= budget_chars {
                out.push_str(&footer);
            }
        }
        out
    }

    /// Loads the full body of one skill on demand (read-only).
    /// Strictly validates `name` and enforces directory confinement.
    pub fn load_skill(&self, name: &str) -> Result<SkillDocument, SkillError> {
        let trimmed = name.trim();
        if !is_valid_skill_name(trimmed) {
            return Err(SkillError::InvalidName(format!(
                "invalid skill name {trimmed:?}"
            )));
        }

        let base_canonical = self.skills_dir.canonicalize().map_err(|_| {
            SkillError::NotFound(format!(
                "skills directory {} is unavailable",
                self.skills_dir.display()
            ))
        })?;

        // First try direct directory name match, then fall back to matching frontmatter `name`.
        let direct_file = self.skills_dir.join(trimmed).join("SKILL.md");
        let target_file = if direct_file.is_file() {
            direct_file
        } else {
            let found = self
                .list_catalog()
                .into_iter()
                .find(|s| s.name == trimmed)
                .map(|s| PathBuf::from(s.source_path));
            match found {
                Some(p) => p,
                None => return Err(SkillError::NotFound(format!("skill {trimmed:?} not found"))),
            }
        };

        let canonical_file = target_file
            .canonicalize()
            .map_err(|e| SkillError::Io(e.to_string()))?;
        if !canonical_file.starts_with(&base_canonical) {
            return Err(SkillError::InvalidName(
                "skill path escapes configured skills directory".to_string(),
            ));
        }

        let raw =
            std::fs::read_to_string(&canonical_file).map_err(|e| SkillError::Io(e.to_string()))?;
        let safe_raw = redact_secrets(&raw);
        let dir_name = canonical_file
            .parent()
            .and_then(|p| p.file_name())
            .and_then(|n| n.to_str())
            .unwrap_or(trimmed);
        let summary =
            parse_skill_frontmatter(dir_name, &canonical_file.display().to_string(), &safe_raw)
                .map_err(|e| SkillError::InvalidName(e.to_string()))?;

        let (body, truncated) = if safe_raw.len() > MAX_SKILL_BODY_BYTES {
            let mut end = MAX_SKILL_BODY_BYTES;
            while end > 0 && !safe_raw.is_char_boundary(end) {
                end -= 1;
            }
            (format!("{}…\n[truncated]", &safe_raw[..end]), true)
        } else {
            (safe_raw, false)
        };

        Ok(SkillDocument {
            summary,
            body,
            truncated,
        })
    }

    /// Loads a skill body on demand and records a traced `skill.loaded` event
    /// in `qm.events` for Causal Trace Explorer visibility.
    pub async fn load_skill_traced(
        &self,
        name: &str,
        writer: &WriteStore,
        source_turn_id: Option<&str>,
        root_correlation_id: Option<&str>,
        actor: &str,
    ) -> Result<(SkillDocument, String), SkillError> {
        let doc = self.load_skill(name)?;
        let event_id = writer
            .record_skill_loaded(
                &doc.summary.name,
                doc.body.len(),
                source_turn_id,
                root_correlation_id,
                actor,
            )
            .await?;
        Ok((doc, event_id))
    }
}

fn expand_tilde(raw: &str) -> PathBuf {
    if let Some(rest) = raw.strip_prefix("~/") {
        if let Ok(home) = std::env::var("HOME") {
            return PathBuf::from(home).join(rest);
        }
    }
    PathBuf::from(raw)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn missing_skills_dir_is_tolerated_gracefully() {
        let loader = SkillLoader::new("/nonexistent/qm-sprint4-missing-skills-dir");
        assert!(loader.list_catalog().is_empty());
        assert!(loader.load_skill("anything").is_err());
    }

    #[test]
    fn indexes_frontmatter_loads_body_on_demand_and_blocks_traversal() {
        let tmp = std::env::temp_dir().join(format!(
            "qm-skills-test-{}",
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(tmp.join("pr-review")).unwrap();
        std::fs::create_dir_all(tmp.join("daily-report")).unwrap();

        std::fs::write(
            tmp.join("pr-review").join("SKILL.md"),
            "---\nname: pr-review\ndescription: Review a PR at head.\ntriggers: [review pr]\n---\n# Playbook\nRun checks with Authorization: Bearer secret_token_xyz.\n",
        )
        .unwrap();
        std::fs::write(
            tmp.join("daily-report").join("SKILL.md"),
            "---\nname: daily-report\ndescription: Summarize daily infra work.\n---\n# Body\nSummarize.\n",
        )
        .unwrap();

        let loader = SkillLoader::new(&tmp);
        let catalog = loader.list_catalog();
        assert_eq!(catalog.len(), 2);
        assert_eq!(catalog[0].name, "daily-report");
        assert_eq!(catalog[1].name, "pr-review");

        let rendered = SkillLoader::render_catalog(&catalog, 2_000);
        assert!(rendered.contains("pr-review"));
        assert!(!rendered.contains("# Playbook"));

        // On-demand load returns redacted full body.
        let doc = loader.load_skill("pr-review").unwrap();
        assert!(doc.body.contains("# Playbook"));
        assert!(!doc.body.contains("secret_token_xyz"));

        // Traversal attempts rejected.
        assert!(matches!(
            loader.load_skill("../etc/passwd"),
            Err(SkillError::InvalidName(_))
        ));

        let _ = std::fs::remove_dir_all(&tmp);
    }
}
