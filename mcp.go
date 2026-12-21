package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
	"io"
	"io/fs"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// MCP 2026-07-28 stdio-only adapter with model-independent functional role
// profiles (read-only observation, qm_ask/qm_milestone, and role-scoped
// proposal/coordination writes).
//
// Strictly stdio-only (zero network imports or listeners), stateless core
// (mandatory server/discover, per-request _meta.io.modelcontextprotocol/*,
// zero initialize/session state), and permanently omits all operator verbs
// (T0: decision.answer, breaker reset, close --by operator, plan.approve,
// obligation.report, tap.links), qm_run_wait, verifier, and inbox-runner.

const (
	mcpProtocolVersion    = "2026-07-28"
	mcpServerName         = "quartermaster-mcp-stdio"
	mcpDiscoverTTLMs      = 300000
	mcpDiscoverCacheScope = "private"

	mcpMaxMessageBytes = 1 << 20 // 1 MiB cap per JSON-RPC message line
	mcpMaxJSONDepth    = 32      // maximum JSON nesting depth
	mcpRunListMaxLimit = 200

	mcpMetaProtocolVersion    = "io.modelcontextprotocol/protocolVersion"
	mcpMetaClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
	mcpMetaClientInfo         = "io.modelcontextprotocol/clientInfo"
	mcpMetaServerInfo         = "io.modelcontextprotocol/serverInfo"

	// JSON-RPC 2.0 and MCP 2026-07-28 protocol error codes.
	mcpErrParse                      = -32700
	mcpErrInvalidRequest             = -32600
	mcpErrMethodNotFound             = -32601
	mcpErrInvalidParams              = -32602
	mcpErrInternal                   = -32603
	mcpErrUnsupportedProtocolVersion = -32022

	// Layer-backed functional profiles (in addition to worker roles in roles.go).
	mcpProfileCoordinator = "coordinator"
	mcpProfileDesk        = "desk"

	mcpProfileKindWorker      = "worker"
	mcpProfileKindCoordinator = "coordinator"
	mcpProfileKindDesk        = "desk"

	mcpEnvInboxRunner = "QUARTERMASTER_INBOX_RUNNER"
	mcpEnvVerifier    = "QUARTERMASTER_VERIFIER"

	// Consolidated read-only lookup kinds for qm_query.
	mcpQueryKindRun        = "run"
	mcpQueryKindDecision   = "decision"
	mcpQueryKindObligation = "obligation"
	mcpQueryKindSignal     = "signal"
	mcpQueryKindLease      = "lease"
)

var mcpQueryAllowedKinds = []string{
	mcpQueryKindRun,
	mcpQueryKindDecision,
	mcpQueryKindObligation,
	mcpQueryKindSignal,
	mcpQueryKindLease,
}

// mcpForbiddenRoles are permanently forbidden from MCP stdio startup, even if
// referenced in [roles.<name>] configuration.
var mcpForbiddenRoles = map[string]bool{
	"verifier":     true,
	"inbox-runner": true,
	"inbox_runner": true,
}

// mcpSpoofedPrivilegeFields are caller-supplied privilege/identity override
// fields unconditionally rejected (case-insensitively) on every MCP tool call.
var mcpSpoofedPrivilegeFields = map[string]bool{
	"actor":          true,
	"by":             true,
	"as":             true,
	"on_behalf_of":   true,
	"scope":          true,
	"class_override": true,
	"nonce":          true,
	"model":          true,
	"profile":        true,
}

// mcpForbiddenArgvFields are arbitrary shell/argv execution fields
// unconditionally rejected (case-insensitively) on every MCP tool call.
var mcpForbiddenArgvFields = map[string]bool{
	"argv":    true,
	"args":    true,
	"cmd":     true,
	"command": true,
	"shell":   true,
}

// ---------------------------------------------------------------------------
// Functional role profiles (model-independent, launcher-env cross-checked)

type mcpProfile struct {
	Name         string
	Kind         string // worker, coordinator, desk
	TaskScope    string // non-empty for worker profiles
	PrincipalID  string
	Projection   WorkProjectionMode
	AllowedTools []string // sorted deterministic tool names
	allowedSet   map[string]bool
}

func (p mcpProfile) allows(tool string) bool {
	if p.allowedSet[tool] {
		return true
	}
	if canonical, ok := mcpReadOnlyLookupAliases[tool]; ok {
		return p.allowedSet[canonical]
	}
	return false
}

var (
	// mcpReadOnlyLookupAliases maps deprecated narrow read-only lookup tool
	// names to their consolidated canonical tool ("qm_query"). Aliases are
	// omitted from tools/list to keep the model-visible tool list compact and
	// are accepted on tools/call only when the active profile's static
	// allowlist grants "qm_query". Write/authority tools never have aliases.
	mcpReadOnlyLookupAliases = map[string]string{
		"qm_decision_get":    "qm_query",
		"qm_lease_show":      "qm_query",
		"qm_obligation_list": "qm_query",
		"qm_run_get":         "qm_query",
		"qm_run_list":        "qm_query",
		"qm_signal_get":      "qm_query",
		"qm_signal_list":     "qm_query",
	}

	// mcpReadOnlyLookupAliasAllowedKeys preserves the exact-case closed
	// top-level argument schemas for deprecated read-only lookup aliases even
	// though those aliases are omitted from tools/list.
	mcpReadOnlyLookupAliasAllowedKeys = map[string]map[string]bool{
		"qm_run_get":         {"v": true, "run_id": true},
		"qm_run_list":        {"v": true, compatTaskKey: true, "state": true, "kind": true, "active": true, "limit": true},
		"qm_decision_get":    {"v": true, compatTaskKey: true},
		"qm_obligation_list": {"v": true, compatTaskKey: true},
		"qm_signal_get":      {"v": true, "signal": true, compatTaskKey: true, "name": true, "history": true},
		"qm_signal_list":     {"v": true, compatTaskKey: true},
		"qm_lease_show":      {"v": true, "resource": true},
	}

	mcpDeskTools = []string{
		"qm_events_poll",
		"qm_query",
		"qm_report_friction",
		"qm_run_cancel",
		"qm_run_submit",
	}
	mcpCoordinatorTools = []string{
		"qm_ask",
		"qm_claim_respond",
		"qm_events_poll",
		"qm_handoff_pickup",
		"qm_lease_acquire",
		"qm_lease_release",
		"qm_lease_renew",
		"qm_query",
		"qm_question_answer",
		"qm_report_friction",
		"qm_run_cancel",
		"qm_run_reply",
		"qm_signal_emit",
		"qm_tell",
	}
	// qm_tell rides in both worker profiles: telling a related task's
	// worker that a finding invalidates its premise mutates no repo, and
	// an investigator is often the one who knows. toolTell scopes a
	// worker to its parent, siblings and dependencies. The question
	// tools ride along for the same reason (question.go): asking needs a
	// stated default, so it can't leave a worker blocked, and answering
	// is how a recipient keeps that default from standing. The
	// coordinator gets answering alone, because an answer goes to a
	// task's worker and the coordinator has no task. Interface
	// negotiation is workers alone for a stronger reason: the coordinator
	// decides escalations with a tell or a broadcast, and a respond tool
	// would invite it to become a third round.
	mcpROWorkerTools = []string{
		"qm_ask",
		"qm_claim_file",
		"qm_claim_respond",
		"qm_events_poll",
		"qm_handoff",
		"qm_handoff_pickup",
		"qm_interface_propose",
		"qm_interface_respond",
		"qm_milestone",
		"qm_query",
		"qm_question_answer",
		"qm_question_ask",
		"qm_report_friction",
		"qm_tell",
	}
	mcpMutatingWorkerTools = []string{
		"qm_ask",
		"qm_claim_file",
		"qm_claim_respond",
		"qm_events_poll",
		"qm_handoff",
		"qm_handoff_pickup",
		"qm_interface_propose",
		"qm_interface_respond",
		"qm_lease_acquire",
		"qm_lease_release",
		"qm_lease_renew",
		"qm_milestone",
		"qm_query",
		"qm_question_answer",
		"qm_question_ask",
		"qm_report_friction",
		"qm_signal_emit",
		"qm_tell",
	}
)

// isMCPReadOnlyWorkerRole reports whether a worker role is strictly read-only
// (never granted signal_emit or lease_* write tools). Built-in investigator
// and reviewer remain read-only even if [roles.<name>] sets another brief.
func isMCPReadOnlyWorkerRole(cfg Config, profileName string) (bool, error) {
	eff, err := cfg.resolveRole(profileName)
	if err != nil {
		return true, err
	}
	if profileName == roleInvestigator || profileName == roleReviewer {
		return true, nil
	}
	if eff.Brief == roleInvestigator || eff.Brief == roleReviewer {
		return true, nil
	}
	return false, nil
}

func makeMCPAllowedSet(names []string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// resolveMCPProfile derives and cross-checks a static functional role profile
// from --profile and the launcher environment. It fails closed on forbidden
// roles (verifier, inbox-runner), unknown roles, or any env/profile mismatch.
func resolveMCPProfile(cfg Config, profileName string, getenv func(string) string) (mcpProfile, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if profileName == "" || strings.TrimSpace(profileName) != profileName {
		return mcpProfile{}, errors.New("mcp: --profile is required and must not contain surrounding whitespace")
	}
	lower := strings.ToLower(profileName)
	if mcpForbiddenRoles[lower] {
		return mcpProfile{}, fmt.Errorf("mcp: role %q is permanently forbidden from MCP stdio", profileName)
	}
	if !roleNameRE.MatchString(profileName) {
		return mcpProfile{}, fmt.Errorf("mcp: invalid profile %q (must be lowercase role name)", profileName)
	}

	// Unconditionally reject verifier and inbox-runner launcher environments.
	if strings.TrimSpace(getenv(mcpEnvInboxRunner)) != "" {
		return mcpProfile{}, fmt.Errorf("mcp: %s environment is permanently forbidden from MCP stdio", mcpEnvInboxRunner)
	}
	if strings.TrimSpace(getenv(mcpEnvVerifier)) != "" {
		return mcpProfile{}, fmt.Errorf("mcp: %s environment is permanently forbidden from MCP stdio", mcpEnvVerifier)
	}
	envRole := strings.TrimSpace(getenv("QUARTERMASTER_ROLE"))
	envTask := workerTaskEnv(getenv)
	envLayerPrimary := strings.TrimSpace(getenv(layerEnv))
	envLayerLegacy := strings.TrimSpace(getenv(layerEnvLegacy))
	envActorPrimary := strings.TrimSpace(getenv(envActor))

	for _, kv := range []struct {
		name string
		val  string
	}{
		{"QUARTERMASTER_ROLE", envRole},
		{layerEnv, envLayerPrimary},
		{layerEnvLegacy, envLayerLegacy},
		{envActor, envActorPrimary},
	} {
		if kv.val != "" && mcpForbiddenRoles[strings.ToLower(kv.val)] {
			return mcpProfile{}, fmt.Errorf("mcp: %s=%q is permanently forbidden from MCP stdio", kv.name, kv.val)
		}
	}

	if envLayerPrimary != "" && envLayerLegacy != "" && envLayerPrimary != envLayerLegacy {
		return mcpProfile{}, fmt.Errorf("mcp: conflicting %s=%q and %s=%q", layerEnv, envLayerPrimary, layerEnvLegacy, envLayerLegacy)
	}
	envLayer := envLayerPrimary
	if envLayer == "" {
		envLayer = envLayerLegacy
	}

	switch profileName {
	case mcpProfileCoordinator:
		if envLayer != layerExec {
			return mcpProfile{}, fmt.Errorf("mcp: --profile %s requires %s=%s", mcpProfileCoordinator, layerEnv, layerExec)
		}
		if envTask != "" {
			return mcpProfile{}, fmt.Errorf("mcp: --profile %s cannot run with QUARTERMASTER_TASK set", mcpProfileCoordinator)
		}
		if envRole != "" && envRole != mcpProfileCoordinator {
			return mcpProfile{}, fmt.Errorf("mcp: --profile %s conflicts with QUARTERMASTER_ROLE=%q", mcpProfileCoordinator, envRole)
		}
		tools := slices.Clone(mcpCoordinatorTools)
		return mcpProfile{
			Name:         mcpProfileCoordinator,
			Kind:         mcpProfileKindCoordinator,
			PrincipalID:  "mcp:coordinator:exec",
			Projection:   WorkProjectionAgent,
			AllowedTools: tools,
			allowedSet:   makeMCPAllowedSet(tools),
		}, nil

	case mcpProfileDesk:
		if envLayer != layerDesk {
			return mcpProfile{}, fmt.Errorf("mcp: --profile %s requires %s=%s", mcpProfileDesk, layerEnv, layerDesk)
		}
		if envTask != "" {
			return mcpProfile{}, fmt.Errorf("mcp: --profile %s cannot run with QUARTERMASTER_TASK set", mcpProfileDesk)
		}
		if envRole != "" && envRole != mcpProfileDesk {
			return mcpProfile{}, fmt.Errorf("mcp: --profile %s conflicts with QUARTERMASTER_ROLE=%q", mcpProfileDesk, envRole)
		}
		tools := slices.Clone(mcpDeskTools)
		return mcpProfile{
			Name:         mcpProfileDesk,
			Kind:         mcpProfileKindDesk,
			PrincipalID:  "mcp:desk",
			Projection:   WorkProjectionAgent,
			AllowedTools: tools,
			allowedSet:   makeMCPAllowedSet(tools),
		}, nil
	}

	// Worker functional role: must be a built-in role or valid configured [roles.<name>].
	readOnlyWorker, err := isMCPReadOnlyWorkerRole(cfg, profileName)
	if err != nil {
		return mcpProfile{}, fmt.Errorf("mcp: %v", err)
	}
	if envLayer != "" {
		return mcpProfile{}, fmt.Errorf("mcp: worker profile %q cannot run under %s=%q", profileName, layerEnv, envLayer)
	}
	if envTask == "" || !taskName.MatchString(envTask) {
		return mcpProfile{}, fmt.Errorf("mcp: worker profile %q requires a valid QUARTERMASTER_TASK", profileName)
	}
	if profileName == roleImplementer {
		if envRole != "" && envRole != roleImplementer {
			return mcpProfile{}, fmt.Errorf("mcp: --profile %s conflicts with QUARTERMASTER_ROLE=%q", profileName, envRole)
		}
	} else if envRole != profileName {
		return mcpProfile{}, fmt.Errorf("mcp: --profile %s requires matching QUARTERMASTER_ROLE=%s", profileName, profileName)
	}

	var tools []string
	if readOnlyWorker {
		tools = slices.Clone(mcpROWorkerTools)
	} else {
		tools = slices.Clone(mcpMutatingWorkerTools)
	}
	return mcpProfile{
		Name:         profileName,
		Kind:         mcpProfileKindWorker,
		TaskScope:    envTask,
		PrincipalID:  "mcp:worker:" + profileName + ":" + envTask,
		Projection:   WorkProjectionAgent,
		AllowedTools: tools,
		allowedSet:   makeMCPAllowedSet(tools),
	}, nil
}

// ---------------------------------------------------------------------------
// MCP 2026-07-28 Wire Types

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type mcpToolDef struct {
	Name        string             `json:"name"`
	Title       string             `json:"title,omitempty"`
	Description string             `json:"description"`
	InputSchema map[string]any     `json:"inputSchema"`
	Annotations mcpToolAnnotations `json:"annotations"`
}

type mcpDiscoverResult struct {
	ResultType        string         `json:"resultType"`
	SupportedVersions []string       `json:"supportedVersions"`
	Capabilities      map[string]any `json:"capabilities"`
	Meta              map[string]any `json:"_meta"`
	TTLMs             int64          `json:"ttlMs"`
	CacheScope        string         `json:"cacheScope"`
}

type mcpToolsListResult struct {
	ResultType string         `json:"resultType"`
	Tools      []mcpToolDef   `json:"tools"`
	Meta       map[string]any `json:"_meta"`
	TTLMs      int64          `json:"ttlMs"`
	CacheScope string         `json:"cacheScope"`
}

type mcpToolCallResult struct {
	ResultType        string           `json:"resultType"`
	IsError           bool             `json:"isError"`
	Content           []mcpTextContent `json:"content"`
	StructuredContent json.RawMessage  `json:"structuredContent"`
	Meta              map[string]any   `json:"_meta"`
}

type mcpPingResult struct {
	ResultType string         `json:"resultType"`
	Meta       map[string]any `json:"_meta"`
}

// ---------------------------------------------------------------------------
// Strict JSON validator (UTF-8, NUL, depth cap, duplicate key rejection)

var (
	errMCPInvalidJSON          = errors.New("invalid JSON")
	errMCPDuplicateEnvelopeKey = errors.New("duplicate JSON key in request envelope")
	errMCPDuplicateParamsKey   = errors.New("duplicate JSON key in request parameters")
	errMCPNullEnvelope         = errors.New("JSON string or key in request envelope must not contain NUL or invalid UTF-8")
	errMCPNullParams           = errors.New("JSON string or key in request parameters must not contain NUL or invalid UTF-8")
	errMCPDepthExceeded        = errors.New("JSON nesting depth exceeded")
	errMCPBatchUnsupported     = errors.New("JSON-RPC batch requests are not supported")
)

func validateStrictMCPJSON(raw []byte, maxDepth int) error {
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return errMCPInvalidJSON
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errMCPInvalidJSON
	}
	if trimmed[0] == '[' {
		return errMCPBatchUnsupported
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := walkStrictJSONValue(dec, 0, maxDepth); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errMCPInvalidJSON
	}
	return nil
}

