package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
)

const (
	envFailpoint       = "DEEPREL_FAILPOINT"
	envFailpointAction = "DEEPREL_FAILPOINT_ACTION"
	envFailpointBytes  = "DEEPREL_FAILPOINT_BYTES"
	envNotifyFD        = "DEEPREL_FP_NOTIFY_FD"
	envAckFD           = "DEEPREL_FP_ACK_FD"
	envBrokenPipeFD    = "DEEPREL_BROKEN_PIPE_FD"
)

var errInjectedFailpoint = errors.New("deeprel: injected failpoint error")

// hitFailpoint implements the deterministic deeprel Stage 2 failpoint handshake
// over inherited file descriptors using raw syscalls so os.NewFile GC finalizers
// can never close inherited descriptors prematurely.
func hitFailpoint(name string) error {
	armed := os.Getenv(envFailpoint)
	if armed == "" || armed != name {
		return nil
	}
	action := os.Getenv(envFailpointAction)
	if action == "" {
		action = "sigkill"
	}

	notifyFD, hasNotify := parseFDEnv(envNotifyFD)
	ackFD, hasAck := parseFDEnv(envAckFD)

	if hasNotify {
		_ = writeAllFD(notifyFD, []byte("HIT:"+name+"\n"))
	}

	switch action {
	case "sigkill", "partial_write", "timeout":
		if hasAck {
			_ = readAckFD(ackFD)
		}
		return nil
	case "error", "failpoint":
		if hasAck {
			_ = readAckFD(ackFD)
		}
		return fmt.Errorf("%w: %s", errInjectedFailpoint, name)
	case "closed_pipe":
		return writeBrokenPipe([]byte("deeprel-epipe-probe\n"))
	default:
		return nil
	}
}

// failpointArmed reports whether name is the currently armed failpoint.
func failpointArmed(name string) bool {
	return name != "" && os.Getenv(envFailpoint) == name
}

// failpointPartialBytes returns the configured byte count if a partial_write
// failpoint is armed for name.
func failpointPartialBytes(name string) (int, bool) {
	if os.Getenv(envFailpoint) != name {
		return 0, false
	}
	if os.Getenv(envFailpointAction) != "partial_write" {
		return 0, false
	}
	raw := os.Getenv(envFailpointBytes)
	if raw == "" {
		return 16, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 16, true
	}
	return n, true
}

// writeBrokenPipe writes to DEEPREL_BROKEN_PIPE_FD with SIGPIPE ignored so Go
// observes real syscall.EPIPE.
func writeBrokenPipe(payload []byte) error {
	fd, ok := parseFDEnv(envBrokenPipeFD)
	if !ok {
		return errors.New("deeprel: broken pipe fd not configured")
	}
	signal.Ignore(syscall.SIGPIPE)
	if err := writeAllFD(fd, payload); err != nil {
		return err
	}
	return io.ErrClosedPipe
}

func writeAllFD(fd int, p []byte) error {
	for len(p) > 0 {
		n, err := syscall.Write(fd, p)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}

func readAckFD(fd int) error {
	var b [1]byte
	for {
		n, err := syscall.Read(fd, b[:])
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 || b[0] == '\n' {
			return nil
		}
	}
}

func parseFDEnv(env string) (int, bool) {
	raw := strings.TrimSpace(os.Getenv(env))
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 3 {
		return 0, false
	}
	return n, true
}
