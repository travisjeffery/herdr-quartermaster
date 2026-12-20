package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// `quartermaster task` and `quartermaster memory` read and write tasks and
// memories through store.TaskStore against the PostgreSQL store (connecting as
// the qm_worker role). Closing a task runs the same checks as
// `quartermaster close`.

const (
	storeBackendEnv    = "QUARTERMASTER_STORE"
	storeBackendLegacy = "legacy" // retired backend name; rejected fail-closed
	storeBackendPG     = "postgres"
)

func init() {
	registerCommand(registeredCommand{
		Name:  "task",
		Usage: "list|ready|search|show|children|create|update|claim|unclaim|reopen|status|note|label|dep|prime ...   tasks in the configured store (quartermaster task help)",
		Run:   func(env commandEnv, args []string) error { return taskCmd(liveTaskEnv(env), args) },
	})
}

// storeBackend is the runtime store backend resolved from QUARTERMASTER_STORE
// (highest precedence), QUARTERMASTER_STORE_BUNDLE, or [store] backend in
// config.toml: "postgres" when configured, or "" when [store] is omitted.
// Retired legacy Dolt/MySQL backend names fail closed.
func storeBackend(getenv func(string) string) (string, error) {
	backend, _, _, err := runtimeStoreResolution(getenv)
	return backend, err
}

// taskEnv is what the task and memory commands run with.
type taskEnv struct {
	Cfg     Config
	Ctx     context.Context
	Getenv  func(string) string
	Stdout  io.Writer
	Stderr  io.Writer
	Backend func() (string, error)
	// Open returns the task store for backend and a func releasing it.
	Open func(ctx context.Context, backend, actor string) (store.TaskStore, func(), error)
	// User is the OS user name, the last actor fallback.
	User func() (string, error)
	// CloseTask closes a task through the same checks as `quartermaster
	// close` (gates, verifier in strict mode, notes).
	CloseTask func(id, reason, by string, out io.Writer) error
	// Journal and ReadJournal record and read back what prime offered a
	// worker and what it fetched. Only the live environment sets them, so a
	// test harness doesn't reach for a store it never opened, and a prime
	// without them still primes.
	Journal     func(journalRecord) error
	ReadJournal func(time.Time) ([]journalRecord, error)
	// Now is the clock the journal records carry.
	Now func() time.Time
}

func liveTaskEnv(env commandEnv) taskEnv {
	getenv := env.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := env.Cfg
	return taskEnv{
		Cfg:     cfg,
		Ctx:     context.Background(),
		Getenv:  getenv,
		Stdout:  env.Stdout,
		Stderr:  env.Stderr,
		Backend: func() (string, error) { return resolveTaskStoreBackend(cfg, getenv) },
		Open: func(ctx context.Context, backend, actor string) (store.TaskStore, func(), error) {
			return openTaskStore(ctx, cfg, getenv, backend, actor)
		},
		User:        defaultStoreCurrentUser,
		Journal:     appendJournal,
		ReadJournal: readJournal,
		Now:         time.Now,
	}
}

func (e taskEnv) withDefaults() taskEnv {
	if e.Ctx == nil {
		e.Ctx = context.Background()
	}
	if e.CloseTask == nil {
		cfg := e.Cfg
		e.CloseTask = func(id, reason, by string, out io.Writer) error {
			return closeTask(cfg, liveCloseEnv(cfg), id, reason, by, out)
		}
	}
	if e.Getenv == nil {
		e.Getenv = os.Getenv
	}
	if e.Stdout == nil {
		e.Stdout = os.Stdout
	}
	if e.Stderr == nil {
		e.Stderr = os.Stderr
	}
	if e.Backend == nil {
		cfg, getenv := e.Cfg, e.Getenv
		e.Backend = func() (string, error) {
			if cfg.Store.Backend != "" {
				return resolveTaskStoreBackend(cfg, getenv)
			}
			if _, err := storeBackend(getenv); err != nil {
				return "", err
			}
			return resolveTaskStoreBackend(cfg, getenv)
		}
	}
	if e.Open == nil {
		cfg, getenv := e.Cfg, e.Getenv
		e.Open = func(ctx context.Context, backend, actor string) (store.TaskStore, func(), error) {
			return openTaskStore(ctx, cfg, getenv, backend, actor)
		}
	}
	if e.User == nil {
		e.User = defaultStoreCurrentUser
	}
	return e
}

// actor is who writes: an explicit --actor, else QUARTERMASTER_ACTOR, else
// the OS user.
func (e taskEnv) actor(explicit string) string {
	if a := strings.TrimSpace(explicit); a != "" {
		return a
	}
	if a := actorEnvValue(e.Getenv); a != "" {
		return a
	}
	if u, err := e.User(); err == nil {
		return u
	}
	return ""
}

// openTaskStore opens the PostgreSQL TaskStore. When QUARTERMASTER_STORE_BUNDLE
// is set, it connects over TLS 1.3 as qm_worker using the host's mTLS bundle
// via remoteWorkerStoreConfig; otherwise it connects to the local dedicated
// cluster `quartermaster store init` made over its Unix socket as qm_worker
// with the cluster's installation marker enforced. Retired legacy backends fail
// closed.
func openTaskStore(ctx context.Context, cfg Config, getenv func(string) string, backend, actor string) (store.TaskStore, func(), error) {
	if isRetiredStoreBackend(backend) {
		return nil, nil, retiredStoreBackendErr("store backend", backend)
	}
	if backend != storeBackendPG {
		return nil, nil, fmt.Errorf("%w: unknown store backend %q (want %q)", store.ErrInvalidInput, backend, storeBackendPG)
	}
	bundleDir, err := remoteStoreBundleDir(getenv)
	if err != nil {
		return nil, nil, err
	}
	var db *postgres.DB
	if bundleDir != "" {
		db, _, err = openRemoteWorkerBundleDB(ctx, bundleDir)
	} else {
		paths, meta, perr := resolveConfiguredStorePaths(cfg.Store, getenv)
		if perr != nil {
			return nil, nil, perr
		}
		db, err = postgres.Open(ctx, postgres.Config{
			SocketDir:              paths.SocketDir,
			Port:                   paths.Port,
			Database:               paths.Database,
			Role:                   postgres.RoleWorker,
			ExpectedInstallationID: meta.InstallationID,
			ExpectedPGData:         meta.PGData,
			ApplicationName:        "quartermaster-task",
			MaxConns:               4,
		})
	}
	if err != nil {
		return nil, nil, err
	}
	ts, err := postgres.NewTaskStore(db, postgres.TaskStoreOptions{
		Actor:          actor,
		DefaultRepoKey: defaultRepoKey(cfg),
	})
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return ts, db.Close, nil
}

