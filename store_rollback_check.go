package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// ============================================================================
// quartermaster store rollback-check
// ============================================================================

const storeRollbackCheckUsage = `usage:
  quartermaster store rollback-check [options] [--from-beads DIR] [--from-state DIR]
                                     [--legacy-prefix PREFIX]
                                     [--event-consumer-reset NOTE]
                                     [--user ROLE] [--json]

Run a strictly read-only, fail-closed preflight before rolling back from
[store] backend = "postgres" to "legacy". Never modifies PostgreSQL, .beads/,
or the legacy state directory.

Fails closed unless all preconditions pass:
  1. inflight_runs    Zero non-terminal jobs or delegations in PostgreSQL.
  2. tap_ttl_window   Last PostgreSQL-era write is at least 15m old (tap nonce
                      TTL), with zero unexpired PostgreSQL-era tap nonces and
                      zero active restore tap-nonce windows.
  3. autonomy_parity  PostgreSQL autonomy posture (stop flag, global level,
                      leases, and circuit breakers) matches legacy
                      autonomy.json and autonomy-off.
  4. event_sequence   PostgreSQL event max seq <= legacy events latest_seq, or
                      an explicit consumer reset is documented with
                      --event-consumer-reset NOTE.
  5. task_id_prefixes Every PostgreSQL-era task ID root matches the legacy
                      Beads database prefix (^<prefix>-[0-9a-z]+(\.[0-9]+)*$).

Options are the common store options of quartermaster store help, plus:
  --from-beads DIR             legacy .beads directory (default: $BEADS_DIR or configured repo .beads)
  --from-state DIR             legacy state directory (default: $QUARTERMASTER_STATE_DIR or XDG state dir)
  --legacy-prefix PREFIX       explicit legacy Beads database prefix override
  --event-consumer-reset NOTE  document that integer --since event consumers were reset
  --user ROLE                  explicit PostgreSQL connection role (default: OS cluster admin)
  --json                       emit machine-readable JSON output
`

var storeRollbackLostByDesign = []string{
	"non-exported task mutations (closures and close proofs, field clears, label/dependency removals, forgotten memories, pinned/bead_kind/incarnation metadata; replayed notes are append-only)",
	"sequenced event log (events, event_log_meta; legacy reissues sequence numbers after its pre-cutover latest_seq)",
	"jobs, job events, answer claims, task holds, delegations, and delegation events",
	"operational idempotency keys (qm_core.idempotency_keys)",
	"inbox items, desk events, desk escalations, and desk cursors",
	"outbox messages, channel cursors, and delivery ledger entries (re-derived notifications may re-send)",
	"tap spent nonces and restore tap-nonce rejection windows (replay protection depends on the 15m tap cooldown)",
	"autonomy stop latch, level override, leases, and circuit breakers unless manually reconciled into legacy autonomy.json / autonomy-off",
	"ticker metadata/snapshots, review loops/rounds, verify marks/repos, distillation proposals/scan state, friction reports, audit journal, question cards/milestones, worker messages, signals, resource leases/fences, watches, timers, schedule runs, task snoozes, source health, execution plans, workflows, councils, notification/desktop/inbox-runner/digest/layer-2 singletons, and authority v2 tables (qm_auth.*)",
}

func init() {
	storeSubcommands["rollback-check"] = storeRollbackCheckCmd
}

type storeRollbackCheckOptions struct {
	FromBeads              string
	FromState              string
	LegacyPrefix           string
	EventConsumerResetNote string
	User                   string
}

type storeRollbackCheckReport struct {
	OK                     bool                              `json:"ok"`
	CheckedAt              time.Time                         `json:"checked_at"`
	Paths                  storePaths                        `json:"paths"`
	FromBeads              string                            `json:"from_beads,omitempty"`
	FromState              string                            `json:"from_state"`
	LegacyPrefix           string                            `json:"legacy_prefix,omitempty"`
	LegacyPrefixSource     string                            `json:"legacy_prefix_source,omitempty"`
	LegacyEventLatestSeq   int64                             `json:"legacy_event_latest_seq"`
	LegacyEventHasMeta     bool                              `json:"legacy_event_has_meta"`
	LegacyAutonomy         postgres.RollbackAutonomySnapshot `json:"legacy_autonomy"`
	Postgres               postgres.RollbackSnapshot         `json:"postgres"`
	EventConsumerResetNote string                            `json:"event_consumer_reset_note,omitempty"`
	Checks                 []storeCheckResult                `json:"checks"`
	LostByDesign           []string                          `json:"lost_by_design"`
}

