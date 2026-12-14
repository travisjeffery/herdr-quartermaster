package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDeeprelRegressionOpenCleanAppendJSONL(t *testing.T) {
	dir := t.TempDir()

	// 1. Non-existent file creates cleanly.
	pNew := filepath.Join(dir, "new.jsonl")
	f, err := openCleanAppendJSONL(pNew, 0o600)
	if err != nil {
		t.Fatalf("openCleanAppendJSONL(new): %v", err)
	}
	if _, err := f.WriteString(`{"type":"ok"}` + "\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	// 2. Single partial line without newline is trimmed to 0 bytes so new append is valid JSONL.
	pSingle := filepath.Join(dir, "single-torn.jsonl")
	if err := os.WriteFile(pSingle, []byte(`{"_quartermaster":{"at":"2026-01-01T00:00:00Z`), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err = openCleanAppendJSONL(pSingle, 0o600)
	if err != nil {
		t.Fatalf("openCleanAppendJSONL(single-torn): %v", err)
	}
	if _, err := f.WriteString(`{"type":"response","command":"get_state","success":true}` + "\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	assertValidJSONLFile(t, pSingle, 1)

	// 3. Multi-line file with torn trailing fragment preserves every committed line.
	pMulti := filepath.Join(dir, "multi-torn.jsonl")
	committed := `{"type":"message","n":1}` + "\n" + `{"type":"message","n":2}` + "\n"
	if err := os.WriteFile(pMulti, []byte(committed+`{"type":"partial`), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err = openCleanAppendJSONL(pMulti, 0o600)
	if err != nil {
		t.Fatalf("openCleanAppendJSONL(multi-torn): %v", err)
	}
	if _, err := f.WriteString(`{"type":"message","n":3}` + "\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	assertValidJSONLFile(t, pMulti, 3)

	// 4. Multi-chunk (>128 KiB) file with torn trailing fragment trims cleanly via backward chunk scan.
	pLarge := filepath.Join(dir, "large-torn.jsonl")
	var large bytes.Buffer
	for i := 0; i < 4000; i++ {
		fmt.Fprintf(&large, `{"type":"event","seq":%d,"pad":"0123456789abcdef0123456789abcdef"}`+"\n", i+1)
	}
	large.WriteString(`{"type":"truncated-tail`)
	if err := os.WriteFile(pLarge, large.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err = openCleanAppendJSONL(pLarge, 0o600)
	if err != nil {
		t.Fatalf("openCleanAppendJSONL(large-torn): %v", err)
	}
	if _, err := f.WriteString(`{"type":"event","seq":4001}` + "\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	assertValidJSONLFile(t, pLarge, 4001)
}

func assertValidJSONLFile(t *testing.T, path string, wantLines int) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		t.Fatalf("%s does not end with newline", path)
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 4096), 4<<20)
	count := 0
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if !json.Valid(line) {
			t.Fatalf("%s line %d invalid JSON: %q", path, count+1, string(line))
		}
		count++
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan %s: %v", path, err)
	}
	if count != wantLines {
		t.Fatalf("%s line count = %d, want %d", path, count, wantLines)
	}
}

func TestDeeprelRegressionDeskTranscriptTornTailRecovery(t *testing.T) {
	state := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	if err := rpcPrivateDir(deskDaemonDir()); err != nil {
		t.Fatal(err)
	}
	path := deskDaemonTranscriptPath()
	torn := `{"_quartermaster":{"at":"2026-01-01T00:00:00Z"},"type":"response","command":"get_state","success":true}` + "\n" +
		`{"_quartermaster":{"at":"2026-01-01T00:00:01Z`
	if err := os.WriteFile(path, []byte(torn), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openDeskDaemonTranscript()
	if err != nil {
		t.Fatalf("openDeskDaemonTranscript: %v", err)
	}
	if _, err := f.WriteString(`{"_quartermaster":{"at":"2026-01-01T00:00:02Z"},"type":"response","command":"get_state","success":true}` + "\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	assertValidJSONLFile(t, path, 2)
}

func TestDeeprelRegressionDeskUIEventsPartialWriteRotatesStreamID(t *testing.T) {
	t.Run("torn_line_1_rotates_stream_id", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "ui-events.jsonl")

		// Write a valid event, then simulate a 24-byte partial write destroying line 1.
		u1, err := openDeskUIStream(path, "")
		if err != nil {
			t.Fatal(err)
		}
		oldStream, _, _ := u1.Info()
		if _, err := u1.Append(DeskUIEvent{Kind: DeskUIEventDaemonNotice, Notice: "first"}); err != nil {
			t.Fatal(err)
		}
		_ = u1.Close()

		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw[:24], 0o600); err != nil {
			t.Fatal(err)
		}

		// Reopen with oldStream as priorStreamID (as daemon.json supplies on restart).
		u2, err := openDeskUIStream(path, oldStream)
		if err != nil {
			t.Fatalf("openDeskUIStream: %v", err)
		}
		defer u2.Close()

		newStream, baseSeq, lastSeq := u2.Info()
		if newStream == oldStream {
			t.Fatalf("stream_id reused %q after truncating non-empty torn log to 0 events; SSE clients would silently drop post-restart events", newStream)
		}
		if baseSeq != 1 || lastSeq != 0 {
			t.Fatalf("baseSeq=%d lastSeq=%d, want 1, 0", baseSeq, lastSeq)
		}
		if _, err := u2.Append(DeskUIEvent{Kind: DeskUIEventDaemonNotice, Notice: "after restart"}); err != nil {
			t.Fatal(err)
		}
		_, _, _, _, reason, err := u2.ReadAfter(oldStream, 1, 50)
		if err != nil {
			t.Fatalf("ReadAfter: %v", err)
		}
		if reason != "stream_id_mismatch" {
			t.Fatalf("ReadAfter(oldStream, 1) resetReason = %q, want stream_id_mismatch", reason)
		}
	})

	t.Run("zero_byte_truncated_log_rotates_stream_id", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "ui-events.jsonl")

		u1, err := openDeskUIStream(path, "")
		if err != nil {
			t.Fatal(err)
		}
		oldStream, _, _ := u1.Info()
		if _, err := u1.Append(DeskUIEvent{Kind: DeskUIEventDaemonNotice, Notice: "first"}); err != nil {
			t.Fatal(err)
		}
		_ = u1.Close()

		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}

		u2, err := openDeskUIStream(path, oldStream)
		if err != nil {
			t.Fatalf("openDeskUIStream after 0-byte truncate: %v", err)
		}
		defer u2.Close()

		newStream, baseSeq, lastSeq := u2.Info()
		if newStream == oldStream {
			t.Fatalf("stream_id reused %q after 0-byte truncation of ui-events.jsonl", newStream)
		}
		if baseSeq != 1 || lastSeq != 0 {
			t.Fatalf("baseSeq=%d lastSeq=%d, want 1, 0", baseSeq, lastSeq)
		}
		if _, err := u2.Append(DeskUIEvent{Kind: DeskUIEventDaemonNotice, Notice: "post-truncate"}); err != nil {
			t.Fatal(err)
		}
		_, _, _, _, reason, err := u2.ReadAfter(oldStream, 1, 50)
		if err != nil || reason != "stream_id_mismatch" {
			t.Fatalf("ReadAfter(oldStream, 1) reason=%q err=%v, want stream_id_mismatch", reason, err)
		}
	})

	t.Run("unlinked_log_rotates_stream_id", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "ui-events.jsonl")

		u1, err := openDeskUIStream(path, "")
		if err != nil {
			t.Fatal(err)
		}
		oldStream, _, _ := u1.Info()
		if _, err := u1.Append(DeskUIEvent{Kind: DeskUIEventDaemonNotice, Notice: "first"}); err != nil {
			t.Fatal(err)
		}
		_ = u1.Close()

		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}

		u2, err := openDeskUIStream(path, oldStream)
		if err != nil {
			t.Fatalf("openDeskUIStream after unlink: %v", err)
		}
		defer u2.Close()

		newStream, baseSeq, lastSeq := u2.Info()
		if newStream == oldStream {
			t.Fatalf("stream_id reused %q after unlinking ui-events.jsonl", newStream)
		}
		if baseSeq != 1 || lastSeq != 0 {
			t.Fatalf("baseSeq=%d lastSeq=%d, want 1, 0", baseSeq, lastSeq)
		}
		if _, err := u2.Append(DeskUIEvent{Kind: DeskUIEventDaemonNotice, Notice: "post-unlink"}); err != nil {
			t.Fatal(err)
		}
		_, _, _, _, reason, err := u2.ReadAfter(oldStream, 1, 50)
		if err != nil || reason != "stream_id_mismatch" {
			t.Fatalf("ReadAfter(oldStream, 1) reason=%q err=%v, want stream_id_mismatch", reason, err)
		}
	})

	t.Run("corrupt_committed_line_rotates_and_preserves_prefix", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "ui-events.jsonl")
		oldStream := "dstream-aaaa1111bbbb2222"

		ev1, _ := json.Marshal(DeskUIEvent{Seq: 1, StreamID: oldStream, At: time.Now().UTC(), Kind: DeskUIEventDaemonNotice, Notice: "one"})
		ev2, _ := json.Marshal(DeskUIEvent{Seq: 2, StreamID: oldStream, At: time.Now().UTC(), Kind: DeskUIEventDaemonNotice, Notice: "two"})
		// Line 3 is newline-terminated corrupt JSON (committed history lost/corrupt).
		content := string(ev1) + "\n" + string(ev2) + "\n" + "{corrupt-committed-line\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		u, err := openDeskUIStream(path, oldStream)
		if err != nil {
			t.Fatalf("openDeskUIStream: %v", err)
		}
		defer u.Close()

		newStream, baseSeq, lastSeq := u.Info()
		if newStream == oldStream {
			t.Fatalf("stream_id reused %q despite corrupt committed line truncation", newStream)
		}
		if baseSeq != 1 || lastSeq != 2 {
			t.Fatalf("baseSeq=%d lastSeq=%d, want 1, 2", baseSeq, lastSeq)
		}
		assertValidJSONLFile(t, path, 2)

		_, _, _, _, reason, err := u.ReadAfter(oldStream, 2, 50)
		if err != nil || reason != "stream_id_mismatch" {
			t.Fatalf("oldStream reconnect reason=%q err=%v, want stream_id_mismatch", reason, err)
		}
		evs, _, _, _, reason, err := u.ReadAfter(newStream, 0, 50)
		if err != nil || reason != "" || len(evs) != 2 || evs[0].StreamID != newStream || evs[1].Seq != 2 {
			t.Fatalf("newStream replay evs=%+v reason=%q err=%v", evs, reason, err)
		}
	})

	t.Run("benign_unterminated_trailing_fragment_preserves_stream_id", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "ui-events.jsonl")
		oldStream := "dstream-cccc3333dddd4444"

		ev1, _ := json.Marshal(DeskUIEvent{Seq: 1, StreamID: oldStream, At: time.Now().UTC(), Kind: DeskUIEventDaemonNotice, Notice: "one"})
		content := string(ev1) + "\n" + `{"seq":2,"stream_id":"dstream-cccc3333dddd4444","kind":"daemon`
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		u, err := openDeskUIStream(path, oldStream)
		if err != nil {
			t.Fatalf("openDeskUIStream: %v", err)
		}
		defer u.Close()

		gotStream, baseSeq, lastSeq := u.Info()
		if gotStream != oldStream || baseSeq != 1 || lastSeq != 1 {
			t.Fatalf("got stream=%q base=%d last=%d, want %q 1 1", gotStream, baseSeq, lastSeq, oldStream)
		}
	})
}

