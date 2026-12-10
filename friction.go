package main

import (
	"bufio"
	"bytes"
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
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Non-blocking harness and environment friction reporting:
//
// `quartermaster friction` (CLI) and `qm_report_friction` (MCP) append
// secret-scrubbed structured JSONL records to <state dir>/friction.jsonl
// with 0600 permissions and bounded field lengths. Reporting never blocks,
// prompts, or mutates task authority, and feeds deterministic `harness_bead`
// aggregation in `quartermaster distill scan`.

const (
	frictionSchemaVersion = 1
	frictionFileName      = "friction.jsonl"

	frictionCategoryEnv     = "env"
	frictionCategoryTooling = "tooling"
	frictionCategoryHarness = "harness"
	frictionCategoryDocs    = "docs"
	frictionCategoryCI      = "ci"
	frictionCategoryOther   = "other"

	frictionMaxSummaryRunes  = 240
	frictionMaxDetailRunes   = 600
	frictionMaxToolRunes     = 120
	frictionMaxBeadRunes     = 64
	frictionMaxRoleRunes     = 64
	frictionMaxLineBytes     = 1 << 20
	frictionDefaultListLimit = 50
)

var (
	frictionCategories = []string{
		frictionCategoryEnv,
		frictionCategoryTooling,
		frictionCategoryHarness,
		frictionCategoryDocs,
		frictionCategoryCI,
		frictionCategoryOther,
	}

	frictionCurlUserRE    = regexp.MustCompile(`(?i)(?:--user(?:=|\s+)|-u\s+)(?:"[^"\r\n]*:[^"\r\n]*"|'[^'\r\n]*:[^'\r\n]*'|[^\s:"'\r\n]+:[^\s,;&"'\r\n]+)`)
	frictionExtraTokensRE = regexp.MustCompile(`\b(?:xoxe-[A-Za-z0-9-]+|sk-ant-[A-Za-z0-9_-]{10,}|sk-proj-[A-Za-z0-9_-]{10,}|gh[pousr]_[A-Za-z0-9_]{4,}|github_pat_[A-Za-z0-9_]{4,})\b`)
)

func init() {
	registerCommand(registeredCommand{
		Name:  "friction",
		Usage: "[--category C] [--summary TEXT | TEXT] | list ...   record or list non-blocking harness/env friction (quartermaster friction help)",
		Run:   func(env commandEnv, args []string) error { return frictionCmd(liveFrictionCmdEnv(env), args) },
	})
}

func isFrictionInvocation(args []string) bool {
	return len(args) > 0 && args[0] == "friction"
}

const frictionUsage = `usage:
  quartermaster friction [--category env|tooling|harness|docs|ci|other] [--summary TEXT | TEXT...] [--detail TEXT] [--tool NAME] [--bead ID] [--role ROLE] [--json]
  quartermaster friction list [--since 7d] [--category C] [--bead ID] [--limit N] [--json]

Record or list non-blocking harness, tooling, and environment friction entries
persisted with secret redaction to <state dir>/friction.jsonl for downstream
` + "`quartermaster distill scan`" + ` aggregation.
`

// FrictionRecord is one secret-scrubbed JSONL entry persisted in friction.jsonl.
type FrictionRecord struct {
	Version     int       `json:"v"`
	At          time.Time `json:"at"`
	Category    string    `json:"category"`
	Summary     string    `json:"summary"`
	Detail      string    `json:"detail,omitempty"`
	Tool        string    `json:"tool,omitempty"`
	Bead        string    `json:"bead,omitempty"`
	Role        string    `json:"role,omitempty"`
	Source      string    `json:"source,omitempty"`
	Fingerprint string    `json:"fingerprint"`
}

// FrictionInput carries caller-provided friction report fields before
// validation, secret scrubbing, and persistence.
type FrictionInput struct {
	Category string
	Summary  string
	Detail   string
	Tool     string
	Bead     string
	Role     string
	Source   string
	At       time.Time
}

type frictionValidationError struct {
	Field   string
	Message string
}

func (e *frictionValidationError) Error() string { return e.Message }

type frictionCmdEnv struct {
	StateDir string
	Stdout   io.Writer
	Getenv   func(string) string
	Now      func() time.Time
}

func liveFrictionCmdEnv(env commandEnv) frictionCmdEnv {
	return frictionCmdEnv{
		Stdout: env.Stdout,
		Getenv: env.Getenv,
		Now:    time.Now,
	}
}

func (e frictionCmdEnv) stateRoot() string {
	if strings.TrimSpace(e.StateDir) != "" {
		return e.StateDir
	}
	return stateDir()
}

func (e frictionCmdEnv) clock() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e frictionCmdEnv) getenv(k string) string {
	if e.Getenv != nil {
		return e.Getenv(k)
	}
	return os.Getenv(k)
}