func storeRollbackCheckCmd(e storeOpsEnv, args []string) error {
	e = e.withDefaults()
	fs := flag.NewFlagSet("store rollback-check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf)

	fromBeads := fs.String("from-beads", "", "legacy .beads directory path (default: $BEADS_DIR or configured repo .beads)")
	fromState := fs.String("from-state", "", "legacy state directory path (default: $QUARTERMASTER_STATE_DIR or XDG state dir)")
	legacyPrefix := fs.String("legacy-prefix", "", "explicit legacy Beads database prefix override")
	consumerReset := fs.String("event-consumer-reset", "", "document that integer --since event consumers were reset")
	userFlag := fs.String("user", "", "explicit PostgreSQL connection role")
	asJSON := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeRollbackCheckUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store rollback-check: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store rollback-check takes no positional arguments, got %q", pos)
	}

	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })

	resetNote := strings.TrimSpace(*consumerReset)
	if visited["event-consumer-reset"] && resetNote == "" {
		return emitStoreImportError(e.Stdout, *asJSON, errors.New("store rollback-check: --event-consumer-reset requires a non-empty note documenting which integer --since consumers were reset"))
	}
	explicitPrefix := strings.TrimRight(strings.TrimSpace(*legacyPrefix), "-")
	if visited["legacy-prefix"] && explicitPrefix == "" {
		return emitStoreImportError(e.Stdout, *asJSON, errors.New("store rollback-check: --legacy-prefix must not be empty"))
	}

	report, err := storeRollbackCheck(e, pf, storeRollbackCheckOptions{
		FromBeads:              strings.TrimSpace(*fromBeads),
		FromState:              strings.TrimSpace(*fromState),
		LegacyPrefix:           explicitPrefix,
		EventConsumerResetNote: resetNote,
		User:                   strings.TrimSpace(*userFlag),
	})
	if err != nil {
		return emitStoreImportError(e.Stdout, *asJSON, err)
	}
	if *asJSON {
		_ = emitStoreJSON(e.Stdout, report)
		if !report.OK {
			return &exitError{code: 1}
		}
		return nil
	}
	writeStoreRollbackCheckHuman(e.Stdout, report)
	if !report.OK {
		failed := 0
		for _, c := range report.Checks {
			if !c.OK {
				failed++
			}
		}
		return fmt.Errorf("store rollback-check failed closed (%d precondition(s) failed); do not roll back to legacy until resolved", failed)
	}
	return nil
}

