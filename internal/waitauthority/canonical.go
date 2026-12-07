package waitauthority

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	// MaxSafeJSONInt and MinSafeJSONInt bound IEEE-754 exact safe integers.
	MaxSafeJSONInt int64 = 9007199254740991
	MinSafeJSONInt int64 = -9007199254740991
)

var (
	reObjectKey             = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	reIdentifier            = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	reDecisionID            = regexp.MustCompile(`^dec-[0-9a-f]{12}$`)
	reChallengeID           = regexp.MustCompile(`^chg-[0-9a-f]{12}$`)
	reObligationID          = regexp.MustCompile(`^obl-[0-9a-f]{12}$`)
	reReceiptID             = regexp.MustCompile(`^rcpt-[0-9a-f]{12}$`)
	reEventID               = regexp.MustCompile(`^evt-[0-9a-f]{12}$`)
	reRunID                 = regexp.MustCompile(`^run-(g-[0-9a-f]{12}|v-[0-9a-f]{64}|a-[0-9a-f]{32})$`)
	reNonce                 = regexp.MustCompile(`^[A-Za-z0-9._-]{16,128}$`)
	reOptionOrSlotOrVerdict = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	reTargetRef             = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,191}$`)
	reActorRef              = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,127}$`)
	reGitOID                = regexp.MustCompile(`^[0-9a-f]{40}$`)
	reSHA256Digest          = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	reRFC3339UTC            = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$`)
	reStageECursor          = regexp.MustCompile(`^cur1\.[A-Za-z0-9_-]+$`)
)

// Validation helpers for mandatory printable-ASCII identifier/token grammars.

func ValidateIdentifier(s string) bool   { return reIdentifier.MatchString(s) }
func ValidateDecisionID(s string) bool   { return reDecisionID.MatchString(s) }
func ValidateChallengeID(s string) bool  { return reChallengeID.MatchString(s) }
func ValidateObligationID(s string) bool { return reObligationID.MatchString(s) }
func ValidateReceiptID(s string) bool    { return reReceiptID.MatchString(s) }
func ValidateEventID(s string) bool      { return reEventID.MatchString(s) }
func ValidateRunID(s string) bool        { return reRunID.MatchString(s) }
func ValidateNonce(s string) bool        { return reNonce.MatchString(s) }
func ValidateOptionID(s string) bool     { return reOptionOrSlotOrVerdict.MatchString(s) }
func ValidateSlotID(s string) bool       { return reOptionOrSlotOrVerdict.MatchString(s) }
func ValidateVerdictID(s string) bool    { return reOptionOrSlotOrVerdict.MatchString(s) }
func ValidateActorRef(s string) bool     { return reActorRef.MatchString(s) }
func ValidateGitOID(s string) bool       { return reGitOID.MatchString(s) }
func ValidateSHA256Digest(s string) bool { return reSHA256Digest.MatchString(s) }
func ValidateStageECursor(s string) bool { return reStageECursor.MatchString(s) }
func ValidateObjectKey(s string) bool    { return reObjectKey.MatchString(s) }

func ValidateTargetRef(s string) bool {
	if !reTargetRef.MatchString(s) {
		return false
	}
	if strings.HasPrefix(s, "run-") {
		return reRunID.MatchString(s)
	}
	return true
}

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

// FormNormalizeCRLF applies explicit CRLF-to-LF normalization once at form
// ingress before canonicalization or hashing.
func FormNormalizeCRLF(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// SHA256Digest computes "sha256:<64 lowercase hex>" over b.
func SHA256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// HashIdempotencyKey computes the collision-resistant lowercase hex key over
// (installation_lineage, principal_id, operation_family, client_key).
func HashIdempotencyKey(lineage, principalID, operationFamily, clientKey string) string {
	h := sha256.New()
	writeLenPrefixed := func(s string) {
		_, _ = fmt.Fprintf(h, "%d:%s\x00", len(s), s)
	}
	writeLenPrefixed(lineage)
	writeLenPrefixed(principalID)
	writeLenPrefixed(operationFamily)
	writeLenPrefixed(clientKey)
	return hex.EncodeToString(h.Sum(nil))
}

// ValidateUTF8ScalarString checks that s is valid UTF-8 containing only
// Unicode scalar values (no invalid byte sequences and no surrogates).
func ValidateUTF8ScalarString(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("string contains invalid UTF-8 byte sequence")
	}
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			return errors.New("string contains invalid UTF-8 byte")
		}
		if r >= 0xD800 && r <= 0xDFFF {
			return errors.New("string contains forbidden UTF-16 surrogate")
		}
		i += size
	}
	return nil
}

// CanonicalJSONUTF8 encodes v using the exact RFC 8785 §3.2.2.2 deterministic
// UTF-8 JSON recipe:
//   - Raw UTF-8 for all scalar values >= U+0020 other than '"' and '\\'
//     (explicitly preserving raw UTF-8 U+2028, U+2029, '<', '>', '&', '/').
//   - Lowercase \u00xx for remaining C0 control characters.
//   - Recursive ascending UTF-8 byte key sorting with strictly ASCII keys.
//   - Base-10 exact integers only (floating-point numbers strictly forbidden).
//   - Compact tokens with zero whitespace and zero trailing newline.
//
// Standard encoding/json is intentionally NOT used because Go escapes
// U+2028/U+2029 as \u2028/\u2029 even with SetEscapeHTML(false).
func CanonicalJSONUTF8(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeCanonicalValue(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// CanonicalSigningBytes builds the domain-separated canonical signing preimage:
// UTF8("qm/v2/" + scope) || 0x00 || canonical_json_utf8(obj).
func CanonicalSigningBytes(scope CapabilityScope, obj map[string]any) ([]byte, error) {
	switch scope {
	case ScopeHumanChoice, ScopeHumanCommandReport, ScopeHumanEval:
	default:
		return nil, fmt.Errorf("invalid capability scope %q", scope)
	}
	body, err := CanonicalJSONUTF8(obj)
	if err != nil {
		return nil, err
	}
	prefix := "qm/v2/" + string(scope) + "\x00"
	out := make([]byte, 0, len(prefix)+len(body))
	out = append(out, prefix...)
	out = append(out, body...)
	return out, nil
}

func writeCanonicalValue(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		buf.WriteString("null")
		return nil
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
		return nil
	case int:
		return writeCanonicalInt(buf, int64(x))
	case int8:
		return writeCanonicalInt(buf, int64(x))
	case int16:
		return writeCanonicalInt(buf, int64(x))
	case int32:
		return writeCanonicalInt(buf, int64(x))
	case int64:
		return writeCanonicalInt(buf, x)
	case uint:
		if uint64(x) > uint64(MaxSafeJSONInt) {
			return fmt.Errorf("integer %d exceeds safe integer range", x)
		}
		return writeCanonicalInt(buf, int64(x))
	case uint8:
		return writeCanonicalInt(buf, int64(x))
	case uint16:
		return writeCanonicalInt(buf, int64(x))
	case uint32:
		return writeCanonicalInt(buf, int64(x))
	case uint64:
		if x > uint64(MaxSafeJSONInt) {
			return fmt.Errorf("integer %d exceeds safe integer range", x)
		}
		return writeCanonicalInt(buf, int64(x))
	case float32, float64:
		return errors.New("floating-point numbers are forbidden in canonical JSON")
	case string:
		return writeCanonicalString(buf, x)
	case []string:
		buf.WriteByte('[')
		for i, elem := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalString(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case []any:
		buf.WriteByte('[')
		for i, elem := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalValue(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			if !ValidateObjectKey(k) {
				return fmt.Errorf("invalid canonical object key %q: must match ^[a-z][a-z0-9_]*$", k)
			}
			keys = append(keys, k)
		}
		slices.Sort(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalString(buf, k); err != nil {
				return err
			}
			buf.WriteByte(':')
			if err := writeCanonicalValue(buf, x[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
		return nil
	default:
		return fmt.Errorf("unsupported canonical JSON value type %T", v)
	}
}

func writeCanonicalInt(buf *bytes.Buffer, n int64) error {
	if n < MinSafeJSONInt || n > MaxSafeJSONInt {
		return fmt.Errorf("integer %d outside exact safe integer range", n)
	}
	buf.WriteString(strconv.FormatInt(n, 10))
	return nil
}

func writeCanonicalString(buf *bytes.Buffer, s string) error {
	if err := ValidateUTF8ScalarString(s); err != nil {
		return err
	}
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			if r < 0x20 {
				_, _ = fmt.Fprintf(buf, `\u%04x`, r)
			} else {
				// Emit all other valid Unicode scalar values as raw UTF-8,
				// including '<', '>', '&', '/', U+2028, and U+2029.
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
	return nil
}

// StrictParseJSON parses a single JSON value with strict rules:
//   - Rejects UTF-8 BOM and invalid UTF-8 bytes.
//   - Rejects duplicate keys at any nesting depth.
//   - Rejects floating-point numbers, -0, leading +, leading zeros, and
//     integers outside the exact safe integer range.
//   - Rejects unpaired UTF-16 surrogates.
//   - Rejects trailing tokens after the root value.
func StrictParseJSON(raw []byte) (any, error) {
	p, err := newStrictParser(raw)
	if err != nil {
		return nil, err
	}
	p.skipWS()
	v, err := p.parseValue()
	if err != nil {
		return nil, err
	}
	p.skipWS()
	if p.pos != len(p.src) {
		return nil, fmt.Errorf("unexpected trailing data at byte %d", p.pos)
	}
	return v, nil
}

// ExtractRawObjectMember parses a top-level JSON object strictly (rejecting
// duplicate keys, invalid UTF-8, and trailing garbage while allowing arbitrary
// outer whitespace) and returns the exact raw byte slice of the named member's
// JSON value token without re-encoding or normalizing it.
func ExtractRawObjectMember(outer []byte, member string) (json.RawMessage, bool, error) {
	p, err := newStrictParser(outer)
	if err != nil {
		return nil, false, err
	}
	p.skipWS()
	if p.pos >= len(p.src) || p.src[p.pos] != '{' {
		return nil, false, errors.New("expected top-level JSON object")
	}
	p.pos++
	p.skipWS()

	seen := make(map[string]struct{})
	var foundRaw json.RawMessage
	found := false

	if p.pos < len(p.src) && p.src[p.pos] == '}' {
		p.pos++
		p.skipWS()
		if p.pos != len(p.src) {
			return nil, false, fmt.Errorf("unexpected trailing data at byte %d", p.pos)
		}
		return nil, false, nil
	}

	for {
		p.skipWS()
		key, err := p.parseString()
		if err != nil {
			return nil, false, err
		}
		if _, dup := seen[key]; dup {
			return nil, false, fmt.Errorf("duplicate key %q", key)
		}
		seen[key] = struct{}{}

		p.skipWS()
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return nil, false, fmt.Errorf("expected ':' after key %q at byte %d", key, p.pos)
		}
		p.pos++
		p.skipWS()

		valStart := p.pos
		if key == member {
			// Skip syntactically while recording raw bytes; the caller runs
			// strict parsing and raw-byte canonical comparison on the token.
			if err := p.skipRawJSONValue(); err != nil {
				return nil, false, err
			}
			valEnd := p.pos
			foundRaw = append(json.RawMessage(nil), p.src[valStart:valEnd]...)
			found = true
		} else {
			if err := p.skipRawJSONValue(); err != nil {
				return nil, false, err
			}
		}

		p.skipWS()
		if p.pos >= len(p.src) {
			return nil, false, errors.New("unexpected end of JSON object")
		}
		switch p.src[p.pos] {
		case ',':
			p.pos++
			continue
		case '}':
			p.pos++
			p.skipWS()
			if p.pos != len(p.src) {
				return nil, false, fmt.Errorf("unexpected trailing data at byte %d", p.pos)
			}
			return foundRaw, found, nil
		default:
			return nil, false, fmt.Errorf("expected ',' or '}' at byte %d", p.pos)
		}
	}
}

type strictParser struct {
	src   []byte
	pos   int
	depth int
}

const maxJSONDepth = 64

func newStrictParser(raw []byte) (*strictParser, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty JSON input")
	}
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		return nil, errors.New("UTF-8 BOM is forbidden")
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("invalid UTF-8 byte sequence")
	}
	return &strictParser{src: raw}, nil
}

func (p *strictParser) skipWS() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\r', '\n':
			p.pos++
		default:
			return
		}
	}
}

func (p *strictParser) parseValue() (any, error) {
	if p.pos >= len(p.src) {
		return nil, errors.New("unexpected end of JSON input")
	}
	switch p.src[p.pos] {
	case '{':
		return p.parseObject()
	case '[':
		return p.parseArray()
	case '"':
		return p.parseString()
	case 't':
		if bytes.HasPrefix(p.src[p.pos:], []byte("true")) {
			p.pos += 4
			return true, nil
		}
		return nil, fmt.Errorf("invalid literal at byte %d", p.pos)
	case 'f':
		if bytes.HasPrefix(p.src[p.pos:], []byte("false")) {
			p.pos += 5
			return false, nil
		}
		return nil, fmt.Errorf("invalid literal at byte %d", p.pos)
	case 'n':
		if bytes.HasPrefix(p.src[p.pos:], []byte("null")) {
			p.pos += 4
			return nil, nil
		}
		return nil, fmt.Errorf("invalid literal at byte %d", p.pos)
	default:
		if p.src[p.pos] == '-' || (p.src[p.pos] >= '0' && p.src[p.pos] <= '9') {
			return p.parseInt()
		}
		return nil, fmt.Errorf("unexpected byte %q at offset %d", p.src[p.pos], p.pos)
	}
}

func (p *strictParser) parseObject() (map[string]any, error) {
	p.depth++
	if p.depth > maxJSONDepth {
		return nil, errors.New("JSON nesting depth exceeded")
	}
	defer func() { p.depth-- }()

	p.pos++ // skip '{'
	p.skipWS()
	out := make(map[string]any)
	if p.pos < len(p.src) && p.src[p.pos] == '}' {
		p.pos++
		return out, nil
	}
	for {
		p.skipWS()
		if p.pos >= len(p.src) || p.src[p.pos] != '"' {
			return nil, fmt.Errorf("expected string key at byte %d", p.pos)
		}
		key, err := p.parseString()
		if err != nil {
			return nil, err
		}
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("duplicate JSON object key %q", key)
		}
		p.skipWS()
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return nil, fmt.Errorf("expected ':' after key %q at byte %d", key, p.pos)
		}
		p.pos++
		p.skipWS()
		val, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		out[key] = val
		p.skipWS()
		if p.pos >= len(p.src) {
			return nil, errors.New("unterminated JSON object")
		}
		switch p.src[p.pos] {
		case ',':
			p.pos++
			continue
		case '}':
			p.pos++
			return out, nil
		default:
			return nil, fmt.Errorf("expected ',' or '}' at byte %d", p.pos)
		}
	}
}

func (p *strictParser) parseArray() ([]any, error) {
	p.depth++
	if p.depth > maxJSONDepth {
		return nil, errors.New("JSON nesting depth exceeded")
	}
	defer func() { p.depth-- }()

	p.pos++ // skip '['
	p.skipWS()
	out := make([]any, 0)
	if p.pos < len(p.src) && p.src[p.pos] == ']' {
		p.pos++
		return out, nil
	}
	for {
		p.skipWS()
		val, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		out = append(out, val)
		p.skipWS()
		if p.pos >= len(p.src) {
			return nil, errors.New("unterminated JSON array")
		}
		switch p.src[p.pos] {
		case ',':
			p.pos++
			continue
		case ']':
			p.pos++
			return out, nil
		default:
			return nil, fmt.Errorf("expected ',' or ']' at byte %d", p.pos)
		}
	}
}

func (p *strictParser) parseString() (string, error) {
	if p.pos >= len(p.src) || p.src[p.pos] != '"' {
		return "", fmt.Errorf("expected '\"' at byte %d", p.pos)
	}
	p.pos++ // skip opening '"'
	var buf strings.Builder
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == '"' {
			p.pos++
			return buf.String(), nil
		}
		if c < 0x20 {
			return "", fmt.Errorf("unescaped control byte 0x%02x in string at byte %d", c, p.pos)
		}
		if c == '\\' {
			p.pos++
			if p.pos >= len(p.src) {
				return "", errors.New("unterminated escape sequence in string")
			}
			esc := p.src[p.pos]
			p.pos++
			switch esc {
			case '"':
				buf.WriteByte('"')
			case '\\':
				buf.WriteByte('\\')
			case '/':
				buf.WriteByte('/')
			case 'b':
				buf.WriteByte('\b')
			case 'f':
				buf.WriteByte('\f')
			case 'n':
				buf.WriteByte('\n')
			case 'r':
				buf.WriteByte('\r')
			case 't':
				buf.WriteByte('\t')
			case 'u':
				u1, err := p.parseHex4()
				if err != nil {
					return "", err
				}
				if u1 >= 0xD800 && u1 <= 0xDBFF {
					// Must be followed by low surrogate \uDC00..\uDFFF.
					if p.pos+2 > len(p.src) || p.src[p.pos] != '\\' || p.src[p.pos+1] != 'u' {
						return "", errors.New("unpaired high UTF-16 surrogate in JSON string")
					}
					p.pos += 2
					u2, err := p.parseHex4()
					if err != nil {
						return "", err
					}
					if u2 < 0xDC00 || u2 > 0xDFFF {
						return "", errors.New("invalid low UTF-16 surrogate in JSON string")
					}
					buf.WriteRune(utf16.DecodeRune(rune(u1), rune(u2)))
				} else if u1 >= 0xDC00 && u1 <= 0xDFFF {
					return "", errors.New("unpaired low UTF-16 surrogate in JSON string")
				} else {
					buf.WriteRune(rune(u1))
				}
			default:
				return "", fmt.Errorf("invalid escape sequence \\%c in string", esc)
			}
			continue
		}
		r, size := utf8.DecodeRune(p.src[p.pos:])
		if r == utf8.RuneError && size == 1 {
			return "", errors.New("invalid UTF-8 sequence in string")
		}
		if r >= 0xD800 && r <= 0xDFFF {
			return "", errors.New("forbidden surrogate code point in string")
		}
		buf.WriteRune(r)
		p.pos += size
	}
	return "", errors.New("unterminated JSON string")
}

func (p *strictParser) parseHex4() (uint16, error) {
	if p.pos+4 > len(p.src) {
		return 0, errors.New("truncated \\uXXXX escape")
	}
	var v uint16
	for i := range 4 {
		c := p.src[p.pos+i]
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= uint16(c - '0')
		case c >= 'a' && c <= 'f':
			v |= uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= uint16(c-'A') + 10
		default:
			return 0, fmt.Errorf("invalid hex digit %q in \\uXXXX escape", c)
		}
	}
	p.pos += 4
	return v, nil
}

func (p *strictParser) parseInt() (int64, error) {
	start := p.pos
	if p.src[p.pos] == '-' {
		p.pos++
		if p.pos >= len(p.src) {
			return 0, errors.New("truncated negative number")
		}
	}
	if p.src[p.pos] == '0' {
		p.pos++
		if p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			return 0, errors.New("leading zero is forbidden in JSON integer")
		}
	} else if p.src[p.pos] >= '1' && p.src[p.pos] <= '9' {
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
	} else {
		return 0, fmt.Errorf("invalid number at byte %d", start)
	}
	if p.pos < len(p.src) && (p.src[p.pos] == '.' || p.src[p.pos] == 'e' || p.src[p.pos] == 'E') {
		return 0, errors.New("floating-point numbers are forbidden")
	}
	tok := string(p.src[start:p.pos])
	if tok == "-0" {
		return 0, errors.New("negative zero (-0) is forbidden")
	}
	n, err := strconv.ParseInt(tok, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("integer out of range %q: %w", tok, err)
	}
	if n < MinSafeJSONInt || n > MaxSafeJSONInt {
		return 0, fmt.Errorf("integer %d outside exact safe integer range", n)
	}
	return n, nil
}

// skipRawJSONValue advances p.pos over one syntactically valid JSON value
// (used when capturing an exact raw outer-object member slice without altering
// its bytes; allows standard numbers in unrelated outer envelope fields).
func (p *strictParser) skipRawJSONValue() error {
	p.skipWS()
	if p.pos >= len(p.src) {
		return errors.New("unexpected end of JSON value")
	}
	switch p.src[p.pos] {
	case '{':
		p.depth++
		if p.depth > maxJSONDepth {
			return errors.New("JSON nesting depth exceeded")
		}
		defer func() { p.depth-- }()
		p.pos++
		p.skipWS()
		if p.pos < len(p.src) && p.src[p.pos] == '}' {
			p.pos++
			return nil
		}
		for {
			p.skipWS()
			if _, err := p.parseString(); err != nil {
				return err
			}
			p.skipWS()
			if p.pos >= len(p.src) || p.src[p.pos] != ':' {
				return fmt.Errorf("expected ':' at byte %d", p.pos)
			}
			p.pos++
			if err := p.skipRawJSONValue(); err != nil {
				return err
			}
			p.skipWS()
			if p.pos >= len(p.src) {
				return errors.New("unterminated JSON object")
			}
			switch p.src[p.pos] {
			case ',':
				p.pos++
				continue
			case '}':
				p.pos++
				return nil
			default:
				return fmt.Errorf("expected ',' or '}' at byte %d", p.pos)
			}
		}
	case '[':
		p.depth++
		if p.depth > maxJSONDepth {
			return errors.New("JSON nesting depth exceeded")
		}
		defer func() { p.depth-- }()
		p.pos++
		p.skipWS()
		if p.pos < len(p.src) && p.src[p.pos] == ']' {
			p.pos++
			return nil
		}
		for {
			if err := p.skipRawJSONValue(); err != nil {
				return err
			}
			p.skipWS()
			if p.pos >= len(p.src) {
				return errors.New("unterminated JSON array")
			}
			switch p.src[p.pos] {
			case ',':
				p.pos++
				continue
			case ']':
				p.pos++
				return nil
			default:
				return fmt.Errorf("expected ',' or ']' at byte %d", p.pos)
			}
		}
	case '"':
		_, err := p.parseString()
		return err
	case 't':
		if bytes.HasPrefix(p.src[p.pos:], []byte("true")) {
			p.pos += 4
			return nil
		}
		return fmt.Errorf("invalid literal at byte %d", p.pos)
	case 'f':
		if bytes.HasPrefix(p.src[p.pos:], []byte("false")) {
			p.pos += 5
			return nil
		}
		return fmt.Errorf("invalid literal at byte %d", p.pos)
	case 'n':
		if bytes.HasPrefix(p.src[p.pos:], []byte("null")) {
			p.pos += 4
			return nil
		}
		return fmt.Errorf("invalid literal at byte %d", p.pos)
	default:
		if p.src[p.pos] == '-' || (p.src[p.pos] >= '0' && p.src[p.pos] <= '9') {
			return p.skipRawNumber()
		}
		return fmt.Errorf("unexpected byte %q at offset %d", p.src[p.pos], p.pos)
	}
}

func (p *strictParser) skipRawNumber() error {
	if p.src[p.pos] == '-' {
		p.pos++
	}
	if p.pos >= len(p.src) {
		return errors.New("truncated number")
	}
	if p.src[p.pos] == '0' {
		p.pos++
	} else if p.src[p.pos] >= '1' && p.src[p.pos] <= '9' {
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
	} else {
		return fmt.Errorf("invalid number at byte %d", p.pos)
	}
	if p.pos < len(p.src) && p.src[p.pos] == '.' {
		p.pos++
		startFrac := p.pos
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
		if p.pos == startFrac {
			return errors.New("missing digits after decimal point")
		}
	}
	if p.pos < len(p.src) && (p.src[p.pos] == 'e' || p.src[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.src) && (p.src[p.pos] == '+' || p.src[p.pos] == '-') {
			p.pos++
		}
		startExp := p.pos
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
		if p.pos == startExp {
			return errors.New("missing digits in exponent")
		}
	}
	return nil
}
