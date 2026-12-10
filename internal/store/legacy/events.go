package legacy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *EventStore implements store.EventStore.
var _ store.EventStore = (*EventStore)(nil)

var eventSegRE = regexp.MustCompile(`^seg-([0-9]{20})-([0-9]{20})\.jsonl$`)

var (
	eventLogRWMuMap sync.Map // eventsDir -> *sync.RWMutex
	eventWakeMu     sync.Mutex
	eventWakeChans  = map[string]chan struct{}{}
)

// EventStore wraps the legacy sequenced event log under <stateDir>/events/.
type EventStore struct {
	s *Store
}

func (e *EventStore) dir() string           { return filepath.Join(e.s.cfg.StateDir, "events") }
func (e *EventStore) logPath() string       { return filepath.Join(e.dir(), "log.jsonl") }
func (e *EventStore) metaPath() string      { return filepath.Join(e.dir(), "meta.json") }
func (e *EventStore) lockPath() string      { return filepath.Join(e.dir(), "lock") }
func (e *EventStore) cursorKeyPath() string { return filepath.Join(e.dir(), "cursor.key") }

func (e *EventStore) rwLock() *sync.RWMutex {
	m, _ := eventLogRWMuMap.LoadOrStore(e.dir(), &sync.RWMutex{})
	return m.(*sync.RWMutex)
}

func (e *EventStore) withWriteLock(fn func() error) error {
	rw := e.rwLock()
	rw.Lock()
	defer rw.Unlock()
	if err := ensurePrivateDir(e.dir()); err != nil {
		return err
	}
	lf, err := os.OpenFile(e.lockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	return fn()
}

// withReadLock acquires an in-process RLock and, when the lock file exists on
// disk, a shared flock on O_RDONLY. Never creates files or directories on empty
// or read-only state trees.
func (e *EventStore) withReadLock(fn func() error) error {
	rw := e.rwLock()
	rw.RLock()
	defer rw.RUnlock()
	lf, err := os.Open(e.lockPath())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fn()
		}
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_SH); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func (e *EventStore) wakeChan() <-chan struct{} {
	dir := e.dir()
	eventWakeMu.Lock()
	defer eventWakeMu.Unlock()
	ch, ok := eventWakeChans[dir]
	if !ok {
		ch = make(chan struct{})
		eventWakeChans[dir] = ch
	}
	return ch
}

func (e *EventStore) broadcastWake() {
	dir := e.dir()
	eventWakeMu.Lock()
	if ch, ok := eventWakeChans[dir]; ok {
		close(ch)
		delete(eventWakeChans, dir)
	}
	eventWakeMu.Unlock()
}

type eventSegment struct {
	Name     string
	Path     string
	FirstSeq int64
	LastSeq  int64
}

func (e *EventStore) readMeta() (store.EventLogMeta, bool, error) {
	b, err := os.ReadFile(e.metaPath())
	if errors.Is(err, fs.ErrNotExist) {
		return store.EventLogMeta{}, false, nil
	}
	if err != nil {
		return store.EventLogMeta{}, false, err
	}
	var m store.EventLogMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return store.EventLogMeta{}, false, fmt.Errorf("%w: event log meta: %v", store.ErrCorrupt, err)
	}
	if m.V != store.EventLogVersion {
		return store.EventLogMeta{}, false, fmt.Errorf("%w: unsupported event log meta version %d", store.ErrCorrupt, m.V)
	}
	return m, true, nil
}

func (e *EventStore) writeMeta(m store.EventLogMeta) error {
	m.V = store.EventLogVersion
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(e.metaPath(), append(b, '\n'))
}

func (e *EventStore) listSegments() ([]eventSegment, error) {
	entries, err := os.ReadDir(e.dir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var segs []eventSegment
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		m := eventSegRE.FindStringSubmatch(ent.Name())
		if m == nil {
			continue
		}
		first, err1 := strconv.ParseInt(m[1], 10, 64)
		last, err2 := strconv.ParseInt(m[2], 10, 64)
		if err1 != nil || err2 != nil || first <= 0 || last < first {
			continue
		}
		segs = append(segs, eventSegment{
			Name:     ent.Name(),
			Path:     filepath.Join(e.dir(), ent.Name()),
			FirstSeq: first,
			LastSeq:  last,
		})
	}
	sort.Slice(segs, func(i, j int) bool {
		if segs[i].FirstSeq != segs[j].FirstSeq {
			return segs[i].FirstSeq < segs[j].FirstSeq
		}
		return segs[i].LastSeq < segs[j].LastSeq
	})
	return segs, nil
}

