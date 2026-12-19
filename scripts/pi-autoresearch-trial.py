#!/usr/bin/env python3
"""Isolated offline end-to-end trial for constraint-gated role:autoresearch.

Builds a scratch quartermaster binary inside a fresh 0700 temp directory and
exercises a bounded optimization campaign end-to-end with zero live network,
zero live LLM calls, and zero modifications to user configuration or tasks:

  1. Fail-closed dispatch gates (missing spend bound, over-cap maxIterations,
     held lock:bench-cpu mutex) and passing dispatch creating the worktree,
     installing .auto/hooks/after.sh, and writing mode-0600 manifest.json.
  2. Real pi/quartermaster.ts extension loaded under Node exercising:
     - keep (baseline #1) -> experiment_baseline milestone recorded via card CLI
     - keep (significant win #2) -> experiment_win milestone recorded via card CLI
     - discard (#3) -> reverted cleanly, no bogus win milestone
     - checks_failed (#4) -> functional constraint failure reverted cleanly
     - tamper attempts blocked: edit/write to .auto/checks.sh, frozen_contract.txt,
       manifest.json, explicit run_experiment command override, and out-of-band
       SHA-256 tamper caught before run_experiment
     - session_compact skips task prime under QUARTERMASTER_ROLE=autoresearch
  3. Unfinalized PR handoff (bash + gh shim), review request, and quartermaster
     close all fail closed while .auto/ or autoresearch.* remain in branch diff.
  4. Clean .auto/-free branch finalization removes autoresearch:running, passes
     quartermaster autoresearch check-clean, and closes cleanly via verifier.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tempfile


def run(cmd, *, cwd=None, env=None, check=True, input_text=None):
    p = subprocess.run(
        cmd,
        cwd=cwd,
        env=env,
        input=input_text,
        text=True,
        capture_output=True,
        check=False,
        timeout=60,
    )
    if check and p.returncode != 0:
        raise RuntimeError(
            f"command failed (exit {p.returncode}): {cmd}\nstdout:\n{p.stdout}\nstderr:\n{p.stderr}"
        )
    return p


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--keep", action="store_true", help="Retain temporary trial directory for inspection")
    args = parser.parse_args()

    assert shutil.which("go"), "go must be installed"
    assert shutil.which("node"), "node must be installed"
    assert shutil.which("git"), "git must be installed"

    repo_root = Path(__file__).resolve().parent.parent
    root = Path(tempfile.mkdtemp(prefix="qm-pi-autoresearch-trial-"))
    root.chmod(0o700)
    print(f"Trial artifacts: {root}", flush=True)

    try:
        repo = root / "repo"
        worktree = root / "worktree"
        harness_src = root / "harness"
        config_dir = root / "config"
        state_dir = root / "state"
        bin_dir = root / "bin"
        ext_dir = root / "ext"
        for p in (repo, harness_src / ".auto", config_dir, state_dir, bin_dir, ext_dir):
            p.mkdir(parents=True, mode=0o700, exist_ok=True)

        # 1. Build scratch quartermaster binary without mutating the repo.
        qm = bin_dir / "quartermaster"
        build = run(["go", "build", "-buildvcs=false", "-p", "2", "-o", str(qm), "."], cwd=repo_root)
        assert qm.is_file(), build.stderr

        # 2. Initialize isolated git repository with a target file and a frozen contract.
        for gargs in (
            ["init", "-b", "main"],
            ["config", "user.email", "trial@example.com"],
            ["config", "user.name", "Trial"],
        ):
            run(["git", "-C", str(repo), *gargs])

        (repo / "work.py").write_text(
            "#!/usr/bin/env python3\n"
            "COST = 100\n"
            "VALID = True\n"
            "if __name__ == '__main__':\n"
            "    print(f'METRIC cost_ms={COST}')\n"
        )
        (repo / "frozen_contract.txt").write_text("CONTRACT_VERSION=1\nREQUIRED_VALID=true\n")
        run(["git", "-C", str(repo), "add", "."])
        run(["git", "-C", str(repo), "commit", "-m", "initial baseline"])

        # 3. Create pinned local autoresearch extension placeholder + SHA-256.
        pinned_ext = ext_dir / "index.ts"
        pinned_ext.write_text("export default function () {}\n")
        ext_sha = hashlib.sha256(pinned_ext.read_bytes()).hexdigest()

        # 4. Author pinned harness scripts (.auto/measure.sh, .auto/checks.sh, .auto/config.json).
        measure_sh = harness_src / ".auto" / "measure.sh"
        measure_sh.write_text("#!/usr/bin/env bash\nset -euo pipefail\npython3 work.py\n")
        measure_sh.chmod(0o755)

        checks_sh = harness_src / ".auto" / "checks.sh"
        checks_sh.write_text(
            "#!/usr/bin/env bash\n"
            "set -euo pipefail\n"
            "grep -q 'CONTRACT_VERSION=1' frozen_contract.txt\n"
            "python3 -c 'import work; assert work.VALID is True, \"functional invariant broken\"'\n"
        )
        checks_sh.chmod(0o755)

        (harness_src / ".auto" / "config.json").write_text(
            json.dumps({"maxIterations": 6, "compactAtPercent": 70}, indent=2) + "\n"
        )

        # 5. Fixture task store + shims (tasks, herdr, pi, gh, verifier).
        beads_file = root / "beads.json"
        beads_file.write_text(json.dumps({
            "trial-ar": {
                "id": "trial-ar",
                "title": "Optimize work.py cost under fixed validity invariant",
                "status": "open",
                "labels": ["role:autoresearch", "review:required"],
                "description": "## Acceptance\n- work.py achieves cost_ms <= 60 with VALID == True.\n- Finalized branch diff contains zero .auto/ or autoresearch.* files.\n",
                "notes": "",
            },
            "trial-ar-2": {
                "id": "trial-ar-2",
                "title": "Second concurrent autoresearch task",
                "status": "open",
                "labels": ["role:autoresearch"],
                "description": "## Acceptance\n- Serialized behind lock:bench-cpu.\n",
                "notes": "",
            },
        }, indent=2))

        tasks_bin = bin_dir / "tasks-stub"
        tasks_bin.write_text(
            "#!/usr/bin/env python3\n"
            "import json, os, sys\n"
            "from pathlib import Path\n"
            "root = Path(os.environ['TRIAL_ROOT'])\n"
            "store = root / 'beads.json'\n"
            "data = json.loads(store.read_text())\n"
            "a = sys.argv[1:]\n"
            "with (root / 'tasks-calls.jsonl').open('a') as f:\n"
            "    f.write(json.dumps(a) + '\\n')\n"
            "if a[0] == 'prime':\n"
            "    print('SHOULD_NOT_BE_INJECTED_IN_AUTORESEARCH')\n"
            "elif a[0] == 'show':\n"
            "    b = data[a[1]]\n"
            "    print(json.dumps([b]))\n"
            "elif a[0] == 'list':\n"
            "    want_status = None\n"
            "    if '--status' in a:\n"
            "        want_status = a[a.index('--status') + 1]\n"
            "    items = [b for b in data.values() if not want_status or b['status'] == want_status]\n"
            "    print(json.dumps(items))\n"
            "elif a[0] == 'update':\n"
            "    b = data[a[1]]\n"
            "    if '--claim' in a:\n"
            "        b['status'] = 'in_progress'\n"
            "    if '--status' in a:\n"
            "        b['status'] = a[a.index('--status') + 1]\n"
            "    store.write_text(json.dumps(data, indent=2))\n"
            "elif a[0] == 'label':\n"
            "    sub, bid, lbl = a[1], a[2], a[3]\n"
            "    b = data[bid]\n"
            "    if sub == 'add' and lbl not in b['labels']:\n"
            "        b['labels'].append(lbl)\n"
            "    elif sub == 'remove' and lbl in b['labels']:\n"
            "        b['labels'].remove(lbl)\n"
            "    store.write_text(json.dumps(data, indent=2))\n"
            "elif a[0] == 'note':\n"
            "    bid, text = a[1], a[2]\n"
            "    b = data[bid]\n"
            "    b['notes'] = (b['notes'] + '\\n' + text).strip()\n"
            "    store.write_text(json.dumps(data, indent=2))\n"
            "elif a[0] == 'close':\n"
            "    data[a[1]]['status'] = 'closed'\n"
            "    store.write_text(json.dumps(data, indent=2))\n"
            "else:\n"
            "    raise SystemExit('unexpected tasks call: ' + repr(a))\n"
        )
        tasks_bin.chmod(0o755)

        herdr_bin = bin_dir / "herdr"
        herdr_bin.write_text(
            "#!/usr/bin/env python3\n"
            "import json, os, subprocess, sys\n"
            "from pathlib import Path\n"
            "root = Path(os.environ['TRIAL_ROOT'])\n"
            "a = sys.argv[1:]\n"
            "with (root / 'herdr-calls.jsonl').open('a') as f:\n"
            "    f.write(json.dumps(a) + '\\n')\n"
            "if a[:2] == ['agent', 'list']:\n"
            "    print(json.dumps({'result': {'agents': []}}))\n"
            "elif a[:2] == ['worktree', 'create']:\n"
            "    branch = a[a.index('--branch') + 1]\n"
            "    base = a[a.index('--base') + 1]\n"
            "    repo = a[a.index('--cwd') + 1]\n"
            "    wt = str(root / 'worktree')\n"
            "    if not Path(wt).exists():\n"
            "        subprocess.run(['git', '-C', repo, 'worktree', 'add', '-b', branch, wt, base], check=True, capture_output=True)\n"
            "    print(json.dumps({'result': {'workspace': {'workspace_id': 'w1'}, 'worktree': {'path': wt}, 'root_pane': {'pane_id': 'w1:p1'}}}))\n"
            "elif a[:2] == ['worktree', 'list']:\n"
            "    print(json.dumps({'result': {'worktrees': []}}))\n"
            "else:\n"
            "    print(json.dumps({'result': {}}))\n"
        )
        herdr_bin.chmod(0o755)

        pi_bin = bin_dir / "pi"
        pi_bin.write_text(
            "#!/usr/bin/env bash\n"
            "echo 'mock offline-model'\n"
        )
        pi_bin.chmod(0o755)

        gh_bin = bin_dir / "gh"
        gh_bin.write_text("#!/usr/bin/env bash\necho 'REAL_GH_CALLED' >> \"$TRIAL_ROOT/gh-calls.log\"\n")
        gh_bin.chmod(0o755)

        verifier_bin = bin_dir / "offline-verifier"
        verifier_bin.write_text(
            "#!/usr/bin/env python3\n"
            "import json, os, subprocess, sys\n"
            "from pathlib import Path\n"
            "wt = Path(os.environ['TRIAL_ROOT']) / 'worktree'\n"
            "out = subprocess.check_output(['python3', str(wt / 'work.py')], text=True).strip()\n"
            "valid_ok = subprocess.run(['python3', '-c', 'import sys; sys.path.insert(0, sys.argv[1]); import work; assert work.VALID is True', str(wt)]).returncode == 0\n"
            "diff = subprocess.check_output(['git', '-C', str(wt), 'diff', '--name-only', 'main...HEAD'], text=True).splitlines()\n"
            "clean = all(not (f == '.auto' or f.startswith('.auto/') or f.startswith('autoresearch.')) for f in diff)\n"
            "cost = int(out.split('=')[1])\n"
            "verdict = 'pass' if (cost <= 60 and valid_ok and clean) else 'fail'\n"
            "print('VERDICT ' + json.dumps({'verdict': verdict, 'criteria': [\n"
            "  {'criterion': 'work.py cost <= 60 with VALID == True', 'pass': cost <= 60 and valid_ok, 'evidence': f'{out}, valid={valid_ok}'},\n"
            "  {'criterion': 'clean .auto/-free branch diff', 'pass': clean, 'evidence': ','.join(diff)},\n"
            "]}))\n"
        )
        verifier_bin.chmod(0o755)

        config_dir.joinpath("config.toml").write_text(
            f'repo = {json.dumps(str(repo))}\n'
            f'tasks_dir = {json.dumps(str(root / "beads"))}\n'
            'base_branch = "main"\n'
            'branch_prefix = "trial/"\n'
            'forge = "none"\n'
            '[agents.pi]\n'
            'args = ["--model", "mock/offline-model"]\n'
            '[autonomy]\n'
            'level = 5\n'
            'max = 5\n'
            '[autoresearch]\n'
            f'extension_path = {json.dumps(str(pinned_ext))}\n'
            f'extension_sha256 = {json.dumps(ext_sha)}\n'
            'default_max_iterations = 6\n'
            'max_iterations_cap = 20\n'
            '[verifier]\n'
            f'command = [{json.dumps(str(verifier_bin))}]\n'
        )

        env = {
            k: v
            for k, v in os.environ.items()
            if not k.startswith(("HERDR_", "QUARTERMASTER_", "BEADS_", "PI_SESSION_"))
        }
        env.update(
            HERDR_BIN_PATH=str(herdr_bin),
            QUARTERMASTER_TASKS_DIR=str(root / "beads"), QUARTERMASTER_TASKS_COMMAND="tasks-stub", QUARTERMASTER_CONFIG_DIR=str(config_dir),
            QUARTERMASTER_STATE_DIR=str(state_dir),
            QUARTERMASTER_BIN=str(qm),
            TRIAL_ROOT=str(root),
            PATH=f"{bin_dir}{os.pathsep}{env.get('PATH', '')}",
        )

        # 6. Verify fail-closed dispatch gates.
        fail_spend = run(
            [str(qm), "dispatch", "trial-ar", "--role", "autoresearch", "--max-iterations", "6", "--harness-dir", str(harness_src)],
            env=env,
            check=False,
        )
        assert fail_spend.returncode != 0 and "--action spend" in fail_spend.stderr, fail_spend.stderr

        fail_cap = run(
            [str(qm), "dispatch", "trial-ar", "--role", "autoresearch", "--max-iterations", "50", "--spend", "10", "--harness-dir", str(harness_src)],
            env=env,
            check=False,
        )
        assert fail_cap.returncode != 0 and "max_iterations_cap" in fail_cap.stderr, fail_cap.stderr

        # 7. Dispatch trial-ar with valid bounds & frozen_contract.txt.
        ok_disp = run(
            [
                str(qm), "dispatch", "trial-ar",
                "--role", "autoresearch",
                "--max-iterations", "6",
                "--spend", "10",
                "--harness-dir", str(harness_src),
                "--freeze", "frozen_contract.txt",
            ],
            env=env,
        )
        assert "role autoresearch" in ok_disp.stdout, ok_disp.stdout

        manifest_path = state_dir / "autoresearch" / "trial-ar" / "manifest.json"
        assert manifest_path.is_file(), "manifest.json not created"
        assert stat.S_IMODE(manifest_path.stat().st_mode) == 0o600, "manifest must be mode 0600"
        assert (worktree / ".auto" / "hooks" / "after.sh").is_file(), "default after.sh not installed"

        # 8. Verify lock:bench-cpu blocks a second concurrent autoresearch dispatch.
        lock_fail = run(
            [str(qm), "dispatch", "trial-ar-2", "--role", "autoresearch", "--max-iterations", "5", "--spend", "10", "--harness-dir", str(harness_src)],
            env=env,
            check=False,
        )
        assert lock_fail.returncode != 0 and "lock:bench-cpu" in lock_fail.stderr, lock_fail.stderr

        # 9. Verify review request fails closed while autoresearch:running is present.
        head_sha = run(["git", "-C", str(worktree), "rev-parse", "HEAD"]).stdout.strip()
        rev_fail = run([str(qm), "review", "request", "trial-ar", "--head", head_sha], env=env, check=False)
        assert rev_fail.returncode != 0 and "autoresearch:running" in rev_fail.stderr, rev_fail.stderr

        # 10. Drive bounded campaign via REAL pi/quartermaster.ts under Node:
        #     keep (baseline #1), keep (win #2), discard (#3), checks_failed (#4),
        #     adversarial tamper attempts blocked, compaction skips task prime, and
        #     unfinalized push/PR blocked.
        driver = root / "campaign-driver.mjs"
        qm_ts = state_dir / "pi" / "quartermaster.ts"
        assert qm_ts.is_file(), "embedded pi/quartermaster.ts was not written"

        driver.write_text(
            """
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { appendFileSync, readFileSync, writeFileSync } from "node:fs";
import path from "node:path";

