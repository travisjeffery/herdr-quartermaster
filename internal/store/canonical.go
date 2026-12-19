package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
	"math"
	"sort"
	"strconv"
	"strings"
)

// MarshalNoEscape encodes v as compact JSON without HTML escaping (<, >, &).
func MarshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// CanonicalJSON produces deterministic sorted-key compact JSON with HTML
// escaping disabled, suitable for request digests and parity checksums.
func CanonicalJSON(v any) ([]byte, error) {
	raw, err := MarshalNoEscape(v)
	if err != nil {
		return nil, err
	}
	// Digests name content, so they must not move when a build starts
	// writing a key under two names, or only the new one (issue 434, B1/B2):
	// hash the old view of v's type.
	raw = compatjson.OldViewOf(raw, v)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := writeCanonicalJSON(&out, parsed); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// CanonicalSHA256 returns the lowercase hex SHA-256 digest of CanonicalJSON(v).
func CanonicalSHA256(v any) (string, error) {
	b, err := CanonicalJSON(v)
	if err != nil {
		return "", err
	}
	return SHA256Hex(b), nil
}

// SHA256Hex returns the lowercase hex SHA-256 digest of b.
func SHA256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeCanonicalJSON(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		s := x.String()
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			buf.WriteString(strconv.FormatInt(i, 10))
		} else if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			b, merr := json.Marshal(f)
			if merr != nil {
				return merr
			}
			buf.Write(b)
		} else {
			buf.WriteString(s)
		}
	case string:
		b, err := MarshalNoEscape(x)
		if err != nil {
			return err
		}
		buf.Write(b)
	case []any:
		buf.WriteByte('[')
		for i, elem := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalJSON(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := MarshalNoEscape(k)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			if err := writeCanonicalJSON(buf, x[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		b, err := MarshalNoEscape(x)
		if err != nil {
			return err
		}
		buf.Write(b)
	}
	return nil
}

// OneLine collapses internal whitespace into single spaces and trims ends.
func OneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