// defaultRepoKey is the [repos] key naming the primary repo, "" when none
// (or more than one) does. It never derives a key from a path basename.
func defaultRepoKey(cfg Config) string {
	if cfg.Repo == "" {
		return ""
	}
	want := filepath.Clean(cfg.Repo)
	var match string
	for name, path := range cfg.Repos {
		if filepath.Clean(path) == want {
			if match != "" {
				return ""
			}
			match = name
		}
	}
	return match
}

// ---------------------------------------------------------------------------
// Argument parsing
// ---------------------------------------------------------------------------

// flagSpec maps every accepted flag spelling to its canonical name; value
// reports whether the canonical flag takes a value.
type flagSpec struct {
	names map[string]string
	value map[string]bool
}

func newFlagSpec() *flagSpec {
	return &flagSpec{names: map[string]string{}, value: map[string]bool{}}
}

// flag registers canonical with its spellings ("--status", "-s").
func (s *flagSpec) flag(canonical string, takesValue bool, spellings ...string) *flagSpec {
	s.value[canonical] = takesValue
	for _, sp := range spellings {
		s.names[sp] = canonical
	}
	return s
}

type cliArgs struct {
	pos   []string
	vals  map[string][]string
	bools map[string]bool
}

func (a cliArgs) has(name string) bool { return a.bools[name] || len(a.vals[name]) > 0 }

// str is the last value given for name.
func (a cliArgs) str(name string) (string, bool) {
	v := a.vals[name]
	if len(v) == 0 {
		return "", false
	}
	return v[len(v)-1], true
}

// list is every comma-separated value given for name.
func (a cliArgs) list(name string) []string {
	var out []string
	for _, v := range a.vals[name] {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// parseCLIArgs parses interspersed flags and positionals; "--" ends flags.
func parseCLIArgs(args []string, spec *flagSpec) (cliArgs, error) {
	out := cliArgs{vals: map[string][]string{}, bools: map[string]bool{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out.pos = append(out.pos, args[i+1:]...)
			break
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			out.pos = append(out.pos, a)
			continue
		}
		name, val, hasVal := strings.Cut(a, "=")
		canonical, ok := spec.names[name]
		if !ok {
			return cliArgs{}, fmt.Errorf("unknown flag %s", name)
		}
		if !spec.value[canonical] {
			if hasVal {
				b, err := strconv.ParseBool(val)
				if err != nil {
					return cliArgs{}, fmt.Errorf("flag %s takes no value", name)
				}
				out.bools[canonical] = b
				continue
			}
			out.bools[canonical] = true
			continue
		}
		if !hasVal {
			if i+1 >= len(args) {
				return cliArgs{}, fmt.Errorf("flag %s needs a value", name)
			}
			i++
			val = args[i]
		}
		out.vals[canonical] = append(out.vals[canonical], val)
	}
	return out, nil
}

func parsePriority(raw string) (int, error) {
	s := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(raw), "P"), "p")
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 4 {
		return 0, fmt.Errorf("%w: priority %q (want 0-4 or P0-P4)", store.ErrInvalidInput, raw)
	}
	return n, nil
}

// isTaskStoreInvocation reports whether argv invokes `task` or `memory`,
// both of which operate against the Postgres store without a configured
// primary repo.
func isTaskStoreInvocation(cfg Config, args []string, getenv func(string) string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "task", "memory":
		return true
	default:
		return false
	}
}

func parseTimeFlag(what, raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("%w: %s %q (want RFC3339 or YYYY-MM-DD)", store.ErrInvalidInput, what, raw)
}

func parseDeferTime(raw string) (time.Time, error) {
	return parseTimeFlag("defer time", raw)
}

// ---------------------------------------------------------------------------
// The task verbs
// ---------------------------------------------------------------------------

// taskRun is one invocation's context.
type taskRun struct {
	ctx      context.Context
	ts       store.TaskStore
	out      io.Writer
	json     bool
	view     taskView
	actor    string
	cfg      Config
	readonly bool
	// closeTask is taskEnv.CloseTask.
	closeTask   func(id, reason, by string, out io.Writer) error
	journal     func(journalRecord) error
	readJournal func(time.Time) ([]journalRecord, error)
	now         func() time.Time
	getenv      func(string) string
}

func (r taskRun) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// record journals best effort. A worker whose prime can't reach the journal
// still needs its prime, and a lost offer record costs the report one task
// rather than costing the worker its session.
func (r taskRun) record(rec journalRecord) {
	if r.journal != nil {
		_ = r.journal(rec)
	}
}

func taskFromStore(t store.Task) Task {
	deps := make([]Dependency, 0, len(t.Dependencies))
	for _, d := range t.Dependencies {
		deps = append(deps, Dependency{DependsOn: d.DependsOn, Type: d.Type})
	}
	return Task{
		ID: t.ID, Title: t.Title, Notes: t.Notes, Description: t.Description,
		CreatedAt: t.CreatedAt, Status: t.Status, Priority: t.Priority, Type: t.Type,
		Assignee: t.Assignee, Labels: t.Labels, Parent: t.Parent, UpdatedAt: t.UpdatedAt,
		ClosedAt: t.ClosedAt, CloseReason: t.CloseReason, Dependencies: deps,
		DeferUntil: t.DeferUntil,
	}
}

func (r taskRun) writeJSON(v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(r.out, "%s\n", data)
	return err
}

