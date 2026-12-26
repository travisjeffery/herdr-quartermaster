//! Pure zero-I/O domain kernel for Sprint 4:
//! - Bi-temporal Memory Entity & Workstream Graph (`qm.memory_nodes`,
//!   `qm.memory_edges`, `qm.memory_proposals`)
//! - Memory proposal approval FSM (strictly enforcing operator-only approval)
//! - Hybrid FTS + trigram + 2-hop graph proximity scoring & pure traversal
//! - Progressive skill YAML frontmatter parser (`~/.agents/skills/*/SKILL.md`)

use std::collections::{BTreeMap, BTreeSet, VecDeque};
use std::fmt;
use std::str::FromStr;
use std::time::SystemTime;

use serde::{Deserialize, Serialize};

use crate::error::DomainError;
use crate::session::SessionRole;
use crate::state::TransitionError;
use crate::time::{format_system_time_rfc3339, parse_rfc3339_utc};

/// Maximum `summary` length in bytes (`qm.memory_nodes` CHECK constraint).
pub const MAX_MEMORY_SUMMARY_BYTES: usize = 280;

/// Maximum `body` length in bytes (`qm.memory_nodes` CHECK constraint).
pub const MAX_MEMORY_BODY_BYTES: usize = 4_000;

/// Maximum `canonical_key` length in bytes.
pub const MAX_MEMORY_CANONICAL_KEY_BYTES: usize = 160;

/// Maximum number of tags on a memory node.
pub const MAX_MEMORY_TAGS: usize = 24;

/// Maximum graph expansion hops for hybrid memory retrieval.
pub const MAX_MEMORY_SEARCH_HOPS: u8 = 2;

/// Default hybrid search result limit.
pub const DEFAULT_MEMORY_SEARCH_LIMIT: usize = 12;

/// Default Tier 2 context budget in characters (8 KiB per design Section 3.4).
pub const DEFAULT_TIER2_BUDGET_CHARS: usize = 8_000;

/// Maximum top memory hits that include their full `body` in Tier 2 context.
pub const MAX_TIER2_FULL_BODY_HITS: usize = 3;

/// Maximum skill description chars rendered in Tier 2 frontmatter catalog.
pub const MAX_SKILL_CATALOG_DESC_CHARS: usize = 160;

/// Maximum skill body bytes loaded on demand.
pub const MAX_SKILL_BODY_BYTES: usize = 64_000;

/// Canonical `qm.events` kinds for the memory graph & progressive skills.
pub const EVENT_MEMORY_NODE_CREATED: &str = "memory.node_created";
pub const EVENT_MEMORY_NODE_PINNED: &str = "memory.node_pinned";
pub const EVENT_MEMORY_NODE_SUPERSEDED: &str = "memory.node_superseded";
pub const EVENT_MEMORY_EDGE_ADDED: &str = "memory.edge_added";
pub const EVENT_MEMORY_PROPOSAL_CREATED: &str = "memory.proposal_created";
pub const EVENT_MEMORY_PROPOSAL_APPROVED: &str = "memory.proposal_approved";
pub const EVENT_MEMORY_PROPOSAL_DISMISSED: &str = "memory.proposal_dismissed";
pub const EVENT_SKILL_LOADED: &str = "skill.loaded";

macro_rules! impl_memory_str_compat {
    ($ty:ty) => {
        impl fmt::Display for $ty {
            fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str(self.as_str())
            }
        }

        impl AsRef<str> for $ty {
            fn as_ref(&self) -> &str {
                self.as_str()
            }
        }

        impl FromStr for $ty {
            type Err = DomainError;
            fn from_str(s: &str) -> Result<Self, Self::Err> {
                Self::parse(s)
            }
        }
    };
}

// ---------------------------------------------------------------------------
// Exhaustive snake_case enums (mirrored in 0010_memory_graph.sql)
// ---------------------------------------------------------------------------

/// Node kind (`qm.memory_nodes.kind` / `qm.memory_proposals.kind`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MemoryNodeKind {
    Preference,
    Fact,
    Person,
    Project,
    Repo,
    Service,
    Workstream,
    DecisionPrecedent,
    PlaybookNote,
}

impl MemoryNodeKind {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Preference => "preference",
            Self::Fact => "fact",
            Self::Person => "person",
            Self::Project => "project",
            Self::Repo => "repo",
            Self::Service => "service",
            Self::Workstream => "workstream",
            Self::DecisionPrecedent => "decision_precedent",
            Self::PlaybookNote => "playbook_note",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "preference" => Ok(Self::Preference),
            "fact" => Ok(Self::Fact),
            "person" => Ok(Self::Person),
            "project" => Ok(Self::Project),
            "repo" => Ok(Self::Repo),
            "service" => Ok(Self::Service),
            "workstream" => Ok(Self::Workstream),
            "decision_precedent" => Ok(Self::DecisionPrecedent),
            "playbook_note" => Ok(Self::PlaybookNote),
            other => Err(DomainError::InvalidInput(format!(
                "invalid memory node kind {other:?}"
            ))),
        }
    }
}

