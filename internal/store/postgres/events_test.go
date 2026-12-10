package postgres

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

type pgevFixture struct {
	pg      *ephemeralPG
	admin   *DB
	app     *DB
	keyPath string
}

func pgevSetup(t *testing.T) pgevFixture {
	t.Helper()
	pg := startEphemeralPG(t, pgClusterOpts{})
	admin := pg.migrateAndSeedIdentity(t)
	app := pg.openRole(t, RoleApp)
	stateDir := t.TempDir()
	return pgevFixture{
		pg:      pg,
		admin:   admin,
		app:     app,
		keyPath: filepath.Join(stateDir, "events", "cursor.key"),
	}
}

func pgevNewStore(t *testing.T, db *DB, cfg EventStoreConfig) *EventStore {
	t.Helper()
	es, err := NewEventStore(db, cfg)
	if err != nil {
		t.Fatalf("NewEventStore: %v", err)
	}
	t.Cleanup(es.Close)
	return es
}

func pgevCtx(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func pgevAppend(t *testing.T, es *EventStore, kind, bead string, audience ...string) store.ProtocolEvent {
	t.Helper()
	ev, err := es.Append(pgevCtx(t, 10*time.Second), store.ProtocolEvent{
		Kind:     kind,
		Subject:  store.EventSubject{Bead: bead},
		Audience: audience,
		Text:     kind + " " + bead,
	})
	if err != nil {
		t.Fatalf("Append %s: %v", kind, err)
	}
	return ev
}

func pgevCode(err error) string {
	var coded *store.CodedError
	if errors.As(err, &coded) {
		return coded.Code
	}
	return ""
}

func TestPGEventsAppendPollRoundTrip(t *testing.T) {
	f := pgevSetup(t)
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath})
	ctx := pgevCtx(t, 30*time.Second)

	b0, err := es.Bounds(ctx)
	if err != nil {
		t.Fatalf("Bounds on empty log: %v", err)
	}
	if b0.HighWater != 0 || b0.Lineage != "" {
		t.Fatalf("empty bounds = %+v", b0)
	}

	e1 := pgevAppend(t, es, store.EventKindRunCreated, "task-1", "worker")
	e2 := pgevAppend(t, es, store.EventKindDecisionOpened, "task-2", "device")
	e3 := pgevAppend(t, es, store.EventKindRunFinished, "task-1")
	secret, err := es.Append(ctx, store.ProtocolEvent{Kind: "signal.set", Text: "set token=supersecretvalue123 ok"})
	if err != nil {
		t.Fatalf("Append secret: %v", err)
	}
	notify, err := es.Append(ctx, store.ProtocolEvent{
		Kind:     "notify.needs_me",
		Audience: []string{"device"},
		Data:     json.RawMessage(`{"event":"needs_me","title":"t"}`),
	})
	if err != nil {
		t.Fatalf("Append notify: %v", err)
	}
	if !(e1.Seq < e2.Seq && e2.Seq < e3.Seq && e3.Seq < secret.Seq && secret.Seq < notify.Seq) {
		t.Fatalf("seqs not increasing: %d %d %d %d %d", e1.Seq, e2.Seq, e3.Seq, secret.Seq, notify.Seq)
	}
	if strings.Contains(secret.Text, "supersecretvalue123") {
		t.Fatalf("Append did not sanitize text: %q", secret.Text)
	}
	if !store.EventIDRE.MatchString(e1.ID) || e1.V != store.ProtocolVersion || e1.At.IsZero() {
		t.Fatalf("Append did not fill id/v/at: %+v", e1)
	}

	b, err := es.Bounds(ctx)
	if err != nil {
		t.Fatalf("Bounds: %v", err)
	}
	if b.HighWater != notify.Seq || b.FloorSeq != e1.Seq || b.Lineage == "" || b.Epoch == "" || b.NotifyCount != 1 {
		t.Fatalf("bounds = %+v", b)
	}

	all, err := es.Poll(ctx, store.EventPollRequest{})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(all.Events) != 5 || all.NextSince != notify.Seq || all.LatestSeq != notify.Seq || all.HasMore || all.Truncated {
		t.Fatalf("Poll all = %+v", all)
	}
	if all.Events[0].ID != e1.ID || all.Events[0].Seq != e1.Seq || all.Events[0].Subject.Bead != "task-1" {
		t.Fatalf("round trip mismatch: %+v vs %+v", all.Events[0], e1)
	}

	runs, err := es.Poll(ctx, store.EventPollRequest{Filter: store.EventFilter{Kinds: []string{"run.*"}}})
	if err != nil {
		t.Fatalf("Poll run.*: %v", err)
	}
	if len(runs.Events) != 2 || runs.Events[0].Seq != e1.Seq || runs.Events[1].Seq != e3.Seq {
		t.Fatalf("run.* = %+v", runs.Events)
	}
	exact, err := es.Poll(ctx, store.EventPollRequest{Filter: store.EventFilter{Kinds: []string{"decision.opened"}, Audiences: []string{"device"}}})
	if err != nil {
		t.Fatalf("Poll exact: %v", err)
	}
	if len(exact.Events) != 1 || exact.Events[0].Seq != e2.Seq {
		t.Fatalf("exact = %+v", exact.Events)
	}
	bead, err := es.Poll(ctx, store.EventPollRequest{Filter: store.EventFilter{Bead: "task-1"}})
	if err != nil {
		t.Fatalf("Poll bead: %v", err)
	}
	if len(bead.Events) != 2 {
		t.Fatalf("bead = %+v", bead.Events)
	}
	// "run_" must not be treated as a LIKE wildcard: a run_x.* filter matches nothing.
	if under, err := es.Poll(ctx, store.EventPollRequest{Filter: store.EventFilter{Kinds: []string{"ru_.*"}}}); err != nil || len(under.Events) != 0 {
		t.Fatalf("underscore filter leaked: %+v %v", under.Events, err)
	}

	page, err := es.Poll(ctx, store.EventPollRequest{Limit: 2})
	if err != nil {
		t.Fatalf("Poll limit: %v", err)
	}
	if len(page.Events) != 2 || !page.HasMore || page.NextSince != e2.Seq {
		t.Fatalf("paged = %+v", page)
	}
	if tr, err := es.Poll(ctx, store.EventPollRequest{Since: notify.Seq + 10}); err != nil || !tr.Truncated {
		t.Fatalf("since beyond latest should be truncated: %+v %v", tr, err)
	}
	if _, err := es.Poll(ctx, store.EventPollRequest{Limit: store.EventLogMaxLimit + 1}); pgevCode(err) != "invalid_request" {
		t.Fatalf("over-limit err = %v", err)
	}
	if _, err := es.Append(ctx, store.ProtocolEvent{Kind: "Bad Kind"}); pgevCode(err) != "invalid_request" {
		t.Fatalf("bad kind err = %v", err)
	}

	fi, err := os.Stat(f.keyPath)
	if err != nil {
		t.Fatalf("cursor key not created: %v", err)
	}
	if fi.Mode().Perm() != 0o600 || fi.Size() != store.CursorKeyBytes {
		t.Fatalf("cursor key mode=%04o size=%d", fi.Mode().Perm(), fi.Size())
	}
}