func frictionPathInDir(stateRoot string) string {
	if strings.TrimSpace(stateRoot) == "" {
		stateRoot = stateDir()
	}
	return filepath.Join(stateRoot, frictionFileName)
}

func frictionPath() string { return frictionPathInDir(stateDir()) }

func isValidFrictionCategory(cat string) bool {
	return slices.Contains(frictionCategories, cat)
}

func canonicalFrictionCategory(raw string) string {
	c := strings.ToLower(strings.TrimSpace(raw))
	if isValidFrictionCategory(c) {
		return c
	}
	return frictionCategoryOther
}

// sanitizeFrictionText redacts credentials, tokens, headers, cookies, PEM
// private keys, credentialed URLs, URL query strings, tap/tailnet addresses,
// CLI credential flags, ANSI escapes, and control/bidi characters BEFORE any
// truncation or persistence. Returns the scrubbed single-line text and whether
// any content was redacted.
func sanitizeFrictionText(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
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
	baseline := strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	if baseline == "" {
		return "", false
	}

	s = rePEMBlock.ReplaceAllString(s, "[redacted]")
	s = desktopTapLabeledRe.ReplaceAllString(s, "[redacted]")
	s = desktopTapURLRe.ReplaceAllString(s, "[redacted]")
	s = desktopTailnetV6URLRe.ReplaceAllString(s, "[redacted]")
	s = desktopTapPathRe.ReplaceAllString(s, " [redacted]")
	s = desktopTailnetAddrRe.ReplaceAllString(s, "[redacted]")
	s = desktopTailnetDNSRe.ReplaceAllString(s, "[redacted]")
	s = desktopConnStringRe.ReplaceAllString(s, "[redacted]")
	s = reURLUserInfo.ReplaceAllString(s, "${1}[redacted]@")
	s = distillURLQueryRE.ReplaceAllString(s, "$1?[redacted]")

	s = reAuthHeader.ReplaceAllString(s, "${1}[redacted]")
	s = reCookieHeader.ReplaceAllString(s, "${1}[redacted]")
	s = reBearerToken.ReplaceAllString(s, "${1}[redacted]")
	s = reCLISecretFlag.ReplaceAllString(s, "${1}[redacted]")
	s = frictionCurlUserRE.ReplaceAllString(s, "[redacted]")

	s = reKnownTokens.ReplaceAllString(s, "[redacted]")
	s = reJWTToken.ReplaceAllString(s, "[redacted]")
	s = frictionExtraTokensRE.ReplaceAllString(s, "[redacted]")
	for _, re := range rpcViewCredentials {
		s = re.ReplaceAllString(s, "[redacted]")
	}
	for _, re := range verifierSecrets {
		s = re.ReplaceAllString(s, "[redacted]")
	}
	for _, re := range desktopExtraSecrets {
		s = re.ReplaceAllString(s, "[redacted]")
	}
	s = reKVSecret.ReplaceAllString(s, "${1}[redacted]")

	s = strings.Join(strings.Fields(s), " ")
	s = desktopDupRedactedRe.ReplaceAllString(s, "[redacted] ")
	s = strings.TrimSpace(s)
	return s, s != baseline
}

func sanitizeFrictionLine(raw string, maxRunes int) (string, bool) {
	s, redacted := sanitizeFrictionText(raw)
	return truncateDesktopLine(s, maxRunes), redacted
}

func frictionNormalizedSummary(summary, tool, bead string) string {
	if norm := normalizeDistillPhrase(summary, bead); norm != "" {
		return norm
	}
	if norm := normalizeDistillPhrase(tool, bead); norm != "" {
		return norm
	}
	return distillSlug(summary, 64)
}

func frictionPatternFingerprint(category, normSummary string) string {
	sum := sha256.Sum256([]byte("friction\x00" + category + "\x00" + normSummary))
	return "fr-" + hex.EncodeToString(sum[:6])
}

