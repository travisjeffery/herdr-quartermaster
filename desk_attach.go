package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"
)

// Thin terminal client (`quartermaster desk attach`) for the supervised
// background desk daemon. Speaks exclusively through DeskDaemonClient over
// <state>/pi/control/desk-daemon.sock + token, enforces the operator fence
// (refused under QUARTERMASTER_LAYER=exec), maintains a hard chat-only
// authority wall, and detaches cleanly without disturbing the running daemon.

const deskAttachUsage = "[--start] [--wait 30s] [--limit N] [--client ID] [--show-activity] [--show-thinking] [--responses-only] [--keybinds default|emacs|vim]"

const (
	deskAttachEnterScreen = "\x1b[?1049h\x1b[?25l\x1b[?2004h"
	deskAttachLeaveScreen = "\x1b[?2004l\x1b[?25h\x1b[?1049l"

	deskAttachBackoffBase = 250 * time.Millisecond
	deskAttachBackoffMax  = 3 * time.Second
	deskAttachRPCTimeout  = 10 * time.Second
	deskAttachEscTimeout  = 50 * time.Millisecond
)

const deskAttachRequiresTTYErr = "quartermaster desk attach requires an interactive terminal (for scripts, use `quartermaster desk daemon snapshot|events|submit|status`)"

func deskAttachIsTerminal(r io.Reader) (*os.File, bool) {
	f, ok := r.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return nil, false
	}
	return f, true
}

var (
	errDeskAttachReset  = errors.New("desk attach stream reset required")
	errDeskAttachClosed = errors.New("desk attach stream closed")
)

func init() {
	registerSubcommand(cmdParentDesk, registeredCommand{
		Name:     "attach",
		Usage:    deskAttachUsage,
		Operator: true,
		Run:      deskAttachCmd,
	})
}

// deskAttachClient is the strictly chat-only subset of DeskDaemonClient used
// by `quartermaster desk attach`. Stop, Wake, and all prompt/approval answer
// surfaces are deliberately omitted.
type deskAttachClient interface {
	Status(ctx context.Context) (DeskDaemonStatus, error)
	Snapshot(ctx context.Context, limit int) (DeskDaemonSnapshot, error)
	StreamEvents(ctx context.Context, streamID string, afterSeq int64, onFrame func(DeskDaemonStreamFrame) error) error
	Submit(ctx context.Context, in DeskSubmitInput) (DeskInputRecord, bool, error)
	Inputs(ctx context.Context, inputID string) ([]DeskInputRecord, error)
	Reconcile(ctx context.Context, inputID, decision, note string) (DeskInputRecord, error)
	Rotate(ctx context.Context, generation string, fresh bool, reason string) (DeskDaemonStatus, error)
	Ack(ctx context.Context, ids []string) ([]deskAck, error)
	Abort(ctx context.Context) (DeskDaemonStatus, error)
}

var _ deskAttachClient = (*DeskDaemonClient)(nil)

type deskAttachOpts struct {
	Start            bool
	Wait             time.Duration
	Limit            int
	ClientID         string
	ShowThinking     bool
	ShowActivity     bool
	ShowActivitySet  bool
	ResponsesOnly    bool
	ResponsesOnlySet bool
	Keybinds         string

	Stdin              io.Reader
	Stdout             io.Writer
	Getenv             func(string) string
	Dial               func() (deskAttachClient, bool)
	StartDaemon        func(wait time.Duration) (DeskDaemonStatus, error)
	RunTUI             func(ctx context.Context, cfg Config, opts deskAttachOpts) error
	ReadClipboardImage func(ctx context.Context) (deskStagedAttachment, error)
	LoadLocalImage     func(path string) (deskStagedAttachment, error)
	StoreAttachment    func(data []byte, name string) (DeskAttachmentRef, error)
	BackoffBase        time.Duration
	BackoffMax         time.Duration
}

