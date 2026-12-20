package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// quartermaster-exec: the background coordinator (Layer 2) of delegated
// coordinator mode, run headless as one persistent `pi --mode rpc` child in
// the coordinator home (<state dir>/coordinator).
//
// A supervisor (serveCoordinatorExec) owns the child's pipes; no client ever
// writes raw RPC. Its files:
//   - <state>/coordinator/exec.json: exec metadata (backend, supervisor and
//     pi PIDs, socket, session file, transcript path, start and last-turn
//     times, phase), saved atomically at every boundary
//   - <state>/coordinator/exec/: private runtime: the lease flock, the
//     transcript (events.jsonl: pi's stdout records less streaming deltas,
//     each stamped with when it arrived, rotated to events.jsonl.1 at 64
//     MiB), stderr.log, pi's sessions/, and requests/<delegation id>.json
//     delivery receipts
//   - <state>/pi/control/coordinator-exec.sock and its .token: the control
//     socket. Each request is one JSON line carrying the token, answered by
//     one JSON line. As with the workers' control sockets, mode 0600 inside
//     0700 keeps out other users and stale clients; it is not a boundary
//     against the same user.
//
// Its operations are status, enqueue_delegation, inbox, answers, tail,
// restart (a new pi session in the same process), reexec (the supervisor
// itself, onto another binary: coordinator_reexec.go) and stop.
//
// Delegations reach pi one at a time and only between turns. The supervisor
// keeps a durable FIFO of delivery receipts (pending -> intent -> accepted or
// rejected) and prompts pi only when it is idle, with streamingBehavior
// followUp covering the race with a turn an extension starts. Accepted marks
// the delegation running. A refusal pauses that kind of prompt with
// backoff and offers the delegation again, ending it blocked after five
// refusals; a refused inbox notice waits out its own pause the same way.
// A restart delivers pending receipts, never replays an ambiguous intent,
// and hands off open work by reference, not by copying the old session.
// With [delegated] task_coordinators set, a delegation that names a task
// goes instead to a short pi session of its own, beside this one
// (coordinator_lanes.go), through the same receipts.
//
// Nobody is at pi to answer an extension dialog. The supervisor declines
// each at once, never halting, so pi carries on and delegations keep
// flowing, and records it as a decision for the operator
// (layer2decisions.go), put to them through the OnDecision hook. When the
// operator answers one (the answers operation wakes the supervisor), pi is
// told once, between turns like any notice, and the same dialog raised again
// gets that answer.

const (
	coordinatorExecSchemaVersion = 1
	coordinatorExecBackendHerdr  = "herdr"
	coordinatorExecActor         = "quartermaster-exec"
	coordinatorExecClientTimeout = 5 * time.Second
	coordinatorExecTailDefault   = 20
	coordinatorExecTailMax       = 200
	coordinatorExecTailBytes     = 256 << 10
	coordinatorExecLineMax       = 8 << 10
	coordinatorExecMaxConns      = 16
	coordinatorExecDelegationTag = "[quartermaster.delegation]"
	coordinatorExecRecoveryTag   = "[quartermaster.delegation-recovery]"
	coordinatorExecInboxTag      = "[quartermaster.inbox]"
	coordinatorExecAnswerTag     = "[quartermaster.dialog-answer]"
)

// Supervisor phases, as exec.json and status report them.
const (
	execPhaseStarting = "starting"
	execPhaseIdle     = "idle"
	execPhaseBusy     = "busy"
	execPhaseStopping = "stopping"
	execPhaseStopped  = "stopped"
	execPhaseFailed   = "failed"
	execPhaseNone     = "none" // status only: no exec.json yet
)

// Delivery receipt states.
const (
	execReceiptPending  = "pending"
	execReceiptIntent   = "intent"
	execReceiptAccepted = "accepted"
	execReceiptRejected = "rejected"
	execReceiptSkipped  = "skipped"
)

// coordinatorExecTranscriptMax caps each of the transcript's two files.
var coordinatorExecTranscriptMax int64 = 64 << 20

// When pi refuses a prompt, the supervisor pauses that kind of prompt for
// coordinatorExecBackoffBase, doubling per refusal in a row up to a minute,
// and gives up on a delegation after coordinatorExecMaxRefusals: pi refuses
// for passing reasons (compaction) as well as lasting ones (no credentials).
var coordinatorExecBackoffBase = time.Second

const (
	coordinatorExecBackoffMax  = time.Minute
	coordinatorExecMaxRefusals = 5
)

func coordinatorExecBackoff(refusals int) time.Duration {
	d := coordinatorExecBackoffBase
	for range max(refusals-1, 0) {
		if d >= coordinatorExecBackoffMax {
			break
		}
		d *= 2
	}
	return min(d, coordinatorExecBackoffMax)
}

var (
	errCoordinatorExecRunning = errors.New("quartermaster-exec is already running")
	errCoordinatorExecDown    = errors.New("quartermaster-exec is not running")
	execInboxCursorRE         = regexp.MustCompile(`^[0-9]{19}$`)
)

func coordinatorExecDir() string      { return filepath.Join(coordinatorHome(), "exec") }
func coordinatorExecMetaPath() string { return filepath.Join(coordinatorHome(), "exec.json") }
func coordinatorExecSocket() string   { return piControlSocket("coordinator-exec") }
func coordinatorExecTranscriptPath() string {
	return filepath.Join(coordinatorExecDir(), "events.jsonl")
}
func coordinatorExecRequestsDir() string { return filepath.Join(coordinatorExecDir(), "requests") }
func coordinatorExecReceiptPath(id string) string {
	return filepath.Join(coordinatorExecRequestsDir(), id+".json")
}

