package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The checked-in fixtures are small synthetic colors/gradients encoded by
// ImageMagick, not captured uploads. No external codec is needed to run tests.
func deskImageFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "desk-images", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDeskJPEGCompleteness(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		w, h int
	}{
		{"baseline", makeTestJPEG(t, 24, 18), 24, 18},
		{"progressive", deskImageFixture(t, "gradient-progressive.jpg"), 17, 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A caller with a spare byte of buffer capacity must use the actual
			// byte count. Neither one byte short nor one byte long is exact.
			buf := make([]byte, len(tc.data)+1)
			n := copy(buf, tc.data)
			w, h, err := validateJPEG(buf[:n])
			if err != nil || w != tc.w || h != tc.h {
				t.Fatalf("valid image: got %dx%d, err=%v", w, h, err)
			}
			for _, size := range []int{0, n - 1, n + 1} {
				_, _, err := validateJPEG(buf[:size])
				var de *DeskDaemonError
				if !errors.As(err, &de) || de.Code != DeskDaemonCodeBadRequest {
					t.Errorf("buffer length %d (image length %d): got %v, want bad request", size, n, err)
				}
			}
		})
	}
}

func TestDeskWebPAnimationPolicy(t *testing.T) {
	w, h, err := validateWebP(deskImageFixture(t, "solid.webp"))
	if err != nil || w != 3 || h != 2 {
		t.Fatalf("still WebP: got %dx%d, err=%v", w, h, err)
	}

	_, err = ValidateDeskAttachment(deskImageFixture(t, "colors-animated.webp"), "colors.webp")
	var de *DeskDaemonError
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeBadRequest || !strings.Contains(de.Message, "animated WebP") {
		t.Fatalf("two-frame WebP: got %v, want unsupported animation", err)
	}
}