func readEventFile(path string, minSeq int64) ([]store.ProtocolEvent, int64, int64, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, 0, nil
	}
	if err != nil {
		return nil, 0, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, 0, err
	}
	if fi.Size() == 0 {
		return nil, 0, 0, nil
	}
	scan := bufio.NewScanner(io.LimitReader(f, fi.Size()))
	scan.Buffer(make([]byte, 4096), 4<<20)
	scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return i + 1, data[:i], nil
		}
		return 0, nil, nil
	})
	var (
		out      []store.ProtocolEvent
		firstSeq int64
		lastSeq  int64
	)
	for scan.Scan() {
		line := bytes.TrimSpace(scan.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev store.ProtocolEvent
		if err := json.Unmarshal(line, &ev); err != nil || ev.Seq <= 0 || ev.Kind == "" {
			continue
		}
		if firstSeq == 0 || ev.Seq < firstSeq {
			firstSeq = ev.Seq
		}
		if ev.Seq > lastSeq {
			lastSeq = ev.Seq
		}
		if ev.Seq > minSeq {
			out = append(out, ev)
		}
	}
	return out, firstSeq, lastSeq, scan.Err()
}

func (e *EventStore) loadCursorKey() ([]byte, error) {
	b, err := os.ReadFile(e.cursorKeyPath())
	if err != nil {
		return nil, err
	}
	if len(b) != store.CursorKeyBytes {
		return nil, fmt.Errorf("%w: event cursor key has invalid length %d", store.ErrCorrupt, len(b))
	}
	return b, nil
}