func TestDeeprelRegressionDeskSSELiveLogTruncationTriggersStreamGap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ui-events.jsonl")
	u, err := openDeskUIStream(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()

	for i := 0; i < 5; i++ {
		if _, err := u.Append(DeskUIEvent{Kind: DeskUIEventDaemonNotice, Notice: fmt.Sprintf("ev-%d", i+1)}); err != nil {
			t.Fatal(err)
		}
	}
	streamID, _, lastSeq := u.Info()
	if lastSeq != 5 {
		t.Fatalf("lastSeq = %d, want 5", lastSeq)
	}

	// Healthy replay delivers contiguous seq 2..5.
	evs, _, _, _, reason, err := u.ReadAfter(streamID, 1, 50)
	if err != nil || reason != "" || len(evs) != 4 || evs[0].Seq != 2 || evs[3].Seq != 5 {
		t.Fatalf("healthy ReadAfter = len %d reason=%q err=%v", len(evs), reason, err)
	}

	// Truncate ui-events.jsonl on disk while daemon is running so only line 1..2 survive.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	nl1 := bytes.IndexByte(raw, '\n')
	nl2 := bytes.IndexByte(raw[nl1+1:], '\n')
	if nl1 < 0 || nl2 < 0 {
		t.Fatal("expected >= 2 lines")
	}
	if err := os.Truncate(path, int64(nl1+1+nl2+1)); err != nil {
		t.Fatal(err)
	}

	// ReadAfter and Subscribe must emit explicit stream_gap reset instead of silently dropping seq 3..5.
	_, _, _, _, reason, err = u.ReadAfter(streamID, 1, 50)
	if err != nil || reason != "stream_gap" {
		t.Fatalf("truncated ReadAfter reason=%q err=%v, want stream_gap", reason, err)
	}
	_, sub, _, _, _, subReason, err := u.Subscribe(streamID, 1, 50)
	if sub != nil {
		u.Unsubscribe(sub)
		t.Fatalf("expected nil subscriber on stream_gap")
	}
	if err != nil || subReason != "stream_gap" {
		t.Fatalf("truncated Subscribe reason=%q err=%v, want stream_gap", subReason, err)
	}
}

