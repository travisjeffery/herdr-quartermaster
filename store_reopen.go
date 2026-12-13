package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// quartermaster store reopen: the restore/reopen barrier.
//
// Writer roles refuse to connect while the store is behind a barrier: after
// `store reopen fence`, or whenever the cluster incarnation the store is bound
// to changed (a dump restore, archive recovery onto a new timeline). Writers
// come back only through `store reopen verify` and `store reopen release`,
// against a frontier recorded outside PGDATA in the reopen journal. See
// docs/store-restore-reopen.md.

const storeReopenUsage = `usage:
  quartermaster store reopen status [options] [--json]
  quartermaster store reopen fence [options] [--reason TEXT] [--json]
  quartermaster store reopen record-frontier [options] [--json]
  quartermaster store reopen verify [options] [--json]
  quartermaster store reopen release [options] --barrier ID [--json]

Hold writers behind a restore barrier and reopen them only after the store
is proven to hold every acknowledged write.

  status            show the bound and live cluster incarnation, the open
                    barrier, writer sessions and the latest recorded frontier
  fence             open a barrier and disconnect every writer session
  record-frontier   record the exact frontier of the fenced store in the
                    journal (only on the incarnation that took the writes)
  verify            compare the store with the latest fresh frontier; on a
                    mismatch report the uncovered interval and stay fenced
  release           re-verify, then in one transaction rotate the event
                    epoch, bump schema_epoch, stop autonomy, drop autonomy
                    leases, reapply breakers, reject tap nonces from the
                    uncovered window, rebind and reopen writers

Options are the store options of quartermaster store help, plus:
  --user ROLE      cluster admin role (default: the OS user)
  The authoritative journal is fixed at <config-dir>/reopen-journal.jsonl.
`

const storeReopenJournalName = "reopen-journal.jsonl"

var (
	storeReopenHooksMu sync.Mutex
	storeReopenHooks   []postgres.RestoreHook
)

// registerStoreReopenHook adds a restore hook to every `store reopen verify`
// and `store reopen release`. Hooks take part in the release transaction and
// any error keeps writers fenced.
func registerStoreReopenHook(h postgres.RestoreHook) {
	storeReopenHooksMu.Lock()
	defer storeReopenHooksMu.Unlock()
	storeReopenHooks = append(storeReopenHooks, h)
}

func registeredStoreReopenHooks() []postgres.RestoreHook {
	storeReopenHooksMu.Lock()
	defer storeReopenHooksMu.Unlock()
	return append([]postgres.RestoreHook(nil), storeReopenHooks...)
}

func init() {
	storeSubcommands["reopen"] = storeReopenCmd
	registerStoreReopenHook(eventCursorRefusalHook{})
}

func storeReopenCmd(e storeOpsEnv, args []string) error {
	e = e.withDefaults()
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprint(e.Stdout, storeReopenUsage)
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "status", "fence", "record-frontier", "verify", "release":
	default:
		return fmt.Errorf("unknown store reopen subcommand %q (status, fence, record-frontier, verify, release, help)", sub)
	}
	fs := flag.NewFlagSet("store reopen "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf)
	userFlag := fs.String("user", "", "cluster admin role")
	reason := fs.String("reason", "", "why writers are fenced (fence)")
	barrier := fs.String("barrier", "", "barrier to release (release)")
	asJSON := fs.Bool("json", false, "emit JSON output")
	pos, err := interspersed(fs, rest)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeReopenUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store reopen %s: %w", sub, err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store reopen %s takes no positional arguments, got %q", sub, pos)
	}
	if sub == "release" && strings.TrimSpace(*barrier) == "" {
		return errors.New("store reopen release: --barrier ID is required (see `store reopen status`)")
	}

	r, closeDB, err := openStoreReopener(e, pf, strings.TrimSpace(*userFlag))
	if err != nil {
		return emitStoreReopenError(e.Stdout, *asJSON, err)
	}
	defer closeDB()
	ctx := e.Ctx

	var (
		out    any
		runErr error
	)
	switch sub {
	case "status":
		out, runErr = r.Status(ctx)
	case "fence":
		out, runErr = r.Fence(ctx, *reason)
	case "record-frontier":
		f, sum, ferr := r.RecordFrontier(ctx)
		out, runErr = storeReopenFrontierResult{SHA256: sum, Frontier: f}, ferr
	case "verify":
		out, runErr = r.Verify(ctx)
	case "release":
		out, runErr = r.Release(ctx, *barrier)
	}
	return emitStoreReopenResult(e.Stdout, sub, out, runErr, *asJSON)
}

type storeReopenFrontierResult struct {
	SHA256   string            `json:"sha256"`
	Frontier postgres.Frontier `json:"frontier"`
}

