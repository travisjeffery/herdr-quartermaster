package importer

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
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// BDBeadsReader reads tasks, ready task IDs, and memories from a legacy .beads
// directory using strictly read-only `bd --readonly` invocations.
type BDBeadsReader struct {
	BeadsDir string
	BDBin    string
}

// NewBDBeadsReader constructs a read-only bd CLI BeadsReader for beadsDir.
func NewBDBeadsReader(beadsDir string) *BDBeadsReader {
	return &BDBeadsReader{
		BeadsDir: strings.TrimSpace(beadsDir),
		BDBin:    "bd",
	}
}

func (r *BDBeadsReader) bin() string {
	if strings.TrimSpace(r.BDBin) != "" {
		return r.BDBin
	}
	return "bd"
}

func (r *BDBeadsReader) runBD(ctx context.Context, args ...string) ([]byte, error) {
	full := append([]string{"--readonly"}, args...)
	cmd := exec.CommandContext(ctx, r.bin(), full...)
	env := os.Environ()
	if r.BeadsDir != "" {
		filtered := make([]string, 0, len(env)+1)
		for _, kv := range env {
			if strings.HasPrefix(kv, "BEADS_DIR=") {
				continue
			}
			filtered = append(filtered, kv)
		}
		filtered = append(filtered, "BEADS_DIR="+r.BeadsDir)
		cmd.Env = filtered
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("bd %s: %w: %s", strings.Join(full, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// Fingerprint captures the observable integrity fingerprint of BeadsDir.
func (r *BDBeadsReader) Fingerprint(_ context.Context) (BeadsFingerprint, error) {
	return CaptureBeadsDirFingerprint(r.BeadsDir, "", "")
}

// Read loads all tasks (including closed), ready task IDs, and memories via
// `bd --readonly`.
func (r *BDBeadsReader) Read(ctx context.Context) (BeadsData, error) {
	listOut, err := r.runBD(ctx, "list", "--all", "--limit", "0", "--json")
	if err != nil {
		return BeadsData{}, err
	}
	tasks, err := decodeBDTaskList(listOut)
	if err != nil {
		return BeadsData{}, fmt.Errorf("decode bd list: %w", err)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })

	readyOut, err := r.runBD(ctx, "ready", "--limit", "0", "--json")
	if err != nil {
		return BeadsData{}, err
	}
	readyTasks, err := decodeBDTaskList(readyOut)
	if err != nil {
		return BeadsData{}, fmt.Errorf("decode bd ready: %w", err)
	}
	sortReadyTasks(readyTasks)
	readyIDs := make([]string, 0, len(readyTasks))
	for _, rt := range readyTasks {
		if rt.ID != "" {
			readyIDs = append(readyIDs, rt.ID)
		}
	}

	memOut, err := r.runBD(ctx, "memories", "--json")
	if err != nil {
		return BeadsData{}, err
	}
	memories, err := decodeBDMemories(memOut)
	if err != nil {
		return BeadsData{}, fmt.Errorf("decode bd memories: %w", err)
	}

	return BeadsData{
		BackendMode: "bd-cli",
		Tasks:       tasks,
		ReadyIDs:    readyIDs,
		Memories:    memories,
	}, nil
}

func decodeBDTaskList(raw []byte) ([]store.Task, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var list []store.Task
	if err := json.Unmarshal(trimmed, &list); err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrCorrupt, err)
	}
	for i := range list {
		if list[i].Parent == "" {
			for _, d := range list[i].Dependencies {
				if d.Type == store.DepParentChild && d.DependsOn != "" {
					list[i].Parent = d.DependsOn
					break
				}
			}
		}
	}
	return list, nil
}

func decodeBDMemories(raw []byte) ([]store.Memory, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var list []store.Memory
	if err := json.Unmarshal(trimmed, &list); err == nil {
		sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
		return list, nil
	}
	var kv map[string]string
	if err := json.Unmarshal(trimmed, &kv); err == nil {
		list = make([]store.Memory, 0, len(kv))
		for k, v := range kv {
			list = append(list, store.Memory{Key: k, Value: v})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
		return list, nil
	}
	return nil, fmt.Errorf("%w: unexpected bd memories JSON output", store.ErrCorrupt)
}

func sortReadyTasks(tasks []store.Task) {
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].Priority != tasks[j].Priority {
			return tasks[i].Priority < tasks[j].Priority
		}
		ti := tasks[i].CreatedAt.UTC().Truncate(time.Microsecond)
		tj := tasks[j].CreatedAt.UTC().Truncate(time.Microsecond)
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return tasks[i].ID < tasks[j].ID
	})
}

// ---------------------------------------------------------------------------
// Read-only legacy state-dir reader (all 30 operational domains; D9-safe)
// ---------------------------------------------------------------------------

var eventSegRE = regexp.MustCompile(`^seg-(\d{20})-(\d{20})\.jsonl$`)

// ReadStateDir loads all operational domains from a legacy state directory in
// strictly read-only mode. It never creates lock files or directories and never
// reads tap/secret or events/cursor.key.
func ReadStateDir(stateDir string) (StateData, error) {
	var data StateData
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return data, nil
	}
	if _, err := os.Stat(stateDir); errors.Is(err, fs.ErrNotExist) {
		return data, nil
	} else if err != nil {
		return StateData{}, fmt.Errorf("stat state dir %s: %w", stateDir, err)
	}

	readers := []func(string, *StateData) error{
		readEventsDir,
		readDelegationsDir,
		readJobsDir,
		readIdempotencyKeysDir,
		readReviewLoopsDir,
		readTickerAndVerifyFiles,
		readDistillFile,
		readFrictionFile,
		readInboxDirs,
		readDeskDirs,
		readOutboxDirs,
		readAutonomyFiles,
		readJournalFile,
		readCardsDir,
		readMessagesDir,
		readSignalsDir,
		readLeasesDir,
		readWatchesFile,
		readTimersDir,
		readSchedulesFile,
		readSnoozeFile,
		readSourceHealthFile,
		readPlansDir,
		readWorkflowsDir,
		readCouncilsDir,
		readTapUsedFile,
		readNotifyStatusFile,
		readDesktopJournalFile,
		readInboxRunnerFile,
		readDigestStateFile,
		readLayer2DecisionsDir,
	}
	for _, fn := range readers {
		if err := fn(stateDir, &data); err != nil {
			return StateData{}, err
		}
	}
	return data, nil
}

