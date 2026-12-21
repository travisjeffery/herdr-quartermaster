package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Telling a running worker when its task or profile changes.
//
// Profile and task text are read at dispatch, so an edit mid-task used to
// reach the worker only if someone messaged it by hand. The interlocks keep
// stale state from causing a wrong action — review verdicts pin exact
// heads, locks and gate digests re-check — but a worker could still spend
// an hour building to acceptance criteria the operator had already changed.
//
// The ticker closes that gap with fingerprints, not copies. For each task
// with a live worker it remembers hashes of the title, the description
// outside its acceptance section, the acceptance criteria themselves, and
// the repository profile the task resolves to. When one moves, the worker
// gets a short notice through the ordinary message queue: steering its
// running turn where the transport can steer, held for its next rest where
// it can't. The notice names what changed and points at the task. It never
// inlines the new text, because a copy in a message is one more thing that
// can go stale; the worker re-reads the task itself, the way it did at
// dispatch.
//
// Repeated edits coalesce. A change has to sit still for the debounce
// before anything is sent, so an operator saving a description in pieces
// produces one notice, not five — with a cap, so edits that never stop
// still produce one. A task that has never had a live worker gets nothing
// and keeps no state: its next worker reads the current text at dispatch
// anyway.
//
// The same pass carries the sideways half (siblingdigest.go): a bounded
// digest when a parent, sibling or dependency closes, merges, or notes a
// FINDING:/INTERFACE:. That half is why a record now outlives its worker.
// A replacement reads its own task at dispatch, but nobody re-reads the
// plan for it, so the related-task cursor and any undelivered digest
// stay until the task itself leaves the board.

const (
	// invalidationDebounce is how long a change sits still before the
	// notice goes out. The ticker ticks every 15s by default, so this is a
	// few passes of an operator still typing.
	invalidationDebounce = 45 * time.Second
	// invalidationMaxWait caps the coalescing: edits that keep coming
	// still reach the worker, because a worker building to old criteria
	// is the thing this exists to prevent.
	invalidationMaxWait = 5 * time.Minute
	// invalidationNotAfter bounds a held notice. A pane worker that never
	// comes to rest in a week has bigger problems, and a notice that old
	// says less than the task itself would.
	invalidationNotAfter = 7 * 24 * time.Hour
)

// taskFingerprint is what a worker was last told about, as hashes. The
// profile keeps its name beside the hash, because the notice names it.
type taskFingerprint struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Acceptance  string `json:"acceptance"`
	Profile     string `json:"profile"`
	ProfileName string `json:"profile_name"`
}

// invalidationRecord is one task's state: the fingerprint its worker last
// heard about, which worker that was, and a change waiting out its
// debounce. Pending holds the newest fingerprint seen, so the notice
// compares what the worker knows with what is true now, however many edits
// happened in between.
type invalidationRecord struct {
	Worker       string           `json:"worker"`
	Known        taskFingerprint  `json:"known"`
	Pending      *taskFingerprint `json:"pending,omitempty"`
	PendingSince time.Time        `json:"pending_since,omitzero"`
	LastChange   time.Time        `json:"last_change,omitzero"`
	// The sideways half (siblingdigest.go): what each related task had
	// already produced, the events waiting for a digest, and the digest
	// handed to the message queue but not yet known delivered. Related
	// is nil only in a record written before digests existed, which
	// baselines on first sight rather than delivering history.
	Related           map[string]relatedCursor `json:"related,omitempty"`
	SiblingPending    []relatedEvent           `json:"sibling_pending,omitempty"`
	SiblingSince      time.Time                `json:"sibling_since,omitzero"`
	SiblingLastChange time.Time                `json:"sibling_last_change,omitzero"`
	SiblingQueued     *queuedSiblingDigest     `json:"sibling_queued,omitempty"`
	SiblingLastDigest time.Time                `json:"sibling_last_digest,omitzero"`
}

type invalidationState struct {
	V     int                           `json:"v"`
	Tasks map[string]invalidationRecord `json:"tasks"`
}

func invalidationPath() string { return filepath.Join(stateDir(), "invalidation.json") }

