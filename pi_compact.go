package main

import (
	"encoding/json"
	"time"
)

// A long-lived pi session (the background coordinator, the desk daemon)
// otherwise compacts only near the routed model's window, minus pi's
// reserveTokens: hundreds of thousands of tokens on a large-window model.
// Every turn re-reads the whole context, so the average turn costs about half
// that threshold. The supervisors ask pi to compact, between turns, once the
// context passes a smaller budget instead. Everything a coordinator needs
// later is durable outside the conversation (tasks, notes, memories), so a
// summary loses little.

// defaultPiCompactAtTokens is the budget when the config leaves it at 0.
const defaultPiCompactAtTokens = 150_000

// minPiCompactAtTokens keeps a budget above what a fresh compaction leaves
// (system prompt, tools, skills, summary and pi's kept recent turns).
const minPiCompactAtTokens = 40_000

// piCompactCooldown spaces requested compactions so a failure or a floor
// above the budget cannot make every turn a compaction.
const piCompactCooldown = 10 * time.Minute

// piCompactTimeout bounds one requested compaction, which summarizes the
// whole context with the routed model.
const piCompactTimeout = 10 * time.Minute

// piCompactBudget resolves a configured compact_at_tokens: 0 is the default
// and a negative value turns supervisor compaction off.
func piCompactBudget(configured int) int {
	switch {
	case configured < 0:
		return 0
	case configured == 0:
		return defaultPiCompactAtTokens
	default:
		return configured
	}
}

// piCompactor decides when a supervisor asks pi to compact.
type piCompactor struct {
	budget    int       // tokens; 0 disables
	lastAt    time.Time // when the last requested compaction started
	lastAfter int       // pi's estimate of the context it left
}

// due reports whether a settled session holding tokens should compact now.
// When a compaction leaves more than half the budget (a large system prompt
// or recent turns), the threshold rises to twice that floor so compactions
// stay worth their cost.
func (c *piCompactor) due(tokens int, now time.Time) bool {
	if c == nil || c.budget <= 0 || tokens <= 0 {
		return false
	}
	if !c.lastAt.IsZero() && now.Sub(c.lastAt) < piCompactCooldown {
		return false
	}
	return tokens >= max(c.budget, 2*c.lastAfter)
}

// requestPiCompact asks pi to compact its session and waits for the result.
// It returns pi's estimate of the tokens left after compacting.
func requestPiCompact(p *rpcProcess, timeout time.Duration) (int, error) {
	rec, err := p.call("compact-"+rpcID(), "compact", nil, timeout)
	if err != nil {
		return 0, err
	}
	var res struct {
		After int `json:"estimatedTokensAfter"`
	}
	_ = json.Unmarshal(rec.Data, &res)
	return res.After, nil
}

// piContextTokens reads the session's current context size from pi, or
// returns false when pi does not report it for the expected session.
func piContextTokens(p *rpcProcess, id, file string) (execUsage, bool) {
	rec, err := p.call("context-"+rpcID(), "get_session_stats", nil, time.Second)
	var st struct {
		SessionID   string    `json:"sessionId"`
		SessionFile string    `json:"sessionFile"`
		Usage       execUsage `json:"contextUsage"`
	}
	if err != nil || json.Unmarshal(rec.Data, &st) != nil || st.SessionID != id || st.SessionFile != file {
		return execUsage{}, false
	}
	return st.Usage, st.Usage.Tokens != nil
}
