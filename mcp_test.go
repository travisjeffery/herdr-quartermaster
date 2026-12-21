package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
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
		"security-audit":  {Brief: roleInvestigator},
		"code-auditor":    {Brief: roleReviewer},
		"custom-builder":  {Brief: roleImplementer},
		"custom-deployer": {Brief: roleRollout},
		// Even if config tries to override investigator/reviewer brief to implementer,
		// built-in read-only roles MUST remain strictly read-only.
		roleInvestigator: {Brief: roleImplementer},
		roleReviewer:     {Brief: roleImplementer},
	}

	// qm_tell is in both worker profiles: it mutates no repo, and
	// toolTell scopes a worker to its related tasks. The question tools
	// are there for the same reason; asking needs a stated default, so it
	// can't leave a worker blocked. The coordinator answers but doesn't
	// ask, because an answer goes to a task's worker.
	roWorkerTools := []string{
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
	mutatingWorkerTools := []string{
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
	coordinatorTools := []string{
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
	deskTools := []string{
		"qm_events_poll",
		"qm_query",
		"qm_report_friction",
		"qm_run_cancel",
		"qm_run_submit",
	}

	// Permanently forbidden operator verbs (T0), qm_run_wait, and unexposed tools
	// that MUST NEVER exist or succeed on direct call in ANY functional profile.
	alwaysForbiddenTools := []string{
		// Operator verbs (T0)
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
		// Permanently absent / unexposed tools and raw op aliases
		"qm_run_amend", "run.amend",
		"qm_decision_withdraw", "decision.withdraw",
		"qm_run_lookup_by_key",
		"run.submit", "run.cancel", "run.reply",
		"message.send", "qm_message_send",
		"signal.emit",
		"lease.acquire", "lease.renew", "lease.release",
	}

	allWriteTools := []string{
		"qm_ask",
		"qm_milestone",
		"qm_run_submit",
		"qm_run_cancel",
		"qm_run_reply",
		"qm_tell",
		"qm_question_ask",
		"qm_question_answer",
		"qm_interface_propose",
		"qm_interface_respond",
		"qm_claim_file",
		"qm_claim_respond",
		"qm_handoff",
		"qm_handoff_pickup",
		"qm_signal_emit",
		"qm_lease_acquire",
		"qm_lease_renew",
		"qm_lease_release",
	}

	profiles := []struct {
		name      string
		getenv    func(string) string
		wantTools []string
	}{
		{
			name:      roleInvestigator,
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator),
			wantTools: roWorkerTools,
		},
		{
			name:      roleReviewer,
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleReviewer),
			wantTools: roWorkerTools,
		},
		{
			name:      "security-audit",
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", "security-audit"),
			wantTools: roWorkerTools,
		},
		{
			name:      "code-auditor",
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", "code-auditor"),
			wantTools: roWorkerTools,
		},
		{
			name:      roleImplementer,
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142"), // implementer omits QUARTERMASTER_ROLE on dispatch
			wantTools: mutatingWorkerTools,
		},
		{
			name:      roleRollout,
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleRollout),
			wantTools: mutatingWorkerTools,
		},
		{
			name:      roleAutoresearch,
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleAutoresearch),
			wantTools: mutatingWorkerTools,
		},
		{
			name:      "custom-builder",
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", "custom-builder"),
			wantTools: mutatingWorkerTools,
		},
		{
			name:      "custom-deployer",
			getenv:    mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", "custom-deployer"),
			wantTools: mutatingWorkerTools,
		},
		{
			name:      mcpProfileCoordinator,
			getenv:    mcpTestEnvMap(layerEnv, layerExec),
			wantTools: coordinatorTools,
		},
		{
			name:      mcpProfileDesk,
			getenv:    mcpTestEnvMap(layerEnv, layerDesk),
			wantTools: deskTools,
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
				if td.Name == "qm_query" || td.Name == "qm_events_poll" {
					if !td.Annotations.ReadOnlyHint || td.Annotations.DestructiveHint {
						t.Fatalf("read-only tool %s must carry readOnlyHint=true destructiveHint=false: %+v", td.Name, td.Annotations)
					}
				} else if td.Annotations.ReadOnlyHint {
					t.Fatalf("authority/write tool %s must not claim readOnlyHint=true: %+v", td.Name, td.Annotations)
				}
			}
			if !slices.Equal(gotNames, p.wantTools) {
				t.Fatalf("tools/list = %v\nwant:       %v", gotNames, p.wantTools)
			}
			for alias := range mcpReadOnlyLookupAliases {
				if slices.Contains(gotNames, alias) {
					t.Fatalf("profile %s advertised deprecated read-only alias %q in tools/list", p.name, alias)
				}
			}

			// 2. Direct tools/call on EVERY permanently forbidden tool AND every
			// profile-excluded write tool fails with JSON-RPC -32602.
			allDeny := slices.Clone(alwaysForbiddenTools)
			for _, wt := range allWriteTools {
				if !slices.Contains(p.wantTools, wt) {
					allDeny = append(allDeny, wt)
				}
			}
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
			name:   "QUARTERMASTER_ACTOR=inbox-runner blocks startup",
			args:   []string{"serve", "--profile", roleImplementer},
			getenv: mcpTestEnvMap("QUARTERMASTER_ACTOR", "inbox-runner", "QUARTERMASTER_BEAD", "work-0142"),
		},
		{
			name:   "QUARTERMASTER_ACTOR=verifier blocks startup",
			args:   []string{"serve", "--profile", roleImplementer},
			getenv: mcpTestEnvMap("QUARTERMASTER_ACTOR", "verifier", "QUARTERMASTER_BEAD", "work-0142"),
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
// 5. Scoped Run Reads, Cross-Task Uniform not_found, Golden Parity & Redaction

func TestMCPRunGetListAndCrossTaskIsolation(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	copyFixtureTree(t, filepath.Join("testdata", "protocol", "unified", "state"), stateDir)

	var scopeDeniedEvents []string
	workerEnv := mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0143", "QUARTERMASTER_ROLE", roleInvestigator)
	workerSrv := mcpNewTestServer(t, roleInvestigator, defaultConfig(), workerEnv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.InstallationLineage = "inst-local-0000000000000001"
		sc.JournalScopeDenied = func(task, tool, detail string) {
			scopeDeniedEvents = append(scopeDeniedEvents, task+":"+tool+":"+detail)
		}
	})

	// Own-task qm_run_get matches golden agent projection structurally AND textually.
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

	// Own-task verb job (run-v-*) succeeds; foreign-task verb job returns uniform not_found.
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

	// Cross-task qm_run_get (work-0142's run from work-0143 worker) returns uniform not_found identical to absent run,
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
		t.Fatalf("foreign error must not leak foreign task or details: %+v", foreignErr.Error)
	}
	if len(scopeDeniedEvents) != 2 || !strings.Contains(scopeDeniedEvents[1], "work-0143:qm_run_get:") {
		t.Fatalf("expected 2 internal SCOPE_DENIED events (goal + verb), got %v", scopeDeniedEvents)
	}

	// Regression: foreign-task runs with valid spec/job.json but corrupt/missing
	// events.jsonl or corrupt hold file MUST return uniform not_found (zero
	// cross-task corruption or existence oracle).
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

	// Worker qm_run_list returns ONLY own task's runs and rejects foreign task filter.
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
		if r.Task != "work-0143" {
			t.Fatalf("worker qm_run_list leaked foreign run %s (task=%s)", r.RunID, r.Task)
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
		t.Fatalf("foreign task filter code = %q, want not_authorized", badFilterErr.Error.Code)
	}

	// Fleet profile (coordinator) can observe both tasks, still under WorkProjectionAgent redactions.
	coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, defaultConfig(), mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
	})
	fleetResp := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "f-1", mcpProtocolVersion, "qm_run_list", map[string]any{"v": 1}))
	fleetRes := mcpDecodeToolCallResult(t, fleetResp)
	var fleetEnv WorkRunListEnvelope
	if err := json.Unmarshal(fleetRes.StructuredContent, &fleetEnv); err != nil {
		t.Fatalf("unmarshal fleet list: %v", err)
	}
	seenTasks := map[string]bool{}
	for _, r := range fleetEnv.Runs {
		seenTasks[r.Task] = true
	}
	if !seenTasks["work-0142"] || !seenTasks["work-0143"] {
		t.Fatalf("coordinator fleet list missing expected tasks: %v", seenTasks)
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

	// Seed events for two different tasks, including a /tap/ token that must be sanitized.
	for _, ev := range []qmpEvent{
		{
			V:        qmpVersion,
			Kind:     qmpEventSignalSet,
			At:       now,
			Audience: []string{"coordinator", "worker"},
			Subject:  qmpSubject{Task: "work-0142"},
			Text:     "ready check http://control-host.example.ts.net:8642/tap/secret-bearer-token",
		},
		{
			V:        qmpVersion,
			Kind:     qmpEventSignalSet,
			At:       now.Add(time.Second),
			Audience: []string{"coordinator", "worker"},
			Subject:  qmpSubject{Task: "work-0143"},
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
	if len(page1.Events) != 1 || page1.Events[0].Subject.Task != "work-0142" {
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

	// Cross-task cursor replay -> not_authorized.
	crossTask := mcpRoundTrip(t, w2Srv, mcpTestCallReq(t, "e-3", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":      1,
		"cursor": page1.NextCursor,
	}))
	if errEnv := mcpDecodeDomainError(t, crossTask); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-task cursor code = %q, want not_authorized", errEnv.Error.Code)
	}

	// Cross-role cursor replay (investigator cursor replayed on reviewer) -> not_authorized.
	crossRole := mcpRoundTrip(t, w1ReviewerSrv, mcpTestCallReq(t, "e-4", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":      1,
		"cursor": page1.NextCursor,
	}))
	if errEnv := mcpDecodeDomainError(t, crossRole); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-role cursor code = %q, want not_authorized", errEnv.Error.Code)
	}

	// Foreign task filter -> not_authorized.
	badTask := mcpRoundTrip(t, w1Srv, mcpTestCallReq(t, "e-5", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":    1,
		"bead": "work-0143",
	}))
	if errEnv := mcpDecodeDomainError(t, badTask); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("foreign task filter code = %q, want not_authorized", errEnv.Error.Code)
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

	// Invalid task filter syntax returns invalid_request consistently (before scope checks).
	invalidTask := mcpRoundTrip(t, w1Srv, mcpTestCallReq(t, "e-10", mcpProtocolVersion, "qm_events_poll", map[string]any{
		"v":    1,
		"bead": "../escape",
	}))
	if errEnv := mcpDecodeDomainError(t, invalidTask); errEnv.Error.Code != qmpInvalidRequest {
		t.Fatalf("invalid task syntax code = %q, want invalid_request", errEnv.Error.Code)
	}
}

