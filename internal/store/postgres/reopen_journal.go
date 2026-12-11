package postgres

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// The reopen journal is an append-only, fsynced JSONL file outside PGDATA. It
// holds every recorded frontier and every release, so a frontier stays usable
// only while no writer has been released after it. A restore can roll the
// database back; it cannot roll this file back.

const reopenJournalVersion = 1
const reopenJournalMaxBytes = 32 << 20

// CheckIndependent is a necessary topology check, not a claim about backup
// hardware or the operator's custody of the mount.
func (j *ReopenJournal) CheckIndependent(pgdata string) error {
	if pgdata == "" || pgevPathWithin(j.path, pgdata) {
		return fmt.Errorf("%w: journal is not independent of PGDATA", store.ErrUnavailable)
	}
	var data, journal syscall.Stat_t
	if err := syscall.Stat(pgdata, &data); err != nil {
		return err
	}
	if err := syscall.Stat(j.path, &journal); err != nil {
		return err
	}
	if journal.Dev == data.Dev {
		return fmt.Errorf("%w: reopen journal must be on a device independent of PGDATA", store.ErrUnavailable)
	}
	return nil
}

func checkJournalDir(path string) error {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		fi, err := os.Lstat(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err == nil {
			st, ok := fi.Sys().(*syscall.Stat_t)
			if !ok || !fi.IsDir() || (int(st.Uid) != os.Geteuid() && st.Uid != 0) || (fi.Mode().Perm()&0022 != 0 && !(st.Uid == 0 && fi.Mode()&os.ModeSticky != 0)) {
				return fmt.Errorf("%w: unsafe reopen journal directory", store.ErrCorrupt)
			}
		}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

func readJournalFile(f *os.File) ([]byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() || fi.Mode().Perm()&0077 != 0 || int(st.Uid) != os.Geteuid() || st.Nlink != 1 {
		return nil, fmt.Errorf("%w: reopen journal is not an exclusively owned regular file", store.ErrCorrupt)
	}
	b, err := io.ReadAll(io.LimitReader(f, reopenJournalMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > reopenJournalMaxBytes {
		return nil, fmt.Errorf("%w: reopen journal exceeds size limit", store.ErrCorrupt)
	}
	return b, nil
}

// Journal entry kinds.
const (
	JournalFence         = "fence"
	JournalFrontier      = "frontier"
	JournalReleaseIntent = "release_intent"
	JournalReleased      = "released"
)

var (
	// ErrFrontierMissing reports that the journal holds no frontier for the
	// installation.
	ErrFrontierMissing = errors.New("no recorded frontier")
	// ErrFrontierStale reports that writers were released after the latest
	// recorded frontier, so writes may exist that it does not cover.
	ErrFrontierStale = errors.New("recorded frontier is stale")
)

// ReopenJournalEntry is one journal line.
type ReopenJournalEntry struct {
	V              int          `json:"v"`
	Seq            int64        `json:"seq"`
	At             time.Time    `json:"at"`
	Kind           string       `json:"kind"`
	InstallationID string       `json:"installation_id"`
	BarrierID      string       `json:"barrier_id,omitempty"`
	FrontierSHA256 string       `json:"frontier_sha256,omitempty"`
	Incarnation    *Incarnation `json:"incarnation,omitempty"`
	Frontier       *Frontier    `json:"frontier,omitempty"`
}

// ReopenJournal is the reopen journal at one path.
type ReopenJournal struct {
	path string
	now  func() time.Time
}

// OpenReopenJournal validates path (absolute, not inside any of the forbidden
// directories such as PGDATA, a regular private file when it exists) and
// returns a handle. It creates nothing until the first Append.
func OpenReopenJournal(path string, forbidden ...string) (*ReopenJournal, error) {
	path = strings.TrimSpace(path)
	if path == "" || !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%w: reopen journal path must be absolute", store.ErrInvalidInput)
	}
	path = filepath.Clean(path)
	if err := checkJournalDir(path); err != nil {
		return nil, err
	}
	for _, dir := range forbidden {
		if pgevPathWithin(path, dir) {
			return nil, fmt.Errorf("%w: reopen journal %s must live outside %s", store.ErrInvalidInput, path, dir)
		}
	}
	fi, err := os.Lstat(path)
	switch {
	case err == nil:
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: reopen journal %s is not a regular file", store.ErrCorrupt, path)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("%w: reopen journal %s has mode %04o; want 0600", store.ErrCorrupt, path, fi.Mode().Perm())
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	return &ReopenJournal{path: path, now: time.Now}, nil
}

// Path returns the journal path.
func (j *ReopenJournal) Path() string { return j.path }

// Entries returns every entry. A torn tail may be a release decision;
// never ignore or repair it.
func (j *ReopenJournal) Entries() ([]ReopenJournalEntry, error) {
	f, err := os.OpenFile(j.path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		return nil, err
	}
	raw, err := readJournalFile(f)
	if err != nil {
		return nil, err
	}
	entries, _, err := parseReopenJournal(raw)
	return entries, err
}

func parseReopenJournal(raw []byte) ([]ReopenJournalEntry, int, error) {
	complete := bytes.LastIndexByte(raw, '\n') + 1
	if complete != len(raw) {
		return nil, complete, fmt.Errorf("%w: torn reopen journal tail; release outcome unknown", store.ErrCorrupt)
	}
	var out []ReopenJournalEntry
	if complete == 0 {
		return nil, 0, nil
	}
	// raw[:complete] ends with a newline, so the last split element is empty.
	lines := bytes.Split(raw[:complete-1], []byte{'\n'})
	for i, line := range lines {
		if len(line) == 0 {
			return nil, complete, fmt.Errorf("%w: reopen journal line %d is empty", store.ErrCorrupt, i+1)
		}
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		var e ReopenJournalEntry
		if err := dec.Decode(&e); err != nil {
			return nil, complete, fmt.Errorf("%w: reopen journal line %d: %v", store.ErrCorrupt, i+1, err)
		}
		canonical, err := json.Marshal(e)
		if err != nil || !bytes.Equal(canonical, line) {
			return nil, complete, fmt.Errorf("%w: non-canonical or ambiguous journal entry", store.ErrCorrupt)
		}
		var trailing any
		if err := dec.Decode(&trailing); err != io.EOF {
			return nil, complete, fmt.Errorf("%w: trailing data in reopen journal", store.ErrCorrupt)
		}
		if e.V != reopenJournalVersion || e.Seq != int64(len(out))+1 || e.InstallationID == "" {
			return nil, complete, fmt.Errorf("%w: reopen journal line %d: bad version, sequence or installation", store.ErrCorrupt, i+1)
		}
		switch e.Kind {
		case JournalFence, JournalReleaseIntent, JournalReleased:
		case JournalFrontier:
			if e.Frontier == nil || e.Frontier.InstallationID != e.InstallationID || e.BarrierID != e.Frontier.BarrierID || e.Incarnation == nil || !e.Incarnation.Equal(e.Frontier.Incarnation) {
				return nil, complete, fmt.Errorf("%w: reopen journal line %d: frontier entry without a frontier", store.ErrCorrupt, i+1)
			}
			sum, err := e.Frontier.SHA256()
			if err != nil || sum != e.FrontierSHA256 {
				return nil, complete, fmt.Errorf("%w: reopen journal line %d: frontier digest mismatch", store.ErrCorrupt, i+1)
			}
		default:
			return nil, complete, fmt.Errorf("%w: reopen journal line %d: unknown kind %q", store.ErrCorrupt, i+1, e.Kind)
		}
		out = append(out, e)
	}
	return out, complete, nil
}

// locked opens the journal under an exclusive lock and hands fn the parsed
// entries. fn returns the entry to append (nil appends nothing).
func (j *ReopenJournal) locked(fn func(entries []ReopenJournalEntry) (*ReopenJournalEntry, error)) (ReopenJournalEntry, error) {
	dir := filepath.Dir(j.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ReopenJournalEntry{}, err
	}
	f, err := os.OpenFile(j.path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return ReopenJournalEntry{}, err
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return ReopenJournalEntry{}, err
	}
	raw, err := readJournalFile(f)
	if err != nil {
		return ReopenJournalEntry{}, err
	}
	entries, complete, err := parseReopenJournal(raw)
	if err != nil {
		return ReopenJournalEntry{}, err
	}
	ep, err := fn(entries)
	if err != nil || ep == nil {
		return ReopenJournalEntry{}, err
	}
	e := *ep
	e.V = reopenJournalVersion
	e.Seq = int64(len(entries)) + 1
	if e.At.IsZero() {
		e.At = j.now()
	}
	e.At = e.At.UTC()
	line, err := json.Marshal(e)
	if err != nil {
		return e, err
	}
	line = append(line, '\n')
	if complete+len(line) > reopenJournalMaxBytes {
		return e, fmt.Errorf("%w: reopen journal full", store.ErrUnavailable)
	}
	if _, err := f.WriteAt(line, int64(complete)); err != nil {
		return e, err
	}
	if err := f.Sync(); err != nil {
		return e, err
	}
	d, err := os.Open(dir)
	if err != nil {
		return e, err
	}
	defer func() { _ = d.Close() }()
	return e, d.Sync()
}

// Append durably appends e (assigning V, Seq and At) and returns it. It holds
// an exclusive lock on the file and fsyncs both the file and its directory.
func (j *ReopenJournal) Append(e ReopenJournalEntry) (ReopenJournalEntry, error) {
	return j.locked(func(entries []ReopenJournalEntry) (*ReopenJournalEntry, error) {
		if e.Kind == JournalReleaseIntent {
			// Compare-and-consume under the same exclusive journal lock, even if
			// the other releaser is attached to a different database.
			_, idx, err := latestFrontier(entries, e.InstallationID)
			if err != nil {
				return nil, err
			}
			if entries[idx].FrontierSHA256 != e.FrontierSHA256 {
				return nil, ErrFrontierStale
			}
			if err := checkFrontierFresh(entries, idx, Incarnation{}, ""); err != nil {
				return nil, err
			}
		}
		if e.Kind == JournalFrontier {
			if e.Frontier == nil || e.Incarnation == nil {
				return nil, ErrFrontierMissing
			}
			var previous *ReopenJournalEntry
			for i := len(entries) - 1; i >= 0; i-- {
				if entries[i].InstallationID == e.InstallationID {
					previous = &entries[i]
					break
				}
			}
			if previous == nil || (previous.Kind != JournalFence && previous.Kind != JournalFrontier) || previous.BarrierID != e.BarrierID || previous.Incarnation == nil || !previous.Incarnation.Equal(*e.Incarnation) {
				return nil, fmt.Errorf("%w: frontier does not extend the current source fence", ErrFrontierStale)
			}
		}
		return &e, nil
	})
}

// ensureSourceFence journals the fence of open, the barrier a bound source
// committed in its database, unless the journal already has it. It is the
// retry path for a crash or failed append after the fence committed. It
// refuses a barrier the journal shows was released (that database is a
// stale copy) and a database whose last release is not the journal's latest,
// so a copy restored to before a later release cannot author a fence.
func (j *ReopenJournal) ensureSourceFence(installationID, lastRelease string, open Barrier, live Incarnation) error {
	_, err := j.locked(func(entries []ReopenJournalEntry) (*ReopenJournalEntry, error) {
		latestRelease := ""
		for _, e := range entries {
			if e.InstallationID != installationID {
				continue
			}
			switch e.Kind {
			case JournalReleaseIntent, JournalReleased:
				if e.BarrierID == open.ID {
					return nil, fmt.Errorf("%w: barrier %s was already released per the journal; this database is a stale copy", ErrReopenRefused, open.ID)
				}
				latestRelease = e.BarrierID
			}
		}
		if latestRelease != lastRelease {
			return nil, fmt.Errorf("%w: database was last released under %q but the journal's latest release is %q", ErrReopenRefused, lastRelease, latestRelease)
		}
		for i := len(entries) - 1; i >= 0; i-- {
			e := entries[i]
			if e.InstallationID != installationID {
				continue
			}
			if (e.Kind == JournalFence || e.Kind == JournalFrontier) && e.BarrierID == open.ID && e.Incarnation != nil && e.Incarnation.Equal(live) {
				return nil, nil
			}
			break
		}
		inc := live
		return &ReopenJournalEntry{Kind: JournalFence, InstallationID: installationID, BarrierID: open.ID, Incarnation: &inc}, nil
	})
	return err
}

// latestFrontier returns the last frontier recorded for installationID and
// its index in entries.
func latestFrontier(entries []ReopenJournalEntry, installationID string) (Frontier, int, error) {
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Kind == JournalFrontier && e.InstallationID == installationID {
			return *e.Frontier, i, nil
		}
	}
	return Frontier{}, -1, fmt.Errorf("%w: the reopen journal holds no frontier for installation %s (record one with `store reopen record-frontier` while writers are fenced)", ErrFrontierMissing, installationID)
}

// checkFrontierFresh refuses the frontier at entries[idx] when a release was
// started after it. An intent without a completion is ambiguous, not a retry permit.
func checkFrontierFresh(entries []ReopenJournalEntry, idx int, live Incarnation, openBarrierID string) error {
	f := entries[idx]
	for _, e := range entries[idx+1:] {
		if e.InstallationID != f.InstallationID {
			continue
		}
		if e.Kind != JournalReleaseIntent && e.Kind != JournalReleased {
			continue
		}
		where := "unknown incarnation"
		if e.Incarnation != nil {
			where = e.Incarnation.String()
		}
		return fmt.Errorf("%w: barrier %s was released at %s on %s after the frontier recorded at %s; writes after that release are not covered",
			ErrFrontierStale, e.BarrierID, e.At.Format(time.RFC3339), where, f.Frontier.RecordedAt.Format(time.RFC3339))
	}
	return nil
}