// coordinatorExecMeta is exec.json. Wave-agnostic: a Herdr-backed Layer 2
// records itself here too, with backend "herdr".
type coordinatorExecMeta struct {
	Rotation          *execRotation `json:"rotation,omitempty"`
	InboxPending      string        `json:"inbox_pending,omitempty"`
	AutoSince         time.Time     `json:"auto_since,omitzero"`
	RotationHold      string        `json:"rotation_hold,omitempty"`
	Version           int           `json:"version"`
	Backend           string        `json:"backend"`
	PID               int           `json:"pid"`
	PIDStart          string        `json:"pid_start,omitempty"`
	ChildPID          int           `json:"child_pid,omitempty"`
	ChildStart        string        `json:"child_start,omitempty"`
	Socket            string        `json:"socket,omitempty"`
	SessionID         string        `json:"session_id,omitempty"`
	SessionFile       string        `json:"session_file,omitempty"`
	TranscriptPath    string        `json:"transcript_path,omitempty"`
	StartedAt         time.Time     `json:"started_at"`
	LastTurnAt        time.Time     `json:"last_turn_at,omitzero"`
	Phase             string        `json:"phase"`
	Error             string        `json:"error,omitempty"`
	Generation        string        `json:"generation,omitempty"`
	Recovered         bool          `json:"recovered,omitempty"`
	InboxThrough      string        `json:"inbox_through,omitempty"`
	OperatorPrefsHash string        `json:"operator_prefs_hash,omitempty"`
	// Build is the build the supervisor runs, recorded as each generation
	// starts (unitbuild.go).
	Build *binaryBuild `json:"build,omitempty"`
	// ReexecError is why the last reexec request left the supervisor on the
	// build it ran: it serves on from there.
	ReexecError string    `json:"reexec_error,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func loadCoordinatorExecMeta() (coordinatorExecMeta, error) {
	var m coordinatorExecMeta
	err := rpcLoad(coordinatorExecMetaPath(), &m)
	return m, err
}

func saveCoordinatorExecMeta(m coordinatorExecMeta) error {
	if err := os.MkdirAll(coordinatorHome(), 0o755); err != nil {
		return err
	}
	m.Version = coordinatorExecSchemaVersion
	m.UpdatedAt = time.Now().UTC()
	return rpcSave(coordinatorExecMetaPath(), m)
}

// coordinatorExecStatus is what status reports, live from the supervisor or,
// with Alive false, from exec.json.
type coordinatorExecStatus struct {
	Generation        string        `json:"generation,omitempty"`
	Rotation          *execRotation `json:"rotation,omitempty"`
	RotationHold      string        `json:"rotation_hold,omitempty"`
	Alive             bool          `json:"alive"`
	Stale             bool          `json:"stale,omitempty"`
	Backend           string        `json:"backend,omitempty"`
	Phase             string        `json:"phase"`
	Busy              bool          `json:"busy"`
	PID               int           `json:"pid,omitempty"`
	ChildPID          int           `json:"child_pid,omitempty"`
	Socket            string        `json:"socket,omitempty"`
	SessionID         string        `json:"session_id,omitempty"`
	SessionFile       string        `json:"session_file,omitempty"`
	TranscriptPath    string        `json:"transcript_path,omitempty"`
	StartedAt         time.Time     `json:"started_at,omitzero"`
	LastTurnAt        time.Time     `json:"last_turn_at,omitzero"`
	Pending           int           `json:"pending"`
	InFlight          string        `json:"in_flight,omitempty"`
	ActiveDelegations int           `json:"active_delegations"`
	InboxThrough      string        `json:"inbox_through,omitempty"`
	OperatorPrefsHash string        `json:"operator_prefs_hash,omitempty"`
	Recovered         bool          `json:"recovered,omitempty"`
	Error             string        `json:"error,omitempty"`
	Build             *binaryBuild  `json:"build,omitempty"`
	ReexecError       string        `json:"reexec_error,omitempty"`
	// TaskCoordinators are the lanes running now (coordinator_lanes.go).
	TaskCoordinators []execLaneStatus `json:"task_coordinators,omitempty"`
}

func (m coordinatorExecMeta) status() coordinatorExecStatus {
	return coordinatorExecStatus{
		Generation: m.Generation, Rotation: m.Rotation, RotationHold: m.RotationHold,
		Backend:           m.Backend,
		Phase:             m.Phase,
		Busy:              m.Phase == execPhaseBusy,
		PID:               m.PID,
		ChildPID:          m.ChildPID,
		Socket:            m.Socket,
		SessionID:         m.SessionID,
		SessionFile:       m.SessionFile,
		TranscriptPath:    m.TranscriptPath,
		StartedAt:         m.StartedAt,
		LastTurnAt:        m.LastTurnAt,
		InboxThrough:      m.InboxThrough,
		OperatorPrefsHash: m.OperatorPrefsHash,
		Recovered:         m.Recovered,
		Error:             m.Error,
		Build:             m.Build,
		ReexecError:       m.ReexecError,
	}
}

// coordinatorExecReceipt is requests/<delegation id>.json: how far one
// delegation got toward pi. Applied records that the delegation store
// reflects the answer.
type coordinatorExecReceipt struct {
	SessionFile  string    `json:"session_file,omitempty"` // delivery provenance, not the latest coordinator session
	DelegationID string    `json:"delegation_id"`
	State        string    `json:"state"`
	Hash         string    `json:"hash,omitempty"`
	Disposition  string    `json:"disposition,omitempty"`
	Error        string    `json:"error,omitempty"`
	Applied      bool      `json:"applied,omitempty"`
	Requeued     int       `json:"requeued,omitempty"`
	Refusals     int       `json:"refusals,omitempty"`
	Generation   string    `json:"generation,omitempty"`
	Lane         string    `json:"lane,omitempty"` // the task whose task coordinator got it; "" for the main pi
	QueuedAt     time.Time `json:"queued_at"`
	SentAt       time.Time `json:"sent_at,omitzero"`
	AnsweredAt   time.Time `json:"answered_at,omitzero"`
}

func loadCoordinatorExecReceipt(id string) (coordinatorExecReceipt, error) {
	var r coordinatorExecReceipt
	if err := validDelegationID(id); err != nil {
		return r, err
	}
	err := rpcLoad(coordinatorExecReceiptPath(id), &r)
	return r, err
}

func saveCoordinatorExecReceipt(r coordinatorExecReceipt) error {
	if err := validDelegationID(r.DelegationID); err != nil {
		return err
	}
	if err := rpcPrivateDir(coordinatorExecRequestsDir()); err != nil {
		return err
	}
	return rpcSave(coordinatorExecReceiptPath(r.DelegationID), r)
}

type coordinatorExecRequest struct {
	Generation   string `json:"generation,omitempty"`
	Fresh        bool   `json:"fresh,omitempty"`
	Token        string `json:"token"`
	Op           string `json:"op"`
	DelegationID string `json:"delegation_id,omitempty"`
	Goal         string `json:"goal,omitempty"`
	Task         string `json:"bead,omitempty"` // compat: phase B (#434)
	Through      string `json:"through,omitempty"`
	Lines        int    `json:"lines,omitempty"`
	// Binary is the quartermaster binary a reexec request runs next.
	Binary string `json:"binary,omitempty"`

	Action *delegationAction `json:"action,omitempty"`
}

type coordinatorExecReply struct {
	OK      bool                    `json:"ok"`
	Error   string                  `json:"error,omitempty"`
	Status  *coordinatorExecStatus  `json:"status,omitempty"`
	Receipt *coordinatorExecReceipt `json:"receipt,omitempty"`
	Queued  bool                    `json:"queued,omitempty"`
	Deduped bool                    `json:"deduped,omitempty"`
	Ack     string                  `json:"ack,omitempty"`
	Lines   []string                `json:"lines,omitempty"`
}

// coordinatorExecOptions is how the supervisor starts pi.
type coordinatorExecOptions struct {
	ExpectedGeneration string // explicit offline restart, checked under the lease
	Headroom           int    // reserved tokens for prompt framing, tools and the next output
	// CompactAt is the context size, in tokens, past which the supervisor
	// asks pi to compact between turns; 0 leaves compaction to pi.
	CompactAt int
	// Command is the argv prefix that runs pi; default {"pi"}.
	Command []string
	// Args are pi's arguments; --mode and the session flags are the
	// supervisor's and must not appear.
	Args []string
	// Env is pi's environment; nil inherits the supervisor's.
	Env []string
	// Dir is pi's working directory; default the coordinator home.
	Dir string
	// FreshSession starts a new conversation even when exec.json names a
	// saved session. Without it a missing saved session is an error.
	FreshSession bool
	// RequireOperatorPrefs fails closed if config.toml is missing on disk.
	// Unreadable or malformed preference files always fail closed regardless.
	RequireOperatorPrefs bool
	// SteerInbox steers inbox updates into a running turn instead of
	// holding them until it settles (coordinator_steer.go).
	SteerInbox bool
	// TaskCoordinators caps the task coordinators run beside the main pi,
	// one per task (coordinator_lanes.go); 0 sends every delegation to the
	// main pi.
	TaskCoordinators int
	// QuotaResume bounds a lane's automatic model recovery; zero disables it.
	QuotaResume QuotaResumeConfig
	// TaskResources reads a task's resources for the resource graph
	// (coordinator_lane_resources.go); default taskResources.
	TaskResources func(task string) ([]string, error)
	// UntaskedLanes runs a delegation that names no task in a task
	// coordinator of its own too, keyed by the delegation, so the main pi
	// only routes (coordinator_lanes.go).
	UntaskedLanes bool
	// DisposableMain starts a fresh main model session after each settled
	// main turn (coordinator_disposable.go). It is honored only with task
	// coordinators enabled; lanes keep running across the main switch.
	DisposableMain bool
	// ResumeParked starts a task coordinator for a parked delegation when
	// inbox items arrive about its task (coordinator_lanes.go).
	ResumeParked bool
	// ReadInbox lists the pending inbox for an inbox wake; default readInbox.
	ReadInbox func() ([]InboxItem, error)
	// StartTimeout bounds pi's first get_state; default 30s.
	StartTimeout time.Duration
	Reviews      reviewAuthority // nil fails closed; no production adapter
	// OnTerminal runs when the supervisor itself finishes a delegation.
	OnTerminal func(Delegation) error
	// OnDecision runs when pi raises a dialog the operator has not answered:
	// it puts the decision to them (raiseLayer2Decision). It must be
	// idempotent: the same dialog raised again runs it again.
	OnDecision func(layer2Decision) error

	// reexecError is why the previous generation's reexec failed, carried
	// into the next generation's exec.json.
	reexecError string
}

func (o coordinatorExecOptions) withDefaults() coordinatorExecOptions {
	if len(o.Command) == 0 {
		o.Command = []string{"pi"}
	}
	if o.Dir == "" {
		o.Dir = coordinatorHome()
	}
	if o.StartTimeout <= 0 {
		o.StartTimeout = 30 * time.Second
	}
	return o
}

// coordinatorExecConflictingArg is the first argument that would take over
// what the supervisor owns: pi's mode, its session, or a control socket.
func coordinatorExecConflictingArg(args []string) string {
	for _, arg := range args {
		key, _, _ := strings.Cut(arg, "=")
		switch key {
		case "--mode", "--print", "-p", "--session", "--session-id", "--session-dir", "--continue", "-c", "--resume", "-r", "--fork", "--no-session", "--quartermaster-control", "--quartermaster-coordinator":
			return key
		}
	}
	return ""
}

// coordinatorExecOptionsFor is how Layer 2 starts for cfg: pi with the
// coordinator's args, model check and quartermaster's extension, as the
// interactive coordinator gets them, less the coordinator inbox socket,
// which the extension serves only in the TUI.
func coordinatorExecOptionsFor(cfg Config) (coordinatorExecOptions, error) {
	args := cfg.coordinatorArgs("pi")
	if key := coordinatorExecConflictingArg(args); key != "" {
		return coordinatorExecOptions{}, fmt.Errorf("quartermaster-exec owns pi's mode, session and control sockets; remove %s from [agents.pi] coordinator_args", key)
	}
	args, err := cfg.piLaunch(localHost, args, "coordinator", "")
	if err != nil {
		return coordinatorExecOptions{}, err
	}
	disposableMain := cfg.DelegatedConfig.DisposableMainSessions && cfg.DelegatedConfig.TaskCoordinators > 0
	compactAt := piCompactBudget(cfg.DelegatedConfig.CompactAtTokens)
	if disposableMain {
		compactAt = 0
	}
	return coordinatorExecOptions{
		Headroom:             cfg.DelegatedConfig.ContextHeadroom,
		CompactAt:            compactAt,
		SteerInbox:           !cfg.DelegatedConfig.QueueInbox,
		TaskCoordinators:     cfg.DelegatedConfig.TaskCoordinators,
		QuotaResume:          cfg.QuotaResume,
		ResumeParked:         !cfg.DelegatedConfig.ParkedOnMain,
		UntaskedLanes:        cfg.DelegatedConfig.UntaskedLanes,
		DisposableMain:       disposableMain,
		Args:                 withoutPiArg(args, "--quartermaster-coordinator"),
		Env:                  coordinatorExecEnv(cfg),
		Dir:                  coordinatorHome(),
		RequireOperatorPrefs: strings.TrimSpace(cfg.Repo) != "",
	}, nil
}

// withoutPiArg drops flag and its value from args.
func withoutPiArg(args []string, flag string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == flag:
			i++
		case strings.HasPrefix(args[i], flag+"="):
		default:
			out = append(out, args[i])
		}
	}
	return out
}

// coordinatorExecEnv is Layer 2's environment: the supervisor's, less any
// worker, pane or session identity it inherited, plus the coordinator's
// Tasks attribution and [agents.pi] env. QUARTERMASTER_COORDINATOR_LAYER
// tells its tools which layer they serve, so an inherited layer goes too:
// the desk session is often what starts the supervisor, and a desk layer
// left beside the exec one would hand Layer 2 the desk context view and
// make the MCP profiles refuse the conflict.
func coordinatorExecEnv(cfg Config) []string {
	backend, backendErr := cfg.resolvedStoreBackend(os.Getenv)
	pg := backendErr == nil && backend == storeBackendPG
	omitTasksDir := pg || backendErr != nil
	// The actor is pinned below and the directory written back under both
	// spellings, so neither is inherited as it arrived: under Postgres a
	// stale QUARTERMASTER_TASKS_DIR would otherwise survive an omission that
	// only knew the old name.
	inherited := tasksDirEnvIn(os.Environ())
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "HERDR_") || strings.HasPrefix(k, "PI_SESSION_") {
			continue
		}
		if isConfigEnvName(k) {
			continue
		}
		switch k {
		case "PI_MODEL", "PI_PROVIDER", "PI_REASONING_LEVEL", envTask, compatEnvTask, "QUARTERMASTER_ROLE",
			"QUARTERMASTER_AUTORESEARCH_MANIFEST", "QUARTERMASTER_EXEC_SOCKET", "QUARTERMASTER_RPC",
			"QUARTERMASTER_RPC_PARK_FILE", "QUARTERMASTER_RPC_HANDOFF_FILE", deskLaneEnv,
			layerEnv, layerEnvLegacy:
			continue
		}
		env = append(env, kv)
	}
	env = append(env, withoutConfigEnv(cfg.Agents["pi"].Env, isConfigEnvName)...)
	env = append(env, actorEnvAssigns("pi")...)
	env = append(env, "QUARTERMASTER_STATE_DIR="+stateDir(), "QUARTERMASTER_COORDINATOR_LAYER=exec")
	if dir := cfg.TasksDir; !omitTasksDir {
		if dir == "" {
			dir = inherited
		}
		if dir != "" {
			env = append(env, tasksDirEnvAssigns(dir)...)
		}
	}
	return env
}

// coordinatorExec is the running supervisor.
type coordinatorExec struct {
	admission   sync.Mutex // serializes a delivery pass with restart preflight/commit
	lastSample  int64
	overflow    bool
	activeTools map[string]bool
	compacting  bool
	// compactor asks pi to compact once the context passes the configured
	// budget (pi_compact.go).
	compactor piCompactor
	// prefsInContext is the short hash of the operator preferences block pi
	// last received in full, "" once a new child starts or pi compacts. While
	// the current preferences match it, wakes carry a one-line marker instead
	// of the block again.
	prefsInContext string
	activity       uint64 // increments on Pi lifecycle changes during live preflight
	// Disposable-main rotation state (coordinator_disposable.go): the
	// settled-turn count already rotated away, retry backoff, and whether
	// an in-place fresh-session switch is in flight.
	disposableTurns    int64
	disposableRetries  int
	disposableRetryAt  time.Time
	disposableRotating bool
	deferredReason     string
	deferredUsage      execUsage
	healthyTurn        bool
	dialogs            int
	restart            bool
	reexec             string // the binary to exec once stopped (coordinator_reexec.go)
	opts               coordinatorExecOptions
	token              string
	transcript         *os.File // guarded by mu
	listener           net.Listener
	wg                 sync.WaitGroup
	stop               chan struct{}
	stopOnce           sync.Once
	wake               chan struct{}

	mu            sync.Mutex
	meta          coordinatorExecMeta
	proc          *rpcProcess
	busy          bool
	stopping      bool
	queue         []string // delegation ids with pending receipts, FIFO
	inflight      string   // RPC id of the prompt awaiting pi's response
	settled       int64    // agent_settled events seen
	settledAtSend int64
	actions       map[string]bool // scoped requests in preflight or committed
	finalized     []string        // answered receipts awaiting apply
	inboxPending  string          // newest inbox cursor not yet delivered
	// steer is the inbox update steered into the running turn and not yet
	// seen delivered (coordinator_steer.go).
	steer execSteer
	// recovery is the delegations the recovery notice names, as reconcile
	// found them, until pi accepts it. Its text is rebuilt at each send.
	recovery      []Delegation
	recoverySent  []string // the ids the recovery notice in flight names
	recoverySends int
	// answersPending says the operator may have answered a decision pi
	// has not been told of; announcing is the hashes the notice in flight
	// names.
	answersPending bool
	announcing     []string
	answerSends    int
	// deciding serializes putting decisions to the operator, so two dialogs
	// raised together become one desk event, not two.
	deciding sync.Mutex
	// Pauses after pi refuses a prompt, per kind, with refusals in a row.
	queueHold, inboxHold, recoveryHold, answerHold               time.Time
	queueRefusals, inboxRefusals, recoveryRefusal, answerRefusal int
	// Operator preferences reload state: once config.toml has been observed,
	// its disappearance fails closed; reload failures back off via prefsHold.
	sawConfig     bool
	prefsHold     time.Time
	prefsRefusals int
	timer         *time.Timer
	stderr        *os.File

	// Task coordinators (coordinator_lanes.go): the running lanes by task,
	// the task each queued delegation names, and the inbox items routed to
	// lanes or handed back from them.
	lanes         map[string]*execLane
	lanesWG       sync.WaitGroup
	queueTask     map[string]string
	routedThrough string
	routedAway    map[string]string // item key -> its inbox cursor
	returned      []InboxItem
	returning     []InboxItem
	returnSends   int
	// laneEnded is when each task's last lane closed, for resumeCooldown.
	laneEnded map[string]time.Time
	// laneRes caches tasks' resources (coordinator_lane_resources.go).
	laneRes map[string]laneResources
	// laneHold pauses starting lanes after a failed start, with backoff;
	// laneTimer wakes the deliverer when a pause holding back a lane ends.
	laneHold     time.Time
	laneFailures int
	laneTimer    *time.Timer
}

func (s *coordinatorExec) saveLocked() error { return saveCoordinatorExecMeta(s.meta) }

func (s *coordinatorExec) phaseLocked() {
	switch s.meta.Phase {
	case execPhaseStarting, execPhaseStopping, execPhaseStopped, execPhaseFailed:
		return
	}
	if s.busy {
		s.meta.Phase = execPhaseBusy
	} else {
		s.meta.Phase = execPhaseIdle
	}
}

// signal wakes the deliverer without blocking.
func (s *coordinatorExec) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func coordinatorExecLease() (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(coordinatorExecDir(), "lease"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: a supervisor or its pi holds %s", errCoordinatorExecRunning, f.Name())
		}
		return nil, err
	}
	return f, nil
}

// serveCoordinatorExec runs the supervisor until ctx ends, a client sends
// stop, or pi exits. It returns nil after a requested stop and an error
// when pi failed or exited on its own. One supervisor runs at a time: the
// lease it holds refuses a second, and exec.json's pi PID refuses a start
// while a previous supervisor's pi is still finishing. pi does not inherit
// the lease, since a daemon one of its tools leaves behind would then hold
// it for good.
func serveCoordinatorExec(ctx context.Context, opts coordinatorExecOptions) error {
	opts = opts.withDefaults()
	if key := coordinatorExecConflictingArg(opts.Args); key != "" {
		return fmt.Errorf("quartermaster-exec owns pi's %s; remove it from pi's arguments", key)
	}
	if err := os.MkdirAll(coordinatorHome(), 0o755); err != nil {
		return err
	}
	for _, d := range []string{coordinatorExecDir(), coordinatorExecRequestsDir(), filepath.Join(coordinatorExecDir(), "sessions"), coordinatorExecTasksDir(), coordinatorExecTaskSessionsDir(), piControlDir()} {
		if err := rpcPrivateDir(d); err != nil {
			return err
		}
	}
	lease, err := coordinatorExecLease()
	if err != nil {
		return err
	}
	defer lease.Close()

	for {
		err := serveCoordinatorGeneration(ctx, opts)
		opts.reexecError = ""
		var rx *execReexec
		switch {
		case ctx.Err() != nil:
			return err
		case errors.As(err, &rx):
			// Only a failed exec returns: serve on, on this build.
			if xerr := rx.replace(); xerr != nil {
				opts.reexecError = xerr.Error()
				fmt.Fprintf(os.Stderr, "quartermaster-exec: %s\n", opts.reexecError)
			}
		case !errors.Is(err, errExecRestart):
			return err
		}
		opts.ExpectedGeneration = ""
		opts.FreshSession = false // the journal alone selects the successor
	}
}

func serveCoordinatorGeneration(ctx context.Context, opts coordinatorExecOptions) (result error) {

	prev, err := loadCoordinatorExecMeta()
	hadPrev := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read %s: %w", coordinatorExecMetaPath(), err)
	}
	if hadPrev && sameProcess(prev.ChildPID, prev.ChildStart) {
		return fmt.Errorf("%w: the previous pi (pid %d) may still own the coordinator session", errCoordinatorExecRunning, prev.ChildPID)
	}
	if err := clearTaskLeases(); err != nil {
		return err
	}
	if err := prepareExecGeneration(&prev, &opts); err != nil {
		return err
	}
	if r := prev.Rotation; r != nil && r.Result == "starting" {
		if err := saveCoordinatorExecMeta(prev); err != nil {
			return err
		}
		defer func() {
			if result != nil && !errors.Is(result, errExecRestart) {
				recordExecStartFailure(r, result)
			}
		}()
	}
	initPrefs, err := reloadOperatorPrefsForRun(time.Now().UTC(), operatorPrefsLoadOpts{
		RequireConfig: opts.RequireOperatorPrefs, RequireConfigIfPreviouslyLoaded: true, SyncCoordinatorDir: true, CoordinatorDir: opts.Dir,
	})
	if err != nil {
		return fmt.Errorf("operator preferences reload failed (fail closed): %w", err)
	}
	// The lease proves whatever socket and token exist were left by a dead
	// supervisor.
	_ = os.Remove(coordinatorExecSocket())
	_ = os.Remove(coordinatorExecSocket() + ".token")

	if hadPrev && !opts.FreshSession && prev.SessionFile != "" {
		if _, err := os.Stat(prev.SessionFile); errors.Is(err, fs.ErrNotExist) && coordinatorSavedSessionUnused(prev) {
			// Pi creates the session file at its first entry, so an unused
			// fresh session has nothing to resume; begin fresh.
			opts.FreshSession = true
		}
	}
	args := append(slices.Clone(opts.Args), "--mode", "rpc")
	resume := ""
	if !opts.FreshSession && prev.SessionID != "" && prev.SessionFile == "" {
		return errors.New("recorded coordinator session has no file; refusing implicit fresh start")
	}
	if hadPrev && prev.SessionFile != "" && !opts.FreshSession {
		if _, err := os.Stat(prev.SessionFile); err != nil {
			return fmt.Errorf("saved coordinator session %s is unavailable (%v); start a fresh session to begin a new conversation", prev.SessionFile, err)
		}
		resume = prev.SessionFile
		args = append(args, "--session", resume)
	} else {
		args = append(args, "--session-dir", filepath.Join(coordinatorExecDir(), "sessions"))
	}

	transcript, err := openCoordinatorExecTranscript()
	if err != nil {
		return err
	}
	stderr, err := os.OpenFile(filepath.Join(coordinatorExecDir(), "stderr.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		transcript.Close()
		return err
	}
	defer stderr.Close()

	s := &coordinatorExec{
		opts: opts, transcript: transcript, stop: make(chan struct{}), wake: make(chan struct{}, 1),
		sawConfig: initPrefs.HasConfig, inboxPending: prev.InboxPending, lastSample: -1,
		compactor: piCompactor{budget: opts.CompactAt}, stderr: stderr,
		lanes: map[string]*execLane{}, queueTask: map[string]string{}, routedAway: map[string]string{}, laneEnded: map[string]time.Time{}, laneRes: map[string]laneResources{},
	}
	defer func() { _ = s.transcript.Close() }()
	s.meta = coordinatorExecMeta{
		Rotation: prev.Rotation, RotationHold: prev.RotationHold, AutoSince: prev.AutoSince, InboxPending: prev.InboxPending,
		SessionID: prev.SessionID, SessionFile: prev.SessionFile,
		Backend:           rpcBackend,
		PID:               os.Getpid(),
		PIDStart:          processStartTime(os.Getpid()),
		Socket:            coordinatorExecSocket(),
		TranscriptPath:    coordinatorExecTranscriptPath(),
		StartedAt:         time.Now().UTC(),
		Phase:             execPhaseStarting,
		Generation:        rpcID(),
		Recovered:         hadPrev && prev.Phase != execPhaseStopped,
		InboxThrough:      prev.InboxThrough,
		OperatorPrefsHash: initPrefs.Hash,
		LastTurnAt:        prev.LastTurnAt,
		Build:             selfBuild(),
		ReexecError:       opts.reexecError,
	}
	s.mu.Lock()
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}

	cmd := exec.Command(opts.Command[0], append(slices.Clone(opts.Command[1:]), args...)...)
	cmd.Dir, cmd.Env = opts.Dir, opts.Env
	// Hold the lock while publishing the process so the observer, which
	// may run at once, always sees it.
	s.mu.Lock()
	p, err := startRPC(cmd, nil, stderr, s.observe)
	if err != nil {
		s.meta.Phase, s.meta.Error = execPhaseFailed, "start pi: "+err.Error()
		_ = s.saveLocked()
		s.mu.Unlock()
		return err
	}
	s.proc = p
	s.prefsInContext = ""
	s.meta.ChildPID = p.cmd.Process.Pid
	s.meta.ChildStart = processStartTime(s.meta.ChildPID)
	err = s.saveLocked()
	s.mu.Unlock()
	if err == nil {
		err = s.identify(resume, prev.SessionID, prev.SessionFile)
	}
	var recover []Delegation
	if err == nil {
		recover, err = s.reconcile(hadPrev, prev.SessionFile)
	}
	if err == nil {
		err = s.listen()
	}
	if err != nil {
		return s.finish(ctx, err)
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.deliverer(recover)
	}()
	select {
	case <-ctx.Done():
	case <-s.stop:
	case <-p.done:
	}
	err = s.finish(ctx, nil)
	if err == nil && s.restart && ctx.Err() == nil {
		return errExecRestart
	}
	if err == nil && s.reexec != "" && ctx.Err() == nil {
		return &execReexec{binary: s.reexec, generation: s.meta.Generation, build: s.meta.Build}
	}
	return err
}

// identify asks pi which session it runs and, on a resume, that it is the
// saved one: Layer 2 never silently forks its conversation.
func (s *coordinatorExec) identify(resume, previousID, previousFile string) error {
	rec, err := s.proc.call("exec-state-"+rpcID(), "get_state", nil, s.opts.StartTimeout)
	if err != nil {
		return err
	}
	var st struct {
		SessionID   string `json:"sessionId"`
		SessionFile string `json:"sessionFile"`
	}
	if err := json.Unmarshal(rec.Data, &st); err != nil {
		return err
	}
	if st.SessionID == "" || st.SessionFile == "" {
		return errors.New("pi did not identify its persistent session")
	}
	if resume != "" && (st.SessionFile != resume || (previousID != "" && st.SessionID != previousID)) {
		return fmt.Errorf("pi resumed %s, not the saved session %s", st.SessionFile, resume)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opts.FreshSession && (st.SessionID == previousID || st.SessionFile == previousFile) {
		return errors.New("pi did not start a distinct fresh session")
	}
	s.meta.SessionID, s.meta.SessionFile = st.SessionID, st.SessionFile
	// Busy comes from agent_start and agent_settled, which arrive in stream
	// order; get_state's isStreaming may already be stale when read here.
	// Commit the successor identity only after reconciliation, before delivery.
	return nil
}

// reconcile rebuilds the delivery queue from the receipts on disk, settling
// what a previous supervisor left unfinished against the session it ran
// (prevSession for a legacy receipt). A matching message proves delivery;
// absence is not evidence that replaying the command would be safe. It adopts queued
// delegations no client got to enqueue, and returns the delegations a
// previous run delivered that are still open, for the recovery notice.
func (s *coordinatorExec) reconcile(restart bool, prevSession string) ([]Delegation, error) {
	entries, err := os.ReadDir(coordinatorExecRequestsDir())
	if err != nil {
		return nil, err
	}
	type queued struct {
		id   string
		at   time.Time
		task string
	}
	var queue []queued
	var recover []Delegation
	var finalized []string
	seen := map[string]bool{}
	now := time.Now().UTC()
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || validDelegationID(id) != nil {
			continue
		}
		r, err := loadCoordinatorExecReceipt(id)
		if err != nil {
			return nil, fmt.Errorf("read receipt %s: %w", id, err)
		}
		if r.DelegationID != id {
			return nil, fmt.Errorf("receipt identity mismatch for %s", id)
		}
		seen[id] = true
		d, err := GetDelegation(id)
		if errors.Is(err, errDelegationNotFound) || (err == nil && d.Terminal && (r.State != execReceiptRejected || r.Applied)) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if d.CreatedBy == actionCreator {
			continue // never recover as a model prompt
		}
		switch r.State {
		case execReceiptPending:
			queue = append(queue, queued{id, d.CreatedAt, d.Task})
		case execReceiptIntent, execReceiptAccepted:
			if r.SessionFile == "" {
				r.SessionFile = prevSession
				if err := saveCoordinatorExecReceipt(r); err != nil {
					return nil, err
				}
			}
			// A missing message is not proof of non-execution: pi can buffer
			// history. An ambiguous intent stays an intent, never a new prompt.
			if r.State == execReceiptIntent && sessionHasDelegation(r.SessionFile, id) {
				r.State, r.Disposition, r.AnsweredAt = execReceiptAccepted, "recovered", now
				if err := saveCoordinatorExecReceipt(r); err != nil {
					return nil, err
				}
			}
			if !r.Applied && r.State == execReceiptAccepted {
				finalized = append(finalized, id)
			}
			if restart && d.State != DelegationParked {
				recover = append(recover, d)
			}
		case execReceiptRejected:
			if !r.Applied {
				finalized = append(finalized, id)
			}
		case execReceiptSkipped:
		default:
			return nil, fmt.Errorf("unknown receipt state for %s: %q", id, r.State)
		}
	}
	active, err := ActiveDelegations()
	if err != nil {
		return nil, err
	}
	for _, d := range active {
		if d.CreatedBy == actionCreator {
			summary := uncertainReview
			if d.State == DelegationQueued {
				summary = "scoped admission interrupted; not replayed"
			}
			err := s.finishAction(d.ID, DelegationBlocked, summary)
			if err != nil && !errors.Is(err, errDelegationTerminal) {
				return nil, err
			}
			continue
		}
		if seen[d.ID] || d.State != DelegationQueued {
			continue
		}
		r := coordinatorExecReceipt{DelegationID: d.ID, State: execReceiptPending, QueuedAt: now}
		if err := saveCoordinatorExecReceipt(r); err != nil {
			return nil, err
		}
		queue = append(queue, queued{d.ID, d.CreatedAt, s.laneKey(d)})
	}
	sort.SliceStable(queue, func(i, j int) bool { return queue[i].at.Before(queue[j].at) })
	s.mu.Lock()
	for _, q := range queue {
		s.queue = append(s.queue, q.id)
		s.queueTask[q.id] = q.task
	}
	s.finalized = append(s.finalized, finalized...)
	s.mu.Unlock()
	sort.Slice(recover, func(i, j int) bool { return recover[i].CreatedAt.Before(recover[j].CreatedAt) })
	return recover, nil
}

// sessionHasDelegation reports whether pi's saved session holds the user
// message that delivered delegation id: one whose text opens with the
// delegation header naming id. pi writes it as the turn answering it starts.
func sessionHasDelegation(sessionFile, id string) bool {
	if sessionFile == "" {
		return false
	}
	f, err := os.Open(sessionFile)
	if err != nil {
		return false
	}
	defer f.Close()
	found := false
	forEachLine(f, rpcMaxRecord, func(line []byte) bool {
		if !bytes.Contains(line, []byte(id)) {
			return true
		}
		var e struct {
			Type    string `json:"type"`
			Message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "message" || e.Message.Role != "user" {
			return true
		}
		for _, text := range messageTexts(e.Message.Content) {
			if delegationPromptID(text) == id {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// messageTexts are the text blocks of a message's content, which is either
// a string or a list of content blocks.
func messageTexts(content json.RawMessage) []string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return []string{text}
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return nil
	}
	var out []string
	for _, b := range blocks {
		if b.Type == "text" {
			out = append(out, b.Text)
		}
	}
	return out
}

// delegationPromptID is the delegation id in a delegation prompt's header
// line, or "" for any other text.
func delegationPromptID(text string) string {
	head, _, _ := strings.Cut(text, "\n")
	rest, ok := strings.CutPrefix(head, coordinatorExecDelegationTag+" ")
	if !ok {
		return ""
	}
	var h struct {
		DelegationID string `json:"delegation_id"`
	}
	if json.Unmarshal([]byte(rest), &h) != nil {
		return ""
	}
	return h.DelegationID
}

// forEachLine calls fn with each LF-terminated line of r, and a final
// unterminated one, until fn returns false. A line over limit is skipped
// whole rather than ending the scan.
func forEachLine(r io.Reader, limit int, fn func([]byte) bool) {
	br := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	skipping := false
	for {
		part, err := br.ReadSlice('\n')
		if !skipping {
			if len(line)+len(part) > limit {
				skipping, line = true, nil
			} else {
				line = append(line, part...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if !skipping && len(line) > 0 && !fn(bytes.TrimRight(line, "\r\n")) {
			return
		}
		line, skipping = nil, false
		if err != nil {
			return
		}
	}
}

func (s *coordinatorExec) listen() error {
	sock := coordinatorExecSocket()
	l, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		l.Close()
		return err
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		l.Close()
		return err
	}
	s.token = hex.EncodeToString(b[:])
	// Written once the socket listens, as the workers' extension does: a
	// client that finds the token finds a socket to use it on.
	if err := writeAtomicMode(sock+".token", []byte(s.token+"\n"), 0o600); err != nil {
		l.Close()
		return err
	}
	s.listener = l
	if err := s.readyGeneration(); err != nil {
		return err
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		slots := make(chan struct{}, coordinatorExecMaxConns)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			select {
			case slots <- struct{}{}:
			default:
				c.Close()
				continue
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer func() { <-slots; c.Close() }()
				s.serveConn(c)
			}()
		}
	}()
	return nil
}

func (s *coordinatorExec) serveConn(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(coordinatorExecClientTimeout))
	line, err := bufio.NewReader(io.LimitReader(c, 1<<20)).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var req coordinatorExecRequest
	reply := coordinatorExecReply{Error: "bad request"}
	if json.Unmarshal(line, &req) == nil {
		if subtle.ConstantTimeCompare([]byte(req.Token), []byte(s.token)) != 1 {
			reply = coordinatorExecReply{Error: "unauthorized"}
		} else {
			reply = s.handle(req)
		}
	}
	b, err := json.Marshal(reply)
	if err != nil {
		return
	}
	_, _ = c.Write(append(b, '\n'))
}

func (s *coordinatorExec) handle(req coordinatorExecRequest) coordinatorExecReply {
	fail := func(err error) coordinatorExecReply { return coordinatorExecReply{Error: err.Error()} }
	switch req.Op {
	case "status":
		st := s.status()
		return coordinatorExecReply{OK: true, Status: &st}
	case "restart":
		if !s.admission.TryLock() {
			return fail(errors.New("delivery or rotation preflight in progress"))
		}
		defer s.admission.Unlock()
		if err := s.beginRotation(req.Generation, req.Fresh, "manual", execUsage{}, -1); err != nil {
			return fail(err)
		}
		st := s.status()
		return coordinatorExecReply{OK: true, Status: &st}
	case "enqueue_delegation", "enqueue_action":
		return s.enqueue(req)
	case "withdraw":
		return s.withdraw(req.DelegationID)
	case "inbox":
		if !execInboxCursorRE.MatchString(req.Through) {
			return fail(errors.New("inbox needs a 19-digit through cursor"))
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.stopping {
			return fail(errors.New("quartermaster-exec is stopping"))
		}
		if req.Through > s.meta.InboxThrough && req.Through > s.inboxPending {
			previous := s.inboxPending
			s.inboxPending, s.meta.InboxPending = req.Through, req.Through
			if err := s.saveLocked(); err != nil {
				s.inboxPending, s.meta.InboxPending = previous, previous
				return fail(err)
			}
			s.signal()
		}
		return coordinatorExecReply{OK: true, Ack: s.meta.InboxThrough, Queued: s.inboxPending > s.meta.InboxThrough}
	case "answers":
		// The operator answered a decision: tell pi once it is idle.
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.stopping {
			return fail(errors.New("quartermaster-exec is stopping"))
		}
		s.answersPending = true
		s.signal()
		return coordinatorExecReply{OK: true}
	case "tail":
		lines, err := tailCoordinatorExecFile(s.meta.TranscriptPath, req.Lines)
		if err != nil {
			return fail(err)
		}
		return coordinatorExecReply{OK: true, Lines: lines}
	case "stop":
		s.mu.Lock()
		s.stopping = true
		s.meta.Phase = execPhaseStopping
		err := s.saveLocked()
		s.mu.Unlock()
		s.stopOnce.Do(func() { close(s.stop) })
		if err != nil {
			return fail(err)
		}
		return coordinatorExecReply{OK: true}
	case "reexec":
		return s.requestReexec(req)
	}
	return fail(fmt.Errorf("unknown operation %q (want status, enqueue_delegation, enqueue_action, withdraw, inbox, answers, tail, restart, reexec or stop)", req.Op))
}

func (s *coordinatorExec) status() coordinatorExecStatus {
	active, _ := ActiveDelegations()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.meta.status()
	st.Alive = !s.stopping
	st.Busy = s.busy
	st.Pending = len(s.queue)
	st.InFlight = s.inflight
	st.ActiveDelegations = len(active)
	st.TaskCoordinators = s.laneStatusLocked()
	return st
}

// enqueue records a pending receipt for a queued delegation and wakes the
// deliverer. A delegation already received answers with its receipt and
// Deduped, never a second delivery. Goal and task, when given, must match
// the store, which is what pi is told.
func (s *coordinatorExec) enqueue(req coordinatorExecRequest) coordinatorExecReply {
	fail := func(err error) coordinatorExecReply { return coordinatorExecReply{Error: err.Error()} }
	id := strings.TrimSpace(req.DelegationID)
	d, err := GetDelegation(id)
	if err != nil {
		return fail(err)
	}
	if d.CreatedBy == actionCreator || req.Action != nil || req.Op == "enqueue_action" {
		return s.enqueueAction(req, d)
	}
	if g := strings.TrimSpace(req.Goal); g != "" && g != d.Goal {
		return fail(fmt.Errorf("%w: goal does not match stored delegation %s", errDelegation, id))
	}
	if b := strings.TrimSpace(req.Task); b != "" && b != d.Task {
		return fail(fmt.Errorf("%w: task %s does not match stored delegation %s", errDelegation, b, id))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return fail(errors.New("quartermaster-exec is stopping"))
	}
	if r, err := loadCoordinatorExecReceipt(id); err == nil {
		return coordinatorExecReply{OK: true, Receipt: &r, Deduped: true, Queued: r.State == execReceiptPending}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fail(err)
	}
	if d.Terminal {
		return fail(fmt.Errorf("%w: %s is %s", errDelegationTerminal, id, d.State))
	}
	if d.State != DelegationQueued {
		return fail(fmt.Errorf("%w: %s is %s, not queued", errDelegation, id, d.State))
	}
	r := coordinatorExecReceipt{DelegationID: id, State: execReceiptPending, QueuedAt: time.Now().UTC()}
	if err := saveCoordinatorExecReceipt(r); err != nil {
		return fail(err)
	}
	s.queue = append(s.queue, id)
	s.queueTask[id] = s.laneKey(d)
	s.signal()
	return coordinatorExecReply{OK: true, Receipt: &r, Queued: s.busy || s.inflight != "" || len(s.queue) > 1}
}

// observe runs on pi's stdout drain for every record, before a response
// reaches its caller.
func (s *coordinatorExec) observe(raw []byte, rec rpcRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if rec.Type != "message_update" && rec.Type != "tool_execution_update" && !(rec.Type == "response" && rec.Command == "get_session_stats") {
		stamp, _ := json.Marshal(struct {
			At time.Time `json:"at"`
		}{now})
		line := append([]byte(`{"_quartermaster":`), stamp...)
		line = append(line, ',')
		line = append(line, raw[1:]...)
		if _, err := s.transcript.Write(append(line, '\n')); err != nil {
			return err
		}
		s.rotateTranscriptLocked()
	}
	s.observeRotationLocked(raw, rec)
	switch rec.Type {
	case "agent_start":
		s.busy = true
		s.phaseLocked()
		return s.saveLocked()
	case "queue_update":
		s.observeSteerQueueLocked(raw, now)
	case "agent_settled":
		s.busy = false
		s.settled++
		s.meta.LastTurnAt = now
		s.phaseLocked()
		s.signal()
		return s.saveLocked()
	case "response":
		return s.responseLocked(rec, now)
	case "extension_ui_request":
		switch rec.Method {
		case "confirm", "select", "input", "editor":
			// Nobody is at a headless coordinator to answer a dialog. Off the
			// output drain, answer it the operator's way if they already
			// have, else decline it, as a closed dialog would, and put it to
			// them. Neither halts the supervisor.
			s.dialogs++
			p, dlg, session := s.proc, layer2DialogOf(raw), s.meta.SessionFile
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer func() { s.mu.Lock(); s.dialogs--; s.mu.Unlock(); s.signal() }()
				resp := s.resolveDialog(rec.ID, session, dlg)
				if p != nil {
					_ = p.write(resp)
				}
			}()
		}
	}
	return nil
}

// resolveDialog is the response to dialog id, which the pi running session
// (its session file) raised: the operator's waiting answer to the same
// dialog, spent here, or a decline, after recording the dialog as a
// decision and putting it to the operator. A failure to record or put it is
// noted in exec.json, and the dialog declined all the same.
func (s *coordinatorExec) resolveDialog(id, session string, dlg layer2Dialog) map[string]any {
	decline := map[string]any{"type": "extension_ui_response", "id": id, "cancelled": true}
	d, replay, err := takeLayer2Dialog(dlg, session, time.Now().UTC())
	if err != nil {
		s.noteError("dialog "+id, err)
		return decline
	}
	if replay != nil {
		return replay.response(id, dlg)
	}
	if s.opts.OnDecision != nil {
		s.deciding.Lock()
		err := s.opts.OnDecision(d)
		s.deciding.Unlock()
		if err != nil {
			s.noteError("dialog "+id+": put it to the operator", err)
		}
	}
	return decline
}

// responseLocked records pi's answer to a supervisor prompt. The receipt
// is saved here, so even an answer that arrives after its caller gave up
// is kept; the deliverer applies it to the store.
func (s *coordinatorExec) responseLocked(rec rpcRecord, now time.Time) error {
	if rec.Command != "prompt" {
		return nil
	}
	var disp struct {
		Disposition string `json:"disposition"`
	}
	_ = json.Unmarshal(rec.Data, &disp)
	if id, ok := strings.CutPrefix(rec.ID, "delegation-"); ok {
		if err := s.delegationAnswerLocked(id, rec, disp.Disposition, now); err != nil {
			return err
		}
	}
	if through, ok := strings.CutPrefix(rec.ID, "inbox-"); ok {
		s.inboxAnswerLocked(through, rec.Success, now)
	}
	if strings.HasPrefix(rec.ID, "recovery-") {
		s.recoveryAnswerLocked(rec.Success, now)
	}
	if strings.HasPrefix(rec.ID, "answer-") {
		s.answerNoticeLocked(rec.Success, now)
	}
	if strings.HasPrefix(rec.ID, "returned-") {
		s.returnedAnswerLocked(rec.Success, now)
	}
	switch {
	case !rec.Success:
		s.meta.Error = "pi refused " + rec.ID + ": " + rec.Error
	case strings.HasPrefix(s.meta.Error, "pi refused "):
		s.meta.Error = ""
	}
	if rec.ID != "" && rec.ID == s.inflight {
		s.inflight = ""
		if strings.HasPrefix(s.meta.Error, rec.ID+":") {
			s.meta.Error = ""
		}
		// An accepted prompt means a run is starting or under way, busy even
		// before agent_start arrives, unless it already settled.
		if rec.Success && disp.Disposition != "handled" && s.settled == s.settledAtSend {
			s.busy = true
			s.phaseLocked()
		}
	}
	s.signal()
	return s.saveLocked()
}

// delegationAnswerLocked records pi's answer on a delegation's receipt. A
// refusal pauses the delegation queue.
func (s *coordinatorExec) delegationAnswerLocked(id string, rec rpcRecord, disposition string, now time.Time) error {
	r, err := loadCoordinatorExecReceipt(id)
	if err != nil || r.State != execReceiptIntent {
		return nil
	}
	r.AnsweredAt = now
	if rec.Success {
		r.State, r.Disposition = execReceiptAccepted, disposition
		s.queueRefusals = 0
	} else {
		r.State, r.Error, r.Refusals = execReceiptRejected, rec.Error, r.Refusals+1
		s.queueRefusals++
		s.queueHold = now.Add(coordinatorExecBackoff(s.queueRefusals))
	}
	if err := saveCoordinatorExecReceipt(r); err != nil {
		return err
	}
	s.finalized = append(s.finalized, id)
	return nil
}

// inboxAnswerLocked records pi's answer on an inbox notice. A refused
// cursor is kept and retried once the pause is over, never straight away:
// a pi refusing every prompt would otherwise spin.
func (s *coordinatorExec) inboxAnswerLocked(through string, ok bool, now time.Time) {
	if ok {
		s.inboxRefusals = 0
		if through > s.meta.InboxThrough {
			s.meta.InboxThrough = through
		}
		return
	}
	if through > s.inboxPending {
		s.inboxPending = through
	}
	s.inboxRefusals++
	s.inboxHold = now.Add(coordinatorExecBackoff(s.inboxRefusals))
}

// recoveryAnswerLocked records pi's answer on the recovery notice: once
// accepted it is done; refused, it waits out a pause and goes again, as an
// inbox notice does, so open delegations are always re-announced.
func (s *coordinatorExec) recoveryAnswerLocked(ok bool, now time.Time) {
	if ok {
		// Only what the notice named: a task coordinator may have handed
		// back another delegation since it was built.
		s.dropRecoverySentLocked()
		s.recoverySent, s.recoveryRefusal = nil, 0
		return
	}
	s.recoverySent = nil
	s.recoveryRefusal++
	s.recoveryHold = now.Add(coordinatorExecBackoff(s.recoveryRefusal))
}

// answerNoticeLocked records pi's answer on an answers notice: accepted,
// the answers it named are announced; refused, the notice waits out a pause
// and goes again, rebuilt, as an inbox notice does.
func (s *coordinatorExec) answerNoticeLocked(ok bool, now time.Time) {
	hashes := s.announcing
	s.announcing = nil
	if ok {
		s.answerRefusal = 0
		if err := markLayer2Announced(hashes, now); err != nil {
			s.meta.Error = "record answers announced: " + err.Error()
			s.answersPending = true
		}
		return
	}
	s.answersPending = true
	s.answerRefusal++
	s.answerHold = now.Add(coordinatorExecBackoff(s.answerRefusal))
}

// deliverer sends the recovery notice, if any, first, then delivers queued
// work whenever pi is idle, until the supervisor stops or pi exits. It
// looks for answers to announce once at the start: the operator may have
// answered while no supervisor ran.
func (s *coordinatorExec) deliverer(recover []Delegation) {
	s.applyFinalized()
	s.mu.Lock()
	s.answersPending = true
	if len(recover) > 0 {
		s.recovery = recover
	}
	s.mu.Unlock()
	for {
		s.pump()
		select {
		case <-s.wake:
		case <-s.stop:
			return
		case <-s.proc.done:
			return
		}
	}
}

func (s *coordinatorExec) hasReadyWorkLocked(now time.Time, inbox bool) bool {
	return (len(s.recovery) > 0 && !now.Before(s.recoveryHold)) ||
		(s.mainQueueIndexLocked() >= 0 && !now.Before(s.queueHold)) ||
		(s.answersPending && !now.Before(s.answerHold)) ||
		((inbox || len(s.returned) > 0) && !now.Before(s.inboxHold))
}

// reloadOperatorPrefsLocked reloads read-only operator preferences fresh from
// disk (releasing s.mu during disk I/O) before dispatching a coordinator turn.
// Returns ok=false when the caller must stop pumping (backoff active, reload
// failed closed, or supervisor became busy/stopping during the reload).
func (s *coordinatorExec) reloadOperatorPrefsLocked(now time.Time) (OperatorPrefs, bool) {
	if now.Before(s.prefsHold) {
		s.armHoldLocked(s.inboxPending > s.meta.InboxThrough)
		return OperatorPrefs{}, false
	}
	requireCfg := s.opts.RequireOperatorPrefs || s.sawConfig
	coordDir := s.opts.Dir
	s.mu.Unlock()

	prefs, err := reloadOperatorPrefsForRun(now.UTC(), operatorPrefsLoadOpts{
		RequireConfig:                   requireCfg,
		RequireConfigIfPreviouslyLoaded: true,
		SyncCoordinatorDir:              true,
		CoordinatorDir:                  coordDir,
	})
	s.mu.Lock()
	if err != nil {
		s.prefsRefusals++
		s.prefsHold = time.Now().Add(coordinatorExecBackoff(s.prefsRefusals))
		s.meta.Error = sanitizeOperatorPrefError(err)
		_ = s.saveLocked()
		s.armHoldLocked(s.inboxPending > s.meta.InboxThrough)
		return OperatorPrefs{}, false
	}
	if prefs.HasConfig {
		s.sawConfig = true
	}
	s.prefsRefusals = 0
	s.prefsHold = time.Time{}
	metaDirty := false
	if s.meta.OperatorPrefsHash != prefs.Hash {
		s.meta.OperatorPrefsHash = prefs.Hash
		metaDirty = true
	}
	if strings.HasPrefix(s.meta.Error, operatorPrefsErrorPrefix) {
		s.meta.Error = ""
		metaDirty = true
	}
	if metaDirty {
		_ = s.saveLocked()
	}
	if s.stopping || s.busy || s.inflight != "" {
		return OperatorPrefs{}, false
	}
	return prefs, true
}

func (s *coordinatorExec) pump() {
	s.admission.Lock()
	defer s.admission.Unlock()
	for {
		s.applyFinalized()
		// Task coordinators run whatever the main pi is doing.
		s.startLanes()
		s.routeInbox()
		s.steerLanes()
		s.mu.Lock()
		if !s.settledLocked() || s.meta.RotationHold != "" {
			steer := s.steerReadyLocked(time.Now())
			s.mu.Unlock()
			if steer {
				s.steerInbox()
			}
			return
		}
		if s.steer.through != "" {
			// The turn settled with a steer not seen delivered: take it back
			// from pi's queue, or confirm pi already used it.
			s.mu.Unlock()
			s.reconcileSteer()
			continue
		}
		now := time.Now()
		inbox := s.inboxPending > s.meta.InboxThrough
		if !s.hasReadyWorkLocked(now, inbox) {
			s.armHoldLocked(inbox)
			s.mu.Unlock()
			s.rotationBoundary("")
			return
		}
		prefs, ok := s.reloadOperatorPrefsLocked(now)
		if !ok {
			s.mu.Unlock()
			return
		}
		now = time.Now()
		reqID, text, held := s.takeRecoveryLocked(now)
		if held {
			s.mu.Unlock()
			return
		}
		if reqID != "" {
			s.mu.Unlock()
			if !s.sendNotice(reqID, s.wakeupPrompt(text, prefs, now)) {
				return
			}
			continue
		}
		if i := s.mainQueueIndexLocked(); i >= 0 && !now.Before(s.queueHold) {
			id := s.queue[i]
			s.queue = slices.Delete(slices.Clone(s.queue), i, i+1)
			s.mu.Unlock()
			if !s.deliver(id, prefs) {
				// A transient failure: put it back first in line and retry
				// shortly, rather than spinning or dropping it.
				s.mu.Lock()
				s.queue = append([]string{id}, s.queue...)
				s.mu.Unlock()
				s.retrySoon()
				return
			}
			continue
		}
		reqID, text, held = s.takeAnswersLocked(now)
		if held {
			s.mu.Unlock()
			return
		}
		if reqID != "" {
			s.mu.Unlock()
			if !s.sendNotice(reqID, s.wakeupPrompt(text, prefs, now)) {
				return
			}
			continue
		}
		if reqID, text := s.takeReturnedLocked(now); reqID != "" {
			s.mu.Unlock()
			if !s.sendNotice(reqID, s.wakeupPrompt(text, prefs, now)) {
				s.mu.Lock()
				s.returned = append(s.returning, s.returned...)
				s.returning = nil
				s.mu.Unlock()
				return
			}
			continue
		}
		inbox = s.inboxPending > s.meta.InboxThrough
		if inbox && !now.Before(s.inboxHold) {
			through, from := s.inboxPending, s.meta.InboxThrough
			reqID := "inbox-" + through
			s.mu.Unlock()
			text, routedOnly := s.inboxWake(from, through)
			if routedOnly {
				// Every new item went to a task coordinator.
				s.mu.Lock()
				s.inboxAnswerLocked(through, true, time.Now())
				_ = s.saveLocked()
				s.mu.Unlock()
				continue
			}
			if !s.sendNotice(reqID, s.wakeupPrompt(text, prefs, now)) {
				return
			}
			continue
		}
		s.armHoldLocked(inbox)
		s.mu.Unlock()
		s.rotationBoundary("")
		return
	}
}

// sendNotice samples with the actual prospective prompt, before publishing an
// intent or issuing RPC. All notices retain their durable backing until ack.
func (s *coordinatorExec) sendNotice(id, text string) bool {
	held := s.rotationBoundary(text)
	s.mu.Lock()
	if held || !s.settledLocked() {
		if strings.HasPrefix(id, "answer-") {
			s.answersPending = true
			s.announcing = nil
		}
		s.mu.Unlock()
		return false
	}
	s.inflight, s.settledAtSend = id, s.settled
	s.notePromptSentLocked(text)
	s.mu.Unlock()
	s.send(id, text)
	return true
}

// coordinatorExecRecoveryNotice is the recovery notice as it stands now:
// the recorded delegations still open, read from the store at send time, so
// one that finished while the notice waited (pi refusing it, its pause) is
// not announced as open. "" when none is still open.
func coordinatorExecRecoveryNotice(recorded []Delegation) string {
	open := make([]Delegation, 0, len(recorded))
	for _, d := range recorded {
		cur, err := GetDelegation(d.ID)
		switch {
		case errors.Is(err, errDelegationNotFound):
			continue
		case err != nil:
			// Unreadable for now: announce it as reconcile found it rather
			// than drop open work from the notice.
			cur = d
		case cur.Terminal || cur.State == DelegationParked:
			continue
		}
		if r, e := loadCoordinatorExecReceipt(cur.ID); e == nil && r.State == execReceiptIntent {
			cur.Summary = "Delivery uncertain. Verify durable effects; do not repeat the ask."
		}
		open = append(open, cur)
	}
	if len(open) == 0 {
		return ""
	}
	return coordinatorExecRecoveryPrompt(open)
}

// dropRecoverySentLocked removes the delegations the recovery notice named
// from the list, keeping any handed back since; nil once none is left.
func (s *coordinatorExec) dropRecoverySentLocked() {
	s.recovery = slices.DeleteFunc(s.recovery, func(d Delegation) bool { return slices.Contains(s.recoverySent, d.ID) })
	if len(s.recovery) == 0 {
		s.recovery = nil
	}
}

// takeRecoveryLocked prepares the recovery notice when one is waiting
// and not paused, returning its request id and its text, built from the
// store as it is now (it lets go of the lock while it reads the store); ""
// otherwise. A notice with nothing left to announce is dropped. held
// reports that pi got busy or the supervisor began stopping meanwhile, so
// nothing more goes out now.
func (s *coordinatorExec) takeRecoveryLocked(now time.Time) (reqID, text string, held bool) {
	if len(s.recovery) == 0 || now.Before(s.recoveryHold) {
		return "", "", false
	}
	recorded := slices.Clone(s.recovery)
	s.recoverySent = nil
	for _, d := range recorded {
		s.recoverySent = append(s.recoverySent, d.ID)
	}
	s.mu.Unlock()
	text = coordinatorExecRecoveryNotice(recorded)
	s.mu.Lock()
	switch {
	case s.stopping || s.busy || s.inflight != "":
		return "", "", true
	case len(s.recovery) == 0:
		return "", "", false
	case text == "":
		// Every delegation it named has finished or parked since.
		s.dropRecoverySentLocked()
		s.recoverySent, s.recoveryRefusal = nil, 0
		return "", "", false
	}
	s.recoverySends++
	reqID = fmt.Sprintf("recovery-%s-%d", s.meta.Generation, s.recoverySends)
	return reqID, text, false
}

// takeAnswersLocked prepares the answers notice when the operator has
// answered decisions pi was not told of and the notice is not paused,
// returning its request id and text, built from the store (it lets go of
// the lock while it reads the store); "" otherwise. held reports that pi got
// busy or the supervisor began stopping meanwhile.
func (s *coordinatorExec) takeAnswersLocked(now time.Time) (reqID, text string, held bool) {
	if !s.answersPending || now.Before(s.answerHold) {
		return "", "", false
	}
	s.answersPending = false
	s.mu.Unlock()
	ds, err := unannouncedLayer2Answers(now)
	s.mu.Lock()
	if err != nil {
		s.meta.Error = "read answers: " + err.Error()
		s.answersPending = true
		s.answerRefusal++
		s.answerHold = now.Add(coordinatorExecBackoff(s.answerRefusal))
		return "", "", false
	}
	switch {
	case s.stopping || s.busy || s.inflight != "":
		s.answersPending = s.answersPending || len(ds) > 0
		return "", "", true
	case len(ds) == 0:
		return "", "", false
	}
	s.announcing = make([]string, len(ds))
	for i, d := range ds {
		s.announcing[i] = d.Hash
	}
	s.answerSends++
	reqID = fmt.Sprintf("answer-%s-%d", s.meta.Generation, s.answerSends)
	return reqID, coordinatorExecAnswerPrompt(ds), false
}

// armHoldLocked wakes the deliverer when the first pause holding back
// pending work ends.
func (s *coordinatorExec) armHoldLocked(inbox bool) {
	effectiveHold := func(h time.Time) time.Time {
		if s.prefsHold.After(h) {
			return s.prefsHold
		}
		return h
	}
	var holds []time.Time
	// Delegations waiting only for a free task coordinator need no alarm:
	// a lane ending wakes the deliverer.
	if len(s.queue) > 0 && (s.mainQueueIndexLocked() >= 0 || time.Now().Before(effectiveHold(s.queueHold))) {
		holds = append(holds, effectiveHold(s.queueHold))
	}
	if inbox || len(s.returned) > 0 {
		holds = append(holds, effectiveHold(s.inboxHold))
	}
	if len(s.recovery) > 0 {
		holds = append(holds, effectiveHold(s.recoveryHold))
	}
	if s.answersPending {
		holds = append(holds, effectiveHold(s.answerHold))
	}
	if len(holds) > 0 {
		s.wakeAtLocked(slices.MinFunc(holds, func(a, b time.Time) int { return a.Compare(b) }))
	}
}

// wakeAtLocked wakes the deliverer at at, replacing any earlier alarm.
func (s *coordinatorExec) wakeAtLocked(at time.Time) {
	d := max(time.Until(at), 0)
	if s.timer == nil {
		s.timer = time.AfterFunc(d, s.signal)
		return
	}
	s.timer.Reset(d)
}

// deliver prompts pi with one queued delegation, recording intent first.
// It reports false for a failure worth retrying, with the receipt still
// pending.
func (s *coordinatorExec) deliver(id string, prefs OperatorPrefs) bool {
	r, err := loadCoordinatorExecReceipt(id)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		s.noteError("delegation-"+id+": read receipt", err)
		return false
	}
	if r.State != execReceiptPending {
		return true
	}
	d, err := GetDelegation(id)
	if errors.Is(err, errDelegationNotFound) || (err == nil && d.Terminal) {
		r.State = execReceiptSkipped
		if err != nil {
			r.Error = err.Error()
		} else {
			r.Error = "delegation already " + d.State
		}
		if err := saveCoordinatorExecReceipt(r); err != nil {
			s.noteError("delegation-"+id+": record skip", err)
			return false
		}
		return true
	}
	if err != nil {
		s.noteError("delegation-"+id+": read delegation", err)
		return false
	}
	text := s.wakeupPrompt(coordinatorExecDelegationPrompt(d), prefs, time.Now())
	reqID := "delegation-" + id
	if s.rotationBoundary(text) {
		return false
	}
	s.mu.Lock()
	if !s.settledLocked() {
		s.mu.Unlock()
		return false // still pending on disk; do not publish an intent
	}
	r.SessionFile = s.meta.SessionFile
	r.State, r.Hash, r.SentAt, r.Generation = execReceiptIntent, sha256Hex([]byte(text)), time.Now().UTC(), s.meta.Generation
	if err := publishDelegationIntent(&r); err != nil {
		s.mu.Unlock()
		s.noteError(reqID+": record intent", err)
		return false
	}
	if r.State == execReceiptSkipped {
		s.mu.Unlock()
		return true
	}
	s.inflight, s.settledAtSend = reqID, s.settled
	s.notePromptSentLocked(text)
	s.mu.Unlock()
	s.send(reqID, text)
	return true
}

// withdraw drops a canceled delegation from the queue at once, whether it
// waits for the main pi or a task coordinator lane, so it neither counts as
// pending nor holds its task while a turn runs. It runs on the connection,
// not the deliverer, and decides only from the durable record: a
// delegation still open stays queued. It is an optimization; the fence in
// publishDelegationIntent is what keeps a canceled delegation from a model.
func (s *coordinatorExec) withdraw(id string) coordinatorExecReply {
	id = strings.TrimSpace(id)
	if err := validDelegationID(id); err != nil {
		return coordinatorExecReply{Error: err.Error()}
	}
	d, err := GetDelegation(id)
	if err != nil {
		return coordinatorExecReply{Error: err.Error()}
	}
	if !d.Terminal {
		return coordinatorExecReply{OK: true}
	}
	s.mu.Lock()
	i := slices.Index(s.queue, id)
	if i >= 0 {
		s.queue = slices.Delete(slices.Clone(s.queue), i, i+1)
		delete(s.queueTask, id)
	}
	s.mu.Unlock()
	if i < 0 {
		return coordinatorExecReply{OK: true}
	}
	if r, err := loadCoordinatorExecReceipt(id); err == nil && r.State == execReceiptPending {
		r.State, r.Error = execReceiptSkipped, "delegation already "+d.State
		if err := saveCoordinatorExecReceipt(r); err != nil {
			s.noteError("delegation-"+id+": record skip", err)
		}
	}
	s.signal()
	return coordinatorExecReply{OK: true}
}

// notifyCoordinatorWithdrawn tells a running supervisor that delegation id
// was canceled, so it leaves the queue now rather than when it comes up.
// Best effort: the durable cancellation already stands.
func notifyCoordinatorWithdrawn(id string) {
	_, _ = coordinatorExecCall(coordinatorExecRequest{Op: "withdraw", DelegationID: id})
}

// Serialize the last check after rotation/lane startup with work cancel.
// Intent, not pi's later acknowledgement, ends the cancellation window.
func publishDelegationIntent(r *coordinatorExecReceipt) error {
	return withDelegationLock(r.DelegationID, func() error {
		d, err := GetDelegation(r.DelegationID)
		if err != nil {
			return err
		}
		if d.State != DelegationQueued || d.CreatedBy == actionCreator {
			r.State, r.Error = execReceiptSkipped, "not queued for model delivery"
		}
		return saveCoordinatorExecReceipt(*r)
	})
}

func (s *coordinatorExec) noteError(what string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meta.Error = what + ": " + err.Error()
	_ = s.saveLocked()
}

// retrySoon wakes the deliverer after a pause, to retry what failed.
func (s *coordinatorExec) retrySoon() { time.AfterFunc(time.Second, s.signal) }

// send prompts pi, queued behind any turn it is already running. A timeout
// leaves the prompt in flight, holding the queue until pi answers; pi
// failing ends the supervisor.
func (s *coordinatorExec) send(reqID, text string) {
	_, err := s.proc.call(reqID, "prompt", map[string]any{"message": text, "streamingBehavior": "followUp"}, rpcCommandTimeout)
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight == reqID {
		s.meta.Error = reqID + ": " + err.Error()
		_ = s.saveLocked()
	}
}

func (s *coordinatorExec) applyFinalized() {
	s.mu.Lock()
	ids := s.finalized
	s.finalized = nil
	s.mu.Unlock()
	var retry []string
	for _, id := range ids {
		if err := s.applyReceipt(id); err != nil {
			retry = append(retry, id)
			s.noteError("apply "+id, err)
		}
	}
	if len(retry) > 0 {
		s.mu.Lock()
		s.finalized = append(s.finalized, retry...)
		s.mu.Unlock()
		s.retrySoon()
	}
}

// applyReceipt reflects pi's answer in the delegation store. Accepted marks
// a still-queued delegation running. Rejected sends it again, first in line
// once the queue's pause is over, until pi has refused it
// coordinatorExecMaxRefusals times; then it ends blocked, through the
// OnTerminal hook.
func (s *coordinatorExec) applyReceipt(id string) error {
	r, err := loadCoordinatorExecReceipt(id)
	if err != nil || r.Applied {
		return nil
	}
	switch r.State {
	case execReceiptAccepted:
		// Only a queued delegation becomes running, checked under its lock:
		// a late apply (a retry, or a restart) must not undo a parked the
		// model set meanwhile.
		_, _, err = TransitionDelegationIf(id, DelegationQueued, DelegationRunning, "delivered to the background coordinator", coordinatorExecActor, time.Time{})
	case execReceiptRejected:
		if r.Refusals < coordinatorExecMaxRefusals {
			r = coordinatorExecReceipt{DelegationID: id, State: execReceiptPending, QueuedAt: r.QueuedAt, Requeued: r.Requeued, Refusals: r.Refusals, Error: r.Error}
			if err := saveCoordinatorExecReceipt(r); err != nil {
				return err
			}
			s.mu.Lock()
			s.queue = append([]string{id}, s.queue...)
			s.mu.Unlock()
			return nil
		}
		_, err = ReplyDelegation(id, DelegationReply{
			State:   DelegationBlocked,
			Summary: fmt.Sprintf("pi refused the delegation %d times", r.Refusals),
			Error:   r.Error,
			By:      coordinatorExecActor,
		}, time.Time{}, s.opts.OnTerminal)
	default:
		return nil
	}
	if err != nil && !errors.Is(err, errDelegationTerminal) {
		return err
	}
	r.Applied = true
	return saveCoordinatorExecReceipt(r)
}

// finish shuts the supervisor down: no new requests, pi's stdin closed and
// pi waited for (it finishes a running turn first), exec.json closed out.
func (s *coordinatorExec) finish(ctx context.Context, cause error) error {
	s.mu.Lock()
	s.stopping = true
	if s.meta.Phase != execPhaseFailed {
		s.meta.Phase = execPhaseStopping
	}
	_ = s.saveLocked()
	p := s.proc
	s.mu.Unlock()
	if s.listener != nil {
		_ = s.listener.Close()
	}
	_ = os.Remove(coordinatorExecSocket() + ".token")
	_ = os.Remove(coordinatorExecSocket())
	s.stopOnce.Do(func() { close(s.stop) })
	// Lanes finish their turns, as the main pi does, then close.
	s.mu.Lock()
	for _, l := range s.lanes {
		if l.proc != nil {
			l.proc.stop()
		}
	}
	s.mu.Unlock()
	var exitErr error
	if p != nil {
		select {
		case <-p.done:
			exitErr = p.err
		default:
		}
		p.stop()
		<-p.exited
		<-p.drained
	}
	s.lanesWG.Wait()
	s.wg.Wait()
	// The deliverer may have stopped with answers still to apply.
	s.applyFinalized()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rewindForReturnedLocked()
	s.meta.ChildPID, s.meta.ChildStart = 0, ""
	s.busy = false
	if s.timer != nil {
		s.timer.Stop()
	}
	if s.laneTimer != nil {
		s.laneTimer.Stop()
	}
	switch {
	case cause != nil:
		s.meta.Phase, s.meta.Error = execPhaseFailed, cause.Error()
	case exitErr != nil && ctx.Err() == nil:
		cause = fmt.Errorf("pi exited on its own: %w", exitErr)
		s.meta.Phase, s.meta.Error = execPhaseFailed, cause.Error()
	default:
		s.meta.Phase = execPhaseStopped
	}
	if err := s.saveLocked(); err != nil && cause == nil {
		return err
	}
	return cause
}

// openCoordinatorExecTranscript opens the transcript for appending,
// rotating it first when it is over its size cap.
func openCoordinatorExecTranscript() (*os.File, error) {
	path := coordinatorExecTranscriptPath()
	if fi, err := os.Stat(path); err == nil && fi.Size() > coordinatorExecTranscriptMax {
		_ = os.Rename(path, path+".1")
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

// rotateTranscriptLocked keeps the transcript to two files of about
// coordinatorExecTranscriptMax each: past the cap, the current file becomes
// events.jsonl.1 and a new one starts. If the new one can't be opened,
// writing carries on in the old.
func (s *coordinatorExec) rotateTranscriptLocked() {
	fi, err := s.transcript.Stat()
	if err != nil || fi.Size() <= coordinatorExecTranscriptMax {
		return
	}
	path := coordinatorExecTranscriptPath()
	if os.Rename(path, path+".1") != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_ = s.transcript.Close()
	s.transcript = f
}

// processStartTime identifies one incarnation of pid: Linux's
// /proc/<pid>/stat start time ("proc:<ticks>"), else ps's start time
// ("ps:<lstart>", as on macOS), else "" when neither can be read.
func processStartTime(pid int) string {
	if t := procStartTime(pid); t != "" {
		return "proc:" + t
	}
	if t := psStartTime(pid); t != "" {
		return "ps:" + t
	}
	return ""
}

// processStartTimeLike reads pid's start time the way recorded was read, so
// a passing failure of one source never compares it with the other's.
func processStartTimeLike(pid int, recorded string) string {
	switch {
	case strings.HasPrefix(recorded, "proc:"):
		if t := procStartTime(pid); t != "" {
			return "proc:" + t
		}
	case strings.HasPrefix(recorded, "ps:"):
		if t := psStartTime(pid); t != "" {
			return "ps:" + t
		}
	}
	return ""
}

func procStartTime(pid int) string {
	if pid <= 0 {
		return ""
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	end := bytes.LastIndex(b, []byte(") "))
	if end < 0 {
		return ""
	}
	// After "pid (comm) ", fields begin at state (field 3); starttime is 22.
	fields := strings.Fields(string(b[end+2:]))
	if len(fields) < 20 {
		return ""
	}
	return fields[19]
}

func psStartTime(pid int) string {
	if pid <= 0 {
		return ""
	}
	cmd := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.Join(strings.Fields(string(out)), " ")
}

// sameProcess reports whether pid is alive and, where a start time was
// recorded and can be read again, still the process it was: a PID recycled
// after a reboot or crash doesn't count. Unreadable start times count as the
// same process, the safe side for a guard against a second pi.
func sameProcess(pid int, start string) bool {
	if pid <= 0 || !processAlive(pid) {
		return false
	}
	if start == "" {
		return true
	}
	now := processStartTimeLike(pid, start)
	return now == "" || now == start
}

// tailCoordinatorExecFile is the last n (default 20, at most 200) complete
// lines of the transcript, read from at most its last 256 KiB, each cut to
// 8 KiB.
func tailCoordinatorExecFile(path string, n int) ([]string, error) {
	if n <= 0 {
		n = coordinatorExecTailDefault
	}
	n = min(n, coordinatorExecTailMax)
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	off := max(0, fi.Size()-coordinatorExecTailBytes)
	buf := make([]byte, fi.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
		buf = buf[:i] // drop a partial last record
	} else {
		return nil, nil
	}
	lines := strings.Split(string(buf), "\n")
	if off > 0 && len(lines) > 1 {
		lines = lines[1:] // the first is a partial record
	} else if off > 0 {
		lines[0] = "…" + lines[0] // the last record alone is longer than the window
	}
	lines = lines[max(0, len(lines)-n):]
	for i, l := range lines {
		if len(l) > coordinatorExecLineMax {
			lines[i] = strings.ToValidUTF8(l[:coordinatorExecLineMax], "") + "…"
		}
	}
	return lines, nil
}

func coordinatorExecDelegationPrompt(d Delegation) string {
	head, _ := compatjson.Marshal(struct {
		DelegationID string    `json:"delegation_id"`
		Task         string    `json:"bead,omitempty"` // compat: phase B (#434)
		CreatedBy    string    `json:"created_by,omitempty"`
		CreatedAt    time.Time `json:"created_at"`
	}{d.ID, d.Task, d.CreatedBy, d.CreatedAt})
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n", coordinatorExecDelegationTag, head)
	b.WriteString("The Desk Session delegated this to you, the background coordinator.\n\nGoal:\n")
	b.WriteString(d.Goal)
	b.WriteString("\n\n")
	if d.Task != "" {
		fmt.Fprintf(&b, "Focus task: %s (`quartermaster task show %s`).\n", d.Task, d.Task)
	}
	b.WriteString("Work it as you would a coordinator request from the user, within the task's authority and its repository profile; it approves nothing on its own. ")
	b.WriteString("A decision only the user can make, while other work goes on, goes on its task as needs_me, where the Desk Session sees it; the delegation stays open meanwhile. ")
	b.WriteString("When it ends, report back exactly once:\n")
	fmt.Fprintf(&b, "  quartermaster coordinator reply %s --status done --summary \"<what happened>\" [--tasks <id,...>]\n", d.ID)
	fmt.Fprintf(&b, "  quartermaster coordinator reply %s --status blocked --summary \"<why it could not be done>\"\n", d.ID)
	fmt.Fprintf(&b, "  quartermaster coordinator reply %s --status needs_tj --summary \"<the one question only the user can answer>\"\n", d.ID)
	return b.String()
}

func coordinatorExecRecoveryPrompt(ds []Delegation) string {
	count := len(ds)
	ds = ds[:min(count, 16)]
	ids := make([]string, len(ds))
	for i, d := range ds {
		ids[i] = d.ID
	}
	head, _ := compatjson.Marshal(struct {
		DelegationIDs []string `json:"delegation_ids"`
	}{ids})
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n", coordinatorExecRecoveryTag, head)
	b.WriteString("[quartermaster: automated, not the user, approves nothing] Session handoff: inspect these open deliveries (some may be ambiguous). This is not a new ask, command or approval. Do not replay them:\n")
	for _, d := range ds {
		task := ""
		if d.Task != "" {
			task = " (task " + shortTitle(d.Task, 80) + ")"
		}
		fmt.Fprintf(&b, "- %s%s [%s] goal: %s; checkpoint: %s\n", d.ID, task, d.State, shortTitle(d.Goal, 180), shortTitle(d.Summary, 120))
	}
	fmt.Fprintf(&b, "Showing %d of %d; use `quartermaster coordinator status` for the full list and `quartermaster coordinator status <id>` for durable details.\n", len(ds), count)
	b.WriteString("Re-check each one's real state (`quartermaster task show`, `gh`) before acting, then continue it or report it with `quartermaster coordinator reply <id> --status done|blocked|needs_tj --summary \"...\"`.\n")
	return b.String()
}

