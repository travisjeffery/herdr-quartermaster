//! Deterministic Simulation Testing (DST) world for Sprint 4 bi-temporal
//! memory graph, operator-only proposal approvals, transactional supersession,
//! and 2-hop active graph expansion.

use std::collections::{BTreeMap, BTreeSet};
use std::time::{Duration, SystemTime};

use qm_core::{
    expand_two_hop_graph, format_system_time_rfc3339, transition_memory_proposal, Clock, IdSource,
    MemoryEdge, MemoryEdgeRelation, MemoryNode, MemoryNodeKind, MemoryNodeStatus, MemoryProposal,
    MemoryProposalAggregate, MemoryProposalCommand, MemoryProposalState, SessionRole,
};

use crate::clock::SimClock;
use crate::ids::SimIdSource;

/// Fuzzable action on [`SimMemoryWorld`].
#[derive(Debug, Clone)]
pub enum SimMemoryAction {
    CreateOperatorNode {
        key_idx: Option<u8>,
        pinned: bool,
        ttl_secs: Option<u64>,
    },
    ProposeMemory {
        key_idx: Option<u8>,
        supersede_idx: Option<usize>,
        source_untrusted: bool,
    },
    AttemptIllegalProposalApprove {
        proposal_idx: usize,
        role_idx: u8,
    },
    ApproveProposalAsOperator {
        proposal_idx: usize,
        pin: bool,
    },
    DismissProposalAsOperator {
        proposal_idx: usize,
    },
    SupersedeNode {
        node_idx: usize,
    },
    AddEdge {
        src_idx: usize,
        dst_idx: usize,
        rel_idx: u8,
    },
    RunActiveRetrieval {
        seed_idx: usize,
    },
    AdvanceClock {
        secs: u64,
    },
}

/// Deterministic in-memory model of the bi-temporal memory graph checking
/// invariants M1–M4 after every step.
pub struct SimMemoryWorld {
    pub clock: SimClock,
    pub ids: SimIdSource,
    pub nodes: Vec<MemoryNode>,
    pub edges: Vec<MemoryEdge>,
    pub proposals: Vec<MemoryProposal>,
    pub operator_approved_nodes: BTreeSet<String>,
    pub illegal_approvals_rejected: usize,
}

impl SimMemoryWorld {
    pub fn new(seed: u64) -> Self {
        Self {
            clock: SimClock::new(1_798_200_000),
            ids: SimIdSource::new(seed),
            nodes: Vec::new(),
            edges: Vec::new(),
            proposals: Vec::new(),
            operator_approved_nodes: BTreeSet::new(),
            illegal_approvals_rejected: 0,
        }
    }

    fn key_for(idx: Option<u8>) -> Option<String> {
        idx.map(|i| format!("pref:key_{}", i % 6))
    }

