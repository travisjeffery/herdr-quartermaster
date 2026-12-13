package waitcutover

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

const (
	generic403WireSHA256 = "92a8e0f1d7d9bc6854a3335c066b5d980ffe19d13d2e441ccb27b7fc64f049ef"
	g8cBlock2WireSHA256  = "7c56690088df9e3a6a0ece9616fcb78e7a5bc11fb9bda3077bfc3aacbf4f2b7c"
	g8dBlock2WireSHA256  = "43ea632807da95719a1674225ffccc782c549bd4fe15630d088e68840f17a53f"

	qualInstallID = "inst-auth-0000000000000001"
	qualBeadID    = "work-0142"
	qualHeadSHA   = "4f5e6d7c8b9a0123456789abcdef0123456789ab"
)

var (
	qualTempRootMu sync.Mutex
	qualTempRoot   string

	rootBridgeOnce sync.Once
	rootBridgeBin  string
	rootBridgeErr  error

	qmBinOnce sync.Once
	qmBinPath string
	qmBinErr  error
)

func TestMain(m *testing.M) {
	stopPG, err := qualPGStartIfEnabled()
	if err != nil {
		fmt.Fprintf(os.Stderr, "waitcutover: start postgres authority backend: %v\n", err)
		os.Exit(2)
	}
	code := m.Run()
	stopPG()
	qualTempRootMu.Lock()
	dir := qualTempRoot
	qualTempRootMu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	os.Exit(code)
}

func sharedQualTempDir(t *testing.T) string {
	t.Helper()
	qualTempRootMu.Lock()
	defer qualTempRootMu.Unlock()
	if qualTempRoot == "" {
		d, err := os.MkdirTemp("", "qm-waitcutover-*")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		qualTempRoot = d
	}
	return qualTempRoot
}

func isWaitcutoverRepoRoot(dir string) bool {
	if dir == "" {
		return false
	}
	for _, rel := range []string{
		"go.mod",
		filepath.Join("testdata", "wait-transition", "manifest.json"),
		filepath.Join("tests", "waitcutover", "rootbridge_test.go.src"),
	} {
		fi, err := os.Stat(filepath.Join(dir, rel))
		if err != nil || fi.IsDir() {
			return false
		}
	}
	return true
}