// Concurrent appenders must commit in seq order so a follower advancing
// NextSince never skips a row that commits late.
func TestPGEventsConcurrentAppendersNeverSkip(t *testing.T) {
	f := pgevSetup(t)
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath})
	follower := pgevNewStore(t, f.pg.openRole(t, RoleApp), EventStoreConfig{CursorKeyPath: f.keyPath})

	const writers, perWriter = 6, 25
	ctx := pgevCtx(t, 60*time.Second)
	var wg sync.WaitGroup
	errCh := make(chan error, writers)
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWriter {
				if _, err := es.Append(ctx, store.ProtocolEvent{Kind: "run.updated", Text: fmt.Sprintf("w%d-%d", w, i)}); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	seen := map[int64]bool{}
	var since int64
	finished := false
	for !finished || len(seen) < writers*perWriter {
		select {
		case <-done:
			finished = true
		default:
		}
		resp, err := follower.Poll(ctx, store.EventPollRequest{Since: since, Limit: 7})
		if err != nil {
			t.Fatalf("follower Poll: %v", err)
		}
		for _, ev := range resp.Events {
			if seen[ev.Seq] {
				t.Fatalf("seq %d delivered twice", ev.Seq)
			}
			seen[ev.Seq] = true
		}
		since = resp.NextSince
		if finished && len(resp.Events) == 0 && len(seen) < writers*perWriter {
			t.Fatalf("follower skipped events: saw %d of %d", len(seen), writers*perWriter)
		}
	}
	close(errCh)
	for err := range errCh {
		t.Fatalf("append: %v", err)
	}
}