func walkStrictJSONValue(dec *json.Decoder, depth, maxDepth int) error {
	tok, err := dec.Token()
	if err != nil {
		return errMCPInvalidJSON
	}
	if s, ok := tok.(string); ok {
		if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
			if depth <= 1 {
				return errMCPNullEnvelope
			}
			return errMCPNullParams
		}
		return nil
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	if depth+1 > maxDepth {
		return errMCPDepthExceeded
	}
	switch delim {
	case '{':
		seen := map[string]struct{}{}
		for dec.More() {
			kTok, err := dec.Token()
			if err != nil {
				return errMCPInvalidJSON
			}
			key, ok := kTok.(string)
			if !ok {
				return errMCPInvalidJSON
			}
			if !utf8.ValidString(key) || strings.IndexByte(key, 0) >= 0 {
				if depth == 0 {
					return errMCPNullEnvelope
				}
				return errMCPNullParams
			}
			if _, dup := seen[key]; dup {
				if depth == 0 {
					return errMCPDuplicateEnvelopeKey
				}
				return errMCPDuplicateParamsKey
			}
			seen[key] = struct{}{}
			if err := walkStrictJSONValue(dec, depth+1, maxDepth); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim('}') {
			return errMCPInvalidJSON
		}
		return nil
	case '[':
		for dec.More() {
			if err := walkStrictJSONValue(dec, depth+1, maxDepth); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim(']') {
			return errMCPInvalidJSON
		}
		return nil
	default:
		return errMCPInvalidJSON
	}
}

func isValidMCPRequestID(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return false
	}
	if s[0] == '"' {
		var str string
		return json.Unmarshal([]byte(s), &str) == nil
	}
	// Must be a JSON integer (no decimal point, no exponent).
	i := 0
	if s[0] == '-' {
		i = 1
	}
	if i >= len(s) {
		return false
	}
	if s[i] == '0' && i+1 < len(s) {
		return false
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isJSONObjectRaw(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) >= 2 && t[0] == '{' && t[len(t)-1] == '}'
}

// ---------------------------------------------------------------------------
// MCP Server

type mcpServerConfig struct {
	Cfg           Config
	Profile       mcpProfile
	ServerVersion string
	// StateDir optionally overrides the workrun store root for offline fixture
	// tests. Events, cards, signals, and leases resolve QUARTERMASTER_STATE_DIR
	// via stateDir(); leave StateDir empty in live CLI mode so every store
	// shares stateDir().
	StateDir            string
	InstallationLineage string
	Now                 func() time.Time
	Getenv              func(string) string
	InboxURL            func(Config) (string, error)
	CardEnv             cardEnv
	TaskShow            func(id string) (Task, error)
	TaskList            func() ([]Task, error)
	MessageEnv          *messageEnv
	WakeDesk            func(at time.Time) bool
	JournalScopeDenied  func(task, tool, detail string)
	Recheck             func(ctx context.Context, p mcpProfile) error
}

type mcpServer struct {
	cfg                 Config
	profile             mcpProfile
	serverVersion       string
	stateDir            string
	installationLineage string
	nowFn               func() time.Time
	getenv              func(string) string
	inboxURLFn          func(Config) (string, error)
	cardEnv             cardEnv
	taskShow            func(id string) (Task, error)
	taskList            func() ([]Task, error)
	messageEnv          messageEnv
	wakeDesk            func(at time.Time) bool
	journalScopeDenied  func(task, tool, detail string)
	recheck             func(ctx context.Context, p mcpProfile) error
	toolDefs            []mcpToolDef
	toolAllowedKeys     map[string]map[string]bool
}

func mcpServerVersion() string {
	v := strings.TrimSpace(version)
	if v == "" {
		return "dev"
	}
	return v
}

func newMCPServer(sc mcpServerConfig) (*mcpServer, error) {
	if sc.Profile.Name == "" || len(sc.Profile.AllowedTools) == 0 {
		return nil, errors.New("mcp: resolved profile is required")
	}
	if mcpForbiddenRoles[strings.ToLower(sc.Profile.Name)] {
		return nil, fmt.Errorf("mcp: role %q is permanently forbidden from MCP stdio", sc.Profile.Name)
	}
	sv := strings.TrimSpace(sc.ServerVersion)
	if sv == "" {
		sv = mcpServerVersion()
	}
	nowFn := sc.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	getenv := sc.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	inboxFn := sc.InboxURL
	if inboxFn == nil {
		inboxFn = tapInboxURL
	}
	ce := sc.CardEnv
	if ce.now == nil {
		ce.now = nowFn
	}
	taskShow := sc.TaskShow
	if taskShow == nil {
		if ce.show != nil {
			taskShow = ce.show
		} else {
			taskShow = Tasks{readonly: true}.Show
		}
	}
	taskList := sc.TaskList
	if taskList == nil {
		taskList = Tasks{readonly: true}.Active
	}
	journalDenied := sc.JournalScopeDenied
	if journalDenied == nil {
		journalDenied = func(task, tool, detail string) {
			_ = appendJournal(journalRecord{
				At:     nowFn().UTC(),
				Kind:   journalQMP,
				Task:   task,
				Class:  -1,
				Action: "scope_denied",
				Pass:   false,
				Text:   fmt.Sprintf("SCOPE_DENIED: mcp %s %s", tool, detail),
			})
		}
	}

	// Ensure allowedSet is populated even if caller constructed mcpProfile directly.
	profile := sc.Profile
	profile.AllowedTools = slices.Clone(profile.AllowedTools)
	slices.Sort(profile.AllowedTools)
	profile.allowedSet = makeMCPAllowedSet(profile.AllowedTools)

	var msgEnv messageEnv
	if sc.MessageEnv != nil {
		msgEnv = *sc.MessageEnv
		if msgEnv.now == nil {
			msgEnv.now = nowFn
		}
		if msgEnv.show == nil {
			msgEnv.show = taskShow
		}
		if msgEnv.getenv == nil {
			msgEnv.getenv = getenv
		}
		if msgEnv.logf == nil {
			msgEnv.logf = func(string, ...any) {}
		}
	} else {
		h := Herdr{}.on(sc.Cfg.coordSocket())
		msgEnv = messageEnv{
			cfg:      sc.Cfg,
			now:      nowFn,
			show:     taskShow,
			getenv:   getenv,
			agentFor: agentOn(sc.Cfg, h),
			typeInto: func(host, pane, text string) error { return sc.Cfg.herdrOn(h, host).Prompt(pane, text) },
			enforce:  sc.Cfg.enforce,
			note:     Tasks{}.Note,
			logf:     func(string, ...any) {},
		}
	}
	wakeDesk := sc.WakeDesk
	if wakeDesk == nil && sc.StateDir == "" && sc.Cfg.Delegated() {
		cfgCopy := sc.Cfg
		wakeDesk = func(at time.Time) bool {
			h := Herdr{}.on(cfgCopy.coordSocket())
			agents, err := h.Agents()
			if err != nil {
				return false
			}
			return wakeDeskSession(cfgCopy, agents, at)
		}
	}

	s := &mcpServer{
		cfg:                 sc.Cfg,
		profile:             profile,
		serverVersion:       sv,
		stateDir:            sc.StateDir,
		installationLineage: sc.InstallationLineage,
		nowFn:               nowFn,
		getenv:              getenv,
		inboxURLFn:          inboxFn,
		cardEnv:             ce,
		taskShow:            taskShow,
		taskList:            taskList,
		messageEnv:          msgEnv,
		wakeDesk:            wakeDesk,
		journalScopeDenied:  journalDenied,
		recheck:             sc.Recheck,
	}
	s.toolDefs = buildMCPToolDefs(profile)
	s.toolAllowedKeys = buildMCPToolAllowedKeys(s.toolDefs, profile)
	return s, nil
}

func buildMCPToolAllowedKeys(defs []mcpToolDef, profile mcpProfile) map[string]map[string]bool {
	out := make(map[string]map[string]bool, len(defs)+len(mcpReadOnlyLookupAliases))
	for _, td := range defs {
		props, _ := td.InputSchema["properties"].(map[string]any)
		keys := make(map[string]bool, len(props))
		for k := range props {
			keys[k] = true
		}
		// The schema teaches only the new name (B2), but arguments arrive
		// normalized onto the old keys and a client holding an earlier
		// schema still sends them, so the reader allows both.
		if keys[taskKey] {
			keys[compatTaskKey] = true
		}
		if keys[tasksKey] {
			keys[compatTasksKey] = true
		}
		out[td.Name] = keys
	}
	for alias, canonical := range mcpReadOnlyLookupAliases {
		if !profile.allowedSet[canonical] {
			continue
		}
		if schemaKeys := mcpReadOnlyLookupAliasAllowedKeys[alias]; schemaKeys != nil {
			keys := make(map[string]bool, len(schemaKeys))
			for k := range schemaKeys {
				keys[k] = true
			}
			out[alias] = keys
		}
	}
	return out
}

func (s *mcpServer) now() time.Time {
	return s.nowFn().UTC()
}

func (s *mcpServer) serverInfoMeta() map[string]any {
	return map[string]any{
		mcpMetaServerInfo: map[string]any{
			"name":    mcpServerName,
			"version": s.serverVersion,
		},
	}
}

func (s *mcpServer) safeInboxURL() string {
	if !s.cfg.Tap.Enabled || s.inboxURLFn == nil {
		return ""
	}
	raw, err := s.inboxURLFn(s.cfg)
	if err != nil {
		return ""
	}
	return validateSafeInboxURL(raw)
}

func (s *mcpServer) workRunOptions() WorkRunOptions {
	return WorkRunOptions{
		StateDir:            s.stateDir,
		Now:                 s.now(),
		InstallationLineage: s.installationLineage,
		Projection:          WorkProjectionAgent,
		TaskScope:           s.profile.TaskScope,
		InboxURL:            s.safeInboxURL(),
	}
}

// Serve reads newline-delimited JSON-RPC 2.0 requests from in and writes
// newline-delimited responses to out until EOF or ctx cancellation.
func (s *mcpServer) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	br := bufio.NewReaderSize(in, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, tooLong, eof, err := readBoundedMCPLine(br, mcpMaxMessageBytes)
		if err != nil {
			return err
		}
		if tooLong {
			resp := s.encodeError(json.RawMessage("null"), mcpErrParse, "JSON-RPC message exceeds maximum allowed size", nil)
			if err := writeMCPLine(out, resp); err != nil {
				return err
			}
			if eof {
				return nil
			}
			continue
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			if resp, ok := s.HandleLine(ctx, trimmed); ok {
				if err := writeMCPLine(out, resp); err != nil {
					return err
				}
			}
		}
		if eof {
			return nil
		}
	}
}

func readBoundedMCPLine(r *bufio.Reader, maxBytes int) (line []byte, tooLong bool, eof bool, err error) {
	var buf []byte
	for {
		chunk, rerr := r.ReadSlice('\n')
		if errors.Is(rerr, bufio.ErrBufferFull) {
			if !tooLong {
				if len(buf)+len(chunk) > maxBytes {
					tooLong = true
					buf = nil
				} else {
					buf = append(buf, chunk...)
				}
			}
			continue
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, false, false, rerr
		}
		if !tooLong {
			if len(buf)+len(chunk) > maxBytes {
				tooLong = true
				buf = nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		return buf, tooLong, errors.Is(rerr, io.EOF), nil
	}
}

func writeMCPLine(w io.Writer, line []byte) error {
	if bytes.ContainsAny(line, "\r\n") {
		return errors.New("mcp: encoded JSON-RPC frame contains embedded newline")
	}
	if _, err := w.Write(line); err != nil {
		return err
	}
	_, err := w.Write([]byte{'\n'})
	return err
}

func (s *mcpServer) encodeResponse(id json.RawMessage, result any) []byte {
	b, err := marshalNoEscape(mcpRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
	if err != nil {
		return s.encodeError(id, mcpErrInternal, "failed to serialize response", nil)
	}
	return b
}

func (s *mcpServer) encodeError(id json.RawMessage, code int, msg string, data any) []byte {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	b, err := marshalNoEscape(mcpRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &mcpRPCError{
			Code:    code,
			Message: msg,
			Data:    data,
		},
	})
	if err != nil {
		return []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"internal serialization error"}}`)
	}
	return b
}

// HandleLine processes a single JSON-RPC 2.0 frame. It returns (nil, false)
// for notifications, or (encodedJSONLine, true) for requests and errors.
func (s *mcpServer) HandleLine(ctx context.Context, line []byte) ([]byte, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(line) > mcpMaxMessageBytes {
		return s.encodeError(json.RawMessage("null"), mcpErrParse, "JSON-RPC message exceeds maximum allowed size", nil), true
	}

	if err := validateStrictMCPJSON(line, mcpMaxJSONDepth); err != nil {
		switch {
		case errors.Is(err, errMCPBatchUnsupported):
			return s.encodeError(json.RawMessage("null"), mcpErrInvalidRequest, err.Error(), nil), true
		case errors.Is(err, errMCPDepthExceeded):
			return s.encodeError(json.RawMessage("null"), mcpErrInvalidRequest, err.Error(), nil), true
		case errors.Is(err, errMCPDuplicateEnvelopeKey), errors.Is(err, errMCPNullEnvelope):
			return s.encodeError(json.RawMessage("null"), mcpErrInvalidRequest, err.Error(), nil), true
		case errors.Is(err, errMCPDuplicateParamsKey), errors.Is(err, errMCPNullParams):
			// Best-effort ID extraction for malformed keys/strings inside params/arguments.
			id := extractBestEffortID(line)
			return s.encodeError(id, mcpErrInvalidParams, err.Error(), nil), true
		default:
			return s.encodeError(json.RawMessage("null"), mcpErrParse, "invalid JSON-RPC message", nil), true
		}
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(line, &top); err != nil {
		return s.encodeError(json.RawMessage("null"), mcpErrInvalidRequest, "JSON-RPC message must be an object", nil), true
	}
	for k := range top {
		switch k {
		case "jsonrpc", "id", "method", "params":
		default:
			return s.encodeError(json.RawMessage("null"), mcpErrInvalidRequest, fmt.Sprintf("unknown JSON-RPC field %q", k), nil), true
		}
	}

	idRaw, hasID := top["id"]
	if hasID {
		if !isValidMCPRequestID(idRaw) {
			return s.encodeError(json.RawMessage("null"), mcpErrInvalidRequest, "JSON-RPC id must be a string or integer (not null)", nil), true
		}
		idRaw = bytes.TrimSpace(idRaw)
	}

	var rpcVer string
	if err := json.Unmarshal(top["jsonrpc"], &rpcVer); err != nil || rpcVer != "2.0" {
		errID := json.RawMessage("null")
		if hasID {
			errID = idRaw
		}
		return s.encodeError(errID, mcpErrInvalidRequest, `jsonrpc must be "2.0"`, nil), true
	}

	var method string
	if rawMethod, ok := top["method"]; !ok || json.Unmarshal(rawMethod, &method) != nil || strings.TrimSpace(method) == "" {
		errID := json.RawMessage("null")
		if hasID {
			errID = idRaw
		}
		return s.encodeError(errID, mcpErrInvalidRequest, "method must be a non-empty string", nil), true
	}

	// Well-formed JSON-RPC 2.0 notifications carry no id and receive no response.
	if !hasID {
		return nil, false
	}

	// Legacy initialize handshake is intentionally absent in MCP 2026-07-28;
	// name supported versions per specification so legacy clients get clear feedback.
	if method == "initialize" {
		return s.encodeError(idRaw, mcpErrMethodNotFound,
			fmt.Sprintf("initialize is not supported; use server/discover with per-request _meta (supported versions: %s)", mcpProtocolVersion),
			map[string]any{"supported": []string{mcpProtocolVersion}}), true
	}

	paramsRaw, hasParams := top["params"]
	if !hasParams || !isJSONObjectRaw(paramsRaw) {
		return s.encodeError(idRaw, mcpErrInvalidParams, "params must be a JSON object carrying _meta", nil), true
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(paramsRaw, &params); err != nil {
		return s.encodeError(idRaw, mcpErrInvalidParams, "params must be a JSON object", nil), true
	}

	if rpcErr := validateMCPRequestMeta(params); rpcErr != nil {
		return s.encodeError(idRaw, rpcErr.Code, rpcErr.Message, rpcErr.Data), true
	}

	switch method {
	case "server/discover":
		return s.handleDiscover(idRaw, params), true
	case "ping":
		return s.handlePing(idRaw, params), true
	case "tools/list":
		return s.handleToolsList(idRaw, params), true
	case "tools/call":
		return s.handleToolsCall(ctx, idRaw, params), true
	default:
		return s.encodeError(idRaw, mcpErrMethodNotFound, fmt.Sprintf("unknown method %q", method), nil), true
	}
}

func extractBestEffortID(line []byte) json.RawMessage {
	var partial struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(line, &partial); err == nil && isValidMCPRequestID(partial.ID) {
		return bytes.TrimSpace(partial.ID)
	}
	return json.RawMessage("null")
}

func validateMCPRequestMeta(params map[string]json.RawMessage) *mcpRPCError {
	metaRaw, ok := params["_meta"]
	if !ok || !isJSONObjectRaw(metaRaw) {
		return &mcpRPCError{Code: mcpErrInvalidParams, Message: "params._meta object is required"}
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return &mcpRPCError{Code: mcpErrInvalidParams, Message: "params._meta must be a JSON object"}
	}

	pvRaw, ok := meta[mcpMetaProtocolVersion]
	if !ok {
		return &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required _meta[io.modelcontextprotocol/protocolVersion]"}
	}
	var pv string
	if err := json.Unmarshal(pvRaw, &pv); err != nil || strings.TrimSpace(pv) == "" {
		return &mcpRPCError{Code: mcpErrInvalidParams, Message: "_meta[io.modelcontextprotocol/protocolVersion] must be a non-empty string"}
	}
	if pv != mcpProtocolVersion {
		return &mcpRPCError{
			Code:    mcpErrUnsupportedProtocolVersion,
			Message: "Unsupported protocol version",
			Data: map[string]any{
				"supported": []string{mcpProtocolVersion},
				"requested": pv,
			},
		}
	}

	capsRaw, ok := meta[mcpMetaClientCapabilities]
	if !ok || !isJSONObjectRaw(capsRaw) {
		return &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing or invalid required _meta[io.modelcontextprotocol/clientCapabilities]"}
	}
	if infoRaw, hasInfo := meta[mcpMetaClientInfo]; hasInfo && !isJSONObjectRaw(infoRaw) {
		return &mcpRPCError{Code: mcpErrInvalidParams, Message: "_meta[io.modelcontextprotocol/clientInfo] must be a JSON object"}
	}
	return nil
}

func (s *mcpServer) handleDiscover(id json.RawMessage, params map[string]json.RawMessage) []byte {
	for k := range params {
		if k != "_meta" {
			return s.encodeError(id, mcpErrInvalidParams, fmt.Sprintf("unknown server/discover parameter %q", k), nil)
		}
	}
	return s.encodeResponse(id, mcpDiscoverResult{
		ResultType:        "complete",
		SupportedVersions: []string{mcpProtocolVersion},
		Capabilities: map[string]any{
			"tools": map[string]any{},
		},
		Meta:       s.serverInfoMeta(),
		TTLMs:      mcpDiscoverTTLMs,
		CacheScope: mcpDiscoverCacheScope,
	})
}

func (s *mcpServer) handlePing(id json.RawMessage, params map[string]json.RawMessage) []byte {
	for k := range params {
		if k != "_meta" {
			return s.encodeError(id, mcpErrInvalidParams, fmt.Sprintf("unknown ping parameter %q", k), nil)
		}
	}
	return s.encodeResponse(id, mcpPingResult{
		ResultType: "complete",
		Meta:       s.serverInfoMeta(),
	})
}

func (s *mcpServer) handleToolsList(id json.RawMessage, params map[string]json.RawMessage) []byte {
	for k := range params {
		switch k {
		case "_meta", "cursor":
		default:
			return s.encodeError(id, mcpErrInvalidParams, fmt.Sprintf("unknown tools/list parameter %q", k), nil)
		}
	}
	if cursorRaw, ok := params["cursor"]; ok {
		var cur string
		if err := json.Unmarshal(cursorRaw, &cur); err != nil || cur != "" {
			return s.encodeError(id, mcpErrInvalidParams, "invalid pagination cursor", nil)
		}
	}
	return s.encodeResponse(id, mcpToolsListResult{
		ResultType: "complete",
		Tools:      s.toolDefs,
		Meta:       s.serverInfoMeta(),
		TTLMs:      mcpDiscoverTTLMs,
		CacheScope: mcpDiscoverCacheScope,
	})
}

func (s *mcpServer) handleToolsCall(ctx context.Context, id json.RawMessage, params map[string]json.RawMessage) []byte {
	toolName, argsRaw, argKeys, rpcErr := parseMCPToolCallParams(params)
	if rpcErr != nil {
		return s.encodeError(id, rpcErr.Code, rpcErr.Message, rpcErr.Data)
	}

	// Backend capability check: any tool absent from this profile's static
	// allowlist fails with JSON-RPC -32602 ("Unknown tool") without revealing
	// whether the tool exists in another profile or stage.
	if !s.profile.allows(toolName) {
		return s.encodeError(id, mcpErrInvalidParams, fmt.Sprintf("Unknown tool: %s", toolName), nil)
	}

	// Per-call launcher env & revocation recheck before consulting any store.
	if err := s.recheckCallAuthorization(ctx); err != nil {
		return s.encodeToolError(id, err)
	}

	payload, rpcErr, domainErr := s.dispatchTool(ctx, toolName, argsRaw, argKeys)
	if rpcErr != nil {
		return s.encodeError(id, rpcErr.Code, rpcErr.Message, rpcErr.Data)
	}
	if domainErr != nil {
		return s.encodeToolError(id, domainErr)
	}
	return s.encodeToolSuccess(id, payload)
}

func parseMCPToolCallParams(params map[string]json.RawMessage) (string, json.RawMessage, map[string]json.RawMessage, *mcpRPCError) {
	for k := range params {
		switch k {
		case "_meta", "name", "arguments":
		default:
			return "", nil, nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: fmt.Sprintf("unknown tools/call parameter %q", k)}
		}
	}
	nameRaw, ok := params["name"]
	if !ok {
		return "", nil, nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required tool name"}
	}
	var toolName string
	if err := json.Unmarshal(nameRaw, &toolName); err != nil || strings.TrimSpace(toolName) == "" {
		return "", nil, nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "tool name must be a non-empty string"}
	}

	argsRaw := json.RawMessage("{}")
	if raw, hasArgs := params["arguments"]; hasArgs {
		if !isJSONObjectRaw(raw) {
			return "", nil, nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "arguments must be a JSON object"}
		}
		// A task under its new name reads as the old key, the new value
		// winning, before any closed-schema check sees the arguments
		// (issue 434, B1). The schemas are closed, so the only task keys
		// that can appear at any depth are the tools' own.
		argsRaw = compatjson.PreferNewNamed(raw,
			compatjson.Pair{Old: compatTaskKey, New: taskKey},
			compatjson.Pair{Old: compatTasksKey, New: tasksKey})
	}

	var argKeys map[string]json.RawMessage
	if err := json.Unmarshal(argsRaw, &argKeys); err != nil {
		return "", nil, nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "arguments must be a JSON object"}
	}
	for _, k := range sortedMapKeys(argKeys) {
		lower := strings.ToLower(k)
		if mcpSpoofedPrivilegeFields[lower] {
			reason := "actor_is_channel_derived"
			switch lower {
			case "scope", "class_override", "nonce", "model", "profile":
				reason = "forbidden_privilege_field"
			}
			return "", nil, nil, &mcpRPCError{
				Code:    mcpErrInvalidParams,
				Message: fmt.Sprintf("%q is derived from launcher environment and cannot be supplied by caller", k),
				Data:    map[string]any{"field": k, "reason": reason},
			}
		}
		if mcpForbiddenArgvFields[lower] {
			return "", nil, nil, &mcpRPCError{
				Code:    mcpErrInvalidParams,
				Message: fmt.Sprintf("%q is forbidden; arbitrary shell/argv execution is not permitted on MCP", k),
				Data:    map[string]any{"field": k, "reason": "arbitrary_argv_forbidden"},
			}
		}
		if bytes.Equal(bytes.TrimSpace(argKeys[k]), []byte("null")) {
			return "", nil, nil, &mcpRPCError{
				Code:    mcpErrInvalidParams,
				Message: fmt.Sprintf("parameter %q must not be null", k),
				Data:    map[string]any{"field": k},
			}
		}
	}
	return toolName, argsRaw, argKeys, nil
}

func (s *mcpServer) recheckCallAuthorization(ctx context.Context) *qmpError {
	rechecked, err := resolveMCPProfile(s.cfg, s.profile.Name, s.getenv)
	if err != nil {
		return qmpErr(qmpNotAuthorized, map[string]any{"reason": "launcher_profile_revoked"}, "caller authorization failed")
	}
	if rechecked.PrincipalID != s.profile.PrincipalID ||
		rechecked.TaskScope != s.profile.TaskScope ||
		rechecked.Kind != s.profile.Kind ||
		!slices.Equal(rechecked.AllowedTools, s.profile.AllowedTools) {
		return qmpErr(qmpNotAuthorized, map[string]any{"reason": "launcher_scope_changed"}, "caller scope changed; restart session")
	}
	if s.recheck != nil {
		if err := s.recheck(ctx, s.profile); err != nil {
			if qe, ok := asQMPError(err); ok {
				return qe
			}
			return qmpErr(qmpNotAuthorized, map[string]any{"reason": "caller_revoked"}, "caller is no longer authorized")
		}
	}
	return nil
}

func (s *mcpServer) encodeToolSuccess(id json.RawMessage, payload any) []byte {
	raw, err := marshalNoEscape(payload)
	if err != nil {
		return s.encodeError(id, mcpErrInternal, "failed to encode tool result", nil)
	}
	return s.encodeResponse(id, mcpToolCallResult{
		ResultType:        "complete",
		IsError:           false,
		Content:           []mcpTextContent{{Type: "text", Text: string(raw)}},
		StructuredContent: json.RawMessage(raw),
		Meta:              s.serverInfoMeta(),
	})
}

func (s *mcpServer) encodeToolError(id json.RawMessage, err error) []byte {
	qe, ok := asQMPError(err)
	if !ok {
		qe = qmpErr(qmpUnavailable, nil, "operation unavailable")
	}
	raw, merr := marshalNoEscape(qmpErrorEnvelope{V: qmpVersion, Error: qe})
	if merr != nil {
		return s.encodeError(id, mcpErrInternal, "failed to encode tool error", nil)
	}
	return s.encodeResponse(id, mcpToolCallResult{
		ResultType:        "complete",
		IsError:           true,
		Content:           []mcpTextContent{{Type: "text", Text: string(raw)}},
		StructuredContent: json.RawMessage(raw),
		Meta:              s.serverInfoMeta(),
	})
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func decodeClosedArgs(raw json.RawMessage, dst any) *mcpRPCError {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return &mcpRPCError{Code: mcpErrInvalidParams, Message: fmt.Sprintf("invalid arguments: %v", err)}
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return &mcpRPCError{Code: mcpErrInvalidParams, Message: "invalid arguments: trailing data"}
	}
	return nil
}

func checkMCPArgVersion(v *int) *qmpError {
	if v == nil || *v == qmpVersion {
		return nil
	}
	return qmpErr(qmpUnsupportedVersion, map[string]any{"supported": qmpSupportedVersions},
		"version %d is not supported; resend with one of %v", *v, qmpSupportedVersions)
}

func validateMCPSafeEvidenceURL(field, raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": field}, "%s must be a valid http or https URL", field)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.User != nil || workCredURLRE.MatchString(raw) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": field}, "%s must be an http or https URL without embedded credentials", field)
	}
	if urlHasTapToken(raw, u) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": field}, "%s must never contain a /tap/ bearer link", field)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Tool Dispatch & Handlers

func (s *mcpServer) dispatchTool(ctx context.Context, name string, raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	// Defense-in-depth capability recheck inside dispatcher.
	if !s.profile.allows(name) {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: fmt.Sprintf("Unknown tool: %s", name)}, nil
	}
	// Enforce exact-case top-level argument keys against the closed tool schema
	// so case-variant keys (e.g. "Goal" vs "goal") cannot bypass strict decoding.
	allowed := s.toolAllowedKeys[name]
	if allowed == nil {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: fmt.Sprintf("Unknown tool: %s", name)}, nil
	}
	for _, k := range sortedMapKeys(keys) {
		if !allowed[k] {
			return nil, &mcpRPCError{
				Code:    mcpErrInvalidParams,
				Message: fmt.Sprintf("unknown parameter %q for tool %s", k, name),
				Data:    map[string]any{"field": k, "reason": "unknown_field"},
			}, nil
		}
	}
	switch name {
	case "qm_query":
		return s.toolQuery(raw, keys)
	case "qm_run_get":
		return s.toolRunGet(raw, keys)
	case "qm_run_list":
		return s.toolRunList(raw)
	case "qm_events_poll":
		return s.toolEventsPoll(raw)
	case "qm_decision_get":
		return s.toolDecisionGet(raw, keys)
	case "qm_obligation_list":
		return s.toolObligationList(raw)
	case "qm_signal_get":
		return s.toolSignalGet(raw, keys)
	case "qm_signal_list":
		return s.toolSignalList(raw)
	case "qm_lease_show":
		return s.toolLeaseShow(raw)
	case "qm_ask":
		return s.toolAsk(raw, keys)
	case "qm_milestone":
		return s.toolMilestone(raw, keys)
	case "qm_report_friction":
		return s.toolReportFriction(raw, keys)
	case "qm_run_submit":
		return s.toolRunSubmit(ctx, raw, keys)
	case "qm_run_cancel":
		return s.toolRunCancel(ctx, raw, keys)
	case "qm_run_reply":
		return s.toolRunReply(raw, keys)
	case "qm_tell":
		return s.toolTell(raw, keys)
	case "qm_question_ask":
		return s.toolQuestionAsk(raw, keys)
	case "qm_question_answer":
		return s.toolQuestionAnswer(raw, keys)
	case "qm_interface_propose":
		return s.toolInterfacePropose(raw, keys)
	case "qm_interface_respond":
		return s.toolInterfaceRespond(raw, keys)
	case "qm_claim_file":
		return s.toolClaimFile(raw, keys)
	case "qm_claim_respond":
		return s.toolClaimRespond(raw, keys)
	case "qm_handoff":
		return s.toolWorkHandoff(raw, keys)
	case "qm_handoff_pickup":
		return s.toolWorkHandoffPickup(raw, keys)
	case "qm_signal_emit":
		return s.toolSignalEmit(raw, keys)
	case "qm_lease_acquire":
		return s.toolLeaseAcquire(raw, keys)
	case "qm_lease_renew":
		return s.toolLeaseRenew(raw, keys)
	case "qm_lease_release":
		return s.toolLeaseRelease(raw, keys)
	default:
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: fmt.Sprintf("Unknown tool: %s", name)}, nil
	}
}

func checkMCPQueryAllowedKeys(contextLabel string, keys map[string]json.RawMessage, allowed ...string) *qmpError {
	allowSet := make(map[string]bool, len(allowed)+2)
	allowSet["v"] = true
	allowSet["kind"] = true
	for _, k := range allowed {
		allowSet[k] = true
	}
	for _, k := range sortedMapKeys(keys) {
		if !allowSet[k] {
			return qmpErr(qmpInvalidRequest,
				map[string]any{"field": k, "reason": "unknown_field"},
				"field %q is not permitted for %s", k, contextLabel)
		}
	}
	return nil
}

// 0. qm_query (consolidated read-only lookup across run, decision, obligation, signal, lease)
func (s *mcpServer) toolQuery(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V        *int   `json:"v"`
		Kind     string `json:"kind"`
		Task     string `json:"bead"` // compat: phase B (#434)
		RunID    string `json:"run_id"`
		State    string `json:"state"`
		RunKind  string `json:"run_kind"`
		Active   bool   `json:"active"`
		Limit    int    `json:"limit"`
		Signal   string `json:"signal"`
		Name     string `json:"name"`
		History  bool   `json:"history"`
		Resource string `json:"resource"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys["kind"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"kind\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	kind := strings.TrimSpace(in.Kind)
	switch kind {
	case mcpQueryKindRun:
		if _, hasRunID := keys["run_id"]; hasRunID {
			if err := checkMCPQueryAllowedKeys("kind=run with run_id", keys, "run_id"); err != nil {
				return nil, nil, err
			}
			return s.execRunGet("qm_query", in.RunID)
		}
		if err := checkMCPQueryAllowedKeys("kind=run", keys, compatTaskKey, "state", "run_kind", "active", "limit"); err != nil {
			return nil, nil, err
		}
		return s.execRunList("qm_query", in.Task, in.State, in.RunKind, in.Active, in.Limit)

	case mcpQueryKindDecision:
		if err := checkMCPQueryAllowedKeys("kind=decision", keys, compatTaskKey); err != nil {
			return nil, nil, err
		}
		_, hasTask := keys[compatTaskKey]
		return s.execDecisionGet("qm_query", in.Task, hasTask)

	case mcpQueryKindObligation:
		if err := checkMCPQueryAllowedKeys("kind=obligation", keys, compatTaskKey); err != nil {
			return nil, nil, err
		}
		return s.execObligationList("qm_query", in.Task)

	case mcpQueryKindSignal:
		_, hasSignal := keys["signal"]
		_, hasName := keys["name"]
		_, hasTask := keys[compatTaskKey]
		_, hasHistory := keys["history"]
		if hasSignal || hasName || hasHistory {
			if err := checkMCPQueryAllowedKeys("kind=signal", keys, "signal", compatTaskKey, "name", "history"); err != nil {
				return nil, nil, err
			}
			return s.execSignalGet("qm_query", in.Signal, in.Task, in.Name, in.History, hasSignal, hasTask, hasName)
		}
		if err := checkMCPQueryAllowedKeys("kind=signal", keys, compatTaskKey); err != nil {
			return nil, nil, err
		}
		return s.execSignalList("qm_query", in.Task)

	case mcpQueryKindLease:
		if err := checkMCPQueryAllowedKeys("kind=lease", keys, "resource"); err != nil {
			return nil, nil, err
		}
		_, hasResource := keys["resource"]
		return s.execLeaseShow("qm_query", in.Resource, hasResource)

	default:
		return nil, nil, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "kind", "allowed": slices.Clone(mcpQueryAllowedKinds)},
			"unknown query kind %q (want run, decision, obligation, signal, or lease)", in.Kind)
	}
}

// 1. qm_run_get (deprecated read-only alias for qm_query kind=run with run_id)
func (s *mcpServer) toolRunGet(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V     *int   `json:"v"`
		RunID string `json:"run_id"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys["run_id"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"run_id\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	return s.execRunGet("qm_run_get", in.RunID)
}

func (s *mcpServer) execRunGet(auditTool, runID string) (any, *mcpRPCError, error) {
	opts := s.workRunOptions()
	// Canonical run_id ONLY with opts.TaskScope intact so workrun.go enforces
	// scope BEFORE reading foreign events.jsonl or holds (zero corruption oracle).
	env, err := GetRunCanonical(runID, opts)
	if err != nil {
		if opts.TaskScope != "" {
			if qe, ok := asQMPError(err); ok && qe.Code == qmpNotFound {
				if ref, perr := ParseCanonicalRunID(runID); perr == nil && isForeignRunSpec(opts.StateDir, ref, opts.TaskScope) {
					s.journalScopeDenied(opts.TaskScope, auditTool, "cross-task run access refused")
				}
			}
		}
		return nil, nil, err
	}
	return env, nil, nil
}

// isForeignRunSpec performs a best-effort spec-only check (never reading
// events.jsonl or holds, never following symlinks, and never overriding
// not_found) solely to journal internal SCOPE_DENIED on cross-task qm_run_get.
func isForeignRunSpec(stateRoot string, ref WorkRunRef, ownTask string) bool {
	if ownTask == "" {
		return false
	}
	if stateRoot == "" {
		stateRoot = stateDir()
	}
	if rt, pg, err := openWorkRuntimePG(stateRoot); err != nil {
		return false
	} else if pg {
		switch ref.Store {
		case WorkRunStoreDelegations:
			spec, found, rerr := rt.readDelegationSpec(context.Background(), ref.NativeID)
			if rerr != nil || !found {
				return false
			}
			return spec.ID == ref.NativeID && spec.Task != ownTask
		case WorkRunStoreJobs:
			spec, found, rerr := rt.readJobSpec(context.Background(), ref.NativeID)
			if rerr != nil || !found {
				return false
			}
			return spec.ID == ref.NativeID && spec.Request.Target != ownTask
		default:
			return false
		}
	}
	switch ref.Store {
	case WorkRunStoreDelegations:
		path := filepath.Join(stateRoot, "delegations", ref.NativeID, "spec.json")
		raw, exists, err := readRegularFileStrict(path, workRunMaxSpecBytes, WorkRunStoreDelegations, ref.CanonicalID, ref.NativeID, "spec.json")
		if err != nil || !exists {
			return false
		}
		var spec DelegationSpec
		if json.Unmarshal(bytes.TrimSpace(raw), &spec) != nil {
			return false
		}
		return spec.ID == ref.NativeID && spec.Task != ownTask
	case WorkRunStoreJobs:
		path := filepath.Join(stateRoot, "jobs", ref.NativeID, "job.json")
		raw, exists, err := readRegularFileStrict(path, workRunMaxSpecBytes, WorkRunStoreJobs, ref.CanonicalID, ref.NativeID, "job.json")
		if err != nil || !exists {
			return false
		}
		var spec JobSpec
		if json.Unmarshal(bytes.TrimSpace(raw), &spec) != nil {
			return false
		}
		return spec.ID == ref.NativeID && spec.Request.Target != ownTask
	default:
		return false
	}
}

// 2. qm_run_list (deprecated read-only alias for qm_query kind=run)
func (s *mcpServer) toolRunList(raw json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V      *int   `json:"v"`
		Task   string `json:"bead"` // compat: phase B (#434)
		State  string `json:"state"`
		Kind   string `json:"kind"`
		Active bool   `json:"active"`
		Limit  int    `json:"limit"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	return s.execRunList("qm_run_list", in.Task, in.State, in.Kind, in.Active, in.Limit)
}

func (s *mcpServer) execRunList(auditTool, rawTask, rawState, rawKind string, active bool, limit int) (any, *mcpRPCError, error) {
	if limit < 0 || limit > mcpRunListMaxLimit {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "limit", "max": mcpRunListMaxLimit},
			"limit %d: want 0 to %d", limit, mcpRunListMaxLimit)
	}
	taskFilter := strings.TrimSpace(rawTask)
	if taskFilter != "" && !taskName.MatchString(taskFilter) {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": taskKey}, "invalid task filter %q", taskFilter)
	}
	opts := s.workRunOptions()
	if opts.TaskScope != "" {
		if taskFilter != "" && taskFilter != opts.TaskScope {
			s.journalScopeDenied(opts.TaskScope, auditTool, "cross-task list filter refused")
			return nil, nil, qmpErr(qmpNotAuthorized, nil, "requested task is outside caller scope")
		}
		taskFilter = opts.TaskScope
	}
	list, err := ListRuns(WorkRunListFilter{
		Kind:       strings.TrimSpace(rawKind),
		State:      strings.TrimSpace(rawState),
		ActiveOnly: active,
		Task:       taskFilter,
		Limit:      limit,
	}, opts)
	if err != nil {
		return nil, nil, err
	}
	return list, nil, nil
}

