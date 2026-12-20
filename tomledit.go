package main

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// A small text editor for config.toml. The operator writes that file by
// hand, with comments, banners and an order that means something to them,
// so a command that changes it must not decode and re-encode it. This
// scanner finds statements (tables, array tables, key/values and the lines
// around them) and edits them in place: it removes whole tables and keys
// and replaces single values, and every other byte stays as it was.
//
// It knows enough TOML to find where a statement ends (quoted and dotted
// keys, multi-line strings, arrays across lines, comments) and no more.
// checkTOMLEdit is the proof that an edit did only what it meant to: it
// decodes the old and new text with the real parser and compares them.

type tomlStmtKind int

const (
	tomlBlank tomlStmtKind = iota
	tomlComment
	tomlTable      // [a.b]
	tomlArrayTable // [[a.b]]
	tomlKeyValue
)

// tomlStmt is one statement. path is the effective path: for a table its
// own, for a key/value the table's path plus the key. An element of an array
// of tables is "#<n>", counted from 0, so [[intake.rules]]'s third entry is
// intake/rules/#2.
type tomlStmt struct {
	kind        tomlStmtKind
	first, last int // line indices, inclusive
	path        []string
	valStart    int // key/value: byte offsets of the value in the source
	valEnd      int
}

type tomlText struct {
	src        string
	lines      []string
	lineStarts []int
	stmts      []tomlStmt
	lineStmt   []int // statement index of each line
}

// tomlEdit is what to change. remove holds effective paths: a table whose
// path starts with one goes with its body, a key/value under one goes, and an
// array element ("#n") goes whole. replace maps a key/value's joined path to
// its new value.
type tomlEdit struct {
	remove  [][]string
	replace map[string]tomlValue
}

// tomlValue is a replacement value as TOML text and as the decoder reads it.
type tomlValue struct {
	text  string
	value any
}

func tomlPathKey(path []string) string { return strings.Join(path, "\x00") }

func tomlPathHasPrefix(path, prefix []string) bool {
	return len(path) >= len(prefix) && slices.Equal(path[:len(prefix)], prefix)
}

// tomlQuote is s as a TOML basic string.
func tomlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// tomlStringArray is a single-line TOML array of strings.
func tomlStringArray(items []string) tomlValue {
	quoted := make([]string, len(items))
	value := make([]any, len(items))
	for i, s := range items {
		quoted[i] = tomlQuote(s)
		value[i] = s
	}
	return tomlValue{text: "[" + strings.Join(quoted, ", ") + "]", value: value}
}

func scanTOMLText(src string) (*tomlText, error) {
	t := &tomlText{src: src}
	start := 0
	for {
		t.lineStarts = append(t.lineStarts, start)
		nl := strings.IndexByte(src[start:], '\n')
		if nl < 0 {
			t.lines = append(t.lines, src[start:])
			break
		}
		t.lines = append(t.lines, src[start:start+nl])
		start += nl + 1
	}
	t.lineStmt = make([]int, len(t.lines))
	var table []string
	arrays := map[string]int{} // effective array path -> its current element
	resolve := func(parts []string) []string {
		var out []string
		for _, p := range parts {
			out = append(out, p)
			if n, ok := arrays[tomlPathKey(out)]; ok {
				out = append(out, "#"+strconv.Itoa(n))
			}
		}
		return out
	}
	for i := 0; i < len(t.lines); {
		line := t.lines[i]
		trimmed := strings.TrimSpace(line)
		st := tomlStmt{first: i, last: i}
		switch {
		case trimmed == "":
			st.kind = tomlBlank
		case strings.HasPrefix(trimmed, "#"):
			st.kind = tomlComment
		case strings.HasPrefix(trimmed, "[["):
			parts, rest, err := parseTOMLKey(trimmed[2:])
			if err != nil || !tomlHeaderEnd(rest, "]]") {
				return nil, fmt.Errorf("line %d: can't read table header %q", i+1, trimmed)
			}
			parent := resolve(parts[:len(parts)-1])
			arr := append(parent, parts[len(parts)-1])
			n, seen := arrays[tomlPathKey(arr)]
			if seen {
				n++
			}
			arrays[tomlPathKey(arr)] = n
			table = append(slices.Clone(arr), "#"+strconv.Itoa(n))
			st.kind, st.path = tomlArrayTable, table
		case strings.HasPrefix(trimmed, "["):
			parts, rest, err := parseTOMLKey(trimmed[1:])
			if err != nil || !tomlHeaderEnd(rest, "]") {
				return nil, fmt.Errorf("line %d: can't read table header %q", i+1, trimmed)
			}
			table = resolve(parts)
			st.kind, st.path = tomlTable, table
		default:
			base := t.lineStarts[i]
			parts, rest, err := parseTOMLKey(line)
			if err != nil {
				return nil, fmt.Errorf("line %d: can't read key in %q: %w", i+1, trimmed, err)
			}
			after := strings.TrimLeft(rest, " \t")
			if !strings.HasPrefix(after, "=") {
				return nil, fmt.Errorf("line %d: no = after key in %q", i+1, trimmed)
			}
			pos := base + len(line) - len(after) + 1
			for pos < len(src) && (src[pos] == ' ' || src[pos] == '\t') {
				pos++
			}
			end, err := tomlValueEnd(src, pos)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", i+1, err)
			}
			st.kind = tomlKeyValue
			st.path = append(slices.Clone(table), parts...)
			st.valStart, st.valEnd = pos, end
			st.last = t.lineAt(end - 1)
		}
		for l := st.first; l <= st.last; l++ {
			t.lineStmt[l] = len(t.stmts)
		}
		t.stmts = append(t.stmts, st)
		i = st.last + 1
	}
	return t, nil
}

