//! Pure zero-I/O task dependency DAG engine (`TaskDag`).
//!
//! Computes:
//! - Readiness (open, `task_kind == task`, unclaimed, unheld, no held/blocked
//!   ancestor, zero unresolved local or `external:` blockers).
//! - Effective priority inheritance (`eff_prio(u) = min(prio(u), min_{v in dependents(u)} eff_prio(v))`)
//!   via reverse topological dynamic programming so low-priority blockers of
//!   high-priority work bubble to the top of `quartermaster ready`.
//! - Critical-path depth & direct/transitive unblock fan-out scores for
//!   critical-path scheduling.
//! - Unblock cascade computation when closing a task (`close` reports newly
//!   unblocked dependents and any open child tasks).
//! - Graph anomaly detection (dependency cycles, hierarchy cycles, open
//!   children under closed parents, and parent/child cross-blocking).

use std::collections::{HashMap, HashSet, VecDeque};

use serde::{Deserialize, Serialize};

use crate::state::{TaskKind, TaskStatus};

/// Compact task node projection fed into [`TaskDag::build`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DagTaskNode {
    pub id: String,
    pub status: TaskStatus,
    pub priority: i32,
    pub task_kind: TaskKind,
    pub repo: Option<String>,
    pub parent_id: Option<String>,
    /// True when the task currently holds a non-expired claim.
    pub claimed: bool,
    /// True when the task currently has a non-expired hold.
    pub held: bool,
    /// RFC 3339 creation timestamp used as deterministic tie-breaker.
    pub created_at: String,
}

/// One `dep_type = 'blocks'` dependency edge: `task_id` is blocked by
/// `depends_on_task_id` (local) or `depends_on_external` (`external:...`).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DagBlockEdge {
    pub task_id: String,
    pub depends_on_task_id: Option<String>,
    pub depends_on_external: Option<String>,
}

/// Scheduling metadata for one ready task ranked by [`TaskDag::ready_ranked`].
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RankedReadyTask {
    pub task_id: String,
    pub priority: i32,
    pub effective_priority: i32,
    pub critical_path_depth: u32,
    pub direct_unblocks_count: u32,
    pub transitive_dependents_count: u32,
}

/// Impact preview / post-close cascade computed by [`TaskDag::unblock_cascade`].
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct UnblockCascade {
    /// Non-closed tasks whose last remaining unresolved `blocks` dependency is
    /// the closing task (no other non-closed local or external blockers remain).
    pub unblocked_task_ids: Vec<String>,
    /// Subset of `unblocked_task_ids` that are immediately ready to work
    /// (`open`, `task_kind == task`, unclaimed, unheld, no held/blocked ancestor).
    pub newly_ready_task_ids: Vec<String>,
    /// Non-closed direct children of the closing task (surfaced as a warning
    /// when closing a parent epic with open children).
    pub open_child_ids: Vec<String>,
}

/// Structural anomalies detected across the coupled dependency + hierarchy graph.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct DagAnomalies {
    /// Task IDs participating in or downstream of a `blocks` cycle among non-closed tasks.
    pub dependency_cycle_nodes: Vec<String>,
    /// Task IDs participating in a `parent_id` cycle.
    pub parent_cycle_nodes: Vec<String>,
    /// `(child_id, closed_parent_id)` pairs where a non-closed task sits under a closed parent.
    pub open_children_under_closed_parent: Vec<(String, String)>,
    /// `(task_id, blocker_id)` pairs where a `blocks` edge directly opposes or duplicates a parent-child link.
    pub parent_child_cross_edges: Vec<(String, String)>,
}

impl DagAnomalies {
    pub fn is_empty(&self) -> bool {
        self.dependency_cycle_nodes.is_empty()
            && self.parent_cycle_nodes.is_empty()
            && self.open_children_under_closed_parent.is_empty()
            && self.parent_child_cross_edges.is_empty()
    }
}

