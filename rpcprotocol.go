package main

// Native pi transport. A supervisor, not a coordinator/client, owns these
// pipes. No network client can write raw RPC commands or switch sessions.
import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sync"
	"time"
)

const rpcMaxRecord = 16 << 20
const rpcLogMaxRecord = rpcMaxRecord + 256 // supervisor receipt timestamp envelope
const rpcCommandTimeout = 15 * time.Second

type rpcRecord struct {
	Type       string          `json:"type"`
	ID         string          `json:"id,omitempty"`
	Command    string          `json:"command,omitempty"`
	Success    bool            `json:"success,omitempty"`
	Error      string          `json:"error,omitempty"`
	Data       json.RawMessage `json:"data,omitempty"`
	Method     string          `json:"method,omitempty"`
	Title      string          `json:"title,omitempty"`
	Message    json.RawMessage `json:"message,omitempty"`
	StatusKey  string          `json:"statusKey,omitempty"`
	StatusText string          `json:"statusText,omitempty"`
}

// readRPC splits only on LF (including CRLF), never Unicode separators. A
// partial final record is a protocol failure, not a completed response.
func readRPC(r io.Reader, consume func([]byte) error) error {
	return readRPCLimit(r, rpcMaxRecord, consume)
}
func readRPCLog(r io.Reader, consume func([]byte) error) error {
	return readRPCLimit(r, rpcLogMaxRecord, consume)
}
func readRPCLimit(r io.Reader, limit int, consume func([]byte) error) error {
	return readRPCFrames(r, limit, nil, consume)
}

// rpcOversizedPrefix is how much of an oversized record is kept to identify it.
const rpcOversizedPrefix = 64 << 10

var (
	rpcStubType = regexp.MustCompile(`^\{"type":"([a-z_]+)"`)
	rpcStubKeys = map[string]*regexp.Regexp{
		"id":         regexp.MustCompile(`"id":"([^"\\]{1,200})"`),
		"command":    regexp.MustCompile(`"command":"([a-z_]{1,64})"`),
		"toolCallId": regexp.MustCompile(`"toolCallId":"([^"\\]{1,400})"`),
	}
)

// rpcOversizedStub stands in for a live pi record larger than the limit (a
// run's agent_end carrying every message, a tool result holding a huge file).
// It keeps the record's type and the identifiers the supervisors track
// (request id and command, tool call id), read from the record's start, where
// pi writes them before any payload. A response becomes a failure, so its
// caller sees an error rather than waiting. Without a recognizable type the
// record is an error, as before.
func rpcOversizedStub(prefix []byte, size int) ([]byte, error) {
	m := rpcStubType.FindSubmatch(prefix)
	if m == nil {
		return nil, fmt.Errorf("pi RPC record exceeds %d bytes", size)
	}
	stub := map[string]any{"type": string(m[1]), "quartermaster_oversized": size}
	for k, re := range rpcStubKeys {
		head := prefix[:min(len(prefix), 4096)]
		if k == "toolCallId" {
			head = prefix
		}
		if v := re.FindSubmatch(head); v != nil {
			stub[k] = string(v[1])
		}
	}
	if stub["type"] == "response" {
		stub["success"] = false
		stub["error"] = fmt.Sprintf("pi response of %d bytes exceeds the RPC record limit", size)
	}
	return json.Marshal(stub)
}

// readRPCFrames reads LF-framed records. A record over limit is an error,
// unless oversized is set: then the rest of the line is discarded and
// oversized turns the record's first bytes into the record consumed instead.
func readRPCFrames(r io.Reader, limit int, oversized func(prefix []byte, size int) ([]byte, error), consume func([]byte) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	for {
		part, err := br.ReadSlice('\n')
		if len(line)+len(part) > limit {
			if oversized == nil {
				if limit == rpcMaxRecord {
					return errors.New("pi RPC record exceeds 16 MiB")
				}
				return fmt.Errorf("pi RPC record exceeds %d bytes", limit)
			}
			prefix := append(line, part...)[:min(len(line)+len(part), rpcOversizedPrefix)]
			size := len(line) + len(part)
			for errors.Is(err, bufio.ErrBufferFull) {
				part, err = br.ReadSlice('\n')
				size += len(part)
			}
			if err != nil {
				return fmt.Errorf("partial pi RPC record at EOF: %w", io.ErrUnexpectedEOF)
			}
			stub, serr := oversized(prefix, size)
			if serr != nil {
				return serr
			}
			if err := consume(stub); err != nil {
				return err
			}
			line = nil
			continue
		}
		line = append(line, part...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			if len(line) > 0 {
				return fmt.Errorf("partial pi RPC record at EOF: %w", io.ErrUnexpectedEOF)
			}
			return err
		}
		line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte{'\n'}), []byte{'\r'})
		if !json.Valid(line) || len(line) == 0 || line[0] != '{' {
			return errors.New("invalid pi RPC JSON object")
		}
		if err := consume(line); err != nil {
			return err
		}
		line = nil
	}
}

