// Package compatjson writes JSON objects under the new name for a task and
// reads either name (GitHub issue 434, step B2).
//
// A struct keeps its old JSON tags, because the tags are what the reader and
// the digest view key off. Its MarshalJSON writes only the new key; its
// UnmarshalJSON accepts either, the new key winning, so files and payloads
// already on disk under the old name (or under both, from B1) still load.
package compatjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
)

// oldToNew maps the old word to the new one inside a JSON key, longest first.
var oldToNew = strings.NewReplacer(
	"beads", "tasks",
	"Beads", "Tasks",
	"bead", "task",
	"Bead", "Task",
)

// NewKey is the new name for the JSON key old, or "" when old does not use
// the old word.
func NewKey(old string) string {
	n := oldToNew.Replace(old)
	if n == old {
		return ""
	}
	return n
}

// Pair is one key under its old and its new name.
type Pair struct{ Old, New string }

var pairsCache sync.Map // reflect.Type -> []Pair

// Pairs are the top-level keys of t's JSON object that have a new name, in
// field order. Fields of embedded structs count, as encoding/json flattens
// them. A new name that would collide with another key is left out (Check
// reports it).
func Pairs(t reflect.Type) []Pair {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if v, ok := pairsCache.Load(t); ok {
		return v.([]Pair)
	}
	keys := keysOf(t, nil)
	have := map[string]bool{}
	for _, k := range keys {
		have[strings.ToLower(k)] = true
	}
	var out []Pair
	for _, k := range keys {
		if n := NewKey(k); n != "" && !have[strings.ToLower(n)] {
			out = append(out, Pair{k, n})
		}
	}
	pairsCache.Store(t, out)
	return out
}

// Check reports an old key in t whose new name is already another key.
func Check(t reflect.Type) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	keys := keysOf(t, nil)
	have := map[string]bool{}
	for _, k := range keys {
		have[strings.ToLower(k)] = true
	}
	for _, k := range keys {
		if n := NewKey(k); n != "" && have[strings.ToLower(n)] {
			return fmt.Errorf("%s: key %q's new name %q is already a key", t, k, n)
		}
	}
	return nil
}

func keysOf(t reflect.Type, seen []reflect.Type) []string {
	if t.Kind() != reflect.Struct {
		return nil
	}
	for _, s := range seen {
		if s == t {
			return nil
		}
	}
	seen = append(seen, t)
	var keys []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				keys = append(keys, keysOf(ft, seen)...)
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		keys = append(keys, name)
	}
	return keys
}

// Marshal encodes v, a struct (or pointer to one) with its old JSON tags,
// writing each renamed key under its new name alone. Call it from
// MarshalJSON with v converted to a type without the method.
func Marshal(v any) ([]byte, error) {
	b, err := marshalNoEscape(v)
	if err != nil {
		return nil, err
	}
	return RenameNew(b, Pairs(reflect.TypeOf(v))...)
}

