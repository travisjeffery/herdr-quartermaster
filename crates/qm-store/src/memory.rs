//! Postgres persistence for the bi-temporal Memory Entity & Workstream Graph
//! (`qm.memory_nodes`, `qm.memory_edges`, `qm.memory_proposals`).
//!
//! Supports:
//! - Hybrid FTS (`GIN search_tsv`) + `pg_trgm` trigram similarity (with graceful
//!   fallback when `pg_trgm` is unavailable on a throwaway cluster) + bounded
//!   2-hop recursive CTE graph expansion
//! - Transactional supersession (atomically marks prior node `superseded` with
//!   `valid_until = now()`, inserts replacement active node, and links them with
//!   a `supersedes` edge)
//! - Proposal approval workflow strictly enforcing `SessionRole::Operator`

use std::collections::{BTreeMap, BTreeSet};
use std::time::{Instant, SystemTime};

use qm_core::{
    compute_hybrid_memory_score, format_system_time_rfc3339, normalize_memory_tags,
    parse_rfc3339_utc, require_memory_node_id, require_memory_proposal_id,
    transition_memory_proposal, trigram_similarity, truncate_to_micros, validate_canonical_key,
    validate_edge_weight, validate_memory_body, validate_memory_confidence,
    validate_memory_summary, DomainError, MemoryEdge, MemoryEdgeRelation, MemoryEdgeSpec,
    MemoryNode, MemoryNodeDetail, MemoryNodeKind, MemoryNodeStatus, MemoryProposal,
    MemoryProposalAggregate, MemoryProposalCommand, MemoryProposalState, MemorySearchHit,
    MemorySearchResult, SessionRole, DEFAULT_MEMORY_SEARCH_LIMIT, EVENT_MEMORY_EDGE_ADDED,
    EVENT_MEMORY_NODE_CREATED, EVENT_MEMORY_NODE_PINNED, EVENT_MEMORY_NODE_SUPERSEDED,
    EVENT_MEMORY_PROPOSAL_APPROVED, EVENT_MEMORY_PROPOSAL_CREATED, EVENT_MEMORY_PROPOSAL_DISMISSED,
    EVENT_SKILL_LOADED,
};
use serde_json::json;
use tokio_postgres::{IsolationLevel, Row, Transaction};

use crate::error::StoreError;
use crate::store::Store;
use crate::write::{append_event_with_id_tx, WriteStore};

/// Input to create an operator-approved active memory node.
#[derive(Debug, Clone)]
pub struct CreateMemoryNodeInput {
    pub kind: MemoryNodeKind,
    pub canonical_key: Option<String>,
    pub summary: String,
    pub body: String,
    pub tags: Vec<String>,
    pub pinned: bool,
    pub confidence: f32,
    pub valid_from: Option<SystemTime>,
    pub valid_until: Option<SystemTime>,
    pub source_turn_id: Option<String>,
    pub created_by: String,
    pub source_untrusted: bool,
    pub edges: Vec<MemoryEdgeSpec>,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Input to atomically supersede an existing active memory node with a replacement.
#[derive(Debug, Clone)]
pub struct SupersedeMemoryNodeInput {
    pub prior_node_id: String,
    pub kind: Option<MemoryNodeKind>,
    pub canonical_key: Option<String>,
    pub summary: String,
    pub body: String,
    pub tags: Option<Vec<String>>,
    pub pinned: Option<bool>,
    pub confidence: Option<f32>,
    pub valid_from: Option<SystemTime>,
    pub valid_until: Option<SystemTime>,
    pub source_turn_id: Option<String>,
    pub created_by: String,
    pub source_untrusted: bool,
    pub edges: Vec<MemoryEdgeSpec>,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Result of transactional supersession.
#[derive(Debug, Clone, serde::Serialize, serde::Deserialize)]
pub struct SupersedeMemoryNodeResult {
    pub new_node: MemoryNode,
    pub superseded_node: MemoryNode,
    pub supersedes_edge: MemoryEdge,
}

/// Input to propose a new or replacement memory node (awaiting operator approval).
#[derive(Debug, Clone)]
pub struct CreateMemoryProposalInput {
    pub kind: MemoryNodeKind,
    pub canonical_key: Option<String>,
    pub summary: String,
    pub body: String,
    pub edges: Vec<MemoryEdgeSpec>,
    pub supersedes_id: Option<String>,
    pub source_turn_id: Option<String>,
    pub source_untrusted: bool,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Result of approving a memory proposal (operator-only).
#[derive(Debug, Clone, serde::Serialize, serde::Deserialize)]
pub struct ApproveMemoryProposalResult {
    pub proposal: MemoryProposal,
    pub node: MemoryNode,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub superseded_node: Option<MemoryNode>,
}

/// Filter for listing memory nodes.
#[derive(Debug, Clone, Default)]
pub struct MemoryListFilter {
    pub kind: Option<MemoryNodeKind>,
    pub status: Option<MemoryNodeStatus>,
    pub pinned_only: bool,
    pub include_superseded: bool,
    pub limit: i64,
}

/// Request for hybrid FTS + trigram + 2-hop graph search.
#[derive(Debug, Clone)]
pub struct MemorySearchRequest {
    pub query: String,
    pub seed_entities: Vec<String>,
    pub limit: usize,
    pub include_superseded: bool,
    pub as_of: Option<SystemTime>,
}

impl Default for MemorySearchRequest {
    fn default() -> Self {
        Self {
            query: String::new(),
            seed_entities: Vec::new(),
            limit: DEFAULT_MEMORY_SEARCH_LIMIT,
            include_superseded: false,
            as_of: None,
        }
    }
}

// ---------------------------------------------------------------------------
// Read-Only Store Methods
// ---------------------------------------------------------------------------

impl Store {
    pub async fn get_memory_node_detail(
        &self,
        node_id: &str,
    ) -> Result<MemoryNodeDetail, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_memory_node_detail(&mut client, node_id).await
    }

    pub async fn list_memory_nodes(
        &self,
        filter: &MemoryListFilter,
    ) -> Result<Vec<MemoryNode>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_memory_nodes(&mut client, filter).await
    }

    pub async fn list_pinned_memory_nodes(
        &self,
        as_of: Option<SystemTime>,
        limit: i64,
    ) -> Result<Vec<MemoryNode>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_pinned_memory_nodes(&mut client, as_of.unwrap_or_else(SystemTime::now), limit).await
    }

    pub async fn list_memory_proposals(
        &self,
        state: Option<MemoryProposalState>,
        limit: i64,
    ) -> Result<Vec<MemoryProposal>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_memory_proposals(&mut client, state, limit).await
    }

    pub async fn search_memory(
        &self,
        req: &MemorySearchRequest,
    ) -> Result<MemorySearchResult, StoreError> {
        let mut client = self.get_conn().await?;
        execute_hybrid_memory_search(&mut client, req).await
    }
}

// ---------------------------------------------------------------------------
// WriteStore Methods (Reads + Transactional Writes)
// ---------------------------------------------------------------------------