func parseDeskAttachFlags(args []string) (deskAttachOpts, bool, error) {
	fs := flag.NewFlagSet("desk attach", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	startFlag := fs.Bool("start", false, "start the supervised background desk daemon if stopped before attaching")
	waitFlag := fs.Duration("wait", deskDaemonStartWait, "how long to wait for daemon readiness when --start is set")
	limitFlag := fs.Int("limit", deskDaemonEventDefaultLimit, "initial snapshot UI event count")
	clientFlag := fs.String("client", "", "optional client_id for submitted inputs")
	showThinkingFlag := fs.Bool("show-thinking", false, "expand muted assistant thinking deltas on startup (implies full activity)")
	showActivityFlag := fs.Bool("show-activity", false, "show full thinking and tool activity on startup (opt out of responses-only default)")
	responsesOnlyFlag := fs.Bool("responses-only", true, "hide thinking lines and tool-execution rows on startup (default true; pass --responses-only=false or --show-activity for full activity)")
	keybindsFlag := fs.String("keybinds", "", "composer editor keybind mode: default, emacs, or vim")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return deskAttachOpts{}, true, nil
	}
	if err != nil || len(pos) > 0 {
		return deskAttachOpts{}, false, errors.New("usage: quartermaster desk attach " + deskAttachUsage)
	}
	keybindsSet := false
	showActivitySet := false
	responsesOnlySet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "keybinds":
			keybindsSet = true
		case "show-activity":
			showActivitySet = true
		case "responses-only":
			responsesOnlySet = true
		}
	})
	if keybindsSet && strings.TrimSpace(*keybindsFlag) == "" {
		return deskAttachOpts{}, false, fmt.Errorf("invalid --keybinds: unknown keybinds mode %q (want default, emacs, or vim)", *keybindsFlag)
	}
	return deskAttachOpts{
		Start:            *startFlag,
		Wait:             *waitFlag,
		Limit:            *limitFlag,
		ClientID:         *clientFlag,
		ShowThinking:     *showThinkingFlag,
		ShowActivity:     *showActivityFlag,
		ShowActivitySet:  showActivitySet,
		ResponsesOnly:    *responsesOnlyFlag,
		ResponsesOnlySet: responsesOnlySet,
		Keybinds:         *keybindsFlag,
	}, false, nil
}

func deskAttachCmd(env commandEnv, args []string) error {
	getenv := env.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if layer2Caller(getenv) {
		op := env.Cfg.operatorName()
		return fmt.Errorf("%w: `quartermaster desk attach` acts as %s (%s=%s); run each step as yourself (--by coordinator, the default) so the bead's autonomy level decides, and leave a step above it on its bead as needs_me for %s",
			errLayer2Operator, op, layerEnv, layerExec, op)
	}

	opts, showHelp, err := parseDeskAttachFlags(args)
	if showHelp {
		_, err = fmt.Fprintln(env.Stdout, "usage: quartermaster desk attach", deskAttachUsage)
		return err
	}
	if err != nil {
		return err
	}
	opts.Stdin = env.Stdin
	opts.Stdout = env.Stdout
	opts.Getenv = getenv
	return runDeskAttach(env.Cfg, opts)
}

func dialDeskAttachDefault() (deskAttachClient, bool) {
	c, ok := DialDeskDaemon()
	if !ok {
		return nil, false
	}
	return c, true
}

func deskAttachOfflineError(cfg Config) error {
	msg := "supervised background desk daemon is not running; start it with `quartermaster desk daemon start` or attach with auto-start via `quartermaster desk attach --start`"
	if !cfg.Desk.Daemon {
		msg += " (set `[desk] daemon = true` in config.toml so `quartermaster desk` attaches automatically)"
	}
	return fmt.Errorf("%w: %s", errDeskDaemonDown, msg)
}

func deskAttachProbeLive(dial func() (deskAttachClient, bool)) (DeskDaemonStatus, bool) {
	c, ok := dial()
	if !ok {
		return DeskDaemonStatus{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), deskDaemonClientTimeout)
	defer cancel()
	st, err := c.Status(ctx)
	if err != nil {
		return DeskDaemonStatus{}, false
	}
	return st, st.Alive
}

func resolveDeskAttachKeybinds(cfgVal, flagVal string) (deskAttachKeybindMode, error) {
	if flagVal != "" {
		mode, err := parseDeskKeybindsMode(flagVal)
		if err != nil {
			return "", fmt.Errorf("invalid --keybinds: %w", err)
		}
		return mode, nil
	}
	if cfgVal != "" {
		mode, err := parseDeskKeybindsMode(cfgVal)
		if err != nil {
			return "", fmt.Errorf("invalid [desk] keybinds: %w", err)
		}
		return mode, nil
	}
	return deskAttachKeybindEmacs, nil
}

