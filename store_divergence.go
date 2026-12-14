package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/importer"
)

// ============================================================================
// quartermaster store divergence
// ============================================================================

const storeDivergenceUsage = `usage:
  quartermaster store divergence [options] [--from-beads DIR] [--from-state DIR]
                                 [--from-snapshot] [--allow-domain DOMAIN,...]
                                 [--no-default-allowlist] [--user ROLE] [--json]

Run a strictly read-only post-cutover divergence check comparing every
PostgreSQL domain against the verified import baseline recorded in
qm_core.store_import_runs and reconstructed from the frozen legacy source.
Never modifies PostgreSQL, .beads/, or the legacy state directory.

Per-domain rows created, updated, and deleted in PostgreSQL are reported across
all qm_core and qm_auth domains. Built-in health/heartbeat noise domains
(source_health, ticker_heartbeat) are allowlisted by default and reported
separately from substantive operational divergence.

Exits 0 when the baseline matches and zero substantive domains diverged (even
if allowlisted noise domains changed). Exits non-zero when substantive
divergence is present or baseline verification fails.

Options are the common store options of quartermaster store help, plus:
  --from-beads DIR           frozen legacy .beads directory (default: $BEADS_DIR or configured repo .beads)
  --from-state DIR           frozen legacy state directory (default: $QUARTERMASTER_STATE_DIR or XDG state dir)
  --from-snapshot            allow copied offline snapshot mtime drift while enforcing exact baseline parity hashes
  --allow-domain NAME[,...]  additional domain(s) to treat as allowlisted noise (repeatable)
  --no-default-allowlist     do not automatically allowlist built-in health/heartbeat noise domains
  --user ROLE                explicit PostgreSQL connection role (default: OS cluster admin; qm_backup supported)
  --json                     emit machine-readable JSON output
`

func init() {
	storeSubcommands["divergence"] = storeDivergenceCmd
}

type divergenceAllowDomainFlag struct {
	values []string
}

func (f *divergenceAllowDomainFlag) String() string {
	return strings.Join(f.values, ",")
}

func (f *divergenceAllowDomainFlag) Set(raw string) error {
	parts := strings.Split(raw, ",")
	added := 0
	for _, p := range parts {
		v := strings.TrimSpace(p)
		if v == "" {
			return errors.New("--allow-domain must not contain empty domain names")
		}
		f.values = append(f.values, v)
		added++
	}
	if added == 0 {
		return errors.New("--allow-domain requires a non-empty domain name")
	}
	return nil
}

func storeDivergenceCmd(e storeOpsEnv, args []string) error {
	explicitNow := e.Now
	e = e.withDefaults()
	fs := flag.NewFlagSet("store divergence", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf)

	fromBeads := fs.String("from-beads", "", "frozen legacy .beads directory path")
	fromState := fs.String("from-state", "", "frozen legacy state directory path")
	fromSnapshot := fs.Bool("from-snapshot", false, "allow offline snapshot mtime drift while enforcing baseline parity hashes")
	var allowDomains divergenceAllowDomainFlag
	fs.Var(&allowDomains, "allow-domain", "additional allowlisted noise domain (repeatable or comma-separated)")
	noDefaultAllow := fs.Bool("no-default-allowlist", false, "disable built-in health/heartbeat noise allowlist")
	userFlag := fs.String("user", "", "explicit PostgreSQL connection role")
	asJSON := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeDivergenceUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store divergence: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store divergence takes no positional arguments, got %q", pos)
	}

	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	if visited["from-beads"] && strings.TrimSpace(*fromBeads) == "" {
		return emitStoreImportError(e.Stdout, *asJSON, errors.New("store divergence: --from-beads must not be empty"))
	}
	if visited["from-state"] && strings.TrimSpace(*fromState) == "" {
		return emitStoreImportError(e.Stdout, *asJSON, errors.New("store divergence: --from-state must not be empty"))
	}

	knownDomains := importer.AllDivergenceDomains()
	for _, d := range allowDomains.values {
		if !slices.Contains(knownDomains, d) {
			return emitStoreImportError(e.Stdout, *asJSON, fmt.Errorf("store divergence: %w: unknown --allow-domain %q", store.ErrInvalidInput, d))
		}
	}

	explicitBeads := strings.TrimSpace(*fromBeads)
	if explicitBeads != "" {
		cleaned := filepath.Clean(explicitBeads)
		if fi, serr := os.Stat(cleaned); serr != nil {
			return emitStoreImportError(e.Stdout, *asJSON, fmt.Errorf("store divergence: --from-beads %s: %w", cleaned, serr))
		} else if !fi.IsDir() {
			return emitStoreImportError(e.Stdout, *asJSON, fmt.Errorf("store divergence: --from-beads %s is not a directory", cleaned))
		}
		explicitBeads = cleaned
	}

	statePath := resolveImportStateDir(e, *fromState)
	if statePath == "" {
		return emitStoreImportError(e.Stdout, *asJSON, errors.New("store divergence: legacy state directory could not be resolved; pass --from-state DIR"))
	}
	if fi, serr := os.Stat(statePath); serr != nil {
		return emitStoreImportError(e.Stdout, *asJSON, fmt.Errorf("store divergence: legacy state directory %s: %w", statePath, serr))
	} else if !fi.IsDir() {
		return emitStoreImportError(e.Stdout, *asJSON, fmt.Errorf("store divergence: legacy state path %s is not a directory", statePath))
	}

	paths, expectedID, err := resolveImportStorePaths(e, pf)
	if err != nil {
		return emitStoreImportError(e.Stdout, *asJSON, err)
	}
	db, err := openImportPostgresDB(e.Ctx, paths, expectedID, strings.TrimSpace(*userFlag), true)
	if err != nil {
		return emitStoreImportError(e.Stdout, *asJSON, err)
	}
	defer db.Close()

	beadsPath := explicitBeads
	allowAmbientBeadsEnv := false
	if beadsPath == "" {
		beadsPath = resolveImportBeadsDir(e, "")
		allowAmbientBeadsEnv = true
	}

	var reader importer.BeadsReader
	if beadsPath != "" {
		reader = buildLegacyBeadsReader(e.Ctx, beadsPath, allowAmbientBeadsEnv)
	}

	rep, err := importer.DetectDivergence(e.Ctx, db, importer.DivergenceOptions{
		FromBeads:          beadsPath,
		FromState:          statePath,
		FromSnapshot:       *fromSnapshot,
		BeadsReader:        reader,
		ScrubBeadsEnv:      !allowAmbientBeadsEnv,
		AllowDomains:       allowDomains.values,
		NoDefaultAllowlist: *noDefaultAllow,
		Now:                explicitNow,
	})
	if err != nil {
		return emitStoreImportError(e.Stdout, *asJSON, err)
	}

	if *asJSON {
		_ = emitStoreJSON(e.Stdout, rep)
		if !rep.OK {
			return &exitError{code: 1}
		}
		return nil
	}
	writeStoreDivergenceHuman(e.Stdout, rep)
	if !rep.OK {
		return fmt.Errorf("%w: %d substantive domain(s) changed (%s)",
			importer.ErrPostCutoverDivergence,
			rep.Summary.SubstantiveDivergedCount,
			strings.Join(rep.Summary.SubstantiveDivergedNames, ", "))
	}
	return nil
}

