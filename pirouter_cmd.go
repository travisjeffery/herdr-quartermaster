package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const routerUsage = "usage: quartermaster router [status [--json]|sync|set worker|coordinator|routine <model>...|pin <model>|unpin]"

func routerCmd(cfg Config, pos []string, asJSON bool, out io.Writer) error {
	sub := "status"
	var args []string
	if len(pos) > 0 {
		sub, args = pos[0], pos[1:]
	}
	switch sub {
	case "status":
		if len(args) != 0 {
			return errors.New("usage: quartermaster router [status] [--json]")
		}
		if asJSON {
			return routerStatusJSON(cfg, time.Now(), out)
		}
		return routerStatus(cfg, time.Now(), out)
	case "sync":
		if len(args) != 0 {
			return errors.New("usage: quartermaster router sync")
		}
		return routerSync(cfg, time.Now(), out)
	case "set":
		if len(args) < 2 || (args[0] != "worker" && args[0] != "coordinator" && args[0] != "routine") {
			return errors.New("usage: quartermaster router set worker|coordinator|routine <model>...")
		}
		return routerSet(args[0], args[1:], time.Now(), out)
	case "pin":
		if len(args) != 1 {
			return errors.New("usage: quartermaster router pin <provider/model[:thinking]>")
		}
		return routerPin(args[0], time.Now(), out)
	case "unpin":
		if len(args) != 0 {
			return errors.New("usage: quartermaster router unpin")
		}
		return routerPin("", time.Now(), out)
	default:
		return fmt.Errorf("unknown router command %q (%s)", sub, routerUsage)
	}
}

func routerSync(cfg Config, now time.Time, out io.Writer) error {
	if _, err := piExtensionFile(); err != nil {
		return fmt.Errorf("pi extension: %w", err)
	}
	routerPath, err := cfg.writePiRouterConfig()
	if err != nil {
		return fmt.Errorf("pi router config: %w", err)
	}
	if err := writeQuotaSnapshot(now); err != nil {
		return fmt.Errorf("pi quota snapshot: %w", err)
	}
	rc := cfg.routerConfig()
	fmt.Fprintf(out, "synced %s\n", routerPath)
	writeRouterChains(rc, out)
	return nil
}

// writeRouterChains prints the chains, the seats and budget, and any pin.
func writeRouterChains(rc piRouterConfig, out io.Writer) {
	fmt.Fprintf(out, "worker:      %s\n", strings.Join(rc.WorkerModels, " -> "))
	fmt.Fprintf(out, "coordinator: %s\n", strings.Join(rc.CoordinatorModels, " -> "))
	if !rc.Budget.Enabled {
		fmt.Fprintln(out, "budget:      off (every role routes through its worker or coordinator chain)")
	} else {
		fmt.Fprintf(out, "routine:     %s\n", strings.Join(rc.RoutineModels, " -> "))
		frontier := "none"
		if len(rc.Budget.FrontierRoles) > 0 {
			frontier = strings.Join(rc.Budget.FrontierRoles, ", ")
		}
		fmt.Fprintf(out, "seats:       frontier for %s; every other role is routine\n", frontier)
		fmt.Fprintf(out, "budget:      routine work prefers a provider read fresh above %s that lasts until its window resets\n", fmtPct(rc.Budget.ReservePct))
	}
	if rc.Pin != "" {
		fmt.Fprintf(out, "pin:         %s (every role, over the chains, seats and budget; `quartermaster router unpin` clears it)\n", rc.Pin)
	}
}

func routerStatus(cfg Config, now time.Time, out io.Writer) error {
	rc := cfg.routerConfig()
	writeRouterChains(rc, out)
	fmt.Fprintf(out, "thresholds:  switch <= %g%%, recover >= %g%%\n", rc.ThresholdPct, rc.RecoverPct)
	if len(rc.Providers) > 0 {
		fmt.Fprintln(out, "providers:")
		for _, k := range slices.Sorted(maps.Keys(rc.Providers)) {
			p := rc.Providers[k]
			fmt.Fprintf(out, "  %-12s switch <= %g%%, recover >= %g%%\n", k+":", p.ThresholdPct, p.RecoverPct)
		}
	}

	routerPath := piRouterConfigPath()
	syncState := routerSyncState(rc, routerPath)
	// Paths are for when a file needs attention; --json always has them.
	if syncState == "in sync" {
		fmt.Fprintln(out, "router.json: in sync")
	} else {
		fmt.Fprintf(out, "router.json: %s (%s)\n", syncState, routerPath)
	}

	quotaPath := piQuotaSnapshotPath()
	writeQuotaStatus(quotaPath, time.Duration(rc.QuotaMaxAgeSecs)*time.Second, now, out)
	return nil
}