    pub fn step(&mut self, action: SimMemoryAction) -> Result<(), String> {
        let now = self.clock.now();
        match action {
            SimMemoryAction::CreateOperatorNode {
                key_idx,
                pinned,
                ttl_secs,
            } => {
                let key = Self::key_for(key_idx);
                if let Some(ref k) = key {
                    if self.nodes.iter().any(|n| {
                        n.status == MemoryNodeStatus::Active
                            && n.canonical_key.as_deref() == Some(k.as_str())
                    }) {
                        // Unique active canonical_key conflict -> safely rejected.
                        self.assert_invariants()?;
                        return Ok(());
                    }
                }
                let node_id = self.ids.next_protocol_id("mem").unwrap();
                let node = MemoryNode {
                    node_id: node_id.clone(),
                    kind: MemoryNodeKind::Preference,
                    canonical_key: key,
                    summary: format!("Operator node {node_id}"),
                    body: String::new(),
                    tags: Vec::new(),
                    status: MemoryNodeStatus::Active,
                    pinned,
                    confidence: 1.0,
                    valid_from: format_system_time_rfc3339(now),
                    valid_until: ttl_secs
                        .map(|s| format_system_time_rfc3339(now + Duration::from_secs(s))),
                    source_event_id: None,
                    source_turn_id: None,
                    created_by: "operator".into(),
                    source_untrusted: false,
                    access_count: 0,
                    last_accessed_at: None,
                    created_at: format_system_time_rfc3339(now),
                    updated_at: format_system_time_rfc3339(now),
                };
                self.operator_approved_nodes.insert(node_id);
                self.nodes.push(node);
            }
            SimMemoryAction::ProposeMemory {
                key_idx,
                supersede_idx,
                source_untrusted,
            } => {
                let supersedes_id = supersede_idx.and_then(|idx| {
                    if self.nodes.is_empty() {
                        None
                    } else {
                        Some(self.nodes[idx % self.nodes.len()].node_id.clone())
                    }
                });
                let pid = self.ids.next_protocol_id("mpr").unwrap();
                self.proposals.push(MemoryProposal {
                    proposal_id: pid.clone(),
                    kind: MemoryNodeKind::Preference,
                    canonical_key: Self::key_for(key_idx),
                    summary: format!("Proposed memory {pid}"),
                    body: String::new(),
                    edges: Vec::new(),
                    supersedes_id,
                    state: MemoryProposalState::Pending,
                    source_turn_id: None,
                    source_untrusted,
                    created_at: format_system_time_rfc3339(now),
                    resolved_at: None,
                });
            }
            SimMemoryAction::AttemptIllegalProposalApprove {
                proposal_idx,
                role_idx,
            } => {
                if !self.proposals.is_empty() {
                    let p = &self.proposals[proposal_idx % self.proposals.len()];
                    let role = match role_idx % 3 {
                        0 => SessionRole::AssistantCoordinator,
                        1 => SessionRole::Worker,
                        _ => SessionRole::Reviewer,
                    };
                    let agg = MemoryProposalAggregate {
                        proposal_id: p.proposal_id.clone(),
                        state: p.state,
                        kind: p.kind,
                        canonical_key: p.canonical_key.clone(),
                        summary: p.summary.clone(),
                        body: p.body.clone(),
                        supersedes_id: p.supersedes_id.clone(),
                        source_untrusted: p.source_untrusted,
                        resolved_at: p.resolved_at.clone(),
                    };
                    let res = transition_memory_proposal(
                        &agg,
                        MemoryProposalCommand::Approve {
                            actor: "non-operator".into(),
                            role,
                        },
                        now,
                    );
                    if res.is_ok() {
                        return Err(format!(
                            "M1 violated: non-operator role {:?} approved proposal {}",
                            role, p.proposal_id
                        ));
                    }
                    self.illegal_approvals_rejected += 1;
                }
            }
            SimMemoryAction::ApproveProposalAsOperator { proposal_idx, pin } => {
                if !self.proposals.is_empty() {
                    let idx = proposal_idx % self.proposals.len();
                    let prop = self.proposals[idx].clone();
                    if prop.state != MemoryProposalState::Pending {
                        self.assert_invariants()?;
                        return Ok(());
                    }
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
                    let tr = transition_memory_proposal(
                        &agg,
                        MemoryProposalCommand::Approve {
                            actor: "tj".into(),
                            role: SessionRole::Operator,
                        },
                        now,
                    )
                    .map_err(|e| e.to_string())?;

                    // Resolve prior active node if explicit supersedes_id (must be active) or matching canonical_key.
                    let explicit_prior = prop.supersedes_id.clone();
                    if let Some(ref pid) = explicit_prior {
                        let is_active = self
                            .nodes
                            .iter()
                            .any(|n| n.node_id == *pid && n.status == MemoryNodeStatus::Active);
                        if !is_active {
                            // Cannot supersede an already superseded node -> safely refused.
                            self.assert_invariants()?;
                            return Ok(());
                        }
                    }

                    // Determine effective canonical_key and any colliding active node.
                    let key_from_prior = explicit_prior.as_deref().and_then(|pid| {
                        self.nodes
                            .iter()
                            .find(|n| n.node_id == pid)
                            .and_then(|n| n.canonical_key.clone())
                    });
                    let eff_key = prop.canonical_key.clone().or(key_from_prior);
                    let prior_by_key = eff_key.as_deref().and_then(|k| {
                        self.nodes
                            .iter()
                            .find(|n| {
                                n.status == MemoryNodeStatus::Active
                                    && n.canonical_key.as_deref() == Some(k)
                            })
                            .map(|n| n.node_id.clone())
                    });

                    // If explicit prior differs from active node holding eff_key, refuse to violate uniqueness.
                    if let (Some(ref exp), Some(ref by_k)) = (&explicit_prior, &prior_by_key) {
                        if exp != by_k {
                            self.assert_invariants()?;
                            return Ok(());
                        }
                    }

                    let target_prior = explicit_prior.or(prior_by_key);
                    let new_id = self.ids.next_protocol_id("mem").unwrap();

                    if let Some(ref pid) = target_prior {
                        if let Some(old) = self.nodes.iter_mut().find(|n| n.node_id == *pid) {
                            old.status = MemoryNodeStatus::Superseded;
                            old.pinned = false;
                            old.valid_until = Some(format_system_time_rfc3339(now));
                            old.updated_at = format_system_time_rfc3339(now);
                        }
                        self.edges.push(MemoryEdge {
                            src_node_id: new_id.clone(),
                            dst_node_id: pid.clone(),
                            relation: MemoryEdgeRelation::Supersedes,
                            weight: 1.0,
                            valid_until: None,
                            created_at: format_system_time_rfc3339(now),
                        });
                    }

                    self.nodes.push(MemoryNode {
                        node_id: new_id.clone(),
                        kind: prop.kind,
                        canonical_key: eff_key,
                        summary: prop.summary,
                        body: prop.body,
                        tags: Vec::new(),
                        status: MemoryNodeStatus::Active,
                        pinned: pin,
                        confidence: 1.0,
                        valid_from: format_system_time_rfc3339(now),
                        valid_until: None,
                        source_event_id: None,
                        source_turn_id: None,
                        created_by: if prop.source_untrusted {
                            "external_ingress_approved".into()
                        } else {
                            "assistant_proposed_approved".into()
                        },
                        source_untrusted: prop.source_untrusted,
                        access_count: 0,
                        last_accessed_at: None,
                        created_at: format_system_time_rfc3339(now),
                        updated_at: format_system_time_rfc3339(now),
                    });
                    self.operator_approved_nodes.insert(new_id);
                    self.proposals[idx].state = tr.proposal.state;
                    self.proposals[idx].resolved_at = tr.proposal.resolved_at;
                }
            }
            SimMemoryAction::DismissProposalAsOperator { proposal_idx } => {
                if !self.proposals.is_empty() {
                    let idx = proposal_idx % self.proposals.len();
                    if self.proposals[idx].state == MemoryProposalState::Pending {
                        self.proposals[idx].state = MemoryProposalState::Dismissed;
                        self.proposals[idx].resolved_at = Some(format_system_time_rfc3339(now));
                    }
                }
            }
            SimMemoryAction::SupersedeNode { node_idx } => {
                if !self.nodes.is_empty() {
                    let idx = node_idx % self.nodes.len();
                    if self.nodes[idx].status == MemoryNodeStatus::Active {
                        let prior_id = self.nodes[idx].node_id.clone();
                        let prior_key = self.nodes[idx].canonical_key.clone();
                        let prior_pinned = self.nodes[idx].pinned;
                        self.nodes[idx].status = MemoryNodeStatus::Superseded;
                        self.nodes[idx].pinned = false;
                        self.nodes[idx].valid_until = Some(format_system_time_rfc3339(now));
                        self.nodes[idx].updated_at = format_system_time_rfc3339(now);

                        let new_id = self.ids.next_protocol_id("mem").unwrap();
                        self.nodes.push(MemoryNode {
                            node_id: new_id.clone(),
                            kind: MemoryNodeKind::Preference,
                            canonical_key: prior_key,
                            summary: format!("Supersedes {prior_id}"),
                            body: String::new(),
                            tags: Vec::new(),
                            status: MemoryNodeStatus::Active,
                            pinned: prior_pinned,
                            confidence: 1.0,
                            valid_from: format_system_time_rfc3339(now),
                            valid_until: None,
                            source_event_id: None,
                            source_turn_id: None,
                            created_by: "operator".into(),
                            source_untrusted: false,
                            access_count: 0,
                            last_accessed_at: None,
                            created_at: format_system_time_rfc3339(now),
                            updated_at: format_system_time_rfc3339(now),
                        });
                        self.operator_approved_nodes.insert(new_id.clone());
                        self.edges.push(MemoryEdge {
                            src_node_id: new_id,
                            dst_node_id: prior_id,
                            relation: MemoryEdgeRelation::Supersedes,
                            weight: 1.0,
                            valid_until: None,
                            created_at: format_system_time_rfc3339(now),
                        });
                    }
                }
            }
            SimMemoryAction::AddEdge {
                src_idx,
                dst_idx,
                rel_idx,
            } => {
                if self.nodes.len() >= 2 {
                    let s = self.nodes[src_idx % self.nodes.len()].node_id.clone();
                    let d = self.nodes[dst_idx % self.nodes.len()].node_id.clone();
                    if s != d {
                        let rel = match rel_idx % 4 {
                            0 => MemoryEdgeRelation::RelatesTo,
                            1 => MemoryEdgeRelation::AppliesTo,
                            2 => MemoryEdgeRelation::Owns,
                            _ => MemoryEdgeRelation::MemberOf,
                        };
                        if !self
                            .edges
                            .iter()
                            .any(|e| e.src_node_id == s && e.dst_node_id == d && e.relation == rel)
                        {
                            self.edges.push(MemoryEdge {
                                src_node_id: s,
                                dst_node_id: d,
                                relation: rel,
                                weight: 2.0,
                                valid_until: None,
                                created_at: format_system_time_rfc3339(now),
                            });
                        }
                    }
                }
            }
            SimMemoryAction::RunActiveRetrieval { seed_idx } => {
                if !self.nodes.is_empty() {
                    let active_ids = self.valid_active_ids(now);
                    let seed = self.nodes[seed_idx % self.nodes.len()].node_id.clone();
                    let expanded = expand_two_hop_graph(&[seed], &self.edges, &active_ids, now, 2);
                    for id in expanded.keys() {
                        let Some(node) = self.nodes.iter().find(|n| n.node_id == *id) else {
                            return Err(format!("M3 violated: unknown node {id} in retrieval"));
                        };
                        if !node.is_valid_at(now) {
                            return Err(format!(
                                "M3 violated: inactive/expired node {id} surfaced in retrieval"
                            ));
                        }
                    }
                }
            }
            SimMemoryAction::AdvanceClock { secs } => {
                self.clock.advance(Duration::from_secs(secs));
            }
        }

        self.assert_invariants()
    }