func (e *EventStore) loadOrCreateCursorKeyLocked() ([]byte, error) {
	if b, err := e.loadCursorKey(); err == nil {
		return b, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := ensurePrivateDir(e.dir()); err != nil {
		return nil, err
	}
	key := make([]byte, store.CursorKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(e.cursorKeyPath(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return e.loadCursorKey()
	}
	if err != nil {
		return nil, err
	}
	_, werr := f.Write(key)
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(e.cursorKeyPath())
		return nil, err
	}
	return key, nil
}

func (e *EventStore) ensureMetaAndKey() (store.EventLogMeta, []byte, error) {
	var (
		meta store.EventLogMeta
		key  []byte
	)
	err := e.withWriteLock(func() error {
		var kerr error
		key, kerr = e.loadOrCreateCursorKeyLocked()
		if kerr != nil {
			return kerr
		}
		m, hasMeta, merr := e.readMeta()
		if merr != nil {
			return merr
		}
		if !hasMeta || m.Lineage == "" || m.Epoch == "" {
			if m.Lineage == "" {
				if m.Lineage, merr = mintHexTag("lin", 8); merr != nil {
					return merr
				}
			}
			if m.Epoch == "" {
				if m.Epoch, merr = mintHexTag("ep", 8); merr != nil {
					return merr
				}
			}
			m.V = store.EventLogVersion
			if merr := e.writeMeta(m); merr != nil {
				return merr
			}
		}
		meta = m
		return nil
	})
	return meta, key, err
}

func (e *EventStore) Append(ctx context.Context, ev store.ProtocolEvent) (store.ProtocolEvent, error) {
	if err := ctx.Err(); err != nil {
		return store.ProtocolEvent{}, err
	}
	if err := e.s.checkWritable(); err != nil {
		return store.ProtocolEvent{}, err
	}
	if !store.EventKindRE.MatchString(ev.Kind) {
		return store.ProtocolEvent{}, store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
			map[string]any{"field": "kind"}, "invalid event kind %q", ev.Kind)
	}
	ev.V = store.ProtocolVersion
	if ev.ID == "" {
		id, err := mintHexTag(store.EventIDPrefix, 6)
		if err != nil {
			return store.ProtocolEvent{}, err
		}
		ev.ID = id
	}
	if ev.At.IsZero() {
		ev.At = e.s.now()
	}
	ev.At = ev.At.UTC()
	ev = store.SanitizeProtocolEvent(ev)

	var written store.ProtocolEvent
	err := e.withWriteLock(func() error {
		meta, hasMeta, err := e.readMeta()
		if err != nil {
			return err
		}
		if !hasMeta {
			lin, err := mintHexTag("lin", 8)
			if err != nil {
				return err
			}
			ep, err := mintHexTag("ep", 8)
			if err != nil {
				return err
			}
			meta = store.EventLogMeta{V: store.EventLogVersion, Lineage: lin, Epoch: ep}
		}
		if meta.Lineage == "" {
			if meta.Lineage, err = mintHexTag("lin", 8); err != nil {
				return err
			}
		}
		if meta.Epoch == "" {
			if meta.Epoch, err = mintHexTag("ep", 8); err != nil {
				return err
			}
		}
		if _, err := e.loadOrCreateCursorKeyLocked(); err != nil {
			return err
		}

		segs, err := e.listSegments()
		if err != nil {
			return err
		}
		segAhead := false
		for _, seg := range segs {
			if seg.LastSeq > meta.LatestSeq {
				segAhead = true
				segEvs, _, _, serr := readEventFile(seg.Path, meta.LatestSeq)
				if serr != nil {
					return serr
				}
				for _, rev := range segEvs {
					if store.IsDeviceNotifyEvent(rev) {
						meta.NotifyCount++
					}
				}
				meta.LatestSeq = seg.LastSeq
			}
		}
		logPath := e.logPath()
		fi, statErr := os.Stat(logPath)
		var activeFirst, activeLast int64
		if hasMeta && !segAhead && statErr == nil && fi.Size() == meta.ActiveSize &&
			meta.ActiveFirstSeq > 0 && meta.LatestSeq >= meta.ActiveFirstSeq {
			activeFirst = meta.ActiveFirstSeq
			activeLast = meta.LatestSeq
		} else {
			var activeEvs []store.ProtocolEvent
			activeEvs, activeFirst, activeLast, err = readEventFile(logPath, meta.LatestSeq)
			if err != nil {
				return err
			}
			if activeLast > meta.LatestSeq {
				for _, rev := range activeEvs {
					if store.IsDeviceNotifyEvent(rev) {
						meta.NotifyCount++
					}
				}
				meta.LatestSeq = activeLast
			}
		}

		if statErr == nil && fi.Size() >= e.s.cfg.EventMaxFileBytes && activeFirst > 0 && activeLast >= activeFirst {
			archName := fmt.Sprintf("seg-%020d-%020d.jsonl", activeFirst, activeLast)
			archPath := filepath.Join(e.dir(), archName)
			if err := os.Rename(logPath, archPath); err != nil {
				return err
			}
			syncDir(e.dir())
			segs = append(segs, eventSegment{Name: archName, Path: archPath, FirstSeq: activeFirst, LastSeq: activeLast})
			sort.Slice(segs, func(i, j int) bool { return segs[i].FirstSeq < segs[j].FirstSeq })
			for len(segs) > e.s.cfg.EventMaxArchives {
				oldest := segs[0]
				if err := os.Remove(oldest.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
				segs = segs[1:]
			}
			syncDir(e.dir())
			activeFirst = 0
		}

		nextSeq := meta.LatestSeq + 1
		ev.Seq = nextSeq
		line, err := store.MarshalNoEscape(ev)
		if err != nil {
			return err
		}
		line = append(line, '\n')

		f, err := os.OpenFile(logPath, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return err
		}
		if sfi, serr := f.Stat(); serr == nil && sfi.Size() > 0 {
			var last [1]byte
			if _, rerr := f.ReadAt(last[:], sfi.Size()-1); rerr == nil && last[0] != '\n' {
				line = append([]byte{'\n'}, line...)
			}
		}
		_, werr := f.Write(line)
		if werr == nil {
			werr = f.Sync()
		}
		var newSize int64
		if werr == nil {
			if afi, serr := f.Stat(); serr == nil {
				newSize = afi.Size()
			}
		}
		if err := errors.Join(werr, f.Close()); err != nil {
			return err
		}

		meta.LatestSeq = nextSeq
		if activeFirst > 0 {
			meta.ActiveFirstSeq = activeFirst
		} else {
			meta.ActiveFirstSeq = nextSeq
		}
		meta.ActiveSize = newSize
		if len(segs) > 0 {
			meta.FloorSeq = segs[0].FirstSeq
		} else {
			meta.FloorSeq = meta.ActiveFirstSeq
		}
		if store.IsDeviceNotifyEvent(ev) {
			meta.NotifyCount++
		}
		if err := e.writeMeta(meta); err != nil {
			return err
		}
		written = ev
		return nil
	})
	if err == nil {
		e.broadcastWake()
	}
	return written, err
}

type eventSnapshot struct {
	Meta      store.EventLogMeta
	HasMeta   bool
	LatestSeq int64
	FloorSeq  int64
	Events    []store.ProtocolEvent
}

func (e *EventStore) readBounds() (eventSnapshot, error) {
	var snap eventSnapshot
	err := e.withReadLock(func() error {
		if _, err := os.Stat(e.dir()); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		meta, hasMeta, err := e.readMeta()
		if err != nil {
			return err
		}
		metaLatest := meta.LatestSeq
		snap.Meta = meta
		snap.HasMeta = hasMeta
		snap.LatestSeq = metaLatest

		segs, err := e.listSegments()
		if err != nil {
			return err
		}
		var floorSeq, maxSegLast int64
		if len(segs) > 0 {
			floorSeq = segs[0].FirstSeq
			for _, seg := range segs {
				if seg.LastSeq > maxSegLast {
					maxSegLast = seg.LastSeq
				}
				if seg.LastSeq > snap.LatestSeq {
					segEvs, _, _, serr := readEventFile(seg.Path, snap.LatestSeq)
					if serr != nil {
						return serr
					}
					for _, rev := range segEvs {
						if store.IsDeviceNotifyEvent(rev) {
							snap.Meta.NotifyCount++
						}
					}
					snap.LatestSeq = seg.LastSeq
				}
			}
		}
		fi, statErr := os.Stat(e.logPath())
		var activeFirst, activeLast int64
		if hasMeta && maxSegLast <= metaLatest && statErr == nil &&
			fi.Size() == meta.ActiveSize && meta.ActiveFirstSeq > 0 && metaLatest >= meta.ActiveFirstSeq {
			activeFirst = meta.ActiveFirstSeq
			activeLast = metaLatest
		} else {
			var activeEvs []store.ProtocolEvent
			activeEvs, activeFirst, activeLast, err = readEventFile(e.logPath(), snap.LatestSeq)
			if err != nil {
				return err
			}
			if activeLast > snap.LatestSeq {
				for _, rev := range activeEvs {
					if store.IsDeviceNotifyEvent(rev) {
						snap.Meta.NotifyCount++
					}
				}
			}
		}
		if floorSeq == 0 && activeFirst > 0 {
			floorSeq = activeFirst
		}
		if activeLast > snap.LatestSeq {
			snap.LatestSeq = activeLast
		}
		if floorSeq > 0 {
			snap.FloorSeq = floorSeq
		} else if meta.FloorSeq > 0 {
			snap.FloorSeq = meta.FloorSeq
		} else if snap.LatestSeq > 0 {
			snap.FloorSeq = snap.LatestSeq + 1
		}
		return nil
	})
	return snap, err
}

func (e *EventStore) readSnapshot(minSeq int64) (eventSnapshot, error) {
	var snap eventSnapshot
	err := e.withReadLock(func() error {
		if _, err := os.Stat(e.dir()); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		meta, hasMeta, err := e.readMeta()
		if err != nil {
			return err
		}
		metaLatest := meta.LatestSeq
		snap.Meta = meta
		snap.HasMeta = hasMeta
		snap.LatestSeq = metaLatest

		segs, err := e.listSegments()
		if err != nil {
			return err
		}
		var floorSeq int64
		if len(segs) > 0 {
			floorSeq = segs[0].FirstSeq
		}
		seen := map[int64]bool{}
		for _, seg := range segs {
			if seg.LastSeq > snap.LatestSeq {
				snap.LatestSeq = seg.LastSeq
			}
			if minSeq > 0 && seg.LastSeq <= minSeq {
				continue
			}
			evs, _, _, err := readEventFile(seg.Path, minSeq)
			if err != nil {
				return err
			}
			for _, ev := range evs {
				if !seen[ev.Seq] {
					seen[ev.Seq] = true
					snap.Events = append(snap.Events, ev)
				}
			}
		}
		activeEvs, activeFirst, activeLast, err := readEventFile(e.logPath(), minSeq)
		if err != nil {
			return err
		}
		if floorSeq == 0 && activeFirst > 0 {
			floorSeq = activeFirst
		}
		if activeLast > snap.LatestSeq {
			snap.LatestSeq = activeLast
		}
		for _, ev := range activeEvs {
			if !seen[ev.Seq] {
				seen[ev.Seq] = true
				snap.Events = append(snap.Events, ev)
			}
		}
		sort.Slice(snap.Events, func(i, j int) bool { return snap.Events[i].Seq < snap.Events[j].Seq })
		if snap.LatestSeq > metaLatest && minSeq <= metaLatest {
			for _, ev := range snap.Events {
				if ev.Seq > metaLatest && store.IsDeviceNotifyEvent(ev) {
					snap.Meta.NotifyCount++
				}
			}
		}
		if floorSeq > 0 {
			snap.FloorSeq = floorSeq
		} else if meta.FloorSeq > 0 {
			snap.FloorSeq = meta.FloorSeq
		} else if snap.LatestSeq > 0 {
			snap.FloorSeq = snap.LatestSeq + 1
		}
		return nil
	})
	return snap, err
}

func (e *EventStore) Bounds(ctx context.Context) (store.EventBounds, error) {
	if err := ctx.Err(); err != nil {
		return store.EventBounds{}, err
	}
	snap, err := e.readBounds()
	if err != nil {
		return store.EventBounds{}, err
	}
	return store.EventBounds{
		Lineage:     snap.Meta.Lineage,
		Epoch:       snap.Meta.Epoch,
		FloorSeq:    snap.FloorSeq,
		HighWater:   snap.LatestSeq,
		NotifyCount: snap.Meta.NotifyCount,
	}, nil
}

func (e *EventStore) Poll(ctx context.Context, req store.EventPollRequest) (store.EventPollResponse, error) {
	if err := ctx.Err(); err != nil {
		return store.EventPollResponse{}, err
	}
	if req.Since < 0 {
		return store.EventPollResponse{}, store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
			map[string]any{"field": "since"}, "--since must be a non-negative integer")
	}
	limit := req.Limit
	if limit == 0 {
		limit = store.EventLogDefaultLimit
	}
	if limit < 1 || limit > store.EventLogMaxLimit {
		return store.EventPollResponse{}, store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
			map[string]any{"field": "limit", "max": store.EventLogMaxLimit}, "--limit %d: want 1 to %d", limit, store.EventLogMaxLimit)
	}
	filter, err := req.Filter.Validate()
	if err != nil {
		return store.EventPollResponse{}, err
	}
	snap, err := e.readSnapshot(req.Since)
	if err != nil {
		return store.EventPollResponse{}, store.NewCodedError("unavailable", store.ErrUnavailable, true, nil, "could not read event log: %v", err)
	}
	truncated := false
	if req.Since > 0 {
		if req.Since > snap.LatestSeq || (snap.FloorSeq > 1 && req.Since < snap.FloorSeq-1) {
			truncated = true
		}
	}
	events := make([]store.ProtocolEvent, 0, min(limit, len(snap.Events)))
	hasMore := false
	for _, ev := range snap.Events {
		if ev.Seq <= req.Since || !filter.Matches(ev) {
			continue
		}
		if len(events) < limit {
			events = append(events, ev)
		} else {
			hasMore = true
			break
		}
	}
	nextSince := snap.LatestSeq
	if hasMore && len(events) > 0 {
		nextSince = events[len(events)-1].Seq
	}
	return store.EventPollResponse{
		V:         store.ProtocolVersion,
		Events:    events,
		NextSince: nextSince,
		LatestSeq: snap.LatestSeq,
		HasMore:   hasMore,
		Truncated: truncated,
	}, nil
}