/// Compact indexed DAG of tasks and their `blocks` dependencies plus `parent_id`
/// hierarchy links.
#[derive(Debug, Clone)]
pub struct TaskDag {
    nodes: Vec<DagTaskNode>,
    id_to_idx: HashMap<String, u32>,
    /// For node `u`: local blocker indices `b` (`u` depends on `b`).
    blockers: Vec<Vec<u32>>,
    /// For node `b`: local dependent indices `u` (`u` depends on `b`).
    dependents: Vec<Vec<u32>>,
    /// For node `u`: count of `external:` blockers.
    external_blocker_count: Vec<u32>,
    /// For node `u`: count of currently unresolved blockers (non-closed local + external).
    unresolved_blocker_count: Vec<u32>,
    /// For node `u`: whether any ancestor via `parent_id` is held or `blocked`.
    ancestor_held_or_blocked: Vec<bool>,
    /// Inherited effective priority (`min(prio(u), min_{v in active dependents} eff_prio(v))`).
    effective_priority: Vec<i32>,
    /// Longest chain length of non-closed tasks starting at `u` (leaf = 1, closed = 0).
    critical_path_depth: Vec<u32>,
    /// Number of non-closed dependents whose ONLY remaining unresolved blocker is `u`.
    direct_unblocks_count: Vec<u32>,
    /// Number of distinct non-closed transitive downstream dependents of `u`.
    transitive_dependents_count: Vec<u32>,
    /// Direct children indices (`child.parent_id == u.id`).
    children: Vec<Vec<u32>>,
    /// Nodes remaining with non-zero in-degree in reverse Kahn pass (cycle participation).
    cycle_nodes: Vec<u32>,
}