impl WriteStore {
    pub async fn get_memory_node_detail(
        &self,
        node_id: &str,
    ) -> Result<MemoryNodeDetail, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_memory_node_detail(&mut client, node_id).await
    }

    pub async fn list_memory_nodes(
        &self,
        filter: &MemoryListFilter,
    ) -> Result<Vec<MemoryNode>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_memory_nodes(&mut client, filter).await
    }

    pub async fn list_pinned_memory_nodes(
        &self,
        as_of: Option<SystemTime>,
        limit: i64,
    ) -> Result<Vec<MemoryNode>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_pinned_memory_nodes(&mut client, as_of.unwrap_or_else(|| self.now()), limit).await
    }

    pub async fn list_memory_proposals(
        &self,
        state: Option<MemoryProposalState>,
        limit: i64,
    ) -> Result<Vec<MemoryProposal>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_memory_proposals(&mut client, state, limit).await
    }

    pub async fn search_memory(
        &self,
        req: &MemorySearchRequest,
    ) -> Result<MemorySearchResult, StoreError> {
        let mut client = self.get_conn().await?;
        let mut adjusted = req.clone();
        if adjusted.as_of.is_none() {
            adjusted.as_of = Some(self.now());
        }
        execute_hybrid_memory_search(&mut client, &adjusted).await
    }

    /// Creates a new active memory node (operator-authorized path).
    pub async fn create_memory_node(
        &self,
        input: &CreateMemoryNodeInput,
    ) -> Result<MemoryNode, StoreError> {
        let summary = validate_memory_summary(&input.summary)?;
        let body = validate_memory_body(&input.body)?;
        let canonical_key = validate_canonical_key(input.canonical_key.as_deref())?;
        let tags = normalize_memory_tags(&input.tags)?;
        let confidence = validate_memory_confidence(input.confidence)?;
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));
        let valid_from = truncate_to_micros(input.valid_from.unwrap_or(now));
        let valid_until = input.valid_until.map(truncate_to_micros);
        if let Some(vu) = valid_until {
            if vu <= valid_from {
                return Err(DomainError::InvalidInput(
                    "valid_until must be after valid_from".to_string(),
                )
                .into());
            }
        }
        let created_by = if input.created_by.trim().is_empty() {
            "operator".to_string()
        } else {
            input.created_by.trim().to_string()
        };
        let actor = if input.actor.trim().is_empty() {
            created_by.clone()
        } else {
            input.actor.trim().to_string()
        };

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin create_memory_node transaction",
                source,
            })?;

        if let Some(ref key) = canonical_key {
            let existing = tx
                .query_opt(
                    "SELECT node_id FROM qm.memory_nodes WHERE canonical_key = $1 AND status = 'active' LIMIT 1",
                    &[key],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "check active canonical_key uniqueness",
                    source,
                })?;
            if let Some(row) = existing {
                let existing_id: String = row.get(0);
                tx.rollback().await.ok();
                return Err(StoreError::Conflict(format!(
                    "active memory node {existing_id} already holds canonical_key {key:?}; use supersede instead"
                )));
            }
        }

        let node_id = self.next_protocol_id("mem")?;
        let event_id = self.next_protocol_id("evt")?;
        let kind_str = input.kind.as_str();
        let payload = json!({
            "node_id": node_id,
            "kind": kind_str,
            "canonical_key": canonical_key,
            "pinned": input.pinned,
            "source_turn_id": input.source_turn_id,
            "source_untrusted": input.source_untrusted,
        });
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_MEMORY_NODE_CREATED,
            "memory_node",
            &node_id,
            &actor,
            &payload,
            now,
        )
        .await?;

        tx.execute(
            "INSERT INTO qm.memory_nodes ( \
                 node_id, kind, canonical_key, summary, body, tags, status, pinned, \
                 confidence, valid_from, valid_until, source_event_id, source_turn_id, \
                 created_by, source_untrusted, created_at, updated_at \
             ) VALUES ( \
                 $1, $2, $3, $4, $5, $6, 'active', $7, \
                 $8, $9, $10, $11, $12, \
                 $13, $14, $15, $15 \
             )",
            &[
                &node_id,
                &kind_str,
                &canonical_key,
                &summary,
                &body,
                &tags,
                &input.pinned,
                &confidence,
                &valid_from,
                &valid_until,
                &Some(event_id.as_str()),
                &input.source_turn_id,
                &created_by,
                &input.source_untrusted,
                &now,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert qm.memory_nodes row",
            source,
        })?;

        insert_edges_tx(&tx, &node_id, &input.edges, now).await?;

        let created = load_memory_node_by_id_tx(&tx, &node_id)
            .await?
            .ok_or_else(|| StoreError::NotFound(format!("memory node {node_id}")))?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit create_memory_node transaction",
            source,
        })?;
        Ok(created)
    }

    /// Pins or unpins an active memory node (pinned nodes appear in Tier 0).
    pub async fn set_memory_node_pinned(
        &self,
        node_id: &str,
        pinned: bool,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<MemoryNode, StoreError> {
        let node_id = require_memory_node_id(node_id)?;
        let now = truncate_to_micros(now.unwrap_or_else(|| self.now()));
        let actor = if actor.trim().is_empty() {
            "operator"
        } else {
            actor.trim()
        };

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin set_memory_node_pinned transaction",
                source,
            })?;

        let existing = load_memory_node_by_id_for_update_tx(&tx, &node_id).await?;
        let Some(existing) = existing else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("memory node {node_id}")));
        };
        if existing.status != MemoryNodeStatus::Active {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot pin/unpin non-active memory node {node_id} (status={})",
                existing.status
            )));
        }

        tx.execute(
            "UPDATE qm.memory_nodes SET pinned = $2, updated_at = $3 WHERE node_id = $1",
            &[&node_id, &pinned, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "update memory node pinned flag",
            source,
        })?;

        let event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_MEMORY_NODE_PINNED,
            "memory_node",
            &node_id,
            actor,
            &json!({ "node_id": node_id, "pinned": pinned }),
            now,
        )
        .await?;

        let updated = load_memory_node_by_id_tx(&tx, &node_id)
            .await?
            .ok_or_else(|| StoreError::NotFound(format!("memory node {node_id}")))?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit set_memory_node_pinned transaction",
            source,
        })?;
        Ok(updated)
    }

    /// Adds a directed edge between two memory nodes.
    pub async fn add_memory_edge(
        &self,
        src_node_id: &str,
        dst_node_id: &str,
        relation: MemoryEdgeRelation,
        weight: f32,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<MemoryEdge, StoreError> {
        let src = require_memory_node_id(src_node_id)?;
        let dst = require_memory_node_id(dst_node_id)?;
        if src == dst {
            return Err(DomainError::InvalidInput(
                "memory edge cannot connect a node to itself".to_string(),
            )
            .into());
        }
        let weight = validate_edge_weight(weight)?;
        let now = truncate_to_micros(now.unwrap_or_else(|| self.now()));
        let rel_str = relation.as_str();
        let actor = if actor.trim().is_empty() {
            "operator"
        } else {
            actor.trim()
        };

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin add_memory_edge transaction",
                source,
            })?;

        tx.execute(
            "INSERT INTO qm.memory_edges (src_node_id, dst_node_id, relation, weight, created_at) \
             VALUES ($1, $2, $3, $4, $5) \
             ON CONFLICT (src_node_id, dst_node_id, relation) \
             DO UPDATE SET weight = EXCLUDED.weight, valid_until = NULL",
            &[&src, &dst, &rel_str, &weight, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "upsert qm.memory_edges row",
            source,
        })?;

        let event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_MEMORY_EDGE_ADDED,
            "memory_node",
            &src,
            actor,
            &json!({
                "src_node_id": src,
                "dst_node_id": dst,
                "relation": rel_str,
                "weight": weight,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit add_memory_edge transaction",
            source,
        })?;

        Ok(MemoryEdge {
            src_node_id: src,
            dst_node_id: dst,
            relation,
            weight,
            valid_until: None,
            created_at: format_system_time_rfc3339(now),
        })
    }

    /// Atomically supersedes an existing active memory node:
    /// 1. Locks prior node (`FOR UPDATE`), verifies it is `active`.
    /// 2. Marks prior node `status = 'superseded'`, `valid_until = now`, `pinned = FALSE`.
    /// 3. Inserts the replacement `active` node (inheriting `canonical_key`, `kind`, `tags`, `pinned` unless overridden).
    /// 4. Inserts `(new_node_id, prior_node_id, 'supersedes')` edge in `qm.memory_edges`.
    /// 5. Emits `memory.node_superseded` event.
    pub async fn supersede_memory_node(
        &self,
        input: &SupersedeMemoryNodeInput,
    ) -> Result<SupersedeMemoryNodeResult, StoreError> {
        let prior_id = require_memory_node_id(&input.prior_node_id)?;
        let summary = validate_memory_summary(&input.summary)?;
        let body = validate_memory_body(&input.body)?;
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));
        let valid_from = truncate_to_micros(input.valid_from.unwrap_or(now));
        let valid_until = input.valid_until.map(truncate_to_micros);
        let created_by = if input.created_by.trim().is_empty() {
            "operator".to_string()
        } else {
            input.created_by.trim().to_string()
        };
        let actor = if input.actor.trim().is_empty() {
            created_by.clone()
        } else {
            input.actor.trim().to_string()
        };

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin supersede_memory_node transaction",
                source,
            })?;

        let res = supersede_node_in_tx(
            self,
            &tx,
            &prior_id,
            input.kind,
            input.canonical_key.as_deref(),
            &summary,
            &body,
            input.tags.as_deref(),
            input.pinned,
            input.confidence,
            valid_from,
            valid_until,
            input.source_turn_id.as_deref(),
            &created_by,
            input.source_untrusted,
            &input.edges,
            &actor,
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit supersede_memory_node transaction",
            source,
        })?;
        Ok(res)
    }

    /// Creates a `pending` memory proposal (used by assistant coordinator or
    /// external ingress; NEVER creates active memory directly).
    pub async fn create_memory_proposal(
        &self,
        input: &CreateMemoryProposalInput,
    ) -> Result<MemoryProposal, StoreError> {
        let summary = validate_memory_summary(&input.summary)?;
        let body = validate_memory_body(&input.body)?;
        let canonical_key = validate_canonical_key(input.canonical_key.as_deref())?;
        let supersedes_id = match input
            .supersedes_id
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
        {
            Some(id) => Some(require_memory_node_id(id)?),
            None => None,
        };
        for e in &input.edges {
            require_memory_node_id(&e.dst_node_id)?;
            validate_edge_weight(e.weight)?;
        }
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));
        let actor = if input.actor.trim().is_empty() {
            "assistant_coordinator"
        } else {
            input.actor.trim()
        };

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin create_memory_proposal transaction",
                source,
            })?;

        let proposal_id = self.next_protocol_id("mpr")?;
        let event_id = self.next_protocol_id("evt")?;
        let kind_str = input.kind.as_str();
        let edges_json = serde_json::to_string(&input.edges).unwrap_or_else(|_| "[]".to_string());

        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_MEMORY_PROPOSAL_CREATED,
            "memory_proposal",
            &proposal_id,
            actor,
            &json!({
                "proposal_id": proposal_id,
                "kind": kind_str,
                "canonical_key": canonical_key,
                "supersedes_id": supersedes_id,
                "source_turn_id": input.source_turn_id,
                "source_untrusted": input.source_untrusted,
            }),
            now,
        )
        .await?;

        tx.execute(
            "INSERT INTO qm.memory_proposals ( \
                 proposal_id, kind, canonical_key, summary, body, edges_json, \
                 supersedes_id, state, source_turn_id, source_untrusted, created_at \
             ) VALUES ( \
                 $1, $2, $3, $4, $5, $6::text::jsonb, \
                 $7, 'pending', $8, $9, $10 \
             )",
            &[
                &proposal_id,
                &kind_str,
                &canonical_key,
                &summary,
                &body,
                &edges_json,
                &supersedes_id,
                &input.source_turn_id,
                &input.source_untrusted,
                &now,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert qm.memory_proposals row",
            source,
        })?;

        let proposal = load_memory_proposal_by_id_tx(&tx, &proposal_id)
            .await?
            .ok_or_else(|| StoreError::NotFound(format!("memory proposal {proposal_id}")))?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit create_memory_proposal transaction",
            source,
        })?;
        Ok(proposal)
    }

    /// Operator-only approval of a `pending` memory proposal.
    ///
    /// Atomically transitions the proposal to `approved`, inserts the active
    /// `memory_node`, and — if `supersedes_id` is set OR an active node already
    /// holds the same `canonical_key` — atomically marks the prior node
    /// `superseded` (`valid_until = now`) and creates a `supersedes` edge.
    pub async fn approve_memory_proposal(
        &self,
        proposal_id: &str,
        actor: &str,
        role: SessionRole,
        pin: Option<bool>,
        now: Option<SystemTime>,
    ) -> Result<ApproveMemoryProposalResult, StoreError> {
        let proposal_id = require_memory_proposal_id(proposal_id)?;
        let now = truncate_to_micros(now.unwrap_or_else(|| self.now()));
        let actor = if actor.trim().is_empty() {
            "operator"
        } else {
            actor.trim()
        };

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin approve_memory_proposal transaction",
                source,
            })?;

        let prop_row = tx
            .query_opt(
                "SELECT proposal_id, kind, canonical_key, summary, body, edges_json::text, \
                        supersedes_id, state, source_turn_id, source_untrusted, created_at, resolved_at \
                 FROM qm.memory_proposals \
                 WHERE proposal_id = $1 FOR UPDATE",
                &[&proposal_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock memory proposal for approval",
                source,
            })?;
        let Some(prop_row) = prop_row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!(
                "memory proposal {proposal_id}"
            )));
        };
        let prop = scan_memory_proposal_row(&prop_row)?;

        // Enforce pure FSM guard (rejects non-operator and terminal proposals).
        let agg = MemoryProposalAggregate {
            proposal_id: prop.proposal_id.clone(),
            state: prop.state,
            kind: prop.kind,
            canonical_key: prop.canonical_key.clone(),
            summary: prop.summary.clone(),
            body: prop.body.clone(),
            supersedes_id: prop.supersedes_id.clone(),
            source_untrusted: prop.source_untrusted,
            resolved_at: prop.resolved_at.clone(),
        };
        transition_memory_proposal(
            &agg,
            MemoryProposalCommand::Approve {
                actor: actor.to_string(),
                role,
            },
            now,
        )
        .map_err(|e| StoreError::InvalidTransition(e.to_string()))?;

        // Determine if this approval supersedes an existing active node.
        let mut prior_id = prop.supersedes_id.clone();
        if prior_id.is_none() {
            if let Some(ref key) = prop.canonical_key {
                let row = tx
                    .query_opt(
                        "SELECT node_id FROM qm.memory_nodes \
                         WHERE canonical_key = $1 AND status = 'active' LIMIT 1",
                        &[key],
                    )
                    .await
                    .map_err(|source| StoreError::Query {
                        context: "lookup active node by canonical_key on proposal approval",
                        source,
                    })?;
                if let Some(r) = row {
                    prior_id = Some(r.get(0));
                }
            }
        }

        let created_by = if prop.source_untrusted {
            "external_ingress_approved"
        } else {
            "assistant_proposed_approved"
        };

        let (new_node, superseded_node) = if let Some(ref old_id) = prior_id {
            let sup = supersede_node_in_tx(
                self,
                &tx,
                old_id,
                Some(prop.kind),
                prop.canonical_key.as_deref(),
                &prop.summary,
                &prop.body,
                None,
                pin,
                Some(1.0),
                now,
                None,
                prop.source_turn_id.as_deref(),
                created_by,
                prop.source_untrusted,
                &prop.edges,
                actor,
                now,
            )
            .await?;
            (sup.new_node, Some(sup.superseded_node))
        } else {
            let node_id = self.next_protocol_id("mem")?;
            let node_evt_id = self.next_protocol_id("evt")?;
            let kind_str = prop.kind.as_str();
            let pinned = pin.unwrap_or(false);
            let tags: Vec<String> = Vec::new();
            let _ = append_event_with_id_tx(
                &tx,
                &node_evt_id,
                EVENT_MEMORY_NODE_CREATED,
                "memory_node",
                &node_id,
                actor,
                &json!({
                    "node_id": node_id,
                    "proposal_id": proposal_id,
                    "kind": kind_str,
                    "canonical_key": prop.canonical_key,
                    "source_turn_id": prop.source_turn_id,
                    "source_untrusted": prop.source_untrusted,
                }),
                now,
            )
            .await?;

            tx.execute(
                "INSERT INTO qm.memory_nodes ( \
                     node_id, kind, canonical_key, summary, body, tags, status, pinned, \
                     confidence, valid_from, source_event_id, source_turn_id, \
                     created_by, source_untrusted, created_at, updated_at \
                 ) VALUES ( \
                     $1, $2, $3, $4, $5, $6, 'active', $7, \
                     1.0, $8, $9, $10, \
                     $11, $12, $8, $8 \
                 )",
                &[
                    &node_id,
                    &kind_str,
                    &prop.canonical_key,
                    &prop.summary,
                    &prop.body,
                    &tags,
                    &pinned,
                    &now,
                    &Some(node_evt_id.as_str()),
                    &prop.source_turn_id,
                    &created_by,
                    &prop.source_untrusted,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert memory node from approved proposal",
                source,
            })?;
            insert_edges_tx(&tx, &node_id, &prop.edges, now).await?;
            let created = load_memory_node_by_id_tx(&tx, &node_id)
                .await?
                .ok_or_else(|| StoreError::NotFound(format!("memory node {node_id}")))?;
            (created, None)
        };

        tx.execute(
            "UPDATE qm.memory_proposals SET state = 'approved', resolved_at = $2 WHERE proposal_id = $1",
            &[&proposal_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "mark memory proposal approved",
            source,
        })?;

        let prop_evt_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &prop_evt_id,
            EVENT_MEMORY_PROPOSAL_APPROVED,
            "memory_proposal",
            &proposal_id,
            actor,
            &json!({
                "proposal_id": proposal_id,
                "node_id": new_node.node_id,
                "superseded_node_id": superseded_node.as_ref().map(|n| &n.node_id),
                "source_turn_id": prop.source_turn_id,
            }),
            now,
        )
        .await?;

        let updated_prop = load_memory_proposal_by_id_tx(&tx, &proposal_id)
            .await?
            .ok_or_else(|| StoreError::NotFound(format!("memory proposal {proposal_id}")))?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit approve_memory_proposal transaction",
            source,
        })?;

        Ok(ApproveMemoryProposalResult {
            proposal: updated_prop,
            node: new_node,
            superseded_node,
        })
    }

    /// Operator-only dismissal of a `pending` memory proposal.
    pub async fn dismiss_memory_proposal(
        &self,
        proposal_id: &str,
        actor: &str,
        role: SessionRole,
        reason: &str,
        now: Option<SystemTime>,
    ) -> Result<MemoryProposal, StoreError> {
        let proposal_id = require_memory_proposal_id(proposal_id)?;
        let now = truncate_to_micros(now.unwrap_or_else(|| self.now()));
        let actor = if actor.trim().is_empty() {
            "operator"
        } else {
            actor.trim()
        };

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin dismiss_memory_proposal transaction",
                source,
            })?;

        let prop_row = tx
            .query_opt(
                "SELECT proposal_id, kind, canonical_key, summary, body, edges_json::text, \
                        supersedes_id, state, source_turn_id, source_untrusted, created_at, resolved_at \
                 FROM qm.memory_proposals \
                 WHERE proposal_id = $1 FOR UPDATE",
                &[&proposal_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock memory proposal for dismissal",
                source,
            })?;
        let Some(prop_row) = prop_row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!(
                "memory proposal {proposal_id}"
            )));
        };
        let prop = scan_memory_proposal_row(&prop_row)?;

        let agg = MemoryProposalAggregate {
            proposal_id: prop.proposal_id.clone(),
            state: prop.state,
            kind: prop.kind,
            canonical_key: prop.canonical_key.clone(),
            summary: prop.summary.clone(),
            body: prop.body.clone(),
            supersedes_id: prop.supersedes_id.clone(),
            source_untrusted: prop.source_untrusted,
            resolved_at: prop.resolved_at.clone(),
        };
        transition_memory_proposal(
            &agg,
            MemoryProposalCommand::Dismiss {
                actor: actor.to_string(),
                role,
            },
            now,
        )
        .map_err(|e| StoreError::InvalidTransition(e.to_string()))?;

        tx.execute(
            "UPDATE qm.memory_proposals SET state = 'dismissed', resolved_at = $2 WHERE proposal_id = $1",
            &[&proposal_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "mark memory proposal dismissed",
            source,
        })?;

        let event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_MEMORY_PROPOSAL_DISMISSED,
            "memory_proposal",
            &proposal_id,
            actor,
            &json!({
                "proposal_id": proposal_id,
                "reason": reason.trim(),
                "source_turn_id": prop.source_turn_id,
            }),
            now,
        )
        .await?;

        let updated = load_memory_proposal_by_id_tx(&tx, &proposal_id)
            .await?
            .ok_or_else(|| StoreError::NotFound(format!("memory proposal {proposal_id}")))?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit dismiss_memory_proposal transaction",
            source,
        })?;
        Ok(updated)
    }

    /// Records a traced on-demand progressive skill load into `qm.events`.
    pub async fn record_skill_loaded(
        &self,
        skill_name: &str,
        body_bytes: usize,
        source_turn_id: Option<&str>,
        root_correlation_id: Option<&str>,
        actor: &str,
    ) -> Result<String, StoreError> {
        let now = truncate_to_micros(self.now());
        let event_id = self.next_protocol_id("evt")?;
        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_skill_loaded transaction",
                source,
            })?;
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_SKILL_LOADED,
            "skill",
            skill_name,
            if actor.trim().is_empty() {
                "assistant_coordinator"
            } else {
                actor.trim()
            },
            &json!({
                "skill_name": skill_name,
                "body_bytes": body_bytes,
                "source_turn_id": source_turn_id,
                "root_correlation_id": root_correlation_id,
            }),
            now,
        )
        .await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_skill_loaded transaction",
            source,
        })?;
        Ok(event_id)
    }
}