func storeRollbackCheck(e storeOpsEnv, pf storePathFlags, opts storeRollbackCheckOptions) (storeRollbackCheckReport, error) {
	e = e.withDefaults()
	now := e.Now().UTC().Truncate(time.Microsecond)

	statePath := resolveImportStateDir(e, opts.FromState)
	if statePath == "" {
		return storeRollbackCheckReport{}, errors.New("legacy state directory could not be resolved; pass --from-state DIR")
	}
	if fi, err := os.Stat(statePath); err != nil {
		return storeRollbackCheckReport{}, fmt.Errorf("legacy state directory %s: %w", statePath, err)
	} else if !fi.IsDir() {
		return storeRollbackCheckReport{}, fmt.Errorf("legacy state path %s is not a directory", statePath)
	}

	paths, expectedID, err := resolveImportStorePaths(e, pf)
	if err != nil {
		return storeRollbackCheckReport{}, err
	}

	db, err := openImportPostgresDB(e.Ctx, paths, expectedID, opts.User, false)
	if err != nil {
		return storeRollbackCheckReport{}, err
	}
	defer db.Close()

	beadsPath := resolveRollbackBeadsDir(e, opts.FromBeads)
	legacyPrefix, prefixSource, prefixErr := resolveLegacyBeadsPrefixForRollback(
		e.Ctx, e, beadsPath, opts.FromBeads == "", opts.LegacyPrefix,
	)

	pgSnap, err := postgres.InspectRollbackState(e.Ctx, db, postgres.RollbackInspectOptions{
		Now:          func() time.Time { return now },
		LegacyPrefix: legacyPrefix,
		TapTTL:       tapTTL,
	})
	if err != nil {
		return storeRollbackCheckReport{}, err
	}

	legAuto, legAutoErr := readLegacyAutonomyForRollback(statePath)
	legSeq, legHasMeta, legSeqErr := readLegacyEventLatestSeqForRollback(statePath)

	rep := storeRollbackCheckReport{
		CheckedAt:              now,
		Paths:                  paths,
		FromBeads:              beadsPath,
		FromState:              statePath,
		LegacyPrefix:           legacyPrefix,
		LegacyPrefixSource:     prefixSource,
		LegacyEventLatestSeq:   legSeq,
		LegacyEventHasMeta:     legHasMeta,
		LegacyAutonomy:         legAuto,
		Postgres:               pgSnap,
		EventConsumerResetNote: opts.EventConsumerResetNote,
		LostByDesign:           slices.Clone(storeRollbackLostByDesign),
	}

	// 1. In-flight jobs and delegations.
	if len(pgSnap.InFlightRuns) == 0 {
		rep.Checks = append(rep.Checks, storeCheckResult{
			Name:   "inflight_runs",
			OK:     true,
			Detail: "0 non-terminal jobs or delegations in PostgreSQL",
		})
	} else {
		items := make([]string, 0, len(pgSnap.InFlightRuns))
		for _, r := range pgSnap.InFlightRuns {
			items = append(items, fmt.Sprintf("%s:%s(%s)", r.RunKind, r.ID, r.State))
		}
		rep.Checks = append(rep.Checks, storeCheckResult{
			Name:   "inflight_runs",
			OK:     false,
			Detail: fmt.Sprintf("%d non-terminal job(s)/delegation(s) in PostgreSQL: %s", len(pgSnap.InFlightRuns), formatBoundedList(items, 10)),
		})
	}

	// 2. Last PG write age >= 15m (tap nonce TTL) + no unexpired PG-era nonces or active restore tap windows.
	rep.Checks = append(rep.Checks, evaluateRollbackTapTTLCheck(now, pgSnap))

	// 3. Autonomy parity (stop latch, global level, leases, and breakers).
	if legAutoErr != nil {
		rep.Checks = append(rep.Checks, storeCheckResult{
			Name:   "autonomy_parity",
			OK:     false,
			Detail: fmt.Sprintf("read legacy autonomy state: %v", legAutoErr),
		})
	} else if diffs := postgres.DiffAutonomySnapshots(pgSnap.Autonomy, legAuto); len(diffs) > 0 {
		rep.Checks = append(rep.Checks, storeCheckResult{
			Name:   "autonomy_parity",
			OK:     false,
			Detail: fmt.Sprintf("PostgreSQL autonomy differs from legacy autonomy.json/autonomy-off (%s); reconcile legacy autonomy state before rolling back", strings.Join(diffs, "; ")),
		})
	} else {
		rep.Checks = append(rep.Checks, storeCheckResult{
			Name:   "autonomy_parity",
			OK:     true,
			Detail: fmt.Sprintf("PostgreSQL autonomy matches legacy (stopped=%v, level=%s, leases=%d, breakers=%d)", pgSnap.Autonomy.Stopped, formatRollbackLevel(pgSnap.Autonomy.Level), len(pgSnap.Autonomy.Leases), len(pgSnap.Autonomy.Breakers)),
		})
	}

	// 4. Event sequence high-water check vs legacy latest_seq.
	switch {
	case legSeqErr != nil:
		rep.Checks = append(rep.Checks, storeCheckResult{
			Name:   "event_sequence",
			OK:     false,
			Detail: fmt.Sprintf("read legacy event log bounds: %v", legSeqErr),
		})
	case pgSnap.EventMaxSeq <= legSeq:
		rep.Checks = append(rep.Checks, storeCheckResult{
			Name:   "event_sequence",
			OK:     true,
			Detail: fmt.Sprintf("PostgreSQL event max seq %d <= legacy latest_seq %d", pgSnap.EventMaxSeq, legSeq),
		})
	case opts.EventConsumerResetNote != "":
		rep.Checks = append(rep.Checks, storeCheckResult{
			Name:   "event_sequence",
			OK:     true,
			Detail: fmt.Sprintf("PostgreSQL event max seq %d > legacy latest_seq %d; consumer reset documented: %q (legacy will reissue seqs starting at %d)", pgSnap.EventMaxSeq, legSeq, opts.EventConsumerResetNote, legSeq+1),
		})
	default:
		rep.Checks = append(rep.Checks, storeCheckResult{
			Name:   "event_sequence",
			OK:     false,
			Detail: fmt.Sprintf("PostgreSQL event max seq %d > legacy latest_seq %d (legacy will reissue seqs starting at %d, causing integer --since pollers to skip events; reset all integer --since consumers and re-run with --event-consumer-reset \"<note>\")", pgSnap.EventMaxSeq, legSeq, legSeq+1),
		})
	}

	// 5. PG-era task ID prefix parity against legacy Beads database prefix.
	switch {
	case prefixErr != nil:
		rep.Checks = append(rep.Checks, storeCheckResult{
			Name:   "task_id_prefixes",
			OK:     false,
			Detail: prefixErr.Error(),
		})
	case len(pgSnap.MismatchedPrefixIDs) > 0:
		rep.Checks = append(rep.Checks, storeCheckResult{
			Name:   "task_id_prefixes",
			OK:     false,
			Detail: fmt.Sprintf("%d of %d PostgreSQL-era task(s) do not match legacy prefix %q (source=%s): %s", len(pgSnap.MismatchedPrefixIDs), pgSnap.PGEraTaskCount, legacyPrefix, prefixSource, formatBoundedList(pgSnap.MismatchedPrefixIDs, 10)),
		})
	default:
		rep.Checks = append(rep.Checks, storeCheckResult{
			Name:   "task_id_prefixes",
			OK:     true,
			Detail: fmt.Sprintf("all %d PostgreSQL-era task(s) match legacy prefix %q (source=%s)", pgSnap.PGEraTaskCount, legacyPrefix, prefixSource),
		})
	}

	allOK := true
	for _, c := range rep.Checks {
		if !c.OK {
			allOK = false
			break
		}
	}
	rep.OK = allOK
	return rep, nil
}