impl TaskDag {
    /// Builds a [`TaskDag`] in O(V + E) time and precomputes readiness,
    /// effective priority inheritance, critical-path depth, and fan-out scores.
    pub fn build(nodes: Vec<DagTaskNode>, block_edges: &[DagBlockEdge]) -> Self {
        let n = nodes.len();
        let mut id_to_idx = HashMap::with_capacity(n);
        for (i, node) in nodes.iter().enumerate() {
            id_to_idx.insert(node.id.clone(), i as u32);
        }

        let mut blockers: Vec<Vec<u32>> = vec![Vec::new(); n];
        let mut dependents: Vec<Vec<u32>> = vec![Vec::new(); n];
        let mut external_blocker_count: Vec<u32> = vec![0; n];
        let mut seen_local_edges: HashSet<(u32, u32)> = HashSet::with_capacity(block_edges.len());

        for edge in block_edges {
            let Some(&u) = id_to_idx.get(&edge.task_id) else {
                continue;
            };
            if edge
                .depends_on_external
                .as_deref()
                .is_some_and(|s| !s.trim().is_empty())
            {
                external_blocker_count[u as usize] =
                    external_blocker_count[u as usize].saturating_add(1);
                continue;
            }
            if let Some(ref dep_id) = edge.depends_on_task_id {
                if let Some(&b) = id_to_idx.get(dep_id) {
                    if u != b && seen_local_edges.insert((u, b)) {
                        blockers[u as usize].push(b);
                        dependents[b as usize].push(u);
                    }
                } else {
                    // Local blocker missing from node set (e.g., not loaded or dangling):
                    // treat defensively as an unresolved blocker only if not known closed.
                    // Callers loading all non-closed tasks omit closed blockers intentionally,
                    // so missing local blockers mean the blocker is already closed!
                }
            }
        }

        // Compute children adjacency from parent_id.
        let mut children: Vec<Vec<u32>> = vec![Vec::new(); n];
        for (i, node) in nodes.iter().enumerate() {
            if let Some(ref pid) = node.parent_id {
                if let Some(&pidx) = id_to_idx.get(pid) {
                    if pidx != i as u32 {
                        children[pidx as usize].push(i as u32);
                    }
                }
            }
        }

        // Compute unresolved_blocker_count for each node.
        let mut unresolved_blocker_count = vec![0u32; n];
        for i in 0..n {
            let local_open = blockers[i]
                .iter()
                .filter(|&&b| nodes[b as usize].status != TaskStatus::Closed)
                .count() as u32;
            unresolved_blocker_count[i] = local_open.saturating_add(external_blocker_count[i]);
        }

        // Compute ancestor_held_or_blocked with cycle protection (depth <= 64).
        let mut ancestor_held_or_blocked = vec![false; n];
        for i in 0..n {
            let mut visited = HashSet::new();
            visited.insert(i as u32);
            let mut cur_parent = nodes[i].parent_id.as_deref();
            let mut depth = 0usize;
            while let Some(pid) = cur_parent {
                if depth >= 64 {
                    break;
                }
                let Some(&pidx) = id_to_idx.get(pid) else {
                    break;
                };
                if !visited.insert(pidx) {
                    break;
                }
                let pnode = &nodes[pidx as usize];
                if pnode.held || pnode.status == TaskStatus::Blocked {
                    ancestor_held_or_blocked[i] = true;
                    break;
                }
                cur_parent = pnode.parent_id.as_deref();
                depth += 1;
            }
        }

        // Reverse topological DP on non-closed subgraph:
        // Edges go blocker b -> dependent u. Out-degree of b is number of non-closed dependents.
        // We peel nodes with out_degree == 0 (sinks/leaves) first so every dependent v of b
        // is processed before b.
        let mut active_out_deg = vec![0u32; n];
        for (b, deps) in dependents.iter().enumerate() {
            if nodes[b].status == TaskStatus::Closed {
                continue;
            }
            let count = deps
                .iter()
                .filter(|&&u| nodes[u as usize].status != TaskStatus::Closed)
                .count() as u32;
            active_out_deg[b] = count;
        }

        let mut queue = VecDeque::new();
        for (i, node) in nodes.iter().enumerate() {
            if node.status != TaskStatus::Closed && active_out_deg[i] == 0 {
                queue.push_back(i as u32);
            }
        }

        let mut effective_priority: Vec<i32> = nodes.iter().map(|node| node.priority).collect();
        let mut critical_path_depth: Vec<u32> = nodes
            .iter()
            .map(|node| u32::from(node.status != TaskStatus::Closed))
            .collect();
        let mut processed = vec![false; n];

        while let Some(u) = queue.pop_front() {
            let ui = u as usize;
            processed[ui] = true;
            // Compute DP from non-closed dependents (which are already finalized).
            let mut best_prio = nodes[ui].priority;
            let mut max_dep_depth = 0u32;
            for &v in &dependents[ui] {
                let vi = v as usize;
                if nodes[vi].status == TaskStatus::Closed {
                    continue;
                }
                best_prio = best_prio.min(effective_priority[vi]);
                max_dep_depth = max_dep_depth.max(critical_path_depth[vi]);
            }
            effective_priority[ui] = best_prio;
            critical_path_depth[ui] = 1u32.saturating_add(max_dep_depth);

            for &b in &blockers[ui] {
                let bi = b as usize;
                if nodes[bi].status == TaskStatus::Closed {
                    continue;
                }
                if active_out_deg[bi] > 0 {
                    active_out_deg[bi] -= 1;
                    if active_out_deg[bi] == 0 {
                        queue.push_back(b);
                    }
                }
            }
        }

        let mut cycle_nodes = Vec::new();
        for (i, node) in nodes.iter().enumerate() {
            if node.status != TaskStatus::Closed && !processed[i] {
                cycle_nodes.push(i as u32);
            }
        }

        // Compute direct_unblocks_count and transitive_dependents_count for each non-closed node.
        let mut direct_unblocks_count = vec![0u32; n];
        let mut transitive_dependents_count = vec![0u32; n];
        let mut visit_mark = vec![0u32; n];
        let mut current_mark = 0u32;
        let mut bfs = VecDeque::new();

        for i in 0..n {
            if nodes[i].status == TaskStatus::Closed {
                continue;
            }
            // Direct unblocks: non-closed dependents whose ONLY unresolved blocker is `i`
            // (and have 0 external blockers).
            let direct = dependents[i]
                .iter()
                .filter(|&&u| {
                    let ui = u as usize;
                    nodes[ui].status != TaskStatus::Closed
                        && external_blocker_count[ui] == 0
                        && unresolved_blocker_count[ui] == 1
                })
                .count() as u32;
            direct_unblocks_count[i] = direct;

            // Transitive non-closed dependents count via bounded BFS.
            current_mark = current_mark.wrapping_add(1);
            if current_mark == 0 {
                visit_mark.fill(0);
                current_mark = 1;
            }
            visit_mark[i] = current_mark;
            bfs.clear();
            bfs.push_back(i as u32);
            let mut reachable = 0u32;
            while let Some(cur) = bfs.pop_front() {
                for &v in &dependents[cur as usize] {
                    let vi = v as usize;
                    if nodes[vi].status == TaskStatus::Closed || visit_mark[vi] == current_mark {
                        continue;
                    }
                    visit_mark[vi] = current_mark;
                    reachable = reachable.saturating_add(1);
                    bfs.push_back(v);
                }
            }
            transitive_dependents_count[i] = reachable;
        }

        Self {
            nodes,
            id_to_idx,
            blockers,
            dependents,
            external_blocker_count,
            unresolved_blocker_count,
            ancestor_held_or_blocked,
            effective_priority,
            critical_path_depth,
            direct_unblocks_count,
            transitive_dependents_count,
            children,
            cycle_nodes,
        }
    }