func resolveDeskAttachResponsesOnly(cfgVal bool, opts deskAttachOpts) (bool, error) {
	if opts.ResponsesOnlySet {
		if opts.ResponsesOnly {
			if opts.ShowActivity {
				return false, errors.New("desk attach: --responses-only=true and --show-activity cannot be combined")
			}
			if opts.ShowThinking {
				return false, errors.New("desk attach: --responses-only=true and --show-thinking cannot be combined")
			}
			return true, nil
		}
		if opts.ShowActivitySet && !opts.ShowActivity {
			return false, errors.New("desk attach: --responses-only=false and --show-activity=false cannot be combined")
		}
		return false, nil
	}
	if opts.ShowActivitySet {
		if !opts.ShowActivity && opts.ShowThinking {
			return false, errors.New("desk attach: --show-activity=false and --show-thinking cannot be combined")
		}
		return !opts.ShowActivity, nil
	}
	if opts.ShowActivity || opts.ShowThinking {
		return false, nil
	}
	return cfgVal, nil
}

func runDeskAttach(cfg Config, opts deskAttachOpts) error {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if layer2Caller(getenv) {
		op := cfg.operatorName()
		return fmt.Errorf("%w: `quartermaster desk attach` acts as %s (%s=%s); run each step as yourself (--by coordinator, the default) so the bead's autonomy level decides, and leave a step above it on its bead as needs_me for %s",
			errLayer2Operator, op, layerEnv, layerExec, op)
	}
	resolvedKeybinds, err := resolveDeskAttachKeybinds(cfg.Desk.Keybinds, opts.Keybinds)
	if err != nil {
		return err
	}
	opts.Keybinds = string(resolvedKeybinds)
	resolvedResponsesOnly, err := resolveDeskAttachResponsesOnly(cfg.Desk.responsesOnly(), opts)
	if err != nil {
		return err
	}
	opts.ResponsesOnly = resolvedResponsesOnly
	opts.ResponsesOnlySet = true
	if opts.Limit <= 0 {
		opts.Limit = deskDaemonEventDefaultLimit
	}
	if opts.Limit > deskDaemonEventMaxLimit {
		return fmt.Errorf("desk attach --limit must be between 1 and %d", deskDaemonEventMaxLimit)
	}
	if strings.TrimSpace(opts.ClientID) != "" {
		if err := validDeskInputID(strings.TrimSpace(opts.ClientID)); err != nil {
			return fmt.Errorf("invalid --client %q: %w", opts.ClientID, err)
		}
		opts.ClientID = strings.TrimSpace(opts.ClientID)
	}
	if opts.Wait <= 0 {
		opts.Wait = deskDaemonStartWait
	}
	if opts.Dial == nil {
		opts.Dial = dialDeskAttachDefault
	}
	if opts.Stdin == nil {
		opts.Stdin = os.Stdin
	}
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.BackoffBase <= 0 {
		opts.BackoffBase = deskAttachBackoffBase
	}
	if opts.BackoffMax <= 0 {
		opts.BackoffMax = deskAttachBackoffMax
	}

	if _, alive := deskAttachProbeLive(opts.Dial); !alive {
		if !opts.Start {
			return deskAttachOfflineError(cfg)
		}
		// Never spawn a background daemon from a non-interactive invocation
		// that will immediately fail the interactive terminal check.
		if opts.RunTUI == nil {
			if _, ok := deskAttachIsTerminal(opts.Stdin); !ok {
				return errors.New(deskAttachRequiresTTYErr)
			}
		}
		startFn := opts.StartDaemon
		if startFn == nil {
			if _, err := deskDaemonOptionsFor(cfg); err != nil {
				return err
			}
			startFn = func(wait time.Duration) (DeskDaemonStatus, error) {
				return StartDeskDaemon(deskDaemonServeArgv(false), wait)
			}
		}
		if _, err := startFn(opts.Wait); err != nil {
			return err
		}
		if _, alive := deskAttachProbeLive(opts.Dial); !alive {
			return deskAttachOfflineError(cfg)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if opts.RunTUI != nil {
		return opts.RunTUI(ctx, cfg, opts)
	}
	return runDeskAttachTUI(ctx, opts)
}

// deskAttachMsg carries asynchronous stream frames and RPC responses from
// worker goroutines back to the single-threaded UI/session event loop.
type deskAttachMsg struct {
	kind string

	snapshot    *DeskDaemonSnapshot
	event       *DeskUIEvent
	connState   deskAttachConnState
	detail      string
	resetReason string

	actionKind   deskAttachActionKind
	inputID      string
	text         string
	generation   string
	inputRec     DeskInputRecord
	inputs       []DeskInputRecord
	storedRefs   []DeskAttachmentRef
	stagedAtts   []deskStagedAttachment
	fallbackText string
	explicit     bool
	deduped      bool
	status       DeskDaemonStatus
	acks         []deskAck
	err          error
}

const (
	deskAttachMsgSnapshot = "snapshot"
	deskAttachMsgEvent    = "event"
	deskAttachMsgConn     = "conn"
	deskAttachMsgReset    = "reset"
	deskAttachMsgAction   = "action"
)

// deskAttachSession coordinates the background stream follower, snapshot
// resyncs, and asynchronous operator RPCs for one attached client. It owns no
// terminal state and can be driven directly in tests or wrapped by runDeskAttachTUI.
type deskAttachSession struct {
	model              *deskAttachModel
	dial               func() (deskAttachClient, bool)
	readClipboardImage func(ctx context.Context) (deskStagedAttachment, error)
	loadLocalImage     func(path string) (deskStagedAttachment, error)
	storeAttachment    func(data []byte, name string) (DeskAttachmentRef, error)
	limit              int
	backoffBase        time.Duration
	backoffMax         time.Duration

	ctx      context.Context
	cancel   context.CancelFunc
	msgs     chan deskAttachMsg
	resyncCh chan struct{}
	wake     func()
	wg       sync.WaitGroup
}

func newDeskAttachSession(parent context.Context, opts deskAttachOpts, wake func()) *deskAttachSession {
	if parent == nil {
		parent = context.Background()
	}
	if opts.Dial == nil {
		opts.Dial = dialDeskAttachDefault
	}
	if opts.Limit <= 0 {
		opts.Limit = deskDaemonEventDefaultLimit
	}
	if opts.BackoffBase <= 0 {
		opts.BackoffBase = deskAttachBackoffBase
	}
	if opts.BackoffMax <= 0 {
		opts.BackoffMax = deskAttachBackoffMax
	}
	if wake == nil {
		wake = func() {}
	}
	mode := deskAttachKeybindEmacs
	if opts.Keybinds != "" {
		if parsed, err := parseDeskKeybindsMode(opts.Keybinds); err == nil {
			mode = parsed
		}
	}
	responsesOnly := true
	if opts.ResponsesOnlySet {
		responsesOnly = opts.ResponsesOnly
	} else if opts.ShowActivitySet {
		responsesOnly = !opts.ShowActivity
	} else if opts.ShowActivity || opts.ShowThinking {
		responsesOnly = false
	}
	ctx, cancel := context.WithCancel(parent)
	model := newDeskAttachModelWithKeybinds(opts.ClientID, opts.ShowThinking, mode)
	model.responsesOnly = responsesOnly
	readClip := opts.ReadClipboardImage
	if readClip == nil {
		readClip = readClipboardImage
	}
	loadLocal := opts.LoadLocalImage
	if loadLocal == nil {
		loadLocal = loadDeskLocalImageFile
	}
	storeAtt := opts.StoreAttachment
	if storeAtt == nil {
		storeAtt = StoreDeskAttachment
	}
	return &deskAttachSession{
		model:              model,
		dial:               opts.Dial,
		readClipboardImage: readClip,
		loadLocalImage:     loadLocal,
		storeAttachment:    storeAtt,
		limit:              opts.Limit,
		backoffBase:        opts.BackoffBase,
		backoffMax:         opts.BackoffMax,
		ctx:                ctx,
		cancel:             cancel,
		msgs:               make(chan deskAttachMsg, 256),
		resyncCh:           make(chan struct{}, 1),
		wake:               wake,
	}
}

func (s *deskAttachSession) Start() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.runStreamLoop()
	}()
}