// Unmarshal decodes data into v, a pointer to a struct with its old JSON
// tags, reading each renamed key from its new name when that is present and
// from its old name otherwise. Call it from UnmarshalJSON with v converted
// to a type without the method.
func Unmarshal(data []byte, v any) error {
	b, err := PreferNew(data, Pairs(reflect.TypeOf(v))...)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// Normalize rewrites data, a JSON object meant for dst, so that it uses only
// dst's old keys: a new key's value replaces the old key's. It is for strict
// decoders (DisallowUnknownFields), which a custom UnmarshalJSON would make
// lenient. Nested structs, slices and map values are normalized too.
func Normalize(data []byte, dst any) ([]byte, error) {
	// Anything but one JSON value goes back untouched, so the caller's
	// decoder still reports trailing data and syntax errors itself.
	dec := json.NewDecoder(bytes.NewReader(data))
	var v json.RawMessage
	if dec.Decode(&v) != nil || len(bytes.TrimSpace(data[dec.InputOffset():])) > 0 {
		return data, nil
	}
	return normalizeValue(data, reflect.TypeOf(dst)), nil
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// The caller's encoder escapes HTML when it was asked to: encoding/json
	// re-escapes a Marshaler's output.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

type member struct {
	key string
	val json.RawMessage
}

// members splits a JSON object into its members in order; ok is false when
// data is not an object.
func members(data []byte) (ms []member, ok bool, err error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if _, err := dec.Token(); err != nil {
		return nil, false, err
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, false, err
		}
		k, _ := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, false, err
		}
		ms = append(ms, member{k, v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, false, err
	}
	return ms, true, nil
}

func encode(ms []member) []byte {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, m := range ms {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, _ := marshalNoEscape(m.key)
		buf.Write(k)
		buf.WriteByte(':')
		buf.Write(m.val)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// RenameNew returns the JSON object data with each pair's old key written
// under its new name alone. A new key already present wins and the old one
// goes. Anything but an object is returned unchanged.
func RenameNew(data []byte, pairs ...Pair) ([]byte, error) {
	if len(pairs) == 0 {
		return data, nil
	}
	ms, ok, err := members(data)
	if err != nil || !ok {
		return data, err
	}
	present := map[string]bool{}
	for _, m := range ms {
		present[m.key] = true
	}
	out := make([]member, 0, len(ms))
	changed := false
	for _, m := range ms {
		drop := false
		for _, p := range pairs {
			if m.key == p.Old {
				if present[p.New] {
					drop = true
				} else {
					m.key = p.New
					present[p.New] = true
				}
				changed = true
			}
		}
		if !drop {
			out = append(out, m)
		}
	}
	if !changed {
		return data, nil
	}
	return encode(out), nil
}

// PreferNew returns the JSON object data with each pair's new key, when
// present, moved onto its old key (replacing the old key's value), so a
// decoder that knows only the old keys reads the new value. Anything but an
// object is returned unchanged.
func PreferNew(data []byte, pairs ...Pair) ([]byte, error) {
	if len(pairs) == 0 {
		return data, nil
	}
	ms, ok, err := members(data)
	if err != nil || !ok {
		return data, err
	}
	newVal := map[string]json.RawMessage{}
	for _, m := range ms {
		for _, p := range pairs {
			if m.key == p.New {
				newVal[p.Old] = m.val
			}
		}
	}
	if len(newVal) == 0 {
		return data, nil
	}
	out := make([]member, 0, len(ms))
	isNew := map[string]bool{}
	for _, p := range pairs {
		isNew[p.New] = true
	}
	for _, m := range ms {
		if isNew[m.key] {
			continue
		}
		if v, ok := newVal[m.key]; ok {
			m.val = v
			delete(newVal, m.key)
		}
		out = append(out, m)
	}
	for _, p := range pairs { // new keys with no old key beside them
		if v, ok := newVal[p.Old]; ok {
			out = append(out, member{p.Old, v})
			delete(newVal, p.Old)
		}
	}
	return encode(out), nil
}

// Merge encodes base and then extra, both structs, as one JSON object:
// base's members first. It is MarshalJSON for a struct that embeds a type
// with its own MarshalJSON, which would otherwise hide the outer fields.
func Merge(base, extra any) ([]byte, error) {
	a, err := json.Marshal(base)
	if err != nil {
		return nil, err
	}
	b, err := marshalNoEscape(extra)
	if err != nil {
		return nil, err
	}
	am, ok, err := members(a)
	if err != nil || !ok {
		return nil, fmt.Errorf("compatjson: %T is not a JSON object", base)
	}
	bm, ok, err := members(b)
	if err != nil || !ok {
		return nil, fmt.Errorf("compatjson: %T is not a JSON object", extra)
	}
	return encode(append(am, bm...)), nil
}

// OldView is data as a reader from before B1 sees it: every new key that
// stands beside its old key with the same value is removed, in objects at
// any depth; the rest is compacted. It is for tests that compare output with
// fixtures an older build wrote. Data that is not JSON is returned as it is.
func OldView(data []byte) []byte {
	var out bytes.Buffer
	dec := json.NewDecoder(bytes.NewReader(data))
	n := 0
	for {
		var v json.RawMessage
		err := dec.Decode(&v)
		if err != nil {
			if errors.Is(err, io.EOF) && n > 0 {
				return out.Bytes()
			}
			return data
		}
		if n > 0 {
			out.WriteByte('\n')
		}
		out.Write(stripNew(v))
		n++
	}
}

func stripNew(v json.RawMessage) []byte {
	t := bytes.TrimSpace(v)
	if len(t) == 0 {
		return t
	}
	switch t[0] {
	case '{':
		ms, ok, err := members(t)
		if err != nil || !ok {
			return compact(t)
		}
		vals := map[string][]byte{}
		for i := range ms {
			ms[i].val = stripNew(ms[i].val)
			vals[ms[i].key] = ms[i].val
		}
		out := ms[:0]
		for _, m := range ms {
			dup := false
			for old, val := range vals {
				if NewKey(old) == m.key && bytes.Equal(val, m.val) {
					dup = true
				}
			}
			if !dup {
				out = append(out, m)
			}
		}
		return encode(out)
	case '[':
		var elems []json.RawMessage
		if json.Unmarshal(t, &elems) != nil {
			return compact(t)
		}
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, e := range elems {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(stripNew(e))
		}
		buf.WriteByte(']')
		return buf.Bytes()
	}
	return compact(t)
}

func compact(b []byte) []byte {
	var buf bytes.Buffer
	if json.Compact(&buf, b) != nil {
		return b
	}
	return buf.Bytes()
}

// RenameMapNew moves each key of m with a new name onto that name alone, a
// new key already present winning. It is for JSON objects built as maps,
// whose keys this build writes (error details).
func RenameMapNew[V any](m map[string]V) map[string]V {
	for k, v := range m {
		if n := NewKey(k); n != "" {
			if _, ok := m[n]; !ok {
				m[n] = v
			}
			delete(m, k)
		}
	}
	return m
}

// ToNewInMap moves each pair's old key in m onto its new key, the new value
// winning when both are there. It is for patches a reader accepts under
// either name and then works with under the new one (amendments, whose
// changed-field list names the new field).
func ToNewInMap[V any](m map[string]V, pairs ...Pair) {
	for _, p := range pairs {
		if v, ok := m[p.Old]; ok {
			if _, have := m[p.New]; !have {
				m[p.New] = v
			}
			delete(m, p.Old)
		}
	}
}

// OldViewOf is data, v's JSON as this build writes it, as a build from
// before the rename wrote it: each key v's type renamed goes back to its old
// name, in nested structs, slices and map values too. Digests hash this
// view, so a plan, request or job stored before B1, under both names in B1,
// or under the new name now all hash to the same digest. The view is
// type-aware on purpose: a key that always said "task" (task_id on some
// types) must not be mapped back just because another type's bead_id became
// task_id, and only v's type says which is which. Data that is not one JSON
// value, and values whose type carries no renamed keys (maps, raw messages),
// come back as they are.
func OldViewOf(data []byte, v any) []byte {
	b, err := Normalize(data, v)
	if err != nil {
		return data
	}
	return b
}

// PreferNewNamed is PreferNew for the given pairs in every object in data,
// at any depth. It is for closed request schemas decoded from maps (MCP
// arguments), where the only keys that can appear are the schema's own.
func PreferNewNamed(data []byte, pairs ...Pair) []byte {
	t := bytes.TrimSpace(data)
	if len(t) == 0 {
		return data
	}
	switch t[0] {
	case '{':
		b, err := PreferNew(t, pairs...)
		if err != nil {
			return data
		}
		ms, ok, err := members(b)
		if err != nil || !ok {
			return data
		}
		for i := range ms {
			ms[i].val = PreferNewNamed(ms[i].val, pairs...)
		}
		return encode(ms)
	case '[':
		var elems []json.RawMessage
		if json.Unmarshal(t, &elems) != nil {
			return data
		}
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, e := range elems {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(PreferNewNamed(e, pairs...))
		}
		buf.WriteByte(']')
		return buf.Bytes()
	}
	return data
}

// fieldTypes maps t's JSON keys to their field types, flattening embedded
// structs the way encoding/json does.
func fieldTypes(t reflect.Type, seen []reflect.Type, out map[string]reflect.Type) {
	if t.Kind() != reflect.Struct {
		return
	}
	for _, s := range seen {
		if s == t {
			return
		}
	}
	seen = append(seen, t)
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				fieldTypes(ft, seen, out)
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		if _, dup := out[name]; !dup {
			out[name] = f.Type
		}
	}
}

func normalizeValue(data []byte, t reflect.Type) []byte {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return data
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return data
	}
	switch t.Kind() {
	case reflect.Struct:
		if t == reflect.TypeOf(json.RawMessage{}) {
			return data
		}
		b, err := PreferNew(data, Pairs(t)...)
		if err != nil {
			return data
		}
		ms, ok, err := members(b)
		if err != nil || !ok {
			return b
		}
		types := map[string]reflect.Type{}
		fieldTypes(t, nil, types)
		changed := false
		for i := range ms {
			if ft, ok := types[ms[i].key]; ok {
				v := normalizeValue(ms[i].val, ft)
				if !bytes.Equal(v, ms[i].val) {
					ms[i].val, changed = v, true
				}
			}
		}
		if !changed {
			return b
		}
		return encode(ms)
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return data
		}
		var elems []json.RawMessage
		if json.Unmarshal(trimmed, &elems) != nil {
			return data
		}
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, e := range elems {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(normalizeValue(e, t.Elem()))
		}
		buf.WriteByte(']')
		return buf.Bytes()
	case reflect.Map:
		ms, ok, err := members(trimmed)
		if err != nil || !ok {
			return data
		}
		for i := range ms {
			ms[i].val = normalizeValue(ms[i].val, t.Elem())
		}
		return encode(ms)
	}
	return data
}

// PairsOf is Pairs for T.
func PairsOf[T any]() []Pair { return Pairs(reflect.TypeOf((*T)(nil))) }

// PreferNewInMap moves each pair's new key in m onto its old key, the new
// value winning. It is for patches and argument maps keyed by field name.
func PreferNewInMap[V any](m map[string]V, pairs ...Pair) {
	for _, p := range pairs {
		if v, ok := m[p.New]; ok {
			m[p.Old] = v
			delete(m, p.New)
		}
	}
}