// 3. qm_events_poll (confidential cur1.* scoped cursors only; never raw seq)
func (s *mcpServer) toolEventsPoll(raw json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V         *int     `json:"v"`
		Cursor    string   `json:"cursor"`
		Kinds     []string `json:"kinds"`
		Audiences []string `json:"audiences"`
		Task      string   `json:"bead"` // compat: phase B (#434)
		Limit     *int     `json:"limit"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	limit := 0
	if in.Limit != nil {
		if *in.Limit < 1 || *in.Limit > eventLogScopedMaxLimit {
			return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "limit", "max": eventLogScopedMaxLimit},
				"limit %d: want 1 to %d", *in.Limit, eventLogScopedMaxLimit)
		}
		limit = *in.Limit
	}

	// Validate filter syntax before authorization checks so invalid task/kind/audience
	// syntax consistently returns invalid_request across all MCP tools.
	filter, err := validateEventFilter(EventFilter{
		Kinds:     in.Kinds,
		Audiences: in.Audiences,
		Task:      in.Task,
	})
	if err != nil {
		return nil, nil, err
	}

	if s.profile.TaskScope != "" {
		if filter.Task != "" && filter.Task != s.profile.TaskScope {
			s.journalScopeDenied(s.profile.TaskScope, "qm_events_poll", "cross-task event poll refused")
			return nil, nil, qmpErr(qmpNotAuthorized, nil, "requested task is outside caller scope")
		}
		if slices.Contains(filter.Audiences, "device") {
			s.journalScopeDenied(s.profile.TaskScope, "qm_events_poll", "device audience event poll refused")
			return nil, nil, qmpErr(qmpNotAuthorized, nil, "device audience is not authorized for worker profiles")
		}
		for _, k := range filter.Kinds {
			if strings.HasPrefix(k, "notify.") {
				s.journalScopeDenied(s.profile.TaskScope, "qm_events_poll", "notify.* event poll refused")
				return nil, nil, qmpErr(qmpNotAuthorized, nil, "notify.* events are not authorized for worker profiles")
			}
		}
		filter.Task = s.profile.TaskScope
	}

	proj := "worker"
	switch s.profile.Kind {
	case mcpProfileKindCoordinator:
		proj = "coordinator"
	case mcpProfileKindDesk:
		proj = "desk"
	}
	scope := CursorScope{
		PrincipalID: s.profile.PrincipalID,
		Task:        s.profile.TaskScope,
		Projection:  proj,
		StreamKind:  cursorStreamEvents,
		Sort:        "seq_asc",
	}

	pollReq := ScopedEventPollRequest{
		Scope:  scope,
		Filter: filter,
		Cursor: strings.TrimSpace(in.Cursor),
		Limit:  limit,
		Now:    s.now(),
	}
	var page ScopedEventPage
	if s.profile.TaskScope != "" {
		page, err = pollWorkerEventLogScoped(pollReq)
	} else {
		page, err = pollEventLogScoped(pollReq)
	}
	if err != nil {
		return nil, nil, err
	}
	if page.Events == nil {
		page.Events = []ScopedEvent{}
	}
	// Defense-in-depth scrub on text fields in case legacy events predate sanitization.
	red := newRedactionTracker(WorkProjectionAgent)
	for i := range page.Events {
		page.Events[i].Text = red.scrubText(page.Events[i].Text)
	}
	return page, nil, nil
}

// isWorkerSafeEvent reports whether ev may be disclosed to a single-task worker
// profile. Fleet device notifications (audience "device" or kind "notify.*")
// may carry multi-task NotifyEnvelope payloads under Subject.Task=Items[0].Task
// and are always excluded from worker streams. So are events for the
// operator audience (task.* changes, decisions): they exist for the
// operator's view, and a worker's stream is what it was before they did.
func isWorkerSafeEvent(ev qmpEvent) bool {
	if slices.Contains(ev.Audience, "device") || slices.Contains(ev.Audience, qmpKindOperator) {
		return false
	}
	if strings.HasPrefix(ev.Kind, "notify.") || strings.HasPrefix(ev.Kind, qmpTaskEventPrefix) {
		return false
	}
	return true
}

// pollWorkerEventLogScoped mirrors pollEventLogScopedWithBounds using the
// existing eventlog.go cursor primitives while filtering out device/notify.*
// events inside the pagination loop so worker pages never leak multi-task
// notifications or break cursor pagination.
func pollWorkerEventLogScoped(req ScopedEventPollRequest) (ScopedEventPage, error) {
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()

	limit := req.Limit
	if limit == 0 {
		limit = eventLogScopedDefaultLimit
	}
	if limit < 1 || limit > eventLogScopedMaxLimit {
		return ScopedEventPage{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "limit", "max": eventLogScopedMaxLimit},
			"limit %d: want 1 to %d", limit, eventLogScopedMaxLimit)
	}
	filter, err := validateEventFilter(req.Filter)
	if err != nil {
		return ScopedEventPage{}, err
	}
	scope := req.Scope
	if scope.PrincipalID == "" || scope.Task == "" {
		return ScopedEventPage{}, qmpErr(qmpNotAuthorized, nil, "missing worker caller scope")
	}
	if filter.Task != "" && filter.Task != scope.Task {
		return ScopedEventPage{}, qmpErr(qmpNotAuthorized, nil, "requested task is outside caller scope")
	}
	filter.Task = scope.Task
	if scope.StreamKind == "" {
		scope.StreamKind = cursorStreamEvents
	}
	if scope.Sort == "" {
		scope.Sort = "seq_asc"
	}
	if scope.Projection == "" {
		scope.Projection = "worker"
	}
	scope.FilterHash = filter.filterHash()

	key := req.Key
	if len(key) == 0 {
		k, kerr := loadEventCursorKey()
		if kerr == nil {
			key = k
		} else if !errors.Is(kerr, fs.ErrNotExist) {
			return ScopedEventPage{}, qmpErr(qmpUnavailable, nil, "cursor key unreadable")
		}
	}

	initSnap, err := readEventLogBounds()
	if err != nil {
		return ScopedEventPage{}, qmpErr(qmpUnavailable, nil, "could not read event log")
	}
	hasCursor := strings.TrimSpace(req.Cursor) != ""
	if (!initSnap.HasMeta || len(key) == 0) && !req.ReadOnly && !hasCursor {
		meta, createdKey, merr := ensureEventLogMetaAndKey()
		if merr != nil {
			return ScopedEventPage{}, qmpErr(qmpUnavailable, nil, "could not initialize event cursor state")
		}
		if !initSnap.HasMeta {
			initSnap.Meta = meta
			initSnap.HasMeta = true
		}
		if len(key) == 0 {
			key = createdKey
		}
	}

	bounds := EventCursorBounds{
		Lineage:   initSnap.Meta.Lineage,
		Epoch:     initSnap.Meta.Epoch,
		FloorSeq:  initSnap.FloorSeq,
		HighWater: initSnap.LatestSeq,
	}

	var startAfter int64
	if hasCursor {
		p, oerr := openEventCursor(key, req.Cursor, scope, bounds, now)
		if oerr != nil {
			return ScopedEventPage{}, oerr
		}
		startAfter = p.LastPos
	}

	// Only this worker's events are read: the loop below would drop the
	// rest, which on the Postgres store is most of the log.
	snap, err := readEventLogSnapshotMatching(startAfter, filter, true, limit+1)
	if err != nil {
		return ScopedEventPage{}, qmpErr(qmpUnavailable, nil, "could not read event log")
	}
	if !snap.HasMeta && initSnap.HasMeta {
		snap.Meta = initSnap.Meta
		snap.HasMeta = true
	}
	bounds = EventCursorBounds{
		Lineage:   snap.Meta.Lineage,
		Epoch:     snap.Meta.Epoch,
		FloorSeq:  snap.FloorSeq,
		HighWater: snap.LatestSeq,
	}
	if hasCursor && bounds.FloorSeq > 1 && startAfter < bounds.FloorSeq-1 {
		return ScopedEventPage{}, qmpErr(qmpCursorExpired, map[string]any{"resnapshot_required": true},
			"cursor is expired or older than retained history; fetch a fresh scoped snapshot and resume after that cut")
	}

	events := make([]ScopedEvent, 0, min(limit, len(snap.Events)))
	hasMore := false
	var lastEmittedSeq int64
	var lastEmittedID string
	for _, ev := range snap.Events {
		if ev.Seq <= startAfter {
			continue
		}
		if !isWorkerSafeEvent(ev) || !filter.matches(ev) {
			continue
		}
		if len(events) < limit {
			events = append(events, toScopedEvent(ev))
			lastEmittedSeq = ev.Seq
			lastEmittedID = ev.ID
		} else {
			hasMore = true
			break
		}
	}

	nextPos := snap.LatestSeq
	nextKey := ""
	if hasMore && len(events) > 0 {
		nextPos = lastEmittedSeq
		nextKey = lastEmittedID
	} else if len(events) > 0 {
		nextKey = lastEmittedID
	}

	var nextCursor string
	if len(key) == cursorKeyBytes {
		tok, _, serr := sealEventCursor(key, scope, bounds, nextPos, nextKey, now, req.TTL, req.GrantExpiresAt)
		if serr != nil {
			return ScopedEventPage{}, serr
		}
		nextCursor = tok
	}

	return ScopedEventPage{
		V:          qmpVersion,
		Events:     events,
		NextCursor: nextCursor,
		HasMore:    hasMore,
		AsOf:       now,
	}, nil
}

// 4. qm_decision_get (deprecated read-only alias for qm_query kind=decision; non-secret /inbox review_url; zero nonces)
type mcpDecisionEnvelope struct {
	V              int                 `json:"v"`
	Kind           string              `json:"kind"`
	AuthorityGrade string              `json:"authority_grade"`
	Source         string              `json:"source"`
	Task           string              `json:"bead"` // compat: phase B (#434)
	State          string              `json:"state"`
	StaleReason    string              `json:"stale_reason,omitempty"`
	Hash           string              `json:"hash,omitempty"`
	Question       string              `json:"question"`
	Details        string              `json:"details,omitempty"`
	Stop           string              `json:"stop,omitempty"`
	Critical       bool                `json:"critical"`
	Recommendation *CardRecommendation `json:"recommendation,omitempty"`
	Options        []CardOption        `json:"options"`
	Evidence       *CardEvidence       `json:"evidence,omitempty"`
	WaitKind       string              `json:"wait_kind,omitempty"`
	ReviewURL      string              `json:"review_url,omitempty"`
	CreatedAt      *time.Time          `json:"created_at,omitempty"`
	Redactions     []string            `json:"redactions"`
}

func (s *mcpServer) toolDecisionGet(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V    *int   `json:"v"`
		Task string `json:"bead"` // compat: phase B (#434)
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	_, hasTask := keys[compatTaskKey]
	if s.profile.TaskScope == "" && !hasTask {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"task\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	return s.execDecisionGet("qm_decision_get", in.Task, hasTask)
}

func (s *mcpServer) execDecisionGet(auditTool, rawTask string, hasTaskArg bool) (any, *mcpRPCError, error) {
	if s.profile.TaskScope == "" && !hasTaskArg {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"task\""}, nil
	}

	targetTask := strings.TrimSpace(rawTask)
	if targetTask == "" {
		targetTask = s.profile.TaskScope
	}
	if !taskName.MatchString(targetTask) {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": taskKey}, "invalid task id %q", targetTask)
	}
	if s.profile.TaskScope != "" && targetTask != s.profile.TaskScope {
		s.journalScopeDenied(s.profile.TaskScope, auditTool, "cross-task decision lookup refused")
		return nil, nil, qmpErr(qmpNotFound, nil, "decision not found")
	}

	card, cardErr := readQuestionCard(targetTask)
	hasCard := cardErr == nil
	if cardErr != nil && !errors.Is(cardErr, fs.ErrNotExist) {
		return nil, nil, qmpErr(qmpUnavailable, nil, "question card record unreadable")
	}

	if s.taskShow == nil {
		return nil, nil, qmpErr(qmpUnavailable, nil, "task lookup unavailable")
	}
	task, berr := s.taskShow(targetTask)
	var hasTask bool
	switch {
	case berr == nil:
		hasTask = true
	case errors.Is(berr, errTaskNotFound) || errors.Is(berr, fs.ErrNotExist):
		// Task absent: orphaned card becomes stale below; no card returns not_found.
	default:
		// Fail closed: never report an unverifiable question.json as state: "open".
		return nil, nil, qmpErr(qmpUnavailable, nil, "task lookup unavailable")
	}

	red := newRedactionTracker(WorkProjectionAgent)
	reviewURL := s.safeInboxURL()

	if hasCard {
		state := "stale"
		staleReason := "task not found"
		if hasTask {
			if live, reason := questionCardLive(card, task); live {
				state = "open"
				staleReason = ""
			} else {
				staleReason = red.scrubText(reason)
			}
		}
		scrubbed := scrubQuestionCard(card, red)
		created := scrubbed.CreatedAt.UTC()
		out := mcpDecisionEnvelope{
			V:              qmpVersion,
			Kind:           "decision",
			AuthorityGrade: WorkAuthorityLocalStore,
			Source:         "question_card",
			Task:           targetTask,
			State:          state,
			StaleReason:    staleReason,
			Hash:           scrubbed.Hash,
			Question:       scrubbed.Question,
			Details:        scrubbed.Details,
			Stop:           scrubbed.stopReason(),
			Critical:       scrubbed.Critical,
			Recommendation: scrubbed.Recommendation,
			Options:        scrubbed.Options,
			Evidence:       scrubbed.Evidence,
			CreatedAt:      &created,
			Redactions:     red.list(),
		}
		if state == "open" {
			out.WaitKind = WorkWaitApprovalRequired
			out.ReviewURL = reviewURL
		}
		return out, nil, nil
	}

	if hasTask && task.Status == StatusNeedsMe {
		if q, ok := parseNeedsMeQuestion(task.Notes); ok {
			opts := make([]CardOption, len(q.Options))
			for i, o := range q.Options {
				opts[i] = CardOption{Number: o.Number, Label: red.scrubText(o.Label)}
			}
			var rec *CardRecommendation
			if r := q.recommendation(); r != nil {
				rec = &CardRecommendation{Option: *r}
			}
			return mcpDecisionEnvelope{
				V:              qmpVersion,
				Kind:           "decision",
				AuthorityGrade: WorkAuthorityLocalStore,
				Source:         "legacy_note_unverified",
				Task:           targetTask,
				State:          "open",
				Hash:           q.Hash,
				Question:       red.scrubText(q.Summary()),
				Stop:           red.scrubText(q.stopReason()),
				Critical:       q.isCritical(),
				Recommendation: rec,
				Options:        opts,
				WaitKind:       WorkWaitApprovalRequired,
				ReviewURL:      reviewURL,
				Redactions:     red.list(),
			}, nil, nil
		}
	}

	return nil, nil, qmpErr(qmpNotFound, nil, "decision not found")
}

func scrubQuestionCard(c QuestionCard, red *redactionTracker) QuestionCard {
	c.Question = red.scrubText(c.Question)
	c.Details = red.scrubText(c.Details)
	c.Stop, c.ClassReason = red.scrubText(c.Stop), red.scrubText(c.ClassReason)
	if c.Recommendation != nil {
		cp := *c.Recommendation
		cp.Rationale = red.scrubText(cp.Rationale)
		c.Recommendation = &cp
	}
	if len(c.Options) > 0 {
		opts := make([]CardOption, len(c.Options))
		for i, o := range c.Options {
			o.Label = red.scrubText(o.Label)
			o.Description = red.scrubText(o.Description)
			opts[i] = o
		}
		c.Options = opts
	}
	if c.Evidence != nil {
		ev := *c.Evidence
		ev.PRURL = scrubOptionalURL(ev.PRURL, red)
		ev.CostEstimate = red.scrubText(ev.CostEstimate)
		if len(ev.RunURLs) > 0 {
			clean := make([]string, 0, len(ev.RunURLs))
			for _, u := range ev.RunURLs {
				if su := scrubOptionalURL(u, red); su != "" {
					clean = append(clean, su)
				}
			}
			ev.RunURLs = clean
		}
		if len(ev.Links) > 0 {
			clean := make([]CardLink, 0, len(ev.Links))
			for _, l := range ev.Links {
				if su := scrubOptionalURL(l.URL, red); su != "" {
					clean = append(clean, CardLink{Label: red.scrubText(l.Label), URL: su})
				}
			}
			ev.Links = clean
		}
		if ev.IAC != nil {
			iac := *ev.IAC
			iac.Summary = red.scrubText(iac.Summary)
			iac.Excerpt = red.scrubText(iac.Excerpt)
			ev.IAC = &iac
		}
		c.Evidence = &ev
	}
	return c
}

func scrubOptionalURL(raw string, red *redactionTracker) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		if strings.Contains(strings.ToLower(raw), "/tap/") {
			red.add("tap_tokens")
		}
		red.add("unsafe_urls")
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		red.add("unsafe_urls")
		return ""
	}
	if urlHasTapToken(raw, u) {
		red.add("tap_tokens")
		return ""
	}
	if u.Host == "" || u.User != nil || workCredURLRE.MatchString(raw) {
		red.add("unsafe_urls")
		return ""
	}
	return raw
}

// 5. qm_obligation_list (deprecated read-only alias for qm_query kind=obligation; pre-v2 legacy_note_unverified projection)
type mcpObligationView struct {
	ObligationID  string `json:"obligation_id"`
	Task          string `json:"bead"` // compat: phase B (#434)
	Kind          string `json:"kind"`
	State         string `json:"state"`
	CommandDigest string `json:"command_digest"`
	Source        string `json:"source"`
}

type mcpObligationListEnvelope struct {
	V              int                 `json:"v"`
	Kind           string              `json:"kind"`
	AuthorityGrade string              `json:"authority_grade"`
	Source         string              `json:"source"`
	Obligations    []mcpObligationView `json:"obligations"`
	Redactions     []string            `json:"redactions"`
}

func (s *mcpServer) toolObligationList(raw json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V    *int   `json:"v"`
		Task string `json:"bead"` // compat: phase B (#434)
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	return s.execObligationList("qm_obligation_list", in.Task)
}

func (s *mcpServer) execObligationList(auditTool, rawTask string) (any, *mcpRPCError, error) {
	taskFilter := strings.TrimSpace(rawTask)
	if taskFilter != "" && !taskName.MatchString(taskFilter) {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": taskKey}, "invalid task id %q", taskFilter)
	}
	if s.profile.TaskScope != "" {
		if taskFilter != "" && taskFilter != s.profile.TaskScope {
			s.journalScopeDenied(s.profile.TaskScope, auditTool, "cross-task obligation list refused")
			return nil, nil, qmpErr(qmpNotAuthorized, nil, "requested task is outside caller scope")
		}
		taskFilter = s.profile.TaskScope
	}

	var tasks []Task
	if taskFilter != "" {
		if s.taskShow == nil {
			return nil, nil, qmpErr(qmpUnavailable, nil, "task lookup unavailable")
		}
		b, err := s.taskShow(taskFilter)
		if err != nil {
			if errors.Is(err, errTaskNotFound) || errors.Is(err, fs.ErrNotExist) {
				tasks = nil
			} else {
				return nil, nil, qmpErr(qmpUnavailable, nil, "task lookup unavailable")
			}
		} else {
			tasks = []Task{b}
		}
	} else {
		if s.taskList == nil {
			return nil, nil, qmpErr(qmpUnavailable, nil, "task listing unavailable")
		}
		all, err := s.taskList()
		if err != nil {
			return nil, nil, qmpErr(qmpUnavailable, nil, "task listing unavailable")
		}
		tasks = all
	}

	obligations := []mcpObligationView{}
	for _, b := range tasks {
		for _, cmd := range extractPendingRunCommands(b.Notes) {
			cmdSum := sha256.Sum256([]byte(cmd))
			idSum := sha256.Sum256([]byte(b.ID + "\x00" + cmd))
			obligations = append(obligations, mcpObligationView{
				ObligationID:  "obl-" + hex.EncodeToString(idSum[:6]),
				Task:          b.ID,
				Kind:          "human_command",
				State:         "pending",
				CommandDigest: "sha256:" + hex.EncodeToString(cmdSum[:]),
				Source:        "legacy_note_unverified",
			})
		}
	}

	red := newRedactionTracker(WorkProjectionAgent)
	return mcpObligationListEnvelope{
		V:              qmpVersion,
		Kind:           "obligation_list",
		AuthorityGrade: WorkAuthorityLocalStore,
		Source:         "legacy_note_unverified",
		Obligations:    obligations,
		Redactions:     red.list(),
	}, nil, nil
}

func extractPendingRunCommands(notes string) []string {
	lines, _ := legacyRunWindow(notes)
	seen := map[string]bool{}
	var out []string
	if cmd := strings.TrimSpace(pendingCommand(notes)); cmd != "" {
		seen[cmd] = true
		out = append(out, cmd)
	}
	for _, l := range lines {
		if cmd, ok := strings.CutPrefix(l, "RUN:"); ok {
			cmd = strings.TrimSpace(cmd)
			if cmd != "" && !seen[cmd] {
				seen[cmd] = true
				out = append(out, cmd)
			}
		}
	}
	return out
}

// 6. qm_signal_get (deprecated read-only alias for qm_query kind=signal with signal/name)
type mcpSignalGetEnvelope struct {
	V          int            `json:"v"`
	Kind       string         `json:"kind"`
	Signal     string         `json:"signal"`
	Current    signalRecord   `json:"current"`
	History    []signalRecord `json:"history,omitempty"`
	Redactions []string       `json:"redactions"`
}

func (s *mcpServer) toolSignalGet(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V       *int   `json:"v"`
		Signal  string `json:"signal"`
		Task    string `json:"bead"` // compat: phase B (#434)
		Name    string `json:"name"`
		History bool   `json:"history"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	_, hasSignal := keys["signal"]
	_, hasName := keys["name"]
	_, hasTask := keys[compatTaskKey]
	if !hasSignal && !hasName {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "provide either \"signal\" (<task>/<name>) or \"name\""}, nil
	}
	if hasSignal && (hasName || hasTask) {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "\"signal\" cannot be combined with \"task\" or \"name\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	return s.execSignalGet("qm_signal_get", in.Signal, in.Task, in.Name, in.History, hasSignal, hasTask, hasName)
}