    /// Number of nodes indexed in the DAG.
    pub fn len(&self) -> usize {
        self.nodes.len()
    }

    pub fn is_empty(&self) -> bool {
        self.nodes.is_empty()
    }

    /// Looks up the indexed [`DagTaskNode`] for `task_id`.
    pub fn node(&self, task_id: &str) -> Option<&DagTaskNode> {
        let &idx = self.id_to_idx.get(task_id)?;
        self.nodes.get(idx as usize)
    }

    /// Returns whether `task_id` is currently ready to work.
    pub fn is_ready(&self, task_id: &str) -> bool {
        let Some(&idx) = self.id_to_idx.get(task_id) else {
            return false;
        };
        self.is_ready_idx(idx as usize)
    }

    fn is_ready_idx(&self, idx: usize) -> bool {
        let node = &self.nodes[idx];
        node.status == TaskStatus::Open
            && node.task_kind == TaskKind::Task
            && !node.claimed
            && !node.held
            && !self.ancestor_held_or_blocked[idx]
            && self.unresolved_blocker_count[idx] == 0
    }

    /// Returns scheduling metadata for a single task ID, if present.
    pub fn ranking_for(&self, task_id: &str) -> Option<RankedReadyTask> {
        let &idx = self.id_to_idx.get(task_id)?;
        let i = idx as usize;
        Some(RankedReadyTask {
            task_id: self.nodes[i].id.clone(),
            priority: self.nodes[i].priority,
            effective_priority: self.effective_priority[i],
            critical_path_depth: self.critical_path_depth[i],
            direct_unblocks_count: self.direct_unblocks_count[i],
            transitive_dependents_count: self.transitive_dependents_count[i],
        })
    }

    /// Returns all ready tasks (optionally filtered by `repo`) ordered by
    /// critical-path scheduling priority:
    /// `(effective_priority ASC, critical_path_depth DESC, direct_unblocks_count DESC,
    ///   transitive_dependents_count DESC, own priority ASC, created_at ASC, id ASC)`.
    pub fn ready_ranked(&self, repo: Option<&str>) -> Vec<RankedReadyTask> {
        let repo_filter = repo.map(str::trim).filter(|s| !s.is_empty());
        let mut indices: Vec<usize> = (0..self.nodes.len())
            .filter(|&i| {
                if !self.is_ready_idx(i) {
                    return false;
                }
                match repo_filter {
                    Some(r) => self.nodes[i].repo.as_deref() == Some(r),
                    None => true,
                }
            })
            .collect();

        indices.sort_by(|&a, &b| {
            self.effective_priority[a]
                .cmp(&self.effective_priority[b])
                .then_with(|| self.critical_path_depth[b].cmp(&self.critical_path_depth[a]))
                .then_with(|| self.direct_unblocks_count[b].cmp(&self.direct_unblocks_count[a]))
                .then_with(|| {
                    self.transitive_dependents_count[b].cmp(&self.transitive_dependents_count[a])
                })
                .then_with(|| self.nodes[a].priority.cmp(&self.nodes[b].priority))
                .then_with(|| self.nodes[a].created_at.cmp(&self.nodes[b].created_at))
                .then_with(|| self.nodes[a].id.cmp(&self.nodes[b].id))
        });

        indices
            .into_iter()
            .map(|i| RankedReadyTask {
                task_id: self.nodes[i].id.clone(),
                priority: self.nodes[i].priority,
                effective_priority: self.effective_priority[i],
                critical_path_depth: self.critical_path_depth[i],
                direct_unblocks_count: self.direct_unblocks_count[i],
                transitive_dependents_count: self.transitive_dependents_count[i],
            })
            .collect()
    }

