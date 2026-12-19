package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Friction telemetry schema, categories, and rune bounds matching friction.go.
const (
	FrictionSchemaVersion = 1

	FrictionCategoryEnv     = "env"
	FrictionCategoryTooling = "tooling"
	FrictionCategoryHarness = "harness"
	FrictionCategoryDocs    = "docs"
	FrictionCategoryCI      = "ci"
	FrictionCategoryOther   = "other"

	FrictionMaxSummaryRunes  = 240
	FrictionMaxDetailRunes   = 600
	FrictionMaxToolRunes     = 120
	FrictionMaxTaskRunes     = 64
	FrictionMaxRoleRunes     = 64
	FrictionMaxLineBytes     = 1 << 20
	FrictionDefaultListLimit = 50
)

var (
	FrictionCategories = []string{
		FrictionCategoryEnv,
		FrictionCategoryTooling,
		FrictionCategoryHarness,
		FrictionCategoryDocs,
		FrictionCategoryCI,
		FrictionCategoryOther,
	}

	roleNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

	reFrictionANSI        = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))`)
	reFrictionPEM         = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)
	reFrictionTapLabeled  = regexp.MustCompile(`(?i)\btap(?:\s+(?:link|links|url))?\s*[:=]\s*(?:(?:https?|wss?|ftp)://|/(?:tap|tap-links|inbox(?:/(?:plan|distill))?)/)[^\s<>"'\x60)\]]+`)
	reFrictionTapURL      = regexp.MustCompile(`(?i)(?:https?|wss?|ftp)://[^\s<>"'\x60)\]]*/(?:tap|tap-links|inbox(?:/(?:plan|distill))?)(?:/[^\s<>"'\x60)\]]*)?`)
	reFrictionTailnetV6   = regexp.MustCompile(`(?i)(?:https?|wss?)://\[fd7a:115c:a1e0:[^\]]*\][^\s<>"'\x60)\]]*`)
	reFrictionTapPath     = regexp.MustCompile(`(?i)(?:^|\s)/(?:tap|tap-links|inbox/(?:plan|distill))/[^\s<>"'\x60)\]]+`)
	reFrictionTailnetAddr = regexp.MustCompile(`(?i)\b100\.\d{1,3}\.\d{1,3}\.\d{1,3}:\d+(?:/[^\s<>"'\x60)\]]*)?`)
	reFrictionTailnetDNS  = regexp.MustCompile(`(?i)\b[a-z0-9-]+(?:\.[a-z0-9-]+)*\.ts\.net(?::\d+)?(?:/[^\s<>"'\x60)\]]*)?`)
	reFrictionConnString  = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/@]+:[^\s/@]+@[^\s<>"'\x60)\]]+`)
	reFrictionURLUserInfo = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)
	reFrictionURLQuery    = regexp.MustCompile(`(?i)(https?://[^\s<>"'\x60)?#]+)\?[^\s<>"'\x60)#]+`)
	reFrictionAuthHeader  = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization["']?\s*[:=]\s*(?:(?:bearer|basic|token|apikey|api-key|digest|oauth)\s+)?)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;'"\r\n]+)`)
	reFrictionCookieHdr   = regexp.MustCompile(`(?i)\b((?:set-)?cookie\s*:\s*)([^\r\n]+)`)
	reFrictionBearer      = regexp.MustCompile(`(?i)\b(bearer\s+)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;'"\r\n]+)`)
	reFrictionCLISecret   = regexp.MustCompile(`(?i)(--(?:token|api-key|password|secret|auth-token)(?:\s+|=))(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s\r\n]+)`)
	reFrictionCurlUser    = regexp.MustCompile(`(?i)(?:--user(?:=|\s+)|-u\s+)(?:"[^"\r\n]*:[^"\r\n]*"|'[^'\r\n]*:[^'\r\n]*'|[^\s:"'\r\n]+:[^\s,;&"'\r\n]+)`)
	reFrictionKnownTokens = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]{4,}|github_pat_[A-Za-z0-9_]{4,}|lin_api_[A-Za-z0-9_]{4,}|lin_oauth_[A-Za-z0-9_]{4,}|xox[baprs]-[A-Za-z0-9-]{8,}|sk-[A-Za-z0-9._-]{10,}|(?:AKIA|ASIA)[0-9A-Z]{16})\b`)
	reFrictionJWT         = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+\b`)
	reFrictionExtraTokens = regexp.MustCompile(`\b(?:xoxe-[A-Za-z0-9-]+|sk-ant-[A-Za-z0-9_-]{10,}|sk-proj-[A-Za-z0-9_-]{10,}|gh[pousr]_[A-Za-z0-9_]{4,}|github_pat_[A-Za-z0-9_]{4,})\b`)
	reFrictionKVSecret    = regexp.MustCompile(`(?i)\b([A-Za-z0-9_-]*(?:api[_-]?key|auth[_-]?token|access[_-]?token|refresh[_-]?token|client[_-]?secret|private[_-]?key|password|passwd|secret|token)["']?\s*[:=]\s*)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;&"'}\r\n]+)`)
	reFrictionDupRedacted = regexp.MustCompile(`(?:\[redacted\]\s*){2,}`)

	reFrictionCredExtra = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:set-cookie|cookie)\s*:\s*[^\r\n]+`),
		regexp.MustCompile(`(?is)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`),
		regexp.MustCompile(`(?i)\b(?:Bearer|Basic)\s+[A-Za-z0-9+/_=.\-]+`),
		regexp.MustCompile(`(?i)(?:[a-z0-9_.-]*(?:password|passwd|secret|token|api[_-]?key|authorization|cookie|credential|signature)[a-z0-9_.-]*)["']?\s*[:=]\s*(?:"[^"\n]*"|'[^'\n]*'|[^\s,;&]+)`),
		regexp.MustCompile(`(?i)https?://[^\s/@]+:[^\s/@]+@`),
		regexp.MustCompile(`\b(?:sk-[a-zA-Z0-9_-]{12,}|gh[pousr]_[a-zA-Z0-9_]{12,}|github_pat_[a-zA-Z0-9_]+|xox[baprs]-[a-zA-Z0-9-]+|(?:AKIA|ASIA)[A-Z0-9]{16}|eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+)\b`),
		regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}\b`),
		regexp.MustCompile(`\blin_api_[A-Za-z0-9_-]{12,}\b`),
		regexp.MustCompile(`\bya29\.[A-Za-z0-9._-]{20,}\b`),
		regexp.MustCompile(`(?i)--(?:token|password|passwd|secret|api[-_]?key|apikey|auth|cookie|credential|private[-_]?key)(?:=|\s+)(?:"[^"\n]*"|'[^'\n]*'|[^\s,;&]+)`),
		regexp.MustCompile(`(?i)(?:[a-z0-9_.-]*(?:access[_-]?key|private[_-]?key|client[_-]?secret|session[_-]?id|webhook|dsn|auth[_-]?token|bearer)[a-z0-9_.-]*)["']?\s*[:=]\s*(?:"[^"\n]*"|'[^'\n]*'|[^\s,;&]+)`),
		regexp.MustCompile(`\b(?:sk_(?:live|test)_[A-Za-z0-9]{12,}|xapp-[A-Za-z0-9-]+|lin_api_[A-Za-z0-9_-]{12,}|AIza[0-9A-Za-z_-]{20,}|glpat-[A-Za-z0-9_-]{12,}|npm_[A-Za-z0-9]{12,}|pypi-[A-Za-z0-9_-]{12,}|hf_[A-Za-z0-9]{12,}|dop_v1_[A-Za-z0-9]{12,})\b`),
		regexp.MustCompile(`\b[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{32,}\b`),
	}

	reNormTimestamp = regexp.MustCompile(`(?i)\b\d{4}-\d{2}-\d{2}(?:[t ]\d{2}:\d{2}(?::\d{2})?(?:\.\d+)?(?:z|[+-]\d{2}:?\d{2})?)?\b`)
	reNormSHARef    = regexp.MustCompile(`@[0-9a-f]{7,40}\b`)
	reNormHexHash   = regexp.MustCompile(`\b[0-9a-f]{12,40}\b`)
	reNormPRNum     = regexp.MustCompile(`(?i)\bpr\s*#\d+\b`)
	reNormRoundNum  = regexp.MustCompile(`(?i)\bround\s+\d+/\d+\b`)
	reNormRunNum    = regexp.MustCompile(`(?i)\brun\s+#?\d+\b`)
	reNormAttempt   = regexp.MustCompile(`(?i)\battempt\s+\d+(?:/\d+)?\b`)
	reNormCountRun  = regexp.MustCompile(`(?i)\b\d+\s+times?\s+running\b`)
	reNormLineCol   = regexp.MustCompile(`:\d+(?::\d+)?\b`)
	reNormKeep      = regexp.MustCompile(`[^a-z0-9._/\- ]+`)
	reSlugStrip     = regexp.MustCompile(`[^a-z0-9]+`)
)

