package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type localHotPathFixture struct {
	cfg    Config
	beads  []Bead
	active []Bead
	agents []Agent
	byName map[string]Agent
	state  TickerState
	inbox  []InboxItem
	now    time.Time
}

func makeLocalHotPathFixture(tb testing.TB, stateDir string) localHotPathFixture {
	tb.Helper()
	tb.Setenv("QUARTERMASTER_STATE_DIR", stateDir)

	now := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
	baseCreated := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	recentUpdated := now.Add(-60 * time.Hour)
	dormantUpdated := now.Add(-252 * time.Hour)
	futureGH := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)

	cfg := defaultConfig()
	cfg.Repo = "/tmp/demo-app"
	cfg.Repos = map[string]string{"tools": "/tmp/demo-tools"}
	cfg.BranchPrefix = "dev/"
	cfg.Tracker = "linear"
	cfg.LinearPrefixes = []string{"ENG"}
	cfg.Forge = "github"
	cfg.Autonomy = AutonomyConfig{Level: 5, Max: 7}

	if err := saveAutonomy(autonomyState{
		Level: intPtr(5),
		Leases: map[string]autonomyLease{
			"demo-ip001": {Level: 8, Until: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC), Prev: intPtr(5)},
			"demo-ip002": {Level: 8, Until: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), Prev: intPtr(5)},
		},
		Breakers: map[string]autonomyBreaker{
			"demo-ip003": {Reason: "repeated failures", At: recentUpdated},
		},
	}); err != nil {
		tb.Fatalf("saveAutonomy: %v", err)
	}

	var beads []Bead
	var active []Bead
	var agents []Agent
	byName := map[string]Agent{}
	threadsSnap := map[string]Snapshot{}
	prs := map[string]PR{}
	mergedPRs := map[string][]PR{}
	notedPRs := map[string]PR{}
	runs := map[string][]Run{}

	// 58 in_progress beads
	for i := range 58 {
		id := fmt.Sprintf("demo-ip%03d", i)
		var labels []string
		if i%5 == 0 {
			labels = append(labels, "repo:tools")
		}
		if i%7 == 0 {
			labels = append(labels, "autonomy:6")
		}
		if i%11 == 0 {
			labels = append(labels, "role:investigator")
		}
		if i%13 == 0 {
			labels = append(labels, LabelRollingOut)
		}
		notes := ""
		if i%3 == 0 {
			prNum := 1000 + i
			prURL := fmt.Sprintf("https://github.com/example/app/pull/%d", prNum)
			notes = fmt.Sprintf("PR: %s\nLinear: ENG-%d", prURL, 100+i)
			checks := []Check{{Name: "ci", State: "SUCCESS", Conclusion: "SUCCESS", Status: "COMPLETED"}}
			if i%9 == 0 {
				checks = []Check{{Name: "ci", State: "FAILURE", Conclusion: "FAILURE", Status: "COMPLETED"}}
			}
			revState := "COMMENTED"
			revDec := "REVIEW_REQUIRED"
			if i%6 == 0 {
				revState = "APPROVED"
				revDec = "APPROVED"
			}
			headSHA := fmt.Sprintf("%040x", i)
			rev := Review{
				Author: struct {
					Login string `json:"login"`
				}{Login: "reviewer1"},
				State:       revState,
				SubmittedAt: recentUpdated,
				Commit: struct {
					OID string `json:"oid"`
				}{OID: headSHA},
			}
			pr := PR{
				Number:         prNum,
				Title:          fmt.Sprintf("ENG-%d: Implement feature %d", 100+i, i),
				State:          "OPEN",
				URL:            prURL,
				Head:           fmt.Sprintf("dev/%s-feature-%d", id, i),
				HeadSHA:        headSHA,
				IsDraft:        i%12 == 0,
				ReviewDecision: revDec,
				Checks:         checks,
				Reviews:        []Review{rev},
				DetailsFresh:   true,
				Gate:           &MergeGate{At: now, Head: headSHA, Author: "tester", Viewer: "tester", Reviews: []Review{rev}},
			}
			prs[id] = pr
			notedPRs[prURL] = pr
			if i%6 == 0 {
				mergedPRs[id] = []PR{{
					Number:  prNum - 500,
					Title:   fmt.Sprintf("Prep %d", i),
					State:   "MERGED",
					URL:     fmt.Sprintf("https://github.com/example/app/pull/%d", prNum-500),
					Head:    fmt.Sprintf("dev/%s-prep", id),
					HeadSHA: fmt.Sprintf("%040x", i+500),
				}}
			}
			if i%13 == 0 {
				runs[id] = []Run{{
					ID:         int64(50000 + i),
					Title:      "deploy",
					Workflow:   "deploy",
					Status:     "completed",
					Conclusion: "success",
					URL:        fmt.Sprintf("https://github.com/example/app/actions/runs/%d", 50000+i),
					CreatedAt:  recentUpdated,
				}}
			}
		}
		if i < 36 {
			st := "working"
			if i%2 == 1 {
				st = "idle"
			}
			kind := "pi"
			if i%3 == 0 {
				kind = "claude"
			}
			a := Agent{
				Name:        id,
				Kind:        kind,
				Status:      st,
				PaneID:      fmt.Sprintf("w1:p%d", i+1),
				TabID:       "w1:t1",
				WorkspaceID: "w1",
				Cwd:         cfg.Repo,
				Seq:         int64(100 + i),
				Session:     AgentSession{Agent: kind, Kind: "id", Value: id},
			}
			agents = append(agents, a)
			byName[id] = a
		}
		upd := recentUpdated
		if i >= 50 {
			upd = dormantUpdated
		}
		b := Bead{
			ID:        id,
			Title:     fmt.Sprintf("In-progress task %03d for local hotpath benchmark", i),
			Notes:     notes,
			CreatedAt: baseCreated.Add(time.Duration(i) * time.Hour),
			Status:    StatusInProgress,
			Priority:  i % 4,
			Type:      "task",
			Assignee:  "pi",
			Labels:    labels,
			UpdatedAt: upd,
		}
		beads = append(beads, b)
		active = append(active, b)
		threadsSnap[id] = Snapshot{
			Group:              GroupWorking,
			ReviewsSplit:       true,
			GreenTracked:       true,
			ReviewReadyTracked: true,
			MergedTracked:      true,
		}
	}

	// 45 needs_me beads
	for i := range 45 {
		id := fmt.Sprintf("demo-nm%03d", i)
		upd := recentUpdated
		if i >= 15 {
			upd = dormantUpdated
		}
		notes := fmt.Sprintf("Waiting on operator decision %d.", i)
		if i%3 == 0 {
			notes = "QUESTION: Which rollout order? Recommendation: 1 — safer.\nOPTIONS:\n1. Staging first\n2. Canary first\nCLASS: 5 — dev rollout"
		} else if i%3 == 1 {
			notes = "RUN: echo verify-step\nNeeds operator shell access."
		}
		b := Bead{
			ID:        id,
			Title:     fmt.Sprintf("Needs-me decision %03d", i),
			Notes:     notes,
			CreatedAt: baseCreated.Add(5*24*time.Hour + time.Duration(i)*time.Hour),
			Status:    StatusNeedsMe,
			Priority:  1,
			Type:      "task",
			Assignee:  "pi",
			UpdatedAt: upd,
		}
		beads = append(beads, b)
		active = append(active, b)
		threadsSnap[id] = Snapshot{
			Group:              GroupNeedsYou,
			NeedsMe:            true,
			ReviewsSplit:       true,
			GreenTracked:       true,
			ReviewReadyTracked: true,
			MergedTracked:      true,
		}
	}

	// 33 blocked beads
	for i := range 33 {
		id := fmt.Sprintf("demo-bl%03d", i)
		var deps []Dependency
		if i%2 == 0 {
			deps = []Dependency{{DependsOn: "demo-ip000", Type: "blocks"}}
		}
		b := Bead{
			ID:           id,
			Title:        fmt.Sprintf("Blocked item %03d", i),
			Notes:        fmt.Sprintf("Blocked on upstream %d.", i),
			CreatedAt:    baseCreated.Add(10*24*time.Hour + time.Duration(i)*time.Hour),
			Status:       StatusBlocked,
			Priority:     2,
			Type:         "task",
			Assignee:     "pi",
			UpdatedAt:    recentUpdated,
			Dependencies: deps,
		}
		beads = append(beads, b)
		active = append(active, b)
		threadsSnap[id] = Snapshot{
			Group:              GroupBlocked,
			ReviewsSplit:       true,
			GreenTracked:       true,
			ReviewReadyTracked: true,
			MergedTracked:      true,
		}
	}

	// 327 open beads (total 463)
	for i := range 327 {
		id := fmt.Sprintf("demo-op%03d", i)
		var labels []string
		if i == 2 || i == 17 || i == 41 || i == 88 || i == 120 {
			labels = append(labels, LabelNext)
		}
		if i%20 == 0 {
			labels = append(labels, "repo:tools")
		}
		var deps []Dependency
		parent := ""
		if i < 27 || i == 120 {
			blocker := "demo-ip001"
			if i%2 == 1 {
				blocker = "demo-op050"
			}
			deps = append(deps, Dependency{DependsOn: blocker, Type: "blocks"})
		}
		if i >= 30 && i < 40 {
			deps = append(deps, Dependency{DependsOn: fmt.Sprintf("demo-closed%03d", i), Type: "blocks"})
		}
		if i >= 40 && i < 50 {
			parent = "demo-bl000"
			deps = append(deps, Dependency{DependsOn: "demo-bl000", Type: "parent-child"})
		}
		prio := 2
		if i < 65 {
			prio = 1
		} else if i >= 240 {
			prio = 3
		}
		b := Bead{
			ID:           id,
			Title:        fmt.Sprintf("Open backlog task %03d", i),
			CreatedAt:    baseCreated.Add(15*24*time.Hour + time.Duration(i*37)*time.Minute),
			Status:       StatusOpen,
			Priority:     prio,
			Type:         "task",
			Labels:       labels,
			Parent:       parent,
			UpdatedAt:    recentUpdated,
			Dependencies: deps,
		}
		beads = append(beads, b)
	}

	verified := make(map[string]VerifyMark, 445)
	padDesc := strings.Repeat("Synthetic verification description payload for realistic state sizing. ", 20)
	for i := range 445 {
		vid := fmt.Sprintf("demo-op%03d", i%327)
		if i >= 327 {
			vid = fmt.Sprintf("demo-v%03d", i)
		}
		verified[vid] = VerifyMark{
			At:       recentUpdated,
			FullAt:   recentUpdated,
			Updated:  recentUpdated,
			Desc:     fmt.Sprintf("[%d] %s", i, padDesc),
			Linear:   fmt.Sprintf("ENG-%d=started", i),
			PRs:      fmt.Sprintf("https://github.com/example/app/pull/%d=OPEN@deadbeef", 2000+i),
			Line:     fmt.Sprintf("none: %s still open", vid),
			Evidence: map[string]evidence{evLinear: {Class: evLinear, Detail: fmt.Sprintf("ENG-%d is started", i)}},
		}
	}
	verifyRepos := make(map[string]VerifyRepo, 12)
	for i := range 12 {
		verifyRepos[fmt.Sprintf("/tmp/demo-repo-%d", i)] = VerifyRepo{
			Head:     fmt.Sprintf("%040x", i),
			Searched: recentUpdated,
		}
	}
	for i := range 60 {
		eid := fmt.Sprintf("demo-extra%03d", i)
		u := fmt.Sprintf("https://github.com/example/app/pull/%d", 3000+i)
		pr := PR{
			Number:  3000 + i,
			Title:   fmt.Sprintf("Historical PR %d", i),
			State:   "OPEN",
			URL:     u,
			Head:    "dev/" + eid,
			HeadSHA: fmt.Sprintf("%040x", 3000+i),
			Checks: []Check{
				{Name: "ci-1", State: "SUCCESS", Conclusion: "SUCCESS", Status: "COMPLETED"},
				{Name: "ci-2", State: "SUCCESS", Conclusion: "SUCCESS", Status: "COMPLETED"},
			},
		}
		prs[eid] = pr
		notedPRs[u] = pr
		if i < 40 {
			mergedPRs[eid] = []PR{pr}
		}
	}

	iv := intervalsOf(cfg)
	st := TickerState{
		Threads:     threadsSnap,
		LastTick:    recentUpdated,
		LastGH:      futureGH,
		PRs:         prs,
		MergedPRs:   mergedPRs,
		Runs:        runs,
		Noted:       notedPRs,
		LastNudge:   recentUpdated,
		Login:       "tester",
		LastVerify:  futureGH,
		Verified:    verified,
		VerifyRepos: verifyRepos,
		GHLeft:      4900,
		GHLeftAt:    recentUpdated,
		Intervals:   &iv,
	}

	inbox := []InboxItem{
		{Event: Event{Bead: "demo-nm000", Kind: EventNeedsYou, Summary: "demo-nm000 needs decision", At: recentUpdated}, File: "1-demo-nm000.json"},
	}

	return localHotPathFixture{
		cfg:    cfg,
		beads:  beads,
		active: active,
		agents: agents,
		byName: byName,
		state:  st,
		inbox:  inbox,
		now:    now,
	}
}