// ---------------------------------------------------------------------------
// Internal Transactional Helpers
// ---------------------------------------------------------------------------

#[allow(clippy::too_many_arguments)]
async fn supersede_node_in_tx(
    writer: &WriteStore,
    tx: &Transaction<'_>,
    prior_id: &str,
    kind_override: Option<MemoryNodeKind>,
    canonical_key_override: Option<&str>,
    summary: &str,
    body: &str,
    tags_override: Option<&[String]>,
    pinned_override: Option<bool>,
    confidence_override: Option<f32>,
    valid_from: SystemTime,
    valid_until: Option<SystemTime>,
    source_turn_id: Option<&str>,
    created_by: &str,
    source_untrusted: bool,
    extra_edges: &[MemoryEdgeSpec],
    actor: &str,
    now: SystemTime,
) -> Result<SupersedeMemoryNodeResult, StoreError> {
    let Some(prior) = load_memory_node_by_id_for_update_tx(tx, prior_id).await? else {
        return Err(StoreError::NotFound(format!("memory node {prior_id}")));
    };
    if prior.status != MemoryNodeStatus::Active {
        return Err(StoreError::InvalidTransition(format!(
            "cannot supersede memory node {prior_id} in status {}",
            prior.status
        )));
    }

    let kind = kind_override.unwrap_or(prior.kind);
    let canonical_key = match canonical_key_override {
        Some(k) => validate_canonical_key(Some(k))?,
        None => prior.canonical_key.clone(),
    };
    let tags = match tags_override {
        Some(t) => normalize_memory_tags(t)?,
        None => prior.tags.clone(),
    };
    let pinned = pinned_override.unwrap_or(prior.pinned);
    let confidence = validate_memory_confidence(confidence_override.unwrap_or(prior.confidence))?;

    // 1. Mark prior node superseded + set valid_until = now BEFORE inserting replacement
    //    so the partial unique index `WHERE canonical_key IS NOT NULL AND status = 'active'`
    //    is cleanly vacated for the new active node.
    tx.execute(
        "UPDATE qm.memory_nodes \
         SET status = 'superseded', pinned = FALSE, valid_until = $2, updated_at = $2 \
         WHERE node_id = $1",
        &[&prior_id, &now],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "mark prior memory node superseded",
        source,
    })?;

    // 2. Insert replacement active node.
    let new_node_id = writer.next_protocol_id("mem")?;
    let event_id = writer.next_protocol_id("evt")?;
    let kind_str = kind.as_str();
    let _ = append_event_with_id_tx(
        tx,
        &event_id,
        EVENT_MEMORY_NODE_SUPERSEDED,
        "memory_node",
        &new_node_id,
        actor,
        &json!({
            "new_node_id": new_node_id,
            "prior_node_id": prior_id,
            "kind": kind_str,
            "canonical_key": canonical_key,
            "source_turn_id": source_turn_id,
        }),
        now,
    )
    .await?;

    tx.execute(
        "INSERT INTO qm.memory_nodes ( \
             node_id, kind, canonical_key, summary, body, tags, status, pinned, \
             confidence, valid_from, valid_until, source_event_id, source_turn_id, \
             created_by, source_untrusted, created_at, updated_at \
         ) VALUES ( \
             $1, $2, $3, $4, $5, $6, 'active', $7, \
             $8, $9, $10, $11, $12, \
             $13, $14, $15, $15 \
         )",
        &[
            &new_node_id,
            &kind_str,
            &canonical_key,
            &summary,
            &body,
            &tags,
            &pinned,
            &confidence,
            &valid_from,
            &valid_until,
            &Some(event_id.as_str()),
            &source_turn_id,
            &created_by,
            &source_untrusted,
            &now,
        ],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "insert replacement memory node",
        source,
    })?;

    // 3. Insert `supersedes` edge `(new_node_id -> prior_node_id)`.
    tx.execute(
        "INSERT INTO qm.memory_edges (src_node_id, dst_node_id, relation, weight, created_at) \
         VALUES ($1, $2, 'supersedes', 1.0, $3)",
        &[&new_node_id, &prior_id, &now],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "insert supersedes edge",
        source,
    })?;

    insert_edges_tx(tx, &new_node_id, extra_edges, now).await?;

    let new_node = load_memory_node_by_id_tx(tx, &new_node_id)
        .await?
        .ok_or_else(|| StoreError::NotFound(format!("memory node {new_node_id}")))?;
    let superseded_node = load_memory_node_by_id_tx(tx, prior_id)
        .await?
        .ok_or_else(|| StoreError::NotFound(format!("memory node {prior_id}")))?;

    Ok(SupersedeMemoryNodeResult {
        new_node,
        superseded_node,
        supersedes_edge: MemoryEdge {
            src_node_id: new_node_id,
            dst_node_id: prior_id.to_string(),
            relation: MemoryEdgeRelation::Supersedes,
            weight: 1.0,
            valid_until: None,
            created_at: format_system_time_rfc3339(now),
        },
    })
}

