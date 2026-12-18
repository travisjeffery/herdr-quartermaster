package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

// In-process viewer-agnostic snapshot cache, per-viewer wire cache, gzip
// compression, and ETag/304 support for /desk and /desk.json.
//
// Security invariants:
//   - Only viewer-agnostic snapshot data is cached; per-viewer fields
//     (Viewer.Device, Viewer.User, Viewer.SelfHost, Viewer.PasskeyLabel,
//     Autonomy.SelfHost) are overlaid per request and CSP nonces are always
//     generated fresh per HTML response.
//   - requireDeskAuth always executes before any cache lookup, ETag check, or
//     response compression.
//   - Per-viewer JSON wire entries are keyed by full viewer identity
//     (Device, User, SelfHost, PasskeyLabel), and an ETag is a hash of that
//     identity with the viewer's own snapshot (deskSnapshotETagSum), so no
//     viewer ever receives another viewer's payload or 304 Not Modified.
//   - Every mutating endpoint on tapServer calls s.invalidateInboxCache()
//     synchronously before returning so the next read reflects the mutation
//     immediately.
//   - Cache entries expire after a short bounded TTL keyed on the caller's
//     now timestamp (s.now()) and also revalidate immediately when key local
//     state paths change on disk.

const (
	tapInboxCacheTTL         = 3 * time.Second
	tapInboxBuildTimeout     = 15 * time.Second
	tapInboxMaxCachedViewers = 16
	tapStatFileCacheMax      = 512
)

type statFileCacheEntry[T any] struct {
	modNano int64
	size    int64
	val     T
}

// statFileCache caches parsed file contents keyed by (cleanPath, mtimeNano, size)
// with a strict upper bound on resident entries.
type statFileCache[T any] struct {
	mu      sync.RWMutex
	maxSize int
	entries map[string]statFileCacheEntry[T]
}

func newStatFileCache[T any](maxSize int) *statFileCache[T] {
	return &statFileCache[T]{
		maxSize: maxSize,
		entries: make(map[string]statFileCacheEntry[T], 64),
	}
}

func (c *statFileCache[T]) getOrLoad(rawPath string, load func(cleanPath string, size int64) (T, bool)) (T, bool) {
	var zero T
	cleanPath := filepath.Clean(strings.TrimSpace(rawPath))
	if cleanPath == "" || !filepath.IsAbs(cleanPath) {
		return zero, false
	}
	fi, err := os.Stat(cleanPath)
	if err != nil || !fi.Mode().IsRegular() {
		c.mu.RLock()
		_, existed := c.entries[cleanPath]
		c.mu.RUnlock()
		if existed {
			c.mu.Lock()
			delete(c.entries, cleanPath)
			c.mu.Unlock()
		}
		return zero, false
	}
	modNano := fi.ModTime().UnixNano()
	size := fi.Size()

	c.mu.RLock()
	if ent, ok := c.entries[cleanPath]; ok && ent.modNano == modNano && ent.size == size {
		c.mu.RUnlock()
		return ent.val, true
	}
	c.mu.RUnlock()

	val, ok := load(cleanPath, size)
	if !ok {
		return zero, false
	}
	c.mu.Lock()
	if len(c.entries) >= c.maxSize {
		c.entries = make(map[string]statFileCacheEntry[T], 64)
	}
	c.entries[cleanPath] = statFileCacheEntry[T]{
		modNano: modNano,
		size:    size,
		val:     val,
	}
	c.mu.Unlock()
	return val, true
}

var (
	piSessionMetaCache    = newStatFileCache[piSessionRuntimeMeta](tapStatFileCacheMax)
	rpcAutoRetryCache     = newStatFileCache[rpcAutoRetryMeta](tapStatFileCacheMax)
	rpcStatusFileCache    = newStatFileCache[rpcStatus](tapStatFileCacheMax)
	questionCardFileCache = newStatFileCache[*tapQuestionCard](tapStatFileCacheMax)
	milestonesFileCache   = newStatFileCache[[]tapMilestoneCard](tapStatFileCacheMax)
)

