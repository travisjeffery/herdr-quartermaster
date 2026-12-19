package main

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"unicode"
)

// Evidence text helpers: scrub secrets out of free text and normalize it into
// stable phrases, so friction reports group and fingerprint the same way
// however their details vary.

var (
	evidenceURLQueryRE  = regexp.MustCompile(`(?i)(https?://[^\s<>"'\x60)?#]+)\?[^\s<>"'\x60)#]+`)
	evidenceSHARefRE    = regexp.MustCompile(`@[0-9a-f]{7,40}\b`)
	evidenceHexHashRE   = regexp.MustCompile(`\b[0-9a-f]{12,40}\b`)
	evidencePRNumRE     = regexp.MustCompile(`(?i)\bpr\s*#\d+\b`)
	evidenceRoundNumRE  = regexp.MustCompile(`(?i)\bround\s+\d+/\d+\b`)
	evidenceRunNumRE    = regexp.MustCompile(`(?i)\brun\s+#?\d+\b`)
	evidenceAttemptRE   = regexp.MustCompile(`(?i)\battempt\s+\d+(?:/\d+)?\b`)
	evidenceLineColRE   = regexp.MustCompile(`:\d+(?::\d+)?\b`)
	evidenceTimestampRE = regexp.MustCompile(`(?i)\b\d{4}-\d{2}-\d{2}(?:[t ]\d{2}:\d{2}(?::\d{2})?(?:\.\d+)?(?:z|[+-]\d{2}:?\d{2})?)?\b`)
	evidenceCountRunRE  = regexp.MustCompile(`(?i)\b\d+\s+times?\s+running\b`)
	evidenceNormKeepRE  = regexp.MustCompile(`[^a-z0-9._/\- ]+`)
	evidenceSlugStripRE = regexp.MustCompile(`[^a-z0-9]+`)
)

// scrubEvidenceText redacts credentials, secrets, tap links, tailnet
// addresses, connection strings, URL query parameters, ANSI escapes, and
// control/bidi characters BEFORE any truncation or persistence.
func scrubEvidenceText(raw string) string {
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
	s = evidenceURLQueryRE.ReplaceAllString(s, "$1?[redacted]")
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

func normalizeEvidencePhrase(raw, taskID string) string {
	s := strings.ToLower(scrubEvidenceText(raw))
	if s == "" || isOnlyRedacted(s) {
		return ""
	}
	if b := strings.ToLower(strings.TrimSpace(taskID)); b != "" {
		s = strings.ReplaceAll(s, b, "")
	}
	s = evidenceTimestampRE.ReplaceAllString(s, "")
	s = evidenceSHARefRE.ReplaceAllString(s, "")
	s = evidenceHexHashRE.ReplaceAllString(s, "")
	s = evidencePRNumRE.ReplaceAllString(s, "pr")
	s = evidenceRoundNumRE.ReplaceAllString(s, "round")
	s = evidenceRunNumRE.ReplaceAllString(s, "run")
	s = evidenceAttemptRE.ReplaceAllString(s, "attempt")
	s = evidenceCountRunRE.ReplaceAllString(s, "repeatedly")
	s = evidenceLineColRE.ReplaceAllString(s, "")
	s = evidenceNormKeepRE.ReplaceAllString(s, " ")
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

func evidenceSlug(raw string, maxLen int) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.Trim(evidenceSlugStripRE.ReplaceAllString(s, "-"), "-")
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

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func writeIndentedJSON(out io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = out.Write(append(b, '\n'))
	return err
}