// emitTasks writes tasks as a JSON array or one summary line each.
func (r taskRun) emitTasks(tasks []store.Task) error {
	if r.json {
		if tasks == nil {
			tasks = []store.Task{}
		}
		return r.writeJSON(tasks)
	}
	if len(tasks) == 0 {
		_, err := fmt.Fprintln(r.out, "No tasks found.")
		return err
	}
	for _, t := range tasks {
		line := fmt.Sprintf("%s [P%d] [%s] %s", t.ID, t.Priority, t.Status, t.Title)
		if t.Assignee != "" {
			line += " (" + t.Assignee + ")"
		}
		if r.view == viewPlain {
			// The id stays whole here: a list is where the operator picks one
			// to paste into the next command. The agent kind that happened to
			// claim it isn't state, so it goes.
			line = fmt.Sprintf("%s · P%d %s · %s", t.ID, t.Priority, statusWords(t.Status), t.Title)
			if words := rowLabelWords(t.Labels); len(words) > 0 {
				line += " (" + strings.Join(words, ", ") + ")"
			}
		}
		if _, err := fmt.Fprintln(r.out, line); err != nil {
			return err
		}
	}
	return nil
}

// emitTask writes one task: a JSON object, or the show rendering.
func (r taskRun) emitTask(t store.Task, verb string) error {
	if r.json {
		return r.writeJSON(t)
	}
	switch verb {
	case "create":
		_, err := fmt.Fprintf(r.out, "✓ Created issue: %s\n", t.ID)
		return err
	case "update":
		_, err := fmt.Fprintf(r.out, "✓ Updated issue: %s\n", t.ID)
		return err
	}
	if r.view == viewPlain {
		var sources []noteSource
		if notes, err := r.ts.ListNotes(r.ctx, t.ID); err == nil {
			for _, n := range notes {
				sources = append(sources, noteSource{Body: n.Body, At: n.CreatedAt, Actor: n.Actor})
			}
		}
		_, err := io.WriteString(r.out, formatTaskPlain(taskFromStore(t), sources, loadBacklogNotices(), r.clock(), "quartermaster task show "+t.ID+" --full"))
		return err
	}
	_, err := io.WriteString(r.out, formatTaskShow(taskFromStore(t)))
	return err
}

func (r taskRun) ok(format string, args ...any) error {
	if r.json {
		return r.writeJSON(map[string]any{"ok": true, "message": fmt.Sprintf(format, args...)})
	}
	_, err := fmt.Fprintf(r.out, "✓ "+format+"\n", args...)
	return err
}

func (r taskRun) writable() error {
	if r.readonly {
		return fmt.Errorf("%w: refusing a write under --readonly", store.ErrReadOnly)
	}
	return nil
}

// closeRefusal is the error for a close that can't go through the close
// checks (no close path wired, as in read-only helpers).
func closeRefusal(via string) error {
	return fmt.Errorf("%w: %s refused; close tasks through `quartermaster close <id> --by <you> --reason \"<what shipped and how verified>\"`", store.ErrCloseRequiresAuthority, via)
}

// closeThroughGates closes id through the same checks as `quartermaster
// close`, with the run's actor as the closer.
func (r taskRun) closeThroughGates(id, reason, via string) error {
	if err := r.writable(); err != nil {
		return err
	}
	if r.closeTask == nil {
		return closeRefusal(via)
	}
	if strings.TrimSpace(reason) == "" {
		reason = "closed via " + via
	}
	if err := r.closeTask(id, reason, r.actor, r.out); err != nil {
		return err
	}
	return nil
}

func (r taskRun) closeCmd(a cliArgs, via string) error {
	if len(a.pos) != 1 {
		return errors.New("usage: close <id> [--reason R]")
	}
	reason, _ := a.str("reason")
	return r.closeThroughGates(a.pos[0], reason, via)
}

func explainClose(err error) error {
	if errors.Is(err, store.ErrCloseRequiresAuthority) && !strings.Contains(err.Error(), "quartermaster close") {
		return fmt.Errorf("%w (use `quartermaster close <id> --by <you> --reason ...`)", err)
	}
	return err
}

func filterSpec() *flagSpec {
	return newFlagSpec().
		flag("status", true, "--status", "-s").
		flag("all", false, "--all").
		flag("label", true, "--label", "-l", "--labels").
		flag("assignee", true, "--assignee", "-a").
		flag("parent", true, "--parent").
		flag("closed-after", true, "--closed-after").
		flag("brief", false, "--brief").
		flag("limit", true, "--limit", "-n")
}

func filterFrom(a cliArgs) (store.TaskFilter, error) {
	f := store.TaskFilter{
		Labels:        a.list("label"),
		IncludeClosed: a.bools["all"],
		Brief:         a.bools["brief"],
	}
	var (
		statuses []string
		sawAll   bool
	)
	for _, st := range a.list("status") {
		if st == "all" {
			sawAll = true
			continue
		}
		if !store.IsValidTaskStatus(st) {
			return f, fmt.Errorf("%w: invalid task status %q", store.ErrInvalidInput, st)
		}
		if !slices.Contains(statuses, st) {
			statuses = append(statuses, st)
		}
	}
	if sawAll {
		f.Statuses, f.IncludeClosed = nil, true
	} else {
		f.Statuses = statuses
	}
	f.Assignee, _ = a.str("assignee")
	f.ParentID, _ = a.str("parent")
	if v, ok := a.str("closed-after"); ok {
		t, err := parseTimeFlag("closed-after time", v)
		if err != nil {
			return f, err
		}
		f.ClosedAfter = t
	}
	if v, ok := a.str("limit"); ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return f, fmt.Errorf("%w: --limit %q", store.ErrInvalidInput, v)
		}
		f.Limit = n
	}
	return f, nil
}

func (r taskRun) show(a cliArgs) error {
	if len(a.pos) == 0 {
		return errors.New("usage: show <id>...")
	}
	var tasks []store.Task
	for _, id := range a.pos {
		t, err := r.ts.Get(r.ctx, id)
		if err != nil {
			return err
		}
		tasks = append(tasks, t)
	}
	if r.json {
		return r.emitTasks(tasks)
	}
	for i, t := range tasks {
		if i > 0 {
			fmt.Fprintln(r.out)
		}
		if err := r.emitTask(t, "show"); err != nil {
			return err
		}
	}
	return nil
}

func (r taskRun) list(a cliArgs, query string) error {
	f, err := filterFrom(a)
	if err != nil {
		return err
	}
	var tasks []store.Task
	if strings.TrimSpace(query) != "" {
		tasks, err = r.ts.Search(r.ctx, query, f)
	} else {
		tasks, err = r.ts.List(r.ctx, f)
	}
	if err != nil {
		return err
	}
	return r.emitTasks(tasks)
}

