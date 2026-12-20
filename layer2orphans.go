package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Orphaned Layer 2 decisions. A question Layer 2's pi raised waits on the
// operator, but the pi session that raised it may end first: Layer 2 moves
// to a fresh session (a rotation, a fresh restart) and a task coordinator
// (lane) ends with its delegation. Its step is then nobody's to retry, so an
// answer would reach no one.
//
// Each decision records the session files that raised it (Sessions). It is
// orphaned when none of them is a session that may still run: the main pi's
// (the one exec.json names, which a restart resumes) or a lane's whose lease
// stands. A decision recorded before Sessions were kept is orphaned when it
// was last raised before every one of those sessions began. Either way it
// first gets layer2OrphanGrace from when it was last raised, because an
// answer is announced to the pi running now, not only to the one that asked:
// with disposable main sessions the session that asked ends at the end of
// its turn, and its successor can still retry the step. When liveness
// can't be told — no exec.json, a backend other than pi-rpc, a session
// switch under way, an unreadable lease — nothing is orphaned.
//
// An orphaned decision says so wherever it is shown, refuses an answer, and
// is retired instead: by `quartermaster desk retire`, or by the ticker on
// its own. Retiring one records a retirement in place of an answer, under
// the decisions' lock and only while it is still orphaned, archives its desk
// event and journals what was retired and why; the next digest mentions it
// once. A decision a running session raised is never retired.

const (
	// layer2OrphanReason and layer2OrphanMeans say, in plain words, why an
	// orphaned decision is one and what that means for an answer.
	layer2OrphanReason = "the Layer 2 session that asked has ended"
	layer2OrphanMeans  = "so an answer would reach no one"
	// layer2SessionsKept bounds Sessions.
	layer2SessionsKept = 8
	// layer2RetiredByTicker is who the ticker's retirements are by.
	layer2RetiredByTicker = "ticker"
	// layer2RetiredPrefix opens a retirement's journal text.
	layer2RetiredPrefix = "LAYER2 RETIRED: "
	// journalLayer2Retired is a Layer 2 decision retired without an answer.
	journalLayer2Retired = "layer2_retired"
	// layer2OrphanGrace is how long a question whose session has ended stays
	// answerable. The supervisor announces an answer to the main pi running
	// now, so a successor session can retry the step; without this, a
	// disposable main session would orphan every question at the end of the
	// turn that raised it, before the operator could answer it.
	layer2OrphanGrace = 72 * time.Hour
	// layer2OrphanSweepEach is how often the ticker looks for orphans.
	layer2OrphanSweepEach = time.Minute
	// layer2RetireOrphanedHint retires every orphaned decision.
	layer2RetireOrphanedHint = "quartermaster desk retire --orphaned"
)

// layer2RetireHint is the command that retires the decision hash.
func layer2RetireHint(hash string) string { return "quartermaster desk retire " + hash }

// withLayer2Session adds session to sessions, latest last and bounded; ""
// (a session that could not be told) adds nothing.
func withLayer2Session(sessions []string, session string) []string {
	if session == "" {
		return sessions
	}
	out := slices.DeleteFunc(slices.Clone(sessions), func(s string) bool { return s == session })
	out = append(out, session)
	if len(out) > layer2SessionsKept {
		out = out[len(out)-layer2SessionsKept:]
	}
	return out
}

// layer2Liveness is which Layer 2 pi sessions may still raise a question
// again or act on its answer. With Known false nothing is orphaned.
type layer2Liveness struct {
	Known bool
	// Live are the session files of the main pi and every lane whose lease
	// stands.
	Live map[string]bool
	// Since is when the earliest of those sessions began, or zero when any
	// one's start is unknown: a question last raised before it was raised
	// by none of them.
	Since time.Time
	// Now is when this was read, for the grace a question gets after it was
	// last raised; zero gives none.
	Now time.Time
}

// readLayer2Liveness reads Layer 2's liveness from exec.json and the lane
// leases. A lane whose pi has exited is gone for good: a parked delegation
// resumes in a fresh session.
func readLayer2Liveness() layer2Liveness {
	m, err := loadCoordinatorExecMeta()
	if err != nil {
		return layer2Liveness{}
	}
	leases, err := readTaskLeasesStrict()
	if err != nil {
		return layer2Liveness{}
	}
	now := time.Now()
	leases = slices.DeleteFunc(leases, func(l execTaskLease) bool { return !liveTaskLease(l, now) })
	l := layer2LivenessOf(m, leases)
	l.Now = now
	return l
}