func readJSONFileIfExists(path string, dst any) (bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return false, nil
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return false, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, path, err)
	}
	return true, nil
}

func readJSONLines(path string, fn func(line []byte) error) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReaderSize(f, 64*1024)
	for {
		line, rerr := r.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			if err := fn(trimmed); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
		if rerr != nil {
			return fmt.Errorf("read %s: %w", path, rerr)
		}
	}
}

// 1. Events: events/seg-*.jsonl + events/log.jsonl + events/meta.json (NEVER events/cursor.key)
func readEventsDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "events")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}

	var meta store.EventLogMeta
	if ok, err := readJSONFileIfExists(filepath.Join(dir, "meta.json"), &meta); err != nil {
		return err
	} else if ok {
		dst.EventMeta = &meta
	}

	type segFile struct {
		startSeq int64
		endSeq   int64
		path     string
	}
	var segs []segFile
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if name == "cursor.key" || name == "lock" || name == "meta.json" || name == "log.jsonl" {
			continue
		}
		m := eventSegRE.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		lo, err1 := strconv.ParseInt(m[1], 10, 64)
		hi, err2 := strconv.ParseInt(m[2], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		segs = append(segs, segFile{startSeq: lo, endSeq: hi, path: filepath.Join(dir, name)})
	}
	sort.Slice(segs, func(i, j int) bool {
		if segs[i].startSeq != segs[j].startSeq {
			return segs[i].startSeq < segs[j].startSeq
		}
		return segs[i].endSeq < segs[j].endSeq
	})

	bySeq := map[int64]store.ProtocolEvent{}
	parseEventFile := func(p string) error {
		return readJSONLines(p, func(line []byte) error {
			var ev store.ProtocolEvent
			if err := json.Unmarshal(line, &ev); err != nil {
				return fmt.Errorf("%w: parse event line: %v", store.ErrCorrupt, err)
			}
			if ev.Seq <= 0 {
				return fmt.Errorf("%w: event missing positive seq", store.ErrCorrupt)
			}
			if _, dup := bySeq[ev.Seq]; dup {
				return fmt.Errorf("%w: duplicate event seq %d", store.ErrCorrupt, ev.Seq)
			}
			bySeq[ev.Seq] = ev
			return nil
		})
	}
	for _, s := range segs {
		if err := parseEventFile(s.path); err != nil {
			return err
		}
	}
	if err := parseEventFile(filepath.Join(dir, "log.jsonl")); err != nil {
		return err
	}
	if len(bySeq) > 0 {
		evs := make([]store.ProtocolEvent, 0, len(bySeq))
		for _, ev := range bySeq {
			evs = append(evs, ev)
		}
		sort.Slice(evs, func(i, j int) bool { return evs[i].Seq < evs[j].Seq })
		dst.Events = evs
	}
	return nil
}

// 2. Delegations: delegations/<id>/{spec.json,events.jsonl}
func readDelegationsDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "delegations")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if !ent.IsDir() || ent.Name() == "keys" || !store.DelegationIDRE.MatchString(ent.Name()) {
			continue
		}
		dDir := filepath.Join(dir, ent.Name())
		var spec store.DelegationSpec
		ok, err := readJSONFileIfExists(filepath.Join(dDir, "spec.json"), &spec)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if spec.ID == "" {
			spec.ID = ent.Name()
		}
		var evs []store.DelegationEvent
		if err := readJSONLines(filepath.Join(dDir, "events.jsonl"), func(line []byte) error {
			var ev store.DelegationEvent
			if err := json.Unmarshal(line, &ev); err != nil {
				return fmt.Errorf("%w: parse delegation event: %v", store.ErrCorrupt, err)
			}
			if !ev.At.IsZero() && (ev.State != "" || ev.Canceled || ev.Notified || ev.Amended || ev.Result != nil) {
				evs = append(evs, ev)
			}
			return nil
		}); err != nil {
			return err
		}
		dst.Delegations = append(dst.Delegations, LegacyDelegation{Spec: spec, Events: evs})
	}
	sort.Slice(dst.Delegations, func(i, j int) bool { return dst.Delegations[i].Spec.ID < dst.Delegations[j].Spec.ID })
	return nil
}

// 3. Jobs: jobs/<id>/{job.json,events.jsonl}, jobs/claims/*.json, jobs/holds/*.json
func readJobsDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "jobs")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		name := ent.Name()
		if name == "keys" || name == "claims" || name == "holds" || !store.JobIDRE.MatchString(name) {
			continue
		}
		jDir := filepath.Join(dir, name)
		var spec store.JobSpec
		ok, err := readJSONFileIfExists(filepath.Join(jDir, "job.json"), &spec)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if spec.ID == "" {
			spec.ID = name
		}
		var evs []store.JobEvent
		if err := readJSONLines(filepath.Join(jDir, "events.jsonl"), func(line []byte) error {
			var ev store.JobEvent
			if err := json.Unmarshal(line, &ev); err != nil {
				return fmt.Errorf("%w: parse job event: %v", store.ErrCorrupt, err)
			}
			if ev.Kind != "" {
				evs = append(evs, ev)
			}
			return nil
		}); err != nil {
			return err
		}
		dst.Jobs = append(dst.Jobs, LegacyJob{Spec: spec, Events: evs})
	}
	sort.Slice(dst.Jobs, func(i, j int) bool { return dst.Jobs[i].Spec.ID < dst.Jobs[j].Spec.ID })

	claimsDir := filepath.Join(dir, "claims")
	if cEntries, err := os.ReadDir(claimsDir); err == nil {
		for _, ent := range cEntries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
				continue
			}
			var rec store.JobClaim
			ok, err := readJSONFileIfExists(filepath.Join(claimsDir, ent.Name()), &rec)
			if err != nil {
				return err
			}
			if ok && rec.JobID != "" && rec.Bead != "" {
				dst.JobClaims = append(dst.JobClaims, rec)
			}
		}
		sort.Slice(dst.JobClaims, func(i, j int) bool {
			ki := store.SHA256Hex([]byte(dst.JobClaims[i].Kind + "|" + dst.JobClaims[i].Bead + "|" + dst.JobClaims[i].Hash))
			kj := store.SHA256Hex([]byte(dst.JobClaims[j].Kind + "|" + dst.JobClaims[j].Bead + "|" + dst.JobClaims[j].Hash))
			return ki < kj
		})
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read %s: %w", claimsDir, err)
	}

	holdsDir := filepath.Join(dir, "holds")
	if hEntries, err := os.ReadDir(holdsDir); err == nil {
		for _, ent := range hEntries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
				continue
			}
			var hold store.TaskHold
			ok, err := readJSONFileIfExists(filepath.Join(holdsDir, ent.Name()), &hold)
			if err != nil {
				return err
			}
			if ok && hold.Bead != "" {
				dst.TaskHolds = append(dst.TaskHolds, hold)
			}
		}
		sort.Slice(dst.TaskHolds, func(i, j int) bool { return dst.TaskHolds[i].Bead < dst.TaskHolds[j].Bead })
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read %s: %w", holdsDir, err)
	}
	return nil
}