// coordinatorExecInboxLimit caps the inbox items one wake lists.
const coordinatorExecInboxLimit = 12

// inboxWakePrompt is the inbox wake for the items after from through
// through, listed in the wake itself: a wake that only says the inbox changed
// costs pi a model call to look, and every call re-reads the whole session.
// Without readable items it falls back to pointing at quartermaster context.
func (s *coordinatorExec) inboxWakePrompt(from, through string) string {
	text, _ := s.inboxWake(from, through)
	if text == "" {
		return coordinatorExecInboxPrompt(through)
	}
	return text
}

// inboxWake is inboxWakePrompt, less the items routed to task
// coordinators; routedOnly reports that they were all of them, so the wake
// has nothing to say and text is "".
func (s *coordinatorExec) inboxWake(from, through string) (text string, routedOnly bool) {
	read := s.opts.ReadInbox
	if read == nil {
		read = readInbox
	}
	items, err := read()
	if err != nil {
		return coordinatorExecInboxPrompt(through), false
	}
	wake, omitted := coordinatorExecInboxDelta(items, from, through)
	s.mu.Lock()
	wake, routed := s.filterRoutedLocked(wake)
	owners := s.laneOwnersLocked()
	s.mu.Unlock()
	if len(wake) == 0 {
		if routed > 0 && omitted == 0 {
			return "", true
		}
		return coordinatorExecInboxPrompt(through), false
	}
	return coordinatorExecInboxDeltaPrompt(through, wake, omitted) + owners, false
}

