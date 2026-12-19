package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Signals are named facts a worker sets on its own task for other workers to
// wait on: "task-11/deploy is verified". A signal is addressed <task>/<name>,
// its latest value wins and its history is kept, one JSON line per value, in
// signals/<task>/<name>.jsonl. Waiting is a watch of kind signal
// (watch.go), so a waiter is woken once by the ticker instead of polling in
// its own context.
//
// A signal is an observation, never authority: it grants nothing, and the
// step a waiter takes next runs its own autonomy check as before.

// Signal sources.
const (
	// signalAsserted: an agent said so, with evidence a reader can check.
	signalAsserted = "asserted"
	// signalObserved: the ticker saw it (a PR merged, a run succeeded).
	signalObserved = "observed"
)

const (
	signalNoteMax     = 1000 // runes
	signalEvidenceMax = 10
	signalURLMax      = 2048
)

// signalWordRE is what a signal's name and each value may be.
var signalWordRE = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,47}$`)

// signalSHARE is a commit named as evidence.
var signalSHARE = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// signalEvidence is one thing a reader can check a signal against: a URL
// (a run, a PR, a page) or a commit.
type signalEvidence struct {
	Kind string `json:"kind"` // run, pr, url, commit
	URL  string `json:"url,omitempty"`
	SHA  string `json:"sha,omitempty"`
}

// signalRecord is one value of a signal, as stored and as returned.
type signalRecord struct {
	V        int              `json:"v"`
	ID       string           `json:"id"`
	Task     string           `json:"bead"` // compat: phase B (#434)
	Name     string           `json:"name"`
	Value    string           `json:"value"`
	Seq      int64            `json:"seq"`
	Source   string           `json:"source"`
	By       *qmpActor        `json:"by,omitempty"`
	Evidence []signalEvidence `json:"evidence,omitempty"`
	// Note is English: stored verbatim, never matched by code, and never
	// put into a prompt to another worker.
	Note      string     `json:"note,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	At        time.Time  `json:"at"`
}

// Addr is the signal's address, <task>/<name>.
func (s signalRecord) Addr() string { return s.Task + "/" + s.Name }

// signalEmitRequest is one emit. Its digest (without key) binds an
// idempotency key in the signal family.
type signalEmitRequest struct {
	V        int              `json:"v"`
	Task     string           `json:"bead"` // compat: phase B (#434)
	Name     string           `json:"name"`
	Value    string           `json:"value"`
	Source   string           `json:"source"`
	Evidence []signalEvidence `json:"evidence,omitempty"`
	Note     string           `json:"note,omitempty"`
	Key      string           `json:"key,omitempty"`
}

func signalsDir() string { return filepath.Join(stateDir(), "signals") }

func signalPath(task, name string) string {
	return filepath.Join(signalsDir(), task, name+".jsonl")
}

// checkCoordTask refuses a task id that is not one: a signal or lease names
// its task in a path and in a wake.
func checkCoordTask(field, task string) error {
	if !taskName.MatchString(task) || len(task) > 128 {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": field}, "%s %q is not a task id", field, task)
	}
	return nil
}

// checkSignalWord refuses a name or value outside signalWordRE.
func checkSignalWord(field, s string) error {
	if !signalWordRE.MatchString(s) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": field, "pattern": signalWordRE.String()},
			"%s %q must match %s (lowercase, starting with a letter)", field, s, signalWordRE.String())
	}
	return nil
}

// parseSignalAddr splits <task>/<name>.
func parseSignalAddr(addr string) (task, name string, err error) {
	task, name, ok := strings.Cut(strings.TrimSpace(addr), "/")
	if !ok {
		return "", "", qmpErr(qmpInvalidRequest, map[string]any{"field": "signal"},
			"signal %q is not <task>/<name> (task-11/deploy)", addr)
	}
	if err := checkCoordTask(compatTaskKey, task); err != nil {
		return "", "", err
	}
	if err := checkSignalWord("name", name); err != nil {
		return "", "", err
	}
	return task, name, nil
}

// parseSignalEvidence reads one --evidence: an http(s) URL, its kind taken
// from its shape (an Actions run, a pull request, any other page), or
// commit:<sha>.
func parseSignalEvidence(raw string) (signalEvidence, error) {
	raw = strings.TrimSpace(raw)
	bad := func(why string) error {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "evidence"},
			"evidence %q %s; give an http(s) URL or commit:<sha>", shortTitle(raw, 80), why)
	}
	if sha, ok := strings.CutPrefix(raw, "commit:"); ok {
		sha = strings.ToLower(sha)
		if !signalSHARE.MatchString(sha) {
			return signalEvidence{}, bad("is not a commit sha")
		}
		return signalEvidence{Kind: "commit", SHA: sha}, nil
	}
	if len(raw) > signalURLMax || strings.ContainsFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return signalEvidence{}, bad("is too long or has control characters")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return signalEvidence{}, bad("is not an http(s) URL")
	}
	kind := "url"
	switch {
	case strings.Contains(u.Path, "/actions/runs/"):
		kind = "run"
	case strings.Contains(u.Path, "/pull/"):
		kind = "pr"
	}
	return signalEvidence{Kind: kind, URL: raw}, nil
}