func openStoreReopener(e storeOpsEnv, pf storePathFlags, role string) (*postgres.Reopener, func(), error) {
	paths, expectedID, err := resolveImportStorePaths(e, pf)
	if err != nil {
		return nil, nil, err
	}
	if expectedID == "" {
		return nil, nil, fmt.Errorf("%w: no Postgres store at %s (run `quartermaster store init`)", store.ErrUnavailable, filepath.Dir(paths.ClusterMetaPath()))
	}
	journalPath := filepath.Join(paths.ConfigDir, storeReopenJournalName)
	journal, err := postgres.OpenReopenJournal(journalPath, paths.PGData)
	if err != nil {
		return nil, nil, err
	}
	openCtx, cancel := context.WithTimeout(e.Ctx, 15*time.Second)
	defer cancel()
	db, err := postgres.Open(openCtx, postgres.Config{
		SocketDir:              paths.SocketDir,
		Port:                   paths.Port,
		Database:               paths.Database,
		Role:                   role,
		ExpectedInstallationID: expectedID,
		ExpectedPGData:         paths.PGData,
		RequireIdentityTable:   true,
		ApplicationName:        "quartermaster-store-reopen",
		MaxConns:               4,
	})
	if err != nil {
		return nil, nil, err
	}
	hooks := registeredStoreReopenHooks()
	witnessDir, err := resolveAuthorityWitnessDir("", e.Cfg.Store, e.Platform.getenv)
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	r, err := postgres.NewReopener(db, postgres.ReopenOptions{
		Journal: journal,
		Hooks:   hooks,
		CaptureArchive: func(ctx context.Context, f postgres.Frontier) *postgres.ArchiveCoverage {
			// Call the in-process versioned CLI on the same explicitly pinned
			// source and LSN. No alternate executable, path to a JSON file,
			// automatic switch or same-device override is accepted.
			var out bytes.Buffer
			probe := e
			probe.Ctx, probe.Stdout, probe.Stderr = ctx, &out, io.Discard
			args := []string{"wal", "status", "--pgdata", paths.PGData, "--data-dir", paths.DataDir, "--config-dir", paths.ConfigDir, "--backup-dir", paths.BackupDir, "--socket-dir", paths.SocketDir, "--database", paths.Database, "--port", strconv.Itoa(paths.Port), "--ack-lsn", f.WALLSN, "--wait", "65s", "--json"}
			if err := storeCmd(probe, args); err != nil {
				return nil
			}
			var coverage postgres.ArchiveCoverage
			if err := json.Unmarshal(out.Bytes(), &coverage); err != nil {
				return nil
			}
			return &coverage
		},
		VerifyEvidence: func(ctx context.Context, tx pgx.Tx, in postgres.RestoreHookInput) error {
			return verifyStoreReopenEvidence(ctx, tx, in, witnessDir, hooks, journal)
		},
		TapTokenTTL: tapTTL,
	})
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return r, db.Close, nil
}

// verifyStoreReopenEvidence runs only on the maintenance transaction. A
// database-only parity snapshot is not an independent authority witness, a
// physical recovery proof, or a delivery receipt. An unlinked component is a
// refusal, not an optional check. Every registered verifier is also re-run by
// the barrier immediately before its release effects.
func verifyStoreReopenEvidence(ctx context.Context, tx pgx.Tx, in postgres.RestoreHookInput, witnessDir string, hooks []postgres.RestoreHook, journal *postgres.ReopenJournal) error {
	var failures []error
	var pgdata string
	if err := tx.QueryRow(ctx, `SELECT current_setting('data_directory')`).Scan(&pgdata); err != nil {
		return err
	}
	if err := journal.CheckIndependent(pgdata); err != nil {
		failures = append(failures, err)
	}
	continuity, err := postgres.VerifyAuthorityFrontier(ctx, tx, witnessDir)
	if err != nil {
		failures = append(failures, fmt.Errorf("authority witness: %w", err))
	} else if !continuity.Verified() || continuity.InstallationID != in.Frontier.InstallationID || continuity.HistoryLineage != in.Frontier.HistoryLineage || continuity.StorageCommitPos != uint64(in.Frontier.AuthorityCommitPos) || continuity.StorageStateRoot != in.Frontier.AuthorityStateRoot {
		failures = append(failures, errors.New("authority witness disagrees with recorded frontier"))
	}
	if err := in.Frontier.VerifyCoverage(); err != nil {
		failures = append(failures, err)
	}
	for _, name := range []string{"restore_floors"} {
		found := false
		for _, hook := range hooks {
			if hook.Name() == name {
				found = true
				break
			}
		}
		if !found {
			failures = append(failures, fmt.Errorf("%s evidence validator unavailable; release disabled", name))
		}
	}
	return errors.Join(failures...)
}