func TestDeeprelRegressionDeskHandlePromptResponseFailsClosedOnCorruptInput(t *testing.T) {
	state := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	if err := rpcPrivateDir(deskDaemonInputsDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deskDaemonInputPath("corrupt-1"), []byte(`{"input_id":"corrupt-1","state":`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &deskDaemon{}
	err := s.handlePromptResponseLocked(rpcRecord{
		Type:    "response",
		ID:      "desk-input-corrupt-1",
		Command: "prompt",
		Success: true,
	}, time.Now().UTC())
	if err == nil || !strings.Contains(err.Error(), "read desk input corrupt-1") {
		t.Fatalf("handlePromptResponseLocked err = %v, want read desk input error", err)
	}
}

// --- Stage 2 Cassette v1 / Schema 1 Suite Runner (100% standalone, no external deeprel binary required) ---

type testDeeprelCassette struct {
	Schema   int                     `json:"schema"`
	ID       string                  `json:"id,omitempty"`
	Seed     int64                   `json:"seed,omitempty"`
	Fixture  string                  `json:"fixture,omitempty"`
	Target   *testDeeprelTargetSpec  `json:"target,omitempty"`
	Oracle   *testDeeprelOracleSpec  `json:"oracle,omitempty"`
	Shrink   *testDeeprelShrinkStats `json:"shrink,omitempty"`
	Steps    []testDeeprelStep       `json:"steps"`
	Metadata map[string]string       `json:"metadata,omitempty"`
}

type testDeeprelTargetSpec struct {
	Path string   `json:"path,omitempty"`
	Mode string   `json:"mode,omitempty"`
	Args []string `json:"args,omitempty"`
}

type testDeeprelOracleSpec struct {
	Invariant             string                 `json:"invariant,omitempty"`
	RequireFaultTriggered bool                   `json:"require_fault_triggered,omitempty"`
	Assertions            []testDeeprelAssertion `json:"assertions,omitempty"`
}

type testDeeprelAssertion struct {
	Name   string  `json:"name,omitempty"`
	Metric string  `json:"metric,omitempty"`
	Fact   string  `json:"fact,omitempty"`
	Op     string  `json:"op,omitempty"`
	Value  float64 `json:"value,omitempty"`
	Bool   bool    `json:"bool,omitempty"`
}

type testDeeprelShrinkStats struct {
	OriginalSteps int  `json:"original_steps"`
	ShrunkSteps   int  `json:"shrunk_steps"`
	Evaluations   int  `json:"evaluations"`
	Reductions    int  `json:"reductions"`
	OneMinimal    bool `json:"one_minimal"`
}

type testDeeprelStep struct {
	Op         string            `json:"op"`
	Key        string            `json:"key,omitempty"`
	Value      string            `json:"value,omitempty"`
	Kind       string            `json:"kind,omitempty"`
	At         string            `json:"at,omitempty"`
	Path       string            `json:"path,omitempty"`
	Bytes      int               `json:"bytes,omitempty"`
	Count      int               `json:"count,omitempty"`
	TimeoutMS  int               `json:"timeout_ms,omitempty"`
	Generation int64             `json:"generation,omitempty"`
	Args       map[string]string `json:"args,omitempty"`
}

type testDeeprelObservation struct {
	Schema    int                `json:"schema"`
	Kind      string             `json:"kind"`
	Fixture   string             `json:"fixture,omitempty"`
	Invariant string             `json:"invariant,omitempty"`
	Exercised bool               `json:"exercised"`
	Metrics   map[string]float64 `json:"metrics,omitempty"`
	Facts     map[string]any     `json:"facts,omitempty"`
}

func TestDeeprelStage2Cassettes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Stage 2 fault-injection cassette suite in -short mode")
	}
	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	targetBin := filepath.Join(binDir, "deeprel-target")
	sutBin := filepath.Join(binDir, "quartermaster-deeprel-sut")
	bridgeBin := filepath.Join(binDir, "quartermaster-deeprel-bridge")

	buildTool := func(out string, subcmd []string, pkg string) {
		t.Helper()
		fullArgs := append(append([]string(nil), subcmd...), "-buildvcs=false", "-o", out, pkg)
		cmd := exec.Command("go", fullArgs...)
		cmd.Dir = repoRoot
		if outBytes, berr := cmd.CombinedOutput(); berr != nil {
			t.Fatalf("go %v failed: %v\n%s", fullArgs, berr, string(outBytes))
		}
	}
	// Build sequentially to keep peak memory bounded.
	buildTool(targetBin, []string{"build"}, "./tools/deeprel-target")
	buildTool(sutBin, []string{"build"}, ".")
	buildTool(bridgeBin, []string{"test", "-c"}, ".")

	matches, err := filepath.Glob(filepath.Join(repoRoot, "testdata", "deeprel", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(matches)
	var cassettes []string
	for _, m := range matches {
		if strings.HasSuffix(m, ".schema1.json") {
			continue
		}
		cassettes = append(cassettes, m)
	}
	if len(cassettes) < 10 {
		t.Fatalf("found %d cassettes under testdata/deeprel, expected >= 10 covering all 6 fault classes across both subsystems", len(cassettes))
	}

	for _, cPath := range cassettes {
		cPath := cPath
		name := strings.TrimSuffix(filepath.Base(cPath), ".json")
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(cPath)
			if err != nil {
				t.Fatal(err)
			}
			var c testDeeprelCassette
			if err := json.Unmarshal(raw, &c); err != nil {
				t.Fatalf("parse cassette %s: %v", name, err)
			}
			if c.Schema != 1 || len(c.Steps) == 0 {
				t.Fatalf("invalid cassette %s: schema=%d steps=%d", name, c.Schema, len(c.Steps))
			}
			if c.Shrink == nil || !c.Shrink.OneMinimal || c.Shrink.ShrunkSteps >= c.Shrink.OriginalSteps {
				t.Fatalf("cassette %s missing valid shrink proof: %+v", name, c.Shrink)
			}
			if name == "rpc-sigkill-lease-recovery" {
				foundHold := false
				for _, st := range c.Steps {
					if st.Op == "rpc_start" && st.Args["hold_eof_ms"] != "" {
						foundHold = true
						break
					}
				}
				if !foundHold {
					t.Fatalf("cassette %s must keep hold_eof_ms on rpc_start so probe_lease exercises real inherited lease contention", name)
				}
			}

			// Verify matching strict Schema 1 export exists and matches steps identically.
			s1Path := strings.TrimSuffix(cPath, ".json") + ".schema1.json"
			s1Raw, err := os.ReadFile(s1Path)
			if err != nil {
				t.Fatalf("missing Schema 1 export %s: %v", s1Path, err)
			}
			var s1Obj map[string]json.RawMessage
			if err := json.Unmarshal(s1Raw, &s1Obj); err != nil {
				t.Fatalf("parse Schema 1 %s: %v", s1Path, err)
			}
			if len(s1Obj) != 2 || s1Obj["schema"] == nil || s1Obj["steps"] == nil {
				t.Fatalf("Schema 1 %s must contain strictly {\"schema\",\"steps\"}, got keys=%v", s1Path, s1Obj)
			}
			var s1 testDeeprelCassette
			if err := json.Unmarshal(s1Raw, &s1); err != nil {
				t.Fatalf("decode Schema 1 %s: %v", s1Path, err)
			}
			if len(s1.Steps) != len(c.Steps) {
				t.Fatalf("Schema 1 %s step count=%d != Cassette v1 %d", name, len(s1.Steps), len(c.Steps))
			}

			// Run --mode fixed: must satisfy oracle with zero violations AND assert positive scenario invariants.
			obsFixed, faultTriggeredFixed, err := runStage2CassetteInTest(t, targetBin, binDir, &c, "fixed")
			if err != nil {
				t.Fatalf("%s (--mode fixed) harness error: %v", name, err)
			}
			if !obsFixed.Exercised {
				t.Fatalf("%s (--mode fixed) observation not exercised", name)
			}
			if c.Oracle != nil && c.Oracle.RequireFaultTriggered && !faultTriggeredFixed {
				t.Fatalf("%s (--mode fixed) required fault did not trigger", name)
			}
			if viols := evalTestOracle(c.Oracle, obsFixed); len(viols) > 0 {
				t.Fatalf("%s (--mode fixed) unexpected violation(s): %v", name, viols)
			}
			assertScenarioPositiveFacts(t, name, obsFixed)

			// Run --mode buggy (negative control): must deterministically trigger at least one oracle violation.
			obsBuggy, _, err := runStage2CassetteInTest(t, targetBin, binDir, &c, "buggy")
			if err != nil {
				t.Fatalf("%s (--mode buggy) harness error: %v", name, err)
			}
			if !obsBuggy.Exercised {
				t.Fatalf("%s (--mode buggy) observation not exercised", name)
			}
			if viols := evalTestOracle(c.Oracle, obsBuggy); len(viols) == 0 {
				t.Fatalf("%s (--mode buggy) negative control failed to confirm violation (obs=%+v)", name, obsBuggy)
			}
		})
	}
}