func boardRowsFingerprint(rows []boardRow) string {
	var sb strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&sb, "H=%q|ID=%s|G=%d|L=%q|C=%q|R=%q|LN=%q|P=%d|M=%d|RN=%d|S=%q\n",
			r.header, r.bead.ID, r.group, r.line, r.color, r.run, r.linear,
			len(r.prs), len(r.moves), len(r.runs), r.search)
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:])
}

func TestDeriveNextAndReadyBeads(t *testing.T) {
	t1 := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	t3 := t2.Add(time.Hour)

	all := []Bead{
		{ID: "ip-1", Status: StatusInProgress, Priority: 0, Labels: []string{LabelNext}, CreatedAt: t1},
		{ID: "bl-1", Status: StatusBlocked, Priority: 1, CreatedAt: t1},
		{ID: "nm-1", Status: StatusNeedsMe, Priority: 1, CreatedAt: t1},
		// Open + next + blocked by live bead: included in Next, excluded from Ready.
		{ID: "op-next-blocked", Status: StatusOpen, Priority: 1, Labels: []string{LabelNext}, CreatedAt: t1,
			Dependencies: []Dependency{{DependsOn: "ip-1", Type: "blocks"}}},
		// Open + next + unblocked: included in both Next and Ready.
		{ID: "op-next-ready", Status: StatusOpen, Priority: 2, Labels: []string{LabelNext}, CreatedAt: t2},
		// Open + blocked by a CLOSED bead (absent from all): included in Ready.
		{ID: "op-closed-dep", Status: StatusOpen, Priority: 1, CreatedAt: t2,
			Dependencies: []Dependency{{DependsOn: "closed-99", Type: "blocks"}}},
		// Open + parent-child to blocked parent + related to open bead: non-blocking deps, included in Ready.
		{ID: "op-nonblocking-deps", Status: StatusOpen, Priority: 1, CreatedAt: t1, Parent: "bl-1",
			Dependencies: []Dependency{
				{DependsOn: "bl-1", Type: "parent-child"},
				{DependsOn: "ip-1", Type: "related"},
			}},
		// Open + blocked by another open bead: excluded from Ready.
		{ID: "op-blocked-by-open", Status: StatusOpen, Priority: 0, CreatedAt: t1,
			Dependencies: []Dependency{{DependsOn: "op-next-ready", Type: "blocks"}}},
		// Tie-break test: same priority and CreatedAt -> sorted by ID ASC.
		{ID: "op-tie-b", Status: StatusOpen, Priority: 1, CreatedAt: t3},
		{ID: "op-tie-a", Status: StatusOpen, Priority: 1, CreatedAt: t3},
	}

	next := deriveNextBeads(all)
	gotNext := make([]string, len(next))
	for i, b := range next {
		gotNext[i] = b.ID
	}
	wantNext := []string{"op-next-blocked", "op-next-ready"}
	if !slices.Equal(gotNext, wantNext) {
		t.Fatalf("deriveNextBeads = %v, want %v", gotNext, wantNext)
	}

	ready := deriveReadyBeads(all, 30)
	gotReady := make([]string, len(ready))
	for i, b := range ready {
		gotReady[i] = b.ID
	}
	wantReady := []string{"op-nonblocking-deps", "op-closed-dep", "op-tie-a", "op-tie-b", "op-next-ready"}
	if !slices.Equal(gotReady, wantReady) {
		t.Fatalf("deriveReadyBeads = %v, want %v", gotReady, wantReady)
	}

	// Limit is respected after sorting.
	limited := deriveReadyBeads(all, 2)
	if len(limited) != 2 || limited[0].ID != "op-nonblocking-deps" || limited[1].ID != "op-closed-dep" {
		t.Fatalf("deriveReadyBeads(limit=2) = %+v", limited)
	}
}