// validateSignalEmit checks req before anything is written.
func validateSignalEmit(req *signalEmitRequest) error {
	if req.V == 0 {
		req.V = qmpVersion
	}
	if err := qmpCheckVersion(req.V); err != nil {
		return err
	}
	if err := checkCoordTask(compatTaskKey, req.Task); err != nil {
		return err
	}
	if err := checkSignalWord("name", req.Name); err != nil {
		return err
	}
	if err := checkSignalWord("value", req.Value); err != nil {
		return err
	}
	switch req.Source {
	case "":
		req.Source = signalAsserted
	case signalAsserted, signalObserved:
	default:
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "source"}, "source %q is not asserted or observed", req.Source)
	}
	if len(req.Evidence) > signalEvidenceMax {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "evidence", "max": signalEvidenceMax},
			"a signal carries at most %d pieces of evidence", signalEvidenceMax)
	}
	// Evidence built by a caller other than the CLI holds to what
	// parseSignalEvidence would have made of it.
	for i, ev := range req.Evidence {
		raw := ev.URL
		if ev.Kind == "commit" {
			raw = "commit:" + ev.SHA
		}
		want, err := parseSignalEvidence(raw)
		if err != nil {
			return err
		}
		if want != ev {
			return qmpErr(qmpInvalidRequest, map[string]any{"field": "evidence", "index": i},
				"evidence %d is not one URL or commit:<sha> with the kind its shape gives (%s)", i, want.Kind)
		}
	}
	note, err := qmpText("note", req.Note, signalNoteMax)
	if err != nil {
		return err
	}
	req.Note = note
	return qmpCheckKey(req.Key)
}

// withSignalLock runs fn holding the signal's flock: emits of one signal
// serialize, so seq rises by one per value.
func withSignalLock(task, name string, fn func() error) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.withAdvisoryLock(context.Background(), "signal:"+task+"/"+name, fn)
	}
	dir := filepath.Join(signalsDir(), task)
	return withFlock(dir, filepath.Join(dir, name+".lock"), fn)
}