impl_memory_str_compat!(MemoryNodeKind);

/// Lifecycle status of a memory node (`qm.memory_nodes.status`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MemoryNodeStatus {
    Active,
    Superseded,
    Archived,
}

impl MemoryNodeStatus {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Active => "active",
            Self::Superseded => "superseded",
            Self::Archived => "archived",
        }
    }

    pub const fn is_active(self) -> bool {
        matches!(self, Self::Active)
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "active" => Ok(Self::Active),
            "superseded" => Ok(Self::Superseded),
            "archived" => Ok(Self::Archived),
            other => Err(DomainError::InvalidInput(format!(
                "invalid memory node status {other:?}"
            ))),
        }
    }
}

impl_memory_str_compat!(MemoryNodeStatus);

/// Directed relation type (`qm.memory_edges.relation`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MemoryEdgeRelation {
    RelatesTo,
    Prefers,
    Owns,
    AppliesTo,
    Supersedes,
    Contradicts,
    BlocksWorkstream,
    MemberOf,
}

impl MemoryEdgeRelation {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::RelatesTo => "relates_to",
            Self::Prefers => "prefers",
            Self::Owns => "owns",
            Self::AppliesTo => "applies_to",
            Self::Supersedes => "supersedes",
            Self::Contradicts => "contradicts",
            Self::BlocksWorkstream => "blocks_workstream",
            Self::MemberOf => "member_of",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "relates_to" => Ok(Self::RelatesTo),
            "prefers" => Ok(Self::Prefers),
            "owns" => Ok(Self::Owns),
            "applies_to" => Ok(Self::AppliesTo),
            "supersedes" => Ok(Self::Supersedes),
            "contradicts" => Ok(Self::Contradicts),
            "blocks_workstream" => Ok(Self::BlocksWorkstream),
            "member_of" => Ok(Self::MemberOf),
            other => Err(DomainError::InvalidInput(format!(
                "invalid memory edge relation {other:?}"
            ))),
        }
    }
}

impl_memory_str_compat!(MemoryEdgeRelation);

/// Lifecycle state of a memory proposal (`qm.memory_proposals.state`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MemoryProposalState {
    Pending,
    Approved,
    Dismissed,
}

impl MemoryProposalState {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Pending => "pending",
            Self::Approved => "approved",
            Self::Dismissed => "dismissed",
        }
    }

    pub const fn is_terminal(self) -> bool {
        matches!(self, Self::Approved | Self::Dismissed)
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "pending" => Ok(Self::Pending),
            "approved" => Ok(Self::Approved),
            "dismissed" => Ok(Self::Dismissed),
            other => Err(DomainError::InvalidInput(format!(
                "invalid memory proposal state {other:?}"
            ))),
        }
    }
}

impl_memory_str_compat!(MemoryProposalState);

// ---------------------------------------------------------------------------
// ID & field validators
// ---------------------------------------------------------------------------

fn is_prefixed_hex12(id: &str, prefix: &str) -> bool {
    let Some(hex_part) = id.strip_prefix(prefix) else {
        return false;
    };
    hex_part.len() == 12
        && hex_part
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
}

/// Validates a memory node ID (`^mem-[0-9a-f]{12}$`).
pub fn is_valid_memory_node_id(id: &str) -> bool {
    is_prefixed_hex12(id, "mem-")
}

/// Validates a memory proposal ID (`^mpr-[0-9a-f]{12}$`).
pub fn is_valid_memory_proposal_id(id: &str) -> bool {
    is_prefixed_hex12(id, "mpr-")
}

pub fn require_memory_node_id(id: &str) -> Result<String, DomainError> {
    let trimmed = id.trim();
    if !is_valid_memory_node_id(trimmed) {
        return Err(DomainError::InvalidInput(format!(
            "invalid memory node id {trimmed:?}; expected mem-<12 lowercase hex>"
        )));
    }
    Ok(trimmed.to_string())
}

pub fn require_memory_proposal_id(id: &str) -> Result<String, DomainError> {
    let trimmed = id.trim();
    if !is_valid_memory_proposal_id(trimmed) {
        return Err(DomainError::InvalidInput(format!(
            "invalid memory proposal id {trimmed:?}; expected mpr-<12 lowercase hex>"
        )));
    }
    Ok(trimmed.to_string())
}