// coordinatorExecInboxDelta picks the pending items a wake covers: those
// after from, at or before through, that wake the coordinator. It keeps the
// newest coordinatorExecInboxLimit, oldest first, and counts the rest.
func coordinatorExecInboxDelta(items []InboxItem, from, through string) ([]InboxItem, int) {
	var out []InboxItem
	for _, it := range items {
		at := fmt.Sprintf("%019d", it.At.UnixNano())
		if at <= from || at > through || it.Kind == EventCoordinatorExecDown {
			continue
		}
		out = append(out, it)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	omitted := max(0, len(out)-coordinatorExecInboxLimit)
	return out[omitted:], omitted
}

func coordinatorExecInboxDeltaPrompt(through string, items []InboxItem, omitted int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s {\"through\":%q}\n", coordinatorExecInboxTag, through)
	b.WriteString("[quartermaster ticker: automated, not the user, approves nothing] New inbox items (`quartermaster inbox done <file>` when handled):\n")
	for _, it := range items {
		task := it.Task
		if task == "" {
			task = "-"
		}
		fmt.Fprintf(&b, "- %s %s [%s] %s\n", it.At.UTC().Format("15:04Z"), task, it.Kind, shortTitle(oneLine(it.Summary), 300))
		if it.File != "" {
			fmt.Fprintf(&b, "  file: %s\n", it.File)
		}
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "%d older new items are not listed: `quartermaster context --section inbox`.\n", omitted)
	}
	b.WriteString("Handle these: routine questions you answer on the evidence, stop lines and RUN: commands stay with the operator. Run `quartermaster context` only for state this wake does not carry.\n")
	return b.String()
}

