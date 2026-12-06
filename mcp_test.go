package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Offline test helpers for MCP 2026-07-28 stdio server

func mcpTestEnvMap(kv ...string) func(string) string {
	m := make(map[string]string, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) string { return m[k] }
}

func mcpTestMeta(version string) map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion":    version,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		"io.modelcontextprotocol/clientInfo": map[string]any{
			"name":    "test-host",
			"version": "1.0.0",
		},
	}
}

func mcpTestReqJSON(t *testing.T, id any, method string, params map[string]any) []byte {
	t.Helper()
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if id != nil {
		msg["id"] = id
	}
	if params != nil {
		msg["params"] = params
	}
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	return b
}

func mcpTestCallReq(t *testing.T, id any, version, tool string, args map[string]any) []byte {
	t.Helper()
	params := map[string]any{
		"name":  tool,
		"_meta": mcpTestMeta(version),
	}
	if args != nil {
		params["arguments"] = args
	}
	return mcpTestReqJSON(t, id, "tools/call", params)
}

type mcpRPCResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpToolCallResultView struct {
	ResultType        string           `json:"resultType"`
	IsError           bool             `json:"isError"`
	Content           []mcpTextContent `json:"content"`
	StructuredContent json.RawMessage  `json:"structuredContent"`
	Meta              map[string]any   `json:"_meta,omitempty"`
}

func mcpRoundTrip(t *testing.T, srv *mcpServer, req []byte) mcpRPCResp {
	t.Helper()
	raw, ok := srv.HandleLine(context.Background(), req)
	if !ok {
		t.Fatalf("expected response for %s, got none", string(req))
	}
	if bytes.ContainsAny(raw, "\r\n") {
		t.Fatalf("stdio response must not contain embedded newlines: %q", string(raw))
	}
	var resp mcpRPCResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal response %q: %v", string(raw), err)
	}
	if resp.JSONRPC != "2.0" {
		t.Fatalf("jsonrpc = %q, want 2.0", resp.JSONRPC)
	}
	return resp
}

func mcpDecodeToolCallResult(t *testing.T, resp mcpRPCResp) mcpToolCallResultView {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("expected tool result, got JSON-RPC error %d: %s (data=%v)", resp.Error.Code, resp.Error.Message, resp.Error.Data)
	}
	var out mcpToolCallResultView
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("unmarshal tool result %s: %v", string(resp.Result), err)
	}
	if out.ResultType != "complete" {
		t.Fatalf("resultType = %q, want complete", out.ResultType)
	}
	if len(out.Content) != 1 || out.Content[0].Type != "text" {
		t.Fatalf("content = %+v, want single text content block", out.Content)
	}
	// Verify byte-for-byte identity between structuredContent and minimized JSON TextContent.
	var scCompact bytes.Buffer
	if err := json.Compact(&scCompact, out.StructuredContent); err != nil {
		t.Fatalf("compact structuredContent %s: %v", string(out.StructuredContent), err)
	}
	if out.Content[0].Text != scCompact.String() {
		t.Fatalf("TextContent does not match minimized structuredContent:\n  text:       %s\n  structured: %s",
			out.Content[0].Text, scCompact.String())
	}
	return out
}

func mcpDecodeDomainError(t *testing.T, resp mcpRPCResp) qmpErrorEnvelope {
	t.Helper()
	res := mcpDecodeToolCallResult(t, resp)
	if !res.IsError {
		t.Fatalf("expected isError=true, got false: %s", string(res.StructuredContent))
	}
	var env qmpErrorEnvelope
	if err := json.Unmarshal(res.StructuredContent, &env); err != nil {
		t.Fatalf("unmarshal qmp error %s: %v", string(res.StructuredContent), err)
	}
	if env.V != qmpVersion || env.Error == nil {
		t.Fatalf("invalid qmp error envelope: %+v", env)
	}
	return env
}

func mcpNewTestServer(t *testing.T, profile string, cfg Config, getenv func(string) string, mut func(*mcpServerConfig)) *mcpServer {
	t.Helper()
	p, err := resolveMCPProfile(cfg, profile, getenv)
	if err != nil {
		t.Fatalf("resolveMCPProfile(%q): %v", profile, err)
	}
	fixedNow := time.Date(2026, 12, 6, 2, 16, 0, 0, time.UTC)
	sc := mcpServerConfig{
		Cfg:           cfg,
		Profile:       p,
		ServerVersion: "1.0.0-test",
		Now:           func() time.Time { return fixedNow },
		Getenv:        getenv,
		InboxURL: func(Config) (string, error) {
			return "http://control-host.example.ts.net:8642/inbox", nil
		},
	}
	if mut != nil {
		mut(&sc)
	}
	srv, err := newMCPServer(sc)
	if err != nil {
		t.Fatalf("newMCPServer(%q): %v", profile, err)
	}
	return srv
}

// ---------------------------------------------------------------------------
// 1. Official MCP 2026-07-28 Wire Conformance Tests

func TestMCPDiscoverAndVersioning20260728(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	getenv := mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator)
	srv := mcpNewTestServer(t, roleInvestigator, defaultConfig(), getenv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
	})

	// server/discover conforms to MCP 2026-07-28 DiscoverResult.
	discReq := mcpTestReqJSON(t, "discover-1", "server/discover", map[string]any{
		"_meta": mcpTestMeta(mcpProtocolVersion),
	})
	discResp := mcpRoundTrip(t, srv, discReq)
	if discResp.Error != nil {
		t.Fatalf("server/discover error: %+v", discResp.Error)
	}
	if string(discResp.ID) != `"discover-1"` {
		t.Fatalf("discover id = %s, want \"discover-1\"", string(discResp.ID))
	}
	var disc struct {
		ResultType        string         `json:"resultType"`
		SupportedVersions []string       `json:"supportedVersions"`
		Capabilities      map[string]any `json:"capabilities"`
		Meta              map[string]any `json:"_meta"`
		TTLMs             int64          `json:"ttlMs"`
		CacheScope        string         `json:"cacheScope"`
	}
	if err := json.Unmarshal(discResp.Result, &disc); err != nil {
		t.Fatalf("unmarshal DiscoverResult: %v", err)
	}
	if disc.ResultType != "complete" {
		t.Fatalf("resultType = %q, want complete", disc.ResultType)
	}
	if !slices.Equal(disc.SupportedVersions, []string{"2026-07-28"}) {
		t.Fatalf("supportedVersions = %v, want [2026-07-28]", disc.SupportedVersions)
	}
	toolsCap, ok := disc.Capabilities["tools"].(map[string]any)
	if !ok || len(toolsCap) != 0 {
		t.Fatalf("capabilities.tools = %#v, want empty object {}", disc.Capabilities["tools"])
	}
	info, ok := disc.Meta["io.modelcontextprotocol/serverInfo"].(map[string]any)
	if !ok || info["name"] != "quartermaster-mcp-stdio" || info["version"] != "1.0.0-test" {
		t.Fatalf("_meta serverInfo = %#v", disc.Meta)
	}
	if disc.TTLMs != mcpDiscoverTTLMs {
		t.Fatalf("ttlMs = %d, want %d", disc.TTLMs, mcpDiscoverTTLMs)
	}
	if disc.CacheScope != "private" {
		t.Fatalf("cacheScope = %q, want private", disc.CacheScope)
	}

	// Stateless tools/call works immediately on a brand-new server with zero prior initialize or discover.
	freshSrv := mcpNewTestServer(t, roleInvestigator, defaultConfig(), getenv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
	})
	callResp := mcpRoundTrip(t, freshSrv, mcpTestCallReq(t, 7, mcpProtocolVersion, "qm_run_list", map[string]any{"v": 1}))
	callRes := mcpDecodeToolCallResult(t, callResp)
	if callRes.IsError {
		t.Fatalf("stateless qm_run_list returned error: %s", string(callRes.StructuredContent))
	}
	if string(callResp.ID) != "7" {
		t.Fatalf("response id = %s, want 7", string(callResp.ID))
	}

	// Unsupported protocol version returns JSON-RPC -32022 UnsupportedProtocolVersionError across methods.
	for _, tc := range []struct {
		name   string
		req    []byte
		badVer string
	}{
		{
			name:   "discover old version",
			badVer: "2025-01-01",
			req:    mcpTestReqJSON(t, "v-1", "server/discover", map[string]any{"_meta": mcpTestMeta("2025-01-01")}),
		},
		{
			name:   "tools/list legacy version",
			badVer: "2025-11-25",
			req:    mcpTestReqJSON(t, "v-2", "tools/list", map[string]any{"_meta": mcpTestMeta("2025-11-25")}),
		},
		{
			name:   "tools/call future version",
			badVer: "2099-01-01",
			req:    mcpTestCallReq(t, "v-3", "2099-01-01", "qm_run_list", map[string]any{"v": 1}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := mcpRoundTrip(t, srv, tc.req)
			if resp.Error == nil {
				t.Fatalf("expected -32022 error, got result: %s", string(resp.Result))
			}
			if resp.Error.Code != mcpErrUnsupportedProtocolVersion {
				t.Fatalf("error code = %d, want %d", resp.Error.Code, mcpErrUnsupportedProtocolVersion)
			}
			data, ok := resp.Error.Data.(map[string]any)
			if !ok {
				t.Fatalf("error data = %#v, want object", resp.Error.Data)
			}
			if data["requested"] != tc.badVer {
				t.Fatalf("data.requested = %v, want %q", data["requested"], tc.badVer)
			}
			sup, ok := data["supported"].([]any)
			if !ok || len(sup) != 1 || sup[0] != "2026-07-28" {
				t.Fatalf("data.supported = %#v, want [2026-07-28]", data["supported"])
			}
		})
	}

	// Legacy initialize returns -32601 naming 2026-07-28.
	initResp := mcpRoundTrip(t, srv, mcpTestReqJSON(t, "init-1", "initialize", map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "legacy", "version": "0.1"},
	}))
	if initResp.Error == nil || initResp.Error.Code != mcpErrMethodNotFound {
		t.Fatalf("initialize error = %+v, want -32601", initResp.Error)
	}
	if !strings.Contains(initResp.Error.Message, "2026-07-28") {
		t.Fatalf("initialize message %q should name 2026-07-28", initResp.Error.Message)
	}

	// Missing required _meta fields return -32602.
	for _, tc := range []struct {
		name   string
		params map[string]any
	}{
		{"missing params", nil},
		{"missing _meta", map[string]any{}},
		{"missing protocolVersion", map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/clientCapabilities": map[string]any{}}}},
		{"missing clientCapabilities", map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": mcpProtocolVersion}}},
		{"non-object clientCapabilities", map[string]any{"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    mcpProtocolVersion,
			"io.modelcontextprotocol/clientCapabilities": "bad",
		}}},
		{"non-object clientInfo", map[string]any{"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    mcpProtocolVersion,
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			"io.modelcontextprotocol/clientInfo":         123,
		}}},
	} {
		t.Run("meta_"+tc.name, func(t *testing.T) {
			resp := mcpRoundTrip(t, srv, mcpTestReqJSON(t, "m-1", "server/discover", tc.params))
			if resp.Error == nil || resp.Error.Code != mcpErrInvalidParams {
				t.Fatalf("got %+v, want -32602", resp.Error)
			}
		})
	}

	// Notifications (no id) emit zero stdout output.
	notif := mcpTestReqJSON(t, nil, "notifications/cancelled", map[string]any{"requestId": "x"})
	if raw, ok := srv.HandleLine(context.Background(), notif); ok || len(raw) != 0 {
		t.Fatalf("notification emitted response: ok=%v raw=%q", ok, string(raw))
	}

	// Framing & strict JSON-RPC edge cases: id:null, batch array, bad JSON, invalid UTF-8, duplicate keys, deep nesting.
	for _, tc := range []struct {
		name     string
		line     []byte
		wantCode int
	}{
		{"parse error", []byte(`{"jsonrpc":"2.0",`), mcpErrParse},
		{"invalid utf8", []byte("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\",\xff}"), mcpErrParse},
		{"nul byte", []byte("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\x00\"}"), mcpErrParse},
		{"batch array rejected", []byte(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`), mcpErrInvalidRequest},
		{"id null rejected", []byte(`{"jsonrpc":"2.0","id":null,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`), mcpErrInvalidRequest},
		{"id float rejected", []byte(`{"jsonrpc":"2.0","id":1.5,"method":"ping","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`), mcpErrInvalidRequest},
		{"wrong jsonrpc", []byte(`{"jsonrpc":"1.0","id":1,"method":"ping"}`), mcpErrInvalidRequest},
		{"empty object missing id and jsonrpc", []byte(`{}`), mcpErrInvalidRequest},
		{"missing method without id", []byte(`{"jsonrpc":"2.0"}`), mcpErrInvalidRequest},
		{"wrong jsonrpc without id", []byte(`{"jsonrpc":"1.0","method":"notifications/cancelled"}`), mcpErrInvalidRequest},
		{"duplicate key in envelope", []byte(`{"jsonrpc":"2.0","id":1,"id":2,"method":"ping"}`), mcpErrInvalidRequest},
		{"duplicate key in arguments", []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"qm_run_get","arguments":{"run_id":"run-g-9a1b2c3d4e5f","run_id":"run-g-112233445566"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`), mcpErrInvalidParams},
		{"deep nesting rejected", []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"qm_run_list","arguments":{"a":` + strings.Repeat("[", 40) + strings.Repeat("]", 40) + `},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`), mcpErrInvalidRequest},
	} {
		t.Run("framing_"+tc.name, func(t *testing.T) {
			resp := mcpRoundTrip(t, srv, tc.line)
			if resp.Error == nil || resp.Error.Code != tc.wantCode {
				t.Fatalf("got %+v, want code %d", resp.Error, tc.wantCode)
			}
		})
	}

	// ping succeeds with serverInfo.
	pingResp := mcpRoundTrip(t, srv, mcpTestReqJSON(t, "p-1", "ping", map[string]any{"_meta": mcpTestMeta(mcpProtocolVersion)}))
	if pingResp.Error != nil {
		t.Fatalf("ping error: %+v", pingResp.Error)
	}

	// tools/list rejects non-empty pagination cursor with -32602.
	listBadCursor := mcpRoundTrip(t, srv, mcpTestReqJSON(t, "l-1", "tools/list", map[string]any{
		"cursor": "bogus",
		"_meta":  mcpTestMeta(mcpProtocolVersion),
	}))
	if listBadCursor.Error == nil || listBadCursor.Error.Code != mcpErrInvalidParams {
		t.Fatalf("tools/list bad cursor = %+v, want -32602", listBadCursor.Error)
	}
}

func TestMCPServeOversizedLineRecoversCleanly(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	getenv := mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator)
	srv := mcpNewTestServer(t, roleInvestigator, defaultConfig(), getenv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
	})

	oversized := `{"jsonrpc":"2.0","id":"big","method":"ping","pad":"` + strings.Repeat("a", mcpMaxMessageBytes+1024) + `"}`
	valid := string(mcpTestReqJSON(t, "ok-1", "server/discover", map[string]any{"_meta": mcpTestMeta(mcpProtocolVersion)}))

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(oversized+"\n"+valid+"\n"), &out); err != nil {
		t.Fatalf("Serve returned error: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d response lines, want 2: %q", len(lines), out.String())
	}
	var first, second mcpRPCResp
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("unmarshal first: %v", err)
	}
	if first.Error == nil || first.Error.Code != mcpErrParse {
		t.Fatalf("first response = %+v, want -32700 parse error", first.Error)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("unmarshal second: %v", err)
	}
	if second.Error != nil || string(second.ID) != `"ok-1"` {
		t.Fatalf("second response = %+v, want ok-1 success", second)
	}
}