func evaluateRollbackTapTTLCheck(now time.Time, pgSnap postgres.RollbackSnapshot) storeCheckResult {
	var reasons []string
	if pgSnap.ImportCompletedAt != nil && pgSnap.ImportCompletedAt.After(now) {
		reasons = append(reasons, fmt.Sprintf(
			"latest verified import completed_at %s is %s ahead of local clock %s (fail-closed clock skew)",
			pgSnap.ImportCompletedAt.Format(time.RFC3339), pgSnap.ImportCompletedAt.Sub(now).Round(time.Second), now.Format(time.RFC3339),
		))
	}
	if pgSnap.LastWriteAt != nil {
		age := now.Sub(*pgSnap.LastWriteAt)
		if age < 0 {
			reasons = append(reasons, fmt.Sprintf(
				"last PostgreSQL write timestamp %s (source=%s) is %s ahead of local clock %s (fail-closed clock skew)",
				pgSnap.LastWriteAt.Format(time.RFC3339), pgSnap.LastWriteSource, (-age).Round(time.Second), now.Format(time.RFC3339),
			))
		} else if age < tapTTL {
			rem := (tapTTL - age).Round(time.Second)
			if rem < time.Second {
				rem = time.Second
			}
			reasons = append(reasons, fmt.Sprintf(
				"last PostgreSQL write was %s ago at %s (source=%s); keep tap server down for at least %s more (%s tap nonce TTL)",
				age.Round(time.Second), pgSnap.LastWriteAt.Format(time.RFC3339), pgSnap.LastWriteSource, rem, tapTTL,
			))
		}
	}
	if pgSnap.ActiveTapNonceCount > 0 {
		expStr := ""
		if pgSnap.ActiveTapNonceMaxExp != nil {
			expStr = fmt.Sprintf(" (latest expires_at=%s)", pgSnap.ActiveTapNonceMaxExp.Format(time.RFC3339))
		}
		reasons = append(reasons, fmt.Sprintf(
			"%d unexpired PostgreSQL-era tap nonce(s) remain replayable in legacy%s",
			pgSnap.ActiveTapNonceCount, expStr,
		))
	}
	if pgSnap.ActiveTapWindowCount > 0 {
		reasons = append(reasons, fmt.Sprintf(
			"%d active restore tap-nonce rejection window(s) in qm_core.tap_nonce_windows would be lost on rollback",
			pgSnap.ActiveTapWindowCount,
		))
	}
	if len(reasons) > 0 {
		return storeCheckResult{
			Name:   "tap_ttl_window",
			OK:     false,
			Detail: strings.Join(reasons, "; "),
		}
	}
	if pgSnap.LastWriteAt == nil {
		return storeCheckResult{
			Name:   "tap_ttl_window",
			OK:     true,
			Detail: fmt.Sprintf("no PostgreSQL-era writes after cutoff (%s) and 0 unexpired tap nonces", pgSnap.CutoffSource),
		}
	}
	age := now.Sub(*pgSnap.LastWriteAt).Round(time.Second)
	return storeCheckResult{
		Name:   "tap_ttl_window",
		OK:     true,
		Detail: fmt.Sprintf("last PostgreSQL write was %s ago at %s (source=%s, >= %s tap TTL) and 0 unexpired tap nonces", age, pgSnap.LastWriteAt.Format(time.RFC3339), pgSnap.LastWriteSource, tapTTL),
	}
}

