package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// defaultNeedsMeParkedDays is how long an agentless, non-critical needs_me task
// may go untouched before views group it under Parked / Dormant instead of Active.
const defaultNeedsMeParkedDays = 7

// SnoozeEntry records an active temporary park on a needs_me task. A snooze
// stays in effect until Until passes, the task's UpdatedAt advances past
// TaskUpdated (or CreatedAt when TaskUpdated is zero), or the task's active
// question fingerprint changes.
type SnoozeEntry struct {
	Until       time.Time `json:"until"`
	CreatedAt   time.Time `json:"created_at"`
	TaskUpdated time.Time `json:"bead_updated,omitempty"` // compat: phase B (#434)
	Asked       string    `json:"asked,omitempty"`
	Reason      string    `json:"reason,omitempty"`
}

// SnoozeState is the durable set of per-task snooze entries in snooze.json.
type SnoozeState struct {
	Version int                    `json:"version"`
	Tasks   map[string]SnoozeEntry `json:"beads"` // compat: phase B (#434)
}

func snoozePath() string     { return filepath.Join(stateDir(), "snooze.json") }
func snoozeLockPath() string { return filepath.Join(stateDir(), "snooze.lock") }

func loadSnoozeState() SnoozeState {
	st, _ := loadSnoozeStateChecked()
	return st
}

func loadSnoozeStateChecked() (SnoozeState, error) {
	st := SnoozeState{Version: 1, Tasks: map[string]SnoozeEntry{}}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return st, err
	} else if ok {
		sst, lerr := rt.ops.LoadSnoozeState(context.Background())
		if lerr != nil {
			return st, lerr
		}
		conv, cerr := storeConvert[SnoozeState](sst)
		if cerr != nil {
			return st, cerr
		}
		st = conv
		if st.Version == 0 {
			st.Version = 1
		}
		if st.Tasks == nil {
			st.Tasks = map[string]SnoozeEntry{}
		}
		return st, nil
	}
	b, err := os.ReadFile(snoozePath())
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return SnoozeState{Version: 1, Tasks: map[string]SnoozeEntry{}}, err
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Tasks == nil {
		st.Tasks = map[string]SnoozeEntry{}
	}
	return st, nil
}

func saveSnoozeState(st SnoozeState) error {
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Tasks == nil {
		st.Tasks = map[string]SnoozeEntry{}
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		sst, cerr := storeConvert[store.SnoozeState](st)
		if cerr != nil {
			return cerr
		}
		return rt.ops.SaveSnoozeState(context.Background(), sst)
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(snoozePath(), append(b, '\n'))
}

func mutateSnoozeState(now time.Time, fn func(*SnoozeState) error) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.ops.MutateSnoozeState(context.Background(), now, func(sst *store.SnoozeState) error {
			st, cerr := storeConvert[SnoozeState](*sst)
			if cerr != nil {
				return cerr
			}
			if st.Version == 0 {
				st.Version = 1
			}
			if st.Tasks == nil {
				st.Tasks = map[string]SnoozeEntry{}
			}
			if ferr := fn(&st); ferr != nil {
				return ferr
			}
			conv, cerr := storeConvert[store.SnoozeState](st)
			if cerr != nil {
				return cerr
			}
			*sst = conv
			return nil
		})
	}
	if err := os.MkdirAll(stateDir(), 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(snoozeLockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	st := loadSnoozeState()
	// Prune already-expired entries so snooze.json stays bounded.
	for id, e := range st.Tasks {
		if !now.Before(e.Until) {
			delete(st.Tasks, id)
		}
	}
	if err := fn(&st); err != nil {
		return err
	}
	return saveSnoozeState(st)
}

// activeFor reports whether b currently has a live, unwoken snooze at now.
// A snooze ends automatically when its timer expires, when the task is updated
// after it was snoozed, or when a different question is asked.
func (s SnoozeState) activeFor(b Task, now time.Time) (SnoozeEntry, bool) {
	if len(s.Tasks) == 0 {
		return SnoozeEntry{}, false
	}
	e, ok := s.Tasks[b.ID]
	if !ok {
		return SnoozeEntry{}, false
	}
	if e.Until.IsZero() || !now.Before(e.Until) {
		return SnoozeEntry{}, false
	}
	if !b.UpdatedAt.IsZero() {
		if !e.TaskUpdated.IsZero() && b.UpdatedAt.After(e.TaskUpdated) {
			return SnoozeEntry{}, false
		}
		if e.TaskUpdated.IsZero() && !e.CreatedAt.IsZero() && b.UpdatedAt.After(e.CreatedAt) {
			return SnoozeEntry{}, false
		}
	}
	if e.Asked != "" {
		if cur := asked(b); cur != "" && cur != e.Asked {
			return SnoozeEntry{}, false
		}
	}
	return e, true
}

// parseSnoozeDuration parses a positive duration for `quartermaster snooze`:
// standard Go durations (e.g. 30m, 4h, 1h30m) plus day (Nd) and week (Nw)
// suffixes.
func parseSnoozeDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("snooze duration is required (e.g. 4h, 3d, 1w)")
	}
	if nStr, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(nStr)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid snooze duration %q: want positive duration like 4h, 3d, or 1w", raw)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	if nStr, ok := strings.CutSuffix(s, "w"); ok {
		n, err := strconv.Atoi(nStr)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid snooze duration %q: want positive duration like 4h, 3d, or 1w", raw)
		}
		return time.Duration(n) * 7 * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid snooze duration %q: want positive duration like 4h, 3d, or 1w", raw)
	}
	return d, nil
}