    /// Computes which tasks become newly unblocked if `closing_task_id` closes
    /// (works both immediately BEFORE closing when the node is still non-closed,
    /// and immediately AFTER closing when the node's status is already `Closed`).
    pub fn unblock_cascade(&self, closing_task_id: &str) -> UnblockCascade {
        let Some(&idx) = self.id_to_idx.get(closing_task_id) else {
            return UnblockCascade::default();
        };
        let ci = idx as usize;
        let already_closed = self.nodes[ci].status == TaskStatus::Closed;

        let mut unblocked_indices: Vec<usize> = Vec::new();
        for &dep in &self.dependents[ci] {
            let di = dep as usize;
            let dnode = &self.nodes[di];
            if dnode.status == TaskStatus::Closed {
                continue;
            }
            if self.external_blocker_count[di] > 0 {
                continue;
            }
            let remaining_other_blockers = if already_closed {
                self.unresolved_blocker_count[di]
            } else {
                self.unresolved_blocker_count[di].saturating_sub(1)
            };
            if remaining_other_blockers == 0 {
                unblocked_indices.push(di);
            }
        }

        unblocked_indices.sort_by(|&a, &b| {
            self.effective_priority[a]
                .cmp(&self.effective_priority[b])
                .then_with(|| self.nodes[a].priority.cmp(&self.nodes[b].priority))
                .then_with(|| self.nodes[a].created_at.cmp(&self.nodes[b].created_at))
                .then_with(|| self.nodes[a].id.cmp(&self.nodes[b].id))
        });

        let mut unblocked_task_ids = Vec::with_capacity(unblocked_indices.len());
        let mut newly_ready_task_ids = Vec::new();
        for di in unblocked_indices {
            let dnode = &self.nodes[di];
            unblocked_task_ids.push(dnode.id.clone());
            if dnode.status == TaskStatus::Open
                && dnode.task_kind == TaskKind::Task
                && !dnode.claimed
                && !dnode.held
                && !self.ancestor_held_or_blocked[di]
            {
                newly_ready_task_ids.push(dnode.id.clone());
            }
        }

        let mut open_child_ids: Vec<String> = self.children[ci]
            .iter()
            .filter_map(|&ch| {
                let cnode = &self.nodes[ch as usize];
                (cnode.status != TaskStatus::Closed).then(|| cnode.id.clone())
            })
            .collect();
        open_child_ids.sort();

        UnblockCascade {
            unblocked_task_ids,
            newly_ready_task_ids,
            open_child_ids,
        }
    }