// recordFrictionInDir validates, secret-scrubs, bounds, fingerprints, and
// non-blockingly appends one friction entry to <stateRoot>/friction.jsonl.
func recordFrictionInDir(stateRoot string, in FrictionInput) (FrictionRecord, bool, error) {
	cat := strings.ToLower(strings.TrimSpace(in.Category))
	if cat == "" {
		if in.Source == "cli" {
			cat = frictionCategoryOther
		} else {
			return FrictionRecord{}, false, &frictionValidationError{
				Field:   "category",
				Message: fmt.Sprintf("category is required (allowed: %s)", strings.Join(frictionCategories, ", ")),
			}
		}
	}
	if !isValidFrictionCategory(cat) {
		return FrictionRecord{}, false, &frictionValidationError{
			Field:   "category",
			Message: fmt.Sprintf("invalid friction category %q (allowed: %s)", in.Category, strings.Join(frictionCategories, ", ")),
		}
	}

	bead := strings.TrimSpace(in.Bead)
	if bead != "" && (len(bead) > frictionMaxBeadRunes || !beadName.MatchString(bead)) {
		return FrictionRecord{}, false, &frictionValidationError{
			Field:   "bead",
			Message: fmt.Sprintf("invalid bead id %q", in.Bead),
		}
	}

	role := strings.TrimSpace(in.Role)
	if role != "" && (len(role) > frictionMaxRoleRunes || !roleNameRE.MatchString(role)) {
		return FrictionRecord{}, false, &frictionValidationError{
			Field:   "role",
			Message: fmt.Sprintf("invalid role %q", in.Role),
		}
	}

	summary, sumRedacted := sanitizeFrictionLine(in.Summary, frictionMaxSummaryRunes)
	if summary == "" || isOnlyRedacted(summary) {
		return FrictionRecord{}, sumRedacted, &frictionValidationError{
			Field:   "summary",
			Message: "friction summary is required and must contain non-secret text",
		}
	}

	detail, detailRedacted := sanitizeFrictionLine(in.Detail, frictionMaxDetailRunes)
	if detail != "" && isOnlyRedacted(detail) {
		detail = ""
	}

	tool, toolRedacted := sanitizeFrictionLine(in.Tool, frictionMaxToolRunes)
	if tool != "" && isOnlyRedacted(tool) {
		tool = ""
	}

	at := in.At
	if at.IsZero() {
		at = time.Now()
	}
	at = at.UTC()

	norm := frictionNormalizedSummary(summary, tool, bead)
	rec := FrictionRecord{
		Version:     frictionSchemaVersion,
		At:          at,
		Category:    cat,
		Summary:     summary,
		Detail:      detail,
		Tool:        tool,
		Bead:        bead,
		Role:        role,
		Source:      strings.TrimSpace(in.Source),
		Fingerprint: frictionPatternFingerprint(cat, norm),
	}

	if filepath.Clean(stateRoot) == filepath.Clean(stateDir()) {
		if rt, ok, rerr := openRuntimePG(context.Background()); rerr != nil {
			return FrictionRecord{}, false, rerr
		} else if ok {
			srec, cerr := storeConvert[store.FrictionRecord](rec)
			if cerr != nil {
				return FrictionRecord{}, false, cerr
			}
			if aerr := rt.friction.AppendRaw(context.Background(), srec); aerr != nil {
				return FrictionRecord{}, false, aerr
			}
			return rec, sumRedacted || detailRedacted || toolRedacted, nil
		}
	}

	b, err := json.Marshal(rec)
	if err != nil {
		return FrictionRecord{}, false, err
	}
	if err := appendFrictionJSONL(frictionPathInDir(stateRoot), b); err != nil {
		return FrictionRecord{}, false, err
	}
	return rec, sumRedacted || detailRedacted || toolRedacted, nil
}

