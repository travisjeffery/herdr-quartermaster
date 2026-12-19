#!/usr/bin/env bash
# Quartermaster reusable .auto/hooks/after.sh bridge for pi-autoresearch v2.0.0.
#
# Reads AfterHookPayload JSON from stdin and:
#   - Emits `quartermaster card milestone` on baseline keeps and significant
#     keep wins (default >= 2.0% improvement over prior best).
#   - Emits a warning milestone, records a structured `quartermaster card ask`
#     question card (setting task status to needs_me), and prints a steer
#     directive when the iteration budget (maxIterations) or a non-keep
#     plateau (discard / crash / checks_failed) is reached.
#
# Environment variables (optional):
#   QUARTERMASTER_TASK                 Task ID for card milestone / ask calls.
#   QUARTERMASTER_BIN                  Path to quartermaster binary (default: quartermaster).
#   QUARTERMASTER_AUTORESEARCH_MANIFEST Path to pinned manifest.json for max_iterations.
#   QM_AUTORESEARCH_MIN_WIN_PCT        Minimum % improvement to emit milestone (default: 2.0).
#   QM_AUTORESEARCH_PLATEAU_RUNS       Consecutive non-keeps before plateau stop (default: 6).
#   QM_AUTORESEARCH_ASK_ON_STOP        Set to 0 to skip `card ask` and only steer ask_user.
set -euo pipefail

PY_CODE="$(cat <<'PY'
import json
import math
import os
import re
import subprocess
import sys
from pathlib import Path

TIMING_LINE_RE = re.compile(r"^TIMING (start|end) ([a-zA-Z0-9_.:/-]{1,80})(?: (\d+(?:\.\d+)?))?$")


def finite_float(val):
    if isinstance(val, bool) or not isinstance(val, (int, float)):
        return None
    f = float(val)
    return f if math.isfinite(f) else None


def non_neg_float(val):
    f = finite_float(val)
    return f if f is not None and f >= 0.0 else None


def fmt_duration(seconds):
    s = non_neg_float(seconds)
    if s is None:
        return None
    if 0.0 < s < 1.0:
        return f"{s:.1f}s"
    total = int(round(s))
    if total < 60:
        return f"{total}s"
    if total < 3600:
        return f"{total // 60}m {total % 60}s"
    return f"{total // 3600}h {(total // 60) % 60}m {total % 60}s"


def parse_timing_markers(raw):
    if isinstance(raw, str):
        lines = raw.splitlines()
    elif isinstance(raw, list):
        lines = [item for item in raw if isinstance(item, str)]
    else:
        return []
    open_stacks = {}
    spans = []
    for raw_line in lines:
        m = TIMING_LINE_RE.match(raw_line.strip())
        if not m:
            continue
        event, name, ts_raw = m.group(1), m.group(2), m.group(3)
        if ts_raw is None:
            continue
        try:
            at = float(ts_raw)
        except ValueError:
            continue
        if not math.isfinite(at):
            continue
        stack = open_stacks.setdefault(name, [])
        if event == "start":
            stack.append(at)
        elif stack:
            start = stack.pop()
            if at >= start:
                source = "automatic" if name in ("run_experiment", "checks") else "custom"
                spans.append({"name": name, "startedAt": start, "endedAt": at, "source": source})
    return spans


def union_ms(intervals):
    segs = sorted((a, b) for a, b in intervals if b > a)
    covered = 0.0
    cursor = float("-inf")
    for a, b in segs:
        if b > cursor:
            covered += b - max(a, cursor)
            cursor = b
    return covered


def longest_exclusive_span(spans):
    if not spans:
        return None
    by_name = {}
    for idx, sp in enumerate(spans):
        children = []
        for jdx, other in enumerate(spans):
            if jdx == idx:
                continue
            if other["startedAt"] >= sp["startedAt"] and other["endedAt"] <= sp["endedAt"]:
                strictly_smaller = other["startedAt"] > sp["startedAt"] or other["endedAt"] < sp["endedAt"]
                custom_over_auto = sp["source"] == "automatic" and other["source"] == "custom"
                if strictly_smaller or custom_over_auto:
                    children.append((other["startedAt"], other["endedAt"]))
        children.sort(key=lambda pair: pair[0])
        cursor = sp["startedAt"]
        exc = by_name.setdefault(sp["name"], [])
        for c_start, c_end in children:
            if c_start > cursor:
                exc.append((cursor, c_start))
            cursor = max(cursor, c_end)
        if cursor < sp["endedAt"]:
            exc.append((cursor, sp["endedAt"]))
    best_name, best_sec = None, -1.0
    for name, intervals in by_name.items():
        sec = union_ms(intervals) / 1000.0
        if sec > best_sec:
            best_name, best_sec = name, sec
    return (best_name, best_sec) if best_name is not None else None


