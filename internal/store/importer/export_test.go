package importer_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/importer"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// realBDHarness manages an isolated temporary git workspace and legacy .beads
// database driven exclusively by a real legacy `bd` binary (never a shim or stub).
type realBDHarness struct {
	t        *testing.T
	root     string
	homeDir  string
	repoDir  string
	beadsDir string
	binDir   string
	bdBin    string
	stateDir string
	cleanEnv []string
}

func findRealBDBinary(t *testing.T) string {
	t.Helper()
	var candidates []string
	seen := map[string]bool{}
	addCandidate := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		candidates = append(candidates, p)
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		addCandidate(filepath.Join(dir, "bd"))
	}
	addCandidate("/usr/local/bin/bd")
	addCandidate("/usr/bin/bd")

	for _, cand := range candidates {
		fi, err := os.Stat(cand)
		if err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
			continue
		}
		resolved := cand
		if r, err := filepath.EvalSymlinks(cand); err == nil && r != "" {
			resolved = r
		}
		lower := strings.ToLower(cand + " " + resolved)
		if strings.Contains(lower, "bd-shims") || strings.Contains(lower, "quartermaster/shims") {
			continue
		}
		// Skip shell shims that delegate to quartermaster or bd-compat.
		if head, err := os.ReadFile(resolved); err == nil {
			sample := head
			if len(sample) > 4096 {
				sample = sample[:4096]
			}
			if bytes.HasPrefix(sample, []byte("#!")) {
				txt := strings.ToLower(string(sample))
				if strings.Contains(txt, "quartermaster") || strings.Contains(txt, "bd-compat") {
					continue
				}
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, resolved, "--version")
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + t.TempDir(),
			"QUARTERMASTER_STORE=legacy",
		}
		out, err := cmd.CombinedOutput()
		cancel()
		if err == nil && strings.Contains(strings.ToLower(string(out)), "bd version") {
			return resolved
		}
	}
	t.Skip("real legacy bd binary not found on PATH")
	return ""
}

func newRealBDHarness(t *testing.T, prefix string, customStatuses string) *realBDHarness {
	t.Helper()
	bdBin := findRealBDBinary(t)
	root := t.TempDir()
	homeDir := filepath.Join(root, "home")
	repoDir := filepath.Join(root, "repo")
	binDir := filepath.Join(root, "bin")
	stateDir := filepath.Join(root, "state")
	for _, d := range []string{homeDir, repoDir, binDir, stateDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.Symlink(bdBin, filepath.Join(binDir, "bd")); err != nil {
		t.Fatalf("symlink real bd: %v", err)
	}

	// Build a sanitized PATH that places our pinned real `bd` first and strips
	// any quartermaster shim directory so neither `bd` nor replay.sh can ever
	// route through a Postgres shim.
	var cleanPathParts []string
	cleanPathParts = append(cleanPathParts, binDir)
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		lower := strings.ToLower(dir)
		if dir == "" || strings.Contains(lower, "bd-shims") || strings.Contains(lower, "quartermaster/shims") {
			continue
		}
		cleanPathParts = append(cleanPathParts, dir)
	}

	beadsDir := filepath.Join(repoDir, ".beads")
	cleanEnv := []string{
		"PATH=" + strings.Join(cleanPathParts, string(os.PathListSeparator)),
		"HOME=" + homeDir,
		"BEADS_DIR=" + beadsDir,
		"BEADS_ACTOR=legacy-test",
		"BEADS_NON_INTERACTIVE=1",
		"QUARTERMASTER_STORE=legacy",
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
	}

	h := &realBDHarness{
		t:        t,
		root:     root,
		homeDir:  homeDir,
		repoDir:  repoDir,
		beadsDir: beadsDir,
		binDir:   binDir,
		bdBin:    bdBin,
		stateDir: stateDir,
		cleanEnv: cleanEnv,
	}

	h.runGit("init", "-q")
	h.runBD("init", "--prefix", prefix, "--non-interactive", "--stealth", "--quiet")
	if strings.TrimSpace(customStatuses) != "" {
		h.runBD("config", "set", "status.custom", customStatuses)
	}
	return h
}

func (h *realBDHarness) runGit(args ...string) string {
	h.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = h.repoDir
	cmd.Env = h.cleanEnv
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, string(out))
	}
	return string(out)
}

func (h *realBDHarness) runBD(args ...string) string {
	h.t.Helper()
	cmd := exec.Command(h.bdBin, args...)
	cmd.Dir = h.repoDir
	cmd.Env = h.cleanEnv
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("bd %s: %v\n%s", strings.Join(args, " "), err, string(out))
	}
	return string(out)
}

func (h *realBDHarness) runBDAsActor(actor string, args ...string) string {
	h.t.Helper()
	cmd := exec.Command(h.bdBin, args...)
	cmd.Dir = h.repoDir
	env := make([]string, 0, len(h.cleanEnv)+1)
	for _, kv := range h.cleanEnv {
		if strings.HasPrefix(kv, "BEADS_ACTOR=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "BEADS_ACTOR="+actor)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("bd %s (actor=%s): %v\n%s", strings.Join(args, " "), actor, err, string(out))
	}
	return string(out)
}

func (h *realBDHarness) runReplay(scriptPath string, extraEnv ...string) (string, int) {
	h.t.Helper()
	// Always validate bash syntax first.
	syn := exec.Command("bash", "-n", scriptPath)
	if out, err := syn.CombinedOutput(); err != nil {
		h.t.Fatalf("bash -n %s failed: %v\n%s", scriptPath, err, string(out))
	}
	cmd := exec.Command("bash", scriptPath)
	cmd.Dir = h.repoDir
	env := slices.Clone(h.cleanEnv)
	for _, kv := range extraEnv {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			env = slices.DeleteFunc(env, func(e string) bool { return strings.HasPrefix(e, k+"=") })
		}
		env = append(env, kv)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return string(out), exitErr.ExitCode()
	}
	h.t.Fatalf("exec replay.sh: %v\n%s", err, string(out))
	return string(out), -1
}

// realBDBeadsReader implements importer.BeadsReader against a real isolated
// temp .beads directory, tolerating bd 1.4+ schema_version metadata in
// `bd memories --json`.
type realBDBeadsReader struct {
	h *realBDHarness
}

func (r *realBDBeadsReader) Fingerprint(_ context.Context) (importer.BeadsFingerprint, error) {
	return importer.CaptureBeadsDirFingerprint(r.h.beadsDir, "", "")
}

func (r *realBDBeadsReader) Read(ctx context.Context) (importer.BeadsData, error) {
	run := func(args ...string) ([]byte, error) {
		full := append([]string{"--readonly"}, args...)
		cmd := exec.CommandContext(ctx, r.h.bdBin, full...)
		cmd.Dir = r.h.repoDir
		cmd.Env = r.h.cleanEnv
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("bd %s: %w: %s", strings.Join(full, " "), err, strings.TrimSpace(stderr.String()))
		}
		return stdout.Bytes(), nil
	}

	listOut, err := run("list", "--all", "--limit", "0", "--json")
	if err != nil {
		return importer.BeadsData{}, err
	}
	tasks, err := decodeTestBDTasks(listOut)
	if err != nil {
		return importer.BeadsData{}, err
	}

	readyOut, err := run("ready", "--limit", "0", "--json")
	if err != nil {
		return importer.BeadsData{}, err
	}
	readyTasks, err := decodeTestBDTasks(readyOut)
	if err != nil {
		return importer.BeadsData{}, err
	}
	sort.Slice(readyTasks, func(i, j int) bool {
		if readyTasks[i].Priority != readyTasks[j].Priority {
			return readyTasks[i].Priority < readyTasks[j].Priority
		}
		ti := readyTasks[i].CreatedAt.UTC().Truncate(time.Microsecond)
		tj := readyTasks[j].CreatedAt.UTC().Truncate(time.Microsecond)
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return readyTasks[i].ID < readyTasks[j].ID
	})
	readyIDs := make([]string, 0, len(readyTasks))
	for _, rt := range readyTasks {
		if rt.ID != "" {
			readyIDs = append(readyIDs, rt.ID)
		}
	}

	memOut, err := run("memories", "--json")
	if err != nil {
		return importer.BeadsData{}, err
	}
	memories, err := decodeTestBDMemories(memOut)
	if err != nil {
		return importer.BeadsData{}, err
	}

	return importer.BeadsData{
		BackendMode: "bd-cli",
		Tasks:       tasks,
		ReadyIDs:    readyIDs,
		Memories:    memories,
	}, nil
}