func (r taskRun) count(a cliArgs) error {
	f, err := filterFrom(a)
	if err != nil {
		return err
	}
	f.Brief = true
	tasks, err := r.ts.List(r.ctx, f)
	if err != nil {
		return err
	}
	if r.json {
		return r.writeJSON(map[string]int{"count": len(tasks)})
	}
	_, err = fmt.Fprintln(r.out, len(tasks))
	return err
}

func (r taskRun) ready(a cliArgs) error {
	limit := 0
	if v, ok := a.str("limit"); ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("%w: --limit %q", store.ErrInvalidInput, v)
		}
		limit = n
	}
	tasks, err := r.ts.Ready(r.ctx, limit)
	if err != nil {
		return err
	}
	return r.emitTasks(tasks)
}

// blocked lists tasks matching the filter that have a blocks edge to a
// non-closed task. Without --status or --all, only non-closed tasks are
// considered; --limit caps the blocked results after filtering.
func (r taskRun) blocked(a cliArgs) error {
	f, err := filterFrom(a)
	if err != nil {
		return err
	}
	limit := f.Limit
	f.Limit = 0
	var candidates, open []store.Task
	if len(f.Statuses) == 0 && !f.IncludeClosed && len(f.Labels) == 0 &&
		f.Assignee == "" && f.ParentID == "" && f.ClosedAfter.IsZero() && !f.Brief {
		open, err = r.ts.NonClosed(r.ctx)
		if err != nil {
			return err
		}
		candidates = open
	} else {
		candidates, err = r.ts.List(r.ctx, f)
		if err != nil {
			return err
		}
		if len(candidates) == 0 {
			return r.emitTasks(nil)
		}
		open, err = r.ts.NonClosed(r.ctx)
		if err != nil {
			return err
		}
	}
	live := make(map[string]bool, len(open))
	for _, t := range open {
		live[t.ID] = true
	}
	var out []store.Task
	for _, t := range candidates {
		for _, d := range t.Dependencies {
			if d.Type == store.DepBlocks && !d.IsExternal && live[d.DependsOn] {
				out = append(out, t)
				break
			}
		}
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return r.emitTasks(out)
}

func (r taskRun) children(a cliArgs) error {
	if len(a.pos) != 1 {
		return errors.New("usage: children <id>")
	}
	tasks, err := r.ts.ListChildren(r.ctx, a.pos[0])
	if err != nil {
		return err
	}
	return r.emitTasks(tasks)
}

func createSpec() *flagSpec {
	return newFlagSpec().
		flag("title", true, "--title").
		flag("type", true, "--type", "-t").
		flag("priority", true, "--priority", "-p").
		flag("description", true, "--description", "-d", "--desc").
		flag("design", true, "--design").
		flag("acceptance", true, "--acceptance").
		flag("parent", true, "--parent").
		flag("assignee", true, "--assignee", "-a").
		flag("label", true, "--labels", "-l", "--label").
		flag("deps", true, "--deps").
		flag("defer", true, "--defer").
		flag("repo", true, "--repo").
		flag("prefix", true, "--prefix", "--id-prefix").
		flag("id", true, "--id")
}

// create builds a TaskCreateInput: --repo adds repo:<key>; the ID prefix is
// --prefix, else the repo key, else the [repos] key of the primary repo, else
// the store's fallback.
func (r taskRun) create(a cliArgs) error {
	if err := r.writable(); err != nil {
		return err
	}
	title, _ := a.str("title")
	if title == "" {
		title = strings.Join(a.pos, " ")
	} else if len(a.pos) > 0 {
		return errors.New("create: give the title once (positional or --title)")
	}
	in := store.TaskCreateInput{Title: title, Priority: store.DefaultTaskPriority, Labels: a.list("label")}
	in.Type, _ = a.str("type")
	if v, ok := a.str("priority"); ok {
		p, err := parsePriority(v)
		if err != nil {
			return err
		}
		in.Priority = p
	}
	in.ID, _ = a.str("id")
	in.Description, _ = a.str("description")
	in.Design, _ = a.str("design")
	in.AcceptanceCriteria, _ = a.str("acceptance")
	in.Parent, _ = a.str("parent")
	in.Assignee, _ = a.str("assignee")
	if v, ok := a.str("defer"); ok && strings.TrimSpace(v) != "" {
		t, err := parseDeferTime(v)
		if err != nil {
			return err
		}
		in.DeferUntil = &t
	}
	for _, d := range a.list("deps") {
		kind, target, found := strings.Cut(d, ":")
		switch {
		case !found:
			in.BlockedBy = append(in.BlockedBy, d)
		case kind == "blocked-by" || kind == "blocks-on":
			in.BlockedBy = append(in.BlockedBy, target)
		case kind == "external":
			in.BlockedBy = append(in.BlockedBy, d)
		default:
			return fmt.Errorf("%w: --deps %q (want <id> or blocked-by:<id>)", store.ErrInvalidInput, d)
		}
	}
	if repo, ok := a.str("repo"); ok {
		repo = strings.TrimSpace(repo)
		if repo == "" {
			return fmt.Errorf("%w: --repo needs a [repos] key", store.ErrInvalidInput)
		}
		if len(r.cfg.Repos) > 0 {
			if _, known := r.cfg.Repos[repo]; !known {
				return fmt.Errorf("%w: --repo %q is not a configured [repos] key", store.ErrInvalidInput, repo)
			}
		}
		if existing := postgres.RepoKeyFromLabels(in.Labels); existing != "" && existing != repo {
			return fmt.Errorf("%w: --repo %q conflicts with label repo:%s", store.ErrInvalidInput, repo, existing)
		}
		if !slices.Contains(in.Labels, repoLabel+repo) {
			in.Labels = append(in.Labels, repoLabel+repo)
		}
	}
	explicitPrefix, _ := a.str("prefix")
	in.IDPrefix = r.cfg.resolveTaskIDPrefix(explicitPrefix, postgres.RepoKeyFromLabels(in.Labels))
	t, err := r.ts.Create(r.ctx, in)
	if err != nil {
		return err
	}
	return r.emitTask(t, "create")
}

func updateSpec() *flagSpec {
	return newFlagSpec().
		flag("claim", false, "--claim").
		flag("status", true, "--status", "-s").
		flag("title", true, "--title").
		flag("description", true, "--description", "-d", "--desc").
		flag("design", true, "--design").
		flag("acceptance", true, "--acceptance").
		flag("priority", true, "--priority", "-p").
		flag("type", true, "--type", "-t").
		flag("assignee", true, "--assignee", "-a").
		flag("parent", true, "--parent").
		flag("defer", true, "--defer").
		flag("add-label", true, "--add-label").
		flag("remove-label", true, "--remove-label").
		flag("append-notes", true, "--append-notes")
}

func (r taskRun) update(a cliArgs) error {
	if err := r.writable(); err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return errors.New("usage: update <id> [--claim] [--status S] [--title T] [-d D] [-p N] [-t TYPE] [--assignee A] [--parent P] [--defer T] [--add-label L] [--remove-label L] [--append-notes N]")
	}
	id := strings.TrimSpace(a.pos[0])
	if !store.ValidTaskID(id) {
		return fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, a.pos[0])
	}
	var in store.TaskUpdateInput
	str := func(name string) *string {
		if v, ok := a.str(name); ok {
			return &v
		}
		return nil
	}
	in.Status, in.Title, in.Description = str("status"), str("title"), str("description")
	in.Design, in.AcceptanceCriteria, in.Type = str("design"), str("acceptance"), str("type")
	in.Assignee, in.Parent = str("assignee"), str("parent")
	closing := false
	if in.Status != nil {
		st := strings.TrimSpace(*in.Status)
		switch {
		case st == store.StatusClosed:
			// Apply any other edits, then close through the close checks.
			in.Status, closing = nil, true
		case !store.IsValidTaskStatus(st):
			return fmt.Errorf("%w: invalid task status %q", store.ErrInvalidInput, st)
		default:
			in.Status = &st
		}
	}
	if in.Title != nil && strings.TrimSpace(*in.Title) == "" {
		return fmt.Errorf("%w: task title cannot be empty", store.ErrInvalidInput)
	}
	if in.Type != nil && strings.TrimSpace(*in.Type) == "" {
		return fmt.Errorf("%w: issue type cannot be empty", store.ErrInvalidInput)
	}
	if in.Parent != nil {
		p := strings.TrimSpace(*in.Parent)
		if p == id {
			return fmt.Errorf("%w: task %s cannot be its own parent", store.ErrInvalidInput, id)
		}
		if p != "" && !store.ValidTaskID(p) {
			return fmt.Errorf("%w: invalid parent task id %q", store.ErrInvalidInput, p)
		}
		in.Parent = &p
	}
	if v, ok := a.str("priority"); ok {
		p, err := parsePriority(v)
		if err != nil {
			return err
		}
		in.Priority = &p
	}
	if v, ok := a.str("defer"); ok {
		if strings.TrimSpace(v) == "" {
			in.ClearDefer = true
		} else {
			t, err := parseDeferTime(v)
			if err != nil {
				return err
			}
			in.DeferUntil = &t
		}
	}
	addLabels := a.list("add-label")
	removeLabels := a.list("remove-label")
	for _, l := range append(slices.Clone(addLabels), removeLabels...) {
		if strings.ContainsAny(l, "\n\r\x00") {
			return fmt.Errorf("%w: invalid label %q", store.ErrInvalidInput, l)
		}
	}
	appendNote, hasNote := a.str("append-notes")
	if hasNote {
		if strings.TrimSpace(appendNote) == "" {
			return fmt.Errorf("%w: note body is required", store.ErrInvalidInput)
		}
		if strings.ContainsRune(appendNote, 0) {
			return fmt.Errorf("%w: note body contains NUL", store.ErrInvalidInput)
		}
	}
	if in.Description != nil && !r.cfg.isOperator(r.actor) && r.getenv != nil && workerTaskEnv(r.getenv) == id {
		cur, err := r.ts.Get(r.ctx, id)
		if err != nil {
			return err
		}
		if err := acceptanceEditAllowed(cur.Description, *in.Description); err != nil {
			return err
		}
	}
	if a.bools["claim"] {
		if err := r.ts.Claim(r.ctx, id, r.actor); err != nil {
			return err
		}
	}
	var t store.Task
	var err error
	if closing && in == (store.TaskUpdateInput{}) {
		t, err = r.ts.Get(r.ctx, id)
	} else {
		t, err = r.ts.Update(r.ctx, id, in)
	}
	if err != nil {
		return explainClose(err)
	}
	for _, l := range addLabels {
		if err := r.ts.SetLabel(r.ctx, id, l, true); err != nil {
			return err
		}
	}
	for _, l := range removeLabels {
		if err := r.ts.SetLabel(r.ctx, id, l, false); err != nil {
			return err
		}
	}
	if hasNote {
		if _, err := r.ts.AddNote(r.ctx, id, r.actor, appendNote); err != nil {
			return err
		}
	}
	if closing {
		if err := r.closeThroughGates(id, "", "task update --status closed"); err != nil {
			return err
		}
	}
	if len(addLabels) > 0 || len(removeLabels) > 0 || hasNote || closing {
		if t, err = r.ts.Get(r.ctx, id); err != nil {
			return err
		}
	}
	return r.emitTask(t, "update")
}