func (e *EventStore) Wait(ctx context.Context, req store.EventPollRequest, timeout time.Duration, recheck func() error) (store.EventPollResponse, bool, error) {
	if timeout <= 0 || timeout > store.EventLogMaxWait {
		return store.EventPollResponse{}, false, store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
			map[string]any{"field": "timeout", "max": store.EventLogMaxWait.String()},
			"--timeout %s: want > 0 and <= %s", timeout, store.EventLogMaxWait)
	}
	if recheck != nil {
		if err := recheck(); err != nil {
			return store.EventPollResponse{}, false, err
		}
	}
	resp, err := e.Poll(ctx, req)
	if err != nil {
		return store.EventPollResponse{}, false, err
	}
	if len(resp.Events) > 0 {
		if recheck != nil {
			if err := recheck(); err != nil {
				return store.EventPollResponse{}, false, err
			}
		}
		return resp, false, nil
	}

	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if recheck != nil {
				if err := recheck(); err != nil {
					return store.EventPollResponse{}, false, err
				}
			}
			resp, err = e.Poll(ctx, req)
			if err != nil {
				return store.EventPollResponse{}, false, err
			}
			if len(resp.Events) > 0 {
				if recheck != nil {
					if err := recheck(); err != nil {
						return store.EventPollResponse{}, false, err
					}
				}
				return resp, false, nil
			}
			resp.TimedOut = true
			return resp, true, nil
		}
		ch := e.wakeChan()
		if recheck != nil {
			if err := recheck(); err != nil {
				return store.EventPollResponse{}, false, err
			}
		}
		resp, err = e.Poll(ctx, req)
		if err != nil {
			return store.EventPollResponse{}, false, err
		}
		if len(resp.Events) > 0 {
			if recheck != nil {
				if err := recheck(); err != nil {
					return store.EventPollResponse{}, false, err
				}
			}
			return resp, false, nil
		}
		timer := time.NewTimer(min(remaining, e.s.cfg.EventWaitPollInterval))
		select {
		case <-ctx.Done():
			timer.Stop()
			resp.TimedOut = true
			return resp, true, nil
		case <-ch:
			timer.Stop()
		case <-timer.C:
		}
	}
}