func TestLocalHotPathBoardGoldenParity(t *testing.T) {
	f := makeLocalHotPathFixture(t, t.TempDir())
	data := boardData{Beads: f.beads, Agents: f.agents, State: f.state, Inbox: f.inbox}

	// Locked baseline SHA-256 digests captured on unmodified main before optimization.
	want := map[sortMode]string{
		sortPriority: "b1e11b5e68c071a7ab20f484330268047a87bd6782261b0805ba60834e6e52b4",
		sortRecent:   "a25d48efddd190abbb5d98d02d59369bc71f277d8a346145c1dc2343e396fcef",
		sortOldest:   "6215b68f62e87eb15d9523225aca28d133851047393af8877c3c91399aebcfbe",
	}
	for _, mode := range []sortMode{sortPriority, sortRecent, sortOldest} {
		rows := buildRows(f.cfg, data, mode)
		if len(rows) != 472 {
			t.Fatalf("buildRows[%s] len = %d, want 472", mode, len(rows))
		}
		if got := boardRowsFingerprint(rows); got != want[mode] {
			t.Fatalf("boardRows[%s] golden mismatch:\n got  %s\n want %s", mode, got, want[mode])
		}
	}
}

func TestAutonomySnapshotReadOncePerPassAndFailClosed(t *testing.T) {
	dir := t.TempDir()
	f := makeLocalHotPathFixture(t, dir)
	data := boardData{Beads: f.beads, Agents: f.agents, State: f.state, Inbox: f.inbox}

	// 1) buildRows across 463 beads reads autonomy.json and autonomy-off exactly once.
	loadsBefore := autonomyLoadCount.Load()
	stopsBefore := autonomyStopCount.Load()
	rows := buildRows(f.cfg, data, sortPriority)
	if len(rows) == 0 {
		t.Fatal("buildRows returned empty")
	}
	if got := autonomyLoadCount.Load() - loadsBefore; got != 1 {
		t.Fatalf("buildRows loadAutonomy calls = %d, want 1", got)
	}
	if got := autonomyStopCount.Load() - stopsBefore; got != 1 {
		t.Fatalf("buildRows autonomyStopped calls = %d, want 1", got)
	}

	// 2) Ticker.gatherAll across 136 active threads reads autonomy.json and autonomy-off exactly once.
	binDir := t.TempDir()
	beadsFile := filepath.Join(binDir, "beads.json")
	agentsFile := filepath.Join(binDir, "agents.json")
	rawBeads, err := json.Marshal(f.beads)
	if err != nil {
		t.Fatal(err)
	}
	rawAgents, err := json.Marshal(struct {
		Result struct {
			Agents []Agent `json:"agents"`
		} `json:"result"`
	}{Result: struct {
		Agents []Agent `json:"agents"`
	}{Agents: f.agents}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(beadsFile, rawBeads, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentsFile, rawAgents, 0o600); err != nil {
		t.Fatal(err)
	}
	bdBin := filepath.Join(binDir, "bd")
	if err := os.WriteFile(bdBin, []byte("#!/bin/sh\ncat "+shellQuote(beadsFile)+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	herdrBin := filepath.Join(binDir, "herdr")
	if err := os.WriteFile(herdrBin, []byte("#!/bin/sh\ncat "+shellQuote(agentsFile)+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HERDR_BIN_PATH", herdrBin)
	t.Setenv("BEADS_DIR", t.TempDir())

	tk := Ticker{cfg: f.cfg, herdr: newHerdr(), beads: Beads{}, log: log.New(io.Discard, "", 0)}
	st := f.state
	loadsBefore = autonomyLoadCount.Load()
	stopsBefore = autonomyStopCount.Load()
	threads, all, _, _, _, _, _, err := tk.gatherAll(&st, f.now)
	if err != nil {
		t.Fatalf("gatherAll: %v", err)
	}
	if len(threads) != 136 || len(all) != 463 {
		t.Fatalf("gatherAll returned %d threads / %d all, want 136 / 463", len(threads), len(all))
	}
	if got := autonomyLoadCount.Load() - loadsBefore; got != 1 {
		t.Fatalf("gatherAll loadAutonomy calls = %d, want 1", got)
	}
	if got := autonomyStopCount.Load() - stopsBefore; got != 1 {
		t.Fatalf("gatherAll autonomyStopped calls = %d, want 1", got)
	}

	// 3) autonomy-off appearing between passes immediately caps next pass to L2 (never stale across passes).
	if err := os.WriteFile(autonomyStopPath(), []byte("stop\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	threadsStopped, _, _, _, _, _, _, err := tk.gatherAll(&st, f.now)
	if err != nil {
		t.Fatalf("gatherAll after autonomy-off: %v", err)
	}
	for _, th := range threadsStopped {
		if th.Level != "L2" {
			t.Fatalf("thread %s level under autonomy-off = %q, want L2", th.Bead.ID, th.Level)
		}
		if th.PR != nil && th.PR.Policy != nil && th.PR.Policy.Allowed {
			t.Fatalf("thread %s merge policy unexpectedly allowed under autonomy-off", th.Bead.ID)
		}
	}
	_ = os.Remove(autonomyStopPath())

	// 4) Corrupt autonomy.json fails closed to L0 and disallows merge policy.
	if err := os.WriteFile(autonomyStatePath(), []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	threadsCorrupt, _, _, _, _, _, _, err := tk.gatherAll(&st, f.now)
	if err != nil {
		t.Fatalf("gatherAll with corrupt autonomy.json: %v", err)
	}
	for _, th := range threadsCorrupt {
		if th.Level != "L0" {
			t.Fatalf("thread %s level with corrupt autonomy.json = %q, want L0", th.Bead.ID, th.Level)
		}
		if th.PR != nil && th.PR.Policy != nil && th.PR.Policy.Allowed {
			t.Fatalf("thread %s merge policy unexpectedly allowed with corrupt autonomy.json", th.Bead.ID)
		}
	}
}

func TestStateSplitMigrationAndCleanTickSkipsStateRewrite(t *testing.T) {
	dir := t.TempDir()
	f := makeLocalHotPathFixture(t, dir)

	// Write a legacy v0.7.0-style state.json containing embedded verified + verify_repos.
	legacyBytes, err := json.MarshalIndent(f.state, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(statePath(), legacyBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(verifyStatePath()); !os.IsNotExist(err) {
		t.Fatalf("verify-state.json should not exist before migration")
	}

	// Tick 1: load legacy state.json -> migrate verified/verify_repos into verify-state.json and slim state.json.
	var store tickerStateStore
	st := store.load()
	if len(st.Verified) != 445 || len(st.VerifyRepos) != 12 {
		t.Fatalf("legacy load got %d verified / %d repos, want 445 / 12", len(st.Verified), len(st.VerifyRepos))
	}
	t1 := f.now.Add(15 * time.Second)
	st.LastTick = t1
	wrote, err := store.save(st)
	if err != nil || !wrote {
		t.Fatalf("migration tick save: wrote=%v err=%v", wrote, err)
	}

	slimRaw, err := os.ReadFile(statePath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(slimRaw), `"verified"`) || strings.Contains(string(slimRaw), `"verify_repos"`) {
		t.Fatalf("migrated state.json still embeds verified/verify_repos")
	}
	if len(slimRaw) >= len(legacyBytes)/2 {
		t.Fatalf("migrated state.json size = %d, expected < half of legacy %d", len(slimRaw), len(legacyBytes))
	}

	// Verify split verify-state.json preserved all 445 marks + 12 repos.
	reloaded := loadState()
	if len(reloaded.Verified) != 0 {
		t.Fatalf("loadState should not eagerly load verify-state.json, got %d marks", len(reloaded.Verified))
	}
	loadVerifyStateInto(&reloaded)
	if len(reloaded.Verified) != 445 || len(reloaded.VerifyRepos) != 12 {
		t.Fatalf("loadVerifyStateInto got %d verified / %d repos, want 445 / 12", len(reloaded.Verified), len(reloaded.VerifyRepos))
	}

	// Tick 2 (unchanged core state, only LastTick advances): MUST NOT rewrite state.json.
	beforeInfo, err := os.Stat(statePath())
	if err != nil {
		t.Fatal(err)
	}
	st2 := store.load()
	t2 := t1.Add(15 * time.Second)
	st2.LastTick = t2
	wrote, err = store.save(st2)
	if err != nil {
		t.Fatalf("clean tick save: %v", err)
	}
	if wrote {
		t.Fatalf("clean tick unexpectedly rewrote state.json")
	}
	afterInfo, err := os.Stat(statePath())
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeInfo, afterInfo) || beforeInfo.ModTime() != afterInfo.ModTime() || beforeInfo.Size() != afterInfo.Size() {
		t.Fatalf("clean tick modified state.json on disk")
	}
	hbInfo, err := os.Stat(heartbeatPath())
	if err != nil || hbInfo.Size() == 0 || hbInfo.Size() > 512 {
		t.Fatalf("heartbeat file stat: info=%v err=%v", hbInfo, err)
	}
	// loadState seamlessly merges the fresh heartbeat LastTick.
	if got := loadState().LastTick; !got.Equal(t2) {
		t.Fatalf("loadState().LastTick after clean tick = %v, want %v", got, t2)
	}

	// Tick 3 (fresh store simulating restart, still unchanged): still skips state.json rewrite.
	var restarted tickerStateStore
	st3 := restarted.load()
	if !st3.LastTick.Equal(t2) {
		t.Fatalf("restarted store LastTick = %v, want %v", st3.LastTick, t2)
	}
	t3 := t2.Add(15 * time.Second)
	st3.LastTick = t3
	wrote, err = restarted.save(st3)
	if err != nil || wrote {
		t.Fatalf("restarted clean tick: wrote=%v err=%v", wrote, err)
	}
	if got := loadState().LastTick; !got.Equal(t3) {
		t.Fatalf("loadState().LastTick after restarted clean tick = %v, want %v", got, t3)
	}

	// Tick 4 (dirty core state): rewrites state.json atomically and clears stale heartbeat.
	st4 := restarted.load()
	t4 := t3.Add(15 * time.Second)
	st4.LastTick = t4
	st4.GHLeft = 4200
	wrote, err = restarted.save(st4)
	if err != nil || !wrote {
		t.Fatalf("dirty tick save: wrote=%v err=%v", wrote, err)
	}
	if _, err := os.Stat(heartbeatPath()); !os.IsNotExist(err) {
		t.Fatalf("expected stale heartbeat removed after full state.json write, err=%v", err)
	}
	afterDirty := loadState()
	if afterDirty.GHLeft != 4200 || !afterDirty.LastTick.Equal(t4) {
		t.Fatalf("after dirty save: GHLeft=%d LastTick=%v", afterDirty.GHLeft, afterDirty.LastTick)
	}

	// Corrupt heartbeat falls back safely to state.json LastTick.
	if err := os.WriteFile(heartbeatPath(), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadState().LastTick; !got.Equal(t4) {
		t.Fatalf("corrupt heartbeat fallback LastTick = %v, want %v", got, t4)
	}
	_ = os.Remove(heartbeatPath())

	// External update to state.json invalidates store's in-memory cache.
	ext := loadState()
	ext.GHLeft = 3333
	if err := saveCoreState(ext); err != nil {
		t.Fatal(err)
	}
	futureMtime := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(statePath(), futureMtime, futureMtime)
	if got := restarted.load().GHLeft; got != 3333 {
		t.Fatalf("store did not detect external state.json update: GHLeft=%d, want 3333", got)
	}
}

func TestCheckPiVirtualModelDeduplicatesAuthCheckOnFailure(t *testing.T) {
	cfg := defaultConfig()
	cfg.Agents = map[string]AgentConfig{"pi": {
		RouterWorkerModels: []string{"anthropic/claude-opus-5-5:high", "anthropic/claude-fable-5-2:high", "openai-codex/gpt-6.2-astra:xhigh"},
	}}
	onlyVirtual := "provider       model             context  max-out  thinking  images\nquartermaster  worker-auto       272K     65.5K    yes       yes\n"
	var calls []string
	err := cfg.checkPiModel(fakePi(onlyVirtual, 1, &calls), []string{"--model", piWorkerVirtualModel, "-e", "/x/qm.ts"}, "worker")
	if err == nil {
		t.Fatal("expected error when no physical model is listed")
	}
	listCalls, anthropicChecks, openaiChecks := 0, 0, 0
	for _, c := range calls {
		switch c {
		case "-e /x/qm.ts --list-models":
			listCalls++
		case "auth check --provider anthropic":
			anthropicChecks++
		case "auth check --provider openai-codex":
			openaiChecks++
		}
	}
	if listCalls != 1 || anthropicChecks != 1 || openaiChecks != 1 {
		t.Fatalf("unexpected call counts list=%d anthropic=%d openai=%d (calls=%q)", listCalls, anthropicChecks, openaiChecks, calls)
	}
	if !strings.Contains(err.Error(), "claude-opus-5-5") || !strings.Contains(err.Error(), "claude-fable-5-2") || !strings.Contains(err.Error(), "gpt-6.2-astra") {
		t.Fatalf("missing per-model failure details: %v", err)
	}
}

func TestLocalHotPathContextRenderContractsAndCompactBudget(t *testing.T) {
	f := makeLocalHotPathFixture(t, t.TempDir())
	auto := loadAutonomySnapshot(f.now)
	children := openChildCounts(f.beads)
	threads := make([]Thread, 0, len(f.active))
	for _, b := range f.active {
		th := threadForAtRaw(f.cfg, f.state, b, f.byName, f.now, auto)
		th.OpenChildren = children[b.ID]
		threads = append(threads, th.derive())
	}
	next := deriveNextBeads(f.beads)
	ready := deriveReadyBeads(f.beads, 30)
	if len(next) != 5 {
		t.Fatalf("derived next len = %d, want 5", len(next))
	}
	if len(ready) != 30 {
		t.Fatalf("derived ready len = %d, want 30", len(ready))
	}

	// Verify full, compact, JSON, compact-JSON, and every individual section render deterministically
	// and preserve the strict <4096-byte compact budget and JSON schema.
	for _, tc := range []struct {
		name string
		opts ContextOptions
	}{
		{"full", ContextOptions{}},
		{"compact", ContextOptions{Compact: true}},
		{"json", ContextOptions{JSON: true}},
		{"compact-json", ContextOptions{Compact: true, JSON: true}},
	} {
		out1, err := renderContextWith(f.cfg, threads, next, ready, f.inbox, f.state, map[string]bool{}, f.now, tc.opts)
		if err != nil {
			t.Fatalf("%s render error: %v", tc.name, err)
		}
		out2, err := renderContextWith(f.cfg, threads, next, ready, f.inbox, f.state, map[string]bool{}, f.now, tc.opts)
		if err != nil {
			t.Fatalf("%s second render error: %v", tc.name, err)
		}
		if out1 != out2 {
			t.Fatalf("%s render not deterministic", tc.name)
		}
		if tc.opts.Compact && len(out1) >= compactContextBudget {
			t.Fatalf("%s exceeded compact budget: %d >= %d", tc.name, len(out1), compactContextBudget)
		}
		if tc.opts.JSON {
			var parsed map[string]any
			if err := json.Unmarshal([]byte(out1), &parsed); err != nil {
				t.Fatalf("%s invalid JSON: %v", tc.name, err)
			}
			for _, key := range []string{"summary", "autonomy", "inbox", "threads", "next", "ready"} {
				if _, ok := parsed[key]; !ok {
					t.Fatalf("%s JSON missing key %q", tc.name, key)
				}
			}
		}
	}

	for _, secName := range append(slices.Clone(contextSectionNames), "next,ready") {
		secs, err := parseContextSections([]string{secName}, true)
		if err != nil {
			t.Fatalf("parseContextSections(%q): %v", secName, err)
		}
		out, err := renderContextWith(f.cfg, threads, next, ready, f.inbox, f.state, map[string]bool{}, f.now, ContextOptions{Sections: secs})
		if err != nil {
			t.Fatalf("section %q render error: %v", secName, err)
		}
		if strings.TrimSpace(out) == "" {
			t.Fatalf("section %q rendered empty output", secName)
		}
	}
}

func TestTickerOnceSteadyStateSkipsStateRewrite(t *testing.T) {
	dir := t.TempDir()
	f := makeLocalHotPathFixture(t, dir)
	f.cfg.Nudge = false
	desktopOff := false
	f.cfg.Desktop.Enabled = &desktopOff

	// Write legacy state.json with embedded verified + verify_repos.
	legacy, err := json.MarshalIndent(f.state, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(statePath(), legacy); err != nil {
		t.Fatal(err)
	}

	// Deterministic offline bd + herdr shims.
	binDir := t.TempDir()
	beadsFile := filepath.Join(binDir, "beads.json")
	agentsFile := filepath.Join(binDir, "agents.json")
	rawBeads, err := json.Marshal(f.beads)
	if err != nil {
		t.Fatal(err)
	}
	rawAgents, err := json.Marshal(struct {
		Result struct {
			Agents []Agent `json:"agents"`
		} `json:"result"`
	}{Result: struct {
		Agents []Agent `json:"agents"`
	}{Agents: f.agents}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(beadsFile, rawBeads, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentsFile, rawAgents, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte("#!/bin/sh\ncat "+shellQuote(beadsFile)+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	herdrBin := filepath.Join(binDir, "herdr")
	if err := os.WriteFile(herdrBin, []byte("#!/bin/sh\ncase \"$1 $2\" in \"agent list\") cat "+shellQuote(agentsFile)+" ;; *) echo '{\"result\":{}}' ;; esac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HERDR_BIN_PATH", herdrBin)
	t.Setenv("BEADS_DIR", t.TempDir())

	tickNow := f.now
	tk := newTicker(f.cfg, log.New(io.Discard, "", 0))
	tk.herdr = newHerdr()
	tk.now = func() time.Time { return tickNow }

	var store tickerStateStore

	// Tick 1: migrates legacy state.json and baselines thread snapshots.
	st := store.load()
	if err := tk.once(&st); err != nil {
		t.Fatalf("tick 1 once: %v", err)
	}
	wrote1, err := store.save(st)
	if err != nil || !wrote1 {
		t.Fatalf("tick 1 save: wrote=%v err=%v", wrote1, err)
	}

	// Tick 2 (15s later, steady state): must not rewrite state.json and must read autonomy O(1) times (not per bead).
	beforeStat, err := os.Stat(statePath())
	if err != nil {
		t.Fatal(err)
	}
	tickNow = tickNow.Add(15 * time.Second)
	loadsBefore := autonomyLoadCount.Load()
	st2 := store.load()
	if err := tk.once(&st2); err != nil {
		t.Fatalf("tick 2 once: %v", err)
	}
	// gatherAll (1) + expireLeases (1) + launchMismatch (<=1) = <=3 across all 136 active threads.
	if got := autonomyLoadCount.Load() - loadsBefore; got > 3 {
		t.Fatalf("tick 2 loadAutonomy calls = %d, want <= 3 across 136 active threads", got)
	}
	wrote2, err := store.save(st2)
	if err != nil {
		t.Fatalf("tick 2 save: %v", err)
	}
	if wrote2 {
		t.Fatalf("steady-state tick 2 unexpectedly rewrote state.json")
	}
	afterStat, err := os.Stat(statePath())
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeStat, afterStat) || beforeStat.ModTime() != afterStat.ModTime() {
		t.Fatalf("steady-state tick 2 touched state.json")
	}
	if got := loadState().LastTick; !got.Equal(tickNow) {
		t.Fatalf("loadState().LastTick = %v, want %v", got, tickNow)
	}
}

func BenchmarkLocalHotPathBuildRows(b *testing.B) {
	f := makeLocalHotPathFixture(b, b.TempDir())
	data := boardData{Beads: f.beads, Agents: f.agents, State: f.state, Inbox: f.inbox}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rows := buildRows(f.cfg, data, sortPriority)
		if len(rows) == 0 {
			b.Fatal("empty rows")
		}
	}
}

func BenchmarkLocalHotPathGatherThreads(b *testing.B) {
	f := makeLocalHotPathFixture(b, b.TempDir())
	children := openChildCounts(f.beads)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		auto := loadAutonomySnapshot(f.now)
		threads := make([]Thread, 0, len(f.active))
		for _, bd := range f.active {
			th := threadForAtRaw(f.cfg, f.state, bd, f.byName, f.now, auto)
			th.OpenChildren = children[bd.ID]
			threads = append(threads, th.derive())
		}
		if len(threads) != 136 {
			b.Fatalf("threads = %d", len(threads))
		}
	}
}

func BenchmarkLocalHotPathStateSaveCleanTick(b *testing.B) {
	dir := b.TempDir()
	f := makeLocalHotPathFixture(b, dir)
	legacy, err := json.MarshalIndent(f.state, "", "  ")
	if err != nil {
		b.Fatal(err)
	}
	if err := writeAtomic(statePath(), legacy); err != nil {
		b.Fatal(err)
	}
	var store tickerStateStore
	st := store.load()
	if _, err := store.save(st); err != nil {
		b.Fatal(err)
	}
	var stateBytesWritten int64
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		cur := store.load()
		cur.LastTick = f.now.Add(time.Duration(i+1) * time.Second)
		wrote, err := store.save(cur)
		if err != nil {
			b.Fatal(err)
		}
		if wrote {
			if fi, err := os.Stat(statePath()); err == nil {
				stateBytesWritten += fi.Size()
			}
		}
	}
	b.ReportMetric(float64(stateBytesWritten)/float64(b.N), "state_bytes/op")
}

func BenchmarkLocalHotPathStateSaveDirtyTick(b *testing.B) {
	dir := b.TempDir()
	f := makeLocalHotPathFixture(b, dir)
	if err := saveState(f.state); err != nil {
		b.Fatal(err)
	}
	var store tickerStateStore
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		cur := store.load()
		cur.LastTick = f.now.Add(time.Duration(i+1) * time.Second)
		cur.GHLeft = 4000 + i
		if _, err := store.save(cur); err != nil {
			b.Fatal(err)
		}
	}
	if fi, err := os.Stat(statePath()); err == nil {
		b.ReportMetric(float64(fi.Size()), "state_bytes")
	}
}

func BenchmarkLocalHotPathCheckPiVirtualModel(b *testing.B) {
	cfg := defaultConfig()
	noAgy := strings.ReplaceAll(piAutoListing, "antigravity    gemini-4-neon-xhigh   1M       65.5K    no        yes\n", "")
	auto := []string{"--model", piWorkerVirtualModel, "-e", "/x/qm.ts"}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		var calls []string
		if err := cfg.checkPiModel(fakePi(noAgy, 0, &calls), auto, "worker"); err != nil {
			b.Fatal(err)
		}
		if len(calls) != 1 {
			b.Fatalf("calls = %d, want 1", len(calls))
		}
	}
}