func (r taskRun) claim(a cliArgs) error {
	if err := r.writable(); err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return errors.New("usage: claim <id>")
	}
	if err := r.ts.Claim(r.ctx, a.pos[0], r.actor); err != nil {
		return err
	}
	return r.ok("Claimed %s as %s", a.pos[0], r.actor)
}

func (r taskRun) unclaim(a cliArgs) error {
	if err := r.writable(); err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return errors.New("usage: unclaim <id>")
	}
	if err := r.ts.Unclaim(r.ctx, a.pos[0]); err != nil {
		return err
	}
	return r.ok("Released %s", a.pos[0])
}

func (r taskRun) assign(a cliArgs) error {
	if err := r.writable(); err != nil {
		return err
	}
	if len(a.pos) != 2 {
		return errors.New("usage: assign <id> <assignee>")
	}
	who := a.pos[1]
	t, err := r.ts.Update(r.ctx, a.pos[0], store.TaskUpdateInput{Assignee: &who})
	if err != nil {
		return err
	}
	return r.emitTask(t, "update")
}

func (r taskRun) setStatus(a cliArgs) error {
	if err := r.writable(); err != nil {
		return err
	}
	if len(a.pos) != 2 {
		return errors.New("usage: status <id> <open|in_progress|blocked|needs_me|paused|closed>")
	}
	if strings.TrimSpace(a.pos[1]) == store.StatusClosed {
		return r.closeThroughGates(a.pos[0], "", "task status closed")
	}
	if err := r.ts.SetStatus(r.ctx, a.pos[0], a.pos[1]); err != nil {
		return explainClose(err)
	}
	return r.ok("%s is %s", a.pos[0], a.pos[1])
}

