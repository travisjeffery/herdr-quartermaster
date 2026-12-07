package waitcutover

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// Manifest describes the frozen offline qualification manifest in
// testdata/wait-transition/manifest.json.
type Manifest struct {
	SchemaVersion      int                     `json:"schema_version"`
	Suite              string                  `json:"suite"`
	DefaultVerdict     string                  `json:"default_verdict"`
	ZeroSkip           bool                    `json:"zero_skip"`
	ZeroMissing        bool                    `json:"zero_missing"`
	ZeroSeededFlags    bool                    `json:"zero_seeded_flags"`
	GoldenBlockCount   int                     `json:"golden_block_count"`
	StageEFixture      FixtureRef              `json:"stage_e_fixture"`
	GateTests          []GateTestSpec          `json:"gate_tests"`
	Cases              []CaseSpec              `json:"cases"`
	SupportingPackages []SupportingPackageSpec `json:"supporting_packages"`
	LivePrerequisites  []LivePrerequisiteSpec  `json:"live_prerequisites"`
	Fixtures           []FixtureSpec           `json:"fixtures"`
}

// FixtureRef pins a standalone fixture file by exact byte count and SHA-256.
type FixtureRef struct {
	Path   string `json:"path"`
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// GateTestSpec identifies a mandatory meta-gate test in tests/waitcutover.
type GateTestSpec struct {
	Gate      string `json:"gate"`
	Package   string `json:"package"`
	TestName  string `json:"test_name"`
	AllowSkip bool   `json:"allow_skip"`
}

// CaseSpec binds one mandatory qualification matrix case to its test and fixtures.
type CaseSpec struct {
	CaseID          string   `json:"case_id"`
	Title           string   `json:"title"`
	Package         string   `json:"package"`
	TestName        string   `json:"test_name"`
	AllowSkip       bool     `json:"allow_skip"`
	ZeroSeededFlags bool     `json:"zero_seeded_flags"`
	RequiredFixture []string `json:"required_fixtures"`
	SupportingTests []string `json:"supporting_tests"`
}

// SupportingPackageSpec lists every required test in a supporting package.
type SupportingPackageSpec struct {
	Package       string   `json:"package"`
	AllowSkip     bool     `json:"allow_skip"`
	RequiredTests []string `json:"required_tests"`
}

// LivePrerequisiteSpec identifies one mandatory live-activation prerequisite.
type LivePrerequisiteSpec struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
}

// FixtureSpec pins one frozen wire golden or legacy history file.
type FixtureSpec struct {
	BlockIndex int    `json:"block_index"`
	ID         string `json:"id"`
	Path       string `json:"path"`
	Format     string `json:"format"`
	Universe   string `json:"universe"`
	Kind       string `json:"kind"`
	Bytes      int    `json:"bytes"`
	SHA256     string `json:"sha256"`
}

// RequiredCaseIDs enumerates the complete mandatory qualification matrix.
var RequiredCaseIDs = []string{
	"H1/S1",
	"H1/S2",
	"H1/S3",
	"H2/S1",
	"H2/S2",
	"H3/S1",
	"H3/S2",
	"D1/REFUSE-INGRESS",
	"D1/WRITERS",
	"D1/NON-DELEGATED-OP",
	"D1/HUMAN-PROVENANCE",
	"D1/STANDALONE-VERIFIER",
	"D1/RUN-SPLIT",
	"QMP/GATES",
	"ROLLBACK/AB",
}

// RequiredLivePrerequisiteIDs enumerates all seven live-activation prerequisites.
var RequiredLivePrerequisiteIDs = []string{
	"L1_SERVER_STORAGE_AND_WITNESS_QUORUM",
	"L2_EXTERNAL_WRITER_AND_CONSUMER_FENCING",
	"L3_BOUNDED_CLOCK_AND_ORDERED_POLICY",
	"L4_CONDITIONAL_SINK_ADMISSION",
	"L5_FC2_SELF_HOST_EXCLUSION_ALL_ROUTES",
	"L6_SEQUENCED_EVENT_SUBSTRATE_AND_CUR1",
	"L7_SEPARATE_CUSTODY_OPERATOR_PROVENANCE",
}