async fn insert_edges_tx(
    tx: &Transaction<'_>,
    src_node_id: &str,
    edges: &[MemoryEdgeSpec],
    now: SystemTime,
) -> Result<(), StoreError> {
    for edge in edges {
        let dst = require_memory_node_id(&edge.dst_node_id)?;
        if dst == src_node_id {
            continue;
        }
        let weight = validate_edge_weight(edge.weight)?;
        let rel_str = edge.relation.as_str();
        tx.execute(
            "INSERT INTO qm.memory_edges (src_node_id, dst_node_id, relation, weight, created_at) \
             VALUES ($1, $2, $3, $4, $5) \
             ON CONFLICT (src_node_id, dst_node_id, relation) DO UPDATE SET weight = EXCLUDED.weight",
            &[&src_node_id, &dst, &rel_str, &weight, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert memory edge",
            source,
        })?;
    }
    Ok(())
}

// ---------------------------------------------------------------------------
// Hybrid FTS + pg_trgm + 2-Hop Recursive CTE Search
// ---------------------------------------------------------------------------

async fn execute_hybrid_memory_search(
    client: &mut deadpool_postgres::Object,
    req: &MemorySearchRequest,
) -> Result<MemorySearchResult, StoreError> {
    let started = Instant::now();
    let query = req.query.trim().to_string();
    let limit = req.limit.clamp(1, 100) as i64;
    let as_of = truncate_to_micros(req.as_of.unwrap_or_else(SystemTime::now));
    let seeds: Vec<String> = req
        .seed_entities
        .iter()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .collect();

    // Empty query + no seed entities -> return top active bi-temporally valid nodes (pinned first).
    if query.is_empty() && seeds.is_empty() {
        let rows = if req.include_superseded {
            client
                .query(
                    "SELECT node_id, kind, canonical_key, summary, body, tags, status, pinned, \
                            confidence, valid_from, valid_until, source_event_id, source_turn_id, \
                            created_by, source_untrusted, access_count, last_accessed_at, created_at, updated_at \
                     FROM qm.memory_nodes \
                     ORDER BY pinned DESC, updated_at DESC, node_id ASC \
                     LIMIT $1",
                    &[&limit],
                )
                .await
        } else {
            client
                .query(
                    "SELECT node_id, kind, canonical_key, summary, body, tags, status, pinned, \
                            confidence, valid_from, valid_until, source_event_id, source_turn_id, \
                            created_by, source_untrusted, access_count, last_accessed_at, created_at, updated_at \
                     FROM qm.memory_nodes \
                     WHERE status = 'active' \
                       AND valid_from <= $1 \
                       AND (valid_until IS NULL OR valid_until > $1) \
                     ORDER BY pinned DESC, updated_at DESC, node_id ASC \
                     LIMIT $2",
                    &[&as_of, &limit],
                )
                .await
        }
        .map_err(|source| StoreError::Query {
            context: "list default memory search hits",
            source,
        })?;

        let mut hits = Vec::with_capacity(rows.len());
        for row in &rows {
            let node = scan_memory_node_row(row)?;
            let age_days = age_days_from(&node.updated_at, as_of);
            let score = compute_hybrid_memory_score(0.0, 0.0, 0.0, age_days, node.pinned);
            hits.push(MemorySearchHit {
                node,
                score,
                fts_rank: 0.0,
                trigram_sim: 0.0,
                graph_proximity: 0.0,
                hop_distance: 0,
                matched_via: vec!["recency".to_string()],
            });
        }
        return Ok(MemorySearchResult {
            query,
            seed_entities: seeds,
            pg_trgm_enabled: true,
            elapsed_ms: started.elapsed().as_secs_f64() * 1000.0,
            hits,
        });
    }

    let status_filter_clause = if req.include_superseded {
        "TRUE"
    } else {
        "n.status = 'active' AND n.valid_from <= $2 AND (n.valid_until IS NULL OR n.valid_until > $2)"
    };

    // Attempt the pg_trgm-accelerated query first (single MVCC snapshot, zero extra round-trips).
    // If pg_trgm is not installed on the cluster (SQLSTATE 42883 undefined_function),
    // automatically fall back to GIN tsvector + 2-hop CTE + Rust trigram scoring.
    let (rows, pg_trgm_enabled) = if query.is_empty() {
        // Seed-entity + 2-hop graph expansion only (no text query).
        let sql = format!(
            "WITH RECURSIVE \
             entity_seeds AS MATERIALIZED ( \
                 SELECT n.node_id \
                 FROM qm.memory_nodes n \
                 WHERE (n.canonical_key = ANY($2::text[]) OR n.tags && $2::text[]) \
                   AND {} \
                 LIMIT 24 \
             ), \
             graph_walk(node_id, hop, proximity, path) AS ( \
                 SELECT node_id, 0::integer, 1.0::double precision, ARRAY[node_id] \
                 FROM entity_seeds \
                 UNION ALL \
                 SELECT nxt.next_id, gw.hop + 1, \
                        LEAST(1.0::double precision, gw.proximity * CASE WHEN gw.hop = 0 THEN 0.70 ELSE 0.45 END * (0.5 + 0.5 * LEAST(1.0, nxt.weight / 10.0))), \
                        gw.path || nxt.next_id \
                 FROM graph_walk gw \
                 JOIN LATERAL ( \
                     SELECT e.dst_node_id AS next_id, e.weight::double precision AS weight \
                     FROM qm.memory_edges e \
                     WHERE e.src_node_id = gw.node_id \
                       AND e.relation <> 'supersedes' \
                       AND (e.valid_until IS NULL OR e.valid_until > $1) \
                     UNION ALL \
                     SELECT e.src_node_id AS next_id, (e.weight * 0.85)::double precision AS weight \
                     FROM qm.memory_edges e \
                     WHERE e.dst_node_id = gw.node_id \
                       AND e.relation <> 'supersedes' \
                       AND (e.valid_until IS NULL OR e.valid_until > $1) \
                 ) nxt ON TRUE \
                 JOIN qm.memory_nodes target_n ON target_n.node_id = nxt.next_id \
                 WHERE gw.hop < 2 \
                   AND NOT (nxt.next_id = ANY(gw.path)) \
                   AND target_n.status = 'active' \
                   AND target_n.valid_from <= $1 \
                   AND (target_n.valid_until IS NULL OR target_n.valid_until > $1) \
             ), \
             graph_best AS ( \
                 SELECT node_id, MIN(hop)::integer AS hop_distance, MAX(proximity)::double precision AS graph_proximity \
                 FROM graph_walk \
                 GROUP BY node_id \
             ) \
             SELECT n.node_id, n.kind, n.canonical_key, n.summary, n.body, n.tags, n.status, n.pinned, \
                    n.confidence, n.valid_from, n.valid_until, n.source_event_id, n.source_turn_id, \
                    n.created_by, n.source_untrusted, n.access_count, n.last_accessed_at, n.created_at, n.updated_at, \
                    0.0::double precision AS fts_rank, \
                    0.0::double precision AS trgm_sim, \
                    g.graph_proximity, \
                    g.hop_distance, \
                    FALSE AS matched_fts, \
                    FALSE AS matched_trgm, \
                    (es.node_id IS NOT NULL) AS matched_seed \
             FROM graph_best g \
             JOIN qm.memory_nodes n ON n.node_id = g.node_id \
             LEFT JOIN entity_seeds es ON es.node_id = g.node_id \
             ORDER BY ( \
                 0.20 * g.graph_proximity \
                 + 0.10 * exp(-GREATEST(EXTRACT(EPOCH FROM ($1 - n.updated_at)) / 86400.0, 0.0) / 30.0) \
                 + CASE WHEN n.pinned THEN 0.5 ELSE 0.0 END \
             ) DESC, n.node_id ASC \
             LIMIT $3",
            if req.include_superseded {
                "TRUE"
            } else {
                "n.status = 'active' AND n.valid_from <= $1 AND (n.valid_until IS NULL OR n.valid_until > $1)"
            }
        );
        let rows = client
            .query(&sql, &[&as_of, &seeds, &limit])
            .await
            .map_err(|source| StoreError::Query {
                context: "seed-entity 2-hop memory search",
                source,
            })?;
        (rows, true)
    } else {
        // Inline `websearch_to_tsquery('english', $1)` directly in `fts_hits` so Postgres
        // uses `idx_qm_memory_nodes_tsv` (GIN), and use GiST KNN `ORDER BY n.summary <-> $1 LIMIT 16`
        // in `trgm_hits` so trigram retrieval completes in O(log N) (~1ms on 10,000 nodes).
        let sql_trgm = format!(
            "WITH RECURSIVE \
             fts_hits AS MATERIALIZED ( \
                 SELECT n.node_id, \
                        ts_rank_cd(n.search_tsv, websearch_to_tsquery('english', $1))::double precision AS fts_rank \
                 FROM qm.memory_nodes n \
                 WHERE n.search_tsv @@ websearch_to_tsquery('english', $1) \
                   AND {status_filter_clause} \
                 ORDER BY fts_rank DESC \
                 LIMIT 32 \
             ), \
             trgm_knn AS MATERIALIZED ( \
                 SELECT n.node_id, \
                        (1.0 - (n.summary <-> $1))::double precision AS trgm_sim \
                 FROM qm.memory_nodes n \
                 WHERE {status_filter_clause} \
                 ORDER BY n.summary <-> $1 ASC \
                 LIMIT 16 \
             ), \
             trgm_hits AS ( \
                 SELECT node_id, trgm_sim FROM trgm_knn WHERE trgm_sim >= 0.20 \
             ), \
             entity_seeds AS MATERIALIZED ( \
                 SELECT n.node_id \
                 FROM qm.memory_nodes n \
                 WHERE cardinality($3::text[]) > 0 \
                   AND (n.canonical_key = ANY($3::text[]) OR n.tags && $3::text[]) \
                   AND {status_filter_clause} \
                 LIMIT 16 \
             ), \
             seed_nodes AS ( \
                 SELECT node_id FROM (SELECT node_id FROM fts_hits LIMIT 8) f \
                 UNION \
                 SELECT node_id FROM (SELECT node_id FROM trgm_hits LIMIT 8) t \
                 UNION \
                 SELECT node_id FROM entity_seeds \
             ), \
             graph_walk(node_id, hop, proximity, path) AS ( \
                 SELECT node_id, 0::integer, 1.0::double precision, ARRAY[node_id] \
                 FROM seed_nodes \
                 UNION ALL \
                 SELECT nxt.next_id, gw.hop + 1, \
                        LEAST(1.0::double precision, gw.proximity * CASE WHEN gw.hop = 0 THEN 0.70 ELSE 0.45 END * (0.5 + 0.5 * LEAST(1.0, nxt.weight / 10.0))), \
                        gw.path || nxt.next_id \
                 FROM graph_walk gw \
                 JOIN LATERAL ( \
                     SELECT e.dst_node_id AS next_id, e.weight::double precision AS weight \
                     FROM qm.memory_edges e \
                     WHERE e.src_node_id = gw.node_id \
                       AND e.relation <> 'supersedes' \
                       AND (e.valid_until IS NULL OR e.valid_until > $2) \
                     UNION ALL \
                     SELECT e.src_node_id AS next_id, (e.weight * 0.85)::double precision AS weight \
                     FROM qm.memory_edges e \
                     WHERE e.dst_node_id = gw.node_id \
                       AND e.relation <> 'supersedes' \
                       AND (e.valid_until IS NULL OR e.valid_until > $2) \
                 ) nxt ON TRUE \
                 JOIN qm.memory_nodes target_n ON target_n.node_id = nxt.next_id \
                 WHERE gw.hop < 2 \
                   AND NOT (nxt.next_id = ANY(gw.path)) \
                   AND target_n.status = 'active' \
                   AND target_n.valid_from <= $2 \
                   AND (target_n.valid_until IS NULL OR target_n.valid_until > $2) \
             ), \
             graph_best AS ( \
                 SELECT node_id, MIN(hop)::integer AS hop_distance, MAX(proximity)::double precision AS graph_proximity \
                 FROM graph_walk \
                 GROUP BY node_id \
             ), \
             candidate_ids AS ( \
                 SELECT node_id FROM fts_hits \
                 UNION \
                 SELECT node_id FROM trgm_hits \
                 UNION \
                 SELECT node_id FROM graph_best \
             ) \
             SELECT n.node_id, n.kind, n.canonical_key, n.summary, n.body, n.tags, n.status, n.pinned, \
                    n.confidence, n.valid_from, n.valid_until, n.source_event_id, n.source_turn_id, \
                    n.created_by, n.source_untrusted, n.access_count, n.last_accessed_at, n.created_at, n.updated_at, \
                    COALESCE(f.fts_rank, ts_rank_cd(n.search_tsv, websearch_to_tsquery('english', $1))::double precision) AS fts_rank, \
                    COALESCE(t.trgm_sim, similarity(n.summary, $1)::double precision) AS trgm_sim, \
                    COALESCE(g.graph_proximity, 0.0::double precision) AS graph_proximity, \
                    COALESCE(g.hop_distance, 0::integer) AS hop_distance, \
                    (f.node_id IS NOT NULL) AS matched_fts, \
                    (t.node_id IS NOT NULL) AS matched_trgm, \
                    (es.node_id IS NOT NULL) AS matched_seed \
             FROM candidate_ids c \
             JOIN qm.memory_nodes n ON n.node_id = c.node_id \
             LEFT JOIN fts_hits f ON f.node_id = c.node_id \
             LEFT JOIN trgm_hits t ON t.node_id = c.node_id \
             LEFT JOIN entity_seeds es ON es.node_id = c.node_id \
             LEFT JOIN graph_best g ON g.node_id = c.node_id \
             ORDER BY ( \
                 0.45 * COALESCE(f.fts_rank, ts_rank_cd(n.search_tsv, websearch_to_tsquery('english', $1))::double precision) \
                 + 0.25 * COALESCE(t.trgm_sim, similarity(n.summary, $1)::double precision) \
                 + 0.20 * COALESCE(g.graph_proximity, 0.0::double precision) \
                 + 0.10 * exp(-GREATEST(EXTRACT(EPOCH FROM ($2 - n.updated_at)) / 86400.0, 0.0) / 30.0) \
                 + CASE WHEN n.pinned THEN 0.5 ELSE 0.0 END \
             ) DESC, n.node_id ASC \
             LIMIT $4"
        );

        match client
            .query(&sql_trgm, &[&query, &as_of, &seeds, &limit])
            .await
        {
            Ok(rows) => (rows, true),
            Err(err)
                if err
                    .code()
                    .is_some_and(|c| c.code() == "42883" || c.code() == "42704") =>
            {
                // Graceful fallback when `pg_trgm` extension is not installed on the cluster.
                let sql_fallback = format!(
                    "WITH RECURSIVE \
                     fts_hits AS MATERIALIZED ( \
                         SELECT n.node_id, \
                                ts_rank_cd(n.search_tsv, websearch_to_tsquery('english', $1))::double precision AS fts_rank \
                         FROM qm.memory_nodes n \
                         WHERE n.search_tsv @@ websearch_to_tsquery('english', $1) \
                           AND {status_filter_clause} \
                         ORDER BY fts_rank DESC \
                         LIMIT 32 \
                     ), \
                     entity_seeds AS MATERIALIZED ( \
                         SELECT n.node_id \
                         FROM qm.memory_nodes n \
                         WHERE cardinality($3::text[]) > 0 \
                           AND (n.canonical_key = ANY($3::text[]) OR n.tags && $3::text[]) \
                           AND {status_filter_clause} \
                         LIMIT 16 \
                     ), \
                     seed_nodes AS ( \
                         SELECT node_id FROM (SELECT node_id FROM fts_hits LIMIT 8) f \
                         UNION \
                         SELECT node_id FROM entity_seeds \
                     ), \
                     graph_walk(node_id, hop, proximity, path) AS ( \
                         SELECT node_id, 0::integer, 1.0::double precision, ARRAY[node_id] \
                         FROM seed_nodes \
                         UNION ALL \
                         SELECT nxt.next_id, gw.hop + 1, \
                                LEAST(1.0::double precision, gw.proximity * CASE WHEN gw.hop = 0 THEN 0.70 ELSE 0.45 END * (0.5 + 0.5 * LEAST(1.0, nxt.weight / 10.0))), \
                                gw.path || nxt.next_id \
                         FROM graph_walk gw \
                         JOIN LATERAL ( \
                             SELECT e.dst_node_id AS next_id, e.weight::double precision AS weight \
                             FROM qm.memory_edges e \
                             WHERE e.src_node_id = gw.node_id \
                               AND e.relation <> 'supersedes' \
                               AND (e.valid_until IS NULL OR e.valid_until > $2) \
                             UNION ALL \
                             SELECT e.src_node_id AS next_id, (e.weight * 0.85)::double precision AS weight \
                             FROM qm.memory_edges e \
                             WHERE e.dst_node_id = gw.node_id \
                               AND e.relation <> 'supersedes' \
                               AND (e.valid_until IS NULL OR e.valid_until > $2) \
                         ) nxt ON TRUE \
                         JOIN qm.memory_nodes target_n ON target_n.node_id = nxt.next_id \
                         WHERE gw.hop < 2 \
                           AND NOT (nxt.next_id = ANY(gw.path)) \
                           AND target_n.status = 'active' \
                           AND target_n.valid_from <= $2 \
                           AND (target_n.valid_until IS NULL OR target_n.valid_until > $2) \
                     ), \
                     graph_best AS ( \
                         SELECT node_id, MIN(hop)::integer AS hop_distance, MAX(proximity)::double precision AS graph_proximity \
                         FROM graph_walk \
                         GROUP BY node_id \
                     ), \
                     candidate_ids AS ( \
                         SELECT node_id FROM fts_hits \
                         UNION \
                         SELECT node_id FROM graph_best \
                     ) \
                     SELECT n.node_id, n.kind, n.canonical_key, n.summary, n.body, n.tags, n.status, n.pinned, \
                            n.confidence, n.valid_from, n.valid_until, n.source_event_id, n.source_turn_id, \
                            n.created_by, n.source_untrusted, n.access_count, n.last_accessed_at, n.created_at, n.updated_at, \
                            COALESCE(f.fts_rank, 0.0::double precision) AS fts_rank, \
                            0.0::double precision AS trgm_sim, \
                            COALESCE(g.graph_proximity, 0.0::double precision) AS graph_proximity, \
                            COALESCE(g.hop_distance, 0::integer) AS hop_distance, \
                            (f.node_id IS NOT NULL) AS matched_fts, \
                            FALSE AS matched_trgm, \
                            (es.node_id IS NOT NULL) AS matched_seed \
                     FROM candidate_ids c \
                     JOIN qm.memory_nodes n ON n.node_id = c.node_id \
                     LEFT JOIN fts_hits f ON f.node_id = c.node_id \
                     LEFT JOIN entity_seeds es ON es.node_id = c.node_id \
                     LEFT JOIN graph_best g ON g.node_id = c.node_id \
                     LIMIT $4"
                );
                let fallback_limit = (limit * 3).min(200);
                let rows = client
                    .query(&sql_fallback, &[&query, &as_of, &seeds, &fallback_limit])
                    .await
                    .map_err(|source| StoreError::Query {
                        context: "hybrid memory search (tsvector fallback)",
                        source,
                    })?;
                (rows, false)
            }
            Err(source) => {
                return Err(StoreError::Query {
                    context: "hybrid memory search (pg_trgm enabled)",
                    source,
                });
            }
        }
    };

    let mut hits = Vec::with_capacity(rows.len());
    for row in &rows {
        let node = scan_memory_node_row(row)?;
        let fts_rank: f64 = row.get(19);
        let mut trgm_sim: f64 = row.get(20);
        let graph_proximity: f64 = row.get(21);
        let hop_distance: i32 = row.get(22);
        let matched_fts: bool = row.get(23);
        let matched_trgm: bool = row.get(24);
        let matched_seed: bool = row.get(25);

        if !pg_trgm_enabled && !query.is_empty() {
            trgm_sim = trigram_similarity(&node.summary, &query);
        }

        let age_days = age_days_from(&node.updated_at, as_of);
        let score =
            compute_hybrid_memory_score(fts_rank, trgm_sim, graph_proximity, age_days, node.pinned);

        let mut matched_via = Vec::new();
        if matched_fts {
            matched_via.push("fts".to_string());
        }
        if matched_trgm || (!pg_trgm_enabled && trgm_sim >= 0.25) {
            matched_via.push("trigram".to_string());
        }
        if matched_seed {
            matched_via.push("seed_entity".to_string());
        }
        if hop_distance > 0 {
            matched_via.push(format!("graph_{hop_distance}hop"));
        }

        hits.push(MemorySearchHit {
            node,
            score,
            fts_rank,
            trigram_sim: trgm_sim,
            graph_proximity,
            hop_distance: hop_distance.clamp(0, 2) as u8,
            matched_via,
        });
    }

    hits.sort_by(|a, b| {
        b.score
            .total_cmp(&a.score)
            .then_with(|| a.node.node_id.cmp(&b.node.node_id))
    });
    hits.truncate(req.limit.clamp(1, 100));

    Ok(MemorySearchResult {
        query,
        seed_entities: seeds,
        pg_trgm_enabled,
        elapsed_ms: started.elapsed().as_secs_f64() * 1000.0,
        hits,
    })
}