func (s *mcpServer) execSignalGet(auditTool, rawSignal, rawTask, rawName string, history, hasSignal, hasTask, hasName bool) (any, *mcpRPCError, error) {
	if !hasSignal && !hasName {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "provide either \"signal\" (<task>/<name>) or \"name\""}, nil
	}
	if hasSignal && (hasName || hasTask) {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "\"signal\" cannot be combined with \"task\" or \"name\""}, nil
	}

	var task, name string
	if hasSignal {
		var err error
		task, name, err = parseSignalAddr(strings.TrimSpace(rawSignal))
		if err != nil {
			return nil, nil, err
		}
	} else {
		name = strings.TrimSpace(rawName)
		if err := checkSignalWord("name", name); err != nil {
			return nil, nil, err
		}
		task = strings.TrimSpace(rawTask)
		if task == "" {
			if s.profile.TaskScope == "" {
				return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"task\""}, nil
			}
			task = s.profile.TaskScope
		}
		if err := checkCoordTask(taskKey, task); err != nil {
			return nil, nil, err
		}
	}

	if s.profile.TaskScope != "" && task != s.profile.TaskScope {
		s.journalScopeDenied(s.profile.TaskScope, auditTool, "cross-task signal lookup refused")
		return nil, nil, qmpErr(qmpNotFound, nil, "signal not found")
	}

	hist, err := readSignalHistory(task, name)
	if err != nil {
		return nil, nil, err
	}
	if len(hist) == 0 {
		return nil, nil, qmpErr(qmpNotFound, nil, "signal not found")
	}

	red := newRedactionTracker(WorkProjectionAgent)
	scrubbed := make([]signalRecord, len(hist))
	for i, rec := range hist {
		scrubbed[i] = scrubSignalRecord(rec, red)
	}
	out := mcpSignalGetEnvelope{
		V:          qmpVersion,
		Kind:       "signal",
		Signal:     task + "/" + name,
		Current:    scrubbed[len(scrubbed)-1],
		Redactions: red.list(),
	}
	if history {
		out.History = scrubbed
	}
	return out, nil, nil
}

// 7. qm_signal_list (deprecated read-only alias for qm_query kind=signal)
type mcpSignalListEnvelope struct {
	V          int            `json:"v"`
	Kind       string         `json:"kind"`
	Signals    []signalRecord `json:"signals"`
	Redactions []string       `json:"redactions"`
}

func (s *mcpServer) toolSignalList(raw json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V    *int   `json:"v"`
		Task string `json:"bead"` // compat: phase B (#434)
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	return s.execSignalList("qm_signal_list", in.Task)
}

func (s *mcpServer) execSignalList(auditTool, rawTask string) (any, *mcpRPCError, error) {
	taskFilter := strings.TrimSpace(rawTask)
	if taskFilter != "" {
		if err := checkCoordTask(taskKey, taskFilter); err != nil {
			return nil, nil, err
		}
	}
	if s.profile.TaskScope != "" {
		if taskFilter != "" && taskFilter != s.profile.TaskScope {
			s.journalScopeDenied(s.profile.TaskScope, auditTool, "cross-task signal list refused")
			return nil, nil, qmpErr(qmpNotAuthorized, nil, "requested task is outside caller scope")
		}
		taskFilter = s.profile.TaskScope
	}

	sigs, err := listSignals(taskFilter)
	if err != nil {
		return nil, nil, err
	}
	red := newRedactionTracker(WorkProjectionAgent)
	out := make([]signalRecord, len(sigs))
	for i, rec := range sigs {
		out[i] = scrubSignalRecord(rec, red)
	}
	return mcpSignalListEnvelope{
		V:          qmpVersion,
		Kind:       "signal_list",
		Signals:    out,
		Redactions: red.list(),
	}, nil, nil
}

func scrubSignalRecord(rec signalRecord, red *redactionTracker) signalRecord {
	rec.Note = red.scrubText(rec.Note)
	if rec.By != nil {
		cp := *rec.By
		if cp.Kind == qmpKindOperator {
			cp.Name = ""
		}
		rec.By = &cp
	}
	if len(rec.Evidence) > 0 {
		clean := make([]signalEvidence, 0, len(rec.Evidence))
		for _, ev := range rec.Evidence {
			if ev.URL != "" {
				su := scrubOptionalURL(ev.URL, red)
				if su == "" {
					continue
				}
				ev.URL = su
			}
			clean = append(clean, ev)
		}
		rec.Evidence = clean
	}
	return rec
}

// 8. qm_lease_show (deprecated read-only alias for qm_query kind=lease)
type mcpLeaseEnvelope struct {
	V          int         `json:"v"`
	Kind       string      `json:"kind"`
	Lease      leaseRecord `json:"lease"`
	Redactions []string    `json:"redactions"`
}

type mcpLeaseListEnvelope struct {
	V          int           `json:"v"`
	Kind       string        `json:"kind"`
	Leases     []leaseRecord `json:"leases"`
	Redactions []string      `json:"redactions"`
}