const (
	t3KeyFamily       = "t3"
	t3TargetKeyFamily = "t3-target"
	t3OpRunSubmit     = "run.submit"
)

// 4. Operational idempotency keys: keys/<family>/<sha256>.json plus T3 HTTP
// idempotency keys (keys/t3/<hash>.json -> family "t3") and frozen target
// manifests (keys/t3/targets/<run_id>.json -> family "t3-target").
func readIdempotencyKeysDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "keys")
	families, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	seen := map[string]string{}
	addRec := func(rec store.IdempotencyKeyRecord, srcPath string) error {
		k := rec.Family + "\x00" + rec.Key
		if prev, dup := seen[k]; dup {
			return fmt.Errorf("%w: duplicate idempotency key %s/%s in %s and %s", store.ErrCorrupt, rec.Family, rec.Key, prev, srcPath)
		}
		seen[k] = srcPath
		dst.IdempotencyKeys = append(dst.IdempotencyKeys, rec)
		return nil
	}
	for _, fam := range families {
		name := fam.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		fDir := filepath.Join(dir, name)
		if name == t3KeyFamily {
			if fam.Type()&fs.ModeSymlink != 0 || !fam.IsDir() {
				return fmt.Errorf("%w: invalid keys/t3 entry %s", store.ErrCorrupt, fDir)
			}
			if err := readT3IdempotencyKeysDir(fDir, addRec); err != nil {
				return err
			}
			continue
		}
		if !fam.IsDir() {
			continue
		}
		if err := readOperationalIdemFamilyDir(fDir, name, addRec); err != nil {
			return err
		}
	}
	sort.Slice(dst.IdempotencyKeys, func(i, j int) bool {
		if dst.IdempotencyKeys[i].Family != dst.IdempotencyKeys[j].Family {
			return dst.IdempotencyKeys[i].Family < dst.IdempotencyKeys[j].Family
		}
		return dst.IdempotencyKeys[i].Key < dst.IdempotencyKeys[j].Key
	})
	return nil
}

func readOperationalIdemFamilyDir(fDir, family string, addRec func(store.IdempotencyKeyRecord, string) error) error {
	entries, err := os.ReadDir(fDir)
	if err != nil {
		return fmt.Errorf("read %s: %w", fDir, err)
	}
	for _, ent := range entries {
		if ent.IsDir() || strings.HasPrefix(ent.Name(), ".") || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		path := filepath.Join(fDir, ent.Name())
		var rec store.IdempotencyKeyRecord
		ok, err := readJSONFileIfExists(path, &rec)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if rec.Family != family || rec.Key == "" || (rec.State != store.IdempotencyKeyPending && rec.State != store.IdempotencyKeyDone) {
			return fmt.Errorf("%w: invalid idempotency key record %s", store.ErrCorrupt, path)
		}
		if err := addRec(rec, path); err != nil {
			return err
		}
	}
	return nil
}

func readT3IdempotencyKeysDir(t3Dir string, addRec func(store.IdempotencyKeyRecord, string) error) error {
	entries, err := os.ReadDir(t3Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", t3Dir, err)
	}
	for _, ent := range entries {
		name := ent.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		path := filepath.Join(t3Dir, name)
		if name == "targets" {
			if ent.Type()&fs.ModeSymlink != 0 || !ent.IsDir() {
				return fmt.Errorf("%w: invalid keys/t3/targets entry %s", store.ErrCorrupt, path)
			}
			if err := readT3TargetManifestsDir(path, addRec); err != nil {
				return err
			}
			continue
		}
		if ent.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		if !ent.Type().IsRegular() {
			return fmt.Errorf("%w: non-regular t3 idempotency key file %s", store.ErrCorrupt, path)
		}
		rec, err := readT3KeyRecordFile(path, strings.TrimSuffix(name, ".json"))
		if err != nil {
			return err
		}
		if err := addRec(rec, path); err != nil {
			return err
		}
	}
	return nil
}