type pinnedCut struct {
	pinned        bool
	lineage       string
	epoch         string
	startAfterSeq int64
}

func (e *EventStore) PollScoped(ctx context.Context, req store.ScopedEventPollRequest) (store.ScopedEventPage, store.EventBounds, error) {
	return e.pollScopedInternal(ctx, req, pinnedCut{})
}

func (e *EventStore) pollScopedInternal(ctx context.Context, req store.ScopedEventPollRequest, cut pinnedCut) (store.ScopedEventPage, store.EventBounds, error) {
	if err := ctx.Err(); err != nil {
		return store.ScopedEventPage{}, store.EventBounds{}, err
	}
	now := req.Now
	if now.IsZero() {
		now = e.s.now()
	}
	now = now.UTC()

	limit := req.Limit
	if limit == 0 {
		limit = store.EventLogScopedDefaultLimit
	}
	if limit < 1 || limit > store.EventLogScopedMaxLimit {
		return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
			map[string]any{"field": "limit", "max": store.EventLogScopedMaxLimit}, "--limit %d: want 1 to %d", limit, store.EventLogScopedMaxLimit)
	}
	filter, err := req.Filter.Validate()
	if err != nil {
		return store.ScopedEventPage{}, store.EventBounds{}, err
	}
	scope := req.Scope
	if scope.PrincipalID == "" {
		return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("not_authorized", store.ErrUnauthorized, false, nil, "missing caller principal")
	}
	if !req.GrantExpiresAt.IsZero() && !now.Before(req.GrantExpiresAt.UTC()) {
		return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("not_authorized", store.ErrUnauthorized, false, nil, "caller grant has expired")
	}
	if scope.Bead != "" {
		if filter.Bead != "" && filter.Bead != scope.Bead {
			return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("not_authorized", store.ErrUnauthorized, false, nil, "requested bead is outside caller scope")
		}
		filter.Bead = scope.Bead
	}
	if scope.Audience != "" {
		if len(filter.Audiences) > 0 {
			for _, a := range filter.Audiences {
				if a != scope.Audience {
					return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("not_authorized", store.ErrUnauthorized, false, nil, "requested audience is outside caller scope")
				}
			}
		} else {
			filter.Audiences = []string{scope.Audience}
		}
	}
	if scope.StreamKind == "" {
		scope.StreamKind = store.CursorStreamEvents
	}
	if scope.Sort == "" {
		scope.Sort = "seq_asc"
	}
	if scope.Projection == "" {
		scope.Projection = "minimal"
	}
	scope.FilterHash = filter.FilterHash()

	key := req.Key
	if len(key) == 0 {
		if k, kerr := e.loadCursorKey(); kerr == nil {
			key = k
		} else if !errors.Is(kerr, fs.ErrNotExist) {
			return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("unavailable", store.ErrUnavailable, true, nil, "cursor key unreadable: %v", kerr)
		}
	}

	initSnap, err := e.readBounds()
	if err != nil {
		return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("unavailable", store.ErrUnavailable, true, nil, "could not read event log: %v", err)
	}
	readOnly := req.ReadOnly || e.s.cfg.ReadOnly
	if (!initSnap.HasMeta || len(key) == 0) && !readOnly && strings.TrimSpace(req.Cursor) == "" {
		meta, createdKey, merr := e.ensureMetaAndKey()
		if merr != nil {
			return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("unavailable", store.ErrUnavailable, true, nil, "could not initialize event cursor state: %v", merr)
		}
		if !initSnap.HasMeta {
			initSnap.Meta = meta
			initSnap.HasMeta = true
		}
		if len(key) == 0 {
			key = createdKey
		}
	}

	bounds := store.EventBounds{
		Lineage:     initSnap.Meta.Lineage,
		Epoch:       initSnap.Meta.Epoch,
		FloorSeq:    initSnap.FloorSeq,
		HighWater:   initSnap.LatestSeq,
		NotifyCount: initSnap.Meta.NotifyCount,
	}

	checkPinnedExpired := func(b store.EventBounds) error {
		if cut.lineage != "" && (b.Lineage != cut.lineage || b.Epoch != cut.epoch) {
			return store.NewCodedError("cursor_expired", store.ErrCursorExpired, false,
				map[string]any{"resnapshot_required": true}, "cursor is expired or older than retained history")
		}
		if cut.startAfterSeq > b.HighWater || (b.FloorSeq > 1 && cut.startAfterSeq < b.FloorSeq-1) {
			return store.NewCodedError("cursor_expired", store.ErrCursorExpired, false,
				map[string]any{"resnapshot_required": true}, "cursor is expired or older than retained history")
		}
		return nil
	}

	var startAfter int64
	hasCursor := strings.TrimSpace(req.Cursor) != ""
	if hasCursor {
		p, oerr := store.OpenEventCursor(key, req.Cursor, scope, bounds, now)
		if oerr != nil {
			return store.ScopedEventPage{}, store.EventBounds{}, oerr
		}
		startAfter = p.LastPos
	} else if cut.pinned {
		if eerr := checkPinnedExpired(bounds); eerr != nil {
			return store.ScopedEventPage{}, store.EventBounds{}, eerr
		}
		startAfter = cut.startAfterSeq
	} else if req.FromLatest {
		startAfter = initSnap.LatestSeq
	}

	snap, err := e.readSnapshot(startAfter)
	if err != nil {
		return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("unavailable", store.ErrUnavailable, true, nil, "could not read event log: %v", err)
	}
	if !snap.HasMeta && initSnap.HasMeta {
		snap.Meta = initSnap.Meta
		snap.HasMeta = true
	}
	bounds = store.EventBounds{
		Lineage:     snap.Meta.Lineage,
		Epoch:       snap.Meta.Epoch,
		FloorSeq:    snap.FloorSeq,
		HighWater:   snap.LatestSeq,
		NotifyCount: snap.Meta.NotifyCount,
	}
	if hasCursor && bounds.FloorSeq > 1 && startAfter < bounds.FloorSeq-1 {
		return store.ScopedEventPage{}, store.EventBounds{}, store.NewCodedError("cursor_expired", store.ErrCursorExpired, false,
			map[string]any{"resnapshot_required": true}, "cursor is expired or older than retained history")
	}
	if !hasCursor && cut.pinned {
		if eerr := checkPinnedExpired(bounds); eerr != nil {
			return store.ScopedEventPage{}, store.EventBounds{}, eerr
		}
	}

	events := make([]store.ScopedEvent, 0, min(limit, len(snap.Events)))
	hasMore := false
	var lastEmittedSeq int64
	var lastEmittedID string
	for _, ev := range snap.Events {
		if ev.Seq <= startAfter || !filter.Matches(ev) {
			continue
		}
		if len(events) < limit {
			events = append(events, store.ToScopedEvent(ev))
			lastEmittedSeq = ev.Seq
			lastEmittedID = ev.ID
		} else {
			hasMore = true
			break
		}
	}

	nextPos := snap.LatestSeq
	nextKey := ""
	if hasMore && len(events) > 0 {
		nextPos = lastEmittedSeq
		nextKey = lastEmittedID
	} else if len(events) > 0 {
		nextKey = lastEmittedID
	}

	var nextCursor string
	if len(key) == store.CursorKeyBytes {
		tok, _, serr := store.SealEventCursor(key, scope, bounds, nextPos, nextKey, now, req.TTL, req.GrantExpiresAt)
		if serr != nil {
			return store.ScopedEventPage{}, store.EventBounds{}, serr
		}
		nextCursor = tok
	}
	return store.ScopedEventPage{
		V:          store.ProtocolVersion,
		Events:     events,
		NextCursor: nextCursor,
		HasMore:    hasMore,
		AsOf:       now,
	}, bounds, nil
}