// TestPGEventsHelperProcess is the out-of-process appender for the
// cross-process wakeup latency test. It is a no-op unless invoked by it.
func TestPGEventsHelperProcess(t *testing.T) {
	if os.Getenv("QM_PGEV_HELPER") != "1" {
		t.Skip("helper process only")
	}
	port, _ := strconv.Atoi(os.Getenv("QM_PGEV_PORT"))
	n, _ := strconv.Atoi(os.Getenv("QM_PGEV_N"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	db, err := Open(ctx, Config{
		SocketDir:              os.Getenv("QM_PGEV_SOCK"),
		Port:                   port,
		Database:               os.Getenv("QM_PGEV_DB"),
		Role:                   RoleApp,
		ExpectedInstallationID: os.Getenv("QM_PGEV_INST"),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "open: %v\n", err)
		os.Exit(2)
	}
	defer db.Close()
	es, err := NewEventStore(db, EventStoreConfig{CursorKeyPath: os.Getenv("QM_PGEV_KEY")})
	if err != nil {
		fmt.Fprintf(os.Stderr, "store: %v\n", err)
		os.Exit(2)
	}
	in := bufio.NewScanner(os.Stdin)
	for i := 0; i < n && in.Scan(); i++ {
		ev, err := es.Append(ctx, store.ProtocolEvent{Kind: "run.updated", Text: "cross-process"})
		committed := time.Now().UnixNano()
		if err != nil {
			fmt.Fprintf(os.Stderr, "append: %v\n", err)
			os.Exit(2)
		}
		fmt.Printf("%d %d\n", ev.Seq, committed)
	}
	os.Exit(0)
}

func TestPGEventsCrossProcessWakeupLatency(t *testing.T) {
	f := pgevSetup(t)
	// A 30s safety net and degraded poll make any wakeup under the bound
	// attributable to NOTIFY alone (no polling loop).
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath, SafetyNet: 30 * time.Second, DegradedPoll: 30 * time.Second})
	ctx := pgevCtx(t, 90*time.Second)
	ln, err := es.Listener()
	if err != nil {
		t.Fatalf("Listener: %v", err)
	}
	if _, live := ln.Subscribe(ctx); !live {
		t.Fatalf("listener not live: %+v", ln.Stats())
	}

	const rounds = 15
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPGEventsHelperProcess$", "-test.count=1")
	cmd.Env = append(scrubbedEnv(),
		"QM_PGEV_HELPER=1",
		"QM_PGEV_SOCK="+f.pg.socketDir,
		"QM_PGEV_PORT="+strconv.Itoa(f.pg.port),
		"QM_PGEV_DB="+f.pg.database,
		"QM_PGEV_INST="+f.pg.installationID,
		"QM_PGEV_KEY="+f.keyPath,
		"QM_PGEV_N="+strconv.Itoa(rounds),
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	out := bufio.NewScanner(stdout)

	var since int64
	latencies := make([]time.Duration, 0, rounds)
	for i := range rounds {
		type waitResult struct {
			resp     store.EventPollResponse
			timedOut bool
			err      error
			at       time.Time
		}
		resCh := make(chan waitResult, 1)
		started := make(chan struct{})
		go func() {
			close(started)
			resp, to, err := es.Wait(ctx, store.EventPollRequest{Since: since}, 20*time.Second, nil)
			resCh <- waitResult{resp, to, err, time.Now()}
		}()
		<-started
		time.Sleep(30 * time.Millisecond) // let the waiter block on its subscription
		if _, err := fmt.Fprintln(stdin, "go"); err != nil {
			t.Fatalf("signal helper: %v (stderr %s)", err, stderr.String())
		}
		if !out.Scan() {
			t.Fatalf("helper exited early: %s", stderr.String())
		}
		var seq, committed int64
		if _, err := fmt.Sscanf(out.Text(), "%d %d", &seq, &committed); err != nil {
			t.Fatalf("parse helper line %q: %v", out.Text(), err)
		}
		r := <-resCh
		if r.err != nil || r.timedOut || len(r.resp.Events) != 1 || r.resp.Events[0].Seq != seq {
			t.Fatalf("round %d: wait = %+v timedOut=%v err=%v (want seq %d)", i, r.resp, r.timedOut, r.err, seq)
		}
		latencies = append(latencies, max(r.at.Sub(time.Unix(0, committed)), 0))
		since = r.resp.NextSince
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := latencies[len(latencies)/2]
	t.Logf("cross-process wakeup latency: p50=%s max=%s (n=%d)", p50, latencies[len(latencies)-1], len(latencies))
	if p50 >= 50*time.Millisecond {
		t.Fatalf("p50 cross-process wakeup latency %s >= 50ms (all: %v)", p50, latencies)
	}
	if latencies[len(latencies)-1] >= time.Second {
		t.Fatalf("max wakeup latency %s suggests a polling fallback, not NOTIFY", latencies[len(latencies)-1])
	}
	if st := ln.Stats(); st.Notifications < rounds {
		t.Fatalf("listener saw %d notifications, want >= %d", st.Notifications, rounds)
	}
}

// An event committed while the LISTEN session is down (its notification is
// lost) must still be delivered: the reconnect wakes waiters, which catch up
// from the durable position.
func TestPGEventsWaitRecoversMissedNotificationAfterDisconnect(t *testing.T) {
	f := pgevSetup(t)
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath, SafetyNet: 30 * time.Second, DegradedPoll: 30 * time.Second})
	writer := pgevNewStore(t, f.admin, EventStoreConfig{CursorKeyPath: f.keyPath})
	ctx := pgevCtx(t, 60*time.Second)

	base := pgevAppend(t, writer, "run.created", "")
	ln, err := es.Listener()
	if err != nil {
		t.Fatal(err)
	}
	if _, live := ln.Subscribe(ctx); !live {
		t.Fatalf("listener not live")
	}
	before := ln.Stats()

	type waitResult struct {
		resp store.EventPollResponse
		to   bool
		err  error
	}
	var polls atomic.Int64
	recheck := func() error {
		polls.Add(1)
		return nil
	}
	resCh := make(chan waitResult, 1)
	go func() {
		resp, to, err := es.Wait(ctx, store.EventPollRequest{Since: base.Seq}, 25*time.Second, recheck)
		resCh <- waitResult{resp, to, err}
	}()
	waitPolls := func(want int64, msg string) {
		t.Helper()
		dl := time.Now().Add(10 * time.Second)
		for polls.Load() < want {
			if time.Now().After(dl) {
				t.Fatalf("%s: polls=%d want>=%d", msg, polls.Load(), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	// Initial poll + post-subscribe catch-up poll mean the waiter is parked on wake.
	waitPolls(2, "waiter never subscribed")
	time.Sleep(30 * time.Millisecond)

	// Keep the listener down: forbid new qm_app logins, then kill its backend.
	if _, err := f.admin.Pool().Exec(ctx, `ALTER ROLE qm_app NOLOGIN`); err != nil {
		t.Fatalf("nologin: %v", err)
	}
	t.Cleanup(func() { _, _ = f.admin.Pool().Exec(context.Background(), `ALTER ROLE qm_app LOGIN`) })
	if _, err := f.admin.Pool().Exec(ctx, `SELECT pg_terminate_backend($1, 5000)`, int32(before.BackendPID)); err != nil {
		t.Fatalf("terminate listener: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for ln.Stats().Live {
		if time.Now().After(deadline) {
			t.Fatalf("listener never noticed the disconnect")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Wait for the disconnect state change (live true -> false) to wake the
	// waiter and park it on DegradedPoll=30s before appending the missed event.
	waitPolls(3, "waiter never ran disconnect catch-up")
	time.Sleep(50 * time.Millisecond)
	pollsWhileDown := polls.Load()

	missed := pgevAppend(t, writer, "run.finished", "") // NOTIFY goes nowhere
	// Failed reconnect attempts (50ms, 100ms, 200ms) keep live=false and must
	// not wake the waiter or bypass DegradedPoll=30s.
	select {
	case r := <-resCh:
		t.Fatalf("waiter recovered before reconnect (failed reconnect bypassed DegradedPoll): %+v", r)
	case <-time.After(350 * time.Millisecond):
	}
	if got := polls.Load(); got != pollsWhileDown {
		t.Fatalf("failed reconnects triggered %d extra polls while DegradedPoll=30s", got-pollsWhileDown)
	}

	if _, err := f.admin.Pool().Exec(ctx, `ALTER ROLE qm_app LOGIN`); err != nil {
		t.Fatalf("login: %v", err)
	}
	select {
	case r := <-resCh:
		if r.err != nil || r.to || len(r.resp.Events) != 1 || r.resp.Events[0].Seq != missed.Seq {
			t.Fatalf("recovered wait = %+v timedOut=%v err=%v", r.resp, r.to, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("waiter did not recover the missed event after reconnect (stats %+v)", ln.Stats())
	}
	if st := ln.Stats(); st.Notifications != before.Notifications {
		t.Fatalf("missed event was delivered by NOTIFY (stats %+v), so recovery was not exercised", st)
	}
	after := ln.Stats()
	if !after.Live || after.Connects < before.Connects+1 || after.Disconnects < before.Disconnects+1 || after.BackendPID == before.BackendPID {
		t.Fatalf("stats before=%+v after=%+v", before, after)
	}

	// After reconnect, NOTIFY wakeups work again.
	resCh2 := make(chan waitResult, 1)
	go func() {
		resp, to, err := es.Wait(ctx, store.EventPollRequest{Since: missed.Seq}, 20*time.Second, nil)
		resCh2 <- waitResult{resp, to, err}
	}()
	time.Sleep(50 * time.Millisecond)
	next := pgevAppend(t, writer, "run.updated", "")
	select {
	case r := <-resCh2:
		if r.err != nil || len(r.resp.Events) != 1 || r.resp.Events[0].Seq != next.Seq {
			t.Fatalf("post-reconnect wait = %+v err=%v", r.resp, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("post-reconnect NOTIFY wakeup did not arrive")
	}
}

func TestPGEventsWaitTimesOutAndHonorsRecheck(t *testing.T) {
	f := pgevSetup(t)
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath})
	ctx := pgevCtx(t, 30*time.Second)
	start := time.Now()
	resp, to, err := es.Wait(ctx, store.EventPollRequest{}, 200*time.Millisecond, nil)
	if err != nil || !to || !resp.TimedOut || len(resp.Events) != 0 {
		t.Fatalf("timeout wait = %+v %v %v", resp, to, err)
	}
	if el := time.Since(start); el < 150*time.Millisecond || el > 5*time.Second {
		t.Fatalf("timeout wait took %s", el)
	}
	boom := errors.New("revoked")
	if _, _, err := es.Wait(ctx, store.EventPollRequest{}, time.Second, func() error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("recheck err = %v", err)
	}
	if _, _, err := es.Wait(ctx, store.EventPollRequest{}, store.EventLogMaxWait+time.Second, nil); pgevCode(err) != "invalid_request" {
		t.Fatalf("over-max timeout err = %v", err)
	}
}

func pgevScope(principal, bead string) store.CursorScope {
	return store.CursorScope{PrincipalID: principal, RevocationGen: "g1", Bead: bead}
}

func TestPGEventsScopedCursorConfidentiality(t *testing.T) {
	f := pgevSetup(t)
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath})
	ctx := pgevCtx(t, 30*time.Second)
	now := time.Now().UTC()

	a1 := pgevAppend(t, es, "run.created", "task-a")
	pgevAppend(t, es, "run.created", "task-b")
	scopeA := pgevScope("worker:task-a", "task-a")

	page, bounds, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scopeA, Now: now})
	if err != nil {
		t.Fatalf("PollScoped: %v", err)
	}
	if len(page.Events) != 1 || page.Events[0].ID != a1.ID || !strings.HasPrefix(page.NextCursor, store.CursorPrefix) {
		t.Fatalf("scoped page = %+v", page)
	}
	raw, _ := json.Marshal(page)
	if strings.Contains(string(raw), `"seq"`) {
		t.Fatalf("scoped page leaks seq: %s", raw)
	}
	if bounds.HighWater < 2 {
		t.Fatalf("bounds = %+v", bounds)
	}

	// Foreign-scope activity is invisible: no events, and the opaque cursor
	// reveals nothing (no seq digits in clear).
	for range 5 {
		pgevAppend(t, es, "run.updated", "task-b")
	}
	page2, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scopeA, Cursor: page.NextCursor, Now: now})
	if err != nil {
		t.Fatalf("PollScoped resume: %v", err)
	}
	if len(page2.Events) != 0 || page2.HasMore {
		t.Fatalf("foreign events leaked into scope: %+v", page2.Events)
	}
	a2 := pgevAppend(t, es, "run.finished", "task-a")
	page3, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scopeA, Cursor: page2.NextCursor, Now: now})
	if err != nil || len(page3.Events) != 1 || page3.Events[0].ID != a2.ID {
		t.Fatalf("resume after foreign activity = %+v err=%v", page3, err)
	}

	// Another principal cannot use A's cursor (checked before any other field).
	if _, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: pgevScope("worker:task-b", "task-b"), Cursor: page3.NextCursor, Now: now}); pgevCode(err) != "not_authorized" {
		t.Fatalf("foreign principal err = %v", err)
	}
	revoked := scopeA
	revoked.RevocationGen = "g2"
	if _, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: revoked, Cursor: page3.NextCursor, Now: now}); pgevCode(err) != "not_authorized" {
		t.Fatalf("revoked generation err = %v", err)
	}
	if _, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scopeA, Filter: store.EventFilter{Bead: "task-b"}, Now: now}); pgevCode(err) != "not_authorized" {
		t.Fatalf("out-of-scope bead err = %v", err)
	}
	tampered := page3.NextCursor[:len(page3.NextCursor)-2] + "AA"
	if tampered == page3.NextCursor {
		tampered = page3.NextCursor[:len(page3.NextCursor)-2] + "BB"
	}
	if _, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scopeA, Cursor: tampered, Now: now}); pgevCode(err) != "cursor_invalid" {
		t.Fatalf("tampered cursor err = %v", err)
	}
	if _, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scopeA, Filter: store.EventFilter{Kinds: []string{"run.*"}}, Cursor: page3.NextCursor, Now: now}); pgevCode(err) != "cursor_invalid" {
		t.Fatalf("filter-changed cursor err = %v", err)
	}
	if _, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scopeA, Cursor: page3.NextCursor, Now: now.Add(store.CursorMaxTTL + time.Second)}); pgevCode(err) != "cursor_expired" {
		t.Fatalf("ttl-expired cursor err = %v", err)
	}

	// An epoch bump (as a verified import does) expires outstanding cursors.
	if _, err := f.admin.Pool().Exec(ctx, `UPDATE qm_core.event_log_meta SET epoch = 'ep-rotated' WHERE id = 1`); err != nil {
		t.Fatalf("bump epoch: %v", err)
	}
	if _, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scopeA, Cursor: page3.NextCursor, Now: now}); pgevCode(err) != "cursor_expired" {
		t.Fatalf("epoch-bumped cursor err = %v", err)
	}

	// Paging inside the scope.
	for range 3 {
		pgevAppend(t, es, "run.updated", "task-a")
	}
	p1, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scopeA, Limit: 2, Now: now})
	if err != nil || len(p1.Events) != 2 || !p1.HasMore {
		t.Fatalf("scoped paging p1 = %+v err=%v", p1, err)
	}
	p2, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scopeA, Limit: 2, Cursor: p1.NextCursor, Now: now})
	if err != nil || len(p2.Events) != 2 || p2.Events[0].ID == p1.Events[1].ID {
		t.Fatalf("scoped paging p2 = %+v err=%v", p2, err)
	}
}