func walkUpToRepoRoot(start string) string {
	if start == "" {
		return ""
	}
	dir := filepath.Clean(start)
	if !filepath.IsAbs(dir) {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return ""
		}
		dir = abs
	}
	for {
		if isWaitcutoverRepoRoot(dir) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func repoRootFromExecutable(exePath string) string {
	if exePath == "" {
		return ""
	}
	if root := walkUpToRepoRoot(filepath.Dir(exePath)); root != "" {
		return root
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil && resolved != exePath {
		return walkUpToRepoRoot(filepath.Dir(resolved))
	}
	return ""
}

func resolveRepoRoot(envRoot, callerFile, wd, exePath string) (string, error) {
	if strings.TrimSpace(envRoot) != "" {
		cand := filepath.Clean(envRoot)
		if abs, err := filepath.Abs(cand); err == nil {
			cand = abs
		}
		if isWaitcutoverRepoRoot(cand) {
			return cand, nil
		}
		return "", fmt.Errorf("WAITCUTOVER_REPO_ROOT=%q is not a valid repo root (missing go.mod or testdata/wait-transition/manifest.json)", envRoot)
	}

	var tried []string
	// 1. Test source path recorded at compile time (hermetic even when a
	//    compiled test binary is invoked outside the checkout, e.g. from /tmp).
	if callerFile != "" && filepath.IsAbs(callerFile) {
		callerDir := filepath.Dir(callerFile)
		if root := walkUpToRepoRoot(callerDir); root != "" {
			return root, nil
		}
		tried = append(tried, "source="+callerDir)
	} else if callerFile != "" {
		tried = append(tried, "source(non-abs)="+callerFile)
	}

	// 2. Working directory and ancestors (handles -trimpath runs from
	//    tests/waitcutover, the repo root, or any nested directory).
	if wd != "" {
		if root := walkUpToRepoRoot(wd); root != "" {
			return root, nil
		}
		tried = append(tried, "cwd="+wd)
	}

	// 3. Test executable path and ancestors (handles a -trimpath binary kept
	//    inside the checkout and run from another working directory).
	if exePath != "" {
		if root := repoRootFromExecutable(exePath); root != "" {
			return root, nil
		}
		tried = append(tried, "exe="+filepath.Dir(exePath))
	}

	return "", fmt.Errorf("could not locate repo root (go.mod + testdata/wait-transition/manifest.json) from %s; set WAITCUTOVER_REPO_ROOT", strings.Join(tried, ", "))
}

func repoRoot(t *testing.T) string {
	t.Helper()
	callerFile := ""
	if _, file, _, ok := runtime.Caller(0); ok {
		callerFile = file
	}
	wd := ""
	if dir, err := os.Getwd(); err == nil {
		wd = dir
	}
	exePath := ""
	if exe, err := os.Executable(); err == nil {
		exePath = exe
	}
	root, err := resolveRepoRoot(os.Getenv("WAITCUTOVER_REPO_ROOT"), callerFile, wd, exePath)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return root
}

func sortedEnvPairs(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

func setEnvVar(env []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			if !replaced {
				out = append(out, prefix+val)
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, prefix+val)
	}
	return out
}

// qualIsolatedEnv builds a hermetic subprocess environment for compiled
// quartermaster CLI binaries and root-bridge test binaries so they never read
// or depend on ambient host HOME, XDG config/state, Quartermaster config/state,
// Beads, Herdr, or PG environment variables. It provisions a temporary
// QUARTERMASTER_CONFIG_DIR containing a minimal synthetic config.toml pointing
// repo at a test-owned scratch directory.
func qualIsolatedEnv(t *testing.T, stateDir string, extra ...string) []string {
	t.Helper()
	scratch := t.TempDir()
	homeDir := filepath.Join(scratch, "home")
	cfgDir := filepath.Join(scratch, "config")
	repoDir := filepath.Join(scratch, "repo")
	xdgConfig := filepath.Join(scratch, "xdg-config")
	xdgState := filepath.Join(scratch, "xdg-state")
	xdgData := filepath.Join(scratch, "xdg-data")
	xdgCache := filepath.Join(scratch, "xdg-cache")
	for _, d := range []string{homeDir, cfgDir, repoDir, xdgConfig, xdgState, xdgData, xdgCache} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}
	cfgTOML := fmt.Sprintf("repo = %q\n", repoDir)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgTOML), 0o600); err != nil {
		t.Fatalf("write synthetic config.toml: %v", err)
	}
	if stateDir == "" {
		stateDir = filepath.Join(scratch, "state")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", stateDir, err)
		}
	}

	dropPrefixes := []string{
		"QUARTERMASTER_",
		"FLATCIRCLE_",
		"KELPIE_",
		"SHEPHERD_",
		"BEADS_",
		"HERDR_",
		"PG",
	}
	dropKeys := map[string]bool{
		"HOME":            true,
		"XDG_CONFIG_HOME": true,
		"XDG_STATE_HOME":  true,
		"XDG_DATA_HOME":   true,
		"XDG_CACHE_HOME":  true,
	}

	env := make([]string, 0, len(os.Environ())+len(extra)+8)
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || dropKeys[k] {
			continue
		}
		drop := false
		for _, p := range dropPrefixes {
			if strings.HasPrefix(k, p) {
				drop = true
				break
			}
		}
		if drop {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+homeDir,
		"XDG_CONFIG_HOME="+xdgConfig,
		"XDG_STATE_HOME="+xdgState,
		"XDG_DATA_HOME="+xdgData,
		"XDG_CACHE_HOME="+xdgCache,
		"QUARTERMASTER_CONFIG_DIR="+cfgDir,
		"QUARTERMASTER_STATE_DIR="+stateDir,
	)
	for _, kv := range extra {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env = setEnvVar(env, k, v)
		}
	}
	return env
}