func readT3KeyRecordFile(path, keyHash string) (store.IdempotencyKeyRecord, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return store.IdempotencyKeyRecord{}, fmt.Errorf("read %s: %w", path, err)
	}
	raw := bytes.TrimSpace(b)
	if len(raw) == 0 {
		return store.IdempotencyKeyRecord{}, fmt.Errorf("%w: empty t3 idempotency key record %s", store.ErrCorrupt, path)
	}
	var rec struct {
		V             int                              `json:"v"`
		Lineage       string                           `json:"lineage"`
		PrincipalID   string                           `json:"principal_id"`
		Family        string                           `json:"family"`
		Key           string                           `json:"key"`
		RequestDigest string                           `json:"request_digest"`
		Envelope      *waitauthority.AdmissionEnvelope `json:"envelope,omitempty"`
		RunID         string                           `json:"run_id,omitempty"`
		TargetKind    string                           `json:"target_kind,omitempty"`
		TargetID      string                           `json:"target_id,omitempty"`
		SlotID        string                           `json:"slot_id,omitempty"`
		CancelID      string                           `json:"cancel_id,omitempty"`
		Disposition   string                           `json:"disposition,omitempty"`
		AcceptedAt    time.Time                        `json:"accepted_at"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return store.IdempotencyKeyRecord{}, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, path, err)
	}
	if keyHash == "" ||
		rec.V != store.ProtocolVersion ||
		rec.Lineage == "" ||
		rec.PrincipalID == "" ||
		rec.Family == "" ||
		rec.Key == "" ||
		rec.RequestDigest == "" {
		return store.IdempotencyKeyRecord{}, fmt.Errorf("%w: invalid t3 idempotency key record %s", store.ErrCorrupt, path)
	}
	if rec.Family == t3OpRunSubmit && rec.Envelope == nil {
		return store.IdempotencyKeyRecord{}, fmt.Errorf("%w: t3 idempotency key record %s missing admission envelope", store.ErrCorrupt, path)
	}
	expectedHash := waitauthority.HashIdempotencyKey(rec.Lineage, rec.PrincipalID, rec.Family, rec.Key)
	if keyHash != expectedHash {
		return store.IdempotencyKeyRecord{}, fmt.Errorf("%w: t3 idempotency key record %s hash mismatch", store.ErrCorrupt, path)
	}
	return store.IdempotencyKeyRecord{
		V:             rec.V,
		Family:        t3KeyFamily,
		Key:           keyHash,
		RequestDigest: rec.RequestDigest,
		ID:            keyHash,
		State:         store.IdempotencyKeyDone,
		Result:        json.RawMessage(raw),
		CreatedAt:     rec.AcceptedAt,
	}, nil
}

func readT3TargetManifestsDir(targetsDir string, addRec func(store.IdempotencyKeyRecord, string) error) error {
	entries, err := os.ReadDir(targetsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", targetsDir, err)
	}
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(targetsDir, name)
		if !ent.Type().IsRegular() {
			return fmt.Errorf("%w: non-regular t3 target manifest file %s", store.ErrCorrupt, path)
		}
		rec, err := readT3TargetManifestFile(path, strings.TrimSuffix(name, ".json"))
		if err != nil {
			return err
		}
		if err := addRec(rec, path); err != nil {
			return err
		}
	}
	return nil
}

func readT3TargetManifestFile(path, runID string) (store.IdempotencyKeyRecord, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return store.IdempotencyKeyRecord{}, fmt.Errorf("read %s: %w", path, err)
	}
	raw := bytes.TrimSpace(b)
	if len(raw) == 0 {
		return store.IdempotencyKeyRecord{}, fmt.Errorf("%w: empty t3 target manifest %s", store.ErrCorrupt, path)
	}
	var rec struct {
		V                 int    `json:"v"`
		Lineage           string `json:"lineage"`
		RunID             string `json:"run_id"`
		Verb              string `json:"verb"`
		EffectKind        string `json:"effect_kind"`
		Bead              string `json:"bead"`
		BeadIncarnation   int    `json:"bead_incarnation"`
		SlotID            string `json:"slot_id,omitempty"`
		Target            string `json:"target"`
		Repo              string `json:"repo,omitempty"`
		PRNumber          int    `json:"pr,omitempty"`
		HeadSHA           string `json:"head_sha,omitempty"`
		MergeMethod       string `json:"method,omitempty"`
		BaseRef           string `json:"base_ref,omitempty"`
		CheckedPlanDigest string `json:"checked_plan_digest,omitempty"`
		Role              string `json:"role,omitempty"`
		WorkspaceMode     string `json:"workspace_mode,omitempty"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return store.IdempotencyKeyRecord{}, fmt.Errorf("%w: parse %s: %v", store.ErrCorrupt, path, err)
	}
	if !waitauthority.ValidateRunID(runID) ||
		rec.V != store.ProtocolVersion ||
		rec.Lineage == "" ||
		rec.RunID != runID ||
		rec.Verb == "" ||
		rec.EffectKind == "" ||
		rec.Target == "" {
		return store.IdempotencyKeyRecord{}, fmt.Errorf("%w: invalid t3 target manifest %s", store.ErrCorrupt, path)
	}
	return store.IdempotencyKeyRecord{
		V:             rec.V,
		Family:        t3TargetKeyFamily,
		Key:           rec.RunID,
		RequestDigest: store.SHA256Hex(raw),
		ID:            rec.RunID,
		State:         store.IdempotencyKeyDone,
		Result:        json.RawMessage(raw),
	}, nil
}

// 5. Review loops: review-loops/<taskID>.json
func readReviewLoopsDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "review-loops")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		var st store.ReviewLoopState
		ok, err := readJSONFileIfExists(filepath.Join(dir, ent.Name()), &st)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if st.Bead == "" {
			st.Bead = strings.TrimSuffix(ent.Name(), ".json")
		}
		if st.Version == 0 {
			st.Version = store.ReviewLoopSchemaVersion
		}
		dst.ReviewLoops = append(dst.ReviewLoops, st)
	}
	sort.Slice(dst.ReviewLoops, func(i, j int) bool { return dst.ReviewLoops[i].Bead < dst.ReviewLoops[j].Bead })
	return nil
}

// 6. Ticker state (state.json, ticker-heartbeat.json) + Verify state (verify-state.json or fallback from state.json)
func readTickerAndVerifyFiles(stateDir string, dst *StateData) error {
	var st store.TickerState
	hasState, err := readJSONFileIfExists(filepath.Join(stateDir, "state.json"), &st)
	if err != nil {
		return err
	}
	if hasState {
		dst.HasTicker = true
		if st.Threads == nil {
			st.Threads = map[string]store.TickerSnapshot{}
		}
		if st.PRs == nil {
			st.PRs = map[string]store.PRSnapshot{}
		}
	}

	var hb store.TickerHeartbeat
	hasHB, err := readJSONFileIfExists(filepath.Join(stateDir, "ticker-heartbeat.json"), &hb)
	if err != nil {
		return err
	}
	if hasHB && !hb.LastTick.IsZero() {
		dst.Heartbeat = &hb
	}

	var vs store.VerifyState
	hasVerifyFile, err := readJSONFileIfExists(filepath.Join(stateDir, "verify-state.json"), &vs)
	if err != nil {
		return err
	}
	if hasVerifyFile {
		dst.HasVerify = true
		if vs.Verified == nil {
			vs.Verified = map[string]store.VerifyMark{}
		}
		if vs.VerifyRepos == nil {
			vs.VerifyRepos = map[string]store.VerifyRepo{}
		}
		dst.Verify = vs
	} else if hasState && (len(st.Verified) > 0 || len(st.VerifyRepos) > 0) {
		dst.HasVerify = true
		dst.Verify = store.VerifyState{
			Verified:    st.Verified,
			VerifyRepos: st.VerifyRepos,
		}
		if dst.Verify.Verified == nil {
			dst.Verify.Verified = map[string]store.VerifyMark{}
		}
		if dst.Verify.VerifyRepos == nil {
			dst.Verify.VerifyRepos = map[string]store.VerifyRepo{}
		}
	}

	if hasState {
		st.Verified = nil
		st.VerifyRepos = nil
		dst.Ticker = st
	}
	return nil
}

