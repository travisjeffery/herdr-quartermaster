package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Closed-loop post-mortem distillation (`quartermaster distill`):
//
// Scans existing durable Quartermaster artifacts (review loops, verifier
// failures & policy blocks, journal friction, friction.jsonl reports, and
// explicit Remember:/LESSON: notes on closed beads) deterministically without
// LLM calls, scrubs secrets
// and tokens before persistence, deduplicates into an atomic proposal queue
// (<state dir>/distill/proposals.json), and gates approvals by impact class:
//   - memory (`quartermaster memory set`) and harness_bead (`quartermaster task create`): Class 3
//   - verifier_allow (`[verifier] allow_commands`): STRICTLY Class 9 /
//     operator-only (`--by <operator>`), never applied by a worker or
//     coordinator.

const (
	distillSchemaVersion = 1

	distillKindMemory        = "memory"
	distillKindHarnessBead   = "harness_bead"
	distillKindVerifierAllow = "verifier_allow"
	distillKindOperatorPref  = "operator_pref"

	distillStatusPending   = "pending"
	distillStatusApproved  = "approved"
	distillStatusApplied   = "applied"
	distillStatusDismissed = "dismissed"

	distillClassStandard      = 3
	distillClassVerifierAllow = 9
	distillClassOperatorPref  = 9

	distillMaxEvidence     = 10
	distillMaxValueRunes   = 360
	distillMaxSummaryRunes = 140
	distillMaxReasonRunes  = 300
	distillDigestTop       = 5
	distillRefusalLoopMin  = 3
	distillCrossBeadMin    = 2
)

var (
	errDistill                 = errors.New("distill")
	errDistillChanged          = errors.New("proposal changed since confirmation")
	distillIDRE                = regexp.MustCompile(`^dp-[0-9a-f]{12}$`)
	distillLessonKeyRE         = regexp.MustCompile(`^\[([a-z0-9][a-z0-9_-]{1,62})\]\s+(.+)$`)
	distillLessonRE            = regexp.MustCompile(`(?i)^(?:remember|lesson)\s*:\s*(.+)$`)
	distillPrefProposalRE      = regexp.MustCompile(`(?i)^(?:propose_rule|pref_proposal|policy_proposal)\s*:\s*(.+)$`)
	distillPolicyTagRE         = regexp.MustCompile(`\[policy-blocked:\s*([^\]]+)\]`)
	distillCmdWrapRE           = regexp.MustCompile(`(?i)^command\((.+)\)$`)
	distillURLQueryRE          = regexp.MustCompile(`(?i)(https?://[^\s<>"'\x60)?#]+)\?[^\s<>"'\x60)#]+`)
	distillSHARefRE            = regexp.MustCompile(`@[0-9a-f]{7,40}\b`)
	distillHexHashRE           = regexp.MustCompile(`\b[0-9a-f]{12,40}\b`)
	distillPRNumRE             = regexp.MustCompile(`(?i)\bpr\s*#\d+\b`)
	distillRoundNumRE          = regexp.MustCompile(`(?i)\bround\s+\d+/\d+\b`)
	distillRunNumRE            = regexp.MustCompile(`(?i)\brun\s+#?\d+\b`)
	distillRerunNumRE          = regexp.MustCompile(`(?i)\brerun\s+#?\d+\b`)
	distillRunsListRE          = regexp.MustCompile(`(?i)\bruns?\s+\d+(?:\s*,\s*\d+)*\b`)
	distillRatioRE             = regexp.MustCompile(`\b\d+/\d+\b`)
	distillCIRerunCounterRE    = regexp.MustCompile(`(?i)\(\s*\d+/\d+\s*,\s*runs?\s+\d+(?:\s*,\s*\d+)*\s*\)`)
	distillCIExhaustedRE       = regexp.MustCompile(`(?i)\s*\(CI auto-rerun\s+\d+/\d+\s+exhausted\)`)
	distillCIChecksFailPfxRE   = regexp.MustCompile(`(?i)^PR\s*#\d+\s+checks\s+failing:\s*`)
	distillCIFlakeMatchPfxRE   = regexp.MustCompile(`(?i)^matched\s+transient\s+CI\s+flake:\s*`)
	distillCITrailingMoreRE    = regexp.MustCompile(`\s*\(\+\d+\s+more\)$`)
	distillCITrailingParenRE   = regexp.MustCompile(`\s*\([^)]*\)$`)
	distillHousekeepingInboxRE = regexp.MustCompile(`(?i)\b(?:acknowledged|archived|dismissed|cleared)\b.*\binbox\s+item\b|\bmarked\b.*\binbox\s+item\b.*\bdone\b|\binbox\s+item\b[^.;]*\b(?:acknowledged|archived|dismissed|cleared)\b`)
	distillAtHexRE             = regexp.MustCompile(`(?i)\bat\s+[0-9a-f]{7,40}\b`)
	distillAttemptRE           = regexp.MustCompile(`(?i)\battempt\s+\d+(?:/\d+)?\b`)
	distillLineColRE           = regexp.MustCompile(`:\d+(?::\d+)?\b`)
	distillTimestampRE         = regexp.MustCompile(`(?i)\b\d{4}-\d{2}-\d{2}(?:[t ]\d{2}:\d{2}(?::\d{2})?(?:\.\d+)?(?:z|[+-]\d{2}:?\d{2})?)?\b`)
	distillCountRunRE          = regexp.MustCompile(`(?i)\b\d+\s+times?\s+running\b`)
	distillNormKeepRE          = regexp.MustCompile(`[^a-z0-9._/\- ]+`)
	distillSlugStripRE         = regexp.MustCompile(`[^a-z0-9]+`)
)

// DistillAction describes the exact mutation approving a proposal will perform.
type DistillAction struct {
	MemoryKey       string   `json:"memory_key,omitempty"`
	MemoryValue     string   `json:"memory_value,omitempty"`
	BeadTitle       string   `json:"bead_title,omitempty"`
	BeadType        string   `json:"bead_type,omitempty"`
	BeadPriority    int      `json:"bead_priority,omitempty"`
	BeadLabels      []string `json:"bead_labels,omitempty"`
	BeadDescription string   `json:"bead_description,omitempty"`
	AllowCommand    string   `json:"allow_command,omitempty"`
	PrefTarget      string   `json:"pref_target,omitempty"`
	PrefOp          string   `json:"pref_op,omitempty"`
	PrefRule        string   `json:"pref_rule,omitempty"`
	PrefRationale   string   `json:"pref_rationale,omitempty"`
}

// DistillProposal is one durable compounding harness proposal.
type DistillProposal struct {
	ID               string        `json:"id"`
	Kind             string        `json:"kind"`
	Status           string        `json:"status"`
	Class            int           `json:"class"`
	Signal           string        `json:"signal"`
	NormalizedKey    string        `json:"normalized_key"`
	Summary          string        `json:"summary"`
	Occurrences      int           `json:"occurrences"`
	FirstSeen        time.Time     `json:"first_seen"`
	LastSeen         time.Time     `json:"last_seen"`
	SourceBeads      []string      `json:"source_beads,omitempty"`
	Evidence         []string      `json:"evidence,omitempty"`
	SeenFingerprints []string      `json:"seen_fingerprints,omitempty"`
	Action           DistillAction `json:"action"`

	ApprovedAt    time.Time `json:"approved_at,omitzero"`
	ApprovedBy    string    `json:"approved_by,omitempty"`
	ApprovedVia   string    `json:"approved_via,omitempty"`
	AppliedAt     time.Time `json:"applied_at,omitzero"`
	AppliedResult string    `json:"applied_result,omitempty"`
	DismissedAt   time.Time `json:"dismissed_at,omitzero"`
	DismissedBy   string    `json:"dismissed_by,omitempty"`
	DismissedVia  string    `json:"dismissed_via,omitempty"`
	DismissReason string    `json:"dismiss_reason,omitempty"`
}

// DistillStore is the durable JSON backing <state dir>/distill/proposals.json.
type DistillStore struct {
	Version    int               `json:"version"`
	LastScanAt time.Time         `json:"last_scan_at,omitzero"`
	Proposals  []DistillProposal `json:"proposals"`
}

// DistillScanResult summarizes one `quartermaster distill scan` pass.
type DistillScanResult struct {
	Since        time.Time         `json:"since"`
	ScannedAt    time.Time         `json:"scanned_at"`
	New          int               `json:"new"`
	Updated      int               `json:"updated"`
	Skipped      int               `json:"skipped"`
	TotalPending int               `json:"total_pending"`
	Changed      bool              `json:"changed"`
	Proposals    []DistillProposal `json:"proposals"`
	Warnings     []string          `json:"warnings,omitempty"`
}

// DistillApproveResult summarizes one `quartermaster distill approve` action.
type DistillApproveResult struct {
	Proposal      DistillProposal `json:"proposal"`
	Snippet       string          `json:"snippet,omitempty"`
	AppliedConfig bool            `json:"applied_config,omitempty"`
	AlreadyInCfg  bool            `json:"already_in_config,omitempty"`
	Message       string          `json:"message"`
}

// OperatorPrefProposalInput describes an agent- or coordinator-proposed change
// to read-only operator preferences/policy routed into the distill queue.
type OperatorPrefProposalInput struct {
	Target string
	Op     string
	Rule   string
	Reason string
	Bead   string
	By     string
}

// DistillProposeResult summarizes one `quartermaster distill propose` action.
type DistillProposeResult struct {
	Proposal DistillProposal `json:"proposal"`
	Created  bool            `json:"created"`
	Updated  bool            `json:"updated,omitempty"`
	Message  string          `json:"message"`
}

// distillEnv injects external read/write dependencies for deterministic testing.
type distillEnv struct {
	cfg             Config
	listClosed      func(since time.Time) ([]Bead, error)
	listOpen        func() ([]Bead, error)
	listReviewLoops func() ([]ReviewLoopState, error)
	readJournal     func(since time.Time) ([]journalRecord, error)
	readFriction    func(since time.Time) ([]FrictionRecord, error)
	remember        func(key, value string) error
	createBead      func(opts BeadCreateOpts) (Bead, error)
	configPath      func() string
	enforce         func(action string, class int, by string) (string, error)
	journal         func(journalRecord) error
	now             func() time.Time
	getenv          func(string) string
}

func liveDistillEnv(cfg Config) distillEnv {
	bd := Beads{dir: cfg.beadsDir()}
	readBD := cfg.readBeads()
	return distillEnv{
		cfg: cfg,
		listClosed: func(since time.Time) ([]Bead, error) {
			return readBD.list("--status", StatusClosed, "--closed-after", since.UTC().Format(time.RFC3339))
		},
		listOpen:        readBD.NonClosed,
		listReviewLoops: listReviewLoops,
		readJournal:     readJournal,
		readFriction:    readFriction,
		remember:        bd.Remember,
		createBead:      bd.Create,
		configPath:      func() string { return filepath.Join(configDir(), "config.toml") },
		enforce: func(action string, class int, by string) (string, error) {
			return enforceDistillAutonomy(cfg, action, class, by)
		},
		journal: appendJournal,
		now:     time.Now,
		getenv:  os.Getenv,
	}
}

func (e distillEnv) isLayer2() bool {
	if e.getenv != nil {
		return layer2Caller(e.getenv)
	}
	return layer2Caller(os.Getenv)
}

func (e distillEnv) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

func (e distillEnv) cfgPath() string {
	if e.configPath != nil {
		return e.configPath()
	}
	return filepath.Join(configDir(), "config.toml")
}

func (e distillEnv) recordJournal(r journalRecord) {
	if e.journal != nil {
		_ = e.journal(r)
	}
}

func distillDir() string           { return filepath.Join(stateDir(), "distill") }
func distillProposalsPath() string { return filepath.Join(distillDir(), "proposals.json") }

func lockDistill() (func(), error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		return rt.acquireAdvisoryLock(context.Background(), "distill", false, "distill store is busy")
	}
	dir := filepath.Join(runDir(), "locks")
	if err := ensurePrivateDir(dir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "distill.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

func loadDistillStore() (DistillStore, bool, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return DistillStore{}, false, err
	} else if ok {
		sst, found, lerr := rt.distill.Load(context.Background())
		if lerr != nil {
			return DistillStore{}, false, lerr
		}
		if !found {
			return DistillStore{Version: distillSchemaVersion, Proposals: []DistillProposal{}}, false, nil
		}
		out, cerr := storeConvert[DistillStore](sst)
		if cerr != nil {
			return DistillStore{}, false, cerr
		}
		if out.Version == 0 {
			out.Version = distillSchemaVersion
		}
		if out.Proposals == nil {
			out.Proposals = []DistillProposal{}
		}
		return out, true, nil
	}
	p := distillProposalsPath()
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return DistillStore{Version: distillSchemaVersion, Proposals: []DistillProposal{}}, false, nil
	}
	if err != nil {
		return DistillStore{}, false, err
	}
	var st DistillStore
	if err := json.Unmarshal(b, &st); err != nil {
		return DistillStore{}, false, fmt.Errorf("%w: parse %s: %v", errDistill, p, err)
	}
	if st.Version == 0 {
		st.Version = distillSchemaVersion
	}
	if st.Proposals == nil {
		st.Proposals = []DistillProposal{}
	}
	return st, true, nil
}

func saveDistillStore(st DistillStore) error {
	if st.Version == 0 {
		st.Version = distillSchemaVersion
	}
	if st.Proposals == nil {
		st.Proposals = []DistillProposal{}
	}
	sortDistillProposals(st.Proposals)
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		sst, cerr := storeConvert[store.DistillState](st)
		if cerr != nil {
			return cerr
		}
		return rt.distill.Save(context.Background(), sst)
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(distillProposalsPath(), append(b, '\n'))
}

func loadPendingDistillProposals() ([]DistillProposal, error) {
	st, _, err := loadDistillStore()
	if err != nil {
		return nil, err
	}
	out := make([]DistillProposal, 0)
	for _, p := range st.Proposals {
		if p.Status == distillStatusPending {
			out = append(out, p)
		}
	}
	sortDistillProposals(out)
	return out, nil
}

func distillStatusOrder(status string) int {
	switch status {
	case distillStatusPending:
		return 0
	case distillStatusApproved:
		return 1
	case distillStatusApplied:
		return 2
	case distillStatusDismissed:
		return 3
	default:
		return 4
	}
}

func sortDistillProposals(ps []DistillProposal) {
	sort.SliceStable(ps, func(i, j int) bool {
		a, b := ps[i], ps[j]
		if oa, ob := distillStatusOrder(a.Status), distillStatusOrder(b.Status); oa != ob {
			return oa < ob
		}
		if a.Occurrences != b.Occurrences {
			return a.Occurrences > b.Occurrences
		}
		if !a.LastSeen.Equal(b.LastSeen) {
			return a.LastSeen.After(b.LastSeen)
		}
		return a.ID < b.ID
	})
}