func assertScenarioPositiveFacts(t *testing.T, name string, obs *testDeeprelObservation) {
	t.Helper()
	checkBool := func(fact string, want bool) {
		t.Helper()
		got, ok := obs.Facts[fact].(bool)
		if !ok || got != want {
			t.Errorf("%s: fact %q = %v (present=%v), want %v", name, fact, obs.Facts[fact], ok, want)
		}
	}
	checkMetricGTE := func(metric string, minVal float64) {
		t.Helper()
		got, ok := obs.Metrics[metric]
		if !ok || got < minVal {
			t.Errorf("%s: metric %q = %v (present=%v), want >= %v", name, metric, got, ok, minVal)
		}
	}
	switch name {
	case "rpc-sigkill-lease-recovery":
		checkMetricGTE("rpc_lease_blocked_count", 1)
		checkBool("rpc_session_preserved", true)
		checkBool("rpc_session_lost", false)
	case "rpc-epipe-stdout-close":
		checkBool("rpc_epipe_handled", true)
		checkBool("rpc_receipt_reconciled", true)
		checkMetricGTE("unique_effects", 1)
	case "rpc-partial-write-events":
		checkBool("rpc_output_ok", true)
		checkBool("state_corrupted", false)
	case "rpc-duplicate-request-id":
		checkBool("rpc_receipt_reconciled", true)
		checkMetricGTE("unique_effects", 1)
		if dbe, ok := obs.Facts["deliveries_by_effect"].(map[string]any); !ok || dbe["req-dup-1"] != float64(1) {
			t.Errorf("%s: deliveries_by_effect = %v, want req-dup-1=1 (untruncated key)", name, obs.Facts["deliveries_by_effect"])
		}
	case "rpc-stale-socket-recovery":
		checkBool("rpc_stale_status_degraded", true)
		checkBool("rpc_stale_socket_recovered", true)
	case "desk-sigkill-stale-socket-recovery":
		checkBool("desk_offline_status_ok", true)
		checkBool("desk_offline_submit_503", true)
		checkBool("desk_stale_socket_recovered", true)
		checkBool("desk_uncertain_surfaced", true)
		checkBool("desk_reconciled_ok", true)
	case "desk-duplicate-input-id":
		checkMetricGTE("desk_dedup_count", 2)
		checkMetricGTE("unique_effects", 1)
		if dbe, ok := obs.Facts["deliveries_by_effect"].(map[string]any); !ok || dbe["web-dup-1"] != float64(1) {
			t.Errorf("%s: deliveries_by_effect = %v, want web-dup-1=1 (untruncated key)", name, obs.Facts["deliveries_by_effect"])
		}
	case "desk-partial-write-ui-events":
		checkBool("desk_sse_reset_observed", true)
		checkBool("desk_sse_silent_event_drop", false)
		if got, _ := obs.Facts["desk_sse_reset_reason"].(string); got != "stream_id_mismatch" {
			t.Errorf("%s: desk_sse_reset_reason = %q, want stream_id_mismatch", name, got)
		}
	case "desk-partial-write-transcript":
		checkBool("desk_transcript_checked", true)
		checkBool("desk_transcript_valid", true)
		checkBool("state_corrupted", false)
	case "desk-epipe-child-stdout":
		checkBool("desk_epipe_handled", true)
		checkBool("desk_uncertain_surfaced", true)
		checkBool("desk_reconciled_ok", true)
	case "desk-sse-cursor-live-gap":
		checkBool("desk_sse_reset_observed", true)
		checkBool("desk_sse_silent_event_drop", false)
		if got, _ := obs.Facts["desk_sse_reset_reason"].(string); got != "stream_gap" {
			t.Errorf("%s: desk_sse_reset_reason = %q, want stream_gap", name, got)
		}
	}
}