func (t *tomlText) lineAt(off int) int {
	i, found := slices.BinarySearch(t.lineStarts, off)
	if found {
		return i
	}
	return i - 1
}

// tomlHeaderEnd reports whether rest is a header's close: the brackets,
// then nothing but space and an optional comment.
func tomlHeaderEnd(rest, close string) bool {
	rest = strings.TrimLeft(rest, " \t")
	if !strings.HasPrefix(rest, close) {
		return false
	}
	rest = strings.TrimSpace(rest[len(close):])
	return rest == "" || strings.HasPrefix(rest, "#")
}

// parseTOMLKey reads a dotted key (bare, "basic" or 'literal' parts) from
// the start of s, after leading space, and returns the parts and the text
// after the key.
func parseTOMLKey(s string) ([]string, string, error) {
	var parts []string
	i := 0
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			return nil, "", errors.New("key ends early")
		}
		switch s[i] {
		case '"':
			j := i + 1
			for j < len(s) && s[j] != '"' {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(s) {
				return nil, "", errors.New("unterminated quoted key")
			}
			part, err := strconv.Unquote(s[i : j+1])
			if err != nil {
				return nil, "", err
			}
			parts = append(parts, part)
			i = j + 1
		case '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, "", errors.New("unterminated literal key")
			}
			parts = append(parts, s[i+1:i+1+j])
			i += j + 2
		default:
			j := i
			for j < len(s) && (s[j] == '_' || s[j] == '-' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= '0' && s[j] <= '9') {
				j++
			}
			if j == i {
				return nil, "", fmt.Errorf("unexpected %q", s[i])
			}
			parts = append(parts, s[i:j])
			i = j
		}
		k := i
		for k < len(s) && (s[k] == ' ' || s[k] == '\t') {
			k++
		}
		if k < len(s) && s[k] == '.' {
			i = k + 1
			continue
		}
		return parts, s[i:], nil
	}
}