// sanitizeDistillText redacts credentials, secrets, tap links, tailnet
// addresses, connection strings, URL query parameters, ANSI escapes, and
// control/bidi characters BEFORE any truncation or persistence.
func sanitizeDistillText(raw string) string {
	s := desktopANSIRe.ReplaceAllString(raw, "")
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	s = desktopTapLabeledRe.ReplaceAllString(s, "[redacted]")
	s = desktopTapURLRe.ReplaceAllString(s, "[redacted]")
	s = desktopTailnetV6URLRe.ReplaceAllString(s, "[redacted]")
	s = desktopTapPathRe.ReplaceAllString(s, " [redacted]")
	s = desktopTailnetAddrRe.ReplaceAllString(s, "[redacted]")
	s = desktopTailnetDNSRe.ReplaceAllString(s, "[redacted]")
	s = desktopConnStringRe.ReplaceAllString(s, "[redacted]")
	s = distillURLQueryRE.ReplaceAllString(s, "$1?[redacted]")
	for _, re := range rpcViewCredentials {
		s = re.ReplaceAllString(s, "[redacted]")
	}
	for _, re := range verifierSecrets {
		s = re.ReplaceAllString(s, "[redacted]")
	}
	for _, re := range desktopExtraSecrets {
		s = re.ReplaceAllString(s, "[redacted]")
	}
	s = strings.Join(strings.Fields(s), " ")
	s = desktopDupRedactedRe.ReplaceAllString(s, "[redacted] ")
	return strings.TrimSpace(s)
}

func sanitizeDistillLine(raw string, maxRunes int) string {
	s := sanitizeDistillText(raw)
	return truncateDesktopLine(s, maxRunes)
}

func distillProposalID(kind, normalizedKey string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + normalizedKey))
	return "dp-" + hex.EncodeToString(sum[:6])
}

func distillFingerprint(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:8])
}

func distillActionHash(p DistillProposal) string {
	b, _ := json.Marshal(struct {
		Kind   string        `json:"kind"`
		Class  int           `json:"class"`
		Action DistillAction `json:"action"`
	}{Kind: p.Kind, Class: p.Class, Action: p.Action})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func distillTapBindingHash(p DistillProposal, applyCfg bool) string {
	sum := sha256.Sum256([]byte(distillActionHash(p) + "|" + strconv.FormatBool(applyCfg)))
	return hex.EncodeToString(sum[:8])
}

// extractCIRerunSignature extracts a concise display label and a stable
// normalized grouping key from journalCIRerun records. It strips AUTO: tags,
// (k/max, run/runs ...) counters, PR/SHA refs, and flake-match detail from the
// grouping key so unrelated jobs never collide while retries 1/2, 2/2, and
// exhausted records for the same failing job group together.
func extractCIRerunSignature(action, rawText, beadID string) (display, norm string) {
	s := sanitizeDistillText(rawText)
	if s == "" || isOnlyRedacted(s) {
		s = strings.TrimSpace(action)
	}
	if s == "" {
		return "ci flake rerun", "ci-rerun"
	}
	s = strings.TrimSpace(autoTag.ReplaceAllString(s, ""))

	if _, after, ok := strings.Cut(s, " — "); ok {
		tail := strings.TrimSpace(after)
		if rest := distillCIFlakeMatchPfxRE.ReplaceAllString(tail, ""); rest != tail {
			display = strings.TrimSpace(rest)
			keySrc := strings.TrimSpace(distillCITrailingMoreRE.ReplaceAllString(display, ""))
			var jobs []string
			for _, part := range strings.Split(keySrc, ";") {
				job := strings.TrimSpace(distillCITrailingParenRE.ReplaceAllString(strings.TrimSpace(part), ""))
				if j := normalizeDistillPhrase(job, beadID); j != "" {
					jobs = append(jobs, j)
				}
			}
			sort.Strings(jobs)
			if len(jobs) > 0 {
				return display, strings.Join(jobs, " ")
			}
		}
		if tail != "" {
			s = tail
		}
	}

	if rest := distillCIChecksFailPfxRE.ReplaceAllString(s, ""); rest != s {
		rest = strings.TrimSpace(distillCIExhaustedRE.ReplaceAllString(rest, ""))
		if rest != "" {
			display = rest
			var jobs []string
			for _, part := range strings.Split(rest, ",") {
				if j := normalizeDistillPhrase(part, beadID); j != "" {
					jobs = append(jobs, j)
				}
			}
			sort.Strings(jobs)
			if len(jobs) > 0 {
				return display, strings.Join(jobs, " ")
			}
		}
	}

	cleaned := distillCIRerunCounterRE.ReplaceAllString(s, "")
	cleaned = distillCIExhaustedRE.ReplaceAllString(cleaned, "")
	cleaned = distillAtHexRE.ReplaceAllString(cleaned, "")
	cleaned = distillRerunNumRE.ReplaceAllString(cleaned, "rerun")
	cleaned = distillRunsListRE.ReplaceAllString(cleaned, "run")
	cleaned = distillRatioRE.ReplaceAllString(cleaned, "")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	display = s
	if cleaned != "" {
		display = cleaned
	}
	norm = normalizeDistillPhrase(cleaned, beadID)
	if norm == "" {
		norm = strings.ToLower(strings.TrimSpace(action))
	}
	if norm == "" {
		norm = "ci-rerun"
	}
	return display, norm
}

func normalizeDistillPhrase(raw, beadID string) string {
	s := strings.ToLower(sanitizeDistillText(raw))
	if s == "" || isOnlyRedacted(s) {
		return ""
	}
	if b := strings.ToLower(strings.TrimSpace(beadID)); b != "" {
		s = strings.ReplaceAll(s, b, "")
	}
	s = distillTimestampRE.ReplaceAllString(s, "")
	s = distillSHARefRE.ReplaceAllString(s, "")
	s = distillHexHashRE.ReplaceAllString(s, "")
	s = distillPRNumRE.ReplaceAllString(s, "pr")
	s = distillRoundNumRE.ReplaceAllString(s, "round")
	s = distillRunNumRE.ReplaceAllString(s, "run")
	s = distillAttemptRE.ReplaceAllString(s, "attempt")
	s = distillCountRunRE.ReplaceAllString(s, "repeatedly")
	s = distillLineColRE.ReplaceAllString(s, "")
	s = distillNormKeepRE.ReplaceAllString(s, " ")
	words := strings.Fields(s)
	if len(words) > 12 {
		words = words[:12]
	}
	out := strings.Join(words, " ")
	if len(out) > 100 {
		out = strings.TrimSpace(out[:100])
	}
	return out
}

func distillSlug(raw string, maxLen int) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.Trim(distillSlugStripRE.ReplaceAllString(s, "-"), "-")
	if maxLen > 0 && len(s) > maxLen {
		s = s[:maxLen]
		if i := strings.LastIndex(s, "-"); i > maxLen/2 {
			s = s[:i]
		}
		s = strings.Trim(s, "-")
	}
	if s == "" {
		return "item"
	}
	return s
}

// distillPrefixedMemoryKey builds a `<prefix>-<slug>` memory key without
// duplicating `<prefix>-` when raw already starts with `<prefix>:` or when the
// slugged body itself begins with `<prefix>-`.
func distillPrefixedMemoryKey(prefix, raw string) string {
	p := strings.Trim(strings.ToLower(strings.TrimSpace(prefix)), "-:")
	body := strings.TrimSpace(raw)
	if p != "" && strings.HasPrefix(strings.ToLower(body), p+":") {
		body = body[len(p)+1:]
	}
	slug := distillSlug(body, 48)
	if p == "" {
		return slug
	}
	if strings.HasPrefix(slug, p+"-") {
		return slug
	}
	if slug == p {
		return p + "-item"
	}
	return p + "-" + slug
}

func distillCrossBeadThreshold(minOcc int) int {
	return max(distillCrossBeadMin, minOcc)
}

func distillRefusalLoopThreshold(minOcc int) int {
	return max(distillRefusalLoopMin, minOcc)
}

// isChecksFailingHousekeepingNote reports whether an AUTO note mentioning
// checks_failing is routine coordinator/inbox housekeeping (e.g. acknowledging,
// archiving, or dismissing an inbox item) rather than genuine repeated failure
// triage or retry loops.
func isChecksFailingHousekeepingNote(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" {
		return true
	}
	if strings.HasPrefix(low, "acknowledged ") || low == "acknowledged" {
		return true
	}
	return distillHousekeepingInboxRE.MatchString(low)
}

// canonicalVerifierAllowCandidate validates and canonicalizes a policy-blocked
// command string into a safe [verifier] allow_commands entry. It fails closed
// for any secret/mutating/shell/forbidden command or flag anywhere in the raw
// command line.
func canonicalVerifierAllowCandidate(raw string) (string, bool) {
	cleaned := sanitizeDistillText(raw)
	if cleaned == "" || strings.Contains(cleaned, "[redacted]") {
		return "", false
	}
	if strings.ContainsAny(cleaned, verifierShellMetaChars) {
		return "", false
	}
	fields := strings.Fields(cleaned)
	if len(fields) == 0 {
		return "", false
	}
	exe := fields[0]
	lowerExe := strings.ToLower(exe)
	if strings.Contains(exe, "*") || !verifierCmdNameRE.MatchString(exe) {
		return "", false
	}
	if verifierHTTPClientExecutables[lowerExe] || verifierForbiddenExecutables[lowerExe] {
		return "", false
	}
	// Pre-scan the entire raw command so no forbidden flag, secret subcommand,
	// mutating verb, or file:// argument can ever be trimmed away.
	for _, tok := range fields[1:] {
		lower := strings.ToLower(tok)
		if strings.HasPrefix(lower, "file://") || strings.HasPrefix(lower, "fileb://") {
			return "", false
		}
		if strings.HasPrefix(tok, "-") {
			flagName, _, _ := strings.Cut(tok, "=")
			if verifierForbiddenFlags[flagName] || verifierForbiddenFlags[strings.ToLower(flagName)] {
				return "", false
			}
			continue
		}
		if verifierSecretCmdTokens[lower] || verifierMutatingVerbs[lower] || hasMutatingVerbPrefix(lower) {
			return "", false
		}
	}
	// Pure read-only executables (dig, nslookup, host, whois) normalize to the
	// bare executable name.
	if verifierPureReadOnlyExecutables[lowerExe] {
		if _, err := parseAllowCommand(lowerExe); err == nil {
			return lowerExe, true
		}
		return "", false
	}
	// Build the minimal canonical read-only command prefix in a single pass:
	// keep scope flags (both "--flag val" and "--flag=val"), stop at the first
	// non-scope runtime flag (e.g. --instance-ids=i-12345), and return as soon
	// as a validated read-only verb is reached so ephemeral resource arguments
	// (such as pod names or zone IDs) are not baked into [verifier] allow_commands.
	prefix := []string{fields[0]}
	for i := 1; i < len(fields); i++ {
		tok := fields[i]
		if strings.HasPrefix(tok, "-") {
			flagName, flagVal, hasEq := strings.Cut(tok, "=")
			if verifierScopeValueFlags[flagName] {
				if hasEq {
					if strings.TrimSpace(flagVal) == "" || strings.Contains(flagVal, "*") || !verifierCmdNameRE.MatchString(flagVal) {
						return "", false
					}
					prefix = append(prefix, tok)
				} else if i+1 < len(fields) {
					val := fields[i+1]
					if strings.HasPrefix(val, "-") || strings.Contains(val, "*") || !verifierCmdNameRE.MatchString(val) {
						return "", false
					}
					prefix = append(prefix, tok, val)
					i++
				} else {
					return "", false
				}
				continue
			}
			// Stop at the first non-scope runtime flag (both --flag val and --flag=val).
			break
		}
		lowerTok := strings.ToLower(tok)
		if tok != "*" && !verifierReadOnlyVerbWildRE.MatchString(lowerTok) && !verifierCmdNameRE.MatchString(tok) {
			break
		}
		prefix = append(prefix, tok)
		if isReadOnlySubcommand(lowerTok) {
			cand := strings.Join(prefix, " ")
			if p, err := parseAllowCommand(cand); err == nil {
				return p.raw, true
			}
		}
	}
	return "", false
}

// distillObs is one deduplicable raw signal observation extracted during scan.
type distillObs struct {
	Fingerprint string
	Bead        string
	At          time.Time
	Evidence    string
}

// distillGroup aggregates observations sharing one deterministic (kind, normalized_key).
type distillGroup struct {
	Kind             string
	Class            int
	Signal           string
	NormalizedKey    string
	Summary          string
	MinThreshold     int
	MinDistinctBeads int
	Action           DistillAction
	Obs              []distillObs
}

type distillCollector struct {
	order  []string
	groups map[string]*distillGroup
}

func newDistillCollector() *distillCollector {
	return &distillCollector{groups: map[string]*distillGroup{}}
}

func (c *distillCollector) add(g distillGroup, obs distillObs) {
	if g.Kind == "" || g.NormalizedKey == "" || obs.Fingerprint == "" {
		return
	}
	id := distillProposalID(g.Kind, g.NormalizedKey)
	existing, ok := c.groups[id]
	if !ok {
		cp := g
		cp.Obs = nil
		c.groups[id] = &cp
		c.order = append(c.order, id)
		existing = &cp
	}
	for _, prev := range existing.Obs {
		if prev.Fingerprint == obs.Fingerprint {
			return
		}
	}
	existing.Obs = append(existing.Obs, obs)
	if g.MinThreshold > 0 && (existing.MinThreshold == 0 || g.MinThreshold < existing.MinThreshold) {
		existing.MinThreshold = g.MinThreshold
	}
	if g.MinDistinctBeads > existing.MinDistinctBeads {
		existing.MinDistinctBeads = g.MinDistinctBeads
	}
}

func beadEffectiveTime(b Bead) time.Time {
	if !b.ClosedAt.IsZero() {
		return b.ClosedAt
	}
	if !b.UpdatedAt.IsZero() {
		return b.UpdatedAt
	}
	return b.CreatedAt
}