// LoadManifest parses and validates testdata/wait-transition/manifest.json with
// strict duplicate-key rejection.
func LoadManifest(path string) (*Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	if _, perr := waitauthority.StrictParseJSON(raw); perr != nil {
		return nil, fmt.Errorf("strict JSON validation failed for manifest: %v", perr)
	}
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	if err := ValidateManifestStructure(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

// ValidateManifestStructure verifies internal consistency and completeness of
// the manifest against the required qualification matrix and live prerequisites.
func ValidateManifestStructure(m *Manifest) error {
	if m == nil {
		return errors.New("nil manifest")
	}
	if m.SchemaVersion != 1 {
		return fmt.Errorf("unexpected schema_version %d", m.SchemaVersion)
	}
	if m.DefaultVerdict != "FAIL" || !m.ZeroSkip || !m.ZeroMissing || !m.ZeroSeededFlags {
		return fmt.Errorf("manifest must enforce default FAIL with zero_skip, zero_missing, and zero_seeded_flags")
	}
	if m.GoldenBlockCount != 61 || len(m.Fixtures) != 61 {
		return fmt.Errorf("expected 61 frozen fixtures, got golden_block_count=%d len=%d", m.GoldenBlockCount, len(m.Fixtures))
	}

	seenCase := make(map[string]bool, len(m.Cases))
	for _, c := range m.Cases {
		if c.CaseID == "" || c.TestName == "" || c.Package == "" {
			return fmt.Errorf("incomplete case entry: %+v", c)
		}
		if seenCase[c.CaseID] {
			return fmt.Errorf("duplicate case_id %q", c.CaseID)
		}
		if !strings.HasPrefix(c.TestName, "TestV2AuthQual_") {
			return fmt.Errorf("case %s test_name %q must start with TestV2AuthQual_", c.CaseID, c.TestName)
		}
		if c.AllowSkip {
			return fmt.Errorf("case %s must have allow_skip=false", c.CaseID)
		}
		if !c.ZeroSeededFlags {
			return fmt.Errorf("case %s must have zero_seeded_flags=true", c.CaseID)
		}
		seenCase[c.CaseID] = true
	}
	for _, reqID := range RequiredCaseIDs {
		if !seenCase[reqID] {
			return fmt.Errorf("manifest missing required qualification case %q", reqID)
		}
	}
	if len(seenCase) != len(RequiredCaseIDs) {
		return fmt.Errorf("manifest has %d cases, want exact %d", len(seenCase), len(RequiredCaseIDs))
	}

	seenPrereq := make(map[string]bool, len(m.LivePrerequisites))
	for _, p := range m.LivePrerequisites {
		if p.ID == "" || p.Summary == "" {
			return fmt.Errorf("incomplete live prerequisite: %+v", p)
		}
		if seenPrereq[p.ID] {
			return fmt.Errorf("duplicate live prerequisite %q", p.ID)
		}
		seenPrereq[p.ID] = true
	}
	for _, id := range RequiredLivePrerequisiteIDs {
		if !seenPrereq[id] {
			return fmt.Errorf("manifest missing required live prerequisite %q", id)
		}
	}

	seenPath := make(map[string]bool, len(m.Fixtures)+1)
	seenBlock := make(map[int]bool, len(m.Fixtures))
	for _, fx := range m.Fixtures {
		if fx.BlockIndex < 1 || fx.BlockIndex > 61 || seenBlock[fx.BlockIndex] {
			return fmt.Errorf("invalid or duplicate fixture block_index %d", fx.BlockIndex)
		}
		if fx.Path == "" || seenPath[fx.Path] {
			return fmt.Errorf("invalid or duplicate fixture path %q", fx.Path)
		}
		if !strings.HasPrefix(fx.SHA256, "sha256:") || len(fx.SHA256) != len("sha256:")+64 {
			return fmt.Errorf("fixture %s invalid sha256 %q", fx.Path, fx.SHA256)
		}
		seenBlock[fx.BlockIndex] = true
		seenPath[fx.Path] = true
	}
	if m.StageEFixture.Path == "" {
		return errors.New("manifest missing stage_e_fixture")
	}
	seenPath[m.StageEFixture.Path] = true

	for _, c := range m.Cases {
		for _, rf := range c.RequiredFixture {
			if !seenPath[rf] {
				return fmt.Errorf("case %s references unlisted fixture %q", c.CaseID, rf)
			}
		}
	}
	if len(m.SupportingPackages) == 0 {
		return errors.New("manifest must declare supporting_packages")
	}
	for _, sp := range m.SupportingPackages {
		if sp.AllowSkip {
			return fmt.Errorf("supporting package %s must set allow_skip=false", sp.Package)
		}
		if len(sp.RequiredTests) == 0 {
			return fmt.Errorf("supporting package %s has empty required_tests", sp.Package)
		}
	}
	return nil
}

// VerifyManifestFixtures checks every frozen fixture and the Stage E fixture on
// disk for exact byte length, SHA-256 digest, and strict duplicate-key JSON/JSONL validity.
func VerifyManifestFixtures(testdataRoot string, m *Manifest) error {
	checkFile := func(relPath, format string, wantBytes int, wantSHA string) error {
		full := filepath.Join(testdataRoot, filepath.FromSlash(relPath))
		raw, err := os.ReadFile(full)
		if err != nil {
			return fmt.Errorf("read fixture %s: %w", relPath, err)
		}
		if len(raw) != wantBytes {
			return fmt.Errorf("fixture %s byte count = %d, want %d", relPath, len(raw), wantBytes)
		}
		sum := sha256.Sum256(raw)
		gotSHA := "sha256:" + hex.EncodeToString(sum[:])
		if gotSHA != wantSHA {
			return fmt.Errorf("fixture %s sha256 = %s, want %s", relPath, gotSHA, wantSHA)
		}
		switch format {
		case "json":
			if _, perr := waitauthority.StrictParseJSON(raw); perr != nil {
				return fmt.Errorf("fixture %s failed strict JSON parse: %v", relPath, perr)
			}
		case "jsonl":
			lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
			if len(lines) == 0 {
				return fmt.Errorf("fixture %s has 0 JSONL lines", relPath)
			}
			for i, ln := range lines {
				if _, perr := waitauthority.StrictParseJSON([]byte(ln)); perr != nil {
					return fmt.Errorf("fixture %s line %d failed strict JSON parse: %v", relPath, i+1, perr)
				}
			}
		default:
			return fmt.Errorf("fixture %s unsupported format %q", relPath, format)
		}
		return nil
	}
	for _, fx := range m.Fixtures {
		if err := checkFile(fx.Path, fx.Format, fx.Bytes, fx.SHA256); err != nil {
			return err
		}
	}
	if err := checkFile(m.StageEFixture.Path, "json", m.StageEFixture.Bytes, m.StageEFixture.SHA256); err != nil {
		return err
	}
	return nil
}

// Gate2Options configures CheckGate2JSON verification scope.
type Gate2Options struct {
	RequireQualificationCases bool
	RequireGateTests          bool
	RequireSupportingPackages bool
}

// Gate2Report summarizes default-FAIL Gate 2 manifest completeness verification.
type Gate2Report struct {
	Verdict                string   `json:"verdict"`
	TotalEvents            int      `json:"total_events"`
	ExecutedCases          int      `json:"executed_cases"`
	PassedCases            int      `json:"passed_cases"`
	SkippedCount           int      `json:"skipped_count"`
	FailedCount            int      `json:"failed_count"`
	SeededFlagViolations   int      `json:"seeded_flag_violations"`
	MissingCases           []string `json:"missing_cases"`
	MissingGateTests       []string `json:"missing_gate_tests"`
	MissingSupportingTests []string `json:"missing_supporting_tests"`
	SkippedTests           []string `json:"skipped_tests"`
	FailedTests            []string `json:"failed_tests"`
	Reasons                []string `json:"reasons"`
}

type goTestJSONEvent struct {
	Action     string `json:"Action"`
	Package    string `json:"Package"`
	ImportPath string `json:"ImportPath"`
	Test       string `json:"Test"`
	Output     string `json:"Output"`
}

// CheckGate2JSON verifies one or more `go test -json` streams against the
// frozen manifest under strict default-FAIL semantics:
//   - empty stream, zero enabled requirement toggles, or zero matching tests => FAIL
//   - any skipped test or package-level skip (Action == "skip") => FAIL
//   - any failed test, package failure, or package build failure => FAIL
//   - any missing required qualification case, gate test, or supporting test => FAIL
//   - any SEEDED_FLAG violation marker => FAIL
func CheckGate2JSON(m *Manifest, opts Gate2Options, streams ...io.Reader) (*Gate2Report, error) {
	rep := &Gate2Report{Verdict: "FAIL"}
	if err := ValidateManifestStructure(m); err != nil {
		rep.Reasons = append(rep.Reasons, "invalid manifest: "+err.Error())
		return rep, err
	}
	if !opts.RequireQualificationCases && !opts.RequireGateTests && !opts.RequireSupportingPackages {
		rep.Reasons = append(rep.Reasons, "no Gate 2 requirement toggles enabled (must require at least one manifest category)")
		return rep, nil
	}
	if len(streams) == 0 {
		rep.Reasons = append(rep.Reasons, "no go test -json streams supplied")
		return rep, nil
	}

	type testKey struct {
		pkg  string
		name string
	}
	status := make(map[testKey]string)
	pkgFailed := make(map[string]bool)
	pkgBuildFailed := make(map[string]bool)
	var skippedSet = make(map[string]bool)
	var failedSet = make(map[string]bool)

	for sIdx, r := range streams {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var ev goTestJSONEvent
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				rep.Reasons = append(rep.Reasons, fmt.Sprintf("stream %d malformed json line: %v", sIdx, err))
				return rep, nil
			}
			rep.TotalEvents++
			if strings.Contains(ev.Output, "testing: warning: no tests to run") {
				rep.Reasons = append(rep.Reasons, fmt.Sprintf("empty -run selection in package %s", ev.Package))
			}
			if strings.Contains(ev.Output, "SEEDED_FLAG_VIOLATION") {
				rep.SeededFlagViolations++
				rep.Reasons = append(rep.Reasons, fmt.Sprintf("seeded verifier flag violation in %s:%s", ev.Package, ev.Test))
			}
			if ev.Test == "" {
				pkgLabel := ev.Package
				if pkgLabel == "" {
					pkgLabel = ev.ImportPath
				}
				if pkgLabel == "" {
					pkgLabel = "<unknown-package>"
				}
				switch ev.Action {
				case "fail":
					pkgFailed[pkgLabel] = true
				case "build-fail":
					pkgBuildFailed[pkgLabel] = true
				case "skip":
					pkgID := pkgLabel + ":<package>"
					if !skippedSet[pkgID] {
						skippedSet[pkgID] = true
						rep.SkippedCount++
						rep.SkippedTests = append(rep.SkippedTests, pkgID)
					}
				}
				continue
			}
			// Track top-level tests for manifest completeness, and track skips/fails
			// across both top-level and subtests so zero subtest skips sneak through.
			fullID := ev.Package + ":" + ev.Test
			switch ev.Action {
			case "skip":
				if !skippedSet[fullID] {
					skippedSet[fullID] = true
					rep.SkippedCount++
					rep.SkippedTests = append(rep.SkippedTests, fullID)
				}
			case "fail":
				if !failedSet[fullID] {
					failedSet[fullID] = true
					rep.FailedCount++
					rep.FailedTests = append(rep.FailedTests, fullID)
				}
			}
			if !strings.Contains(ev.Test, "/") {
				k := testKey{pkg: ev.Package, name: ev.Test}
				switch ev.Action {
				case "pass", "fail", "skip":
					status[k] = ev.Action
				case "run":
					if _, exists := status[k]; !exists {
						status[k] = "run"
					}
				}
			}
		}
		if err := sc.Err(); err != nil {
			rep.Reasons = append(rep.Reasons, fmt.Sprintf("stream %d read error: %v", sIdx, err))
			return rep, nil
		}
	}

	if rep.TotalEvents == 0 {
		rep.Reasons = append(rep.Reasons, "empty go test -json output (zero events)")
		return rep, nil
	}
	if len(pkgFailed) > 0 {
		pkgs := make([]string, 0, len(pkgFailed))
		for pkg := range pkgFailed {
			pkgs = append(pkgs, pkg)
		}
		sort.Strings(pkgs)
		for _, pkg := range pkgs {
			rep.Reasons = append(rep.Reasons, fmt.Sprintf("package failed: %s", pkg))
		}
	}
	if len(pkgBuildFailed) > 0 {
		pkgs := make([]string, 0, len(pkgBuildFailed))
		for pkg := range pkgBuildFailed {
			pkgs = append(pkgs, pkg)
		}
		sort.Strings(pkgs)
		for _, pkg := range pkgs {
			rep.Reasons = append(rep.Reasons, fmt.Sprintf("package build failed: %s", pkg))
		}
	}
	if rep.SkippedCount > 0 {
		sort.Strings(rep.SkippedTests)
		rep.Reasons = append(rep.Reasons, fmt.Sprintf("non-zero skipped tests (%d): %s", rep.SkippedCount, strings.Join(rep.SkippedTests, ", ")))
	}
	if rep.FailedCount > 0 {
		sort.Strings(rep.FailedTests)
		rep.Reasons = append(rep.Reasons, fmt.Sprintf("non-zero failed tests (%d): %s", rep.FailedCount, strings.Join(rep.FailedTests, ", ")))
	}

	if opts.RequireQualificationCases {
		for _, c := range m.Cases {
			st, ok := status[testKey{pkg: c.Package, name: c.TestName}]
			if !ok {
				rep.MissingCases = append(rep.MissingCases, fmt.Sprintf("%s (%s)", c.CaseID, c.TestName))
				continue
			}
			rep.ExecutedCases++
			if st == "pass" {
				rep.PassedCases++
			} else {
				rep.Reasons = append(rep.Reasons, fmt.Sprintf("qualification case %s (%s) ended with status %q", c.CaseID, c.TestName, st))
			}
		}
		if len(rep.MissingCases) > 0 {
			rep.Reasons = append(rep.Reasons, fmt.Sprintf("missing qualification cases (%d): %s", len(rep.MissingCases), strings.Join(rep.MissingCases, ", ")))
		}
	}

	if opts.RequireGateTests {
		for _, gt := range m.GateTests {
			st, ok := status[testKey{pkg: gt.Package, name: gt.TestName}]
			if !ok {
				rep.MissingGateTests = append(rep.MissingGateTests, gt.TestName)
				continue
			}
			if st != "pass" {
				rep.Reasons = append(rep.Reasons, fmt.Sprintf("gate test %s ended with status %q", gt.TestName, st))
			}
		}
		if len(rep.MissingGateTests) > 0 {
			rep.Reasons = append(rep.Reasons, fmt.Sprintf("missing gate tests (%d): %s", len(rep.MissingGateTests), strings.Join(rep.MissingGateTests, ", ")))
		}
	}

	if opts.RequireSupportingPackages {
		for _, sp := range m.SupportingPackages {
			for _, tn := range sp.RequiredTests {
				st, ok := status[testKey{pkg: sp.Package, name: tn}]
				if !ok {
					rep.MissingSupportingTests = append(rep.MissingSupportingTests, sp.Package+":"+tn)
					continue
				}
				if st != "pass" {
					rep.Reasons = append(rep.Reasons, fmt.Sprintf("supporting test %s:%s ended with status %q", sp.Package, tn, st))
				}
			}
		}
		if len(rep.MissingSupportingTests) > 0 {
			rep.Reasons = append(rep.Reasons, fmt.Sprintf("missing supporting tests (%d): %s", len(rep.MissingSupportingTests), strings.Join(rep.MissingSupportingTests, ", ")))
		}
	}

	if len(rep.Reasons) == 0 &&
		rep.SkippedCount == 0 &&
		rep.FailedCount == 0 &&
		rep.SeededFlagViolations == 0 &&
		len(rep.MissingCases) == 0 &&
		len(rep.MissingGateTests) == 0 &&
		len(rep.MissingSupportingTests) == 0 {
		rep.Verdict = "PASS"
	}
	return rep, nil
}