func (e *EventStore) WaitScoped(ctx context.Context, req store.ScopedEventPollRequest, timeout time.Duration, recheck func() error) (store.ScopedEventPage, bool, error) {
	if timeout <= 0 || timeout > store.EventLogMaxWait {
		return store.ScopedEventPage{}, false, store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
			map[string]any{"field": "timeout", "max": store.EventLogMaxWait.String()},
			"--timeout %s: want > 0 and <= %s", timeout, store.EventLogMaxWait)
	}
	nowFn := func() time.Time {
		if req.NowFn != nil {
			return req.NowFn().UTC()
		}
		if !req.Now.IsZero() {
			return req.Now.UTC()
		}
		return e.s.now()
	}
	cut := pinnedCut{}
	pollOnce := func() (store.ScopedEventPage, store.EventBounds, error) {
		r := req
		r.Now = nowFn()
		return e.pollScopedInternal(ctx, r, cut)
	}
	if recheck != nil {
		if err := recheck(); err != nil {
			return store.ScopedEventPage{}, false, err
		}
	}
	page, obsBounds, err := pollOnce()
	if err != nil {
		return store.ScopedEventPage{}, false, err
	}
	if len(page.Events) > 0 {
		if recheck != nil {
			if err := recheck(); err != nil {
				return store.ScopedEventPage{}, false, err
			}
		}
		return page, false, nil
	}
	if strings.TrimSpace(req.Cursor) == "" {
		cut = pinnedCut{
			pinned:        true,
			lineage:       obsBounds.Lineage,
			epoch:         obsBounds.Epoch,
			startAfterSeq: obsBounds.HighWater,
		}
		req.FromLatest = false
	}

	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if recheck != nil {
				if err := recheck(); err != nil {
					return store.ScopedEventPage{}, false, err
				}
			}
			page, _, err = pollOnce()
			if err != nil {
				return store.ScopedEventPage{}, false, err
			}
			if len(page.Events) > 0 {
				if recheck != nil {
					if err := recheck(); err != nil {
						return store.ScopedEventPage{}, false, err
					}
				}
				return page, false, nil
			}
			page.TimedOut = true
			return page, true, nil
		}
		ch := e.wakeChan()
		if recheck != nil {
			if err := recheck(); err != nil {
				return store.ScopedEventPage{}, false, err
			}
		}
		page, _, err = pollOnce()
		if err != nil {
			return store.ScopedEventPage{}, false, err
		}
		if len(page.Events) > 0 {
			if recheck != nil {
				if err := recheck(); err != nil {
					return store.ScopedEventPage{}, false, err
				}
			}
			return page, false, nil
		}
		timer := time.NewTimer(min(remaining, e.s.cfg.EventWaitPollInterval))
		select {
		case <-ctx.Done():
			timer.Stop()
			page.TimedOut = true
			return page, true, nil
		case <-ch:
			timer.Stop()
		case <-timer.C:
		}
	}
}