// layer2LivenessOf is the liveness exec.json m and the lane leases show.
func layer2LivenessOf(m coordinatorExecMeta, leases []execTaskLease) layer2Liveness {
	if m.Backend != rpcBackend || m.SessionFile == "" {
		return layer2Liveness{}
	}
	if r := m.Rotation; r != nil && (r.Result == "pending" || r.Result == "starting") {
		// Either session may come out of it.
		return layer2Liveness{}
	}
	l := layer2Liveness{Known: true, Live: map[string]bool{m.SessionFile: true}}
	starts := []time.Time{layer2SessionBegan(m)}
	for _, lease := range leases {
		if lease.SessionFile != "" {
			l.Live[lease.SessionFile] = true
		}
		// A lane's pi starts after its lease is recorded.
		starts = append(starts, lease.StartedAt)
	}
	for _, s := range starts {
		if s.IsZero() {
			return l
		}
	}
	l.Since = slices.MinFunc(starts, func(a, b time.Time) int { return a.Compare(b) })
	return l
}

// layer2SessionBegan is when the main pi's session began: the time pi
// encoded in its file's name, else the ready fresh rotation that made it;
// zero when neither tells.
func layer2SessionBegan(m coordinatorExecMeta) time.Time {
	if t := piSessionFileCreated(m.SessionFile); !t.IsZero() {
		return t
	}
	if r := m.Rotation; r != nil && r.Fresh && r.Result == "ready" && r.NewID != "" && r.NewID == m.SessionID {
		return r.At
	}
	return time.Time{}
}