// appendFrictionJSONL appends one bounded JSON line with 0600 permissions
// using O_APPEND and zero blocking locks or external calls.
func appendFrictionJSONL(path string, line []byte) error {
	if bytes.ContainsAny(line, "\r\n") {
		return errors.New("friction record contains embedded newline")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	payload := make([]byte, len(line)+1)
	copy(payload, line)
	payload[len(line)] = '\n'
	_, err = f.Write(payload)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// readFrictionFromDir reads friction entries at or after since in file order.
// Blank, malformed, timeless, or oversized lines are skipped so a damaged line
// never blocks reading or distillation of valid entries.
func readFrictionFromDir(stateRoot string, since time.Time) ([]FrictionRecord, error) {
	if filepath.Clean(stateRoot) == filepath.Clean(stateDir()) {
		if rt, ok, rerr := openRuntimePG(context.Background()); rerr != nil {
			return nil, rerr
		} else if ok {
			list, lerr := rt.friction.List(context.Background(), store.FrictionFilter{Since: since})
			if lerr != nil {
				return nil, lerr
			}
			if len(list) == 0 {
				return nil, nil
			}
			return storeConvert[[]FrictionRecord](list)
		}
	}
	f, err := os.Open(frictionPathInDir(stateRoot))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []FrictionRecord
	br := bufio.NewReaderSize(f, 64*1024)
	for {
		line, tooLong, eof, rerr := readBoundedMCPLine(br, frictionMaxLineBytes)
		if rerr != nil {
			return out, rerr
		}
		if !tooLong {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var r FrictionRecord
				if json.Unmarshal(trimmed, &r) == nil && !r.At.IsZero() && (since.IsZero() || !r.At.Before(since)) {
					out = append(out, r)
				}
			}
		}
		if eof {
			break
		}
	}
	return out, nil
}

func readFriction(since time.Time) ([]FrictionRecord, error) {
	return readFrictionFromDir(stateDir(), since)
}

func inferFrictionRoleFromEnv(getenv func(string) string) string {
	if role := strings.ToLower(strings.TrimSpace(getenv("QUARTERMASTER_ROLE"))); role != "" && len(role) <= frictionMaxRoleRunes && roleNameRE.MatchString(role) {
		return role
	}
	layer := strings.TrimSpace(getenv(layerEnv))
	if layer == "" {
		layer = strings.TrimSpace(getenv(layerEnvLegacy))
	}
	switch layer {
	case layerExec:
		return mcpProfileCoordinator
	case layerDesk:
		return mcpProfileDesk
	}
	if bead := strings.TrimSpace(getenv("QUARTERMASTER_BEAD")); bead != "" && beadName.MatchString(bead) {
		return roleImplementer
	}
	return ""
}

func inferFrictionBeadFromEnv(getenv func(string) string) string {
	if bead := strings.TrimSpace(getenv("QUARTERMASTER_BEAD")); bead != "" && len(bead) <= frictionMaxBeadRunes && beadName.MatchString(bead) {
		return bead
	}
	return ""
}

func frictionCmd(e frictionCmdEnv, args []string) error {
	if len(args) == 0 {
		return errors.New(strings.TrimSpace(frictionUsage))
	}
	switch args[0] {
	case "help", "-h", "--help":
		if e.Stdout == nil {
			return nil
		}
		_, err := fmt.Fprint(e.Stdout, frictionUsage)
		return err
	case "list":
		return frictionListCmd(e, args[1:])
	case "report":
		return frictionReportCmd(e, args[1:])
	default:
		return frictionReportCmd(e, args)
	}
}

func frictionReportCmd(e frictionCmdEnv, args []string) error {
	fs := flag.NewFlagSet("friction", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	categoryFlag := fs.String("category", "", "friction category: env, tooling, harness, docs, ci, or other (default other)")
	summaryFlag := fs.String("summary", "", "concise friction summary (or pass summary as positional text)")
	detailFlag := fs.String("detail", "", "optional additional context or error excerpt")
	toolFlag := fs.String("tool", "", "optional tool or command name involved")
	commandFlag := fs.String("command", "", "alias for --tool")
	beadFlag := fs.String("bead", "", "optional bead id (defaults to QUARTERMASTER_BEAD when set)")
	roleFlag := fs.String("role", "", "optional role name (defaults to launcher env role when set)")
	jsonFlag := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		if e.Stdout == nil {
			return nil
		}
		_, herr := fmt.Fprint(e.Stdout, frictionUsage)
		return herr
	}
	if err != nil {
		return err
	}

	tool := strings.TrimSpace(*toolFlag)
	cmdAlias := strings.TrimSpace(*commandFlag)
	if tool != "" && cmdAlias != "" && tool != cmdAlias {
		return errors.New("pass either --tool or --command, not conflicting values")
	}
	if tool == "" {
		tool = cmdAlias
	}

	summary := strings.TrimSpace(*summaryFlag)
	if summary != "" && len(pos) > 0 {
		return errors.New("pass either --summary or positional summary text, not both")
	}
	if summary == "" && len(pos) > 0 {
		summary = strings.TrimSpace(strings.Join(pos, " "))
	}
	if summary == "" {
		return errors.New(strings.TrimSpace(frictionUsage))
	}

	bead := strings.TrimSpace(*beadFlag)
	if bead == "" {
		bead = inferFrictionBeadFromEnv(e.getenv)
	}
	role := strings.TrimSpace(*roleFlag)
	if role == "" {
		role = inferFrictionRoleFromEnv(e.getenv)
	}

	rec, _, err := recordFrictionInDir(e.stateRoot(), FrictionInput{
		Category: *categoryFlag,
		Summary:  summary,
		Detail:   *detailFlag,
		Tool:     tool,
		Bead:     bead,
		Role:     role,
		Source:   "cli",
		At:       e.clock().UTC(),
	})
	if err != nil {
		return err
	}

	if e.Stdout == nil {
		return nil
	}
	if *jsonFlag {
		return writeDistillJSON(e.Stdout, rec)
	}
	_, err = fmt.Fprintf(e.Stdout, "recorded friction [%s] %s: %s\n", rec.Category, rec.Fingerprint, rec.Summary)
	return err
}

func frictionListCmd(e frictionCmdEnv, args []string) error {
	fs := flag.NewFlagSet("friction list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	sinceFlag := fs.String("since", "", "lookback window (Nh, Nd, or YYYY-MM-DD)")
	categoryFlag := fs.String("category", "", "filter by category: env, tooling, harness, docs, ci, or other")
	beadFlag := fs.String("bead", "", "filter by bead id")
	limitFlag := fs.Int("limit", frictionDefaultListLimit, "maximum entries to show (0 for all)")
	jsonFlag := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		if e.Stdout == nil {
			return nil
		}
		_, herr := fmt.Fprint(e.Stdout, frictionUsage)
		return herr
	}
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return errors.New("usage: quartermaster friction list [--since 7d] [--category C] [--bead ID] [--limit N] [--json]")
	}
	if *limitFlag < 0 {
		return errors.New("--limit must be >= 0")
	}

	catFilter := strings.ToLower(strings.TrimSpace(*categoryFlag))
	if catFilter != "" && !isValidFrictionCategory(catFilter) {
		return fmt.Errorf("invalid friction category %q (allowed: %s)", *categoryFlag, strings.Join(frictionCategories, ", "))
	}
	beadFilter := strings.TrimSpace(*beadFlag)
	if beadFilter != "" && !beadName.MatchString(beadFilter) {
		return fmt.Errorf("invalid bead id %q", *beadFlag)
	}

	var since time.Time
	if strings.TrimSpace(*sinceFlag) != "" {
		since, err = parseSince(*sinceFlag, e.clock())
		if err != nil {
			return err
		}
	}

	recs, err := readFrictionFromDir(e.stateRoot(), since)
	if err != nil {
		return err
	}

	filtered := make([]FrictionRecord, 0, len(recs))
	for _, r := range recs {
		cat := canonicalFrictionCategory(r.Category)
		if catFilter != "" && cat != catFilter {
			continue
		}
		bead := strings.TrimSpace(r.Bead)
		if !beadName.MatchString(bead) {
			bead = ""
		}
		if beadFilter != "" && bead != beadFilter {
			continue
		}
		summary, _ := sanitizeFrictionLine(r.Summary, frictionMaxSummaryRunes)
		if summary == "" || isOnlyRedacted(summary) {
			continue
		}
		detail, _ := sanitizeFrictionLine(r.Detail, frictionMaxDetailRunes)
		if detail != "" && isOnlyRedacted(detail) {
			detail = ""
		}
		tool, _ := sanitizeFrictionLine(r.Tool, frictionMaxToolRunes)
		if tool != "" && isOnlyRedacted(tool) {
			tool = ""
		}
		role := strings.ToLower(strings.TrimSpace(r.Role))
		if !roleNameRE.MatchString(role) {
			role = ""
		}
		fp := strings.TrimSpace(r.Fingerprint)
		if fp == "" {
			fp = frictionPatternFingerprint(cat, frictionNormalizedSummary(summary, tool, bead))
		}
		filtered = append(filtered, FrictionRecord{
			Version:     r.Version,
			At:          r.At.UTC(),
			Category:    cat,
			Summary:     summary,
			Detail:      detail,
			Tool:        tool,
			Bead:        bead,
			Role:        role,
			Source:      strings.TrimSpace(r.Source),
			Fingerprint: fp,
		})
	}
	if *limitFlag > 0 && len(filtered) > *limitFlag {
		filtered = filtered[len(filtered)-*limitFlag:]
	}

	if e.Stdout == nil {
		return nil
	}
	if *jsonFlag {
		return writeDistillJSON(e.Stdout, filtered)
	}
	if len(filtered) == 0 {
		_, err := fmt.Fprintln(e.Stdout, "No friction entries.")
		return err
	}
	tw := tabwriter.NewWriter(e.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "AT\tCATEGORY\tBEAD\tROLE\tTOOL\tFINGERPRINT\tSUMMARY")
	for _, r := range filtered {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.At.UTC().Format("2006-01-02 15:04Z"),
			r.Category,
			orDefault(r.Bead, "-"),
			orDefault(r.Role, "-"),
			orDefault(r.Tool, "-"),
			r.Fingerprint,
			truncateDesktopLine(r.Summary, 80),
		)
	}
	return tw.Flush()
}