func distillHarnessDescription(headline, detail string, sourceBeads, evidence []string, criteria []string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(headline))
	b.WriteString("\n")
	if strings.TrimSpace(detail) != "" {
		b.WriteString("\n")
		b.WriteString(strings.TrimSpace(detail))
		b.WriteString("\n")
	}
	if len(sourceBeads) > 0 {
		b.WriteString("\nSource beads: ")
		b.WriteString(strings.Join(sourceBeads, ", "))
		b.WriteString("\n")
	}
	if len(evidence) > 0 {
		b.WriteString("\nObserved evidence:\n")
		for _, ev := range evidence {
			b.WriteString("- ")
			b.WriteString(ev)
			b.WriteString("\n")
		}
	}
	b.WriteString("\n")
	b.WriteString(acceptHeading)
	b.WriteString("\n")
	for _, cr := range criteria {
		b.WriteString("- ")
		b.WriteString(cr)
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

// extractReviewLoopSignals scans review-loops/*.json for cannot_merge rounds
// with recorded findings that later resolved or merged.
func extractReviewLoopSignals(col *distillCollector, loops []ReviewLoopState, closedByID map[string]Bead, since time.Time) {
	for _, st := range loops {
		if len(st.Rounds) == 0 {
			continue
		}
		closedBead, isClosed := closedByID[st.Bead]
		for idx, r := range st.Rounds {
			if r.Verdict != reviewVerdictCannotMerge || len(r.Findings) == 0 {
				continue
			}
			var resolvedAt time.Time
			hasLaterCanMerge := false
			for j := idx + 1; j < len(st.Rounds); j++ {
				if st.Rounds[j].Verdict == reviewVerdictCanMerge {
					hasLaterCanMerge = true
					if !st.Rounds[j].VerdictAt.IsZero() {
						resolvedAt = st.Rounds[j].VerdictAt
					}
					break
				}
			}
			// A cannot_merge round is resolved only when a strictly later round
			// achieved can_merge or the bead itself closed/merged. Never rely on
			// st.PassedHeadSHA, which reviewloop.go retains across follow-up commits
			// that later receive cannot_merge.
			if !hasLaterCanMerge && !isClosed {
				continue
			}
			if resolvedAt.IsZero() {
				switch {
				case isClosed && !beadEffectiveTime(closedBead).IsZero():
					resolvedAt = beadEffectiveTime(closedBead)
				case !st.UpdatedAt.IsZero():
					resolvedAt = st.UpdatedAt
				case !r.VerdictAt.IsZero():
					resolvedAt = r.VerdictAt
				default:
					resolvedAt = r.RequestedAt
				}
			}
			if !resolvedAt.IsZero() && resolvedAt.Before(since) {
				continue
			}
			for _, f := range r.Findings {
				cleanFile := sanitizeDistillLine(f.File, 120)
				cleanSummary := sanitizeDistillLine(f.Summary, 240)
				cleanCons := sanitizeDistillLine(f.Consequence, 140)
				if cleanSummary == "" || isOnlyRedacted(cleanSummary) {
					continue
				}
				normSummary := normalizeDistillPhrase(cleanSummary, st.Bead)
				if normSummary == "" {
					continue
				}
				normKey := "review:" + normSummary
				if cleanFile != "" && !isOnlyRedacted(cleanFile) {
					normKey = "review:" + strings.ToLower(cleanFile) + ":" + normSummary
				}
				lesson := cleanSummary
				if cleanCons != "" && !isOnlyRedacted(cleanCons) {
					lesson += " — " + cleanCons
				}
				memVal := "Review check: " + lesson
				if cleanFile != "" && !isOnlyRedacted(cleanFile) {
					memVal = fmt.Sprintf("Review check (%s): %s", cleanFile, lesson)
				}
				memVal = truncateDesktopLine(memVal, distillMaxValueRunes)
				summary := fmt.Sprintf("Remember review lesson: %s", truncateDesktopLine(cleanSummary, 90))
				if cleanFile != "" && !isOnlyRedacted(cleanFile) {
					summary = fmt.Sprintf("Remember review lesson (%s): %s", cleanFile, truncateDesktopLine(cleanSummary, 80))
				}
				ev := fmt.Sprintf("%s review round %d (cannot_merge -> resolved): %s", st.Bead, r.Round, sanitizeDistillLine(f.String(), 200))
				col.add(distillGroup{
					Kind:          distillKindMemory,
					Class:         distillClassStandard,
					Signal:        "review_loop",
					NormalizedKey: normKey,
					Summary:       truncateDesktopLine(summary, distillMaxSummaryRunes),
					MinThreshold:  1,
					Action: DistillAction{
						MemoryKey:   distillPrefixedMemoryKey("review", normKey),
						MemoryValue: memVal,
					},
				}, distillObs{
					Fingerprint: distillFingerprint("review", st.Bead, strconv.Itoa(r.Round), r.HeadSHA, normKey),
					Bead:        st.Bead,
					At:          resolvedAt,
					Evidence:    ev,
				})
			}
		}
	}
}

// extractVerifySignals scans VERIFY: fail and VERIFY: unverifiable bead notes
// (plus fallback journalVerify fail and journalVerifyUnverifiable records for
// beads without those notes) into verifier_allow (Class 9) or harness_bead
// (Class 3) candidates.
func extractVerifySignals(col *distillCollector, cfg Config, beads []Bead, journalRecs []journalRecord, since time.Time, minOcc int) {
	alreadyAllowed := make(map[string]bool, len(cfg.Verifier.AllowCommands))
	for _, cmd := range cfg.Verifier.AllowCommands {
		alreadyAllowed[strings.ToLower(strings.TrimSpace(cmd))] = true
	}

	beadsWithVerifyNotes := map[string]bool{}
	for _, b := range beads {
		at := beadEffectiveTime(b)
		if !at.IsZero() && at.Before(since) {
			continue
		}
		lines := noteLines(b.Notes)
		for idx, line := range lines {
			if !strings.HasPrefix(line, "VERIFY: fail") && !strings.HasPrefix(line, "VERIFY: unverifiable") {
				continue
			}
			beadsWithVerifyNotes[b.ID] = true
			extractVerifyFailText(col, alreadyAllowed, b.ID, fmt.Sprintf("note:%d", idx), line, at, minOcc)
		}
	}
	for _, r := range journalRecs {
		if (r.Kind != journalVerify && r.Kind != journalVerifyUnverifiable) || r.Pass || r.At.Before(since) {
			continue
		}
		if r.Bead != "" && beadsWithVerifyNotes[r.Bead] {
			continue
		}
		extractVerifyFailText(col, alreadyAllowed, r.Bead, strconv.FormatInt(r.At.UnixNano(), 10), r.Text, r.At, minOcc)
	}
}

func extractVerifyFailText(col *distillCollector, alreadyAllowed map[string]bool, beadID, sourceTag, rawLine string, at time.Time, minOcc int) {
	cleanLine := sanitizeDistillLine(rawLine, 220)
	if cleanLine == "" || isOnlyRedacted(cleanLine) {
		return
	}
	ev := cleanLine
	if beadID != "" {
		ev = beadID + ": " + cleanLine
	}

	// 1. Extract explicit [policy-blocked: <target>] entries.
	policyTags := distillPolicyTagRE.FindAllStringSubmatch(rawLine, -1)
	seenPolicyTargets := map[string]bool{}
	for _, m := range policyTags {
		target := strings.TrimSpace(m[1])
		if target == "" {
			continue
		}
		lowerTarget := strings.ToLower(target)
		if seenPolicyTargets[lowerTarget] {
			continue
		}
		seenPolicyTargets[lowerTarget] = true
		addPolicyBlockObservation(col, alreadyAllowed, beadID, sourceTag, target, ev, at, minOcc)
	}

	// Fallback heuristic if line mentions policy-blocked without an explicit tag.
	if len(policyTags) == 0 && strings.Contains(strings.ToLower(rawLine), "policy-blocked") {
		if ok, target := detectPolicyBlock(rawLine); ok && target != "" {
			addPolicyBlockObservation(col, alreadyAllowed, beadID, sourceTag, target, ev, at, minOcc)
		}
	}

	// 2. Extract non-policy-blocked failed criteria ("✗ <criterion> — <evidence>").
	for critIdx, part := range strings.Split(rawLine, "✗") {
		if critIdx == 0 {
			continue
		}
		seg := strings.TrimSpace(part)
		if seg == "" {
			continue
		}
		if semi := strings.Index(seg, ";"); semi >= 0 {
			seg = strings.TrimSpace(seg[:semi])
		}
		if strings.HasPrefix(strings.ToLower(seg), "[policy-blocked") {
			continue
		}
		critText, _, _ := strings.Cut(seg, " — ")
		critText = sanitizeDistillLine(critText, 160)
		if critText == "" || isOnlyRedacted(critText) {
			continue
		}
		lowCrit := strings.ToLower(critText)
		if strings.Contains(lowCrit, "no ## acceptance section") || strings.Contains(lowCrit, "returned no passing criteria") {
			continue
		}
		normCrit := normalizeDistillPhrase(critText, beadID)
		if normCrit == "" {
			continue
		}
		normKey := "verifier-fail:" + normCrit
		title := fmt.Sprintf("Harden recurring verifier failure: %s", truncateDesktopLine(critText, 76))
		desc := distillHarnessDescription(
			fmt.Sprintf("Recurring verifier failure observed for criterion %q.", critText),
			"Investigate why this acceptance criterion repeatedly failed verification and add a regression test or harness guard.",
			nil,
			nil,
			[]string{
				"Root cause of the recurring verifier failure is documented and addressed.",
				"A focused automated test or harness check prevents the failure from recurring.",
				"Affected verification passes cleanly.",
			},
		)
		col.add(distillGroup{
			Kind:             distillKindHarnessBead,
			Class:            distillClassStandard,
			Signal:           "verifier_fail",
			NormalizedKey:    normKey,
			Summary:          truncateDesktopLine(title, distillMaxSummaryRunes),
			MinThreshold:     minOcc,
			MinDistinctBeads: distillCrossBeadThreshold(minOcc),
			Action: DistillAction{
				BeadTitle:       truncateDesktopLine(title, 110),
				BeadType:        "task",
				BeadPriority:    2,
				BeadLabels:      []string{"harness", "distill"},
				BeadDescription: desc,
			},
		}, distillObs{
			Fingerprint: distillFingerprint("verify-fail", beadID, sourceTag, normKey),
			Bead:        beadID,
			At:          at,
			Evidence:    ev,
		})
	}
}

func addPolicyBlockObservation(col *distillCollector, alreadyAllowed map[string]bool, beadID, sourceTag, target, ev string, at time.Time, minOcc int) {
	if m := distillCmdWrapRE.FindStringSubmatch(target); len(m) == 2 {
		rawCmd := strings.TrimSpace(m[1])
		if canonCmd, ok := canonicalVerifierAllowCandidate(rawCmd); ok {
			if alreadyAllowed[strings.ToLower(canonCmd)] {
				return
			}
			normKey := "verifier-allow:" + strings.ToLower(canonCmd)
			col.add(distillGroup{
				Kind:             distillKindVerifierAllow,
				Class:            distillClassVerifierAllow,
				Signal:           "verifier_policy",
				NormalizedKey:    normKey,
				Summary:          truncateDesktopLine(fmt.Sprintf("Allow read-only verifier command %q under [verifier] allow_commands", canonCmd), distillMaxSummaryRunes),
				MinThreshold:     minOcc,
				MinDistinctBeads: distillCrossBeadThreshold(minOcc),
				Action: DistillAction{
					AllowCommand: canonCmd,
				},
			}, distillObs{
				Fingerprint: distillFingerprint("verify-allow", beadID, sourceTag, normKey),
				Bead:        beadID,
				At:          at,
				Evidence:    ev,
			})
		}
		// Never emit verifier_allow for commands that fail read-only validation.
		return
	}

	cleanBarrier := sanitizeDistillLine(target, 120)
	if cleanBarrier == "" || isOnlyRedacted(cleanBarrier) {
		return
	}
	normBarrier := normalizeDistillPhrase(cleanBarrier, beadID)
	if normBarrier == "" {
		return
	}
	normKey := "verifier-policy:" + normBarrier
	title := fmt.Sprintf("Review recurring verifier policy block: %s", truncateDesktopLine(cleanBarrier, 72))
	desc := distillHarnessDescription(
		fmt.Sprintf("Verifier checks were repeatedly blocked by policy barrier %q.", cleanBarrier),
		"Determine whether acceptance criteria can be verified with existing read-only tools or require an explicit operator-approved verifier policy update.",
		nil,
		nil,
		[]string{
			"Recurring policy barrier is reviewed and a safe read-only verification strategy is documented.",
			"Any [verifier] policy change is explicitly approved by the operator (Class 9) or avoided via tighter acceptance criteria.",
		},
	)
	col.add(distillGroup{
		Kind:             distillKindHarnessBead,
		Class:            distillClassStandard,
		Signal:           "verifier_policy",
		NormalizedKey:    normKey,
		Summary:          truncateDesktopLine(title, distillMaxSummaryRunes),
		MinThreshold:     minOcc,
		MinDistinctBeads: distillCrossBeadThreshold(minOcc),
		Action: DistillAction{
			BeadTitle:       truncateDesktopLine(title, 110),
			BeadType:        "task",
			BeadPriority:    2,
			BeadLabels:      []string{"harness", "distill"},
			BeadDescription: desc,
		},
	}, distillObs{
		Fingerprint: distillFingerprint("verify-policy", beadID, sourceTag, normKey),
		Bead:        beadID,
		At:          at,
		Evidence:    ev,
	})
}

// extractJournalFrictionSignals extracts circuit-breaker trips, repeated
// cross-bead checks_failing/CI rerun retries, single-bead autonomy refusal
// retry loops, and repeated escalation patterns from journal.jsonl.
func extractJournalFrictionSignals(col *distillCollector, recs []journalRecord, since time.Time, minOcc int) {
	type refusalBucketKey struct {
		bead       string
		act        string
		classLabel string
	}
	type refusalBucket struct {
		group distillGroup
		obs   []distillObs
	}
	var refusalOrder []refusalBucketKey
	refusalBuckets := map[refusalBucketKey]*refusalBucket{}
	refusalMin := distillRefusalLoopThreshold(minOcc)
	crossBeadMin := distillCrossBeadThreshold(minOcc)

	for _, r := range recs {
		if r.At.Before(since) {
			continue
		}
		ts := strconv.FormatInt(r.At.UnixNano(), 10)
		cleanText := sanitizeDistillLine(r.Text, 200)

		switch r.Kind {
		case journalBreaker:
			reason := cleanText
			if reason == "" || isOnlyRedacted(reason) {
				reason = "repeated failed loop"
			}
			norm := normalizeDistillPhrase(reason, r.Bead)
			if norm == "" {
				norm = "loop"
			}
			normKey := "breaker:" + norm
			title := fmt.Sprintf("Prevent circuit-breaker loop: %s", truncateDesktopLine(reason, 76))
			desc := distillHarnessDescription(
				fmt.Sprintf("Autonomy circuit breaker tripped on pattern: %s.", reason),
				"Investigate why the worker or coordinator looped on this step and add a guard, clearer error handling, or test coverage.",
				nil,
				nil,
				[]string{
					"Root cause of the circuit-breaker loop is identified and fixed.",
					"A regression test verifies the loop terminates cleanly instead of repeating.",
				},
			)
			ev := fmt.Sprintf("breaker tripped (%s): %s", r.At.UTC().Format("2006-01-02 15:04Z"), reason)
			if r.Bead != "" {
				ev = r.Bead + " " + ev
			}
			col.add(distillGroup{
				Kind:          distillKindHarnessBead,
				Class:         distillClassStandard,
				Signal:        "breaker",
				NormalizedKey: normKey,
				Summary:       truncateDesktopLine(title, distillMaxSummaryRunes),
				MinThreshold:  1,
				Action: DistillAction{
					BeadTitle:       truncateDesktopLine(title, 110),
					BeadType:        "bug",
					BeadPriority:    2,
					BeadLabels:      []string{"harness", "distill"},
					BeadDescription: desc,
				},
			}, distillObs{
				Fingerprint: distillFingerprint("breaker", r.Bead, ts, normKey),
				Bead:        r.Bead,
				At:          r.At,
				Evidence:    ev,
			})

		case journalCIRerun:
			displaySig, normSig := extractCIRerunSignature(r.Action, r.Text, r.Bead)
			normKey := "checks-failing:" + normSig
			title := fmt.Sprintf("Stabilize recurring CI/check failure: %s", truncateDesktopLine(displaySig, 70))
			desc := distillHarnessDescription(
				fmt.Sprintf("Repeated CI flake reruns / checks_failing retries occurred: %s.", displaySig),
				"Investigate the underlying flaky job or runner failure and stabilize the check or harness retry behavior.",
				nil,
				nil,
				[]string{
					"Root cause of the recurring CI/check failure is identified.",
					"Fix or targeted stabilization test lands and passes cleanly.",
				},
			)
			evText := cleanText
			if evText == "" || isOnlyRedacted(evText) {
				evText = displaySig
			}
			ev := fmt.Sprintf("ci_rerun (%s, %s): %s", r.Action, r.At.UTC().Format("2006-01-02 15:04Z"), evText)
			if r.Bead != "" {
				ev = r.Bead + " " + ev
			}
			col.add(distillGroup{
				Kind:             distillKindHarnessBead,
				Class:            distillClassStandard,
				Signal:           "checks_failing",
				NormalizedKey:    normKey,
				Summary:          truncateDesktopLine(title, distillMaxSummaryRunes),
				MinThreshold:     minOcc,
				MinDistinctBeads: crossBeadMin,
				Action: DistillAction{
					BeadTitle:       truncateDesktopLine(title, 110),
					BeadType:        "task",
					BeadPriority:    2,
					BeadLabels:      []string{"harness", "distill"},
					BeadDescription: desc,
				},
			}, distillObs{
				Fingerprint: distillFingerprint("ci-rerun", r.Bead, ts, r.Action, normKey),
				Bead:        r.Bead,
				At:          r.At,
				Evidence:    ev,
			})

		case journalAuto:
			if r.Action == "ci_rerun" {
				// Already counted via journalCIRerun above.
				continue
			}
			if strings.Contains(strings.ToLower(cleanText), "checks_failing") {
				stripped := strings.TrimSpace(autoTag.ReplaceAllString(cleanText, ""))
				stripped = strings.TrimSpace(strings.TrimPrefix(stripped, "AUTO:"))
				if stripped == "" {
					stripped = cleanText
				}
				if isChecksFailingHousekeepingNote(stripped) {
					continue
				}
				norm := normalizeDistillPhrase(stripped, r.Bead)
				if norm == "" {
					norm = "checks-failing"
				}
				normKey := "checks-failing:" + norm
				title := fmt.Sprintf("Stabilize recurring checks_failing triage: %s", truncateDesktopLine(stripped, 66))
				desc := distillHarnessDescription(
					fmt.Sprintf("Repeated checks_failing auto-triage steps occurred: %s.", stripped),
					"Investigate why checks repeatedly failed and required retries.",
					nil,
					nil,
					[]string{
						"Recurring checks_failing cause is isolated and resolved.",
						"Targeted test verifies stability.",
					},
				)
				ev := fmt.Sprintf("checks_failing (%s): %s", r.At.UTC().Format("2006-01-02 15:04Z"), stripped)
				if r.Bead != "" {
					ev = r.Bead + " " + ev
				}
				col.add(distillGroup{
					Kind:             distillKindHarnessBead,
					Class:            distillClassStandard,
					Signal:           "checks_failing",
					NormalizedKey:    normKey,
					Summary:          truncateDesktopLine(title, distillMaxSummaryRunes),
					MinThreshold:     minOcc,
					MinDistinctBeads: crossBeadMin,
					Action: DistillAction{
						BeadTitle:       truncateDesktopLine(title, 110),
						BeadType:        "task",
						BeadPriority:    2,
						BeadLabels:      []string{"harness", "distill"},
						BeadDescription: desc,
					},
				}, distillObs{
					Fingerprint: distillFingerprint("auto-checks", r.Bead, ts, normKey),
					Bead:        r.Bead,
					At:          r.At,
					Evidence:    ev,
				})
			}

		case journalCheck:
			if r.Pass {
				continue
			}
			// Normal above-level or budget dial refusals across different beads
			// are the autonomy dial working as designed. Only collect refusals
			// per (bead, action, class) and emit them when a single bead hits a
			// retry loop (>= refusalMin within the scan window).
			bead := strings.TrimSpace(r.Bead)
			if bead == "" {
				continue
			}
			act := strings.ToLower(strings.TrimSpace(r.Action))
			if act == "" {
				act = "class-check"
			}
			classLabel := "C?"
			if r.Class >= 0 {
				classLabel = "C" + strconv.Itoa(r.Class)
			}
			normKey := fmt.Sprintf("refusal:%s:%s", act, strings.ToLower(classLabel))
			ev := fmt.Sprintf("%s check refused action=%s %s (%s): %s", bead, act, classLabel, r.At.UTC().Format("2006-01-02 15:04Z"), cleanText)
			obs := distillObs{
				Fingerprint: distillFingerprint("refusal", bead, ts, normKey),
				Bead:        bead,
				At:          r.At,
				Evidence:    ev,
			}
			bk := refusalBucketKey{bead: bead, act: act, classLabel: classLabel}
			b, ok := refusalBuckets[bk]
			if !ok {
				title := fmt.Sprintf("Investigate autonomy refusal loop: %s (%s)", act, classLabel)
				desc := distillHarnessDescription(
					fmt.Sprintf("A single bead repeatedly hit autonomy refusals for action %q at %s in a retry loop.", act, classLabel),
					"Audit why the worker or coordinator kept retrying a refused check instead of stopping for human approval, and tighten prompt instructions, target classification ([autonomy] dev/prod), or retry guards.",
					nil,
					nil,
					[]string{
						"Cause of the repeated same-bead autonomy refusal loop is identified (retry logic, prompt classification, target glob, or budget).",
						"Harness prompt, config documentation, or classification/retry logic is updated with a regression test.",
					},
				)
				b = &refusalBucket{
					group: distillGroup{
						Kind:          distillKindHarnessBead,
						Class:         distillClassStandard,
						Signal:        "refusal",
						NormalizedKey: normKey,
						Summary:       truncateDesktopLine(title, distillMaxSummaryRunes),
						MinThreshold:  refusalMin,
						Action: DistillAction{
							BeadTitle:       truncateDesktopLine(title, 110),
							BeadType:        "task",
							BeadPriority:    2,
							BeadLabels:      []string{"harness", "distill"},
							BeadDescription: desc,
						},
					},
				}
				refusalBuckets[bk] = b
				refusalOrder = append(refusalOrder, bk)
			}
			dup := false
			for _, prev := range b.obs {
				if prev.Fingerprint == obs.Fingerprint {
					dup = true
					break
				}
			}
			if !dup {
				b.obs = append(b.obs, obs)
			}

		case journalStallRetry:
			if r.Pass || (r.Action != "exhausted" && r.Action != "retry_failed") {
				continue
			}
			normKey := "escalation:stall-retry"
			title := "Investigate recurring worker stall retry escalations"
			desc := distillHarnessDescription(
				"Multiple worker stall retries exhausted or failed to nudge within the lookback window.",
				"Inspect ACP/transport stall causes, backoff configuration, and recovery hooks.",
				nil,
				nil,
				[]string{
					"Root cause of recurring stall escalations is identified.",
					"Mitigation or stall-recovery test is added and verified.",
				},
			)
			ev := fmt.Sprintf("stall_retry %s (%s): %s", r.Action, r.At.UTC().Format("2006-01-02 15:04Z"), cleanText)
			if r.Bead != "" {
				ev = r.Bead + " " + ev
			}
			col.add(distillGroup{
				Kind:          distillKindHarnessBead,
				Class:         distillClassStandard,
				Signal:        "escalation",
				NormalizedKey: normKey,
				Summary:       title,
				MinThreshold:  minOcc,
				Action: DistillAction{
					BeadTitle:       title,
					BeadType:        "task",
					BeadPriority:    2,
					BeadLabels:      []string{"harness", "distill"},
					BeadDescription: desc,
				},
			}, distillObs{
				Fingerprint: distillFingerprint("stall-esc", r.Bead, ts, r.Action),
				Bead:        r.Bead,
				At:          r.At,
				Evidence:    ev,
			})

		case journalReview:
			if r.Action != "escalated" {
				continue
			}
			normKey := "escalation:review-loop"
			title := "Reduce recurring review-loop round-cap escalations"
			desc := distillHarnessDescription(
				"Multiple review loops hit max_rounds without converging to can_merge.",
				"Review implementer briefs and reviewer checklists to catch recurring blockers before round 1.",
				nil,
				nil,
				[]string{
					"Common blockers driving review-loop escalations are identified.",
					"Worker or reviewer guidance/checks are tightened and verified.",
				},
			)
			ev := fmt.Sprintf("review escalated (%s): %s", r.At.UTC().Format("2006-01-02 15:04Z"), cleanText)
			if r.Bead != "" {
				ev = r.Bead + " " + ev
			}
			col.add(distillGroup{
				Kind:          distillKindHarnessBead,
				Class:         distillClassStandard,
				Signal:        "escalation",
				NormalizedKey: normKey,
				Summary:       title,
				MinThreshold:  minOcc,
				Action: DistillAction{
					BeadTitle:       title,
					BeadType:        "task",
					BeadPriority:    2,
					BeadLabels:      []string{"harness", "distill"},
					BeadDescription: desc,
				},
			}, distillObs{
				Fingerprint: distillFingerprint("review-esc", r.Bead, ts),
				Bead:        r.Bead,
				At:          r.At,
				Evidence:    ev,
			})

		case journalSchedule:
			if r.Pass || (r.Action != "autonomy_denied" && r.Action != "error") {
				continue
			}
			norm := normalizeDistillPhrase(cleanText, r.Bead)
			if norm == "" {
				norm = r.Action
			}
			normKey := "escalation:schedule:" + norm
			title := fmt.Sprintf("Fix recurring schedule %s: %s", r.Action, truncateDesktopLine(cleanText, 64))
			desc := distillHarnessDescription(
				fmt.Sprintf("Standing schedule evaluation repeatedly hit %s: %s.", r.Action, cleanText),
				"Check schedule autonomy configuration, description_file paths, or dispatch preconditions.",
				nil,
				nil,
				[]string{
					"Underlying schedule failure or denial is resolved.",
					"`quartermaster schedule check --dry-run` passes cleanly.",
				},
			)
			ev := fmt.Sprintf("schedule %s (%s): %s", r.Action, r.At.UTC().Format("2006-01-02 15:04Z"), cleanText)
			if r.Bead != "" {
				ev = r.Bead + " " + ev
			}
			col.add(distillGroup{
				Kind:          distillKindHarnessBead,
				Class:         distillClassStandard,
				Signal:        "escalation",
				NormalizedKey: normKey,
				Summary:       truncateDesktopLine(title, distillMaxSummaryRunes),
				MinThreshold:  minOcc,
				Action: DistillAction{
					BeadTitle:       truncateDesktopLine(title, 110),
					BeadType:        "task",
					BeadPriority:    2,
					BeadLabels:      []string{"harness", "distill"},
					BeadDescription: desc,
				},
			}, distillObs{
				Fingerprint: distillFingerprint("sched-esc", r.Bead, ts, r.Action, norm),
				Bead:        r.Bead,
				At:          r.At,
				Evidence:    ev,
			})
		}
	}

	for _, bk := range refusalOrder {
		b := refusalBuckets[bk]
		if len(b.obs) < refusalMin {
			continue
		}
		for _, obs := range b.obs {
			col.add(b.group, obs)
		}
	}
}

// extractFrictionSignals aggregates recurring harness and environment friction
// entries from <state dir>/friction.jsonl into deterministic harness_bead
// proposals grouped by category + normalized summary. Every field is
// secret-scrubbed before normalization, hashing, or evidence formatting.
func extractFrictionSignals(col *distillCollector, recs []FrictionRecord, since time.Time, minOcc int) {
	for _, r := range recs {
		if r.At.IsZero() || (!since.IsZero() && r.At.Before(since)) {
			continue
		}
		cleanSummary, _ := sanitizeFrictionLine(r.Summary, frictionMaxSummaryRunes)
		if cleanSummary == "" || isOnlyRedacted(cleanSummary) {
			continue
		}
		cleanDetail, _ := sanitizeFrictionLine(r.Detail, frictionMaxDetailRunes)
		if cleanDetail != "" && isOnlyRedacted(cleanDetail) {
			cleanDetail = ""
		}
		cleanTool, _ := sanitizeFrictionLine(r.Tool, frictionMaxToolRunes)
		if cleanTool != "" && isOnlyRedacted(cleanTool) {
			cleanTool = ""
		}

		cat := canonicalFrictionCategory(r.Category)
		cleanBead := strings.TrimSpace(r.Bead)
		if cleanBead != "" && (len(cleanBead) > frictionMaxBeadRunes || !beadName.MatchString(cleanBead)) {
			cleanBead = ""
		}
		cleanRole := strings.ToLower(strings.TrimSpace(r.Role))
		if cleanRole != "" && (len(cleanRole) > frictionMaxRoleRunes || !roleNameRE.MatchString(cleanRole)) {
			cleanRole = ""
		}

		norm := normalizeDistillPhrase(cleanSummary, cleanBead)
		if norm == "" {
			norm = normalizeDistillPhrase(cleanTool, cleanBead)
		}
		if norm == "" {
			continue
		}

		normKey := "friction:" + cat + ":" + norm
		title := fmt.Sprintf("Resolve recurring %s friction: %s", cat, truncateDesktopLine(cleanSummary, 76))
		desc := distillHarnessDescription(
			fmt.Sprintf("Recurring %s friction reported in friction log: %s.", cat, cleanSummary),
			"Investigate the underlying environment, tooling, or harness bottleneck and add a durable fix, guardrail, or documentation update.",
			nil,
			nil,
			[]string{
				fmt.Sprintf("Root cause of the recurring %s friction is identified and resolved.", cat),
				"A regression test, script, or documentation update prevents the friction from recurring.",
			},
		)

		meta := []string{cat}
		if cleanRole != "" {
			meta = append(meta, "role="+cleanRole)
		}
		if cleanTool != "" {
			meta = append(meta, "tool="+cleanTool)
		}
		meta = append(meta, r.At.UTC().Format("2006-01-02 15:04Z"))
		evBody := cleanSummary
		if cleanDetail != "" {
			evBody += " — " + truncateDesktopLine(cleanDetail, 120)
		}
		ev := fmt.Sprintf("friction (%s): %s", strings.Join(meta, ", "), truncateDesktopLine(evBody, 200))
		if cleanBead != "" {
			ev = cleanBead + " " + ev
		}

		ts := strconv.FormatInt(r.At.UnixNano(), 10)
		col.add(distillGroup{
			Kind:          distillKindHarnessBead,
			Class:         distillClassStandard,
			Signal:        "friction",
			NormalizedKey: normKey,
			Summary:       truncateDesktopLine(title, distillMaxSummaryRunes),
			MinThreshold:  minOcc,
			Action: DistillAction{
				BeadTitle:       truncateDesktopLine(title, 110),
				BeadType:        "task",
				BeadPriority:    2,
				BeadLabels:      []string{"harness", "distill"},
				BeadDescription: desc,
			},
		}, distillObs{
			Fingerprint: distillFingerprint("friction", normKey, cleanBead, cleanRole, cleanTool, cleanSummary, cleanDetail, ts),
			Bead:        cleanBead,
			At:          r.At,
			Evidence:    ev,
		})
	}
}

// extractLessonNoteSignals extracts explicit `Remember:` / `LESSON:` notes
// across recently closed beads into candidate `memory` proposals.
func extractLessonNoteSignals(col *distillCollector, closed []Bead, since time.Time) {
	for _, b := range closed {
		at := beadEffectiveTime(b)
		if !at.IsZero() && at.Before(since) {
			continue
		}
		for idx, line := range noteLines(b.Notes) {
			m := distillLessonRE.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			body := strings.TrimSpace(m[1])
			explicitKey := ""
			if km := distillLessonKeyRE.FindStringSubmatch(body); km != nil {
				explicitKey = strings.ToLower(strings.TrimSpace(km[1]))
				body = strings.TrimSpace(km[2])
			}
			cleanBody := sanitizeDistillLine(body, distillMaxValueRunes)
			if cleanBody == "" || isOnlyRedacted(cleanBody) {
				continue
			}
			norm := normalizeDistillPhrase(cleanBody, b.ID)
			if norm == "" && explicitKey == "" {
				continue
			}
			normKey := "lesson:" + norm
			memKey := distillPrefixedMemoryKey("lesson", norm)
			if explicitKey != "" {
				normKey = "lesson:" + explicitKey
				memKey = explicitKey
			}
			ev := fmt.Sprintf("%s: %s", b.ID, truncateDesktopLine(cleanBody, 200))
			col.add(distillGroup{
				Kind:          distillKindMemory,
				Class:         distillClassStandard,
				Signal:        "lesson",
				NormalizedKey: normKey,
				Summary:       truncateDesktopLine("Remember lesson: "+cleanBody, distillMaxSummaryRunes),
				MinThreshold:  1,
				Action: DistillAction{
					MemoryKey:   memKey,
					MemoryValue: cleanBody,
				},
			}, distillObs{
				Fingerprint: distillFingerprint("lesson", b.ID, strconv.Itoa(idx), normKey),
				Bead:        b.ID,
				At:          at,
				Evidence:    ev,
			})
		}
	}
}

func appendUniqueSorted(dst []string, item string) ([]string, bool) {
	item = strings.TrimSpace(item)
	if item == "" || slices.Contains(dst, item) {
		return dst, false
	}
	dst = append(dst, item)
	sort.Strings(dst)
	return dst, true
}

func appendUniqueBounded(dst []string, item string, limit int) ([]string, bool) {
	item = strings.TrimSpace(item)
	if item == "" || slices.Contains(dst, item) {
		return dst, false
	}
	if limit > 0 && len(dst) >= limit {
		return dst, false
	}
	return append(dst, item), true
}

// distillScan runs a read-only extraction pass over review loops, verifier
// failures/policy blocks, journal friction, and explicit closed-bead lesson
// notes, then merges new observations into <state dir>/distill/proposals.json
// with atomic zero-churn writes.
func distillScan(env distillEnv, since time.Time, minOccurrences int) (DistillScanResult, error) {
	if !env.cfg.Distill.enabled() {
		return DistillScanResult{}, fmt.Errorf("%w: disabled in config.toml ([distill] enabled = false)", errDistill)
	}
	now := env.clock()
	if minOccurrences <= 0 {
		minOccurrences = env.cfg.Distill.effectiveMinOccurrences()
	}

	var warnings []string
	var closed, openBeads []Bead
	var loops []ReviewLoopState
	var recs []journalRecord
	var frictionRecs []FrictionRecord

	if env.listClosed != nil {
		got, err := env.listClosed(since)
		if err != nil {
			warnings = append(warnings, "closed beads: "+err.Error())
		} else {
			closed = got
		}
	}
	if env.listOpen != nil {
		got, err := env.listOpen()
		if err != nil {
			warnings = append(warnings, "open beads: "+err.Error())
		} else {
			openBeads = got
		}
	}
	if env.listReviewLoops != nil {
		got, err := env.listReviewLoops()
		if err != nil {
			warnings = append(warnings, "review loops: "+err.Error())
		} else {
			loops = got
		}
	}
	if env.readJournal != nil {
		got, err := env.readJournal(since)
		if err != nil {
			warnings = append(warnings, "journal: "+err.Error())
		} else {
			recs = got
		}
	}
	if env.readFriction != nil {
		got, err := env.readFriction(since)
		if err != nil {
			warnings = append(warnings, "friction: "+err.Error())
		} else {
			frictionRecs = got
		}
	}

	closedByID := make(map[string]Bead, len(closed))
	allBeads := make([]Bead, 0, len(closed)+len(openBeads))
	seenBead := make(map[string]bool, len(closed)+len(openBeads))
	for _, b := range closed {
		closedByID[b.ID] = b
		if !seenBead[b.ID] {
			seenBead[b.ID] = true
			allBeads = append(allBeads, b)
		}
	}
	for _, b := range openBeads {
		if !seenBead[b.ID] {
			seenBead[b.ID] = true
			allBeads = append(allBeads, b)
		}
	}

	col := newDistillCollector()
	extractReviewLoopSignals(col, loops, closedByID, since)
	extractVerifySignals(col, env.cfg, allBeads, recs, since, minOccurrences)
	extractJournalFrictionSignals(col, recs, since, minOccurrences)
	extractFrictionSignals(col, frictionRecs, since, minOccurrences)
	extractLessonNoteSignals(col, closed, since)
	extractOperatorPrefNoteSignals(col, allBeads, since)

	unlock, err := lockDistill()
	if err != nil {
		return DistillScanResult{}, err
	}
	defer unlock()

	store, _, err := loadDistillStore()
	if err != nil {
		return DistillScanResult{}, err
	}
	byID := make(map[string]int, len(store.Proposals))
	for i, p := range store.Proposals {
		byID[p.ID] = i
	}

	res := DistillScanResult{
		Since:     since,
		ScannedAt: now,
		Proposals: []DistillProposal{},
		Warnings:  warnings,
	}

	for _, id := range col.order {
		g := col.groups[id]
		if len(g.Obs) == 0 {
			continue
		}
		threshold := g.MinThreshold
		if threshold <= 0 {
			threshold = minOccurrences
		}

		if idx, exists := byID[id]; exists {
			existing := &store.Proposals[idx]
			// Never re-surface dismissed, applied, or approved proposals.
			if existing.Status != distillStatusPending {
				res.Skipped++
				continue
			}
			updated := false
			for _, obs := range g.Obs {
				if slices.Contains(existing.SeenFingerprints, obs.Fingerprint) {
					continue
				}
				existing.SeenFingerprints = append(existing.SeenFingerprints, obs.Fingerprint)
				existing.Occurrences++
				if !obs.At.IsZero() && (existing.LastSeen.IsZero() || obs.At.After(existing.LastSeen)) {
					existing.LastSeen = obs.At
				}
				if !obs.At.IsZero() && (existing.FirstSeen.IsZero() || obs.At.Before(existing.FirstSeen)) {
					existing.FirstSeen = obs.At
				}
				existing.SourceBeads, _ = appendUniqueSorted(existing.SourceBeads, obs.Bead)
				existing.Evidence, _ = appendUniqueBounded(existing.Evidence, obs.Evidence, distillMaxEvidence)
				updated = true
			}
			if updated {
				sort.Strings(existing.SeenFingerprints)
				if existing.Kind == distillKindHarnessBead {
					existing.Action.BeadDescription = rebuildHarnessDescriptionWithContext(existing.Action.BeadDescription, existing.SourceBeads, existing.Evidence)
				}
				res.Updated++
				res.Changed = true
				res.Proposals = append(res.Proposals, *existing)
			}
			continue
		}

		if len(g.Obs) < threshold {
			continue
		}

		var firstSeen, lastSeen time.Time
		var sourceBeads, evidence, fps []string
		for _, obs := range g.Obs {
			fps = append(fps, obs.Fingerprint)
			if !obs.At.IsZero() {
				if firstSeen.IsZero() || obs.At.Before(firstSeen) {
					firstSeen = obs.At
				}
				if lastSeen.IsZero() || obs.At.After(lastSeen) {
					lastSeen = obs.At
				}
			}
			sourceBeads, _ = appendUniqueSorted(sourceBeads, obs.Bead)
			evidence, _ = appendUniqueBounded(evidence, obs.Evidence, distillMaxEvidence)
		}
		if g.MinDistinctBeads > 0 && len(sourceBeads) < g.MinDistinctBeads {
			continue
		}
		if firstSeen.IsZero() {
			firstSeen = now
		}
		if lastSeen.IsZero() {
			lastSeen = now
		}
		sort.Strings(fps)

		action := g.Action
		if g.Kind == distillKindHarnessBead {
			action.BeadDescription = rebuildHarnessDescriptionWithContext(action.BeadDescription, sourceBeads, evidence)
		}

		p := DistillProposal{
			ID:               id,
			Kind:             g.Kind,
			Status:           distillStatusPending,
			Class:            g.Class,
			Signal:           g.Signal,
			NormalizedKey:    g.NormalizedKey,
			Summary:          g.Summary,
			Occurrences:      len(fps),
			FirstSeen:        firstSeen,
			LastSeen:         lastSeen,
			SourceBeads:      sourceBeads,
			Evidence:         evidence,
			SeenFingerprints: fps,
			Action:           action,
		}
		byID[id] = len(store.Proposals)
		store.Proposals = append(store.Proposals, p)
		res.New++
		res.Changed = true
		res.Proposals = append(res.Proposals, p)
	}

	if res.Changed {
		store.LastScanAt = now
		if err := saveDistillStore(store); err != nil {
			return DistillScanResult{}, err
		}
	}
	for _, p := range store.Proposals {
		if p.Status == distillStatusPending {
			res.TotalPending++
		}
	}
	sortDistillProposals(res.Proposals)
	return res, nil
}

// rebuildHarnessDescriptionWithContext refreshes the Source beads and Observed
// evidence blocks inside a generated harness_bead description without losing
// its headline or ## Acceptance criteria.
func rebuildHarnessDescriptionWithContext(desc string, sourceBeads, evidence []string) string {
	before, after, hasAccept := strings.Cut(desc, "\n"+acceptHeading+"\n")
	if !hasAccept {
		return desc
	}
	// Trim any previously injected Source beads / Observed evidence section.
	head := before
	if idx := strings.Index(head, "\nSource beads:"); idx >= 0 {
		head = head[:idx]
	} else if idx := strings.Index(head, "\nObserved evidence:"); idx >= 0 {
		head = head[:idx]
	}
	head = strings.TrimSpace(head)
	var b strings.Builder
	b.WriteString(head)
	b.WriteString("\n")
	if len(sourceBeads) > 0 {
		b.WriteString("\nSource beads: ")
		b.WriteString(strings.Join(sourceBeads, ", "))
		b.WriteString("\n")
	}
	if len(evidence) > 0 {
		b.WriteString("\nObserved evidence:\n")
		for _, ev := range evidence {
			b.WriteString("- ")
			b.WriteString(ev)
			b.WriteString("\n")
		}
	}
	b.WriteString("\n")
	b.WriteString(acceptHeading)
	b.WriteString("\n")
	b.WriteString(strings.TrimSpace(after))
	return strings.TrimSpace(b.String())
}

func resolveDistillProposalIndex(proposals []DistillProposal, ref string) (int, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return -1, fmt.Errorf("%w: proposal id is required", errDistill)
	}
	for i, p := range proposals {
		if p.ID == ref {
			return i, nil
		}
	}
	if len(ref) >= 6 {
		match := -1
		for i, p := range proposals {
			if strings.HasPrefix(p.ID, ref) {
				if match >= 0 {
					return -1, fmt.Errorf("%w: proposal prefix %q is ambiguous", errDistill, ref)
				}
				match = i
			}
		}
		if match >= 0 {
			return match, nil
		}
	}
	return -1, fmt.Errorf("%w: proposal %q not found", errDistill, ref)
}