func TestMCPEventsPollWorkerExcludesMultiTaskNotifyAndPaginatesCleanly(t *testing.T) {
	stateDir := setupEventLogTestEnv(t)
	now := time.Date(2026, 12, 6, 3, 30, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	// Seed interleaved events:
	// 1) work-0142 signal
	// 2) multi-task device notify.needs_me stamped with Subject.Task=work-0142
	//    containing work-0143 PR/summary/fleet counts inside NotifyEnvelope!
	// 3) non-device notify.* event stamped with Subject.Task=work-0142
	// 4) second work-0142 signal
	if _, err := eventLogAppend(qmpEvent{
		V:        qmpVersion,
		Kind:     qmpEventSignalSet,
		At:       now,
		Audience: []string{"coordinator"},
		Subject:  qmpSubject{Task: "work-0142"},
		Text:     "first work-0142 signal",
	}); err != nil {
		t.Fatalf("append ev 1: %v", err)
	}

	cls := 7
	multiNotify := notifyEnvelopeToQMPEvent(NotifyEnvelope{
		Version: notifyEnvelopeVersion,
		Event:   "needs_me",
		At:      now.Add(time.Second).Format(time.RFC3339),
		Title:   "2 tasks need attention (work-0142, work-0143)",
		Body:    "work-0143 PR #999 secret rollout summary",
		Items: []NotifyItem{
			{Task: "work-0142", Reason: "needs_me", Summary: "Own task"},
			{Task: "work-0143", Reason: "needs_me", Summary: "Foreign secret task PR #999", PR: "https://github.com/example/service-api/pull/999", Class: &cls},
		},
	})
	if multiNotify.Subject.Task != "work-0142" {
		t.Fatalf("expected multi-task notify stamped with Items[0].Task=work-0142, got %q", multiNotify.Subject.Task)
	}
	if _, err := eventLogAppend(multiNotify); err != nil {
		t.Fatalf("append multi-task notify: %v", err)
	}
	if _, err := eventLogAppend(qmpEvent{
		V:        qmpVersion,
		Kind:     "notify.digest",
		At:       now.Add(2 * time.Second),
		Audience: []string{"coordinator"},
		Subject:  qmpSubject{Task: "work-0142"},
		Text:     "fleet digest mentioning work-0143",
	}); err != nil {
		t.Fatalf("append notify.digest: %v", err)
	}
	if _, err := eventLogAppend(qmpEvent{
		V:        qmpVersion,
		Kind:     qmpEventSignalSet,
		At:       now.Add(3 * time.Second),
		Audience: []string{"coordinator"},
		Subject:  qmpSubject{Task: "work-0142"},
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
	// Neither multi-task notify.* event nor work-0143 ever appears.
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

	// Trailing multi-task notify.* after last safe event must NOT cause phantom has_more=true.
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
	storeA := newFakeCardStore(Task{ID: "work-0142", Status: StatusInProgress})
	storeA.now = fixedNow
	cardJSON := `{
		"question": "Approve staging deployment of service-api?",
		"details": "All checks passed on head 7c9e2a1f.",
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
	storeB := newFakeCardStore(Task{ID: "work-0142", Status: StatusInProgress}, Task{ID: "work-0143", Status: StatusInProgress})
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
		"v":        1,
		"question": "Approve staging deployment of service-api?",
		"details":  "All checks passed on head 7c9e2a1f.",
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

	// Golden parity check: question.json, mirrored task note, and task status are byte-for-byte identical.
	rawCardB, err := os.ReadFile(filepath.Join(dirB, "cards", "work-0142", "question.json"))
	if err != nil {
		t.Fatalf("read card B: %v", err)
	}
	if !bytes.Equal(rawCardA, rawCardB) {
		t.Fatalf("qm_ask question.json differs from card ask:\n--- card ask ---\n%s\n--- qm_ask ---\n%s", string(rawCardA), string(rawCardB))
	}
	if !slices.Equal(storeA.notes["work-0142"], storeB.notes["work-0142"]) {
		t.Fatalf("mirrored task notes differ:\n  card ask: %q\n  qm_ask:   %q", storeA.notes["work-0142"], storeB.notes["work-0142"])
	}
	if storeB.tasks["work-0142"].Status != StatusNeedsMe {
		t.Fatalf("task status = %q, want needs_me", storeB.tasks["work-0142"].Status)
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
			"options":  []any{map[string]any{"label": "Yes"}, map[string]any{"label": "No"}},
			"evidence": map[string]any{"links": []any{map[string]any{"label": "bad", "url": badURL}}},
		}
		badEvResp := mcpRoundTrip(t, srv, mcpTestCallReq(t, "ask-badurl", mcpProtocolVersion, "qm_ask", badEvArgs))
		if errEnv := mcpDecodeDomainError(t, badEvResp); errEnv.Error.Code != qmpInvalidRequest {
			t.Fatalf("bad url %q code = %q, want invalid_request", badURL, errEnv.Error.Code)
		}
	}

	// Worker cross-task qm_ask fails with not_authorized and writes zero files.
	crossAskArgs := map[string]any{
		"v":        1,
		"bead":     "work-0143",
		"question": "Foreign ask?",
		"options":  []any{map[string]any{"label": "Yes"}, map[string]any{"label": "No"}},
	}
	crossResp := mcpRoundTrip(t, srv, mcpTestCallReq(t, "ask-cross", mcpProtocolVersion, "qm_ask", crossAskArgs))
	if errEnv := mcpDecodeDomainError(t, crossResp); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-task qm_ask code = %q, want not_authorized", errEnv.Error.Code)
	}
	if _, err := os.Stat(filepath.Join(dirB, "cards", "work-0143", "question.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cross-task qm_ask wrote foreign card: err=%v", err)
	}

	// Coordinator can call qm_ask with explicit task, and omitting task returns -32602.
	coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, cfg, mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = dirB
		sc.Now = func() time.Time { return fixedNow }
		sc.CardEnv = storeB.env()
	})
	coordNoTask := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "ask-c1", mcpProtocolVersion, "qm_ask", map[string]any{
		"v":        1,
		"question": "Missing task?",
		"options":  []any{map[string]any{"label": "Yes"}, map[string]any{"label": "No"}},
	}))
	if coordNoTask.Error == nil || coordNoTask.Error.Code != mcpErrInvalidParams {
		t.Fatalf("coordinator qm_ask without task = %+v, want -32602", coordNoTask.Error)
	}
	coordAsk := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "ask-c2", mcpProtocolVersion, "qm_ask", crossAskArgs))
	coordRes := mcpDecodeToolCallResult(t, coordAsk)
	if coordRes.IsError {
		t.Fatalf("coordinator qm_ask failed: %s", string(coordRes.StructuredContent))
	}

	// Closed task cannot be asked.
	storeB.tasks["work-0145"] = Task{ID: "work-0145", Status: StatusClosed}
	closedAsk := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "ask-closed", mcpProtocolVersion, "qm_ask", map[string]any{
		"v":        1,
		"bead":     "work-0145",
		"question": "Ask closed task?",
		"options":  []any{map[string]any{"label": "Yes"}, map[string]any{"label": "No"}},
	}))
	if errEnv := mcpDecodeDomainError(t, closedAsk); errEnv.Error.Code != qmpInvalidRequest {
		t.Fatalf("closed task qm_ask code = %q, want invalid_request", errEnv.Error.Code)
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
		Task{
			ID:     "work-0142",
			Status: StatusNeedsMe,
			Notes:  "RUN: kubectl apply -f prod.yaml\nNeeds human confirmation",
		},
		Task{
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

	// Seed signals and leases on both tasks.
	actor1 := qmpActor{Kind: qmpKindWorker, Task: "work-0142"}
	actor2 := qmpActor{Kind: qmpKindWorker, Task: "work-0143"}
	if _, _, err := emitSignal(signalEmitRequest{
		V: qmpVersion, Task: "work-0142", Name: "build", Value: "green",
		Source: signalAsserted, Note: "ok http://control-host.example.ts.net:8642/tap/tok1",
	}, &actor1, fixedNow); err != nil {
		t.Fatalf("emitSignal work-0142: %v", err)
	}
	if _, _, err := emitSignal(signalEmitRequest{
		V: qmpVersion, Task: "work-0143", Name: "build", Value: "red",
		Source: signalAsserted, Note: "foreign signal",
	}, &actor2, fixedNow); err != nil {
		t.Fatalf("emitSignal work-0143: %v", err)
	}
	if _, err := acquireLease(leaseAcquireRequest{
		V: qmpVersion, Resource: "iac:staging", Task: "work-0142", TTLSeconds: 1800,
		Purpose: "apply http://control-host.example.ts.net:8642/tap/tok2",
	}, &actor1, fixedNow); err != nil {
		t.Fatalf("acquireLease work-0142: %v", err)
	}
	if _, err := acquireLease(leaseAcquireRequest{
		V: qmpVersion, Resource: "iac:prod", Task: "work-0143", TTLSeconds: 1800,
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
		sc.TaskShow = store.env().show
		sc.TaskList = func() ([]Task, error) {
			return []Task{store.tasks["work-0142"], store.tasks["work-0143"]}, nil
		}
		sc.Recheck = func(context.Context, mcpProfile) error {
			if revoked {
				return errors.New("worker session revoked")
			}
			return nil
		}
	})

	// 1. qm_decision_get (while card is live): own task returns open + /inbox URL & redacted /tap/; foreign task -> uniform not_found.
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
		t.Fatalf("cross-task qm_decision_get code = %q, want not_found", errEnv.Error.Code)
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
	// Cross-task qm_milestone refused.
	msCross := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "ms-2", mcpProtocolVersion, "qm_milestone", map[string]any{
		"v": 1, "bead": "work-0143", "phase": "pr_opened", "summary": "x",
	}))
	if errEnv := mcpDecodeDomainError(t, msCross); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-task qm_milestone code = %q, want not_authorized", errEnv.Error.Code)
	}
	// After milestone note moved notes past QUESTION:/OPTIONS:, qm_decision_get reports state: stale.
	decStale := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "dec-stale", mcpProtocolVersion, "qm_decision_get", map[string]any{"v": 1})))
	if !strings.Contains(decStale.Content[0].Text, `"state":"stale"`) {
		t.Fatalf("expected stale decision after milestone note, got %s", decStale.Content[0].Text)
	}

	// Legacy note fallback when no structured card file exists.
	store.tasks["work-0144"] = Task{
		ID:     "work-0144",
		Status: StatusNeedsMe,
		Notes:  "QUESTION: Proceed with migration?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 6 — staging migration",
	}
	coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, cfg, mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return fixedNow }
		sc.TaskShow = store.env().show
	})
	decLegacy := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "dec-legacy", mcpProtocolVersion, "qm_decision_get", map[string]any{
		"v": 1, "bead": "work-0144",
	})))
	if !strings.Contains(decLegacy.Content[0].Text, `"source":"legacy_note_unverified"`) || !strings.Contains(decLegacy.Content[0].Text, "http://control-host.example.ts.net:8642/inbox") {
		t.Fatalf("unexpected legacy decision projection: %s", decLegacy.Content[0].Text)
	}

	// Regression: qm_decision_get MUST fail closed with unavailable when s.taskShow
	// fails even if question.json exists on disk, and MUST mark orphaned cards
	// (errTaskNotFound) as stale without wait_kind or review_url.
	brokenTaskSrv := mcpNewTestServer(t, roleRollout, cfg, wEnv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return fixedNow }
		sc.TaskShow = func(string) (Task, error) {
			return Task{}, errors.New("tasks backend connection refused")
		}
	})
	decErrResp := mcpRoundTrip(t, brokenTaskSrv, mcpTestCallReq(t, "dec-backend-err", mcpProtocolVersion, "qm_decision_get", map[string]any{"v": 1}))
	if errEnv := mcpDecodeDomainError(t, decErrResp); errEnv.Error.Code != qmpUnavailable {
		t.Fatalf("taskShow backend error with existing card returned %q, want unavailable", errEnv.Error.Code)
	}

	orphanTaskSrv := mcpNewTestServer(t, roleRollout, cfg, wEnv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return fixedNow }
		sc.TaskShow = func(string) (Task, error) {
			return Task{}, errTaskNotFound
		}
	})
	decOrphan := mcpDecodeToolCallResult(t, mcpRoundTrip(t, orphanTaskSrv, mcpTestCallReq(t, "dec-orphan", mcpProtocolVersion, "qm_decision_get", map[string]any{"v": 1})))
	var orphanView mcpDecisionEnvelope
	if err := json.Unmarshal(decOrphan.StructuredContent, &orphanView); err != nil {
		t.Fatalf("unmarshal orphan decision: %v", err)
	}
	if orphanView.State != "stale" || orphanView.WaitKind != "" || orphanView.ReviewURL != "" {
		t.Fatalf("orphaned card must be stale with empty wait_kind/review_url, got %+v", orphanView)
	}

	// Closed task with lingering question.json MUST report state:stale and omit wait_kind/review_url.
	closedTaskSrv := mcpNewTestServer(t, roleRollout, cfg, wEnv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return fixedNow }
		sc.TaskShow = func(id string) (Task, error) {
			b := store.tasks[id]
			b.Status = StatusClosed
			return b, nil
		}
	})
	decClosed := mcpDecodeToolCallResult(t, mcpRoundTrip(t, closedTaskSrv, mcpTestCallReq(t, "dec-closed", mcpProtocolVersion, "qm_decision_get", map[string]any{"v": 1})))
	var closedView mcpDecisionEnvelope
	if err := json.Unmarshal(decClosed.StructuredContent, &closedView); err != nil {
		t.Fatalf("unmarshal closed decision: %v", err)
	}
	if closedView.State != "stale" || closedView.WaitKind != "" || closedView.ReviewURL != "" {
		t.Fatalf("closed task card must be stale with empty wait_kind/review_url, got %+v", closedView)
	}

	// 3. qm_obligation_list: own task returns SHA-256 command_digest; foreign task -> not_authorized.
	// Re-add RUN: note on work-0142 after card ask appended QUESTION note.
	b := store.tasks["work-0142"]
	b.Notes += "\nRUN: kubectl apply -f prod.yaml\n"
	store.tasks["work-0142"] = b
	oblResp := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "obl-1", mcpProtocolVersion, "qm_obligation_list", map[string]any{"v": 1}))
	oblRes := mcpDecodeToolCallResult(t, oblResp)
	if oblRes.IsError {
		t.Fatalf("qm_obligation_list failed: %s", string(oblRes.StructuredContent))
	}
	if !strings.Contains(oblRes.Content[0].Text, `"command_digest":"sha256:`) || strings.Contains(oblRes.Content[0].Text, "work-0143") || strings.Contains(oblRes.Content[0].Text, "kubectl") {
		t.Fatalf("unexpected qm_obligation_list (must use digest only, no raw cmd or foreign task): %s", oblRes.Content[0].Text)
	}
	oblCross := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "obl-2", mcpProtocolVersion, "qm_obligation_list", map[string]any{
		"v": 1, "bead": "work-0143",
	}))
	if errEnv := mcpDecodeDomainError(t, oblCross); errEnv.Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-task qm_obligation_list code = %q, want not_authorized", errEnv.Error.Code)
	}
	// Fleet coordinator qm_obligation_list returns digests across both tasks without raw commands.
	coordOblSrv := mcpNewTestServer(t, mcpProfileCoordinator, cfg, mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return fixedNow }
		sc.TaskList = func() ([]Task, error) {
			return []Task{store.tasks["work-0142"], store.tasks["work-0143"]}, nil
		}
	})
	fleetObl := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordOblSrv, mcpTestCallReq(t, "obl-fleet", mcpProtocolVersion, "qm_obligation_list", map[string]any{"v": 1})))
	if !strings.Contains(fleetObl.Content[0].Text, "work-0142") || !strings.Contains(fleetObl.Content[0].Text, "work-0143") || strings.Contains(fleetObl.Content[0].Text, "aws iam") {
		t.Fatalf("unexpected fleet qm_obligation_list: %s", fleetObl.Content[0].Text)
	}

	// 4. qm_signal_get & qm_signal_list: own task redacted; foreign signal -> uniform not_found; foreign list -> not_authorized.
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
		t.Fatalf("cross-task qm_signal_get code = %q, want not_found", errEnv.Error.Code)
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
		t.Fatalf("cross-task qm_lease_show code = %q, want not_found", lseCrossErr.Error.Code)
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
	if !strings.Contains(helpOut.String(), "quartermaster mcp serve --profile") ||
		!strings.Contains(helpOut.String(), "qm_query") ||
		!strings.Contains(helpOut.String(), "qm_events_poll") ||
		!strings.Contains(helpOut.String(), "qm_report_friction") {
		t.Fatalf("help text missing expected consolidated usage: %q", helpOut.String())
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

// ---------------------------------------------------------------------------
// 10. Stage T4-Write: Protocol Hardening (escaped NUL, case-variant & argv fields)

func TestMCPWriteProtocolHardeningEscapedNULCaseVariantsAndArgv(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	deskSrv := mcpNewTestServer(t, mcpProfileDesk, defaultConfig(), mcpTestEnvMap(layerEnv, layerDesk), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
	})

	// 1. JSON-escaped NUL (\u0000) in argument string and argument key fails with -32602.
	escapedVal := []byte(`{"jsonrpc":"2.0","id":"nul-1","method":"tools/call","params":{"name":"qm_run_submit","arguments":{"v":1,"kind":"goal","goal":"hi\u0000there","idempotency_key":"k1"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	resp := mcpRoundTrip(t, deskSrv, escapedVal)
	if resp.Error == nil || resp.Error.Code != mcpErrInvalidParams {
		t.Fatalf("escaped NUL value got resp=%s err=%+v, want -32602", string(resp.Result), resp.Error)
	}
	escapedKey := []byte(`{"jsonrpc":"2.0","id":"nul-2","method":"tools/call","params":{"name":"qm_run_submit","arguments":{"go\u0000al":"hi"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	resp = mcpRoundTrip(t, deskSrv, escapedKey)
	if resp.Error == nil || resp.Error.Code != mcpErrInvalidParams {
		t.Fatalf("escaped NUL key got resp=%s err=%+v, want -32602", string(resp.Result), resp.Error)
	}
	// Escaped NUL in top-level envelope method fails with -32600.
	escapedEnv := []byte(`{"jsonrpc":"2.0","id":"nul-3","method":"pi\u0000ng","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	resp = mcpRoundTrip(t, deskSrv, escapedEnv)
	if resp.Error == nil || resp.Error.Code != mcpErrInvalidRequest {
		t.Fatalf("escaped NUL envelope got resp=%s err=%+v, want -32600", string(resp.Result), resp.Error)
	}

	// 2. Case-variant spoofed privilege fields and arbitrary argv/shell fields fail with -32602.
	for _, tc := range []struct {
		field      string
		wantReason string
	}{
		{"Actor", "actor_is_channel_derived"},
		{"BY", "actor_is_channel_derived"},
		{"On_Behalf_Of", "actor_is_channel_derived"},
		{"Profile", "forbidden_privilege_field"},
		{"SCOPE", "forbidden_privilege_field"},
		{"argv", "arbitrary_argv_forbidden"},
		{"ARGV", "arbitrary_argv_forbidden"},
		{"args", "arbitrary_argv_forbidden"},
		{"cmd", "arbitrary_argv_forbidden"},
		{"command", "arbitrary_argv_forbidden"},
		{"Shell", "arbitrary_argv_forbidden"},
	} {
		t.Run("forbidden_"+tc.field, func(t *testing.T) {
			r := mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "f-"+tc.field, mcpProtocolVersion, "qm_run_submit", map[string]any{
				"v":               1,
				"kind":            "goal",
				"goal":            "test",
				"idempotency_key": "k-f",
				tc.field:          "evil",
			}))
			if r.Error == nil || r.Error.Code != mcpErrInvalidParams {
				t.Fatalf("field %q got resp=%s err=%+v, want -32602", tc.field, string(r.Result), r.Error)
			}
			data, _ := r.Error.Data.(map[string]any)
			if data["reason"] != tc.wantReason {
				t.Fatalf("field %q reason = %v, want %q", tc.field, data["reason"], tc.wantReason)
			}
		})
	}

	// 3. Case-variant legitimate parameter names (e.g. "Goal" vs "goal") fail with -32602.
	for _, badKey := range []string{"Goal", "Kind", "Idempotency_Key", "Verb"} {
		r := mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "case-"+badKey, mcpProtocolVersion, "qm_run_submit", map[string]any{
			"v":               1,
			"kind":            "goal",
			"idempotency_key": "k-case",
			badKey:            "x",
		}))
		if r.Error == nil || r.Error.Code != mcpErrInvalidParams {
			t.Fatalf("case-variant key %q got resp=%s err=%+v, want -32602", badKey, string(r.Result), r.Error)
		}
	}

	// 4. Regression: qm_milestone scrubs evidence.links[].label for parity with scrubQuestionCard.
	store := newFakeCardStore()
	store.tasks["work-0142"] = Task{ID: "work-0142", Status: StatusInProgress}
	wSrv := mcpNewTestServer(t, roleImplementer, defaultConfig(), mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142"), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.CardEnv = store.env()
		sc.TaskShow = store.env().show
	})
	msResp := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "ms-scrub", mcpProtocolVersion, "qm_milestone", map[string]any{
		"v":       1,
		"phase":   "verified",
		"status":  "ok",
		"summary": "Verified output at http://box.example.ts.net:8642/tap/summary-secret",
		"evidence": map[string]any{
			"links": []any{
				map[string]any{
					"label": "See https://user:pass@example.com/log and http://box.example.ts.net:8642/tap/deadbeef",
					"url":   "https://github.com/example/service-api/pull/88",
				},
			},
		},
	}))
	msRes := mcpDecodeToolCallResult(t, msResp)
	if msRes.IsError {
		t.Fatalf("qm_milestone failed: %s", string(msRes.StructuredContent))
	}
	if strings.Contains(msRes.Content[0].Text, "/tap/deadbeef") ||
		strings.Contains(msRes.Content[0].Text, "/tap/summary-secret") ||
		strings.Contains(msRes.Content[0].Text, "user:pass") {
		t.Fatalf("qm_milestone leaked /tap/ token or credentials in summary/link label: %s", msRes.Content[0].Text)
	}
}

// ---------------------------------------------------------------------------
// 11. Stage T4-Write: qm_run_submit (L1 golden parity, idempotency, refusals)

func TestMCPRunSubmitL1GoldenParityIdempotencyAndRefusals(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)

	now := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)
	revoked := false
	deskSrv := mcpNewTestServer(t, mcpProfileDesk, defaultConfig(), mcpTestEnvMap(layerEnv, layerDesk), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now }
		sc.Recheck = func(context.Context, mcpProfile) error {
			if revoked {
				return qmpErr(qmpNotAuthorized, map[string]any{"reason": "revoked"}, "session revoked")
			}
			return nil
		}
	})

	// 1. Refused verbs MUST match L1 golden error codes/details and leave state inert.
	refusalCases := []struct {
		name      string
		args      map[string]any
		wantCode  qmpCode
		wantField string
		wantValue any
	}{
		{
			name:     "CLOSE returns unsupported_authority",
			args:     map[string]any{"v": 1, "kind": "verb", "verb": "CLOSE", "target": "work-0142", "idempotency_key": "ref-close"},
			wantCode: qmpUnsupportedAuthority, wantField: "required_gate", wantValue: "D1",
		},
		{
			name:     "MERGE returns unsupported_authority",
			args:     map[string]any{"v": 1, "kind": "verb", "verb": "MERGE", "target": "work-0142", "idempotency_key": "ref-merge"},
			wantCode: qmpUnsupportedAuthority, wantField: "required_gate", wantValue: "conditional_sink_admission",
		},
		{
			name:     "DISPATCH returns unsupported_authority",
			args:     map[string]any{"v": 1, "kind": "verb", "verb": "DISPATCH", "target": "work-0142", "idempotency_key": "ref-dispatch"},
			wantCode: qmpUnsupportedAuthority, wantField: "required_gate", wantValue: "conditional_sink_admission",
		},
		{
			name:     "HOLD returns unsupported_authority",
			args:     map[string]any{"v": 1, "kind": "verb", "verb": "HOLD", "target": "work-0142", "idempotency_key": "ref-hold"},
			wantCode: qmpUnsupportedAuthority, wantField: "reason", wantValue: "verb_held_on_existing_command",
		},
		{
			name:     "RESUME returns unsupported_authority",
			args:     map[string]any{"v": 1, "kind": "verb", "verb": "RESUME", "target": "work-0142", "idempotency_key": "ref-resume"},
			wantCode: qmpUnsupportedAuthority, wantField: "reason", wantValue: "verb_held_on_existing_command",
		},
		{
			name:     "STOP returns unsupported_authority",
			args:     map[string]any{"v": 1, "kind": "verb", "verb": "STOP", "target": "work-0142", "idempotency_key": "ref-stop"},
			wantCode: qmpUnsupportedAuthority, wantField: "reason", wantValue: "verb_held_on_existing_command",
		},
		{
			name:     "ANSWER returns invalid_request redirecting to decision.answer",
			args:     map[string]any{"v": 1, "kind": "verb", "verb": "ANSWER", "target": "work-0142", "idempotency_key": "ref-answer"},
			wantCode: qmpInvalidRequest, wantField: "redirect_operation", wantValue: "decision.answer",
		},
		{
			name:     "EXEC returns invalid_request arbitrary_argv_forbidden",
			args:     map[string]any{"v": 1, "kind": "verb", "verb": "EXEC", "target": "work-0142", "idempotency_key": "ref-exec"},
			wantCode: qmpInvalidRequest, wantField: "reason", wantValue: "arbitrary_argv_forbidden",
		},
		{
			name:     "fleet STATUS without target refused",
			args:     map[string]any{"v": 1, "kind": "verb", "verb": "STATUS", "idempotency_key": "ref-fleet"},
			wantCode: qmpInvalidRequest, wantField: "reason", wantValue: "single_target_required",
		},
		{
			name:     "STATUS unanchored PR URL with trailing query refused",
			args:     map[string]any{"v": 1, "kind": "verb", "verb": "STATUS", "target": "https://github.com/example/repo/pull/42?x=1", "idempotency_key": "ref-url"},
			wantCode: qmpInvalidRequest, wantField: "reason", wantValue: "invalid_target",
		},
		{
			name:     "STATUS multi-PR target refused",
			args:     map[string]any{"v": 1, "kind": "verb", "verb": "STATUS", "target": "work-0142 work-0143", "idempotency_key": "ref-multi"},
			wantCode: qmpInvalidRequest, wantField: "reason", wantValue: "invalid_target",
		},
		{
			name:     "cross-kind goal with verb field refused",
			args:     map[string]any{"v": 1, "kind": "goal", "goal": "check", "verb": "STATUS", "idempotency_key": "ref-xk"},
			wantCode: qmpInvalidRequest, wantField: "field", wantValue: "verb",
		},
		{
			name:     "missing idempotency_key on goal refused",
			args:     map[string]any{"v": 1, "kind": "goal", "goal": "check"},
			wantCode: qmpInvalidRequest, wantField: "field", wantValue: "idempotency_key",
		},
	}
	for _, tc := range refusalCases {
		t.Run(tc.name, func(t *testing.T) {
			resp := mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "ref-"+tc.name, mcpProtocolVersion, "qm_run_submit", tc.args))
			errEnv := mcpDecodeDomainError(t, resp)
			if errEnv.Error.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q (msg=%q)", errEnv.Error.Code, tc.wantCode, errEnv.Error.Message)
			}
			if got := errEnv.Error.Details[tc.wantField]; got != tc.wantValue {
				t.Fatalf("details[%q] = %#v, want %#v (all=%#v)", tc.wantField, got, tc.wantValue, errEnv.Error.Details)
			}
		})
	}
	// None of the refusals may create store directories or key files.
	for _, sub := range []string{"delegations", "jobs", filepath.Join("keys", "work")} {
		if _, err := os.Stat(filepath.Join(stateDir, sub)); !os.IsNotExist(err) {
			t.Fatalf("refused submissions must not create %s", sub)
		}
	}

	// 2. Bounded goal submission -> canonical run-g-* + immutable replay + key_conflict.
	gResp := mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "goal-1", mcpProtocolVersion, "qm_run_submit", map[string]any{
		"v":               1,
		"kind":            "goal",
		"goal":            "Verify release readiness for service-api",
		"bead":            "work-0142",
		"idempotency_key": "SubmitKey-1",
		"correlation_tag": "corr-1",
	}))
	gRes := mcpDecodeToolCallResult(t, gResp)
	if gRes.IsError {
		t.Fatalf("goal submit failed: %s", string(gRes.StructuredContent))
	}
	var adm1 WorkAdmissionEnvelope
	if err := json.Unmarshal(gRes.StructuredContent, &adm1); err != nil {
		t.Fatalf("unmarshal admission: %v", err)
	}
	if adm1.Kind != WorkEnvelopeKindAdmission || adm1.Op != WorkOpRunSubmit || adm1.AuthorityGrade != WorkAuthorityLocalStore {
		t.Fatalf("unexpected envelope header: %+v", adm1)
	}
	if !strings.HasPrefix(adm1.Admission.RunID, "run-g-") || adm1.Admission.Status != WorkAdmissionStatusAccepted || adm1.Admission.Deduped {
		t.Fatalf("unexpected admission: %+v", adm1.Admission)
	}
	if !adm1.Admission.AcceptedAt.Equal(now) {
		t.Fatalf("accepted_at = %v, want %v", adm1.Admission.AcceptedAt, now)
	}

	// Replay 5 minutes later preserves exact run_id and immutable accepted_at with deduped=true.
	now = now.Add(5 * time.Minute)
	gReplay := mcpDecodeToolCallResult(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "goal-2", mcpProtocolVersion, "qm_run_submit", map[string]any{
		"v":               1,
		"kind":            "goal",
		"goal":            "Verify release readiness for service-api",
		"bead":            "work-0142",
		"idempotency_key": "SubmitKey-1",
	})))
	var adm2 WorkAdmissionEnvelope
	if err := json.Unmarshal(gReplay.StructuredContent, &adm2); err != nil {
		t.Fatal(err)
	}
	if !adm2.Admission.Deduped || adm2.Admission.RunID != adm1.Admission.RunID || !adm2.Admission.AcceptedAt.Equal(adm1.Admission.AcceptedAt) {
		t.Fatalf("replay broke immutability: got=%+v want=%+v", adm2.Admission, adm1.Admission)
	}

	// Conflicting payload on same key -> key_conflict with zero run_id leak.
	gConflict := mcpDecodeDomainError(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "goal-conflict", mcpProtocolVersion, "qm_run_submit", map[string]any{
		"v":               1,
		"kind":            "goal",
		"goal":            "Different goal text",
		"bead":            "work-0142",
		"idempotency_key": "SubmitKey-1",
	})))
	if gConflict.Error.Code != qmpKeyConflict {
		t.Fatalf("conflict code = %q, want key_conflict", gConflict.Error.Code)
	}
	if strings.Contains(gConflict.Error.Message, adm1.Admission.RunID) || strings.Contains(gConflict.Error.Message, adm1.Admission.LegacyRef.ID) {
		t.Fatalf("key_conflict leaked run id: %+v", gConflict.Error)
	}

	// Case-variant key ("submitkey-1" vs "SubmitKey-1") creates a distinct run.
	gLower := mcpDecodeToolCallResult(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "goal-case", mcpProtocolVersion, "qm_run_submit", map[string]any{
		"v":               1,
		"kind":            "goal",
		"goal":            "Different goal under lowercase key",
		"bead":            "work-0142",
		"idempotency_key": "submitkey-1",
	})))
	var admLower WorkAdmissionEnvelope
	if err := json.Unmarshal(gLower.StructuredContent, &admLower); err != nil {
		t.Fatal(err)
	}
	if admLower.Admission.RunID == adm1.Admission.RunID {
		t.Fatalf("case-variant keys collided on run_id %s", admLower.Admission.RunID)
	}

	// Cross-principal isolation: CLI local:desk using the exact same literal key "SubmitKey-1"
	// does NOT collide with mcp:desk.
	cliAdm, err := SubmitWorkRun(WorkSubmitRequest{
		V:              1,
		Op:             WorkOpRunSubmit,
		IdempotencyKey: "SubmitKey-1",
		Kind:           WorkRunKindGoal,
		Goal:           "CLI desk goal with same literal key",
		Task:           "work-0142",
	}, WorkWriteOptions{
		StateDir: stateDir,
		Now:      func() time.Time { return now },
		Caller:   WorkCaller{PrincipalID: "local:desk", ActorKind: qmpKindDesk, ActorName: qmpKindDesk},
	})
	if err != nil {
		t.Fatalf("CLI local:desk submit with same literal key failed: %v", err)
	}
	if cliAdm.Admission.RunID == adm1.Admission.RunID {
		t.Fatalf("mcp:desk and local:desk collided on run_id %s", cliAdm.Admission.RunID)
	}

	// 3. Single-target STATUS submission (task ID + strictly anchored GitHub PR URL).
	sResp := mcpDecodeToolCallResult(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "status-1", mcpProtocolVersion, "qm_run_submit", map[string]any{
		"v":               1,
		"kind":            "verb",
		"verb":            "STATUS",
		"target":          "https://github.com/example/service-api/pull/88",
		"why":             "check merge status",
		"idempotency_key": "SubmitKey-1", // same literal key in submit.verb family is independent from submit.goal!
	})))
	var sAdm WorkAdmissionEnvelope
	if err := json.Unmarshal(sResp.StructuredContent, &sAdm); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sAdm.Admission.RunID, "run-v-") || sAdm.Admission.Verb != JobVerbStatus || sAdm.Admission.Deduped {
		t.Fatalf("unexpected STATUS admission: %+v", sAdm.Admission)
	}
	// Readable via qm_run_get using canonical run_id.
	getResp := mcpDecodeToolCallResult(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "get-status", mcpProtocolVersion, "qm_run_get", map[string]any{
		"v": 1, "run_id": sAdm.Admission.RunID,
	})))
	if getResp.IsError || !strings.Contains(getResp.Content[0].Text, sAdm.Admission.RunID) {
		t.Fatalf("qm_run_get on submitted STATUS run failed: %s", getResp.Content[0].Text)
	}

	// 4. Concurrent race test on identical key produces exactly one run_id across goroutines.
	type raceResult struct {
		runID string
		err   error
	}
	resultsCh := make(chan raceResult, 6)
	var wg sync.WaitGroup
	reqs := make([][]byte, 6)
	for i := range 6 {
		reqs[i] = mcpTestCallReq(t, i+100, mcpProtocolVersion, "qm_run_submit", map[string]any{
			"v":               1,
			"kind":            "goal",
			"goal":            "Concurrent goal check",
			"bead":            "work-0142",
			"idempotency_key": "race-key-1",
		})
	}
	for i := range 6 {
		req := reqs[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, ok := deskSrv.HandleLine(context.Background(), req)
			if !ok {
				resultsCh <- raceResult{err: errors.New("no response")}
				return
			}
			var rpcResp mcpRPCResp
			if uerr := json.Unmarshal(raw, &rpcResp); uerr != nil {
				resultsCh <- raceResult{err: uerr}
				return
			}
			if rpcResp.Error != nil {
				resultsCh <- raceResult{err: errors.New(rpcResp.Error.Message)}
				return
			}
			var callView mcpToolCallResultView
			if uerr := json.Unmarshal(rpcResp.Result, &callView); uerr != nil {
				resultsCh <- raceResult{err: uerr}
				return
			}
			if callView.IsError {
				resultsCh <- raceResult{err: errors.New(string(callView.StructuredContent))}
				return
			}
			var a WorkAdmissionEnvelope
			if uerr := json.Unmarshal(callView.StructuredContent, &a); uerr != nil {
				resultsCh <- raceResult{err: uerr}
				return
			}
			resultsCh <- raceResult{runID: a.Admission.RunID}
		}()
	}
	wg.Wait()
	close(resultsCh)
	var firstRaceRunID string
	for res := range resultsCh {
		if res.err != nil {
			t.Fatalf("concurrent submit failed: %v", res.err)
		}
		if res.runID == "" {
			t.Fatal("concurrent submit returned empty run_id")
		}
		if firstRaceRunID == "" {
			firstRaceRunID = res.runID
		} else if res.runID != firstRaceRunID {
			t.Fatalf("concurrent run_ids diverged: %q vs %q", res.runID, firstRaceRunID)
		}
	}

	// 5. Revoked caller denied on replay (zero cached admission or run_id leaked).
	revoked = true
	revResp := mcpDecodeDomainError(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "rev-replay", mcpProtocolVersion, "qm_run_submit", map[string]any{
		"v":               1,
		"kind":            "goal",
		"goal":            "Verify release readiness for service-api",
		"bead":            "work-0142",
		"idempotency_key": "SubmitKey-1",
	})))
	if revResp.Error.Code != qmpNotAuthorized {
		t.Fatalf("revoked replay code = %q, want not_authorized", revResp.Error.Code)
	}
	if strings.Contains(revResp.Error.Message, adm1.Admission.RunID) {
		t.Fatalf("revoked replay leaked run_id: %+v", revResp.Error)
	}
}

// ---------------------------------------------------------------------------
// 12. Stage T4-Write: qm_run_cancel (canonical run_id, L1 pre-admission, ownership)

func TestMCPRunCancelL1ParityCanonicalIDAndOwnership(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)

	cfg := defaultConfig()
	cfg.Operator = "alice"
	now := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	var deniedLogs []string
	logDenied := func(task, tool, detail string) {
		deniedLogs = append(deniedLogs, tool+":"+detail)
	}

	deskSrv := mcpNewTestServer(t, mcpProfileDesk, cfg, mcpTestEnvMap(layerEnv, layerDesk), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now }
		sc.JournalScopeDenied = logDenied
	})
	coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, cfg, mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now }
		sc.JournalScopeDenied = logDenied
	})

	// Seed queued runs owned by desk, coordinator, and operator.
	deskSubmit := func(key, goal string) WorkAdmissionEnvelope {
		t.Helper()
		res := mcpDecodeToolCallResult(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "sub-"+key, mcpProtocolVersion, "qm_run_submit", map[string]any{
			"v": 1, "kind": "goal", "goal": goal, "bead": "work-0142", "idempotency_key": key,
		})))
		var adm WorkAdmissionEnvelope
		if err := json.Unmarshal(res.StructuredContent, &adm); err != nil {
			t.Fatal(err)
		}
		return adm
	}

	deskGoal := deskSubmit("dg-1", "Desk queued goal to cancel")
	deskGoalForCoord := deskSubmit("dg-2", "Desk queued goal for coordinator cancel")
	deskRunning := deskSubmit("dg-3", "Desk running goal")
	deskParked := deskSubmit("dg-4", "Desk parked goal")
	if _, err := TransitionDelegation(deskRunning.Admission.LegacyRef.ID, DelegationRunning, "working", coordinatorExecActor, now); err != nil {
		t.Fatal(err)
	}
	if _, err := TransitionDelegation(deskParked.Admission.LegacyRef.ID, DelegationParked, "waiting", coordinatorExecActor, now); err != nil {
		t.Fatal(err)
	}

	// Coordinator-owned and operator-owned queued runs.
	coordOwned, err := CreateDelegation(DelegationRequest{Goal: "Coordinator queued goal", Task: "work-0142", CreatedBy: coordinatorExecActor}, now)
	if err != nil {
		t.Fatal(err)
	}
	coordOwnedID, _ := CanonicalDelegationRunID(coordOwned.ID)
	opOwned, err := CreateDelegation(DelegationRequest{Goal: "Operator queued goal", Task: "work-0142", CreatedBy: "alice"}, now)
	if err != nil {
		t.Fatal(err)
	}
	opOwnedID, _ := CanonicalDelegationRunID(opOwned.ID)

	// 1. Canonical run_id & target_kind enforcement.
	for _, tc := range []struct {
		name     string
		args     map[string]any
		wantCode qmpCode
	}{
		{"bare legacy dlg id rejected", map[string]any{"v": 1, "run_id": deskGoal.Admission.LegacyRef.ID, "idempotency_key": "c-legacy"}, qmpInvalidRequest},
		{"short prefix rejected", map[string]any{"v": 1, "run_id": "9a1b2c", "idempotency_key": "c-prefix"}, qmpInvalidRequest},
		{"reserved run-a returns unsupported_authority", map[string]any{"v": 1, "run_id": "run-a-0123456789abcdef0123456789abcdef", "idempotency_key": "c-auth"}, qmpUnsupportedAuthority},
		{"effect_slot target_kind returns unsupported_authority", map[string]any{"v": 1, "target_kind": "effect_slot", "target_id": "slot-1", "idempotency_key": "c-slot"}, qmpUnsupportedAuthority},
		{"decision_presentation returns unsupported_authority", map[string]any{"v": 1, "target_kind": "decision_presentation", "target_id": "dec-111111111111", "idempotency_key": "c-dec"}, qmpUnsupportedAuthority},
		{"absent run returns not_found", map[string]any{"v": 1, "run_id": "run-g-000000000000", "idempotency_key": "c-missing"}, qmpNotFound},
		{"running run returns already_admitted", map[string]any{"v": 1, "run_id": deskRunning.Admission.RunID, "idempotency_key": "c-running"}, qmpAlreadyAdmitted},
		{"parked run returns unsupported_authority", map[string]any{"v": 1, "run_id": deskParked.Admission.RunID, "idempotency_key": "c-parked"}, qmpUnsupportedAuthority},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "c-"+tc.name, mcpProtocolVersion, "qm_run_cancel", tc.args)))
			if errEnv.Error.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q (msg=%q)", errEnv.Error.Code, tc.wantCode, errEnv.Error.Message)
			}
		})
	}
	// Passing both run_id and target_id fails with protocol -32602.
	bothResp := mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "c-both", mcpProtocolVersion, "qm_run_cancel", map[string]any{
		"v": 1, "run_id": deskGoal.Admission.RunID, "target_id": deskGoal.Admission.RunID, "idempotency_key": "c-both",
	}))
	if bothResp.Error == nil || bothResp.Error.Code != mcpErrInvalidParams {
		t.Fatalf("both run_id and target_id got %+v, want -32602", bothResp.Error)
	}

	// 2. Ownership enforcement: desk cannot cancel coordinator-owned or operator-owned runs.
	for _, foreignID := range []string{coordOwnedID, opOwnedID} {
		errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "desk-own-"+foreignID, mcpProtocolVersion, "qm_run_cancel", map[string]any{
			"v": 1, "run_id": foreignID, "idempotency_key": "c-foreign-" + foreignID[len(foreignID)-4:], "reason": "no",
		})))
		if errEnv.Error.Code != qmpNotAuthorized {
			t.Fatalf("desk canceling %s got %q, want not_authorized", foreignID, errEnv.Error.Code)
		}
	}
	// Coordinator cannot cancel operator-owned runs, but CAN cancel desk-owned queued runs.
	opErr := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "coord-op", mcpProtocolVersion, "qm_run_cancel", map[string]any{
		"v": 1, "run_id": opOwnedID, "idempotency_key": "c-coord-op", "reason": "no",
	})))
	if opErr.Error.Code != qmpNotAuthorized {
		t.Fatalf("coordinator canceling operator run got %q, want not_authorized", opErr.Error.Code)
	}
	if len(deniedLogs) < 3 {
		t.Fatalf("expected SCOPE_DENIED journal entries for ownership refusals, got %v", deniedLogs)
	}

	// 3. Desk cancels its own queued run -> canceled, immutable replay, key_conflict, then new key -> invalid_transition.
	c1 := mcpDecodeToolCallResult(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "c-ok-1", mcpProtocolVersion, "qm_run_cancel", map[string]any{
		"v": 1, "run_id": deskGoal.Admission.RunID, "idempotency_key": "cancel-k1", "reason": "superseded",
	})))
	var cAdm1 WorkAdmissionEnvelope
	if err := json.Unmarshal(c1.StructuredContent, &cAdm1); err != nil {
		t.Fatal(err)
	}
	if cAdm1.Admission.Status != WorkAdmissionStatusCanceled || cAdm1.Admission.Deduped || !cAdm1.Admission.AcceptedAt.Equal(now) {
		t.Fatalf("unexpected cancel admission: %+v", cAdm1.Admission)
	}

	now = now.Add(4 * time.Minute)
	c2 := mcpDecodeToolCallResult(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "c-ok-2", mcpProtocolVersion, "qm_run_cancel", map[string]any{
		"v": 1, "run_id": deskGoal.Admission.RunID, "idempotency_key": "cancel-k1", "reason": "superseded",
	})))
	var cAdm2 WorkAdmissionEnvelope
	if err := json.Unmarshal(c2.StructuredContent, &cAdm2); err != nil {
		t.Fatal(err)
	}
	if !cAdm2.Admission.Deduped || !cAdm2.Admission.AcceptedAt.Equal(cAdm1.Admission.AcceptedAt) {
		t.Fatalf("cancel replay did not preserve accepted_at: got=%+v want=%+v", cAdm2.Admission, cAdm1.Admission)
	}

	cConflict := mcpDecodeDomainError(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "c-conflict", mcpProtocolVersion, "qm_run_cancel", map[string]any{
		"v": 1, "run_id": deskGoal.Admission.RunID, "idempotency_key": "cancel-k1", "reason": "other reason",
	})))
	if cConflict.Error.Code != qmpKeyConflict {
		t.Fatalf("cancel key conflict code = %q, want key_conflict", cConflict.Error.Code)
	}

	// New key on already-canceled run -> invalid_transition.
	cTerm := mcpDecodeDomainError(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "c-term", mcpProtocolVersion, "qm_run_cancel", map[string]any{
		"v": 1, "run_id": deskGoal.Admission.RunID, "idempotency_key": "cancel-k2", "reason": "again",
	})))
	if cTerm.Error.Code != qmpInvalidTransition {
		t.Fatalf("cancel terminal code = %q, want invalid_transition", cTerm.Error.Code)
	}

	// Coordinator cancels desk-owned queued run cleanly via target_id alias.
	cc := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "c-coord-ok", mcpProtocolVersion, "qm_run_cancel", map[string]any{
		"v": 1, "target_kind": "run", "target_id": deskGoalForCoord.Admission.RunID, "idempotency_key": "coord-cancel-1", "reason": "re-queued",
	})))
	if cc.IsError || !strings.Contains(cc.Content[0].Text, `"status":"canceled"`) {
		t.Fatalf("coordinator cancel of desk queued run failed: %s", cc.Content[0].Text)
	}

	// 4. Verb STATUS run (run-v-*) cancel parity: bare 64-hex rejected, desk cancels own
	// queued STATUS run, and operator-created STATUS run is protected from both desk and coordinator.
	statusSubRes := mcpDecodeToolCallResult(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "sub-status-cancel", mcpProtocolVersion, "qm_run_submit", map[string]any{
		"v": 1, "kind": "verb", "verb": "STATUS", "target": "work-0142", "idempotency_key": "st-sub-1",
	})))
	var stAdm WorkAdmissionEnvelope
	if err := json.Unmarshal(statusSubRes.StructuredContent, &stAdm); err != nil {
		t.Fatal(err)
	}
	bareJobCancel := mcpDecodeDomainError(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "c-bare-job", mcpProtocolVersion, "qm_run_cancel", map[string]any{
		"v": 1, "run_id": stAdm.Admission.LegacyRef.ID, "idempotency_key": "st-bare-1",
	})))
	if bareJobCancel.Error.Code != qmpInvalidRequest {
		t.Fatalf("bare 64-hex cancel code = %q, want invalid_request", bareJobCancel.Error.Code)
	}
	stCancel := mcpDecodeToolCallResult(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "c-st-ok", mcpProtocolVersion, "qm_run_cancel", map[string]any{
		"v": 1, "run_id": stAdm.Admission.RunID, "idempotency_key": "st-cancel-1", "reason": "not needed",
	})))
	if stCancel.IsError || !strings.Contains(stCancel.Content[0].Text, `"status":"canceled"`) {
		t.Fatalf("desk STATUS cancel failed: %s", stCancel.Content[0].Text)
	}

	// Operator-created queued STATUS job cannot be canceled by desk or coordinator.
	opJobAdm, err := SubmitWorkRun(WorkSubmitRequest{
		V: 1, Op: WorkOpRunSubmit, IdempotencyKey: "op-st-1",
		Kind: WorkRunKindVerb, Verb: JobVerbStatus, Target: "work-0142",
	}, WorkWriteOptions{
		StateDir: stateDir,
		Now:      func() time.Time { return now },
		Caller:   WorkCaller{PrincipalID: "local:operator", ActorKind: qmpKindOperator, ActorName: "alice"},
	})
	if err != nil {
		t.Fatalf("seed operator STATUS job: %v", err)
	}
	for _, tc := range []struct {
		name string
		srv  *mcpServer
	}{
		{"desk", deskSrv},
		{"coordinator", coordSrv},
	} {
		errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, tc.srv, mcpTestCallReq(t, "c-opjob-"+tc.name, mcpProtocolVersion, "qm_run_cancel", map[string]any{
			"v": 1, "run_id": opJobAdm.Admission.RunID, "idempotency_key": "opjob-deny-" + tc.name,
		})))
		if errEnv.Error.Code != qmpNotAuthorized {
			t.Fatalf("%s canceling operator STATUS job got %q, want not_authorized", tc.name, errEnv.Error.Code)
		}
	}

	// Corrupt spec.json returns unavailable without creating any key record.
	corruptDelegDir := filepath.Join(stateDir, "delegations", "dlg-deadbeef1234")
	if err := os.MkdirAll(corruptDelegDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDelegDir, "spec.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	corruptErr := mcpDecodeDomainError(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "c-corrupt", mcpProtocolVersion, "qm_run_cancel", map[string]any{
		"v": 1, "run_id": "run-g-deadbeef1234", "idempotency_key": "c-corrupt-1",
	})))
	if corruptErr.Error.Code != qmpUnavailable {
		t.Fatalf("corrupt run cancel code = %q, want unavailable", corruptErr.Error.Code)
	}

	// Symlinked spec.json is rejected strictly via readRegularFileStrict.
	symDelegDir := filepath.Join(stateDir, "delegations", "dlg-beefcafe1234")
	if err := os.MkdirAll(symDelegDir, 0o700); err != nil {
		t.Fatal(err)
	}
	targetSpec := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(targetSpec, []byte(`{"version":1,"id":"dlg-beefcafe1234","goal":"x","created_by":"desk","created_at":"2026-12-06T04:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetSpec, filepath.Join(symDelegDir, "spec.json")); err != nil {
		t.Fatal(err)
	}
	symErr := mcpDecodeDomainError(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "c-symlink", mcpProtocolVersion, "qm_run_cancel", map[string]any{
		"v": 1, "run_id": "run-g-beefcafe1234", "idempotency_key": "c-sym-1",
	})))
	if symErr.Error.Code != qmpUnavailable {
		t.Fatalf("symlinked spec.json cancel code = %q, want unavailable", symErr.Error.Code)
	}

	// Case-insensitive operator-creator protection (mixed-case cfg.Operator and legacy alias).
	for idx, opCreator := range []string{"ALICE", "Alice", strings.ToLower(legacyOperatorAlias), "HUMAN", "Operator"} {
		dOp, cerr := CreateDelegation(DelegationRequest{Goal: "Op run " + opCreator, Task: "work-0142", CreatedBy: opCreator}, now)
		if cerr != nil {
			t.Fatal(cerr)
		}
		dOpID, _ := CanonicalDelegationRunID(dOp.ID)
		errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, 900+idx, mcpProtocolVersion, "qm_run_cancel", map[string]any{
			"v": 1, "run_id": dOpID, "idempotency_key": "c-opcase-" + opCreator,
		})))
		if errEnv.Error.Code != qmpNotAuthorized {
			t.Fatalf("coordinator canceling operator creator %q got %q, want not_authorized", opCreator, errEnv.Error.Code)
		}
	}
}