// HumanScopeCustodyEvidence captures live separate-custody verification for one
// human-only operation scope.
type HumanScopeCustodyEvidence struct {
	MechanismAVerified        bool
	MechanismB1Verified       bool
	ExclusiveRemoteDeviceLive bool
	IsOfflineMock             bool
	WaivedBySkip              bool
}

// LiveReadinessInput carries independently gathered evidence for all seven
// live-activation prerequisites. Any missing, unverified, mocked, or waived
// field MUST cause CheckLiveReadiness to fail closed.
type LiveReadinessInput struct {
	// Global fail-closed guards.
	OfflineMockUsed bool
	WaivedBySkip    bool

	// L1: Atomic server-mode Beads storage owner & rollback-independent witness quorum.
	ServerModeBeads             bool
	DoltBinaryVerified          bool
	BDBinaryVerified            bool
	LiveDoltParityPassed        bool
	WitnessQuorumLive           bool
	WitnessOutsidePrimaryDomain bool
	WitnessReplayToolingReady   bool
	WitnessIsOfflineMock        bool

	// L2: Monotone external writer & consumer fencing across all 5 active statuses.
	ExternalFenceEnforced       bool
	AllFiveActiveStatusesLocked bool
	LegacyCloseWritersFenced    bool

	// L3: Bounded authoritative clock & authority-ordered policy/session/budget facts.
	BoundedClockVerified       bool
	OrderedPolicyFactsVerified bool

	// L4: Qualified conditional sink admission (or explicit disabled posture).
	EveryEnabledSinkConditionalOrDisabled bool
	ReliesOnlyOnGitHeadCheck              bool

	// L5: Code-level + live-verified FC-2 self-host exclusion across /v1/* and /tap/*.
	FC2V1Enforced        bool
	FC2LegacyTapEnforced bool
	FC2LiveVerified      bool

	// L6: Live sequenced event substrate E + ApplyWait emission + cur1 AEAD cursors.
	EventLogLiveInstalled          bool
	ApplyWaitEventEmissionVerified bool
	Cur1AEADLiveVerified           bool

	// L7: Separate-custody operator provenance per enabled human-only scope.
	EnabledHumanScopes                []waitauthority.CapabilityScope
	HumanScopeEvidence                map[waitauthority.CapabilityScope]HumanScopeCustodyEvidence
	DisabledHumanScopesFailClosedLive bool
}