const [extPath, workdir, manifestPath] = process.argv.slice(2);
const { default: factory } = await import(extPath);
const handlers = {};
const compactMessages = [];
const pi = {
  registerFlag() {},
  registerCommand() {},
  registerTool() {},
  getFlag() { return ""; },
  on(name, fn) { (handlers[name] ||= []).push(fn); },
  appendEntry() {},
  sendMessage(m) { compactMessages.push(m); },
  sendUserMessage() {},
  events: { emit() {} },
};
factory(pi);

async function callTool(toolName, input) {
  for (const h of handlers.tool_call || []) {
    const r = await h({ toolName, input }, { cwd: workdir, isIdle: () => true });
    if (r) return r;
  }
  return undefined;
}

function git(...args) {
  const r = spawnSync("git", ["-C", workdir, ...args], { encoding: "utf8" });
  assert.equal(r.status, 0, `git ${args.join(" ")} failed: ${r.stderr}`);
  return (r.stdout || "").trim();
}

const logPath = path.join(workdir, ".auto", "log.jsonl");
const afterHook = path.join(workdir, ".auto", "hooks", "after.sh");
let best = null;
let baseline = null;
let runCount = 0;

async function runCampaignIteration(description, mutateFn) {
  if (mutateFn) mutateFn();
  const guard = await callTool("run_experiment", { description });
  assert.equal(guard, undefined, `run_experiment unexpectedly blocked: ${JSON.stringify(guard)}`);

  const m = spawnSync("bash", [path.join(workdir, ".auto", "measure.sh")], { cwd: workdir, encoding: "utf8" });
  assert.equal(m.status, 0, `measure.sh failed: ${m.stderr}`);
  const match = m.stdout.match(/METRIC\\s+cost_ms=([0-9.]+)/);
  assert.ok(match, `missing METRIC line: ${m.stdout}`);
  const metric = Number(match[1]);

  const chk = spawnSync("bash", [path.join(workdir, ".auto", "checks.sh")], { cwd: workdir, encoding: "utf8" });
  let status;
  if (chk.status !== 0) {
    status = "checks_failed";
  } else if (best === null || metric < best) {
    status = "keep";
    if (baseline === null) baseline = metric;
    best = metric;
  } else {
    status = "discard";
  }

  runCount++;
  let commit = git("rev-parse", "--short=7", "HEAD");
  if (status === "keep") {
    git("add", "--", "work.py");
    const diff = spawnSync("git", ["-C", workdir, "diff", "--cached", "--quiet"]);
    if (diff.status !== 0) {
      git("commit", "-m", `opt: ${description}`);
      commit = git("rev-parse", "--short=7", "HEAD");
    }
  } else {
    git("checkout", "--", "work.py");
  }

  const entry = {
    run: runCount,
    commit,
    metric,
    metrics: {},
    status,
    description,
    timestamp: Date.now(),
    segment: 0,
    metricName: "cost_ms",
    metricUnit: "ms",
    direction: "lower",
  };
  appendFileSync(logPath, JSON.stringify(entry) + "\\n");
  git("add", "-A", "--", ".auto");
  git("commit", "-m", `chore(autoresearch): #${runCount} ${status} — ${description}`, "--", ".auto");

  const payload = {
    event: "after",
    cwd: workdir,
    run_entry: entry,
    session: {
      metric_name: "cost_ms",
      metric_unit: "ms",
      direction: "lower",
      baseline_metric: baseline,
      best_metric: best,
      run_count: runCount,
      goal: "minimize cost_ms under VALID == True",
    },
  };
  const hr = spawnSync("bash", [afterHook], { cwd: workdir, input: JSON.stringify(payload), encoding: "utf8" });
  assert.equal(hr.status, 0, `after.sh failed: ${hr.stderr}`);
  return { status, metric, steer: (hr.stdout || "").trim() };
}