// invalidationEnv is what the pass uses, so tests can stand in for the
// config, the task store and the message queue.
type invalidationEnv struct {
	// loadCfg reads the config fresh. The ticker hot-reloads only its
	// worker backend, so t.cfg would never see a profile edit; a config
	// that doesn't parse (an edit in progress, say) skips the pass and
	// keeps the state, rather than treating every profile as changed.
	loadCfg func() (Config, error)
	show    func(string) (Task, error)
	// send queues one notice of the given kind and returns the message
	// id. Key makes a retry after a crash safe, and notAfter derives
	// from the pending record so the request a key is bound to never
	// moves between attempts.
	send func(task, text, key, kind string, notAfter time.Time) (string, error)
	// messageState is a queued message's state now, so a sibling digest
	// isn't settled until the queue says it was delivered. Nil (tests
	// with a recording sender) counts as delivered.
	messageState func(id string) (string, error)
	// breaker and parked gate a sibling digest; nil takes the live
	// checks.
	breaker func(id string) bool
	parked  func(id string) bool
	logf    func(format string, args ...any)
}

func init() {
	registerTickHook(tickHook{Name: "invalidation", Run: func(t Ticker, p tickPass) error {
		env := invalidationEnv{
			loadCfg: loadConfig,
			show:    t.tasks.Show,
			send:    invalidationSender(tickerMessageEnv(t, p)),
			messageState: func(id string) (string, error) {
				m, err := readMessage(id)
				if err != nil {
					return "", err
				}
				return m.State, nil
			},
		}
		if t.log != nil {
			env.logf = t.log.Printf
		}
		return invalidationPass(env, p)
	}})
}

// invalidationSender queues a notice with interrupt urgency through the
// ordinary message queue: a running pi turn is steered at its next
// tool-call boundary, and anything that can't be steered — a pane worker,
// a tripped breaker, an older extension — is held outside the agent and
// delivered at its next rest. The steer still takes the breaker check and
// leaves its note, as any steer does.
func invalidationSender(menv messageEnv) func(task, text, key, kind string, notAfter time.Time) (string, error) {
	return func(task, text, key, kind string, notAfter time.Time) (string, error) {
		res, err := sendMessage(menv, messageSendOpts{
			Task: task, Text: text, Key: key, By: "ticker", Kind: kind,
			Urgency: messageInterrupt, NotAfter: notAfter.UTC().Format(time.RFC3339),
		})
		return res.ID, err
	}
}

