package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func gracefulSelection(t *testing.T) rpcRequest {
	t.Helper()
	r, err := rpcClient("b-1", rpcRequest{Op: "status"})
	if err != nil {
		t.Fatal(err)
	}
	i := rpcStopSelection(*r.Status, r.Status.Phase == "parked")
	return rpcRequest{Op: "stop-graceful", Expected: &i}
}

func TestRPCGracefulLegacyRefusesWithoutMutation(t *testing.T) {
	_ = fixtureSupervisor(t)
	l, err := net.Listen("unix", rpcSocket("b-1"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ops := make(chan string, 4)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var req rpcRequest
			_ = json.NewDecoder(c).Decode(&req)
			ops <- req.Op
			_ = json.NewEncoder(c).Encode(rpcReply{OK: true, Status: &rpcStatus{Phase: "idle", PID: 123}})
			c.Close()
		}
	}()
	before, _ := os.ReadFile(filepath.Join(rpcDir("b-1"), "worker.json"))
	_, err = rpcGracefulStop("b-1", time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "legacy supervisor") {
		t.Fatal(err)
	}
	if op := <-ops; op != "status" {
		t.Fatal(op)
	}
	select {
	case op := <-ops:
		t.Fatal("legacy mutation:", op)
	default:
	}
	after, _ := os.ReadFile(filepath.Join(rpcDir("b-1"), "worker.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("reservation changed")
	}
}

func TestRPCGracefulGuards(t *testing.T) {
	overrides := map[string]string{"streaming": `{"isStreaming":true}`, "compacting": `{"isCompacting":true}`, "queued": `{"pendingMessageCount":1}`, "incomplete-state": `{"isStreaming":null}`, "wrong-pi-session": `{"sessionId":"wrong-session"}`, "malformed-pi-session": `{"sessionId":42}`}
	var obsMu sync.Mutex
	var obs func([]byte, rpcRecord) error
	sharedProc := fixtureProcess(t, func(raw []byte, r rpcRecord) error {
		obsMu.Lock()
		fn := obs
		obsMu.Unlock()
		if fn != nil {
			return fn(raw, r)
		}
		return nil
	})
	for _, tc := range []string{"working", "parked-working", "blocked", "error", "generation", "sequence", "session", "parking", "intent", "corrupt", "unknown", "pending-handler", "pending-rpc", "streaming", "compacting", "queued", "incomplete-state", "wrong-pi-session", "malformed-pi-session", "missing-guard"} {
		t.Run(tc, func(t *testing.T) {
			s := rpcTestSupervisorState(t)
			s.status.GracefulStop, s.status.Generation = true, "instance"
			s.status.PID = os.Getpid()
			s.status.SessionID, s.status.SessionFile = "actual-pi-id", "actual-session.jsonl"
			if override, ok := overrides[tc]; ok {
				t.Setenv("QM_RPC_STATE", override)
				s.proc = fixtureProcess(t, s.event)
			} else {
				obsMu.Lock()
				obs = s.event
				obsMu.Unlock()
				defer func() {
					obsMu.Lock()
					obs = nil
					obsMu.Unlock()
				}()
				s.proc = sharedProc
			}
			s.status.ChildPID = s.proc.cmd.Process.Pid
			i := rpcStopSelection(s.status, false)
			var release func()
			switch tc {
			case "working":
				s.status.Phase = "working"
			case "parked-working":
				s.status.Phase = "working"
				i.Parked = true
				_ = writeTestJSON(rpcParkPath("b-1"), true)
			case "blocked":
				s.status.Phase = "blocked"
			case "error":
				s.status.Error = "uncertain"
			case "generation":
				i.Generation = "old-instance"
			case "sequence":
				i.Seq++
			case "session":
				i.SessionID = "another-session"
			case "parking":
				_ = writeTestJSON(rpcParkPath("b-1"), true)
			case "intent", "unknown":
				_ = writeTestJSON(filepath.Join(rpcDir("b-1"), "requests", "r.json"), rpcReceipt{ID: "r", State: tc})
			case "corrupt":
				_ = os.WriteFile(filepath.Join(rpcDir("b-1"), "requests", "r.json"), []byte("{"), 0600)
			case "pending-handler":
				s.promptMu.Lock()
				release = s.promptMu.Unlock
			case "pending-rpc":
				s.proc.mu.Lock()
				s.proc.pending["outstanding"] = make(chan rpcResult, 1)
				s.proc.mu.Unlock()
				defer func() {
					s.proc.mu.Lock()
					delete(s.proc.pending, "outstanding")
					s.proc.mu.Unlock()
				}()
			case "missing-guard":
				s.worker.Args = []string{"--quartermaster-control"}
			}
			r := s.handle(rpcRequest{Op: "stop-graceful", Expected: &i})
			if release != nil {
				release()
			}
			if r.OK {
				t.Fatal("unsafe stop accepted", tc)
			}
			if s.stopping {
				t.Fatal("refusal changed admission")
			}
			select {
			case <-s.stop:
				t.Fatal("refusal requested shutdown")
			default:
			}
			if !processAlive(s.proc.cmd.Process.Pid) {
				t.Fatal("refusal touched child")
			}
			select {
			case <-s.proc.done:
				t.Fatal("refusal closed transport")
			default:
			}
			if s.status.SessionID != "actual-pi-id" {
				t.Fatal("refusal overwrote saved identity")
			}
		})
	}
}

func TestRPCGracefulStopResumePreserves(t *testing.T) {
	for _, parked := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "parked"}[parked], func(t *testing.T) {
			launch := fixtureSupervisor(t)
			if parked {
				_ = writeTestJSON(rpcParkPath("b-1"), map[string]string{"reason": "retained barrier"})
			}
			cmd := launch()
			receipt := filepath.Join(rpcDir("b-1"), "requests", "accepted.json")
			_ = writeTestJSON(receipt, rpcReceipt{ID: "accepted", State: "accepted", Hash: "retained"})
			_ = os.WriteFile(filepath.Join(stateDir(), "dirty-worktree"), []byte("do not modify\n"), 0600)
			st, _ := rpcClient("b-1", rpcRequest{Op: "status"})
			paths := []string{st.Status.SessionFile, receipt, filepath.Join(rpcDir("b-1"), "worker.json"), filepath.Join(stateDir(), "dirty-worktree")}
			if parked {
				paths = append(paths, rpcParkPath("b-1"))
			}
			original := map[string][]byte{}
			for _, path := range paths {
				original[path], _ = os.ReadFile(path)
			}
			if _, err := rpcGracefulStop("b-1", 5*time.Second); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			cmd = launch()
			after, _ := rpcClient("b-1", rpcRequest{Op: "status"})
			if after.Status.SessionID != st.Status.SessionID || after.Status.SessionFile != st.Status.SessionFile || after.Status.Generation == st.Status.Generation {
				t.Fatal("resume identity", after)
			}
			for path, before := range original {
				got, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, got) {
					t.Fatal("changed preservation artifact", path, err)
				}
			}
			events, _ := os.ReadFile(filepath.Join(rpcDir("b-1"), "events.jsonl"))
			if bytes.Contains(events, []byte("agent_start")) || bytes.Contains(events, []byte(`"command":"prompt"`)) {
				t.Fatal("automatic prompt/replay")
			}
			if parked && after.Status.Phase != "parked" {
				t.Fatal("lost parking")
			}
			if _, err := rpcGracefulStop("b-1", 5*time.Second); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRPCGracefulTimeoutRetainsOwnerBeyondOldKillWindow(t *testing.T) {
	launch := fixtureSupervisor(t)
	release := filepath.Join(stateDir(), "release-fixture")
	t.Setenv("QM_RPC_EOF_RELEASE", release)
	t.Setenv("QM_RPC_EOF_CLOSE_STDOUT", "1") // transport cleanup must not escalate either
	cmd := launch()
	defer os.WriteFile(release, nil, 0600)
	st, _ := rpcClient("b-1", rpcRequest{Op: "status"})
	if _, err := rpcGracefulStop("b-1", 50*time.Millisecond); err == nil {
		t.Fatal("unresponsive child reported stopped")
	}
	// Verify structurally across rpcprotocol.go, rpcworker.go, and rpcgraceful.go
	// that shutdown never escalates to non-liveness Kill/Signal or kill timers,
	// plus wait past client timeout at runtime.
	for _, filename := range []string{"rpcprotocol.go", "rpcworker.go", "rpcgraceful.go"} {
		if err := checkRPCNoEscalationSource(filename, nil); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if !processAlive(st.Status.ChildPID) || !processAlive(st.Status.PID) {
		t.Fatal("timeout killed owner")
	}
	if lease, err := rpcLease("b-1"); err == nil {
		lease.Close()
		t.Fatal("lost reservation lease")
	}
	if err := rpcServe(Config{}, "b-1"); err == nil {
		t.Fatal("overlapping writer started")
	}
	if _, err := rpcResume(Config{}, "b-1", "worker"); err == nil {
		t.Fatal("resume accepted stopping owner")
	}
	for _, req := range []rpcRequest{{Op: "prompt", ID: "no-replay", Text: "never execute"}, {Op: "cancel"}, {Op: "activate"}} {
		if _, err := rpcClient("b-1", req); err == nil {
			t.Fatal("reopened admission", req.Op)
		}
	}
	if !rpcExists("b-1") {
		t.Fatal("reservation disappeared")
	}
	if _, err := os.Stat(filepath.Join(rpcDir("b-1"), "requests", "no-replay.json")); !os.IsNotExist(err) {
		t.Fatal("new receipt after barrier", err)
	}
	_ = os.WriteFile(release, nil, 0600)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	var final rpcStatus
	_ = rpcLoad(filepath.Join(rpcDir("b-1"), "status.json"), &final)
	if final.Phase != "stopped" || final.ChildPID != 0 {
		t.Fatal(final)
	}
}

func TestRPCGracefulSaveFailureRetainsBarrierWithoutEOF(t *testing.T) {
	s := rpcTestSupervisorState(t)
	s.status = rpcStatus{Phase: "idle", GracefulStop: true, Generation: "instance", PID: os.Getpid(), SessionID: "actual-pi-id", SessionFile: "actual-session.jsonl"}
	s.proc = fixtureProcess(t, nil)
	s.status.ChildPID = s.proc.cmd.Process.Pid
	i := rpcStopSelection(s.status, false)
	// Fail only the final status save; this transport fixture has no observer.
	path := filepath.Join(rpcDir("b-1"), "status.json")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if r := s.handle(rpcRequest{Op: "stop-graceful", Expected: &i}); r.OK {
		t.Fatal("save failure accepted")
	}
	if !s.stopping {
		t.Fatal("save failure reopened admission")
	}
	select {
	case <-s.stop:
		t.Fatal("save failure requested EOF")
	default:
	}
	if _, err := s.proc.call("still-open", "get_state", nil, time.Second); err != nil {
		t.Fatal("save failure touched transport", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// Explicit recovery on this known new supervisor; never a legacy fallback.
	if r := s.handle(rpcRequest{Op: "stop"}); !r.OK {
		t.Fatal(r)
	}
	select {
	case <-s.stop:
	default:
		t.Fatal("explicit recovery did not request EOF")
	}
}

func TestRPCOrdinaryCrashResumeRetainsUncertainReceipt(t *testing.T) {
	launch := fixtureSupervisor(t)
	cmd := launch()
	before, _ := rpcClient("b-1", rpcRequest{Op: "status"})
	_, _ = rpcClient("b-1", rpcRequest{Op: "prompt", ID: "crashed", Text: "crash"})
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rpcDir("b-1"), "requests", "crashed.json")
	receipt, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	launch()
	after, _ := rpcClient("b-1", rpcRequest{Op: "status"})
	if before.Status.SessionID != after.Status.SessionID || before.Status.SessionFile != after.Status.SessionFile {
		t.Fatal("crash recovery changed identity")
	}
	if r, err := rpcClient("b-1", rpcRequest{Op: "prompt", ID: "crashed", Text: "crash"}); err != nil || r.Receipt.State != "intent" {
		t.Fatal("uncertain request replayed", r, err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(receipt, got) {
		t.Fatal("rewrote ambiguous receipt")
	}
	if _, err := rpcGracefulStop("b-1", time.Second); err == nil {
		t.Fatal("uncertain receipt eligible for guarded stop")
	}
}

func TestRPCGracefulResumeRejectsUncertainReceiptsAndWrongSession(t *testing.T) {
	launch := fixtureSupervisor(t)
	cmd := launch()
	if _, err := rpcGracefulStop("b-1", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rpcDir("b-1"), "requests", "uncertain.json")
	_ = writeTestJSON(path, rpcReceipt{ID: "uncertain", State: "intent"})
	if err := rpcServe(Config{}, "b-1"); err == nil || !strings.Contains(err.Error(), "uncertain") {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	var before, after rpcStatus
	_ = rpcLoad(filepath.Join(rpcDir("b-1"), "status.json"), &before)
	t.Setenv("QM_RPC_STATE", `{"sessionId":"wrong-session"}`)
	if err := rpcServe(Config{}, "b-1"); err == nil {
		t.Fatal("wrong session resumed")
	}
	_ = rpcLoad(filepath.Join(rpcDir("b-1"), "status.json"), &after)
	if after.SessionID != before.SessionID || after.SessionFile != before.SessionFile {
		t.Fatal("lost saved identity")
	}
}

// checkRPCNoEscalationSource structurally guards the RPC transport, supervisor,
// and graceful-stop files against non-liveness .Kill/.Signal escalation and
// shutdown kill timers.
func checkRPCNoEscalationSource(filename string, src any) error {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return fmt.Errorf("parse %s: %w", filename, err)
	}
	syscallNames := map[string]bool{}
	osNames := map[string]bool{}
	for _, imp := range file.Imports {
		if imp.Name != nil && imp.Name.Name == "." {
			return fmt.Errorf("%s: dot import %s is forbidden", filename, imp.Path.Value)
		}
		pkgPath := strings.Trim(imp.Path.Value, `"`)
		if pkgPath != "syscall" && pkgPath != "os" {
			continue
		}
		localName := pkgPath
		if imp.Name != nil {
			if imp.Name.Name == "_" {
				continue
			}
			localName = imp.Name.Name
		}
		if pkgPath == "syscall" {
			syscallNames[localName] = true
		} else {
			osNames[localName] = true
		}
	}

	allowedKill := map[*ast.SelectorExpr]bool{}
	allowedSignal := map[*ast.SelectorExpr]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Kill" {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || !syscallNames[ident.Name] || len(node.Args) != 2 {
				return true
			}
			if lit, ok := node.Args[1].(*ast.BasicLit); ok && lit.Kind == token.INT && lit.Value == "0" {
				allowedKill[sel] = true
			}
		case *ast.ChanType:
			sel, ok := node.Value.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Signal" {
				return true
			}
			if ident, ok := sel.X.(*ast.Ident); ok && osNames[ident.Name] {
				allowedSignal[sel] = true
			}
		}
		return true
	})

	base := filepath.Base(filename)
	var foundStop, foundServe, foundHandle, foundStopGraceful, foundGracefulStop bool
	var allowedTimerFuncs []*ast.FuncDecl
	var allowedSleepFuncs []*ast.FuncDecl
	noGoFuncs := map[string]*ast.FuncDecl{}

	recvTypeName := func(fn *ast.FuncDecl) string {
		if fn.Recv == nil || len(fn.Recv.List) != 1 {
			return ""
		}
		switch t := fn.Recv.List[0].Type.(type) {
		case *ast.StarExpr:
			if id, ok := t.X.(*ast.Ident); ok {
				return id.Name
			}
		case *ast.Ident:
			return t.Name
		}
		return ""
	}

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		recv := recvTypeName(fn)
		switch base {
		case "rpcprotocol.go":
			switch {
			case recv == "rpcProcess" && fn.Name.Name == "stop":
				foundStop = true
				noGoFuncs["(*rpcProcess).stop"] = fn
			case recv == "" && fn.Name.Name == "startRPC":
				allowedTimerFuncs = append(allowedTimerFuncs, fn)
			case recv == "rpcProcess" && fn.Name.Name == "call":
				allowedTimerFuncs = append(allowedTimerFuncs, fn)
			}
		case "rpcworker.go":
			switch {
			case recv == "" && fn.Name.Name == "rpcServe":
				foundServe = true
			case recv == "rpcSupervisor" && fn.Name.Name == "handle":
				foundHandle = true
			}
		case "rpcgraceful.go":
			switch {
			case recv == "rpcSupervisor" && fn.Name.Name == "stopGraceful":
				foundStopGraceful = true
				noGoFuncs["(*rpcSupervisor).stopGraceful"] = fn
			case recv == "" && fn.Name.Name == "rpcGracefulStop":
				foundGracefulStop = true
				noGoFuncs["rpcGracefulStop"] = fn
				allowedSleepFuncs = append(allowedSleepFuncs, fn)
			}
		}
	}

	switch base {
	case "rpcprotocol.go":
		if !foundStop {
			return fmt.Errorf("(*rpcProcess).stop not found in %s", filename)
		}
	case "rpcworker.go":
		if !foundServe || !foundHandle {
			return fmt.Errorf("rpcServe/(*rpcSupervisor).handle not found in %s", filename)
		}
	case "rpcgraceful.go":
		if !foundStopGraceful || !foundGracefulStop {
			return fmt.Errorf("(*rpcSupervisor).stopGraceful/rpcGracefulStop not found in %s", filename)
		}
	}

	inAny := func(pos token.Pos, fns []*ast.FuncDecl) bool {
		for _, fn := range fns {
			if fn.Body != nil && pos >= fn.Body.Pos() && pos <= fn.Body.End() {
				return true
			}
		}
		return false
	}

	for label, fn := range noGoFuncs {
		if fn.Body == nil {
			continue
		}
		var goErr error
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if goErr != nil {
				return false
			}
			if _, isGo := n.(*ast.GoStmt); isGo {
				goErr = fmt.Errorf("%s (%s) must not launch background goroutines", label, filename)
				return false
			}
			return true
		})
		if goErr != nil {
			return goErr
		}
	}

	var checkErr error
	ast.Inspect(file, func(n ast.Node) bool {
		if checkErr != nil {
			return false
		}
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pos := fset.Position(sel.Pos())
		switch sel.Sel.Name {
		case "Kill":
			if !allowedKill[sel] {
				checkErr = fmt.Errorf("%s:%d must not escalate to non-liveness Kill", pos.Filename, pos.Line)
				return false
			}
		case "Signal":
			if !allowedSignal[sel] {
				checkErr = fmt.Errorf("%s:%d must not escalate to Signal", pos.Filename, pos.Line)
				return false
			}
		case "CommandContext", "WaitDelay", "FindProcess", "SYS_KILL", "SYS_TKILL", "SYS_TGKILL", "Syscall", "RawSyscall":
			checkErr = fmt.Errorf("%s:%d must not escalate via %s", pos.Filename, pos.Line, sel.Sel.Name)
			return false
		case "NewTimer", "AfterFunc", "After", "NewTicker", "Tick", "WithTimeout", "WithDeadline":
			if !inAny(sel.Pos(), allowedTimerFuncs) {
				checkErr = fmt.Errorf("%s:%d must not schedule shutdown timer/deadline via %s", pos.Filename, pos.Line, sel.Sel.Name)
				return false
			}
		case "Sleep":
			if !inAny(sel.Pos(), allowedSleepFuncs) {
				checkErr = fmt.Errorf("%s:%d must not sleep in shutdown path via Sleep", pos.Filename, pos.Line)
				return false
			}
		}
		return true
	})
	return checkErr
}