pub fn validate_memory_summary(summary: &str) -> Result<String, DomainError> {
    let trimmed = summary.trim();
    if trimmed.is_empty() {
        return Err(DomainError::InvalidInput(
            "memory summary must not be empty".to_string(),
        ));
    }
    if trimmed.contains('\0') {
        return Err(DomainError::InvalidInput(
            "memory summary must not contain NUL bytes".to_string(),
        ));
    }
    if trimmed.len() > MAX_MEMORY_SUMMARY_BYTES {
        return Err(DomainError::InvalidInput(format!(
            "memory summary exceeds {MAX_MEMORY_SUMMARY_BYTES} bytes (got {})",
            trimmed.len()
        )));
    }
    Ok(trimmed.to_string())
}

pub fn validate_memory_body(body: &str) -> Result<String, DomainError> {
    let trimmed = body.trim();
    if trimmed.contains('\0') {
        return Err(DomainError::InvalidInput(
            "memory body must not contain NUL bytes".to_string(),
        ));
    }
    if trimmed.len() > MAX_MEMORY_BODY_BYTES {
        return Err(DomainError::InvalidInput(format!(
            "memory body exceeds {MAX_MEMORY_BODY_BYTES} bytes (got {})",
            trimmed.len()
        )));
    }
    Ok(trimmed.to_string())
}

pub fn validate_canonical_key(key: Option<&str>) -> Result<Option<String>, DomainError> {
    let Some(raw) = key.map(str::trim).filter(|s| !s.is_empty()) else {
        return Ok(None);
    };
    if raw.contains('\0') || raw.chars().any(char::is_control) {
        return Err(DomainError::InvalidInput(
            "canonical_key must not contain control characters".to_string(),
        ));
    }
    if raw.len() > MAX_MEMORY_CANONICAL_KEY_BYTES {
        return Err(DomainError::InvalidInput(format!(
            "canonical_key exceeds {MAX_MEMORY_CANONICAL_KEY_BYTES} bytes"
        )));
    }
    Ok(Some(raw.to_string()))
}

pub fn normalize_memory_tags(tags: &[String]) -> Result<Vec<String>, DomainError> {
    let mut set = BTreeSet::new();
    for raw in tags {
        let cleaned = raw.trim().to_ascii_lowercase();
        if cleaned.is_empty() {
            continue;
        }
        if cleaned.contains('\0') || cleaned.len() > 64 {
            return Err(DomainError::InvalidInput(format!(
                "invalid memory tag {raw:?}"
            )));
        }
        set.insert(cleaned);
    }
    if set.len() > MAX_MEMORY_TAGS {
        return Err(DomainError::InvalidInput(format!(
            "memory node supports at most {MAX_MEMORY_TAGS} tags"
        )));
    }
    Ok(set.into_iter().collect())
}

pub fn validate_memory_confidence(confidence: f32) -> Result<f32, DomainError> {
    if !confidence.is_finite() || !(0.0..=1.0).contains(&confidence) {
        return Err(DomainError::InvalidInput(format!(
            "confidence {confidence} must be within 0.0..=1.0"
        )));
    }
    Ok(confidence)
}

pub fn validate_edge_weight(weight: f32) -> Result<f32, DomainError> {
    if !weight.is_finite() || !(weight > 0.0 && weight <= 10.0) {
        return Err(DomainError::InvalidInput(format!(
            "edge weight {weight} must be in (0.0, 10.0]"
        )));
    }
    Ok(weight)
}

// ---------------------------------------------------------------------------
// Persisted / Domain DTOs
// ---------------------------------------------------------------------------

/// One bi-temporal memory node (`qm.memory_nodes`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MemoryNode {
    pub node_id: String,
    pub kind: MemoryNodeKind,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub canonical_key: Option<String>,
    pub summary: String,
    #[serde(default)]
    pub body: String,
    #[serde(default)]
    pub tags: Vec<String>,
    pub status: MemoryNodeStatus,
    pub pinned: bool,
    pub confidence: f32,
    pub valid_from: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub valid_until: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_event_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_turn_id: Option<String>,
    pub created_by: String,
    #[serde(default)]
    pub source_untrusted: bool,
    pub access_count: i64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_accessed_at: Option<String>,
    pub created_at: String,
    pub updated_at: String,
}

impl MemoryNode {
    /// Returns true if the node is `active` and bi-temporally valid at `at`.
    pub fn is_valid_at(&self, at: SystemTime) -> bool {
        if self.status != MemoryNodeStatus::Active {
            return false;
        }
        if let Ok(vf) = parse_rfc3339_utc(&self.valid_from) {
            if at < vf {
                return false;
            }
        }
        if let Some(ref vu_raw) = self.valid_until {
            if let Ok(vu) = parse_rfc3339_utc(vu_raw) {
                if at >= vu {
                    return false;
                }
            }
        }
        true
    }
}

/// Directed edge between two memory nodes (`qm.memory_edges`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MemoryEdge {
    pub src_node_id: String,
    pub dst_node_id: String,
    pub relation: MemoryEdgeRelation,
    pub weight: f32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub valid_until: Option<String>,
    pub created_at: String,
}