// readSignalHistory is every value of task/name, oldest first; nil when it
// was never set. A line that does not parse (a write cut short) is skipped.
func readSignalHistory(task, name string) ([]signalRecord, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		list, lerr := rt.ops.ListSignals(context.Background(), task, name)
		if lerr != nil {
			return nil, lerr
		}
		if len(list) == 0 {
			return nil, nil
		}
		return storeConvert[[]signalRecord](list)
	}
	b, err := os.ReadFile(signalPath(task, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []signalRecord
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var s signalRecord
		if json.Unmarshal(line, &s) != nil || s.ID == "" {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

// latestSignal is task/name's current value, or nil.
func latestSignal(task, name string) (*signalRecord, error) {
	hist, err := readSignalHistory(task, name)
	if err != nil || len(hist) == 0 {
		return nil, err
	}
	s := hist[len(hist)-1]
	return &s, nil
}

// emitSignal records req as the next value of its signal, stamped by and
// now, and announces it as a signal.set event. With a key it runs once per
// key: the same key and request returns the first value with deduped set; a
// different request with that key is key_conflict.
func emitSignal(req signalEmitRequest, by *qmpActor, now time.Time) (signalRecord, bool, error) {
	if err := validateSignalEmit(&req); err != nil {
		return signalRecord{}, false, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	return qmpIdempotent(qmpFamilySignal, req.Key, req, qmpIDSignal, now, func(id string) (signalRecord, error) {
		var rec signalRecord
		fresh := false
		err := withSignalLock(req.Task, req.Name, func() error {
			hist, err := readSignalHistory(req.Task, req.Name)
			if err != nil {
				return err
			}
			var seq int64
			for _, h := range hist {
				if h.ID == id { // an interrupted keyed emit already wrote it
					rec = h
					return nil
				}
				seq = max(seq, h.Seq)
			}
			rec = signalRecord{
				V: qmpVersion, ID: id, Task: req.Task, Name: req.Name, Value: req.Value,
				Seq: seq + 1, Source: req.Source, By: by, Evidence: req.Evidence, Note: req.Note, At: now,
			}
			fresh = true
			if rt, ok, rerr := openRuntimePG(context.Background()); rerr != nil {
				return rerr
			} else if ok {
				srec, cerr := storeConvert[store.SignalRecord](rec)
				if cerr != nil {
					return cerr
				}
				stored, aerr := rt.ops.AppendSignal(context.Background(), srec)
				if aerr != nil {
					return aerr
				}
				rec, cerr = storeConvert[signalRecord](stored)
				return cerr
			}
			return appendPrivateJSONL(signalPath(req.Task, req.Name), rec)
		})
		if err != nil {
			return signalRecord{}, err
		}
		if fresh {
			data, _ := json.Marshal(map[string]any{"name": rec.Name, "value": rec.Value, "seq": rec.Seq, "source": rec.Source})
			_, _ = qmpEmit(qmpEvent{
				Kind: qmpEventSignalSet, At: now, Audience: []string{"coordinator"},
				Subject: qmpSubject{Task: rec.Task, Signal: rec.ID},
				Data:    data,
				Text:    fmt.Sprintf("%s = %s (%s)", rec.Addr(), rec.Value, rec.Source),
			})
		}
		return rec, nil
	})
}

// listSignals is the latest value of every signal, of one task when task is
// set, ordered by task and name.
func listSignals(task string) ([]signalRecord, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		return rt.listLatestSignals(context.Background(), task)
	}
	tasks, err := os.ReadDir(signalsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []signalRecord
	for _, bd := range tasks {
		if !bd.IsDir() || (task != "" && bd.Name() != task) || !taskName.MatchString(bd.Name()) {
			continue
		}
		files, err := os.ReadDir(filepath.Join(signalsDir(), bd.Name()))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			name, ok := strings.CutSuffix(f.Name(), ".jsonl")
			if !ok || f.IsDir() || !signalWordRE.MatchString(name) {
				continue
			}
			s, err := latestSignal(bd.Name(), name)
			if err != nil {
				return nil, err
			}
			if s != nil {
				out = append(out, *s)
			}
		}
	}
	slices.SortFunc(out, func(a, b signalRecord) int {
		return cmp.Or(strings.Compare(a.Task, b.Task), strings.Compare(a.Name, b.Name))
	})
	return out, nil
}

// signalByText names who set s, for a wake or a listing: kinds and task ids
// only, never free text.
func signalByText(s signalRecord) string {
	if s.Source == signalObserved {
		return "observed by the ticker"
	}
	if s.By == nil {
		return s.Source
	}
	who := s.By.Kind
	switch {
	case s.By.Task != "":
		who += " " + s.By.Task
	case s.By.Name != "" && s.By.Name != s.By.Kind:
		who += " " + s.By.Name
	}
	return s.Source + " by " + who
}

// SignalWatchParams is a wait on a signal: the waiter is woken once by the
// first value set after AfterSeq that is one of Values (any value when
// Values is empty).
type SignalWatchParams struct {
	Task     string   `json:"bead"` // compat: phase B (#434)
	Name     string   `json:"name"`
	Values   []string `json:"values,omitempty"`
	AfterSeq int64    `json:"after_seq"`
}

// signalWatchLabel is a signal watch's default label.
func signalWatchLabel(p SignalWatchParams) string {
	if len(p.Values) == 0 {
		return fmt.Sprintf("signal %s/%s set", p.Task, p.Name)
	}
	return fmt.Sprintf("signal %s/%s = %s", p.Task, p.Name, strings.Join(p.Values, "|"))
}

// validateSignalWatchParams checks a signal watch's parameters.
func validateSignalWatchParams(p *SignalWatchParams) error {
	if p == nil {
		return errors.New("signal watches are registered with `quartermaster signal wait <task>/<name> --value V`")
	}
	if err := checkCoordTask(compatTaskKey, p.Task); err != nil {
		return err
	}
	if err := checkSignalWord("name", p.Name); err != nil {
		return err
	}
	for _, v := range p.Values {
		if err := checkSignalWord("value", v); err != nil {
			return err
		}
	}
	if p.AfterSeq < 0 {
		return errors.New("signal watch after_seq must not be negative")
	}
	return nil
}

// evalSignalWatch reports the first value of the watched signal set after
// the wait began that the waiter waits for. Its evidence names the value's
// sig- id; it carries typed fields only, never the signal's note.
func evalSignalWatch(p *SignalWatchParams) (watchEvalResult, error) {
	if p == nil {
		return watchEvalResult{}, errors.New("missing signal params")
	}
	hist, err := readSignalHistory(p.Task, p.Name)
	if err != nil {
		return watchEvalResult{}, err
	}
	for _, s := range hist {
		if s.Seq <= p.AfterSeq || (len(p.Values) > 0 && !slices.Contains(p.Values, s.Value)) {
			continue
		}
		ev := fmt.Sprintf("%s is %s (%s, seq %d, %s at %s)", s.Addr(), s.Value, s.ID, s.Seq, signalByText(s), s.At.UTC().Format(time.RFC3339))
		if last := hist[len(hist)-1]; last.Seq != s.Seq {
			ev += fmt.Sprintf("; it has since become %s (%s, seq %d)", last.Value, last.ID, last.Seq)
		}
		ev += fmt.Sprintf("; `quartermaster signal get %s` shows its evidence", s.Addr())
		return watchEvalResult{Triggered: true, Evidence: ev}, nil
	}
	return watchEvalResult{}, nil
}
