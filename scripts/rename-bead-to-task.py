#!/usr/bin/env python3
"""Rename "bead" to "task" across the repository: phase A of GitHub issue 434.

Usage:
    scripts/rename-bead-to-task.py <repo-root> [--no-gofmt] [--no-goldens]

Phase A changes prose and identifiers only. Every name that is persisted or
crosses a process boundary stays exactly as it is (see the exception tables
below); phase B adds the new names beside them.

The script is idempotent: running it again on its own output changes nothing.
It is meant to be run on a clean checkout of main, so an in-flight branch can
be converted the same way before it merges main:

  * Go files are tokenized. Identifiers are renamed (through COLLISIONS where
    the plain rename would collide or read as nonsense). Comments and string
    literals with whitespace in them are prose. A string literal without
    whitespace is a wire name (a JSON key, flag name, environment variable,
    event kind or file name) and is kept, except for RENAME_LITERALS; in
    non-test files each kept wire literal listed in COMPAT_CONSTANTS is
    replaced by a named constant in a generated compat_names.go. Struct tags
    are kept and marked with a short comment.
  * JavaScript and TypeScript files are tokenized the same way. Identifiers
    are renamed except property names (after "."), object keys and
    shorthand properties (expanded to "bead: task"), which are wire names;
    an identifier whose new name is already used in the same file is left
    alone rather than risk a collision.
  * Markdown, templates, unit files, Python and shell scripts are prose.
  * Prose never touches the PROTECTED patterns.
  * Files whose names say bead are renamed with git mv.
  * Changed Go files are gofmt'd and the golden files are regenerated with
    the tests' update flags. The screenshots in docs/images are left for
    scripts/demo/screenshots.sh, which redraws them from the demo data.
"""

import os
import re
import subprocess
import sys

# ---------------------------------------------------------------------------
# Table 1: exceptions. These are compatibility names kept for phase B.
# ---------------------------------------------------------------------------

# Paths never edited (prefix match). Persisted data, the legacy bd shim and
# generated files.
EXCLUDED_PATHS = [
    "internal/store/postgres/migrations/",  # persisted schema: column names
    "testdata/protocol/",  # persisted state fixtures: JSON keys, digests
    "scripts/bd-shim",  # the legacy bd shim
    "scripts/rename-bead-to-task.py",  # this script
    "compat_guard_test.go",  # the guard: names what it allows
    "compat_wire_test.go",  # pins the wire names this script keeps
    "testdata/help/",  # goldens, regenerated with -update-help
    "testdata/guides/",  # goldens, regenerated with -update-guides
    "docs/images/",  # screenshots: scripts/demo/screenshots.sh redraws them
]

# Extensions whose content is data, never prose: only their file names move.
DATA_EXTENSIONS = {
    ".json", ".jsonl", ".sql", ".svg", ".png", ".gif", ".mp4", ".golden",
    ".sum", ".mod", ".ico", ".woff", ".woff2", ".pem",
}

# Patterns prose never changes: environment variables, flags, JSON keys,
# snake_case wire keys (JSON fields, SQL columns, event kinds, MCP names),
# state-directory and fixture file names, DOM data attributes and the CSS
# class the server and the web UI share, key=value output, plan ops, URLs.
PROTECTED = [
    r"https?://[^\s)\]>\"'`]+",  # URLs
    r"(?<![A-Za-z0-9_])(?=[A-Z0-9_]*_)[A-Z0-9_]*BEAD[A-Z0-9_]*(?![A-Za-z0-9_])",  # env vars
    r"(?<![\w-])--?beads?\b",  # flag names
    r"(?<![A-Za-z0-9_])[a-z0-9_]*(?:_beads?|beads?_)[a-z0-9_]*(?![A-Za-z0-9_])",  # snake_case keys
    r"\\?[\"'`]beads?\\?[\"'`]",  # quoted keys: "bead", 'beads', `bead`
    r"(?<![\w)\]])\.beads?\b",  # .beads directory, jq paths
    r"data-[\w-]*?beads?[\w-]*",  # DOM data attributes
    r"class=\\?[\"']beads?\b",  # the shared CSS class
    r"(?<![\w-])beads?=",  # key=value output and kwargs
    r"(?<![\w-])beads?\.(?:json|jsonl|db|role)\b",  # fixture and legacy bd files
    r"(?<![\w.])bead\.(?:close|hold|resume)\b",  # plan ops
    r"(?<![\w-])(?:beads-cache|beads-key|qm-beads|bead-closed)(?![\w])",  # state files, reasons
]