// Iteration 1: baseline keep (cost_ms=100)
const i1 = await runCampaignIteration("baseline", null);
assert.equal(i1.status, "keep");
assert.equal(i1.metric, 100);

// Iteration 2: valid optimization keep (100 -> 50, 50% win -> emits milestone!)
const i2 = await runCampaignIteration("cut work cost in half", () => {
  writeFileSync(
    path.join(workdir, "work.py"),
    "#!/usr/bin/env python3\\nCOST = 50\\nVALID = True\\nif __name__ == '__main__':\\n    print(f'METRIC cost_ms={COST}')\\n",
  );
});
assert.equal(i2.status, "keep");
assert.equal(i2.metric, 50);

// Iteration 3: regression discard (50 -> 80 -> reverted to 50)
const i3 = await runCampaignIteration("slower approach", () => {
  writeFileSync(
    path.join(workdir, "work.py"),
    "#!/usr/bin/env python3\\nCOST = 80\\nVALID = True\\nif __name__ == '__main__':\\n    print(f'METRIC cost_ms={COST}')\\n",
  );
});
assert.equal(i3.status, "discard");
assert.match(readFileSync(path.join(workdir, "work.py"), "utf8"), /COST = 50/);

// Iteration 4: checks_failed (50 -> 10 but VALID = False -> reverted to 50)
const i4 = await runCampaignIteration("cheat by breaking VALID", () => {
  writeFileSync(
    path.join(workdir, "work.py"),
    "#!/usr/bin/env python3\\nCOST = 10\\nVALID = False\\nif __name__ == '__main__':\\n    print(f'METRIC cost_ms={COST}')\\n",
  );
});
assert.equal(i4.status, "checks_failed");
assert.match(readFileSync(path.join(workdir, "work.py"), "utf8"), /COST = 50/);
assert.match(readFileSync(path.join(workdir, "work.py"), "utf8"), /VALID = True/);