func testdataRoot(t *testing.T) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "testdata", "wait-transition")
}

func loadFixtureBytes(t *testing.T, relPath string) []byte {
	t.Helper()
	full := filepath.Join(testdataRoot(t), filepath.FromSlash(relPath))
	raw, err := os.ReadFile(full)
	if err != nil {
		t.Fatalf("read fixture %s: %v", relPath, err)
	}
	return raw
}

func mustParseTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := waitauthority.ParseRFC3339UTC(s)
	if err != nil {
		t.Fatalf("ParseRFC3339UTC(%q): %v", s, err)
	}
	return ts
}

func fmtRFC3339(ts time.Time) string {
	return ts.UTC().Format(time.RFC3339)
}

func strPtr(s string) *string { return &s }

func wireSHA256Hex(t *testing.T, v any) (string, []byte) {
	t.Helper()
	b, err := waitauthority.MarshalWirePretty(v)
	if err != nil {
		t.Fatalf("MarshalWirePretty: %v", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), b
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func signEd25519(priv ed25519.PrivateKey, msg []byte) []byte {
	return ed25519.Sign(priv, msg)
}

func errorDetailsMap(t *testing.T, perr *waitauthority.ProtocolError) map[string]any {
	t.Helper()
	if perr == nil {
		t.Fatalf("expected non-nil ProtocolError")
	}
	raw, err := waitauthority.MarshalWirePretty(perr.Envelope())
	if err != nil {
		t.Fatalf("MarshalWirePretty: %v", err)
	}
	var env struct {
		Error struct {
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("json.Unmarshal error envelope: %v", err)
	}
	return env.Error.Details
}

func assertGenericSanitized403(t *testing.T, perr *waitauthority.ProtocolError) {
	t.Helper()
	if perr == nil {
		t.Fatalf("expected generic sanitized 403 error, got nil")
	}
	if perr.Code != waitauthority.CodeNotAuthorized || perr.HTTPStatus() != http.StatusForbidden || perr.ExitCode() != 14 {
		t.Fatalf("unexpected error metadata: code=%s http=%d exit=%d", perr.Code, perr.HTTPStatus(), perr.ExitCode())
	}
	digest, raw := wireSHA256Hex(t, perr.Envelope())
	if len(raw) != 118 || digest != generic403WireSHA256 {
		t.Fatalf("generic 403 mismatch: len=%d sha=%s want_len=118 want_sha=%s\nbody:\n%s",
			len(raw), digest, generic403WireSHA256, string(raw))
	}
	wantGolden := loadFixtureBytes(t, "goldens/G6b_sanitized_not_authorized.json")
	if !bytes.Equal(raw, wantGolden) {
		t.Fatalf("generic 403 wire bytes differ from G6b golden:\ngot:\n%s\nwant:\n%s", string(raw), string(wantGolden))
	}
}

func assertWireMatchesGoldenBytes(t *testing.T, label string, gotObj any, goldenRelPath string) {
	t.Helper()
	gotRaw, err := waitauthority.MarshalWirePretty(gotObj)
	if err != nil {
		t.Fatalf("%s: MarshalWirePretty: %v", label, err)
	}
	wantRaw := loadFixtureBytes(t, goldenRelPath)
	if !bytes.Equal(gotRaw, wantRaw) {
		t.Fatalf("%s: wire bytes mismatch against %s:\ngot (%d B, sha=%s):\n%s\nwant (%d B, sha=%s):\n%s",
			label, goldenRelPath, len(gotRaw), sha256HexBytes(gotRaw), string(gotRaw),
			len(wantRaw), sha256HexBytes(wantRaw), string(wantRaw))
	}
}

// Deterministic offline Ed25519 key set matching the six frozen signing vectors.
type qualKeySet struct {
	choicePub  ed25519.PublicKey
	choicePriv ed25519.PrivateKey
	cmdPub     ed25519.PublicKey
	cmdPriv    ed25519.PrivateKey
	evalPub    ed25519.PublicKey
	evalPriv   ed25519.PrivateKey
}

func newQualKeySet() qualKeySet {
	mk := func(label string) (ed25519.PublicKey, ed25519.PrivateKey) {
		seed := sha256.Sum256([]byte("waitauthority-test-key:" + label))
		priv := ed25519.NewKeyFromSeed(seed[:])
		return priv.Public().(ed25519.PublicKey), priv
	}
	cPub, cPriv := mk("op-signer-key-1")
	rPub, rPriv := mk("op-cmd-signer-key-1")
	ePub, ePriv := mk("op-eval-signer-key-1")
	return qualKeySet{
		choicePub: cPub, choicePriv: cPriv,
		cmdPub: rPub, cmdPriv: rPriv,
		evalPub: ePub, evalPriv: ePriv,
	}
}

func newMechACustody(ks qualKeySet) waitauthority.CustodyConfig {
	return waitauthority.CustodyConfig{
		MechanismAConfigured: true,
		MechanismAKeys: map[string]waitauthority.PinnedOperatorKey{
			"op-signer-key-1": {
				OperatorChannelID:    "op-signer-key-1",
				Scope:                waitauthority.ScopeHumanChoice,
				Algorithm:            "ed25519",
				PublicKey:            ks.choicePub,
				KeyFingerprintSHA256: "sha256:f42d300ccde16b630c02097c34a50b9e0b7930f754645ce00506dc5a808a8482",
				OperatorName:         "operator",
			},
			"op-cmd-signer-key-1": {
				OperatorChannelID:    "op-cmd-signer-key-1",
				Scope:                waitauthority.ScopeHumanCommandReport,
				Algorithm:            "ed25519",
				PublicKey:            ks.cmdPub,
				KeyFingerprintSHA256: "sha256:b41204734715196917bb119a806b910ff5f36d80a4478468f4f23230a68094b9",
				OperatorName:         "operator",
			},
			"op-eval-signer-key-1": {
				OperatorChannelID:    "op-eval-signer-key-1",
				Scope:                waitauthority.ScopeHumanEval,
				Algorithm:            "ed25519",
				PublicKey:            ks.evalPub,
				KeyFingerprintSHA256: "sha256:fe67bf64bf0d355af861401745aa99352c395998e381cfcb53a28f41936477c6",
				OperatorName:         "operator",
			},
		},
	}
}

func newB1OnlyCustody() waitauthority.CustodyConfig {
	return waitauthority.CustodyConfig{
		MechanismAConfigured:  false,
		MechanismB1Configured: true,
		ConfiguredOperatorUID: 1000,
		WorkerUIDs:            []uint32{2001, 2002},
		B1Sockets: map[waitauthority.CapabilityScope]waitauthority.B1SocketConfig{
			waitauthority.ScopeHumanChoice: {
				OperatorChannelID: "op-socket-choice-uid-1000",
				Scope:             waitauthority.ScopeHumanChoice,
				SocketPath:        "/run/waitauthority/op-choice.sock",
				Mode:              0o600,
				OperatorName:      "operator",
			},
			waitauthority.ScopeHumanCommandReport: {
				OperatorChannelID: "op-socket-cmd-uid-1000",
				Scope:             waitauthority.ScopeHumanCommandReport,
				SocketPath:        "/run/waitauthority/op-cmd.sock",
				Mode:              0o600,
				OperatorName:      "operator",
			},
			waitauthority.ScopeHumanEval: {
				OperatorChannelID: "op-socket-eval-uid-1000",
				Scope:             waitauthority.ScopeHumanEval,
				SocketPath:        "/run/waitauthority/op-eval.sock",
				Mode:              0o600,
				OperatorName:      "operator",
			},
		},
	}
}

func newDualAB1Custody(ks qualKeySet) waitauthority.CustodyConfig {
	cfg := newMechACustody(ks)
	b1 := newB1OnlyCustody()
	cfg.MechanismB1Configured = true
	cfg.ConfiguredOperatorUID = b1.ConfiguredOperatorUID
	cfg.WorkerUIDs = b1.WorkerUIDs
	cfg.B1Sockets = b1.B1Sockets
	return cfg
}

func defaultQualTaskBead(beadID string, status waitauthority.BeadStatus) *waitauthority.BeadRecord {
	return &waitauthority.BeadRecord{
		BeadID:               beadID,
		Kind:                 waitauthority.BeadKindTask,
		Incarnation:          1,
		Status:               status,
		CriteriaRev:          1,
		CriteriaDigest:       "sha256:bca679b4e902049d4d5fdcf6b722e7326a9241cae365dbf7ba2c5be404595b2a",
		DeliverableDigest:    "sha256:e021f3a85dc4d703a35b2fcbc08ab30023ebe10ca11262bccd663f31d0e3e63d",
		EvidenceBundleDigest: "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e",
		VerifierContextHash:  "sha256:ec43f8c5c199024004fe5bd6c456653d76171b8d13f9a6178b062159c26565c1",
		MaxVerifierRounds:    2,
	}
}

// qualStore is the storage surface the qualification suite drives: the
// in-memory reference backend by default, or the PostgreSQL authority store
// when QM_WAITCUTOVER_STORE=postgres.
type qualStore interface {
	waitauthority.StorageBackend
	ResetProtectedLookups()
	TotalProtectedLookups() int64
	ReplaceStateForFaultInjection(snap *waitauthority.StateSnapshot)
}

func newQualEngine(t *testing.T, custody waitauthority.CustodyConfig, now time.Time, beads ...*waitauthority.BeadRecord) (*waitauthority.Engine, qualStore, *waitauthority.InMemoryWitness, *waitauthority.FixedClock, *atomic.Int64) {
	t.Helper()
	return newQualEngineWithSeed(t, custody, now, nil, beads...)
}

func newQualEngineWithSeed(t *testing.T, custody waitauthority.CustodyConfig, now time.Time, seed func(*waitauthority.StateSnapshot), beads ...*waitauthority.BeadRecord) (*waitauthority.Engine, qualStore, *waitauthority.InMemoryWitness, *waitauthority.FixedClock, *atomic.Int64) {
	t.Helper()
	snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID: qualInstallID,
		HistoryLineage: qualInstallID,
		Mode:           waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:     waitauthority.ProtocolVersion,
		Epoch:          1,
		FenceTerm:      1,
		Barrier:        waitauthority.BarrierActive,
	})
	for _, b := range beads {
		snap.Beads[b.BeadID] = b
	}
	if seed != nil {
		seed(snap)
	}
	store := newQualStoreFromSnapshot(t, snap, now)
	witness, err := waitauthority.NewInMemoryWitness(snap)
	if err != nil {
		t.Fatalf("NewInMemoryWitness: %v", err)
	}
	clock := waitauthority.NewFixedClock(now)
	var verifyCalls atomic.Int64
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{
		Custody:     custody,
		VerifyCalls: &verifyCalls,
	}, store, witness, clock)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng, store, witness, clock, &verifyCalls
}