func decodeTestBDTasks(raw []byte) ([]store.Task, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var list []store.Task
	if err := json.Unmarshal(trimmed, &list); err != nil {
		return nil, err
	}
	for i := range list {
		for j := range list[i].Dependencies {
			if strings.HasPrefix(list[i].Dependencies[j].DependsOn, "external:") {
				list[i].Dependencies[j].IsExternal = true
			}
			if list[i].Parent == "" && list[i].Dependencies[j].Type == store.DepParentChild && list[i].Dependencies[j].DependsOn != "" {
				list[i].Parent = list[i].Dependencies[j].DependsOn
			}
		}
		sort.Strings(list[i].Labels)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	return list, nil
}

func decodeTestBDMemories(raw []byte) ([]store.Memory, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var list []store.Memory
	if err := json.Unmarshal(trimmed, &list); err == nil {
		sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
		return list, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, err
	}
	for k, v := range obj {
		s, ok := v.(string)
		if !ok {
			continue
		}
		list = append(list, store.Memory{Key: k, Value: s})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
	return list, nil
}

// importBaseline imports h's real temp .beads into testCluster at the current
// wall clock (strictly after the real bd setup writes) and waits briefly so
// subsequent PostgreSQL now() timestamps fall strictly after the import cutoff.
func (h *realBDHarness) importBaseline(ctx context.Context) {
	h.t.Helper()
	rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
		FromBeads:      h.beadsDir,
		FromState:      h.stateDir,
		FromSnapshot:   true,
		InstallationID: testCluster.installationID,
		ExpectedPGData: testCluster.pgData,
		BeadsReader:    &realBDBeadsReader{h: h},
	})
	if err != nil || !rep.Committed || !rep.Verified {
		h.t.Fatalf("baseline import failed: err=%v rep=%+v", err, rep)
	}
	time.Sleep(10 * time.Millisecond)
}

type comparableTaskState struct {
	ID                 string
	Title              string
	Description        string
	Design             string
	AcceptanceCriteria string
	Status             string
	Priority           int
	Type               string
	Assignee           string
	Parent             string
	DeferUntil         string
	CloseReason        string
	Labels             []string
	Deps               []string
	Notes              string
}