func resolveRollbackBeadsDir(e storeOpsEnv, flagVal string) string {
	if v := strings.TrimSpace(flagVal); v != "" {
		return filepath.Clean(v)
	}
	if e.Platform.getenv != nil {
		if v := strings.TrimSpace(e.Platform.getenv("BEADS_DIR")); v != "" {
			return filepath.Clean(v)
		}
	}
	if v := strings.TrimSpace(e.Cfg.BeadsDir); v != "" {
		return filepath.Clean(v)
	}
	if v := strings.TrimSpace(e.Cfg.Repo); v != "" {
		cand := filepath.Join(v, ".beads")
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			return cand
		}
	}
	return resolveImportBeadsDir(e, "")
}

func resolveLegacyBeadsPrefixForRollback(ctx context.Context, e storeOpsEnv, beadsDir string, allowAmbientEnv bool, flagPrefix string) (string, string, error) {
	if p := strings.TrimRight(strings.TrimSpace(flagPrefix), "-"); p != "" {
		return p, "flag", nil
	}
	if beadsDir == "" {
		return "", "", errors.New("legacy .beads directory not found; pass --from-beads DIR or --legacy-prefix PREFIX")
	}
	if fi, err := os.Stat(beadsDir); err != nil {
		return "", "", fmt.Errorf("legacy .beads directory %s: %w", beadsDir, err)
	} else if !fi.IsDir() {
		return "", "", fmt.Errorf("legacy .beads path %s is not a directory", beadsDir)
	}

	// Prefer direct read-only Dolt SQL query when server mode is configured and reachable.
	if cfg, ok := resolveDoltServerConfig(beadsDir, allowAmbientEnv); ok {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		conn, err := dialMySQL(probeCtx, cfg)
		cancel()
		if err == nil {
			defer func() { _ = conn.Close() }()
			rows, qerr := conn.query("SELECT value FROM config WHERE `key` = 'issue_prefix' LIMIT 1")
			if qerr != nil {
				return "", "", fmt.Errorf("query legacy Dolt issue_prefix: %w", qerr)
			}
			if len(rows) > 0 && len(rows[0]) > 0 && rows[0][0].valid {
				if p := strings.TrimRight(strings.TrimSpace(rows[0][0].val), "-"); p != "" {
					return p, "dolt-server", nil
				}
			}
			return "", "", fmt.Errorf("legacy Dolt database at %s has no issue_prefix configured; pass --legacy-prefix PREFIX", beadsDir)
		}
	}

	bdBin, err := realBDBinaryForRollback(e)
	if err != nil {
		return "", "", fmt.Errorf("resolve real bd binary to read legacy issue_prefix from %s: %w (pass --legacy-prefix PREFIX to override)", beadsDir, err)
	}

	// First try structured JSON via `bd --readonly info --json`.
	infoOut, infoErr := runReadOnlyBDForRollback(ctx, bdBin, beadsDir, allowAmbientEnv, "info", "--json")
	if infoErr == nil {
		var info struct {
			Config map[string]string `json:"config"`
		}
		if jerr := json.Unmarshal(bytes.TrimSpace(infoOut), &info); jerr == nil {
			if p := strings.TrimRight(strings.TrimSpace(info.Config["issue_prefix"]), "-"); p != "" {
				return p, "bd-cli", nil
			}
		}
	}

	// Fallback to `bd --readonly config get issue_prefix`.
	cfgOut, cfgErr := runReadOnlyBDForRollback(ctx, bdBin, beadsDir, allowAmbientEnv, "config", "get", "issue_prefix")
	if cfgErr == nil {
		raw := strings.TrimSpace(string(cfgOut))
		if raw != "" && !strings.EqualFold(raw, "(not set)") && !strings.EqualFold(raw, "null") {
			if p := strings.TrimRight(raw, "-"); p != "" {
				return p, "bd-cli", nil
			}
		}
	}

	detail := cfgErr
	if detail == nil {
		detail = infoErr
	}
	if detail != nil {
		return "", "", fmt.Errorf("read legacy Beads issue_prefix from %s via %s --readonly: %w (pass --legacy-prefix PREFIX if running without bd)", beadsDir, bdBin, detail)
	}
	return "", "", fmt.Errorf("legacy Beads database at %s returned empty issue_prefix; pass --legacy-prefix PREFIX", beadsDir)
}