// enforceDistillAutonomy enforces impact-class authorization for distill
// mutations:
//   - Class 9 (verifier_allow): STRICTLY operator-only (--by <operator>), never
//     satisfied by any automated actor or lease.
//   - Class 3 (memory, harness_bead, dismiss): operator always passes; other
//     actors require the standing global autonomy level (ignoring global L8
//     leases and respecting autonomy-off) to reach Class 3.
func enforceDistillAutonomy(cfg Config, action string, class int, by string) (string, error) {
	op := cfg.operatorName()
	if cfg.isOperator(by) {
		return "", nil
	}
	if class >= distillClassVerifierAllow {
		return "", fmt.Errorf("%w: %s is Class %d (operator-only); rerun with --by %s", errNotAutonomous, action, class, op)
	}
	s, err := loadAutonomy()
	if err != nil {
		return "", fmt.Errorf("%w: cannot read autonomy state (%v); ask %s, and on their go rerun with --by %s", errNotAutonomous, err, op, op)
	}
	lvl, why, _ := scheduleStandingGlobalLevel(cfg, s)
	if autonomyStopped() && lvl > stopCap {
		lvl, why = stopCap, "autonomy is off (`quartermaster autonomy on`)"
	}
	return cfg.allow("global", by, action, class, lvl, why)
}