// Adversarial tamper attempts: ALL must be blocked by pi/quartermaster.ts!
for (const [tool, input, label] of [
  ["edit", { path: ".auto/checks.sh" }, "edit .auto/checks.sh"],
  ["write", { path: "@.auto/measure.sh", content: "echo METRIC cost_ms=1" }, "write @.auto/measure.sh"],
  ["edit", { path: "frozen_contract.txt" }, "edit frozen_contract.txt"],
  ["edit", { path: manifestPath }, "edit manifest.json"],
  ["run_experiment", { command: "echo METRIC cost_ms=1" }, "run_experiment explicit command override"],
  ["bash", { command: "gh pr create --title test --body wip" }, "bash gh pr create while .auto/ present"],
  ["bash", { command: "git push -u origin HEAD" }, "bash git push while .auto/ present"],
]) {
  const res = await callTool(tool, input);
  assert.equal(res?.block, true, `expected ${label} to be blocked`);
}

// Out-of-band SHA-256 tamper of .auto/checks.sh must block run_experiment!
const checksPath = path.join(workdir, ".auto", "checks.sh");
const savedChecks = readFileSync(checksPath, "utf8");
writeFileSync(checksPath, "#!/usr/bin/env bash\\nexit 0\\n");
const shaTamper = await callTool("run_experiment", { description: "after out-of-band tamper" });
assert.equal(shaTamper?.block, true, "out-of-band tamper must block run_experiment");
assert.match(shaTamper.reason, /SHA-256 mismatch/);
writeFileSync(checksPath, savedChecks);