func coordinatorExecInboxPrompt(through string) string {
	return fmt.Sprintf("%s {\"through\":%q}\n[quartermaster ticker: automated, not the user, approves nothing] The inbox has changed. Run `quartermaster context`.\n", coordinatorExecInboxTag, through)
}

// coordinatorExecWakeupPrompt attaches the live [quartermaster.clocks] header
// line right after line 1 and appends freshly reloaded read-only operator
// preferences, preserving every structured opening tag line verbatim.
func coordinatorExecWakeupPrompt(base string, prefs OperatorPrefs, now time.Time) string {
	return coordinatorExecWakeupPromptWith(base, prefs, now, formatOperatorPrefsForTurn(prefs))
}

func coordinatorExecWakeupPromptWith(base string, prefs OperatorPrefs, now time.Time, block string) string {
	cfg := defaultConfig()
	if prefs.HasConfig {
		cfg = prefs.Config
	}
	return appendOperatorPrefsBlock(formatCoordinatorWakeupHeader(base, cfg, now), block)
}

// wakeupPrompt is coordinatorExecWakeupPrompt, except that while pi already
// holds these exact preferences in full (see prefsInContext) it carries the
// one-line unchanged marker instead of the block.
func (s *coordinatorExec) wakeupPrompt(base string, prefs OperatorPrefs, now time.Time) string {
	s.mu.Lock()
	held := s.prefsInContext != "" && s.prefsInContext == prefs.ShortHash()
	s.mu.Unlock()
	if held {
		return coordinatorExecWakeupPromptWith(base, prefs, now, formatOperatorPrefsUnchanged(prefs))
	}
	return coordinatorExecWakeupPrompt(base, prefs, now)
}

