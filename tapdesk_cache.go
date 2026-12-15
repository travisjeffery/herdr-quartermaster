package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// In-process viewer-agnostic snapshot cache for /desk and /desk.json.
//
// Security invariants:
//   - Only viewer-agnostic snapshot data is cached; per-viewer fields
//     (Viewer.Device, Viewer.User, Viewer.SelfHost, Viewer.PasskeyLabel,
//     Autonomy.SelfHost) are overlaid per request and CSP nonces are always
//     generated fresh per HTML response.
//   - requireDeskAuth always executes before any cache lookup.
//   - Every mutating endpoint on tapServer calls s.invalidateInboxCache()
//     synchronously before returning so the next read reflects the mutation
//     immediately.
//   - Cache entries expire after a short bounded TTL keyed on the caller's
//     now timestamp (s.now()) and also revalidate immediately when key local
//     state paths change on disk.

const (
	tapInboxCacheTTL = 3 * time.Second
)

type fileStatStamp struct {
	exists  bool
	mode    os.FileMode
	modNano int64
	size    int64
}

type deskLocalStateStamp [8]fileStatStamp

type cachedInboxBase struct {
	gen            uint64
	builtAt        time.Time
	stateRoot      string
	stateStamp     deskLocalStateStamp
	snap           inboxSnapshot
	autonomyRemote *inboxAutonomyCatalog
	autonomySelf   *inboxAutonomyCatalog
}

type inboxInflight struct {
	done  chan struct{}
	gen   uint64
	entry *cachedInboxBase
}

type tapInboxCache struct {
	mu          sync.Mutex
	gen         uint64
	entry       *cachedInboxBase
	inflight    *inboxInflight
	cachedRoot  string
	cachedPaths [8]string
}

func statStamp(path string) fileStatStamp {
	fi, err := os.Lstat(path)
	if err != nil {
		return fileStatStamp{}
	}
	return fileStatStamp{
		exists:  true,
		mode:    fi.Mode(),
		modNano: fi.ModTime().UnixNano(),
		size:    fi.Size(),
	}
}

func (c *tapInboxCache) localStateStamp() (string, deskLocalStateStamp) {
	root := stateDir()
	c.mu.Lock()
	if c.cachedRoot != root {
		c.cachedRoot = root
		c.cachedPaths = [8]string{
			filepath.Join(root, "desk", deskEventsDirName),
			filepath.Join(root, "delegations"),
			filepath.Join(root, "autonomy.json"),
			filepath.Join(root, "autonomy-off"),
			filepath.Join(root, "snooze.json"),
			filepath.Join(root, "plans"),
			filepath.Join(root, "distill", "proposals.json"),
			filepath.Join(root, "desk", "daemon", "daemon.json"),
		}
	}
	paths := c.cachedPaths
	c.mu.Unlock()

	var stamp deskLocalStateStamp
	for i, p := range paths {
		stamp[i] = statStamp(p)
	}
	return root, stamp
}

func (e *cachedInboxBase) validFor(gen uint64, now time.Time, root string, stamp deskLocalStateStamp) bool {
	if e == nil || e.gen != gen || e.stateRoot != root || e.stateStamp != stamp {
		return false
	}
	age := now.Sub(e.builtAt)
	return age >= 0 && age < tapInboxCacheTTL
}

// invalidateInboxCache synchronously drops cached /desk snapshot state so the
// very next read rebuilds fresh data.
func (s *tapServer) invalidateInboxCache() {
	s.inboxCache.mu.Lock()
	s.inboxCache.gen++
	s.inboxCache.entry = nil
	s.inboxCache.mu.Unlock()
}

func (s *tapServer) getOrBuildInboxBase(ctx context.Context, now time.Time) *cachedInboxBase {
	root, stamp := s.inboxCache.localStateStamp()

	for {
		s.inboxCache.mu.Lock()
		gen := s.inboxCache.gen
		if s.inboxCache.entry.validFor(gen, now, root, stamp) {
			entry := s.inboxCache.entry
			s.inboxCache.mu.Unlock()
			return entry
		}
		if call := s.inboxCache.inflight; call != nil && call.gen == gen {
			s.inboxCache.mu.Unlock()
			<-call.done
			if call.entry.validFor(gen, now, root, stamp) {
				return call.entry
			}
			continue
		}
		call := &inboxInflight{
			done: make(chan struct{}),
			gen:  gen,
		}
		s.inboxCache.inflight = call
		s.inboxCache.mu.Unlock()

		entry := s.buildInboxBase(ctx, now, gen, root, stamp)

		s.inboxCache.mu.Lock()
		call.entry = entry
		if s.inboxCache.gen == gen {
			s.inboxCache.entry = entry
		}
		if s.inboxCache.inflight == call {
			s.inboxCache.inflight = nil
		}
		close(call.done)
		s.inboxCache.mu.Unlock()
		return entry
	}
}

func (s *tapServer) applyInboxViewer(base *cachedInboxBase, ident tapIdentity) inboxSnapshot {
	snap := base.snap
	snap.Viewer = inboxViewer{
		As:           base.snap.Viewer.As,
		Device:       ident.Device,
		User:         ident.User,
		SelfHost:     ident.SelfHost,
		PasskeyLabel: ident.PasskeyLabel,
	}
	if ident.SelfHost {
		snap.Autonomy = base.autonomySelf
	} else {
		snap.Autonomy = base.autonomyRemote
	}
	return snap
}

// invalidatingResponseWriter wraps an http.ResponseWriter so cache
// invalidation runs synchronously before the response header or body is
// flushed to the client.
type invalidatingResponseWriter struct {
	http.ResponseWriter
	onWrite func()
	once    sync.Once
}

func (s *tapServer) newInvalidatingWriter(w http.ResponseWriter) *invalidatingResponseWriter {
	return &invalidatingResponseWriter{
		ResponseWriter: w,
		onWrite:        s.invalidateInboxCache,
	}
}

func (w *invalidatingResponseWriter) trigger() {
	w.once.Do(w.onWrite)
}

func (w *invalidatingResponseWriter) WriteHeader(code int) {
	w.trigger()
	w.ResponseWriter.WriteHeader(code)
}

func (w *invalidatingResponseWriter) Write(p []byte) (int, error) {
	w.trigger()
	return w.ResponseWriter.Write(p)
}

func (w *invalidatingResponseWriter) Flush() {
	w.trigger()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *invalidatingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