def extract_timing(entry):
    if not isinstance(entry, dict):
        return None
    raw = entry.get("timing")
    if raw is None:
        raw = entry.get("TIMING")
    if raw is None:
        return None
    if isinstance(raw, (str, list)):
        parsed_spans = parse_timing_markers(raw)
        if not parsed_spans:
            return None
        raw = {"spans": parsed_spans}
    if not isinstance(raw, dict):
        return None

    loop_s = non_neg_float(raw.get("loopSeconds"))
    if loop_s is None:
        loop_s = non_neg_float(raw.get("loop_seconds"))
    run_s = non_neg_float(raw.get("runSeconds"))
    if run_s is None:
        run_s = non_neg_float(raw.get("run_seconds"))
    checks_s = non_neg_float(raw.get("checksSeconds"))
    if checks_s is None:
        checks_s = non_neg_float(raw.get("checks_seconds"))

    longest = None
    raw_longest = raw.get("longest")
    if isinstance(raw_longest, dict):
        lname = str(raw_longest.get("name") or "").strip()
        lsec = non_neg_float(raw_longest.get("seconds"))
        if lname and lsec is not None:
            longest = (lname, lsec)

    spans = []
    raw_spans = raw.get("spans")
    if isinstance(raw_spans, list):
        for sp in raw_spans:
            if not isinstance(sp, dict):
                continue
            name = str(sp.get("name") or "").strip()
            st = finite_float(sp.get("startedAt"))
            en = finite_float(sp.get("endedAt"))
            if not name or st is None or en is None or en < st:
                continue
            src = sp.get("source")
            if src not in ("custom", "automatic"):
                src = "custom"
            spans.append({"name": name, "startedAt": st, "endedAt": en, "source": src})

    if spans:
        if run_s is None:
            auto_run = [
                (sp["endedAt"] - sp["startedAt"]) / 1000.0
                for sp in spans
                if sp["source"] == "automatic" and sp["name"] == "run_experiment"
            ]
            if auto_run:
                run_s = sum(auto_run)
        if checks_s is None:
            auto_checks = [
                (sp["endedAt"] - sp["startedAt"]) / 1000.0
                for sp in spans
                if sp["source"] == "automatic" and sp["name"] == "checks"
            ]
            if auto_checks:
                checks_s = sum(auto_checks)
        if longest is None:
            longest = longest_exclusive_span(spans)

    if loop_s is None and run_s is None and checks_s is None and longest is None:
        return None
    return {"loop": loop_s, "run": run_s, "checks": checks_s, "longest": longest}


def format_timing_parts(timing):
    if not timing:
        return ""
    parts = []
    if timing.get("loop") is not None:
        parts.append(f"loop {fmt_duration(timing['loop'])}")
    if timing.get("run") is not None:
        parts.append(f"run {fmt_duration(timing['run'])}")
    if timing.get("checks") is not None and timing["checks"] > 0:
        parts.append(f"checks {fmt_duration(timing['checks'])}")
    longest = timing.get("longest")
    if longest is not None:
        parts.append(f"longest: {longest[0]} {fmt_duration(longest[1])}")
    return ", ".join(parts)


def format_run_timing(timing):
    body = format_timing_parts(timing)
    return f"timing: {body}" if body else ""


def summarize_segment_timing(runs, segment):
    timings = []
    for r in runs:
        if r.get("segment", 0) != segment:
            continue
        t = extract_timing(r)
        if t is not None:
            timings.append(t)
    if not timings:
        return ""
    if len(timings) == 1:
        return format_run_timing(timings[0])
    loop_vals = [t["loop"] for t in timings if t["loop"] is not None]
    run_vals = [t["run"] for t in timings if t["run"] is not None]
    checks_vals = [t["checks"] for t in timings if t["checks"] is not None]
    longest_vals = [t["longest"] for t in timings if t["longest"] is not None]
    agg = {
        "loop": sum(loop_vals) if loop_vals else None,
        "run": sum(run_vals) if run_vals else None,
        "checks": sum(checks_vals) if checks_vals else None,
        "longest": max(longest_vals, key=lambda x: x[1]) if longest_vals else None,
    }
    body = format_timing_parts(agg)
    return f"timing ({len(timings)} runs): {body}" if body else ""