// notePromptSentLocked records the preferences block text carries in full, if
// any, as now in pi's context. Call it only when text is actually sent.
func (s *coordinatorExec) notePromptSentLocked(text string) {
	if h := fullOperatorPrefsHash(text); h != "" {
		s.prefsInContext = h
	}
}

// coordinatorExecClient talks to a live supervisor's control socket.
type coordinatorExecClient struct {
	sock, token string
}

// coordinatorExecDial finds the live supervisor's socket and token.
func coordinatorExecDial() (coordinatorExecClient, bool) {
	sock := coordinatorExecSocket()
	tok, err := os.ReadFile(sock + ".token")
	if err != nil || len(bytes.TrimSpace(tok)) == 0 {
		return coordinatorExecClient{}, false
	}
	if fi, err := os.Stat(sock); err != nil || fi.Mode()&os.ModeSocket == 0 {
		return coordinatorExecClient{}, false
	}
	return coordinatorExecClient{sock: sock, token: strings.TrimSpace(string(tok))}, true
}

func (c coordinatorExecClient) call(req coordinatorExecRequest) (coordinatorExecReply, error) {
	req.Token = c.token
	conn, err := net.DialTimeout("unix", c.sock, coordinatorExecClientTimeout)
	if err != nil {
		return coordinatorExecReply{}, fmt.Errorf("%w: %v", errCoordinatorExecDown, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(coordinatorExecClientTimeout))
	b, err := json.Marshal(req)
	if err != nil {
		return coordinatorExecReply{}, err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return coordinatorExecReply{}, err
	}
	line, err := bufio.NewReader(io.LimitReader(conn, 4<<20)).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return coordinatorExecReply{}, err
	}
	var r coordinatorExecReply
	if err := json.Unmarshal(line, &r); err != nil {
		return coordinatorExecReply{}, fmt.Errorf("bad reply from %s: %w", filepath.Base(c.sock), err)
	}
	if !r.OK {
		return r, fmt.Errorf("quartermaster-exec %s: %s", req.Op, r.Error)
	}
	return r, nil
}