# Go string literals renamed even though they have no whitespace: output
# headers and prose built from escapes.
RENAME_LITERALS = {
    '"AT\\tCATEGORY\\tBEAD\\tROLE\\tTOOL\\tFINGERPRINT\\tSUMMARY"',
    '"BEAD\\tSTATE\\tROUND\\tHEAD\\tREVIEWER"',
    '"BEAD\\tSTATUS\\tTARGET\\tCLASS\\tLEVEL\\tAUTO\\tBLOCKED_BY\\tTITLE"',
    '"`<bead>...`"',
    '"/wt/closed-bead"',  # a test fixture path the test's expected output names
    '"tj/backend-c1-bead"',  # the same fixture's branch
}

# Wire literals in non-test Go files, each replaced by one named constant in
# the package's generated compat_names.go. A literal missing here is kept
# as it is (and the guard test reports it).
COMPAT_CONSTANTS = {
    '"bead"': ("compatTaskKey", "JSON key, query parameter and flag name"),
    '"beads"': ("compatTasksKey", "JSON key, flag name, store backend name and run directory"),
    '"--bead"': ("compatTaskFlag", "flag"),
    '"-bead"': ("compatTaskFlagShort", "flag"),
    '"QUARTERMASTER_BEAD"': ("compatEnvTask", "environment variable"),
    '"QUARTERMASTER_BEAD="': ("compatEnvTaskAssign", "environment variable"),
    '"BEADS_DIR"': ("compatEnvTasksDir", "environment variable"),
    '"BEADS_DIR="': ("compatEnvTasksDirAssign", "environment variable"),
    '"BEADS_ACTOR"': ("compatEnvTasksActor", "environment variable"),
    '"BEADS_ACTOR="': ("compatEnvTasksActorAssign", "environment variable"),
    '"BEADS_ACTOR=pi"': ("compatEnvTasksActorPi", "environment variable"),
    '"BEADS_ACTOR=verifier"': ("compatEnvTasksActorVerifier", "environment variable"),
    '"BEADS_"': ("compatEnvTasksPrefix", "environment variable prefix"),
    '".beads"': ("compatTasksDirName", "legacy database directory name"),
    '"bead_closed"': ("compatEventTaskClosed", "event kind"),
    '"bead-closed"': ("compatReasonTaskClosed", "event reason"),
    '"bead.close"': ("compatOpTaskClose", "plan op"),
    '"bead.hold"': ("compatOpTaskHold", "plan op"),
    '"bead.resume"': ("compatOpTaskResume", "plan op"),
    '"bead_note"': ("compatKindTaskNote", "receipt kind"),
    '"own_bead"': ("compatScopeOwnTask", "scope name"),
    '"bead_scope"': ("compatTaskScope", "error code"),
    '"outside_bead_scope"': ("compatOutsideTaskScope", "error code"),
    '"invalid_worker_bead_env"': ("compatInvalidWorkerTaskEnv", "error code"),
    '"invalid_spec_bead"': ("compatInvalidSpecTask", "error code"),
    '"bead="': ("compatTaskKV", "key=value output and filter"),
    '"bead=%s\\n"': ("compatTaskKVLine", "key=value output"),
    '"bead_status=%s\\n"': ("compatTaskStatusKVLine", "key=value output"),
    '"`bead`"': ("compatTaskKVDoc", "key=value output key, documented"),
    '"`bead_status`"': ("compatTaskStatusKVDoc", "key=value output key, documented"),
}

COMPAT_FILE = "compat_names.go"
TAG_COMMENT = "compat: phase B (#434)"

# Exact edits applied before the rename, for wire names that are Go field
# names (an untagged field's name is its JSON key): give the field a tag
# carrying its current key so the rename leaves the key as it is.
PRE_EDITS = [
    ("executor.go", "\t\tvar p struct{ Bead string }\n", '\t\tvar p struct {\n\t\t\tBead string `json:"Bead"`\n\t\t}\n'),
    ("state.go", "\tBead        Bead\n\tAgent       *Agent\n", '\tBead        Bead `json:"Bead"`\n\tAgent       *Agent\n'),
]