func (r taskRun) reopen(a cliArgs) error {
	if err := r.writable(); err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return errors.New("usage: reopen <id> [--reason R]")
	}
	reason, _ := a.str("reason")
	if err := r.ts.Reopen(r.ctx, a.pos[0], r.actor, reason); err != nil {
		return err
	}
	return r.ok("Reopened %s", a.pos[0])
}

func (r taskRun) note(a cliArgs) error {
	if err := r.writable(); err != nil {
		return err
	}
	if len(a.pos) < 2 {
		return errors.New("usage: note <id> <text>")
	}
	n, err := r.ts.AddNote(r.ctx, a.pos[0], r.actor, strings.Join(a.pos[1:], " "))
	if err != nil {
		return err
	}
	if r.json {
		return r.writeJSON(n)
	}
	_, err = fmt.Fprintf(r.out, "✓ Added note to %s\n", a.pos[0])
	return err
}

func (r taskRun) label(a cliArgs) error {
	if len(a.pos) < 1 {
		return errors.New("usage: label add|remove <id> <label>...")
	}
	sub, rest := a.pos[0], a.pos[1:]
	switch sub {
	case "add", "remove":
	case "list":
		if len(rest) != 1 {
			return errors.New("usage: label list <id>")
		}
		t, err := r.ts.Get(r.ctx, rest[0])
		if err != nil {
			return err
		}
		if r.json {
			labels := t.Labels
			if labels == nil {
				labels = []string{}
			}
			return r.writeJSON(labels)
		}
		for _, l := range t.Labels {
			fmt.Fprintln(r.out, l)
		}
		return nil
	default:
		return fmt.Errorf("unknown label command %q (add|remove|list)", sub)
	}
	if err := r.writable(); err != nil {
		return err
	}
	if len(rest) < 2 {
		return fmt.Errorf("usage: label %s <id> <label>...", sub)
	}
	for _, l := range rest[1:] {
		if err := r.ts.SetLabel(r.ctx, rest[0], l, sub == "add"); err != nil {
			return err
		}
	}
	verb := "Added"
	if sub == "remove" {
		verb = "Removed"
	}
	return r.ok("%s %s on %s", verb, strings.Join(rest[1:], ", "), rest[0])
}

func (r taskRun) dep(a cliArgs) error {
	if len(a.pos) != 3 || (a.pos[0] != "add" && a.pos[0] != "remove" && a.pos[0] != "rm") {
		return errors.New("usage: dep add|remove <id> <depends-on> [--type blocks|parent-child|related|discovered-from]")
	}
	if err := r.writable(); err != nil {
		return err
	}
	depType, _ := a.str("type")
	if a.pos[0] == "add" {
		if err := r.ts.AddDep(r.ctx, a.pos[1], a.pos[2], depType); err != nil {
			return err
		}
		return r.ok("Added dependency: %s depends on %s", a.pos[1], a.pos[2])
	}
	if err := r.ts.RemoveDep(r.ctx, a.pos[1], a.pos[2], depType); err != nil {
		return err
	}
	return r.ok("Removed dependency: %s no longer depends on %s", a.pos[1], a.pos[2])
}

// prime renders the session-start task workflow and says how to search the
// stored memories. For a worker on a task it also offers the lessons that
// look like they apply, the strong matches with their bodies and the rest as
// keys (see memory_retrieval.go). Prime is re-injected after every pi
// compaction, so everything here is paid for again on each one, which is why
// the bodies carry a bound rather than arriving whole however long they are.
func (r taskRun) prime(task string) error {
	const cmd = "quartermaster task"
	mems, err := r.ts.ListMemories(r.ctx)
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("# Task workflow\n\n")
	fmt.Fprintf(&b, "- Read: `%s show <id>`, `%s ready`, `%s list`, `%s search <text>`.\n", cmd, cmd, cmd, cmd)
	fmt.Fprintf(&b, "- Write: `%s create \"<title>\"`, `%s update <id> --claim`, `%s note <id> \"<text>\"`, `%s label add <id> <label>`, `%s dep add <id> <blocker>`.\n", cmd, cmd, cmd, cmd, cmd)
	b.WriteString("- Close: `quartermaster close <id> --by <you> --reason \"<what shipped>\"` (task close runs the same checks).\n")
	if len(mems) > 0 {
		fmt.Fprintf(&b, "- Memories: %d stored lessons. Before working on a system, tool or service, search them: `quartermaster memory search <words>`; read one with `quartermaster memory get <key>`.\n", len(mems))
		r.primeTaskMemories(&b, mems, task)
	}
	_, err = io.WriteString(r.out, b.String())
	return err
}

// primeTaskMemories offers a worker the lessons that look like they apply to
// its task, matched on the title, the repository the task names, and its
// topical labels, and journals the offer so the hit rate is a measurement
// rather than an impression. It writes nothing when there is no task or the
// task can't be read: prime must still work.
func (r taskRun) primeTaskMemories(b *strings.Builder, mems []store.Memory, task string) {
	task = strings.TrimSpace(task)
	if task == "" {
		return
	}
	t, err := r.ts.Get(r.ctx, task)
	if err != nil {
		return
	}
	offer := indexMemories(mems).offerTaskMemories(t.Title, t.Labels)
	r.record(memoryOfferJournal(task, offer, len(mems), t.Labels, t.Title, r.clock()))
	renderTaskMemories(b, task, offer)
}

// ---------------------------------------------------------------------------
// quartermaster task
// ---------------------------------------------------------------------------