// inboxCardReader resolves the PG runtime and local cards directory once per
// buildInboxBase pass so active-bead loops do not re-read config.toml or stat
// nonexistent cards/<id> directories hundreds of times.
type inboxCardReader struct {
	pgRT         *pgRuntime
	pgEnabled    bool
	pgErr        error
	cardsRoot    string
	cardDirs     map[string]bool
	questionFn   func(id string) (*tapQuestionCard, bool)
	milestonesFn func(id string, limit int) []tapMilestoneCard
}

func newInboxCardReader(ctx context.Context) *inboxCardReader {
	rt, ok, err := openRuntimePG(ctx)
	r := &inboxCardReader{
		pgRT:      rt,
		pgEnabled: ok,
		pgErr:     err,
	}
	if !ok && err == nil {
		root := tapCardsDir()
		r.cardsRoot = root
		if entries, derr := os.ReadDir(root); derr == nil && len(entries) > 0 {
			dirs := make(map[string]bool, len(entries))
			for _, e := range entries {
				if e.IsDir() {
					dirs[e.Name()] = true
				}
			}
			r.cardDirs = dirs
		}
	}
	return r
}

func (r *inboxCardReader) loadQuestionCard(id string) (*tapQuestionCard, bool) {
	if r == nil {
		return loadQuestionCard(id)
	}
	if !beadName.MatchString(id) {
		return nil, false
	}
	if r.questionFn != nil {
		return r.questionFn(id)
	}
	if r.pgErr != nil {
		return nil, false
	}
	if r.pgEnabled {
		return loadQuestionCardFromPG(r.pgRT, id)
	}
	if !r.cardDirs[id] {
		return nil, false
	}
	return loadQuestionCardFromFile(filepath.Join(r.cardsRoot, id, "question.json"), id)
}

func (r *inboxCardReader) loadMilestones(id string, limit int) []tapMilestoneCard {
	if r == nil {
		return loadMilestones(id, limit)
	}
	if !beadName.MatchString(id) {
		return nil
	}
	if r.milestonesFn != nil {
		return r.milestonesFn(id, limit)
	}
	if r.pgErr != nil {
		return nil
	}
	if r.pgEnabled {
		return loadMilestonesFromPG(r.pgRT, id, limit)
	}
	if !r.cardDirs[id] {
		return nil
	}
	return loadMilestonesFromFile(filepath.Join(r.cardsRoot, id, "milestones.jsonl"), id, limit)
}

type fileStatStamp struct {
	exists  bool
	mode    os.FileMode
	modNano int64
	size    int64
}

type deskLocalStateStamp [8]fileStatStamp

type deskViewerCacheKey struct {
	device       string
	user         string
	selfHost     bool
	passkeyLabel string
	// noLinks is the snapshot without signed answer links, which the desk
	// page asks for (/desk.json?links=0) and mints a link for at confirm.
	noLinks bool
}

type cachedJSONWire struct {
	rawETag string
	gzETag  string
	raw     []byte
	gz      []byte
}

type cachedInboxBase struct {
	gen         uint64
	builtAt     time.Time
	stateRoot   string
	stateStamp  deskLocalStateStamp
	snap        inboxSnapshot
	catchupNext digestState
	// The task-updates feed reads the visible task set and card store.
	beads          []Bead
	cards          *inboxCardReader
	autonomyRemote *inboxAutonomyCatalog
	autonomySelf   *inboxAutonomyCatalog

	wireMu        sync.Mutex
	jsonByViewer  map[deskViewerCacheKey]*cachedJSONWire
	htmlHeaderRaw [2][]byte
	htmlBodyRaw   []byte
}

type inboxInflight struct {
	done     chan struct{}
	gen      uint64
	entry    *cachedInboxBase
	err      error
	panicked bool
	panicVal any
}

type tapInboxCache struct {
	mu           sync.Mutex
	gen          uint64
	entry        *cachedInboxBase
	inflight     *inboxInflight
	buildTimeout time.Duration
	cachedRoot   string
	cachedPaths  [8]string
}

