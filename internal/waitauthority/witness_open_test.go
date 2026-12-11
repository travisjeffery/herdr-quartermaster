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