// 7. Distill proposals: distill/proposals.json
func readDistillFile(stateDir string, dst *StateData) error {
	var st store.DistillState
	ok, err := readJSONFileIfExists(filepath.Join(stateDir, "distill", "proposals.json"), &st)
	if err != nil {
		return err
	}
	if ok {
		if st.Version == 0 {
			st.Version = store.DistillSchemaVersion
		}
		if st.Proposals == nil {
			st.Proposals = []store.DistillProposal{}
		}
		store.SortDistillProposals(st.Proposals)
		dst.Distill = st
		dst.HasDistill = true
	}
	return nil
}

// 8. Friction reports: friction.jsonl
func readFrictionFile(stateDir string, dst *StateData) error {
	return readJSONLines(filepath.Join(stateDir, "friction.jsonl"), func(line []byte) error {
		var rec store.FrictionRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return fmt.Errorf("%w: parse friction record: %v", store.ErrCorrupt, err)
		}
		if rec.Summary == "" {
			return nil
		}
		if rec.Version == 0 {
			rec.Version = store.FrictionSchemaVersion
		}
		dst.Friction = append(dst.Friction, rec)
		return nil
	})
}

// 9. Inbox items: inbox/*.json (active) + inbox/done/*.json (archived)
func readInboxDirs(stateDir string, dst *StateData) error {
	loadDir := func(dir string, archived bool) error {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", dir, err)
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
				continue
			}
			p := filepath.Join(dir, ent.Name())
			var ev store.InboxEvent
			ok, err := readJSONFileIfExists(p, &ev)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			item := LegacyInboxItem{
				Item:     store.InboxItem{InboxEvent: ev, ID: ent.Name()},
				Archived: archived,
			}
			if archived {
				if fi, serr := ent.Info(); serr == nil {
					t := fi.ModTime().UTC().Truncate(time.Microsecond)
					item.ArchivedAt = &t
				}
			}
			dst.Inbox = append(dst.Inbox, item)
		}
		return nil
	}
	if err := loadDir(filepath.Join(stateDir, "inbox"), false); err != nil {
		return err
	}
	if err := loadDir(filepath.Join(stateDir, "inbox", "done"), true); err != nil {
		return err
	}
	sort.Slice(dst.Inbox, func(i, j int) bool { return dst.Inbox[i].Item.ID < dst.Inbox[j].Item.ID })
	return nil
}

// 10. Desk events (desk/events/*.json, desk/events/done/*.json), escalations, cursor
func readDeskDirs(stateDir string, dst *StateData) error {
	loadDir := func(dir string, archived bool) error {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", dir, err)
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
				continue
			}
			p := filepath.Join(dir, ent.Name())
			var ev store.DeskEvent
			ok, err := readJSONFileIfExists(p, &ev)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			item := LegacyDeskEvent{
				Item:     store.DeskEventItem{DeskEvent: ev, ID: ent.Name()},
				Archived: archived,
			}
			if archived {
				if fi, serr := ent.Info(); serr == nil {
					t := fi.ModTime().UTC().Truncate(time.Microsecond)
					item.ArchivedAt = &t
				}
			}
			dst.DeskEvents = append(dst.DeskEvents, item)
		}
		return nil
	}
	if err := loadDir(filepath.Join(stateDir, "desk", "events"), false); err != nil {
		return err
	}
	if err := loadDir(filepath.Join(stateDir, "desk", "events", "done"), true); err != nil {
		return err
	}
	sort.Slice(dst.DeskEvents, func(i, j int) bool { return dst.DeskEvents[i].Item.ID < dst.DeskEvents[j].Item.ID })

	var esc store.DeskEscalations
	if ok, err := readJSONFileIfExists(filepath.Join(stateDir, "desk", "escalations.json"), &esc); err != nil {
		return err
	} else if ok {
		if esc.Version == 0 {
			esc.Version = 1
		}
		if esc.Seen == nil {
			esc.Seen = map[string]time.Time{}
		}
		if esc.Routed == nil {
			esc.Routed = map[string]string{}
		}
		dst.DeskEscalations = &esc
	}

	var cur store.DeskCursor
	if ok, err := readJSONFileIfExists(filepath.Join(stateDir, "desk", "cursor.json"), &cur); err != nil {
		return err
	} else if ok {
		if cur.Version == 0 {
			cur.Version = 1
		}
		dst.DeskCursor = &cur
	}
	return nil
}