func realBDBinaryForRollback(e storeOpsEnv) (string, error) {
	pathEnv := os.Getenv("PATH")
	if e.Platform.getenv != nil {
		if v := e.Platform.getenv("PATH"); v != "" {
			pathEnv = v
		}
	}
	shims := filepath.Clean(shimDir())
	if d, err := filepath.EvalSymlinks(shims); err == nil {
		shims = d
	}
	bdShims := filepath.Clean(bdShimDir())
	if d, err := filepath.EvalSymlinks(bdShims); err == nil {
		bdShims = d
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		if d, err := filepath.EvalSymlinks(dir); err == nil {
			dir = d
		}
		cleanDir := filepath.Clean(dir)
		if cleanDir == shims || cleanDir == bdShims {
			continue
		}
		cand := filepath.Join(dir, "bd")
		fi, err := os.Stat(cand)
		if err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 || isShim(cand) {
			continue
		}
		return cand, nil
	}
	return "", fmt.Errorf("no real bd binary on PATH outside quartermaster shims")
}

func runReadOnlyBDForRollback(ctx context.Context, bdBin, beadsDir string, allowAmbientEnv bool, args ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	full := append([]string{"--readonly"}, args...)
	cmd := exec.CommandContext(runCtx, bdBin, full...)
	env := os.Environ()
	filtered := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, "BEADS_DIR=") {
			continue
		}
		// When --from-beads was explicitly supplied, scrub all ambient BEADS_*
		// and BD_* overrides (such as BEADS_DOLT_SERVER_MODE/HOST/PORT/DATABASE)
		// so real bd inspects only the target beadsDir instead of an ambient
		// Dolt server or alternate database.
		if !allowAmbientEnv && (strings.HasPrefix(kv, "BEADS_") || strings.HasPrefix(kv, "BD_")) {
			continue
		}
		filtered = append(filtered, kv)
	}
	filtered = append(filtered, "BEADS_DIR="+beadsDir)
	cmd.Env = filtered
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("bd %s: %w: %s", strings.Join(full, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// readLegacyAutonomyForRollback reads <stateDir>/autonomy.json and
// <stateDir>/autonomy-off strictly from disk without consulting Postgres or
// mutating any files.
func readLegacyAutonomyForRollback(statePath string) (postgres.RollbackAutonomySnapshot, error) {
	var snap postgres.RollbackAutonomySnapshot

	autoPath := filepath.Join(statePath, "autonomy.json")
	raw, err := os.ReadFile(autoPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return postgres.RollbackAutonomySnapshot{}, fmt.Errorf("read %s: %w", autoPath, err)
	}
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var st store.AutonomyState
		if jerr := json.Unmarshal(raw, &st); jerr != nil {
			return postgres.RollbackAutonomySnapshot{}, fmt.Errorf("parse %s: %w", autoPath, jerr)
		}
		snap.HasConfig = true
		snap.HasSavedState = true
		snap.Level = st.Level
		if len(st.Leases) > 0 {
			snap.Leases = make(map[string]store.AutonomyLease, len(st.Leases))
			for k, v := range st.Leases {
				v.Until = v.Until.UTC().Truncate(time.Microsecond)
				snap.Leases[k] = v
			}
		}
		if len(st.Breakers) > 0 {
			snap.Breakers = make(map[string]store.AutonomyBreaker, len(st.Breakers))
			for k, v := range st.Breakers {
				v.At = v.At.UTC().Truncate(time.Microsecond)
				snap.Breakers[k] = v
			}
		}
	}

	stopPath := filepath.Join(statePath, "autonomy-off")
	if fi, serr := os.Stat(stopPath); serr == nil {
		snap.HasConfig = true
		snap.Stopped = true
		t := fi.ModTime().UTC().Truncate(time.Microsecond)
		snap.StoppedAt = &t
	} else if !errors.Is(serr, fs.ErrNotExist) {
		return postgres.RollbackAutonomySnapshot{}, fmt.Errorf("stat %s: %w", stopPath, serr)
	}
	return snap, nil
}

// readLegacyEventLatestSeqForRollback reads legacy <stateDir>/events bounds
// directly from disk (meta.json, seg-*.jsonl, log.jsonl) without consulting
// Postgres or creating any files/locks.
func readLegacyEventLatestSeqForRollback(statePath string) (int64, bool, error) {
	dir := filepath.Join(statePath, "events")
	fi, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("stat %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return 0, false, fmt.Errorf("%s is not a directory", dir)
	}

	// Acquire a shared read lock only when the lock file already exists on disk.
	lockPath := filepath.Join(dir, "lock")
	if lf, lerr := os.Open(lockPath); lerr == nil {
		defer lf.Close()
		if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_SH); err != nil {
			return 0, false, fmt.Errorf("lock %s: %w", lockPath, err)
		}
		defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	} else if !errors.Is(lerr, fs.ErrNotExist) {
		return 0, false, fmt.Errorf("open %s: %w", lockPath, lerr)
	}

	var latest int64
	hasMeta := false
	metaPath := filepath.Join(dir, "meta.json")
	if b, merr := os.ReadFile(metaPath); merr == nil {
		if len(bytes.TrimSpace(b)) > 0 {
			var m eventLogMeta
			if jerr := json.Unmarshal(b, &m); jerr != nil {
				return 0, false, fmt.Errorf("parse %s: %w", metaPath, jerr)
			}
			if m.V != eventLogVersion {
				return 0, false, fmt.Errorf("%s: unsupported event log meta version %d", metaPath, m.V)
			}
			if m.LatestSeq < 0 {
				return 0, false, fmt.Errorf("%s: invalid negative latest_seq %d", metaPath, m.LatestSeq)
			}
			hasMeta = true
			latest = m.LatestSeq
		}
	} else if !errors.Is(merr, fs.ErrNotExist) {
		return 0, false, fmt.Errorf("read %s: %w", metaPath, merr)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, false, fmt.Errorf("read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		m := eventLogSegRE.FindStringSubmatch(ent.Name())
		if m == nil {
			continue
		}
		first, err1 := strconv.ParseInt(m[1], 10, 64)
		last, err2 := strconv.ParseInt(m[2], 10, 64)
		if err1 != nil || err2 != nil || first <= 0 || last < first {
			continue
		}
		if last > latest {
			latest = last
		}
	}

	logPath := filepath.Join(dir, "log.jsonl")
	f, err := os.Open(logPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return latest, hasMeta, nil
		}
		return 0, false, fmt.Errorf("open %s: %w", logPath, err)
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 64*1024)
	for {
		line, rerr := r.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var ev struct {
				Seq int64 `json:"seq"`
			}
			if jerr := json.Unmarshal(trimmed, &ev); jerr != nil {
				return 0, false, fmt.Errorf("parse %s: %w", logPath, jerr)
			}
			if ev.Seq <= 0 {
				return 0, false, fmt.Errorf("%s: event missing positive seq", logPath)
			}
			if ev.Seq > latest {
				latest = ev.Seq
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return 0, false, fmt.Errorf("read %s: %w", logPath, rerr)
		}
	}
	return latest, hasMeta, nil
}