// Close cancels the live event stream and waits for all background goroutines
// to exit cleanly. It never sends stop to the desk daemon.
func (s *deskAttachSession) Close() {
	s.cancel()
	s.wg.Wait()
}

func (s *deskAttachSession) RequestResync() {
	select {
	case s.resyncCh <- struct{}{}:
	default:
	}
}

func (s *deskAttachSession) emit(m deskAttachMsg) bool {
	select {
	case s.msgs <- m:
		s.wake()
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *deskAttachSession) waitRetry(wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-s.ctx.Done():
		return false
	case <-s.resyncCh:
		return true
	case <-timer.C:
		return true
	}
}

func (s *deskAttachSession) runStreamLoop() {
	streamID := ""
	var lastSeq int64
	needSnapshot := true
	backoff := s.backoffBase
	consecutiveInitResets := 0

	for s.ctx.Err() == nil {
		c, ok := s.dial()
		if !ok {
			needSnapshot = true
			consecutiveInitResets = 0
			s.emit(deskAttachMsg{kind: deskAttachMsgConn, connState: deskAttachConnOffline})
			if !s.waitRetry(backoff) {
				return
			}
			backoff = min(backoff*2, s.backoffMax)
			continue
		}

		if needSnapshot || streamID == "" {
			// Clear any queued manual resync right before fetching a fresh snapshot.
			select {
			case <-s.resyncCh:
			default:
			}
			snapCtx, cancel := context.WithTimeout(s.ctx, deskAttachRPCTimeout)
			snap, err := c.Snapshot(snapCtx, s.limit)
			cancel()
			if err != nil {
				if s.ctx.Err() != nil {
					return
				}
				state := deskAttachConnReconnecting
				if errors.Is(err, errDeskDaemonDown) {
					state = deskAttachConnOffline
				}
				s.emit(deskAttachMsg{kind: deskAttachMsgConn, connState: state, detail: err.Error()})
				if !s.waitRetry(backoff) {
					return
				}
				backoff = min(backoff*2, s.backoffMax)
				continue
			}
			streamID = snap.StreamID
			lastSeq = snap.LastSeq
			needSnapshot = false
			snapCopy := snap
			if !s.emit(deskAttachMsg{kind: deskAttachMsgSnapshot, snapshot: &snapCopy}) {
				return
			}
			if !snap.Status.Alive {
				needSnapshot = true
				s.emit(deskAttachMsg{kind: deskAttachMsgConn, connState: deskAttachConnOffline, detail: snap.Status.Phase})
				if !s.waitRetry(backoff) {
					return
				}
				backoff = min(backoff*2, s.backoffMax)
				continue
			}
		}

		streamCtx, cancelStream := context.WithCancel(s.ctx)
		streamDone := make(chan struct{})
		manualResync := false
		var resyncMu sync.Mutex
		go func() {
			select {
			case <-s.resyncCh:
				resyncMu.Lock()
				manualResync = true
				resyncMu.Unlock()
				cancelStream()
			case <-streamDone:
			case <-s.ctx.Done():
				cancelStream()
			}
		}()

		sawReady := false
		sawReset := false
		err := c.StreamEvents(streamCtx, streamID, lastSeq, func(frame DeskDaemonStreamFrame) error {
			switch frame.Type {
			case "ready":
				backoff = s.backoffBase
				if frame.StreamID != "" && streamID != "" && frame.StreamID != streamID {
					needSnapshot = true
					sawReset = true
					s.emit(deskAttachMsg{kind: deskAttachMsgReset, resetReason: "stream_id_mismatch"})
					return errDeskAttachReset
				}
				sawReady = true
				consecutiveInitResets = 0
				if frame.StreamID != "" {
					streamID = frame.StreamID
				}
				s.emit(deskAttachMsg{kind: deskAttachMsgConn, connState: deskAttachConnLive})

			case "event":
				if frame.Event == nil {
					return nil
				}
				ev := *frame.Event
				if ev.StreamID != "" && streamID != "" && ev.StreamID != streamID {
					needSnapshot = true
					sawReset = true
					s.emit(deskAttachMsg{kind: deskAttachMsgReset, resetReason: "stream_id_mismatch"})
					return errDeskAttachReset
				}
				if ev.Seq > lastSeq {
					lastSeq = ev.Seq
					if ev.StreamID != "" {
						streamID = ev.StreamID
					}
					if !s.emit(deskAttachMsg{kind: deskAttachMsgEvent, event: &ev}) {
						return context.Canceled
					}
				}

			case "heartbeat":
				// Heartbeats confirm liveness only; never advance lastSeq here.

			case "reset_required":
				needSnapshot = true
				sawReset = true
				s.emit(deskAttachMsg{kind: deskAttachMsgReset, resetReason: frame.ResetReason})
				return errDeskAttachReset

			case "closed":
				needSnapshot = true
				s.emit(deskAttachMsg{kind: deskAttachMsgConn, connState: deskAttachConnReconnecting, detail: "daemon stream closed"})
				return errDeskAttachClosed
			}
			return nil
		})

		close(streamDone)
		cancelStream()

		if s.ctx.Err() != nil {
			return
		}

		resyncMu.Lock()
		wasManualResync := manualResync
		resyncMu.Unlock()

		if wasManualResync {
			needSnapshot = true
			consecutiveInitResets = 0
			backoff = s.backoffBase
			continue
		}

		if sawReset || errors.Is(err, errDeskAttachReset) {
			needSnapshot = true
			if sawReady {
				consecutiveInitResets = 0
				backoff = s.backoffBase
				continue
			}
			// Allow one immediate resync for a snapshot/subscribe rollover
			// race; back off on consecutive pre-ready reset_required loops.
			consecutiveInitResets++
			if consecutiveInitResets == 1 {
				continue
			}
			if !s.waitRetry(backoff) {
				return
			}
			backoff = min(backoff*2, s.backoffMax)
			continue
		}

		// Reconnect with automatic snapshot resync after stream closure or drop.
		needSnapshot = true
		consecutiveInitResets = 0
		if !errors.Is(err, errDeskAttachClosed) {
			state := deskAttachConnReconnecting
			if errors.Is(err, errDeskDaemonDown) {
				state = deskAttachConnOffline
			}
			detail := ""
			if err != nil {
				detail = err.Error()
			}
			s.emit(deskAttachMsg{kind: deskAttachMsgConn, connState: state, detail: detail})
		}
		if !s.waitRetry(backoff) {
			return
		}
		backoff = min(backoff*2, s.backoffMax)
	}
}