// routerStatusDoc is `quartermaster router status --json`.
type routerStatusDoc struct {
	WorkerModels      []string                          `json:"worker_models"`
	CoordinatorModels []string                          `json:"coordinator_models"`
	RoutineModels     []string                          `json:"routine_models"`
	Budget            piRouterBudget                    `json:"budget"`
	Pin               string                            `json:"pin,omitempty"`
	ThresholdPct      float64                           `json:"threshold_pct"`
	RecoverPct        float64                           `json:"recover_pct"`
	Providers         map[string]piRouterProviderConfig `json:"providers,omitempty"`
	RouterJSON        routerFileStatus                  `json:"router_json"`
	Quota             routerQuotaStatus                 `json:"quota"`
	// Warnings are the budget's: a provider projected to run out before
	// its window resets, or out until it does.
	Warnings []string `json:"warnings,omitempty"`
}

type routerFileStatus struct {
	Path  string `json:"path"`
	State string `json:"state"`
}

type routerQuotaStatus struct {
	Path      string                `json:"path"`
	State     string                `json:"state"` // ok, missing, unreadable, invalid
	UpdatedAt *time.Time            `json:"updated_at,omitempty"`
	Providers []routerQuotaProvider `json:"providers"`
}

// routerQuotaProvider is one provider's reading. State is fresh, stale,
// no_reading or invalid, and Reading folds it: fresh, or unread for the
// rest. Only a fresh reading carries headroom; an unread one counts as none.
// Available is false only when a fresh reading is at or below the
// provider's switch threshold: without one, nothing says the provider is
// spent, so it can still be routed to, though it has no headroom to count.
// Budget is its pace and projected exhaustion, in numbers and plain words.
type routerQuotaProvider struct {
	Name          string      `json:"name"`
	State         string      `json:"state"`
	Reading       string      `json:"reading"`
	HeadroomPct   *float64    `json:"headroom_pct,omitempty"`
	At            *time.Time  `json:"at,omitempty"`
	TightResetsAt *time.Time  `json:"tight_resets_at,omitempty"`
	ThresholdPct  float64     `json:"threshold_pct"`
	Available     bool        `json:"available"`
	Budget        quotaBudget `json:"budget"`
}