func (s *mcpServer) toolLeaseShow(raw json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V        *int   `json:"v"`
		Resource string `json:"resource"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	return s.execLeaseShow("qm_lease_show", in.Resource, strings.TrimSpace(in.Resource) != "")
}

func (s *mcpServer) execLeaseShow(auditTool, rawResource string, singleLookup bool) (any, *mcpRPCError, error) {
	red := newRedactionTracker(WorkProjectionAgent)
	res := strings.TrimSpace(rawResource)
	if singleLookup {
		l, err := showLease(res)
		if err != nil {
			if qe, ok := asQMPError(err); ok && qe.Code == qmpNotFound {
				// Return uniform not_found indistinguishable from foreign-task denial.
				return nil, nil, qmpErr(qmpNotFound, nil, "lease not found")
			}
			return nil, nil, err
		}
		if s.profile.TaskScope != "" && l.Holder.Task != s.profile.TaskScope {
			s.journalScopeDenied(s.profile.TaskScope, auditTool, "cross-task lease lookup refused")
			return nil, nil, qmpErr(qmpNotFound, nil, "lease not found")
		}
		return mcpLeaseEnvelope{
			V:          qmpVersion,
			Kind:       "lease",
			Lease:      scrubLeaseRecord(l, red),
			Redactions: red.list(),
		}, nil, nil
	}

	all, err := listLeases()
	if err != nil {
		return nil, nil, err
	}
	out := make([]leaseRecord, 0, len(all))
	for _, l := range all {
		if s.profile.TaskScope != "" && l.Holder.Task != s.profile.TaskScope {
			continue
		}
		out = append(out, scrubLeaseRecord(l, red))
	}
	return mcpLeaseListEnvelope{
		V:          qmpVersion,
		Kind:       "lease_list",
		Leases:     out,
		Redactions: red.list(),
	}, nil, nil
}

func scrubLeaseRecord(l leaseRecord, red *redactionTracker) leaseRecord {
	l.Purpose = red.scrubText(l.Purpose)
	l.EndReason = red.scrubText(l.EndReason)
	if l.By != nil {
		cp := *l.By
		if cp.Kind == qmpKindOperator {
			cp.Name = ""
		}
		l.By = &cp
	}
	return l
}

// 9. qm_ask (golden parity with card ask; non-secret /inbox URL only)
type mcpAskAuthorization struct {
	Status    string  `json:"status"`
	ReceiptID *string `json:"receipt_id"`
}

type mcpAskResult struct {
	V              int                 `json:"v"`
	Kind           string              `json:"kind"`
	AuthorityGrade string              `json:"authority_grade"`
	State          string              `json:"state"`
	WaitKind       string              `json:"wait_kind"`
	ReviewURL      string              `json:"review_url,omitempty"`
	Authorization  mcpAskAuthorization `json:"authorization"`
	Card           QuestionCard        `json:"card"`
	Redactions     []string            `json:"redactions"`
}

func (s *mcpServer) toolAsk(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V              *int                `json:"v"`
		Task           string              `json:"bead"` // compat: phase B (#434)
		Question       string              `json:"question"`
		Details        string              `json:"details"`
		Critical       bool                `json:"critical"`
		Stop           string              `json:"stop"`
		Recommendation *CardRecommendation `json:"recommendation"`
		Options        []CardOption        `json:"options"`
		Evidence       *CardEvidence       `json:"evidence"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys["question"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"question\""}, nil
	}
	if _, ok := keys["options"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"options\""}, nil
	}
	if s.profile.TaskScope == "" {
		if _, ok := keys[compatTaskKey]; !ok {
			return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"task\""}, nil
		}
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	targetTask := strings.TrimSpace(in.Task)
	if targetTask == "" {
		targetTask = s.profile.TaskScope
	}
	if !taskName.MatchString(targetTask) {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": taskKey}, "invalid task id %q", targetTask)
	}
	if s.profile.TaskScope != "" && targetTask != s.profile.TaskScope {
		s.journalScopeDenied(s.profile.TaskScope, "qm_ask", "cross-task ask refused")
		return nil, nil, qmpErr(qmpNotAuthorized, nil, "worker may only ask on its own assigned task")
	}

	// Enforce Safe URL Handling on caller-supplied evidence links before writing.
	if in.Evidence != nil {
		if err := validateMCPSafeEvidenceURL("evidence.pr_url", in.Evidence.PRURL); err != nil {
			return nil, nil, err
		}
		for _, u := range in.Evidence.RunURLs {
			if err := validateMCPSafeEvidenceURL("evidence.run_urls", u); err != nil {
				return nil, nil, err
			}
		}
		for _, l := range in.Evidence.Links {
			if err := validateMCPSafeEvidenceURL("evidence.links", l.URL); err != nil {
				return nil, nil, err
			}
		}
	}

	cardIn := questionCardInput{
		Version:        cardSchemaVersion,
		Task:           targetTask,
		Question:       in.Question,
		Details:        in.Details,
		Critical:       in.Critical,
		Stop:           in.Stop,
		Recommendation: in.Recommendation,
		Options:        in.Options,
		Evidence:       in.Evidence,
	}
	card, err := writeQuestionCard(s.cfg, s.cardEnv, targetTask, cardIn, "", "", "")
	if err != nil {
		return nil, nil, mapCardWriteError(err)
	}

	red := newRedactionTracker(WorkProjectionAgent)
	return mcpAskResult{
		V:              qmpVersion,
		Kind:           "decision",
		AuthorityGrade: WorkAuthorityLocalStore,
		State:          "open",
		WaitKind:       WorkWaitApprovalRequired,
		ReviewURL:      s.safeInboxURL(),
		Authorization:  mcpAskAuthorization{Status: "requested", ReceiptID: nil},
		Card:           scrubQuestionCard(card, red),
		Redactions:     red.list(),
	}, nil, nil
}

// 10. qm_milestone (workers only; parity with card milestone)
type mcpMilestoneResult struct {
	V          int             `json:"v"`
	Kind       string          `json:"kind"`
	Milestone  MilestoneRecord `json:"milestone"`
	Redactions []string        `json:"redactions"`
}

func (s *mcpServer) toolMilestone(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V        *int               `json:"v"`
		Task     string             `json:"bead"` // compat: phase B (#434)
		Phase    string             `json:"phase"`
		Status   string             `json:"status"`
		Summary  string             `json:"summary"`
		Evidence *MilestoneEvidence `json:"evidence"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys["phase"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"phase\""}, nil
	}
	if _, ok := keys["summary"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"summary\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	targetTask := strings.TrimSpace(in.Task)
	if targetTask == "" {
		targetTask = s.profile.TaskScope
	}
	if !taskName.MatchString(targetTask) {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": taskKey}, "invalid task id %q", targetTask)
	}
	if s.profile.TaskScope != "" && targetTask != s.profile.TaskScope {
		s.journalScopeDenied(s.profile.TaskScope, "qm_milestone", "cross-task milestone refused")
		return nil, nil, qmpErr(qmpNotAuthorized, nil, "worker may only record milestones on its own assigned task")
	}

	if in.Evidence != nil {
		if err := validateMCPSafeEvidenceURL("evidence.pr_url", in.Evidence.PRURL); err != nil {
			return nil, nil, err
		}
		if err := validateMCPSafeEvidenceURL("evidence.run_url", in.Evidence.RunURL); err != nil {
			return nil, nil, err
		}
		for _, l := range in.Evidence.Links {
			if err := validateMCPSafeEvidenceURL("evidence.links", l.URL); err != nil {
				return nil, nil, err
			}
		}
	}

	msIn := milestoneInput{
		Version:  cardSchemaVersion,
		Task:     targetTask,
		Phase:    in.Phase,
		Status:   in.Status,
		Summary:  in.Summary,
		Evidence: in.Evidence,
	}
	rec, err := appendMilestone(s.cardEnv, targetTask, msIn)
	if err != nil {
		return nil, nil, mapCardWriteError(err)
	}
	red := newRedactionTracker(WorkProjectionAgent)
	rec = scrubMilestoneRecord(rec, red)
	return mcpMilestoneResult{
		V:          qmpVersion,
		Kind:       "milestone",
		Milestone:  rec,
		Redactions: red.list(),
	}, nil, nil
}

func scrubMilestoneRecord(rec MilestoneRecord, red *redactionTracker) MilestoneRecord {
	rec.Summary = red.scrubText(rec.Summary)
	if rec.Evidence != nil {
		ev := *rec.Evidence
		ev.PRURL = scrubOptionalURL(ev.PRURL, red)
		ev.RunURL = scrubOptionalURL(ev.RunURL, red)
		if len(ev.Links) > 0 {
			clean := make([]CardLink, 0, len(ev.Links))
			for _, l := range ev.Links {
				if su := scrubOptionalURL(l.URL, red); su != "" {
					clean = append(clean, CardLink{Label: red.scrubText(l.Label), URL: su})
				}
			}
			ev.Links = clean
		}
		rec.Evidence = &ev
	}
	return rec
}

// 10b. qm_report_friction (non-blocking friction log; workers, coordinator, desk)
type mcpFrictionResult struct {
	V          int            `json:"v"`
	Kind       string         `json:"kind"`
	Record     FrictionRecord `json:"record"`
	Redactions []string       `json:"redactions"`
}

func (s *mcpServer) toolReportFriction(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V        *int   `json:"v"`
		Category string `json:"category"`
		Summary  string `json:"summary"`
		Detail   string `json:"detail"`
		Tool     string `json:"tool"`
		Task     string `json:"bead"` // compat: phase B (#434)
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys["category"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"category\""}, nil
	}
	if _, ok := keys["summary"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"summary\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	targetTask := strings.TrimSpace(in.Task)
	if targetTask == "" {
		targetTask = s.profile.TaskScope
	}
	if targetTask != "" && (len(targetTask) > frictionMaxTaskRunes || !taskName.MatchString(targetTask)) {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": taskKey}, "invalid task id %q", targetTask)
	}
	if s.profile.TaskScope != "" && targetTask != s.profile.TaskScope {
		s.journalScopeDenied(s.profile.TaskScope, "qm_report_friction", "cross-task friction report refused")
		return nil, nil, qmpErr(qmpNotAuthorized, nil, "worker may only report friction on its own assigned task")
	}

	stateRoot, err := s.checkWriteStateDir()
	if err != nil {
		return nil, nil, err
	}

	rec, redacted, err := recordFrictionInDir(stateRoot, FrictionInput{
		Category: in.Category,
		Summary:  in.Summary,
		Detail:   in.Detail,
		Tool:     in.Tool,
		Task:     targetTask,
		Role:     s.profile.Name,
		Source:   "mcp",
		At:       s.now().UTC(),
	})
	if err != nil {
		var verr *frictionValidationError
		if errors.As(err, &verr) {
			return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": verr.Field}, "%s", verr.Message)
		}
		return nil, nil, qmpErr(qmpUnavailable, nil, "could not persist friction record")
	}

	red := newRedactionTracker(WorkProjectionAgent)
	rec.Summary = red.scrubText(rec.Summary)
	rec.Detail = red.scrubText(rec.Detail)
	rec.Tool = red.scrubText(rec.Tool)
	if redacted {
		red.add("secrets")
	}
	return mcpFrictionResult{
		V:          qmpVersion,
		Kind:       "friction",
		Record:     rec,
		Redactions: red.list(),
	}, nil, nil
}

// ---------------------------------------------------------------------------
// Stage T4-Write Shared Identity, Scoping, and Redaction Helpers

func (s *mcpServer) coordinatorActorName() string {
	if !s.cfg.isOperator(coordinatorExecActor) {
		return coordinatorExecActor
	}
	return qmpKindCoordinator
}

func (s *mcpServer) workCaller() WorkCaller {
	switch s.profile.Kind {
	case mcpProfileKindDesk:
		return WorkCaller{
			PrincipalID: s.profile.PrincipalID,
			ActorKind:   qmpKindDesk,
			ActorName:   qmpKindDesk,
			Role:        mcpProfileDesk,
		}
	case mcpProfileKindCoordinator:
		return WorkCaller{
			PrincipalID: s.profile.PrincipalID,
			ActorKind:   qmpKindCoordinator,
			ActorName:   s.coordinatorActorName(),
			Role:        mcpProfileCoordinator,
		}
	default:
		return WorkCaller{
			PrincipalID: s.profile.PrincipalID,
			ActorKind:   qmpKindWorker,
			ActorName:   qmpKindWorker,
			TaskScope:   s.profile.TaskScope,
			Role:        s.profile.Name,
		}
	}
}

func (s *mcpServer) workWriteOptions(ctx context.Context) WorkWriteOptions {
	return WorkWriteOptions{
		StateDir:            s.stateDir,
		Now:                 s.nowFn,
		InstallationLineage: s.installationLineage,
		Caller:              s.workCaller(),
		Authorize: func(WorkCaller, string, string) error {
			if err := s.recheckCallAuthorization(ctx); err != nil {
				return err
			}
			return nil
		},
	}
}

func (s *mcpServer) mcpActor() qmpActor {
	layer := strings.TrimSpace(s.getenv(layerEnv))
	if layer == "" {
		layer = strings.TrimSpace(s.getenv(layerEnvLegacy))
	}
	att := qmpAttestation{
		Level:   qmpAttestAgent,
		Via:     qmpViaMCP,
		Layer:   layer,
		Harness: qmpHarnessVars(s.getenv),
		Pane:    strings.TrimSpace(s.getenv("HERDR_PANE_ID")),
		Role:    s.profile.Name,
	}
	switch s.profile.Kind {
	case mcpProfileKindCoordinator:
		return qmpActor{Kind: qmpKindCoordinator, Name: s.coordinatorActorName(), Attestation: att}
	case mcpProfileKindDesk:
		att.Relayed = true
		return qmpActor{Kind: qmpKindDesk, Name: qmpKindDesk, Attestation: att}
	default:
		return qmpActor{Kind: qmpKindWorker, Task: s.profile.TaskScope, Attestation: att}
	}
}

func (s *mcpServer) checkWriteStateDir() (string, error) {
	live := filepath.Clean(stateDir())
	if s.stateDir == "" {
		return live, nil
	}
	want := filepath.Clean(s.stateDir)
	if want != live {
		return "", qmpErr(qmpUnavailable, map[string]any{"reason": "state_dir_mismatch"},
			"write state directory must match active QUARTERMASTER_STATE_DIR")
	}
	return live, nil
}

// scopedMCPKey derives a principal-, lineage-, family-, and case-scoped 64-char
// internal key matching qmpKeyRE so distinct MCP principals, CLI callers, and
// case-variant keys never collide or leak foreign IDs in native qmpIdempotent
// stores.
func (s *mcpServer) scopedMCPKey(stateRoot, family, clientKey string) (string, error) {
	if clientKey == "" {
		return "", nil
	}
	lineage := s.installationLineage
	if lineage == "" {
		if _, pg, err := openWorkRuntimePG(stateRoot); err != nil {
			return "", qmpErr(qmpUnavailable, map[string]any{"reason": "store_unavailable"}, "postgres run store unavailable")
		} else if !pg {
			if err := ensurePrivateDir(stateRoot); err != nil {
				return "", qmpErr(qmpUnavailable, map[string]any{"reason": "state_dir_unwritable"}, "state directory could not be prepared")
			}
		}
		var err error
		lineage, err = WorkInstallationLineage(stateRoot)
		if err != nil {
			return "", err
		}
	}
	h := WorkScopedKeyHash(lineage, s.profile.PrincipalID, family, clientKey)
	return "mk-" + h[:61], nil
}

func sanitizeMCPKeyConflict(op, clientKey string, err error) error {
	if qe, ok := asQMPError(err); ok && qe.Code == qmpKeyConflict {
		return qmpErr(qmpKeyConflict,
			map[string]any{"op": op, "key": clientKey},
			"idempotency key %q is already bound to a different %s payload; mint a new key", clientKey, op)
	}
	return err
}

// inspectRunCreator strictly reads only a run's immutable spec.json or job.json
// using checkStrictRunDir + readRegularFileStrict (refusing symlinks, special
// files, and oversized specs without creating files or reading events.jsonl),
// returning (creator, exists, err).
func inspectRunCreator(stateRoot string, ref WorkRunRef) (string, bool, error) {
	if rt, pg, err := openWorkRuntimePG(stateRoot); err != nil {
		return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": "store_unavailable"}, "postgres run store unavailable")
	} else if pg {
		switch ref.Store {
		case WorkRunStoreDelegations:
			spec, found, rerr := rt.readDelegationSpec(context.Background(), ref.NativeID)
			if rerr != nil {
				return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "run specification could not be read")
			}
			if !found {
				return "", false, nil
			}
			if spec.Version != delegationSchemaVersion || spec.ID != ref.NativeID {
				return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "run specification is corrupt")
			}
			return strings.TrimSpace(spec.CreatedBy), true, nil
		case WorkRunStoreJobs:
			spec, found, rerr := rt.readJobSpec(context.Background(), ref.NativeID)
			if rerr != nil {
				return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "run specification could not be read")
			}
			if !found {
				return "", false, nil
			}
			if spec.Version != jobSchemaVersion || spec.ID != ref.NativeID {
				return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "run specification is corrupt")
			}
			if digest, derr := spec.digest(); derr != nil || digest != ref.NativeID {
				return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "run specification digest mismatch")
			}
			return strings.TrimSpace(spec.Request.By), true, nil
		default:
			return "", false, nil
		}
	}
	var storeDir, runDir, specPath, relFile string
	switch ref.Store {
	case WorkRunStoreDelegations:
		storeDir = filepath.Join(stateRoot, "delegations")
		runDir = filepath.Join(storeDir, ref.NativeID)
		specPath = filepath.Join(runDir, "spec.json")
		relFile = filepath.Join(ref.NativeID, "spec.json")
	case WorkRunStoreJobs:
		storeDir = filepath.Join(stateRoot, "jobs")
		runDir = filepath.Join(storeDir, ref.NativeID)
		specPath = filepath.Join(runDir, "job.json")
		relFile = filepath.Join(ref.NativeID, "job.json")
	default:
		return "", false, nil
	}

	storeExists, err := checkStrictRunDir(storeDir, ref.Store, ref.CanonicalID, ref.NativeID)
	if err != nil {
		return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "run store directory is corrupt or non-directory")
	}
	if !storeExists {
		return "", false, nil
	}
	dirExists, err := checkStrictRunDir(runDir, ref.Store, ref.CanonicalID, ref.NativeID)
	if err != nil {
		return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "run directory is corrupt or non-directory")
	}
	if !dirExists {
		return "", false, nil
	}
	b, specExists, err := readRegularFileStrict(specPath, workRunMaxSpecBytes, ref.Store, ref.CanonicalID, ref.NativeID, relFile)
	if err != nil {
		return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "run specification could not be read")
	}
	if !specExists {
		return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "run specification is missing")
	}

	switch ref.Store {
	case WorkRunStoreDelegations:
		var spec DelegationSpec
		if json.Unmarshal(b, &spec) != nil || spec.Version != delegationSchemaVersion || spec.ID != ref.NativeID {
			return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "run specification is corrupt")
		}
		return strings.TrimSpace(spec.CreatedBy), true, nil
	case WorkRunStoreJobs:
		var spec JobSpec
		if json.Unmarshal(b, &spec) != nil || spec.Version != jobSchemaVersion || spec.ID != ref.NativeID {
			return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "run specification is corrupt")
		}
		if digest, derr := spec.digest(); derr != nil || digest != ref.NativeID {
			return "", false, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "run specification digest mismatch")
		}
		return strings.TrimSpace(spec.Request.By), true, nil
	default:
		return "", false, nil
	}
}

func isMCPOperatorCreator(cfg Config, creator string) bool {
	creator = strings.TrimSpace(creator)
	if creator == "" {
		return false
	}
	if cfg.isOperator(creator) {
		return true
	}
	for _, op := range []string{defaultOperatorName, "operator", legacyOperatorAlias, cfg.operatorName(), strings.TrimSpace(cfg.Operator)} {
		if op != "" && strings.EqualFold(creator, op) {
			return true
		}
	}
	return false
}

func validateNoNullArrayElements(raw json.RawMessage, field string) *mcpRPCError {
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return &mcpRPCError{Code: mcpErrInvalidParams, Message: fmt.Sprintf("%s must be an array", field)}
	}
	for i, el := range elems {
		if bytes.Equal(bytes.TrimSpace(el), []byte("null")) {
			return &mcpRPCError{
				Code:    mcpErrInvalidParams,
				Message: fmt.Sprintf("parameter %q must not contain null", fmt.Sprintf("%s[%d]", field, i)),
				Data:    map[string]any{"field": fmt.Sprintf("%s[%d]", field, i)},
			}
		}
	}
	return nil
}

func validateExactNestedObject(raw json.RawMessage, allowed map[string]bool, prefix string, allowBy bool) *mcpRPCError {
	if !isJSONObjectRaw(raw) {
		return &mcpRPCError{Code: mcpErrInvalidParams, Message: fmt.Sprintf("%s must be a JSON object", prefix)}
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return &mcpRPCError{Code: mcpErrInvalidParams, Message: fmt.Sprintf("%s must be a JSON object", prefix)}
	}
	for _, k := range sortedMapKeys(m) {
		lower := strings.ToLower(k)
		if mcpSpoofedPrivilegeFields[lower] && !(allowBy && k == "by") {
			reason := "actor_is_channel_derived"
			switch lower {
			case "scope", "class_override", "nonce", "model", "profile":
				reason = "forbidden_privilege_field"
			}
			return &mcpRPCError{
				Code:    mcpErrInvalidParams,
				Message: fmt.Sprintf("%q is derived from launcher environment and cannot be supplied by caller", prefix+"."+k),
				Data:    map[string]any{"field": prefix + "." + k, "reason": reason},
			}
		}
		if mcpForbiddenArgvFields[lower] {
			return &mcpRPCError{
				Code:    mcpErrInvalidParams,
				Message: fmt.Sprintf("%q is forbidden; arbitrary shell/argv execution is not permitted on MCP", prefix+"."+k),
				Data:    map[string]any{"field": prefix + "." + k, "reason": "arbitrary_argv_forbidden"},
			}
		}
		if !allowed[k] {
			return &mcpRPCError{
				Code:    mcpErrInvalidParams,
				Message: fmt.Sprintf("unknown field %q", prefix+"."+k),
				Data:    map[string]any{"field": prefix + "." + k, "reason": "unknown_field"},
			}
		}
		if bytes.Equal(bytes.TrimSpace(m[k]), []byte("null")) {
			return &mcpRPCError{
				Code:    mcpErrInvalidParams,
				Message: fmt.Sprintf("parameter %q must not be null", prefix+"."+k),
				Data:    map[string]any{"field": prefix + "." + k},
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 11. qm_run_submit (desk profile only; L1 bounded goal + single-target STATUS)

func (s *mcpServer) toolRunSubmit(ctx context.Context, raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	if s.profile.Kind != mcpProfileKindDesk {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "Unknown tool: qm_run_submit"}, nil
	}
	var in struct {
		V              *int   `json:"v"`
		IdempotencyKey string `json:"idempotency_key"`
		CorrelationTag string `json:"correlation_tag"`
		Kind           string `json:"kind"`
		Goal           string `json:"goal"`
		Task           string `json:"bead"` // compat: phase B (#434)
		Verb           string `json:"verb"`
		Target         string `json:"target"`
		Why            string `json:"why"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys["kind"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"kind\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	kind := strings.TrimSpace(in.Kind)
	switch kind {
	case WorkRunKindGoal:
		for _, f := range []string{"verb", "target", "why"} {
			if _, ok := keys[f]; ok {
				return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": f, "reason": "unknown_field"},
					"field %q is not permitted for kind=goal", f)
			}
		}
	case WorkRunKindVerb:
		// Surface canonical answer_forbidden / arbitrary_argv_forbidden before
		// cross-kind field errors, matching L1 DecodeWorkSubmitRequestJSON.
		if err := checkForbiddenVerbSyntax(in.Verb); err != nil {
			return nil, nil, err
		}
		for _, f := range []string{"goal", compatTaskKey} {
			if _, ok := keys[f]; ok {
				return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": f, "reason": "unknown_field"},
					"field %q is not permitted for kind=verb", f)
			}
		}
	}

	req := WorkSubmitRequest{
		V:              qmpVersion,
		Op:             WorkOpRunSubmit,
		IdempotencyKey: in.IdempotencyKey,
		CorrelationTag: in.CorrelationTag,
		Kind:           kind,
		Goal:           in.Goal,
		Task:           in.Task,
		Verb:           in.Verb,
		Target:         in.Target,
		Why:            in.Why,
	}
	env, err := SubmitWorkRun(req, s.workWriteOptions(ctx))
	if err != nil {
		return nil, nil, err
	}
	return env, nil, nil
}