func TestRPCShutdownEscalationGuardRejectsViolations(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		filename string
		src      string
		wantErr  string
	}{
		{
			name:     "worker allows signal-0 probe and os.Signal chan",
			filename: "rpcworker.go",
			src: `package main
import ("os"; "syscall")
func rpcServe() { _ = make(chan os.Signal, 1) }
func (s *rpcSupervisor) handle() {}
func probe(pid int) bool { return syscall.Kill(pid, 0) == nil }
`,
		},
		{
			name:     "worker rejects syscall.Kill SIGKILL",
			filename: "rpcworker.go",
			src: `package main
import "syscall"
func rpcServe() { _ = syscall.Kill(123, syscall.SIGKILL) }
func (s *rpcSupervisor) handle() {}
`,
			wantErr: "non-liveness Kill",
		},
		{
			name:     "worker rejects syscall.Kill numeric nonzero",
			filename: "rpcworker.go",
			src: `package main
import "syscall"
func rpcServe() { _ = syscall.Kill(123, 9) }
func (s *rpcSupervisor) handle() {}
`,
			wantErr: "non-liveness Kill",
		},
		{
			name:     "worker rejects Process.Signal",
			filename: "rpcworker.go",
			src: `package main
import "syscall"
func rpcServe() { _ = p.cmd.Process.Signal(syscall.SIGTERM) }
func (s *rpcSupervisor) handle() {}
`,
			wantErr: "escalate to Signal",
		},
		{
			name:     "worker rejects shutdown kill timer",
			filename: "rpcworker.go",
			src: `package main
import "time"
func rpcServe() { time.AfterFunc(5*time.Second, func() {}) }
func (s *rpcSupervisor) handle() {}
`,
			wantErr: "AfterFunc",
		},
		{
			name:     "worker rejects exec.CommandContext",
			filename: "rpcworker.go",
			src: `package main
import ("context"; "os/exec")
func rpcServe() { _ = exec.CommandContext(context.Background(), "pi") }
func (s *rpcSupervisor) handle() {}
`,
			wantErr: "CommandContext",
		},
		{
			name:     "graceful rejects Process.Kill",
			filename: "rpcgraceful.go",
			src: `package main
func (s *rpcSupervisor) stopGraceful() { _ = s.proc.cmd.Process.Kill() }
func rpcGracefulStop() {}
`,
			wantErr: "non-liveness Kill",
		},
		{
			name:     "graceful rejects stopGraceful goroutine",
			filename: "rpcgraceful.go",
			src: `package main
func (s *rpcSupervisor) stopGraceful() { go func() {}() }
func rpcGracefulStop() {}
`,
			wantErr: "background goroutines",
		},
		{
			name:     "graceful rejects timer in rpcGracefulStop",
			filename: "rpcgraceful.go",
			src: `package main
import "time"
func (s *rpcSupervisor) stopGraceful() {}
func rpcGracefulStop() { _ = time.NewTimer(time.Second) }
`,
			wantErr: "NewTimer",
		},
		{
			name:     "protocol rejects timer in stop",
			filename: "rpcprotocol.go",
			src: `package main
import "time"
func (p *rpcProcess) stop() { _ = time.AfterFunc(time.Second, func() {}) }
`,
			wantErr: "AfterFunc",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := checkRPCNoEscalationSource(tc.filename, tc.src)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}
