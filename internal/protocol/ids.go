package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"time"
)

var (
	reIdentifier   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	reDecisionID   = regexp.MustCompile(`^dec-[0-9a-f]{12}$`)
	reRunID        = regexp.MustCompile(`^run-(g-[0-9a-f]{12}|v-[0-9a-f]{64}|a-[0-9a-f]{32})$`)
	reSHA256Digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	reRFC3339UTC   = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$`)
)

// ValidateIdentifier reports whether s is a printable-ASCII identifier of at
// most 128 characters.
func ValidateIdentifier(s string) bool { return reIdentifier.MatchString(s) }

// ValidateDecisionID reports whether s is a decision ID (dec-<12 hex>).
func ValidateDecisionID(s string) bool { return reDecisionID.MatchString(s) }

// ValidateRunID reports whether s is a canonical run ID (run-g-, run-v- or
// run-a-).
func ValidateRunID(s string) bool { return reRunID.MatchString(s) }

// ValidateSHA256Digest reports whether s is "sha256:<64 lowercase hex>".
func ValidateSHA256Digest(s string) bool { return reSHA256Digest.MatchString(s) }

// ParseRFC3339UTC parses a strict RFC 3339 timestamp ending in Z.
func ParseRFC3339UTC(s string) (time.Time, error) {
	if !reRFC3339UTC.MatchString(s) {
		return time.Time{}, fmt.Errorf("timestamp %q is not strict RFC 3339 UTC ending in Z", s)
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid RFC 3339 UTC timestamp %q: %w", s, err)
	}
	return t.UTC(), nil
}

// SHA256Digest returns "sha256:<64 lowercase hex>" over data.
func SHA256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// CriteriaDigest is the aggregate digest over explicit acceptance criteria,
// numbered c1..cN in order; "" when there are none.
func CriteriaDigest(criteria []string) string {
	if len(criteria) == 0 {
		return ""
	}
	var b []byte
	for i, text := range criteria {
		b = fmt.Appendf(b, "c%d\x00%s\x00%s\n", i+1, SHA256Digest([]byte(text)), text)
	}
	return SHA256Digest(b)
}
