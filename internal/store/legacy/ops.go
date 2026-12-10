package legacy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *OpsStore implements store.OpsStore.
var _ store.OpsStore = (*OpsStore)(nil)

var deskSlugUnsafeRE = regexp.MustCompile(`[^a-z0-9_-]+`)

// OpsStore wraps all operational state-dir JSON/JSONL files under StateDir.
type OpsStore struct {
	s *Store
}

// ---------------------------------------------------------------------------
// TickerOps (state.json, ticker-heartbeat.json)

func (o *OpsStore) statePath() string { return filepath.Join(o.s.cfg.StateDir, "state.json") }
func (o *OpsStore) heartbeatPath() string {
	return filepath.Join(o.s.cfg.StateDir, "ticker-heartbeat.json")
}

func (o *OpsStore) LoadTickerHeartbeat(ctx context.Context) (store.TickerHeartbeat, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.TickerHeartbeat{}, false, err
	}
	b, err := os.ReadFile(o.heartbeatPath())
	if errors.Is(err, fs.ErrNotExist) {
		return store.TickerHeartbeat{}, false, nil
	}
	if err != nil {
		return store.TickerHeartbeat{}, false, err
	}
	var hb store.TickerHeartbeat
	if err := json.Unmarshal(b, &hb); err != nil || hb.LastTick.IsZero() {
		return store.TickerHeartbeat{}, false, nil
	}
	return hb, true, nil
}

func (o *OpsStore) SaveTickerHeartbeat(ctx context.Context, hb store.TickerHeartbeat) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	b, err := json.Marshal(hb)
	if err != nil {
		return err
	}
	return writeAtomic(o.heartbeatPath(), b)
}

func (o *OpsStore) LoadTickerState(ctx context.Context) (store.TickerState, error) {
	if err := ctx.Err(); err != nil {
		return store.TickerState{}, err
	}
	st := store.TickerState{
		Threads: map[string]store.TickerSnapshot{},
		PRs:     map[string]store.PRSnapshot{},
	}
	if b, err := os.ReadFile(o.statePath()); err == nil {
		_ = json.Unmarshal(b, &st)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return store.TickerState{}, err
	}
	if hb, ok, err := o.LoadTickerHeartbeat(ctx); err == nil && ok && hb.LastTick.After(st.LastTick) {
		st.LastTick = hb.LastTick
		if hb.Intervals != nil {
			st.Intervals = hb.Intervals
		}
	}
	if st.Threads == nil {
		st.Threads = map[string]store.TickerSnapshot{}
	}
	if st.PRs == nil {
		st.PRs = map[string]store.PRSnapshot{}
	}
	return st, nil
}

func (o *OpsStore) SaveTickerState(ctx context.Context, st store.TickerState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	core := st
	core.Verified = nil
	core.VerifyRepos = nil
	b, err := json.Marshal(core)
	if err != nil {
		return err
	}
	if err := writeAtomic(o.statePath(), b); err != nil {
		return err
	}
	if err := os.Remove(o.heartbeatPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// InboxOps (inbox/*.json, inbox/done/*.json)

func (o *OpsStore) inboxDir() string     { return filepath.Join(o.s.cfg.StateDir, "inbox") }
func (o *OpsStore) inboxDoneDir() string { return filepath.Join(o.inboxDir(), "done") }

func inboxEventFileName(ev store.InboxEvent) string {
	return fmt.Sprintf("%d-%s-%s.json", ev.At.UnixNano(), agentName(ev.Bead), ev.Kind)
}

func (o *OpsStore) WriteInboxEvent(ctx context.Context, ev store.InboxEvent) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := o.s.checkWritable(); err != nil {
		return "", err
	}
	if strings.TrimSpace(ev.Kind) == "" {
		return "", fmt.Errorf("%w: inbox event kind is required", store.ErrInvalidInput)
	}
	if err := safePathSegment(ev.Kind); err != nil {
		return "", err
	}
	if ev.Bead != "" {
		if err := safePathSegment(agentName(ev.Bead)); err != nil {
			return "", err
		}
	}
	if ev.At.IsZero() {
		ev.At = o.s.now()
	}
	name := inboxEventFileName(ev)
	if err := safePathSegment(name); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		return "", err
	}
	if err := writeAtomicPrivate(filepath.Join(o.inboxDir(), name), b); err != nil {
		return "", err
	}
	return name, nil
}

