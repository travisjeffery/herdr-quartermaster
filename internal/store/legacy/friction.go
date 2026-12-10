package legacy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *FrictionStore implements store.FrictionStore.
var _ store.FrictionStore = (*FrictionStore)(nil)

// FrictionStore wraps <stateDir>/friction.jsonl with 0600 O_APPEND writes and
// bounded line reading matching friction.go.
type FrictionStore struct {
	s *Store
}

func (f *FrictionStore) path() string { return filepath.Join(f.s.cfg.StateDir, "friction.jsonl") }

func (f *FrictionStore) Record(ctx context.Context, in store.FrictionInput) (store.FrictionRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.FrictionRecord{}, false, err
	}
	if err := f.s.checkWritable(); err != nil {
		return store.FrictionRecord{}, false, err
	}
	if in.At.IsZero() {
		in.At = f.s.now()
	}
	rec, redacted, err := store.PrepareFrictionRecord(in)
	if err != nil {
		return store.FrictionRecord{}, redacted, err
	}
	if err := f.appendLine(rec); err != nil {
		return store.FrictionRecord{}, false, err
	}
	return rec, redacted, nil
}

func (f *FrictionStore) AppendRaw(ctx context.Context, rec store.FrictionRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := f.s.checkWritable(); err != nil {
		return err
	}
	if !store.IsValidFrictionCategory(rec.Category) {
		return fmt.Errorf("%w: invalid friction category %q", store.ErrInvalidInput, rec.Category)
	}
	if strings.TrimSpace(rec.Summary) == "" {
		return fmt.Errorf("%w: friction summary is required", store.ErrInvalidInput)
	}
	if rec.Version == 0 {
		rec.Version = store.FrictionSchemaVersion
	}
	if rec.At.IsZero() {
		rec.At = f.s.now()
	}
	rec.At = rec.At.UTC()
	return f.appendLine(rec)
}

func (f *FrictionStore) appendLine(rec store.FrictionRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if bytes.ContainsAny(b, "\r\n") {
		return fmt.Errorf("%w: friction record contains embedded newline", store.ErrInvalidInput)
	}
	p := f.path()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	payload := make([]byte, len(b)+1)
	copy(payload, b)
	payload[len(b)] = '\n'
	_, err = file.Write(payload)
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, bool, bool, error) {
	var buf []byte
	tooLong := false
	for {
		frag, err := r.ReadSlice('\n')
		if !tooLong {
			if len(buf)+len(frag) > maxBytes {
				tooLong = true
				buf = nil
			} else {
				buf = append(buf, frag...)
			}
		}
		if err == nil {
			return buf, tooLong, false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return buf, tooLong, true, nil
		}
		return nil, false, false, err
	}
}

func (f *FrictionStore) List(ctx context.Context, filter store.FrictionFilter) ([]store.FrictionRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := os.Open(f.path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	catFilter := strings.ToLower(strings.TrimSpace(filter.Category))
	beadFilter := strings.TrimSpace(filter.Bead)

	var out []store.FrictionRecord
	br := bufio.NewReaderSize(file, 64*1024)
	for {
		line, tooLong, eof, rerr := readBoundedLine(br, store.FrictionMaxLineBytes)
		if rerr != nil {
			return out, rerr
		}
		if !tooLong {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var r store.FrictionRecord
				if json.Unmarshal(trimmed, &r) == nil && !r.At.IsZero() {
					if !filter.Since.IsZero() && r.At.Before(filter.Since) {
						goto next
					}
					if catFilter != "" && r.Category != catFilter {
						goto next
					}
					if beadFilter != "" && r.Bead != beadFilter {
						goto next
					}
					out = append(out, r)
				}
			}
		}
	next:
		if eof {
			break
		}
	}
	if filter.Limit > 0 && len(out) > filter.Limit {
		out = out[len(out)-filter.Limit:]
	}
	return out, nil
}