// 11. Outbox pending files (outbox/*.{md,autonomy}, outbox/<host>/*.{md,autonomy}) + outbox-ledger.json
func readOutboxDirs(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "outbox")
	if entries, err := os.ReadDir(dir); err == nil {
		readHostDir := func(hDir, host string) error {
			files, err := os.ReadDir(hDir)
			if err != nil {
				return fmt.Errorf("read %s: %w", hDir, err)
			}
			for _, f := range files {
				if f.IsDir() || strings.HasPrefix(f.Name(), ".") {
					continue
				}
				var agent, kind string
				switch {
				case strings.HasSuffix(f.Name(), ".md"):
					agent = strings.TrimSuffix(f.Name(), ".md")
					kind = "brief"
				case strings.HasSuffix(f.Name(), ".autonomy"):
					agent = strings.TrimSuffix(f.Name(), ".autonomy")
					kind = "autonomy"
				default:
					continue
				}
				if agent == "" {
					continue
				}
				body, err := os.ReadFile(filepath.Join(hDir, f.Name()))
				if err != nil {
					return fmt.Errorf("read %s: %w", filepath.Join(hDir, f.Name()), err)
				}
				dst.OutboxMessages = append(dst.OutboxMessages, store.OutboxMessage{
					Host:  host,
					Agent: agent,
					Kind:  kind,
					Body:  string(body),
				})
			}
			return nil
		}
		if err := readHostDir(dir, "local"); err != nil {
			return err
		}
		for _, ent := range entries {
			if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
				continue
			}
			if err := readHostDir(filepath.Join(dir, ent.Name()), ent.Name()); err != nil {
				return err
			}
		}
		sort.Slice(dst.OutboxMessages, func(i, j int) bool {
			if dst.OutboxMessages[i].Host != dst.OutboxMessages[j].Host {
				return dst.OutboxMessages[i].Host < dst.OutboxMessages[j].Host
			}
			if dst.OutboxMessages[i].Agent != dst.OutboxMessages[j].Agent {
				return dst.OutboxMessages[i].Agent < dst.OutboxMessages[j].Agent
			}
			return dst.OutboxMessages[i].Kind < dst.OutboxMessages[j].Kind
		})
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read %s: %w", dir, err)
	}

	var ledger store.OutboxLedger
	if ok, err := readJSONFileIfExists(filepath.Join(stateDir, "outbox-ledger.json"), &ledger); err != nil {
		return err
	} else if ok {
		if ledger.Version == 0 {
			ledger.Version = 1
		}
		if ledger.Channels == nil {
			ledger.Channels = map[string]store.OutboxSurfaceState{}
		}
		dst.OutboxLedger = &ledger
	}
	return nil
}

// 12. Autonomy: autonomy.json + autonomy-off marker
func readAutonomyFiles(stateDir string, dst *StateData) error {
	var st store.AutonomyState
	if ok, err := readJSONFileIfExists(filepath.Join(stateDir, "autonomy.json"), &st); err != nil {
		return err
	} else if ok {
		dst.Autonomy = &st
	}
	if fi, err := os.Stat(filepath.Join(stateDir, "autonomy-off")); err == nil {
		dst.AutonomyStopped = true
		t := fi.ModTime().UTC().Truncate(time.Microsecond)
		dst.AutonomyStopAt = &t
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat autonomy-off: %w", err)
	}
	return nil
}

// 13. Journal: journal.jsonl
func readJournalFile(stateDir string, dst *StateData) error {
	return readJSONLines(filepath.Join(stateDir, "journal.jsonl"), func(line []byte) error {
		var rec store.JournalRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return fmt.Errorf("%w: parse journal line: %v", store.ErrCorrupt, err)
		}
		if !rec.At.IsZero() {
			dst.Journal = append(dst.Journal, rec)
		}
		return nil
	})
}

// 14. Question cards & task milestones: cards/<taskID>/{question.json,milestones.jsonl}
func readCardsDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "cards")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if !ent.IsDir() || !store.ValidTaskID(ent.Name()) {
			continue
		}
		cDir := filepath.Join(dir, ent.Name())
		var card store.QuestionCard
		if ok, err := readJSONFileIfExists(filepath.Join(cDir, "question.json"), &card); err != nil {
			return err
		} else if ok {
			if card.Version != 1 {
				return fmt.Errorf("%w: unsupported question card version %d for %s", store.ErrCorrupt, card.Version, ent.Name())
			}
			if card.Bead == "" {
				card.Bead = ent.Name()
			}
			dst.QuestionCards = append(dst.QuestionCards, card)
		}
		if err := readJSONLines(filepath.Join(cDir, "milestones.jsonl"), func(line []byte) error {
			var m store.MilestoneRecord
			if err := json.Unmarshal(line, &m); err != nil {
				return fmt.Errorf("%w: parse milestone: %v", store.ErrCorrupt, err)
			}
			if m.Phase != "" {
				if m.Bead == "" {
					m.Bead = ent.Name()
				}
				if m.Version == 0 {
					m.Version = 1
				}
				dst.Milestones = append(dst.Milestones, m)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	sort.Slice(dst.QuestionCards, func(i, j int) bool { return dst.QuestionCards[i].Bead < dst.QuestionCards[j].Bead })
	return nil
}

// 15. Worker messages: messages/<id>/{message.json,events.jsonl}
func readMessagesDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "messages")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		mDir := filepath.Join(dir, ent.Name())
		var msg store.WorkerMessage
		ok, err := readJSONFileIfExists(filepath.Join(mDir, "message.json"), &msg)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if msg.ID == "" {
			msg.ID = ent.Name()
		}
		if msg.V == 0 {
			msg.V = store.ProtocolVersion
		}
		var evs []store.WorkerMessageEvent
		if err := readJSONLines(filepath.Join(mDir, "events.jsonl"), func(line []byte) error {
			var ev store.WorkerMessageEvent
			if err := json.Unmarshal(line, &ev); err != nil {
				return fmt.Errorf("%w: parse message event: %v", store.ErrCorrupt, err)
			}
			if ev.State != "" {
				evs = append(evs, ev)
			}
			return nil
		}); err != nil {
			return err
		}
		dst.Messages = append(dst.Messages, LegacyWorkerMessage{Message: msg, Events: evs})
	}
	sort.Slice(dst.Messages, func(i, j int) bool { return dst.Messages[i].Message.ID < dst.Messages[j].Message.ID })
	return nil
}