def fmt_metric(val, unit):
    if val is None:
        return "n/a"
    if abs(val - round(val)) < 1e-9:
        num = str(int(round(val)))
    else:
        num = f"{val:.4g}"
    return f"{num}{unit}" if unit else num


def read_json_file(p):
    try:
        return json.loads(Path(p).read_text(encoding="utf-8"))
    except Exception:
        return None


def load_max_iterations(cwd):
    manifest_path = (os.environ.get("QUARTERMASTER_AUTORESEARCH_MANIFEST") or "").strip()
    if manifest_path:
        data = read_json_file(manifest_path)
        if isinstance(data, dict):
            mi = data.get("max_iterations")
            if isinstance(mi, int) and not isinstance(mi, bool) and mi > 0:
                return mi
    for rel in (".auto/config.json", "autoresearch.config.json"):
        data = read_json_file(Path(cwd) / rel)
        if isinstance(data, dict):
            mi = data.get("maxIterations")
            if isinstance(mi, (int, float)) and not isinstance(mi, bool) and mi > 0:
                return int(mi)
    return None


def load_log_runs(cwd):
    for rel in (".auto/log.jsonl", "autoresearch.jsonl"):
        p = Path(cwd) / rel
        if not p.is_file():
            continue
        runs = []
        try:
            for line in p.read_text(encoding="utf-8").splitlines():
                line = line.strip()
                if not line:
                    continue
                try:
                    rec = json.loads(line)
                except Exception:
                    continue
                if not isinstance(rec, dict):
                    continue
                if rec.get("type") in ("config", "hook"):
                    continue
                if isinstance(rec.get("status"), str):
                    runs.append(rec)
        except Exception:
            return []
        return runs
    return []


def run_qm(qm_bin, args):
    try:
        proc = subprocess.run(
            [qm_bin, *args],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=15,
            check=False,
        )
        if proc.returncode != 0:
            msg = (proc.stderr or proc.stdout or "").strip()
            if msg:
                print(f"quartermaster after-hook warning: {msg}", file=sys.stderr)
            return False
        return True
    except Exception as exc:
        print(f"quartermaster after-hook warning: {exc}", file=sys.stderr)
        return False