// invalidationPass is one ticker pass: fingerprint every task with a live
// worker, coalesce what moved, and send the notices that have sat still
// long enough. One task failing doesn't stop the rest.
func invalidationPass(env invalidationEnv, p tickPass) error {
	cfg, err := env.loadCfg()
	if err != nil {
		return fmt.Errorf("config unreadable, keeping the last fingerprints: %w", err)
	}
	state, err := loadInvalidationState()
	if err != nil {
		return err
	}
	now := p.Now.UTC()
	ix := newSiblingIndex(p, env.show)
	var errs []error
	for _, th := range p.Threads {
		rec, seen := state.Tasks[th.Task.ID]
		if th.Agent == nil && !seen {
			// Never had a worker the ticker saw: its first worker reads
			// the current task, and the plan's history isn't news.
			continue
		}
		// The list leaves descriptions out, and only a task with a live
		// worker or a record worth keeping current is worth a show.
		b, err := env.show(th.Task.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", th.Task.ID, err))
			continue
		}
		if !seen {
			rec = invalidationRecord{Worker: workerIdentity(th.Agent), Known: fingerprintTask(cfg, b), Related: baselineRelated(ix, b)}
			state.Tasks[b.ID] = rec
			continue
		}
		if th.Agent != nil {
			if err := ownTaskNotice(env, cfg, th, b, &rec, now); err != nil {
				errs = append(errs, err)
			}
		}
		// The sideways half runs whether or not a worker is live, so an
		// event that lands while a worker is dead is already pending
		// when its replacement starts.
		if err := siblingDigestPass(env, ix, th, b, &rec, now); err != nil {
			errs = append(errs, err)
		}
		state.Tasks[b.ID] = rec
	}
	if p.AgentsComplete {
		// A record lives as long as its task is on the board, worker or
		// not; a closed task is in neither the threads nor the list, and
		// its cursor has nobody left to tell. A partial agent list
		// proves nothing about who is gone, so it prunes nothing.
		onBoard := map[string]bool{}
		for _, th := range p.Threads {
			onBoard[th.Task.ID] = true
		}
		for _, b := range p.AllTasks {
			onBoard[b.ID] = true
		}
		for id := range state.Tasks {
			if !onBoard[id] {
				delete(state.Tasks, id)
			}
		}
	}
	if err := saveInvalidationState(state); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// ownTaskNotice is the downward half for one task with a live worker:
// fingerprint its task and profile, coalesce what moved, and send the
// notice once the change has sat still long enough.
func ownTaskNotice(env invalidationEnv, cfg Config, th Thread, b Task, rec *invalidationRecord, now time.Time) error {
	worker := workerIdentity(th.Agent)
	cur := fingerprintTask(cfg, b)
	if rec.Worker != worker {
		// A replacement — a shift, a rotation, a fresh dispatch. It read
		// the current text when it started, so this is its baseline, not
		// news. Only the fingerprint resets: the related-task cursor and
		// any undelivered digest are the task's, not the old worker's.
		rec.Worker, rec.Known = worker, cur
		rec.Pending, rec.PendingSince, rec.LastChange = nil, time.Time{}, time.Time{}
		return nil
	}
	switch {
	case cur == rec.Known:
		// Edited back to what the worker knows, or nothing moved.
		rec.Pending, rec.PendingSince, rec.LastChange = nil, time.Time{}, time.Time{}
	case rec.Pending == nil || *rec.Pending != cur:
		if rec.Pending == nil {
			rec.PendingSince = now
		}
		pending := cur
		rec.Pending, rec.LastChange = &pending, now
	}
	if rec.Pending != nil && !now.Before(rec.PendingSince.Add(invalidationNotAfter)) {
		// The change waited out its whole notice window — a task
		// needs_me for a week, say. Sending now would name a
		// not-after already passed, which the queue refuses on every
		// tick from here. It is a fresh change as far as delivery
		// goes; the worker still has not heard it.
		rec.PendingSince, rec.LastChange = now, now.Add(-invalidationDebounce)
	}
	if rec.Pending != nil && b.Status == StatusInProgress && invalidationDue(*rec, now) {
		// Only an in-progress task is told. A needs_me worker is waiting
		// on an answer, and a notice shouldn't start the turn that
		// answer is supposed to start; the pending change waits, and
		// goes out when the task is working again.
		changes := fingerprintChanges(rec.Known, *rec.Pending)
		text := invalidationNotice(b.ID, changes, rec.Pending.ProfileName)
		key := invalidationKey(b.ID, worker, rec.Known, *rec.Pending, rec.PendingSince)
		if _, err := env.send(b.ID, text, key, messageKindTaskInvalidation, rec.PendingSince.Add(invalidationNotAfter)); err != nil {
			return fmt.Errorf("%s: notice: %w", b.ID, err)
		}
		if env.logf != nil {
			env.logf("invalidation: told %s's worker that %s changed", b.ID, strings.Join(changes, ", "))
		}
		rec.Known = *rec.Pending
		rec.Pending, rec.PendingSince, rec.LastChange = nil, time.Time{}, time.Time{}
	}
	return nil
}

func invalidationDue(rec invalidationRecord, now time.Time) bool {
	return !now.Before(rec.LastChange.Add(invalidationDebounce)) ||
		!now.Before(rec.PendingSince.Add(invalidationMaxWait))
}

// workerIdentity names the session a fingerprint belongs to. A native
// worker's session file moves on rotation, a pane's id moves on a shift,
// and either way the replacement read the current text itself.
func workerIdentity(a *Agent) string {
	return strings.Join([]string{a.Backend, a.Host, a.PaneID, a.Session.Value}, "|")
}

func fingerprintTask(cfg Config, b Task) taskFingerprint {
	name, text := cfg.taskProfile(b)
	return taskFingerprint{
		Title:       invalidationHash(b.Title),
		Description: invalidationHash(descriptionOutsideAcceptance(b.Description)),
		// The section as written, not the parsed criteria: a line before
		// the first bullet belongs to neither the criteria nor the
		// description outside the section, and an edit there still has
		// to reach the worker.
		Acceptance:  invalidationHash(acceptanceSection(b.Description)),
		Profile:     invalidationHash(name + "\x00" + text),
		ProfileName: name,
	}
}

func invalidationHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// descriptionOutsideAcceptance is the description with its acceptance
// section removed, so an edit to the criteria alone doesn't also read as
// an edit to the description. It follows acceptanceCriteria: the section
// runs from its heading to the next top-level heading.
func descriptionOutsideAcceptance(desc string) string {
	outside, _ := splitAcceptance(desc)
	return outside
}

// acceptanceSection is the acceptance section as written, heading aside.
func acceptanceSection(desc string) string {
	_, in := splitAcceptance(desc)
	return in
}

func splitAcceptance(desc string) (outside, section string) {
	var out, sec []string
	in := false
	for line := range strings.SplitSeq(desc, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "#") && !strings.HasPrefix(t, "###") {
			in = strings.EqualFold(strings.TrimRight(t, " :"), acceptHeading)
			if in {
				continue
			}
		}
		if in {
			sec = append(sec, line)
		} else {
			out = append(out, line)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n")), strings.TrimSpace(strings.Join(sec, "\n"))
}

// fingerprintChanges names what moved, in the words the notice uses.
func fingerprintChanges(known, cur taskFingerprint) []string {
	var out []string
	if known.Title != cur.Title {
		out = append(out, "its title")
	}
	if known.Description != cur.Description {
		out = append(out, "its description")
	}
	if known.Acceptance != cur.Acceptance {
		out = append(out, "its acceptance criteria")
	}
	if known.Profile != cur.Profile {
		out = append(out, "the repository profile it resolves to")
	}
	return out
}

// invalidationNotice is the whole message: what changed, and where the
// current text lives. No copy of the new text rides along.
func invalidationNotice(task string, changes []string, profileName string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Your task %s changed while you're working on it: %s.\n\n", task, joinPlain(changes))
	b.WriteString("Re-read the task before you go further, and check the work you've already done against what it says now:\n\n")
	fmt.Fprintf(&b, "    quartermaster show %s\n", task)
	if slices.Contains(changes, "the repository profile it resolves to") {
		fmt.Fprintf(&b, "    quartermaster profile %s\n", task)
		fmt.Fprintf(&b, "\nThe profile is now %q. Its guidance and the stop lines in that output are the ones that hold from here.\n", profileName)
	}
	b.WriteString("\nThis notice deliberately doesn't copy the new text, because a copy here would go stale the moment the task changes again. The task is the authority. If the change makes work you've already pushed wrong, say so plainly in your report rather than quietly carrying on.")
	return b.String()
}

// joinPlain is "a", "a and b", "a, b and c".
func joinPlain(parts []string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	default:
		return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
	}
}

// invalidationKey binds one notice to one change for one worker, so a
// ticker that dies between sending and saving its state retries into the
// message queue's dedupe instead of telling the worker twice. The pending
// stamp is part of it: it never moves between retries of the same change,
// but the same transition can honestly happen twice (criteria edited,
// edited back, edited again), and a key naming only the transition would
// meet the first notice's record with a different not-after — a key
// conflict on every tick, and the worker never told.
func invalidationKey(task, worker string, known, cur taskFingerprint, since time.Time) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		task, worker, since.UTC().Format(time.RFC3339Nano),
		known.Title, known.Description, known.Acceptance, known.Profile,
		cur.Title, cur.Description, cur.Acceptance, cur.Profile,
	}, "\x00")))
	return "invalidation-" + hex.EncodeToString(sum[:16])
}

func loadInvalidationState() (invalidationState, error) {
	state := invalidationState{V: 1, Tasks: map[string]invalidationRecord{}}
	b, err := os.ReadFile(invalidationPath())
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(b, &state); err != nil {
		// Fingerprints are a cache of what workers were told, not a record
		// anyone acts on. An unreadable one re-baselines rather than
		// failing every tick from here.
		return invalidationState{V: 1, Tasks: map[string]invalidationRecord{}}, nil
	}
	if state.Tasks == nil {
		state.Tasks = map[string]invalidationRecord{}
	}
	return state, nil
}

func saveInvalidationState(state invalidationState) error {
	b, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(invalidationPath(), b)
}