func emitStoreReopenError(w io.Writer, asJSON bool, err error) error {
	if asJSON {
		_ = emitStoreJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return &exitError{code: 1}
	}
	return err
}

func emitStoreReopenResult(w io.Writer, sub string, out any, runErr error, asJSON bool) error {
	if asJSON {
		if runErr != nil && !errors.Is(runErr, postgres.ErrReopenRefused) {
			return emitStoreReopenError(w, true, runErr)
		}
		_ = emitStoreJSON(w, map[string]any{"ok": runErr == nil, "result": out, "error": errString(runErr)})
		if runErr != nil {
			return &exitError{code: 1}
		}
		return nil
	}
	switch v := out.(type) {
	case postgres.ReopenStatus:
		if runErr == nil {
			writeStoreReopenStatus(w, v)
		}
	case postgres.Barrier:
		if runErr == nil || v.ID != "" {
			fmt.Fprintf(w, "barrier %s %s (%s); writer sessions disconnected\n", v.ID, v.State, v.Reason)
		}
	case storeReopenFrontierResult:
		if runErr == nil {
			if err := v.Frontier.VerifyCoverage(); err != nil {
				fmt.Fprintf(w, "not releasable: %v\n", err)
			}
			fmt.Fprintf(w, "recorded frontier %s under barrier %s at %s (events through seq %d, %d tables)\n",
				v.SHA256, v.Frontier.BarrierID, v.Frontier.RecordedAt.Format(time.RFC3339), v.Frontier.EventsMaxSeq, len(v.Frontier.Tables))
		}
	case postgres.VerifyReport:
		writeStoreReopenVerify(w, v)
	case postgres.ReleaseReport:
		if runErr == nil {
			writeStoreReopenRelease(w, v)
		}
	}
	if runErr != nil {
		if errors.Is(runErr, postgres.ErrReopenRefused) {
			fmt.Fprintf(w, "store reopen %s: REFUSED, writers stay fenced\n", sub)
			return &exitError{code: 1, err: runErr}
		}
		return runErr
	}
	return nil
}

func writeStoreReopenStatus(w io.Writer, st postgres.ReopenStatus) {
	gate := "OPEN (writers allowed)"
	if !st.WritersAllowed {
		gate = "FENCED"
		if st.Gate != nil {
			gate += ": " + st.Gate.Reason
		}
	}
	fmt.Fprintf(w, "writer gate:     %s\n", gate)
	fmt.Fprintf(w, "live cluster:    %s\n", st.Live)
	if st.Bound != nil {
		fmt.Fprintf(w, "bound cluster:   %s\n", st.Bound)
	} else {
		fmt.Fprintf(w, "bound cluster:   (none)\n")
	}
	if b := st.OpenBarrier; b != nil {
		fmt.Fprintf(w, "open barrier:    %s %s (%s) since %s\n", b.ID, b.State, b.Reason, b.OpenedAt.Format(time.RFC3339))
	}
	if b := st.LastReleased; b != nil && b.ReleasedAt != nil {
		fmt.Fprintf(w, "last released:   %s at %s\n", b.ID, b.ReleasedAt.Format(time.RFC3339))
	}
	fmt.Fprintf(w, "writer sessions: %d\n", st.WriterSessions)
	fmt.Fprintf(w, "event log:       %s / %s (schema_epoch %d)\n", st.EventLineage, st.EventEpoch, st.SchemaEpoch)
	if st.Journal != "" {
		fmt.Fprintf(w, "journal:         %s\n", st.Journal)
	}
	if f := st.Frontier; f != nil {
		switch {
		case f.SHA256 == "":
			fmt.Fprintf(w, "frontier:        unreadable: %s\n", f.Problem)
		case f.Fresh:
			fmt.Fprintf(w, "frontier:        %s (barrier %s, %s) fresh\n", f.SHA256, f.BarrierID, f.RecordedAt.Format(time.RFC3339))
		default:
			fmt.Fprintf(w, "frontier:        %s STALE: %s\n", f.SHA256, f.Problem)
		}
	} else {
		fmt.Fprintf(w, "frontier:        (none recorded)\n")
	}
}