// ---------------------------------------------------------------------------
// 13. Stage T4-Write: qm_run_reply (coordinator only, floors, canonical run-g-*)

func TestMCPRunReplyCoordinatorFloorsCanonicalIDAndRedaction(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)

	cfg := defaultConfig()
	cfg.CoordinatorMode = coordinatorModeDelegated
	now := time.Date(2026, 12, 6, 5, 0, 0, 0, time.UTC)
	wokeCount := 0
	coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, cfg, mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now }
		sc.WakeDesk = func(time.Time) bool {
			wokeCount++
			return true
		}
	})

	d, err := CreateDelegation(DelegationRequest{Goal: "Complete stage T4-Write", Task: "work-0142", CreatedBy: qmpKindDesk}, now)
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := CanonicalDelegationRunID(d.ID)

	// 1. Canonical run-g-* only; verb run and bare legacy id refused.
	for _, tc := range []struct {
		name     string
		runID    string
		wantCode qmpCode
	}{
		{"bare dlg id", d.ID, qmpInvalidRequest},
		{"verb run refused", "run-v-" + strings.Repeat("a", 64), qmpInvalidRequest},
		{"reserved run-a refused", "run-a-" + strings.Repeat("b", 32), qmpUnsupportedAuthority},
		{"missing goal run", "run-g-000000000000", qmpNotFound},
	} {
		errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-"+tc.name, mcpProtocolVersion, "qm_run_reply", map[string]any{
			"v": 1, "run_id": tc.runID, "status": "parked", "summary": "Waiting on verification results.",
		})))
		if errEnv.Error.Code != tc.wantCode {
			t.Fatalf("%s: code = %q, want %q", tc.name, errEnv.Error.Code, tc.wantCode)
		}
	}

	// 2. Nested spoofed privilege field & case-variant key inside result fail with -32602.
	nestedSpoof := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-spoof", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": runID,
		"result": map[string]any{"outcome": "done", "summary": "Completed the task cleanly.", "Actor": "operator"},
	}))
	if nestedSpoof.Error == nil || nestedSpoof.Error.Code != mcpErrInvalidParams {
		t.Fatalf("nested spoof got %+v, want -32602", nestedSpoof.Error)
	}
	nestedCase := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-case", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": runID,
		"result": map[string]any{"Outcome": "done", "summary": "Completed the task cleanly."},
	}))
	if nestedCase.Error == nil || nestedCase.Error.Code != mcpErrInvalidParams {
		t.Fatalf("nested case-variant got %+v, want -32602", nestedCase.Error)
	}

	// 3. Park transition succeeds.
	parkRes := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-park", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": runID, "status": "parked", "summary": "Waiting on CI verification run.",
	})))
	if parkRes.IsError || !strings.Contains(parkRes.Content[0].Text, `"state":"parked"`) {
		t.Fatalf("park reply failed: %s", parkRes.Content[0].Text)
	}

	// 4. Floor refusals & /tap/ Safe URL refusal leave delegation open.
	badSummary := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-floor-sum", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": runID, "status": "done", "summary": "ok",
	})))
	if badSummary.Error.Code != qmpInvalidResult || badSummary.Error.Details["floor"] != runFloorSummary {
		t.Fatalf("placeholder summary got %+v, want invalid_result(summary)", badSummary.Error)
	}
	// Regression: blank/whitespace tasks in prose done reply MUST NOT bypass done_names_work floor,
	// and null elements in tasks arrays MUST be rejected with -32602 while leaving delegation open.
	for _, blankTasks := range [][]string{{""}, {"   "}, {"", " \t "}} {
		blankRes := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-blank-beads", mcpProtocolVersion, "qm_run_reply", map[string]any{
			"v": 1, "run_id": runID, "status": "done",
			"summary": "Completed the work cleanly and verified all tests.",
			"beads":   blankTasks,
		})))
		if blankRes.Error.Code != qmpInvalidResult || blankRes.Error.Details["floor"] != runFloorDoneNamesWork {
			t.Fatalf("blank prose tasks %q got %+v, want invalid_result(done_names_work)", blankTasks, blankRes.Error)
		}
	}
	nullProseTasks := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-null-beads", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": runID, "status": "done",
		"summary": "Completed the work cleanly and verified all tests.",
		"beads":   []any{nil},
	}))
	if nullProseTasks.Error == nil || nullProseTasks.Error.Code != mcpErrInvalidParams {
		t.Fatalf("task=[null] got resp=%s err=%+v, want -32602", string(nullProseTasks.Result), nullProseTasks.Error)
	}
	nullResultTasks := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-null-res-beads", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": runID,
		"result": map[string]any{
			"outcome": "done",
			"summary": "Completed the work cleanly and verified all tests.",
			"beads":   []any{nil},
		},
	}))
	if nullResultTasks.Error == nil || nullResultTasks.Error.Code != mcpErrInvalidParams {
		t.Fatalf("result.task=[null] got resp=%s err=%+v, want -32602", string(nullResultTasks.Result), nullResultTasks.Error)
	}
	// Verify delegation is still open (parked) and desk was never woken.
	stillOpen, err := GetDelegation(d.ID)
	if err != nil || stillOpen.Terminal || wokeCount != 0 {
		t.Fatalf("floor/null refusals must leave delegation open without waking desk: state=%q term=%v woke=%d err=%v",
			stillOpen.State, stillOpen.Terminal, wokeCount, err)
	}
	badVerified := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-floor-ver", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": runID,
		"result": map[string]any{
			"outcome": "done",
			"summary": "Completed all checks cleanly.",
			"beads":   []string{"work-0142"},
			"verified": []any{
				map[string]any{"field": "beads", "by": "coordinator", "at": now.Format(time.RFC3339)},
			},
		},
	})))
	if badVerified.Error.Code != qmpInvalidResult || badVerified.Error.Details["floor"] != runFloorVerified {
		t.Fatalf("verified spoof got %+v, want invalid_result(verified)", badVerified.Error)
	}
	badTapURL := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-tap", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": runID,
		"result": map[string]any{
			"outcome": "done",
			"summary": "Completed all checks cleanly.",
			"changes": []any{
				map[string]any{"kind": "pr", "url": "http://control-host.example.ts.net:8642/tap/secret-bearer"},
			},
		},
	})))
	if badTapURL.Error.Code != qmpInvalidRequest {
		t.Fatalf("/tap/ URL in change got %+v, want invalid_request", badTapURL.Error)
	}
	cancelRedirect := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-cancel", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": runID, "status": "canceled", "summary": "nope",
	})))
	if cancelRedirect.Error.Code != qmpInvalidRequest || cancelRedirect.Error.Details["redirect_operation"] != "run.cancel" {
		t.Fatalf("status=canceled got %+v, want redirect to run.cancel", cancelRedirect.Error)
	}

	// 5. Valid typed done reply finishes delegation, wakes desk, and scrubs host paths.
	doneRes := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-done", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": runID,
		"result": map[string]any{
			"outcome":   "done",
			"summary":   "Shipped changes cleanly and verified all tests.",
			"beads":     []string{"work-0142"},
			"changes":   []any{map[string]any{"kind": "pr", "url": "https://github.com/example/service-api/pull/99", "state": "merged"}},
			"artifacts": []any{map[string]any{"path": "/home/example/private/report.md"}},
		},
	})))
	if doneRes.IsError {
		t.Fatalf("typed done reply failed: %s", doneRes.Content[0].Text)
	}
	if wokeCount != 1 {
		t.Fatalf("wokeCount = %d, want 1", wokeCount)
	}
	if strings.Contains(doneRes.Content[0].Text, "/home/example/") {
		t.Fatalf("qm_run_reply leaked raw host path: %s", doneRes.Content[0].Text)
	}
	var repEnv mcpRunReplyEnvelope
	if err := json.Unmarshal(doneRes.StructuredContent, &repEnv); err != nil {
		t.Fatal(err)
	}
	if repEnv.State != DelegationDone || !repEnv.Terminal || repEnv.Deduped || repEnv.DeskEvent != string(DeskDelegationDone) {
		t.Fatalf("unexpected reply envelope: %+v", repEnv)
	}

	// 6. Repeating same outcome reports deduped=true without waking desk again;
	// different outcome fails with invalid_transition.
	dupRes := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-dup", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": runID, "status": "done", "summary": "Shipped changes cleanly and verified all tests.", "beads": []string{"work-0142"},
	})))
	if dupRes.IsError || !strings.Contains(dupRes.Content[0].Text, `"deduped":true`) || wokeCount != 1 {
		t.Fatalf("duplicate reply unexpected: woke=%d body=%s", wokeCount, dupRes.Content[0].Text)
	}
	diffErr := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-diff", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": runID, "status": "blocked", "summary": "Tried to flip finished run to blocked.", "error": "nope",
	})))
	if diffErr.Error.Code != qmpInvalidTransition {
		t.Fatalf("conflicting terminal reply code = %q, want invalid_transition", diffErr.Error.Code)
	}

	// 7. Corrupt delegation on disk returns unavailable and appends zero bytes.
	corruptDir := filepath.Join(stateDir, "delegations", "dlg-cafebabe1234")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "spec.json"), []byte(`{"version":1,"id":"dlg-cafebabe1234","goal":"test","created_at":"2026-12-06T05:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tornBytes := []byte("{torn-json-line\n")
	eventsPath := filepath.Join(corruptDir, "events.jsonl")
	if err := os.WriteFile(eventsPath, tornBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	corruptRep := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "rep-corrupt", mcpProtocolVersion, "qm_run_reply", map[string]any{
		"v": 1, "run_id": "run-g-cafebabe1234", "status": "parked", "summary": "Should fail closed on corrupt log.",
	})))
	if corruptRep.Error.Code != qmpUnavailable {
		t.Fatalf("corrupt delegation reply code = %q, want unavailable", corruptRep.Error.Code)
	}
	gotEvents, err := os.ReadFile(eventsPath)
	if err != nil || !bytes.Equal(gotEvents, tornBytes) {
		t.Fatalf("corrupt delegation events.jsonl was modified: got=%q err=%v", string(gotEvents), err)
	}
}

// ---------------------------------------------------------------------------
// 14. Stage T4-Write: qm_tell (deadlines, scoped idempotency; a worker's
// scoped tell is in siblingdigest_test.go)

func TestMCPTellCoordinatorDeadlinesIdempotencyAndSafety(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)

	now := time.Date(2026, 12, 6, 6, 0, 0, 0, time.UTC)
	workerState := "idle"
	var typed []string
	msgEnv := messageEnv{
		cfg: defaultConfig(),
		now: func() time.Time { return now },
		show: func(id string) (Task, error) {
			if id == "work-0142" {
				return Task{ID: "work-0142", Status: StatusInProgress}, nil
			}
			return Task{}, errTaskNotFound
		},
		getenv: mcpTestEnvMap(layerEnv, layerExec),
		agentFor: func(host, name string) (*Agent, error) {
			if name == agentName("work-0142") {
				return &Agent{Name: name, PaneID: "w1:p1", Status: workerState}, nil
			}
			return nil, nil
		},
		typeInto: func(host, pane, text string) error {
			typed = append(typed, text)
			return nil
		},
		enforce: func(Task, string, string) (string, error) { return "", nil },
		note:    func(string, string) error { return nil },
		logf:    func(string, ...any) {},
	}
	coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, defaultConfig(), mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now }
		sc.MessageEnv = &msgEnv
	})

	// 1. Immediate delivery to idle worker with scoped idempotency_key.
	t1 := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "tell-1", mcpProtocolVersion, "qm_tell", map[string]any{
		"v":               1,
		"bead":            "work-0142",
		"text":            "Rebase onto main and re-run race tests.",
		"idempotency_key": "tell-k1",
	})))
	if t1.IsError {
		t.Fatalf("qm_tell failed: %s", t1.Content[0].Text)
	}
	var env1 mcpTellEnvelope
	if err := json.Unmarshal(t1.StructuredContent, &env1); err != nil {
		t.Fatal(err)
	}
	if env1.Status != "delivered" || env1.Message.State != messageDelivered || env1.Deduped {
		t.Fatalf("unexpected tell result: %+v", env1)
	}
	if env1.Message.Key != "tell-k1" {
		t.Fatalf("message key = %q, want client key tell-k1 (must not expose internal hash)", env1.Message.Key)
	}
	if env1.Message.From == nil || env1.Message.From.Kind != qmpKindCoordinator || env1.Message.From.Attestation.Level != qmpAttestAgent {
		t.Fatalf("unexpected sender actor: %+v", env1.Message.From)
	}
	if len(typed) != 1 {
		t.Fatalf("typed count = %d, want 1", len(typed))
	}

	// Replay with same key returns deduped=true without sending twice.
	t2 := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "tell-2", mcpProtocolVersion, "qm_tell", map[string]any{
		"v":               1,
		"bead":            "work-0142",
		"text":            "Rebase onto main and re-run race tests.",
		"idempotency_key": "tell-k1",
	})))
	var env2 mcpTellEnvelope
	if err := json.Unmarshal(t2.StructuredContent, &env2); err != nil {
		t.Fatal(err)
	}
	if !env2.Deduped || env2.Message.ID != env1.Message.ID || len(typed) != 1 {
		t.Fatalf("tell replay broke dedupe: env=%+v typed=%d", env2, len(typed))
	}

	// Conflicting text on same key -> sanitized key_conflict (no msg- ID or internal mk- hash).
	tConf := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "tell-conf", mcpProtocolVersion, "qm_tell", map[string]any{
		"v":               1,
		"bead":            "work-0142",
		"text":            "Different instruction.",
		"idempotency_key": "tell-k1",
	})))
	if tConf.Error.Code != qmpKeyConflict || tConf.Error.Details["key"] != "tell-k1" {
		t.Fatalf("tell conflict = %+v, want sanitized key_conflict", tConf.Error)
	}
	if _, leakedID := tConf.Error.Details["id"]; leakedID || strings.Contains(tConf.Error.Message, "mk-") {
		t.Fatalf("tell key_conflict leaked internal details: %+v", tConf.Error)
	}

	// 2. Busy worker: without not_after -> worker_working; with future not_after -> held; past not_after -> message_expired.
	workerState = "working"
	busyErr := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "tell-busy", mcpProtocolVersion, "qm_tell", map[string]any{
		"v": 1, "bead": "work-0142", "text": "Immediate while busy",
	})))
	if busyErr.Error.Code != qmpWorkerWorking {
		t.Fatalf("busy tell code = %q, want worker_working", busyErr.Error.Code)
	}

	heldRes := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "tell-held", mcpProtocolVersion, "qm_tell", map[string]any{
		"v":         1,
		"bead":      "work-0142",
		"text":      "Wait until idle then check logs.",
		"not_after": now.Add(10 * time.Minute).Format(time.RFC3339),
	})))
	if heldRes.IsError || !strings.Contains(heldRes.Content[0].Text, `"status":"held"`) {
		t.Fatalf("held tell failed: %s", heldRes.Content[0].Text)
	}

	expErr := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "tell-exp", mcpProtocolVersion, "qm_tell", map[string]any{
		"v":         1,
		"bead":      "work-0142",
		"text":      "Already expired.",
		"not_after": now.Format(time.RFC3339),
	})))
	if expErr.Error.Code != qmpMessageExpired {
		t.Fatalf("expired tell code = %q, want message_expired", expErr.Error.Code)
	}

	// Unknown task -> not_found.
	nfErr := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "tell-nf", mcpProtocolVersion, "qm_tell", map[string]any{
		"v": 1, "bead": "work-9999", "text": "Missing task.",
	})))
	if nfErr.Error.Code != qmpNotFound {
		t.Fatalf("missing task tell code = %q, want not_found", nfErr.Error.Code)
	}

	// Response scrubs /tap/ URLs even if echoed inside message text.
	workerState = "idle"
	tapTell := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "tell-tap", mcpProtocolVersion, "qm_tell", map[string]any{
		"v": 1, "bead": "work-0142", "text": "Never use http://box.example.ts.net:8642/tap/secret-bearer",
	})))
	if tapTell.IsError || strings.Contains(tapTell.Content[0].Text, "/tap/secret-bearer") {
		t.Fatalf("qm_tell response leaked /tap/ URL: %s", tapTell.Content[0].Text)
	}
}

// ---------------------------------------------------------------------------
// 15. Stage T4-Write: qm_signal_emit & qm_lease_* (role scoping, isolation, idempotency)

func TestMCPSignalEmitAndLeaseWritesRoleScopeIsolationAndIdempotency(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)

	now := time.Date(2026, 12, 6, 7, 0, 0, 0, time.UTC)
	var denied []string
	logDenied := func(task, tool, detail string) {
		denied = append(denied, task+":"+tool)
	}

	wASrv := mcpNewTestServer(t, roleImplementer, defaultConfig(), mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142"), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now }
		sc.JournalScopeDenied = logDenied
	})
	wBSrv := mcpNewTestServer(t, roleRollout, defaultConfig(), mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0143", "QUARTERMASTER_ROLE", roleRollout), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now }
		sc.JournalScopeDenied = logDenied
	})
	coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, defaultConfig(), mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now }
		sc.JournalScopeDenied = logDenied
	})

	// --- Signals ---
	// 1. Worker A emits own-task signal with safe evidence and scoped idempotency_key.
	sigA1 := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wASrv, mcpTestCallReq(t, "sig-a1", mcpProtocolVersion, "qm_signal_emit", map[string]any{
		"v":               1,
		"name":            "deploy",
		"value":           "verified",
		"evidence":        []string{"https://github.com/example/service-api/pull/88", "commit:7c9e2a1f"},
		"note":            "Checked http://box.example.ts.net:8642/tap/sig-secret",
		"idempotency_key": "shared-literal-key",
	})))
	if sigA1.IsError {
		t.Fatalf("worker A signal emit failed: %s", sigA1.Content[0].Text)
	}
	if strings.Contains(sigA1.Content[0].Text, "/tap/sig-secret") {
		t.Fatalf("qm_signal_emit leaked /tap/ token: %s", sigA1.Content[0].Text)
	}
	var sEnvA mcpSignalEmitEnvelope
	if err := json.Unmarshal(sigA1.StructuredContent, &sEnvA); err != nil {
		t.Fatal(err)
	}
	if sEnvA.Signal != "work-0142/deploy" || sEnvA.Record.Source != signalAsserted || sEnvA.Record.By == nil || sEnvA.Record.By.Attestation.Via != qmpViaMCP {
		t.Fatalf("unexpected signal record: %+v", sEnvA)
	}

	// Same literal idempotency_key on Worker B and Coordinator MUST NOT collide with Worker A.
	sigB1 := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wBSrv, mcpTestCallReq(t, "sig-b1", mcpProtocolVersion, "qm_signal_emit", map[string]any{
		"v":               1,
		"name":            "deploy",
		"value":           "ready",
		"idempotency_key": "shared-literal-key",
	})))
	if sigB1.IsError {
		t.Fatalf("worker B signal emit with same literal key collided: %s", sigB1.Content[0].Text)
	}
	sigC1 := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "sig-c1", mcpProtocolVersion, "qm_signal_emit", map[string]any{
		"v":               1,
		"bead":            "work-0144",
		"name":            "deploy",
		"value":           "pending",
		"idempotency_key": "shared-literal-key",
	})))
	if sigC1.IsError {
		t.Fatalf("coordinator signal emit with same literal key collided: %s", sigC1.Content[0].Text)
	}

	// Replay on Worker A deduplicates; conflicting value on Worker A returns sanitized key_conflict.
	sigADup := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wASrv, mcpTestCallReq(t, "sig-adup", mcpProtocolVersion, "qm_signal_emit", map[string]any{
		"v":               1,
		"name":            "deploy",
		"value":           "verified",
		"evidence":        []string{"https://github.com/example/service-api/pull/88", "commit:7c9e2a1f"},
		"note":            "Checked http://box.example.ts.net:8642/tap/sig-secret",
		"idempotency_key": "shared-literal-key",
	})))
	if !strings.Contains(sigADup.Content[0].Text, `"deduped":true`) {
		t.Fatalf("expected deduped=true on signal replay, got %s", sigADup.Content[0].Text)
	}
	sigAConf := mcpDecodeDomainError(t, mcpRoundTrip(t, wASrv, mcpTestCallReq(t, "sig-aconf", mcpProtocolVersion, "qm_signal_emit", map[string]any{
		"v":               1,
		"name":            "deploy",
		"value":           "failed",
		"idempotency_key": "shared-literal-key",
	})))
	if sigAConf.Error.Code != qmpKeyConflict || sigAConf.Error.Details["key"] != "shared-literal-key" {
		t.Fatalf("signal conflict = %+v", sigAConf.Error)
	}
	if _, hasID := sigAConf.Error.Details["id"]; hasID || strings.Contains(sigAConf.Error.Message, "mk-") {
		t.Fatalf("signal key_conflict leaked internal details: %+v", sigAConf.Error)
	}

	// Cross-task worker emit and /tap/ evidence URL refused.
	sigCross := mcpDecodeDomainError(t, mcpRoundTrip(t, wASrv, mcpTestCallReq(t, "sig-cross", mcpProtocolVersion, "qm_signal_emit", map[string]any{
		"v": 1, "bead": "work-0143", "name": "deploy", "value": "verified",
	})))
	if sigCross.Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-task signal emit code = %q, want not_authorized", sigCross.Error.Code)
	}
	sigTap := mcpDecodeDomainError(t, mcpRoundTrip(t, wASrv, mcpTestCallReq(t, "sig-tap", mcpProtocolVersion, "qm_signal_emit", map[string]any{
		"v": 1, "name": "deploy", "value": "verified",
		"evidence": []string{"http://control-host.example.ts.net:8642/tap/secret123"},
	})))
	if sigTap.Error.Code != qmpInvalidRequest {
		t.Fatalf("/tap/ evidence on signal emit code = %q, want invalid_request", sigTap.Error.Code)
	}
	// Coordinator omitting task fails with -32602.
	sigCoordNoTask := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "sig-cnobead", mcpProtocolVersion, "qm_signal_emit", map[string]any{
		"v": 1, "name": "deploy", "value": "verified",
	}))
	if sigCoordNoTask.Error == nil || sigCoordNoTask.Error.Code != mcpErrInvalidParams {
		t.Fatalf("coordinator qm_signal_emit without task got %+v, want -32602", sigCoordNoTask.Error)
	}
	// Null element in evidence array fails with -32602.
	sigNullEv := mcpRoundTrip(t, wASrv, mcpTestCallReq(t, "sig-nullev", mcpProtocolVersion, "qm_signal_emit", map[string]any{
		"v": 1, "name": "deploy", "value": "verified", "evidence": []any{nil},
	}))
	if sigNullEv.Error == nil || sigNullEv.Error.Code != mcpErrInvalidParams {
		t.Fatalf("signal evidence=[null] got %+v, want -32602", sigNullEv.Error)
	}

	// --- Leases ---
	// 2. Worker A acquires iac:staging with scoped idempotency_key.
	lseA1 := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wASrv, mcpTestCallReq(t, "lse-a1", mcpProtocolVersion, "qm_lease_acquire", map[string]any{
		"v":               1,
		"resource":        "iac:staging",
		"ttl_seconds":     600,
		"purpose":         "apply stack secret-purpose-from-work-0142 http://box.example.ts.net:8642/tap/lse-secret",
		"idempotency_key": "lease-shared-k1",
	})))
	if lseA1.IsError {
		t.Fatalf("worker A lease acquire failed: %s", lseA1.Content[0].Text)
	}
	if strings.Contains(lseA1.Content[0].Text, "/tap/lse-secret") {
		t.Fatalf("qm_lease_acquire leaked /tap/ token: %s", lseA1.Content[0].Text)
	}
	var lEnvA mcpLeaseWriteEnvelope
	if err := json.Unmarshal(lseA1.StructuredContent, &lEnvA); err != nil {
		t.Fatal(err)
	}
	if lEnvA.Outcome != "acquired" || lEnvA.Lease.Fencing != 1 || lEnvA.Lease.Holder.Task != "work-0142" {
		t.Fatalf("unexpected lease acquire: %+v", lEnvA)
	}

	// Worker B trying to acquire iac:staging gets lease_held WITHOUT Worker A's free-text purpose.
	lseHeld := mcpDecodeDomainError(t, mcpRoundTrip(t, wBSrv, mcpTestCallReq(t, "lse-held", mcpProtocolVersion, "qm_lease_acquire", map[string]any{
		"v": 1, "resource": "iac:staging", "ttl_seconds": 600,
	})))
	if lseHeld.Error.Code != qmpLeaseHeld {
		t.Fatalf("contended lease code = %q, want lease_held", lseHeld.Error.Code)
	}
	if _, hasPurpose := lseHeld.Error.Details["purpose"]; hasPurpose || strings.Contains(lseHeld.Error.Message, "secret-purpose-from-work-0142") {
		t.Fatalf("lease_held leaked foreign task purpose: %+v", lseHeld.Error)
	}

	// Worker B acquires a different resource with the EXACT same literal key "lease-shared-k1" -> zero collision.
	lseBOther := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wBSrv, mcpTestCallReq(t, "lse-b-other", mcpProtocolVersion, "qm_lease_acquire", map[string]any{
		"v": 1, "resource": "iac:other", "ttl_seconds": 600, "idempotency_key": "lease-shared-k1",
	})))
	if lseBOther.IsError {
		t.Fatalf("worker B lease acquire with same literal key collided: %s", lseBOther.Content[0].Text)
	}
	// Worker A conflicting payload on "lease-shared-k1" -> sanitized key_conflict.
	lseAConf := mcpDecodeDomainError(t, mcpRoundTrip(t, wASrv, mcpTestCallReq(t, "lse-aconf", mcpProtocolVersion, "qm_lease_acquire", map[string]any{
		"v": 1, "resource": "iac:different", "ttl_seconds": 600, "idempotency_key": "lease-shared-k1",
	})))
	if lseAConf.Error.Code != qmpKeyConflict || lseAConf.Error.Details["key"] != "lease-shared-k1" {
		t.Fatalf("lease conflict = %+v", lseAConf.Error)
	}
	if _, hasID := lseAConf.Error.Details["id"]; hasID || strings.Contains(lseAConf.Error.Message, "mk-") {
		t.Fatalf("lease key_conflict leaked internal details: %+v", lseAConf.Error)
	}

	// Worker B trying to renew or release Worker A's active lease gets uniform not_found
	// indistinguishable from a non-existent lease_id (zero existence oracle).
	absentRenew := mcpDecodeDomainError(t, mcpRoundTrip(t, wBSrv, mcpTestCallReq(t, "lse-ren-abs", mcpProtocolVersion, "qm_lease_renew", map[string]any{
		"v": 1, "lease_id": "lse-000000000000",
	})))
	foreignRenew := mcpDecodeDomainError(t, mcpRoundTrip(t, wBSrv, mcpTestCallReq(t, "lse-ren-for", mcpProtocolVersion, "qm_lease_renew", map[string]any{
		"v": 1, "lease_id": lEnvA.Lease.ID,
	})))
	if foreignRenew.Error.Code != qmpNotFound || !reflect.DeepEqual(foreignRenew, absentRenew) {
		t.Fatalf("lease renew oracle: foreign=%+v absent=%+v", foreignRenew.Error, absentRenew.Error)
	}
	absentRel := mcpDecodeDomainError(t, mcpRoundTrip(t, wBSrv, mcpTestCallReq(t, "lse-rel-abs", mcpProtocolVersion, "qm_lease_release", map[string]any{
		"v": 1, "lease_id": "lse-000000000000",
	})))
	foreignRel := mcpDecodeDomainError(t, mcpRoundTrip(t, wBSrv, mcpTestCallReq(t, "lse-rel-for", mcpProtocolVersion, "qm_lease_release", map[string]any{
		"v": 1, "lease_id": lEnvA.Lease.ID,
	})))
	if foreignRel.Error.Code != qmpNotFound || !reflect.DeepEqual(foreignRel, absentRel) {
		t.Fatalf("lease release oracle: foreign=%+v absent=%+v", foreignRel.Error, absentRel.Error)
	}

	// Cross-task task parameter on lease acquire/renew/release refused with not_authorized.
	for _, tool := range []string{"qm_lease_acquire", "qm_lease_renew", "qm_lease_release"} {
		args := map[string]any{"v": 1, "bead": "work-0142"}
		if tool == "qm_lease_acquire" {
			args["resource"] = "iac:staging"
		} else {
			args["lease_id"] = lEnvA.Lease.ID
		}
		errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, wBSrv, mcpTestCallReq(t, "cross-"+tool, mcpProtocolVersion, tool, args)))
		if errEnv.Error.Code != qmpNotAuthorized {
			t.Fatalf("cross-task %s code = %q, want not_authorized", tool, errEnv.Error.Code)
		}
	}

	// Worker A renews and releases its own lease; then Worker B cannot probe ended foreign lease
	// and can acquire iac:staging with strictly higher fencing token (2).
	now = now.Add(2 * time.Minute)
	renA := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wASrv, mcpTestCallReq(t, "lse-ren-a", mcpProtocolVersion, "qm_lease_renew", map[string]any{
		"v": 1, "lease_id": lEnvA.Lease.ID, "ttl_seconds": 900,
	})))
	if renA.IsError || !strings.Contains(renA.Content[0].Text, `"outcome":"renewed"`) {
		t.Fatalf("worker A lease renew failed: %s", renA.Content[0].Text)
	}
	relA := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wASrv, mcpTestCallReq(t, "lse-rel-a", mcpProtocolVersion, "qm_lease_release", map[string]any{
		"v": 1, "lease_id": lEnvA.Lease.ID,
	})))
	if relA.IsError || !strings.Contains(relA.Content[0].Text, `"outcome":"released"`) {
		t.Fatalf("worker A lease release failed: %s", relA.Content[0].Text)
	}

	// Worker B renewing Worker A's ended lease MUST stay uniform not_found (no resource leak).
	foreignEndedRenew := mcpDecodeDomainError(t, mcpRoundTrip(t, wBSrv, mcpTestCallReq(t, "lse-ren-ended", mcpProtocolVersion, "qm_lease_renew", map[string]any{
		"v": 1, "lease_id": lEnvA.Lease.ID,
	})))
	if !reflect.DeepEqual(foreignEndedRenew, absentRenew) {
		t.Fatalf("ended foreign lease renew leaked details: got=%+v want=%+v", foreignEndedRenew.Error, absentRenew.Error)
	}

	// Worker B now acquires iac:staging with strictly higher fencing token (2).
	lseBAcq := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wBSrv, mcpTestCallReq(t, "lse-b-acq", mcpProtocolVersion, "qm_lease_acquire", map[string]any{
		"v": 1, "resource": "iac:staging", "ttl_seconds": 600,
	})))
	var lEnvB mcpLeaseWriteEnvelope
	if err := json.Unmarshal(lseBAcq.StructuredContent, &lEnvB); err != nil {
		t.Fatal(err)
	}
	if lEnvB.Outcome != "acquired" || lEnvB.Lease.Fencing != 2 || lEnvB.Lease.Holder.Task != "work-0143" {
		t.Fatalf("worker B re-acquire unexpected: %+v", lEnvB)
	}

	// Invalid and int64-overflowing TTLs fail with invalid_request on both acquire and renew
	// without wrapping time.Duration into the valid 60s..24h window or persisting corrupt lease.json.
	for _, badSec := range []int64{
		0, -1, 59, 86401,
		5534023222200,  // overflows int64 * time.Second into ~+87.13s
		-1844674407300, // underflows int64 * time.Second into ~+70.96s
		math.MaxInt64,
		math.MinInt64,
	} {
		badAcq := mcpDecodeDomainError(t, mcpRoundTrip(t, wASrv, mcpTestCallReq(t, "lse-bad-ttl", mcpProtocolVersion, "qm_lease_acquire", map[string]any{
			"v": 1, "resource": "iac:ttltest", "ttl_seconds": badSec,
		})))
		if badAcq.Error.Code != qmpInvalidRequest {
			t.Fatalf("acquire ttl_seconds=%d code = %q, want invalid_request", badSec, badAcq.Error.Code)
		}
		badRen := mcpDecodeDomainError(t, mcpRoundTrip(t, wBSrv, mcpTestCallReq(t, "lse-bad-ren-ttl", mcpProtocolVersion, "qm_lease_renew", map[string]any{
			"v": 1, "lease_id": lEnvB.Lease.ID, "ttl_seconds": badSec,
		})))
		if badRen.Error.Code != qmpInvalidRequest {
			t.Fatalf("renew ttl_seconds=%d code = %q, want invalid_request", badSec, badRen.Error.Code)
		}
	}
	// Verify iac:ttltest was never created and lEnvB's lease TTL was untouched.
	if _, err := showLease("iac:ttltest"); err == nil {
		t.Fatal("invalid/overflowing ttl_seconds must not persist a lease")
	}
	stillB, err := showLease("iac:staging")
	if err != nil || stillB.TTLSeconds != 600 || !stillB.ExpiresAt.Equal(lEnvB.Lease.ExpiresAt) {
		t.Fatalf("overflowing renew mutated lease: got=%+v want=%+v err=%v", stillB, lEnvB.Lease, err)
	}

	// Coordinator manages leases on explicit task and requires task parameter.
	coordNoTask := mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "lse-cnobead", mcpProtocolVersion, "qm_lease_acquire", map[string]any{
		"v": 1, "resource": "iac:coord-test",
	}))
	if coordNoTask.Error == nil || coordNoTask.Error.Code != mcpErrInvalidParams {
		t.Fatalf("coordinator lease acquire without task got %+v, want -32602", coordNoTask.Error)
	}
	coordAcq := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "lse-cacq", mcpProtocolVersion, "qm_lease_acquire", map[string]any{
		"v": 1, "bead": "work-0144", "resource": "iac:coord-test", "ttl_seconds": 300,
	})))
	if coordAcq.IsError || !strings.Contains(coordAcq.Content[0].Text, `"outcome":"acquired"`) {
		t.Fatalf("coordinator lease acquire failed: %s", coordAcq.Content[0].Text)
	}

	if len(denied) == 0 {
		t.Fatal("expected SCOPE_DENIED journal entries for cross-task signal/lease denials")
	}
}

func TestV2AuthB_MCPT0PermanentOmissionAndMinus32602(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	profiles := []struct {
		name string
		env  func(string) string
	}{
		{roleImplementer, mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142")},
		{roleReviewer, mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleReviewer)},
		{roleInvestigator, mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator)},
		{roleRollout, mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleRollout)},
		{mcpProfileCoordinator, mcpTestEnvMap(layerEnv, layerExec)},
		{mcpProfileDesk, mcpTestEnvMap(layerEnv, layerDesk)},
	}
	t0Forbidden := []string{
		"decision.answer",
		"qm_decision_answer",
		"autonomy.check",
		"autonomy.set",
		"qm_autonomy_set",
		"close",
		"qm_close",
		"plan.approve",
		"qm_plan_approve",
		"obligation.report",
		"qm_obligation_report",
		"tap.links",
		"qm_tap_links",
	}

	for _, p := range profiles {
		t.Run(p.name, func(t *testing.T) {
			srv := mcpNewTestServer(t, p.name, defaultConfig(), p.env, func(sc *mcpServerConfig) {
				sc.StateDir = stateDir
				sc.Now = func() time.Time { return now }
			})
			listResp := mcpRoundTrip(t, srv, mcpTestReqJSON(t, "list-"+p.name, "tools/list", map[string]any{"_meta": mcpTestMeta(mcpProtocolVersion)}))
			if listResp.Error != nil {
				t.Fatalf("tools/list error: %+v", listResp.Error)
			}
			var listResult struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			}
			if err := json.Unmarshal(listResp.Result, &listResult); err != nil {
				t.Fatal(err)
			}
			listed := make(map[string]bool, len(listResult.Tools))
			for _, tool := range listResult.Tools {
				listed[tool.Name] = true
			}
			for _, verb := range t0Forbidden {
				if listed[verb] {
					t.Fatalf("profile %s listed forbidden T0 tool %q", p.name, verb)
				}
				callResp := mcpRoundTrip(t, srv, mcpTestCallReq(t, "call-"+verb, mcpProtocolVersion, verb, map[string]any{"v": 1}))
				if callResp.Error == nil || callResp.Error.Code != mcpErrInvalidParams {
					t.Fatalf("profile %s direct T0 call %q got %+v, want JSON-RPC -32602", p.name, verb, callResp)
				}
			}
		})
	}

	// qm_run_submit on desk refuses CLOSE with 503 delegated_close_disabled (D1) and ANSWER with 400.
	deskSrv := mcpNewTestServer(t, mcpProfileDesk, defaultConfig(), mcpTestEnvMap(layerEnv, layerDesk), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now }
	})
	closeErr := mcpDecodeDomainError(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "sub-close", mcpProtocolVersion, "qm_run_submit", map[string]any{
		"v": 1, "idempotency_key": "mcp-close-d1", "kind": "verb", "verb": "CLOSE", "target": "work-0142",
	})))
	if closeErr.Error.Code != qmpUnsupportedAuthority || closeErr.Error.Details["reason"] != "delegated_close_disabled" || closeErr.Error.Details["required_gate"] != "D1" {
		t.Fatalf("MCP CLOSE refusal = %+v", closeErr.Error)
	}
	ansErr := mcpDecodeDomainError(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "sub-ans", mcpProtocolVersion, "qm_run_submit", map[string]any{
		"v": 1, "idempotency_key": "mcp-ans-400", "kind": "verb", "verb": "ANSWER", "target": "work-0142",
	})))
	if ansErr.Error.Code != qmpInvalidRequest {
		t.Fatalf("MCP ANSWER refusal = %+v, want invalid_request", ansErr.Error)
	}
}

func TestMCPReportFriction(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	now := time.Date(2026, 12, 9, 17, 0, 0, 0, time.UTC)

	var deniedEvents []string
	journalDenied := func(task, tool, detail string) {
		deniedEvents = append(deniedEvents, task+":"+tool+":"+detail)
	}

	// 1. Read-only worker (investigator) reports friction with secrets -> scrubbed, scoped to own task, 0600 perms.
	invSrv := mcpNewTestServer(t, roleInvestigator, defaultConfig(), mcpTestEnvMap(
		"QUARTERMASTER_BEAD", "work-0142",
		"QUARTERMASTER_ROLE", roleInvestigator,
	), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now }
		sc.JournalScopeDenied = journalDenied
	})

	resp := mcpRoundTrip(t, invSrv, mcpTestCallReq(t, "fr-1", mcpProtocolVersion, "qm_report_friction", map[string]any{
		"v":        1,
		"category": "env",
		"summary":  "go test failed with token " + "ghp" + "_mcpsecret1234567890",
		"detail":   "Authorization: Bearer " + "sk" + "-proj-mcpsecretvalue999999 while fetching module",
		"tool":     "go",
	}))
	res := mcpDecodeToolCallResult(t, resp)
	if res.IsError {
		t.Fatalf("investigator qm_report_friction failed: %s", res.Content[0].Text)
	}
	var frRes mcpFrictionResult
	if err := json.Unmarshal(res.StructuredContent, &frRes); err != nil {
		t.Fatalf("unmarshal friction result: %v", err)
	}
	if frRes.Kind != "friction" || frRes.Record.Task != "work-0142" || frRes.Record.Role != roleInvestigator || frRes.Record.Source != "mcp" {
		t.Fatalf("unexpected friction result: %+v", frRes)
	}
	if !slices.Contains(frRes.Redactions, "secrets") {
		t.Fatalf("expected secrets redaction tag, got %v", frRes.Redactions)
	}
	if strings.Contains(res.Content[0].Text, "mcpsecret") {
		t.Fatalf("secret leaked in MCP response: %s", res.Content[0].Text)
	}

	// 2. Worker cross-task friction report is refused with not_authorized and journals SCOPE_DENIED.
	crossResp := mcpRoundTrip(t, invSrv, mcpTestCallReq(t, "fr-cross", mcpProtocolVersion, "qm_report_friction", map[string]any{
		"v":        1,
		"category": "tooling",
		"summary":  "cross-task attempt",
		"bead":     "work-9999",
	}))
	crossErr := mcpDecodeDomainError(t, crossResp)
	if crossErr.Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-task qm_report_friction code = %q, want not_authorized", crossErr.Error.Code)
	}
	if len(deniedEvents) != 1 || !strings.Contains(deniedEvents[0], "work-0142:qm_report_friction:") {
		t.Fatalf("expected SCOPE_DENIED journal event, got %v", deniedEvents)
	}

	// 3. Coordinator and desk can report friction with or without optional task.
	coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, defaultConfig(), mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now.Add(time.Minute) }
	})
	coordRes := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "fr-coord", mcpProtocolVersion, "qm_report_friction", map[string]any{
		"v":        1,
		"category": "harness",
		"summary":  "dispatch worktree cleanup lag",
	})))
	if coordRes.IsError {
		t.Fatalf("coordinator qm_report_friction failed: %s", coordRes.Content[0].Text)
	}
	var coordFr mcpFrictionResult
	if err := json.Unmarshal(coordRes.StructuredContent, &coordFr); err != nil {
		t.Fatal(err)
	}
	if coordFr.Record.Role != mcpProfileCoordinator || coordFr.Record.Task != "" {
		t.Fatalf("unexpected coordinator friction record: %+v", coordFr.Record)
	}

	deskSrv := mcpNewTestServer(t, mcpProfileDesk, defaultConfig(), mcpTestEnvMap(layerEnv, layerDesk), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now.Add(2 * time.Minute) }
	})
	deskRes := mcpDecodeToolCallResult(t, mcpRoundTrip(t, deskSrv, mcpTestCallReq(t, "fr-desk", mcpProtocolVersion, "qm_report_friction", map[string]any{
		"v":        1,
		"category": "docs",
		"summary":  "docs missing friction flag",
		"bead":     "work-0143",
	})))
	if deskRes.IsError {
		t.Fatalf("desk qm_report_friction failed: %s", deskRes.Content[0].Text)
	}
	var deskFr mcpFrictionResult
	if err := json.Unmarshal(deskRes.StructuredContent, &deskFr); err != nil {
		t.Fatal(err)
	}
	if deskFr.Record.Role != mcpProfileDesk || deskFr.Record.Task != "work-0143" {
		t.Fatalf("unexpected desk friction record: %+v", deskFr.Record)
	}

	// 4. Protocol & schema rejections (-32602): missing required, unknown/case-variant, spoofed privilege, forbidden argv.
	protoBad := []struct {
		name string
		args map[string]any
	}{
		{"missing category", map[string]any{"summary": "no category"}},
		{"missing summary", map[string]any{"category": "env"}},
		{"unknown role field", map[string]any{"category": "env", "summary": "x", "role": "coordinator"}},
		{"case-variant field", map[string]any{"Category": "env", "summary": "x"}},
		{"spoofed actor", map[string]any{"category": "env", "summary": "x", "actor": "operator"}},
		{"spoofed by", map[string]any{"category": "env", "summary": "x", "by": "human"}},
		{"forbidden command field", map[string]any{"category": "env", "summary": "x", "command": "go test"}},
		{"forbidden cmd field", map[string]any{"category": "env", "summary": "x", "cmd": "go test"}},
	}
	for _, tc := range protoBad {
		t.Run(tc.name, func(t *testing.T) {
			r := mcpRoundTrip(t, invSrv, mcpTestCallReq(t, "bad-"+tc.name, mcpProtocolVersion, "qm_report_friction", tc.args))
			if r.Error == nil || r.Error.Code != mcpErrInvalidParams {
				t.Fatalf("%s: got result=%s err=%+v, want -32602", tc.name, string(r.Result), r.Error)
			}
		})
	}

	// 5. Domain validation errors: invalid category, invalid task, pure-secret summary, state dir mismatch.
	for _, tc := range []struct {
		name     string
		args     map[string]any
		wantCode qmpCode
	}{
		{"invalid category", map[string]any{"category": "bogus", "summary": "something"}, qmpInvalidRequest},
		{"invalid task", map[string]any{"category": "env", "summary": "something", "bead": "bad task!"}, qmpInvalidRequest},
		{"pure-secret summary", map[string]any{"category": "env", "summary": "ghp" + "_puresecret1234567890"}, qmpInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "dom-"+tc.name, mcpProtocolVersion, "qm_report_friction", tc.args)))
			if errEnv.Error.Code != tc.wantCode {
				t.Fatalf("%s: code = %q, want %q", tc.name, errEnv.Error.Code, tc.wantCode)
			}
		})
	}

	// Verify persisted friction.jsonl contains exactly the 3 valid records, 0600 perms, and zero secrets.
	// Also verify mutating worker (implementer) with explicit matching task and state_dir mismatch fail-closed.
	implSrv := mcpNewTestServer(t, roleImplementer, defaultConfig(), mcpTestEnvMap(
		"QUARTERMASTER_BEAD", "work-0144",
	), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.Now = func() time.Time { return now.Add(3 * time.Minute) }
	})
	implRes := mcpDecodeToolCallResult(t, mcpRoundTrip(t, implSrv, mcpTestCallReq(t, "fr-impl", mcpProtocolVersion, "qm_report_friction", map[string]any{
		"v":        1,
		"category": "ci",
		"summary":  "ci cache restore timeout",
		"bead":     "work-0144",
	})))
	if implRes.IsError {
		t.Fatalf("implementer qm_report_friction failed: %s", implRes.Content[0].Text)
	}
	mismatchSrv := mcpNewTestServer(t, mcpProfileCoordinator, defaultConfig(), mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = t.TempDir()
		sc.Now = func() time.Time { return now.Add(4 * time.Minute) }
	})
	mismatchErr := mcpDecodeDomainError(t, mcpRoundTrip(t, mismatchSrv, mcpTestCallReq(t, "fr-mismatch", mcpProtocolVersion, "qm_report_friction", map[string]any{
		"v":        1,
		"category": "env",
		"summary":  "should fail closed on state dir mismatch",
	})))
	if mismatchErr.Error.Code != qmpUnavailable {
		t.Fatalf("state_dir mismatch code = %q, want unavailable", mismatchErr.Error.Code)
	}

	fPath := frictionPathInDir(stateDir)
	info, err := os.Stat(fPath)
	if err != nil {
		t.Fatalf("stat friction.jsonl: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("friction.jsonl perm = %#o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(fPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "mcpsecret") || strings.Contains(string(raw), "puresecret") {
		t.Fatalf("secret leaked on disk: %s", string(raw))
	}
	recs, err := readFrictionFromDir(stateDir, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 4 {
		t.Fatalf("persisted %d friction records, want 4: %+v", len(recs), recs)
	}
}

// ---------------------------------------------------------------------------
// 16. Consolidated Read-Only Lookup Surface (qm_query) & Compatibility Aliases

func TestMCPQueryConsolidatedParityIsolationAndValidation(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	copyFixtureTree(t, filepath.Join("testdata", "protocol", "unified", "state"), stateDir)

	cfg := defaultConfig()
	cfg.Tap.Enabled = true

	store := newFakeCardStore(
		Task{
			ID:     "work-0143",
			Status: StatusNeedsMe,
			Notes:  "RUN: kubectl apply -f staging.yaml\nNeeds human confirmation",
		},
		Task{
			ID:     "work-0142",
			Status: StatusNeedsMe,
			Notes:  "RUN: aws iam update-role\nForeign obligation",
		},
	)
	store.now = fixedNow

	if _, err := writeQuestionCard(cfg, store.env(), "work-0143", questionCardInput{
		Question: "Deploy release? See http://control-host.example.ts.net:8642/tap/secret-leak",
		Class:    func() *int { c := 5; return &c }(),
		Options:  []CardOption{{Label: "Deploy"}, {Label: "Wait"}},
	}, "", "", ""); err != nil {
		t.Fatalf("seed card work-0143: %v", err)
	}
	if _, err := writeQuestionCard(cfg, store.env(), "work-0142", questionCardInput{
		Question: "Foreign question?",
		Class:    func() *int { c := 5; return &c }(),
		Options:  []CardOption{{Label: "A"}, {Label: "B"}},
	}, "", "", ""); err != nil {
		t.Fatalf("seed card work-0142: %v", err)
	}
	// Preserve pending RUN: notes on work-0143 after card ask appended QUESTION:.
	b143 := store.tasks["work-0143"]
	b143.Notes += "\nRUN: kubectl apply -f staging.yaml\n"
	store.tasks["work-0143"] = b143

	actor143 := qmpActor{Kind: qmpKindWorker, Task: "work-0143"}
	actor142 := qmpActor{Kind: qmpKindWorker, Task: "work-0142"}
	if _, _, err := emitSignal(signalEmitRequest{
		V: qmpVersion, Task: "work-0143", Name: "build", Value: "running",
		Source: signalAsserted, Note: "first http://control-host.example.ts.net:8642/tap/tok0",
	}, &actor143, fixedNow); err != nil {
		t.Fatalf("emitSignal work-0143 #1: %v", err)
	}
	if _, _, err := emitSignal(signalEmitRequest{
		V: qmpVersion, Task: "work-0143", Name: "build", Value: "green",
		Source: signalAsserted, Note: "ok http://control-host.example.ts.net:8642/tap/tok1",
	}, &actor143, fixedNow.Add(time.Minute)); err != nil {
		t.Fatalf("emitSignal work-0143 #2: %v", err)
	}
	if _, _, err := emitSignal(signalEmitRequest{
		V: qmpVersion, Task: "work-0142", Name: "build", Value: "red",
		Source: signalAsserted, Note: "foreign signal",
	}, &actor142, fixedNow); err != nil {
		t.Fatalf("emitSignal work-0142: %v", err)
	}
	if _, err := acquireLease(leaseAcquireRequest{
		V: qmpVersion, Resource: "iac:staging", Task: "work-0143", TTLSeconds: 1800,
		Purpose: "apply http://control-host.example.ts.net:8642/tap/tok2",
	}, &actor143, fixedNow); err != nil {
		t.Fatalf("acquireLease work-0143: %v", err)
	}
	if _, err := acquireLease(leaseAcquireRequest{
		V: qmpVersion, Resource: "iac:prod", Task: "work-0142", TTLSeconds: 1800,
		Purpose: "foreign lease",
	}, &actor142, fixedNow); err != nil {
		t.Fatalf("acquireLease work-0142: %v", err)
	}

	var denied []string
	revoked := false
	wEnv := mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0143", "QUARTERMASTER_ROLE", roleInvestigator)
	wSrv := mcpNewTestServer(t, roleInvestigator, cfg, wEnv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.InstallationLineage = "inst-local-0000000000000001"
		sc.Now = func() time.Time { return fixedNow }
		sc.CardEnv = store.env()
		sc.TaskShow = store.env().show
		sc.TaskList = func() ([]Task, error) {
			return []Task{store.tasks["work-0143"], store.tasks["work-0142"]}, nil
		}
		sc.JournalScopeDenied = func(task, tool, detail string) {
			denied = append(denied, task+":"+tool+":"+detail)
		}
		sc.Recheck = func(context.Context, mcpProfile) error {
			if revoked {
				return errors.New("worker session revoked")
			}
			return nil
		}
	})
	coordSrv := mcpNewTestServer(t, mcpProfileCoordinator, cfg, mcpTestEnvMap(layerEnv, layerExec), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.InstallationLineage = "inst-local-0000000000000001"
		sc.Now = func() time.Time { return fixedNow }
		sc.CardEnv = store.env()
		sc.TaskShow = store.env().show
		sc.TaskList = func() ([]Task, error) {
			return []Task{store.tasks["work-0143"], store.tasks["work-0142"]}, nil
		}
	})
	deskSrv := mcpNewTestServer(t, mcpProfileDesk, cfg, mcpTestEnvMap(layerEnv, layerDesk), func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
		sc.InstallationLineage = "inst-local-0000000000000001"
		sc.Now = func() time.Time { return fixedNow }
		sc.CardEnv = store.env()
		sc.TaskShow = store.env().show
		sc.TaskList = func() ([]Task, error) {
			return []Task{store.tasks["work-0143"], store.tasks["work-0142"]}, nil
		}
	})

	// 1. Byte-for-byte structuredContent parity between qm_query and all 7 legacy read-only aliases.
	parityCases := []struct {
		name       string
		srv        *mcpServer
		queryArgs  map[string]any
		legacyTool string
		legacyArgs map[string]any
	}{
		{
			name:       "worker run get goal",
			srv:        wSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "run", "run_id": "run-g-112233445566"},
			legacyTool: "qm_run_get",
			legacyArgs: map[string]any{"v": 1, "run_id": "run-g-112233445566"},
		},
		{
			name:       "worker run get verb",
			srv:        wSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "run", "run_id": "run-v-66075f8a4fc9e3847a7b74dda3460bd6b49198539181b30c6b65155c4bcf7aec"},
			legacyTool: "qm_run_get",
			legacyArgs: map[string]any{"v": 1, "run_id": "run-v-66075f8a4fc9e3847a7b74dda3460bd6b49198539181b30c6b65155c4bcf7aec"},
		},
		{
			name:       "worker run list own",
			srv:        wSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "run", "run_kind": "goal", "limit": 10},
			legacyTool: "qm_run_list",
			legacyArgs: map[string]any{"v": 1, "kind": "goal", "limit": 10},
		},
		{
			name:       "fleet run list all",
			srv:        coordSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "run"},
			legacyTool: "qm_run_list",
			legacyArgs: map[string]any{"v": 1},
		},
		{
			name:       "worker decision get own",
			srv:        wSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "decision"},
			legacyTool: "qm_decision_get",
			legacyArgs: map[string]any{"v": 1},
		},
		{
			name:       "desk decision get explicit task",
			srv:        deskSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "decision", "bead": "work-0142"},
			legacyTool: "qm_decision_get",
			legacyArgs: map[string]any{"v": 1, "bead": "work-0142"},
		},
		{
			name:       "worker obligation list own",
			srv:        wSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "obligation"},
			legacyTool: "qm_obligation_list",
			legacyArgs: map[string]any{"v": 1},
		},
		{
			name:       "fleet obligation list all",
			srv:        coordSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "obligation"},
			legacyTool: "qm_obligation_list",
			legacyArgs: map[string]any{"v": 1},
		},
		{
			name:       "worker signal get by name with history",
			srv:        wSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "signal", "name": "build", "history": true},
			legacyTool: "qm_signal_get",
			legacyArgs: map[string]any{"v": 1, "name": "build", "history": true},
		},
		{
			name:       "fleet signal get by signal address",
			srv:        coordSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "signal", "signal": "work-0142/build"},
			legacyTool: "qm_signal_get",
			legacyArgs: map[string]any{"v": 1, "signal": "work-0142/build"},
		},
		{
			name:       "worker signal list own",
			srv:        wSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "signal"},
			legacyTool: "qm_signal_list",
			legacyArgs: map[string]any{"v": 1},
		},
		{
			name:       "fleet signal list all",
			srv:        deskSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "signal"},
			legacyTool: "qm_signal_list",
			legacyArgs: map[string]any{"v": 1},
		},
		{
			name:       "worker lease get own",
			srv:        wSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "lease", "resource": "iac:staging"},
			legacyTool: "qm_lease_show",
			legacyArgs: map[string]any{"v": 1, "resource": "iac:staging"},
		},
		{
			name:       "worker lease list own",
			srv:        wSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "lease"},
			legacyTool: "qm_lease_show",
			legacyArgs: map[string]any{"v": 1},
		},
		{
			name:       "fleet lease list all",
			srv:        coordSrv,
			queryArgs:  map[string]any{"v": 1, "kind": "lease"},
			legacyTool: "qm_lease_show",
			legacyArgs: map[string]any{"v": 1},
		},
	}
	for _, tc := range parityCases {
		t.Run("parity_"+tc.name, func(t *testing.T) {
			qRes := mcpDecodeToolCallResult(t, mcpRoundTrip(t, tc.srv, mcpTestCallReq(t, "q-"+tc.name, mcpProtocolVersion, "qm_query", tc.queryArgs)))
			lRes := mcpDecodeToolCallResult(t, mcpRoundTrip(t, tc.srv, mcpTestCallReq(t, "l-"+tc.name, mcpProtocolVersion, tc.legacyTool, tc.legacyArgs)))
			if qRes.IsError || lRes.IsError {
				t.Fatalf("unexpected error: query=%s legacy=%s", qRes.Content[0].Text, lRes.Content[0].Text)
			}
			if qRes.Content[0].Text != lRes.Content[0].Text {
				t.Fatalf("qm_query diverged from %s:\n  qm_query: %s\n  legacy:   %s", tc.legacyTool, qRes.Content[0].Text, lRes.Content[0].Text)
			}
			if strings.Contains(qRes.Content[0].Text, "/tap/") {
				t.Fatalf("qm_query leaked /tap/ URL: %s", qRes.Content[0].Text)
			}
		})
	}

	// Verify obligation projection never leaks raw RUN: commands and worker lease list excludes foreign leases.
	oblRes := mcpDecodeToolCallResult(t, mcpRoundTrip(t, coordSrv, mcpTestCallReq(t, "q-obl-check", mcpProtocolVersion, "qm_query", map[string]any{"v": 1, "kind": "obligation"})))
	if strings.Contains(oblRes.Content[0].Text, "kubectl") || strings.Contains(oblRes.Content[0].Text, "aws iam") || !strings.Contains(oblRes.Content[0].Text, `"command_digest":"sha256:`) {
		t.Fatalf("qm_query obligation leaked raw command or omitted digest: %s", oblRes.Content[0].Text)
	}
	wLeaseList := mcpDecodeToolCallResult(t, mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "q-lse-list", mcpProtocolVersion, "qm_query", map[string]any{"v": 1, "kind": "lease"})))
	if strings.Contains(wLeaseList.Content[0].Text, "iac:prod") || strings.Contains(wLeaseList.Content[0].Text, "work-0142") {
		t.Fatalf("worker qm_query lease list leaked foreign lease: %s", wLeaseList.Content[0].Text)
	}

	// 2. Worker cross-task isolation across every kind (uniform not_found for point lookups, not_authorized for list filters)
	//    and SCOPE_DENIED journaling attributed to qm_query.
	denied = nil
	crossCases := []struct {
		name     string
		args     map[string]any
		wantCode qmpCode
	}{
		{"foreign run goal", map[string]any{"v": 1, "kind": "run", "run_id": "run-g-9a1b2c3d4e5f"}, qmpNotFound},
		{"foreign run verb", map[string]any{"v": 1, "kind": "run", "run_id": "run-v-0a3b2cce5ec63094a6fbea1397c8202f135541d310df2a967e7e5fd39259c92f"}, qmpNotFound},
		{"foreign run list", map[string]any{"v": 1, "kind": "run", "bead": "work-0142"}, qmpNotAuthorized},
		{"foreign decision", map[string]any{"v": 1, "kind": "decision", "bead": "work-0142"}, qmpNotFound},
		{"foreign obligation list", map[string]any{"v": 1, "kind": "obligation", "bead": "work-0142"}, qmpNotAuthorized},
		{"foreign signal get", map[string]any{"v": 1, "kind": "signal", "signal": "work-0142/build"}, qmpNotFound},
		{"foreign signal list", map[string]any{"v": 1, "kind": "signal", "bead": "work-0142"}, qmpNotAuthorized},
		{"foreign lease get", map[string]any{"v": 1, "kind": "lease", "resource": "iac:prod"}, qmpNotFound},
	}
	for _, tc := range crossCases {
		t.Run("cross_"+tc.name, func(t *testing.T) {
			errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "x-"+tc.name, mcpProtocolVersion, "qm_query", tc.args)))
			if errEnv.Error.Code != tc.wantCode {
				t.Fatalf("%s: code = %q, want %q", tc.name, errEnv.Error.Code, tc.wantCode)
			}
		})
	}
	if len(denied) != len(crossCases) {
		t.Fatalf("expected %d SCOPE_DENIED journal entries, got %d: %v", len(crossCases), len(denied), denied)
	}
	for _, entry := range denied {
		if !strings.HasPrefix(entry, "work-0143:qm_query:") {
			t.Fatalf("expected SCOPE_DENIED attributed to qm_query, got %q", entry)
		}
	}

	// Uniform not_found parity: foreign vs absent run and lease errors must be identical.
	foreignLeaseErr := mcpDecodeDomainError(t, mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "u-l1", mcpProtocolVersion, "qm_query", map[string]any{"v": 1, "kind": "lease", "resource": "iac:prod"})))
	absentLeaseErr := mcpDecodeDomainError(t, mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "u-l2", mcpProtocolVersion, "qm_query", map[string]any{"v": 1, "kind": "lease", "resource": "iac:never-leased"})))
	if !reflect.DeepEqual(foreignLeaseErr, absentLeaseErr) {
		t.Fatalf("qm_query lease not_found oracle: foreign=%+v absent=%+v", foreignLeaseErr.Error, absentLeaseErr.Error)
	}

	// 3. Protocol rejections (-32602): missing kind, fleet missing required task, mutually exclusive signal params,
	//    unknown/case-variant fields, spoofed privilege fields, forbidden argv fields, null values.
	protoBad := []struct {
		name string
		srv  *mcpServer
		args map[string]any
	}{
		{"missing kind", wSrv, map[string]any{"v": 1}},
		{"fleet decision missing task", coordSrv, map[string]any{"v": 1, "kind": "decision"}},
		{"fleet signal by name missing task", deskSrv, map[string]any{"v": 1, "kind": "signal", "name": "build"}},
		{"signal history without signal or name", wSrv, map[string]any{"v": 1, "kind": "signal", "history": true}},
		{"signal combined with name", wSrv, map[string]any{"v": 1, "kind": "signal", "signal": "work-0143/build", "name": "build"}},
		{"signal combined with task", wSrv, map[string]any{"v": 1, "kind": "signal", "signal": "work-0143/build", "bead": "work-0143"}},
		{"unknown field", wSrv, map[string]any{"v": 1, "kind": "run", "bogus": true}},
		{"case-variant Kind", wSrv, map[string]any{"v": 1, "Kind": "run"}},
		{"case-variant Run_ID", wSrv, map[string]any{"v": 1, "kind": "run", "Run_ID": "run-g-112233445566"}},
		{"spoofed actor", wSrv, map[string]any{"v": 1, "kind": "run", "actor": "operator"}},
		{"spoofed scope", wSrv, map[string]any{"v": 1, "kind": "run", "scope": "fleet"}},
		{"forbidden command", wSrv, map[string]any{"v": 1, "kind": "run", "command": "ls"}},
		{"null kind", wSrv, map[string]any{"v": 1, "kind": nil}},
		{"wrong type limit", wSrv, map[string]any{"v": 1, "kind": "run", "limit": "ten"}},
	}
	for _, tc := range protoBad {
		t.Run("proto_"+tc.name, func(t *testing.T) {
			resp := mcpRoundTrip(t, tc.srv, mcpTestCallReq(t, "pb-"+tc.name, mcpProtocolVersion, "qm_query", tc.args))
			if resp.Error == nil || resp.Error.Code != mcpErrInvalidParams {
				t.Fatalf("%s: got result=%s err=%+v, want -32602", tc.name, string(resp.Result), resp.Error)
			}
		})
	}

	// 4. Domain validation rejections: invalid kind, unsupported v, cross-kind fields, empty run_id/signal/name (no silent list fallback).
	domainBad := []struct {
		name     string
		args     map[string]any
		wantCode qmpCode
	}{
		{"unsupported v=2", map[string]any{"v": 2, "kind": "run"}, qmpUnsupportedVersion},
		{"unknown kind events", map[string]any{"v": 1, "kind": "events"}, qmpInvalidRequest},
		{"uppercase kind RUN", map[string]any{"v": 1, "kind": "RUN"}, qmpInvalidRequest},
		{"empty kind", map[string]any{"v": 1, "kind": ""}, qmpInvalidRequest},
		{"run_id combined with limit", map[string]any{"v": 1, "kind": "run", "run_id": "run-g-112233445566", "limit": 5}, qmpInvalidRequest},
		{"run_id combined with task", map[string]any{"v": 1, "kind": "run", "run_id": "run-g-112233445566", "bead": "work-0143"}, qmpInvalidRequest},
		{"empty run_id does not fall back to list", map[string]any{"v": 1, "kind": "run", "run_id": ""}, qmpInvalidRequest},
		{"bare legacy dlg id rejected", map[string]any{"v": 1, "kind": "run", "run_id": "dlg-112233445566"}, qmpInvalidRequest},
		{"run with lease resource", map[string]any{"v": 1, "kind": "run", "resource": "iac:staging"}, qmpInvalidRequest},
		{"decision with run_id", map[string]any{"v": 1, "kind": "decision", "run_id": "run-g-112233445566"}, qmpInvalidRequest},
		{"obligation with active", map[string]any{"v": 1, "kind": "obligation", "active": true}, qmpInvalidRequest},
		{"signal with run_id", map[string]any{"v": 1, "kind": "signal", "run_id": "run-g-112233445566"}, qmpInvalidRequest},
		{"empty signal does not fall back to list", map[string]any{"v": 1, "kind": "signal", "signal": ""}, qmpInvalidRequest},
		{"empty name does not fall back to list", map[string]any{"v": 1, "kind": "signal", "name": ""}, qmpInvalidRequest},
		{"empty resource does not fall back to list", map[string]any{"v": 1, "kind": "lease", "resource": ""}, qmpInvalidRequest},
		{"lease with task", map[string]any{"v": 1, "kind": "lease", "bead": "work-0143"}, qmpInvalidRequest},
	}
	for _, tc := range domainBad {
		t.Run("domain_"+tc.name, func(t *testing.T) {
			errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "db-"+tc.name, mcpProtocolVersion, "qm_query", tc.args)))
			if errEnv.Error.Code != tc.wantCode {
				t.Fatalf("%s: code = %q, want %q (msg=%q)", tc.name, errEnv.Error.Code, tc.wantCode, errEnv.Error.Message)
			}
		})
	}

	// 5. Mid-session revocation denies both qm_query and legacy read-only aliases.
	revoked = true
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"qm_query", map[string]any{"v": 1, "kind": "run"}},
		{"qm_run_list", map[string]any{"v": 1}},
		{"qm_lease_show", map[string]any{"v": 1}},
	} {
		errEnv := mcpDecodeDomainError(t, mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "rev-"+tc.tool, mcpProtocolVersion, tc.tool, tc.args)))
		if errEnv.Error.Code != qmpNotAuthorized {
			t.Fatalf("revoked %s code = %q, want not_authorized", tc.tool, errEnv.Error.Code)
		}
	}
}