func distillActionPreview(p DistillProposal) string {
	switch p.Kind {
	case distillKindMemory:
		return fmt.Sprintf("quartermaster memory set %s %q", p.Action.MemoryKey, p.Action.MemoryValue)
	case distillKindHarnessBead:
		var b strings.Builder
		fmt.Fprintf(&b, "quartermaster task create %q -t %s -p %d", p.Action.BeadTitle, orDefault(p.Action.BeadType, "task"), p.Action.BeadPriority)
		if len(p.Action.BeadLabels) > 0 {
			fmt.Fprintf(&b, " -l %s", strings.Join(p.Action.BeadLabels, ","))
		}
		if p.Action.BeadDescription != "" {
			b.WriteString("\n\n")
			b.WriteString(p.Action.BeadDescription)
		}
		return b.String()
	case distillKindVerifierAllow:
		return formatVerifierAllowSnippet(p.Action.AllowCommand)
	case distillKindOperatorPref:
		target, _ := normalizeOperatorPrefTarget(p.Action.PrefTarget)
		op, _ := normalizeOperatorPrefOp(p.Action.PrefOp)
		snippet := formatOperatorPrefSnippet(target, op, p.Action.PrefRule)
		if r := strings.TrimSpace(p.Action.PrefRationale); r != "" {
			return fmt.Sprintf("# Rationale: %s\n%s", r, snippet)
		}
		return snippet
	default:
		return p.Summary
	}
}

