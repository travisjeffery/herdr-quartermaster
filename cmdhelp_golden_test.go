package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cmdUsageProbes are invocations that print a command's flag help or refuse
// its arguments before doing anything: `<cmd> -h` for every command that
// takes the generic flags, and each usage error that needs no live state.
// Moving a command out of main.go must leave every one byte for byte the
// same (testdata/help/commands.golden).
var cmdUsageProbes = [][]string{
	{"action", "-h"}, {"answer", "-h"}, {"autonomy", "-h"}, {"board", "-h"}, {"catchup", "-h"},
	{"close", "-h"}, {"configure", "-h"}, {"context", "-h"}, {"coordinator", "-h"}, {"desk", "-h"},
	{"digest", "-h"}, {"dispatch", "-h"}, {"executor", "-h"}, {"focus", "-h"}, {"headless", "-h"},
	{"host", "-h"}, {"inbox", "-h"}, {"memory", "-h"}, {"plan", "-h"}, {"prompt", "-h"},
	{"report", "-h"}, {"resolve", "-h"}, {"resume", "-h"}, {"roles", "-h"}, {"router", "-h"},
	{"rpc", "-h"}, {"show", "-h"}, {"stale", "-h"}, {"startup", "-h"}, {"sweep", "-h"},
	{"tell", "-h"}, {"tick", "-h"}, {"ticker", "-h"}, {"unconfigure", "-h"}, {"verify", "-h"},
	{"dispatch"}, {"host"}, {"host", "x"}, {"context", "x"}, {"catchup", "x"}, {"digest", "bogus"},
	{"resolve"}, {"close"}, {"executor"}, {"prompt"}, {"tell", "x"}, {"answer", "x"},
	{"action"}, {"ticker"}, {"ticker", "bogus"}, {"coordinator", "bogus"},
	{"dispatch", "--no-such-flag"}, {"report", "--since"},
}

// captureCmdOutput runs args and returns what it printed to stdout and
// stderr and the error it returned.
func captureCmdOutput(t *testing.T, args []string) string {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = w, w
	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r)
		done <- buf.String()
	}()
	runErr := run(args)
	os.Stdout, os.Stderr = origOut, origErr
	_ = w.Close()
	out := <-done
	_ = r.Close()
	msg := "<nil>"
	if runErr != nil {
		msg = runErr.Error()
	}
	return "$ quartermaster " + strings.Join(args, " ") + "\n" + out + "error: " + msg + "\n\n"
}

func TestCmdUsageGolden(t *testing.T) {
	cmdRegistryConfig(t)
	t.Setenv(envDeliver, "") // digest --deliver defaults from it
	var b strings.Builder
	for _, args := range cmdUsageProbes {
		b.WriteString(captureCmdOutput(t, args))
	}
	path := filepath.Join("testdata", "help", "commands.golden")
	if *updateHelp {
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	golden, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if b.String() != string(golden) {
		t.Errorf("command usage differs from %s; review the change, then rerun with -update-help\n%s", path, b.String())
	}
}