func TestMCPReadOnlyLookupAliasesStrictSchemaAndNoEscalation(t *testing.T) {
	// 1. Alias registry invariants: every alias maps strictly to read-only qm_query,
	//    has an explicit closed-key table, and never overlaps any write/authority tool.
	if len(mcpReadOnlyLookupAliases) != len(mcpReadOnlyLookupAliasAllowedKeys) {
		t.Fatalf("alias count (%d) != alias key table count (%d)", len(mcpReadOnlyLookupAliases), len(mcpReadOnlyLookupAliasAllowedKeys))
	}
	writeTools := map[string]bool{
		"qm_ask": true, "qm_milestone": true, "qm_report_friction": true,
		"qm_run_submit": true, "qm_run_cancel": true, "qm_run_reply": true,
		"qm_tell": true, "qm_signal_emit": true,
		"qm_lease_acquire": true, "qm_lease_renew": true, "qm_lease_release": true,
	}
	for alias, target := range mcpReadOnlyLookupAliases {
		if target != "qm_query" {
			t.Fatalf("alias %q targets %q, want qm_query", alias, target)
		}
		if writeTools[alias] || writeTools[target] {
			t.Fatalf("alias %q -> %q must never touch write/authority tools", alias, target)
		}
		if len(mcpReadOnlyLookupAliasAllowedKeys[alias]) == 0 {
			t.Fatalf("alias %q missing closed allowed-key table", alias)
		}
	}

	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	wEnv := mcpTestEnvMap("QUARTERMASTER_BEAD", "work-0142", "QUARTERMASTER_ROLE", roleInvestigator)
	wSrv := mcpNewTestServer(t, roleInvestigator, defaultConfig(), wEnv, func(sc *mcpServerConfig) {
		sc.StateDir = stateDir
	})

	// 2. Every deprecated read-only alias still enforces exact-case closed keys (-32602).
	aliasBadKeys := []struct {
		tool string
		args map[string]any
	}{
		{"qm_run_get", map[string]any{"Run_ID": "run-g-112233445566"}},
		{"qm_run_list", map[string]any{"Limit": 5}},
		{"qm_decision_get", map[string]any{"Bead": "work-0142"}},
		{"qm_obligation_list", map[string]any{"Bead": "work-0142"}},
		{"qm_signal_get", map[string]any{"Signal": "work-0142/build"}},
		{"qm_signal_list", map[string]any{"Bead": "work-0142"}},
		{"qm_lease_show", map[string]any{"Resource": "iac:staging"}},
	}
	for _, tc := range aliasBadKeys {
		t.Run("case_"+tc.tool, func(t *testing.T) {
			resp := mcpRoundTrip(t, wSrv, mcpTestCallReq(t, "ak-"+tc.tool, mcpProtocolVersion, tc.tool, tc.args))
			if resp.Error == nil || resp.Error.Code != mcpErrInvalidParams {
				t.Fatalf("%s case-variant key got result=%s err=%+v, want -32602", tc.tool, string(resp.Result), resp.Error)
			}
		})
	}

	// 3. A profile whose AllowedTools excludes qm_query MUST refuse every deprecated alias with -32602.
	noQueryProfile := mcpProfile{
		Name:         roleInvestigator,
		Kind:         mcpProfileKindWorker,
		TaskScope:    "work-0142",
		PrincipalID:  "mcp:worker:investigator:work-0142",
		Projection:   WorkProjectionAgent,
		AllowedTools: []string{"qm_events_poll"},
	}
	restrictedSrv, err := newMCPServer(mcpServerConfig{
		Cfg:      defaultConfig(),
		Profile:  noQueryProfile,
		StateDir: stateDir,
		Getenv:   wEnv,
	})
	if err != nil {
		t.Fatalf("newMCPServer: %v", err)
	}
	for alias := range mcpReadOnlyLookupAliases {
		resp := mcpRoundTrip(t, restrictedSrv, mcpTestCallReq(t, "noq-"+alias, mcpProtocolVersion, alias, map[string]any{"v": 1}))
		if resp.Error == nil || resp.Error.Code != mcpErrInvalidParams {
			t.Fatalf("profile without qm_query accepted alias %q: result=%s err=%+v", alias, string(resp.Result), resp.Error)
		}
	}
}