type rpcResult struct {
	record rpcRecord
	err    error
}
type rpcProcess struct {
	cmd          *exec.Cmd
	stdin        *os.File
	mu           sync.Mutex
	pending      map[string]chan rpcResult
	writeMu      sync.Mutex
	writeTimeout time.Duration
	maxRecord    int
	done         chan struct{}
	exited       chan struct{}
	drained      chan struct{}
	stopOnce     sync.Once
	endOnce      sync.Once
	err          error
	observe      func([]byte, rpcRecord) error
}

type rpcStartOption func(*rpcProcess)

func withRPCMaxRecord(limit int) rpcStartOption {
	return func(p *rpcProcess) {
		if limit > 0 {
			p.maxRecord = limit
		}
	}
}

// startRPC starts the drain before the first command; stderr is never parsed.
// The inherited lease keeps a second supervisor out even if this one dies
// while pi is still shutting down from stdin EOF.
func startRPC(cmd *exec.Cmd, lease *os.File, stderr io.Writer, observe func([]byte, rpcRecord) error, opts ...rpcStartOption) (*rpcProcess, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, stderr
	if lease != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, lease)
	}
	if err = cmd.Start(); err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	inR.Close()
	outW.Close()
	p := &rpcProcess{cmd: cmd, stdin: inW, pending: map[string]chan rpcResult{}, writeTimeout: rpcCommandTimeout, maxRecord: rpcMaxRecord, done: make(chan struct{}), exited: make(chan struct{}), drained: make(chan struct{}), observe: observe}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	maxRecord := p.maxRecord
	if maxRecord <= 0 {
		maxRecord = rpcMaxRecord
	}
	go func() {
		defer close(p.drained)
		err := readRPCFrames(outR, maxRecord, rpcOversizedStub, func(raw []byte) error {
			var rec rpcRecord
			if err := json.Unmarshal(raw, &rec); err != nil {
				return err
			}
			if rec.Type == "" {
				return errors.New("pi RPC record has no type")
			}
			if p.observe != nil {
				if err := p.observe(raw, rec); err != nil {
					return err
				}
			}
			if rec.Type == "response" {
				p.mu.Lock()
				ch := p.pending[rec.ID]
				delete(p.pending, rec.ID)
				p.mu.Unlock()
				if ch != nil {
					ch <- rpcResult{record: rec}
				}
			}
			return nil
		})
		outR.Close()
		p.finish(fmt.Errorf("pi stdout closed: %w", err))
		// Fail the transport and request orderly shutdown. The supervisor and
		// inherited lease remain until the child exits; never escalate to kill.
		p.stop()
	}()
	go func() {
		err := cmd.Wait()
		close(p.exited)
		// Do not let a descendant holding stdout open wedge supervisor exit.
		timer := time.AfterFunc(time.Second, func() { _ = outR.Close() })
		defer timer.Stop()
		<-p.drained
		if err == nil {
			err = errors.New("pi exited")
		}
		p.finish(err)
	}()
	return p, nil
}
func (p *rpcProcess) finish(err error) {
	p.endOnce.Do(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.err = err
		close(p.done)
		for id, ch := range p.pending {
			ch <- rpcResult{err: err}
			delete(p.pending, id)
		}
	})
}

// write serializes complete records, with a pipe deadline for backpressure.
// A write failure is ambiguous: some/all bytes may have reached pi.
func (p *rpcProcess) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	limit := p.maxRecord
	if limit <= 0 {
		limit = rpcMaxRecord
	}
	if len(b) > limit {
		return errors.New("command too large")
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if err = p.stdin.SetWriteDeadline(time.Now().Add(p.writeTimeout)); err != nil {
		return err
	}
	b = append(b, '\n')
	n, err := p.stdin.Write(b)
	if err == nil && n != len(b) {
		err = io.ErrShortWrite
	}
	if err != nil {
		p.finish(fmt.Errorf("pi stdin write failed (delivery unknown): %w", err))
		p.stop()
	}
	return err
}
func (p *rpcProcess) call(id, typ string, fields map[string]any, timeout time.Duration) (rpcRecord, error) {
	ch := make(chan rpcResult, 1)
	p.mu.Lock()
	select {
	case <-p.done:
		err := p.err
		p.mu.Unlock()
		return rpcRecord{}, err
	default:
	}
	if _, exists := p.pending[id]; exists {
		p.mu.Unlock()
		return rpcRecord{}, errors.New("request already pending")
	}
	p.pending[id] = ch
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.pending, id); p.mu.Unlock() }()
	req := map[string]any{"id": id, "type": typ}
	for k, v := range fields {
		req[k] = v
	}
	if err := p.write(req); err != nil {
		return rpcRecord{}, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		if r.err != nil {
			return r.record, r.err
		}
		if r.record.Command != typ {
			return r.record, errors.New("pi response command mismatch")
		}
		if !r.record.Success {
			return r.record, fmt.Errorf("pi %s: %s", typ, r.record.Error)
		}
		return r.record, nil
	case <-timer.C:
		return rpcRecord{}, fmt.Errorf("pi %s timed out; delivery unknown (request %s); inspect status/events, do not replay", typ, id)
	}
}
func (p *rpcProcess) stop() {
	// EOF is the only shutdown request, including error and signal cleanup.
	// A stuck child must keep its supervisor/lease, not lose ownership after
	// a deadline. Bounded waiting belongs to the client, not a kill timer.
	p.stopOnce.Do(func() { _ = p.stdin.Close() })
}
