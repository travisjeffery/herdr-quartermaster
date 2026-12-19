package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
)

// The one-time rewrite of state files (GitHub issue 434, step B2).
//
// Readers accept the old names, so nothing here is needed for correctness;
// the rewrite is what stops the state directory from carrying two spellings
// forever, and what lets a later step drop the old readers against evidence
// rather than hope. It runs when a daemon starts — the ticker, the executor,
// the desk daemon, tap or the headless watcher — what an install restarts — — and not on an
// ordinary command, because a read and a refused submission both promise to
// leave the state directory exactly as they found it. A lock file serializes concurrent first runs, each file is
// replaced atomically with its mode kept, and the marker lands only when
// every file it could read is done, so an interrupted run simply does the
// work again. Readers take either spelling throughout, which is why this is
// safe even if a daemon is still up; stopping the units first is still the
// tidier install, because a running daemon can write a file back from memory
// after the rewrite passed it (in the new spelling, since its writer is this
// build or B1's both-names one).
//
// The scope is quartermaster's own mutable state, listed below, not the whole
// state directory. That directory also holds worker session transcripts
// (rpc/, roles/, coordinator/, pi/), backups, keys and the inbox and desk
// event archives, whose original bytes coordinator acknowledgements rely on.
// Rewriting any of those would destroy evidence to no purpose, and their
// readers accept the old names anyway. Stored digests are not touched either:
// they hash the old view (compatjson.OldViewOf), so a plan file whose keys
// and ops this rewrites still digests to the name it already has.

const taskNamesMarker = ".task-names-b2"

// isDaemonStart reports whether args start one of the long-running processes
// an install restarts, which is when the rewrite belongs.
func isDaemonStart(args []string) bool {
	if len(args) >= 2 {
		switch args[0] + " " + args[1] {
		case "ticker run", "executor run", "tap serve", "headless watch", "headless run":
			return true
		}
	}
	return len(args) >= 3 && args[0] == "desk" && args[1] == "daemon" && args[2] == "serve-desk"
}

// taskNamesStateDirs are the state subdirectories whose JSON quartermaster
// owns and rewrites, walked recursively. Top-level JSON and the desk's own
// files are handled separately, because desk/ also holds event archives and
// session material.
var taskNamesStateDirs = []string{
	"autoresearch", "cards", "decisions", "delegations", "desktop", "effects",
	"events", "handoffs", "headless", "iac", "jobs", "leases", "messages",
	"notify", "outbox", "plans", "review-loops", "signals", "tap", "timers",
	"watches",
}

// rewriteTaskNamesOnce rewrites the state files under stateDir() to the new
// names, once, and returns lines worth telling the operator. A missing state
// directory is not created: a first install has nothing to rewrite, and its
// files will be written in the new spelling anyway.
func rewriteTaskNamesOnce() []string {
	root := stateDir()
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return nil
	}
	if _, err := os.Stat(filepath.Join(root, taskNamesMarker)); err == nil {
		return nil
	}
	// Nothing to rewrite means nothing written, marker included: a read-only
	// command on a fresh state directory stays read-only, and the marker
	// arrives with the first state that could carry an old name.
	pending := false
	for _, path := range taskNamesStateFiles(root) {
		if b, err := os.ReadFile(path); err == nil && bytes.Contains(bytes.ToLower(b), []byte("bead")) {
			pending = true
			break
		}
	}
	if !pending {
		return nil
	}
	lock, err := os.OpenFile(filepath.Join(root, taskNamesMarker+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return []string{fmt.Sprintf("could not lock %s for the task-name rewrite (%v); state files keep the old names, which readers still accept", root, err)}
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return []string{fmt.Sprintf("could not lock %s for the task-name rewrite (%v)", root, err)}
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	// Another process may have finished while this one waited.
	if _, err := os.Stat(filepath.Join(root, taskNamesMarker)); err == nil {
		return nil
	}
	changed, failed := 0, 0
	for _, path := range taskNamesStateFiles(root) {
		did, err := rewriteTaskNamesFile(path)
		if err != nil {
			failed++
			continue
		}
		if did {
			changed++
		}
	}
	if failed > 0 {
		// No marker: the next command tries again, and the files already
		// done are a no-op the second time.
		return []string{fmt.Sprintf("task-name rewrite: %d state files rewritten, %d could not be; it will try again, and readers accept either spelling meanwhile", changed, failed)}
	}
	if err := os.WriteFile(filepath.Join(root, taskNamesMarker), []byte("state files carry the task names from issue 434 step B2\n"), 0o600); err != nil {
		return []string{fmt.Sprintf("task-name rewrite finished but could not write its marker (%v); it will run again harmlessly", err)}
	}
	if changed == 0 {
		return nil
	}
	return []string{fmt.Sprintf("rewrote %d state files to the task names (issue 434, B2); archives, transcripts and backups keep their original bytes", changed)}
}

func taskNamesStateFiles(root string) []string {
	var out []string
	add := func(path string, d fs.DirEntry) {
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
			return
		}
		if strings.HasSuffix(path, ".json") || strings.HasSuffix(path, ".jsonl") {
			out = append(out, path)
		}
	}
	// Top level, and the desk's own files without its archives.
	for _, dir := range []string{root, filepath.Join(root, "desk"), filepath.Join(root, "desk", "daemon")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			add(filepath.Join(dir, e.Name()), e)
		}
	}
	for _, name := range taskNamesStateDirs {
		_ = filepath.WalkDir(filepath.Join(root, name), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil // a vanished file is not a failed rewrite
			}
			if d.IsDir() {
				if d.Type()&fs.ModeSymlink != 0 {
					return filepath.SkipDir
				}
				return nil
			}
			add(path, d)
			return nil
		})
	}
	return out
}