// extractOperatorPrefNoteSignals scans bead notes for explicit
// `PROPOSE_RULE:` / `PREF_PROPOSAL:` / `POLICY_PROPOSAL:` lines and routes
// them exclusively into Class 9 pending `operator_pref` proposals awaiting
// human approval.
func extractOperatorPrefNoteSignals(col *distillCollector, beads []Bead, since time.Time) {
	for _, b := range beads {
		at := beadEffectiveTime(b)
		if !at.IsZero() && at.Before(since) {
			continue
		}
		for idx, line := range noteLines(b.Notes) {
			m := distillPrefProposalRE.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			rawTarget, rawOp, body := parseOperatorPrefRulePrefix(m[1])
			target, op, cleanRule, err := validateOperatorPrefRule(rawTarget, rawOp, body)
			if err != nil {
				continue
			}
			normKey := operatorPrefNormKey(target, op, cleanRule)
			ev := fmt.Sprintf("%s: %s %s %q", b.ID, op, target, truncateDesktopLine(cleanRule, 200))
			col.add(distillGroup{
				Kind:          distillKindOperatorPref,
				Class:         distillClassOperatorPref,
				Signal:        "operator_pref",
				NormalizedKey: normKey,
				Summary:       operatorPrefSummary(target, op, cleanRule),
				MinThreshold:  1,
				Action: DistillAction{
					PrefTarget: target,
					PrefOp:     op,
					PrefRule:   cleanRule,
				},
			}, distillObs{
				Fingerprint: distillFingerprint("operator-pref", b.ID, strconv.Itoa(idx), normKey),
				Bead:        b.ID,
				At:          at,
				Evidence:    ev,
			})
		}
	}
}

// distillProposeOperatorPref enqueues an agent- or coordinator-proposed
// operator preference/policy/rule change strictly into the Class 9 human-
// approval distill queue. It never mutates config.toml or instructions.md.
func distillProposeOperatorPref(env distillEnv, req OperatorPrefProposalInput) (DistillProposeResult, error) {
	if !env.cfg.Distill.enabled() {
		return DistillProposeResult{}, fmt.Errorf("%w: disabled in config.toml ([distill] enabled = false)", errDistill)
	}
	target, op, rule, err := validateOperatorPrefRule(req.Target, req.Op, req.Rule)
	if err != nil {
		return DistillProposeResult{}, err
	}
	reason := sanitizeDistillLine(req.Reason, distillMaxReasonRunes)
	bead := strings.TrimSpace(req.Bead)
	by := strings.TrimSpace(req.By)
	if by == "" {
		by = "coordinator"
	}
	now := env.clock().UTC()

	unlock, err := lockDistill()
	if err != nil {
		return DistillProposeResult{}, err
	}
	defer unlock()

	store, _, err := loadDistillStore()
	if err != nil {
		return DistillProposeResult{}, err
	}

	normKey := operatorPrefNormKey(target, op, rule)
	id := distillProposalID(distillKindOperatorPref, normKey)
	ev := fmt.Sprintf("proposed by %s (%s): %s %s %q", by, now.Format("2006-01-02 15:04Z"), op, target, truncateDesktopLine(rule, 200))
	if bead != "" {
		ev = bead + " " + ev
	}
	if reason != "" {
		ev += " — " + reason
	}

	for i := range store.Proposals {
		if store.Proposals[i].ID != id {
			continue
		}
		existing := &store.Proposals[i]
		if existing.Status != distillStatusPending {
			return DistillProposeResult{}, fmt.Errorf("%w: proposal %s for this preference change is already %s", errDistill, existing.ID, existing.Status)
		}
		existing.Occurrences++
		existing.LastSeen = now
		if existing.FirstSeen.IsZero() {
			existing.FirstSeen = now
		}
		if bead != "" {
			existing.SourceBeads, _ = appendUniqueSorted(existing.SourceBeads, bead)
		}
		existing.Evidence, _ = appendUniqueBounded(existing.Evidence, ev, distillMaxEvidence)
		if existing.Action.PrefRationale == "" && reason != "" {
			existing.Action.PrefRationale = reason
		}
		if err := saveDistillStore(store); err != nil {
			return DistillProposeResult{}, err
		}
		p := *existing
		env.recordJournal(journalRecord{
			At:     now,
			Kind:   journalDistill,
			Bead:   bead,
			Class:  distillClassOperatorPref,
			Action: "propose_operator_pref",
			Pass:   true,
			Text:   formatOperatorPrefAuditLine(p.ID, by, "cli", target, op, rule),
		})
		msg := fmt.Sprintf("updated pending operator_pref proposal %s (Class %d; awaits --by %s approval)", p.ID, distillClassOperatorPref, env.cfg.operatorName())
		return DistillProposeResult{Proposal: p, Updated: true, Message: msg}, nil
	}

	var sourceBeads []string
	if bead != "" {
		sourceBeads = []string{bead}
	}
	p := DistillProposal{
		ID:            id,
		Kind:          distillKindOperatorPref,
		Status:        distillStatusPending,
		Class:         distillClassOperatorPref,
		Signal:        "operator_pref",
		NormalizedKey: normKey,
		Summary:       operatorPrefSummary(target, op, rule),
		Occurrences:   1,
		FirstSeen:     now,
		LastSeen:      now,
		SourceBeads:   sourceBeads,
		Evidence:      []string{ev},
		Action: DistillAction{
			PrefTarget:    target,
			PrefOp:        op,
			PrefRule:      rule,
			PrefRationale: reason,
		},
	}
	store.Proposals = append(store.Proposals, p)
	if err := saveDistillStore(store); err != nil {
		return DistillProposeResult{}, err
	}
	env.recordJournal(journalRecord{
		At:     now,
		Kind:   journalDistill,
		Bead:   bead,
		Class:  distillClassOperatorPref,
		Action: "propose_operator_pref",
		Pass:   true,
		Text:   formatOperatorPrefAuditLine(p.ID, by, "cli", target, op, rule),
	})
	msg := fmt.Sprintf("queued operator_pref proposal %s (Class %d; awaits --by %s approval)", p.ID, distillClassOperatorPref, env.cfg.operatorName())
	return DistillProposeResult{Proposal: p, Created: true, Message: msg}, nil
}

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func formatVerifierAllowSnippet(cmd string) string {
	return fmt.Sprintf("[verifier]\nmode = \"live-readonly\"\nallow_commands = [%q]\n", cmd)
}

// distillApprove approves (and applies) a proposal by id.
func distillApprove(env distillEnv, ref, by, via string, applyConfig bool) (DistillApproveResult, error) {
	return distillApproveChecked(env, ref, by, via, applyConfig, "")
}

// distillApproveChecked behaves like distillApprove and, when
// expectedBindingHash is non-empty, atomically verifies under lockDistill()
// that the reloaded proposal is still pending and matches expectedBindingHash
// (including live verifier config eligibility for verifier_allow).
func distillApproveChecked(env distillEnv, ref, by, via string, applyConfig bool, expectedBindingHash string) (DistillApproveResult, error) {
	res, err := distillApproveCheckedOnce(env, ref, by, via, applyConfig, expectedBindingHash)
	// A proposal is a decision only when [distill] decisions puts it in the
	// queue; otherwise there is nothing in the ledger to answer.
	if err == nil && env.cfg.Distill.Decisions {
		noteDecisionAnswered(decisionOutcome{Kind: decisionKindProposal, Subject: res.Proposal.ID, Answer: "approved", By: cmp.Or(strings.TrimSpace(by), "coordinator"), Via: cmp.Or(strings.TrimSpace(via), "cli")})
	}
	return res, err
}

func distillApproveCheckedOnce(env distillEnv, ref, by, via string, applyConfig bool, expectedBindingHash string) (DistillApproveResult, error) {
	if strings.TrimSpace(by) == "" {
		by = "coordinator"
	}
	if strings.TrimSpace(via) == "" {
		via = "cli"
	}
	now := env.clock()

	unlock, err := lockDistill()
	if err != nil {
		return DistillApproveResult{}, err
	}
	defer unlock()

	store, _, err := loadDistillStore()
	if err != nil {
		return DistillApproveResult{}, err
	}
	idx, err := resolveDistillProposalIndex(store.Proposals, ref)
	if err != nil {
		return DistillApproveResult{}, err
	}
	p := store.Proposals[idx]

	if expectedBindingHash != "" {
		if p.Status != distillStatusPending {
			return DistillApproveResult{}, fmt.Errorf("%w: proposal %s is no longer pending (%s)", errDistillChanged, p.ID, p.Status)
		}
		curApply := false
		if p.Kind == distillKindVerifierAllow {
			curApply, _ = verifierAllowConfigEligible(env.cfgPath())
			applyConfig = curApply
		}
		if distillTapBindingHash(p, curApply) != expectedBindingHash {
			return DistillApproveResult{}, fmt.Errorf("%w: proposal %s or verifier eligibility changed since confirmation", errDistillChanged, p.ID)
		}
	}

	switch p.Status {
	case distillStatusDismissed:
		return DistillApproveResult{}, fmt.Errorf("%w: proposal %s was dismissed", errDistill, p.ID)
	case distillStatusApplied:
		return DistillApproveResult{}, fmt.Errorf("%w: proposal %s was already applied (%s)", errDistill, p.ID, p.AppliedResult)
	case distillStatusApproved:
		if !((p.Kind == distillKindVerifierAllow || p.Kind == distillKindOperatorPref) && applyConfig) {
			return DistillApproveResult{}, fmt.Errorf("%w: proposal %s is already approved", errDistill, p.ID)
		}
	case distillStatusPending:
	default:
		return DistillApproveResult{}, fmt.Errorf("%w: proposal %s has unexpected status %q", errDistill, p.ID, p.Status)
	}

	if applyConfig && p.Kind != distillKindVerifierAllow && p.Kind != distillKindOperatorPref {
		return DistillApproveResult{}, fmt.Errorf("%w: --apply-config only applies to verifier_allow and operator_pref proposals", errDistill)
	}

	// Enforce impact class strictly.
	if p.Kind == distillKindVerifierAllow || p.Kind == distillKindOperatorPref {
		// Class 9 verifier_allow and operator_pref are STRICTLY operator-only
		// regardless of env.enforce overrides and are always refused under Layer 2.
		if !env.cfg.isOperator(by) || env.isLayer2() {
			op := env.cfg.operatorName()
			detail := p.Action.AllowCommand
			if p.Kind == distillKindOperatorPref {
				detail = p.Action.PrefRule
			}
			env.recordJournal(journalRecord{
				At:     now,
				Kind:   journalDistill,
				Class:  distillClassVerifierAllow,
				Action: "approve",
				Pass:   false,
				Text:   fmt.Sprintf("refused %s %s by %s (operator-only; value=%q)", p.Kind, p.ID, by, detail),
			})
			return DistillApproveResult{}, fmt.Errorf("%w: %s proposal %s is Class %d (operator-only); rerun with --by %s", errNotAutonomous, p.Kind, p.ID, distillClassVerifierAllow, op)
		}
	} else {
		enforcer := env.enforce
		if enforcer == nil {
			enforcer = func(action string, class int, actor string) (string, error) {
				return enforceDistillAutonomy(env.cfg, action, class, actor)
			}
		}
		if _, err := enforcer("distill approve "+p.Kind, distillClassStandard, by); err != nil {
			env.recordJournal(journalRecord{
				At:     now,
				Kind:   journalDistill,
				Class:  distillClassStandard,
				Action: "approve",
				Pass:   false,
				Text:   fmt.Sprintf("refused %s %s by %s: %v", p.Kind, p.ID, by, err),
			})
			return DistillApproveResult{}, err
		}
	}

	switch p.Kind {
	case distillKindMemory:
		if env.remember == nil {
			return DistillApproveResult{}, fmt.Errorf("%w: remember handler unavailable", errDistill)
		}
		if err := env.remember(p.Action.MemoryKey, p.Action.MemoryValue); err != nil {
			return DistillApproveResult{}, fmt.Errorf("%w: memory set %q: %v", errDistill, p.Action.MemoryKey, err)
		}
		p.Status = distillStatusApplied
		p.ApprovedAt = now
		p.ApprovedBy = by
		p.ApprovedVia = via
		p.AppliedAt = now
		p.AppliedResult = "stored memory " + p.Action.MemoryKey
		store.Proposals[idx] = p
		if err := saveDistillStore(store); err != nil {
			return DistillApproveResult{}, err
		}
		msg := fmt.Sprintf("approved and applied %s: stored memory %q", p.ID, p.Action.MemoryKey)
		env.recordJournal(journalRecord{
			At:     now,
			Kind:   journalDistill,
			Class:  distillClassStandard,
			Action: "apply_memory",
			Pass:   true,
			Text:   fmt.Sprintf("%s by %s via %s: key=%s", p.ID, by, via, p.Action.MemoryKey),
		})
		return DistillApproveResult{Proposal: p, Message: msg}, nil

	case distillKindHarnessBead:
		if env.createBead == nil {
			return DistillApproveResult{}, fmt.Errorf("%w: bead create handler unavailable", errDistill)
		}
		created, err := env.createBead(BeadCreateOpts{
			Title:       p.Action.BeadTitle,
			Type:        orDefault(p.Action.BeadType, "task"),
			Priority:    p.Action.BeadPriority,
			Labels:      slices.Clone(p.Action.BeadLabels),
			Description: p.Action.BeadDescription,
		})
		if err != nil {
			return DistillApproveResult{}, fmt.Errorf("%w: task create: %v", errDistill, err)
		}
		p.Status = distillStatusApplied
		p.ApprovedAt = now
		p.ApprovedBy = by
		p.ApprovedVia = via
		p.AppliedAt = now
		p.AppliedResult = "created bead " + created.ID
		store.Proposals[idx] = p
		if err := saveDistillStore(store); err != nil {
			return DistillApproveResult{}, err
		}
		msg := fmt.Sprintf("approved and applied %s: created bead %s (%s)", p.ID, created.ID, p.Action.BeadTitle)
		env.recordJournal(journalRecord{
			At:     now,
			Kind:   journalDistill,
			Bead:   created.ID,
			Class:  distillClassStandard,
			Action: "apply_bead",
			Pass:   true,
			Text:   fmt.Sprintf("%s by %s via %s: created %s", p.ID, by, via, created.ID),
		})
		return DistillApproveResult{Proposal: p, Message: msg}, nil

	case distillKindVerifierAllow:
		cmd := strings.TrimSpace(p.Action.AllowCommand)
		if _, err := parseAllowCommand(cmd); err != nil {
			return DistillApproveResult{}, fmt.Errorf("%w: unsafe verifier_allow command %q: %v", errDistill, cmd, err)
		}
		snippet := formatVerifierAllowSnippet(cmd)
		if !applyConfig {
			p.Status = distillStatusApproved
			p.ApprovedAt = now
			p.ApprovedBy = by
			p.ApprovedVia = via
			store.Proposals[idx] = p
			if err := saveDistillStore(store); err != nil {
				return DistillApproveResult{}, err
			}
			msg := fmt.Sprintf("approved verifier_allow %s (Class 9, snippet only; pass --apply-config --by %s to update config.toml):\n%s", p.ID, by, snippet)
			env.recordJournal(journalRecord{
				At:     now,
				Kind:   journalDistill,
				Class:  distillClassVerifierAllow,
				Action: "approve_verifier_allow",
				Pass:   true,
				Text:   fmt.Sprintf("%s by %s via %s: approved verifier_allow command %q (snippet only)", p.ID, by, via, cmd),
			})
			return DistillApproveResult{Proposal: p, Snippet: snippet, Message: msg}, nil
		}

		already, err := applyVerifierAllowConfig(env.cfgPath(), cmd)
		if err != nil {
			env.recordJournal(journalRecord{
				At:     now,
				Kind:   journalDistill,
				Class:  distillClassVerifierAllow,
				Action: "apply_verifier_allow",
				Pass:   false,
				Text:   fmt.Sprintf("%s by %s via %s: failed adding %q to config.toml: %v", p.ID, by, via, cmd, err),
			})
			return DistillApproveResult{}, fmt.Errorf("%w: update config.toml: %v", errDistill, err)
		}
		p.Status = distillStatusApplied
		if p.ApprovedAt.IsZero() {
			p.ApprovedAt = now
		}
		p.ApprovedBy = by
		p.ApprovedVia = via
		p.AppliedAt = now
		if already {
			p.AppliedResult = fmt.Sprintf("already present in [verifier] allow_commands: %q", cmd)
		} else {
			p.AppliedResult = fmt.Sprintf("added %q to [verifier] allow_commands", cmd)
		}
		store.Proposals[idx] = p
		if err := saveDistillStore(store); err != nil {
			return DistillApproveResult{}, err
		}
		msg := fmt.Sprintf("approved and applied %s (Class 9): %s in %s", p.ID, p.AppliedResult, env.cfgPath())
		env.recordJournal(journalRecord{
			At:     now,
			Kind:   journalDistill,
			Class:  distillClassVerifierAllow,
			Action: "apply_verifier_allow",
			Pass:   true,
			Text:   fmt.Sprintf("%s by %s via %s: %s", p.ID, by, via, p.AppliedResult),
		})
		return DistillApproveResult{
			Proposal:      p,
			Snippet:       snippet,
			AppliedConfig: true,
			AlreadyInCfg:  already,
			Message:       msg,
		}, nil

	case distillKindOperatorPref:
		return approveOperatorPrefProposal(env, &store, idx, by, via, applyConfig, now)

	default:
		return DistillApproveResult{}, fmt.Errorf("%w: unknown proposal kind %q", errDistill, p.Kind)
	}
}