const taskUsage = `usage:
  quartermaster task list [--status S,...] [--all] [--label L,...] [--assignee A] [--parent ID] [--closed-after T] [--brief] [--limit N] [--json]
  quartermaster task ready [--limit N] [--json]
  quartermaster task search <text> [list filters] [--json]
  quartermaster task show <id>... [--json] [--full] [--plain]
  quartermaster task children <id> [--json]
  quartermaster task blocked|count [list filters] [--json]
  quartermaster task create <title> [-t TYPE] [-p N] [-d TEXT] [--design T] [--acceptance T]
                            [--parent ID] [--assignee A] [-l L,...] [--deps ID,...] [--defer T]
                            [--repo KEY] [--prefix P] [--id ID] [--json]
  quartermaster task update <id> [--claim] [--status S] [--title T] [-d T] [-p N] [-t TYPE]
                            [--assignee A] [--parent ID] [--defer T] [--add-label L] [--remove-label L] [--json]
  quartermaster task claim|unclaim <id>
  quartermaster task status <id> <open|in_progress|blocked|needs_me|paused|closed>
  quartermaster task close <id> [--reason R]
  quartermaster task reopen <id> [--reason R]
  quartermaster task note <id> <text>
  quartermaster task label add|remove|list <id> [<label>...]
  quartermaster task dep add|remove <id> <depends-on> [--type T]
  quartermaster task prime

The store is the local PostgreSQL cluster from ` + "`quartermaster store init`" + `,
or a remote host's Tailnet mTLS bundle in QUARTERMASTER_STORE_BUNDLE, reached
as qm_worker. New task IDs are <prefix>-<short-id>, the prefix taken from
--prefix, [repo_prefixes], the --repo / repo:<key> label, the primary repo's
[repos] key, or "t"; same-repo children are <parent>.<N>. In a terminal, show and list read in plain words with routine steps folded
away; piped, they print the full record agents read. --full and --plain force
either, and --json is unchanged. Closing (task close,
status closed, update --status closed) runs the same checks as
` + "`quartermaster close`" + `, with --actor as the closer.
`

func taskSpecFor(verb string) *flagSpec {
	var s *flagSpec
	switch verb {
	case "list", "search", "count", "blocked":
		s = filterSpec()
	case "ready":
		s = newFlagSpec().flag("limit", true, "--limit", "-n")
	case "create":
		s = createSpec()
	case "update":
		s = updateSpec()
	case "reopen", "close":
		s = newFlagSpec().flag("reason", true, "--reason", "-r")
	case "dep":
		s = newFlagSpec().flag("type", true, "--type", "-t")
	default:
		s = newFlagSpec()
	}
	return s.flag("json", false, "--json").flag("full", false, "--full").flag("plain", false, "--plain").flag("actor", true, "--actor")
}

func taskCmd(e taskEnv, args []string) error {
	e = e.withDefaults()
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := io.WriteString(e.Stdout, taskUsage)
		return err
	}
	verb := args[0]
	switch verb {
	case "list", "ready", "search", "show", "children", "blocked", "count", "create", "update",
		"claim", "unclaim", "status", "reopen", "close", "note", "label", "dep", "prime":
	default:
		return fmt.Errorf("unknown task command %q\n%s", verb, taskUsage)
	}
	a, err := parseCLIArgs(args[1:], taskSpecFor(verb))
	if err != nil {
		return fmt.Errorf("task %s: %w", verb, err)
	}
	backend, err := e.Backend()
	if err != nil {
		return err
	}
	actorFlag, _ := a.str("actor")
	actor := e.actor(actorFlag)
	ts, release, err := e.Open(e.Ctx, backend, actor)
	if err != nil {
		return err
	}
	defer release()
	r := taskRun{ctx: e.Ctx, ts: ts, out: e.Stdout, json: a.bools["json"], view: chooseTaskView(e.Stdout, a.bools["full"], a.bools["plain"]), actor: actor, cfg: e.Cfg, closeTask: e.CloseTask, journal: e.Journal, readJournal: e.ReadJournal, now: e.Now, getenv: e.Getenv}
	switch verb {
	case "list":
		return r.list(a, "")
	case "search":
		if len(a.pos) == 0 {
			return errors.New("usage: quartermaster task search <text>")
		}
		q := strings.Join(a.pos, " ")
		a.pos = nil
		return r.list(a, q)
	case "ready":
		return r.ready(a)
	case "show":
		return r.show(a)
	case "children":
		return r.children(a)
	case "blocked":
		return r.blocked(a)
	case "count":
		return r.count(a)
	case "create":
		return r.create(a)
	case "update":
		return r.update(a)
	case "claim":
		return r.claim(a)
	case "unclaim":
		return r.unclaim(a)
	case "status":
		return r.setStatus(a)
	case "reopen":
		return r.reopen(a)
	case "close":
		return r.closeCmd(a, "quartermaster task close")
	case "note":
		return r.note(a)
	case "label":
		return r.label(a)
	case "dep":
		return r.dep(a)
	case "prime":
		return r.prime(workerTaskEnv(e.Getenv))
	}
	return nil
}

// ---------------------------------------------------------------------------
// quartermaster memory get|set|list|delete|propose|proposals|accept|drop
// ---------------------------------------------------------------------------

const memoryUsage = "usage: quartermaster memory get <key> | search <words...> | set <key> <value> | list | delete <key> | report [--since 7d] | replay | propose <key> <lesson> [--reason R] [--force] | proposals | accept <id> --by <operator> | drop <id> --by <operator> [--json]"

// memoryReportWindow is `memory report`'s default window. A day of dispatch
// is a handful of tasks, which is too few to read a rate off.
const memoryReportWindow = "7d"

// memoryCLI is `quartermaster memory`. It reads and writes qm_core.memories in
// the PostgreSQL store as qm_worker.
func memoryCLI(cfg Config, e taskEnv, pos []string, asJSON bool) error {
	return memoryCLIWith(cfg, e, pos, asJSON, memoryOptions{since: memoryReportWindow})
}