// newQualStoreFromSnapshot seeds a fresh backend-selected store (in-memory by
// default, or Postgres when QM_WAITCUTOVER_STORE=postgres) from snap.
func newQualStoreFromSnapshot(t *testing.T, snap *waitauthority.StateSnapshot, now time.Time) qualStore {
	t.Helper()
	if qualPGMode() {
		// The witness stays outside PGDATA (here, process memory), anchored to
		// the same seeded state the Postgres store holds.
		return newQualPGStore(t, snap, now)
	}
	return waitauthority.NewMemoryStore(snap)
}

// runRootBridge compiles a cached root-package test binary using Go's -overlay
// mechanism over 100% unmodified repository source files, then executes the
// exact requested bridge test function and asserts zero skips and zero failures.
func runRootBridge(t *testing.T, bridgeTestName string, extraEnv map[string]string) {
	t.Helper()
	if qualPGMode() {
		// Root bridges exercise root-package code paths that never touch the
		// authority StorageBackend; the default in-memory run executes them.
		t.Logf("postgres backend run: root bridge %s is store-independent and verified by the default run", bridgeTestName)
		return
	}
	root := repoRoot(t)
	tmpRoot := sharedQualTempDir(t)

	rootBridgeOnce.Do(func() {
		srcPath := filepath.Join(root, "tests", "waitcutover", "rootbridge_test.go.src")
		if _, err := os.Stat(srcPath); err != nil {
			rootBridgeErr = fmt.Errorf("missing rootbridge source %s: %w", srcPath, err)
			return
		}
		overlayPath := filepath.Join(tmpRoot, "rootbridge-overlay.json")
		overlay := struct {
			Replace map[string]string `json:"Replace"`
		}{
			Replace: map[string]string{
				filepath.Join(root, "z_waitcutover_bridge_test.go"): srcPath,
			},
		}
		ob, err := json.Marshal(overlay)
		if err != nil {
			rootBridgeErr = err
			return
		}
		if err := os.WriteFile(overlayPath, ob, 0o600); err != nil {
			rootBridgeErr = err
			return
		}
		binPath := filepath.Join(tmpRoot, "rootqual.test")
		args := []string{"test", "-c", "-overlay=" + overlayPath, "-o", binPath}
		if raceEnabled {
			args = append(args, "-race")
		}
		args = append(args, ".")
		cmd := exec.Command("go", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			rootBridgeErr = fmt.Errorf("compile root overlay test binary: %v\n%s", err, string(out))
			return
		}
		rootBridgeBin = binPath
	})
	if rootBridgeErr != nil {
		t.Fatalf("root bridge compile failed: %v", rootBridgeErr)
	}

	cmd := exec.Command(rootBridgeBin, "-test.v", "-test.count=1", "-test.run", "^"+bridgeTestName+"$")
	cmd.Dir = root
	extra := append([]string{"WAITCUTOVER_REPO_ROOT=" + root}, sortedEnvPairs(extraEnv)...)
	cmd.Env = qualIsolatedEnv(t, "", extra...)
	out, err := cmd.CombinedOutput()
	outStr := string(out)
	if err != nil {
		t.Fatalf("root bridge %s failed: %v\n%s", bridgeTestName, err, outStr)
	}
	if strings.Contains(outStr, "testing: warning: no tests to run") {
		t.Fatalf("root bridge %s matched zero tests:\n%s", bridgeTestName, outStr)
	}
	if strings.Contains(outStr, "--- SKIP:") {
		t.Fatalf("root bridge %s skipped a test (zero-skip violation):\n%s", bridgeTestName, outStr)
	}
	if !strings.Contains(outStr, "--- PASS: "+bridgeTestName) {
		t.Fatalf("root bridge %s did not report PASS:\n%s", bridgeTestName, outStr)
	}
}