impl MemoryEdge {
    pub fn is_valid_at(&self, at: SystemTime) -> bool {
        if let Some(ref vu_raw) = self.valid_until {
            if let Ok(vu) = parse_rfc3339_utc(vu_raw) {
                if at >= vu {
                    return false;
                }
            }
        }
        true
    }
}

/// Edge specification attached to a new memory node or proposal.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MemoryEdgeSpec {
    pub dst_node_id: String,
    pub relation: MemoryEdgeRelation,
    #[serde(default = "default_edge_weight")]
    pub weight: f32,
}

fn default_edge_weight() -> f32 {
    1.0
}

/// Pending or resolved memory proposal (`qm.memory_proposals`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MemoryProposal {
    pub proposal_id: String,
    pub kind: MemoryNodeKind,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub canonical_key: Option<String>,
    pub summary: String,
    #[serde(default)]
    pub body: String,
    #[serde(default)]
    pub edges: Vec<MemoryEdgeSpec>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub supersedes_id: Option<String>,
    pub state: MemoryProposalState,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_turn_id: Option<String>,
    #[serde(default)]
    pub source_untrusted: bool,
    pub created_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub resolved_at: Option<String>,
}

/// Scored hit returned by hybrid FTS + trigram + 2-hop graph retrieval.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MemorySearchHit {
    pub node: MemoryNode,
    pub score: f64,
    pub fts_rank: f64,
    pub trigram_sim: f64,
    pub graph_proximity: f64,
    pub hop_distance: u8,
    #[serde(default)]
    pub matched_via: Vec<String>,
}

/// Result envelope for hybrid memory search.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MemorySearchResult {
    pub query: String,
    #[serde(default)]
    pub seed_entities: Vec<String>,
    pub pg_trgm_enabled: bool,
    pub elapsed_ms: f64,
    pub hits: Vec<MemorySearchHit>,
}

/// Detailed view of a memory node with incident edges and supersession lineage.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MemoryNodeDetail {
    pub node: MemoryNode,
    pub outgoing_edges: Vec<MemoryEdge>,
    pub incoming_edges: Vec<MemoryEdge>,
    pub supersession_history: Vec<MemoryNode>,
}

// ---------------------------------------------------------------------------
// Memory Proposal State Machine (operator-only approval boundary)
// ---------------------------------------------------------------------------

/// Aggregate for pure FSM transitions on `qm.memory_proposals`.
#[derive(Debug, Clone, PartialEq)]
pub struct MemoryProposalAggregate {
    pub proposal_id: String,
    pub state: MemoryProposalState,
    pub kind: MemoryNodeKind,
    pub canonical_key: Option<String>,
    pub summary: String,
    pub body: String,
    pub supersedes_id: Option<String>,
    pub source_untrusted: bool,
    pub resolved_at: Option<String>,
}

/// Command applied to [`MemoryProposalAggregate`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MemoryProposalCommand {
    Approve { actor: String, role: SessionRole },
    Dismiss { actor: String, role: SessionRole },
}

/// Output of a pure memory proposal state transition.
#[derive(Debug, Clone, PartialEq)]
pub struct MemoryProposalTransition {
    pub proposal: MemoryProposalAggregate,
    pub event_kind: &'static str,
}

/// Pure transition function enforcing that ONLY `SessionRole::Operator` can
/// approve or dismiss memory proposals (hard constraint #6).
pub fn transition_memory_proposal(
    current: &MemoryProposalAggregate,
    cmd: MemoryProposalCommand,
    now: SystemTime,
) -> Result<MemoryProposalTransition, TransitionError> {
    if current.state.is_terminal() {
        return Err(TransitionError::InvalidTransition(format!(
            "memory proposal {} is already terminal ({})",
            current.proposal_id, current.state
        )));
    }

    match cmd {
        MemoryProposalCommand::Approve { role, .. } => {
            if role != SessionRole::Operator {
                return Err(TransitionError::InvalidTransition(format!(
                    "only operator role may approve memory proposal {} (got {})",
                    current.proposal_id,
                    role.as_str()
                )));
            }
            let mut next = current.clone();
            next.state = MemoryProposalState::Approved;
            next.resolved_at = Some(format_system_time_rfc3339(now));
            Ok(MemoryProposalTransition {
                proposal: next,
                event_kind: EVENT_MEMORY_PROPOSAL_APPROVED,
            })
        }
        MemoryProposalCommand::Dismiss { role, .. } => {
            if role != SessionRole::Operator {
                return Err(TransitionError::InvalidTransition(format!(
                    "only operator role may dismiss memory proposal {} (got {})",
                    current.proposal_id,
                    role.as_str()
                )));
            }
            let mut next = current.clone();
            next.state = MemoryProposalState::Dismissed;
            next.resolved_at = Some(format_system_time_rfc3339(now));
            Ok(MemoryProposalTransition {
                proposal: next,
                event_kind: EVENT_MEMORY_PROPOSAL_DISMISSED,
            })
        }
    }
}