// cur1.* continuity: the key is the same local 0600 file across restarts and
// across the legacy/Postgres backends, so a cursor minted before a switch
// resumes exactly where it left off.
func TestPGEventsCursorContinuityAcrossRestartAndLegacyMint(t *testing.T) {
	f := pgevSetup(t)
	ctx := pgevCtx(t, 30*time.Second)
	now := time.Now().UTC()
	scope := pgevScope("device:handheld-1", "")

	es1 := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath})
	e1 := pgevAppend(t, es1, "run.created", "task-1")
	page, _, err := es1.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Now: now})
	if err != nil || len(page.Events) != 1 {
		t.Fatalf("first page = %+v err=%v", page, err)
	}
	es1.Close()

	// "Restart": a fresh store and pool reading the same key file.
	es2 := pgevNewStore(t, f.pg.openRole(t, RoleApp), EventStoreConfig{CursorKeyPath: f.keyPath})
	e2 := pgevAppend(t, es2, "run.updated", "task-1")
	page2, _, err := es2.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Cursor: page.NextCursor, Now: now})
	if err != nil || len(page2.Events) != 1 || page2.Events[0].ID != e2.ID {
		t.Fatalf("resume after restart = %+v err=%v", page2, err)
	}

	// A token sealed by the shared codec with the on-disk key and the current
	// lineage/epoch (what the legacy backend mints) resumes in Postgres.
	key, err := os.ReadFile(f.keyPath)
	if err != nil {
		t.Fatal(err)
	}
	bounds, err := es2.Bounds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sealScope := scope
	sealScope.StreamKind = store.CursorStreamEvents
	sealScope.Sort = "seq_asc"
	sealScope.Projection = "minimal"
	sealScope.FilterHash = store.EventFilter{}.FilterHash()
	tok, _, err := store.SealEventCursor(key, sealScope, bounds, e1.Seq, e1.ID, now, 0, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	page3, _, err := es2.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Cursor: tok, Now: now})
	if err != nil || len(page3.Events) != 1 || page3.Events[0].ID != e2.ID {
		t.Fatalf("legacy-minted cursor resume = %+v err=%v", page3, err)
	}

	// A different key (e.g. one leaked from a backup) cannot open the cursor.
	otherKey := filepath.Join(t.TempDir(), "cursor.key")
	es3 := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: otherKey})
	if _, _, err := es3.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Cursor: page.NextCursor, Now: now}); pgevCode(err) != "cursor_invalid" {
		t.Fatalf("foreign key err = %v", err)
	}

	// The key never reaches the database.
	var hits int
	if err := f.admin.Pool().QueryRow(ctx,
		`SELECT count(*) FROM qm_core.events WHERE position($1::bytea IN convert_to(payload::text, 'UTF8')) > 0`, key,
	).Scan(&hits); err != nil || hits != 0 {
		t.Fatalf("key bytes found in events: %d %v", hits, err)
	}
}