fn age_days_from(updated_at_iso: &str, as_of: SystemTime) -> f64 {
    let Ok(updated) = parse_rfc3339_utc(updated_at_iso) else {
        return 0.0;
    };
    as_of
        .duration_since(updated)
        .map(|d| d.as_secs_f64() / 86_400.0)
        .unwrap_or(0.0)
}

// ---------------------------------------------------------------------------
// Read Helpers & Row Scanners
// ---------------------------------------------------------------------------

async fn fetch_memory_node_detail(
    client: &mut deadpool_postgres::Object,
    node_id: &str,
) -> Result<MemoryNodeDetail, StoreError> {
    let node_id = require_memory_node_id(node_id)?;
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin get_memory_node_detail transaction",
            source,
        })?;

    let Some(node) = load_memory_node_by_id_tx(&tx, &node_id).await? else {
        tx.rollback().await.ok();
        return Err(StoreError::NotFound(format!("memory node {node_id}")));
    };

    let out_rows = tx
        .query(
            "SELECT src_node_id, dst_node_id, relation, weight, valid_until, created_at \
             FROM qm.memory_edges WHERE src_node_id = $1 ORDER BY created_at DESC",
            &[&node_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load outgoing memory edges",
            source,
        })?;
    let outgoing_edges: Vec<MemoryEdge> = out_rows
        .iter()
        .map(scan_memory_edge_row)
        .collect::<Result<Vec<_>, _>>()?;

    let in_rows = tx
        .query(
            "SELECT src_node_id, dst_node_id, relation, weight, valid_until, created_at \
             FROM qm.memory_edges WHERE dst_node_id = $1 ORDER BY created_at DESC",
            &[&node_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load incoming memory edges",
            source,
        })?;
    let incoming_edges: Vec<MemoryEdge> = in_rows
        .iter()
        .map(scan_memory_edge_row)
        .collect::<Result<Vec<_>, _>>()?;

    // Walk supersession chain both backward (older superseded nodes) and forward (newer replacements).
    let history_rows = tx
        .query(
            "WITH RECURSIVE chain(node_id, depth) AS ( \
                 SELECT $1::text, 0 \
                 UNION \
                 SELECT CASE WHEN e.src_node_id = c.node_id THEN e.dst_node_id ELSE e.src_node_id END, c.depth + 1 \
                 FROM chain c \
                 JOIN qm.memory_edges e ON e.relation = 'supersedes' \
                  AND (e.src_node_id = c.node_id OR e.dst_node_id = c.node_id) \
                 WHERE c.depth < 20 \
             ) \
             SELECT n.node_id, n.kind, n.canonical_key, n.summary, n.body, n.tags, n.status, n.pinned, \
                    n.confidence, n.valid_from, n.valid_until, n.source_event_id, n.source_turn_id, \
                    n.created_by, n.source_untrusted, n.access_count, n.last_accessed_at, n.created_at, n.updated_at \
             FROM (SELECT DISTINCT node_id FROM chain) ch \
             JOIN qm.memory_nodes n ON n.node_id = ch.node_id \
             ORDER BY n.created_at DESC, n.node_id ASC",
            &[&node_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load supersession history chain",
            source,
        })?;
    let supersession_history: Vec<MemoryNode> = history_rows
        .iter()
        .map(scan_memory_node_row)
        .collect::<Result<Vec<_>, _>>()?;

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit get_memory_node_detail transaction",
        source,
    })?;

    Ok(MemoryNodeDetail {
        node,
        outgoing_edges,
        incoming_edges,
        supersession_history,
    })
}