def main():
    raw = sys.stdin.read().strip()
    if not raw:
        return 0
    try:
        payload = json.loads(raw)
    except Exception:
        return 0
    if not isinstance(payload, dict) or payload.get("event") != "after":
        return 0

    cwd = str(payload.get("cwd") or os.getcwd())
    run_entry = payload.get("run_entry") if isinstance(payload.get("run_entry"), dict) else {}
    session = payload.get("session") if isinstance(payload.get("session"), dict) else {}

    status = str(run_entry.get("status") or "").strip().lower()
    if not status:
        return 0

    metric = finite_float(run_entry.get("metric"))
    metric_name = str(session.get("metric_name") or run_entry.get("metricName") or "metric").strip()
    metric_unit = str(session.get("metric_unit") or run_entry.get("metricUnit") or "").strip()
    direction = str(session.get("direction") or run_entry.get("direction") or "lower").strip().lower()
    if direction not in ("lower", "higher"):
        direction = "lower"

    baseline = finite_float(session.get("baseline_metric"))
    best_metric = finite_float(session.get("best_metric"))
    commit = str(run_entry.get("commit") or "").strip()
    desc = " ".join(str(run_entry.get("description") or "").split())[:140]
    segment = run_entry.get("segment", 0)
    run_num = run_entry.get("run")
    if not isinstance(run_num, int) or isinstance(run_num, bool):
        rc = session.get("run_count")
        run_num = int(rc) if isinstance(rc, int) and not isinstance(rc, bool) else 0

    log_runs = load_log_runs(cwd)
    if log_runs:
        last = log_runs[-1]
        same_last = (
            last.get("run") == run_entry.get("run")
            and last.get("status") == run_entry.get("status")
            and (
                last.get("timestamp") == run_entry.get("timestamp")
                or run_entry.get("timestamp") is None
            )
        )
        if same_last:
            merged_last = dict(last)
            if extract_timing(merged_last) is None and extract_timing(run_entry) is not None:
                if "timing" in run_entry:
                    merged_last["timing"] = run_entry["timing"]
                elif "TIMING" in run_entry:
                    merged_last["TIMING"] = run_entry["TIMING"]
            all_runs = [*log_runs[:-1], merged_last]
            prior_runs = log_runs[:-1]
        else:
            all_runs = [*log_runs, run_entry]
            prior_runs = log_runs
    else:
        all_runs = [run_entry]
        prior_runs = []

    run_timing = extract_timing(run_entry)
    if run_timing is None and all_runs:
        run_timing = extract_timing(all_runs[-1])
    run_timing_text = format_run_timing(run_timing)
    segment_timing_text = summarize_segment_timing(all_runs, segment)

    prior_keeps = []
    for r in prior_runs:
        if r.get("segment", 0) != segment:
            continue
        if str(r.get("status") or "").strip().lower() != "keep":
            continue
        m = finite_float(r.get("metric"))
        if m is not None:
            prior_keeps.append(m)

    prev_best = None
    if prior_keeps:
        prev_best = min(prior_keeps) if direction == "lower" else max(prior_keeps)

    all_keeps = list(prior_keeps)
    if status == "keep" and metric is not None:
        all_keeps.append(metric)
    if best_metric is None and all_keeps:
        best_metric = min(all_keeps) if direction == "lower" else max(all_keeps)
    if baseline is None and all_keeps:
        baseline = all_keeps[0]

    consecutive_non_keeps = 0
    for r in reversed(all_runs):
        if r.get("segment", 0) != segment:
            break
        if str(r.get("status") or "").strip().lower() == "keep":
            break
        consecutive_non_keeps += 1

    session_count = session.get("run_count")
    session_count = int(session_count) if isinstance(session_count, int) and not isinstance(session_count, bool) else 0
    total_runs = max(len(all_runs), session_count, run_num)

    try:
        min_win_pct = float(os.environ.get("QM_AUTORESEARCH_MIN_WIN_PCT", "2.0"))
    except ValueError:
        min_win_pct = 2.0
    try:
        plateau_runs = int(os.environ.get("QM_AUTORESEARCH_PLATEAU_RUNS", "6"))
    except ValueError:
        plateau_runs = 6
    ask_on_stop = (os.environ.get("QM_AUTORESEARCH_ASK_ON_STOP", "1").strip() != "0")

    task = (os.environ.get("QUARTERMASTER_TASK") or os.environ.get("QUARTERMASTER_BEAD") or "").strip()
    qm_bin = (os.environ.get("QUARTERMASTER_BIN") or "quartermaster").strip() or "quartermaster"

    # 1. Emit milestone on baseline keep or significant improvement keep.
    if task and status == "keep" and metric is not None:
        if prev_best is None:
            summary = f"baseline #{run_num or 1}: {metric_name}={fmt_metric(metric, metric_unit)}"
            if desc:
                summary += f" — {desc}"
            if run_timing_text:
                summary += f" | {run_timing_text}"
            args = ["card", "milestone", task, "--phase", "experiment_baseline", "--status", "ok", "--summary", summary]
            if commit:
                args.extend(["--sha", commit])
            run_qm(qm_bin, args)
        else:
            improved = (metric < prev_best) if direction == "lower" else (metric > prev_best)
            if improved:
                if prev_best == 0:
                    improv_pct = 100.0
                elif direction == "lower":
                    improv_pct = ((prev_best - metric) / abs(prev_best)) * 100.0
                else:
                    improv_pct = ((metric - prev_best) / abs(prev_best)) * 100.0
                if improv_pct >= min_win_pct:
                    sign = "-" if direction == "lower" else "+"
                    summary = (
                        f"run #{run_num or total_runs} keep: {metric_name} "
                        f"{fmt_metric(prev_best, metric_unit)} -> {fmt_metric(metric, metric_unit)} "
                        f"({sign}{improv_pct:.1f}%)"
                    )
                    if baseline is not None:
                        summary += f" [baseline {fmt_metric(baseline, metric_unit)}]"
                    if desc:
                        summary += f" — {desc}"
                    if run_timing_text:
                        summary += f" | {run_timing_text}"
                    args = ["card", "milestone", task, "--phase", "experiment_win", "--status", "ok", "--summary", summary]
                    if commit:
                        args.extend(["--sha", commit])
                    run_qm(qm_bin, args)

    # 2. Check budget cap and plateau stop conditions.
    max_iterations = load_max_iterations(cwd)
    budget_hit = max_iterations is not None and max_iterations > 0 and total_runs >= max_iterations
    plateau_hit = (not budget_hit) and plateau_runs > 0 and consecutive_non_keeps >= plateau_runs

    if budget_hit:
        best_str = fmt_metric(best_metric, metric_unit)
        base_str = fmt_metric(baseline, metric_unit)
        summary = f"reached iteration budget ({total_runs}/{max_iterations}); best {metric_name}={best_str} (baseline {base_str})"
        if segment_timing_text:
            summary += f" | {segment_timing_text}"
        asked = False
        if task:
            run_qm(
                qm_bin,
                ["card", "milestone", task, "--phase", "experiment_budget_reached", "--status", "warn", "--summary", summary],
            )
            if ask_on_stop:
                asked = run_qm(
                    qm_bin,
                    [
                        "card", "ask", task,
                        "--question", f"Autoresearch reached iteration budget ({total_runs}/{max_iterations}; best {metric_name}={best_str}). How should I proceed?",
                        "--option", "Finalize winning changes cleanly (strip .auto/ and autoresearch.*) and continue to review/PR",
                        "--option", "Extend campaign budget with a new pinned manifest and maxIterations",
                        "--option", "Stop campaign without publishing changes",
                        "--recommend", "1",
                        "--rationale", "Iteration budget reached; finalize verified gains cleanly.",
                        "--class", "2",
                        "--class-reason", "finalize or extend bounded autoresearch campaign",
                    ],
                )
        if asked:
            print(
                f"STOP: Autoresearch iteration budget reached ({total_runs}/{max_iterations}; best {metric_name}={best_str}). "
                "Recorded needs_me question card. Do not start new experiments; wait for the operator's answer or finalize cleanly if authorized."
            )
        else:
            print(
                f"STOP: Autoresearch iteration budget reached ({total_runs}/{max_iterations}; best {metric_name}={best_str}). "
                "Do not start new experiments. Call ask_user to pause at needs_me, or finalize cleanly (strip .auto/ and remove autoresearch:running)."
            )
        return 0

    if plateau_hit:
        best_str = fmt_metric(best_metric, metric_unit)
        summary = f"plateau after {consecutive_non_keeps} consecutive non-keeps (latest: {status}); best {metric_name}={best_str}"
        if segment_timing_text:
            summary += f" | {segment_timing_text}"
        asked = False
        if task:
            run_qm(
                qm_bin,
                ["card", "milestone", task, "--phase", "experiment_plateau", "--status", "warn", "--summary", summary],
            )
            if ask_on_stop:
                asked = run_qm(
                    qm_bin,
                    [
                        "card", "ask", task,
                        "--question", f"Autoresearch hit plateau ({consecutive_non_keeps} consecutive non-keeps; best {metric_name}={best_str}). How should I proceed?",
                        "--option", "Finalize current best changes cleanly (strip .auto/ and autoresearch.*) and continue to review/PR",
                        "--option", "Continue exploring a new direction within remaining iteration budget",
                        "--option", "Stop campaign without publishing changes",
                        "--recommend", "1",
                        "--rationale", "Diminishing returns across consecutive non-keeps.",
                        "--class", "2",
                        "--class-reason", "decide next step after autoresearch plateau",
                    ],
                )
        if asked:
            print(
                f"STOP: Autoresearch plateau detected ({consecutive_non_keeps} consecutive non-keeps, latest {status}; best {metric_name}={best_str}). "
                "Recorded needs_me question card. Pause the loop and wait for the operator's decision."
            )
        else:
            print(
                f"STOP: Autoresearch plateau detected ({consecutive_non_keeps} consecutive non-keeps, latest {status}; best {metric_name}={best_str}). "
                "Pause the loop and call ask_user to escalate to needs_me, or finalize current best changes cleanly."
            )
        return 0

    return 0


if __name__ == "__main__":
    raise SystemExit(main())
PY
)"
exec python3 -c "$PY_CODE"