func TestPGEventsCursorKeyCustody(t *testing.T) {
	f := pgevSetup(t)
	ctx := pgevCtx(t, 30*time.Second)
	scope := pgevScope("local:operator", "")

	if _, err := NewEventStore(f.app, EventStoreConfig{CursorKeyPath: filepath.Join(f.pg.pgData, "cursor.key")}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("key inside PGDATA err = %v", err)
	}
	if _, err := NewEventStore(f.admin, EventStoreConfig{CursorKeyPath: filepath.Join(f.pg.pgData, "sub", "..", "events", "cursor.key")}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("key inside PGDATA (admin) err = %v", err)
	}
	link := filepath.Join(t.TempDir(), "pgdata-link")
	if err := os.Symlink(f.pg.pgData, link); err != nil {
		t.Fatal(err)
	}
	if _, err := NewEventStore(f.app, EventStoreConfig{CursorKeyPath: filepath.Join(link, "cursor.key")}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("key via symlink into PGDATA err = %v", err)
	}
	if _, err := NewEventStore(f.app, EventStoreConfig{CursorKeyPath: "relative/cursor.key"}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("relative key err = %v", err)
	}

	// Read-only stores never create the key or the meta row, refuse appends,
	// and mint no cursor.
	ro := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath, ReadOnly: true})
	if _, err := ro.Append(ctx, store.ProtocolEvent{Kind: "run.created"}); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("read-only append err = %v", err)
	}
	page, _, err := ro.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope})
	if err != nil || page.NextCursor != "" {
		t.Fatalf("read-only scoped page = %+v err=%v", page, err)
	}
	if _, err := os.Stat(f.keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only store created key: %v", err)
	}
	var metaRows int
	if err := f.admin.Pool().QueryRow(ctx, `SELECT count(*) FROM qm_core.event_log_meta`).Scan(&metaRows); err != nil || metaRows != 0 {
		t.Fatalf("read-only store created meta: %d %v", metaRows, err)
	}

	// A writable scoped poll initializes key (0600, parent 0700) and meta.
	rw := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath})
	page, _, err = rw.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope})
	if err != nil || !strings.HasPrefix(page.NextCursor, store.CursorPrefix) {
		t.Fatalf("writable scoped page = %+v err=%v", page, err)
	}
	fi, err := os.Stat(f.keyPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key stat = %v %v", fi, err)
	}
	di, err := os.Stat(filepath.Dir(f.keyPath))
	if err != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("key dir stat = %v %v", di, err)
	}

	// A group/world-readable key is refused fail-closed.
	loose := filepath.Join(t.TempDir(), "cursor.key")
	if err := os.WriteFile(loose, make([]byte, store.CursorKeyBytes), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o644); err != nil {
		t.Fatal(err)
	}
	bad := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: loose})
	if _, _, err := bad.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope}); pgevCode(err) != "unavailable" {
		t.Fatalf("loose key err = %v", err)
	}
	if _, err := bad.Append(ctx, store.ProtocolEvent{Kind: "run.created"}); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("loose key append err = %v", err)
	}
}

func TestPGEventsWaitScopedPinsCutAndWakes(t *testing.T) {
	f := pgevSetup(t)
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath, SafetyNet: 30 * time.Second})
	writer := pgevNewStore(t, f.pg.openRole(t, RoleApp), EventStoreConfig{CursorKeyPath: f.keyPath})
	ctx := pgevCtx(t, 30*time.Second)
	scope := pgevScope("worker:task-a", "task-a")
	pgevAppend(t, writer, "run.created", "task-a") // history before the wait

	type res struct {
		page store.ScopedEventPage
		to   bool
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		p, to, err := es.WaitScoped(ctx, store.ScopedEventPollRequest{Scope: scope, FromLatest: true}, 20*time.Second, nil)
		ch <- res{p, to, err}
	}()
	time.Sleep(100 * time.Millisecond)
	pgevAppend(t, writer, "run.updated", "task-b") // foreign: must not wake the result
	want := pgevAppend(t, writer, "run.finished", "task-a")
	select {
	case r := <-ch:
		if r.err != nil || r.to || len(r.page.Events) != 1 || r.page.Events[0].ID != want.ID || r.page.NextCursor == "" {
			t.Fatalf("WaitScoped = %+v to=%v err=%v", r.page, r.to, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("WaitScoped did not wake on NOTIFY")
	}

	p, to, err := es.WaitScoped(ctx, store.ScopedEventPollRequest{Scope: scope, FromLatest: true}, 150*time.Millisecond, nil)
	if err != nil || !to || !p.TimedOut || len(p.Events) != 0 {
		t.Fatalf("WaitScoped timeout = %+v %v %v", p, to, err)
	}
}

func TestPGListenerValidationAndClose(t *testing.T) {
	f := pgevSetup(t)
	if _, err := NewListener(f.app, "bad channel; drop"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("bad channel err = %v", err)
	}
	ln, err := NewListener(f.app, ChannelTicker)
	if err != nil {
		t.Fatal(err)
	}
	ctx := pgevCtx(t, 15*time.Second)
	wake, live := ln.Subscribe(ctx)
	if !live {
		t.Fatalf("ticker listener not live")
	}
	if _, err := f.admin.Pool().Exec(ctx, `SELECT pg_notify('qm_ticker', 'job:x')`); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	case <-time.After(5 * time.Second):
		t.Fatalf("no qm_ticker wakeup")
	}
	wake, _ = ln.Subscribe(ctx)
	ln.Close()
	select {
	case <-wake:
	case <-time.After(5 * time.Second):
		t.Fatalf("Close did not wake subscribers")
	}
	if _, live := ln.Subscribe(ctx); live {
		t.Fatalf("closed listener reports live")
	}
	ln.Close() // idempotent
}