// tomlValueEnd is the offset just past the value that starts at pos: past
// its closing quote or bracket, before any trailing space or comment.
func tomlValueEnd(s string, pos int) (int, error) {
	depth, last := 0, pos
	i := pos
	for i < len(s) {
		c := s[i]
		switch {
		case strings.HasPrefix(s[i:], `"""`):
			j := i + 3
			for {
				if j >= len(s) {
					return 0, errors.New(`unterminated """ string`)
				}
				if s[j] == '\\' {
					j += 2
					continue
				}
				if strings.HasPrefix(s[j:], `"""`) {
					j += 3
					for extra := 0; extra < 2 && j < len(s) && s[j] == '"'; extra++ {
						j++
					}
					break
				}
				j++
			}
			i, last = j, j
		case strings.HasPrefix(s[i:], `'''`):
			j := strings.Index(s[i+3:], `'''`)
			if j < 0 {
				return 0, errors.New(`unterminated ''' string`)
			}
			j = i + 3 + j + 3
			for extra := 0; extra < 2 && j < len(s) && s[j] == '\''; extra++ {
				j++
			}
			i, last = j, j
		case c == '"':
			j := i + 1
			for j < len(s) && s[j] != '"' && s[j] != '\n' {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(s) || s[j] != '"' {
				return 0, errors.New("unterminated string")
			}
			i, last = j+1, j+1
		case c == '\'':
			j := strings.IndexAny(s[i+1:], "'\n")
			if j < 0 || s[i+1+j] != '\'' {
				return 0, errors.New("unterminated literal string")
			}
			i, last = i+j+2, i+j+2
		case c == '[' || c == '{':
			depth++
			i, last = i+1, i+1
		case c == ']' || c == '}':
			depth--
			i, last = i+1, i+1
		case c == '#':
			nl := strings.IndexByte(s[i:], '\n')
			if nl < 0 {
				i = len(s)
			} else {
				i += nl
			}
			if depth <= 0 {
				return last, nil
			}
		case c == '\n':
			if depth <= 0 {
				return last, nil
			}
			i++
		case c == ' ' || c == '\t' || c == '\r':
			i++
		default:
			i, last = i+1, i+1
		}
	}
	if depth > 0 {
		return 0, errors.New("unterminated array or inline table")
	}
	return last, nil
}

func (e tomlEdit) removes(path []string) bool {
	return slices.ContainsFunc(e.remove, func(p []string) bool { return tomlPathHasPrefix(path, p) })
}

func (t *tomlText) isHeader(i int) bool {
	k := t.stmts[i].kind
	return k == tomlTable || k == tomlArrayTable
}

// attachedStart is the first line of the comment run directly above
// statement i (no blank line between), or its own first line.
func (t *tomlText) attachedStart(i int) int {
	first := t.stmts[i].first
	for first > 0 && t.stmts[t.lineStmt[first-1]].kind == tomlComment {
		first--
	}
	return first
}

// tomlChange is an edit's result: the new text, and the lines it changed.
type tomlChange struct {
	text string
	diff string
}

// tomlReplacement is a key/value's new text, from its first line through
// last.
type tomlReplacement struct {
	last int
	text string
}

// apply returns the source with e made. A replacement that finds no
// key/value is an error; a removal that matches nothing is not (the check
// that follows compares what came out).
func (t *tomlText) apply(e tomlEdit) (tomlChange, error) {
	removed := t.removedLines(e)
	replaced, err := t.replacements(e, removed)
	if err != nil {
		return tomlChange{}, err
	}
	return tomlChange{text: t.render(removed, replaced), diff: t.diff(removed, replaced)}, nil
}

// removedLines marks the lines e removes.
func (t *tomlText) removedLines(e tomlEdit) []bool {
	removed := make([]bool, len(t.lines))
	mark := func(from, to int) { // [from, to)
		for l := from; l < to; l++ {
			removed[l] = true
		}
	}
	// A removed table goes from its attached comments to the next header's,
	// leaving the blank lines between them to the seam below.
	for i, st := range t.stmts {
		if t.isHeader(i) && e.removes(st.path) {
			mark(t.attachedStart(i), t.tableEnd(i))
		}
	}
	// A removed key/value goes alone, unless every key/value in its
	// paragraph goes, when the paragraph's comments go too.
	headerComment := t.headerComments()
	for _, st := range t.stmts {
		if st.kind != tomlKeyValue || removed[st.first] || !e.removes(st.path) {
			continue
		}
		mark(st.first, st.last+1)
		if lo, hi, whole := t.paragraph(st, headerComment, e); whole {
			mark(lo, hi+1)
		}
	}
	t.collapseSeams(removed)
	return removed
}

// headerComments marks the comment lines directly above a header, which
// belong to it.
func (t *tomlText) headerComments() []bool {
	out := make([]bool, len(t.lines))
	for i := range t.stmts {
		if t.isHeader(i) {
			for l := t.attachedStart(i); l < t.stmts[i].first; l++ {
				out[l] = true
			}
		}
	}
	return out
}

// tableEnd is the line after table i's body, before the next header's
// attached comments and any blank lines ahead of them.
func (t *tomlText) tableEnd(i int) int {
	end := len(t.lines)
	for j := i + 1; j < len(t.stmts); j++ {
		if t.isHeader(j) {
			end = t.attachedStart(j)
			break
		}
	}
	for end > t.stmts[i].first && strings.TrimSpace(t.lines[end-1]) == "" {
		end--
	}
	return end
}

// paragraph is the run of key/values and loose comments around st, with no
// blank line or header in it, and whether e removes every key/value in it.
func (t *tomlText) paragraph(st tomlStmt, headerComment []bool, e tomlEdit) (lo, hi int, whole bool) {
	inPara := func(l int) bool {
		k := t.stmts[t.lineStmt[l]].kind
		return (k == tomlComment && !headerComment[l]) || k == tomlKeyValue
	}
	lo, hi = st.first, st.last
	for lo > 0 && inPara(lo-1) {
		lo--
	}
	for hi+1 < len(t.lines) && inPara(hi+1) {
		hi++
	}
	for l := lo; l <= hi; l++ {
		if s := t.stmts[t.lineStmt[l]]; s.kind == tomlKeyValue && !e.removes(s.path) {
			return lo, hi, false
		}
	}
	return lo, hi, true
}

// collapseSeams makes a blank line on both sides of a removed run one.
func (t *tomlText) collapseSeams(removed []bool) {
	for l := 0; l < len(t.lines); {
		if !removed[l] {
			l++
			continue
		}
		end := l
		for end < len(t.lines) && removed[end] {
			end++
		}
		blankBefore := l == 0 || strings.TrimSpace(t.lines[l-1]) == ""
		if blankBefore && end+1 < len(t.lines) && strings.TrimSpace(t.lines[end]) == "" {
			removed[end] = true
			end++
		}
		l = end
	}
}

// replacements are e's new values by first line. Each keeps its key,
// spacing and trailing comment.
func (t *tomlText) replacements(e tomlEdit, removed []bool) (map[int]tomlReplacement, error) {
	out := map[int]tomlReplacement{}
	found := map[string]bool{}
	for _, st := range t.stmts {
		if st.kind != tomlKeyValue || removed[st.first] {
			continue
		}
		v, ok := e.replace[tomlPathKey(st.path)]
		if !ok {
			continue
		}
		lineEnd := len(t.src)
		if st.last+1 < len(t.lineStarts) {
			lineEnd = t.lineStarts[st.last+1] - 1
		}
		out[st.first] = tomlReplacement{st.last, t.src[t.lineStarts[st.first]:st.valStart] + v.text + t.src[st.valEnd:lineEnd]}
		found[tomlPathKey(st.path)] = true
	}
	for _, k := range slices.Sorted(maps.Keys(e.replace)) {
		if !found[k] {
			return nil, fmt.Errorf("no %s to replace", strings.ReplaceAll(k, "\x00", "."))
		}
	}
	return out, nil
}

func (t *tomlText) render(removed []bool, replaced map[int]tomlReplacement) string {
	var b strings.Builder
	for l := 0; l < len(t.lines); l++ {
		if removed[l] {
			continue
		}
		line := t.lines[l]
		if r, ok := replaced[l]; ok {
			line, l = r.text, r.last
		}
		b.WriteString(line)
		if l+1 < len(t.lines) {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// diff shows each changed run with two lines of context, numbered as in the
// old file.
func (t *tomlText) diff(removed []bool, replaced map[int]tomlReplacement) string {
	const context = 2
	changed := slices.Clone(removed)
	for first, r := range replaced {
		for l := first; l <= r.last; l++ {
			changed[l] = true
		}
	}
	// hunkEnd is the end of the changed run starting at l, taking in later
	// runs whose context would touch it.
	hunkEnd := func(l int) int {
		for {
			for l < len(t.lines) && changed[l] {
				l++
			}
			next := l
			for next < len(t.lines) && next <= l+2*context && !changed[next] {
				next++
			}
			if next >= len(t.lines) || !changed[next] {
				return l
			}
			l = next
		}
	}
	var d strings.Builder
	for l := 0; l < len(t.lines); {
		if !changed[l] {
			l++
			continue
		}
		from, end := max(l-context, 0), min(hunkEnd(l)+context, len(t.lines))
		fmt.Fprintf(&d, "@@ line %d @@\n", from+1)
		for k := from; k < end; k++ {
			r, isReplaced := replaced[k]
			switch {
			case isReplaced:
				for j := k; j <= r.last; j++ {
					d.WriteString("-" + t.lines[j] + "\n")
				}
				for _, nl := range strings.Split(r.text, "\n") {
					d.WriteString("+" + nl + "\n")
				}
				k = r.last
			case removed[k]:
				d.WriteString("-" + t.lines[k] + "\n")
			default:
				d.WriteString(" " + t.lines[k] + "\n")
			}
		}
		l = end
	}
	return d.String()
}

// checkTOMLEdit proves newSrc is oldSrc with e made and nothing else: both
// are decoded, e is applied to the old tree, and the trees must match. Empty
// tables are ignored, since a table left with no keys reads the same as no
// table at all.
func checkTOMLEdit(oldSrc, newSrc string, e tomlEdit) error {
	var want, got map[string]any
	if _, err := toml.Decode(oldSrc, &want); err != nil {
		return fmt.Errorf("the current file doesn't parse: %w", err)
	}
	if _, err := toml.Decode(newSrc, &got); err != nil {
		return fmt.Errorf("the edited file doesn't parse: %w", err)
	}
	if err := applyTOMLEditTree(want, e); err != nil {
		return err
	}
	pruneEmptyTOML(want)
	pruneEmptyTOML(got)
	if !reflect.DeepEqual(want, got) {
		return fmt.Errorf("the edited file differs from the plan at %s", firstTOMLDiff(want, got, ""))
	}
	return nil
}

// tomlTreeParent walks tree to the table holding path's last element.
func tomlTreeParent(tree map[string]any, path []string) (map[string]any, bool) {
	var node any = tree
	for _, seg := range path[:len(path)-1] {
		if n, ok := strings.CutPrefix(seg, "#"); ok {
			idx, err := strconv.Atoi(n)
			if err != nil {
				return nil, false
			}
			switch arr := node.(type) {
			case []map[string]any:
				if idx >= len(arr) {
					return nil, false
				}
				node = arr[idx]
			case []any:
				if idx >= len(arr) {
					return nil, false
				}
				node = arr[idx]
			default:
				return nil, false
			}
			continue
		}
		m, ok := node.(map[string]any)
		if !ok {
			return nil, false
		}
		if node, ok = m[seg]; !ok {
			return nil, false
		}
	}
	m, ok := node.(map[string]any)
	return m, ok
}

func applyTOMLEditTree(tree map[string]any, e tomlEdit) error {
	type element struct {
		path []string
		idx  int
	}
	var elements []element
	for _, p := range e.remove {
		last := p[len(p)-1]
		if n, ok := strings.CutPrefix(last, "#"); ok {
			idx, err := strconv.Atoi(n)
			if err != nil {
				return fmt.Errorf("bad element %q", last)
			}
			elements = append(elements, element{p[:len(p)-1], idx})
			continue
		}
		if parent, ok := tomlTreeParent(tree, p); ok {
			delete(parent, last)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(e.replace)) {
		p := strings.Split(k, "\x00")
		parent, ok := tomlTreeParent(tree, p)
		if !ok {
			return fmt.Errorf("no %s to replace", strings.Join(p, "."))
		}
		parent[p[len(p)-1]] = e.replace[k].value
	}
	// Elements last and highest first, so every index is the original one.
	slices.SortFunc(elements, func(a, b element) int { return b.idx - a.idx })
	for _, el := range elements {
		parent, ok := tomlTreeParent(tree, el.path)
		if !ok {
			continue
		}
		key := el.path[len(el.path)-1]
		// Removing the last element leaves no key at all in the text, so
		// the tree drops it too; an empty array the file wrote itself is
		// untouched by this and still compared.
		switch arr := parent[key].(type) {
		case []map[string]any:
			if el.idx < len(arr) {
				if left := slices.Delete(slices.Clone(arr), el.idx, el.idx+1); len(left) == 0 {
					delete(parent, key)
				} else {
					parent[key] = left
				}
			}
		case []any:
			if el.idx < len(arr) {
				if left := slices.Delete(slices.Clone(arr), el.idx, el.idx+1); len(left) == 0 {
					delete(parent, key)
				} else {
					parent[key] = left
				}
			}
		}
	}
	return nil
}

// pruneEmptyTOML drops tables with no keys, innermost first.
func pruneEmptyTOML(node any) bool {
	switch n := node.(type) {
	case map[string]any:
		for k, v := range n {
			if _, isTable := v.(map[string]any); isTable && pruneEmptyTOML(v) {
				delete(n, k)
				continue
			}
			pruneEmptyTOML(v)
		}
		return len(n) == 0
	case []map[string]any:
		for _, m := range n {
			pruneEmptyTOML(m)
		}
	case []any:
		for _, v := range n {
			pruneEmptyTOML(v)
		}
	}
	return false
}

// firstTOMLDiff names the first path where a and b differ.
func firstTOMLDiff(a, b any, at string) string {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		keys := slices.Sorted(maps.Keys(am))
		for k := range bm {
			if _, ok := am[k]; !ok {
				keys = append(keys, k)
			}
		}
		for _, k := range keys {
			if !reflect.DeepEqual(am[k], bm[k]) {
				return firstTOMLDiff(am[k], bm[k], strings.TrimPrefix(at+"."+k, "."))
			}
		}
	}
	if at == "" {
		return "the top level"
	}
	return at
}