    fn valid_active_ids(&self, now: SystemTime) -> BTreeSet<String> {
        self.nodes
            .iter()
            .filter(|n| n.is_valid_at(now))
            .map(|n| n.node_id.clone())
            .collect()
    }

    pub fn assert_invariants(&self) -> Result<(), String> {
        // M1: Every active memory node was created or approved by an operator.
        for node in &self.nodes {
            if !self.operator_approved_nodes.contains(&node.node_id) {
                return Err(format!(
                    "M1 violated: memory node {} became active without operator approval",
                    node.node_id
                ));
            }
        }

        // M2: At most one active node per canonical_key.
        let mut active_keys: BTreeMap<&str, &str> = BTreeMap::new();
        for node in &self.nodes {
            if node.status == MemoryNodeStatus::Active {
                if let Some(ref k) = node.canonical_key {
                    if let Some(prev) = active_keys.insert(k.as_str(), node.node_id.as_str()) {
                        return Err(format!(
                            "M2 violated: duplicate active canonical_key {k:?} on {prev} and {}",
                            node.node_id
                        ));
                    }
                }
            }
        }

        // M3: Superseded nodes are never pinned and always carry valid_until.
        for node in &self.nodes {
            if node.status == MemoryNodeStatus::Superseded {
                if node.pinned {
                    return Err(format!(
                        "M3 violated: superseded node {} remained pinned",
                        node.node_id
                    ));
                }
                if node.valid_until.is_none() {
                    return Err(format!(
                        "M3 violated: superseded node {} missing valid_until",
                        node.node_id
                    ));
                }
            }
        }

        // M4: `supersedes` directed graph is strictly acyclic.
        let mut sup_adj: BTreeMap<&str, Vec<&str>> = BTreeMap::new();
        for e in &self.edges {
            if e.relation == MemoryEdgeRelation::Supersedes {
                sup_adj
                    .entry(e.src_node_id.as_str())
                    .or_default()
                    .push(e.dst_node_id.as_str());
            }
        }
        let mut state: BTreeMap<&str, u8> = BTreeMap::new();
        for &start in sup_adj.keys() {
            if has_cycle(start, &sup_adj, &mut state) {
                return Err(format!(
                    "M4 violated: cycle detected in supersedes graph at {start}"
                ));
            }
        }

        Ok(())
    }