func readInboxDir(dir string, since time.Time) ([]store.InboxItem, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.InboxItem
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, ent.Name()))
		if err != nil {
			continue
		}
		var ev store.InboxEvent
		if json.Unmarshal(b, &ev) != nil {
			continue
		}
		if !since.IsZero() && ev.At.Before(since) {
			continue
		}
		out = append(out, store.InboxItem{InboxEvent: ev, ID: ent.Name()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (o *OpsStore) ListInbox(ctx context.Context) ([]store.InboxItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return readInboxDir(o.inboxDir(), time.Time{})
}

func (o *OpsStore) ArchiveInbox(ctx context.Context, ids []string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := o.s.checkWritable(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if err := ensurePrivateDir(o.inboxDoneDir()); err != nil {
		return 0, err
	}
	archived := 0
	for _, id := range ids {
		if err := safePathSegment(id); err != nil {
			return archived, err
		}
		src := filepath.Join(o.inboxDir(), id)
		dst := filepath.Join(o.inboxDoneDir(), id)
		if err := os.Rename(src, dst); err == nil {
			archived++
		} else if !errors.Is(err, fs.ErrNotExist) {
			return archived, err
		}
	}
	return archived, nil
}

func (o *OpsStore) ListArchivedInbox(ctx context.Context, since time.Time) ([]store.InboxItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return readInboxDir(o.inboxDoneDir(), since)
}

// ---------------------------------------------------------------------------
// DeskOps (desk/events/*.json, desk/events/done/, desk/cursor.json, desk/escalations.json)

func (o *OpsStore) deskDir() string            { return filepath.Join(o.s.cfg.StateDir, "desk") }
func (o *OpsStore) deskEventsDir() string      { return filepath.Join(o.deskDir(), "events") }
func (o *OpsStore) deskEventsDoneDir() string  { return filepath.Join(o.deskEventsDir(), "done") }
func (o *OpsStore) deskCursorPath() string     { return filepath.Join(o.deskDir(), "cursor.json") }
func (o *OpsStore) deskCursorLockPath() string { return filepath.Join(o.deskDir(), "cursor.lock") }
func (o *OpsStore) deskEscalationsPath() string {
	return filepath.Join(o.deskDir(), "escalations.json")
}

func deskEventSlug(e store.DeskEvent) string {
	raw := "fleet"
	isDlg := e.Kind == store.DeskKindDelegationDone || e.Kind == store.DeskKindDelegationFailed
	switch {
	case isDlg && e.DelegationID != "":
		raw = e.DelegationID
	case e.Bead != "":
		raw = agentName(e.Bead)
	case e.Target != "":
		raw = e.Target
	case e.DelegationID != "":
		raw = e.DelegationID
	}
	s := strings.Trim(deskSlugUnsafeRE.ReplaceAllString(strings.ToLower(raw), "-"), "-")
	if s == "" {
		return "fleet"
	}
	return s
}

func deskEventFileName(e store.DeskEvent) string {
	return fmt.Sprintf("%d-%s-%s.json", e.At.UnixNano(), deskEventSlug(e), e.Kind)
}

func (o *OpsStore) WriteDeskEvent(ctx context.Context, ev store.DeskEvent) (store.DeskEvent, string, error) {
	if err := ctx.Err(); err != nil {
		return store.DeskEvent{}, "", err
	}
	if err := o.s.checkWritable(); err != nil {
		return store.DeskEvent{}, "", err
	}
	if ev.Kind != store.DeskKindDecisionNeeded && ev.Kind != store.DeskKindDelegationDone && ev.Kind != store.DeskKindDelegationFailed {
		return store.DeskEvent{}, "", fmt.Errorf("%w: unknown desk event kind %q", store.ErrInvalidInput, ev.Kind)
	}
	var name string
	err := withFlock(o.deskDir(), o.deskCursorLockPath(), func() error {
		cur, err := o.LoadDeskCursor(ctx)
		if err != nil {
			return err
		}
		last := cur.Last
		for _, dir := range []string{o.deskEventsDir(), o.deskEventsDoneDir()} {
			entries, rerr := os.ReadDir(dir)
			if rerr != nil {
				continue
			}
			for _, ent := range entries {
				if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
					continue
				}
				if prefix, _, ok := strings.Cut(ent.Name(), "-"); ok {
					if ts, perr := strconv.ParseInt(prefix, 10, 64); perr == nil && ts > last {
						last = ts
					}
				}
			}
		}
		at := ev.At
		if at.IsZero() {
			at = o.s.now()
		}
		ns := at.UTC().UnixNano()
		if ns <= last {
			ns = last + 1
		}
		ev.At = time.Unix(0, ns).UTC()
		name = deskEventFileName(ev)
		cur.Version = 1
		cur.Last = ns
		cb, err := json.MarshalIndent(cur, "", "  ")
		if err != nil {
			return err
		}
		if err := writeAtomicPrivate(o.deskCursorPath(), cb); err != nil {
			return err
		}
		eb, err := json.MarshalIndent(ev, "", "  ")
		if err != nil {
			return err
		}
		return writeAtomicPrivate(filepath.Join(o.deskEventsDir(), name), eb)
	})
	return ev, name, err
}

func (o *OpsStore) ListDeskEvents(ctx context.Context) ([]store.DeskEventItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(o.deskEventsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.DeskEventItem
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(o.deskEventsDir(), ent.Name()))
		if err != nil {
			continue
		}
		var ev store.DeskEvent
		if json.Unmarshal(b, &ev) != nil {
			continue
		}
		out = append(out, store.DeskEventItem{DeskEvent: ev, ID: ent.Name()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (o *OpsStore) ArchiveDeskEvents(ctx context.Context, ids []string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := o.s.checkWritable(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if err := ensurePrivateDir(o.deskEventsDoneDir()); err != nil {
		return 0, err
	}
	archived := 0
	for _, id := range ids {
		if err := safePathSegment(id); err != nil {
			return archived, err
		}
		src := filepath.Join(o.deskEventsDir(), id)
		dst := filepath.Join(o.deskEventsDoneDir(), id)
		if err := os.Rename(src, dst); err == nil {
			archived++
		} else if !errors.Is(err, fs.ErrNotExist) {
			return archived, err
		}
	}
	return archived, nil
}

func (o *OpsStore) LoadDeskEscalations(ctx context.Context) (store.DeskEscalations, error) {
	if err := ctx.Err(); err != nil {
		return store.DeskEscalations{}, err
	}
	esc := store.DeskEscalations{
		Version: 1,
		Seen:    map[string]time.Time{},
		Routed:  map[string]string{},
	}
	b, err := os.ReadFile(o.deskEscalationsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return esc, nil
	}
	if err != nil {
		return store.DeskEscalations{}, err
	}
	if err := json.Unmarshal(b, &esc); err != nil {
		return store.DeskEscalations{}, fmt.Errorf("%w: desk escalations: %v", store.ErrCorrupt, err)
	}
	if esc.Version == 0 {
		esc.Version = 1
	}
	if esc.Seen == nil {
		esc.Seen = map[string]time.Time{}
	}
	if esc.Routed == nil {
		esc.Routed = map[string]string{}
	}
	return esc, nil
}

func (o *OpsStore) SaveDeskEscalations(ctx context.Context, esc store.DeskEscalations) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if esc.Version == 0 {
		esc.Version = 1
	}
	b, err := json.MarshalIndent(esc, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(o.deskEscalationsPath(), b)
}

func (o *OpsStore) LoadDeskCursor(ctx context.Context) (store.DeskCursor, error) {
	if err := ctx.Err(); err != nil {
		return store.DeskCursor{}, err
	}
	var c store.DeskCursor
	b, err := os.ReadFile(o.deskCursorPath())
	if errors.Is(err, fs.ErrNotExist) {
		return store.DeskCursor{Version: 1}, nil
	}
	if err != nil {
		return store.DeskCursor{}, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return store.DeskCursor{}, fmt.Errorf("%w: desk cursor: %v", store.ErrCorrupt, err)
	}
	if c.Version == 0 {
		c.Version = 1
	}
	return c, nil
}

func (o *OpsStore) SaveDeskCursor(ctx context.Context, cur store.DeskCursor) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if cur.Version == 0 {
		cur.Version = 1
	}
	b, err := json.MarshalIndent(cur, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(o.deskCursorPath(), b)
}

// ---------------------------------------------------------------------------
// OutboxOps (outbox/<agent>.md, outbox/<host>/<agent>.md, .autonomy, outbox-ledger.json)

func (o *OpsStore) outboxDir() string { return filepath.Join(o.s.cfg.StateDir, "outbox") }

func (o *OpsStore) outboxDirOn(host string) (string, error) {
	if host == "" || host == store.OutboxHostLocal {
		return o.outboxDir(), nil
	}
	if err := safePathSegment(host); err != nil {
		return "", err
	}
	return filepath.Join(o.outboxDir(), host), nil
}

func outboxExt(kind string) (string, error) {
	switch kind {
	case "", store.OutboxKindBrief:
		return ".md", nil
	case store.OutboxKindAutonomy:
		return ".autonomy", nil
	default:
		return "", fmt.Errorf("%w: unknown outbox kind %q", store.ErrInvalidInput, kind)
	}
}

func (o *OpsStore) QueueOutbox(ctx context.Context, msg store.OutboxMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if err := safePathSegment(msg.Agent); err != nil {
		return err
	}
	dir, err := o.outboxDirOn(msg.Host)
	if err != nil {
		return err
	}
	ext, err := outboxExt(msg.Kind)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, msg.Agent+ext), []byte(msg.Body))
}

func (o *OpsStore) ListOutbox(ctx context.Context, host string) ([]store.OutboxMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := o.outboxDirOn(host)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	normHost := host
	if normHost == "" {
		normHost = store.OutboxHostLocal
	}
	var out []store.OutboxMessage
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		var agent, kind string
		switch {
		case strings.HasSuffix(ent.Name(), ".md"):
			agent = strings.TrimSuffix(ent.Name(), ".md")
			kind = store.OutboxKindBrief
		case strings.HasSuffix(ent.Name(), ".autonomy"):
			agent = strings.TrimSuffix(ent.Name(), ".autonomy")
			kind = store.OutboxKindAutonomy
		default:
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, ent.Name()))
		if err != nil {
			continue
		}
		out = append(out, store.OutboxMessage{Host: normHost, Agent: agent, Kind: kind, Body: string(b)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Agent != out[j].Agent {
			return out[i].Agent < out[j].Agent
		}
		return out[i].Kind < out[j].Kind
	})
	return out, nil
}

func (o *OpsStore) ConsumeOutbox(ctx context.Context, host, agent, kind string) (store.OutboxMessage, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.OutboxMessage{}, false, err
	}
	if err := o.s.checkWritable(); err != nil {
		return store.OutboxMessage{}, false, err
	}
	if err := safePathSegment(agent); err != nil {
		return store.OutboxMessage{}, false, err
	}
	dir, err := o.outboxDirOn(host)
	if err != nil {
		return store.OutboxMessage{}, false, err
	}
	ext, err := outboxExt(kind)
	if err != nil {
		return store.OutboxMessage{}, false, err
	}
	p := filepath.Join(dir, agent+ext)
	claimTag, err := mintHexTag("consume", 6)
	if err != nil {
		return store.OutboxMessage{}, false, err
	}
	// Atomically claim the outbox file with a same-directory rename so at most
	// one concurrent consumer receives ok=true (zero double-delivery).
	claimPath := filepath.Join(dir, "."+agent+ext+"."+claimTag)
	if err := os.Rename(p, claimPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return store.OutboxMessage{}, false, nil
		}
		return store.OutboxMessage{}, false, err
	}
	b, err := os.ReadFile(claimPath)
	if err != nil {
		_ = os.Rename(claimPath, p)
		return store.OutboxMessage{}, false, err
	}
	if err := os.Remove(claimPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return store.OutboxMessage{}, false, err
	}
	normHost := host
	if normHost == "" {
		normHost = store.OutboxHostLocal
	}
	normKind := kind
	if normKind == "" {
		normKind = store.OutboxKindBrief
	}
	return store.OutboxMessage{Host: normHost, Agent: agent, Kind: normKind, Body: string(b)}, true, nil
}

func (o *OpsStore) ClearOutbox(ctx context.Context, agent string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if err := safePathSegment(agent); err != nil {
		return err
	}
	dirs := []string{o.outboxDir()}
	entries, err := os.ReadDir(o.outboxDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, ent := range entries {
		if ent.IsDir() {
			dirs = append(dirs, filepath.Join(o.outboxDir(), ent.Name()))
		}
	}
	for _, dir := range dirs {
		for _, suffix := range []string{".md", ".autonomy"} {
			if err := os.Remove(filepath.Join(dir, agent+suffix)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (o *OpsStore) MoveOutbox(ctx context.Context, fromAgent, toAgent string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if err := safePathSegment(fromAgent); err != nil {
		return err
	}
	if err := safePathSegment(toAgent); err != nil {
		return err
	}
	for _, ext := range []string{".md", ".autonomy"} {
		src := filepath.Join(o.outboxDir(), fromAgent+ext)
		dst := filepath.Join(o.outboxDir(), toAgent+ext)
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		if err := os.Rename(src, dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (o *OpsStore) outboxLedgerPath() string {
	return filepath.Join(o.s.cfg.StateDir, "outbox-ledger.json")
}
func (o *OpsStore) outboxLedgerLockPath() string {
	return filepath.Join(o.s.cfg.StateDir, "outbox-ledger.lock")
}

func normalizeOutboxLedger(l *store.OutboxLedger) {
	if l.Version == 0 {
		l.Version = 1
	}
	if l.Channels == nil {
		l.Channels = map[string]store.OutboxSurfaceState{}
	}
	for k, ch := range l.Channels {
		if ch.Entries == nil {
			ch.Entries = map[string]store.OutboxEntry{}
			l.Channels[k] = ch
		}
	}
}

func (o *OpsStore) LoadOutboxLedger(ctx context.Context) (store.OutboxLedger, error) {
	if err := ctx.Err(); err != nil {
		return store.OutboxLedger{}, err
	}
	l := store.OutboxLedger{Version: 1, Channels: map[string]store.OutboxSurfaceState{}}
	b, err := os.ReadFile(o.outboxLedgerPath())
	if errors.Is(err, fs.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return store.OutboxLedger{}, err
	}
	if err := json.Unmarshal(b, &l); err != nil {
		return store.OutboxLedger{}, fmt.Errorf("%w: outbox ledger: %v", store.ErrCorrupt, err)
	}
	normalizeOutboxLedger(&l)
	return l, nil
}

func (o *OpsStore) SaveOutboxLedger(ctx context.Context, ledger store.OutboxLedger) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	normalizeOutboxLedger(&ledger)
	b, err := json.MarshalIndent(ledger, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(o.outboxLedgerPath(), append(b, '\n'))
}

func (o *OpsStore) WithOutboxLedgerLock(ctx context.Context, fn func(*store.OutboxLedger) (bool, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	return withFlock(o.s.cfg.StateDir, o.outboxLedgerLockPath(), func() error {
		l, err := o.LoadOutboxLedger(ctx)
		if err != nil {
			return err
		}
		dirty, err := fn(&l)
		if err != nil {
			return err
		}
		if dirty {
			return o.SaveOutboxLedger(ctx, l)
		}
		return nil
	})
}

// ---------------------------------------------------------------------------
// AutonomyOps (autonomy.json, autonomy-off)

func (o *OpsStore) autonomyPath() string     { return filepath.Join(o.s.cfg.StateDir, "autonomy.json") }
func (o *OpsStore) autonomyStopPath() string { return filepath.Join(o.s.cfg.StateDir, "autonomy-off") }

func (o *OpsStore) LoadAutonomy(ctx context.Context) (store.AutonomyState, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.AutonomyState{}, false, err
	}
	b, err := os.ReadFile(o.autonomyPath())
	if errors.Is(err, fs.ErrNotExist) {
		return store.AutonomyState{}, false, nil
	}
	if err != nil {
		return store.AutonomyState{}, false, err
	}
	var st store.AutonomyState
	if err := json.Unmarshal(b, &st); err != nil {
		return store.AutonomyState{}, false, fmt.Errorf("%w: autonomy state: %v", store.ErrCorrupt, err)
	}
	return st, true, nil
}

func (o *OpsStore) SaveAutonomy(ctx context.Context, st store.AutonomyState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(o.autonomyPath(), append(b, '\n'))
}

func (o *OpsStore) IsAutonomyStopped(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, err := os.Stat(o.autonomyStopPath())
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (o *OpsStore) SetAutonomyStopped(ctx context.Context, stopped bool, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if !stopped {
		if err := os.Remove(o.autonomyStopPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if at.IsZero() {
		at = o.s.now()
	}
	return writeAtomic(o.autonomyStopPath(), []byte(at.UTC().Format(time.RFC3339)+"\n"))
}

// ---------------------------------------------------------------------------
// JournalOps (journal.jsonl)

func (o *OpsStore) journalPath() string { return filepath.Join(o.s.cfg.StateDir, "journal.jsonl") }

func (o *OpsStore) AppendJournal(ctx context.Context, rec store.JournalRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	if rec.At.IsZero() {
		rec.At = o.s.now()
	}
	rec.At = rec.At.UTC()
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(o.s.cfg.StateDir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(o.journalPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(b, '\n'))
	return errors.Join(werr, f.Close())
}

func (o *OpsStore) ReadJournal(ctx context.Context, since time.Time) ([]store.JournalRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(o.journalPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []store.JournalRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec store.JournalRecord
		if json.Unmarshal(line, &rec) == nil && !rec.At.IsZero() {
			if !since.IsZero() && rec.At.Before(since) {
				continue
			}
			out = append(out, rec)
		}
	}
	return out, sc.Err()
}

// ---------------------------------------------------------------------------
// CardOps (cards/<taskID>/question.json, cards/<taskID>/milestones.jsonl)

func (o *OpsStore) cardsDir() string { return filepath.Join(o.s.cfg.StateDir, "cards") }

func (o *OpsStore) cardDir(taskID string) (string, error) {
	if !store.ValidTaskID(taskID) {
		return "", fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, taskID)
	}
	return filepath.Join(o.cardsDir(), taskID), nil
}

func (o *OpsStore) GetQuestionCard(ctx context.Context, taskID string) (store.QuestionCard, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.QuestionCard{}, false, err
	}
	dir, err := o.cardDir(taskID)
	if err != nil {
		return store.QuestionCard{}, false, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "question.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return store.QuestionCard{}, false, nil
	}
	if err != nil {
		return store.QuestionCard{}, false, err
	}
	var c store.QuestionCard
	if err := json.Unmarshal(b, &c); err != nil {
		return store.QuestionCard{}, false, fmt.Errorf("%w: question card for %s: %v", store.ErrCorrupt, taskID, err)
	}
	if c.Version != 1 {
		return store.QuestionCard{}, false, fmt.Errorf("%w: question card for %s: unsupported version %d", store.ErrCorrupt, taskID, c.Version)
	}
	return c, true, nil
}

func (o *OpsStore) SaveQuestionCard(ctx context.Context, card store.QuestionCard) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	dir, err := o.cardDir(card.Bead)
	if err != nil {
		return err
	}
	if card.Version == 0 {
		card.Version = 1
	}
	b, err := json.MarshalIndent(card, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(filepath.Join(dir, "question.json"), append(b, '\n'))
}

func (o *OpsStore) ClearQuestionCard(ctx context.Context, taskID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	dir, err := o.cardDir(taskID)
	if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, "question.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (o *OpsStore) ListQuestionCards(ctx context.Context) ([]store.QuestionCard, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(o.cardsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.QuestionCard
	for _, ent := range entries {
		if !ent.IsDir() || !store.ValidTaskID(ent.Name()) {
			continue
		}
		if c, ok, err := o.GetQuestionCard(ctx, ent.Name()); err == nil && ok {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bead < out[j].Bead })
	return out, nil
}

func (o *OpsStore) AppendMilestone(ctx context.Context, rec store.MilestoneRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	dir, err := o.cardDir(rec.Bead)
	if err != nil {
		return err
	}
	if rec.Version == 0 {
		rec.Version = 1
	}
	if rec.At.IsZero() {
		rec.At = o.s.now()
	}
	rec.At = rec.At.UTC()
	return appendPrivateJSONL(filepath.Join(dir, "milestones.jsonl"), rec)
}

func (o *OpsStore) ListMilestones(ctx context.Context, taskID string) ([]store.MilestoneRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := o.cardDir(taskID)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, "milestones.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []store.MilestoneRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m store.MilestoneRecord
		if json.Unmarshal(line, &m) == nil && m.Phase != "" {
			out = append(out, m)
		}
	}
	return out, sc.Err()
}

// ---------------------------------------------------------------------------
// MessageOps (messages/<id>/message.json, messages/<id>/events.jsonl)

func (o *OpsStore) messagesDir() string { return filepath.Join(o.s.cfg.StateDir, "messages") }

func (o *OpsStore) messageDir(id string) (string, error) {
	if err := safePathSegment(id); err != nil {
		return "", err
	}
	return filepath.Join(o.messagesDir(), id), nil
}

func (o *OpsStore) SaveMessage(ctx context.Context, msg store.WorkerMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	dir, err := o.messageDir(msg.ID)
	if err != nil {
		return err
	}
	if msg.V == 0 {
		msg.V = store.ProtocolVersion
	}
	b, err := json.MarshalIndent(msg, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(filepath.Join(dir, "message.json"), append(b, '\n'))
}

func (o *OpsStore) GetMessage(ctx context.Context, id string) (store.WorkerMessage, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.WorkerMessage{}, false, err
	}
	dir, err := o.messageDir(id)
	if err != nil {
		return store.WorkerMessage{}, false, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "message.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return store.WorkerMessage{}, false, nil
	}
	if err != nil {
		return store.WorkerMessage{}, false, err
	}
	var m store.WorkerMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return store.WorkerMessage{}, false, fmt.Errorf("%w: message %s: %v", store.ErrCorrupt, id, err)
	}
	return m, true, nil
}

func (o *OpsStore) ListMessages(ctx context.Context) ([]store.WorkerMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(o.messagesDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.WorkerMessage
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		if m, ok, err := o.GetMessage(ctx, ent.Name()); err == nil && ok {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (o *OpsStore) AppendMessageEvent(ctx context.Context, id string, ev store.WorkerMessageEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	dir, err := o.messageDir(id)
	if err != nil {
		return err
	}
	if ev.At.IsZero() {
		ev.At = o.s.now()
	}
	ev.At = ev.At.UTC()
	return appendPrivateJSONL(filepath.Join(dir, "events.jsonl"), ev)
}

func (o *OpsStore) ListMessageEvents(ctx context.Context, id string) ([]store.WorkerMessageEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := o.messageDir(id)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, "events.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []store.WorkerMessageEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev store.WorkerMessageEvent
		if json.Unmarshal(line, &ev) == nil && ev.State != "" {
			out = append(out, ev)
		}
	}
	return out, sc.Err()
}

// ---------------------------------------------------------------------------
// SignalOps (signals/<taskID>/<name>.jsonl)

func (o *OpsStore) signalPath(taskID, name string) (string, error) {
	if !store.ValidTaskID(taskID) {
		return "", fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, taskID)
	}
	if err := safePathSegment(name); err != nil {
		return "", err
	}
	return filepath.Join(o.s.cfg.StateDir, "signals", taskID, name+".jsonl"), nil
}

func (o *OpsStore) AppendSignal(ctx context.Context, rec store.SignalRecord) (store.SignalRecord, error) {
	if err := ctx.Err(); err != nil {
		return store.SignalRecord{}, err
	}
	if err := o.s.checkWritable(); err != nil {
		return store.SignalRecord{}, err
	}
	p, err := o.signalPath(rec.Bead, rec.Name)
	if err != nil {
		return store.SignalRecord{}, err
	}
	lockPath := strings.TrimSuffix(p, ".jsonl") + ".lock"
	err = withFlock(filepath.Dir(p), lockPath, func() error {
		if rec.V == 0 {
			rec.V = store.ProtocolVersion
		}
		if rec.At.IsZero() {
			rec.At = o.s.now()
		}
		rec.At = rec.At.UTC()
		if rec.Seq <= 0 {
			existing, lerr := o.ListSignals(ctx, rec.Bead, rec.Name)
			if lerr != nil {
				return lerr
			}
			var maxSeq int64
			for _, ex := range existing {
				if ex.Seq > maxSeq {
					maxSeq = ex.Seq
				}
			}
			rec.Seq = maxSeq + 1
		}
		return appendPrivateJSONL(p, rec)
	})
	return rec, err
}

func (o *OpsStore) ListSignals(ctx context.Context, taskID, name string) ([]store.SignalRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := o.signalPath(taskID, name)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []store.SignalRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec store.SignalRecord
		if json.Unmarshal(line, &rec) == nil && rec.Name != "" {
			out = append(out, rec)
		}
	}
	return out, sc.Err()
}

func (o *OpsStore) LatestSignal(ctx context.Context, taskID, name string) (store.SignalRecord, bool, error) {
	list, err := o.ListSignals(ctx, taskID, name)
	if err != nil || len(list) == 0 {
		return store.SignalRecord{}, false, err
	}
	return list[len(list)-1], true, nil
}

// ---------------------------------------------------------------------------
// LeaseOps (leases/<sha256(resource)>/{lease.json,events.jsonl,fence,lock})

func (o *OpsStore) leasesDir() string { return filepath.Join(o.s.cfg.StateDir, "leases") }

func (o *OpsStore) leaseDir(resource string) (string, error) {
	if strings.TrimSpace(resource) == "" {
		return "", fmt.Errorf("%w: lease resource is required", store.ErrInvalidInput)
	}
	return filepath.Join(o.leasesDir(), store.SHA256Hex([]byte(resource))), nil
}

func (o *OpsStore) GetLease(ctx context.Context, resource string) (*store.ResourceLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := o.leaseDir(resource)
	if err != nil {
		return nil, err
	}
	return readLeaseAt(dir)
}

func readLeaseAt(dir string) (*store.ResourceLease, error) {
	b, err := os.ReadFile(filepath.Join(dir, "lease.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var l store.ResourceLease
	if err := json.Unmarshal(b, &l); err != nil || l.ID == "" {
		return nil, fmt.Errorf("%w: lease record %s", store.ErrCorrupt, filepath.Join(dir, "lease.json"))
	}
	return &l, nil
}

func (o *OpsStore) SaveLease(ctx context.Context, lease store.ResourceLease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	dir, err := o.leaseDir(lease.Resource)
	if err != nil {
		return err
	}
	if lease.V == 0 {
		lease.V = store.ProtocolVersion
	}
	b, err := json.Marshal(lease)
	if err != nil {
		return err
	}
	return writeAtomicPrivate(filepath.Join(dir, "lease.json"), append(b, '\n'))
}

func (o *OpsStore) ListLeases(ctx context.Context) ([]store.ResourceLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(o.leasesDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.ResourceLease
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		l, err := readLeaseAt(filepath.Join(o.leasesDir(), ent.Name()))
		if err == nil && l != nil {
			out = append(out, *l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Resource < out[j].Resource })
	return out, nil
}

func (o *OpsStore) ReadLeaseFence(ctx context.Context, resource string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	dir, err := o.leaseDir(resource)
	if err != nil {
		return 0, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "fence"))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%w: lease fence %s", store.ErrCorrupt, filepath.Join(dir, "fence"))
	}
	return n, nil
}

func (o *OpsStore) NextLeaseFence(ctx context.Context, resource string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := o.s.checkWritable(); err != nil {
		return 0, err
	}
	dir, err := o.leaseDir(resource)
	if err != nil {
		return 0, err
	}
	cur, err := o.ReadLeaseFence(ctx, resource)
	if err != nil {
		return 0, err
	}
	next := cur + 1
	if err := writeAtomicPrivate(filepath.Join(dir, "fence"), []byte(strconv.FormatInt(next, 10)+"\n")); err != nil {
		return 0, err
	}
	return next, nil
}

func (o *OpsStore) AppendLeaseEvent(ctx context.Context, resource string, ev store.ResourceLeaseEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	dir, err := o.leaseDir(resource)
	if err != nil {
		return err
	}
	if ev.V == 0 {
		ev.V = store.ProtocolVersion
	}
	if ev.At.IsZero() {
		ev.At = o.s.now()
	}
	ev.At = ev.At.UTC()
	return appendPrivateJSONL(filepath.Join(dir, "events.jsonl"), ev)
}

func (o *OpsStore) ListLeaseEvents(ctx context.Context, resource string) ([]store.ResourceLeaseEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := o.leaseDir(resource)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.ResourceLeaseEvent
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var ev store.ResourceLeaseEvent
		if json.Unmarshal(trimmed, &ev) == nil {
			out = append(out, ev)
		}
	}
	return out, nil
}

func (o *OpsStore) WithLeaseLock(ctx context.Context, resource string, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.s.checkWritable(); err != nil {
		return err
	}
	dir, err := o.leaseDir(resource)
	if err != nil {
		return err
	}
	return withFlock(dir, filepath.Join(dir, "lock"), fn)
}
