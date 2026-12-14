package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

type Bead struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Notes string `json:"notes"`
	// Description is only in bd show; bd list leaves it out.
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	Status      string    `json:"status"`
	Priority    int       `json:"priority"`
	Type        string    `json:"issue_type"`
	Assignee    string    `json:"assignee"`
	Labels      []string  `json:"labels"`
	Parent      string    `json:"parent"`
	UpdatedAt   time.Time `json:"updated_at"`

	ClosedAt    time.Time `json:"closed_at"`
	CloseReason string    `json:"close_reason"`

	Dependencies []Dependency `json:"dependencies"`
}

// Dependency is one edge out of a bead: DependsOn blocks it when Type is
// "blocks"; parent-child and related edges never do.
type Dependency struct {
	DependsOn string `json:"depends_on_id"`
	Type      string `json:"type"`
}

// UnmarshalJSON accepts both bd list's {depends_on_id, type} shape and bd
// show's expanded {id, dependency_type} shape.
func (d *Dependency) UnmarshalJSON(data []byte) error {
	var raw struct {
		DependsOn      string `json:"depends_on_id"`
		Type           string `json:"type"`
		ID             string `json:"id"`
		DependencyType string `json:"dependency_type"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	d.DependsOn = raw.DependsOn
	if d.DependsOn == "" {
		d.DependsOn = raw.ID
	}
	d.Type = raw.Type
	if d.Type == "" {
		d.Type = raw.DependencyType
	}
	return nil
}

func (b Bead) HasLabel(l string) bool {
	for _, x := range b.Labels {
		if x == l {
			return true
		}
	}
	return false
}

// parentIDs returns the unique parent bead IDs of b: its Parent field plus
// any "parent-child" dependency edge.
func (b Bead) parentIDs() []string {
	var out []string
	if b.Parent != "" {
		out = append(out, b.Parent)
	}
	for _, d := range b.Dependencies {
		if d.Type == "parent-child" && d.DependsOn != "" && !slices.Contains(out, d.DependsOn) {
			out = append(out, d.DependsOn)
		}
	}
	return out
}

// openChildCounts counts non-closed child beads per parent bead ID.
func openChildCounts(beads []Bead) map[string]int {
	counts := map[string]int{}
	for _, b := range beads {
		if b.Status == StatusClosed {
			continue
		}
		for _, p := range b.parentIDs() {
			counts[p]++
		}
	}
	return counts
}

// ChildCounts holds a parent bead's direct open (non-closed) and closed child
// counts.
type ChildCounts struct {
	Open   int
	Closed int
}

// Total returns the total number of direct children counted.
func (c ChildCounts) Total() int { return c.Open + c.Closed }

// childCounts counts direct open (non-closed) and closed child beads per
// parent bead ID.
func childCounts(beads []Bead) map[string]ChildCounts {
	counts := map[string]ChildCounts{}
	for _, b := range beads {
		for _, p := range b.parentIDs() {
			c := counts[p]
			if b.Status == StatusClosed {
				c.Closed++
			} else {
				c.Open++
			}
			counts[p] = c
		}
	}
	return counts
}

func isActiveStatus(status string) bool {
	return status == StatusInProgress || status == StatusNeedsMe || status == StatusBlocked
}

const (
	StatusOpen       = "open"
	StatusInProgress = "in_progress"
	StatusBlocked    = "blocked"
	StatusNeedsMe    = "needs_me"
	StatusClosed     = "closed"
	LabelNext        = "next"
	LabelRollingOut  = "rolling-out"
)

var (
	errBeadNotFound   = errors.New("bead not found")
	errMemoryNotFound = errors.New("memory not found")
)

type Beads struct {
	// actor is recorded as the claimer: the agent being started, not whoever
	// pressed the key.
	actor string
	// dir pins BEADS_DIR (scrubbing competing BEADS_* database overrides) when
	// set, so callers resolve quartermaster's configured workspace regardless
	// of cwd or caller environment.
	dir string
	// readonly passes --readonly to bd for read-only wrappers.
	readonly bool
}

// beadsDir is the configured Beads database directory for c: beads_dir when
// set, else repo/.beads.
func (c Config) beadsDir() string {
	if c.BeadsDir != "" {
		return c.BeadsDir
	}
	if c.Repo != "" {
		return filepath.Join(c.Repo, ".beads")
	}
	return ""
}

// readBeads returns a read-only Beads handle pinned to c's configured database.
func (c Config) readBeads() Beads {
	return Beads{dir: c.beadsDir(), readonly: true}
}

// beadsEnv returns environ with BD_JSON_ENVELOPE removed and, when beadsDir is
// set, every BEADS_* variable replaced by the pinned BEADS_DIR (plus
// BEADS_ACTOR when actor is set).
func beadsEnv(environ []string, beadsDir, actor string) []string {
	env := slices.Clone(environ)
	if beadsDir != "" {
		env = slices.DeleteFunc(env, func(kv string) bool {
			return strings.HasPrefix(kv, "BEADS_") || strings.HasPrefix(kv, "BD_JSON_ENVELOPE=")
		})
		env = append(env, "BEADS_DIR="+beadsDir)
		if actor != "" {
			env = append(env, "BEADS_ACTOR="+actor)
		}
		return env
	}
	env = slices.DeleteFunc(env, func(kv string) bool {
		return strings.HasPrefix(kv, "BD_JSON_ENVELOPE=")
	})
	if actor != "" {
		env = append(env, "BEADS_ACTOR="+actor)
	}
	return env
}

func (b Beads) runRaw(args ...string) ([]byte, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bd", args...)
	cmd.Env = beadsEnv(os.Environ(), b.dir, b.actor)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func (b Beads) run(args ...string) ([]byte, error) {
	stdout, stderr, err := b.runRaw(args...)
	if err != nil {
		return nil, fmt.Errorf("bd %s: %v: %s", args[0], err, strings.TrimSpace(string(stderr)))
	}
	return stdout, nil
}

func (b Beads) effectiveActor() string {
	if a := strings.TrimSpace(b.actor); a != "" {
		return a
	}
	if a := strings.TrimSpace(os.Getenv("BEADS_ACTOR")); a != "" {
		return a
	}
	return toolName
}

func tasksToBeads(tasks []store.Task) []Bead {
	if len(tasks) == 0 {
		return nil
	}
	out := make([]Bead, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, taskToBead(t))
	}
	return out
}

func taskFilterFromBDListArgs(args []string) (store.TaskFilter, error) {
	a, err := parseCLIArgs(args, filterSpec())
	if err != nil {
		return store.TaskFilter{}, err
	}
	return filterFrom(a)
}

func (b Beads) list(args ...string) ([]Bead, error) {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return nil, err
		}
		f, ferr := taskFilterFromBDListArgs(args)
		if ferr != nil {
			return nil, ferr
		}
		tasks, terr := rt.tasks.List(context.Background(), f)
		if terr != nil {
			return nil, terr
		}
		return tasksToBeads(tasks), nil
	}
	beadsDir := b.resolvedDir()
	allowAmbientEnv := b.dir == ""
	if cfg, ok := resolveDoltServerConfig(beadsDir, allowAmbientEnv); ok {
		if beads, err := doltQueryList(cfg, args); err == nil {
			return beads, nil
		}
	}
	return b.listCachedOrCLI(beadsDir, args...)
}

func (b Beads) listCachedOrCLI(beadsDir string, args ...string) ([]Bead, error) {
	key, cacheable := listCacheKey(args)
	var stampBefore beadsCacheStamp
	var hasStamp bool
	if cacheable {
		if stampBefore, hasStamp = readBeadsCacheStamp(beadsDir); hasStamp {
			if cached, ok := loadBeadsCache(beadsDir, key, stampBefore, 0); ok {
				return cached, nil
			}
		}
	}

	out, err := b.run(append([]string{"list", "--json", "--limit", "0"}, args...)...)
	if err != nil {
		return nil, err
	}
	var beads []Bead
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &beads); err != nil {
			return nil, err
		}
	}
	if cacheable && hasStamp {
		if stampAfter, ok := readBeadsCacheStamp(beadsDir); ok && stampAfter == stampBefore {
			saveBeadsCache(beadsDir, key, stampAfter, beads)
		}
	}
	return beads, nil
}

// Active is every bead a worker could be on or a human could be owed.
func (b Beads) Active() ([]Bead, error) {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return nil, err
		}
		tasks, terr := rt.tasks.Active(context.Background())
		if terr != nil {
			return nil, terr
		}
		return tasksToBeads(tasks), nil
	}
	args := []string{"--status", strings.Join([]string{StatusInProgress, StatusNeedsMe, StatusBlocked}, ",")}
	beadsDir := b.resolvedDir()
	allowAmbientEnv := b.dir == ""
	if cfg, ok := resolveDoltServerConfig(beadsDir, allowAmbientEnv); ok {
		if beads, err := doltQueryList(cfg, args); err == nil {
			return beads, nil
		}
	}
	if stamp, ok := readBeadsCacheStamp(beadsDir); ok {
		key, _ := listCacheKey(args)
		if cached, hit := loadBeadsCache(beadsDir, key, stamp, 0); hit {
			return cached, nil
		}
		if derived, hit := deriveFromNonClosedCache(beadsDir, stamp, func(item Bead) bool {
			return isActiveStatus(item.Status)
		}); hit {
			return derived, nil
		}
	}
	return b.listCachedOrCLI(beadsDir, args...)
}

// NonClosed is every open, in_progress, needs_me, or blocked bead.
func (b Beads) NonClosed() ([]Bead, error) {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return nil, err
		}
		tasks, terr := rt.tasks.NonClosed(context.Background())
		if terr != nil {
			return nil, terr
		}
		return tasksToBeads(tasks), nil
	}
	return b.list("--status", strings.Join(boardStatuses, ","))
}

func (b Beads) Next() ([]Bead, error) {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return nil, err
		}
		tasks, terr := rt.tasks.Next(context.Background())
		if terr != nil {
			return nil, terr
		}
		return tasksToBeads(tasks), nil
	}
	args := []string{"--status", StatusOpen, "--label", LabelNext}
	beadsDir := b.resolvedDir()
	allowAmbientEnv := b.dir == ""
	if cfg, ok := resolveDoltServerConfig(beadsDir, allowAmbientEnv); ok {
		if beads, err := doltQueryList(cfg, args); err == nil {
			return beads, nil
		}
	}
	if stamp, ok := readBeadsCacheStamp(beadsDir); ok {
		key, _ := listCacheKey(args)
		if cached, hit := loadBeadsCache(beadsDir, key, stamp, 0); hit {
			return cached, nil
		}
		if derived, hit := deriveFromNonClosedCache(beadsDir, stamp, func(item Bead) bool {
			return item.Status == StatusOpen && item.HasLabel(LabelNext)
		}); hit {
			return derived, nil
		}
	}
	return b.listCachedOrCLI(beadsDir, args...)
}

func (b Beads) Ready() ([]Bead, error) {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return nil, err
		}
		tasks, terr := rt.tasks.Ready(context.Background(), 30)
		if terr != nil {
			return nil, terr
		}
		return tasksToBeads(tasks), nil
	}
	beadsDir := b.resolvedDir()
	allowAmbientEnv := b.dir == ""
	if cfg, ok := resolveDoltServerConfig(beadsDir, allowAmbientEnv); ok {
		if beads, err := doltQueryReady(cfg, 30); err == nil {
			return beads, nil
		}
	}

	const key = "ready:30"
	stampBefore, hasStamp := readBeadsCacheStamp(beadsDir)
	if hasStamp {
		if cached, ok := loadBeadsCache(beadsDir, key, stampBefore, readyCacheMaxAge); ok {
			return cached, nil
		}
	}

	out, err := b.run("ready", "--json", "--limit", "30")
	if err != nil {
		return nil, err
	}
	var beads []Bead
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &beads); err != nil {
			return nil, err
		}
	}
	if hasStamp {
		if stampAfter, ok := readBeadsCacheStamp(beadsDir); ok && stampAfter == stampBefore {
			saveBeadsCache(beadsDir, key, stampAfter, beads)
		}
	}
	return beads, nil
}

func (b Beads) Show(id string) (Bead, error) {
	if strings.TrimSpace(id) == "" {
		return Bead{}, errors.New("bead id is required")
	}
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return Bead{}, err
		}
		t, terr := rt.tasks.Get(context.Background(), id)
		if terr != nil {
			if errors.Is(terr, store.ErrTaskNotFound) {
				return Bead{}, fmt.Errorf("%w: %s", errBeadNotFound, id)
			}
			return Bead{}, terr
		}
		return taskToBead(t), nil
	}
	beadsDir := b.resolvedDir()
	allowAmbientEnv := b.dir == ""
	if cfg, ok := resolveDoltServerConfig(beadsDir, allowAmbientEnv); ok {
		if bead, found, err := doltQueryShow(cfg, id); err == nil && found {
			return bead, nil
		}
	}
	args := []string{"show", id, "--json"}
	if b.readonly {
		args = []string{"show", "--json", "--readonly", "--", id}
	}
	out, stderr, err := b.runRaw(args...)
	if err != nil {
		if isBeadNotFound(out, stderr) {
			return Bead{}, fmt.Errorf("%w: %s", errBeadNotFound, id)
		}
		return Bead{}, fmt.Errorf("bd show: %v: %s", err, strings.TrimSpace(string(stderr)))
	}
	var beads []Bead
	if err := json.Unmarshal(out, &beads); err != nil {
		return Bead{}, err
	}
	if len(beads) == 0 {
		return Bead{}, fmt.Errorf("%w: %s", errBeadNotFound, id)
	}
	return beads[0], nil
}

func isBeadNotFound(stdout, stderr []byte) bool {
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(bytes.TrimSpace(stdout), &payload) == nil && payload.Error != "" {
		msg := strings.ToLower(payload.Error)
		return strings.Contains(msg, "no issues found") || strings.Contains(msg, "issue not found")
	}
	low := strings.ToLower(string(stderr))
	if strings.Contains(low, "database") {
		return false
	}
	return strings.Contains(low, "no issues found") || (strings.Contains(low, "issue ") && strings.Contains(low, " not found"))
}

// Recall retrieves a stored bd remember memory by exact key without writing
// any state.
func (b Beads) Recall(key string) (string, error) {
	if strings.TrimSpace(key) == "" {
		return "", errors.New("memory key is required")
	}
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return "", err
		}
		v, terr := rt.tasks.RecallMemory(context.Background(), key)
		if terr != nil {
			if errors.Is(terr, store.ErrMemoryNotFound) {
				return "", fmt.Errorf("%w: %s", errMemoryNotFound, key)
			}
			return "", terr
		}
		return v, nil
	}
	beadsDir := b.resolvedDir()
	allowAmbientEnv := b.dir == ""
	if cfg, ok := resolveDoltServerConfig(beadsDir, allowAmbientEnv); ok {
		if val, found, err := doltQueryRecall(cfg, key); err == nil && found {
			return val, nil
		}
	}
	args := []string{"recall", "--json"}
	if b.readonly {
		args = append(args, "--readonly")
	}
	args = append(args, "--", key)
	out, stderr, err := b.runRaw(args...)
	var resp struct {
		Found *bool  `json:"found"`
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	parsed := json.Unmarshal(bytes.TrimSpace(out), &resp) == nil
	if err != nil {
		if parsed && resp.Found != nil && !*resp.Found {
			return "", fmt.Errorf("%w: %s", errMemoryNotFound, key)
		}
		if strings.Contains(strings.ToLower(string(stderr)), "no memory with key") {
			return "", fmt.Errorf("%w: %s", errMemoryNotFound, key)
		}
		return "", fmt.Errorf("bd recall: %v: %s", err, strings.TrimSpace(string(stderr)))
	}
	if !parsed || resp.Found == nil {
		return "", fmt.Errorf("bd recall: unexpected output for key %q", key)
	}
	if !*resp.Found {
		return "", fmt.Errorf("%w: %s", errMemoryNotFound, key)
	}
	return resp.Value, nil
}

// Remember stores a durable memory via `bd remember --key <key> -- <value>`.
func (b Beads) Remember(key, value string) error {
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)
	if key == "" {
		return errors.New("memory key is required")
	}
	if value == "" {
		return errors.New("memory value is required")
	}
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		return rt.tasks.RememberMemory(context.Background(), key, value, b.effectiveActor())
	}
	_, err := b.run("remember", "--key", key, "--", value)
	if err == nil {
		invalidateBeadsCache(b.resolvedDir())
	}
	return err
}

func (b Beads) Claim(id string) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		return rt.tasks.Claim(context.Background(), id, b.effectiveActor())
	}
	_, err := b.run("update", id, "--claim")
	if err == nil {
		invalidateBeadsCache(b.resolvedDir())
	}
	return err
}

func (b Beads) SetStatus(id, status string) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		return rt.tasks.SetStatus(context.Background(), id, status)
	}
	_, err := b.run("update", id, "--status", status)
	if err == nil {
		invalidateBeadsCache(b.resolvedDir())
	}
	return err
}

func (b Beads) SetPriority(id string, priority int) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		_, terr := rt.tasks.Update(context.Background(), id, store.TaskUpdateInput{Priority: &priority})
		return terr
	}
	_, err := b.run("update", id, "--priority", strconv.Itoa(priority))
	if err == nil {
		invalidateBeadsCache(b.resolvedDir())
	}
	return err
}

func (b Beads) Note(id, text string) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		_, terr := rt.tasks.AddNote(context.Background(), id, b.effectiveActor(), text)
		return terr
	}
	_, err := b.run("note", id, text)
	if err == nil {
		invalidateBeadsCache(b.resolvedDir())
	}
	return err
}

func (b Beads) SetLabel(id, label string, on bool) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		return rt.tasks.SetLabel(context.Background(), id, label, on)
	}
	op := "add"
	if !on {
		op = "remove"
	}
	_, err := b.run("label", op, id, label)
	if err == nil {
		invalidateBeadsCache(b.resolvedDir())
	}
	return err
}

// BeadCreateOpts configures `bd create --json` for helper commands such as
// chained rollout beads and spawned reviewer beads.
type BeadCreateOpts struct {
	Title       string
	Type        string
	Priority    int
	Description string
	Parent      string
	Labels      []string
	BlockedBy   []string
}

func (b Beads) Create(opts BeadCreateOpts) (Bead, error) {
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		return Bead{}, errors.New("bead title is required")
	}
	issueType := opts.Type
	if issueType == "" {
		issueType = "task"
	}
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return Bead{}, err
		}
		in := store.TaskCreateInput{
			Title:       title,
			Type:        issueType,
			Priority:    opts.Priority,
			Description: opts.Description,
			Parent:      opts.Parent,
			Labels:      slices.Clone(opts.Labels),
			BlockedBy:   slices.Clone(opts.BlockedBy),
			IDPrefix:    rt.getRepoCfg().resolveTaskIDPrefix("", postgres.RepoKeyFromLabels(opts.Labels)),
		}
		t, terr := rt.tasks.Create(context.Background(), in)
		if terr != nil {
			return Bead{}, terr
		}
		return taskToBead(t), nil
	}
	args := []string{"create", title, "--json", "-t", issueType, "-p", strconv.Itoa(opts.Priority)}
	if opts.Description != "" {
		args = append(args, "-d", opts.Description)
	}
	if opts.Parent != "" {
		args = append(args, "--parent", opts.Parent)
	}
	if len(opts.Labels) > 0 {
		args = append(args, "-l", strings.Join(opts.Labels, ","))
	}
	if len(opts.BlockedBy) > 0 {
		deps := make([]string, 0, len(opts.BlockedBy))
		for _, dep := range opts.BlockedBy {
			if dep = strings.TrimSpace(dep); dep != "" {
				deps = append(deps, "blocked-by:"+dep)
			}
		}
		if len(deps) > 0 {
			args = append(args, "--deps", strings.Join(deps, ","))
		}
	}
	out, err := b.run(args...)
	if err != nil {
		return Bead{}, err
	}
	invalidateBeadsCache(b.resolvedDir())
	trimmed := bytes.TrimSpace(out)
	var single Bead
	if err := json.Unmarshal(trimmed, &single); err == nil && single.ID != "" {
		return single, nil
	}
	var list []Bead
	if err := json.Unmarshal(trimmed, &list); err == nil && len(list) > 0 && list[0].ID != "" {
		return list[0], nil
	}
	return Bead{}, fmt.Errorf("bd create: unexpected JSON output: %s", shortTitle(string(trimmed), 120))
}

func (b Beads) AddDep(id, dependsOn string) error {
	if rt, pg, err := openRuntimePG(context.Background()); pg || err != nil {
		if err != nil {
			return err
		}
		return rt.tasks.AddDep(context.Background(), id, dependsOn, store.DepBlocks)
	}
	_, err := b.run("dep", "add", id, dependsOn)
	if err == nil {
		invalidateBeadsCache(b.resolvedDir())
	}
	return err
}

var prURL = regexp.MustCompile(`https://github\.com/([\w.-]+/[\w.-]+)/pull/(\d+)`)

// NotedPRs returns the PR URLs a bead's notes mention, most recent last.
func NotedPRs(notes string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range prURL.FindAllString(notes, -1) {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

var slugNonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// branchFor names a bead's branch: the id keeps it unique and traceable, the
// slug keeps it readable.
func branchFor(prefix string, b Bead) string {
	slug := strings.Trim(slugNonAlnum.ReplaceAllString(strings.ToLower(b.Title), "-"), "-")
	if len(slug) > 28 {
		slug = slug[:28]
		if i := strings.LastIndex(slug, "-"); i > 0 {
			slug = slug[:i]
		}
	}
	name := prefix + agentName(b.ID)
	if slug != "" {
		name += "-" + slug
	}
	return name
}

// onBeadBranch reports whether head is a branch cut for b. Branches are
// <prefix><id>-<slug> and a sub-bead's id gains a digit segment (backend-x.7
// is tj/backend-x-7-…), so after b's own stem a digit segment belongs to a
// child and only counts when head is exactly the branch quartermaster names for b.
func onBeadBranch(prefix, head string, b Bead) bool {
	want := prefix + agentName(b.ID)
	if head == want || head == branchFor(prefix, b) {
		return true
	}
	rest, ok := strings.CutPrefix(head, want+"-")
	if !ok {
		return false
	}
	seg, _, _ := strings.Cut(rest, "-")
	_, err := strconv.Atoi(seg)
	return err != nil
}

func shortTitle(t string, n int) string {
	t = strings.Join(strings.Fields(t), " ")
	if len(t) <= n {
		return t
	}
	t = t[:n]
	if i := strings.LastIndex(t, " "); i > 0 {
		t = t[:i]
	}
	return strings.TrimRight(t, " ,:;-") + "…"
}