// ---------------------------------------------------------------------------
// 12. qm_run_cancel (desk [own runs only] and coordinator [non-operator runs];
// canonical run_id only; pre-admission queued-only cancel via L1)

func (s *mcpServer) toolRunCancel(ctx context.Context, raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	if s.profile.Kind != mcpProfileKindDesk && s.profile.Kind != mcpProfileKindCoordinator {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "Unknown tool: qm_run_cancel"}, nil
	}
	var in struct {
		V              *int   `json:"v"`
		IdempotencyKey string `json:"idempotency_key"`
		CorrelationTag string `json:"correlation_tag"`
		TargetKind     string `json:"target_kind"`
		RunID          string `json:"run_id"`
		TargetID       string `json:"target_id"`
		Reason         string `json:"reason"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	_, hasRunID := keys["run_id"]
	_, hasTargetID := keys["target_id"]
	if !hasRunID && !hasTargetID {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"run_id\" (or \"target_id\")"}, nil
	}
	if hasRunID && hasTargetID {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "provide either \"run_id\" or \"target_id\", not both"}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	if _, err := validateWorkClientKey("correlation_tag", in.CorrelationTag, false); err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(in.IdempotencyKey) != "" {
		if _, err := validateWorkClientKey("idempotency_key", in.IdempotencyKey, true); err != nil {
			return nil, nil, err
		}
	}

	targetKind := WorkCancelTargetRun
	if _, hasKind := keys["target_kind"]; hasKind {
		targetKind = strings.TrimSpace(in.TargetKind)
	}
	if err := validateCancelTargetKind(targetKind); err != nil {
		return nil, nil, err
	}

	rawID := in.RunID
	if hasTargetID {
		rawID = in.TargetID
	}
	// Canonical run_id ONLY on MCP (bare legacy dlg-* / 64-hex and short prefixes refused).
	ref, err := ParseCanonicalRunID(rawID)
	if err != nil {
		return nil, nil, err
	}
	if ref.Store == WorkRunStoreAuthoritative {
		return nil, nil, qmpErr(qmpUnsupportedAuthority,
			map[string]any{"run_id": ref.CanonicalID, "required_authority": "authoritative_v2"},
			"authoritative run store is not enabled on this build")
	}
	if _, err := validateWorkClientKey("idempotency_key", in.IdempotencyKey, true); err != nil {
		return nil, nil, err
	}
	if _, err := qmpText("reason", strings.TrimSpace(in.Reason), delegationMaxTextRunes); err != nil {
		return nil, nil, err
	}

	stateRoot, err := s.checkWriteStateDir()
	if err != nil {
		return nil, nil, err
	}
	creator, exists, err := inspectRunCreator(stateRoot, ref)
	if err != nil {
		return nil, nil, err
	}
	if exists {
		switch s.profile.Kind {
		case mcpProfileKindDesk:
			if creator != qmpKindDesk {
				s.journalScopeDenied("", "qm_run_cancel", "non-desk run cancel refused")
				return nil, nil, qmpErr(qmpNotAuthorized, map[string]any{"reason": "not_run_owner"},
					"desk profile may only cancel its own runs")
			}
		case mcpProfileKindCoordinator:
			if isMCPOperatorCreator(s.cfg, creator) {
				s.journalScopeDenied("", "qm_run_cancel", "operator run cancel refused")
				return nil, nil, qmpErr(qmpNotAuthorized, map[string]any{"reason": "operator_run_protected"},
					"coordinator profile cannot cancel operator-created runs")
			}
		}
	}

	env, err := CancelWorkRun(WorkCancelRequest{
		V:              qmpVersion,
		Op:             WorkOpRunCancel,
		IdempotencyKey: in.IdempotencyKey,
		CorrelationTag: in.CorrelationTag,
		TargetKind:     WorkCancelTargetRun,
		TargetID:       ref.CanonicalID,
		Reason:         in.Reason,
	}, s.workWriteOptions(ctx))
	if err != nil {
		return nil, nil, err
	}
	return env, nil, nil
}

// ---------------------------------------------------------------------------
// 13. qm_run_reply (coordinator profile only; canonical run-g-* only)

type mcpRunReplyEnvelope struct {
	V              int              `json:"v"`
	Kind           string           `json:"kind"`
	AuthorityGrade string           `json:"authority_grade"`
	RunID          string           `json:"run_id"`
	State          string           `json:"state"`
	Terminal       bool             `json:"terminal"`
	Deduped        bool             `json:"deduped"`
	DeskEvent      string           `json:"desk_event,omitempty"`
	WokeDesk       bool             `json:"woke_desk,omitempty"`
	Run            *WorkRunEnvelope `json:"run"`
	Redactions     []string         `json:"redactions"`
}

var (
	mcpRunResultAllowedKeys = map[string]bool{
		"outcome":         true,
		"summary":         true,
		compatTasksKey:    true,
		"changes":         true,
		"artifacts":       true,
		"open_decisions":  true,
		"nothing_changed": true,
		"next":            true,
		"error":           true,
		"verified":        true,
	}
	mcpRunChangeAllowedKeys = map[string]bool{
		"kind":   true,
		"url":    true,
		"state":  true,
		"head":   true,
		"source": true,
	}
	mcpRunArtifactAllowedKeys = map[string]bool{
		"path":   true,
		"sha256": true,
	}
	mcpRunVerificationAllowedKeys = map[string]bool{
		"field": true,
		"by":    true,
		"at":    true,
	}
)

func validateMCPRunResultRaw(raw json.RawMessage) *mcpRPCError {
	if rpcErr := validateExactNestedObject(raw, mcpRunResultAllowedKeys, "result", false); rpcErr != nil {
		return rpcErr
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return &mcpRPCError{Code: mcpErrInvalidParams, Message: "result must be a JSON object"}
	}
	checkArrayObjs := func(field string, allowed map[string]bool, allowBy bool) *mcpRPCError {
		arrRaw, ok := fields[field]
		if !ok {
			return nil
		}
		var elems []json.RawMessage
		if err := json.Unmarshal(arrRaw, &elems); err != nil {
			return &mcpRPCError{Code: mcpErrInvalidParams, Message: fmt.Sprintf("result.%s must be an array", field)}
		}
		for i, elem := range elems {
			if rpcErr := validateExactNestedObject(elem, allowed, fmt.Sprintf("result.%s[%d]", field, i), allowBy); rpcErr != nil {
				return rpcErr
			}
		}
		return nil
	}
	for _, strArrField := range []string{compatTasksKey, "open_decisions", "next"} {
		if arrRaw, ok := fields[strArrField]; ok {
			if rpcErr := validateNoNullArrayElements(arrRaw, "result."+strArrField); rpcErr != nil {
				return rpcErr
			}
		}
	}
	if rpcErr := checkArrayObjs("changes", mcpRunChangeAllowedKeys, false); rpcErr != nil {
		return rpcErr
	}
	if rpcErr := checkArrayObjs("artifacts", mcpRunArtifactAllowedKeys, false); rpcErr != nil {
		return rpcErr
	}
	if rpcErr := checkArrayObjs("verified", mcpRunVerificationAllowedKeys, true); rpcErr != nil {
		return rpcErr
	}
	return nil
}

func (s *mcpServer) toolRunReply(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	if s.profile.Kind != mcpProfileKindCoordinator {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "Unknown tool: qm_run_reply"}, nil
	}
	var in struct {
		V       *int            `json:"v"`
		RunID   string          `json:"run_id"`
		Status  string          `json:"status"`
		Summary string          `json:"summary"`
		Tasks   []string        `json:"beads"` // compat: phase B (#434)
		Error   string          `json:"error"`
		Result  json.RawMessage `json:"result"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys["run_id"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"run_id\""}, nil
	}
	_, hasStatus := keys["status"]
	_, hasResult := keys["result"]
	if !hasStatus && !hasResult {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "provide \"status\" or \"result\""}, nil
	}
	if hasResult {
		if rpcErr := validateMCPRunResultRaw(in.Result); rpcErr != nil {
			return nil, rpcErr, nil
		}
	}
	if tasksRaw, hasTasks := keys[compatTasksKey]; hasTasks {
		if rpcErr := validateNoNullArrayElements(tasksRaw, compatTasksKey); rpcErr != nil {
			return nil, rpcErr, nil
		}
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	ref, err := ParseCanonicalRunID(in.RunID)
	if err != nil {
		return nil, nil, err
	}
	if ref.Store == WorkRunStoreAuthoritative {
		return nil, nil, qmpErr(qmpUnsupportedAuthority,
			map[string]any{"run_id": ref.CanonicalID, "required_authority": "authoritative_v2"},
			"authoritative run store is not enabled on this build")
	}
	if ref.Store != WorkRunStoreDelegations {
		return nil, nil, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "run_id", "reason": "goal_run_required"},
			"qm_run_reply applies to goal runs (run-g-*) only")
	}

	if _, err := s.checkWriteStateDir(); err != nil {
		return nil, nil, err
	}

	// Strictly verify existence and non-corrupt store state before any write.
	if _, err := GetRunCanonical(ref.CanonicalID, s.workRunOptions()); err != nil {
		return nil, nil, err
	}
	cur, err := GetDelegation(ref.NativeID)
	if err != nil {
		return nil, nil, mapDelegationWriteError(ref.CanonicalID, Delegation{}, err)
	}

	st := strings.ToLower(strings.TrimSpace(in.Status))
	actor := s.coordinatorActorName()
	now := s.now()

	if st == "canceled" || st == "cancelled" {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "status", "redirect_operation": "run.cancel"},
			"use qm_run_cancel to cancel a queued run")
	}
	if st == "failed" {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "status", "allowed": []string{DelegationParked, DelegationDone, DelegationBlocked, DelegationNeedsTJ}},
			"reply status failed is not valid; use blocked or needs_tj")
	}

	var (
		d  Delegation
		ev *DeskEvent
	)
	if hasResult {
		for _, f := range []string{"summary", compatTasksKey, "error"} {
			if _, ok := keys[f]; ok {
				return nil, nil, rejectReply(cur, runResultInvalid(f, "%s goes inside result, not beside it", f), st, actor, false)
			}
		}
		if st != "" && !delegationTerminal(st) {
			return nil, nil, rejectReply(cur, qmpErr(qmpInvalidRequest,
				map[string]any{"field": "status", "allowed": []string{DelegationDone, DelegationBlocked, DelegationNeedsTJ}},
				"result is for done, blocked, or needs_tj, not %q", st), st, actor, false)
		}
		var res RunResult
		if rpcErr := decodeClosedArgs(in.Result, &res); rpcErr != nil {
			return nil, rpcErr, nil
		}
		if st != "" && strings.ToLower(strings.TrimSpace(res.Outcome)) != st {
			return nil, nil, rejectReply(cur, qmpErr(qmpInvalidRequest,
				map[string]any{"field": "outcome", "status": st},
				"status %s differs from result.outcome %s", st, runQuote(res.Outcome)), st, actor, false)
		}
		res, err = normalizeRunResult(res)
		if err != nil {
			return nil, nil, rejectReply(cur, err, st, actor, false)
		}
		for i, ch := range res.Changes {
			if err := validateMCPSafeEvidenceURL(fmt.Sprintf("result.changes[%d].url", i), ch.URL); err != nil {
				return nil, nil, rejectReply(cur, err, st, actor, false)
			}
		}
		if err := checkRunResultFloors(res); err != nil {
			return nil, nil, rejectReply(cur, err, st, actor, false)
		}
		d, err = ReplyDelegation(ref.NativeID, DelegationReply{State: res.Outcome, Result: &res, By: actor}, now, deskReplyHook(now, &ev))
		if err != nil {
			return nil, nil, mapDelegationWriteError(ref.CanonicalID, d, err)
		}
	} else {
		switch st {
		case DelegationParked:
			for _, f := range []string{compatTasksKey, "error"} {
				if _, ok := keys[f]; ok {
					return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": f},
						"%s is not used with status=parked", f)
				}
			}
			if strings.TrimSpace(in.Summary) == "" {
				return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "summary"},
					"a parked reply requires a non-empty summary")
			}
			d, err = TransitionDelegation(ref.NativeID, DelegationParked, in.Summary, actor, now)
			if err != nil {
				return nil, nil, mapDelegationWriteError(ref.CanonicalID, d, err)
			}
		case DelegationDone, DelegationBlocked, DelegationNeedsTJ:
			norm, nerr := normalizeRunResult(RunResult{Outcome: st, Summary: in.Summary, Tasks: in.Tasks, Error: in.Error})
			if nerr != nil {
				return nil, nil, rejectReply(cur, nerr, st, actor, false)
			}
			if floors := checkRunResultFloors(norm); floors != nil {
				return nil, nil, rejectReply(cur, floors, st, actor, false)
			}
			d, err = ReplyDelegation(ref.NativeID, DelegationReply{State: norm.Outcome, Summary: norm.Summary, Tasks: norm.Tasks, Error: norm.Error, By: actor}, now, deskReplyHook(now, &ev))
			if err != nil {
				return nil, nil, mapDelegationWriteError(ref.CanonicalID, d, err)
			}
		default:
			return nil, nil, qmpErr(qmpInvalidRequest,
				map[string]any{"field": "status", "allowed": []string{DelegationParked, DelegationDone, DelegationBlocked, DelegationNeedsTJ}},
				"unknown reply status %q (want parked, done, blocked, or needs_tj)", in.Status)
		}
	}

	woke := false
	deskEventKind := ""
	if ev != nil {
		deskEventKind = string(ev.Kind)
		if s.wakeDesk != nil && s.cfg.Delegated() {
			woke = s.wakeDesk(ev.At)
		}
	}

	runEnv, err := GetRunCanonical(ref.CanonicalID, s.workRunOptions())
	if err != nil {
		return nil, nil, err
	}
	return mcpRunReplyEnvelope{
		V:              qmpVersion,
		Kind:           "run_reply",
		AuthorityGrade: WorkAuthorityLocalStore,
		RunID:          ref.CanonicalID,
		State:          d.State,
		Terminal:       d.Terminal,
		Deduped:        d.Deduped,
		DeskEvent:      deskEventKind,
		WokeDesk:       woke,
		Run:            &runEnv,
		Redactions:     runEnv.Redactions,
	}, nil, nil
}

func mapDelegationWriteError(runID string, d Delegation, err error) error {
	if qe, ok := asQMPError(err); ok {
		return qe
	}
	if errors.Is(err, errDelegationNotFound) || errors.Is(err, fs.ErrNotExist) {
		return qmpErr(qmpNotFound, nil, "run %s not found", runID)
	}
	if errors.Is(err, errDelegationTerminal) {
		details := map[string]any{"run_id": runID}
		if d.State != "" {
			details["current_state"] = d.State
			details["canceled"] = d.Canceled
		}
		return qmpErr(qmpInvalidTransition, details, "%s", err.Error())
	}
	if errors.Is(err, errDelegation) {
		return qmpErr(qmpInvalidRequest, nil, "%s", err.Error())
	}
	return qmpErr(qmpUnavailable, nil, "run reply failed")
}

// ---------------------------------------------------------------------------
// 14. qm_tell (typed relay message via sendMessage; a worker may tell a
// related task's worker, the coordinator may tell anyone)

type mcpTellEnvelope struct {
	V              int           `json:"v"`
	Kind           string        `json:"kind"`
	AuthorityGrade string        `json:"authority_grade"`
	Status         string        `json:"status"`
	Deduped        bool          `json:"deduped"`
	Message        messageRecord `json:"message"`
	Redactions     []string      `json:"redactions"`
}