func TestPGEventsIdentityGapDoesNotExpireCursorsOrTruncate(t *testing.T) {
	f := pgevSetup(t)
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath, SafetyNet: 30 * time.Second})
	ctx := pgevCtx(t, 30*time.Second)
	now := time.Now().UTC()
	scope := pgevScope("worker:task-a", "task-a")

	// Mint a cursor on an empty log (LastPos=0, meta.floor_seq=1).
	initPage, initBounds, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Now: now})
	if err != nil {
		t.Fatalf("initial PollScoped: %v", err)
	}
	if len(initPage.Events) != 0 || !strings.HasPrefix(initPage.NextCursor, store.CursorPrefix) || initBounds.FloorSeq != 1 || initBounds.HighWater != 0 {
		t.Fatalf("initial page=%+v bounds=%+v", initPage, initBounds)
	}

	// Start a cursor-less WaitScoped pinned at HighWater=0 before any insert commits.
	type waitRes struct {
		page store.ScopedEventPage
		to   bool
		err  error
	}
	var waitPolls atomic.Int64
	waitCh := make(chan waitRes, 1)
	go func() {
		p, to, werr := es.WaitScoped(ctx, store.ScopedEventPollRequest{Scope: scope, FromLatest: true, Now: now}, 15*time.Second, func() error {
			waitPolls.Add(1)
			return nil
		})
		waitCh <- waitRes{p, to, werr}
	}()
	dl := time.Now().Add(10 * time.Second)
	for waitPolls.Load() < 2 {
		if time.Now().After(dl) {
			t.Fatalf("WaitScoped did not pin and subscribe")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)

	burnSeq := func(want int64) {
		t.Helper()
		tx, err := f.admin.Pool().Begin(ctx)
		if err != nil {
			t.Fatalf("begin burn tx: %v", err)
		}
		var seq int64
		evID := fmt.Sprintf("ev-rolledback-%d", want)
		if err := tx.QueryRow(ctx, `
			INSERT INTO qm_core.events (event_id, lineage, epoch, kind, payload)
			VALUES ($1, $2, $3, 'run.created', '{}'::jsonb)
			RETURNING seq
		`, evID, initBounds.Lineage, initBounds.Epoch).Scan(&seq); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("burn insert: %v", err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("burn rollback: %v", err)
		}
		if seq != want {
			t.Fatalf("burned seq = %d, want %d", seq, want)
		}
	}

	// Roll back the first insert so min(seq)=2 while event_log_meta.floor_seq=1.
	burnSeq(1)
	ev2 := pgevAppend(t, es, "run.created", "task-a")
	if ev2.Seq != 2 {
		t.Fatalf("first committed seq = %d, want 2", ev2.Seq)
	}
	b, err := es.Bounds(ctx)
	if err != nil {
		t.Fatalf("Bounds: %v", err)
	}
	if b.FloorSeq != 1 || b.HighWater != 2 {
		t.Fatalf("bounds after rolled-back first insert = %+v, want FloorSeq=1 HighWater=2", b)
	}
	pollResp, err := es.Poll(ctx, store.EventPollRequest{Since: 1})
	if err != nil || pollResp.Truncated || len(pollResp.Events) != 1 || pollResp.Events[0].Seq != 2 {
		t.Fatalf("Poll(since=1) = %+v err=%v", pollResp, err)
	}
	resumed, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Cursor: initPage.NextCursor, Now: now})
	if err != nil || len(resumed.Events) != 1 || resumed.Events[0].ID != ev2.ID {
		t.Fatalf("PollScoped with pre-rollback cursor = %+v err=%v", resumed, err)
	}
	select {
	case r := <-waitCh:
		if r.err != nil || r.to || len(r.page.Events) != 1 || r.page.Events[0].ID != ev2.ID {
			t.Fatalf("pinned WaitScoped after rolled-back insert = %+v to=%v err=%v", r.page, r.to, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("pinned WaitScoped did not wake")
	}

	// Simulate retention pruning where floor_seq=3 lands on a rolled-back gap so min(seq)=4.
	burnSeq(3)
	ev4 := pgevAppend(t, es, "run.updated", "task-a")
	if ev4.Seq != 4 {
		t.Fatalf("second committed seq = %d, want 4", ev4.Seq)
	}
	if _, err := f.admin.Pool().Exec(ctx, `DELETE FROM qm_core.events WHERE seq < 3`); err != nil {
		t.Fatalf("prune events: %v", err)
	}
	if _, err := f.admin.Pool().Exec(ctx, `UPDATE qm_core.event_log_meta SET floor_seq = 3 WHERE id = 1`); err != nil {
		t.Fatalf("advance floor_seq: %v", err)
	}
	b, err = es.Bounds(ctx)
	if err != nil {
		t.Fatalf("Bounds after prune: %v", err)
	}
	if b.FloorSeq != 3 || b.HighWater != 4 {
		t.Fatalf("bounds after prune = %+v, want FloorSeq=3 HighWater=4", b)
	}
	if r, err := es.Poll(ctx, store.EventPollRequest{Since: 2}); err != nil || r.Truncated || len(r.Events) != 1 || r.Events[0].Seq != 4 {
		t.Fatalf("Poll(since=2) after gap prune = %+v err=%v", r, err)
	}
	if r, err := es.Poll(ctx, store.EventPollRequest{Since: 1}); err != nil || !r.Truncated {
		t.Fatalf("Poll(since=1) below floor-1 should be truncated: %+v err=%v", r, err)
	}
	// resumed.NextCursor sits at LastPos=2 == floor_seq-1 and must remain valid.
	afterPrune, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Cursor: resumed.NextCursor, Now: now})
	if err != nil || len(afterPrune.Events) != 1 || afterPrune.Events[0].ID != ev4.ID {
		t.Fatalf("cursor at floor_seq-1 falsely expired: %+v err=%v", afterPrune, err)
	}
	// initPage.NextCursor sits at LastPos=0 < floor_seq-1 and must expire.
	if _, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Cursor: initPage.NextCursor, Now: now}); pgevCode(err) != "cursor_expired" {
		t.Fatalf("cursor below floor_seq-1 err = %v, want cursor_expired", err)
	}
}