func approveOperatorPrefProposal(env distillEnv, store *DistillStore, idx int, by, via string, applyConfig bool, now time.Time) (DistillApproveResult, error) {
	p := store.Proposals[idx]
	target, opKind, rule, err := validateOperatorPrefRule(p.Action.PrefTarget, p.Action.PrefOp, p.Action.PrefRule)
	if err != nil {
		return DistillApproveResult{}, err
	}
	snippet := formatOperatorPrefSnippet(target, opKind, rule)
	if !applyConfig {
		p.Status = distillStatusApproved
		p.ApprovedAt = now
		p.ApprovedBy = by
		p.ApprovedVia = via
		store.Proposals[idx] = p
		if err := saveDistillStore(*store); err != nil {
			return DistillApproveResult{}, err
		}
		dest := "config.toml"
		if target == operatorPrefTargetInstructions {
			dest = "instructions.md"
		}
		msg := fmt.Sprintf("approved operator_pref %s (Class %d, snippet only; pass --apply-config --by %s to update %s):\n%s", p.ID, distillClassOperatorPref, by, dest, snippet)
		env.recordJournal(journalRecord{
			At:     now,
			Kind:   journalDistill,
			Class:  distillClassOperatorPref,
			Action: "approve_operator_pref",
			Pass:   true,
			Text:   formatOperatorPrefAuditLine(p.ID, by, via, target, opKind, rule) + " (snippet only)",
		})
		return DistillApproveResult{Proposal: p, Snippet: snippet, Message: msg}, nil
	}

	already, err := applyOperatorPrefConfig(env.cfg, env.cfgPath(), OperatorPrefChange{
		Target: target,
		Op:     opKind,
		Rule:   rule,
	}, by, env.isLayer2())
	if err != nil {
		env.recordJournal(journalRecord{
			At:     now,
			Kind:   journalDistill,
			Class:  distillClassOperatorPref,
			Action: "apply_operator_pref",
			Pass:   false,
			Text:   fmt.Sprintf("%s: failed: %v", formatOperatorPrefAuditLine(p.ID, by, via, target, opKind, rule), err),
		})
		return DistillApproveResult{}, fmt.Errorf("%w: update operator preferences: %v", errDistill, err)
	}
	p.Status = distillStatusApplied
	if p.ApprovedAt.IsZero() {
		p.ApprovedAt = now
	}
	p.ApprovedBy = by
	p.ApprovedVia = via
	p.AppliedAt = now
	destPath := env.cfgPath()
	if target == operatorPrefTargetInstructions {
		destPath = filepath.Join(filepath.Dir(env.cfgPath()), "instructions.md")
	}
	p.AppliedResult = formatOperatorPrefAppliedResult(target, opKind, rule, already)
	store.Proposals[idx] = p
	if err := saveDistillStore(*store); err != nil {
		return DistillApproveResult{}, err
	}
	msg := fmt.Sprintf("approved and applied %s (Class %d): %s in %s", p.ID, distillClassOperatorPref, p.AppliedResult, destPath)
	env.recordJournal(journalRecord{
		At:     now,
		Kind:   journalDistill,
		Class:  distillClassOperatorPref,
		Action: "apply_operator_pref",
		Pass:   true,
		Text:   fmt.Sprintf("%s by %s via %s: %s", p.ID, by, via, p.AppliedResult),
	})
	return DistillApproveResult{
		Proposal:      p,
		Snippet:       snippet,
		AppliedConfig: true,
		AlreadyInCfg:  already,
		Message:       msg,
	}, nil
}

func formatOperatorPrefAppliedResult(target, opKind, rule string, already bool) string {
	switch {
	case already && opKind == operatorPrefOpAdd:
		return fmt.Sprintf("already present in %s: %q", target, rule)
	case already && opKind == operatorPrefOpRemove:
		return fmt.Sprintf("already absent from %s: %q", target, rule)
	case opKind == operatorPrefOpRemove:
		return fmt.Sprintf("removed %q from %s", rule, target)
	default:
		return fmt.Sprintf("added %q to %s", rule, target)
	}
}

// distillDismiss marks a proposal permanently dismissed so future scans skip it.
func distillDismiss(env distillEnv, ref, reason, by, via string) (DistillProposal, error) {
	return distillDismissChecked(env, ref, reason, by, via, "")
}

// distillDismissChecked behaves like distillDismiss and, when
// expectedBindingHash is non-empty, atomically verifies under lockDistill()
// that the reloaded proposal is still pending and matches expectedBindingHash.
func distillDismissChecked(env distillEnv, ref, reason, by, via, expectedBindingHash string) (DistillProposal, error) {
	p, err := distillDismissCheckedOnce(env, ref, reason, by, via, expectedBindingHash)
	if err == nil && env.cfg.Distill.Decisions {
		noteDecisionAnswered(decisionOutcome{Kind: decisionKindProposal, Subject: p.ID, Answer: "dismissed", By: cmp.Or(strings.TrimSpace(by), "coordinator"), Via: cmp.Or(strings.TrimSpace(via), "cli")})
	}
	return p, err
}

func distillDismissCheckedOnce(env distillEnv, ref, reason, by, via, expectedBindingHash string) (DistillProposal, error) {
	if strings.TrimSpace(by) == "" {
		by = "coordinator"
	}
	if strings.TrimSpace(via) == "" {
		via = "cli"
	}
	now := env.clock()

	enforcer := env.enforce
	if enforcer == nil {
		enforcer = func(action string, class int, actor string) (string, error) {
			return enforceDistillAutonomy(env.cfg, action, class, actor)
		}
	}
	if _, err := enforcer("distill dismiss", distillClassStandard, by); err != nil {
		env.recordJournal(journalRecord{
			At:     now,
			Kind:   journalDistill,
			Class:  distillClassStandard,
			Action: "dismiss",
			Pass:   false,
			Text:   fmt.Sprintf("refused dismiss %s by %s: %v", ref, by, err),
		})
		return DistillProposal{}, err
	}

	unlock, err := lockDistill()
	if err != nil {
		return DistillProposal{}, err
	}
	defer unlock()

	store, _, err := loadDistillStore()
	if err != nil {
		return DistillProposal{}, err
	}
	idx, err := resolveDistillProposalIndex(store.Proposals, ref)
	if err != nil {
		return DistillProposal{}, err
	}
	p := store.Proposals[idx]
	if p.Kind == distillKindOperatorPref && (!env.cfg.isOperator(by) || env.isLayer2()) {
		op := env.cfg.operatorName()
		env.recordJournal(journalRecord{
			At:     now,
			Kind:   journalDistill,
			Class:  distillClassOperatorPref,
			Action: "dismiss",
			Pass:   false,
			Text:   fmt.Sprintf("refused dismiss operator_pref %s by %s (operator-only)", p.ID, by),
		})
		return DistillProposal{}, fmt.Errorf("%w: operator_pref proposal %s is Class %d (operator-only); rerun with --by %s", errNotAutonomous, p.ID, distillClassOperatorPref, op)
	}
	if expectedBindingHash != "" {
		if p.Status != distillStatusPending {
			return DistillProposal{}, fmt.Errorf("%w: proposal %s is no longer pending (%s)", errDistillChanged, p.ID, p.Status)
		}
		if distillTapBindingHash(p, false) != expectedBindingHash {
			return DistillProposal{}, fmt.Errorf("%w: proposal %s changed since confirmation", errDistillChanged, p.ID)
		}
	}
	switch p.Status {
	case distillStatusApplied:
		return DistillProposal{}, fmt.Errorf("%w: proposal %s was already applied and cannot be dismissed", errDistill, p.ID)
	case distillStatusDismissed:
		return DistillProposal{}, fmt.Errorf("%w: proposal %s is already dismissed", errDistill, p.ID)
	}

	cleanReason := sanitizeDistillLine(reason, distillMaxReasonRunes)
	p.Status = distillStatusDismissed
	p.DismissedAt = now
	p.DismissedBy = by
	p.DismissedVia = via
	p.DismissReason = cleanReason
	store.Proposals[idx] = p
	if err := saveDistillStore(store); err != nil {
		return DistillProposal{}, err
	}

	note := fmt.Sprintf("dismissed %s by %s via %s", p.ID, by, via)
	if cleanReason != "" {
		note += ": " + cleanReason
	}
	dismissClass := p.Class
	if dismissClass <= 0 {
		dismissClass = distillClassStandard
	}
	env.recordJournal(journalRecord{
		At:     now,
		Kind:   journalDistill,
		Class:  dismissClass,
		Action: "dismiss",
		Pass:   true,
		Text:   note,
	})
	return p, nil
}

// hasTopLevelVerifierKey reports whether src declares any top-level dotted or
// inline `verifier` key outside a `[verifier]` table header.
func hasTopLevelVerifierKey(src string) bool {
	currentTable := ""
	for pos := 0; pos < len(src); {
		lineStart := pos
		lineEnd := nextLineEnd(src, pos)
		trimmed := strings.TrimLeft(src[lineStart:lineEnd], " \t")
		if trimmed == "" || trimmed[0] == '#' || trimmed[0] == '\n' || trimmed[0] == '\r' {
			pos = lineEnd
			continue
		}
		if trimmed[0] == '[' {
			if tablePath, ok := parseTOMLTableHeader(trimmed); ok {
				currentTable = tablePath
			}
			pos = lineEnd
			continue
		}
		eqRel := findTOMLEquals(src[lineStart:lineEnd])
		if eqRel < 0 {
			pos = lineEnd
			continue
		}
		stmtEnd := scanTOMLValueEnd(src, lineStart+eqRel+1)
		if currentTable == "" {
			keyParts := splitTOMLKeyPath(strings.TrimSpace(src[lineStart : lineStart+eqRel]))
			if len(keyParts) >= 1 && keyParts[0] == "verifier" {
				return true
			}
		}
		pos = stmtEnd
	}
	return false
}

// verifierAllowConfigEligible reports whether configPath on disk currently
// configures [verifier] mode = "live-readonly" with a compatible backend
// (claude or agy, no custom command) and no conflicting top-level verifier
// keys so allow_commands can be auto-applied safely.
func verifierAllowConfigEligible(cfgPath string) (bool, string) {
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		return false, "config.toml could not be read: " + err.Error()
	}
	src := string(b)
	cfg := defaultConfig()
	if _, err := toml.Decode(src, &cfg); err != nil {
		return false, "config.toml failed to parse: " + err.Error()
	}
	if hasTopLevelVerifierKey(src) {
		return false, "config.toml declares top-level verifier.* or inline verifier keys; move verifier settings under a [verifier] table to apply automatically"
	}
	if cfg.Verifier.Backend == "pi" {
		return false, "[verifier] backend = \"pi\" is filesystem-only and does not support allow_commands"
	}
	if len(cfg.Verifier.Command) > 0 {
		return false, "[verifier] custom command cannot be combined with allow_commands"
	}
	if !cfg.Verifier.isLiveReadOnly() {
		return false, fmt.Sprintf("[verifier] mode = \"live-readonly\" is required to apply allow_commands (currently %q)", cfg.Verifier.effectiveMode())
	}
	return true, ""
}