// PrerequisiteCheckResult captures the fail-closed evaluation of one live prerequisite.
type PrerequisiteCheckResult struct {
	ID      string   `json:"id"`
	Status  string   `json:"status"` // strictly "PASS" or "FAIL" — NEVER "SKIP"
	Reasons []string `json:"reasons,omitempty"`
}

// LiveReadinessReport is the default-FAIL Gate 3 readiness verdict.
type LiveReadinessReport struct {
	Status  string                    `json:"status"` // strictly "PASS" or "FAIL" — NEVER "SKIP"
	Ready   bool                      `json:"ready"`
	Checks  []PrerequisiteCheckResult `json:"checks"`
	Reasons []string                  `json:"reasons,omitempty"`
}

// CheckLiveReadiness evaluates all seven live-activation prerequisites strictly
// fail-closed. Missing, unverified, skipped, or offline-mocked prerequisites
// ALWAYS return explicit FAIL (never waived as skip or pass).
func CheckLiveReadiness(ctx context.Context, in LiveReadinessInput) LiveReadinessReport {
	rep := LiveReadinessReport{
		Status: "FAIL",
		Ready:  false,
	}
	if ctx != nil && ctx.Err() != nil {
		rep.Reasons = append(rep.Reasons, "readiness check context canceled: "+ctx.Err().Error())
		return rep
	}

	addCheck := func(id string, reasons []string) {
		if in.OfflineMockUsed {
			reasons = append(reasons, "offline mock cannot satisfy live readiness prerequisite")
		}
		if in.WaivedBySkip {
			reasons = append(reasons, "prerequisite cannot be waived via skip")
		}
		st := "PASS"
		if len(reasons) > 0 {
			st = "FAIL"
			for _, r := range reasons {
				rep.Reasons = append(rep.Reasons, id+": "+r)
			}
		}
		rep.Checks = append(rep.Checks, PrerequisiteCheckResult{
			ID:      id,
			Status:  st,
			Reasons: reasons,
		})
	}

	// L1: Server-mode Beads storage owner & rollback-independent witness quorum.
	var r1 []string
	if !in.ServerModeBeads {
		r1 = append(r1, "server-mode Beads storage owner not verified (embedded mode refused)")
	}
	if !in.DoltBinaryVerified {
		r1 = append(r1, "live dolt binary missing or unverified")
	}
	if !in.BDBinaryVerified {
		r1 = append(r1, "live bd binary missing or unverified")
	}
	if !in.LiveDoltParityPassed {
		r1 = append(r1, "live server-mode dolt+bd parity check not verified")
	}
	if !in.WitnessQuorumLive || in.WitnessIsOfflineMock {
		r1 = append(r1, "rollback-independent live witness quorum not verified")
	}
	if !in.WitnessOutsidePrimaryDomain {
		r1 = append(r1, "witness quorum not verified outside primary restore domain")
	}
	if !in.WitnessReplayToolingReady {
		r1 = append(r1, "witness authenticated redo/replay tooling not verified")
	}
	addCheck("L1_SERVER_STORAGE_AND_WITNESS_QUORUM", r1)

	// L2: External writer & consumer fencing across all 5 active statuses.
	var r2 []string
	if !in.ExternalFenceEnforced {
		r2 = append(r2, "monotone external fence terms not verified at storage and effect owners")
	}
	if !in.AllFiveActiveStatusesLocked {
		r2 = append(r2, "direct non-closed -> closed guard across all five active statuses not live-verified")
	}
	if !in.LegacyCloseWritersFenced {
		r2 = append(r2, "legacy close writers (raw SQL, bd close, bd-proxy, verify, orphanfinish, helpers, stale binaries) not fenced")
	}
	addCheck("L2_EXTERNAL_WRITER_AND_CONSUMER_FENCING", r2)

	// L3: Bounded authoritative clock & ordered policy/session/budget facts.
	var r3 []string
	if !in.BoundedClockVerified {
		r3 = append(r3, "bounded authoritative clock not verified at linearization point")
	}
	if !in.OrderedPolicyFactsVerified {
		r3 = append(r3, "authority-ordered revocation, assignment, and budget reservations not verified")
	}
	addCheck("L3_BOUNDED_CLOCK_AND_ORDERED_POLICY", r3)

	// L4: Conditional sink admission.
	var r4 []string
	if !in.EveryEnabledSinkConditionalOrDisabled {
		r4 = append(r4, "enabled external sinks lack verified conditional acceptance or disabled posture")
	}
	if in.ReliesOnlyOnGitHeadCheck {
		r4 = append(r4, "Git head check alone is insufficient for conditional sink admission")
	}
	addCheck("L4_CONDITIONAL_SINK_ADMISSION", r4)

	// L5: FC-2 self-host exclusion across /v1/* and legacy /tap/*.
	var r5 []string
	if !in.FC2V1Enforced {
		r5 = append(r5, "FC-2 self-host exclusion not enforced on /v1/*")
	}
	if !in.FC2LegacyTapEnforced {
		r5 = append(r5, "FC-2 self-host exclusion not enforced on legacy /tap/*")
	}
	if !in.FC2LiveVerified {
		r5 = append(r5, "FC-2 self-host exclusion not live-verified on target Tailnet listener")
	}
	addCheck("L5_FC2_SELF_HOST_EXCLUSION_ALL_ROUTES", r5)

	// L6: Sequenced event substrate E & cur1 AEAD cursors.
	var r6 []string
	if !in.EventLogLiveInstalled {
		r6 = append(r6, "sequenced event substrate E not live-installed")
	}
	if !in.ApplyWaitEventEmissionVerified {
		r6 = append(r6, "ApplyWait authoritative event emission not live-verified")
	}
	if !in.Cur1AEADLiveVerified {
		r6 = append(r6, "confidential cur1.<base64url> AEAD cursor round-trip not live-verified")
	}
	addCheck("L6_SEQUENCED_EVENT_SUBSTRATE_AND_CUR1", r6)

	// L7: Separate-custody operator provenance for every enabled human-only scope,
	// and live-verified fail-closed 503 posture for any disabled human-only scope
	// (including when only a strict subset of the 3 human-only scopes is enabled).
	var r7 []string
	validScopes := map[waitauthority.CapabilityScope]bool{
		waitauthority.ScopeHumanChoice:        true,
		waitauthority.ScopeHumanCommandReport: true,
		waitauthority.ScopeHumanEval:          true,
	}
	seenScope := make(map[waitauthority.CapabilityScope]bool, len(in.EnabledHumanScopes))
	for _, sc := range in.EnabledHumanScopes {
		if !validScopes[sc] {
			r7 = append(r7, fmt.Sprintf("unknown human-only scope %q", sc))
			continue
		}
		if seenScope[sc] {
			continue
		}
		seenScope[sc] = true
		ev, ok := in.HumanScopeEvidence[sc]
		if !ok {
			r7 = append(r7, fmt.Sprintf("enabled scope %s has no separate-custody provenance evidence", sc))
			continue
		}
		if ev.IsOfflineMock || ev.WaivedBySkip {
			r7 = append(r7, fmt.Sprintf("enabled scope %s evidence is mocked or skip-waived", sc))
			continue
		}
		// Remote exclusive device is strictly disallowed for human_command_report (RAN:).
		if sc == waitauthority.ScopeHumanCommandReport {
			if !ev.MechanismAVerified && !ev.MechanismB1Verified {
				r7 = append(r7, "human_command_report requires verified Mechanism A or separate-UID B1 custody (remote device channel prohibited)")
			}
		} else {
			if !ev.MechanismAVerified && !ev.MechanismB1Verified && !ev.ExclusiveRemoteDeviceLive {
				r7 = append(r7, fmt.Sprintf("enabled scope %s lacks verified Mechanism A, B1, or exclusive non-agent remote device custody", sc))
			}
		}
	}
	if len(seenScope) < len(validScopes) && !in.DisabledHumanScopesFailClosedLive {
		r7 = append(r7, fmt.Sprintf("disabled human-only scopes (%d/%d enabled) lack live-verified fail-closed 503 posture", len(seenScope), len(validScopes)))
	}
	addCheck("L7_SEPARATE_CUSTODY_OPERATOR_PROVENANCE", r7)

	if len(rep.Reasons) == 0 && !in.OfflineMockUsed && !in.WaivedBySkip {
		rep.Status = "PASS"
		rep.Ready = true
	}
	return rep
}

