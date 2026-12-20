package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const deskDaemonUsage = "start|stop|status|install|uninstall|rotate|snapshot|events|submit|wake|ack|inputs|reconcile"

func init() {
	registerSubcommand(cmdParentDesk, registeredCommand{
		Name:     "daemon",
		Usage:    deskDaemonUsage,
		Operator: true,
		Run:      deskDaemonCmd,
	})
}

func deskDaemonCmd(env commandEnv, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		_, err := fmt.Fprintf(env.Stdout, "usage: quartermaster desk daemon %s\n", deskDaemonUsage)
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "start":
		return deskDaemonStartCmd(env, rest)
	case "stop":
		return deskDaemonStopCmd(env, rest)
	case "status":
		return deskDaemonStatusCmd(env, rest)
	case "install":
		return deskDaemonInstallCmd(env, rest)
	case "uninstall":
		return deskDaemonUninstallCmd(env, rest)
	case "rotate":
		return deskDaemonRotateCmd(env, rest)
	case "snapshot":
		return deskDaemonSnapshotCmd(env, rest)
	case "events":
		return deskDaemonEventsCmd(env, rest)
	case "submit":
		return deskDaemonSubmitCmd(env, rest)
	case "wake":
		return deskDaemonWakeCmd(env, rest)
	case "ack":
		return deskDaemonAckCmd(env, rest)
	case "inputs":
		return deskDaemonInputsCmd(env, rest)
	case "reconcile":
		return deskDaemonReconcileCmd(env, rest)
	case "serve-desk":
		return deskDaemonServeCmd(env, rest)
	default:
		return fmt.Errorf("unknown desk daemon command %q (want %s)", sub, deskDaemonUsage)
	}
}

func deskDaemonStartCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk daemon start", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fresh := fs.Bool("fresh", false, "start a distinct fresh model session while preserving the UI stream")
	wait := fs.Duration("wait", deskDaemonStartWait, "how long to wait for readiness")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk daemon start [--fresh] [--wait 30s] [--json]")
		return err
	}
	if err != nil || len(pos) > 0 {
		return errors.New("usage: quartermaster desk daemon start [--fresh] [--wait 30s] [--json]")
	}
	if *fresh {
		if _, alive, _ := liveDeskDaemon(); alive {
			return errors.New("desk daemon is already running; use `quartermaster desk daemon rotate` to start a fresh model session")
		}
	}
	if _, err := deskDaemonOptionsFor(env.Cfg); err != nil {
		return err
	}
	st, err := StartDeskDaemon(deskDaemonServeArgv(*fresh), *wait)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONLine(env.Stdout, st)
	}
	_, err = fmt.Fprintln(env.Stdout, "desk daemon ready, "+deskDaemonPhaseWords(st))
	return err
}

func deskDaemonStopCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk daemon stop", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	wait := fs.Duration("wait", deskDaemonStopWait, "how long to wait for graceful stop")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk daemon stop [--wait 30s]")
		return err
	}
	if err != nil || len(pos) > 0 {
		return errors.New("usage: quartermaster desk daemon stop [--wait 30s]")
	}
	if err := StopDeskDaemon(*wait); err != nil {
		return err
	}
	_, err = fmt.Fprintln(env.Stdout, "desk daemon stopped")
	return err
}

// deskDaemonPhaseWords is the daemon's phase the way a person would say it.
func deskDaemonPhaseWords(st DeskDaemonStatus) string {
	switch st.Phase {
	case deskDaemonPhaseNone, "":
		return "never started"
	case deskDaemonPhaseBusy:
		return "working on a turn"
	case deskDaemonPhaseRotating:
		return "moving to a fresh session"
	}
	return st.Phase
}