async fn fetch_memory_nodes(
    client: &mut deadpool_postgres::Object,
    filter: &MemoryListFilter,
) -> Result<Vec<MemoryNode>, StoreError> {
    let limit = if filter.limit <= 0 {
        50
    } else {
        filter.limit.clamp(1, 500)
    };
    let kind_str = filter.kind.map(|k| k.as_str().to_string());
    let status_str = match filter.status {
        Some(s) => Some(s.as_str().to_string()),
        None if !filter.include_superseded => Some("active".to_string()),
        None => None,
    };

    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin list_memory_nodes transaction",
            source,
        })?;
    let rows = tx
        .query(
            "SELECT node_id, kind, canonical_key, summary, body, tags, status, pinned, \
                    confidence, valid_from, valid_until, source_event_id, source_turn_id, \
                    created_by, source_untrusted, access_count, last_accessed_at, created_at, updated_at \
             FROM qm.memory_nodes \
             WHERE ($1::text IS NULL OR kind = $1) \
               AND ($2::text IS NULL OR status = $2) \
               AND (NOT $3 OR pinned = TRUE) \
             ORDER BY pinned DESC, updated_at DESC, node_id ASC \
             LIMIT $4",
            &[&kind_str, &status_str, &filter.pinned_only, &limit],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list qm.memory_nodes",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit list_memory_nodes transaction",
        source,
    })?;

    rows.iter().map(scan_memory_node_row).collect()
}