var (
	tapStaticAssetsOnce sync.Once
	tapInboxCSSRaw      []byte
	tapInboxJSTailRaw   []byte

	tapGzipFastPool = sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
			return w
		},
	}
)

type byteCountWriter int

// writeGzipPartsFast compresses all parts into a single RFC 1952 gzip member
// written to dst using a pooled BestSpeed gzip.Writer. On error or panic the
// writer is discarded instead of returned to the pool.
func writeGzipPartsFast(dst io.Writer, parts ...[]byte) error {
	gw, ok := tapGzipFastPool.Get().(*gzip.Writer)
	if !ok || gw == nil {
		var err error
		gw, err = gzip.NewWriterLevel(dst, gzip.BestSpeed)
		if err != nil {
			return err
		}
	} else {
		gw.Reset(dst)
	}
	reusable := false
	defer func() {
		if reusable {
			gw.Reset(io.Discard)
			tapGzipFastPool.Put(gw)
		}
	}()
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		if _, err := gw.Write(p); err != nil {
			return fmt.Errorf("gzip write: %w", err)
		}
	}
	if err := gw.Close(); err != nil {
		return fmt.Errorf("gzip close: %w", err)
	}
	reusable = true
	return nil
}

// gzipPartsFast compresses all parts into a single RFC 1952 gzip member.
func gzipPartsFast(parts ...[]byte) ([]byte, error) {
	totalPlain := 0
	for _, p := range parts {
		totalPlain += len(p)
	}
	var buf bytes.Buffer
	buf.Grow(totalPlain/4 + 64)
	if err := writeGzipPartsFast(&buf, parts...); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func gzipBytesFast(plain []byte) ([]byte, error) {
	return gzipPartsFast(plain)
}

// acceptsGzip reports whether the request's Accept-Encoding header allows gzip
// (honoring explicit q=0 rejections).
func acceptsGzip(r *http.Request) bool {
	hdr := r.Header.Get("Accept-Encoding")
	if hdr == "" {
		return false
	}
	for _, part := range strings.Split(hdr, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		coding, params, hasParams := strings.Cut(part, ";")
		coding = strings.TrimSpace(coding)
		if !strings.EqualFold(coding, "gzip") {
			continue
		}
		if !hasParams {
			return true
		}
		allowed := true
		for _, param := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err == nil && q <= 0 {
					allowed = false
				}
			}
		}
		if allowed {
			return true
		}
	}
	return false
}

// etagMatchesIfNoneMatch implements RFC 9110 weak ETag comparison for GET/HEAD
// If-None-Match headers.
func etagMatchesIfNoneMatch(headerVal, etag string) bool {
	if headerVal == "" || etag == "" {
		return false
	}
	norm := func(s string) string {
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "W/") || strings.HasPrefix(s, "w/") {
			s = strings.TrimSpace(s[2:])
		}
		return s
	}
	target := norm(etag)
	for _, cand := range strings.Split(headerVal, ",") {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			continue
		}
		if cand == "*" || norm(cand) == target {
			return true
		}
	}
	return false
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

// invalidateInboxCache synchronously drops cached /desk snapshot state and
// associated wire/HTML caches so the very next read rebuilds fresh data.
func (s *tapServer) invalidateInboxCache() {
	s.inboxCache.mu.Lock()
	s.inboxCache.gen++
	s.inboxCache.entry = nil
	s.inboxCache.mu.Unlock()
}