func routerStatusJSON(cfg Config, now time.Time, out io.Writer) error {
	rc := cfg.routerConfig()
	routerPath := piRouterConfigPath()
	doc := routerStatusDoc{
		WorkerModels:      rc.WorkerModels,
		CoordinatorModels: rc.CoordinatorModels,
		RoutineModels:     rc.RoutineModels,
		Budget:            rc.Budget,
		Pin:               rc.Pin,
		ThresholdPct:      rc.ThresholdPct,
		RecoverPct:        rc.RecoverPct,
		Providers:         rc.Providers,
		RouterJSON:        routerFileStatus{Path: routerPath, State: routerSyncState(rc, routerPath)},
		Quota:             readRouterQuota(rc, piQuotaSnapshotPath(), now),
	}
	for _, p := range doc.Quota.Providers {
		if w := p.Budget.warning(now, time.Local); w != "" {
			doc.Warnings = append(doc.Warnings, w)
		}
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s\n", b)
	return err
}

// readRouterQuota reads quota.json the way writeQuotaStatus prints it.
func readRouterQuota(rc piRouterConfig, quotaPath string, now time.Time) routerQuotaStatus {
	st := routerQuotaStatus{Path: quotaPath, State: "ok", Providers: []routerQuotaProvider{}}
	b, err := os.ReadFile(quotaPath)
	if err != nil {
		st.State = "unreadable"
		if errors.Is(err, fs.ErrNotExist) {
			st.State = "missing"
		}
		return st
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		st.State = "invalid"
		return st
	}
	if g, ok := raw["generated_at"]; ok {
		var genAt time.Time
		if json.Unmarshal(g, &genAt) == nil && !genAt.IsZero() {
			st.UpdatedAt = &genAt
		}
	}
	maxAge := time.Duration(rc.QuotaMaxAgeSecs) * time.Second
	for _, q := range decodeQuotaProviders(raw) {
		// The quota name's own [agents.pi.router_providers] entry, else the
		// router's aliases for it (anthropic for claude, openai-codex for
		// openai), else the global threshold.
		threshold := routerThresholdFor(rc, q.name)
		if p, ok := rc.Providers[q.name]; ok {
			threshold = p.ThresholdPct
		}
		r := routerQuotaProvider{Name: q.name, ThresholdPct: threshold, Available: true, Reading: quotaBudgetUnread}
		r.Budget = buildQuotaBudget(q.name, q.p, maxAge, now, time.Local)
		switch {
		case q.invalid:
			r.State = "invalid"
		case q.p == nil:
			r.State = "no_reading"
		default:
			at := q.p.At
			r.At, r.TightResetsAt = &at, q.p.TightResetsAt
			r.State = "stale"
			if r.Budget.counted() {
				r.State, r.Reading, r.HeadroomPct = "fresh", "fresh", q.p.HeadroomPct
				r.Available = *q.p.HeadroomPct > threshold
			}
		}
		st.Providers = append(st.Providers, r)
	}
	return st
}

// quotaProviderEntry is one provider of a quota.json, decoded: p is nil
// when it has no reading, and invalid when its entry doesn't parse.
type quotaProviderEntry struct {
	name    string
	p       *quotaSnapshotProvider
	invalid bool
}

// decodeQuotaProviders decodes quota.json's providers: the standard three
// first, then any others sorted by name.
func decodeQuotaProviders(raw map[string]json.RawMessage) []quotaProviderEntry {
	keys := []string{"antigravity", "claude", "openai"}
	var extra []string
	for k := range raw {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || lk == "generated_at" || slices.Contains(keys, lk) {
			continue
		}
		extra = append(extra, k)
	}
	slices.Sort(extra)
	keys = append(keys, extra...)
	out := make([]quotaProviderEntry, 0, len(keys))
	for _, k := range keys {
		e := quotaProviderEntry{name: k}
		if val, ok := raw[k]; ok && len(bytes.TrimSpace(val)) > 0 && string(bytes.TrimSpace(val)) != "null" {
			var p quotaSnapshotProvider
			if err := json.Unmarshal(val, &p); err != nil || p.At.IsZero() {
				e.invalid = true
			} else {
				e.p = &p
			}
		}
		out = append(out, e)
	}
	return out
}

func routerSyncState(want piRouterConfig, path string) string {
	cur, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "missing (run `quartermaster router sync`)"
		}
		return fmt.Sprintf("unreadable (%v)", err)
	}
	var got piRouterConfig
	if err := json.Unmarshal(cur, &got); err != nil {
		return "invalid JSON (run `quartermaster router sync`)"
	}
	wb, err1 := json.Marshal(want)
	gb, err2 := json.Marshal(got)
	if err1 == nil && err2 == nil && bytes.Equal(wb, gb) {
		return "in sync"
	}
	return "out of sync with config.toml (run `quartermaster router sync`)"
}

func writeQuotaStatus(quotaPath string, maxAge time.Duration, now time.Time, out io.Writer) {
	b, err := os.ReadFile(quotaPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(out, "quota.json:  missing (%s)\n", quotaPath)
			return
		}
		fmt.Fprintf(out, "quota.json:  unreadable (%v)\n", err)
		return
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		fmt.Fprintf(out, "quota.json:  invalid JSON (%s)\n", quotaPath)
		return
	}
	var genAt time.Time
	if g, ok := raw["generated_at"]; ok {
		_ = json.Unmarshal(g, &genAt)
	}
	if !genAt.IsZero() {
		fmt.Fprintf(out, "quota.json:  updated %s\n", formatRouterAge(now.Sub(genAt)))
	} else {
		fmt.Fprintf(out, "quota.json:  no timestamp in it (%s)\n", quotaPath)
	}
	// Each provider's budget in plain words: what is left, and whether it
	// lasts until its window resets at this pace. A missing or stale
	// reading is unread, and counts as no headroom.
	var warnings []string
	for _, q := range decodeQuotaProviders(raw) {
		b := buildQuotaBudget(q.name, q.p, maxAge, now, time.Local)
		if q.invalid {
			b = buildQuotaBudget(q.name, &quotaSnapshotProvider{}, maxAge, now, time.Local)
		}
		fmt.Fprintf(out, "  %-12s %s\n", q.name+":", b.detail)
		if w := b.warning(now, time.Local); w != "" {
			warnings = append(warnings, w)
		}
	}
	for _, w := range warnings {
		fmt.Fprintf(out, "warning:     %s\n", w)
	}
}

func formatRouterAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		h := int(d.Hours())
		m := int(d.Minutes()) % 60
		if m == 0 {
			return fmt.Sprintf("%dh ago", h)
		}
		return fmt.Sprintf("%dh%dm ago", h, m)
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// routerModelsKey is the [agents.pi] key `router set <role>` writes.
func routerModelsKey(role string) string {
	switch role {
	case "coordinator":
		return "router_coordinator_models"
	case "routine":
		return "router_routine_models"
	}
	return "router_worker_models"
}

func routerSet(role string, rawModels []string, now time.Time, out io.Writer) error {
	key := routerModelsKey(role)
	for _, m := range rawModels {
		if err := validatePiPhysicalModel(key, m); err != nil {
			return err
		}
	}
	models := dedupePiModels(rawModels)
	if len(models) == 0 {
		return fmt.Errorf("[agents.pi] %s: must list at least one physical model", key)
	}
	var clearedLegacy bool
	cfgPath, routerPath, err := routerEditConfig(now, func(src string) (string, error) {
		updated, cleared, err := updateRouterModelsTOML(src, role, models)
		clearedLegacy = cleared
		return updated, err
	}, func(checkCfg Config) error {
		pc := checkCfg.Agents["pi"]
		got := map[string][]string{"worker": pc.RouterWorkerModels, "coordinator": pc.RouterCoordinatorModels, "routine": pc.RouterRoutineModels}[role]
		if !slices.Equal(got, models) {
			return fmt.Errorf("updated config.toml did not produce expected [agents.pi] %s (check for conflicting dotted keys)", key)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if clearedLegacy {
		legacy := "router_worker_model"
		if role == "coordinator" {
			legacy = "router_coordinator_model"
		}
		fmt.Fprintf(out, "removed conflicting legacy [agents.pi] %s\n", legacy)
	}
	fmt.Fprintf(out, "updated %s ([agents.pi] %s)\n", cfgPath, key)
	fmt.Fprintf(out, "synced %s\n", routerPath)
	fmt.Fprintf(out, "%s: %s\n", role, strings.Join(models, " -> "))
	return nil
}

// routerPin sets [agents.pi] router_pin to model, or clears it when model is
// "", and syncs router.json: a pin routes every role to the one model at the
// next turn boundary, over the chains, seats and budget.
func routerPin(model string, now time.Time, out io.Writer) error {
	line := ""
	if model != "" {
		if err := validatePiPhysicalModel("router_pin", model); err != nil {
			return err
		}
		line = fmt.Sprintf("router_pin = %q\n", model)
	}
	cfgPath, routerPath, err := routerEditConfig(now, func(src string) (string, error) {
		updated, _, err := editPiTOMLKey(src, "router_pin", "", line)
		return updated, err
	}, func(checkCfg Config) error {
		if got := checkCfg.Agents["pi"].RouterPin; got != model {
			return fmt.Errorf("updated config.toml did not produce [agents.pi] router_pin = %q (got %q; check for conflicting dotted keys)", model, got)
		}
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "updated %s ([agents.pi] router_pin)\n", cfgPath)
	fmt.Fprintf(out, "synced %s\n", routerPath)
	if model == "" {
		fmt.Fprintln(out, "unpinned: every role routes through its chain and the budget again")
	} else {
		fmt.Fprintf(out, "pinned: every role routes to %s from its next turn\n", model)
	}
	return nil
}

// routerEditConfig applies edit to config.toml, refuses a result that
// doesn't parse, validate or pass check before touching the file, writes it
// keeping its permissions, and syncs router.json and quota.json from the
// reloaded config.
func routerEditConfig(now time.Time, edit func(src string) (string, error), check func(Config) error) (cfgPath, routerPath string, err error) {
	cfgPath = filepath.Join(configDir(), "config.toml")
	mode := fs.FileMode(0o600)
	var src string
	if fi, err := os.Stat(cfgPath); err == nil {
		mode = fi.Mode().Perm()
		b, rerr := os.ReadFile(cfgPath)
		if rerr != nil {
			return "", "", rerr
		}
		src = string(b)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", "", err
	}

	updated, err := edit(src)
	if err != nil {
		return "", "", err
	}

	// Validate the updated TOML before touching config.toml on disk.
	checkCfg := defaultConfig()
	checkMD, err := toml.Decode(updated, &checkCfg)
	if err != nil {
		return "", "", fmt.Errorf("updated config.toml failed to parse: %w", err)
	}
	// loadConfig would refuse a config whose two spellings of the tasks
	// directory disagree, so refuse it here too, before the file is touched
	// rather than after.
	if err := checkCfg.reconcileConfigNames(&checkMD); err != nil {
		return "", "", fmt.Errorf("updated config.toml failed validation: %w", err)
	}
	if err := checkCfg.validatePiRouter(); err != nil {
		return "", "", fmt.Errorf("updated config.toml failed validation: %w", err)
	}
	if err := check(checkCfg); err != nil {
		return "", "", err
	}

	if err := writeAtomicMode(cfgPath, []byte(updated), mode); err != nil {
		return "", "", err
	}

	reloaded, err := loadConfig()
	if err != nil {
		return "", "", fmt.Errorf("wrote %s but reload failed: %w", cfgPath, err)
	}
	if _, err := piExtensionFile(); err != nil {
		return "", "", fmt.Errorf("pi extension: %w", err)
	}
	routerPath, err = reloaded.writePiRouterConfig()
	if err != nil {
		return "", "", fmt.Errorf("pi router config: %w", err)
	}
	if err := writeQuotaSnapshot(now); err != nil {
		return "", "", fmt.Errorf("pi quota snapshot: %w", err)
	}
	return cfgPath, routerPath, nil
}

// writeAtomicMode atomically writes data to path preserving perm.
func writeAtomicMode(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

type byteSpan struct {
	start int
	end   int
}

// updateRouterModelsTOML surgically updates [agents.pi] router_worker_models
// or router_coordinator_models in src, preserving existing comments, formatting
// and unrelated keys/sections. If the conflicting legacy router_worker_model
// or router_coordinator_model key is present under [agents.pi], it is removed.
func updateRouterModelsTOML(src, role string, models []string) (string, bool, error) {
	key, legacyKey := routerModelsKey(role), ""
	switch role {
	case "worker":
		legacyKey = "router_worker_model"
	case "coordinator":
		legacyKey = "router_coordinator_model"
	}
	return editPiTOMLKey(src, key, legacyKey, formatTOMLStringArray(key, models))
}

// editPiTOMLKey surgically sets [agents.pi] key to the statement formatted
// (one or more whole lines), or removes it when formatted is "", preserving
// comments, formatting and everything else. A legacyKey statement, when
// given and present, is removed (or replaced in place when key is absent).
func editPiTOMLKey(src, key, legacyKey, formatted string) (string, bool, error) {
	// Scan top-level TOML structure to locate [agents.pi] and any target keys.
	inPi := false
	foundPi := false
	piHeaderEnd := -1
	piSectionEnd := len(src)
	var keySpan *byteSpan
	var legacySpan *byteSpan

	for pos := 0; pos < len(src); {
		lineStart := pos
		lineEnd := nextLineEnd(src, pos)
		trimmed := strings.TrimLeft(src[lineStart:lineEnd], " \t")
		if trimmed == "" || trimmed[0] == '#' || trimmed[0] == '\n' || trimmed[0] == '\r' {
			pos = lineEnd
			continue
		}
		if trimmed[0] == '[' {
			tablePath, ok := parseTOMLTableHeader(trimmed)
			if ok {
				if inPi {
					piSectionEnd = lineStart
					inPi = false
				}
				if tablePath == "agents.pi" {
					inPi = true
					foundPi = true
					piHeaderEnd = lineEnd
					piSectionEnd = len(src)
				}
			}
			pos = lineEnd
			continue
		}
		// Assignment statement: find '=' on the first line (outside quotes).
		eqRel := findTOMLEquals(src[lineStart:lineEnd])
		if eqRel < 0 {
			pos = lineEnd
			continue
		}
		stmtEnd := scanTOMLValueEnd(src, lineStart+eqRel+1)
		if inPi {
			kName := parseTOMLSimpleKey(src[lineStart : lineStart+eqRel])
			switch {
			case kName == key:
				s := byteSpan{start: lineStart, end: stmtEnd}
				keySpan = &s
			case legacyKey != "" && kName == legacyKey:
				s := byteSpan{start: lineStart, end: stmtEnd}
				legacySpan = &s
			}
		}
		pos = stmtEnd
	}

	if formatted == "" && (!foundPi || keySpan == nil) {
		return src, false, nil
	}
	if !foundPi {
		var b strings.Builder
		b.WriteString(src)
		if len(src) > 0 {
			if !strings.HasSuffix(src, "\n") {
				b.WriteByte('\n')
			}
			if !strings.HasSuffix(b.String(), "\n\n") {
				b.WriteByte('\n')
			}
		}
		b.WriteString("[agents.pi]\n")
		b.WriteString(formatted)
		return b.String(), false, nil
	}

	type textEdit struct {
		start int
		end   int
		text  string
	}
	var edits []textEdit
	clearedLegacy := false
	switch {
	case keySpan != nil:
		if legacySpan != nil {
			edits = append(edits, textEdit{start: legacySpan.start, end: legacySpan.end, text: ""})
			clearedLegacy = true
		}
		edits = append(edits, textEdit{start: keySpan.start, end: keySpan.end, text: formatted})
	case legacySpan != nil:
		// Replace the conflicting legacy singular key in-place so surrounding
		// comments and layout stay intact.
		edits = append(edits, textEdit{start: legacySpan.start, end: legacySpan.end, text: formatted})
		clearedLegacy = true
	default:
		insertAt := trimTrailingBlankLines(src, piHeaderEnd, piSectionEnd)
		prefix := ""
		if insertAt > 0 && src[insertAt-1] != '\n' {
			prefix = "\n"
		}
		edits = append(edits, textEdit{start: insertAt, end: insertAt, text: prefix + formatted})
	}

	// Apply edits from end to start so earlier byte offsets remain valid.
	slices.SortFunc(edits, func(a, b textEdit) int {
		if a.start != b.start {
			return b.start - a.start
		}
		return b.end - a.end
	})
	out := src
	for _, e := range edits {
		out = out[:e.start] + e.text + out[e.end:]
	}
	return out, clearedLegacy, nil
}

func formatTOMLStringArray(key string, items []string) string {
	if len(items) == 1 {
		return fmt.Sprintf("%s = [%q]\n", key, items[0])
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s = [\n", key)
	for _, item := range items {
		fmt.Fprintf(&b, "  %q,\n", item)
	}
	b.WriteString("]\n")
	return b.String()
}

func nextLineEnd(s string, pos int) int {
	if nl := strings.IndexByte(s[pos:], '\n'); nl >= 0 {
		return pos + nl + 1
	}
	return len(s)
}

func trimTrailingBlankLines(src string, minPos, end int) int {
	cur := end
	for cur > minPos {
		prevStart := strings.LastIndexByte(src[:cur-1], '\n')
		if prevStart < 0 {
			prevStart = 0
		} else {
			prevStart++
		}
		if prevStart < minPos {
			break
		}
		if strings.TrimSpace(src[prevStart:cur]) == "" {
			cur = prevStart
			continue
		}
		break
	}
	return cur
}

// parseTOMLTableHeader parses a `[table]` or `[[array]]` header line and
// returns its dot-joined path (e.g. "agents.pi"). Array headers return "" so
// they close the current table without matching `[agents.pi]`.
func parseTOMLTableHeader(trimmedLine string) (string, bool) {
	if strings.HasPrefix(trimmedLine, "[[") {
		return "", true
	}
	if !strings.HasPrefix(trimmedLine, "[") {
		return "", false
	}
	inDouble, inSingle, esc := false, false, false
	closeIdx := -1
	for i := 1; i < len(trimmedLine); i++ {
		c := trimmedLine[i]
		if esc {
			esc = false
			continue
		}
		if inDouble {
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ']':
			closeIdx = i
		case '#':
			return "", false
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return "", false
	}
	after := strings.TrimSpace(trimmedLine[closeIdx+1:])
	if after != "" && !strings.HasPrefix(after, "#") {
		return "", false
	}
	inner := strings.TrimSpace(trimmedLine[1:closeIdx])
	parts := splitTOMLKeyPath(inner)
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "."), true
}

func splitTOMLKeyPath(s string) []string {
	var parts []string
	for i := 0; i < len(s); {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		var seg string
		switch s[i] {
		case '"':
			j := i + 1
			for j < len(s) && s[j] != '"' {
				if s[j] == '\\' && j+1 < len(s) {
					j += 2
					continue
				}
				j++
			}
			if j >= len(s) {
				return nil
			}
			seg = s[i+1 : j]
			i = j + 1
		case '\'':
			j := i + 1
			for j < len(s) && s[j] != '\'' {
				j++
			}
			if j >= len(s) {
				return nil
			}
			seg = s[i+1 : j]
			i = j + 1
		default:
			j := i
			for j < len(s) && s[j] != '.' && s[j] != ' ' && s[j] != '\t' {
				j++
			}
			seg = s[i:j]
			i = j
		}
		parts = append(parts, seg)
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i < len(s) {
			if s[i] != '.' {
				return nil
			}
			i++
		}
	}
	return parts
}

func findTOMLEquals(line string) int {
	inDouble, inSingle, esc := false, false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if esc {
			esc = false
			continue
		}
		if inDouble {
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return -1
		case '=':
			return i
		}
	}
	return -1
}

func parseTOMLSimpleKey(raw string) string {
	parts := splitTOMLKeyPath(strings.TrimSpace(raw))
	if len(parts) != 1 {
		return ""
	}
	return parts[0]
}

// scanTOMLValueEnd scans from immediately after '=' to the end of the line
// (including its '\n') where the TOML value completes, handling multi-line
// arrays, inline tables, comments, and single/multi-line basic & literal strings.
func scanTOMLValueEnd(src string, start int) int {
	bracketDepth, braceDepth := 0, 0
	inBasic, inMLBasic, inLit, inMLLit, inComment := false, false, false, false, false
	for i := start; i < len(src); i++ {
		c := src[i]
		if inComment {
			if c == '\n' {
				inComment = false
				if bracketDepth == 0 && braceDepth == 0 {
					return i + 1
				}
			}
			continue
		}
		if inMLBasic {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == '"' && i+2 < len(src) && src[i+1] == '"' && src[i+2] == '"' {
				inMLBasic = false
				i += 2
			}
			continue
		}
		if inMLLit {
			if c == '\'' && i+2 < len(src) && src[i+1] == '\'' && src[i+2] == '\'' {
				inMLLit = false
				i += 2
			}
			continue
		}
		if inBasic {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == '"' {
				inBasic = false
			} else if c == '\n' {
				inBasic = false
				if bracketDepth == 0 && braceDepth == 0 {
					return i + 1
				}
			}
			continue
		}
		if inLit {
			if c == '\'' {
				inLit = false
			} else if c == '\n' {
				inLit = false
				if bracketDepth == 0 && braceDepth == 0 {
					return i + 1
				}
			}
			continue
		}
		switch c {
		case '#':
			inComment = true
		case '"':
			if i+2 < len(src) && src[i+1] == '"' && src[i+2] == '"' {
				inMLBasic = true
				i += 2
			} else {
				inBasic = true
			}
		case '\'':
			if i+2 < len(src) && src[i+1] == '\'' && src[i+2] == '\'' {
				inMLLit = true
				i += 2
			} else {
				inLit = true
			}
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case '{':
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
		case '\n':
			if bracketDepth == 0 && braceDepth == 0 {
				return i + 1
			}
		}
	}
	return len(src)
}

// `quartermaster router`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "router", documented: true, Run: func(env commandEnv, args []string) error {
		cfg := env.Cfg
		g, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		return routerCmd(cfg, pos, *g.jsonFlag, os.Stdout)
	}})
}