// ---------------------------------------------------------------------------
// Hybrid Ranking, Trigram Similarity Fallback, and Pure 2-Hop Graph Expansion
// ---------------------------------------------------------------------------

/// Computes a Postgres `pg_trgm`-compatible trigram Jaccard similarity in `[0.0, 1.0]`.
/// Used both in pure unit/DST tests and as a fallback when `pg_trgm` is unavailable
/// on a throwaway cluster.
pub fn trigram_similarity(a: &str, b: &str) -> f64 {
    let ta = extract_trigrams(a);
    let tb = extract_trigrams(b);
    if ta.is_empty() || tb.is_empty() {
        return 0.0;
    }
    let inter = ta.intersection(&tb).count();
    let union = ta.len() + tb.len() - inter;
    if union == 0 {
        0.0
    } else {
        inter as f64 / union as f64
    }
}

fn extract_trigrams(input: &str) -> BTreeSet<[char; 3]> {
    let mut set = BTreeSet::new();
    let mut word = Vec::new();
    for ch in input.chars().flat_map(char::to_lowercase) {
        if ch.is_alphanumeric() {
            word.push(ch);
        } else if !word.is_empty() {
            push_word_trigrams(&word, &mut set);
            word.clear();
        }
    }
    if !word.is_empty() {
        push_word_trigrams(&word, &mut set);
    }
    set
}

fn push_word_trigrams(word: &[char], out: &mut BTreeSet<[char; 3]>) {
    let mut padded = Vec::with_capacity(word.len() + 3);
    padded.push(' ');
    padded.push(' ');
    padded.extend_from_slice(word);
    padded.push(' ');
    for win in padded.windows(3) {
        out.insert([win[0], win[1], win[2]]);
    }
}

/// Computes the design Section 3.4 hybrid memory ranking score:
/// `0.45 * ts_rank_cd + 0.25 * trigram_sim + 0.20 * graph_2hop_proximity + 0.10 * exp(-age_days / 30.0) + (pinned ? 0.5 : 0.0)`
pub fn compute_hybrid_memory_score(
    fts_rank: f64,
    trigram_sim: f64,
    graph_proximity: f64,
    age_days: f64,
    pinned: bool,
) -> f64 {
    let clamped_fts = fts_rank.max(0.0);
    let clamped_trgm = trigram_sim.clamp(0.0, 1.0);
    let clamped_graph = graph_proximity.clamp(0.0, 1.0);
    let recency = (-(age_days.max(0.0)) / 30.0).exp();
    let pin_bonus = if pinned { 0.5 } else { 0.0 };
    0.45 * clamped_fts + 0.25 * clamped_trgm + 0.20 * clamped_graph + 0.10 * recency + pin_bonus
}

/// Pure 2-hop graph expansion over valid, active edges starting from `seed_ids`.
///
/// Returns `node_id -> (min_hop_distance, best_proximity_score)` for nodes
/// reachable within `max_hops` (typically 2). `Supersedes` edges are NOT
/// traversed during active context retrieval so superseded history never leaks
/// back into active neighborhoods.
pub fn expand_two_hop_graph(
    seed_ids: &[String],
    edges: &[MemoryEdge],
    active_ids: &BTreeSet<String>,
    now: SystemTime,
    max_hops: u8,
) -> BTreeMap<String, (u8, f64)> {
    let max_hops = max_hops.min(MAX_MEMORY_SEARCH_HOPS);
    let mut adjacency: BTreeMap<&str, Vec<(&str, f64)>> = BTreeMap::new();
    for edge in edges {
        if edge.relation == MemoryEdgeRelation::Supersedes {
            continue;
        }
        if !edge.is_valid_at(now) {
            continue;
        }
        if !active_ids.contains(&edge.src_node_id) || !active_ids.contains(&edge.dst_node_id) {
            continue;
        }
        let norm_w = (f64::from(edge.weight) / 10.0).clamp(0.1, 1.0);
        adjacency
            .entry(edge.src_node_id.as_str())
            .or_default()
            .push((edge.dst_node_id.as_str(), norm_w));
        // Undirected semantic neighborhood for 2-hop context expansion.
        adjacency
            .entry(edge.dst_node_id.as_str())
            .or_default()
            .push((edge.src_node_id.as_str(), norm_w * 0.85));
    }

    let mut visited: BTreeMap<String, (u8, f64)> = BTreeMap::new();
    let mut queue: VecDeque<(String, u8, f64)> = VecDeque::new();
    for seed in seed_ids {
        if active_ids.contains(seed) && !visited.contains_key(seed) {
            visited.insert(seed.clone(), (0, 1.0));
            queue.push_back((seed.clone(), 0, 1.0));
        }
    }

    while let Some((curr, hop, score)) = queue.pop_front() {
        if hop >= max_hops {
            continue;
        }
        let next_hop = hop + 1;
        let hop_decay = if next_hop == 1 { 0.7 } else { 0.45 };
        if let Some(neighbors) = adjacency.get(curr.as_str()) {
            for &(dst, edge_w) in neighbors {
                let next_score = (score * hop_decay * (0.5 + 0.5 * edge_w)).clamp(0.0, 1.0);
                let replace = match visited.get(dst) {
                    None => true,
                    Some(&(prev_hop, prev_score)) => {
                        next_hop < prev_hop || (next_hop == prev_hop && next_score > prev_score)
                    }
                };
                if replace {
                    visited.insert(dst.to_string(), (next_hop, next_score));
                    queue.push_back((dst.to_string(), next_hop, next_score));
                }
            }
        }
    }

    visited
}