// ProbeOfflineHostReadiness inspects the local checkout read-only (zero writes,
// zero live connections) to construct an honest LiveReadinessInput for the
// current offline environment. Offline environments always lack live quorum,
// live cutover fencing, and live custody attestations, so CheckLiveReadiness
// must return explicit FAIL.
func ProbeOfflineHostReadiness(repoRoot string) LiveReadinessInput {
	in := LiveReadinessInput{
		OfflineMockUsed: true, // offline qualification run has no live cutover target
	}
	if _, err := exec.LookPath("dolt"); err == nil {
		in.DoltBinaryVerified = true
	}
	if _, err := exec.LookPath("bd"); err == nil {
		in.BDBinaryVerified = true
	}
	// Read-only source inspection for FC-2 code presence on /v1/* and /tap/*.
	if tapSrc, err := os.ReadFile(filepath.Join(repoRoot, "tap.go")); err == nil {
		s := string(tapSrc)
		if strings.Contains(s, "return s.authenticatePeer(r, devices, true, false)") {
			in.FC2LegacyTapEnforced = true
		}
	}
	if tapAPISrc, err := os.ReadFile(filepath.Join(repoRoot, "tapapi.go")); err == nil {
		s := string(tapAPISrc)
		if strings.Contains(s, "s.authenticatePeer(r, tapCfg.Devices, true, true)") {
			in.FC2V1Enforced = true
		}
	}
	return in
}
