//! Token/character-budgeted context assembly (`ContextAssembler`) with a
//! byte-identical Tier 0 static prefix for prompt-cache stability across
//! disposable session rotations and parallel lanes.

use qm_core::{
    truncate_head_tail, CarryRing, OpenDecision, ParallelFoldback, RankedReadyTask,
    DEFAULT_ASSISTANT_CONTEXT_BUDGET_CHARS,
};

/// Byte-identical Tier 0 cache-stable static system prompt prefix.
pub const STATIC_SYSTEM_PREFIX: &str = "\
You are the Quartermaster Desk Assistant running in Coordinator role (assistant_coordinator).
Hard operating boundaries:
- Never approve your own drafts, attest task closes, or claim external sends without mechanical verification.
- Never access or recommend break-glass IAM / admitter services or print session tokens / secrets.
- Never invoke external send/write tools directly (Slack, GitHub comment/review/merge, Linear, Notion, Gmail). Instead, emit a fenced ```quartermaster-draft JSON block with {\"connector\",\"tool_name\",\"arguments\",\"target_summary\",\"rationale\"} (optional \"task_id\") so the host policy engine creates a PendingReview draft for human approval.
- Keep responses concise, factual, and grounded in observed task and tool state.
- When delegating work to Herdr workers, hand off cleanly and conclude the turn.";

/// Compact summary of a recently resolved decision for `[quartermaster.desk-settled]`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SettledDecisionSummary {
    pub id: String,
    pub subject: String,
    pub answer: String,
    pub resolved_at: String,
}

/// Dynamic inputs packed into Tier 1 context for a single turn.
#[derive(Debug, Clone, Default)]
pub struct ContextInputs {
    pub carry: CarryRing,
    pub foldbacks: Vec<ParallelFoldback>,
    pub settled_decisions: Vec<SettledDecisionSummary>,
    pub ready_tasks: Vec<RankedReadyTask>,
    pub open_decisions: Vec<OpenDecision>,
    pub user_message: String,
    pub reply_to_excerpt: Option<String>,
}

/// Assembled Tier 0 + Tier 1 prompt payload ready for an [`crate::AssistantRunner`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AssembledContext {
    pub system_prompt: String,
    pub user_prompt: String,
    pub total_chars: usize,
    pub folded_lane_count: usize,
}

/// Assembles prompts with a byte-identical Tier 0 static prefix and a strictly
/// character-budgeted Tier 1 block containing:
/// - `carry` ring (last 3 operator exchanges + latest automated turn)
/// - `[quartermaster.desk-settled]`
/// - `[quartermaster.desk-lanes]` (un-folded parallel summaries)
/// - `TaskDag` ready-ranked summary & open decisions
#[derive(Debug, Clone)]
pub struct ContextAssembler {
    static_prefix: String,
    budget_chars: usize,
}

impl Default for ContextAssembler {
    fn default() -> Self {
        Self::new(DEFAULT_ASSISTANT_CONTEXT_BUDGET_CHARS)
    }
}

impl ContextAssembler {
    pub fn new(budget_chars: usize) -> Self {
        Self {
            static_prefix: STATIC_SYSTEM_PREFIX.to_string(),
            budget_chars: budget_chars.max(2_000),
        }
    }

    pub fn with_static_prefix(mut self, prefix: impl Into<String>) -> Self {
        self.static_prefix = prefix.into();
        self
    }

    /// Returns the byte-identical Tier 0 static prefix.
    pub fn static_prefix(&self) -> &str {
        &self.static_prefix
    }

    /// Assembles Tier 0 + bounded Tier 1 context for the given turn inputs.
    pub fn assemble(&self, inputs: &ContextInputs) -> AssembledContext {
        let mut sections: Vec<String> = Vec::new();

        // 1. Carry ring (last 3 operator exchanges + latest automated turn).
        if !inputs.carry.operator_exchanges.is_empty() || inputs.carry.latest_automated.is_some() {
            let mut block = String::from("[quartermaster.desk-carry]\n");
            for ex in &inputs.carry.operator_exchanges {
                block.push_str(&format!(
                    "- operator ({}): {}\n  assistant ({}): {}\n",
                    ex.input_id,
                    truncate_head_tail(&ex.user_text, 600),
                    ex.turn_id,
                    truncate_head_tail(&ex.assistant_text, 1_000),
                ));
            }
            if let Some(auto) = &inputs.carry.latest_automated {
                block.push_str(&format!(
                    "- automated ({}): {}\n  assistant ({}): {}\n",
                    auto.input_id,
                    truncate_head_tail(&auto.user_text, 400),
                    auto.turn_id,
                    truncate_head_tail(&auto.assistant_text, 600),
                ));
            }
            sections.push(block);
        }

        // 2. Settled decisions block (`[quartermaster.desk-settled]`).
        if !inputs.settled_decisions.is_empty() {
            let mut block = String::from("[quartermaster.desk-settled]\n");
            for dec in inputs.settled_decisions.iter().take(16) {
                block.push_str(&format!(
                    "- {} ({}): {} => {}\n",
                    dec.id,
                    dec.resolved_at,
                    truncate_head_tail(&dec.subject, 120),
                    truncate_head_tail(&dec.answer, 160),
                ));
            }
            sections.push(block);
        }

        // 3. Un-folded parallel lane summaries (`[quartermaster.desk-lanes]`).
        let folded_lane_count = inputs.foldbacks.len();
        if !inputs.foldbacks.is_empty() {
            let mut block = String::from("[quartermaster.desk-lanes]\n");
            for fb in &inputs.foldbacks {
                block.push_str(&format!(
                    "- lane={} turn={} input={} prompt={}\n  summary: {}\n",
                    fb.lane,
                    fb.turn_id,
                    fb.input_id,
                    truncate_head_tail(&fb.prompt_summary, 200),
                    truncate_head_tail(&fb.assistant_summary, 800),
                ));
            }
            sections.push(block);
        }

        // 4. Compact TaskDag ready-ranked + open decisions summary.
        if !inputs.ready_tasks.is_empty() || !inputs.open_decisions.is_empty() {
            let mut block = String::from("[quartermaster.task-dag]\n");
            if !inputs.ready_tasks.is_empty() {
                block.push_str("Ready tasks (TaskDag ranked):\n");
                for t in inputs.ready_tasks.iter().take(12) {
                    block.push_str(&format!(
                        "- {} [prio={} eff_p={} depth={} unblocks={} dependents={}]\n",
                        t.task_id,
                        t.priority,
                        t.effective_priority,
                        t.critical_path_depth,
                        t.direct_unblocks_count,
                        t.transitive_dependents_count,
                    ));
                }
            }
            if !inputs.open_decisions.is_empty() {
                block.push_str("Open decisions:\n");
                for d in inputs.open_decisions.iter().take(8) {
                    block.push_str(&format!(
                        "- {} (class={} kind={}): {}\n",
                        d.id,
                        d.class,
                        d.kind,
                        truncate_head_tail(&d.question, 140),
                    ));
                }
            }
            sections.push(block);
        }

        // 5. Current user message (with optional reply-to quote).
        let mut msg_section = String::new();
        if let Some(excerpt) = inputs
            .reply_to_excerpt
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
        {
            msg_section.push_str(&format!(
                "[reply-to]: {}\n",
                truncate_head_tail(excerpt, 300)
            ));
        }
        msg_section.push_str(&inputs.user_message);

        // Enforce total character budget across Tier 0 + Tier 1 + user message.
        let prefix_len = self.static_prefix.len();
        let remaining_for_user = self.budget_chars.saturating_sub(prefix_len);
        let context_header = sections.join("\n");
        let combined_user = if context_header.is_empty() {
            truncate_head_tail(&msg_section, remaining_for_user)
        } else {
            let msg_reserved = msg_section.len().min(remaining_for_user / 2).max(256);
            let ctx_budget = remaining_for_user.saturating_sub(msg_reserved + 2);
            let bounded_ctx = truncate_head_tail(&context_header, ctx_budget);
            let bounded_msg = truncate_head_tail(
                &msg_section,
                remaining_for_user.saturating_sub(bounded_ctx.len() + 2),
            );
            format!("{bounded_ctx}\n\n{bounded_msg}")
        };

        let total_chars = prefix_len + combined_user.len();
        AssembledContext {
            system_prompt: self.static_prefix.clone(),
            user_prompt: combined_user,
            total_chars,
            folded_lane_count,
        }
    }
}

#[cfg(test)]
mod tests {
    use qm_core::CarryExchange;

    use super::*;

    #[test]
    fn context_assembler_preserves_static_prefix_and_enforces_budget() {
        let assembler = ContextAssembler::new(2_500);
        let mut carry = CarryRing::default();
        carry.push_operator(CarryExchange {
            input_id: "inp-1".into(),
            turn_id: "trn-0123456789ab".into(),
            user_text: "what is ready?".into(),
            assistant_text: "task t-abc123".into(),
            completed_at: "2026-12-25T00:00:00Z".into(),
        });
        let foldbacks = vec![ParallelFoldback {
            input_id: "inp-p1".into(),
            turn_id: "trn-abcdef012345".into(),
            lane: "parallel-1".into(),
            prompt_summary: "check ci".into(),
            assistant_summary: "all checks green".into(),
            completed_at: "2026-12-25T00:01:00Z".into(),
        }];
        let settled = vec![SettledDecisionSummary {
            id: "dec-0123456789ab".into(),
            subject: "Deploy staging".into(),
            answer: "yes".into(),
            resolved_at: "2026-12-25T00:02:00Z".into(),
        }];

        let a = assembler.assemble(&ContextInputs {
            carry: carry.clone(),
            foldbacks,
            settled_decisions: settled,
            ready_tasks: Vec::new(),
            open_decisions: Vec::new(),
            user_message: "next steps".into(),
            reply_to_excerpt: Some("previous reply".into()),
        });
        let b = assembler.assemble(&ContextInputs {
            carry,
            user_message: "x".repeat(10_000),
            ..Default::default()
        });

        // Tier 0 is byte-identical across turns and rotations.
        assert_eq!(a.system_prompt, b.system_prompt);
        assert_eq!(a.system_prompt, STATIC_SYSTEM_PREFIX);
        assert!(a.user_prompt.contains("[quartermaster.desk-carry]"));
        assert!(a.user_prompt.contains("[quartermaster.desk-settled]"));
        assert!(a.user_prompt.contains("[quartermaster.desk-lanes]"));
        assert!(a.user_prompt.contains("all checks green"));
        assert_eq!(a.folded_lane_count, 1);

        // Strict budget enforcement even on huge user input.
        assert!(b.total_chars <= 2_500);
    }
}