    /// Scans the coupled dependency and hierarchy graphs for structural anomalies.
    pub fn detect_anomalies(&self) -> DagAnomalies {
        let mut dependency_cycle_nodes: Vec<String> = self
            .cycle_nodes
            .iter()
            .map(|&i| self.nodes[i as usize].id.clone())
            .collect();
        dependency_cycle_nodes.sort();

        // Detect parent_id cycles.
        let mut parent_cycle_set = HashSet::new();
        for i in 0..self.nodes.len() {
            let mut visited = HashSet::new();
            let mut cur = Some(i as u32);
            while let Some(c) = cur {
                if !visited.insert(c) {
                    parent_cycle_set.insert(self.nodes[c as usize].id.clone());
                    break;
                }
                cur = self.nodes[c as usize]
                    .parent_id
                    .as_deref()
                    .and_then(|pid| self.id_to_idx.get(pid).copied());
            }
        }
        let mut parent_cycle_nodes: Vec<String> = parent_cycle_set.into_iter().collect();
        parent_cycle_nodes.sort();

        // Detect open children under closed parents.
        let mut open_children_under_closed_parent = Vec::new();
        for node in &self.nodes {
            if node.status == TaskStatus::Closed {
                continue;
            }
            if let Some(ref pid) = node.parent_id {
                if let Some(&pidx) = self.id_to_idx.get(pid) {
                    if self.nodes[pidx as usize].status == TaskStatus::Closed {
                        open_children_under_closed_parent.push((node.id.clone(), pid.clone()));
                    }
                }
            }
        }
        open_children_under_closed_parent.sort();

        // Detect parent-child cross-edges (parent blocked by child or child blocked by parent).
        let mut parent_child_cross_edges = Vec::new();
        for (u, u_blockers) in self.blockers.iter().enumerate() {
            let u_node = &self.nodes[u];
            for &b in u_blockers {
                let b_node = &self.nodes[b as usize];
                let child_blocked_by_parent = u_node.parent_id.as_deref() == Some(&b_node.id);
                let parent_blocked_by_child = b_node.parent_id.as_deref() == Some(&u_node.id);
                if child_blocked_by_parent || parent_blocked_by_child {
                    parent_child_cross_edges.push((u_node.id.clone(), b_node.id.clone()));
                }
            }
        }
        parent_child_cross_edges.sort();

        DagAnomalies {
            dependency_cycle_nodes,
            parent_cycle_nodes,
            open_children_under_closed_parent,
            parent_child_cross_edges,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn node(id: &str, status: TaskStatus, priority: i32, created: &str) -> DagTaskNode {
        DagTaskNode {
            id: id.to_string(),
            status,
            priority,
            task_kind: TaskKind::Task,
            repo: Some("repo-a".to_string()),
            parent_id: None,
            claimed: false,
            held: false,
            created_at: created.to_string(),
        }
    }

    fn local_edge(task_id: &str, blocker_id: &str) -> DagBlockEdge {
        DagBlockEdge {
            task_id: task_id.to_string(),
            depends_on_task_id: Some(blocker_id.to_string()),
            depends_on_external: None,
        }
    }

    fn external_edge(task_id: &str, ext: &str) -> DagBlockEdge {
        DagBlockEdge {
            task_id: task_id.to_string(),
            depends_on_task_id: None,
            depends_on_external: Some(ext.to_string()),
        }
    }

    #[test]
    fn effective_priority_inheritance_bubbles_p3_blocker_of_p0_above_p2_leaf() {
        // t-blocker is P3, blocking t-critical (P0).
        // t-leaf is an unrelated P2 leaf created earlier.
        let nodes = vec![
            node("t-leaf", TaskStatus::Open, 2, "2026-01-01T00:00:00Z"),
            node("t-blocker", TaskStatus::Open, 3, "2026-01-02T00:00:00Z"),
            node("t-critical", TaskStatus::Open, 0, "2026-01-03T00:00:00Z"),
        ];
        let edges = vec![local_edge("t-critical", "t-blocker")];
        let dag = TaskDag::build(nodes, &edges);

        let ranked = dag.ready_ranked(None);
        assert_eq!(ranked.len(), 2);
        assert_eq!(ranked[0].task_id, "t-blocker");
        assert_eq!(ranked[0].priority, 3);
        assert_eq!(ranked[0].effective_priority, 0);
        assert_eq!(ranked[0].critical_path_depth, 2);
        assert_eq!(ranked[0].direct_unblocks_count, 1);
        assert_eq!(ranked[1].task_id, "t-leaf");
        assert_eq!(ranked[1].effective_priority, 2);
        assert_eq!(ranked[1].critical_path_depth, 1);
    }

    #[test]
    fn critical_path_depth_and_fanout_break_same_priority_ties() {
        // All P2:
        // chain-1 -> chain-2 -> chain-3 (depth 3)
        // fan-root -> fan-a, fan-b (depth 2, unblocks 2)
        // solo (depth 1, created earliest)
        let nodes = vec![
            node("t-solo", TaskStatus::Open, 2, "2026-01-01T00:00:00Z"),
            node("t-fan-root", TaskStatus::Open, 2, "2026-01-02T00:00:00Z"),
            node("t-fan-a", TaskStatus::Open, 2, "2026-01-02T00:01:00Z"),
            node("t-fan-b", TaskStatus::Open, 2, "2026-01-02T00:02:00Z"),
            node("t-chain-1", TaskStatus::Open, 2, "2026-01-03T00:00:00Z"),
            node("t-chain-2", TaskStatus::Open, 2, "2026-01-03T00:01:00Z"),
            node("t-chain-3", TaskStatus::Open, 2, "2026-01-03T00:02:00Z"),
        ];
        let edges = vec![
            local_edge("t-fan-a", "t-fan-root"),
            local_edge("t-fan-b", "t-fan-root"),
            local_edge("t-chain-2", "t-chain-1"),
            local_edge("t-chain-3", "t-chain-2"),
        ];
        let dag = TaskDag::build(nodes, &edges);

        let ranked = dag.ready_ranked(None);
        let ids: Vec<&str> = ranked.iter().map(|r| r.task_id.as_str()).collect();
        assert_eq!(ids, vec!["t-chain-1", "t-fan-root", "t-solo"]);
        assert_eq!(ranked[0].critical_path_depth, 3);
        assert_eq!(ranked[0].transitive_dependents_count, 2);
        assert_eq!(ranked[1].direct_unblocks_count, 2);
    }

    #[test]
    fn external_blockers_claims_holds_ancestors_and_helpers_exclude_from_ready() {
        let mut claimed = node("t-claimed", TaskStatus::Open, 0, "2026-01-01T00:00:00Z");
        claimed.claimed = true;

        let mut held_parent = node("t-parent", TaskStatus::Open, 1, "2026-01-01T00:00:00Z");
        held_parent.held = true;

        let mut child_of_held = node("t-child", TaskStatus::Open, 0, "2026-01-01T00:00:00Z");
        child_of_held.parent_id = Some("t-parent".to_string());

        let mut helper = node("t-helper", TaskStatus::Open, 0, "2026-01-01T00:00:00Z");
        helper.task_kind = TaskKind::InternalReviewHelper;

        let ext_blocked = node("t-ext", TaskStatus::Open, 0, "2026-01-01T00:00:00Z");
        let ready = node("t-ready", TaskStatus::Open, 2, "2026-01-01T00:00:00Z");

        let dag = TaskDag::build(
            vec![
                claimed,
                held_parent,
                child_of_held,
                helper,
                ext_blocked,
                ready,
            ],
            &[external_edge("t-ext", "external:INF-999")],
        );
        let ranked = dag.ready_ranked(None);
        assert_eq!(ranked.len(), 1);
        assert_eq!(ranked[0].task_id, "t-ready");
    }

    #[test]
    fn unblock_cascade_identifies_newly_unblocked_dependents_and_open_children() {
        let mut child = node("t-child-open", TaskStatus::Open, 2, "2026-01-02T00:00:00Z");
        child.parent_id = Some("t-a".to_string());

        let nodes = vec![
            node("t-a", TaskStatus::InProgress, 1, "2026-01-01T00:00:00Z"),
            node("t-b", TaskStatus::Open, 1, "2026-01-01T00:01:00Z"),
            node("t-c", TaskStatus::Open, 2, "2026-01-01T00:02:00Z"),
            node("t-d", TaskStatus::Open, 2, "2026-01-01T00:03:00Z"),
            node("t-other", TaskStatus::Open, 2, "2026-01-01T00:04:00Z"),
            child,
        ];
        // t-b depends only on t-a -> unblocked when t-a closes.
        // t-c depends on t-a AND t-other -> still blocked by t-other.
        // t-d depends on t-a AND external:INF-1 -> still blocked by external.
        let edges = vec![
            local_edge("t-b", "t-a"),
            local_edge("t-c", "t-a"),
            local_edge("t-c", "t-other"),
            local_edge("t-d", "t-a"),
            external_edge("t-d", "external:INF-1"),
        ];
        let dag = TaskDag::build(nodes, &edges);

        let cascade = dag.unblock_cascade("t-a");
        assert_eq!(cascade.unblocked_task_ids, vec!["t-b"]);
        assert_eq!(cascade.newly_ready_task_ids, vec!["t-b"]);
        assert_eq!(cascade.open_child_ids, vec!["t-child-open"]);
    }

    #[test]
    fn detect_anomalies_finds_cycles_and_orphan_open_children() {
        let mut child = node("t-orphan", TaskStatus::Open, 2, "2026-01-01T00:00:00Z");
        child.parent_id = Some("t-closed-parent".to_string());

        let nodes = vec![
            node("t-x", TaskStatus::Open, 2, "2026-01-01T00:00:00Z"),
            node("t-y", TaskStatus::Open, 2, "2026-01-01T00:00:00Z"),
            node(
                "t-closed-parent",
                TaskStatus::Closed,
                2,
                "2026-01-01T00:00:00Z",
            ),
            child,
        ];
        let edges = vec![local_edge("t-x", "t-y"), local_edge("t-y", "t-x")];
        let dag = TaskDag::build(nodes, &edges);

        let anomalies = dag.detect_anomalies();
        assert_eq!(anomalies.dependency_cycle_nodes, vec!["t-x", "t-y"]);
        assert_eq!(
            anomalies.open_children_under_closed_parent,
            vec![("t-orphan".to_string(), "t-closed-parent".to_string())]
        );
    }
}