func normalizeComparableDeps(parent string, deps []store.Dependency) []string {
	seen := map[string]struct{}{}
	if parent != "" {
		seen[store.DepParentChild+":"+parent] = struct{}{}
	}
	for _, d := range deps {
		if d.DependsOn == "" {
			continue
		}
		dt := d.Type
		if dt == "" {
			dt = store.DepBlocks
		}
		seen[dt+":"+d.DependsOn] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func loadComparablePGState(t *testing.T, ctx context.Context) (map[string]comparableTaskState, map[string]string) {
	t.Helper()
	tasks := map[string]comparableTaskState{}
	rows, err := testCluster.adminDB.Pool().Query(ctx, `
		SELECT id, title, description, design, acceptance_criteria, status,
			priority, issue_type, assignee, COALESCE(parent_id, ''), defer_until, close_reason
		FROM qm_core.tasks ORDER BY id ASC`)
	if err != nil {
		t.Fatalf("query pg tasks: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var st comparableTaskState
		var deferUntil *time.Time
		if err := rows.Scan(&st.ID, &st.Title, &st.Description, &st.Design, &st.AcceptanceCriteria,
			&st.Status, &st.Priority, &st.Type, &st.Assignee, &st.Parent, &deferUntil, &st.CloseReason); err != nil {
			t.Fatal(err)
		}
		if deferUntil != nil && !deferUntil.IsZero() {
			st.DeferUntil = deferUntil.UTC().Truncate(time.Second).Format(time.RFC3339)
		}
		tasks[st.ID] = st
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	lrows, err := testCluster.adminDB.Pool().Query(ctx, `SELECT task_id, label FROM qm_core.task_labels ORDER BY task_id, label`)
	if err != nil {
		t.Fatal(err)
	}
	for lrows.Next() {
		var tid, lbl string
		if err := lrows.Scan(&tid, &lbl); err != nil {
			lrows.Close()
			t.Fatal(err)
		}
		st := tasks[tid]
		st.Labels = append(st.Labels, lbl)
		tasks[tid] = st
	}
	lrows.Close()

	depsByTask := map[string][]store.Dependency{}
	drows, err := testCluster.adminDB.Pool().Query(ctx, `
		SELECT task_id, COALESCE(depends_on_task_id, ''), COALESCE(depends_on_external, ''), dep_type
		FROM qm_core.task_dependencies ORDER BY task_id, id`)
	if err != nil {
		t.Fatal(err)
	}
	for drows.Next() {
		var tid, loc, ext, dtype string
		if err := drows.Scan(&tid, &loc, &ext, &dtype); err != nil {
			drows.Close()
			t.Fatal(err)
		}
		dst := loc
		if ext != "" {
			dst = ext
		}
		depsByTask[tid] = append(depsByTask[tid], store.Dependency{DependsOn: dst, Type: dtype, IsExternal: ext != ""})
	}
	drows.Close()

	notesByTask := map[string][]string{}
	nrows, err := testCluster.adminDB.Pool().Query(ctx, `SELECT task_id, body FROM qm_core.task_notes ORDER BY task_id, seq`)
	if err != nil {
		t.Fatal(err)
	}
	for nrows.Next() {
		var tid, body string
		if err := nrows.Scan(&tid, &body); err != nil {
			nrows.Close()
			t.Fatal(err)
		}
		notesByTask[tid] = append(notesByTask[tid], body)
	}
	nrows.Close()

	for id, st := range tasks {
		sort.Strings(st.Labels)
		st.Deps = normalizeComparableDeps(st.Parent, depsByTask[id])
		st.Notes = strings.Join(notesByTask[id], "\n")
		tasks[id] = st
	}

	mems := map[string]string{}
	mrows, err := testCluster.adminDB.Pool().Query(ctx, `SELECT key, value FROM qm_core.memories ORDER BY key`)
	if err != nil {
		t.Fatal(err)
	}
	defer mrows.Close()
	for mrows.Next() {
		var k, v string
		if err := mrows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		mems[k] = v
	}
	return tasks, mems
}

func (h *realBDHarness) loadComparableLegacyState(ctx context.Context) (map[string]comparableTaskState, map[string]string) {
	h.t.Helper()
	data, err := (&realBDBeadsReader{h: h}).Read(ctx)
	if err != nil {
		h.t.Fatalf("read legacy end state: %v", err)
	}
	tasks := map[string]comparableTaskState{}
	for _, t := range data.Tasks {
		var deferStr string
		if t.DeferUntil != nil && !t.DeferUntil.IsZero() {
			deferStr = t.DeferUntil.UTC().Truncate(time.Second).Format(time.RFC3339)
		}
		lbls := slices.Clone(t.Labels)
		sort.Strings(lbls)
		tasks[t.ID] = comparableTaskState{
			ID:                 t.ID,
			Title:              t.Title,
			Description:        t.Description,
			Design:             t.Design,
			AcceptanceCriteria: t.AcceptanceCriteria,
			Status:             t.Status,
			Priority:           t.Priority,
			Type:               t.Type,
			Assignee:           t.Assignee,
			Parent:             t.Parent,
			DeferUntil:         deferStr,
			CloseReason:        t.CloseReason,
			Labels:             lbls,
			Deps:               normalizeComparableDeps(t.Parent, t.Dependencies),
			Notes:              t.Notes,
		}
	}
	mems := map[string]string{}
	for _, m := range data.Memories {
		mems[m.Key] = m.Value
	}
	return tasks, mems
}

func (h *realBDHarness) assertLegacyMatchesPG(ctx context.Context) {
	h.t.Helper()
	wantTasks, wantMems := loadComparablePGState(h.t, ctx)
	gotTasks, gotMems := h.loadComparableLegacyState(ctx)

	if len(gotTasks) != len(wantTasks) {
		h.t.Fatalf("task count mismatch: legacy=%d pg=%d\nlegacy=%+v\npg=%+v", len(gotTasks), len(wantTasks), gotTasks, wantTasks)
	}
	for id, want := range wantTasks {
		got, ok := gotTasks[id]
		if !ok {
			h.t.Fatalf("legacy missing task %s (pg=%+v)", id, want)
		}
		if got.Title != want.Title ||
			got.Description != want.Description ||
			got.Design != want.Design ||
			got.AcceptanceCriteria != want.AcceptanceCriteria ||
			got.Status != want.Status ||
			got.Priority != want.Priority ||
			got.Type != want.Type ||
			got.Assignee != want.Assignee ||
			got.Parent != want.Parent ||
			got.DeferUntil != want.DeferUntil ||
			(want.Status == store.StatusClosed && got.CloseReason != want.CloseReason) ||
			!slices.Equal(got.Labels, want.Labels) ||
			!slices.Equal(got.Deps, want.Deps) ||
			got.Notes != want.Notes {
			h.t.Fatalf("task %s state mismatch:\nlegacy: %+v\npg:     %+v", id, got, want)
		}
	}

	if len(gotMems) != len(wantMems) {
		h.t.Fatalf("memory count mismatch: legacy=%v pg=%v", gotMems, wantMems)
	}
	for k, wantV := range wantMems {
		if gotV, ok := gotMems[k]; !ok || gotV != wantV {
			h.t.Fatalf("memory %q mismatch: legacy=(%q, ok=%v) pg=%q", k, gotV, ok, wantV)
		}
	}
}

func closeTaskWithProof(t *testing.T, ctx context.Context, id, closeMode, verifierStatus, reason string) {
	t.Helper()
	if _, err := testCluster.adminDB.Pool().Exec(ctx, `
		SELECT set_config('qm.test_id', $1, false),
		       set_config('qm.test_mode', $2, false),
		       set_config('qm.test_vstat', $3, false),
		       set_config('qm.test_reason', $4, false)`, id, closeMode, verifierStatus, reason); err != nil {
		t.Fatalf("stage close params: %v", err)
	}
	if _, err := testCluster.adminDB.Pool().Exec(ctx, `
		DO $$
		DECLARE
			v_id TEXT := current_setting('qm.test_id');
			v_mode TEXT := current_setting('qm.test_mode');
			v_vstat TEXT := current_setting('qm.test_vstat');
			v_reason TEXT := current_setting('qm.test_reason');
			v_inc INT;
		BEGIN
			SET LOCAL ROLE qm_authority;
			SELECT incarnation INTO v_inc FROM qm_core.tasks WHERE id = v_id;
			INSERT INTO qm_auth.close_proofs
				(task_id, task_incarnation, close_mode, eval_state, commit_pos, fence_term, verifier_status, proof_json)
			VALUES (v_id, v_inc, v_mode, 'human_evaluated', 0, 0, v_vstat, '{"ok":true}');
			UPDATE qm_core.tasks
			SET status = 'closed',
			    close_admissions = close_admissions + 1,
			    last_close_eval_state = 'human_evaluated',
			    closed_at = now(),
			    updated_at = now(),
			    close_reason = v_reason
			WHERE id = v_id;
		END
		$$;`); err != nil {
		t.Fatalf("close task %s with proof: %v", id, err)
	}
}

func newAppTaskStore(t *testing.T, actor string) *postgres.TaskStore {
	t.Helper()
	appDB := testCluster.openRole(t, postgres.RoleApp)
	ts, err := postgres.NewTaskStore(appDB, postgres.TaskStoreOptions{Actor: actor})
	if err != nil {
		t.Fatalf("NewTaskStore: %v", err)
	}
	return ts
}

// ---------------------------------------------------------------------------
// V1: New-prefix task IDs (repo_prefixes, hyphenated prefix, repo key, fallback
// 't-', dotted children, and cross-repo children) replay cleanly against a
// legacy .beads with a different DB prefix.
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_V1_NonLegacyPrefixes(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	h := newRealBDHarness(t, "leg", "needs_me,paused")

	h.runBD("create", "--id", "leg-root", "--title", "Legacy root", "-p", "1", "-t", "epic", "--status", "open")
	h.importBaseline(ctx)

	ts := newAppTaskStore(t, "worker-v1")
	tExplicit, err := ts.Create(ctx, store.TaskCreateInput{
		Title:    "Explicit repo prefix task",
		Priority: 1,
		IDPrefix: "app",
		Labels:   []string{"repo:app"},
	})
	if err != nil {
		t.Fatalf("create explicit prefix task: %v", err)
	}
	tHyphen, err := ts.Create(ctx, store.TaskCreateInput{
		Title:    "Hyphenated prefix epic",
		Priority: 1,
		Type:     "epic",
		IDPrefix: "app-infra",
		Labels:   []string{"repo:infra"},
	})
	if err != nil {
		t.Fatalf("create hyphen prefix task: %v", err)
	}
	tFallback, err := ts.Create(ctx, store.TaskCreateInput{
		Title:    "Fallback t-prefix task",
		Priority: 2,
	})
	if err != nil {
		t.Fatalf("create fallback prefix task: %v", err)
	}
	tRepoKey, err := ts.Create(ctx, store.TaskCreateInput{
		Title:    "Repo-key derived prefix task",
		Priority: 2,
		Labels:   []string{"repo:ops"},
	})
	if err != nil {
		t.Fatalf("create repo-key prefix task: %v", err)
	}
	tDotted, err := ts.Create(ctx, store.TaskCreateInput{
		Title:    "Dotted child under hyphenated prefix",
		Priority: 2,
		Parent:   tHyphen.ID,
		Labels:   []string{"repo:infra"},
	})
	if err != nil {
		t.Fatalf("create dotted child task: %v", err)
	}
	tCrossRepo, err := ts.Create(ctx, store.TaskCreateInput{
		Title:    "Cross-repo child under legacy parent",
		Priority: 2,
		Parent:   "leg-root",
		IDPrefix: "app",
		Labels:   []string{"repo:app"},
	})
	if err != nil {
		t.Fatalf("create cross-repo child: %v", err)
	}

	if !strings.HasPrefix(tExplicit.ID, "app-") ||
		!strings.HasPrefix(tHyphen.ID, "app-infra-") ||
		!strings.HasPrefix(tFallback.ID, "t-") ||
		!strings.HasPrefix(tRepoKey.ID, "ops-") ||
		!strings.HasPrefix(tDotted.ID, tHyphen.ID+".") ||
		!strings.HasPrefix(tCrossRepo.ID, "app-") {
		t.Fatalf("unexpected generated prefixes: explicit=%s hyphen=%s fallback=%s repo=%s dotted=%s cross=%s",
			tExplicit.ID, tHyphen.ID, tFallback.ID, tRepoKey.ID, tDotted.ID, tCrossRepo.ID)
	}

	outDir := filepath.Join(t.TempDir(), "v1-export")
	rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{
		OutDir:    outDir,
		FromBeads: h.beadsDir,
		BDBin:     h.bdBin,
	})
	if err != nil || !rep.OK || rep.TaskCount != 6 {
		t.Fatalf("ExportLegacy V1: err=%v rep=%+v", err, rep)
	}

	out, code := h.runReplay(filepath.Join(outDir, "replay.sh"))
	if code != 0 {
		t.Fatalf("V1 replay.sh exited %d:\n%s", code, out)
	}
	h.assertLegacyMatchesPG(ctx)
}

// ---------------------------------------------------------------------------
// V2: Field clears — Unclaim (overwriting another actor's live in_progress
// claim), clearing description/design/acceptance, clearing parent to none, and
// ClearDefer.
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_V2_FieldClearsAndUnclaim(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	h := newRealBDHarness(t, "leg", "needs_me,paused")

	h.runBD("create", "--id", "leg-par", "--title", "Parent", "-p", "1", "-t", "epic", "--status", "open")
	h.runBDAsActor("other-worker", "create", "--id", "leg-clear",
		"--title", "Task with fields to clear",
		"-p", "1", "-t", "task", "--status", "in_progress",
		"--assignee", "other-worker",
		"-d", "stale description",
		"--design", "stale design",
		"--acceptance", "stale acceptance",
		"--defer", "2027-06-01T12:00:00Z",
		"--deps", "parent-child:leg-par",
	)
	h.importBaseline(ctx)

	ts := newAppTaskStore(t, "worker-v2")
	if err := ts.Unclaim(ctx, "leg-clear"); err != nil {
		t.Fatalf("Unclaim: %v", err)
	}
	empty := ""
	if _, err := ts.Update(ctx, "leg-clear", store.TaskUpdateInput{
		Description:        &empty,
		Design:             &empty,
		AcceptanceCriteria: &empty,
		Parent:             &empty,
		ClearDefer:         true,
	}); err != nil {
		t.Fatalf("Update clears: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "v2-export")
	rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{
		OutDir:    outDir,
		FromBeads: h.beadsDir,
		BDBin:     h.bdBin,
	})
	if err != nil || !rep.OK || rep.TaskCount != 1 {
		t.Fatalf("ExportLegacy V2: err=%v rep=%+v", err, rep)
	}

	// Verify tasks.jsonl explicitly serializes cleared empty/null fields.
	tasksRaw, err := os.ReadFile(filepath.Join(outDir, "tasks.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var rawObj map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(tasksRaw), &rawObj); err != nil {
		t.Fatalf("unmarshal tasks.jsonl: %v", err)
	}
	for _, field := range []string{"description", "design", "acceptance_criteria", "assignee", "parent"} {
		v, ok := rawObj[field]
		if !ok || v != "" {
			t.Fatalf("tasks.jsonl field %q = (%v, ok=%v), want explicit empty string", field, v, ok)
		}
	}
	if v, ok := rawObj["defer_until"]; !ok || v != nil {
		t.Fatalf("tasks.jsonl defer_until = (%v, ok=%v), want explicit null", v, ok)
	}
	if lbls, ok := rawObj["labels"].([]any); !ok || len(lbls) != 0 {
		t.Fatalf("tasks.jsonl labels = (%T %v, ok=%v), want explicit []", rawObj["labels"], rawObj["labels"], ok)
	}
	if deps, ok := rawObj["dependencies"].([]any); !ok || len(deps) != 0 {
		t.Fatalf("tasks.jsonl dependencies = (%T %v, ok=%v), want explicit []", rawObj["dependencies"], rawObj["dependencies"], ok)
	}

	out, code := h.runReplay(filepath.Join(outDir, "replay.sh"), "BEADS_ACTOR=replay-actor")
	if code != 0 {
		t.Fatalf("V2 replay.sh exited %d:\n%s", code, out)
	}
	h.assertLegacyMatchesPG(ctx)
}

// ---------------------------------------------------------------------------
// V3: Label removal on BOTH an open task and a closed task (plus clearing all
// labels), verified both with --from-beads baseline and without a baseline.
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_V3_LabelRemovalOpenAndClosed(t *testing.T) {
	for _, withBaseline := range []bool{true, false} {
		name := "without_baseline"
		if withBaseline {
			name = "with_baseline"
		}
		t.Run(name, func(t *testing.T) {
			testCluster.reset(t)
			ctx := context.Background()
			h := newRealBDHarness(t, "leg", "needs_me,paused")

			h.runBD("create", "--id", "leg-open", "--title", "Open labeled", "-p", "2", "-t", "task", "--status", "open")
			h.runBD("label", "add", "leg-open", "keep-open,drop-open")
			h.runBD("create", "--id", "leg-closed", "--title", "Closed labeled", "-p", "2", "-t", "task", "--status", "open")
			h.runBD("label", "add", "leg-closed", "keep-closed,drop-closed")
			h.runBD("close", "leg-closed", "--reason", "pre-cutover close", "--force")
			h.runBD("create", "--id", "leg-clear-lbls", "--title", "Drop all labels", "-p", "2", "-t", "task", "--status", "open")
			h.runBD("label", "add", "leg-clear-lbls", "only-label")

			h.importBaseline(ctx)

			ts := newAppTaskStore(t, "worker-v3")
			if err := ts.SetLabel(ctx, "leg-open", "drop-open", false); err != nil {
				t.Fatalf("remove open label: %v", err)
			}
			if err := ts.SetLabel(ctx, "leg-open", "added-open", true); err != nil {
				t.Fatalf("add open label: %v", err)
			}
			// Removing a label on a closed task does NOT bump tasks.updated_at in PG.
			if err := ts.SetLabel(ctx, "leg-closed", "drop-closed", false); err != nil {
				t.Fatalf("remove closed label: %v", err)
			}
			if err := ts.SetLabel(ctx, "leg-clear-lbls", "only-label", false); err != nil {
				t.Fatalf("remove only label: %v", err)
			}

			outDir := filepath.Join(t.TempDir(), "v3-export")
			opts := importer.ExportOptions{OutDir: outDir}
			if withBaseline {
				opts.FromBeads = h.beadsDir
				opts.BDBin = h.bdBin
			}
			rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, opts)
			if err != nil || !rep.OK {
				t.Fatalf("ExportLegacy V3: err=%v rep=%+v", err, rep)
			}

			// leg-closed is ALREADY closed in legacy, so replay must exit 0 even
			// without QM_REPLAY_APPLY_CLOSES=1.
			out, code := h.runReplay(filepath.Join(outDir, "replay.sh"))
			if code != 0 {
				t.Fatalf("V3 replay.sh exited %d:\n%s", code, out)
			}
			h.assertLegacyMatchesPG(ctx)
		})
	}
}

// ---------------------------------------------------------------------------
// V4: Dependency removal (local, external, closed-task), dependency type change
// (blocks -> related), and reparenting (A -> new PG parent, and converting a
// prior blocks edge into parent-child).
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_V4_DepRemovalTypeChangeAndReparent(t *testing.T) {
	for _, withBaseline := range []bool{true, false} {
		name := "without_baseline"
		if withBaseline {
			name = "with_baseline"
		}
		t.Run(name, func(t *testing.T) {
			testCluster.reset(t)
			ctx := context.Background()
			h := newRealBDHarness(t, "leg", "needs_me,paused")

			h.runBD("create", "--id", "leg-p1", "--title", "Parent 1", "-p", "1", "-t", "epic", "--status", "open")
			h.runBD("create", "--id", "leg-p2", "--title", "Parent 2", "-p", "1", "-t", "epic", "--status", "open")
			h.runBD("create", "--id", "leg-blk1", "--title", "Blocker 1", "-p", "2", "-t", "task", "--status", "open")
			h.runBD("create", "--id", "leg-blk2", "--title", "Blocker 2", "-p", "2", "-t", "task", "--status", "open")
			h.runBD("create", "--id", "leg-child", "--title", "Child task", "-p", "2", "-t", "task", "--status", "open", "--deps", "parent-child:leg-p1")
			h.runBD("dep", "add", "leg-child", "leg-blk1", "--type", "blocks")
			h.runBD("dep", "add", "leg-child", "leg-blk2", "--type", "blocks")
			h.runBD("dep", "add", "leg-child", "external:extproj:cap1", "--type", "blocks")

			h.runBD("create", "--id", "leg-reparent", "--title", "Blocks becomes parent", "-p", "2", "-t", "task", "--status", "open")
			h.runBD("dep", "add", "leg-reparent", "leg-p2", "--type", "blocks")

			h.runBD("create", "--id", "leg-closed-dep", "--title", "Closed task with dep", "-p", "2", "-t", "task", "--status", "open")
			h.runBD("dep", "add", "leg-closed-dep", "leg-blk1", "--type", "blocks")
			h.runBD("close", "leg-closed-dep", "--reason", "closed pre-cutover", "--force")

			h.importBaseline(ctx)

			ts := newAppTaskStore(t, "worker-v4")
			if err := ts.RemoveDep(ctx, "leg-child", "leg-blk1", store.DepBlocks); err != nil {
				t.Fatalf("RemoveDep local: %v", err)
			}
			if err := ts.RemoveDep(ctx, "leg-child", "external:extproj:cap1", store.DepBlocks); err != nil {
				t.Fatalf("RemoveDep external: %v", err)
			}
			// Change leg-child -> leg-blk2 edge type from blocks to related.
			if err := ts.RemoveDep(ctx, "leg-child", "leg-blk2", store.DepBlocks); err != nil {
				t.Fatalf("RemoveDep for retype: %v", err)
			}
			if err := ts.AddDep(ctx, "leg-child", "leg-blk2", store.DepRelated); err != nil {
				t.Fatalf("AddDep related: %v", err)
			}
			// Reparent leg-child from leg-p1 to a brand-new PG parent with a new prefix.
			newParent, err := ts.Create(ctx, store.TaskCreateInput{
				Title:    "New PG parent",
				Priority: 1,
				Type:     "epic",
				IDPrefix: "app",
			})
			if err != nil {
				t.Fatalf("create newParent: %v", err)
			}
			if _, err := ts.Update(ctx, "leg-child", store.TaskUpdateInput{Parent: &newParent.ID}); err != nil {
				t.Fatalf("reparent leg-child: %v", err)
			}
			// Convert leg-reparent -> leg-p2 from blocks to parent-child.
			if err := ts.RemoveDep(ctx, "leg-reparent", "leg-p2", store.DepBlocks); err != nil {
				t.Fatalf("RemoveDep before reparent: %v", err)
			}
			p2 := "leg-p2"
			if _, err := ts.Update(ctx, "leg-reparent", store.TaskUpdateInput{Parent: &p2}); err != nil {
				t.Fatalf("reparent leg-reparent: %v", err)
			}
			// Remove dep on pre-cutover closed task (does NOT bump tasks.updated_at).
			if err := ts.RemoveDep(ctx, "leg-closed-dep", "leg-blk1", store.DepBlocks); err != nil {
				t.Fatalf("RemoveDep on closed task: %v", err)
			}

			outDir := filepath.Join(t.TempDir(), "v4-export")
			opts := importer.ExportOptions{OutDir: outDir}
			if withBaseline {
				opts.FromBeads = h.beadsDir
				opts.BDBin = h.bdBin
			}
			rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, opts)
			if err != nil || !rep.OK {
				t.Fatalf("ExportLegacy V4: err=%v rep=%+v", err, rep)
			}

			out, code := h.runReplay(filepath.Join(outDir, "replay.sh"))
			if code != 0 {
				t.Fatalf("V4 replay.sh exited %d:\n%s", code, out)
			}
			h.assertLegacyMatchesPG(ctx)
		})
	}
}

// ---------------------------------------------------------------------------
// V5: Memory forget tombstones (both explicit baseline tombstones in
// memories.jsonl/manifest.json/replay.sh and runtime memory reconciliation
// without --from-beads).
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_V5_MemoryForgetTombstones(t *testing.T) {
	for _, withBaseline := range []bool{true, false} {
		name := "without_baseline"
		if withBaseline {
			name = "with_baseline"
		}
		t.Run(name, func(t *testing.T) {
			testCluster.reset(t)
			ctx := context.Background()
			h := newRealBDHarness(t, "leg", "needs_me,paused")

			h.runBD("remember", "--key", "mem.keep", "--", "stay unchanged")
			h.runBD("remember", "--key", "mem.update", "--", "old value")
			h.runBD("remember", "--key", "mem.drop", "--", "to be forgotten")
			h.importBaseline(ctx)

			ts := newAppTaskStore(t, "worker-v5")
			if err := ts.RememberMemory(ctx, "mem.update", "new value", "worker-v5"); err != nil {
				t.Fatalf("update memory: %v", err)
			}
			if err := ts.RememberMemory(ctx, "mem.added", "fresh memory", "worker-v5"); err != nil {
				t.Fatalf("add memory: %v", err)
			}
			if err := ts.DeleteMemory(ctx, "mem.drop"); err != nil {
				t.Fatalf("DeleteMemory: %v", err)
			}

			outDir := filepath.Join(t.TempDir(), "v5-export")
			opts := importer.ExportOptions{OutDir: outDir}
			if withBaseline {
				opts.FromBeads = h.beadsDir
				opts.BDBin = h.bdBin
			}
			rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, opts)
			if err != nil || !rep.OK {
				t.Fatalf("ExportLegacy V5: err=%v rep=%+v", err, rep)
			}
			if withBaseline {
				if !slices.Equal(rep.MemoryTombstones, []string{"mem.drop"}) {
					t.Fatalf("MemoryTombstones = %v, want [mem.drop]", rep.MemoryTombstones)
				}
				memRaw, err := os.ReadFile(filepath.Join(outDir, "memories.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				var sawTombstone bool
				for _, line := range strings.Split(strings.TrimSpace(string(memRaw)), "\n") {
					var em importer.ExportedMemory
					if err := json.Unmarshal([]byte(line), &em); err != nil {
						t.Fatalf("unmarshal memories.jsonl line %q: %v", line, err)
					}
					if em.Key == "mem.drop" && em.Deleted {
						sawTombstone = true
					}
				}
				if !sawTombstone {
					t.Fatalf("memories.jsonl missing deleted tombstone for mem.drop:\n%s", string(memRaw))
				}
				replayRaw, _ := os.ReadFile(filepath.Join(outDir, "replay.sh"))
				if !strings.Contains(string(replayRaw), "qm_forget_memory mem.drop") {
					t.Fatalf("replay.sh missing explicit qm_forget_memory for mem.drop:\n%s", string(replayRaw))
				}
			}

			// Run replay.sh twice to confirm memory forget is idempotent.
			for run := 1; run <= 2; run++ {
				out, code := h.runReplay(filepath.Join(outDir, "replay.sh"))
				if code != 0 {
					t.Fatalf("V5 replay.sh run %d exited %d:\n%s", run, code, out)
				}
				h.assertLegacyMatchesPG(ctx)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// V6: Task created+closed in PG (and pre-cutover task closed in PG) fails
// closed by default listing every unapplied close in stderr + manifest.json,
// closes cleanly under QM_REPLAY_APPLY_CLOSES=1, and is idempotent on rerun.
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_V6_ClosedTaskGuardedAndFailClosed(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	h := newRealBDHarness(t, "leg", "needs_me,paused")

	h.runBD("create", "--id", "leg-open-close", "--title", "Opened pre-cutover, closed in PG", "-p", "2", "-t", "task", "--status", "open")
	h.importBaseline(ctx)

	ts := newAppTaskStore(t, "worker-v6")
	createdClosed, err := ts.Create(ctx, store.TaskCreateInput{
		Title:    "Created and closed in PG",
		Priority: 1,
		IDPrefix: "app",
		Labels:   []string{"repo:app"},
	})
	if err != nil {
		t.Fatalf("create task to close: %v", err)
	}
	closeTaskWithProof(t, ctx, createdClosed.ID, "direct_local_operator", "pass", "created and verified in pg")
	closeTaskWithProof(t, ctx, "leg-open-close", "direct_local_operator", "pass", "finished post-cutover")

	outDir := filepath.Join(t.TempDir(), "v6-export")
	rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{
		OutDir:    outDir,
		FromBeads: h.beadsDir,
		BDBin:     h.bdBin,
	})
	if err != nil || !rep.OK {
		t.Fatalf("ExportLegacy V6: err=%v rep=%+v", err, rep)
	}
	if len(rep.ClosedTaskManifest) != 2 {
		t.Fatalf("ClosedTaskManifest = %+v, want 2 entries", rep.ClosedTaskManifest)
	}
	for _, cm := range rep.ClosedTaskManifest {
		if cm.CloseAdmissions != 1 || cm.CloseMode != "direct_local_operator" || cm.VerifierStatus != "pass" || cm.AlreadyClosedInBaseline {
			t.Fatalf("unexpected closed manifest entry: %+v", cm)
		}
	}

	replayRaw, err := os.ReadFile(filepath.Join(outDir, "replay.sh"))
	if err != nil {
		t.Fatal(err)
	}
	replayStr := string(replayRaw)
	if strings.Contains(replayStr, "\nbd close ") || strings.Contains(replayStr, "  bd close ") {
		t.Fatalf("replay.sh must never emit unguarded raw bd close:\n%s", replayStr)
	}

	// 1. Default run without QM_REPLAY_APPLY_CLOSES=1 MUST fail closed (exit 2)
	// and name both unapplied closed task IDs.
	out1, code1 := h.runReplay(filepath.Join(outDir, "replay.sh"))
	if code1 != 2 {
		t.Fatalf("default V6 replay.sh exited %d, want fail-closed exit 2:\n%s", code1, out1)
	}
	if !strings.Contains(out1, "FAIL-CLOSED") ||
		!strings.Contains(out1, createdClosed.ID) ||
		!strings.Contains(out1, "leg-open-close") ||
		!strings.Contains(out1, "closed_task_manifest") {
		t.Fatalf("fail-closed output missing expected task IDs / manifest pointer:\n%s", out1)
	}

	// 2. Guarded run with QM_REPLAY_APPLY_CLOSES=1 closes both tasks cleanly
	// and brings legacy end state into exact parity with PG.
	out2, code2 := h.runReplay(filepath.Join(outDir, "replay.sh"), "QM_REPLAY_APPLY_CLOSES=1")
	if code2 != 0 {
		t.Fatalf("guarded V6 replay.sh exited %d:\n%s", code2, out2)
	}
	h.assertLegacyMatchesPG(ctx)

	// 3. Subsequent rerun WITHOUT QM_REPLAY_APPLY_CLOSES=1 succeeds cleanly
	// because both tasks are already closed in legacy.
	out3, code3 := h.runReplay(filepath.Join(outDir, "replay.sh"))
	if code3 != 0 {
		t.Fatalf("idempotent V6 rerun exited %d:\n%s", code3, out3)
	}
	h.assertLegacyMatchesPG(ctx)
}

// ---------------------------------------------------------------------------
// V7: Running replay.sh twice is strictly idempotent (zero duplicate notes) in
// both delta mode and --all mode, including multiline, leading-dash, quoted,
// and intentionally repeated note bodies — and works with both jq and python3.
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_V7_IdempotentRerunNoDuplicateNotes(t *testing.T) {
	for _, allMode := range []bool{false, true} {
		name := "delta_mode"
		if allMode {
			name = "all_mode"
		}
		t.Run(name, func(t *testing.T) {
			testCluster.reset(t)
			ctx := context.Background()
			h := newRealBDHarness(t, "leg", "needs_me,paused")

			h.runBD("create", "--id", "leg-notes", "--title", "Noted task", "-p", "2", "-t", "task", "--status", "open")
			h.runBD("note", "leg-notes", "--", "pre-cutover note")
			h.runBD("note", "leg-notes", "--", "repeated body")
			h.importBaseline(ctx)

			ts := newAppTaskStore(t, "worker-v7")
			for _, body := range []string{
				"- leading dash note --help",
				`quoted 'single' and "double" note`,
				"multiline note\nline two\nline three",
				"repeated body",
				"repeated body",
			} {
				if _, err := ts.AddNote(ctx, "leg-notes", "worker-v7", body); err != nil {
					t.Fatalf("AddNote(%q): %v", body, err)
				}
			}

			outDir := filepath.Join(t.TempDir(), "v7-export")
			opts := importer.ExportOptions{
				OutDir: outDir,
				All:    allMode,
			}
			if !allMode {
				opts.FromBeads = h.beadsDir
				opts.BDBin = h.bdBin
			}
			rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, opts)
			if err != nil || !rep.OK {
				t.Fatalf("ExportLegacy V7: err=%v rep=%+v", err, rep)
			}

			script := filepath.Join(outDir, "replay.sh")
			// Run 1 & Run 2 with normal PATH (jq or python3).
			for run := 1; run <= 2; run++ {
				out, code := h.runReplay(script)
				if code != 0 {
					t.Fatalf("V7 replay.sh run %d exited %d:\n%s", run, code, out)
				}
				h.assertLegacyMatchesPG(ctx)
			}

			// Run 3 with a PATH that exposes python3 and real bd, hiding jq, to
			// verify the python3 fallback path end-to-end as well.
			if pyPath, err := exec.LookPath("python3"); err == nil {
				noJQBin := t.TempDir()
				_ = os.Symlink(h.bdBin, filepath.Join(noJQBin, "bd"))
				_ = os.Symlink(pyPath, filepath.Join(noJQBin, "python3"))
				if bashPath, err := exec.LookPath("bash"); err == nil {
					_ = os.Symlink(bashPath, filepath.Join(noJQBin, "bash"))
				}
				out3, code3 := h.runReplay(script, "PATH="+noJQBin)
				if code3 != 0 {
					t.Fatalf("V7 replay.sh python3-fallback run exited %d:\n%s", code3, out3)
				}
				h.assertLegacyMatchesPG(ctx)

				// Run 4 with neither jq nor python3 must fail closed.
				noToolBin := t.TempDir()
				_ = os.Symlink(h.bdBin, filepath.Join(noToolBin, "bd"))
				if bashPath, err := exec.LookPath("bash"); err == nil {
					_ = os.Symlink(bashPath, filepath.Join(noToolBin, "bash"))
				}
				out4, code4 := h.runReplay(script, "PATH="+noToolBin)
				if code4 == 0 || !strings.Contains(out4, "FAIL-CLOSED") {
					t.Fatalf("V7 replay.sh without jq/python3 should fail closed, got exit=%d out=%s", code4, out4)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// V8: Note added to a pre-cutover closed task in PG is exported, replayed onto
// the closed legacy task without reopening or failing closed, and stays
// idempotent on rerun.
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_V8_NoteOnClosedTask(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	h := newRealBDHarness(t, "leg", "needs_me,paused")

	h.runBD("create", "--id", "leg-closed-note", "--title", "Closed task gaining note", "-p", "2", "-t", "task", "--status", "open")
	h.runBD("note", "leg-closed-note", "--", "pre-cutover note")
	h.runBD("close", "leg-closed-note", "--reason", "done pre-cutover", "--force")
	h.importBaseline(ctx)

	ts := newAppTaskStore(t, "worker-v8")
	if _, err := ts.AddNote(ctx, "leg-closed-note", "worker-v8", "post-cutover audit note on closed task"); err != nil {
		t.Fatalf("AddNote on closed task: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "v8-export")
	rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{OutDir: outDir})
	if err != nil || !rep.OK || rep.TaskCount != 1 || rep.NoteCount != 1 {
		t.Fatalf("ExportLegacy V8: err=%v rep=%+v", err, rep)
	}

	script := filepath.Join(outDir, "replay.sh")
	for run := 1; run <= 2; run++ {
		out, code := h.runReplay(script)
		if code != 0 {
			t.Fatalf("V8 replay.sh run %d exited %d:\n%s", run, code, out)
		}
		h.assertLegacyMatchesPG(ctx)
	}
}

// ---------------------------------------------------------------------------
// Additional real-bd coverage: custom statuses (needs_me / paused) auto-configured
// safely on legacy .beads, plus reopening a closed task in PG.
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_CustomStatusesAndReopen(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	// Legacy .beads only has needs_me configured (missing paused).
	h := newRealBDHarness(t, "leg", "needs_me")

	h.runBD("create", "--id", "leg-reopen", "--title", "Reopened in PG", "-p", "1", "-t", "task", "--status", "open")
	h.runBD("close", "leg-reopen", "--reason", "closed before reopen", "--force")
	h.importBaseline(ctx)

	authDB := testCluster.openRole(t, postgres.RoleAuthority)
	authTS, err := postgres.NewTaskStore(authDB, postgres.TaskStoreOptions{Actor: "operator"})
	if err != nil {
		t.Fatalf("NewTaskStore authority: %v", err)
	}
	if err := authTS.Reopen(ctx, "leg-reopen", "operator", "needs follow-up"); err != nil {
		t.Fatalf("Reopen: %v", err)
	}

	ts := newAppTaskStore(t, "worker-extra")
	pausedTask, err := ts.Create(ctx, store.TaskCreateInput{
		Title:    "Paused task",
		Priority: 2,
		IDPrefix: "app",
	})
	if err != nil {
		t.Fatalf("create pausedTask: %v", err)
	}
	if err := ts.SetStatus(ctx, pausedTask.ID, store.StatusPaused); err != nil {
		t.Fatalf("SetStatus paused: %v", err)
	}
	needsMeTask, err := ts.Create(ctx, store.TaskCreateInput{
		Title:    "Needs decision task",
		Priority: 1,
		IDPrefix: "app",
	})
	if err != nil {
		t.Fatalf("create needsMeTask: %v", err)
	}
	if err := ts.SetStatus(ctx, needsMeTask.ID, store.StatusNeedsMe); err != nil {
		t.Fatalf("SetStatus needs_me: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "extra-export")
	rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{
		OutDir:    outDir,
		FromBeads: h.beadsDir,
		BDBin:     h.bdBin,
	})
	if err != nil || !rep.OK {
		t.Fatalf("ExportLegacy extra: err=%v rep=%+v", err, rep)
	}

	script := filepath.Join(outDir, "replay.sh")
	for run := 1; run <= 2; run++ {
		out, code := h.runReplay(script)
		if code != 0 {
			t.Fatalf("extra replay.sh run %d exited %d:\n%s", run, code, out)
		}
		h.assertLegacyMatchesPG(ctx)
	}
}

// ---------------------------------------------------------------------------
// Regression 1: Blank-line task_notes rows (from SplitLegacyNotes on
// multi-paragraph or leading-blank legacy notes) replay without aborting
// `bd note` and remain bit-exact on both existing and fresh legacy targets.
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_BlankLineMultiParagraphNotes(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	h := newRealBDHarness(t, "leg", "needs_me,paused")

	h.runBD("create", "--id", "leg-mp", "--title", "Multi-paragraph notes", "-p", "2", "-t", "task", "--status", "open")
	h.runBD("update", "leg-mp", "--force", "--notes=para 1\n\npara 2")
	h.runBD("create", "--id", "leg-lead", "--title", "Leading blank note", "-p", "2", "-t", "task", "--status", "open")
	h.runBD("update", "leg-lead", "--force", "--notes=\nleading blank")
	h.importBaseline(ctx)

	// Confirm SplitLegacyNotes produced blank-line rows in qm_core.task_notes.
	var blankCount int
	if err := testCluster.adminDB.Pool().QueryRow(ctx, `SELECT COUNT(*) FROM qm_core.task_notes WHERE body = ''`).Scan(&blankCount); err != nil {
		t.Fatalf("count blank notes: %v", err)
	}
	if blankCount < 2 {
		t.Fatalf("expected >= 2 blank-line note rows from SplitLegacyNotes, got %d", blankCount)
	}

	ts := newAppTaskStore(t, "worker-blank")
	if _, err := ts.AddNote(ctx, "leg-mp", "worker-blank", "after cutover"); err != nil {
		t.Fatalf("AddNote post-cutover: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "blank-all-export")
	rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{
		OutDir: outDir,
		All:    true,
	})
	if err != nil || !rep.OK {
		t.Fatalf("ExportLegacy --all: err=%v rep=%+v", err, rep)
	}
	script := filepath.Join(outDir, "replay.sh")

	// (a) Replay twice against the existing legacy .beads (pre-existing notes).
	for run := 1; run <= 2; run++ {
		out, code := h.runReplay(script)
		if code != 0 {
			t.Fatalf("existing-target replay run %d exited %d:\n%s", run, code, out)
		}
		h.assertLegacyMatchesPG(ctx)
	}

	// (b) Replay twice against a brand-new empty legacy .beads (exercises
	// blank-line and leading-blank note creation from scratch).
	fresh := newRealBDHarness(t, "leg", "needs_me,paused")
	for run := 1; run <= 2; run++ {
		out, code := fresh.runReplay(script)
		if code != 0 {
			t.Fatalf("fresh-target replay run %d exited %d:\n%s", run, code, out)
		}
		fresh.assertLegacyMatchesPG(ctx)
	}
}

// ---------------------------------------------------------------------------
// Regression 2: A multiline note followed by a single-line note matching one
// of its lines (e.g. "header\ndetail" then "header") is never dropped even
// when there is no store_import_runs row or when the multiline note already
// existed in legacy without replay metadata.
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_MultilineFollowedBySubLineNote(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	h := newRealBDHarness(t, "leg", "needs_me,paused")

	// Pre-populate leg-pre in legacy with "header\ndetail" (no replay metadata).
	h.runBD("create", "--id", "leg-pre", "--title", "Pre-existing multiline", "-p", "2", "-t", "task", "--status", "open")
	h.runBD("note", "leg-pre", "--", "header\ndetail")

	// Seed PG directly (NO store_import_runs row) with:
	//  - app-new: brand-new task with "header\ndetail" then "header"
	//  - leg-pre: existing task with "header\ndetail" then "header"
	if _, err := testCluster.adminDB.Pool().Exec(ctx, `
		DO $$
		BEGIN
			SET LOCAL ROLE qm_authority;
			INSERT INTO qm_core.tasks (id, title, status, priority, issue_type, created_at, updated_at)
			VALUES
				('app-new', 'New multiline+subline', 'open', 2, 'task', now(), now()),
				('leg-pre', 'Pre-existing multiline', 'open', 2, 'task', now(), now());
			INSERT INTO qm_core.task_notes (task_id, seq, actor, body, created_at)
			VALUES
				('app-new', 1, 'worker', E'header\ndetail', now()),
				('app-new', 2, 'worker', 'header', now()),
				('leg-pre', 1, 'worker', E'header\ndetail', now()),
				('leg-pre', 2, 'worker', 'header', now());
		END
		$$;`); err != nil {
		t.Fatalf("seed multiline+subline fixture: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "subline-export")
	rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{
		OutDir: outDir,
		All:    true,
	})
	if err != nil || !rep.OK {
		t.Fatalf("ExportLegacy: err=%v rep=%+v", err, rep)
	}
	script := filepath.Join(outDir, "replay.sh")

	for run := 1; run <= 2; run++ {
		out, code := h.runReplay(script)
		if code != 0 {
			t.Fatalf("multiline+subline replay run %d exited %d:\n%s", run, code, out)
		}
		h.assertLegacyMatchesPG(ctx)
	}
}

// ---------------------------------------------------------------------------
// Regression 3: A pre-cutover closed task reopened and re-closed in PG with a
// new close_reason must fail closed by default, update close_reason cleanly
// under QM_REPLAY_APPLY_CLOSES=1, and stay idempotent on rerun.
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_ReopenAndRecloseUpdatesCloseReason(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	h := newRealBDHarness(t, "leg", "needs_me,paused")

	h.runBD("create", "--id", "leg-reclose", "--title", "Reopened and reclosed", "-p", "1", "-t", "task", "--status", "open")
	h.runBD("close", "leg-reclose", "--reason", "old pre-cutover reason", "--force")
	h.importBaseline(ctx)

	authDB := testCluster.openRole(t, postgres.RoleAuthority)
	authTS, err := postgres.NewTaskStore(authDB, postgres.TaskStoreOptions{Actor: "operator"})
	if err != nil {
		t.Fatalf("NewTaskStore authority: %v", err)
	}
	if err := authTS.Reopen(ctx, "leg-reclose", "operator", "reopened for rework"); err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	closeTaskWithProof(t, ctx, "leg-reclose", "direct_local_operator", "pass", "new post-cutover reason")

	outDir := filepath.Join(t.TempDir(), "reclose-export")
	rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{
		OutDir:    outDir,
		FromBeads: h.beadsDir,
		BDBin:     h.bdBin,
	})
	if err != nil || !rep.OK {
		t.Fatalf("ExportLegacy: err=%v rep=%+v", err, rep)
	}
	if len(rep.ClosedTaskManifest) != 1 || rep.ClosedTaskManifest[0].AlreadyClosedInBaseline {
		t.Fatalf("ClosedTaskManifest = %+v, want 1 entry with AlreadyClosedInBaseline=false", rep.ClosedTaskManifest)
	}

	script := filepath.Join(outDir, "replay.sh")
	// 1. Default run must fail closed (exit 2) because legacy still has stale close_reason.
	out1, code1 := h.runReplay(script)
	if code1 != 2 || !strings.Contains(out1, "leg-reclose") || !strings.Contains(out1, "old pre-cutover reason") {
		t.Fatalf("default reclose replay exited %d, want fail-closed exit 2 naming leg-reclose and stale reason:\n%s", code1, out1)
	}

	// 2. Guarded run reopens and re-closes so legacy adopts the new close_reason.
	out2, code2 := h.runReplay(script, "QM_REPLAY_APPLY_CLOSES=1")
	if code2 != 0 {
		t.Fatalf("guarded reclose replay exited %d:\n%s", code2, out2)
	}
	h.assertLegacyMatchesPG(ctx)

	// 3. Subsequent rerun without QM_REPLAY_APPLY_CLOSES=1 succeeds idempotently.
	out3, code3 := h.runReplay(script)
	if code3 != 0 {
		t.Fatalf("idempotent reclose rerun exited %d:\n%s", code3, out3)
	}
	h.assertLegacyMatchesPG(ctx)
}

// ---------------------------------------------------------------------------
// Regression 4: Explicit --since without --from-beads still catches closed-task
// label and dependency removals even when post-cutover additions occurred
// before --since.
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_SinceFlagWithClosedTaskLabelAndDepRemoval(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	h := newRealBDHarness(t, "leg", "needs_me,paused")

	h.runBD("create", "--id", "leg-open", "--title", "Open task", "-p", "2", "-t", "task", "--status", "open")
	h.runBD("label", "add", "leg-open", "base-open")
	h.runBD("create", "--id", "leg-closed-lbl", "--title", "Closed labeled", "-p", "2", "-t", "task", "--status", "open")
	h.runBD("label", "add", "leg-closed-lbl", "keep-lbl,drop-lbl")
	h.runBD("close", "leg-closed-lbl", "--reason", "done", "--force")
	h.runBD("create", "--id", "leg-closed-dep", "--title", "Closed dep", "-p", "2", "-t", "task", "--status", "open")
	h.runBD("dep", "add", "leg-closed-dep", "leg-open", "--type", "blocks")
	h.runBD("close", "leg-closed-dep", "--reason", "done", "--force")
	h.importBaseline(ctx)

	// Post-cutover additions before --since inflate total label/dep counts above baseline.
	ts := newAppTaskStore(t, "worker-since")
	for _, lbl := range []string{"post-a", "post-b", "post-c"} {
		if err := ts.SetLabel(ctx, "leg-open", lbl, true); err != nil {
			t.Fatalf("SetLabel %s: %v", lbl, err)
		}
	}
	tExtra, err := ts.Create(ctx, store.TaskCreateInput{
		Title:     "Post-cutover task adding deps",
		Priority:  2,
		IDPrefix:  "app",
		BlockedBy: []string{"leg-open", "leg-closed-lbl"},
	})
	if err != nil {
		t.Fatalf("Create extra dep task: %v", err)
	}
	_ = tExtra

	// Remove label and dep from pre-cutover closed tasks (tasks.updated_at unchanged).
	if err := ts.SetLabel(ctx, "leg-closed-lbl", "drop-lbl", false); err != nil {
		t.Fatalf("remove closed label: %v", err)
	}
	if err := ts.RemoveDep(ctx, "leg-closed-dep", "leg-open", store.DepBlocks); err != nil {
		t.Fatalf("remove closed dep: %v", err)
	}

	time.Sleep(15 * time.Millisecond)
	sinceAfterAdds := time.Now().UTC()

	outDir := filepath.Join(t.TempDir(), "since-export")
	rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{
		OutDir: outDir,
		Since:  sinceAfterAdds,
	})
	if err != nil || !rep.OK {
		t.Fatalf("ExportLegacy --since: err=%v rep=%+v", err, rep)
	}
	if rep.TaskCount < 2 {
		t.Fatalf("ExportLegacy --since TaskCount = %d, want >= 2 (closed tasks with pre-import removals must not be masked by post-import additions)", rep.TaskCount)
	}

	out, code := h.runReplay(filepath.Join(outDir, "replay.sh"))
	if code != 0 {
		t.Fatalf("since replay.sh exited %d:\n%s", code, out)
	}
	gotTasks, _ := h.loadComparableLegacyState(ctx)
	if !slices.Equal(gotTasks["leg-closed-lbl"].Labels, []string{"keep-lbl"}) {
		t.Fatalf("leg-closed-lbl labels = %v, want [keep-lbl]", gotTasks["leg-closed-lbl"].Labels)
	}
	if len(gotTasks["leg-closed-dep"].Deps) != 0 {
		t.Fatalf("leg-closed-dep deps = %v, want empty", gotTasks["leg-closed-dep"].Deps)
	}
}

// ---------------------------------------------------------------------------
// Regression 5: Leading-dash labels (e.g. "-urgent", "--help") and leading-dash
// task fields replay cleanly on both create and update paths.
// ---------------------------------------------------------------------------

func TestExportLegacyRealBD_LeadingDashLabelsAndFields(t *testing.T) {
	testCluster.reset(t)
	ctx := context.Background()
	h := newRealBDHarness(t, "leg", "needs_me,paused")

	h.runBD("create", "--id", "leg-existing", "--title", "Existing task", "-p", "2", "-t", "task", "--status", "open")
	h.importBaseline(ctx)

	ts := newAppTaskStore(t, "worker-dash")
	if _, err := ts.Create(ctx, store.TaskCreateInput{
		Title:              "--help",
		Description:        "-d",
		Design:             "--design",
		AcceptanceCriteria: "-t",
		Priority:           1,
		IDPrefix:           "app",
		Labels:             []string{"-urgent", "--help", "-p"},
	}); err != nil {
		t.Fatalf("create leading-dash task: %v", err)
	}
	dashTitle := "-p"
	dashDesc := "--force"
	dashAssignee := "-a"
	if _, err := ts.Update(ctx, "leg-existing", store.TaskUpdateInput{
		Title:       &dashTitle,
		Description: &dashDesc,
		Assignee:    &dashAssignee,
	}); err != nil {
		t.Fatalf("update existing with dash fields: %v", err)
	}
	for _, lbl := range []string{"-urgent", "--weird"} {
		if err := ts.SetLabel(ctx, "leg-existing", lbl, true); err != nil {
			t.Fatalf("SetLabel %s: %v", lbl, err)
		}
	}

	outDir := filepath.Join(t.TempDir(), "dash-export")
	rep, err := importer.ExportLegacy(ctx, testCluster.adminDB, importer.ExportOptions{
		OutDir:    outDir,
		FromBeads: h.beadsDir,
		BDBin:     h.bdBin,
	})
	if err != nil || !rep.OK {
		t.Fatalf("ExportLegacy dash: err=%v rep=%+v", err, rep)
	}

	script := filepath.Join(outDir, "replay.sh")
	for run := 1; run <= 2; run++ {
		out, code := h.runReplay(script)
		if code != 0 {
			t.Fatalf("dash replay.sh run %d exited %d:\n%s", run, code, out)
		}
		h.assertLegacyMatchesPG(ctx)
	}
}