/// Extracts candidate seed entity keys from a user prompt and active task/repo context.
pub fn extract_seed_entities(
    prompt: &str,
    active_task_ids: &[String],
    active_repos: &[String],
) -> Vec<String> {
    let mut seeds = BTreeSet::new();
    for tid in active_task_ids.iter().take(6) {
        let t = tid.trim();
        if !t.is_empty() {
            seeds.insert(format!("task:{t}"));
            seeds.insert(t.to_string());
        }
    }
    for repo in active_repos.iter().take(6) {
        let r = repo.trim();
        if !r.is_empty() {
            seeds.insert(format!("repo:{r}"));
            seeds.insert(r.to_string());
        }
    }
    for raw_tok in prompt.split_whitespace() {
        let tok = raw_tok.trim_matches(|c: char| {
            matches!(
                c,
                ',' | '.' | ';' | '!' | '?' | '(' | ')' | '[' | ']' | '"' | '\'' | '`'
            )
        });
        if tok.is_empty() {
            continue;
        }
        if let Some(person) = tok.strip_prefix('@') {
            let p = person.trim().to_ascii_lowercase();
            if !p.is_empty() && p.len() <= 64 {
                seeds.insert(format!("person:{p}"));
            }
        } else if tok.contains(':') && tok.len() <= 80 {
            let lowered = tok.to_ascii_lowercase();
            let prefix = lowered.split(':').next().unwrap_or("");
            if matches!(
                prefix,
                "pref"
                    | "repo"
                    | "person"
                    | "project"
                    | "service"
                    | "workstream"
                    | "fact"
                    | "playbook"
            ) {
                seeds.insert(lowered);
            }
        } else if tok.starts_with("t-") && tok.len() == 8 {
            seeds.insert(format!("task:{tok}"));
        }
    }
    seeds.into_iter().take(16).collect()
}

// ---------------------------------------------------------------------------
// Progressive Skill & Playbook Frontmatter Parser (Zero-I/O)
// ---------------------------------------------------------------------------

/// Validates a skill directory / catalog name (strictly rejects path traversal).
pub fn is_valid_skill_name(name: &str) -> bool {
    let trimmed = name.trim();
    !trimmed.is_empty()
        && trimmed.len() <= 128
        && trimmed != "."
        && trimmed != ".."
        && !trimmed.contains("..")
        && !trimmed.contains('/')
        && !trimmed.contains('\\')
        && !trimmed.contains('\0')
        && trimmed
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.'))
}

/// Compact Tier 2 frontmatter summary for one skill (`~/.agents/skills/<name>/SKILL.md`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct SkillSummary {
    pub name: String,
    pub description: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub triggers: Vec<String>,
    pub source_path: String,
    pub body_bytes: usize,
}

/// Full skill document loaded on demand (`GET /v1/skills/:name` or runtime tool).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct SkillDocument {
    pub summary: SkillSummary,
    pub body: String,
    pub truncated: bool,
}