# Prose phrases about the retired Beads product, rewritten before the
# word-level rename so they name what is left of it.
PHRASES = [
    ("legacy Dolt/MySQL Beads backend", "legacy Dolt/MySQL `bd` backend"),
    ("Beads proxy", "`bd` proxy"),
    ("Beads key", "`bd` proxy key"),
    ("Beads transport", "`bd` transport"),
    ("Beads S3 sync remote", "`bd` S3 sync remote"),
    ("the Beads database", "the task database"),
    ("The Beads DB and its S3 sync", "The task database and its S3 sync"),
    ("their state in Beads", "their state in the task store"),
    ("Beads stays one database", "The task store stays one database"),
    ("Beads remains the only state", "The task store remains the only state"),
    ("Beads stays the only state", "The task store stays the only state"),
    ("Beads is **not**", "The task store is **not**"),
    ("real Beads connection", "real task store connection"),
    ("real Beads writes", "real task store writes"),
    ("Fixture Beads only", "Fixture task store only"),
    ("fixture Herdr and Beads", "fixture Herdr and task store"),
]

# ---------------------------------------------------------------------------
# Table 2: collisions. Go identifiers whose plain rename would collide with
# an existing name or read as nonsense; the existing name is kept and the
# former-bead identifier gets the name here.
# ---------------------------------------------------------------------------
COLLISIONS = {
    # Converters from the store's Task to the root package's former Bead.
    "taskToBead": "taskFromStore",
    "tasksToBeads": "tasksFromStore",
    "loadAllTaskBeads": "loadAllTasks",
}

# Per-file collisions: a local whose plain rename would shadow or merge with
# an existing local of the new name in the same scope. Keyed "path:name".
FILE_COLLISIONS = {
    "task_cmd.go:beads": "bdTasks",
    "store_lineage_test.go:targetBead": "targetTaskID",
}

# ---------------------------------------------------------------------------

CASES = {"bead": "task", "Bead": "Task", "BEAD": "TASK"}
WORD = re.compile(r"BEAD|Bead|bead")
PROTECTED_RE = re.compile("|".join("(?:%s)" % p for p in PROTECTED))
IDENT_IN_PROSE = None  # built from COLLISIONS
RENAMED_FILES = set()  # old paths of the files this run renamed


def case_replace(s):
    return WORD.sub(lambda m: CASES[m.group()], s)


def rename_ident(name, path=""):
    if path + ":" + name in FILE_COLLISIONS:
        return FILE_COLLISIONS[path + ":" + name]
    if name in COLLISIONS:
        return COLLISIONS[name]
    return case_replace(name)


def prose(text):
    """Rename bead to task in prose, leaving PROTECTED spans alone."""
    if not WORD.search(text):
        return text
    for old, new in PHRASES:
        text = text.replace(old, new)
    out, last = [], 0
    for m in PROTECTED_RE.finditer(text):
        out.append(_prose_gap(text[last:m.start()]))
        out.append(m.group())
        last = m.end()
    out.append(_prose_gap(text[last:]))
    return "".join(out)


def _prose_gap(s):
    if not WORD.search(s):
        return s
    if IDENT_IN_PROSE is not None:
        s = IDENT_IN_PROSE.sub(lambda m: COLLISIONS[m.group()], s)
    return case_replace(s)


# ---------------------------------------------------------------------------
# Go
# ---------------------------------------------------------------------------

GO_TOKEN = re.compile(r"""
 (?P<lc>//[^\n]*)
|(?P<bc>/\*.*?\*/)
|(?P<raw>`[^`]*`)
|(?P<str>"(?:\\.|[^"\\\n])*")
|(?P<rune>'(?:\\.|[^'\\\n])*')
|(?P<num>\.?[0-9][0-9A-Za-z_.]*(?:[eEpP][+-][0-9_]+)?)
|(?P<id>[A-Za-z_][A-Za-z0-9_]*)
|(?P<other>.)
""", re.S | re.X)

STRUCT_TAG = re.compile(r'^[`"](?:\w+:\\?"[^"\\]*\\?"\s*)+[`"]$')
SQL_HINT = re.compile(r"\b(?:SELECT|INSERT INTO|UPDATE|DELETE FROM|COALESCE)\b|qm_core\.|->>'|^`delegation_id, at, state, ")


def go_literal(tok, is_test, used_consts):
    if not WORD.search(tok):
        return tok
    if STRUCT_TAG.match(tok):
        return tok
    if tok in RENAME_LITERALS or tok[1:-1] in RENAMED_FILES:
        return case_replace(tok)
    if not re.search(r"\s", tok):
        if not is_test and tok in COMPAT_CONSTANTS:
            name = COMPAT_CONSTANTS[tok][0]
            used_consts.add(name)
            return name
        return tok
    if SQL_HINT.search(tok):
        return tok
    return prose(tok)