// ---------------------------------------------------------------------------
// 2. Protocol Errors (-32602) vs Domain Errors (isError: true + qmp/1)

func TestMCPProtocolVsDomainErrorsAndMatchingTextContent(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	copyFixtureTree(t, filepath.Join("testdata", "protocol", "unified", "state"), stateDir)
	// Add a corrupt delegation record to verify domain unavailable mapping.
	corruptDir := filepath.Join(stateDir, "delegations", "dlg-deadbeef0000")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "spec.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	getenv := mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator)
	srv := mcpNewTestServer(t, roleInvestigator, defaultConfig(), getenv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
	})

	// Protocol errors -> JSON-RPC -32602.
	protoCases := []struct {
		name string
		req  []byte
	}{
		{
			name: "unknown tool",
			req:  mcpTestCallReq(t, 1, mcpProtocolVersion, "qm_does_not_exist", map[string]any{}),
		},
		{
			name: "missing name in tools/call",
			req:  mcpTestReqJSON(t, 2, "tools/call", map[string]any{"_meta": mcpTestMeta(mcpProtocolVersion), "arguments": map[string]any{}}),
		},
		{
			name: "non-object arguments",
			req:  mcpTestReqJSON(t, 3, "tools/call", map[string]any{"_meta": mcpTestMeta(mcpProtocolVersion), "name": "qm_run_list", "arguments": []any{1, 2}}),
		},
		{
			name: "unknown top-level params key",
			req:  mcpTestReqJSON(t, 4, "tools/call", map[string]any{"_meta": mcpTestMeta(mcpProtocolVersion), "name": "qm_run_list", "arguments": map[string]any{}, "extra": true}),
		},
		{
			name: "unknown field in arguments",
			req:  mcpTestCallReq(t, 5, mcpProtocolVersion, "qm_run_get", map[string]any{"run_id": "run-g-9a1b2c3d4e5f", "unknown_field": 1}),
		},
		{
			name: "missing required run_id",
			req:  mcpTestCallReq(t, 6, mcpProtocolVersion, "qm_run_get", map[string]any{"v": 1}),
		},
		{
			name: "wrong type for v",
			req:  mcpTestCallReq(t, 7, mcpProtocolVersion, "qm_run_get", map[string]any{"v": "1", "run_id": "run-g-9a1b2c3d4e5f"}),
		},
		{
			name: "wrong type for limit",
			req:  mcpTestCallReq(t, 8, mcpProtocolVersion, "qm_run_list", map[string]any{"limit": "ten"}),
		},
		{
			name: "null run_id rejected",
			req:  mcpTestCallReq(t, 9, mcpProtocolVersion, "qm_run_get", map[string]any{"run_id": nil}),
		},
		{
			name: "nested spoofed actor inside qm_ask option",
			req: mcpTestCallReq(t, 10, mcpProtocolVersion, "qm_ask", map[string]any{
				"question": "Q?",
				"class":    5,
				"options": []any{
					map[string]any{"label": "Yes", "actor": "operator"},
					map[string]any{"label": "No"},
				},
			}),
		},
	}
	for _, spoofField := range []string{"actor", "by", "as", "on_behalf_of", "scope", "class_override", "nonce", "model", "profile"} {
		protoCases = append(protoCases, struct {
			name string
			req  []byte
		}{
			name: "spoofed_" + spoofField,
			req: mcpTestCallReq(t, "spoof-"+spoofField, mcpProtocolVersion, "qm_run_get", map[string]any{
				"v":        1,
				"run_id":   "run-g-9a1b2c3d4e5f",
				spoofField: "operator",
			}),
		})
	}
	for _, tc := range protoCases {
		t.Run("proto_"+tc.name, func(t *testing.T) {
			resp := mcpRoundTrip(t, srv, tc.req)
			if resp.Error == nil || resp.Error.Code != mcpErrInvalidParams {
				t.Fatalf("got resp=%+v err=%+v, want JSON-RPC -32602", string(resp.Result), resp.Error)
			}
		})
	}

	// Domain errors -> resultType:"complete", isError:true, structuredContent + identical minimized JSON TextContent.
	domainCases := []struct {
		name     string
		tool     string
		args     map[string]any
		wantCode qmpCode
	}{
		{
			name:     "unsupported v=2",
			tool:     "qm_run_get",
			args:     map[string]any{"v": 2, "run_id": "run-g-9a1b2c3d4e5f"},
			wantCode: qmpUnsupportedVersion,
		},
		{
			name:     "unsupported v=0",
			tool:     "qm_run_get",
			args:     map[string]any{"v": 0, "run_id": "run-g-9a1b2c3d4e5f"},
			wantCode: qmpUnsupportedVersion,
		},
		{
			name:     "bare legacy dlg id rejected",
			tool:     "qm_run_get",
			args:     map[string]any{"v": 1, "run_id": "dlg-9a1b2c3d4e5f"},
			wantCode: qmpInvalidRequest,
		},
		{
			name:     "bare 64-hex job id rejected",
			tool:     "qm_run_get",
			args:     map[string]any{"v": 1, "run_id": "0a3b2cce5ec63094a6fbea1397c8202f135541d310df2a967e7e5fd39259c92f"},
			wantCode: qmpInvalidRequest,
		},
		{
			name:     "short prefix rejected",
			tool:     "qm_run_get",
			args:     map[string]any{"v": 1, "run_id": "4f8e00"},
			wantCode: qmpInvalidRequest,
		},
		{
			name:     "missing canonical run",
			tool:     "qm_run_get",
			args:     map[string]any{"v": 1, "run_id": "run-g-000000000000"},
			wantCode: qmpNotFound,
		},
		{
			name:     "reserved run-a namespace uniform not_found",
			tool:     "qm_run_get",
			args:     map[string]any{"v": 1, "run_id": "run-a-0123456789abcdef0123456789abcdef"},
			wantCode: qmpNotFound,
		},
		{
			name:     "corrupt store record returns unavailable",
			tool:     "qm_run_get",
			args:     map[string]any{"v": 1, "run_id": "run-g-deadbeef0000"},
			wantCode: qmpUnavailable,
		},
	}
	for _, tc := range domainCases {
		t.Run("domain_"+tc.name, func(t *testing.T) {
			resp := mcpRoundTrip(t, srv, mcpTestCallReq(t, "d-"+tc.name, mcpProtocolVersion, tc.tool, tc.args))
			env := mcpDecodeDomainError(t, resp)
			if env.Error.Code != tc.wantCode {
				t.Fatalf("error code = %q, want %q (msg=%q)", env.Error.Code, tc.wantCode, env.Error.Message)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 3. Exhaustive Functional Role Profile Table Test (operator verbs, wait, mutation tools, forbidden roles)

func TestMCPRoleProfileExhaustiveTable(t *testing.T) {
	cfg := defaultConfig()
	cfg.Roles = map[string]RoleConfig{
		"security-audit": {Brief: roleInvestigator},
	}

	workerTools := []string{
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
	coordinatorTools := []string{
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
	deskTools := []string{
		"qm_decision_get",
		"qm_events_poll",
		"qm_lease_show",
		"qm_obligation_list",
		"qm_run_get",
		"qm_run_list",
		"qm_signal_get",
		"qm_signal_list",
	}

	// Permanently forbidden operator verbs, qm_run_wait, and unexposed mutation tools.
	alwaysForbiddenTools := []string{
		// Operator verbs
		"qm_decision_answer", "decision.answer", "answer",
		"qm_autonomy_set", "qm_autonomy_on", "qm_autonomy_off",
		"qm_autonomy_grant", "qm_autonomy_revoke", "qm_autonomy_level",
		"autonomy.set", "autonomy.grant", "autonomy.revoke",
		"qm_close_operator", "qm_close", "close",
		"qm_plan_approve", "plan.approve",
		"qm_obligation_report", "obligation.report", "qm_ran",
		"qm_tap_links", "tap.links",
		"qm_focus", "qm_board", "qm_exec", "qm_shell", "qm_run_exec",
		// Omitted from MCP forever
		"qm_run_wait", "run.wait",
		// Unexposed write/coordination tools (absent in read-only + ask/milestone surface)
		"qm_run_submit", "run.submit",
		"qm_run_cancel", "run.cancel",
		"qm_run_reply", "run.reply",
		"qm_run_amend", "run.amend",
		"qm_tell", "message.send", "qm_message_send",
		"qm_signal_emit", "signal.emit",
		"qm_lease_acquire", "qm_lease_renew", "qm_lease_release",
		"lease.acquire", "lease.renew", "lease.release",
		"qm_decision_withdraw", "decision.withdraw",
		"qm_run_lookup_by_key",
	}

	profiles := []struct {
		name      string
		getenv    func(string) string
		wantTools []string
		extraDeny []string
	}{
		{
			name:      roleInvestigator,
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator),
			wantTools: workerTools,
		},
		{
			name:      roleReviewer,
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleReviewer),
			wantTools: workerTools,
		},
		{
			name:      roleImplementer,
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142"), // implementer omits QUARTERMASTER_ROLE on dispatch
			wantTools: workerTools,
		},
		{
			name:      roleRollout,
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleRollout),
			wantTools: workerTools,
		},
		{
			name:      roleAutoresearch,
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleAutoresearch),
			wantTools: workerTools,
		},
		{
			name:      "security-audit",
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", "security-audit"),
			wantTools: workerTools,
		},
		{
			name:      mcpProfileCoordinator,
			getenv:    mcpTestEnvMap(layerEnv, layerExec),
			wantTools: coordinatorTools,
			extraDeny: []string{"qm_milestone"},
		},
		{
			name:      mcpProfileDesk,
			getenv:    mcpTestEnvMap(layerEnv, layerDesk),
			wantTools: deskTools,
			extraDeny: []string{"qm_ask", "qm_milestone"},
		},
	}

	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)

	for _, p := range profiles {
		t.Run(p.name, func(t *testing.T) {
			srv := mcpNewTestServer(t, p.name, cfg, p.getenv, func(sc *mcpServerConfig) {
				sc.StateDir = stateDir
			})

			// 1. tools/list returns exact deterministic sorted list with closed schemas.
			listResp := mcpRoundTrip(t, srv, mcpTestReqJSON(t, "list-1", "tools/list", map[string]any{
				"_meta": mcpTestMeta(mcpProtocolVersion),
			}))
			if listResp.Error != nil {
				t.Fatalf("tools/list error: %+v", listResp.Error)
			}
			var listed struct {
				ResultType string         `json:"resultType"`
				Tools      []mcpToolDef   `json:"tools"`
				TTLMs      int64          `json:"ttlMs"`
				CacheScope string         `json:"cacheScope"`
				Meta       map[string]any `json:"_meta"`
			}
			if err := json.Unmarshal(listResp.Result, &listed); err != nil {
				t.Fatalf("unmarshal tools/list: %v", err)
			}
			if listed.ResultType != "complete" || listed.CacheScope != "private" || listed.TTLMs != mcpDiscoverTTLMs {
				t.Fatalf("unexpected tools/list metadata: %+v", listed)
			}
			var gotNames []string
			for _, td := range listed.Tools {
				gotNames = append(gotNames, td.Name)
				if td.InputSchema["type"] != "object" || td.InputSchema["additionalProperties"] != false {
					t.Fatalf("tool %s schema must be closed object: %#v", td.Name, td.InputSchema)
				}
			}
			if !slices.Equal(gotNames, p.wantTools) {
				t.Fatalf("tools/list = %v\nwant:       %v", gotNames, p.wantTools)
			}

			// 2. Direct tools/call on EVERY forbidden / held / profile-excluded tool fails with -32602.
			allDeny := append(slices.Clone(alwaysForbiddenTools), p.extraDeny...)
			for _, tool := range allDeny {
				if slices.Contains(gotNames, tool) {
					t.Fatalf("profile %s advertised forbidden tool %q", p.name, tool)
				}
				resp := mcpRoundTrip(t, srv, mcpTestCallReq(t, "deny-"+tool, mcpProtocolVersion, tool, map[string]any{"v": 1}))
				if resp.Error == nil || resp.Error.Code != mcpErrInvalidParams {
					t.Fatalf("profile %s direct call to %q returned result=%s err=%+v, want -32602",
						p.name, tool, string(resp.Result), resp.Error)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 4. Startup Fail-Closed: verifier, inbox-runner, env mismatches, network flags

func TestMCPStartupFailClosedAndEnvCrossCheck(t *testing.T) {
	cfg := defaultConfig()
	// Even if someone attempts to configure custom roles named verifier or inbox-runner, startup MUST fail closed.
	cfg.Roles = map[string]RoleConfig{
		"verifier":     {Brief: roleInvestigator},
		"inbox-runner": {Brief: roleInvestigator},
		"inbox_runner": {Brief: roleInvestigator},
	}

	failCases := []struct {
		name   string
		args   []string
		getenv func(string) string
	}{
		{
			name:   "verifier profile forbidden",
			args:   []string{"serve", "--profile", "verifier"},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", "verifier"),
		},
		{
			name:   "inbox-runner profile forbidden",
			args:   []string{"serve", "--profile", "inbox-runner"},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", "inbox-runner"),
		},
		{
			name:   "inbox_runner underscore profile forbidden",
			args:   []string{"serve", "--profile", "inbox_runner"},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", "inbox_runner"),
		},
		{
			name:   "QUARTERMASTER_INBOX_RUNNER=1 blocks investigator",
			args:   []string{"serve", "--profile", roleInvestigator},
			getenv: mcpTestEnvMap("QUARTERMASTER_INBOX_RUNNER", "1", "QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator),
		},
		{
			name:   "QUARTERMASTER_INBOX_RUNNER=1 blocks coordinator",
			args:   []string{"serve", "--profile", mcpProfileCoordinator},
			getenv: mcpTestEnvMap("QUARTERMASTER_INBOX_RUNNER", "1", layerEnv, layerExec),
		},
		{
			name:   "QUARTERMASTER_VERIFIER=1 blocks worker",
			args:   []string{"serve", "--profile", roleInvestigator},
			getenv: mcpTestEnvMap("QUARTERMASTER_VERIFIER", "1", "QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator),
		},
		{
			name:   "BEADS_ACTOR=inbox-runner blocks startup",
			args:   []string{"serve", "--profile", roleImplementer},
			getenv: mcpTestEnvMap("BEADS_ACTOR", "inbox-runner", "QUARTERMASTER_BEAD", "work-0142"),
		},
		{
			name:   "BEADS_ACTOR=verifier blocks startup",
			args:   []string{"serve", "--profile", roleImplementer},
			getenv: mcpTestEnvMap("BEADS_ACTOR", "verifier", "QUARTERMASTER_BEAD", "work-0142"),
		},
		{
			name:   "missing --profile flag",
			args:   []string{"serve"},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator),
		},
		{
			name:   "unknown profile",
			args:   []string{"serve", "--profile", "operator"},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", "operator"),
		},
		{
			name:   "uppercase profile rejected",
			args:   []string{"serve", "--profile", "INVESTIGATOR"},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", "INVESTIGATOR"),
		},
		{
			name:   "worker missing QUARTERMASTER_BEAD",
			args:   []string{"serve", "--profile", roleInvestigator},
			getenv: mcpTestEnvMap("QUARTERMASTER_ROLE", roleInvestigator),
		},
		{
			name:   "worker invalid QUARTERMASTER_BEAD",
			args:   []string{"serve", "--profile", roleInvestigator},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "../escape", "QUARTERMASTER_ROLE", roleInvestigator),
		},
		{
			name:   "non-implementer worker missing QUARTERMASTER_ROLE",
			args:   []string{"serve", "--profile", roleReviewer},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142"),
		},
		{
			name:   "worker role mismatch",
			args:   []string{"serve", "--profile", roleInvestigator},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleReviewer),
		},
		{
			name:   "implementer mismatched QUARTERMASTER_ROLE",
			args:   []string{"serve", "--profile", roleImplementer},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleReviewer),
		},
		{
			name:   "worker cannot run under exec layer",
			args:   []string{"serve", "--profile", roleInvestigator},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator, layerEnv, layerExec),
		},
		{
			name:   "coordinator missing exec layer",
			args:   []string{"serve", "--profile", mcpProfileCoordinator},
			getenv: mcpTestEnvMap(),
		},
		{
			name:   "coordinator rejects QUARTERMASTER_BEAD",
			args:   []string{"serve", "--profile", mcpProfileCoordinator},
			getenv: mcpTestEnvMap(layerEnv, layerExec, "QUARTERMASTER_BEAD", "work-0142"),
		},
		{
			name:   "coordinator conflicting layer env",
			args:   []string{"serve", "--profile", mcpProfileCoordinator},
			getenv: mcpTestEnvMap(layerEnv, layerExec, layerEnvLegacy, layerDesk),
		},
		{
			name:   "desk missing desk layer",
			args:   []string{"serve", "--profile", mcpProfileDesk},
			getenv: mcpTestEnvMap(layerEnv, layerExec),
		},
		{
			name:   "desk rejects QUARTERMASTER_BEAD",
			args:   []string{"serve", "--profile", mcpProfileDesk},
			getenv: mcpTestEnvMap(layerEnv, layerDesk, "QUARTERMASTER_BEAD", "work-0142"),
		},
		{
			name:   "network flag --listen rejected",
			args:   []string{"serve", "--profile", roleInvestigator, "--listen", "127.0.0.1:9999"},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator),
		},
		{
			name:   "spoof flag --by rejected",
			args:   []string{"serve", "--profile", roleInvestigator, "--by", "human"},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator),
		},
		{
			name:   "unknown subcommand answer rejected",
			args:   []string{"answer", "work-0142", "1"},
			getenv: mcpTestEnvMap(),
		},
		{
			name:   "positional arg on serve rejected",
			args:   []string{"serve", "--profile", roleInvestigator, "extra"},
			getenv: mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator),
		},
	}

	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			env := mcpCmdEnv{
				Cfg:    cfg,
				Stdin:  strings.NewReader(""),
				Stdout: &out,
				Stderr: io.Discard,
				Getenv: tc.getenv,
			}
			err := mcpCmd(env, tc.args)
			if err == nil {
				t.Fatalf("expected startup failure, got nil (stdout=%q)", out.String())
			}
			if out.Len() != 0 {
				t.Fatalf("startup failure must emit zero bytes on stdout, got %q", out.String())
			}
		})
	}

	// Legacy QUARTERMASTER_COORDINATOR_LAYER=exec works for --profile coordinator.
	if p, err := resolveMCPProfile(cfg, mcpProfileCoordinator, mcpTestEnvMap(layerEnvLegacy, layerExec)); err != nil {
		t.Fatalf("legacy coordinator layer env should succeed: %v", err)
	} else if p.Kind != mcpProfileKindCoordinator {
		t.Fatalf("kind = %q, want coordinator", p.Kind)
	}
}