// Dispatch executes an action produced by the model asynchronously.
func (s *deskAttachSession) Dispatch(act deskAttachAction) {
	if act.Kind == deskAttachActionNone {
		return
	}
	if act.Kind == deskAttachActionResync {
		s.RequestResync()
		return
	}
	if act.Kind == deskAttachActionPasteImage {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			att, err := s.readClipboardImage(s.ctx)
			msg := deskAttachMsg{
				kind:       deskAttachMsgAction,
				actionKind: deskAttachActionPasteImage,
				explicit:   true,
				err:        err,
			}
			if err == nil {
				msg.stagedAtts = []deskStagedAttachment{att}
			}
			s.emit(msg)
		}()
		return
	}
	if act.Kind == deskAttachActionAttachPaths {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			msg := deskAttachMsg{
				kind:         deskAttachMsgAction,
				actionKind:   deskAttachActionAttachPaths,
				fallbackText: act.FallbackText,
				explicit:     act.Explicit,
			}
			var loaded []deskStagedAttachment
			existingAny := false
			for _, p := range act.Paths {
				att, err := s.loadLocalImage(p)
				if err != nil {
					if errors.Is(err, os.ErrNotExist) && !act.Explicit {
						continue
					}
					existingAny = true
					msg.err = err
					break
				}
				existingAny = true
				loaded = append(loaded, att)
			}
			if msg.err == nil && existingAny {
				msg.stagedAtts = loaded
			}
			s.emit(msg)
		}()
		return
	}
	clientID := s.model.clientID
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		c, ok := s.dial()
		if !ok {
			s.emit(deskAttachMsg{
				kind:       deskAttachMsgAction,
				actionKind: act.Kind,
				inputID:    act.InputID,
				text:       act.Text,
				err:        errDeskDaemonDown,
			})
			return
		}
		callCtx, cancel := context.WithTimeout(s.ctx, deskAttachRPCTimeout)
		defer cancel()

		msg := deskAttachMsg{
			kind:       deskAttachMsgAction,
			actionKind: act.Kind,
			inputID:    act.InputID,
			text:       act.Text,
			generation: act.Generation,
		}
		switch act.Kind {
		case deskAttachActionSubmit:
			var attIDs []string
			var storedRefs []DeskAttachmentRef
			for _, staged := range act.Attachments {
				ref := staged.Ref
				if ref.ID == "" {
					var serr error
					ref, serr = s.storeAttachment(staged.Data, staged.Ref.Name)
					if serr != nil {
						msg.err = serr
						msg.storedRefs = storedRefs
						s.emit(msg)
						return
					}
				}
				storedRefs = append(storedRefs, ref)
				attIDs = append(attIDs, ref.ID)
			}
			msg.storedRefs = storedRefs
			msg.inputRec, msg.deduped, msg.err = c.Submit(callCtx, DeskSubmitInput{
				InputID:       act.InputID,
				ClientID:      clientID,
				Text:          act.Text,
				AttachmentIDs: attIDs,
				Mode:          act.Mode,
			})
		case deskAttachActionRotate:
			msg.status, msg.err = c.Rotate(callCtx, act.Generation, act.Fresh, act.Reason)
		case deskAttachActionReconcile:
			msg.inputRec, msg.err = c.Reconcile(callCtx, act.InputID, act.Decision, act.Note)
		case deskAttachActionListUncertain:
			msg.inputs, msg.err = c.Inputs(callCtx, "")
		case deskAttachActionAck:
			msg.acks, msg.err = c.Ack(callCtx, act.IDs)
		case deskAttachActionStatus:
			msg.status, msg.err = c.Status(callCtx)
		case deskAttachActionAbort:
			msg.status, msg.err = c.Abort(callCtx)
		}
		s.emit(msg)
	}()
}