// buildQuartermasterBinary compiles a cached real unmodified quartermaster CLI
// binary into the shared scratch directory for end-to-end CLI/MCP verification.
func buildQuartermasterBinary(t *testing.T) string {
	t.Helper()
	root := repoRoot(t)
	tmpRoot := sharedQualTempDir(t)

	qmBinOnce.Do(func() {
		binPath := filepath.Join(tmpRoot, "quartermaster")
		args := []string{"build", "-o", binPath}
		if raceEnabled {
			args = append(args, "-race")
		}
		args = append(args, ".")
		cmd := exec.Command("go", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			qmBinErr = fmt.Errorf("go build quartermaster: %v\n%s", err, string(out))
			return
		}
		qmBinPath = binPath
	})
	if qmBinErr != nil {
		t.Fatalf("build quartermaster binary: %v", qmBinErr)
	}
	return qmBinPath
}

// Closed wire-enum and canonical identifier validation matching §8.1.
var (
	reRunID        = regexp.MustCompile(`^run-(g-[0-9a-f]{12}|v-[0-9a-f]{64}|a-[0-9a-f]{32})$`)
	reDecisionID   = regexp.MustCompile(`^dec-[0-9a-f]{12}$`)
	reEventID      = regexp.MustCompile(`^evt-[0-9a-f]{12}$`)
	reObligationID = regexp.MustCompile(`^obl-[0-9a-f]{12}$`)
	reReceiptID    = regexp.MustCompile(`^rcpt-[0-9a-f]{12}$`)
	reChallengeID  = regexp.MustCompile(`^chg-[0-9a-f]{12}$`)
	reSHA256       = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	reGitOID       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	reCur1Single   = regexp.MustCompile(`^cur1\.[A-Za-z0-9_-]+$`)

	validVerifierStatus = map[string]bool{"pass": true, "fail": true, "not_run": true}
	validAuthModes      = map[string]bool{
		"human_receipt": true, "operator_attested": true, "dial_auto": true,
		"legacy_parked_answer": true, "legacy_direct": true, "none": true, "unknown": true,
	}
	validAttestLevels = map[string]bool{
		"operator_capability": true, "device": true, "agent": true,
		"system": true, "claimed": true, "unknown": true, "live_readonly": true,
	}
	validAttestVia = map[string]bool{
		"operator_signer": true, "operator_socket": true, "operator_device": true,
		"tap": true, "cli": true, "board": true, "mcp": true, "socket": true,
		"pane": true, "local_store": true, "apply_wait": true,
	}
	validAsOfStores = map[string]bool{
		"delegations": true, "jobs": true, "authoritative": true, "multi": true,
	}
)