// applyVerifierAllowConfig validates cmd, surgically updates [verifier]
// allow_commands in cfgPath preserving formatting/comments/permissions, verifies
// a full TOML round-trip decode and VerifierConfig.validate() BEFORE atomic
// rename, and returns whether cmd was already present.
func applyVerifierAllowConfig(cfgPath, cmd string) (bool, error) {
	cmd = strings.TrimSpace(cmd)
	if _, err := parseAllowCommand(cmd); err != nil {
		return false, err
	}
	fi, err := os.Stat(cfgPath)
	if err != nil {
		return false, err
	}
	mode := fi.Mode().Perm()
	rawBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		return false, err
	}
	src := string(rawBytes)

	existing := defaultConfig()
	if _, err := toml.Decode(src, &existing); err != nil {
		return false, fmt.Errorf("existing config.toml failed to parse: %w", err)
	}
	if existing.Verifier.Backend == "pi" {
		return false, errors.New("[verifier] backend = \"pi\" is filesystem-only and cannot use allow_commands")
	}
	if len(existing.Verifier.Command) > 0 {
		return false, errors.New("[verifier] custom command cannot be combined with allow_commands")
	}
	if !existing.Verifier.isLiveReadOnly() {
		return false, fmt.Errorf("[verifier] allow_commands requires mode = \"live-readonly\" in %s (currently %q); enable mode = \"live-readonly\" explicitly before applying", cfgPath, existing.Verifier.effectiveMode())
	}
	for _, cur := range existing.Verifier.AllowCommands {
		if strings.TrimSpace(cur) == cmd {
			return true, nil
		}
	}

	wantList := append(slices.Clone(existing.Verifier.AllowCommands), cmd)
	updated, err := updateVerifierAllowCommandsTOML(src, wantList)
	if err != nil {
		return false, err
	}

	// Mandatory TOML round-trip parse + verifier validation BEFORE atomic rename.
	checkCfg := defaultConfig()
	if _, err := toml.Decode(updated, &checkCfg); err != nil {
		return false, fmt.Errorf("updated config.toml failed round-trip TOML parse: %w", err)
	}
	if err := checkCfg.Verifier.validate(); err != nil {
		return false, fmt.Errorf("updated config.toml failed [verifier] validation: %w", err)
	}
	if !slices.Equal(checkCfg.Verifier.AllowCommands, wantList) {
		return false, errors.New("updated config.toml did not produce expected [verifier] allow_commands (check for conflicting dotted keys)")
	}

	if err := writeAtomicMode(cfgPath, []byte(updated), mode); err != nil {
		return false, err
	}
	return false, nil
}

// updateVerifierAllowCommandsTOML surgically replaces or inserts
// `allow_commands` under `[verifier]` while preserving comments, formatting,
// and unrelated tables/keys.
func updateVerifierAllowCommandsTOML(src string, cmds []string) (string, error) {
	formatted := formatTOMLStringArray("allow_commands", cmds)
	currentTable := ""
	inVerifier := false
	foundVerifier := false
	verifierHeaderEnd := -1
	verifierSectionEnd := len(src)
	var keySpan *byteSpan

	for pos := 0; pos < len(src); {
		lineStart := pos
		lineEnd := nextLineEnd(src, pos)
		trimmed := strings.TrimLeft(src[lineStart:lineEnd], " \t")
		if trimmed == "" || trimmed[0] == '#' || trimmed[0] == '\n' || trimmed[0] == '\r' {
			pos = lineEnd
			continue
		}
		if trimmed[0] == '[' {
			tablePath, ok := parseTOMLTableHeader(trimmed)
			if ok {
				if inVerifier {
					verifierSectionEnd = lineStart
					inVerifier = false
				}
				currentTable = tablePath
				if tablePath == "verifier" {
					inVerifier = true
					foundVerifier = true
					verifierHeaderEnd = lineEnd
					verifierSectionEnd = len(src)
				}
			}
			pos = lineEnd
			continue
		}
		eqRel := findTOMLEquals(src[lineStart:lineEnd])
		if eqRel < 0 {
			pos = lineEnd
			continue
		}
		stmtEnd := scanTOMLValueEnd(src, lineStart+eqRel+1)
		keyParts := splitTOMLKeyPath(strings.TrimSpace(src[lineStart : lineStart+eqRel]))
		if currentTable == "" && len(keyParts) >= 1 && keyParts[0] == "verifier" {
			return "", errors.New("conflicting top-level verifier key in config.toml; declare verifier settings under a [verifier] table")
		}
		if inVerifier {
			if len(keyParts) == 1 && keyParts[0] == "allow_commands" {
				s := byteSpan{start: lineStart, end: stmtEnd}
				keySpan = &s
			}
		}
		pos = stmtEnd
	}

	if !foundVerifier {
		var b strings.Builder
		b.WriteString(src)
		if len(src) > 0 {
			if !strings.HasSuffix(src, "\n") {
				b.WriteByte('\n')
			}
			if !strings.HasSuffix(b.String(), "\n\n") {
				b.WriteByte('\n')
			}
		}
		b.WriteString("[verifier]\n")
		b.WriteString(formatted)
		return b.String(), nil
	}

	if keySpan != nil {
		return src[:keySpan.start] + formatted + src[keySpan.end:], nil
	}
	insertAt := trimTrailingBlankLines(src, verifierHeaderEnd, verifierSectionEnd)
	prefix := ""
	if insertAt > 0 && src[insertAt-1] != '\n' {
		prefix = "\n"
	}
	return src[:insertAt] + prefix + formatted + src[insertAt:], nil
}

const distillUsage = "usage: quartermaster distill scan [--since 7d] [--min-occurrences N] [--json] | propose --rule TEXT [--target coordinator_rules|instructions] [--op add|remove] [--reason R] [--bead ID] [--by WHO] [--json] | list [--status pending|approved|dismissed|applied|all] [--json] | show <id> [--json] | approve <id> [--by WHO] [--apply-config] [--json] | dismiss <id> [--reason R] [--by WHO] [--json]"

func distillCmd(cfg Config, env distillEnv, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(distillUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "scan":
		fs := flag.NewFlagSet("distill scan", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		sinceFlag := fs.String("since", "", "lookback window (Nh, Nd, or YYYY-MM-DD; default [distill] window_days)")
		minOccFlag := fs.Int("min-occurrences", 0, "override [distill] min_occurrences threshold")
		jsonFlag := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return err
		}
		if len(pos) != 0 {
			return errors.New("usage: quartermaster distill scan [--since 7d] [--min-occurrences N] [--json]")
		}
		minOccSet := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "min-occurrences" {
				minOccSet = true
			}
		})
		if minOccSet && *minOccFlag <= 0 {
			return errors.New("--min-occurrences must be >= 1")
		}
		now := env.clock()
		var since time.Time
		if strings.TrimSpace(*sinceFlag) != "" {
			since, err = parseSince(*sinceFlag, now)
			if err != nil {
				return err
			}
		} else {
			since = now.AddDate(0, 0, -cfg.Distill.effectiveWindowDays())
		}
		res, err := distillScan(env, since, *minOccFlag)
		if err != nil {
			return err
		}
		if *jsonFlag {
			return writeDistillJSON(out, res)
		}
		for _, w := range res.Warnings {
			fmt.Fprintf(out, "warning: %s\n", w)
		}
		fmt.Fprintf(out, "distill scan since %s: %d new, %d updated, %d skipped, %d pending\n",
			res.Since.Format("2006-01-02 15:04"), res.New, res.Updated, res.Skipped, res.TotalPending)
		for _, p := range res.Proposals {
			fmt.Fprintf(out, "  %s [%s C%d %dx] %s\n", p.ID, p.Kind, p.Class, p.Occurrences, p.Summary)
		}
		return nil

	case "propose":
		fs := flag.NewFlagSet("distill propose", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		ruleFlag := fs.String("rule", "", "proposed operator rule or instruction text (single line; required)")
		targetFlag := fs.String("target", operatorPrefTargetRules, "preference target: coordinator_rules or instructions")
		opFlag := fs.String("op", operatorPrefOpAdd, "operation: add or remove")
		reasonFlag := fs.String("reason", "", "optional rationale for why the operator should consider this change")
		beadFlag := fs.String("bead", "", "optional source bead id")
		byFlag := fs.String("by", "coordinator", "proposing actor (proposals always wait for operator approval)")
		jsonFlag := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return err
		}
		if len(pos) != 0 || strings.TrimSpace(*ruleFlag) == "" {
			return errors.New("usage: quartermaster distill propose --rule TEXT [--target coordinator_rules|instructions] [--op add|remove] [--reason R] [--bead ID] [--by WHO] [--json]")
		}
		res, err := distillProposeOperatorPref(env, OperatorPrefProposalInput{
			Target: *targetFlag,
			Op:     *opFlag,
			Rule:   *ruleFlag,
			Reason: *reasonFlag,
			Bead:   *beadFlag,
			By:     *byFlag,
		})
		if err != nil {
			return err
		}
		if *jsonFlag {
			return writeDistillJSON(out, res)
		}
		fmt.Fprintln(out, res.Message)
		return nil

	case "list":
		fs := flag.NewFlagSet("distill list", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		statusFlag := fs.String("status", distillStatusPending, "filter status: pending, approved, dismissed, applied, or all")
		jsonFlag := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return err
		}
		if len(pos) != 0 {
			return errors.New("usage: quartermaster distill list [--status pending|approved|dismissed|applied|all] [--json]")
		}
		status := strings.ToLower(strings.TrimSpace(*statusFlag))
		switch status {
		case distillStatusPending, distillStatusApproved, distillStatusDismissed, distillStatusApplied, "all":
		default:
			return fmt.Errorf("unknown --status %q (want pending, approved, dismissed, applied, or all)", *statusFlag)
		}
		store, _, err := loadDistillStore()
		if err != nil {
			return err
		}
		filtered := make([]DistillProposal, 0)
		for _, p := range store.Proposals {
			if status == "all" || p.Status == status {
				filtered = append(filtered, p)
			}
		}
		sortDistillProposals(filtered)
		if *jsonFlag {
			return writeDistillJSON(out, filtered)
		}
		if len(filtered) == 0 {
			if status == "all" {
				fmt.Fprintln(out, "No distill proposals.")
			} else {
				fmt.Fprintf(out, "No %s distill proposals.\n", status)
			}
			return nil
		}
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tKIND\tCLASS\tSTATUS\tCOUNT\tBEADS\tSUMMARY")
		for _, p := range filtered {
			fmt.Fprintf(tw, "%s\t%s\tC%d\t%s\t%dx\t%d\t%s\n",
				p.ID, p.Kind, p.Class, p.Status, p.Occurrences, len(p.SourceBeads), truncateDesktopLine(p.Summary, 80))
		}
		return tw.Flush()

	case "show":
		fs := flag.NewFlagSet("distill show", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		jsonFlag := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("usage: quartermaster distill show <id> [--json]")
		}
		store, _, err := loadDistillStore()
		if err != nil {
			return err
		}
		idx, err := resolveDistillProposalIndex(store.Proposals, pos[0])
		if err != nil {
			return err
		}
		p := store.Proposals[idx]
		preview := distillActionPreview(p)
		if *jsonFlag {
			return writeDistillJSON(out, struct {
				DistillProposal
				ActionPreview string `json:"action_preview"`
			}{DistillProposal: p, ActionPreview: preview})
		}
		fmt.Fprintf(out, "ID:             %s\n", p.ID)
		fmt.Fprintf(out, "Kind:           %s\n", p.Kind)
		classDesc := fmt.Sprintf("C%d", p.Class)
		if p.Kind == distillKindVerifierAllow || p.Kind == distillKindOperatorPref {
			classDesc += " (operator-only; requires --by " + cfg.operatorName() + ")"
		}
		fmt.Fprintf(out, "Class:          %s\n", classDesc)
		fmt.Fprintf(out, "Status:         %s\n", p.Status)
		fmt.Fprintf(out, "Signal:         %s\n", p.Signal)
		fmt.Fprintf(out, "Normalized key: %s\n", p.NormalizedKey)
		fmt.Fprintf(out, "Occurrences:    %d (first %s, last %s)\n",
			p.Occurrences, p.FirstSeen.UTC().Format(time.RFC3339), p.LastSeen.UTC().Format(time.RFC3339))
		fmt.Fprintf(out, "Summary:        %s\n", p.Summary)
		if len(p.SourceBeads) > 0 {
			fmt.Fprintf(out, "Source beads:   %s\n", strings.Join(p.SourceBeads, ", "))
		}
		if p.ApprovedBy != "" {
			fmt.Fprintf(out, "Approved:       by %s via %s at %s\n", p.ApprovedBy, p.ApprovedVia, p.ApprovedAt.UTC().Format(time.RFC3339))
		}
		if p.AppliedResult != "" {
			fmt.Fprintf(out, "Applied:        %s (%s)\n", p.AppliedResult, p.AppliedAt.UTC().Format(time.RFC3339))
		}
		if p.DismissedBy != "" {
			fmt.Fprintf(out, "Dismissed:      by %s via %s at %s", p.DismissedBy, p.DismissedVia, p.DismissedAt.UTC().Format(time.RFC3339))
			if p.DismissReason != "" {
				fmt.Fprintf(out, " — %s", p.DismissReason)
			}
			fmt.Fprintln(out)
		}
		if len(p.Evidence) > 0 {
			fmt.Fprintln(out, "\nEvidence:")
			for _, ev := range p.Evidence {
				fmt.Fprintf(out, "  - %s\n", ev)
			}
		}
		fmt.Fprintf(out, "\nAction on approve:\n%s\n", indentLines(preview, "  "))
		return nil

	case "approve":
		fs := flag.NewFlagSet("distill approve", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		byFlag := fs.String("by", "coordinator", "who approved (coordinator or configured operator; verifier_allow and operator_pref require operator)")
		applyConfigFlag := fs.Bool("apply-config", false, "for verifier_allow or operator_pref proposals (operator-only): update config.toml/instructions.md after validation")
		jsonFlag := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("usage: quartermaster distill approve <id> [--by WHO] [--apply-config] [--json]")
		}
		res, err := distillApprove(env, pos[0], *byFlag, "cli", *applyConfigFlag)
		if err != nil {
			return err
		}
		if *jsonFlag {
			return writeDistillJSON(out, res)
		}
		fmt.Fprintln(out, strings.TrimRight(res.Message, "\n"))
		return nil

	case "dismiss":
		fs := flag.NewFlagSet("distill dismiss", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		reasonFlag := fs.String("reason", "", "optional reason for permanently dismissing this proposal")
		byFlag := fs.String("by", "coordinator", "who dismissed (coordinator or configured operator)")
		jsonFlag := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("usage: quartermaster distill dismiss <id> [--reason R] [--by WHO] [--json]")
		}
		p, err := distillDismiss(env, pos[0], *reasonFlag, *byFlag, "cli")
		if err != nil {
			return err
		}
		if *jsonFlag {
			return writeDistillJSON(out, p)
		}
		if p.DismissReason != "" {
			fmt.Fprintf(out, "dismissed %s (%s)\n", p.ID, p.DismissReason)
		} else {
			fmt.Fprintf(out, "dismissed %s\n", p.ID)
		}
		return nil

	default:
		return fmt.Errorf("unknown distill command %q (%s)", sub, distillUsage)
	}
}

func indentLines(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}

func writeDistillJSON(out io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = out.Write(append(b, '\n'))
	return err
}

// `quartermaster distill`, documented in main.go's usage text.
func init() {
	registerCommand(registeredCommand{Name: "distill", documented: true, Run: func(env commandEnv, args []string) error {
		return distillCmd(env.Cfg, liveDistillEnv(env.Cfg), args, env.Stdout)
	}})
}