// ApplyMsg folds one asynchronous message into the model. Returns true if the
// stream should resync immediately.
func (s *deskAttachSession) ApplyMsg(msg deskAttachMsg) {
	switch msg.kind {
	case deskAttachMsgSnapshot:
		if msg.snapshot != nil {
			s.model.ApplySnapshot(*msg.snapshot)
		}
	case deskAttachMsgEvent:
		if msg.event != nil {
			if s.model.ApplyLiveEvent(*msg.event) {
				s.model.ApplyResetRequired("stream_id_mismatch")
				s.RequestResync()
			}
		}
	case deskAttachMsgConn:
		s.model.ApplyConnState(msg.connState, msg.detail)
	case deskAttachMsgReset:
		s.model.ApplyResetRequired(msg.resetReason)
	case deskAttachMsgAction:
		switch msg.actionKind {
		case deskAttachActionSubmit:
			s.model.ApplySubmitResultWithRefs(msg.inputID, msg.text, msg.storedRefs, msg.inputRec, msg.deduped, msg.err)
		case deskAttachActionPasteImage, deskAttachActionAttachPaths:
			s.model.ApplyStagedAttachments(msg.stagedAtts, msg.fallbackText, msg.explicit, msg.err)
		case deskAttachActionRotate:
			s.model.ApplyRotateResult(msg.generation, msg.status, msg.err)
		case deskAttachActionReconcile:
			s.model.ApplyReconcileResult(msg.inputRec, msg.err)
		case deskAttachActionListUncertain:
			s.model.ApplyInputsResult(msg.inputs, msg.err)
		case deskAttachActionAck:
			s.model.ApplyAckResult(msg.acks, msg.err)
		case deskAttachActionStatus:
			s.model.ApplyStatusResult(msg.status, msg.err)
		case deskAttachActionAbort:
			s.model.ApplyAbortResult(msg.status, msg.err)
		}
	}
}