func TestPGEventsConcurrentCursorKeyCreationAndExternalRotation(t *testing.T) {
	f := pgevSetup(t)
	ctx := pgevCtx(t, 30*time.Second)
	now := time.Now().UTC()
	scope := pgevScope("worker:task-a", "task-a")

	// Race distinct EventStore instances on fresh state directories to verify
	// atomic temp+fsync+link key creation never exposes a 0-byte key or clobbers.
	for round := range 5 {
		keyPath := filepath.Join(t.TempDir(), "events", "cursor.key")
		const racers = 12
		stores := make([]*EventStore, racers)
		for i := range racers {
			stores[i] = pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: keyPath})
		}
		type racerRes struct {
			idx    int
			cursor string
			err    error
		}
		start := make(chan struct{})
		resCh := make(chan racerRes, racers)
		var wg sync.WaitGroup
		for i, st := range stores {
			wg.Add(1)
			go func(idx int, s *EventStore) {
				defer wg.Done()
				<-start
				p, _, err := s.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Now: now})
				resCh <- racerRes{idx: idx, cursor: p.NextCursor, err: err}
			}(i, st)
		}
		close(start)
		wg.Wait()
		close(resCh)
		cursors := make([]string, 0, racers)
		for r := range resCh {
			if r.err != nil {
				t.Fatalf("round %d racer %d PollScoped failed: %v", round, r.idx, r.err)
			}
			if !strings.HasPrefix(r.cursor, store.CursorPrefix) {
				t.Fatalf("round %d racer %d missing cursor: %q", round, r.idx, r.cursor)
			}
			cursors = append(cursors, r.cursor)
		}
		entries, err := os.ReadDir(filepath.Dir(keyPath))
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != "cursor.key" {
			t.Fatalf("round %d unexpected files in key dir: %v", round, entries)
		}
		fi, err := os.Stat(keyPath)
		if err != nil || fi.Mode().Perm() != 0o600 || fi.Size() != store.CursorKeyBytes {
			t.Fatalf("round %d key stat = %v err=%v", round, fi, err)
		}
		// Every racer's cursor must open under the single published on-disk key.
		for i, tok := range cursors {
			if _, _, err := stores[0].PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Cursor: tok, Now: now}); err != nil {
				t.Fatalf("round %d cursor from racer %d failed to open on published key: %v", round, i, err)
			}
		}
	}

	// External rotation and removal must be observed immediately without restart.
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath})
	p1, bounds, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Now: now})
	if err != nil || p1.NextCursor == "" {
		t.Fatalf("initial PollScoped = %+v err=%v", p1, err)
	}
	origKey, err := os.ReadFile(f.keyPath)
	if err != nil {
		t.Fatal(err)
	}
	rotatedKey := make([]byte, store.CursorKeyBytes)
	if _, err := rand.Read(rotatedKey); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(origKey, rotatedKey) {
		rotatedKey[0] ^= 0xff
	}
	tmpKey := filepath.Join(filepath.Dir(f.keyPath), ".rotated.tmp")
	if err := os.WriteFile(tmpKey, rotatedKey, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpKey, f.keyPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Cursor: p1.NextCursor, Now: now}); pgevCode(err) != "cursor_invalid" {
		t.Fatalf("old cursor after external key rotation err = %v, want cursor_invalid", err)
	}
	p2, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Now: now})
	if err != nil || p2.NextCursor == "" {
		t.Fatalf("PollScoped after key rotation = %+v err=%v", p2, err)
	}
	openScope := scope
	openScope.StreamKind = store.CursorStreamEvents
	openScope.Sort = "seq_asc"
	openScope.Projection = "minimal"
	openScope.FilterHash = store.EventFilter{Bead: "task-a"}.FilterHash()
	if _, err := store.OpenEventCursor(rotatedKey, p2.NextCursor, openScope, bounds, now); err != nil {
		t.Fatalf("cursor after rotation was not sealed with rotated key: %v", err)
	}

	if err := os.Remove(f.keyPath); err != nil {
		t.Fatal(err)
	}
	roPage, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, ReadOnly: true, Now: now})
	if err != nil || roPage.NextCursor != "" {
		t.Fatalf("after key removal ReadOnly PollScoped minted cursor from stale cache: %+v err=%v", roPage, err)
	}
	if _, _, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Cursor: p2.NextCursor, Now: now}); pgevCode(err) != "cursor_invalid" {
		t.Fatalf("cursor after key removal err = %v, want cursor_invalid", err)
	}
}

func TestPGEventsWaitValidatesBeforeListenerAndBoundsTimeout(t *testing.T) {
	f := pgevSetup(t)
	ctx := pgevCtx(t, 30*time.Second)
	writer := pgevNewStore(t, f.admin, EventStoreConfig{CursorKeyPath: f.keyPath})
	ev := pgevAppend(t, writer, "run.created", "task-a")

	// Invalid, unauthorized, failing-recheck, and already-satisfied Wait /
	// WaitScoped calls must return before spinning up a dedicated LISTEN conn.
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath})
	if _, _, err := es.Wait(ctx, store.EventPollRequest{Since: -1}, time.Second, nil); pgevCode(err) != "invalid_request" {
		t.Fatalf("invalid since Wait err = %v", err)
	}
	if es.listener != nil {
		t.Fatalf("invalid Wait started dedicated listener")
	}
	boom := errors.New("revoked")
	if _, _, err := es.Wait(ctx, store.EventPollRequest{}, time.Second, func() error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("recheck Wait err = %v", err)
	}
	if es.listener != nil {
		t.Fatalf("failing-recheck Wait started dedicated listener")
	}
	if resp, to, err := es.Wait(ctx, store.EventPollRequest{Since: 0}, time.Second, nil); err != nil || to || len(resp.Events) != 1 {
		t.Fatalf("already-satisfied Wait = %+v to=%v err=%v", resp, to, err)
	}
	if es.listener != nil {
		t.Fatalf("already-satisfied Wait started dedicated listener")
	}
	if _, _, err := es.WaitScoped(ctx, store.ScopedEventPollRequest{}, time.Second, nil); pgevCode(err) != "not_authorized" {
		t.Fatalf("unauthorized WaitScoped err = %v", err)
	}
	if es.listener != nil {
		t.Fatalf("unauthorized WaitScoped started dedicated listener")
	}
	scope := pgevScope("worker:task-a", "task-a")
	if p, to, err := es.WaitScoped(ctx, store.ScopedEventPollRequest{Scope: scope}, time.Second, nil); err != nil || to || len(p.Events) != 1 {
		t.Fatalf("already-satisfied WaitScoped = %+v to=%v err=%v", p, to, err)
	}
	if es.listener != nil {
		t.Fatalf("already-satisfied WaitScoped started dedicated listener")
	}

	// Short timeout must bound Subscribe rather than stalling up to listenReadyTimeout (5s).
	esSlow := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath, SafetyNet: 30 * time.Second, DegradedPoll: 30 * time.Second})
	slowLn := &Listener{ready: make(chan struct{}), wake: make(chan struct{}), done: make(chan struct{})}
	slowLn.startOnce.Do(func() {})
	esSlow.listenOnce.Do(func() { esSlow.listener = slowLn })
	start := time.Now()
	resp, to, err := esSlow.Wait(ctx, store.EventPollRequest{Since: ev.Seq}, 150*time.Millisecond, nil)
	el := time.Since(start)
	if err != nil || !to || !resp.TimedOut {
		t.Fatalf("short-timeout Wait = %+v to=%v err=%v", resp, to, err)
	}
	if el < 120*time.Millisecond || el >= time.Second {
		t.Fatalf("short-timeout Wait took %s (want ~150ms, not listenReadyTimeout)", el)
	}

	// When Subscribe consumes part of the timeout, remaining is recomputed so
	// Wait does not double-sleep past the deadline.
	esPartial := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath, SafetyNet: 30 * time.Second, DegradedPoll: 30 * time.Second})
	partialLn := &Listener{ready: make(chan struct{}), wake: make(chan struct{}), done: make(chan struct{})}
	partialLn.startOnce.Do(func() {})
	go func() {
		time.Sleep(200 * time.Millisecond)
		partialLn.setState(true, 42)
		partialLn.markReady()
	}()
	esPartial.listenOnce.Do(func() { esPartial.listener = partialLn })
	start = time.Now()
	resp, to, err = esPartial.Wait(ctx, store.EventPollRequest{Since: ev.Seq}, 400*time.Millisecond, nil)
	el = time.Since(start)
	if err != nil || !to || !resp.TimedOut {
		t.Fatalf("partial-subscribe Wait = %+v to=%v err=%v", resp, to, err)
	}
	if el < 350*time.Millisecond || el >= 550*time.Millisecond {
		t.Fatalf("partial-subscribe Wait took %s (want ~400ms, not 200ms+400ms)", el)
	}
}