// FrictionRecord is one secret-scrubbed friction entry persisted in friction.jsonl
// or qm_core.friction_reports.
type FrictionRecord struct {
	Version     int       `json:"v"`
	At          time.Time `json:"at"`
	Category    string    `json:"category"`
	Summary     string    `json:"summary"`
	Detail      string    `json:"detail,omitempty"`
	Tool        string    `json:"tool,omitempty"`
	Task        string    `json:"bead,omitempty"` // compat: phase B (#434)
	Role        string    `json:"role,omitempty"`
	Source      string    `json:"source,omitempty"`
	Fingerprint string    `json:"fingerprint"`
}

// FrictionInput carries raw caller fields prior to validation, secret
// scrubbing, bounding, and fingerprinting.
type FrictionInput struct {
	Category string
	Summary  string
	Detail   string
	Tool     string
	Task     string
	Role     string
	Source   string
	At       time.Time
}

// FrictionFilter narrows FrictionStore.List queries.
type FrictionFilter struct {
	Since    time.Time
	Category string
	Task     string
	Limit    int
}

// IsValidFrictionCategory reports whether cat is one of the six allowed categories.
func IsValidFrictionCategory(cat string) bool {
	return slices.Contains(FrictionCategories, cat)
}

// SanitizeFrictionText redacts credentials, tokens, auth/cookie headers, PEM
// private keys, credentialed URLs, URL query strings, tap/tailnet addresses,
// CLI secret flags, ANSI escapes, and control/bidi characters BEFORE truncation.
func SanitizeFrictionText(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	s := reFrictionANSI.ReplaceAllString(raw, "")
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

	s = reFrictionPEM.ReplaceAllString(s, "[redacted]")
	s = reFrictionTapLabeled.ReplaceAllString(s, "[redacted]")
	s = reFrictionTapURL.ReplaceAllString(s, "[redacted]")
	s = reFrictionTailnetV6.ReplaceAllString(s, "[redacted]")
	s = reFrictionTapPath.ReplaceAllString(s, " [redacted]")
	s = reFrictionTailnetAddr.ReplaceAllString(s, "[redacted]")
	s = reFrictionTailnetDNS.ReplaceAllString(s, "[redacted]")
	s = reFrictionConnString.ReplaceAllString(s, "[redacted]")
	s = reFrictionURLUserInfo.ReplaceAllString(s, "${1}[redacted]@")
	s = reFrictionURLQuery.ReplaceAllString(s, "$1?[redacted]")

	s = reFrictionAuthHeader.ReplaceAllString(s, "${1}[redacted]")
	s = reFrictionCookieHdr.ReplaceAllString(s, "${1}[redacted]")
	s = reFrictionBearer.ReplaceAllString(s, "${1}[redacted]")
	s = reFrictionCLISecret.ReplaceAllString(s, "${1}[redacted]")
	s = reFrictionCurlUser.ReplaceAllString(s, "[redacted]")

	s = reFrictionKnownTokens.ReplaceAllString(s, "[redacted]")
	s = reFrictionJWT.ReplaceAllString(s, "[redacted]")
	s = reFrictionExtraTokens.ReplaceAllString(s, "[redacted]")
	for _, re := range reFrictionCredExtra {
		s = re.ReplaceAllString(s, "[redacted]")
	}
	s = reFrictionKVSecret.ReplaceAllString(s, "${1}[redacted]")

	s = strings.Join(strings.Fields(s), " ")
	s = reFrictionDupRedacted.ReplaceAllString(s, "[redacted] ")
	s = strings.TrimSpace(s)
	return s, s != baseline
}

func truncateLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	cut := string(runes[:maxRunes])
	if i := strings.LastIndex(cut, " "); i > 0 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,:;-—") + "…"
}

// IsOnlyRedacted reports whether s contains only [redacted] placeholders and punctuation.
func IsOnlyRedacted(s string) bool {
	cleaned := strings.TrimSpace(strings.ReplaceAll(s, "[redacted]", ""))
	cleaned = strings.Trim(cleaned, " ,.:;!?-—()[]{}")
	return cleaned == ""
}

// SanitizeFrictionLine scrubs raw before truncating to maxRunes.
func SanitizeFrictionLine(raw string, maxRunes int) (string, bool) {
	s, redacted := SanitizeFrictionText(raw)
	return truncateLine(s, maxRunes), redacted
}

func normalizeFrictionPhrase(raw, taskID string) string {
	s, _ := SanitizeFrictionText(raw)
	s = strings.ToLower(s)
	if s == "" || IsOnlyRedacted(s) {
		return ""
	}
	if b := strings.ToLower(strings.TrimSpace(taskID)); b != "" {
		s = strings.ReplaceAll(s, b, "")
	}
	s = reNormTimestamp.ReplaceAllString(s, "")
	s = reNormSHARef.ReplaceAllString(s, "")
	s = reNormHexHash.ReplaceAllString(s, "")
	s = reNormPRNum.ReplaceAllString(s, "pr")
	s = reNormRoundNum.ReplaceAllString(s, "round")
	s = reNormRunNum.ReplaceAllString(s, "run")
	s = reNormAttempt.ReplaceAllString(s, "attempt")
	s = reNormCountRun.ReplaceAllString(s, "repeatedly")
	s = reNormLineCol.ReplaceAllString(s, "")
	s = reNormKeep.ReplaceAllString(s, " ")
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

func frictionSlug(raw string, maxLen int) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.Trim(reSlugStrip.ReplaceAllString(s, "-"), "-")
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

// FrictionPatternFingerprint computes the deterministic fr-<12 hex> fingerprint
// for a normalized friction summary and category.
func FrictionPatternFingerprint(category, normSummary string) string {
	sum := sha256.Sum256([]byte("friction\x00" + category + "\x00" + normSummary))
	return "fr-" + hex.EncodeToString(sum[:6])
}

// PrepareFrictionRecord validates, secret-scrubs, bounds, and fingerprints in
// into a ready-to-persist FrictionRecord.
func PrepareFrictionRecord(in FrictionInput) (FrictionRecord, bool, error) {
	cat := strings.ToLower(strings.TrimSpace(in.Category))
	if cat == "" {
		if in.Source == "cli" {
			cat = FrictionCategoryOther
		} else {
			return FrictionRecord{}, false, fmt.Errorf("%w: category is required (allowed: %s)", ErrInvalidInput, strings.Join(FrictionCategories, ", "))
		}
	}
	if !IsValidFrictionCategory(cat) {
		return FrictionRecord{}, false, fmt.Errorf("%w: invalid friction category %q (allowed: %s)", ErrInvalidInput, in.Category, strings.Join(FrictionCategories, ", "))
	}
	task := strings.TrimSpace(in.Task)
	if task != "" && (len(task) > FrictionMaxTaskRunes || !ValidTaskID(task)) {
		return FrictionRecord{}, false, fmt.Errorf("%w: invalid task id %q", ErrInvalidInput, in.Task)
	}
	role := strings.TrimSpace(in.Role)
	if role != "" && (len(role) > FrictionMaxRoleRunes || !roleNameRE.MatchString(role)) {
		return FrictionRecord{}, false, fmt.Errorf("%w: invalid role %q", ErrInvalidInput, in.Role)
	}

	summary, sumRedacted := SanitizeFrictionLine(in.Summary, FrictionMaxSummaryRunes)
	if summary == "" || IsOnlyRedacted(summary) {
		return FrictionRecord{}, sumRedacted, fmt.Errorf("%w: friction summary is required and must contain non-secret text", ErrInvalidInput)
	}
	detail, detailRedacted := SanitizeFrictionLine(in.Detail, FrictionMaxDetailRunes)
	if detail != "" && IsOnlyRedacted(detail) {
		detail = ""
	}
	tool, toolRedacted := SanitizeFrictionLine(in.Tool, FrictionMaxToolRunes)
	if tool != "" && IsOnlyRedacted(tool) {
		tool = ""
	}

	at := in.At
	if at.IsZero() {
		at = time.Now()
	}
	at = at.UTC()

	norm := normalizeFrictionPhrase(summary, task)
	if norm == "" {
		norm = normalizeFrictionPhrase(tool, task)
	}
	if norm == "" {
		norm = frictionSlug(summary, 64)
	}

	rec := FrictionRecord{
		Version:     FrictionSchemaVersion,
		At:          at,
		Category:    cat,
		Summary:     summary,
		Detail:      detail,
		Tool:        tool,
		Task:        task,
		Role:        role,
		Source:      strings.TrimSpace(in.Source),
		Fingerprint: FrictionPatternFingerprint(cat, norm),
	}
	return rec, sumRedacted || detailRedacted || toolRedacted, nil
}

// FrictionStore persists non-blocking, secret-scrubbed friction reports.
type FrictionStore interface {
	Record(ctx context.Context, in FrictionInput) (rec FrictionRecord, redacted bool, err error)
	AppendRaw(ctx context.Context, rec FrictionRecord) error
	List(ctx context.Context, filter FrictionFilter) ([]FrictionRecord, error)
}