// Drain applies all currently queued asynchronous messages in order and reports
// how many were processed.
func (s *deskAttachSession) Drain() int {
	n := 0
	for {
		select {
		case msg := <-s.msgs:
			s.ApplyMsg(msg)
			n++
		default:
			return n
		}
	}
}

func runDeskAttachTUI(ctx context.Context, opts deskAttachOpts) error {
	inFile, ok := deskAttachIsTerminal(opts.Stdin)
	if !ok {
		return errors.New(deskAttachRequiresTTYErr)
	}
	fd := int(inFile.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer func() { _ = term.Restore(fd, old) }()

	out := opts.Stdout
	outFD := fd
	if outFile, ok := out.(*os.File); ok {
		outFD = int(outFile.Fd())
	}

	_, _ = io.WriteString(out, deskAttachEnterScreen)
	defer func() { _, _ = io.WriteString(out, deskAttachLeaveScreen) }()

	sizeFn := func() (int, int) {
		w, h, serr := term.GetSize(outFD)
		if serr != nil || w <= 0 || h <= 0 {
			return 100, 30
		}
		return w, h
	}
	return runDeskAttachFDLoop(ctx, inFile, out, sizeFn, opts)
}

// runDeskAttachFDLoop runs the poll-driven terminal event loop against inFile
// and out. Separating raw-mode setup from the fd loop lets tests exercise
// wakePipe, waitInputOrWake, key decoding, live streaming renders, and clean
// detach over an os.Pipe() against a real desk daemon without requiring a PTY.
func runDeskAttachFDLoop(ctx context.Context, inFile *os.File, out io.Writer, sizeFn func() (int, int), opts deskAttachOpts) error {
	fd := int(inFile.Fd())
	wp, _ := newWakePipe()
	defer wp.close()
	wakeFD := wp.fd()
	wake := wp.signal

	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	stopWinch := make(chan struct{})
	go func() {
		for {
			select {
			case <-winch:
				wake()
			case <-ctx.Done():
				wake()
				return
			case <-stopWinch:
				return
			}
		}
	}()
	defer func() {
		signal.Stop(winch)
		close(stopWinch)
	}()

	sess := newDeskAttachSession(ctx, opts, wake)
	sess.Start()
	defer sess.Close()

	buf := make([]byte, 256)
	var partial []byte
	var escDeadline time.Time
	for !sess.model.quit && ctx.Err() == nil {
		sess.Drain()
		w, h := sizeFn()
		if _, err := io.WriteString(out, sess.model.Render(w, h, time.Now())); err != nil {
			return err
		}

		pollMs := 1000
		if len(partial) > 0 && partial[0] == 0x1b {
			if escDeadline.IsZero() {
				escDeadline = time.Now().Add(deskAttachEscTimeout)
			}
			rem := time.Until(escDeadline)
			if rem <= 0 {
				pollMs = 1
			} else {
				pollMs = max(1, min(pollMs, int(rem/time.Millisecond)))
			}
		} else {
			escDeadline = time.Time{}
		}

		ready, woke, err := waitInputOrWake(fd, wakeFD, pollMs)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if woke {
			wp.drain()
		}
		sess.Drain()
		if !ready {
			if len(partial) > 0 && partial[0] == 0x1b && !escDeadline.IsZero() && !time.Now().Before(escDeadline) {
				// Disambiguate a standalone Esc keypress once no continuation
				// bytes arrived within deskAttachEscTimeout.
				if len(partial) == 1 {
					act := sess.model.HandleKey("\x1b")
					sess.Dispatch(act)
				}
				partial = nil
				escDeadline = time.Time{}
			}
			continue
		}
		if ctx.Err() != nil {
			return nil
		}
		n, err := inFile.Read(buf)
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		if n == 0 {
			return nil
		}
		var keys []string
		keys, partial = deskAttachSplitKeys(append(partial, buf[:n]...))
		if len(partial) > 0 && partial[0] == 0x1b {
			escDeadline = time.Now().Add(deskAttachEscTimeout)
		} else {
			escDeadline = time.Time{}
		}
		for _, k := range keys {
			act := sess.model.HandleKey(k)
			sess.Dispatch(act)
			if sess.model.quit {
				break
			}
		}
	}
	return nil
}