func (s *mcpServer) toolTell(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	if s.profile.Kind != mcpProfileKindCoordinator && s.profile.Kind != mcpProfileKindWorker {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "Unknown tool: qm_tell"}, nil
	}
	var in struct {
		V               *int   `json:"v"`
		Task            string `json:"bead"` // compat: phase B (#434)
		Text            string `json:"text"`
		Urgency         string `json:"urgency"`
		NotAfter        string `json:"not_after"`
		FactsValidUntil string `json:"facts_valid_until"`
		IdempotencyKey  string `json:"idempotency_key"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys[compatTaskKey]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"task\""}, nil
	}
	if _, ok := keys["text"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"text\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	task := strings.TrimSpace(in.Task)
	if err := checkCoordTask(taskKey, task); err != nil {
		return nil, nil, err
	}
	worker := s.profile.Kind == mcpProfileKindWorker
	if worker {
		// A worker tells its own plan, not the fleet. The relation comes
		// from the two tasks alone (relationBetween), so this needs no
		// fleet listing and can't be widened by anything in the text.
		own, oerr := s.taskShow(s.profile.TaskScope)
		target, terr := s.taskShow(task)
		if oerr != nil || terr != nil {
			return nil, nil, qmpErr(qmpNotFound, nil, "task not found")
		}
		if relationBetween(own, target) == "" {
			s.journalScopeDenied(s.profile.TaskScope, "qm_tell", "tell to an unrelated task refused")
			return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": taskKey},
				"a worker may tell only its parent, a sibling, or a task it depends on or that depends on it; %s is none of those for %s. Note the finding on your own task with a FINDING: or INTERFACE: line, or ask the coordinator", task, s.profile.TaskScope)
		}
		if strings.TrimSpace(in.NotAfter) == "" {
			// A deadline is what makes the message wait outside the agent
			// instead of being refused by a busy pane, so a worker's tell
			// always carries one. Truncated, so a retry under the same
			// idempotency key resolves to the same request.
			in.NotAfter = s.now().UTC().Add(4 * time.Hour).Truncate(15 * time.Minute).Format(time.RFC3339)
		}
	}
	if _, err := qmpText("text", in.Text, messageMaxTextRunes); err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(in.Text) == "" {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "text"}, "nothing to tell")
	}
	urgency := strings.TrimSpace(in.Urgency)
	if urgency != "" && urgency != messageNextTurn && urgency != messageInterrupt {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "urgency", "allowed": []string{messageNextTurn, messageInterrupt}},
			"urgency %q: want %s or %s", in.Urgency, messageNextTurn, messageInterrupt)
	}
	if strings.TrimSpace(in.NotAfter) != "" {
		t, err := qmpParseTime("not_after", in.NotAfter)
		if err != nil {
			return nil, nil, err
		}
		if !s.now().Before(t) {
			return nil, nil, qmpErr(qmpMessageExpired, map[string]any{"not_after": t, "now": s.now()},
				"not_after %s has already passed; nothing was sent", t.Format(time.RFC3339))
		}
	}
	if strings.TrimSpace(in.FactsValidUntil) != "" {
		if _, err := qmpParseTime("facts_valid_until", in.FactsValidUntil); err != nil {
			return nil, nil, err
		}
	}

	var clientKey string
	if _, hasKey := keys["idempotency_key"]; hasKey {
		var err error
		clientKey, err = validateWorkClientKey("idempotency_key", in.IdempotencyKey, true)
		if err != nil {
			return nil, nil, err
		}
	}

	stateRoot, err := s.checkWriteStateDir()
	if err != nil {
		return nil, nil, err
	}
	internalKey, err := s.scopedMCPKey(stateRoot, qmpFamilyMessage, clientKey)
	if err != nil {
		return nil, nil, err
	}

	by := s.coordinatorActorName()
	kind := ""
	if worker {
		by, kind = qmpKindWorker, messageKindWorkerTell
	}
	from := s.mcpActor()
	res, err := sendMessage(s.messageEnv, messageSendOpts{
		Task:            task,
		Text:            in.Text,
		NotAfter:        in.NotAfter,
		FactsValidUntil: in.FactsValidUntil,
		Urgency:         urgency,
		Key:             internalKey,
		By:              by,
		Kind:            kind,
		From:            &from,
	})
	if err != nil {
		return nil, nil, mapTellWriteError(clientKey, err)
	}

	red := newRedactionTracker(WorkProjectionAgent)
	msg := scrubMessageRecord(res.Message, clientKey, red)
	return mcpTellEnvelope{
		V:              qmpVersion,
		Kind:           "message",
		AuthorityGrade: WorkAuthorityLocalStore,
		Status:         res.Status,
		Deduped:        res.Deduped,
		Message:        msg,
		Redactions:     red.list(),
	}, nil, nil
}

func mapTellWriteError(clientKey string, err error) error {
	err = sanitizeMCPKeyConflict("message.send", clientKey, err)
	if qe, ok := asQMPError(err); ok {
		return qe
	}
	if errors.Is(err, errTaskNotFound) || errors.Is(err, fs.ErrNotExist) {
		return qmpErr(qmpNotFound, nil, "task not found")
	}
	msg := err.Error()
	if strings.Contains(msg, "tell it once it is idle") {
		return qmpErr(qmpWorkerWorking, nil, "worker is currently working; pass not_after to hold until idle")
	}
	return qmpErr(qmpUnavailable, nil, "message delivery unavailable")
}

func scrubMessageRecord(m messageRecord, clientKey string, red *redactionTracker) messageRecord {
	m.Key = clientKey
	m.Text = red.scrubText(m.Text)
	m.Reason = red.scrubText(m.Reason)
	m.Degraded = red.scrubText(m.Degraded)
	m.Default = red.scrubText(m.Default)
	m.Location = red.scrubText(m.Location)
	m.Counter = red.scrubText(m.Counter)
	m.CounterReason = red.scrubText(m.CounterReason)
	m.Final = red.scrubText(m.Final)
	m.FinalReason = red.scrubText(m.FinalReason)
	m.Agreement = red.scrubText(m.Agreement)
	m.Evidence = red.scrubText(m.Evidence)
	m.KeepReason = red.scrubText(m.KeepReason)
	m.Proven = red.scrubText(m.Proven)
	m.Unproven = red.scrubText(m.Unproven)
	m.Stopped = red.scrubText(m.Stopped)
	if m.From != nil {
		cp := *m.From
		if cp.Kind == qmpKindOperator {
			cp.Name = ""
		}
		m.From = &cp
	}
	if m.CanceledBy != nil {
		cp := *m.CanceledBy
		if cp.Kind == qmpKindOperator {
			cp.Name = ""
		}
		m.CanceledBy = &cp
	}
	return m
}

// ---------------------------------------------------------------------------
// 15. qm_signal_emit (mutating workers own-task only; coordinator fleet)

type mcpSignalEmitEnvelope struct {
	V          int          `json:"v"`
	Kind       string       `json:"kind"`
	Signal     string       `json:"signal"`
	Deduped    bool         `json:"deduped"`
	Record     signalRecord `json:"record"`
	Redactions []string     `json:"redactions"`
}

func (s *mcpServer) toolSignalEmit(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V              *int     `json:"v"`
		Task           string   `json:"bead"` // compat: phase B (#434)
		Name           string   `json:"name"`
		Value          string   `json:"value"`
		Evidence       []string `json:"evidence"`
		Note           string   `json:"note"`
		IdempotencyKey string   `json:"idempotency_key"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys["name"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"name\""}, nil
	}
	if _, ok := keys["value"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"value\""}, nil
	}
	if s.profile.TaskScope == "" {
		if _, ok := keys[compatTaskKey]; !ok {
			return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"task\""}, nil
		}
	}
	if evRaw, hasEv := keys["evidence"]; hasEv {
		if rpcErr := validateNoNullArrayElements(evRaw, "evidence"); rpcErr != nil {
			return nil, rpcErr, nil
		}
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	targetTask := strings.TrimSpace(in.Task)
	if targetTask == "" {
		targetTask = s.profile.TaskScope
	}
	if err := checkCoordTask(taskKey, targetTask); err != nil {
		return nil, nil, err
	}
	if s.profile.TaskScope != "" && targetTask != s.profile.TaskScope {
		s.journalScopeDenied(s.profile.TaskScope, "qm_signal_emit", "cross-task signal emit refused")
		return nil, nil, qmpErr(qmpNotAuthorized, nil, "worker may only emit signals for its own assigned task")
	}

	name := strings.TrimSpace(in.Name)
	value := strings.TrimSpace(in.Value)
	if err := checkSignalWord("name", name); err != nil {
		return nil, nil, err
	}
	if err := checkSignalWord("value", value); err != nil {
		return nil, nil, err
	}
	if len(in.Evidence) > signalEvidenceMax {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "evidence", "max": signalEvidenceMax},
			"at most %d evidence items", signalEvidenceMax)
	}
	var evs []signalEvidence
	for _, rawEv := range in.Evidence {
		ev, err := parseSignalEvidence(rawEv)
		if err != nil {
			return nil, nil, err
		}
		if ev.URL != "" {
			if err := validateMCPSafeEvidenceURL("evidence", ev.URL); err != nil {
				return nil, nil, err
			}
		}
		evs = append(evs, ev)
	}
	if _, err := qmpText("note", strings.TrimSpace(in.Note), signalNoteMax); err != nil {
		return nil, nil, err
	}

	var clientKey string
	if _, hasKey := keys["idempotency_key"]; hasKey {
		var err error
		clientKey, err = validateWorkClientKey("idempotency_key", in.IdempotencyKey, true)
		if err != nil {
			return nil, nil, err
		}
	}

	stateRoot, err := s.checkWriteStateDir()
	if err != nil {
		return nil, nil, err
	}
	internalKey, err := s.scopedMCPKey(stateRoot, qmpFamilySignal, clientKey)
	if err != nil {
		return nil, nil, err
	}

	by := s.mcpActor()
	req := signalEmitRequest{
		V:        qmpVersion,
		Task:     targetTask,
		Name:     name,
		Value:    value,
		Source:   signalAsserted,
		Evidence: evs,
		Note:     in.Note,
		Key:      internalKey,
	}
	rec, deduped, err := emitSignal(req, &by, s.now())
	if err != nil {
		return nil, nil, sanitizeMCPKeyConflict("signal.emit", clientKey, err)
	}

	red := newRedactionTracker(WorkProjectionAgent)
	return mcpSignalEmitEnvelope{
		V:          qmpVersion,
		Kind:       "signal",
		Signal:     rec.Addr(),
		Deduped:    deduped,
		Record:     scrubSignalRecord(rec, red),
		Redactions: red.list(),
	}, nil, nil
}

// ---------------------------------------------------------------------------
// 16-18. qm_lease_acquire / qm_lease_renew / qm_lease_release
// (mutating workers own-task only; coordinator fleet)

type mcpLeaseWriteEnvelope struct {
	V          int         `json:"v"`
	Kind       string      `json:"kind"`
	Outcome    string      `json:"outcome"`
	Deduped    bool        `json:"deduped"`
	Lease      leaseRecord `json:"lease"`
	Redactions []string    `json:"redactions"`
}

func (s *mcpServer) resolveLeaseWriteTask(toolName, rawTask string, keys map[string]json.RawMessage) (string, *mcpRPCError, error) {
	if s.profile.TaskScope == "" {
		if _, ok := keys[compatTaskKey]; !ok {
			return "", &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"task\""}, nil
		}
	}
	targetTask := strings.TrimSpace(rawTask)
	if targetTask == "" {
		targetTask = s.profile.TaskScope
	}
	if err := checkCoordTask(taskKey, targetTask); err != nil {
		return "", nil, err
	}
	if s.profile.TaskScope != "" && targetTask != s.profile.TaskScope {
		s.journalScopeDenied(s.profile.TaskScope, toolName, "cross-task lease write refused")
		return "", nil, qmpErr(qmpNotAuthorized, nil, "worker may only manage leases for its own assigned task")
	}
	return targetTask, nil, nil
}

func (s *mcpServer) sanitizeLeaseHeldError(err error) error {
	qe, ok := asQMPError(err)
	if !ok || qe.Code != qmpLeaseHeld {
		return err
	}
	details := make(map[string]any, len(qe.Details))
	for k, v := range qe.Details {
		if k == "purpose" {
			// Never expose another task's free-text purpose across task boundaries.
			if s.profile.TaskScope != "" {
				continue
			}
			if ps, ok := v.(string); ok {
				red := newRedactionTracker(WorkProjectionAgent)
				details[k] = red.scrubText(ps)
			}
			continue
		}
		details[k] = v
	}
	return qmpErr(qmpLeaseHeld, details, "resource %v is currently leased until %v", details["resource"], details["expires_at"])
}

func (s *mcpServer) sanitizeWorkerLeaseError(toolName, leaseID string, err error) error {
	if s.profile.TaskScope == "" {
		return err
	}
	qe, ok := asQMPError(err)
	if !ok {
		return err
	}
	switch qe.Code {
	case qmpNotAuthorized:
		s.journalScopeDenied(s.profile.TaskScope, toolName, "cross-task lease mutation refused")
		return qmpErr(qmpNotFound, nil, "lease not found")
	case qmpNotFound:
		// Ensure an ended foreign lease never leaks its resource name.
		if found, ok, ferr := findLease(leaseID); ferr == nil && ok {
			foreign := false
			if found.Current != nil && found.Current.ID == leaseID {
				foreign = found.Current.Holder.Task != s.profile.TaskScope
			} else if found.Last != nil {
				foreign = found.Last.Holder != s.profile.TaskScope
			}
			if foreign {
				s.journalScopeDenied(s.profile.TaskScope, toolName, "cross-task ended lease mutation refused")
				return qmpErr(qmpNotFound, nil, "lease not found")
			}
			return qe
		}
		return qmpErr(qmpNotFound, nil, "lease not found")
	default:
		return err
	}
}

const (
	mcpLeaseTTLMinSec = int64(leaseTTLMin / time.Second)
	mcpLeaseTTLMaxSec = int64(leaseTTLMax / time.Second)
)

// validateMCPLeaseTTLSeconds bounds ttl_seconds in plain int64 space BEFORE
// multiplying by time.Second so large positive/negative int64 values can never
// overflow signed time.Duration into the valid 60s..24h range.
func validateMCPLeaseTTLSeconds(ttlSec int64) (time.Duration, error) {
	if ttlSec < mcpLeaseTTLMinSec || ttlSec > mcpLeaseTTLMaxSec {
		return 0, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "ttl_seconds", "min": mcpLeaseTTLMinSec, "max": mcpLeaseTTLMaxSec},
			"ttl_seconds %d is outside %d to %d", ttlSec, mcpLeaseTTLMinSec, mcpLeaseTTLMaxSec)
	}
	return time.Duration(ttlSec) * time.Second, nil
}