// ---------------------------------------------------------------------------
// 5. Scoped Run Reads, Cross-Bead Uniform not_found, Golden Parity & Redaction

func TestMCPRunGetListAndCrossBeadIsolation(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	copyFixtureTree(t, filepath.Join("testdata", "protocol", "unified", "state"), stateDir)

	var scopeDeniedEvents []string
	workerEnv := mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0143", "QUARTERMASTER_ROLE", roleInvestigator)
	workerSrv := mcpNewTestServer(t, roleInvestigator, defaultConfig(), workerEnv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.InstallationLineage = "inst-local-0000000000000001"
		sc.JournalScopeDenied = func(bead, tool, detail string) {
			scopeDeniedEvents = append(scopeDeniedEvents, bead+":"+tool+":"+detail)
		}
	})

	// Own-bead qm_run_get matches golden agent projection structurally AND textually.
	ownResp := mcpRoundTrip(t, workerSrv, mcpTestCallReq(t, "g-1", mcpProtocolVersion, "qm_run_get", map[string]any{
		"v":      1,
		"run_id": "run-g-112233445566",
	}))
	ownRes := mcpDecodeToolCallResult(t, ownResp)
	if ownRes.IsError {
		t.Fatalf("own qm_run_get failed: %s", string(ownRes.StructuredContent))
	}
	var gotEnv WorkRunEnvelope
	if err := json.Unmarshal(ownRes.StructuredContent, &gotEnv); err != nil {
		t.Fatalf("unmarshal WorkRunEnvelope: %v", err)
	}
	assertJSONMatchesGolden(t, gotEnv, filepath.Join("testdata", "protocol", "unified", "golden", "run_goal_done_amended_agent.json"))

	// Own-bead verb job (run-v-*) succeeds; foreign-bead verb job returns uniform not_found.
	ownVerbResp := mcpRoundTrip(t, workerSrv, mcpTestCallReq(t, "gv-1", mcpProtocolVersion, "qm_run_get", map[string]any{
		"v":      1,
		"run_id": "run-v-66075f8a4fc9e3847a7b74dda3460bd6b49198539181b30c6b65155c4bcf7aec",
	}))
	ownVerbRes := mcpDecodeToolCallResult(t, ownVerbResp)
	if ownVerbRes.IsError || !strings.Contains(ownVerbRes.Content[0].Text, `"run_kind":"verb"`) {
		t.Fatalf("own verb qm_run_get unexpected result: %s", ownVerbRes.Content[0].Text)
	}
	foreignVerbResp := mcpRoundTrip(t, workerSrv, mcpTestCallReq(t, "gv-2", mcpProtocolVersion, "qm_run_get", map[string]any{
		"v":      1,
		"run_id": "run-v-0a3b2cce5ec63094a6fbea1397c8202f135541d310df2a967e7e5fd39259c92f",
	}))
	if errEnv := mcpDecodeDomainError(t, foreignVerbResp); errEnv.Error.Code != qmpNotFound {
		t.Fatalf("foreign verb qm_run_get code = %q, want not_found", errEnv.Error.Code)
	}

	// Cross-bead qm_run_get (work-0142's run from work-0143 worker) returns uniform not_found identical to absent run,
	// and journals SCOPE_DENIED internally.
	foreignResp := mcpRoundTrip(t, workerSrv, mcpTestCallReq(t, "g-2", mcpProtocolVersion, "qm_run_get", map[string]any{
		"v":      1,
		"run_id": "run-g-9a1b2c3d4e5f",
	}))
	foreignErr := mcpDecodeDomainError(t, foreignResp)
	if foreignErr.Error.Code != qmpNotFound {
		t.Fatalf("foreign qm_run_get code = %q, want not_found", foreignErr.Error.Code)
	}
	absentResp := mcpRoundTrip(t, workerSrv, mcpTestCallReq(t, "g-3", mcpProtocolVersion, "qm_run_get", map[string]any{
		"v":      1,
		"run_id": "run-g-ffffffffffff",
	}))
	absentErr := mcpDecodeDomainError(t, absentResp)
	if absentErr.Error.Code != qmpNotFound {
		t.Fatalf("absent qm_run_get code = %q, want not_found", absentErr.Error.Code)
	}
	if strings.Contains(foreignErr.Error.Message, "work-0142") || len(foreignErr.Error.Details) != 0 {
		t.Fatalf("foreign error must not leak foreign bead or details: %+v", foreignErr.Error)
	}
	if len(scopeDeniedEvents) != 2 || !strings.Contains(scopeDeniedEvents[1], "work-0143:qm_run_get:") {
		t.Fatalf("expected 2 internal SCOPE_DENIED events (goal + verb), got %v", scopeDeniedEvents)
	}

	// Regression: foreign-bead runs with valid spec/job.json but corrupt/missing
	// events.jsonl or corrupt hold file MUST return uniform not_found (zero
	// cross-bead corruption or existence oracle).
	corruptForeignGoalDir := filepath.Join(stateDir, "delegations", "dlg-abcdef123456")
	if err := os.MkdirAll(corruptForeignGoalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptForeignGoalDir, "spec.json"), []byte(`{
		"version": 1,
		"id": "dlg-abcdef123456",
		"key": "foreign-corrupt-goal",
		"goal": "Foreign goal with corrupt events",
		"bead": "work-0142",
		"created_by": "desk",
		"created_at": "2026-12-06T02:08:00Z"
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptForeignGoalDir, "events.jsonl"), []byte("{torn-json-line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Also corrupt work-0142's hold file and events on a foreign verb job targeting work-0144.
	if err := os.MkdirAll(filepath.Join(stateDir, "jobs", "holds"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "jobs", "holds", "work-0144.json"), []byte("{corrupt-hold"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "jobs", "0a3b2cce5ec63094a6fbea1397c8202f135541d310df2a967e7e5fd39259c92f", "events.jsonl"), []byte("{torn-job-event\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	corruptForeignGoalResp := mcpRoundTrip(t, workerSrv, mcpTestCallReq(t, "gc-1", mcpProtocolVersion, "qm_run_get", map[string]any{
		"v":      1,
		"run_id": "run-g-abcdef123456",
	}))
	corruptForeignGoalErr := mcpDecodeDomainError(t, corruptForeignGoalResp)
	if corruptForeignGoalErr.Error.Code != qmpNotFound || len(corruptForeignGoalErr.Error.Details) != 0 {
		t.Fatalf("corrupt foreign goal leaked non-uniform error: %+v", corruptForeignGoalErr.Error)
	}
	corruptForeignVerbResp := mcpRoundTrip(t, workerSrv, mcpTestCallReq(t, "gc-2", mcpProtocolVersion, "qm_run_get", map[string]any{
		"v":      1,
		"run_id": "run-v-0a3b2cce5ec63094a6fbea1397c8202f135541d310df2a967e7e5fd39259c92f",
	}))
	corruptForeignVerbErr := mcpDecodeDomainError(t, corruptForeignVerbResp)
	if corruptForeignVerbErr.Error.Code != qmpNotFound || len(corruptForeignVerbErr.Error.Details) != 0 {
		t.Fatalf("corrupt foreign verb leaked non-uniform error: %+v", corruptForeignVerbErr.Error)
	}
	if len(scopeDeniedEvents) != 4 {
		t.Fatalf("expected 4 internal SCOPE_DENIED events (including corrupt foreign goal+verb), got %v", scopeDeniedEvents)
	}

	// Clean up corrupt fixture mutations before running fleet list below.
	if err := os.RemoveAll(corruptForeignGoalDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(stateDir, "jobs", "holds", "work-0144.json")); err != nil {
		t.Fatal(err)
	}
	copyFixtureTree(t, filepath.Join("testdata", "protocol", "unified", "state", "jobs", "0a3b2cce5ec63094a6fbea1397c8202f135541d310df2a967e7e5fd39259c92f"),
		filepath.Join(stateDir, "jobs", "0a3b2cce5ec63094a6fbea1397c8202f135541d310df2a967e7e5fd39259c92f"))

	// Worker qm_run_list returns ONLY own bead's runs and rejects foreign bead filter.
	listResp := mcpRoundTrip(t, workerSrv, mcpTestCallReq(t, "l-1", mcpProtocolVersion, "qm_run_list", map[string]any{"v": 1}))
	listRes := mcpDecodeToolCallResult(t, listResp)
	if listRes.IsError {
		t.Fatalf("qm_run_list error: %s", string(listRes.StructuredContent))
	}
	var listEnv WorkRunListEnvelope
	if err := json.Unmarshal(listRes.StructuredContent, &listEnv); err != nil {
		t.Fatalf("unmarshal WorkRunListEnvelope: %v", err)
	}
	if len(listEnv.Runs) == 0 {
		t.Fatal("expected work-0143 runs in qm_run_list")
	}
	for _, r := range listEnv.Runs {
		if r.Bead != "work-0143" {
			t.Fatalf("worker qm_run_list leaked foreign run %s (bead=%s)", r.RunID, r.Bead)
		}
		if strings.Contains(listRes.Content[0].Text, "/tap/") {
			t.Fatalf("qm_run_list leaked /tap/ URL: %s", listRes.Content[0].Text)
		}
	}

	badFilterResp := mcpRoundTrip(t, workerSrv, mcpTestCallReq(t, "l-2", mcpProtocolVersion, "qm_run_list", map[string]any{
		"v":    1,
		"bead": "work-0142",
	}))
	badFilterErr := mcpDecodeDomainError(t, badFilterResp)
	if badFilterErr.Error.Code != qmpNotAuthorized {
		t.Fatalf("foreign bead filter code = %q, want not_authorized", badFilterErr.Error.Code)
	}

	// Fleet profile (coordinator) can observe both beads, still under WorkProjectionAgent redactions.
	coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, defaultConfig(), mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
	})
	fleetResp := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "f-1", mcpProtocolVersion, "qm_run_list", map[string]any{"v": 1}))
	fleetRes := mcpDecodeToolCallResult(t, fleetResp)
	var fleetEnv WorkRunListEnvelope
	if err := json.Unmarshal(fleetRes.StructuredContent, &fleetEnv); err != nil {
		t.Fatalf("unmarshal fleet list: %v", err)
	}
	seenBeads := map[string]bool{}
	for _, r := range fleetEnv.Runs {
		seenBeads[r.Bead] = true
	}
	if !seenBeads["work-0142"] || !seenBeads["work-0143"] {
		t.Fatalf("coordinator fleet list missing expected beads: %v", seenBeads)
	}
	if strings.Contains(fleetRes.Content[0].Text, "/tap/") {
		t.Fatalf("coordinator fleet list leaked /tap/ URL")
	}
}

// ---------------------------------------------------------------------------
// 6. Scoped Events Poll (Confidential cur1.* Cursors, Isolation, TTL Expiry)

func TestMCPEventsPollScopedCursors(t *testing.T) {
	stateDir := setupEventLogTestEnv(t)
	now := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	// Seed events for two different beads, including a /tap/ token that must be sanitized.
	for _, ev := range []qmpEvent{
		{
			V:        qmpVersion,
			Kind:     qmpEventSignalSet,
			At:       now,
			Audience: []string{"coordinator", "worker"},
			Subject:  qmpSubject{Bead: "work-0142"},
			Text:     "ready check http://control-host.example.ts.net:8642/tap/secret-bearer-token",
		},
		{
			V:        qmpVersion,
			Kind:     qmpEventSignalSet,
			At:       now.Add(time.Second),
			Audience: []string{"coordinator", "worker"},
			Subject:  qmpSubject{Bead: "work-0143"},
			Text:     "foreign secret milestone",
		},
	} {
		if _, err := eventLogAppend(ev); err != nil {
			t.Fatalf("eventLogAppend: %v", err)
		}
	}

	w1Env := mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator)
	w1Srv := mcpNewTestServer(t, roleInvestigator, defaultConfig(), w1Env, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = clock
	})
	w1ReviewerSrv := mcpNewTestServer(t, roleReviewer, defaultConfig(),
		mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleReviewer), func(sc *mcpServerConfig) {
			sc.StateDir = stateDir
			sc.Now = clock
		})
	w2Srv := mcpNewTestServer(t, roleInvestigator, defaultConfig(),
		mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0143", "QUARTERMASTER_ROLE", roleInvestigator), func(sc *mcpServerConfig) {
			sc.StateDir = stateDir
			sc.Now = clock
		})

	// Initial poll gets ONLY work-0142 events, confidential cur1.* cursor, zero raw seq, zero /tap/.
	p1Resp := mcpRoundTrip(t, w1Srv, mcpTestCallReq(t, "e-1", mcpProtocolVersion, "qm_events_poll", map[string]any{"v": 1}))
	p1Res := mcpDecodeToolCallResult(t, p1Resp)
	if p1Res.IsError {
		t.Fatalf("qm_events_poll error: %s", string(p1Res.StructuredContent))
	}
	if strings.Contains(p1Res.Content[0].Text, "/tap/") || strings.Contains(p1Res.Content[0].Text, "latest_seq") || strings.Contains(p1Res.Content[0].Text, "work-0143") {
		t.Fatalf("qm_events_poll leaked forbidden data: %s", p1Res.Content[0].Text)
	}
	var page1 ScopedEventPage
	if err := json.Unmarshal(p1Res.StructuredContent, &page1); err != nil {
		t.Fatalf("unmarshal ScopedEventPage: %v", err)
	}
	if len(page1.Events) != 1 || page1.Events[0].Subject.Bead != "work-0142" {
		t.Fatalf("expected 1 work-0142 event, got %+v", page1.Events)
	}
	if !strings.HasPrefix(page1.NextCursor, cursorPrefix) {
		t.Fatalf("next_cursor = %q, want %s prefix", page1.NextCursor, cursorPrefix)
	}

	// Resuming with next_cursor advances cleanly and returns empty slice (not null).
	p2Resp := mcpRoundTrip(t, w1Srv, mcpTestCallReq(t, "e-2", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":      1,
		"cursor": page1.NextCursor,
	}))
	p2Res := mcpDecodeToolCallResult(t, p2Resp)
	var page2 ScopedEventPage
	if err := json.Unmarshal(p2Res.StructuredContent, &page2); err != nil {
		t.Fatalf("unmarshal page2: %v", err)
	}
	if len(page2.Events) != 0 {
		t.Fatalf("expected 0 new events, got %d", len(page2.Events))
	}

	// Cross-bead cursor replay -> not_authorized.
	crossBead := mcpRoundTrip(t, w2Srv, mcpTestCallReq(t, "e-3", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":      1,
		"cursor": page1.NextCursor,
	}))
	if errEnv := mcpDecodeDomainError(t, crossBead); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-bead cursor code = %q, want not_authorized", errEnv.Error.Code)
	}

	// Cross-role cursor replay (investigator cursor replayed on reviewer) -> not_authorized.
	crossRole := mcpRoundTrip(t, w1ReviewerSrv, mcpTestCallReq(t, "e-4", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":      1,
		"cursor": page1.NextCursor,
	}))
	if errEnv := mcpDecodeDomainError(t, crossRole); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-role cursor code = %q, want not_authorized", errEnv.Error.Code)
	}

	// Foreign bead filter -> not_authorized.
	badBead := mcpRoundTrip(t, w1Srv, mcpTestCallReq(t, "e-5", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":    1,
		"bead": "work-0143",
	}))
	if errEnv := mcpDecodeDomainError(t, badBead); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("foreign bead filter code = %q, want not_authorized", errEnv.Error.Code)
	}

	// Malformed/tampered cursor -> cursor_invalid.
	tampered := mcpRoundTrip(t, w1Srv, mcpTestCallReq(t, "e-6", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":      1,
		"cursor": "cur1.not-valid-base64!!!",
	}))
	if errEnv := mcpDecodeDomainError(t, tampered); errEnv.Error.Code != qmpCursorInvalid {
		t.Fatalf("tampered cursor code = %q, want cursor_invalid", errEnv.Error.Code)
	}

	// Filter mismatch on cursor -> cursor_invalid.
	mismatch := mcpRoundTrip(t, w1Srv, mcpTestCallReq(t, "e-7", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":      1,
		"cursor": page1.NextCursor,
		"kinds":  []string{"lease.acquired"},
	}))
	if errEnv := mcpDecodeDomainError(t, mismatch); errEnv.Error.Code != qmpCursorInvalid {
		t.Fatalf("filter mismatch code = %q, want cursor_invalid", errEnv.Error.Code)
	}

	// Expired cursor (TTL > 10m) -> cursor_expired with resnapshot_required: true.
	now = now.Add(cursorMaxTTL + time.Second)
	expired := mcpRoundTrip(t, w1Srv, mcpTestCallReq(t, "e-8", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":      1,
		"cursor": page1.NextCursor,
	}))
	expErr := mcpDecodeDomainError(t, expired)
	if expErr.Error.Code != qmpCursorExpired {
		t.Fatalf("expired cursor code = %q, want cursor_expired", expErr.Error.Code)
	}
	if expErr.Error.Details["resnapshot_required"] != true {
		t.Fatalf("expired cursor details = %+v, want resnapshot_required=true", expErr.Error.Details)
	}

	// Explicit limit=0 fails closed matching inputSchema minimum=1.
	zeroLim := mcpRoundTrip(t, w1Srv, mcpTestCallReq(t, "e-9", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":     1,
		"limit": 0,
	}))
	if errEnv := mcpDecodeDomainError(t, zeroLim); errEnv.Error.Code != qmpInvalidRequest {
		t.Fatalf("limit=0 code = %q, want invalid_request", errEnv.Error.Code)
	}

	// Invalid bead filter syntax returns invalid_request consistently (before scope checks).
	invalidBead := mcpRoundTrip(t, w1Srv, mcpTestCallReq(t, "e-10", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":    1,
		"bead": "../escape",
	}))
	if errEnv := mcpDecodeDomainError(t, invalidBead); errEnv.Error.Code != qmpInvalidRequest {
		t.Fatalf("invalid bead syntax code = %q, want invalid_request", errEnv.Error.Code)
	}
}

func TestMCPEventsPollWorkerExcludesMultiBeadNotifyAndPaginatesCleanly(t *testing.T) {
	stateDir := setupEventLogTestEnv(t)
	now := time.Date(2026, 12, 6, 3, 30, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	// Seed interleaved events:
	// 1) work-0142 signal
	// 2) multi-bead device notify.needs_me stamped with Subject.Bead=work-0142
	//    containing work-0143 PR/summary/fleet counts inside NotifyEnvelope!
	// 3) non-device notify.* event stamped with Subject.Bead=work-0142
	// 4) second work-0142 signal
	if _, err := eventLogAppend(qmpEvent{
		V:        qmpVersion,
		Kind:     qmpEventSignalSet,
		At:       now,
		Audience: []string{"coordinator"},
		Subject:  qmpSubject{Bead: "work-0142"},
		Text:     "first work-0142 signal",
	}); err != nil {
		t.Fatalf("append ev 1: %v", err)
	}

	cls := 7
	multiNotify := notifyEnvelopeToQMPEvent(NotifyEnvelope{
		Version: notifyEnvelopeVersion,
		Event:   "needs_me",
		At:      now.Add(time.Second).Format(time.RFC3339),
		Title:   "2 beads need attention (work-0142, work-0143)",
		Body:    "work-0143 PR #999 secret rollout summary",
		Items: []NotifyItem{
			{Bead: "work-0142", Reason: "needs_me", Summary: "Own task"},
			{Bead: "work-0143", Reason: "needs_me", Summary: "Foreign secret task PR #999", PR: "https://github.com/example/service-api/pull/999", Class: &cls},
		},
	})
	if multiNotify.Subject.Bead != "work-0142" {
		t.Fatalf("expected multi-bead notify stamped with Items[0].Bead=work-0142, got %q", multiNotify.Subject.Bead)
	}
	if _, err := eventLogAppend(multiNotify); err != nil {
		t.Fatalf("append multi-bead notify: %v", err)
	}
	if _, err := eventLogAppend(qmpEvent{
		V:        qmpVersion,
		Kind:     "notify.digest",
		At:       now.Add(2 * time.Second),
		Audience: []string{"coordinator"},
		Subject:  qmpSubject{Bead: "work-0142"},
		Text:     "fleet digest mentioning work-0143",
	}); err != nil {
		t.Fatalf("append notify.digest: %v", err)
	}
	if _, err := eventLogAppend(qmpEvent{
		V:        qmpVersion,
		Kind:     qmpEventSignalSet,
		At:       now.Add(3 * time.Second),
		Audience: []string{"coordinator"},
		Subject:  qmpSubject{Bead: "work-0142"},
		Text:     "second work-0142 signal",
	}); err != nil {
		t.Fatalf("append ev 4: %v", err)
	}

	wSrv := mcpNewTestServer(t, roleInvestigator, defaultConfig(),
		mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator),
		func(sc *mcpServerConfig) {
			sc.StateDir = stateDir
			sc.Now = clock
		})

	// Explicit device audience or notify.* kind filters fail closed with not_authorized.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"device audience", map[string]any{"v": 1, "audiences": []string{"device"}}},
		{"notify wildcard", map[string]any{"v": 1, "kinds": []string{"notify.*"}}},
		{"notify concrete", map[string]any{"v": 1, "kinds": []string{"notify.needs_me"}}},
	} {
		t.Run("deny_"+tc.name, func(t *testing.T) {
			resp := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "n-deny", mcpProtocolVersion, "qm_events_poll", tc.args))
			if errEnv := mcpDecodeDomainError(t, resp); errEnv.Error.Code != qmpNotAuthorized {
				t.Fatalf("code = %q, want not_authorized", errEnv.Error.Code)
			}
		})
	}

	// Paginate with limit=1 across the interleaved stream:
	// Page 1 -> ev 1 (has_more=true), Page 2 -> ev 4 (has_more=false), Page 3 -> empty.
	// Neither multi-bead notify.* event nor work-0143 ever appears.
	r1 := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "p1", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v": 1, "limit": 1,
	})))
	if strings.Contains(r1.Content[0].Text, "work-0143") || strings.Contains(r1.Content[0].Text, "notify.") {
		t.Fatalf("page 1 leaked foreign/notify data: %s", r1.Content[0].Text)
	}
	var pg1 ScopedEventPage
	if err := json.Unmarshal(r1.StructuredContent, &pg1); err != nil {
		t.Fatalf("unmarshal pg1: %v", err)
	}
	if len(pg1.Events) != 1 || pg1.Events[0].Text != "first work-0142 signal" || !pg1.HasMore {
		t.Fatalf("unexpected page 1: %+v", pg1)
	}

	r2 := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "p2", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v": 1, "limit": 1, "cursor": pg1.NextCursor,
	})))
	if strings.Contains(r2.Content[0].Text, "work-0143") || strings.Contains(r2.Content[0].Text, "notify.") {
		t.Fatalf("page 2 leaked foreign/notify data: %s", r2.Content[0].Text)
	}
	var pg2 ScopedEventPage
	if err := json.Unmarshal(r2.StructuredContent, &pg2); err != nil {
		t.Fatalf("unmarshal pg2: %v", err)
	}
	if len(pg2.Events) != 1 || pg2.Events[0].Text != "second work-0142 signal" || pg2.HasMore {
		t.Fatalf("unexpected page 2 (must skip notify.* without phantom has_more): %+v", pg2)
	}

	r3 := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "p3", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v": 1, "limit": 1, "cursor": pg2.NextCursor,
	})))
	var pg3 ScopedEventPage
	if err := json.Unmarshal(r3.StructuredContent, &pg3); err != nil {
		t.Fatalf("unmarshal pg3: %v", err)
	}
	if len(pg3.Events) != 0 || pg3.HasMore {
		t.Fatalf("expected empty caught-up page 3, got %+v", pg3)
	}

	// Trailing multi-bead notify.* after last safe event must NOT cause phantom has_more=true.
	if _, err := eventLogAppend(multiNotify); err != nil {
		t.Fatalf("append trailing notify: %v", err)
	}
	r4 := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "p4", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v": 1, "limit": 1, "cursor": pg3.NextCursor,
	})))
	var pg4 ScopedEventPage
	if err := json.Unmarshal(r4.StructuredContent, &pg4); err != nil {
		t.Fatalf("unmarshal pg4: %v", err)
	}
	if len(pg4.Events) != 0 || pg4.HasMore || strings.Contains(r4.Content[0].Text, "work-0143") {
		t.Fatalf("trailing notify leaked or set has_more: %+v", pg4)
	}
}

// ---------------------------------------------------------------------------
// 7. qm_ask Golden Parity with card ask + Safe Non-Secret /inbox URL

func TestMCPAskGoldenParityAndSafeInboxURL(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 2, 15, 0, 0, time.UTC)
	cfg := defaultConfig()
	cfg.Tap.Enabled = true

	// Store A: CLI `card ask`.
	dirA := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dirA)
	storeA := newFakeCardStore(Bead{ID: "work-0142", Status: StatusInProgress})
	storeA.now = fixedNow
	cardJSON := `{
		"question": "Approve staging deployment of service-api?",
		"details": "All checks passed on head 7c9e2a1f.",
		"class": 6,
		"class_reason": "non-prod infrastructure apply",
		"recommendation": {"option": 1, "rationale": "preview matches expectation"},
		"options": [
			{"label": "Approve apply", "description": "Proceed with staged rollout"},
			{"label": "Hold", "description": "Keep parked for manual review"}
		],
		"evidence": {
			"pr_url": "https://github.com/example/service-api/pull/88",
			"plan_digest": "sha256:0123456789abcdef",
			"run_urls": ["https://github.com/example/service-api/actions/runs/42"],
			"links": [{"label": "PR", "url": "https://github.com/example/service-api/pull/88"}]
		}
	}`
	var cliOut bytes.Buffer
	if err := cardCmd(cfg, storeA.env(), []string{"ask", "work-0142", "--file", "-", "--json"}, strings.NewReader(cardJSON), &cliOut); err != nil {
		t.Fatalf("card ask failed: %v", err)
	}
	rawCardA, err := os.ReadFile(filepath.Join(dirA, "cards", "work-0142", "question.json"))
	if err != nil {
		t.Fatalf("read card A: %v", err)
	}

	// Store B: MCP `qm_ask`.
	dirB := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dirB)
	storeB := newFakeCardStore(Bead{ID: "work-0142", Status: StatusInProgress}, Bead{ID: "work-0143", Status: StatusInProgress})
	storeB.now = fixedNow

	workerEnv := mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleImplementer)
	srv := mcpNewTestServer(t, roleImplementer, cfg, workerEnv, func(sc *mcpServerConfig) {
		sc.StateDir = dirB
		sc.Now = func() time.Time { return fixedNow }
		sc.CardEnv = storeB.env()
		sc.InboxURL = func(Config) (string, error) {
			return "http://control-host.example.ts.net:8642/inbox", nil
		}
	})

	askArgs := map[string]any{
		"v":            1,
		"question":     "Approve staging deployment of service-api?",
		"details":      "All checks passed on head 7c9e2a1f.",
		"class":        6,
		"class_reason": "non-prod infrastructure apply",
		"recommendation": map[string]any{
			"option":    1,
			"rationale": "preview matches expectation",
		},
		"options": []any{
			map[string]any{"label": "Approve apply", "description": "Proceed with staged rollout"},
			map[string]any{"label": "Hold", "description": "Keep parked for manual review"},
		},
		"evidence": map[string]any{
			"pr_url":      "https://github.com/example/service-api/pull/88",
			"plan_digest": "sha256:0123456789abcdef",
			"run_urls":    []any{"https://github.com/example/service-api/actions/runs/42"},
			"links":       []any{map[string]any{"label": "PR", "url": "https://github.com/example/service-api/pull/88"}},
		},
	}
	resp := mcpRoundTrip(t, srv, mcpTestCallReq(t, "ask-1", mcpProtocolVersion, "qm_ask", askArgs))
	res := mcpDecodeToolCallResult(t, resp)
	if res.IsError {
		t.Fatalf("qm_ask failed: %s", string(res.StructuredContent))
	}

	// Golden parity check: question.json, mirrored bead note, and bead status are byte-for-byte identical.
	rawCardB, err := os.ReadFile(filepath.Join(dirB, "cards", "work-0142", "question.json"))
	if err != nil {
		t.Fatalf("read card B: %v", err)
	}
	if !bytes.Equal(rawCardA, rawCardB) {
		t.Fatalf("qm_ask question.json differs from card ask:\n--- card ask ---\n%s\n--- qm_ask ---\n%s", string(rawCardA), string(rawCardB))
	}
	if !slices.Equal(storeA.notes["work-0142"], storeB.notes["work-0142"]) {
		t.Fatalf("mirrored bead notes differ:\n  card ask: %q\n  qm_ask:   %q", storeA.notes["work-0142"], storeB.notes["work-0142"])
	}
	if storeB.beads["work-0142"].Status != StatusNeedsMe {
		t.Fatalf("bead status = %q, want needs_me", storeB.beads["work-0142"].Status)
	}

	// Response envelope check: non-secret /inbox URL only, receipt_id is null, never /tap/.
	var out struct {
		V             int    `json:"v"`
		Kind          string `json:"kind"`
		State         string `json:"state"`
		WaitKind      string `json:"wait_kind"`
		ReviewURL     string `json:"review_url"`
		Authorization struct {
			Status    string  `json:"status"`
			ReceiptID *string `json:"receipt_id"`
		} `json:"authorization"`
		Card QuestionCard `json:"card"`
	}
	if err := json.Unmarshal(res.StructuredContent, &out); err != nil {
		t.Fatalf("unmarshal ask output: %v", err)
	}
	if out.State != "open" || out.WaitKind != WorkWaitApprovalRequired {
		t.Fatalf("state=%q wait_kind=%q", out.State, out.WaitKind)
	}
	if out.ReviewURL != "http://control-host.example.ts.net:8642/inbox" {
		t.Fatalf("review_url = %q, want non-secret /inbox URL", out.ReviewURL)
	}
	if strings.Contains(res.Content[0].Text, "/tap/") {
		t.Fatalf("qm_ask response leaked /tap/ URL: %s", res.Content[0].Text)
	}
	if out.Authorization.Status != "requested" || out.Authorization.ReceiptID != nil {
		t.Fatalf("authorization = %+v, want requested with null receipt_id", out.Authorization)
	}

	// Defense-in-depth: even if InboxURL hook returns a /tap/<token> URL, qm_ask MUST strip it.
	badInboxSrv := mcpNewTestServer(t, roleImplementer, cfg, workerEnv, func(sc *mcpServerConfig) {
		sc.StateDir = dirB
		sc.Now = func() time.Time { return fixedNow }
		sc.CardEnv = storeB.env()
		sc.InboxURL = func(Config) (string, error) {
			return "http://control-host.example.ts.net:8642/tap/secret-token-1234", nil
		}
	})
	badInboxResp := mcpRoundTrip(t, badInboxSrv, mcpTestCallReq(t, "ask-2", mcpProtocolVersion, "qm_ask", askArgs))
	badInboxRes := mcpDecodeToolCallResult(t, badInboxResp)
	if strings.Contains(badInboxRes.Content[0].Text, "/tap/") {
		t.Fatalf("qm_ask leaked /tap/ URL from inbox provider: %s", badInboxRes.Content[0].Text)
	}

	// Reject /tap/ or javascript: URLs supplied in evidence.
	for _, badURL := range []string{
		"http://control-host.example.ts.net:8642/tap/secret",
		"javascript:alert(1)",
		"https://user:pass@example.com/pr/1",
	} {
		badEvArgs := map[string]any{
			"v":        1,
			"question": "Check link?",
			"class":    5,
			"options":  []any{map[string]any{"label": "Yes"}, map[string]any{"label": "No"}},
			"evidence": map[string]any{"links": []any{map[string]any{"label": "bad", "url": badURL}}},
		}
		badEvResp := mcpRoundTrip(t, srv, mcpTestCallReq(t, "ask-badurl", mcpProtocolVersion, "qm_ask", badEvArgs))
		if errEnv := mcpDecodeDomainError(t, badEvResp); errEnv.Error.Code != qmpInvalidRequest {
			t.Fatalf("bad url %q code = %q, want invalid_request", badURL, errEnv.Error.Code)
		}
	}

	// Worker cross-bead qm_ask fails with not_authorized and writes zero files.
	crossAskArgs := map[string]any{
		"v":        1,
		"bead":     "work-0143",
		"question": "Foreign ask?",
		"class":    5,
		"options":  []any{map[string]any{"label": "Yes"}, map[string]any{"label": "No"}},
	}
	crossResp := mcpRoundTrip(t, srv, mcpTestCallReq(t, "ask-cross", mcpProtocolVersion, "qm_ask", crossAskArgs))
	if errEnv := mcpDecodeDomainError(t, crossResp); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-bead qm_ask code = %q, want not_authorized", errEnv.Error.Code)
	}
	if _, err := os.Stat(filepath.Join(dirB, "cards", "work-0143", "question.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cross-bead qm_ask wrote foreign card: err=%v", err)
	}

	// Coordinator can call qm_ask with explicit bead, and omitting bead returns -32602.
	coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, cfg, mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = dirB
		sc.Now = func() time.Time { return fixedNow }
		sc.CardEnv = storeB.env()
	})
	coordNoBead := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "ask-c1", mcpProtocolVersion, "qm_ask", map[string]any{
		"v":        1,
		"question": "Missing bead?",
		"class":    5,
		"options":  []any{map[string]any{"label": "Yes"}, map[string]any{"label": "No"}},
	}))
	if coordNoBead.Error == nil || coordNoBead.Error.Code != mcpErrInvalidParams {
		t.Fatalf("coordinator qm_ask without bead = %+v, want -32602", coordNoBead.Error)
	}
	coordAsk := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "ask-c2", mcpProtocolVersion, "qm_ask", crossAskArgs))
	coordRes := mcpDecodeToolCallResult(t, coordAsk)
	if coordRes.IsError {
		t.Fatalf("coordinator qm_ask failed: %s", string(coordRes.StructuredContent))
	}

	// Closed bead cannot be asked.
	storeB.beads["work-0145"] = Bead{ID: "work-0145", Status: StatusClosed}
	closedAsk := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "ask-closed", mcpProtocolVersion, "qm_ask", map[string]any{
		"v":        1,
		"bead":     "work-0145",
		"question": "Ask closed bead?",
		"class":    5,
		"options":  []any{map[string]any{"label": "Yes"}, map[string]any{"label": "No"}},
	}))
	if errEnv := mcpDecodeDomainError(t, closedAsk); errEnv.Error.Code != qmpInvalidRequest {
		t.Fatalf("closed bead qm_ask code = %q, want invalid_request", errEnv.Error.Code)
	}
}

// ---------------------------------------------------------------------------
// 8. qm_milestone, qm_decision_get, qm_obligation_list, qm_signal_*, qm_lease_show & Revocation

func TestMCPMilestoneReadToolsAndRevocation(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	cfg := defaultConfig()
	cfg.Tap.Enabled = true

	store := newFakeCardStore(
		Bead{
			ID:     "work-0142",
			Status: StatusNeedsMe,
			Notes:  "RUN: kubectl apply -f prod.yaml\nNeeds human confirmation",
		},
		Bead{
			ID:     "work-0143",
			Status: StatusNeedsMe,
			Notes:  "RUN: aws iam update-role\nForeign obligation",
		},
	)
	store.now = fixedNow

	// Seed a question card on work-0142 (with a /tap/ token inside details to verify redaction)
	// and another on work-0143.
	if _, err := writeQuestionCard(cfg, store.env(), "work-0142", questionCardInput{
		Question: "Deploy release? See http://control-host.example.ts.net:8642/tap/secret-leak",
		Class:    func() *int { c := 5; return &c }(),
		Options:  []CardOption{{Label: "Deploy"}, {Label: "Wait"}},
	}, "", "", ""); err != nil {
		t.Fatalf("seed card work-0142: %v", err)
	}
	if _, err := writeQuestionCard(cfg, store.env(), "work-0143", questionCardInput{
		Question: "Foreign question?",
		Class:    func() *int { c := 5; return &c }(),
		Options:  []CardOption{{Label: "A"}, {Label: "B"}},
	}, "", "", ""); err != nil {
		t.Fatalf("seed card work-0143: %v", err)
	}

	// Seed signals and leases on both beads.
	actor1 := qmpActor{Kind: qmpKindWorker, Bead: "work-0142"}
	actor2 := qmpActor{Kind: qmpKindWorker, Bead: "work-0143"}
	if _, _, err := emitSignal(signalEmitRequest{
		V: qmpVersion, Bead: "work-0142", Name: "build", Value: "green",
		Source: signalAsserted, Note: "ok http://control-host.example.ts.net:8642/tap/tok1",
	}, &actor1, fixedNow); err != nil {
		t.Fatalf("emitSignal work-0142: %v", err)
	}
	if _, _, err := emitSignal(signalEmitRequest{
		V: qmpVersion, Bead: "work-0143", Name: "build", Value: "red",
		Source: signalAsserted, Note: "foreign signal",
	}, &actor2, fixedNow); err != nil {
		t.Fatalf("emitSignal work-0143: %v", err)
	}
	if _, err := acquireLease(leaseAcquireRequest{
		V: qmpVersion, Resource: "iac:staging", Bead: "work-0142", TTLSeconds: 1800,
		Purpose: "apply http://control-host.example.ts.net:8642/tap/tok2",
	}, &actor1, fixedNow); err != nil {
		t.Fatalf("acquireLease work-0142: %v", err)
	}
	if _, err := acquireLease(leaseAcquireRequest{
		V: qmpVersion, Resource: "iac:prod", Bead: "work-0143", TTLSeconds: 1800,
		Purpose: "foreign lease",
	}, &actor2, fixedNow); err != nil {
		t.Fatalf("acquireLease work-0143: %v", err)
	}

	revoked := false
	wEnv := mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleRollout)
	wSrv := mcpNewTestServer(t, roleRollout, cfg, wEnv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return fixedNow }
		sc.CardEnv = store.env()
		sc.BeadShow = store.env().show
		sc.BeadList = func() ([]Bead, error) {
			return []Bead{store.beads["work-0142"], store.beads["work-0143"]}, nil
		}
		sc.Recheck = func(context.Context, mcpProfile) error {
			if revoked {
				return errors.New("worker session revoked")
			}
			return nil
		}
	})

	// 1. qm_decision_get (while card is live): own bead returns open + /inbox URL & redacted /tap/; foreign bead -> uniform not_found.
	decResp := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "dec-1", mcpProtocolVersion, "qm_decision_get", map[string]any{"v": 1}))
	decRes := mcpDecodeToolCallResult(t, decResp)
	if decRes.IsError {
		t.Fatalf("qm_decision_get failed: %s", string(decRes.StructuredContent))
	}
	if strings.Contains(decRes.Content[0].Text, "/tap/") {
		t.Fatalf("qm_decision_get leaked /tap/ URL: %s", decRes.Content[0].Text)
	}
	if !strings.Contains(decRes.Content[0].Text, `"state":"open"`) || !strings.Contains(decRes.Content[0].Text, "http://control-host.example.ts.net:8642/inbox") {
		t.Fatalf("qm_decision_get missing open state or safe /inbox review_url: %s", decRes.Content[0].Text)
	}
	decCross := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "dec-2", mcpProtocolVersion, "qm_decision_get", map[string]any{
		"v": 1, "bead": "work-0143",
	}))
	if errEnv := mcpDecodeDomainError(t, decCross); errEnv.Error.Code != qmpNotFound {
		t.Fatalf("cross-bead qm_decision_get code = %q, want not_found", errEnv.Error.Code)
	}

	// 2. qm_milestone parity with card milestone (and marks previous question card stale).
	msResp := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "ms-1", mcpProtocolVersion, "qm_milestone", map[string]any{
		"v":       1,
		"phase":   "pr_opened",
		"status":  "ok",
		"summary": "Opened PR #88",
		"evidence": map[string]any{
			"pr_url": "https://github.com/example/service-api/pull/88",
			"sha":    "7c9e2a1f",
		},
	}))
	msRes := mcpDecodeToolCallResult(t, msResp)
	if msRes.IsError {
		t.Fatalf("qm_milestone failed: %s", string(msRes.StructuredContent))
	}
	msList, err := readMilestones("work-0142")
	if err != nil || len(msList) != 1 || msList[0].Phase != "pr_opened" {
		t.Fatalf("milestones on disk = %+v err=%v", msList, err)
	}
	// Cross-bead qm_milestone refused.
	msCross := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "ms-2", mcpProtocolVersion, "qm_milestone", map[string]any{
		"v": 1, "bead": "work-0143", "phase": "pr_opened", "summary": "x",
	}))
	if errEnv := mcpDecodeDomainError(t, msCross); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-bead qm_milestone code = %q, want not_authorized", errEnv.Error.Code)
	}
	// After milestone note moved notes past QUESTION:/OPTIONS:, qm_decision_get reports state: stale.
	decStale := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "dec-stale", mcpProtocolVersion, "qm_decision_get", map[string]any{"v": 1})))
	if !strings.Contains(decStale.Content[0].Text, `"state":"stale"`) {
		t.Fatalf("expected stale decision after milestone note, got %s", decStale.Content[0].Text)
	}

	// Legacy note fallback when no structured card file exists.
	store.beads["work-0144"] = Bead{
		ID:     "work-0144",
		Status: StatusNeedsMe,
		Notes:  "QUESTION: Proceed with migration?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 6 — staging migration",
	}
	coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, cfg, mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return fixedNow }
		sc.BeadShow = store.env().show
	})
	decLegacy := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "dec-legacy", mcpProtocolVersion, "qm_decision_get", map[string]any{
		"v": 1, "bead": "work-0144",
	})))
	if !strings.Contains(decLegacy.Content[0].Text, `"source":"legacy_note_unverified"`) || !strings.Contains(decLegacy.Content[0].Text, "http://control-host.example.ts.net:8642/inbox") {
		t.Fatalf("unexpected legacy decision projection: %s", decLegacy.Content[0].Text)
	}

	// Regression: qm_decision_get MUST fail closed with unavailable when s.beadShow
	// fails even if question.json exists on disk, and MUST mark orphaned cards
	// (errBeadNotFound) as stale without wait_kind or review_url.
	brokenBeadSrv := mcpNewTestServer(t, roleRollout, cfg, wEnv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return fixedNow }
		sc.BeadShow = func(string) (Bead, error) {
			return Bead{}, errors.New("beads backend connection refused")
		}
	})
	decErrResp := mcpRoundTrip(t, brokenBeadSrv, mcpTestCallReq(t, "dec-backend-err", mcpProtocolVersion, "qm_decision_get", map[string]any{"v": 1}))
	if errEnv := mcpDecodeDomainError(t, decErrResp); errEnv.Error.Code != qmpUnavailable {
		t.Fatalf("beadShow backend error with existing card returned %q, want unavailable", errEnv.Error.Code)
	}

	orphanBeadSrv := mcpNewTestServer(t, roleRollout, cfg, wEnv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return fixedNow }
		sc.BeadShow = func(string) (Bead, error) {
			return Bead{}, errBeadNotFound
		}
	})
	decOrphan := mcpDecodeToolCallResult(t, mcpRoundTrip(t, orphanBeadSrv, mcpTestCallReq(t, "dec-orphan", mcpProtocolVersion, "qm_decision_get", map[string]any{"v": 1})))
	var orphanView mcpDecisionEnvelope
	if err := json.Unmarshal(decOrphan.StructuredContent, &orphanView); err != nil {
		t.Fatalf("unmarshal orphan decision: %v", err)
	}
	if orphanView.State != "stale" || orphanView.WaitKind != "" || orphanView.ReviewURL != "" {
		t.Fatalf("orphaned card must be stale with empty wait_kind/review_url, got %+v", orphanView)
	}

	// Closed bead with lingering question.json MUST report state:stale and omit wait_kind/review_url.
	closedBeadSrv := mcpNewTestServer(t, roleRollout, cfg, wEnv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return fixedNow }
		sc.BeadShow = func(id string) (Bead, error) {
			b := store.beads[id]
			b.Status = StatusClosed
			return b, nil
		}
	})
	decClosed := mcpDecodeToolCallResult(t, mcpRoundTrip(t, closedBeadSrv, mcpTestCallReq(t, "dec-closed", mcpProtocolVersion, "qm_decision_get", map[string]any{"v": 1})))
	var closedView mcpDecisionEnvelope
	if err := json.Unmarshal(decClosed.StructuredContent, &closedView); err != nil {
		t.Fatalf("unmarshal closed decision: %v", err)
	}
	if closedView.State != "stale" || closedView.WaitKind != "" || closedView.ReviewURL != "" {
		t.Fatalf("closed bead card must be stale with empty wait_kind/review_url, got %+v", closedView)
	}

	// 3. qm_obligation_list: own bead returns SHA-256 command_digest; foreign bead -> not_authorized.
	// Re-add RUN: note on work-0142 after card ask appended QUESTION note.
	b := store.beads["work-0142"]
	b.Notes += "\nRUN: kubectl apply -f prod.yaml\n"
	store.beads["work-0142"] = b
	oblResp := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "obl-1", mcpProtocolVersion, "qm_obligation_list", map[string]any{"v": 1}))
	oblRes := mcpDecodeToolCallResult(t, oblResp)
	if oblRes.IsError {
		t.Fatalf("qm_obligation_list failed: %s", string(oblRes.StructuredContent))
	}
	if !strings.Contains(oblRes.Content[0].Text, `"command_digest":"sha256:`) || strings.Contains(oblRes.Content[0].Text, "work-0143") || strings.Contains(oblRes.Content[0].Text, "kubectl") {
		t.Fatalf("unexpected qm_obligation_list (must use digest only, no raw cmd or foreign bead): %s", oblRes.Content[0].Text)
	}
	oblCross := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "obl-2", mcpProtocolVersion, "qm_obligation_list", map[string]any{
		"v": 1, "bead": "work-0143",
	}))
	if errEnv := mcpDecodeDomainError(t, oblCross); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-bead qm_obligation_list code = %q, want not_authorized", errEnv.Error.Code)
	}
	// Fleet coordinator qm_obligation_list returns digests across both beads without raw commands.
	coordOblSrv := mcpNewTestServer(t, mcpProfileCoordinator, cfg, mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return fixedNow }
		sc.BeadList = func() ([]Bead, error) {
			return []Bead{store.beads["work-0142"], store.beads["work-0143"]}, nil
		}
	})
	fleetObl := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordOblSrv, mcpTestCallReq(t, "obl-fleet", mcpProtocolVersion, "qm_obligation_list", map[string]any{"v": 1})))
	if !strings.Contains(fleetObl.Content[0].Text, "work-0142") || !strings.Contains(fleetObl.Content[0].Text, "work-0143") || strings.Contains(fleetObl.Content[0].Text, "aws iam") {
		t.Fatalf("unexpected fleet qm_obligation_list: %s", fleetObl.Content[0].Text)
	}

	// 4. qm_signal_get & qm_signal_list: own bead redacted; foreign signal -> uniform not_found; foreign list -> not_authorized.
	sigResp := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "sig-1", mcpProtocolVersion, "qm_signal_get", map[string]any{
		"v": 1, "name": "build",
	}))
	sigRes := mcpDecodeToolCallResult(t, sigResp)
	if sigRes.IsError || strings.Contains(sigRes.Content[0].Text, "/tap/") {
		t.Fatalf("qm_signal_get bad response: %s", sigRes.Content[0].Text)
	}
	sigCross := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "sig-2", mcpProtocolVersion, "qm_signal_get", map[string]any{
		"v": 1, "signal": "work-0143/build",
	}))
	if errEnv := mcpDecodeDomainError(t, sigCross); errEnv.Error.Code != qmpNotFound {
		t.Fatalf("cross-bead qm_signal_get code = %q, want not_found", errEnv.Error.Code)
	}
	sigListResp := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "sig-3", mcpProtocolVersion, "qm_signal_list", map[string]any{"v": 1}))
	sigListRes := mcpDecodeToolCallResult(t, sigListResp)
	if strings.Contains(sigListRes.Content[0].Text, "work-0143") || strings.Contains(sigListRes.Content[0].Text, "/tap/") {
		t.Fatalf("qm_signal_list leaked foreign or /tap/: %s", sigListRes.Content[0].Text)
	}

	// 5. qm_lease_show: worker sees own lease only (redacted); foreign resource -> uniform not_found.
	lseResp := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "lse-1", mcpProtocolVersion, "qm_lease_show", map[string]any{
		"v": 1, "resource": "iac:staging",
	}))
	lseRes := mcpDecodeToolCallResult(t, lseResp)
	if lseRes.IsError || strings.Contains(lseRes.Content[0].Text, "/tap/") {
		t.Fatalf("qm_lease_show bad response: %s", lseRes.Content[0].Text)
	}
	lseCross := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "lse-2", mcpProtocolVersion, "qm_lease_show", map[string]any{
		"v": 1, "resource": "iac:prod",
	}))
	lseCrossErr := mcpDecodeDomainError(t, lseCross)
	if lseCrossErr.Error.Code != qmpNotFound {
		t.Fatalf("cross-bead qm_lease_show code = %q, want not_found", lseCrossErr.Error.Code)
	}
	lseAbsent := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "lse-2b", mcpProtocolVersion, "qm_lease_show", map[string]any{
		"v": 1, "resource": "iac:never-leased",
	}))
	lseAbsentErr := mcpDecodeDomainError(t, lseAbsent)
	if !reflect.DeepEqual(lseCrossErr, lseAbsentErr) {
		t.Fatalf("lease not_found oracle: foreign=%+v absent=%+v", lseCrossErr.Error, lseAbsentErr.Error)
	}
	lseListResp := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "lse-3", mcpProtocolVersion, "qm_lease_show", map[string]any{"v": 1}))
	lseListRes := mcpDecodeToolCallResult(t, lseListResp)
	if strings.Contains(lseListRes.Content[0].Text, "iac:prod") || strings.Contains(lseListRes.Content[0].Text, "work-0143") {
		t.Fatalf("worker qm_lease_show list leaked foreign lease: %s", lseListRes.Content[0].Text)
	}

	// 6. Mid-session revocation immediately denies subsequent tools/call with not_authorized.
	revoked = true
	revResp := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "rev-1", mcpProtocolVersion, "qm_run_list", map[string]any{"v": 1}))
	if errEnv := mcpDecodeDomainError(t, revResp); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("revoked call code = %q, want not_authorized", errEnv.Error.Code)
	}
}