// 16. Signals: signals/<taskID>/<name>.jsonl
func readSignalsDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "signals")
	taskDirs, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, td := range taskDirs {
		if !td.IsDir() || !store.ValidTaskID(td.Name()) {
			continue
		}
		tDir := filepath.Join(dir, td.Name())
		files, err := os.ReadDir(tDir)
		if err != nil {
			return fmt.Errorf("read %s: %w", tDir, err)
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}
			sigName := strings.TrimSuffix(f.Name(), ".jsonl")
			if err := readJSONLines(filepath.Join(tDir, f.Name()), func(line []byte) error {
				var sig store.SignalRecord
				if err := json.Unmarshal(line, &sig); err != nil {
					return fmt.Errorf("%w: parse signal: %v", store.ErrCorrupt, err)
				}
				if sig.Bead == "" {
					sig.Bead = td.Name()
				}
				if sig.Name == "" {
					sig.Name = sigName
				}
				if sig.Seq <= 0 {
					return fmt.Errorf("%w: signal missing positive seq", store.ErrCorrupt)
				}
				dst.Signals = append(dst.Signals, sig)
				return nil
			}); err != nil {
				return err
			}
		}
	}
	sort.Slice(dst.Signals, func(i, j int) bool {
		if dst.Signals[i].Bead != dst.Signals[j].Bead {
			return dst.Signals[i].Bead < dst.Signals[j].Bead
		}
		if dst.Signals[i].Name != dst.Signals[j].Name {
			return dst.Signals[i].Name < dst.Signals[j].Name
		}
		return dst.Signals[i].Seq < dst.Signals[j].Seq
	})
	return nil
}

// 17. Resource leases: leases/<sha256(resource)>/{lease.json,fence,events.jsonl}
func readLeasesDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "leases")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		lDir := filepath.Join(dir, ent.Name())
		var (
			lease   *store.ResourceLease
			fencing int64
			evs     []store.ResourceLeaseEvent
			resName string
		)
		var l store.ResourceLease
		if ok, err := readJSONFileIfExists(filepath.Join(lDir, "lease.json"), &l); err != nil {
			return err
		} else if ok {
			lease = &l
			resName = l.Resource
			fencing = l.Fencing
		}
		if fb, err := os.ReadFile(filepath.Join(lDir, "fence")); err == nil {
			v, perr := strconv.ParseInt(strings.TrimSpace(string(fb)), 10, 64)
			if perr != nil || v < 0 {
				return fmt.Errorf("%w: invalid lease fence in %s", store.ErrCorrupt, lDir)
			}
			if v > fencing {
				fencing = v
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("read lease fence %s: %w", lDir, err)
		}
		if err := readJSONLines(filepath.Join(lDir, "events.jsonl"), func(line []byte) error {
			var ev store.ResourceLeaseEvent
			if err := json.Unmarshal(line, &ev); err != nil {
				return fmt.Errorf("%w: parse lease event: %v", store.ErrCorrupt, err)
			}
			if ev.Event != "" {
				if resName == "" && ev.Resource != "" {
					resName = ev.Resource
				}
				evs = append(evs, ev)
			}
			return nil
		}); err != nil {
			return err
		}
		if resName == "" {
			continue
		}
		dst.Leases = append(dst.Leases, LegacyLease{
			Resource: resName,
			Lease:    lease,
			Fencing:  fencing,
			Events:   evs,
		})
	}
	sort.Slice(dst.Leases, func(i, j int) bool { return dst.Leases[i].Resource < dst.Leases[j].Resource })
	return nil
}

// 18. Watches: watches/watches.json
func readWatchesFile(stateDir string, dst *StateData) error {
	var wf struct {
		Watches []store.Watch `json:"watches"`
	}
	ok, err := readJSONFileIfExists(filepath.Join(stateDir, "watches", "watches.json"), &wf)
	if err != nil {
		return err
	}
	if ok {
		dst.HasWatches = true
		dst.Watches = wf.Watches
		sort.Slice(dst.Watches, func(i, j int) bool { return dst.Watches[i].ID < dst.Watches[j].ID })
	}
	return nil
}

// 19. Timers: timers/<id>.json
func readTimersDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "timers")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		var tm store.Timer
		ok, err := readJSONFileIfExists(filepath.Join(dir, ent.Name()), &tm)
		if err != nil {
			return err
		}
		if ok && tm.ID != "" {
			dst.Timers = append(dst.Timers, tm)
		}
	}
	sort.Slice(dst.Timers, func(i, j int) bool { return dst.Timers[i].ID < dst.Timers[j].ID })
	return nil
}

// 20. Schedules: schedules.json
func readSchedulesFile(stateDir string, dst *StateData) error {
	var st store.ScheduleState
	ok, err := readJSONFileIfExists(filepath.Join(stateDir, "schedules.json"), &st)
	if err != nil {
		return err
	}
	if ok {
		if st.Version == 0 {
			st.Version = 1
		}
		if st.Schedules == nil {
			st.Schedules = map[string]store.ScheduleStateEntry{}
		}
		dst.Schedules = &st
	}
	return nil
}

// 21. Snoozes: snooze.json
func readSnoozeFile(stateDir string, dst *StateData) error {
	var st store.SnoozeState
	ok, err := readJSONFileIfExists(filepath.Join(stateDir, "snooze.json"), &st)
	if err != nil {
		return err
	}
	if ok {
		if st.Version == 0 {
			st.Version = 1
		}
		if st.Beads == nil {
			st.Beads = map[string]store.SnoozeEntry{}
		}
		dst.Snoozes = &st
	}
	return nil
}

// 22. Source health: source-health.json
func readSourceHealthFile(stateDir string, dst *StateData) error {
	var st store.SourceHealthState
	ok, err := readJSONFileIfExists(filepath.Join(stateDir, "source-health.json"), &st)
	if err != nil {
		return err
	}
	if ok {
		if st.Version == 0 {
			st.Version = 1
		}
		if st.Sources == nil {
			st.Sources = map[string]store.SourceHealth{}
		}
		dst.SourceHealth = &st
	}
	return nil
}