func (s *tapServer) startInboxBaseBuild(call *inboxInflight, ctx context.Context, timeout time.Duration, now time.Time, gen uint64, root string, stamp deskLocalStateStamp) {
	// Decouple the shared singleflight build from the leader's HTTP request
	// cancellation so a disconnecting leader cannot degrade or poison the cache
	// for coalesced waiters, while bounding build execution independently.
	buildCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	go func() {
		defer cancel()
		var (
			entry    *cachedInboxBase
			buildErr error
			panicked bool
			panicVal any
		)
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				panicVal = r
				buildErr = fmt.Errorf("build inbox snapshot panicked: %v", r)
				s.logf("tap: build inbox snapshot panic: %v\n%s", r, debug.Stack())
			}
			if buildErr == nil && buildCtx.Err() != nil {
				buildErr = buildCtx.Err()
			}
			s.inboxCache.mu.Lock()
			call.entry = entry
			call.err = buildErr
			call.panicked = panicked
			call.panicVal = panicVal
			if !panicked && buildErr == nil && entry != nil && s.inboxCache.gen == gen {
				s.inboxCache.entry = entry
			}
			if s.inboxCache.inflight == call {
				s.inboxCache.inflight = nil
			}
			close(call.done)
			s.inboxCache.mu.Unlock()
		}()
		entry = s.buildInboxBase(buildCtx, now, gen, root, stamp)
	}()
}