func writeStoreRollbackCheckHuman(w io.Writer, rep storeRollbackCheckReport) {
	status := "FAIL (NO-GO)"
	if rep.OK {
		status = "PASS (GO — lossy by design for operational/authority classes)"
	}
	fmt.Fprintf(w, "store rollback-check: %s\n", status)
	for _, c := range rep.Checks {
		mark := "PASS"
		if !c.OK {
			mark = "FAIL"
		}
		fmt.Fprintf(w, "[%s] %s: %s\n", mark, c.Name, c.Detail)
	}
	writeRollbackAutonomySummary(w, "postgres autonomy", rep.Postgres.Autonomy)
	if !rep.Postgres.CanReadAuth {
		fmt.Fprintf(w, "note: role %q lacks USAGE on schema qm_auth; qm_auth.* write timestamps were not inspected (use the default cluster admin role or --user qm_backup for full qm_auth coverage)\n", rep.Postgres.Role)
	}
}

func writeRollbackAutonomySummary(w io.Writer, label string, a postgres.RollbackAutonomySnapshot) {
	fmt.Fprintf(w, "%s: level=%s stopped=%v leases=%d breakers=%d\n",
		label, formatRollbackLevel(a.Level), a.Stopped, len(a.Leases), len(a.Breakers))
	if len(a.Leases) > 0 {
		scopes := slices.Sorted(maps.Keys(a.Leases))
		for _, s := range scopes {
			l := a.Leases[s]
			name := s
			if name == "" {
				name = "<global>"
			}
			fmt.Fprintf(w, "  lease %s: level=%d until=%s prev=%s\n",
				name, l.Level, l.Until.UTC().Format(time.RFC3339), formatRollbackLevel(l.Prev))
		}
	}
	if len(a.Breakers) > 0 {
		scopes := slices.Sorted(maps.Keys(a.Breakers))
		for _, s := range scopes {
			b := a.Breakers[s]
			name := s
			if name == "" {
				name = "<global>"
			}
			fmt.Fprintf(w, "  breaker %s: at=%s reason=%q\n",
				name, b.At.UTC().Format(time.RFC3339), b.Reason)
		}
	}
}

func formatRollbackLevel(v *int) string {
	if v == nil {
		return "unset"
	}
	return strconv.Itoa(*v)
}

func formatBoundedList(items []string, limit int) string {
	sorted := slices.Clone(items)
	sort.Strings(sorted)
	if len(sorted) <= limit {
		return strings.Join(sorted, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(sorted[:limit], ", "), len(sorted)-limit)
}