async fn fetch_pinned_memory_nodes(
    client: &mut deadpool_postgres::Object,
    as_of: SystemTime,
    limit: i64,
) -> Result<Vec<MemoryNode>, StoreError> {
    let limit = limit.clamp(1, 64);
    let as_of = truncate_to_micros(as_of);
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin list_pinned_memory_nodes transaction",
            source,
        })?;
    // Deterministic ordering by `(canonical_key, node_id)` keeps Tier 0 byte-identical across rotations.
    let rows = tx
        .query(
            "SELECT node_id, kind, canonical_key, summary, body, tags, status, pinned, \
                    confidence, valid_from, valid_until, source_event_id, source_turn_id, \
                    created_by, source_untrusted, access_count, last_accessed_at, created_at, updated_at \
             FROM qm.memory_nodes \
             WHERE status = 'active' \
               AND pinned = TRUE \
               AND valid_from <= $1 \
               AND (valid_until IS NULL OR valid_until > $1) \
             ORDER BY canonical_key ASC NULLS LAST, node_id ASC \
             LIMIT $2",
            &[&as_of, &limit],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list pinned memory nodes",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit list_pinned_memory_nodes transaction",
        source,
    })?;
    rows.iter().map(scan_memory_node_row).collect()
}

async fn fetch_memory_proposals(
    client: &mut deadpool_postgres::Object,
    state: Option<MemoryProposalState>,
    limit: i64,
) -> Result<Vec<MemoryProposal>, StoreError> {
    let limit = if limit <= 0 { 50 } else { limit.clamp(1, 200) };
    let state_str = state.map(|s| s.as_str().to_string());
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin list_memory_proposals transaction",
            source,
        })?;
    let rows = tx
        .query(
            "SELECT proposal_id, kind, canonical_key, summary, body, edges_json::text, \
                    supersedes_id, state, source_turn_id, source_untrusted, created_at, resolved_at \
             FROM qm.memory_proposals \
             WHERE ($1::text IS NULL OR state = $1) \
             ORDER BY CASE WHEN state = 'pending' THEN 0 ELSE 1 END, created_at DESC, proposal_id ASC \
             LIMIT $2",
            &[&state_str, &limit],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list qm.memory_proposals",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit list_memory_proposals transaction",
        source,
    })?;
    rows.iter().map(scan_memory_proposal_row).collect()
}