func (s *tapServer) getOrBuildInboxBase(ctx context.Context, now time.Time) (*cachedInboxBase, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, stamp := s.inboxCache.localStateStamp()

	for {
		s.inboxCache.mu.Lock()
		gen := s.inboxCache.gen
		if s.inboxCache.entry.validFor(gen, now, root, stamp) {
			entry := s.inboxCache.entry
			s.inboxCache.mu.Unlock()
			return entry, nil
		}
		if call := s.inboxCache.inflight; call != nil && call.gen == gen {
			s.inboxCache.mu.Unlock()
			select {
			case <-call.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if call.err != nil {
				return nil, call.err
			}
			if call.entry.validFor(gen, now, root, stamp) {
				return call.entry, nil
			}
			continue
		}
		timeout := s.inboxCache.buildTimeout
		if timeout <= 0 {
			timeout = tapInboxBuildTimeout
		}
		call := &inboxInflight{
			done: make(chan struct{}),
			gen:  gen,
		}
		s.inboxCache.inflight = call
		s.inboxCache.mu.Unlock()

		s.startInboxBaseBuild(call, ctx, timeout, now, gen, root, stamp)

		select {
		case <-call.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if call.err != nil {
			return nil, call.err
		}
		return call.entry, nil
	}
}

func (s *tapServer) applyInboxViewer(base *cachedInboxBase, ident tapIdentity) inboxSnapshot {
	return s.applyInboxViewerLinks(base, ident, false)
}

func (s *tapServer) applyInboxViewerLinks(base *cachedInboxBase, ident tapIdentity, noLinks bool) inboxSnapshot {
	snap := base.snap
	if noLinks {
		stripSignedAnswerLinks(&snap)
	}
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

func viewerCacheKey(ident tapIdentity) deskViewerCacheKey {
	return deskViewerCacheKey{
		device:       ident.Device,
		user:         ident.User,
		selfHost:     ident.SelfHost,
		passkeyLabel: ident.PasskeyLabel,
	}
}

func (e *cachedInboxBase) ensureJSONWireGzip(wire *cachedJSONWire) ([]byte, error) {
	gz, err := gzipBytesFast(wire.raw)
	if err != nil {
		return nil, err
	}
	e.wireMu.Lock()
	if wire.gz == nil {
		wire.gz = gz
	} else {
		gz = wire.gz
	}
	e.wireMu.Unlock()
	return gz, nil
}

func (e *cachedInboxBase) getOrBuildJSONWire(s *tapServer, ident tapIdentity, wantGzip, noLinks bool) (etag string, payload []byte, err error) {
	key := viewerCacheKey(ident)
	key.noLinks = noLinks

	e.wireMu.Lock()
	wire := e.jsonByViewer[key]
	if wire != nil {
		if !wantGzip {
			etag, payload = wire.rawETag, wire.raw
			e.wireMu.Unlock()
			return etag, payload, nil
		}
		if wire.gz != nil {
			etag, payload = wire.gzETag, wire.gz
			e.wireMu.Unlock()
			return etag, payload, nil
		}
		etag = wire.gzETag
		e.wireMu.Unlock()

		gz, err := e.ensureJSONWireGzip(wire)
		if err != nil {
			return "", nil, err
		}
		return etag, gz, nil
	}
	e.wireMu.Unlock()

	snap := s.applyInboxViewerLinks(e, ident, noLinks)
	raw, err := json.Marshal(snap)
	if err != nil {
		return "", nil, fmt.Errorf("marshal desk snapshot: %w", err)
	}
	sum := deskSnapshotETagSum(raw, key, e.builtAt)
	baseTag := hex.EncodeToString(sum[:16])
	rawETag := `"` + baseTag + `"`
	gzETag := `"` + baseTag + `-gzip"`

	var gz []byte
	if wantGzip {
		gz, err = gzipBytesFast(raw)
		if err != nil {
			return "", nil, err
		}
	}

	e.wireMu.Lock()
	if existing := e.jsonByViewer[key]; existing != nil {
		if wantGzip && existing.gz == nil && gz != nil {
			existing.gz = gz
		}
		if wantGzip {
			etag, payload = existing.gzETag, existing.gz
		} else {
			etag, payload = existing.rawETag, existing.raw
		}
		e.wireMu.Unlock()
		if wantGzip && payload == nil {
			payload, err = e.ensureJSONWireGzip(existing)
			if err != nil {
				return "", nil, err
			}
		}
		return etag, payload, nil
	}
	if e.jsonByViewer == nil || len(e.jsonByViewer) >= tapInboxMaxCachedViewers {
		e.jsonByViewer = make(map[deskViewerCacheKey]*cachedJSONWire, 4)
	}
	e.jsonByViewer[key] = &cachedJSONWire{
		rawETag: rawETag,
		gzETag:  gzETag,
		raw:     raw,
		gz:      gz,
	}
	e.wireMu.Unlock()

	if wantGzip {
		return gzETag, gz, nil
	}
	return rawETag, raw, nil
}

// deskETagAgeBucket is how often an otherwise unchanged snapshot gets a new
// ETag. The snapshot carries ages as text ("5m", "2h"), which a viewer that
// kept getting 304 would never see move.
const deskETagAgeBucket = 5 * time.Minute

// deskSnapshotVolatileKeys are the snapshot's clock-derived presentation
// fields, wherever they appear: they change on every rebuild though nothing
// the viewer acts on did.
var deskSnapshotVolatileKeys = map[string]bool{"age": true, "open_age": true, "age_days": true}

// deskSnapshotETagSum is the content hash behind /desk.json's ETag: the
// viewer's snapshot without the fields that only say when it was built
// (generated_at, the catch-up's own timestamp, ages), so a rebuild that
// changed nothing answers 304. It is bound to the viewer, and to a coarse
// time bucket so ages still refresh. A snapshot it cannot parse hashes as
// its bytes, which is the old behaviour.
//
// The generation is not part of it: every change the desk stream reports
// starts a new generation, and most of them change nothing a given viewer
// sees.
func deskSnapshotETagSum(raw []byte, viewer deskViewerCacheKey, builtAt time.Time) [sha256.Size]byte {
	h := sha256.New()
	fmt.Fprintf(h, "desk-etag-v2\x00%q\x00%q\x00%t\x00%q\x00%t\x00%d\x00", viewer.device, viewer.user, viewer.selfHost, viewer.passkeyLabel, viewer.noLinks, builtAt.Unix()/int64(deskETagAgeBucket/time.Second))
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		_, _ = h.Write(raw)
	} else {
		delete(doc, "generated_at")
		if catchup, ok := doc["catchup"].(map[string]any); ok {
			delete(catchup, "at")
		}
		stripDeskSnapshotVolatile(doc)
		// Maps marshal with sorted keys, so this is canonical.
		stable, err := json.Marshal(doc)
		if err != nil {
			stable = raw
		}
		_, _ = h.Write(stable)
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

func stripDeskSnapshotVolatile(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if deskSnapshotVolatileKeys[k] {
				delete(x, k)
				continue
			}
			stripDeskSnapshotVolatile(val)
		}
	case []any:
		for _, val := range x {
			stripDeskSnapshotVolatile(val)
		}
	}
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

func (w *invalidatingResponseWriter) Flush() {
	w.trigger()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *invalidatingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