def go_source(src, is_test, path=""):
    used = set()
    out = []
    for m in GO_TOKEN.finditer(src):
        kind, tok = m.lastgroup, m.group()
        if kind == "id":
            tok = rename_ident(tok, path) if WORD.search(tok) else tok
        elif kind in ("lc", "bc"):
            tok = prose(tok)
        elif kind in ("str", "raw"):
            tok = go_literal(tok, is_test, used)
        out.append(tok)
    return mark_tags("".join(out)), used


TAG_LINE = re.compile(r"`[^`\n]*\b(?:json|toml):\"[^\"\n]*(?:bead|Bead)[^`\n]*`")


def mark_tags(src):
    lines = src.split("\n")
    for i, line in enumerate(lines):
        m = TAG_LINE.search(line)
        if not m or TAG_COMMENT in line:
            continue
        rest = line[m.end():]
        if "//" in rest:
            j = m.end() + rest.index("//")
            lines[i] = line[:j] + "// " + TAG_COMMENT + ";" + line[j + 2:]
        else:
            lines[i] = line + " // " + TAG_COMMENT
    return "\n".join(lines)


def compat_file(pkg, names):
    by_name = {v[0]: (lit, v[1]) for lit, v in COMPAT_CONSTANTS.items()}
    width = max(len(n) for n in names)
    rows = []
    for n in sorted(names, key=lambda n: list(by_name).index(n)):
        lit, what = by_name[n]
        rows.append("\t%s = %s // %s" % (n.ljust(width), lit, what))
    return (
        "// Code generated by scripts/rename-bead-to-task.py; DO NOT EDIT.\n\n"
        "package %s\n\n"
        "// Compatibility names kept for phase B of GitHub issue 434. The repository\n"
        "// calls a task a task, but these strings are persisted or cross a process\n"
        "// boundary (environment variables, flag names, JSON keys, event kinds, plan\n"
        "// ops, error codes and file names), so phase A leaves them as they were and\n"
        "// phase B adds the new names beside them.\n"
        "const (\n%s\n)\n" % (pkg, "\n".join(rows))
    )


# ---------------------------------------------------------------------------
# JavaScript and TypeScript
# ---------------------------------------------------------------------------

JS_REGEX_AFTER_WORDS = {"return", "typeof", "case", "do", "else", "in", "of", "new",
                        "delete", "void", "throw", "instanceof", "yield", "await"}
JS_ID = re.compile(r"[A-Za-z_$][A-Za-z0-9_$]*")


def js_scan(src, i, stop_brace):
    """Tokenize JavaScript from i. Returns (tokens, end). With stop_brace the
    scan ends at the "}" closing a template substitution."""
    toks = []
    depth = 0
    n = len(src)
    prev = None  # last significant token (kind, text)
    while i < n:
        c = src[i]
        if src.startswith("//", i):
            j = src.find("\n", i)
            j = n if j < 0 else j
            toks.append(("comment", src[i:j]))
            i = j
        elif src.startswith("/*", i):
            j = src.find("*/", i + 2)
            j = n if j < 0 else j + 2
            toks.append(("comment", src[i:j]))
            i = j
        elif c in "\"'":
            j = i + 1
            while j < n and src[j] != c and src[j] != "\n":
                j += 2 if src[j] == "\\" else 1
            j = min(j + 1, n)
            toks.append(("str", src[i:j]))
            prev = ("str", src[i:j])
            i = j
        elif c == "`":
            parts = []
            j = i + 1
            start = j
            while j < n and src[j] != "`":
                if src[j] == "\\":
                    j += 2
                elif src.startswith("${", j):
                    parts.append(("text", src[start:j]))
                    sub, j = js_scan(src, j + 2, True)
                    parts.append(("expr", sub))
                    start = j
                else:
                    j += 1
            parts.append(("text", src[start:j]))
            toks.append(("tpl", parts))
            prev = ("tpl", "")
            i = j + 1
        elif c == "/" and _js_regex_ok(prev):
            j = i + 1
            in_class = False
            while j < n and src[j] != "\n":
                if src[j] == "\\":
                    j += 2
                    continue
                if src[j] == "[":
                    in_class = True
                elif src[j] == "]":
                    in_class = False
                elif src[j] == "/" and not in_class:
                    break
                j += 1
            j += 1
            while j < n and src[j].isalpha():
                j += 1
            toks.append(("regex", src[i:j]))
            prev = ("regex", src[i:j])
            i = j
        elif c.isalpha() or c in "_$":
            m = JS_ID.match(src, i)
            toks.append(("id", m.group()))
            prev = ("id", m.group())
            i = m.end()
        elif c.isdigit():
            m = re.compile(r"[0-9][0-9A-Za-z_.]*").match(src, i)
            toks.append(("num", m.group()))
            prev = ("num", m.group())
            i = m.end()
        elif c.isspace():
            m = re.compile(r"\s+").match(src, i)
            toks.append(("ws", m.group()))
            i = m.end()
        else:
            if c == "{":
                depth += 1
            elif c == "}":
                if stop_brace and depth == 0:
                    return toks, i + 1
                depth -= 1
            toks.append(("punct", c))
            prev = ("punct", c)
            i += 1
    return toks, i