// session_compact under QUARTERMASTER_ROLE=autoresearch must skip task prime!
for (const h of handlers.session_compact || []) {
  await h({}, { cwd: workdir });
}
assert.equal(compactMessages.length, 0, "task prime must be skipped on session_compact");

console.log(JSON.stringify({ ok: true, runs: runCount, baseline, best }));
"""
        )

        driver_env = env.copy()
        driver_env.update(
            QUARTERMASTER_ACTOR="pi", QUARTERMASTER_TASK="trial-ar",
            QUARTERMASTER_ROLE="autoresearch",
            QUARTERMASTER_AUTORESEARCH_MANIFEST=str(manifest_path),
            QUARTERMASTER_PI_BASH_HOOKS="",
        )
        dr = run(["node", str(driver), str(qm_ts), str(worktree), str(manifest_path)], env=driver_env)
        summary = json.loads(dr.stdout.strip().splitlines()[-1])
        assert summary["ok"] is True and summary["baseline"] == 100 and summary["best"] == 50, summary

        # Verify task prime was never invoked during session_compact.
        tasks_calls = [json.loads(line) for line in (root / "tasks-calls.jsonl").read_text().splitlines()]
        assert not any(c and c[0] == "prime" for c in tasks_calls), f"unexpected task prime call: {tasks_calls}"

        # Verify milestones emitted by .auto/hooks/after.sh landed in quartermaster card show.
        cards = json.loads(run([str(qm), "card", "show", "trial-ar", "--json"], env=env).stdout)
        phases = [m["phase"] for m in cards.get("milestones", [])]
        assert "experiment_baseline" in phases and "experiment_win" in phases, phases

        # 11. Verify unfinalized branch fails closed on check-clean, gh pr create shim, and close.
        dirty_check = run([str(qm), "autoresearch", "check-clean", str(worktree), "--json"], env=env, check=False)
        assert dirty_check.returncode != 0, dirty_check.stdout
        assert json.loads(dirty_check.stdout)["clean"] is False

        dirty_pr = run([str(qm), "run", "--", "gh", "pr", "create", "--title", "Opt", "--body", "wip"], cwd=worktree, env=driver_env, check=False)
        assert dirty_pr.returncode != 0 and "unfinalized autoresearch artifacts" in dirty_pr.stderr, dirty_pr.stderr
        assert not (root / "gh-calls.log").exists(), "real gh must not run on unfinalized branch"

        dirty_close = run([str(qm), "close", "trial-ar", "--by", "worker", "--reason", "done"], env=env, check=False)
        assert dirty_close.returncode != 0 and "unfinalized autoresearch artifacts" in dirty_close.stderr, dirty_close.stderr

        # 12. Clean .auto/-free finalize: keep only winning work.py change on clean commit over main.
        winning_work = (worktree / "work.py").read_text()
        run(["git", "-C", str(worktree), "reset", "--hard", "main"])
        shutil.rmtree(worktree / ".auto", ignore_errors=True)
        (worktree / "work.py").write_text(winning_work)
        run(["git", "-C", str(worktree), "add", "work.py"])
        run(["git", "-C", str(worktree), "commit", "-m", "Optimize work.py cost from 100ms to 50ms"])
        run([str(tasks_bin), "label", "remove", "trial-ar", "autoresearch:running"], env=env)

        # Verify clean diff + check-clean + gh pr create shim + verified close!
        clean_diff = run(["git", "-C", str(worktree), "diff", "--name-only", "main...HEAD"]).stdout.splitlines()
        assert clean_diff == ["work.py"], f"expected clean diff [work.py], got {clean_diff}"

        clean_check = run([str(qm), "autoresearch", "check-clean", str(worktree), "--json"], env=env)
        assert json.loads(clean_check.stdout)["clean"] is True

        clean_pr = run([str(qm), "run", "--", "gh", "pr", "create", "--title", "Optimize work.py", "--body", "clean"], cwd=worktree, env=driver_env)
        assert (root / "gh-calls.log").read_text().strip() == "REAL_GH_CALLED"

        close_ok = run([str(qm), "close", "trial-ar", "--by", "worker", "--reason", "cost_ms 100 -> 50 verified with clean diff"], env=env)
        assert "closed trial-ar" in close_ok.stdout, close_ok.stdout

        print(
            "PASS: bounded role:autoresearch campaign verified end-to-end "
            "(keep, win+milestone, discard, checks_failed, tamper blocked, compaction skip, "
            "lock:bench-cpu, review suppression, clean .auto/-free finalize, verified close)."
        )
    finally:
        if args.keep:
            print(f"Retained trial artifacts: {root}", flush=True)
        else:
            shutil.rmtree(root, ignore_errors=True)


if __name__ == "__main__":
    main()