// rewriteTaskNamesFile rewrites one JSON or JSONL file in place when it
// carries an old name. A file that does not parse is left exactly as it is:
// corruption handling belongs to the code that owns the file, and a rename
// must not be the thing that decides a file was disposable.
func rewriteTaskNamesFile(path string) (bool, error) {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if !bytes.Contains(bytes.ToLower(b), []byte("bead")) {
		return false, nil
	}
	var out []byte
	if strings.HasSuffix(path, ".jsonl") {
		var lines [][]byte
		for _, line := range bytes.Split(b, []byte("\n")) {
			if len(bytes.TrimSpace(line)) == 0 {
				lines = append(lines, line)
				continue
			}
			if rewritten, ok := rewriteTaskNamesJSON(line); ok {
				lines = append(lines, rewritten)
			} else {
				lines = append(lines, line)
			}
		}
		out = bytes.Join(lines, []byte("\n"))
	} else {
		rewritten, ok := rewriteTaskNamesJSON(b)
		if !ok {
			return false, nil
		}
		out = rewritten
		if bytes.HasSuffix(b, []byte("\n")) {
			out = append(out, '\n')
		}
	}
	if bytes.Equal(out, b) {
		return false, nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".task-names-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(fi.Mode().Perm()); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	return true, os.Rename(tmpName, path)
}

// rewriteTaskNamesJSON is data with every renamed key under its new name
// alone (a new key already there wins, as it does for a reader) and the
// switched single-string values in the new spelling. Numbers keep their
// literal text. ok is false when data is not one JSON value.
func rewriteTaskNamesJSON(data []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || len(bytes.TrimSpace(data[dec.InputOffset():])) > 0 {
		return nil, false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(rewriteTaskNamesValue(v, "")) != nil {
		return nil, false
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), true
}

// taskNameValueKeys are the keys whose string value is one of the values B2
// switched, rather than something a person wrote. A summary that happens to
// say bead_closed is prose and stays prose.
var taskNameValueKeys = map[string]bool{
	"kind": true, "op": true, "reason": true, "source": true, "code": true,
	"floor": true, "state": true,
}

func rewriteTaskNamesValue(v any, key string) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if n := compatjson.NewKey(k); n != "" {
				if _, have := x[n]; have {
					continue // both names, from B1: the new one wins
				}
				k = n
			}
			out[k] = rewriteTaskNamesValue(val, k)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = rewriteTaskNamesValue(e, key)
		}
		return out
	case string:
		switch {
		case taskNameValueKeys[key]:
			return newWireValue(x)
		case key == "field" || key == "changed" || key == "fields" || key == "floors":
			if n := compatjson.NewKey(x); n != "" {
				return n
			}
			return newWireValue(x)
		}
		return x
	}
	return v
}