func memoryCLIWith(cfg Config, e taskEnv, pos []string, asJSON bool, opts memoryOptions) error {
	e = e.withDefaults()
	backend, err := e.Backend()
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return errors.New(memoryUsage)
	}
	actor := e.actor("")
	ts, release, err := e.Open(e.Ctx, backend, actor)
	if err != nil {
		return err
	}
	defer release()
	r := taskRun{ctx: e.Ctx, ts: ts, out: e.Stdout, json: asJSON, actor: actor, cfg: cfg, journal: e.Journal, readJournal: e.ReadJournal, now: e.Now, getenv: e.Getenv}
	switch pos[0] {
	case "get":
		if len(pos) != 2 {
			return errors.New(memoryUsage)
		}
		if err := memoryCmd(func(k string) (string, error) { return ts.RecallMemory(e.Ctx, k) }, pos, asJSON, e.Stdout); err != nil {
			return err
		}
		// Only a fetch that returned a lesson counts. A mistyped key isn't
		// a worker reading what prime offered it.
		r.record(memoryFetchJournal(workerTaskEnv(e.Getenv), strings.TrimSpace(pos[1]), r.clock()))
		return nil
	case "set":
		if len(pos) < 3 {
			return errors.New(memoryUsage)
		}
		return r.remember(pos[1], strings.Join(pos[2:], " "))
	case "search":
		if len(pos) < 2 {
			return errors.New(memoryUsage)
		}
		return r.memorySearch(strings.Join(pos[1:], " "))
	case "list":
		if len(pos) != 1 {
			return errors.New(memoryUsage)
		}
		return r.memories()
	case "delete":
		if len(pos) != 2 {
			return errors.New(memoryUsage)
		}
		return r.forget(pos[1])
	case "report":
		if len(pos) != 1 {
			return errors.New(memoryUsage)
		}
		return r.memoryReport(opts.since)
	case "replay":
		if len(pos) != 1 {
			return errors.New(memoryUsage)
		}
		return r.memoryReplay()
	case "propose":
		if len(pos) < 3 {
			return errors.New(memoryUsage)
		}
		return r.proposeMemory(pos[1], strings.Join(pos[2:], " "), opts)
	case "proposals":
		if len(pos) != 1 {
			return errors.New(memoryUsage)
		}
		return r.memoryProposals()
	case "accept", "drop":
		if len(pos) != 2 {
			return errors.New(memoryUsage)
		}
		return r.resolveMemoryProposal(pos[1], pos[0] == "accept", opts)
	}
	return fmt.Errorf("unknown memory command %q\n%s", pos[0], memoryUsage)
}

func (r taskRun) remember(key, value string) error {
	if err := r.writable(); err != nil {
		return err
	}
	if err := r.ts.RememberMemory(r.ctx, key, value, r.actor); err != nil {
		return err
	}
	if r.json {
		return r.writeJSON(memoryOutput{Key: strings.TrimSpace(key), Value: strings.TrimSpace(value)})
	}
	_, err := fmt.Fprintf(r.out, "✓ Remembered %s\n", strings.TrimSpace(key))
	return err
}

// memorySearch prints the defaultMemorySearchLimit memories that best match
// query, and how many more matched, so an agent narrows its words rather than
// reading every match.
func (r taskRun) memorySearch(query string) error {
	mems, err := r.ts.ListMemories(r.ctx)
	if err != nil {
		return err
	}
	all := searchMemories(mems, query, len(mems))
	hits := all[:min(len(all), defaultMemorySearchLimit)]
	if r.json {
		out := make([]memoryOutput, 0, len(hits))
		for _, h := range hits {
			out = append(out, memoryOutput{Key: h.mem.Key, Value: h.mem.Value})
		}
		return r.writeJSON(out)
	}
	if len(hits) == 0 {
		_, err := fmt.Fprintf(r.out, "No memories match %q.\n", query)
		return err
	}
	var b strings.Builder
	for _, h := range hits {
		fmt.Fprintf(&b, "### %s\n%s\n\n", h.mem.Key, h.mem.Value)
	}
	if rest := len(all) - len(hits); rest > 0 {
		fmt.Fprintf(&b, "%d more memories match; add words to narrow the search.\n", rest)
	}
	_, err = io.WriteString(r.out, b.String())
	return err
}

func (r taskRun) memories() error {
	mems, err := r.ts.ListMemories(r.ctx)
	if err != nil {
		return err
	}
	if r.json {
		out := make([]memoryOutput, 0, len(mems))
		for _, m := range mems {
			out = append(out, memoryOutput{Key: m.Key, Value: m.Value})
		}
		return r.writeJSON(out)
	}
	for _, m := range mems {
		if _, err := fmt.Fprintf(r.out, "%s: %s\n", m.Key, m.Value); err != nil {
			return err
		}
	}
	return nil
}

// memoryReport reads the journal back: how often a dispatched task surfaced
// anything, and how often a worker fetched what prime offered it.
func (r taskRun) memoryReport(sinceArg string) error {
	if r.readJournal == nil {
		return errors.New("memory report: no journal is wired in this environment")
	}
	since, err := parseSince(sinceArg, r.clock())
	if err != nil {
		return err
	}
	recs, err := r.readJournal(since)
	if err != nil {
		return err
	}
	rep := summarizeMemoryJournal(recs, since)
	if r.json {
		return r.writeJSON(rep)
	}
	var b strings.Builder
	renderMemoryReport(&b, rep)
	_, err = io.WriteString(r.out, b.String())
	return err
}

// memoryReplay measures the current retrieval rule against the title-only
// rule it replaced, over the tasks and lessons already in the store. It reads
// only, and it prints counts rather than titles or bodies, so the numbers can
// go in a pull request without the store going with them.
func (r taskRun) memoryReplay() error {
	mems, err := r.ts.ListMemories(r.ctx)
	if err != nil {
		return err
	}
	tasks, err := r.ts.List(r.ctx, store.TaskFilter{IncludeClosed: true})
	if err != nil {
		return err
	}
	rep := replayMemoryRetrieval(tasks, mems)
	if r.json {
		return r.writeJSON(rep)
	}
	var b strings.Builder
	renderMemoryReplay(&b, rep)
	_, err = io.WriteString(r.out, b.String())
	return err
}

func (r taskRun) forget(key string) error {
	if err := r.writable(); err != nil {
		return err
	}
	if err := r.ts.DeleteMemory(r.ctx, key); err != nil {
		return err
	}
	return r.ok("Forgot %s", strings.TrimSpace(key))
}

// `quartermaster memory`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "memory", documented: true, Run: func(env commandEnv, args []string) error {
		cfg := env.Cfg
		g, fs, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		since := memoryReportWindow
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "since" {
				since = *g.sinceFlag
			}
		})
		return memoryCLIWith(cfg, liveTaskEnv(commandEnv{Cfg: cfg, Stdout: os.Stdout, Stderr: os.Stderr, Getenv: os.Getenv}), pos, *g.jsonFlag, memoryOptions{by: *g.by, reason: *g.reasonFlag, force: *g.force, since: since}) // task_cmd.go
	}})
}
