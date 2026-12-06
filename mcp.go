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
// profiles (read-only observation + qm_ask + qm_milestone).
//
// Strictly stdio-only (zero network imports or listeners), stateless core
// (mandatory server/discover, per-request _meta.io.modelcontextprotocol/*,
// zero initialize/session state), and permanently omits all operator verbs,
// qm_run_wait, verifier, inbox-runner, and unexposed mutation tools.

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
)

// mcpForbiddenRoles are permanently forbidden from MCP stdio startup, even if
// referenced in [roles.<name>] configuration.
var mcpForbiddenRoles = map[string]bool{
	"verifier":     true,
	"inbox-runner": true,
	"inbox_runner": true,
}

// mcpSpoofedPrivilegeFields are caller-supplied privilege/identity override
// fields unconditionally rejected on every MCP tool call.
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

// ---------------------------------------------------------------------------
// Functional role profiles (model-independent, launcher-env cross-checked)

type mcpProfile struct {
	Name         string
	Kind         string // worker, coordinator, desk
	BeadScope    string // non-empty for worker profiles
	PrincipalID  string
	Projection   WorkProjectionMode
	AllowedTools []string // sorted deterministic tool names
	allowedSet   map[string]bool
}

func (p mcpProfile) allows(tool string) bool {
	return p.allowedSet[tool]
}