// ---------------------------------------------------------------------------
// 9. CLI Registration (cmdregistry.go), End-to-End Stdio Serve, Zero Network Imports

func TestMCPCmdRegistryServeAndNoNetworkImports(t *testing.T) {
	// Registered via cmdregistry.go without touching main.go.
	if _, ok := lookupCommand("mcp"); !ok {
		t.Fatal("mcp command not registered in cmdregistry")
	}

	// End-to-end stdio serve over buffers exits cleanly on EOF.
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	req1 := mcpTestReqJSON(t, "1", "server/discover", map[string]any{"_meta": mcpTestMeta(mcpProtocolVersion)})
	req2 := mcpTestReqJSON(t, "2", "tools/list", map[string]any{"_meta": mcpTestMeta(mcpProtocolVersion)})
	req3 := mcpTestCallReq(t, "3", mcpProtocolVersion, "qm_run_list", map[string]any{"v": 1})

	var stdout, stderr bytes.Buffer
	env := mcpCmdEnv{
		Cfg:      defaultConfig(),
		StateDir: stateDir,
		Stdin:    bytes.NewReader(append(append(append(req1, '\n'), append(req2, '\n')...), append(req3, '\n')...)),
		Stdout:   &stdout,
		Stderr:   &stderr,
		Getenv:   mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator),
	}
	if err := mcpCmd(env, []string{"serve", "--profile", roleInvestigator}); err != nil {
		t.Fatalf("mcpCmd serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines on stdout, want 3:\n%s", len(lines), stdout.String())
	}
	for i, line := range lines {
		var resp mcpRPCResp
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("line %d invalid JSON-RPC: %v", i, err)
		}
		if resp.Error != nil {
			t.Fatalf("line %d unexpected error: %+v", i, resp.Error)
		}
	}

	// Verify help prints usage without error.
	var helpOut bytes.Buffer
	if err := mcpCmd(mcpCmdEnv{Stdout: &helpOut}, []string{"help"}); err != nil {
		t.Fatalf("mcpCmd help: %v", err)
	}
	if !strings.Contains(helpOut.String(), "quartermaster mcp serve --profile") {
		t.Fatalf("help text missing serve synopsis: %q", helpOut.String())
	}

	// Static AST check: mcp.go and mcp_cmd.go MUST NOT import net, net/http, or net/rpc.
	forbiddenImports := map[string]bool{
		`"net"`:      true,
		`"net/http"`: true,
		`"net/rpc"`:  true,
	}
	fset := token.NewFileSet()
	for _, filename := range []string{"mcp.go", "mcp_cmd.go"} {
		f, err := parser.ParseFile(fset, filename, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", filename, err)
		}
		for _, imp := range f.Imports {
			if forbiddenImports[imp.Path.Value] {
				t.Fatalf("%s must remain strictly stdio-only (forbidden network import %s)", filename, imp.Path.Value)
			}
		}
	}

	// Ensure deterministic tool list across repeated calls.
	p, err := resolveMCPProfile(defaultConfig(), roleInvestigator, env.Getenv)
	if err != nil {
		t.Fatalf("resolveMCPProfile: %v", err)
	}
	srv, err := newMCPServer(mcpServerConfig{Cfg: defaultConfig(), Profile: p, StateDir: stateDir, Getenv: env.Getenv})
	if err != nil {
		t.Fatalf("newMCPServer: %v", err)
	}
	r1 := mcpRoundTrip(t, srv, mcpTestReqJSON(t, "a", "tools/list", map[string]any{"_meta": mcpTestMeta(mcpProtocolVersion)}))
	r2 := mcpRoundTrip(t, srv, mcpTestReqJSON(t, "b", "tools/list", map[string]any{"_meta": mcpTestMeta(mcpProtocolVersion)}))
	if !reflect.DeepEqual(r1.Result, r2.Result) {
		t.Fatalf("tools/list is not deterministic across calls")
	}
}