type snoozeEnv struct {
	show func(string) (Task, error)
	now  func() time.Time
}

func liveSnoozeEnv(cfg Config) snoozeEnv {
	return snoozeEnv{
		show: cfg.readTasks().Show,
		now:  time.Now,
	}
}

func snoozeCmd(_ Config, env snoozeEnv, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("snooze", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	clearFlag := fs.Bool("clear", false, "clear an active snooze on the task")
	reasonFlag := fs.String("reason", "", "optional note explaining why the task was snoozed")
	jsonFlag := fs.Bool("json", false, "emit snoozes as JSON (when listing)")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	now := time.Now()
	if env.now != nil {
		now = env.now()
	}

	if *clearFlag {
		if len(pos) != 1 || *reasonFlag != "" || *jsonFlag {
			return errors.New("usage: quartermaster snooze <task> --clear")
		}
		id := strings.TrimSpace(pos[0])
		if id == "" {
			return errors.New("usage: quartermaster snooze <task> --clear")
		}
		var existed bool
		if err := mutateSnoozeState(now, func(st *SnoozeState) error {
			_, existed = st.Tasks[id]
			delete(st.Tasks, id)
			return nil
		}); err != nil {
			return err
		}
		if existed {
			fmt.Fprintf(out, "cleared snooze on %s\n", id)
		} else {
			fmt.Fprintf(out, "%s was not snoozed\n", id)
		}
		return nil
	}

	// No positional args: list currently unexpired snoozes.
	if len(pos) == 0 {
		if *reasonFlag != "" {
			return errors.New("usage: quartermaster snooze <task> <duration> [--reason R] | quartermaster snooze <task> --clear")
		}
		st := loadSnoozeState()
		rows := make([]snoozeRow, 0, len(st.Tasks))
		for id, e := range st.Tasks {
			if now.Before(e.Until) {
				rows = append(rows, snoozeRow{Task: id, Until: e.Until, Reason: e.Reason})
			}
		}
		sort.Slice(rows, func(i, j int) bool {
			if !rows[i].Until.Equal(rows[j].Until) {
				return rows[i].Until.Before(rows[j].Until)
			}
			return rows[i].Task < rows[j].Task
		})
		if *jsonFlag {
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			return enc.Encode(rows)
		}
		if len(rows) == 0 {
			fmt.Fprintln(out, "(no snoozed tasks)")
			return nil
		}
		for _, r := range rows {
			line := fmt.Sprintf("- %s until %s", r.Task, r.Until.Local().Format("2006-01-02 15:04 MST"))
			if r.Reason != "" {
				line += " — " + r.Reason
			}
			fmt.Fprintln(out, line)
		}
		return nil
	}

	if *jsonFlag || len(pos) != 2 {
		return errors.New("usage: quartermaster snooze <task> <duration> [--reason R] | quartermaster snooze <task> --clear")
	}
	id := strings.TrimSpace(pos[0])
	if id == "" {
		return errors.New("task id is required")
	}
	dur, err := parseSnoozeDuration(pos[1])
	if err != nil {
		return err
	}
	var b Task
	if env.show != nil {
		b, err = env.show(id)
		if err != nil {
			return err
		}
		if b.Status == StatusClosed {
			return fmt.Errorf("cannot snooze closed task %s", id)
		}
	}
	until := now.Add(dur)
	entry := SnoozeEntry{
		Until:       until,
		CreatedAt:   now,
		TaskUpdated: b.UpdatedAt,
		Asked:       asked(b),
		Reason:      strings.TrimSpace(*reasonFlag),
	}
	if err := mutateSnoozeState(now, func(st *SnoozeState) error {
		st.Tasks[id] = entry
		return nil
	}); err != nil {
		return err
	}
	fmt.Fprintf(out, "snoozed %s until %s (%s)\n", id, until.Local().Format("2006-01-02 15:04 MST"), pos[1])
	return nil
}

// hasLiveUnparkedAgent reports whether t has an active (non-parked) worker.
// Native pi-rpc workers parked by migration/handoff carry Status="blocked" to
// prevent automated prompts, but are not live interactive agents.
func hasLiveUnparkedAgent(t Thread) bool {
	if t.Agent == nil {
		return false
	}
	if t.Agent.Backend == rpcBackend && rpcParked(t.Task.ID) {
		return false
	}
	return true
}

// hasActivePrompt reports whether t has a live worker approval/question prompt.
func hasActivePrompt(t Thread) bool {
	if t.Prompt != nil {
		return true
	}
	return hasLiveUnparkedAgent(t) && t.Agent.Status == "blocked"
}

// isCriticalNeedsMe reports whether b carries a currently unanswered CRITICAL:
// note or structured critical question card.
func isCriticalNeedsMe(b Task) bool {
	if b.Status != StatusNeedsMe {
		return false
	}
	if q, ok := parseNeedsMeQuestion(b.Notes); ok && len(q.Lines) > 0 && strings.HasPrefix(q.Lines[0], "CRITICAL:") {
		return true
	}
	if card, ok := loadQuestionCard(b.ID); ok && card.Critical && (card.Hash == "" || !questionCardAnswered(b.Notes, card.Hash)) {
		return true
	}
	return extractNoteCritical(b.Notes)
}

// needsYouParkedKind identifies why a needs_me thread is Parked / Dormant.
const (
	parkedReasonSnoozed = "snoozed"
	parkedReasonDormant = "dormant"
)

// classifyNeedsYou splits needs-you threads into Active vs Parked / Dormant.
//
// Precedence:
//  1. Active approval prompt (blocked live agent or parsed prompt) -> Active.
//  2. Live, unwoken snooze -> Parked ("snoozed").
//  3. Live unparked agent -> Active.
//  4. Unsnoozed CRITICAL: question/card -> Active.
//  5. No live agent and untouched at least needs_me_parked_days (default 7d;
//     0 disables age-based parking) -> Parked ("dormant").
//  6. Otherwise (recent activity or unknown UpdatedAt) -> Active.
func classifyNeedsYou(cfg Config, t Thread, snoozes SnoozeState, now time.Time) (parked bool, reason string, snoozeUntil time.Time) {
	if hasActivePrompt(t) {
		return false, "", time.Time{}
	}
	if e, ok := snoozes.activeFor(t.Task, now); ok {
		return true, parkedReasonSnoozed, e.Until
	}
	if hasLiveUnparkedAgent(t) {
		return false, "", time.Time{}
	}
	if isCriticalNeedsMe(t.Task) {
		return false, "", time.Time{}
	}
	threshold := cfg.needsMeParkedAfter()
	if threshold > 0 && !t.Task.UpdatedAt.IsZero() && now.Sub(t.Task.UpdatedAt) >= threshold {
		return true, parkedReasonDormant, time.Time{}
	}
	return false, "", time.Time{}
}

// formatParkedReason renders a concise human-readable reason why a needs_me
// thread is parked (e.g. "snoozed until 2026-11-27 16:00" or "dormant 12d, no agent").
func formatParkedReason(kind string, snoozeUntil, updatedAt, now time.Time) string {
	switch kind {
	case parkedReasonSnoozed:
		if !snoozeUntil.IsZero() {
			return "snoozed until " + snoozeUntil.Local().Format("2006-01-02 15:04")
		}
		return "snoozed"
	case parkedReasonDormant:
		if !updatedAt.IsZero() && !now.IsZero() {
			if d := age(updatedAt, now); d != "" {
				return fmt.Sprintf("dormant %s, no agent", d)
			}
		}
		return "dormant, no agent"
	default:
		return kind
	}
}

// formatParkedBreakdown formats a parked count summary such as "3: 1 snoozed, 2 dormant"
// or "2 dormant".
func formatParkedBreakdown(snoozed, dormant int) string {
	total := snoozed + dormant
	var parts []string
	if snoozed > 0 {
		parts = append(parts, fmt.Sprintf("%d snoozed", snoozed))
	}
	if dormant > 0 {
		parts = append(parts, fmt.Sprintf("%d dormant", dormant))
	}
	if len(parts) == 0 {
		return strconv.Itoa(total)
	}
	if len(parts) == 1 {
		return fmt.Sprintf("%d: %s", total, parts[0])
	}
	return fmt.Sprintf("%d: %s", total, strings.Join(parts, ", "))
}

// linesAfterAnswer returns the lines after the last answer boundary in lines,
// so already-answered questions never resurface as live.
func linesAfterAnswer(lines []string) []string {
	base := 0
	for i, l := range lines {
		if isAnswerBoundaryLine(l) {
			base = i + 1
		}
	}
	return lines[base:]
}

// isMarkerLine reports whether l is a STOP: or legacy CLASS: marker.
func isMarkerLine(l string) bool {
	if _, ok := parseStopLine(l); ok {
		return true
	}
	_, _, ok := parseClassLine(l)
	return ok
}

// isExplicitQuestionDirective reports whether l begins with one of the explicit
// needs_me directive prefixes: CRITICAL:, QUESTION: (case-insensitive), or RUN:.
func isExplicitQuestionDirective(l string) bool {
	if strings.HasPrefix(l, "CRITICAL:") || strings.HasPrefix(l, "RUN:") {
		return true
	}
	return len(l) >= len("QUESTION:") && strings.EqualFold(l[:len("QUESTION:")], "QUESTION:")
}

// isNonAnswerHousekeepingNote reports whether l is a housekeeping note appended
// while a task waits (e.g. AUTO: handoff, likely_stale rejected, PR:, Linear:,
// MILESTONE:) that does not answer or supersede an open question.
func isNonAnswerHousekeepingNote(l string) bool {
	if isAnswerBoundaryLine(l) || isExplicitQuestionDirective(l) || l == "OPTIONS:" || isMarkerLine(l) {
		return false
	}
	return isHousekeepingNote(l)
}

// needsMeSummaryNote picks the best 1-line summary for a needs_me task,
// preferring the latest unanswered CRITICAL: / QUESTION: / RUN: / OPTIONS:
// note over housekeeping notes (AUTO: ... handoff ..., likely_stale rejected,
// etc.), and falling back to lastNote only when no non-housekeeping note exists.
func needsMeSummaryNote(notes string, maxLen int) string {
	if q, ok := parseNeedsMeQuestion(notes); ok && len(q.Lines) > 0 {
		return shortTitle(strings.Join(q.Lines, " "), maxLen)
	}
	if active := strings.TrimSpace(activeQuestionText(notes)); active != "" {
		lines := noteLines(active)
		if idx := slices.Index(lines, "OPTIONS:"); idx > 0 {
			lines = lines[:idx]
		}
		if len(lines) > 0 {
			return shortTitle(strings.Join(lines, " "), maxLen)
		}
	}
	return lastNote(notes, maxLen)
}

// `quartermaster snooze`, documented in main.go's usage text.
func init() {
	registerCommand(registeredCommand{Name: "snooze", documented: true, Run: func(env commandEnv, args []string) error {
		return snoozeCmd(env.Cfg, liveSnoozeEnv(env.Cfg), args, env.Stdout)
	}})
}

// snoozeRow is one unexpired snooze as `snooze` lists it.
type snoozeRow struct {
	Task   string    `json:"bead"` // compat: phase B (#434)
	Until  time.Time `json:"until"`
	Reason string    `json:"reason,omitempty"`
}