/// Parses YAML frontmatter (`--- ... ---`) from a `SKILL.md` file into a bounded
/// [`SkillSummary`] suitable for Tier 2 progressive disclosure.
///
/// Tolerates missing frontmatter by falling back to `dir_name` and the first
/// non-heading line of the file. Treats all content strictly as data.
pub fn parse_skill_frontmatter(
    dir_name: &str,
    source_path: &str,
    content: &str,
) -> Result<SkillSummary, DomainError> {
    if !is_valid_skill_name(dir_name) {
        return Err(DomainError::InvalidInput(format!(
            "invalid skill name {dir_name:?}"
        )));
    }

    let mut name = dir_name.to_string();
    let mut description = String::new();
    let mut triggers: Vec<String> = Vec::new();
    let mut body_start_offset = 0usize;

    let normalized = content.replace("\r\n", "\n");
    if let Some(after_open) = normalized
        .strip_prefix("---\n")
        .or_else(|| normalized.strip_prefix("--- \n"))
    {
        if let Some(end_idx) = after_open.find("\n---") {
            let fm = &after_open[..end_idx];
            body_start_offset = 4 + end_idx + 4;
            let mut in_triggers_list = false;
            let mut in_description_block = false;
            for line in fm.lines() {
                let trimmed = line.trim();
                if trimmed.is_empty() || trimmed.starts_with('#') {
                    continue;
                }
                if (in_triggers_list || in_description_block)
                    && (line.starts_with(' ') || line.starts_with('\t'))
                {
                    if in_triggers_list {
                        if let Some(item) = trimmed.strip_prefix('-') {
                            let val = strip_yaml_quotes(item.trim());
                            if !val.is_empty() && triggers.len() < 8 {
                                triggers.push(val);
                            }
                        }
                    } else if in_description_block {
                        if !description.is_empty() {
                            description.push(' ');
                        }
                        description.push_str(trimmed);
                    }
                    continue;
                }
                in_triggers_list = false;
                in_description_block = false;

                if let Some((k, v)) = line.split_once(':') {
                    let key = k.trim().to_ascii_lowercase();
                    let val = v.trim();
                    match key.as_str() {
                        "name" => {
                            let parsed = strip_yaml_quotes(val);
                            if is_valid_skill_name(&parsed) {
                                name = parsed;
                            }
                        }
                        "description" => {
                            if val == ">" || val == "|" || val == ">-" || val == "|-" {
                                in_description_block = true;
                            } else {
                                description = strip_yaml_quotes(val);
                            }
                        }
                        "triggers" | "trigger" => {
                            if val.is_empty() {
                                in_triggers_list = true;
                            } else if val.starts_with('[') && val.ends_with(']') {
                                for part in val[1..val.len() - 1].split(',') {
                                    let item = strip_yaml_quotes(part.trim());
                                    if !item.is_empty() && triggers.len() < 8 {
                                        triggers.push(item);
                                    }
                                }
                            } else {
                                let item = strip_yaml_quotes(val);
                                if !item.is_empty() {
                                    triggers.push(item);
                                }
                            }
                        }
                        _ => {}
                    }
                }
            }
        }
    }

    if description.trim().is_empty() {
        // Fallback: first non-empty non-heading line in the body.
        let body_slice = normalized.get(body_start_offset..).unwrap_or(&normalized);
        for line in body_slice.lines() {
            let t = line.trim();
            if t.is_empty() || t.starts_with('#') || t == "---" {
                continue;
            }
            description = t.to_string();
            break;
        }
    }

    // Collapse whitespace & bound catalog description length.
    let clean_desc = collapse_single_line(&description, MAX_SKILL_CATALOG_DESC_CHARS);
    let clean_triggers: Vec<String> = triggers
        .into_iter()
        .map(|t| collapse_single_line(&t, 64))
        .filter(|t| !t.is_empty())
        .take(6)
        .collect();

    Ok(SkillSummary {
        name,
        description: clean_desc,
        triggers: clean_triggers,
        source_path: source_path.to_string(),
        body_bytes: content.len(),
    })
}

fn strip_yaml_quotes(raw: &str) -> String {
    let trimmed = raw.trim();
    if trimmed.len() >= 2
        && ((trimmed.starts_with('"') && trimmed.ends_with('"'))
            || (trimmed.starts_with('\'') && trimmed.ends_with('\'')))
    {
        trimmed[1..trimmed.len() - 1].trim().to_string()
    } else {
        trimmed.to_string()
    }
}

fn collapse_single_line(raw: &str, max_chars: usize) -> String {
    let collapsed = raw.split_whitespace().collect::<Vec<_>>().join(" ");
    if collapsed.chars().count() <= max_chars {
        return collapsed;
    }
    let truncated: String = collapsed
        .chars()
        .take(max_chars.saturating_sub(1))
        .collect();
    format!("{truncated}…")
}

#[cfg(test)]
mod tests {
    use std::time::{Duration, UNIX_EPOCH};

    use super::*;

    fn t(secs: u64) -> SystemTime {
        UNIX_EPOCH + Duration::from_secs(1_798_000_000 + secs)
    }