// 23. Execution plans: plans/<digest>/{plan.json,events.jsonl}
func readPlansDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "plans")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		pDir := filepath.Join(dir, ent.Name())
		var p store.ExecutionPlan
		ok, err := readJSONFileIfExists(filepath.Join(pDir, "plan.json"), &p)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		d, err := p.Digest()
		if err != nil || d != ent.Name() {
			return fmt.Errorf("%w: plan %s digest mismatch", store.ErrCorrupt, ent.Name())
		}
		var evs []store.PlanEvent
		if err := readJSONLines(filepath.Join(pDir, "events.jsonl"), func(line []byte) error {
			var ev store.PlanEvent
			if err := json.Unmarshal(line, &ev); err != nil {
				return fmt.Errorf("%w: parse plan event: %v", store.ErrCorrupt, err)
			}
			if ev.Kind != "" {
				evs = append(evs, ev)
			}
			return nil
		}); err != nil {
			return err
		}
		dst.Plans = append(dst.Plans, LegacyPlan{Digest: ent.Name(), Plan: p, Events: evs})
	}
	sort.Slice(dst.Plans, func(i, j int) bool { return dst.Plans[i].Digest < dst.Plans[j].Digest })
	return nil
}

// 24. Workflows: workflows/<id>/{spec.json,events.jsonl}
func readWorkflowsDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "workflows")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if !ent.IsDir() || !store.ValidTaskID(ent.Name()) {
			continue
		}
		wDir := filepath.Join(dir, ent.Name())
		var spec store.WorkflowSpec
		ok, err := readJSONFileIfExists(filepath.Join(wDir, "spec.json"), &spec)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if spec.ID != ent.Name() {
			return fmt.Errorf("%w: workflow %s id mismatch (%s)", store.ErrCorrupt, ent.Name(), spec.ID)
		}
		var evs []store.WorkflowEvent
		if err := readJSONLines(filepath.Join(wDir, "events.jsonl"), func(line []byte) error {
			var ev store.WorkflowEvent
			if err := json.Unmarshal(line, &ev); err != nil {
				return fmt.Errorf("%w: parse workflow event: %v", store.ErrCorrupt, err)
			}
			if ev.Kind != "" {
				evs = append(evs, ev)
			}
			return nil
		}); err != nil {
			return err
		}
		dst.Workflows = append(dst.Workflows, LegacyWorkflow{Spec: spec, Events: evs})
	}
	sort.Slice(dst.Workflows, func(i, j int) bool { return dst.Workflows[i].Spec.ID < dst.Workflows[j].Spec.ID })
	return nil
}

// 25. Councils: councils/<taskID>/state.json
func readCouncilsDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "councils")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if !ent.IsDir() || !store.ValidTaskID(ent.Name()) {
			continue
		}
		var st store.CouncilState
		ok, err := readJSONFileIfExists(filepath.Join(dir, ent.Name(), "state.json"), &st)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if st.Bead == "" {
			st.Bead = ent.Name()
		}
		if st.Version == 0 {
			st.Version = 1
		}
		dst.Councils = append(dst.Councils, st)
	}
	sort.Slice(dst.Councils, func(i, j int) bool { return dst.Councils[i].Bead < dst.Councils[j].Bead })
	return nil
}

// 26. Tap used nonces: tap/used.json (D9: NEVER reads tap/secret)
func readTapUsedFile(stateDir string, dst *StateData) error {
	var used map[string]int64
	ok, err := readJSONFileIfExists(filepath.Join(stateDir, "tap", "used.json"), &used)
	if err != nil {
		return err
	}
	if ok && len(used) > 0 {
		dst.TapUsedNonces = used
	}
	return nil
}

// 27. Notify deliveries: notify/status.json
func readNotifyStatusFile(stateDir string, dst *StateData) error {
	var st store.NotifyStatusFile
	ok, err := readJSONFileIfExists(filepath.Join(stateDir, "notify", "status.json"), &st)
	if err != nil {
		return err
	}
	if ok {
		if st.Version != 1 {
			return fmt.Errorf("%w: unsupported notify status version %d", store.ErrCorrupt, st.Version)
		}
		if st.Sinks == nil {
			st.Sinks = map[string]store.NotifySinkState{}
		}
		if st.Episodes == nil {
			st.Episodes = map[string]store.NotifyEpisode{}
		}
		dst.NotifyStatus = &st
	}
	return nil
}

// 28. Desktop notifications: desktop/notifications.json
func readDesktopJournalFile(stateDir string, dst *StateData) error {
	var j store.DesktopJournal
	ok, err := readJSONFileIfExists(filepath.Join(stateDir, "desktop", "notifications.json"), &j)
	if err != nil {
		return err
	}
	if ok {
		if j.Version != 1 || j.Items == nil {
			return fmt.Errorf("%w: invalid desktop notification journal", store.ErrCorrupt)
		}
		dst.DesktopJournal = &j
	}
	return nil
}

// 29. Inbox runner state: inbox-runner.json
func readInboxRunnerFile(stateDir string, dst *StateData) error {
	var st store.InboxRunnerState
	ok, err := readJSONFileIfExists(filepath.Join(stateDir, "inbox-runner.json"), &st)
	if err != nil {
		return err
	}
	if ok {
		if st.Version == 0 {
			st.Version = 1
		}
		if st.Attempts == nil {
			st.Attempts = map[string]store.InboxRunnerAttempt{}
		}
		dst.InboxRunner = &st
	}
	return nil
}

// 30. Digest state: digest-state.json
func readDigestStateFile(stateDir string, dst *StateData) error {
	var st store.DigestState
	ok, err := readJSONFileIfExists(filepath.Join(stateDir, "digest-state.json"), &st)
	if err != nil {
		return err
	}
	if ok {
		dst.DigestState = &st
	}
	return nil
}

// 31. Layer-2 decisions: coordinator/exec/decisions/<hash>.json
func readLayer2DecisionsDir(stateDir string, dst *StateData) error {
	dir := filepath.Join(stateDir, "coordinator", "exec", "decisions")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		var d store.Layer2Decision
		ok, err := readJSONFileIfExists(filepath.Join(dir, ent.Name()), &d)
		if err != nil {
			return err
		}
		if ok && d.Hash != "" {
			dst.Layer2Decisions = append(dst.Layer2Decisions, d)
		}
	}
	sort.Slice(dst.Layer2Decisions, func(i, j int) bool {
		if !dst.Layer2Decisions[i].RaisedAt.Equal(dst.Layer2Decisions[j].RaisedAt) {
			return dst.Layer2Decisions[i].RaisedAt.Before(dst.Layer2Decisions[j].RaisedAt)
		}
		return dst.Layer2Decisions[i].Hash < dst.Layer2Decisions[j].Hash
	})
	return nil
}