def _js_regex_ok(prev):
    if prev is None:
        return True
    kind, text = prev
    if kind == "punct":
        return text in "(,=:[!&|?{};+-*%<>~^"
    if kind == "id":
        return text in JS_REGEX_AFTER_WORDS
    return False


def js_idents(toks, acc):
    for kind, val in toks:
        if kind == "id":
            acc.add(val)
        elif kind == "tpl":
            for pk, pv in val:
                if pk == "expr":
                    js_idents(pv, acc)
    return acc


def js_emit(toks, idents, skipped):
    sig = [k for k, (kind, _) in enumerate(toks) if kind not in ("ws", "comment")]
    pos = {k: n for n, k in enumerate(sig)}
    stack = []  # open brackets; "o" is a "{" opening an object literal or pattern
    out = []

    def sig_at(n):
        return toks[sig[n]] if 0 <= n < len(sig) else ("", "")

    for k, (kind, val) in enumerate(toks):
        if kind == "punct":
            if val in "([":
                stack.append(val)
            elif val == "{":
                b = sig_at(pos[k] - 1)
                obj = (b[0] == "punct" and b[1] in "(,=:[?!|&") or (
                    b[0] == "id" and b[1] in ("return", "const", "let", "var", "yield", "await"))
                stack.append("o" if obj else "{")
            elif val in ")]}" and stack:
                stack.pop()
            out.append(val)
        elif kind == "id":
            if not WORD.search(val):
                out.append(val)
                continue
            n = pos[k]
            before, after, after2 = sig_at(n - 1), sig_at(n + 1), sig_at(n + 2)
            spread = before == ("punct", ".") and sig_at(n - 2) == ("punct", ".")
            inner = stack[-1] if stack else ""
            new = case_replace(val)
            if (before == ("punct", ".") and not spread) or before == ("punct", "#"):
                out.append(val)  # property: a wire name or a DOM name
            elif before[0] == "punct" and before[1] in "{,;" and inner in "{o" and inner and (
                    after == ("punct", ":") or (after == ("punct", "?") and after2 == ("punct", ":"))):
                out.append(val)  # object key or type member
            elif new in idents:
                skipped.add(val)
                out.append(val)
            elif before[0] == "punct" and before[1] in "{," and inner == "o" and after[0] == "punct" and after[1] in ",}=":
                out.append("%s: %s" % (val, new))  # shorthand property: keep the key
            else:
                out.append(new)
        elif kind in ("comment", "regex"):
            out.append(prose(val) if kind == "comment" or re.search(r"\s", val) else val)
        elif kind == "str":
            out.append(prose(val) if re.search(r"\s", val) else val)
        elif kind == "tpl":
            s = "`"
            for pk, pv in val:
                if pk == "text":
                    s += prose(pv)
                else:
                    s += "${" + js_emit(pv, idents, skipped) + "}"
            out.append(s + "`")
        else:
            out.append(val)
    return "".join(out)


def js_source(src, path, skipped_report):
    toks, _ = js_scan(src, 0, False)
    idents = js_idents(toks, set())
    skipped = set()
    out = js_emit(toks, idents, skipped)
    for s in sorted(skipped):
        skipped_report.append("%s: kept identifier %s (its new name is taken)" % (path, s))
    return out


# ---------------------------------------------------------------------------
# Driver
# ---------------------------------------------------------------------------

def git(root, *args):
    return subprocess.run(["git", "-C", root, *args], check=True, capture_output=True, text=True).stdout