func TestPGEventsPreSeededEmptyMetaBackfilledBeforeCursorMint(t *testing.T) {
	f := pgevSetup(t)
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath})
	ctx := pgevCtx(t, 30*time.Second)
	now := time.Now().UTC()
	scope := pgevScope("worker:task-a", "task-a")

	// Pre-seed event_log_meta with DDL default empty lineage and epoch.
	if _, err := f.admin.Pool().Exec(ctx, `INSERT INTO qm_core.event_log_meta (id) VALUES (1)`); err != nil {
		t.Fatalf("pre-seed meta: %v", err)
	}
	p1, b1, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Now: now})
	if err != nil {
		t.Fatalf("PollScoped on pre-seeded meta: %v", err)
	}
	if b1.Lineage == "" || b1.Epoch == "" || !strings.HasPrefix(p1.NextCursor, store.CursorPrefix) {
		t.Fatalf("empty meta not backfilled: page=%+v bounds=%+v", p1, b1)
	}
	ev := pgevAppend(t, es, "run.created", "task-a")
	p2, b2, err := es.PollScoped(ctx, store.ScopedEventPollRequest{Scope: scope, Cursor: p1.NextCursor, Now: now})
	if err != nil || len(p2.Events) != 1 || p2.Events[0].ID != ev.ID {
		t.Fatalf("cursor minted before first Append was invalidated: page=%+v err=%v", p2, err)
	}
	if b2.Lineage != b1.Lineage || b2.Epoch != b1.Epoch {
		t.Fatalf("Append rotated lineage/epoch: before=%+v after=%+v", b1, b2)
	}
}

func TestPGEventsTaskIDPopulatedAndNotified(t *testing.T) {
	f := pgevSetup(t)
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath})
	ctx := pgevCtx(t, 30*time.Second)

	if _, err := f.app.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, status) VALUES ('task-real-1', 'Real task', 'open')
	`); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	conn, err := f.app.DialDedicated(ctx)
	if err != nil {
		t.Fatalf("DialDedicated: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, "LISTEN "+ChannelEvents); err != nil {
		t.Fatalf("LISTEN: %v", err)
	}

	ev1 := pgevAppend(t, es, store.EventKindRunCreated, "task-real-1")
	var taskID *string
	if err := f.app.Pool().QueryRow(ctx, `SELECT task_id FROM qm_core.events WHERE seq = $1`, ev1.Seq).Scan(&taskID); err != nil {
		t.Fatalf("query task_id: %v", err)
	}
	if taskID == nil || *taskID != "task-real-1" {
		t.Fatalf("events.task_id = %v, want task-real-1", taskID)
	}
	n1, err := conn.WaitForNotification(ctx)
	if err != nil {
		t.Fatalf("WaitForNotification 1: %v", err)
	}
	want1 := fmt.Sprintf("%d:%s:task-real-1", ev1.Seq, store.EventKindRunCreated)
	if n1.Channel != ChannelEvents || n1.Payload != want1 {
		t.Fatalf("notify 1 = (%q, %q), want (%q, %q)", n1.Channel, n1.Payload, ChannelEvents, want1)
	}

	// Non-existent bead leaves FK task_id NULL while preserving subject.bead in payload.
	ev2 := pgevAppend(t, es, store.EventKindRunUpdated, "task-missing")
	taskID = nil
	if err := f.app.Pool().QueryRow(ctx, `SELECT task_id FROM qm_core.events WHERE seq = $1`, ev2.Seq).Scan(&taskID); err != nil {
		t.Fatalf("query task_id 2: %v", err)
	}
	if taskID != nil {
		t.Fatalf("missing task should store NULL task_id, got %q", *taskID)
	}
	n2, err := conn.WaitForNotification(ctx)
	if err != nil {
		t.Fatalf("WaitForNotification 2: %v", err)
	}
	want2 := fmt.Sprintf("%d:%s:", ev2.Seq, store.EventKindRunUpdated)
	if n2.Channel != ChannelEvents || n2.Payload != want2 {
		t.Fatalf("notify 2 = (%q, %q), want (%q, %q)", n2.Channel, n2.Payload, ChannelEvents, want2)
	}
	got, err := es.Poll(ctx, store.EventPollRequest{Filter: store.EventFilter{Bead: "task-missing"}})
	if err != nil || len(got.Events) != 1 || got.Events[0].Seq != ev2.Seq {
		t.Fatalf("Poll for non-FK bead = %+v err=%v", got, err)
	}
}