var (
	mcpROFleetReadTools = []string{
		"qm_decision_get",
		"qm_events_poll",
		"qm_lease_show",
		"qm_obligation_list",
		"qm_run_get",
		"qm_run_list",
		"qm_signal_get",
		"qm_signal_list",
	}
	mcpROCoordinatorTools = []string{
		"qm_ask",
		"qm_decision_get",
		"qm_events_poll",
		"qm_lease_show",
		"qm_obligation_list",
		"qm_run_get",
		"qm_run_list",
		"qm_signal_get",
		"qm_signal_list",
	}
	mcpROWorkerTools = []string{
		"qm_ask",
		"qm_decision_get",
		"qm_events_poll",
		"qm_lease_show",
		"qm_milestone",
		"qm_obligation_list",
		"qm_run_get",
		"qm_run_list",
		"qm_signal_get",
		"qm_signal_list",
	}
)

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
	envBead := strings.TrimSpace(getenv("QUARTERMASTER_BEAD"))
	envLayerPrimary := strings.TrimSpace(getenv(layerEnv))
	envLayerLegacy := strings.TrimSpace(getenv(layerEnvLegacy))
	envActor := strings.TrimSpace(getenv("BEADS_ACTOR"))

	for _, kv := range []struct {
		name string
		val  string
	}{
		{"QUARTERMASTER_ROLE", envRole},
		{layerEnv, envLayerPrimary},
		{layerEnvLegacy, envLayerLegacy},
		{"BEADS_ACTOR", envActor},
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
		if envBead != "" {
			return mcpProfile{}, fmt.Errorf("mcp: --profile %s cannot run with QUARTERMASTER_BEAD set", mcpProfileCoordinator)
		}
		if envRole != "" && envRole != mcpProfileCoordinator {
			return mcpProfile{}, fmt.Errorf("mcp: --profile %s conflicts with QUARTERMASTER_ROLE=%q", mcpProfileCoordinator, envRole)
		}
		tools := slices.Clone(mcpROCoordinatorTools)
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
		if envBead != "" {
			return mcpProfile{}, fmt.Errorf("mcp: --profile %s cannot run with QUARTERMASTER_BEAD set", mcpProfileDesk)
		}
		if envRole != "" && envRole != mcpProfileDesk {
			return mcpProfile{}, fmt.Errorf("mcp: --profile %s conflicts with QUARTERMASTER_ROLE=%q", mcpProfileDesk, envRole)
		}
		tools := slices.Clone(mcpROFleetReadTools)
		return mcpProfile{
			Name:         mcpProfileDesk,
			Kind:         mcpProfileKindDesk,
			PrincipalID:  "mcp:desk",
			Projection:   WorkProjectionAgent,
			AllowedTools: tools,
			allowedSet:   makeMCPAllowedSet(tools),
		}, nil
	}

	// Worker functional role: must be a built-in role or configured [roles.<name>].
	_, isCustom := cfg.Roles[profileName]
	if !isBuiltinRole(profileName) && !isCustom {
		return mcpProfile{}, fmt.Errorf("mcp: unknown profile %q", profileName)
	}
	if envLayer != "" {
		return mcpProfile{}, fmt.Errorf("mcp: worker profile %q cannot run under %s=%q", profileName, layerEnv, envLayer)
	}
	if envBead == "" || !beadName.MatchString(envBead) {
		return mcpProfile{}, fmt.Errorf("mcp: worker profile %q requires a valid QUARTERMASTER_BEAD", profileName)
	}
	if profileName == roleImplementer {
		if envRole != "" && envRole != roleImplementer {
			return mcpProfile{}, fmt.Errorf("mcp: --profile %s conflicts with QUARTERMASTER_ROLE=%q", profileName, envRole)
		}
	} else if envRole != profileName {
		return mcpProfile{}, fmt.Errorf("mcp: --profile %s requires matching QUARTERMASTER_ROLE=%s", profileName, profileName)
	}

	tools := slices.Clone(mcpROWorkerTools)
	return mcpProfile{
		Name:         profileName,
		Kind:         mcpProfileKindWorker,
		BeadScope:    envBead,
		PrincipalID:  "mcp:worker:" + profileName + ":" + envBead,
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
	BeadShow            func(id string) (Bead, error)
	BeadList            func() ([]Bead, error)
	JournalScopeDenied  func(bead, tool, detail string)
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
	beadShow            func(id string) (Bead, error)
	beadList            func() ([]Bead, error)
	journalScopeDenied  func(bead, tool, detail string)
	recheck             func(ctx context.Context, p mcpProfile) error
	toolDefs            []mcpToolDef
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
	beadShow := sc.BeadShow
	if beadShow == nil {
		if ce.show != nil {
			beadShow = ce.show
		} else {
			beadShow = Beads{readonly: true}.Show
		}
	}
	beadList := sc.BeadList
	if beadList == nil {
		beadList = Beads{readonly: true}.Active
	}
	journalDenied := sc.JournalScopeDenied
	if journalDenied == nil {
		journalDenied = func(bead, tool, detail string) {
			_ = appendJournal(journalRecord{
				At:     nowFn().UTC(),
				Kind:   journalQMP,
				Bead:   bead,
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
		beadShow:            beadShow,
		beadList:            beadList,
		journalScopeDenied:  journalDenied,
		recheck:             sc.Recheck,
	}
	s.toolDefs = buildMCPToolDefs(profile)
	return s, nil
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
		BeadScope:           s.profile.BeadScope,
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
		case errors.Is(err, errMCPDuplicateEnvelopeKey):
			return s.encodeError(json.RawMessage("null"), mcpErrInvalidRequest, err.Error(), nil), true
		case errors.Is(err, errMCPDuplicateParamsKey):
			// Best-effort ID extraction for duplicate keys inside params/arguments.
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
		argsRaw = raw
	}

	var argKeys map[string]json.RawMessage
	if err := json.Unmarshal(argsRaw, &argKeys); err != nil {
		return "", nil, nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "arguments must be a JSON object"}
	}
	for _, k := range sortedMapKeys(argKeys) {
		if mcpSpoofedPrivilegeFields[k] {
			return "", nil, nil, &mcpRPCError{
				Code:    mcpErrInvalidParams,
				Message: fmt.Sprintf("%q is derived from launcher environment and cannot be supplied by caller", k),
				Data:    map[string]any{"field": k, "reason": "actor_is_channel_derived"},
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
	if rechecked.PrincipalID != s.profile.PrincipalID || rechecked.BeadScope != s.profile.BeadScope || rechecked.Kind != s.profile.Kind {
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
	switch name {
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
	default:
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: fmt.Sprintf("Unknown tool: %s", name)}, nil
	}
}

// 1. qm_run_get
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

	opts := s.workRunOptions()
	// Canonical run_id ONLY with opts.BeadScope intact so workrun.go enforces
	// scope BEFORE reading foreign events.jsonl or holds (zero corruption oracle).
	env, err := GetRunCanonical(in.RunID, opts)
	if err != nil {
		if opts.BeadScope != "" {
			if qe, ok := asQMPError(err); ok && qe.Code == qmpNotFound {
				if ref, perr := ParseCanonicalRunID(in.RunID); perr == nil && isForeignRunSpec(opts.StateDir, ref, opts.BeadScope) {
					s.journalScopeDenied(opts.BeadScope, "qm_run_get", "cross-bead run access refused")
				}
			}
		}
		return nil, nil, err
	}
	return env, nil, nil
}

// isForeignRunSpec performs a best-effort spec-only check (never reading
// events.jsonl or holds, never following symlinks, and never overriding
// not_found) solely to journal internal SCOPE_DENIED on cross-bead qm_run_get.
func isForeignRunSpec(stateRoot string, ref WorkRunRef, ownBead string) bool {
	if ownBead == "" {
		return false
	}
	if stateRoot == "" {
		stateRoot = stateDir()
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
		return spec.ID == ref.NativeID && spec.Bead != ownBead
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
		return spec.ID == ref.NativeID && spec.Request.Target != ownBead
	default:
		return false
	}
}

// 2. qm_run_list
func (s *mcpServer) toolRunList(raw json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V      *int   `json:"v"`
		Bead   string `json:"bead"`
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
	if in.Limit < 0 || in.Limit > mcpRunListMaxLimit {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "limit", "max": mcpRunListMaxLimit},
			"limit %d: want 0 to %d", in.Limit, mcpRunListMaxLimit)
	}
	beadFilter := strings.TrimSpace(in.Bead)
	if beadFilter != "" && !beadName.MatchString(beadFilter) {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "bead"}, "invalid bead filter %q", beadFilter)
	}
	opts := s.workRunOptions()
	if opts.BeadScope != "" {
		if beadFilter != "" && beadFilter != opts.BeadScope {
			s.journalScopeDenied(opts.BeadScope, "qm_run_list", "cross-bead list filter refused")
			return nil, nil, qmpErr(qmpNotAuthorized, nil, "requested bead is outside caller scope")
		}
		beadFilter = opts.BeadScope
	}
	list, err := ListRuns(WorkRunListFilter{
		Kind:       strings.TrimSpace(in.Kind),
		State:      strings.TrimSpace(in.State),
		ActiveOnly: in.Active,
		Bead:       beadFilter,
		Limit:      in.Limit,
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
		Bead      string   `json:"bead"`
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

	// Validate filter syntax before authorization checks so invalid bead/kind/audience
	// syntax consistently returns invalid_request across all MCP tools.
	filter, err := validateEventFilter(EventFilter{
		Kinds:     in.Kinds,
		Audiences: in.Audiences,
		Bead:      in.Bead,
	})
	if err != nil {
		return nil, nil, err
	}

	if s.profile.BeadScope != "" {
		if filter.Bead != "" && filter.Bead != s.profile.BeadScope {
			s.journalScopeDenied(s.profile.BeadScope, "qm_events_poll", "cross-bead event poll refused")
			return nil, nil, qmpErr(qmpNotAuthorized, nil, "requested bead is outside caller scope")
		}
		if slices.Contains(filter.Audiences, "device") {
			s.journalScopeDenied(s.profile.BeadScope, "qm_events_poll", "device audience event poll refused")
			return nil, nil, qmpErr(qmpNotAuthorized, nil, "device audience is not authorized for worker profiles")
		}
		for _, k := range filter.Kinds {
			if strings.HasPrefix(k, "notify.") {
				s.journalScopeDenied(s.profile.BeadScope, "qm_events_poll", "notify.* event poll refused")
				return nil, nil, qmpErr(qmpNotAuthorized, nil, "notify.* events are not authorized for worker profiles")
			}
		}
		filter.Bead = s.profile.BeadScope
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
		Bead:        s.profile.BeadScope,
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
	if s.profile.BeadScope != "" {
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

// isWorkerSafeEvent reports whether ev may be disclosed to a single-bead worker
// profile. Fleet device notifications (audience "device" or kind "notify.*")
// may carry multi-bead NotifyEnvelope payloads under Subject.Bead=Items[0].Bead
// and are always excluded from worker streams.
func isWorkerSafeEvent(ev qmpEvent) bool {
	if slices.Contains(ev.Audience, "device") {
		return false
	}
	if strings.HasPrefix(ev.Kind, "notify.") {
		return false
	}
	return true
}

// pollWorkerEventLogScoped mirrors pollEventLogScopedWithBounds using the
// existing eventlog.go cursor primitives while filtering out device/notify.*
// events inside the pagination loop so worker pages never leak multi-bead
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
	if scope.PrincipalID == "" || scope.Bead == "" {
		return ScopedEventPage{}, qmpErr(qmpNotAuthorized, nil, "missing worker caller scope")
	}
	if filter.Bead != "" && filter.Bead != scope.Bead {
		return ScopedEventPage{}, qmpErr(qmpNotAuthorized, nil, "requested bead is outside caller scope")
	}
	filter.Bead = scope.Bead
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

	snap, err := readEventLogSnapshot(startAfter)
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

// 4. qm_decision_get (read-only; non-secret /inbox review_url; zero nonces)
type mcpDecisionEnvelope struct {
	V              int                 `json:"v"`
	Kind           string              `json:"kind"`
	AuthorityGrade string              `json:"authority_grade"`
	Source         string              `json:"source"`
	Bead           string              `json:"bead"`
	State          string              `json:"state"`
	StaleReason    string              `json:"stale_reason,omitempty"`
	Hash           string              `json:"hash,omitempty"`
	Question       string              `json:"question"`
	Details        string              `json:"details,omitempty"`
	Class          int                 `json:"class"`
	ClassReason    string              `json:"class_reason,omitempty"`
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
		Bead string `json:"bead"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if s.profile.BeadScope == "" {
		if _, ok := keys["bead"]; !ok {
			return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"bead\""}, nil
		}
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	targetBead := strings.TrimSpace(in.Bead)
	if targetBead == "" {
		targetBead = s.profile.BeadScope
	}
	if !beadName.MatchString(targetBead) {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "bead"}, "invalid bead id %q", targetBead)
	}
	if s.profile.BeadScope != "" && targetBead != s.profile.BeadScope {
		s.journalScopeDenied(s.profile.BeadScope, "qm_decision_get", "cross-bead decision lookup refused")
		return nil, nil, qmpErr(qmpNotFound, nil, "decision not found")
	}

	card, cardErr := readQuestionCard(targetBead)
	hasCard := cardErr == nil
	if cardErr != nil && !errors.Is(cardErr, fs.ErrNotExist) {
		return nil, nil, qmpErr(qmpUnavailable, nil, "question card record unreadable")
	}

	if s.beadShow == nil {
		return nil, nil, qmpErr(qmpUnavailable, nil, "bead lookup unavailable")
	}
	bead, berr := s.beadShow(targetBead)
	var hasBead bool
	switch {
	case berr == nil:
		hasBead = true
	case errors.Is(berr, errBeadNotFound) || errors.Is(berr, fs.ErrNotExist):
		// Bead absent: orphaned card becomes stale below; no card returns not_found.
	default:
		// Fail closed: never report an unverifiable question.json as state: "open".
		return nil, nil, qmpErr(qmpUnavailable, nil, "bead lookup unavailable")
	}

	red := newRedactionTracker(WorkProjectionAgent)
	reviewURL := s.safeInboxURL()

	if hasCard {
		state := "stale"
		staleReason := "bead not found"
		if hasBead {
			if live, reason := questionCardLive(card, bead); live {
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
			Bead:           targetBead,
			State:          state,
			StaleReason:    staleReason,
			Hash:           scrubbed.Hash,
			Question:       scrubbed.Question,
			Details:        scrubbed.Details,
			Class:          scrubbed.Class,
			ClassReason:    scrubbed.ClassReason,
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

	if hasBead && bead.Status == StatusNeedsMe {
		if q, ok := parseNeedsMeQuestion(bead.Notes); ok {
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
				Bead:           targetBead,
				State:          "open",
				Hash:           q.Hash,
				Question:       red.scrubText(q.Summary()),
				Class:          q.ClassN,
				ClassReason:    red.scrubText(q.Class),
				Critical:       q.isCritical() || q.ClassN >= 8,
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
	c.ClassReason = red.scrubText(c.ClassReason)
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

// 5. qm_obligation_list (read-only pre-v2 legacy_note_unverified projection)
type mcpObligationView struct {
	ObligationID  string `json:"obligation_id"`
	Bead          string `json:"bead"`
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
		Bead string `json:"bead"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	beadFilter := strings.TrimSpace(in.Bead)
	if beadFilter != "" && !beadName.MatchString(beadFilter) {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "bead"}, "invalid bead id %q", beadFilter)
	}
	if s.profile.BeadScope != "" {
		if beadFilter != "" && beadFilter != s.profile.BeadScope {
			s.journalScopeDenied(s.profile.BeadScope, "qm_obligation_list", "cross-bead obligation list refused")
			return nil, nil, qmpErr(qmpNotAuthorized, nil, "requested bead is outside caller scope")
		}
		beadFilter = s.profile.BeadScope
	}

	var beads []Bead
	if beadFilter != "" {
		if s.beadShow == nil {
			return nil, nil, qmpErr(qmpUnavailable, nil, "bead lookup unavailable")
		}
		b, err := s.beadShow(beadFilter)
		if err != nil {
			if errors.Is(err, errBeadNotFound) || errors.Is(err, fs.ErrNotExist) {
				beads = nil
			} else {
				return nil, nil, qmpErr(qmpUnavailable, nil, "bead lookup unavailable")
			}
		} else {
			beads = []Bead{b}
		}
	} else {
		if s.beadList == nil {
			return nil, nil, qmpErr(qmpUnavailable, nil, "bead listing unavailable")
		}
		all, err := s.beadList()
		if err != nil {
			return nil, nil, qmpErr(qmpUnavailable, nil, "bead listing unavailable")
		}
		beads = all
	}

	obligations := []mcpObligationView{}
	for _, b := range beads {
		for _, cmd := range extractPendingRunCommands(b.Notes) {
			cmdSum := sha256.Sum256([]byte(cmd))
			idSum := sha256.Sum256([]byte(b.ID + "\x00" + cmd))
			obligations = append(obligations, mcpObligationView{
				ObligationID:  "obl-" + hex.EncodeToString(idSum[:6]),
				Bead:          b.ID,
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
	lines := noteLines(notes)
	base := 0
	for i, l := range lines {
		if isAnswerBoundaryLine(l) {
			base = i + 1
		}
	}
	seen := map[string]bool{}
	var out []string
	if cmd := strings.TrimSpace(pendingCommand(notes)); cmd != "" {
		seen[cmd] = true
		out = append(out, cmd)
	}
	for _, l := range lines[base:] {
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

// 6. qm_signal_get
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
		Bead    string `json:"bead"`
		Name    string `json:"name"`
		History bool   `json:"history"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	_, hasSignal := keys["signal"]
	_, hasName := keys["name"]
	_, hasBead := keys["bead"]
	if !hasSignal && !hasName {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "provide either \"signal\" (<bead>/<name>) or \"name\""}, nil
	}
	if hasSignal && (hasName || hasBead) {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "\"signal\" cannot be combined with \"bead\" or \"name\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	var bead, name string
	if hasSignal {
		var err error
		bead, name, err = parseSignalAddr(strings.TrimSpace(in.Signal))
		if err != nil {
			return nil, nil, err
		}
	} else {
		name = strings.TrimSpace(in.Name)
		if err := checkSignalWord("name", name); err != nil {
			return nil, nil, err
		}
		bead = strings.TrimSpace(in.Bead)
		if bead == "" {
			if s.profile.BeadScope == "" {
				return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"bead\""}, nil
			}
			bead = s.profile.BeadScope
		}
		if err := checkCoordBead("bead", bead); err != nil {
			return nil, nil, err
		}
	}

	if s.profile.BeadScope != "" && bead != s.profile.BeadScope {
		s.journalScopeDenied(s.profile.BeadScope, "qm_signal_get", "cross-bead signal lookup refused")
		return nil, nil, qmpErr(qmpNotFound, nil, "signal not found")
	}

	hist, err := readSignalHistory(bead, name)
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
		Signal:     bead + "/" + name,
		Current:    scrubbed[len(scrubbed)-1],
		Redactions: red.list(),
	}
	if in.History {
		out.History = scrubbed
	}
	return out, nil, nil
}

// 7. qm_signal_list
type mcpSignalListEnvelope struct {
	V          int            `json:"v"`
	Kind       string         `json:"kind"`
	Signals    []signalRecord `json:"signals"`
	Redactions []string       `json:"redactions"`
}

func (s *mcpServer) toolSignalList(raw json.RawMessage) (any, *mcpRPCError, error) {
	var in struct {
		V    *int   `json:"v"`
		Bead string `json:"bead"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	beadFilter := strings.TrimSpace(in.Bead)
	if beadFilter != "" {
		if err := checkCoordBead("bead", beadFilter); err != nil {
			return nil, nil, err
		}
	}
	if s.profile.BeadScope != "" {
		if beadFilter != "" && beadFilter != s.profile.BeadScope {
			s.journalScopeDenied(s.profile.BeadScope, "qm_signal_list", "cross-bead signal list refused")
			return nil, nil, qmpErr(qmpNotAuthorized, nil, "requested bead is outside caller scope")
		}
		beadFilter = s.profile.BeadScope
	}

	sigs, err := listSignals(beadFilter)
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

// 8. qm_lease_show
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

	red := newRedactionTracker(WorkProjectionAgent)
	res := strings.TrimSpace(in.Resource)
	if res != "" {
		l, err := showLease(res)
		if err != nil {
			if qe, ok := asQMPError(err); ok && qe.Code == qmpNotFound {
				// Return uniform not_found indistinguishable from foreign-bead denial.
				return nil, nil, qmpErr(qmpNotFound, nil, "lease not found")
			}
			return nil, nil, err
		}
		if s.profile.BeadScope != "" && l.Holder.Bead != s.profile.BeadScope {
			s.journalScopeDenied(s.profile.BeadScope, "qm_lease_show", "cross-bead lease lookup refused")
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
		if s.profile.BeadScope != "" && l.Holder.Bead != s.profile.BeadScope {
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
		Bead           string              `json:"bead"`
		Question       string              `json:"question"`
		Details        string              `json:"details"`
		Critical       bool                `json:"critical"`
		Class          *int                `json:"class"`
		ClassReason    string              `json:"class_reason"`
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
	if s.profile.BeadScope == "" {
		if _, ok := keys["bead"]; !ok {
			return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"bead\""}, nil
		}
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}

	targetBead := strings.TrimSpace(in.Bead)
	if targetBead == "" {
		targetBead = s.profile.BeadScope
	}
	if !beadName.MatchString(targetBead) {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "bead"}, "invalid bead id %q", targetBead)
	}
	if s.profile.BeadScope != "" && targetBead != s.profile.BeadScope {
		s.journalScopeDenied(s.profile.BeadScope, "qm_ask", "cross-bead ask refused")
		return nil, nil, qmpErr(qmpNotAuthorized, nil, "worker may only ask on its own assigned bead")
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
		Bead:           targetBead,
		Question:       in.Question,
		Details:        in.Details,
		Critical:       in.Critical,
		Class:          in.Class,
		ClassReason:    in.ClassReason,
		Recommendation: in.Recommendation,
		Options:        in.Options,
		Evidence:       in.Evidence,
	}
	card, err := writeQuestionCard(s.cfg, s.cardEnv, targetBead, cardIn, "", "", "")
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
		Bead     string             `json:"bead"`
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

	targetBead := strings.TrimSpace(in.Bead)
	if targetBead == "" {
		targetBead = s.profile.BeadScope
	}
	if !beadName.MatchString(targetBead) {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "bead"}, "invalid bead id %q", targetBead)
	}
	if s.profile.BeadScope != "" && targetBead != s.profile.BeadScope {
		s.journalScopeDenied(s.profile.BeadScope, "qm_milestone", "cross-bead milestone refused")
		return nil, nil, qmpErr(qmpNotAuthorized, nil, "worker may only record milestones on its own assigned bead")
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
		Bead:     targetBead,
		Phase:    in.Phase,
		Status:   in.Status,
		Summary:  in.Summary,
		Evidence: in.Evidence,
	}
	rec, err := appendMilestone(s.cardEnv, targetBead, msIn)
	if err != nil {
		return nil, nil, mapCardWriteError(err)
	}
	red := newRedactionTracker(WorkProjectionAgent)
	rec.Summary = red.scrubText(rec.Summary)
	return mcpMilestoneResult{
		V:          qmpVersion,
		Kind:       "milestone",
		Milestone:  rec,
		Redactions: red.list(),
	}, nil, nil
}

func mapCardWriteError(err error) error {
	if qe, ok := asQMPError(err); ok {
		return qe
	}
	if errors.Is(err, errBeadNotFound) || errors.Is(err, fs.ErrNotExist) {
		return qmpErr(qmpNotFound, nil, "bead not found")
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
		"qm_run_get": {
			Name:        "qm_run_get",
			Title:       "Get Run",
			Description: "Inspect a single goal or verb run by canonical run_id (run-g-<12hex> or run-v-<64hex>). Read-only and role-scoped.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":      map[string]any{"type": "integer", "const": qmpVersion},
					"run_id": map[string]any{"type": "string", "description": "Canonical run_id (run-g-<12hex> or run-v-<64hex>)."},
				},
				"required": []string{"run_id"},
			},
			Annotations: roAnn,
		},
		"qm_run_list": {
			Name:        "qm_run_list",
			Title:       "List Runs",
			Description: "List runs across goal and verb stores within caller scope. Read-only.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":      map[string]any{"type": "integer", "const": qmpVersion},
					"bead":   map[string]any{"type": "string"},
					"state":  map[string]any{"type": "string", "enum": []string{"queued", "running", "parked", "done", "blocked", "needs_tj"}},
					"kind":   map[string]any{"type": "string", "enum": []string{WorkRunKindGoal, WorkRunKindVerb}},
					"active": map[string]any{"type": "boolean"},
					"limit":  map[string]any{"type": "integer", "minimum": 0, "maximum": mcpRunListMaxLimit},
				},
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
					"v":         map[string]any{"type": "integer", "const": qmpVersion},
					"cursor":    map[string]any{"type": "string", "description": "Opaque scoped cur1.* cursor from a prior page."},
					"kinds":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"audiences": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"bead":      map[string]any{"type": "string"},
					"limit":     map[string]any{"type": "integer", "minimum": 1, "maximum": eventLogScopedMaxLimit},
				},
			},
			Annotations: roAnn,
		},
		"qm_decision_get": {
			Name:        "qm_decision_get",
			Title:       "Get Open Decision",
			Description: "Inspect an open needs_me question/decision within caller scope. Returns only non-secret /inbox review_url and never mints confirmation nonces.",
			InputSchema: func() map[string]any {
				s := map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"v":    map[string]any{"type": "integer", "const": qmpVersion},
						"bead": map[string]any{"type": "string"},
					},
				}
				if p.BeadScope == "" {
					s["required"] = []string{"bead"}
				}
				return s
			}(),
			Annotations: roAnn,
		},
		"qm_obligation_list": {
			Name:        "qm_obligation_list",
			Title:       "List Pending Human Obligations",
			Description: "List pending RUN: human command obligations (command digests only) within caller scope. Read-only.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":    map[string]any{"type": "integer", "const": qmpVersion},
					"bead": map[string]any{"type": "string"},
				},
			},
			Annotations: roAnn,
		},
		"qm_signal_get": {
			Name:        "qm_signal_get",
			Title:       "Get Signal",
			Description: "Read the latest value (or history) of a typed coordination signal within caller scope. Read-only.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":       map[string]any{"type": "integer", "const": qmpVersion},
					"signal":  map[string]any{"type": "string", "description": "Signal address <bead>/<name>."},
					"bead":    map[string]any{"type": "string"},
					"name":    map[string]any{"type": "string"},
					"history": map[string]any{"type": "boolean"},
				},
			},
			Annotations: roAnn,
		},
		"qm_signal_list": {
			Name:        "qm_signal_list",
			Title:       "List Signals",
			Description: "List latest coordination signals within caller scope. Read-only.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":    map[string]any{"type": "integer", "const": qmpVersion},
					"bead": map[string]any{"type": "string"},
				},
			},
			Annotations: roAnn,
		},
		"qm_lease_show": {
			Name:        "qm_lease_show",
			Title:       "Show Lease",
			Description: "Inspect step-scoped resource lease state within caller scope. Read-only.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":        map[string]any{"type": "integer", "const": qmpVersion},
					"resource": map[string]any{"type": "string"},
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
				if p.BeadScope == "" {
					req = []string{"bead", "question", "options"}
				}
				return map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"v":            map[string]any{"type": "integer", "const": qmpVersion},
						"bead":         map[string]any{"type": "string"},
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
									"class":       map[string]any{"type": "integer", "minimum": 0, "maximum": 9},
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
			Description: "Append a structured progress milestone on the worker's own bead (identical to card milestone).",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"v":       map[string]any{"type": "integer", "const": qmpVersion},
					"bead":    map[string]any{"type": "string"},
					"phase":   map[string]any{"type": "string"},
					"status":  map[string]any{"type": "string", "enum": []string{"info", "ok", "warn", "blocked"}},
					"summary": map[string]any{"type": "string"},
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
	}

	out := make([]mcpToolDef, 0, len(p.AllowedTools))
	for _, name := range p.AllowedTools {
		if def, ok := catalog[name]; ok {
			out = append(out, def)
		}
	}
	return out
}