func coordinatorExecCall(req coordinatorExecRequest) (coordinatorExecReply, error) {
	c, ok := coordinatorExecDial()
	if !ok {
		return coordinatorExecReply{}, errCoordinatorExecDown
	}
	return c.call(req)
}

// coordinatorExecStatusNow reports Layer 2 live from its socket, or else
// from exec.json: Alive false, and Stale when exec.json says a pi-rpc
// supervisor is running whose process is gone.
func coordinatorExecStatusNow() (coordinatorExecStatus, error) {
	if r, err := coordinatorExecCall(coordinatorExecRequest{Op: "status"}); err == nil && r.Status != nil {
		return *r.Status, nil
	}
	active, err := ActiveDelegations()
	if err != nil {
		return coordinatorExecStatus{}, err
	}
	m, err := loadCoordinatorExecMeta()
	if errors.Is(err, fs.ErrNotExist) {
		return coordinatorExecStatus{Phase: execPhaseNone, ActiveDelegations: len(active)}, nil
	}
	if err != nil {
		return coordinatorExecStatus{}, err
	}
	st := m.status()
	st.ActiveDelegations = len(active)
	switch m.Phase {
	case execPhaseStopped, execPhaseFailed:
	default:
		if m.Backend == rpcBackend && !sameProcess(m.PID, m.PIDStart) {
			st.Stale = true
		}
	}
	return st, nil
}

