package postgres

import (
	"fmt"
	"os"
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/testleak"
)

// TestMain makes sure a killed run's ephemeral clusters do not outlive it, and
// holds the initdb templates (testutil_test.go) for the run.
func TestMain(m *testing.M) {
	stop := testleak.Start()
	if dir, err := os.MkdirTemp(pgTestBaseDir(), "qmpg-tpl-*"); err == nil {
		testleak.Track(dir)
		pgTemplateDir = dir
	} else {
		fmt.Fprintf(os.Stderr, "postgres tests: no initdb template dir, running initdb per cluster: %v\n", err)
	}
	code := m.Run()
	if pgTemplateDir != "" {
		_ = os.RemoveAll(pgTemplateDir)
	}
	stop()
	os.Exit(code)
}