func writeStoreDivergenceHuman(w io.Writer, rep importer.DivergenceReport) {
	status := "CLEAN (no substantive divergence)"
	if !rep.OK {
		status = fmt.Sprintf("DIVERGED (%d substantive domain(s))", rep.Summary.SubstantiveDivergedCount)
	}
	fmt.Fprintf(w, "store divergence: %s\n", status)
	fmt.Fprintf(w, "  baseline:   import_run=%d installation_id=%s completed_at=%s role=%s\n",
		rep.Baseline.ImportRunID,
		rep.Baseline.InstallationID,
		rep.Baseline.CompletedAt.UTC().Format(time.RFC3339),
		rep.Role,
	)
	fmt.Fprintf(w, "  integrity:  parity_verified=%v beads_fp_match=%v state_fp_match=%v\n",
		rep.Baseline.BaselineParityVerified,
		rep.Baseline.BeadsFingerprintMatch,
		rep.Baseline.StateFingerprintMatch,
	)
	allowDisplay := "none"
	if len(rep.Allowlist) > 0 {
		allowDisplay = strings.Join(rep.Allowlist, ", ")
	}
	fmt.Fprintf(w, "  allowlist:  %s\n", allowDisplay)
	fmt.Fprintf(w, "  summary:    domains=%d unchanged=%d substantive=%d (+%d ~%d -%d rows) allowlisted_noise=%d (+%d ~%d -%d rows)\n",
		rep.Summary.TotalDomains,
		rep.Summary.UnchangedDomains,
		rep.Summary.SubstantiveDivergedCount,
		rep.Summary.SubstantiveRowsCreated,
		rep.Summary.SubstantiveRowsUpdated,
		rep.Summary.SubstantiveRowsDeleted,
		rep.Summary.AllowlistedDivergedCount,
		rep.Summary.AllowlistedRowsCreated,
		rep.Summary.AllowlistedRowsUpdated,
		rep.Summary.AllowlistedRowsDeleted,
	)

	if len(rep.SubstantiveDomains) > 0 {
		fmt.Fprintln(w, "substantive divergence:")
		for _, d := range rep.SubstantiveDomains {
			writeDomainDivergenceLine(w, d)
		}
	}
	if len(rep.AllowlistedDomains) > 0 {
		fmt.Fprintln(w, "allowlisted noise (separate from substantive divergence):")
		for _, d := range rep.AllowlistedDomains {
			writeDomainDivergenceLine(w, d)
		}
	}
}

func writeDomainDivergenceLine(w io.Writer, d importer.DomainDivergence) {
	fmt.Fprintf(w, "  %s (%s): baseline=%d current=%d created=%d updated=%d deleted=%d\n",
		d.Domain, d.Table, d.BaselineRows, d.CurrentRows, d.CreatedCount, d.UpdatedCount, d.DeletedCount)
	if len(d.Created) > 0 {
		fmt.Fprintf(w, "    created: %s\n", formatBoundedList(d.Created, 10))
	}
	if len(d.Updated) > 0 {
		fmt.Fprintf(w, "    updated: %s\n", formatBoundedList(d.Updated, 10))
	}
	if len(d.Deleted) > 0 {
		fmt.Fprintf(w, "    deleted: %s\n", formatBoundedList(d.Deleted, 10))
	}
}

func formatBoundedList(items []string, limit int) string {
	sorted := slices.Clone(items)
	sort.Strings(sorted)
	if len(sorted) <= limit {
		return strings.Join(sorted, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(sorted[:limit], ", "), len(sorted)-limit)
}
