package waitauthority

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFileWitnessOpenDeadline(t *testing.T) {
	fx := newFileWitnessFixture(t)
	w := fx.enroll(t)
	release, err := w.lockFile(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := OpenFileWitnessContext(ctx, fx.opts()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contended open: %v", err)
	}
}

func TestFileWitnessRespectsCallerDeadlineOverDefaultCap(t *testing.T) {
	fx := newFileWitnessFixture(t)
	w := fx.enroll(t)

	prev := defaultWitnessLockTimeout
	defaultWitnessLockTimeout = 25 * time.Millisecond
	t.Cleanup(func() { defaultWitnessLockTimeout = prev })

	release, err := w.lockFile(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	// Caller with no deadline is still bounded by defaultWitnessLockTimeout.
	if _, err := OpenFileWitnessContext(context.Background(), fx.opts()); !errors.Is(err, context.DeadlineExceeded) {
		release()
		t.Fatalf("undeadlined open err = %v, want DeadlineExceeded", err)
	}

	// Caller with a longer explicit deadline waits past the default cap and
	// succeeds once the holder releases the flock.
	released := make(chan struct{})
	go func() {
		time.Sleep(70 * time.Millisecond)
		release()
		close(released)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	opened, err := OpenFileWitnessContext(ctx, fx.opts())
	<-released
	if err != nil {
		t.Fatalf("longer caller deadline must not be truncated by default cap: %v", err)
	}
	if opened.ID() != w.ID() {
		t.Fatalf("opened witness id = %q, want %q", opened.ID(), w.ID())
	}
}