func writeStoreReopenVerify(w io.Writer, rep postgres.VerifyReport) {
	state := "VERIFIED"
	if !rep.OK {
		state = "REFUSED"
	}
	fmt.Fprintf(w, "store reopen verify: %s (barrier %s)\n", state, rep.BarrierID)
	if rep.FrontierSHA256 != "" && rep.FrontierRecordedAt != nil {
		fmt.Fprintf(w, "  frontier: %s recorded %s\n", rep.FrontierSHA256, rep.FrontierRecordedAt.Format(time.RFC3339))
	}
	for _, f := range rep.Failures {
		fmt.Fprintf(w, "  - %s\n", f)
	}
	for _, m := range rep.Tables {
		fmt.Fprintf(w, "    %s: frontier %d rows, restored %d rows\n", m.Table, m.FrontierRows, m.RestoredRows)
	}
	if u := rep.Uncovered; u != nil {
		from := "unknown"
		if u.From != nil {
			from = u.From.Format(time.RFC3339)
		}
		fmt.Fprintf(w, "  uncovered interval: %s .. %s", from, u.To.Format(time.RFC3339))
		if u.EventSeqTo > 0 {
			fmt.Fprintf(w, " (events %d..%d)", u.EventSeqFrom, u.EventSeqTo)
		}
		fmt.Fprintln(w)
	}
	if rep.OK {
		fmt.Fprintf(w, "next: quartermaster store reopen release --barrier %s\n", rep.BarrierID)
	}
}

func writeStoreReopenRelease(w io.Writer, rep postgres.ReleaseReport) {
	fmt.Fprintf(w, "released barrier %s at %s; writers may reconnect\n", rep.BarrierID, rep.ReleasedAt.Format(time.RFC3339))
	fmt.Fprintf(w, "  event epoch:   %s -> %s (every earlier cursor expires)\n", rep.PreviousEventEpoch, rep.EventEpoch)
	fmt.Fprintf(w, "  schema_epoch:  %d\n", rep.SchemaEpoch)
	fmt.Fprintf(w, "  autonomy:      stopped; %d lease(s) dropped; breakers reapplied: %d\n", rep.LeasesDropped, len(rep.BreakersReapplied))
	fmt.Fprintf(w, "  tap nonces:    refused for tokens valid between %s and %s\n", rep.TapWindow.Start.Format(time.RFC3339), rep.TapWindow.End.Format(time.RFC3339))
	fmt.Fprintf(w, "  checks:        %s\n", strings.Join(rep.Checks, ", "))
	fmt.Fprintln(w, "review the autonomy level, leases and breakers, then run `quartermaster autonomy on`")
}

// eventCursorRefusalHook proves, inside the release transaction and through
// the real cursor validator, that a cursor minted before the release is
// refused afterwards even once the high water passes its position. It uses an
// ephemeral key, never the installation's cursor key.
type eventCursorRefusalHook struct{}

func (eventCursorRefusalHook) Name() string { return "event_cursor_refusal" }

func (eventCursorRefusalHook) VerifyRestore(context.Context, pgx.Tx, postgres.RestoreHookInput) error {
	return nil
}

func (eventCursorRefusalHook) ApplyRestore(_ context.Context, _ pgx.Tx, in postgres.RestoreHookInput) error {
	return checkPreReleaseCursorsRefused(in)
}

func checkPreReleaseCursorsRefused(in postgres.RestoreHookInput) error {
	key := make([]byte, cursorKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	scope := CursorScope{
		PrincipalID: "local:store-reopen-self-check",
		Projection:  "full",
		StreamKind:  "events",
		Sort:        "seq_asc",
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	pos := in.Frontier.EventsMaxSeq
	post := EventCursorBounds{Lineage: in.EventLineage, Epoch: in.EventEpoch, FloorSeq: 1, HighWater: max(in.EventsHighWater, pos) + 1_000_000}
	if post.Epoch == "" {
		return errors.New("release has no rotated event epoch")
	}
	type minted struct {
		what   string
		bounds EventCursorBounds
	}
	var cases []minted
	if in.PreviousEventEpoch != "" {
		cases = append(cases, minted{"restored", EventCursorBounds{Lineage: in.PreviousEventLineage, Epoch: in.PreviousEventEpoch, FloorSeq: 1, HighWater: pos}})
	}
	if in.Frontier.EventEpoch != "" {
		cases = append(cases, minted{"frontier", EventCursorBounds{Lineage: in.Frontier.EventLineage, Epoch: in.Frontier.EventEpoch, FloorSeq: 1, HighWater: pos}})
	}
	for _, c := range cases {
		token, _, err := sealEventCursor(key, scope, c.bounds, pos, "", now, cursorMaxTTL, time.Time{})
		if err != nil {
			return fmt.Errorf("seal %s self-check cursor: %w", c.what, err)
		}
		if _, err := openEventCursor(key, token, scope, c.bounds, now); err != nil {
			return fmt.Errorf("%s self-check cursor is not valid before the release: %w", c.what, err)
		}
		_, err = openEventCursor(key, token, scope, post, now)
		var qe *qmpError
		if !errors.As(err, &qe) || qe.Code != qmpCursorExpired {
			return fmt.Errorf("a cursor minted on the %s epoch at seq %d is not refused after the release (got %v)", c.what, pos, err)
		}
	}
	return nil
}