    /// Compact deterministic state digest for bit-identical seed replay checks.
    pub fn state_snapshot(&self) -> String {
        let mut out = String::new();
        for n in &self.nodes {
            out.push_str(&format!(
                "N:{}:{}:{:?}:{}:{:?}\n",
                n.node_id,
                n.status.as_str(),
                n.canonical_key,
                n.pinned,
                n.valid_until
            ));
        }
        for p in &self.proposals {
            out.push_str(&format!("P:{}:{}\n", p.proposal_id, p.state.as_str()));
        }
        for e in &self.edges {
            out.push_str(&format!(
                "E:{}->{}:{}\n",
                e.src_node_id,
                e.dst_node_id,
                e.relation.as_str()
            ));
        }
        out
    }
}

fn has_cycle<'a>(
    node: &'a str,
    adj: &BTreeMap<&'a str, Vec<&'a str>>,
    state: &mut BTreeMap<&'a str, u8>,
) -> bool {
    match state.get(node).copied().unwrap_or(0) {
        1 => return true,
        2 => return false,
        _ => {}
    }
    state.insert(node, 1);
    if let Some(nexts) = adj.get(node) {
        for &n in nexts {
            if has_cycle(n, adj, state) {
                return true;
            }
        }
    }
    state.insert(node, 2);
    false
}