func runStage2CassetteInTest(t *testing.T, targetBin, binDir string, c *testDeeprelCassette, mode string) (*testDeeprelObservation, bool, error) {
	t.Helper()
	// Use a short temp root so Unix socket paths stay well under the 104/108-byte sun_path limit.
	runDir, err := os.MkdirTemp("", "dr-")
	if err != nil {
		return nil, false, err
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	stateDir := filepath.Join(runDir, "s")
	controlDir := filepath.Join(runDir, "c")
	homeDir := filepath.Join(runDir, "h")
	tmpDir := filepath.Join(runDir, "t")
	for _, d := range []string{stateDir, controlDir, homeDir, tmpDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, false, err
		}
	}

	var armed *testDeeprelStep
	var lastWork *testDeeprelStep
	faultTriggered := false

	execStep := func(st testDeeprelStep, activeFault *testDeeprelStep) (bool, error) {
		args := []string{"--mode", mode, "--op", st.Op}
		if st.Key != "" {
			args = append(args, "--key", st.Key)
		}
		if st.Value != "" {
			args = append(args, "--value", st.Value)
		}
		if st.Generation != 0 {
			args = append(args, "--generation", strconv.FormatInt(st.Generation, 10))
		}
		if st.Path != "" {
			args = append(args, "--path", st.Path)
		}
		if st.Bytes > 0 {
			args = append(args, "--bytes", strconv.Itoa(st.Bytes))
		}
		if st.Count > 0 {
			args = append(args, "--count", strconv.Itoa(st.Count))
		}
		if len(st.Args) > 0 {
			keys := make([]string, 0, len(st.Args))
			for k := range st.Args {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				args = append(args, "--arg", k+"="+st.Args[k])
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, targetBin, args...)
		cmd.Dir = stateDir
		cmd.Env = []string{
			"PATH=" + binDir + ":/usr/local/bin:/usr/bin:/bin",
			"HOME=" + homeDir,
			"TMPDIR=" + tmpDir,
			"DEEPREL_STATE_DIR=" + stateDir,
			"DEEPREL_CONTROL_DIR=" + controlDir,
			"DEEPREL_MODE=" + mode,
			"LANG=C.UTF-8",
			"LC_ALL=C.UTF-8",
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr

		var hitR, hitW, ackR, ackW, bpR, bpW *os.File
		triggered := false
		if activeFault != nil {
			var err error
			hitR, hitW, err = os.Pipe()
			if err != nil {
				return false, err
			}
			ackR, ackW, err = os.Pipe()
			if err != nil {
				_ = hitR.Close()
				_ = hitW.Close()
				return false, err
			}
			cmd.ExtraFiles = []*os.File{hitW, ackR}
			cmd.Env = append(cmd.Env,
				"DEEPREL_FAILPOINT="+activeFault.At,
				"DEEPREL_FAILPOINT_ACTION="+activeFault.Kind,
				"DEEPREL_FP_NOTIFY_FD=3",
				"DEEPREL_FP_ACK_FD=4",
			)
			if activeFault.Kind == "closed_pipe" {
				bpR, bpW, err = os.Pipe()
				if err != nil {
					_ = hitR.Close()
					_ = hitW.Close()
					_ = ackR.Close()
					_ = ackW.Close()
					return false, err
				}
				_ = bpR.Close() // close reader so child writes receive real OS EPIPE
				cmd.ExtraFiles = append(cmd.ExtraFiles, bpW)
				cmd.Env = append(cmd.Env, "DEEPREL_BROKEN_PIPE_FD=5")
			}
		}

		if err := cmd.Start(); err != nil {
			for _, f := range []*os.File{hitR, hitW, ackR, ackW, bpW} {
				if f != nil {
					_ = f.Close()
				}
			}
			return false, err
		}
		if hitW != nil {
			_ = hitW.Close()
		}
		if ackR != nil {
			_ = ackR.Close()
		}
		if bpW != nil {
			_ = bpW.Close()
		}

		var fpDone chan bool
		if activeFault != nil {
			fpDone = make(chan bool, 1)
			go func() {
				defer hitR.Close()
				defer ackW.Close()
				buf := make([]byte, 256)
				n, rerr := hitR.Read(buf)
				if rerr != nil && n == 0 {
					fpDone <- false
					return
				}
				if activeFault.Kind == "sigkill" {
					_ = syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
					fpDone <- true
					return
				}
				_, _ = ackW.Write([]byte("OK\n"))
				fpDone <- true
			}()
		}

		waitErr := cmd.Wait()
		if fpDone != nil {
			triggered = <-fpDone
		}
		if activeFault != nil && activeFault.Kind == "sigkill" && triggered {
			return true, nil
		}
		if waitErr != nil {
			return triggered, fmt.Errorf("step %s failed: %w (stderr=%s)", st.Op, waitErr, strings.TrimSpace(stderr.String()))
		}
		return triggered, nil
	}

	// Ensure observe runs to reap any tracked subprocesses even if a step errors.
	obsPath := filepath.Join(controlDir, "observation.json")
	runObserve := func() (*testDeeprelObservation, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, targetBin, "--mode", mode, "--op", "observe")
		cmd.Dir = stateDir
		cmd.Env = []string{
			"PATH=" + binDir + ":/usr/local/bin:/usr/bin:/bin",
			"HOME=" + homeDir,
			"TMPDIR=" + tmpDir,
			"DEEPREL_STATE_DIR=" + stateDir,
			"DEEPREL_CONTROL_DIR=" + controlDir,
			"DEEPREL_OBSERVATION_FILE=" + obsPath,
			"DEEPREL_MODE=" + mode,
			"LANG=C.UTF-8",
			"LC_ALL=C.UTF-8",
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("observe failed: %w: %s", err, strings.TrimSpace(string(out)))
		}
		raw, err := os.ReadFile(obsPath)
		if err != nil {
			return nil, err
		}
		var obs testDeeprelObservation
		if err := json.Unmarshal(raw, &obs); err != nil {
			return nil, err
		}
		return &obs, nil
	}

	for _, st := range c.Steps {
		if st.Op == "fault" {
			switch st.Kind {
			case "partial_write", "truncate":
				targetPath := filepath.Join(stateDir, filepath.FromSlash(st.Path))
				if err := os.Truncate(targetPath, int64(st.Bytes)); err != nil {
					_, _ = runObserve()
					return nil, faultTriggered, fmt.Errorf("inject %s %s: %w", st.Kind, st.Path, err)
				}
				faultTriggered = true
			case "duplicate":
				if lastWork == nil {
					continue
				}
				reps := st.Count
				if reps <= 0 {
					reps = 1
				}
				for r := 0; r < reps; r++ {
					cur := armed
					armed = nil
					trig, err := execStep(*lastWork, cur)
					if trig {
						faultTriggered = true
					}
					if err != nil {
						_, _ = runObserve()
						return nil, faultTriggered, err
					}
				}
				faultTriggered = true
			case "sigkill", "closed_pipe", "failpoint":
				cp := st
				armed = &cp
			default:
				_, _ = runObserve()
				return nil, faultTriggered, fmt.Errorf("unsupported fault kind %q in test runner", st.Kind)
			}
			continue
		}
		cur := armed
		armed = nil
		trig, err := execStep(st, cur)
		if trig {
			faultTriggered = true
		}
		if err != nil {
			_, _ = runObserve()
			return nil, faultTriggered, err
		}
		cp := st
		lastWork = &cp
	}

	obs, err := runObserve()
	return obs, faultTriggered, err
}

func evalTestOracle(o *testDeeprelOracleSpec, obs *testDeeprelObservation) []string {
	var viols []string
	if o == nil || obs == nil {
		return viols
	}
	switch o.Invariant {
	case "at_most_once_delivery":
		if obs.Metrics["duplicate_deliveries"] > 0 {
			viols = append(viols, fmt.Sprintf("duplicate_deliveries=%v", obs.Metrics["duplicate_deliveries"]))
		}
		if obs.Metrics["max_deliveries_per_effect"] > 1 {
			viols = append(viols, fmt.Sprintf("max_deliveries_per_effect=%v", obs.Metrics["max_deliveries_per_effect"]))
		}
	case "idempotent_apply_and_durable_state":
		if corrupted, _ := obs.Facts["state_corrupted"].(bool); corrupted {
			viols = append(viols, fmt.Sprintf("state_corrupted=true (%v)", obs.Facts["corrupt_reason"]))
		}
		if obs.Metrics["duplicate_applies"] > 0 {
			viols = append(viols, fmt.Sprintf("duplicate_applies=%v", obs.Metrics["duplicate_applies"]))
		}
		if math.Abs(obs.Metrics["actual_total"]-obs.Metrics["expected_unique_total"]) > 1e-9 {
			viols = append(viols, fmt.Sprintf("actual_total=%v != expected_unique_total=%v", obs.Metrics["actual_total"], obs.Metrics["expected_unique_total"]))
		}
	}
	for _, a := range o.Assertions {
		switch a.Op {
		case "bool_eq":
			got, ok := obs.Facts[a.Fact].(bool)
			if !ok || got != a.Bool {
				viols = append(viols, fmt.Sprintf("%s: fact %q=%v want %v", a.Name, a.Fact, obs.Facts[a.Fact], a.Bool))
			}
		case "eq":
			got := obs.Metrics[a.Metric]
			if math.Abs(got-a.Value) > 1e-9 {
				viols = append(viols, fmt.Sprintf("%s: metric %q=%v want %v", a.Name, a.Metric, got, a.Value))
			}
		case "lte":
			if obs.Metrics[a.Metric] > a.Value {
				viols = append(viols, fmt.Sprintf("%s: metric %q=%v want <= %v", a.Name, a.Metric, obs.Metrics[a.Metric], a.Value))
			}
		case "gte":
			if obs.Metrics[a.Metric] < a.Value {
				viols = append(viols, fmt.Sprintf("%s: metric %q=%v want >= %v", a.Name, a.Metric, obs.Metrics[a.Metric], a.Value))
			}
		}
	}
	return viols
}

func TestDeeprelRegressionConflictAndTornStoreGuards(t *testing.T) {
	// Direct fail-closed check on torn status.json, torn request receipt, and conflicting input_id/request_id.
	state := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", state)

	// Torn RPC status.json must fail closed in rpcPreviousStatus.
	if err := rpcPrivateDir(rpcDir("b-torn")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rpcDir("b-torn"), "status.json"), []byte(`{"phase":"idle"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := rpcPreviousStatus("b-torn"); err == nil {
		t.Fatal("rpcPreviousStatus succeeded on torn status.json, want error")
	}

	// Torn desk daemon.json must fail closed in loadDeskDaemonMeta.
	if err := rpcPrivateDir(deskDaemonDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deskDaemonMetaPath(), []byte(`{"version":1,"phase":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDeskDaemonMeta(); err == nil {
		t.Fatal("loadDeskDaemonMeta succeeded on torn daemon.json, want error")
	}

	// Torn desk input JSON must fail closed in loadDeskInput.
	if err := rpcPrivateDir(deskDaemonInputsDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deskDaemonInputPath("inp-torn"), []byte(`{"input_id":"inp-torn"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDeskInput("inp-torn"); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("loadDeskInput(torn) = %v, want JSON parse error", err)
	}

	// Conflicting POST /inbox/desk/messages payload on same input_id must return HTTP 409 Conflict.
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	env := newFakeDeskDaemonEnv(t)
	_, _ = startTestDeskDaemon(t, env.options())
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", DialDeskDaemon)

	rec1, rep1 := postDeskJSON(t, s, "/inbox/desk/messages", map[string]any{
		"input_id":  "web-conflict-1",
		"client_id": "deeprel-web",
		"text":      "original message",
	})
	if rec1.Code != http.StatusAccepted || !rep1.OK {
		t.Fatalf("initial POST = %d %+v, want 202 OK", rec1.Code, rep1)
	}
	recDup, repDup := postDeskJSON(t, s, "/inbox/desk/messages", map[string]any{
		"input_id":  "web-conflict-1",
		"client_id": "deeprel-web",
		"text":      "original message",
	})
	if recDup.Code != http.StatusOK || !repDup.OK || !repDup.Deduped {
		t.Fatalf("duplicate POST = %d %+v, want 200 deduped", recDup.Code, repDup)
	}
	recConflict, repConflict := postDeskJSON(t, s, "/inbox/desk/messages", map[string]any{
		"input_id":  "web-conflict-1",
		"client_id": "deeprel-web",
		"text":      "different payload",
	})
	if recConflict.Code != http.StatusConflict || repConflict.OK || repConflict.Code != DeskDaemonCodeConflict {
		t.Fatalf("conflict POST = %d %+v, want 409 conflict", recConflict.Code, repConflict)
	}
}

func TestDeeprelRegressionDeskZeroByteAndUnlinkedUIEventsSSEReset(t *testing.T) {
	cases := []struct {
		name  string
		fault func(t *testing.T, path string)
	}{
		{
			name: "zero_byte_truncate",
			fault: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Truncate(path, 0); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unlink_ui_events",
			fault: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
			env := newFakeDeskDaemonEnv(t)
			client1, stop1 := startTestDeskDaemon(t, env.options())
			s := newTestDeskTapServer(t, defaultConfig(), "iphone181", DialDeskDaemon)

			// Submit a turn and capture the pre-fault SSE cursor.
			rec1, _ := postDeskJSON(t, s, "/inbox/desk/messages", map[string]any{
				"input_id":  "web-pre-reset",
				"client_id": "deeprel-web",
				"text":      "before log loss",
			})
			if rec1.Code != http.StatusAccepted {
				t.Fatalf("initial POST = %d, want 202", rec1.Code)
			}
			waitForDeskInputState(t, client1, "web-pre-reset", DeskInputCompleted)

			snapRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox/desk/snapshot?limit=50", nil, tapGuardHeaders(), tapPhoneAddr)
			if snapRec.Code != http.StatusOK {
				t.Fatalf("snapshot = %d %s", snapRec.Code, snapRec.Body.String())
			}
			var snapReply DeskDaemonReply
			if err := json.Unmarshal(snapRec.Body.Bytes(), &snapReply); err != nil || snapReply.Snapshot == nil || snapReply.Snapshot.Cursor == "" {
				t.Fatalf("invalid pre-fault snapshot: %s (err=%v)", snapRec.Body.String(), err)
			}
			oldCursor := snapReply.Snapshot.Cursor
			oldStreamID := snapReply.Snapshot.StreamID

			// Stop daemon cleanly, apply 0-byte truncation or unlink on ui-events.jsonl
			// while daemon.json retains prev.StreamID, then restart.
			stop1()
			tc.fault(t, deskDaemonUIEventsPath())

			client2, stop2 := startTestDeskDaemon(t, env.options())
			defer stop2()

			st2, err := client2.Status(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if st2.StreamID == oldStreamID {
				t.Fatalf("restarted daemon reused stream_id %q after %s", st2.StreamID, tc.name)
			}

			// Submit a post-restart message so new seq 1..N overlap old cursor range.
			rec2, _ := postDeskJSON(t, s, "/inbox/desk/messages", map[string]any{
				"input_id":  "web-post-reset",
				"client_id": "deeprel-web",
				"text":      "after log loss",
			})
			if rec2.Code != http.StatusAccepted {
				t.Fatalf("post-restart POST = %d, want 202", rec2.Code)
			}
			waitForDeskInputState(t, client2, "web-post-reset", DeskInputCompleted)

			// Reconnecting SSE with oldCursor MUST return 410 Gone (stream_id_mismatch),
			// never 200 OK silently dropping web-post-reset.
			evHeaders := tapGuardHeaders("Last-Event-ID", oldCursor, "Accept", "text/event-stream")
			evRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox/desk/events?cursor="+url.QueryEscape(oldCursor), nil, evHeaders, tapPhoneAddr)
			if evRec.Code != http.StatusGone {
				t.Fatalf("GET /inbox/desk/events with stale cursor after %s = %d (body=%s), want 410 Gone", tc.name, evRec.Code, evRec.Body.String())
			}
			var evReply DeskDaemonReply
			if err := json.Unmarshal(evRec.Body.Bytes(), &evReply); err != nil || !evReply.ResetRequired || evReply.ResetReason != "stream_id_mismatch" {
				t.Fatalf("410 reply = %+v (err=%v), want reset_required=true stream_id_mismatch", evReply, err)
			}
		})
	}
}