// renderDeskDaemonStatus is `desk daemon status` for a person: whether the
// desk is up, whether it's working, and anything waiting or in doubt.
// Session and stream ids, sequence numbers and pids stay in --json.
func renderDeskDaemonStatus(st DeskDaemonStatus, now time.Time) string {
	var b strings.Builder
	if !st.Alive {
		line := "desk daemon not running"
		if st.Phase != "" && st.Phase != deskDaemonPhaseNone {
			line += " (" + deskDaemonPhaseWords(st) + ")"
		}
		fmt.Fprintln(&b, line)
		if st.Error != "" {
			fmt.Fprintln(&b, "  "+plainStamps(oneLine(st.Error), now))
		}
		fmt.Fprintln(&b, "  `quartermaster desk daemon start` starts it")
		return b.String()
	}
	parts := []string{"desk daemon running, " + deskDaemonPhaseWords(st)}
	if !st.StartedAt.IsZero() {
		parts = append(parts, "up since "+plainWhen(st.StartedAt, now))
	}
	if st.Busy && st.ParallelRunning > 0 {
		parts = append(parts, fmt.Sprintf("%d of %d lanes working", st.ParallelRunning, st.ParallelCap))
	}
	fmt.Fprintln(&b, strings.Join(parts, " · "))
	if st.PendingInputs > 0 || st.ParallelQueued > 0 {
		fmt.Fprintf(&b, "  %d %s waiting\n", st.PendingInputs+st.ParallelQueued, plural(st.PendingInputs+st.ParallelQueued, "message"))
	}
	if st.UncertainInputs > 0 {
		fmt.Fprintf(&b, "  %d %s in doubt — delivery wasn't confirmed; `quartermaster desk daemon inputs` shows them\n", st.UncertainInputs, plural(st.UncertainInputs, "message"))
	}
	if st.Error != "" {
		fmt.Fprintln(&b, "  "+plainStamps(oneLine(st.Error), now))
	}
	return b.String()
}

func deskDaemonStatusCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk daemon status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk daemon status [--json]")
		return err
	}
	if err != nil || len(pos) > 0 {
		return errors.New("usage: quartermaster desk daemon status [--json]")
	}
	st, err := DeskDaemonStatusNow()
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONLine(env.Stdout, st)
	}
	_, err = io.WriteString(env.Stdout, renderDeskDaemonStatus(st, time.Now()))
	return err
}

func deskDaemonRotateCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk daemon rotate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	resume := fs.Bool("resume", false, "restart pi on the recorded session file instead of starting a fresh model context")
	reason := fs.String("reason", "manual", "reason recorded on the rotation marker")
	wait := fs.Duration("wait", deskDaemonRotateWait, "how long to wait for the replacement session")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk daemon rotate [--resume] [--reason R] [--wait 30s] [--json]")
		return err
	}
	if err != nil || len(pos) > 0 {
		return errors.New("usage: quartermaster desk daemon rotate [--resume] [--reason R] [--wait 30s] [--json]")
	}
	c, ok := DialDeskDaemon()
	if !ok {
		return errDeskDaemonDown
	}
	before, err := c.Status(context.Background())
	if err != nil {
		return err
	}
	fresh := !*resume
	if _, err := c.Rotate(context.Background(), before.Generation, fresh, *reason); err != nil {
		return err
	}
	deadline := time.Now().Add(*wait)
	for time.Now().Before(deadline) {
		st, err := DeskDaemonStatusNow()
		if err != nil {
			return err
		}
		if st.Alive && st.Rotation != nil && st.Rotation.Result == "ready" && st.Rotation.FromGeneration == before.Generation {
			if *asJSON {
				return writeJSONLine(env.Stdout, st)
			}
			_, err = fmt.Fprintln(env.Stdout, "the desk daemon is on a fresh session, "+deskDaemonPhaseWords(st))
			return err
		}
		if st.Phase == deskDaemonPhaseFailed {
			return fmt.Errorf("desk daemon rotation failed: %s", st.Error)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return errors.New("desk daemon rotation readiness not confirmed; inspect `quartermaster desk daemon status` before retrying")
}

func deskDaemonSnapshotCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk daemon snapshot", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	limit := fs.Int("limit", deskDaemonEventDefaultLimit, "maximum UI events to include")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk daemon snapshot [--limit N] [--json]")
		return err
	}
	if err != nil || len(pos) > 0 {
		return errors.New("usage: quartermaster desk daemon snapshot [--limit N] [--json]")
	}
	var snap DeskDaemonSnapshot
	usedLive := false
	if c, ok := DialDeskDaemon(); ok {
		snap, err = c.Snapshot(context.Background(), *limit)
		if err == nil || !errors.Is(err, errDeskDaemonDown) {
			usedLive = true
		}
	}
	if !usedLive {
		snap, err = LoadDeskDaemonSnapshotOffline(*limit)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONLine(env.Stdout, snap)
	}
	_, err = fmt.Fprintf(env.Stdout, "stream=%s cursor=%s phase=%s events=%d inputs=%d uncertain=%d handoff_refs=%d\n",
		snap.StreamID, snap.Cursor, snap.Status.Phase, len(snap.Events), len(snap.Inputs), len(snap.UncertainInputs), len(snap.HandoffRefs))
	return err
}

func deskDaemonEventsCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk daemon events", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	streamID := fs.String("stream-id", "", "expected stream_id cursor")
	afterSeq := fs.Int64("after-seq", 0, "return events strictly after this seq")
	limit := fs.Int("limit", deskDaemonEventDefaultLimit, "maximum events for one-shot read")
	follow := fs.Bool("follow", false, "stream NDJSON frames live")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk daemon events [--stream-id ID] [--after-seq N] [--limit N] [--follow] [--json]")
		return err
	}
	if err != nil || len(pos) > 0 {
		return errors.New("usage: quartermaster desk daemon events [--stream-id ID] [--after-seq N] [--limit N] [--follow] [--json]")
	}
	c, ok := DialDeskDaemon()
	if !ok {
		return errDeskDaemonDown
	}
	if *follow {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		enc := json.NewEncoder(env.Stdout)
		enc.SetEscapeHTML(false)
		return c.StreamEvents(ctx, *streamID, *afterSeq, func(frame DeskDaemonStreamFrame) error {
			return enc.Encode(frame)
		})
	}
	page, err := c.Events(context.Background(), *streamID, *afterSeq, *limit)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONLine(env.Stdout, page)
	}
	for _, ev := range page.Events {
		if _, err := fmt.Fprintf(env.Stdout, "%d [%s] %s\n", ev.Seq, ev.Kind, firstNonEmpty(ev.Text, ev.Delta, ev.ToolSummary, ev.Notice, ev.InputState)); err != nil {
			return err
		}
	}
	return nil
}

type deskStringSliceFlag []string

func (f *deskStringSliceFlag) String() string { return strings.Join(*f, ",") }
func (f *deskStringSliceFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

const deskDaemonSubmitUsage = "usage: quartermaster desk daemon submit --id <input_id> [--client ID] [--attach <image>] [--parallel|--queue] [--json] [<text>]"

func deskDaemonSubmitCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk daemon submit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	inputID := fs.String("id", "", "stable client-generated input_id")
	clientID := fs.String("client", "", "optional client_id")
	asJSON := fs.Bool("json", false, "emit JSON")
	parallel := fs.Bool("parallel", false, "run it at once in a parallel lane of its own beside the main conversation")
	queue := fs.Bool("queue", false, "hold it until the running turn settles instead of steering it in")
	var attachPaths deskStringSliceFlag
	fs.Var(&attachPaths, "attach", "attach local image file (repeatable, max 4, PNG/JPEG/WebP/GIF up to 5 MiB each)")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, deskDaemonSubmitUsage)
		return err
	}
	if err != nil || *inputID == "" || (len(pos) == 0 && len(attachPaths) == 0) || (*parallel && *queue) {
		return errors.New(deskDaemonSubmitUsage)
	}
	mode := ""
	switch {
	case *parallel:
		mode = deskInputModeParallel
	case *queue:
		mode = deskInputModeQueue
	}
	if len(attachPaths) > deskAttachmentMaxPerMessage {
		return fmt.Errorf("too many --attach images (%d; max %d per message)", len(attachPaths), deskAttachmentMaxPerMessage)
	}
	c, ok := DialDeskDaemon()
	if !ok {
		return errDeskDaemonDown
	}
	var attIDs []string
	for _, p := range attachPaths {
		staged, aerr := loadDeskLocalImageFile(p)
		if aerr != nil {
			return fmt.Errorf("attach %s: %w", p, aerr)
		}
		ref, serr := StoreDeskAttachment(staged.Data, staged.Ref.Name)
		if serr != nil {
			return fmt.Errorf("store attachment %s: %w", p, serr)
		}
		attIDs = append(attIDs, ref.ID)
	}
	rec, deduped, err := c.Submit(context.Background(), DeskSubmitInput{
		InputID:       *inputID,
		ClientID:      *clientID,
		Text:          strings.Join(pos, " "),
		AttachmentIDs: attIDs,
		Mode:          mode,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONLine(env.Stdout, map[string]any{"input": rec, "deduped": deduped})
	}
	_, err = fmt.Fprintf(env.Stdout, "input=%s state=%s deduped=%v sha256=%s\n", rec.InputID, rec.State, deduped, rec.PayloadSHA256)
	return err
}

func deskDaemonWakeCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk daemon wake", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	through := fs.String("through", "", "optional 19-digit desk event watermark")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk daemon wake [--through <stamp>] [--json]")
		return err
	}
	if err != nil || len(pos) > 0 {
		return errors.New("usage: quartermaster desk daemon wake [--through <stamp>] [--json]")
	}
	c, ok := DialDeskDaemon()
	if !ok {
		return errDeskDaemonDown
	}
	ack, queued, err := c.Wake(context.Background(), *through)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONLine(env.Stdout, map[string]any{"wake_ack": ack, "wake_queued": queued})
	}
	_, err = fmt.Fprintf(env.Stdout, "wake_ack=%s wake_queued=%v\n", ack, queued)
	return err
}

func deskDaemonAckCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk daemon ack", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk daemon ack <id>... [--json]")
		return err
	}
	if err != nil || len(pos) == 0 {
		return errors.New("usage: quartermaster desk daemon ack <id>... [--json]")
	}
	c, ok := DialDeskDaemon()
	if !ok {
		return errDeskDaemonDown
	}
	acks, err := c.Ack(context.Background(), pos)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONLine(env.Stdout, map[string]any{"acknowledged": acks})
	}
	for _, a := range acks {
		if a.Already {
			_, _ = fmt.Fprintf(env.Stdout, "%s: already acknowledged\n", a.ID)
		} else {
			_, _ = fmt.Fprintf(env.Stdout, "acknowledged %s\n", a.ID)
		}
	}
	return nil
}

func deskDaemonInputsCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk daemon inputs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	inputID := fs.String("id", "", "inspect one input_id")
	uncertain := fs.Bool("uncertain", false, "show only uncertain inputs awaiting reconciliation")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk daemon inputs [--id <input_id>] [--uncertain] [--json]")
		return err
	}
	if err != nil || len(pos) > 0 {
		return errors.New("usage: quartermaster desk daemon inputs [--id <input_id>] [--uncertain] [--json]")
	}
	var inputs []DeskInputRecord
	usedLive := false
	if c, ok := DialDeskDaemon(); ok {
		inputs, err = c.Inputs(context.Background(), *inputID)
		if err == nil || !errors.Is(err, errDeskDaemonDown) {
			usedLive = true
		}
	}
	if !usedLive {
		if *inputID != "" {
			var rec DeskInputRecord
			rec, err = loadDeskInput(*inputID)
			if err == nil {
				inputs = []DeskInputRecord{rec}
			}
		} else {
			inputs, err = listDeskInputs()
		}
	}
	if err != nil {
		return err
	}
	if *uncertain {
		filtered := make([]DeskInputRecord, 0, len(inputs))
		for _, in := range inputs {
			if in.State == DeskInputUncertain {
				filtered = append(filtered, in)
			}
		}
		inputs = filtered
	}
	if *asJSON {
		return writeJSONLine(env.Stdout, map[string]any{"inputs": inputs})
	}
	for _, in := range inputs {
		if _, err := fmt.Fprintf(env.Stdout, "%s state=%s sha256=%s\n", in.InputID, in.State, in.PayloadSHA256); err != nil {
			return err
		}
	}
	return nil
}

func deskDaemonReconcileCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk daemon reconcile", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	decision := fs.String("decision", "acknowledged", "reconciliation outcome label")
	note := fs.String("note", "", "optional reconciliation note")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk daemon reconcile <input_id> [--decision D] [--note N] [--json]")
		return err
	}
	if err != nil || len(pos) != 1 {
		return errors.New("usage: quartermaster desk daemon reconcile <input_id> [--decision D] [--note N] [--json]")
	}
	c, ok := DialDeskDaemon()
	if !ok {
		return errDeskDaemonDown
	}
	rec, err := c.Reconcile(context.Background(), pos[0], *decision, *note)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONLine(env.Stdout, rec)
	}
	_, err = fmt.Fprintf(env.Stdout, "reconciled %s (decision=%s)\n", rec.InputID, rec.ReconcileDecision)
	return err
}

func deskDaemonServeCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk daemon serve-desk", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fresh := fs.Bool("fresh", false, "start a fresh model session")
	pos, err := interspersed(fs, args)
	if err != nil {
		return errors.New("usage: quartermaster desk daemon serve-desk [--fresh]")
	}
	opts, err := deskDaemonOptionsFor(env.Cfg)
	if err != nil {
		return err
	}
	opts.FreshSession = *fresh
	if len(pos) == 2 && (pos[0] == "resume" || pos[0] == "fresh") && pos[1] != "" {
		opts.FreshSession = pos[0] == "fresh"
		opts.ExpectedGeneration = pos[1]
	} else if len(pos) > 0 {
		return errors.New("usage: quartermaster desk daemon serve-desk [--fresh]")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return serveDeskDaemon(ctx, opts)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
