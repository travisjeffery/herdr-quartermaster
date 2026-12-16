package postgres

import (
	"os"
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/testleak"
)

// TestMain makes sure a killed run's ephemeral clusters do not outlive it.
func TestMain(m *testing.M) {
	stop := testleak.Start()
	code := m.Run()
	stop()
	os.Exit(code)
}
