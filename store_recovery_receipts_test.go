package main

import (
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func TestRestoreFloorsRegistered(t *testing.T) {
	n := 0
	for _, hook := range registeredStoreReopenHooks() {
		if _, ok := hook.(postgres.RestoreFloorsHook); ok {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("got %d operational floor validators; want exactly one", n)
	}
}