func (s *mcpServer) toolLeaseAcquire(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V              *int   `json:"v"`
		Resource       string `json:"resource"`
		Task           string `json:"bead"` // compat: phase B (#434)
		TTLSeconds     int64  `json:"ttl_seconds"`
		Purpose        string `json:"purpose"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys["resource"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"resource\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	targetTask, rpcErr, domainErr := s.resolveLeaseWriteTask("qm_lease_acquire", in.Task, keys)
	if rpcErr != nil || domainErr != nil {
		return nil, rpcErr, domainErr
	}

	resource := strings.TrimSpace(in.Resource)
	if err := checkLeaseResource(resource); err != nil {
		return nil, nil, err
	}
	ttlSec := int64(leaseTTLDefault / time.Second)
	if _, hasTTL := keys["ttl_seconds"]; hasTTL {
		if _, err := validateMCPLeaseTTLSeconds(in.TTLSeconds); err != nil {
			return nil, nil, err
		}
		ttlSec = in.TTLSeconds
	}
	if _, err := qmpText("purpose", strings.TrimSpace(in.Purpose), leasePurposeMax); err != nil {
		return nil, nil, err
	}

	var clientKey string
	if _, hasKey := keys["idempotency_key"]; hasKey {
		var err error
		clientKey, err = validateWorkClientKey("idempotency_key", in.IdempotencyKey, true)
		if err != nil {
			return nil, nil, err
		}
	}

	stateRoot, err := s.checkWriteStateDir()
	if err != nil {
		return nil, nil, err
	}
	internalKey, err := s.scopedMCPKey(stateRoot, qmpFamilyLease, clientKey)
	if err != nil {
		return nil, nil, err
	}

	by := s.mcpActor()
	res, err := acquireLease(leaseAcquireRequest{
		V:          qmpVersion,
		Resource:   resource,
		Task:       targetTask,
		TTLSeconds: ttlSec,
		Purpose:    in.Purpose,
		Key:        internalKey,
	}, &by, s.now())
	if err != nil {
		err = sanitizeMCPKeyConflict("lease.acquire", clientKey, err)
		err = s.sanitizeLeaseHeldError(err)
		return nil, nil, err
	}

	red := newRedactionTracker(WorkProjectionAgent)
	return mcpLeaseWriteEnvelope{
		V:          qmpVersion,
		Kind:       "lease",
		Outcome:    res.Outcome,
		Deduped:    res.Deduped,
		Lease:      scrubLeaseRecord(res.leaseRecord, red),
		Redactions: red.list(),
	}, nil, nil
}

func (s *mcpServer) toolLeaseRenew(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V          *int   `json:"v"`
		LeaseID    string `json:"lease_id"`
		Task       string `json:"bead"` // compat: phase B (#434)
		TTLSeconds int64  `json:"ttl_seconds"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys["lease_id"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"lease_id\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	targetTask, rpcErr, domainErr := s.resolveLeaseWriteTask("qm_lease_renew", in.Task, keys)
	if rpcErr != nil || domainErr != nil {
		return nil, rpcErr, domainErr
	}

	leaseID := strings.TrimSpace(in.LeaseID)
	if err := checkLeaseID(leaseID); err != nil {
		return nil, nil, err
	}
	var ttl time.Duration
	if _, hasTTL := keys["ttl_seconds"]; hasTTL {
		var err error
		ttl, err = validateMCPLeaseTTLSeconds(in.TTLSeconds)
		if err != nil {
			return nil, nil, err
		}
	}
	if _, err := s.checkWriteStateDir(); err != nil {
		return nil, nil, err
	}

	by := s.mcpActor()
	res, err := renewLease(leaseID, targetTask, ttl, &by, s.now())
	if err != nil {
		return nil, nil, s.sanitizeWorkerLeaseError("qm_lease_renew", leaseID, err)
	}

	red := newRedactionTracker(WorkProjectionAgent)
	return mcpLeaseWriteEnvelope{
		V:          qmpVersion,
		Kind:       "lease",
		Outcome:    res.Outcome,
		Deduped:    res.Deduped,
		Lease:      scrubLeaseRecord(res.leaseRecord, red),
		Redactions: red.list(),
	}, nil, nil
}

func (s *mcpServer) toolLeaseRelease(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V       *int   `json:"v"`
		LeaseID string `json:"lease_id"`
		Task    string `json:"bead"` // compat: phase B (#434)
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys["lease_id"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"lease_id\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	targetTask, rpcErr, domainErr := s.resolveLeaseWriteTask("qm_lease_release", in.Task, keys)
	if rpcErr != nil || domainErr != nil {
		return nil, rpcErr, domainErr
	}

	leaseID := strings.TrimSpace(in.LeaseID)
	if err := checkLeaseID(leaseID); err != nil {
		return nil, nil, err
	}
	if _, err := s.checkWriteStateDir(); err != nil {
		return nil, nil, err
	}

	by := s.mcpActor()
	res, err := releaseLease(leaseID, targetTask, &by, s.now())
	if err != nil {
		return nil, nil, s.sanitizeWorkerLeaseError("qm_lease_release", leaseID, err)
	}

	red := newRedactionTracker(WorkProjectionAgent)
	return mcpLeaseWriteEnvelope{
		V:          qmpVersion,
		Kind:       "lease",
		Outcome:    res.Outcome,
		Deduped:    res.Deduped,
		Lease:      scrubLeaseRecord(res.leaseRecord, red),
		Redactions: red.list(),
	}, nil, nil
}

func mapCardWriteError(err error) error {
	if qe, ok := asQMPError(err); ok {
		return qe
	}
	if errors.Is(err, errTaskNotFound) || errors.Is(err, fs.ErrNotExist) {
		return qmpErr(qmpNotFound, nil, "task not found")
	}
	msg := err.Error()
	if strings.Contains(msg, "is closed") ||
		strings.Contains(msg, "is required") ||
		strings.Contains(msg, "must ") ||
		strings.Contains(msg, "invalid ") ||
		strings.Contains(msg, "out of range") ||
		strings.Contains(msg, "does not match") ||
		strings.Contains(msg, "empty label") ||
		strings.Contains(msg, "require label") {
		return qmpErr(qmpInvalidRequest, nil, "%s", msg)
	}
	return qmpErr(qmpUnavailable, nil, "card write failed")
}

// ---------------------------------------------------------------------------
// Static per-profile Tool Definitions (closed JSON Schemas, deterministic order)

func buildMCPToolDefs(p mcpProfile) []mcpToolDef {
	roAnn := mcpToolAnnotations{ReadOnlyHint: true, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: false}
	wrAnn := mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, IdempotentHint: false, OpenWorldHint: false}

	linkSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"label": map[string]any{"type": "string"},
			"url":   map[string]any{"type": "string"},
		},
		"required": []string{"label", "url"},
	}

	catalog := map[string]mcpToolDef{
		"qm_query": {
			Name:  "qm_query",
			Title: "Query Quartermaster State",
			Description: "Read-only state lookup within caller scope. Select kind: " +
				"\"run\" (get by canonical run_id or list by task/state/run_kind/active/limit), " +
				"\"decision\" (open or stale needs_me decision for task; non-secret /inbox review_url only, zero nonces), " +
				"\"obligation\" (pending RUN: command digests only), " +
				"\"signal\" (get by signal or task+name with optional history, or list by task), " +
				"or \"lease\" (get by resource or list leases). Use qm_events_poll for cursor-paged event streams.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":           map[string]any{"type": "integer", "const": qmpVersion},
					"kind":        map[string]any{"type": "string", "enum": slices.Clone(mcpQueryAllowedKinds)},
					compatTaskKey: map[string]any{"type": "string", "description": "Task ID filter or target (workers are scoped to their assigned task; required on fleet profiles for kind=decision or kind=signal with name)."},
					"run_id":      map[string]any{"type": "string", "description": "Canonical run_id (run-g-<12hex> or run-v-<64hex>) for single-run lookup (kind=run)."},
					"state":       map[string]any{"type": "string", "enum": []string{"queued", "running", "parked", "done", "blocked", "needs_tj"}, "description": "Run state filter when listing kind=run."},
					"run_kind":    map[string]any{"type": "string", "enum": []string{WorkRunKindGoal, WorkRunKindVerb}, "description": "Run kind filter (goal or verb) when listing kind=run."},
					"active":      map[string]any{"type": "boolean", "description": "Active-only filter when listing kind=run."},
					"limit":       map[string]any{"type": "integer", "minimum": 0, "maximum": mcpRunListMaxLimit, "description": "Max run count when listing kind=run."},
					"signal":      map[string]any{"type": "string", "description": "Signal address <task>/<name> for single-signal lookup (kind=signal)."},
					"name":        map[string]any{"type": "string", "description": "Signal name for single-signal lookup (kind=signal; cannot combine with signal)."},
					"history":     map[string]any{"type": "boolean", "description": "Include full signal history on single-signal lookup (kind=signal)."},
					"resource":    map[string]any{"type": "string", "description": "Lease resource name for single-lease lookup (kind=lease; omit to list leases)."},
				},
				"required": []string{"kind"},
			},
			Annotations: roAnn,
		},
		"qm_events_poll": {
			Name:        "qm_events_poll",
			Title:       "Poll Scoped Events",
			Description: "Poll sequenced events within caller scope using confidential cur1.* cursors. Read-only.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":           map[string]any{"type": "integer", "const": qmpVersion},
					"cursor":      map[string]any{"type": "string", "description": "Opaque scoped cur1.* cursor from a prior page."},
					"kinds":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"audiences":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					compatTaskKey: map[string]any{"type": "string"},
					"limit":       map[string]any{"type": "integer", "minimum": 1, "maximum": eventLogScopedMaxLimit},
				},
			},
			Annotations: roAnn,
		},
		"qm_ask": {
			Name:        "qm_ask",
			Title:       "Request Operator Decision",
			Description: "Record a structured needs_me question card (identical to card ask) and return a non-secret /inbox URL. Requests review only; never authorizes or answers.",
			InputSchema: func() map[string]any {
				req := []string{"question", "options"}
				if p.TaskScope == "" {
					req = []string{compatTaskKey, "question", "options"}
				}
				return map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"v":            map[string]any{"type": "integer", "const": qmpVersion},
						compatTaskKey:  map[string]any{"type": "string"},
						"question":     map[string]any{"type": "string"},
						"details":      map[string]any{"type": "string"},
						"critical":     map[string]any{"type": "boolean"},
						"class":        map[string]any{"type": "integer", "minimum": 0, "maximum": 9},
						"class_reason": map[string]any{"type": "string"},
						"recommendation": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"properties": map[string]any{
								"option":    map[string]any{"type": "integer", "minimum": 1, "maximum": maxQuestionOptions},
								"rationale": map[string]any{"type": "string"},
							},
							"required": []string{"option"},
						},
						"options": map[string]any{
							"type":     "array",
							"minItems": 2,
							"maxItems": maxQuestionOptions,
							"items": map[string]any{
								"type":                 "object",
								"additionalProperties": false,
								"properties": map[string]any{
									"number":      map[string]any{"type": "integer", "minimum": 1, "maximum": maxQuestionOptions},
									"label":       map[string]any{"type": "string"},
									"description": map[string]any{"type": "string"},
								},
								"required": []string{"label"},
							},
						},
						"evidence": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"properties": map[string]any{
								"pr_url":        map[string]any{"type": "string"},
								"plan_digest":   map[string]any{"type": "string"},
								"run_urls":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
								"cost_estimate": map[string]any{"type": "string"},
								"iac": map[string]any{
									"type":                 "object",
									"additionalProperties": false,
									"properties": map[string]any{
										"tool":    map[string]any{"type": "string"},
										"target":  map[string]any{"type": "string"},
										"create":  map[string]any{"type": "integer", "minimum": 0},
										"update":  map[string]any{"type": "integer", "minimum": 0},
										"replace": map[string]any{"type": "integer", "minimum": 0},
										"delete":  map[string]any{"type": "integer", "minimum": 0},
										"summary": map[string]any{"type": "string"},
										"excerpt": map[string]any{"type": "string"},
									},
								},
								"links": map[string]any{"type": "array", "items": linkSchema},
							},
						},
					},
					"required": req,
				}
			}(),
			Annotations: wrAnn,
		},
		"qm_milestone": {
			Name:        "qm_milestone",
			Title:       "Record Progress Milestone",
			Description: "Append a structured progress milestone on the worker's own task (identical to card milestone).",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":           map[string]any{"type": "integer", "const": qmpVersion},
					compatTaskKey: map[string]any{"type": "string"},
					"phase":       map[string]any{"type": "string"},
					"status":      map[string]any{"type": "string", "enum": []string{"info", "ok", "warn", "blocked"}},
					"summary":     map[string]any{"type": "string"},
					"evidence": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties": map[string]any{
							"pr_url":      map[string]any{"type": "string"},
							"run_url":     map[string]any{"type": "string"},
							"sha":         map[string]any{"type": "string"},
							"plan_digest": map[string]any{"type": "string"},
							"links":       map[string]any{"type": "array", "items": linkSchema},
						},
					},
				},
				"required": []string{"phase", "summary"},
			},
			Annotations: wrAnn,
		},
		"qm_report_friction": {
			Name:        "qm_report_friction",
			Title:       "Report Harness or Environment Friction",
			Description: "Append a non-blocking, secret-scrubbed friction entry to friction.jsonl for later review (the distill skill reads it). Never blocks, prompts, or mutates task authority.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":           map[string]any{"type": "integer", "const": qmpVersion},
					"category":    map[string]any{"type": "string", "enum": slices.Clone(frictionCategories)},
					"summary":     map[string]any{"type": "string", "description": "Concise description of the harness, tooling, or environment friction."},
					"detail":      map[string]any{"type": "string", "description": "Optional additional context or sanitized error excerpt."},
					"tool":        map[string]any{"type": "string", "description": "Optional tool or CLI name involved."},
					compatTaskKey: map[string]any{"type": "string", "description": "Optional task ID (workers are scoped to their own assigned task)."},
				},
				"required": []string{"category", "summary"},
			},
			Annotations: wrAnn,
		},
		"qm_run_submit": {
			Name:        "qm_run_submit",
			Title:       "Submit Bounded Run",
			Description: "Submit a bounded goal run or single-target STATUS verb run under a mandatory scoped idempotency key (desk profile only). CLOSE/MERGE/DISPATCH/HOLD/RESUME/STOP return unsupported_authority; ANSWER and arbitrary argv are refused.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":               map[string]any{"type": "integer", "const": qmpVersion},
					"idempotency_key": map[string]any{"type": "string", "description": "Mandatory client idempotency key matching ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$."},
					"correlation_tag": map[string]any{"type": "string"},
					"kind":            map[string]any{"type": "string", "enum": []string{WorkRunKindGoal, WorkRunKindVerb}},
					"goal":            map[string]any{"type": "string"},
					compatTaskKey:     map[string]any{"type": "string"},
					"verb":            map[string]any{"type": "string", "description": "Verb name (admitted: STATUS; CLOSE/MERGE/DISPATCH/HOLD/RESUME/STOP return unsupported_authority; ANSWER/EXEC are refused)."},
					"target":          map[string]any{"type": "string", "description": "Single explicit task id or GitHub PR URL for STATUS."},
					"why":             map[string]any{"type": "string"},
				},
				"required": []string{"kind", "idempotency_key"},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: false},
		},
		"qm_run_cancel": {
			Name:        "qm_run_cancel",
			Title:       "Cancel Queued Run",
			Description: "Cancel a strictly queued (pre-admission) goal or verb run by canonical run_id under a mandatory scoped idempotency key. Desk may cancel only its own runs; coordinator cannot cancel operator-created runs.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":               map[string]any{"type": "integer", "const": qmpVersion},
					"idempotency_key": map[string]any{"type": "string", "description": "Mandatory client idempotency key matching ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$."},
					"correlation_tag": map[string]any{"type": "string"},
					"target_kind":     map[string]any{"type": "string", "enum": []string{WorkCancelTargetRun, WorkCancelTargetPendingSubmission, WorkCancelTargetDecisionPresentation, WorkCancelTargetEffectSlot, WorkCancelTargetMessageDelivery}},
					"run_id":          map[string]any{"type": "string", "description": "Canonical run_id (run-g-<12hex> or run-v-<64hex>)."},
					"target_id":       map[string]any{"type": "string", "description": "Alias for canonical run_id."},
					"reason":          map[string]any{"type": "string"},
				},
				"required": []string{"idempotency_key"},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: false},
		},
		"qm_run_reply": {
			Name:        "qm_run_reply",
			Title:       "Reply to Goal Run",
			Description: "Record a coordinator reply (parked, done, blocked, or needs_tj) on a goal run by canonical run_id (run-g-<12hex>), enforcing typed result floors and desk inbox notification.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":            map[string]any{"type": "integer", "const": qmpVersion},
					"run_id":       map[string]any{"type": "string", "description": "Canonical goal run_id (run-g-<12hex>)."},
					"status":       map[string]any{"type": "string", "enum": []string{DelegationParked, DelegationDone, DelegationBlocked, DelegationNeedsTJ}},
					"summary":      map[string]any{"type": "string"},
					compatTasksKey: map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"error":        map[string]any{"type": "string"},
					"result": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties": map[string]any{
							"outcome":         map[string]any{"type": "string", "enum": []string{DelegationDone, DelegationBlocked, DelegationNeedsTJ}},
							"summary":         map[string]any{"type": "string"},
							compatTasksKey:    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"open_decisions":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"nothing_changed": map[string]any{"type": "boolean"},
							"next":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"error":           map[string]any{"type": "string"},
							"changes": map[string]any{
								"type": "array",
								"items": map[string]any{
									"type":                 "object",
									"additionalProperties": false,
									"properties": map[string]any{
										"kind":   map[string]any{"type": "string"},
										"url":    map[string]any{"type": "string"},
										"state":  map[string]any{"type": "string"},
										"head":   map[string]any{"type": "string"},
										"source": map[string]any{"type": "string", "enum": []string{runResultSourceAsserted}},
									},
									"required": []string{"kind"},
								},
							},
							"artifacts": map[string]any{
								"type": "array",
								"items": map[string]any{
									"type":                 "object",
									"additionalProperties": false,
									"properties": map[string]any{
										"path":   map[string]any{"type": "string"},
										"sha256": map[string]any{"type": "string"},
									},
									"required": []string{"path"},
								},
							},
						},
						"required": []string{"outcome", "summary"},
					},
				},
				"required": []string{"run_id"},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: false},
		},
		"qm_tell": {
			Name:        "qm_tell",
			Title:       "Send Message to Worker",
			Description: "Send a typed, deadline-aware relay message to a task's worker. A worker may tell only its parent, a sibling, or a task it depends on or that depends on it, and its message is framed as another worker's information, not an instruction; the coordinator may tell anyone. Use it when a shared file or interface is about to move, or a finding invalidates a sibling's premise: urgency interrupt steers a running turn, and a worker's message gets a four-hour deadline when not_after is omitted, so a busy recipient holds it instead of refusing it. Supports optional scoped idempotency_key.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":                 map[string]any{"type": "integer", "const": qmpVersion},
					compatTaskKey:       map[string]any{"type": "string"},
					"text":              map[string]any{"type": "string"},
					"urgency":           map[string]any{"type": "string", "enum": []string{messageNextTurn, messageInterrupt}},
					"not_after":         map[string]any{"type": "string", "description": "RFC 3339 delivery deadline."},
					"facts_valid_until": map[string]any{"type": "string", "description": "RFC 3339 freshness timestamp for cited facts."},
					"idempotency_key":   map[string]any{"type": "string"},
				},
				"required": []string{compatTaskKey, "text"},
			},
			Annotations: wrAnn,
		},
		"qm_question_ask": {
			Name:        "qm_question_ask",
			Title:       "Ask a Related Worker",
			Description: "Ask a related task's worker a question only it can answer, with the default you'll take if nobody does. The default is required, because a question without one leaves you blocked on a worker who may be dead, paused or never dispatched. Keep working on something else meanwhile: the ticker interrupts the recipient, and at the deadline quartermaster interrupts you with the answer or with your own default. A worker may ask only its parent, a sibling, or a task it depends on or that depends on it. Supports optional scoped idempotency_key.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":               map[string]any{"type": "integer", "const": qmpVersion},
					compatTaskKey:     map[string]any{"type": "string", "description": "The related task whose worker can answer."},
					"text":            map[string]any{"type": "string", "description": "The question, and what you're building on the answer."},
					"default":         map[string]any{"type": "string", "description": "What you'll assume if nobody answers, and why. Required."},
					"within":          map[string]any{"type": "string", "description": "How long to wait (30m by default, a day at most)."},
					"idempotency_key": map[string]any{"type": "string"},
				},
				"required": []string{compatTaskKey, "text", "default"},
			},
			Annotations: wrAnn,
		},
		"qm_question_answer": {
			Name:        "qm_question_answer",
			Title:       "Answer a Worker's Question",
			Description: "Answer a question another worker asked yours, by its msg- id. A short answer now beats a complete one after the deadline, and saying you don't know yet is a real answer. An answer that arrives after the question defaulted is still delivered, labelled late with the default the asker took; a second answer is refused. The coordinator may answer for a recipient who isn't there. Supports optional scoped idempotency_key.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":               map[string]any{"type": "integer", "const": qmpVersion},
					"question":        map[string]any{"type": "string", "description": "The question's msg- id, from the message that interrupted you."},
					"text":            map[string]any{"type": "string", "description": "The answer, and how you know."},
					"idempotency_key": map[string]any{"type": "string"},
				},
				"required": []string{"question", "text"},
			},
			Annotations: wrAnn,
		},
		"qm_interface_propose": {
			Name:        "qm_interface_propose",
			Title:       "Propose a Shared Interface",
			Description: "Settle a shared signature or schema with a related task's worker before either of you builds on a guess, in at most two rounds. State the interface itself, where it lives, and the default you'll build unanswered; all three are required, because silence has to end this too. The other worker can accept or counter once with a reason. Silence in round one puts your default in force; two rounds without agreement escalate both positions to the coordinator while you both keep building on that default. Keep working on what doesn't depend on the answer meanwhile. Supports optional scoped idempotency_key.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":               map[string]any{"type": "integer", "const": qmpVersion},
					compatTaskKey:     map[string]any{"type": "string", "description": "The related task whose worker builds on the other side."},
					"text":            map[string]any{"type": "string", "description": "The signature or schema itself, in full."},
					"at":              map[string]any{"type": "string", "description": "Where the interface lives. Required."},
					"default":         map[string]any{"type": "string", "description": "What you'll build if nobody answers. Required."},
					"within":          map[string]any{"type": "string", "description": "How long a round waits (30m by default, a day at most)."},
					"idempotency_key": map[string]any{"type": "string"},
				},
				"required": []string{compatTaskKey, "text", "at", "default"},
			},
			Annotations: wrAnn,
		},
		"qm_interface_respond": {
			Name:        "qm_interface_respond",
			Title:       "Accept or Counter an Interface",
			Description: "Take your one move in an interface negotiation, by its msg- id. Accept settles on whatever is on the table and writes the agreement on both tasks. Counter needs the interface you'd accept, in full, plus a reason saying what the proposal breaks; two rounds is the whole budget and the harness enforces it, so countering back in round two sends no third round — it records your final position and escalates both positions to the coordinator, and both workers build on the stated default meanwhile.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":           map[string]any{"type": "integer", "const": qmpVersion},
					"negotiation": map[string]any{"type": "string", "description": "The negotiation's msg- id, from the message that interrupted you."},
					"action":      map[string]any{"type": "string", "enum": []string{"accept", "counter"}},
					"text":        map[string]any{"type": "string", "description": "Counter only: the interface you'd accept, in full."},
					"reason":      map[string]any{"type": "string", "description": "Counter only: what the proposal breaks or can't express. Required to counter."},
				},
				"required": []string{"negotiation", "action"},
			},
			Annotations: wrAnn,
		},
		"qm_claim_file": {
			Name:        "qm_claim_file",
			Title:       "Claim a File a Sibling Owns",
			Description: "Claim a repository-relative file another task owns, saying what you must change in it, instead of editing it and finding out at merge time. The ticker checks the leases and who's actually touched the file in a running worktree before it asks anybody: an unowned file comes back as your lease at once, and an owned one goes to its owner, who releases it or keeps it with a reason. Keep working elsewhere meanwhile and don't edit the file yet — the answer, or the claim's expiry, interrupts you. An unanswered claim expires whatever the owner was doing and lands in the coordinator's inbox. Supports optional scoped idempotency_key.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":               map[string]any{"type": "integer", "const": qmpVersion},
					"path":            map[string]any{"type": "string", "description": "The file, repository-relative."},
					"why":             map[string]any{"type": "string", "description": "What you need to change, and why your task can't land without it. Required."},
					"owner":           map[string]any{"type": "string", "description": "The related task you believe owns it, when you know. A lease or a worktree that says otherwise wins."},
					"within":          map[string]any{"type": "string", "description": "How long the owner has to answer (30m by default)."},
					"for":             map[string]any{"type": "string", "description": "How long you want the lease (2h by default)."},
					"idempotency_key": map[string]any{"type": "string"},
				},
				"required": []string{"path", "why"},
			},
			Annotations: wrAnn,
		},
		"qm_claim_respond": {
			Name:        "qm_claim_respond",
			Title:       "Release or Keep a Claimed File",
			Description: "Answer a claim on a file that's yours, by its msg- id. Release gives the claimant the lease at once, with the fencing token rising; keep needs a reason saying what's still in flight and when you'll be out, because the claimant has to plan around your answer. Your task stays the authority — if its text names the file, a release surfaces to the coordinator rather than quietly rewriting the plan. The coordinator may answer too, which is how an expired claim gets reassigned as a lease.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":      map[string]any{"type": "integer", "const": qmpVersion},
					"claim":  map[string]any{"type": "string", "description": "The claim's msg- id, from the message that interrupted you."},
					"action": map[string]any{"type": "string", "enum": []string{"release", "keep"}},
					"reason": map[string]any{"type": "string", "description": "Keep only: what's still in flight, and when you'll be out. Required to keep."},
				},
				"required": []string{"claim", "action"},
			},
			Annotations: wrAnn,
		},

		"qm_handoff": {
			Name:        "qm_handoff",
			Title:       "Hand Partial Work to a Sibling",
			Description: "Hand work you're leaving half-done to a related task, or leave it on your plan for whoever picks it up when the receiving task doesn't exist yet. What's proven, what isn't and where you stopped are all required, because a handoff without its caveats is a trap; quartermaster adds what it can check itself, which is the branch, its HEAD, the worktree, the dirty files and the commits since the merge-base. You're free of it once it's recorded. A named recipient who's working is interrupted once, everyone else finds it in their brief, and a handoff nobody claims in time goes to the coordinator and stays pickup-able. The branch isn't frozen, so if you keep committing the recipient is told it moved. Supports optional scoped idempotency_key.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":               map[string]any{"type": "integer", "const": qmpVersion},
					"task":            map[string]any{"type": "string", "description": "The related task taking it, or your parent task with plan set."},
					"text":            map[string]any{"type": "string", "description": "What the work is."},
					"proven":          map[string]any{"type": "string", "description": "What you checked, and how. Required; nothing proven is a real answer."},
					"unproven":        map[string]any{"type": "string", "description": "What you didn't check. Required."},
					"stopped":         map[string]any{"type": "string", "description": "Where you stopped, and what the next step was. Required."},
					"plan":            map[string]any{"type": "boolean", "description": "Leave it on your plan instead of naming a recipient. It rides briefs and interrupts nobody."},
					"within":          map[string]any{"type": "string", "description": "How long before the coordinator hears nobody claimed it (24h by default)."},
					"idempotency_key": map[string]any{"type": "string"},
				},
				"required": []string{"task", "text", "proven", "unproven", "stopped"},
			},
			Annotations: wrAnn,
		},
		"qm_handoff_pickup": {
			Name:        "qm_handoff_pickup",
			Title:       "Pick Up Partial Work",
			Description: "Claim a partial-work handoff by its msg- id, so nobody else takes the same branch. The answer carries the caveats and the branch evidence, and it says plainly when the branch has moved since the handoff. Verify what you inherited before you build on it: proven is the sender's claim, not something quartermaster watched happen. The coordinator may pick one up for a named task, which is how an unclaimed handoff gets placed.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":       map[string]any{"type": "integer", "const": qmpVersion},
					"handoff": map[string]any{"type": "string", "description": "The handoff's msg- id, from your brief or the message that interrupted you."},
					"task":    map[string]any{"type": "string", "description": "Coordinator only: the task taking the work."},
				},
				"required": []string{"handoff"},
			},
			Annotations: wrAnn,
		},
		"qm_signal_emit": {
			Name:        "qm_signal_emit",
			Title:       "Emit Signal",
			Description: "Record an asserted coordination signal on a task (mutating workers own task only; coordinator fleet). Signals are observations, never authority.",
			InputSchema: func() map[string]any {
				req := []string{"name", "value"}
				if p.TaskScope == "" {
					req = []string{compatTaskKey, "name", "value"}
				}
				return map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"v":               map[string]any{"type": "integer", "const": qmpVersion},
						compatTaskKey:     map[string]any{"type": "string"},
						"name":            map[string]any{"type": "string"},
						"value":           map[string]any{"type": "string"},
						"evidence":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"note":            map[string]any{"type": "string"},
						"idempotency_key": map[string]any{"type": "string"},
					},
					"required": req,
				}
			}(),
			Annotations: wrAnn,
		},
		"qm_lease_acquire": {
			Name:        "qm_lease_acquire",
			Title:       "Acquire Resource Lease",
			Description: "Acquire an advisory step-scoped resource lease with a monotonically rising fencing token (mutating workers own task only; coordinator fleet).",
			InputSchema: func() map[string]any {
				req := []string{"resource"}
				if p.TaskScope == "" {
					req = []string{compatTaskKey, "resource"}
				}
				return map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"v":               map[string]any{"type": "integer", "const": qmpVersion},
						"resource":        map[string]any{"type": "string"},
						compatTaskKey:     map[string]any{"type": "string"},
						"ttl_seconds":     map[string]any{"type": "integer", "minimum": int64(leaseTTLMin / time.Second), "maximum": int64(leaseTTLMax / time.Second)},
						"purpose":         map[string]any{"type": "string"},
						"idempotency_key": map[string]any{"type": "string"},
					},
					"required": req,
				}
			}(),
			Annotations: wrAnn,
		},
		"qm_lease_renew": {
			Name:        "qm_lease_renew",
			Title:       "Renew Resource Lease",
			Description: "Extend a currently held resource lease by lease_id (mutating workers own task only; coordinator fleet).",
			InputSchema: func() map[string]any {
				req := []string{"lease_id"}
				if p.TaskScope == "" {
					req = []string{compatTaskKey, "lease_id"}
				}
				return map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"v":           map[string]any{"type": "integer", "const": qmpVersion},
						"lease_id":    map[string]any{"type": "string"},
						compatTaskKey: map[string]any{"type": "string"},
						"ttl_seconds": map[string]any{"type": "integer", "minimum": int64(leaseTTLMin / time.Second), "maximum": int64(leaseTTLMax / time.Second)},
					},
					"required": req,
				}
			}(),
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: false},
		},
		"qm_lease_release": {
			Name:        "qm_lease_release",
			Title:       "Release Resource Lease",
			Description: "Release a held resource lease by lease_id (mutating workers own task only; coordinator fleet).",
			InputSchema: func() map[string]any {
				req := []string{"lease_id"}
				if p.TaskScope == "" {
					req = []string{compatTaskKey, "lease_id"}
				}
				return map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"v":           map[string]any{"type": "integer", "const": qmpVersion},
						"lease_id":    map[string]any{"type": "string"},
						compatTaskKey: map[string]any{"type": "string"},
					},
					"required": req,
				}
			}(),
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: false},
		},
	}

	out := make([]mcpToolDef, 0, len(p.AllowedTools))
	for _, name := range p.AllowedTools {
		if def, ok := catalog[name]; ok {
			addTaskNamesToSchema(def.InputSchema)
			out = append(out, def)
		}
	}
	return out
}

// addTaskNamesToSchema writes every task property in a closed MCP schema
// under its new name alone, required included. The server still accepts the
// old argument name, because a client may be holding a schema from an
// earlier build, but it no longer teaches that name to anyone new.
func addTaskNamesToSchema(schema map[string]any) {
	if props, ok := schema["properties"].(map[string]any); ok {
		for _, p := range []compatjson.Pair{{Old: compatTaskKey, New: taskKey}, {Old: compatTasksKey, New: tasksKey}} {
			if v, ok := props[p.Old]; ok {
				if _, have := props[p.New]; !have {
					props[p.New] = v
				}
				delete(props, p.Old)
			}
		}
		for _, v := range props {
			if m, ok := v.(map[string]any); ok {
				addTaskNamesToSchema(m)
			}
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		addTaskNamesToSchema(items)
	}
	if req, ok := schema["required"].([]string); ok {
		out := slices.Clone(req)
		for i, k := range out {
			switch k {
			case compatTaskKey:
				out[i] = taskKey
			case compatTasksKey:
				out[i] = tasksKey
			}
		}
		schema["required"] = out
	}
}