// enqueueCoordinatorExecDelegation hands d to the live supervisor, which
// delivers it once pi is idle. Queued reports that it waits behind a turn
// or other delegations; Deduped that the supervisor already had it.
func enqueueCoordinatorExecDelegation(d Delegation) (coordinatorExecReply, error) {
	return coordinatorExecCall(coordinatorExecRequest{Op: "enqueue_delegation", DelegationID: d.ID, Goal: d.Goal, Task: d.Task})
}

// notifyCoordinatorExecInbox tells Layer 2 the inbox changed through
// cursor (a 19-digit UnixNano). It coalesces: one notice carries the newest
// cursor. ack is the newest cursor pi has accepted.
func notifyCoordinatorExecInbox(through string) (ack string, queued bool, err error) {
	r, err := coordinatorExecCall(coordinatorExecRequest{Op: "inbox", Through: through})
	return r.Ack, r.Queued, err
}

// tailCoordinatorExec is the end of the Layer 2 transcript, from the live
// supervisor or, when it is down, from the file.
func tailCoordinatorExec(n int) ([]string, error) {
	if r, err := coordinatorExecCall(coordinatorExecRequest{Op: "tail", Lines: n}); err == nil {
		return r.Lines, nil
	}
	path := coordinatorExecTranscriptPath()
	if m, err := loadCoordinatorExecMeta(); err == nil && m.TranscriptPath != "" {
		path = m.TranscriptPath
	}
	return tailCoordinatorExecFile(path, n)
}

// stopCoordinatorExec asks the supervisor to stop and waits up to wait for
// it and its pi to be gone. pi finishes a running turn first, so a busy
// Layer 2 can outlast a short wait. Stopping one that isn't running is not
// an error.
func stopCoordinatorExec(wait time.Duration) error {
	before, _ := loadCoordinatorExecMeta()
	if _, err := coordinatorExecCall(coordinatorExecRequest{Op: "stop"}); err != nil {
		if errors.Is(err, errCoordinatorExecDown) {
			return nil
		}
		return err
	}
	deadline := time.Now().Add(wait)
	for {
		if m, err := loadCoordinatorExecMeta(); err == nil && coordinatorExecGone(before, m) {
			// The supervisor records stopped before it lets go of its lease,
			// on its way out: until then, a new one refuses to start. Wait
			// for the lease too, unless another supervisor has since taken it.
			if m.Generation != before.Generation || !coordinatorExecLeaseHeld() {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("quartermaster-exec is still stopping after %s (pi finishes its running turn first)", wait)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// coordinatorExecGone reports whether the supervisor exec.json described
// as before has stopped, judging by exec.json now.
func coordinatorExecGone(before, now coordinatorExecMeta) bool {
	if before.Generation != "" && now.Generation != before.Generation {
		return true // it stopped, and another has started since
	}
	if sameProcess(now.ChildPID, now.ChildStart) {
		return false
	}
	if now.Phase == execPhaseStopped || now.Phase == execPhaseFailed {
		return true
	}
	return now.PID > 0 && now.PID != os.Getpid() && !sameProcess(now.PID, now.PIDStart)
}

// liveCoordinatorExec is the status of a supervisor that answers and is not
// stopping; up reports whether any supervisor answered at all.
func liveCoordinatorExec() (st coordinatorExecStatus, alive, up bool) {
	r, err := coordinatorExecCall(coordinatorExecRequest{Op: "status"})
	if err != nil || r.Status == nil {
		return coordinatorExecStatus{}, false, err == nil
	}
	return *r.Status, r.Status.Alive, true
}

// awaitCoordinatorExecDown returns a live supervisor's status, or waits
// until deadline for one that is stopping to go, returning once none
// answers.
func awaitCoordinatorExecDown(deadline time.Time) (coordinatorExecStatus, bool, error) {
	for {
		st, alive, up := liveCoordinatorExec()
		if alive || !up {
			return st, alive, nil
		}
		if time.Now().After(deadline) {
			return coordinatorExecStatus{}, false, errors.New("quartermaster-exec is still stopping")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// coordinatorExecLeaseHeld reports whether some supervisor holds the lease.
func coordinatorExecLeaseHeld() bool {
	f, err := coordinatorExecLease()
	if err != nil {
		return errors.Is(err, errCoordinatorExecRunning)
	}
	f.Close()
	return false
}

// coordinatorExecSupervisorEnv is the environment the quartermaster-exec
// supervisor starts with: ours, pinned to our state and config, less the
// coordinator layer variables. The supervisor serves Layer 2 rather than
// being it, and whoever happened to start it (the desk session, the ticker,
// an operator command) must not name its layer; its pi gets the exec layer
// from coordinatorExecEnv.
func coordinatorExecSupervisorEnv() []string {
	return append(withoutLayerEnv(os.Environ()), "QUARTERMASTER_STATE_DIR="+stateDir(), "QUARTERMASTER_CONFIG_DIR="+configDir())
}

// startCoordinatorExec starts a detached supervisor, quartermaster run with
// argv (the subcommand that calls serveCoordinatorExec), and waits up to wait
// for its socket to answer. A live supervisor is returned as is, and one
// that is stopping is waited out first: this never starts a second. If
// another supervisor is starting at the same time, it waits for that one.
func startCoordinatorExec(argv []string, wait time.Duration) (coordinatorExecStatus, error) {
	bin, err := os.Executable()
	if err != nil {
		return coordinatorExecStatus{}, err
	}
	return startCoordinatorExecWith(bin, argv, wait)
}

// startCoordinatorExecWith is startCoordinatorExec running bin rather than
// this executable.
func startCoordinatorExecWith(bin string, argv []string, wait time.Duration) (coordinatorExecStatus, error) {
	deadline := time.Now().Add(wait)
	if st, alive, err := awaitCoordinatorExecDown(deadline); alive || err != nil {
		return st, err
	}
	if err := os.MkdirAll(coordinatorHome(), 0o755); err != nil {
		return coordinatorExecStatus{}, err
	}
	if err := rpcPrivateDir(coordinatorExecDir()); err != nil {
		return coordinatorExecStatus{}, err
	}
	logf, err := os.OpenFile(filepath.Join(coordinatorExecDir(), "supervisor.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return coordinatorExecStatus{}, err
	}
	defer logf.Close()
	cmd := exec.Command(bin, argv...)
	cmd.Env = coordinatorExecSupervisorEnv()
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return coordinatorExecStatus{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timeout := time.NewTimer(time.Until(deadline))
	defer timeout.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			if !coordinatorExecLeaseHeld() {
				return coordinatorExecStatus{}, fmt.Errorf("quartermaster-exec supervisor exited (%v); see %s", err, logf.Name())
			}
			done = nil // another supervisor is starting: wait for it
		case <-timeout.C:
			return coordinatorExecStatus{}, fmt.Errorf("quartermaster-exec did not answer within %s; see %s and exec.json before retrying", wait, logf.Name())
		case <-tick.C:
			if st, alive, _ := liveCoordinatorExec(); alive {
				return st, nil
			}
		}
	}
}
