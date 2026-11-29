#!/usr/bin/env bash
# Quartermaster reusable .auto/hooks/after.sh bridge for pi-autoresearch v2.0.0.
#
# Reads AfterHookPayload JSON from stdin and:
#   - Emits `quartermaster card milestone` on baseline keeps and significant
#     keep wins (default >= 2.0% improvement over prior best).
#   - Emits a warning milestone, records a structured `quartermaster card ask`
#     question card (setting bead status to needs_me), and prints a steer
#     directive when the iteration budget (maxIterations) or a non-keep
#     plateau (discard / crash / checks_failed) is reached.
#
# Environment variables (optional):
#   QUARTERMASTER_BEAD                 Bead ID for card milestone / ask calls.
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
import subprocess
import sys
from pathlib import Path


def finite_float(val):
    if isinstance(val, bool) or not isinstance(val, (int, float)):
        return None
    f = float(val)
    return f if math.isfinite(f) else None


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
        all_runs = log_runs if same_last else [*log_runs, run_entry]
        prior_runs = log_runs[:-1] if same_last else log_runs
    else:
        all_runs = [run_entry]
        prior_runs = []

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

    bead = (os.environ.get("QUARTERMASTER_BEAD") or "").strip()
    qm_bin = (os.environ.get("QUARTERMASTER_BIN") or "quartermaster").strip() or "quartermaster"

    # 1. Emit milestone on baseline keep or significant improvement keep.
    if bead and status == "keep" and metric is not None:
        if prev_best is None:
            summary = f"baseline #{run_num or 1}: {metric_name}={fmt_metric(metric, metric_unit)}"
            if desc:
                summary += f" — {desc}"
            args = ["card", "milestone", bead, "--phase", "experiment_baseline", "--status", "ok", "--summary", summary]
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
                    args = ["card", "milestone", bead, "--phase", "experiment_win", "--status", "ok", "--summary", summary]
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
        asked = False
        if bead:
            run_qm(
                qm_bin,
                ["card", "milestone", bead, "--phase", "experiment_budget_reached", "--status", "warn", "--summary", summary],
            )
            if ask_on_stop:
                asked = run_qm(
                    qm_bin,
                    [
                        "card", "ask", bead,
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
        asked = False
        if bead:
            run_qm(
                qm_bin,
                ["card", "milestone", bead, "--phase", "experiment_plateau", "--status", "warn", "--summary", summary],
            )
            if ask_on_stop:
                asked = run_qm(
                    qm_bin,
                    [
                        "card", "ask", bead,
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