// validateClosedWireObject enforces §8.1 closed wire enums, canonical IDs,
// single-period Stage E cur1 cursors, depth-1 lineage invariant, and dual-scope
// as_of.quality rules across a parsed JSON golden object.
func validateClosedWireObject(t *testing.T, label string, root any) {
	t.Helper()
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch node := v.(type) {
		case map[string]any:
			// Check run lineage invariant if present.
			if lin, ok := node["lineage"].(map[string]any); ok {
				runID, _ := node["run_id"].(string)
				parentID, _ := lin["parent_run_id"].(string)
				rootID, _ := lin["root_run_id"].(string)
				depthFloat, _ := lin["depth"].(float64)
				depth := int(depthFloat)
				if depth == 1 {
					if parentID != rootID || parentID == runID || parentID == "" {
						t.Fatalf("%s.%s: depth-1 lineage violation parent=%q root=%q run=%q", label, path, parentID, rootID, runID)
					}
				} else if depth >= 2 {
					if parentID == rootID || parentID == runID || rootID == runID {
						t.Fatalf("%s.%s: depth-%d lineage violation parent=%q root=%q run=%q", label, path, depth, parentID, rootID, runID)
					}
				}
			}

			// Check close_proof closed verifier enum (NEVER "stale").
			if cp, ok := node["close_proof"].(map[string]any); ok {
				if vs, ok := cp["verifier"].(string); ok && !validVerifierStatus[vs] {
					t.Fatalf("%s.%s.close_proof.verifier=%q outside closed set {pass,fail,not_run}", label, path, vs)
				}
			}

			// Check authorization closed enums and forbid exempt_proven.
			if auth, ok := node["authorization"].(map[string]any); ok {
				if mode, ok := auth["mode"].(string); ok && !validAuthModes[mode] {
					t.Fatalf("%s.%s.authorization.mode=%q outside closed set", label, path, mode)
				}
				if es, ok := auth["evaluation_state"].(string); ok && es == "exempt_proven" {
					t.Fatalf("%s.%s: forbidden evaluation_state=exempt_proven", label, path)
				}
			}

			// Check attestation closed enums.
			if att, ok := node["attestation"].(map[string]any); ok {
				if lvl, ok := att["level"].(string); ok && !validAttestLevels[lvl] {
					t.Fatalf("%s.%s.attestation.level=%q outside closed set", label, path, lvl)
				}
				if via, ok := att["via"].(string); ok && !validAttestVia[via] {
					t.Fatalf("%s.%s.attestation.via=%q outside closed set", label, path, via)
				}
			}

			// Check dual-scope as_of.quality and as_of.store.
			if asOf, ok := node["as_of"].(map[string]any); ok {
				storeName, _ := asOf["store"].(string)
				if storeName != "" && !validAsOfStores[storeName] {
					t.Fatalf("%s.%s.as_of.store=%q outside closed set", label, path, storeName)
				}
				qual, _ := asOf["quality"].(string)
				if storeName == "authoritative" && qual == "local_best_effort" {
					t.Fatalf("%s.%s: local_best_effort prohibited on as_of.store=authoritative", label, path)
				}
			}

			// Check individual key constraints.
			for k, child := range node {
				childPath := k
				if path != "" {
					childPath = path + "." + k
				}
				if s, ok := child.(string); ok {
					switch k {
					case "run_id", "parent_run_id", "root_run_id":
						if !reRunID.MatchString(s) {
							t.Fatalf("%s.%s=%q fails canonical run_id regex", label, childPath, s)
						}
					case "decision_id", "trigger_decision_id", "supersedes_decision_id", "successor_decision_id":
						if !reDecisionID.MatchString(s) {
							t.Fatalf("%s.%s=%q fails canonical dec-<12hex> regex", label, childPath, s)
						}
					case "event_id":
						if !reEventID.MatchString(s) {
							t.Fatalf("%s.%s=%q fails canonical evt-<12hex> regex", label, childPath, s)
						}
					case "obligation_id":
						if !reObligationID.MatchString(s) {
							t.Fatalf("%s.%s=%q fails canonical obl-<12hex> regex", label, childPath, s)
						}
					case "receipt_id":
						if !reReceiptID.MatchString(s) {
							t.Fatalf("%s.%s=%q fails canonical rcpt-<12hex> regex", label, childPath, s)
						}
					case "challenge_id", "eval_challenge_id":
						if !reChallengeID.MatchString(s) {
							t.Fatalf("%s.%s=%q fails canonical chg-<12hex> regex", label, childPath, s)
						}
					case "since_cursor", "next_cursor", "position":
						if strings.HasPrefix(s, "cur1.") {
							if !reCur1Single.MatchString(s) || strings.Count(s, ".") != 1 {
								t.Fatalf("%s.%s=%q fails single-period cur1.<base64url> regex", label, childPath, s)
							}
						}
					case "target_head_sha", "head_sha":
						if !reGitOID.MatchString(s) {
							t.Fatalf("%s.%s=%q fails 40-hex Git OID regex", label, childPath, s)
						}
					case "evaluation_state":
						if s == "exempt_proven" {
							t.Fatalf("%s.%s: forbidden exempt_proven", label, childPath)
						}
					}
					if strings.HasSuffix(k, "_digest") || k == "key_fingerprint_sha256" || k == "payload_sha256" {
						if !reSHA256.MatchString(s) {
							t.Fatalf("%s.%s=%q fails sha256:<64hex> regex", label, childPath, s)
						}
					}
				}
				walk(childPath, child)
			}
		case []any:
			for i, elem := range node {
				walk(fmt.Sprintf("%s[%d]", path, i), elem)
			}
		}
	}
	walk("", root)
}