// readTaskLeasesStrict lists the lane leases on disk, as readTaskLeases
// does, but fails closed: one removed while listing is gone, and one that
// can't be read fails the whole read.
func readTaskLeasesStrict() ([]execTaskLease, error) {
	entries, err := os.ReadDir(coordinatorExecTasksDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []execTaskLease
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var l execTaskLease
		if err := rpcLoad(filepath.Join(coordinatorExecTasksDir(), e.Name()), &l); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, nil
}

// orphaned reports whether d is a pending decision no session that may
// still run raised.
func (l layer2Liveness) orphaned(d layer2Decision) bool {
	if !l.Known || d.Answer != nil {
		return false
	}
	if !l.Now.IsZero() && !d.LastRaisedAt.IsZero() && l.Now.Sub(d.LastRaisedAt) < layer2OrphanGrace {
		return false
	}
	if len(d.Sessions) > 0 {
		return !slices.ContainsFunc(d.Sessions, func(s string) bool { return l.Live[s] })
	}
	return !l.Since.IsZero() && !d.LastRaisedAt.IsZero() && d.LastRaisedAt.Before(l.Since)
}

// layer2OrphanedHashes are the hashes of the pending decisions that are
// orphaned, for a desk view of events; nil when none is, none can be read,
// or events hold no Layer 2 question.
func layer2OrphanedHashes(events []DeskEventItem) map[string]bool {
	if !slices.ContainsFunc(events, func(e DeskEventItem) bool {
		return e.Kind == DeskDecisionNeeded && e.Target == layer2Target && e.ExpectHash != ""
	}) {
		return nil
	}
	pending, _ := pendingLayer2Decisions()
	var out map[string]bool
	for _, d := range pending {
		if d.Orphaned {
			if out == nil {
				out = map[string]bool{}
			}
			out[d.Hash] = true
		}
	}
	return out
}

// layer2Retired is one decision `desk retire` or the ticker retired, or
// found settled already.
type layer2Retired struct {
	Hash    string    `json:"hash"`
	Summary string    `json:"summary"`
	Reason  string    `json:"reason,omitempty"`
	By      string    `json:"by,omitempty"`
	At      time.Time `json:"at,omitzero"`
	// Already is a decision answered or retired before: nothing changed.
	Already string `json:"already,omitempty"`
}

// retireLayer2Decisions retires without an answer the decisions hashes
// name, or with none every orphaned one, by whom (by) and how (via), with
// note added to the journal. It retires a decision only while it is
// orphaned, checked under the decisions' lock, so a running session's
// question is never retired: with hashes, one that is not orphaned, or not
// on record, refuses the whole call and retires nothing. A decision already
// answered or retired is reported, not changed. It archives each retired
// decision's desk event and journals it.
func retireLayer2Decisions(hashes []string, by, via, note string, now time.Time) ([]layer2Retired, error) {
	for _, h := range hashes {
		if !layer2HashRE.MatchString(h) {
			return nil, fmt.Errorf("%q is not a decision hash (8 hex digits); list them with `quartermaster prompt %s`", h, layer2Target)
		}
	}
	var out []layer2Retired
	var retired []layer2Decision
	err := withLayer2Decisions(func() error {
		live := readLayer2Liveness()
		live.Now = now
		var todo []layer2Decision
		if len(hashes) == 0 {
			all, err := listLayer2Decisions()
			if err != nil {
				return err
			}
			for _, d := range all {
				if live.orphaned(d) {
					todo = append(todo, d)
				}
			}
		}
		for _, h := range slices.Compact(slices.Sorted(slices.Values(hashes))) {
			d, err := loadLayer2Decision(h)
			if errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("%s has no question [%s]; list them with `quartermaster prompt %s`", layer2Target, h, layer2Target)
			}
			if err != nil {
				return err
			}
			switch {
			case d.Answer != nil && d.Answer.Retired != "":
				out = append(out, layer2Retired{Hash: h, Summary: d.prompt().Summary(), Already: "retired"})
			case d.Answer != nil:
				out = append(out, layer2Retired{Hash: h, Summary: d.prompt().Summary(), Already: "answered"})
			case !live.orphaned(d):
				return fmt.Errorf("%s's question [%s] is not orphaned: a Layer 2 session that asked it may still be running, or that can't be told, so it waits on an answer: `quartermaster prompt %s`", layer2Target, h, layer2Target)
			default:
				todo = append(todo, d)
			}
		}
		reason := layer2OrphanReason
		if note = oneLine(note); note != "" {
			reason += "; " + note
		}
		for _, d := range todo {
			d.Answer = &layer2Answer{By: by, Via: via, At: now, Expires: now, Retired: reason}
			if err := saveLayer2Decision(d); err != nil {
				return err
			}
			retired = append(retired, d)
			out = append(out, layer2Retired{Hash: d.Hash, Summary: d.prompt().Summary(), Reason: reason, By: by, At: now})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, d := range retired {
		if _, err := retireLayer2DeskDecision(d.Hash); err != nil {
			errs = append(errs, fmt.Errorf("[%s]: archiving its desk event: %w", d.Hash, err))
		}
		if err := appendJournal(journalRecord{At: now, Kind: journalLayer2Retired, Task: layer2Target, Class: -1, Action: "retire", Text: layer2RetiredText(d)}); err != nil {
			errs = append(errs, fmt.Errorf("[%s]: journaling it: %w", d.Hash, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return out, fmt.Errorf("retired, but %w", err)
	}
	return out, nil
}

// layer2RetiredText is a retirement's journal text: what was retired, by
// whom and why, when it was asked and by which sessions. It reads as a
// sentence after its prefix, which the digest shows.
func layer2RetiredText(d layer2Decision) string {
	a := d.Answer
	var b strings.Builder
	fmt.Fprintf(&b, "%s%s's question [%s] %q, without an answer, by %s", layer2RetiredPrefix, layer2Target, d.Hash, d.prompt().Summary(), a.By)
	if a.Via != "" {
		b.WriteString(" via " + a.Via)
	}
	fmt.Fprintf(&b, ": %s; asked %d×, first %s, last %s", a.Retired, d.Raised, d.RaisedAt.UTC().Format(time.RFC3339), d.LastRaisedAt.UTC().Format(time.RFC3339))
	if len(d.Sessions) > 0 {
		names := make([]string, len(d.Sessions))
		for i, s := range d.Sessions {
			names[i] = filepath.Base(s)
		}
		b.WriteString(", by session " + strings.Join(names, ", "))
	}
	return b.String()
}

// layer2RetiredItems are the digest's changes for the retirements
// journaled in recs: one each, so the digest that covers it mentions it
// once. The line keeps the journal's whole record — hash, counts,
// timestamps, sessions — for --json and the outbox; Detail is the question
// and why it was retired, which is all a person needs from it.
func layer2RetiredItems(recs []journalRecord) []digestChange {
	var out []digestChange
	for _, r := range recs {
		if r.Kind != journalLayer2Retired {
			continue
		}
		text := strings.TrimPrefix(oneLine(r.Text), layer2RetiredPrefix)
		out = append(out, digestChange{Kind: "retired", Line: "retired: " + text, Text: text,
			Detail: retiredQuestionWords(text)})
	}
	return out
}

// retiredQuestionWords reads the question and the reason back out of a
// retirement's journal text, which layer2RetiredText wrote as
// `<target>'s question [<hash>] "<summary>", without an answer, by
// <who>: <reason>; asked ...`. Anything it cannot read that way comes
// back empty, and the renderer falls back to the line itself.
func retiredQuestionWords(text string) string {
	_, rest, ok := strings.Cut(text, ` "`)
	if !ok {
		return ""
	}
	summary, rest, ok := strings.Cut(rest, `", without an answer, by `)
	if !ok || summary == "" {
		return ""
	}
	_, reason, ok := strings.Cut(rest, ": ")
	if !ok {
		return ""
	}
	reason, _, _ = strings.Cut(reason, "; asked ")
	if reason = strings.TrimSpace(reason); reason == "" {
		return ""
	}
	return fmt.Sprintf("Retired a question without an answer: %s — %s", summary, reason)
}

func init() {
	registerSubcommand(cmdParentDesk, registeredCommand{Name: "retire", Usage: deskRetireUsage, Run: deskRetireCmd})
	registerTickHook(tickHook{Name: "layer2.retire-orphans", Run: layer2OrphanTickHook})
}

const deskRetireUsage = "<hash>... | --orphaned [--reason R] [--by WHO] [--json]   retire orphaned Layer 2 questions, journaled"

// deskRetireCmd is `quartermaster desk retire`: retire, without an answer,
// questions Layer 2's pi raised whose session has ended, named by hash or
// every one with --orphaned. A question a running session raised is
// refused: it is answered. Layer 2 itself is refused, as for desk ack: what
// waits on the operator is not its to clear.
func deskRetireCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk retire", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	all := fs.Bool("orphaned", false, "retire every orphaned question")
	by := fs.String("by", "coordinator", "who retires them, for the journal")
	note := fs.String("reason", "", "a note for the journal, after why each is orphaned")
	jsonOut := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 == !*all {
		return errors.New("usage: quartermaster desk retire " + deskRetireUsage[:strings.Index(deskRetireUsage, "   ")] + " (hashes or --orphaned, not both)")
	}
	if strings.TrimSpace(*by) == "" {
		return errors.New("--by is empty: name who retires them")
	}
	if layer2Caller(env.Getenv) {
		return fmt.Errorf("desk retire is the desk's: the background coordinator (%s=%s) does not clear what waits on the operator", layerEnv, layerExec)
	}
	retired, err := retireLayer2Decisions(pos, strings.TrimSpace(*by), "desk retire", *note, time.Now().UTC())
	if *jsonOut {
		if werr := writeJSONLine(env.Stdout, map[string]any{"retired": retired}); werr != nil {
			return werr
		}
		return err
	}
	if len(retired) == 0 && err == nil {
		_, werr := fmt.Fprintf(env.Stdout, "nothing to retire: no question %s raised is orphaned\n", layer2Target)
		return werr
	}
	for _, r := range retired {
		line := fmt.Sprintf("retired %s's question [%s] %s: %s", layer2Target, r.Hash, r.Summary, r.Reason)
		if r.Already != "" {
			line = fmt.Sprintf("[%s] %s: already %s", r.Hash, r.Summary, r.Already)
		}
		if _, werr := fmt.Fprintln(env.Stdout, line); werr != nil {
			return werr
		}
	}
	return err
}

var layer2LastOrphanSweep atomic.Int64

// layer2OrphanTickHook retires every orphaned Layer 2 decision, at most
// every layer2OrphanSweepEach. Only a decision no running session raised is
// retired, and nothing is when Layer 2's liveness can't be told.
func layer2OrphanTickHook(t Ticker, p tickPass) error {
	last := layer2LastOrphanSweep.Load()
	if last != 0 && p.Now.Sub(time.Unix(0, last)) < layer2OrphanSweepEach {
		return nil
	}
	if !layer2LastOrphanSweep.CompareAndSwap(last, p.Now.UnixNano()) {
		return nil
	}
	retired, err := retireLayer2Decisions(nil, layer2RetiredByTicker, "", "", p.Now.UTC())
	if len(retired) > 0 && t.log != nil {
		hashes := make([]string, len(retired))
		for i, r := range retired {
			hashes[i] = r.Hash
		}
		t.log.Printf("layer 2: retired %d orphaned %s (%s): %s", len(retired), plural(len(retired), "question"), strings.Join(hashes, ", "), layer2OrphanReason)
	}
	return err
}