async fn load_memory_node_by_id_tx(
    tx: &Transaction<'_>,
    node_id: &str,
) -> Result<Option<MemoryNode>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT node_id, kind, canonical_key, summary, body, tags, status, pinned, \
                    confidence, valid_from, valid_until, source_event_id, source_turn_id, \
                    created_by, source_untrusted, access_count, last_accessed_at, created_at, updated_at \
             FROM qm.memory_nodes WHERE node_id = $1",
            &[&node_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load memory node by id",
            source,
        })?;
    row.as_ref().map(scan_memory_node_row).transpose()
}

async fn load_memory_node_by_id_for_update_tx(
    tx: &Transaction<'_>,
    node_id: &str,
) -> Result<Option<MemoryNode>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT node_id, kind, canonical_key, summary, body, tags, status, pinned, \
                    confidence, valid_from, valid_until, source_event_id, source_turn_id, \
                    created_by, source_untrusted, access_count, last_accessed_at, created_at, updated_at \
             FROM qm.memory_nodes WHERE node_id = $1 FOR UPDATE",
            &[&node_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "lock memory node by id",
            source,
        })?;
    row.as_ref().map(scan_memory_node_row).transpose()
}

async fn load_memory_proposal_by_id_tx(
    tx: &Transaction<'_>,
    proposal_id: &str,
) -> Result<Option<MemoryProposal>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT proposal_id, kind, canonical_key, summary, body, edges_json::text, \
                    supersedes_id, state, source_turn_id, source_untrusted, created_at, resolved_at \
             FROM qm.memory_proposals WHERE proposal_id = $1",
            &[&proposal_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load memory proposal by id",
            source,
        })?;
    row.as_ref().map(scan_memory_proposal_row).transpose()
}

fn scan_memory_node_row(row: &Row) -> Result<MemoryNode, StoreError> {
    let kind_raw: String = row.get(1);
    let status_raw: String = row.get(6);
    let valid_from: SystemTime = row.get(9);
    let valid_until: Option<SystemTime> = row.get(10);
    let last_accessed_at: Option<SystemTime> = row.get(16);
    let created_at: SystemTime = row.get(17);
    let updated_at: SystemTime = row.get(18);
    Ok(MemoryNode {
        node_id: row.get(0),
        kind: MemoryNodeKind::parse(&kind_raw)?,
        canonical_key: row.get(2),
        summary: row.get(3),
        body: row.get(4),
        tags: row.get(5),
        status: MemoryNodeStatus::parse(&status_raw)?,
        pinned: row.get(7),
        confidence: row.get(8),
        valid_from: format_system_time_rfc3339(valid_from),
        valid_until: valid_until.map(format_system_time_rfc3339),
        source_event_id: row.get(11),
        source_turn_id: row.get(12),
        created_by: row.get(13),
        source_untrusted: row.get(14),
        access_count: row.get(15),
        last_accessed_at: last_accessed_at.map(format_system_time_rfc3339),
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
    })
}

fn scan_memory_edge_row(row: &Row) -> Result<MemoryEdge, StoreError> {
    let rel_raw: String = row.get(2);
    let valid_until: Option<SystemTime> = row.get(4);
    let created_at: SystemTime = row.get(5);
    Ok(MemoryEdge {
        src_node_id: row.get(0),
        dst_node_id: row.get(1),
        relation: MemoryEdgeRelation::parse(&rel_raw)?,
        weight: row.get(3),
        valid_until: valid_until.map(format_system_time_rfc3339),
        created_at: format_system_time_rfc3339(created_at),
    })
}

fn scan_memory_proposal_row(row: &Row) -> Result<MemoryProposal, StoreError> {
    let kind_raw: String = row.get(1);
    let edges_raw: String = row.get(5);
    let state_raw: String = row.get(7);
    let created_at: SystemTime = row.get(10);
    let resolved_at: Option<SystemTime> = row.get(11);
    let edges: Vec<MemoryEdgeSpec> = serde_json::from_str(&edges_raw).unwrap_or_default();
    Ok(MemoryProposal {
        proposal_id: row.get(0),
        kind: MemoryNodeKind::parse(&kind_raw)?,
        canonical_key: row.get(2),
        summary: row.get(3),
        body: row.get(4),
        edges,
        supersedes_id: row.get(6),
        state: MemoryProposalState::parse(&state_raw)?,
        source_turn_id: row.get(8),
        source_untrusted: row.get(9),
        created_at: format_system_time_rfc3339(created_at),
        resolved_at: resolved_at.map(format_system_time_rfc3339),
    })
}

// Suppress unused imports if only needed by future extensions.
#[allow(dead_code)]
fn _keep_collections_imports(_: BTreeMap<String, BTreeSet<String>>) {}