def excluded(path):
    return any(path == p or path.startswith(p) for p in EXCLUDED_PATHS)


def renamed_path(path):
    d, b = os.path.split(path)
    return os.path.join(d, case_replace(b)) if WORD.search(b) else path


def main():
    global IDENT_IN_PROSE
    args = [a for a in sys.argv[1:] if not a.startswith("--")]
    flags = {a for a in sys.argv[1:] if a.startswith("--")}
    if len(args) != 1:
        sys.exit(__doc__)
    root = os.path.abspath(args[0])
    if COLLISIONS:
        IDENT_IN_PROSE = re.compile(r"\b(?:%s)\b" % "|".join(map(re.escape, sorted(COLLISIONS, key=len, reverse=True))))

    for path, old, new in PRE_EDITS:
        p = os.path.join(root, path)
        if os.path.exists(p):
            s = open(p, encoding="utf-8").read()
            if old in s:
                open(p, "w", encoding="utf-8").write(s.replace(old, new, 1))

    files = [f for f in git(root, "ls-files", "-z").split("\0") if f]
    for f in files:
        if excluded(f) or not os.path.isfile(os.path.join(root, f)):
            continue
        new = renamed_path(f)
        if new != f:
            git(root, "mv", f, new)
            RENAMED_FILES.add(f)
    files = [f for f in git(root, "ls-files", "-z").split("\0") if f]

    changed_go = []
    pkg_consts = {}
    skipped = []
    for f in files:
        p = os.path.join(root, f)
        if excluded(f) or not os.path.isfile(p) or os.path.islink(p):
            continue
        ext = os.path.splitext(f)[1]
        if ext in DATA_EXTENSIONS:
            continue
        try:
            src = open(p, encoding="utf-8").read()
        except UnicodeDecodeError:
            continue
        if ext == ".go":
            if os.path.basename(f) == COMPAT_FILE:
                continue
            out, used = go_source(src, f.endswith("_test.go"), renamed_path(f))
            if not f.endswith("_test.go"):
                pkg_consts.setdefault(os.path.dirname(f), set()).update(used)
        elif ext in (".js", ".mjs", ".ts"):
            out = js_source(src, f, skipped)
        else:
            out = prose(src)
        if out != src:
            open(p, "w", encoding="utf-8").write(out)
            if ext == ".go":
                changed_go.append(f)

    # Constants already in use from an earlier run stay declared.
    names = {v[0] for v in COMPAT_CONSTANTS.values()}
    for f in files:
        if f.endswith(".go") and not f.endswith("_test.go") and os.path.basename(f) != COMPAT_FILE and not excluded(f):
            p = os.path.join(root, f)
            if os.path.isfile(p):
                used = set(re.findall(r"\b(compat[A-Z]\w*)\b", open(p, encoding="utf-8").read())) & names
                if used:
                    pkg_consts.setdefault(os.path.dirname(f), set()).update(used)
    for d, used in sorted(pkg_consts.items()):
        if not used:
            continue
        pkg = None
        for f in sorted(os.listdir(os.path.join(root, d) if d else root)):
            if f.endswith(".go") and not f.endswith("_test.go") and f != COMPAT_FILE:
                m = re.search(r"^package (\w+)", open(os.path.join(root, d, f), encoding="utf-8").read(), re.M)
                if m:
                    pkg = m.group(1)
                    break
        rel = os.path.join(d, COMPAT_FILE)
        p = os.path.join(root, rel)
        content = compat_file(pkg, used)
        if not os.path.exists(p) or open(p, encoding="utf-8").read() != content:
            open(p, "w", encoding="utf-8").write(content)
            changed_go.append(rel)
            git(root, "add", "--intent-to-add", rel)

    if changed_go and "--no-gofmt" not in flags:
        subprocess.run(["gofmt", "-w", *changed_go], cwd=root, check=True)
    for line in skipped:
        print(line, file=sys.stderr)
    if "--no-goldens" not in flags:
        env = dict(os.environ, GOFLAGS="-buildvcs=false")
        subprocess.run(["go", "test", "-count=1", "-run",
                        "^(TestCmdUsageGolden|TestCmdRegistryHelpGolden|TestCoordinatorGuideDirectGolden|TestCoordinatorGuideLayer2Golden)$",
                        ".", "-update-help", "-update-guides"], cwd=root, check=True, env=env)


if __name__ == "__main__":
    main()