    #[test]
    fn proposal_fsm_enforces_operator_only_approval() {
        let agg = MemoryProposalAggregate {
            proposal_id: "mpr-0123456789ab".into(),
            state: MemoryProposalState::Pending,
            kind: MemoryNodeKind::Preference,
            canonical_key: Some("pref:editor".into()),
            summary: "Prefer Neovim".into(),
            body: String::new(),
            supersedes_id: None,
            source_untrusted: false,
            resolved_at: None,
        };

        // AssistantCoordinator and Worker must be refused.
        assert!(transition_memory_proposal(
            &agg,
            MemoryProposalCommand::Approve {
                actor: "assistant".into(),
                role: SessionRole::AssistantCoordinator,
            },
            t(10),
        )
        .is_err());
        assert!(transition_memory_proposal(
            &agg,
            MemoryProposalCommand::Approve {
                actor: "worker".into(),
                role: SessionRole::Worker,
            },
            t(10),
        )
        .is_err());

        // Operator succeeds and transitions to terminal Approved.
        let tr = transition_memory_proposal(
            &agg,
            MemoryProposalCommand::Approve {
                actor: "tj".into(),
                role: SessionRole::Operator,
            },
            t(20),
        )
        .unwrap();
        assert_eq!(tr.proposal.state, MemoryProposalState::Approved);
        assert_eq!(tr.event_kind, EVENT_MEMORY_PROPOSAL_APPROVED);
        assert!(tr.proposal.resolved_at.is_some());

        // Second transition on terminal proposal fails.
        assert!(transition_memory_proposal(
            &tr.proposal,
            MemoryProposalCommand::Dismiss {
                actor: "tj".into(),
                role: SessionRole::Operator,
            },
            t(30),
        )
        .is_err());
    }

    #[test]
    fn trigram_and_hybrid_scoring_behaves_monotonically() {
        assert!((trigram_similarity("rust workspace", "rust workspace") - 1.0).abs() < 1e-6);
        assert!(
            trigram_similarity("rust workspace", "rust worktree")
                > trigram_similarity("rust workspace", "banana phone")
        );

        let pinned_score = compute_hybrid_memory_score(0.5, 0.4, 0.7, 1.0, true);
        let unpinned_score = compute_hybrid_memory_score(0.5, 0.4, 0.7, 1.0, false);
        assert!((pinned_score - unpinned_score - 0.5).abs() < 1e-6);

        let fresh = compute_hybrid_memory_score(0.5, 0.4, 0.7, 0.0, false);
        let stale = compute_hybrid_memory_score(0.5, 0.4, 0.7, 90.0, false);
        assert!(fresh > stale);
    }

    #[test]
    fn two_hop_expansion_respects_active_set_and_skips_supersedes() {
        let active: BTreeSet<String> = [
            "mem-000000000001",
            "mem-000000000002",
            "mem-000000000003",
            "mem-000000000004",
        ]
        .into_iter()
        .map(ToString::to_string)
        .collect();
        let edges = vec![
            MemoryEdge {
                src_node_id: "mem-000000000001".into(),
                dst_node_id: "mem-000000000002".into(),
                relation: MemoryEdgeRelation::RelatesTo,
                weight: 8.0,
                valid_until: None,
                created_at: format_system_time_rfc3339(t(0)),
            },
            MemoryEdge {
                src_node_id: "mem-000000000002".into(),
                dst_node_id: "mem-000000000003".into(),
                relation: MemoryEdgeRelation::AppliesTo,
                weight: 5.0,
                valid_until: None,
                created_at: format_system_time_rfc3339(t(0)),
            },
            MemoryEdge {
                src_node_id: "mem-000000000003".into(),
                dst_node_id: "mem-000000000004".into(),
                relation: MemoryEdgeRelation::RelatesTo,
                weight: 9.0,
                valid_until: None,
                created_at: format_system_time_rfc3339(t(0)),
            },
            // Superseded edge must never traverse.
            MemoryEdge {
                src_node_id: "mem-000000000001".into(),
                dst_node_id: "mem-000000000004".into(),
                relation: MemoryEdgeRelation::Supersedes,
                weight: 10.0,
                valid_until: None,
                created_at: format_system_time_rfc3339(t(0)),
            },
        ];

        let expanded =
            expand_two_hop_graph(&["mem-000000000001".to_string()], &edges, &active, t(10), 2);
        assert_eq!(expanded.get("mem-000000000001").unwrap().0, 0);
        assert_eq!(expanded.get("mem-000000000002").unwrap().0, 1);
        assert_eq!(expanded.get("mem-000000000003").unwrap().0, 2);
        // Hop 3 & supersedes edge excluded.
        assert!(!expanded.contains_key("mem-000000000004"));
    }

    #[test]
    fn skill_frontmatter_parser_handles_yaml_and_rejects_traversal() {
        let md = "\
---
name: pr-review
description: Review a live GitHub pull request at its exact current head.
triggers: [review PR, re-review]
---
# Body
Detailed instructions here.
";
        let summary =
            parse_skill_frontmatter("pr-review", "/skills/pr-review/SKILL.md", md).unwrap();
        assert_eq!(summary.name, "pr-review");
        assert!(summary.description.contains("Review a live GitHub"));
        assert_eq!(summary.triggers, vec!["review PR", "re-review"]);

        assert!(!is_valid_skill_name("../etc"));
        assert!(!is_valid_skill_name("a/b"));
        assert!(parse_skill_frontmatter("../evil", "/x", md).is_err());
    }
}
