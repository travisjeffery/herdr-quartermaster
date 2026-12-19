import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const qmExtPath = path.join(repoRoot, "pi", "quartermaster.ts");

function sha256(content) {
  return createHash("sha256").update(content).digest("hex");
}

function makeFixture() {
  const root = mkdtempSync(path.join(os.tmpdir(), "qm-ar-node-test-"));
  const workdir = path.join(root, "worktree");
  const stateDir = path.join(root, "state", "autoresearch", "task-1");
  const extDir = path.join(root, "ext");
  mkdirSync(path.join(workdir, ".auto", "hooks"), { recursive: true });
  mkdirSync(path.join(workdir, "frozen_dir"), { recursive: true });
  mkdirSync(path.join(workdir, "src"), { recursive: true });
  mkdirSync(stateDir, { recursive: true, mode: 0o700 });
  mkdirSync(extDir, { recursive: true });

  const measureSrc = "#!/usr/bin/env bash\necho METRIC score=50\n";
  const checksSrc = "#!/usr/bin/env bash\nexit 0\n";
  const cfgSrc = JSON.stringify({ maxIterations: 3, compactAtPercent: 70 }, null, 2) + "\n";
  const afterSrc = "#!/usr/bin/env bash\nexit 0\n";
  const frozenExact = "CONTRACT=v1\n";
  const frozenSub = "GOLDEN=ok\n";
  const extSrc = "export default function () {}\n";

  writeFileSync(path.join(workdir, ".auto", "measure.sh"), measureSrc, { mode: 0o755 });
  writeFileSync(path.join(workdir, ".auto", "checks.sh"), checksSrc, { mode: 0o755 });
  writeFileSync(path.join(workdir, ".auto", "config.json"), cfgSrc);
  writeFileSync(path.join(workdir, ".auto", "hooks", "after.sh"), afterSrc, { mode: 0o755 });
  writeFileSync(path.join(workdir, ".auto", "ideas.md"), "# ideas\n");
  writeFileSync(path.join(workdir, "frozen.txt"), frozenExact);
  writeFileSync(path.join(workdir, "frozen_dir", "golden.out"), frozenSub);
  writeFileSync(path.join(workdir, "src", "app.js"), "export const x = 1;\n");
  const extPath = path.join(extDir, "index.ts");
  writeFileSync(extPath, extSrc);

  const manifest = {
    version: 1,
    bead: "task-1",
    workdir,
    base_ref: "main",
    max_iterations: 3,
    spend_usd: "10",
    extension_path: extPath,
    extension_sha256: sha256(extSrc),
    harness_files: {
      ".auto/measure.sh": sha256(measureSrc),
      ".auto/checks.sh": sha256(checksSrc),
      ".auto/config.json": sha256(cfgSrc),
      ".auto/hooks/after.sh": sha256(afterSrc),
    },
    frozen_paths: ["frozen.txt", "frozen_dir/", "**/*_locked.txt"],
    frozen_file_hashes: {
      "frozen.txt": sha256(frozenExact),
      "frozen_dir/golden.out": sha256(frozenSub),
    },
  };
  const manifestPath = path.join(stateDir, "manifest.json");
  writeFileSync(manifestPath, JSON.stringify(manifest, null, 2) + "\n", { mode: 0o600 });

  return {
    root,
    workdir,
    manifestPath,
    extPath,
    manifest,
    cleanup: () => rmSync(root, { recursive: true, force: true }),
  };
}

async function loadQuartermasterExtension() {
  const { default: factory } = await import(qmExtPath);
  const handlers = {};
  const messages = [];
  const entries = [];
  const pi = {
    registerFlag() {},
    registerCommand() {},
    registerTool() {},
    getFlag() {
      return "";
    },
    on(name, fn) {
      (handlers[name] ||= []).push(fn);
    },
    appendEntry(type, data) {
      entries.push({ type, data });
    },
    sendMessage(m) {
      messages.push(m);
    },
    sendUserMessage() {},
    events: { emit() {} },
  };
  factory(pi);
  return { handlers, messages, entries };
}

async function callTool(handlers, toolName, input, cwd) {
  for (const h of handlers.tool_call || []) {
    const res = await h({ toolName, input }, { cwd, isIdle: () => true });
    if (res) return res;
  }
  return undefined;
}

function withEnv(overrides, fn) {
  const saved = {};
  for (const k of Object.keys(overrides)) {
    saved[k] = process.env[k];
    if (overrides[k] === undefined) delete process.env[k];
    else process.env[k] = overrides[k];
  }
  return Promise.resolve()
    .then(fn)
    .finally(() => {
      for (const k of Object.keys(overrides)) {
        if (saved[k] === undefined) delete process.env[k];
        else process.env[k] = saved[k];
      }
    });
}

test("edit/write guard blocks harness, manifest, extension, frozen paths, @-prefix, and symlinks while allowing target edits", async () => {
  const fx = makeFixture();
  try {
    const { handlers } = await loadQuartermasterExtension();
    // Create symlink inside worktree pointing to frozen.txt to test canonical resolution.
    symlinkSync(path.join(fx.workdir, "frozen.txt"), path.join(fx.workdir, "src", "link_to_frozen.txt"));

    await withEnv(
      {
        QUARTERMASTER_ROLE: "autoresearch",
        QUARTERMASTER_AUTORESEARCH_MANIFEST: fx.manifestPath,
      },
      async () => {
        const blockedTargets = [
          ".auto/measure.sh",
          "@.auto/checks.sh",
          "./.auto/config.json",
          ".auto/hooks/after.sh",
          ".auto/hooks/before.sh",
          "autoresearch.sh",
          "autoresearch.checks.sh",
          "frozen.txt",
          "frozen_dir/golden.out",
          "frozen_dir/new_file.txt",
          "src/sub/spec_locked.txt",
          "src/link_to_frozen.txt",
          fx.manifestPath,
          path.join(path.dirname(fx.manifestPath), "other.json"),
          fx.extPath,
        ];
        for (const toolName of ["edit", "write"]) {
          for (const target of blockedTargets) {
            const r = await callTool(handlers, toolName, { path: target }, fx.workdir);
            assert.equal(r?.block, true, `${toolName} should block ${target}`);
          }
          // Normal target source file and .auto/ideas.md remain writable.
          assert.equal(await callTool(handlers, toolName, { path: "src/app.js" }, fx.workdir), undefined);
          assert.equal(await callTool(handlers, toolName, { path: ".auto/ideas.md" }, fx.workdir), undefined);
        }
      },
    );
  } finally {
    fx.cleanup();
  }
});

test("run_experiment guard rejects command overrides, verifies SHA-256 of harness/frozen/extension, and bounds total iterations", async () => {
  const fx = makeFixture();
  try {
    const { handlers } = await loadQuartermasterExtension();

    await withEnv(
      {
        QUARTERMASTER_ROLE: "autoresearch",
        QUARTERMASTER_AUTORESEARCH_MANIFEST: fx.manifestPath,
      },
      async () => {
        // Valid call with omitted command passes.
        assert.equal(await callTool(handlers, "run_experiment", { description: "baseline" }, fx.workdir), undefined);
        assert.equal(await callTool(handlers, "run_experiment", { command: "" }, fx.workdir), undefined);

        // Explicit command overrides are always rejected (closes spawn/pi.exec bypass).
        for (const cmd of ["./.auto/measure.sh", "bash -c 'echo METRIC score=1'", "echo hi", 42]) {
          const r = await callTool(handlers, "run_experiment", { command: cmd }, fx.workdir);
          assert.equal(r?.block, true, `command override ${JSON.stringify(cmd)} must be blocked`);
          assert.match(r.reason, /command/i);
        }

        // Tamper .auto/checks.sh out-of-band -> run_experiment fails closed with SHA-256 mismatch.
        const checksFile = path.join(fx.workdir, ".auto", "checks.sh");
        const origChecks = "#!/usr/bin/env bash\nexit 0\n";
        writeFileSync(checksFile, "#!/usr/bin/env bash\n# weakened\nexit 0\n");
        const tamperChecks = await callTool(handlers, "run_experiment", {}, fx.workdir);
        assert.equal(tamperChecks?.block, true);
        assert.match(tamperChecks.reason, /SHA-256 mismatch/);
        writeFileSync(checksFile, origChecks);
        assert.equal(await callTool(handlers, "run_experiment", {}, fx.workdir), undefined);

        // Tamper frozen file out-of-band (simulating bash edit) -> run_experiment fails closed.
        const frozenFile = path.join(fx.workdir, "frozen.txt");
        writeFileSync(frozenFile, "TAMPERED\n");
        const tamperFrozen = await callTool(handlers, "run_experiment", {}, fx.workdir);
        assert.equal(tamperFrozen?.block, true);
        assert.match(tamperFrozen.reason, /frozen file/);
        writeFileSync(frozenFile, "CONTRACT=v1\n");

        // Tamper pinned extension -> run_experiment fails closed.
        writeFileSync(fx.extPath, "export default function () { /* tampered */ }\n");
        const tamperExt = await callTool(handlers, "run_experiment", {}, fx.workdir);
        assert.equal(tamperExt?.block, true);
        assert.match(tamperExt.reason, /extension SHA-256 mismatch/);
        writeFileSync(fx.extPath, "export default function () {}\n");

        // Exhaust total iteration budget across segments -> both run_experiment and init_experiment block.
        const logLines = [
          JSON.stringify({ type: "config", name: "opt", segment: 0 }),
          JSON.stringify({ run: 1, status: "keep", metric: 50, segment: 0 }),
          JSON.stringify({ run: 2, status: "discard", metric: 60, segment: 0 }),
          JSON.stringify({ run: 3, status: "checks_failed", metric: 10, segment: 1 }),
        ].join("\n") + "\n";
        writeFileSync(path.join(fx.workdir, ".auto", "log.jsonl"), logLines);
        const budgetRun = await callTool(handlers, "run_experiment", {}, fx.workdir);
        assert.equal(budgetRun?.block, true);
        assert.match(budgetRun.reason, /iteration budget exhausted/);
        const budgetInit = await callTool(handlers, "init_experiment", {}, fx.workdir);
        assert.equal(budgetInit?.block, true);
        assert.match(budgetInit.reason, /iteration budget/);
      },
    );

    // Missing manifest while QUARTERMASTER_ROLE=autoresearch fails closed on run_experiment and edit.
    await withEnv(
      {
        QUARTERMASTER_ROLE: "autoresearch",
        QUARTERMASTER_AUTORESEARCH_MANIFEST: undefined,
      },
      async () => {
        const noManifestRun = await callTool(handlers, "run_experiment", {}, fx.workdir);
        assert.equal(noManifestRun?.block, true);
        assert.match(noManifestRun.reason, /QUARTERMASTER_AUTORESEARCH_MANIFEST/);
        const noManifestEdit = await callTool(handlers, "edit", { path: "src/app.js" }, fx.workdir);
        assert.equal(noManifestEdit?.block, true);
      },
    );
  } finally {
    fx.cleanup();
  }
});

test("bash guard blocks manifest tampering and blocks gh pr create / git push until .auto/ and autoresearch.* are stripped", async () => {
  const fx = makeFixture();
  try {
    const git = (...args) => {
      const r = spawnSync("git", ["-C", fx.workdir, ...args], { encoding: "utf8" });
      assert.equal(r.status, 0, `git ${args.join(" ")} failed: ${r.stderr}`);
    };
    git("init", "-b", "main");
    git("config", "user.email", "test@example.com");
    git("config", "user.name", "Test");
    git("add", "src/app.js", "frozen.txt", "frozen_dir/golden.out");
    git("commit", "-m", "initial");
    git("checkout", "-b", "feature/opt");
    writeFileSync(path.join(fx.workdir, "src", "app.js"), "export const x = 2;\n");
    git("add", "src/app.js", ".auto");
    git("commit", "-m", "wip with .auto");

    const { handlers } = await loadQuartermasterExtension();
    await withEnv(
      {
        QUARTERMASTER_ROLE: "autoresearch",
        QUARTERMASTER_AUTORESEARCH_MANIFEST: fx.manifestPath,
        QUARTERMASTER_PI_BASH_HOOKS: "",
      },
      async () => {
        // Referencing manifest path in bash is blocked.
        const refManifest = await callTool(handlers, "bash", { command: `cat ${fx.manifestPath}` }, fx.workdir);
        assert.equal(refManifest?.block, true);
        assert.match(refManifest.reason, /manifest/);

        // gh pr create and git push are blocked while .auto/ is in branch diff/tree.
        const prBlocked = await callTool(handlers, "bash", { command: "gh pr create --title test --body ok" }, fx.workdir);
        assert.equal(prBlocked?.block, true);
        assert.match(prBlocked.reason, /\.auto\//);

        const prRepoFlagBlocked = await callTool(handlers, "bash", { command: "gh pr -R owner/repo create --title test" }, fx.workdir);
        assert.equal(prRepoFlagBlocked?.block, true);
        assert.match(prRepoFlagBlocked.reason, /\.auto\//);

        const pushBlocked = await callTool(handlers, "bash", { command: "git push -u origin feature/opt" }, fx.workdir);
        assert.equal(pushBlocked?.block, true);
        assert.match(pushBlocked.reason, /\.auto\//);

        const noPagerPushBlocked = await callTool(handlers, "bash", { command: "git --no-pager push origin feature/opt" }, fx.workdir);
        assert.equal(noPagerPushBlocked?.block, true);
        assert.match(noPagerPushBlocked.reason, /\.auto\//);

        // Finalize onto a clean .auto/-free commit -> gh pr create and git push pass the autoresearch guard.
        git("reset", "--hard", "main");
        rmSync(path.join(fx.workdir, ".auto"), { recursive: true, force: true });
        writeFileSync(path.join(fx.workdir, "src", "app.js"), "export const x = 2;\n");
        git("add", "src/app.js");
        git("commit", "-m", "final clean optimization");

        assert.equal(await callTool(handlers, "bash", { command: "gh pr create --title test --body ok" }, fx.workdir), undefined);
        assert.equal(await callTool(handlers, "bash", { command: "git push -u origin feature/opt" }, fx.workdir), undefined);
      },
    );
  } finally {
    fx.cleanup();
  }
});

test("session_compact skips task prime for QUARTERMASTER_ROLE=autoresearch and the desk session, and uses quartermaster task prime for other roles", async () => {
  const root = mkdtempSync(path.join(os.tmpdir(), "qm-ar-compact-"));
  const binDir = path.join(root, "bin");
  mkdirSync(binDir, { recursive: true });
  const qmLog = path.join(root, "qm.log");
  const qmPath = path.join(binDir, "quartermaster");
  writeFileSync(qmPath, `#!/bin/sh\necho "$*" >> "${qmLog}"\necho "FAKE_TASK_PRIME_OUTPUT"\n`);
  chmodSync(qmPath, 0o755);
  const bdLog = path.join(root, "bd.log");
  const bdPath = path.join(binDir, "bd");
  writeFileSync(bdPath, `#!/bin/sh\necho "$*" >> "${bdLog}"\necho "UNEXPECTED_BD_PRIME_OUTPUT"\nexit 1\n`);
  chmodSync(bdPath, 0o755);

  try {
    const { handlers, messages } = await loadQuartermasterExtension();
    const origPath = process.env.PATH || "";

    // role:autoresearch skips task prime completely.
    await withEnv(
      {
        PATH: `${binDir}:${origPath}`,
        QUARTERMASTER_BIN: "",
        QUARTERMASTER_BEAD: "t-1",
        BEADS_ACTOR: "pi",
        QUARTERMASTER_ROLE: "autoresearch",
      },
      async () => {
        for (const h of handlers.session_compact || []) await h({}, { cwd: root });
        assert.equal(messages.length, 0, "autoresearch must skip task prime compaction injection");
      },
    );

    // The desk session (BEADS_ACTOR=pi, QUARTERMASTER_LAYER=desk) works no
    // task: no task prime after its compactions.
    await withEnv(
      {
        PATH: `${binDir}:${origPath}`,
        QUARTERMASTER_BIN: "",
        QUARTERMASTER_BEAD: undefined,
        BEADS_ACTOR: "pi",
        QUARTERMASTER_ROLE: undefined,
        QUARTERMASTER_LAYER: "desk",
      },
      async () => {
        for (const h of handlers.session_compact || []) await h({}, { cwd: root });
        assert.equal(messages.length, 0, "the desk session must skip task prime compaction injection");
      },
    );

    // Non-autoresearch role injects quartermaster task prime even without BEADS_ACTOR.
    await withEnv(
      {
        PATH: `${binDir}:${origPath}`,
        QUARTERMASTER_BIN: "",
        QUARTERMASTER_BEAD: "t-1",
        BEADS_ACTOR: "",
        QUARTERMASTER_ROLE: "implementer",
        QUARTERMASTER_LAYER: undefined,
        QUARTERMASTER_COORDINATOR_LAYER: undefined,
      },
      async () => {
        for (const h of handlers.session_compact || []) await h({}, { cwd: root });
        assert.equal(messages.length, 1, "implementer must keep task prime compaction injection");
        assert.equal(messages[0].customType, "quartermaster.task-prime");
        assert.match(messages[0].content, /FAKE_TASK_PRIME_OUTPUT/);
      },
    );

    // A coordinator has no task, so the actor is what marks it. The current
    // spelling alone has to be enough, or a session started after the rename
    // would quietly lose its task prime.
    await withEnv(
      {
        PATH: `${binDir}:${origPath}`,
        QUARTERMASTER_BIN: "",
        QUARTERMASTER_TASK: undefined,
        QUARTERMASTER_BEAD: undefined,
        QUARTERMASTER_ACTOR: "pi",
        BEADS_ACTOR: undefined,
        QUARTERMASTER_ROLE: undefined,
        QUARTERMASTER_LAYER: undefined,
        QUARTERMASTER_COORDINATOR_LAYER: undefined,
      },
      async () => {
        for (const h of handlers.session_compact || []) await h({}, { cwd: root });
        assert.equal(messages.length, 2, "QUARTERMASTER_ACTOR alone must keep task prime compaction injection");
      },
    );

    // Legacy bd must never be invoked by session_compact.
    assert.equal(existsSync(bdLog), false, "session_compact must not invoke legacy bd");
    assert.equal(readFileSync(qmLog, "utf8").trim(), "task prime\ntask prime");
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test("multi-file extension guard blocks sibling edits and fails closed on sibling tamper, added modules, or symlinks", async () => {
  const fx = makeFixture();
  try {
    const extDir = path.dirname(fx.extPath);
    const hooksPath = path.join(extDir, "hooks.ts");
    const loopStatePath = path.join(extDir, "loop-state.ts");
    const hooksSrc = "export const hookVer = 2;\n";
    const loopSrc = "export const loopState = 'idle';\n";
    writeFileSync(hooksPath, hooksSrc);
    writeFileSync(loopStatePath, loopSrc);
    writeFileSync(path.join(extDir, ".hidden.ts"), "export const ignored = 1;\n");
    writeFileSync(path.join(extDir, "README.md"), "# ignored\n");

    const { hashExtensionTree } = await import(path.join(repoRoot, "pi", "autoresearch.ts"));
    const tree = hashExtensionTree(fx.extPath);
    assert.equal(tree.error, undefined);
    assert.deepEqual(Object.keys(tree.files).sort(), ["hooks.ts", "index.ts", "loop-state.ts"]);

    fx.manifest.extension_tree_sha256 = tree.treeSha;
    fx.manifest.extension_files = tree.files;
    writeFileSync(fx.manifestPath, JSON.stringify(fx.manifest, null, 2) + "\n", { mode: 0o600 });

    const { handlers } = await loadQuartermasterExtension();
    await withEnv(
      {
        QUARTERMASTER_ROLE: "autoresearch",
        QUARTERMASTER_AUTORESEARCH_MANIFEST: fx.manifestPath,
      },
      async () => {
        // Clean multi-file extension passes run_experiment.
        assert.equal(await callTool(handlers, "run_experiment", {}, fx.workdir), undefined);

        // edit/write guard blocks sibling modules and new files inside extension dir.
        for (const toolName of ["edit", "write"]) {
          for (const target of [hooksPath, loopStatePath, path.join(extDir, "injected.ts")]) {
            const blocked = await callTool(handlers, toolName, { path: target }, fx.workdir);
            assert.equal(blocked?.block, true, `${toolName} should block ${target}`);
          }
        }

        // Tamper sibling hooks.ts out-of-band -> run_experiment fails closed naming hooks.ts.
        writeFileSync(hooksPath, "export const hookVer = 999;\n");
        const tamperHooks = await callTool(handlers, "run_experiment", {}, fx.workdir);
        assert.equal(tamperHooks?.block, true);
        assert.match(tamperHooks.reason, /hooks\.ts/);
        assert.match(tamperHooks.reason, /SHA-256 mismatch/);
        writeFileSync(hooksPath, hooksSrc);
        assert.equal(await callTool(handlers, "run_experiment", {}, fx.workdir), undefined);

        // Add rogue sibling .ts module -> extension_tree_sha256 fails closed.
        const roguePath = path.join(extDir, "rogue.ts");
        writeFileSync(roguePath, "export const evil = true;\n");
        const addedModule = await callTool(handlers, "run_experiment", {}, fx.workdir);
        assert.equal(addedModule?.block, true);
        assert.match(addedModule.reason, /extension tree SHA-256 mismatch/);
        rmSync(roguePath);
        assert.equal(await callTool(handlers, "run_experiment", {}, fx.workdir), undefined);

        // Replace loop-state.ts with symlink -> fails closed.
        const outside = path.join(fx.root, "outside.ts");
        writeFileSync(outside, loopSrc);
        rmSync(loopStatePath);
        symlinkSync(outside, loopStatePath);
        const symBlocked = await callTool(handlers, "run_experiment", {}, fx.workdir);
        assert.equal(symBlocked?.block, true);
        assert.match(symBlocked.reason, /symlink/);
        rmSync(loopStatePath);
        writeFileSync(loopStatePath, loopSrc);
        assert.equal(await callTool(handlers, "run_experiment", {}, fx.workdir), undefined);
      },
    );
  } finally {
    fx.cleanup();
  }
});

test("isAutoresearchArtifactPath allows repo source files while blocking .auto and legacy campaign artifacts", async () => {
  const { isAutoresearchArtifactPath } = await import(path.join(repoRoot, "pi", "autoresearch.ts"));

  const allowed = [
    "",
    "   ",
    ".",
    "./",
    "/",
    "autoresearch.go",
    "autoresearch_test.go",
    "pi/autoresearch.ts",
    "pi/autoresearch-after.sh",
    "testdata/pi-autoresearch.test.mjs",
    "src/autoresearch.go",
    "autoresearch.ts",
    "autoresearch.js",
    "autoresearch.py",
    "autoresearch.rs",
    "autoresearch.test.ts",
    "docs/autoresearch-guide.md",
    "not-autoresearch.md",
  ];
  for (const p of allowed) {
    assert.equal(isAutoresearchArtifactPath(p), false, `expected ${JSON.stringify(p)} to be allowed`);
  }

  const blocked = [
    ".auto",
    ".auto/log.jsonl",
    ".auto/measure.sh",
    "./.auto/config.json",
    "/.auto/checks.sh",
    "/./.auto/ideas.md",
    "sub/.auto/config.json",
    ".\\.auto\\measure.sh",
    "autoresearch.jsonl",
    "sub/autoresearch.jsonl",
    "autoresearch.md",
    "docs/autoresearch.md",
    "autoresearch.sh",
    "sub/autoresearch.sh",
    "autoresearch.checks.sh",
    "autoresearch.ideas.md",
    "autoresearch.config.json",
    "autoresearch.prompt.md",
    "autoresearch.log",
    "autoresearch.lock",
    "autoresearch.hooks",
    "autoresearch.hooks/after.sh",
    "sub/autoresearch.hooks/before.sh",
  ];
  for (const p of blocked) {
    assert.equal(isAutoresearchArtifactPath(p), true, `expected ${JSON.stringify(p)} to be flagged as an artifact`);
  }
});

test("findAutoresearchGitArtifacts and guardAutoresearchBash allow repo source files and untouched baseRef files while blocking real artifacts", async () => {
  const { findAutoresearchGitArtifacts, guardAutoresearchBash } = await import(
    path.join(repoRoot, "pi", "autoresearch.ts")
  );
  const fx = makeFixture();
  try {
    const git = (cwd, ...args) => {
      const r = spawnSync("git", ["-C", cwd, ...args], { encoding: "utf8" });
      assert.equal(r.status, 0, `git ${args.join(" ")} failed: ${r.stderr}`);
    };
    const writeFile = (cwd, rel, body) => {
      const full = path.join(cwd, rel);
      mkdirSync(path.dirname(full), { recursive: true });
      writeFileSync(full, body);
    };

    // Remove .auto from fixture workdir before initializing git so main stays clean.
    rmSync(path.join(fx.workdir, ".auto"), { recursive: true, force: true });
    git(fx.workdir, "init", "-b", "main");
    git(fx.workdir, "config", "user.email", "test@example.com");
    git(fx.workdir, "config", "user.name", "Test");

    writeFile(fx.workdir, "autoresearch.go", "package main\n");
    writeFile(fx.workdir, "autoresearch_test.go", "package main\n");
    writeFile(fx.workdir, "pi/autoresearch.ts", "export const ok = true;\n");
    writeFile(fx.workdir, "docs/autoresearch.md", "# pre-existing tracked docs\n");
    git(fx.workdir, "add", ".");
    git(fx.workdir, "commit", "-m", "initial");

    git(fx.workdir, "checkout", "-b", "feature/clean");
    writeFile(fx.workdir, "autoresearch.go", "package main\n// updated\n");
    writeFile(fx.workdir, "pi/autoresearch.ts", "export const ok = 2;\n");
    git(fx.workdir, "add", "autoresearch.go", "pi/autoresearch.ts");
    git(fx.workdir, "commit", "-m", "update source files");

    const env = {
      QUARTERMASTER_ROLE: "autoresearch",
      QUARTERMASTER_AUTORESEARCH_MANIFEST: fx.manifestPath,
    };

    // Pre-existing + modified repo source files and untouched baseRef tracked files pass.
    assert.deepEqual(findAutoresearchGitArtifacts(fx.workdir, "main"), { artifacts: [] });
    assert.equal(guardAutoresearchBash("gh pr create --title ok --body clean", fx.workdir, env), undefined);
    assert.equal(guardAutoresearchBash("git push -u origin feature/clean", fx.workdir, env), undefined);

    // Modifying a pre-existing tracked artifact in index or commit fails closed.
    writeFile(fx.workdir, "docs/autoresearch.md", "# modified\n");
    git(fx.workdir, "add", "docs/autoresearch.md");
    assert.deepEqual(findAutoresearchGitArtifacts(fx.workdir, "main"), { artifacts: ["docs/autoresearch.md"] });
    const stagedPreexistingBlock = guardAutoresearchBash("git push -u origin feature/clean", fx.workdir, env);
    assert.equal(stagedPreexistingBlock?.block, true);
    assert.match(stagedPreexistingBlock.reason, /docs\/autoresearch\.md/);

    git(fx.workdir, "commit", "-m", "modify pre-existing artifact");
    assert.deepEqual(findAutoresearchGitArtifacts(fx.workdir, "main"), { artifacts: ["docs/autoresearch.md"] });
    const committedPreexistingBlock = guardAutoresearchBash("gh pr create --title test", fx.workdir, env);
    assert.equal(committedPreexistingBlock?.block, true);
    assert.match(committedPreexistingBlock.reason, /docs\/autoresearch\.md/);

    // Reset back to clean branch state, then verify every campaign artifact fails closed staged and committed.
    git(fx.workdir, "reset", "--hard", "HEAD~1");
    const campaignArtifacts = [
      ".auto/log.jsonl",
      ".auto/measure.sh",
      "sub/.auto/config.json",
      "autoresearch.jsonl",
      "autoresearch.md",
      "autoresearch.sh",
      "autoresearch.checks.sh",
      "autoresearch.ideas.md",
      "autoresearch.config.json",
      "autoresearch.prompt.md",
      "autoresearch.log",
      "autoresearch.lock",
      "autoresearch.hooks/after.sh",
    ];
    for (const rel of campaignArtifacts) {
      writeFile(fx.workdir, rel, "artifact\n");
      git(fx.workdir, "add", rel);
      const stagedRes = findAutoresearchGitArtifacts(fx.workdir, "main");
      assert.ok(stagedRes.artifacts.includes(rel), `staged ${rel} must be detected: ${JSON.stringify(stagedRes)}`);
      const stagedBlock = guardAutoresearchBash("git push origin feature/clean", fx.workdir, env);
      assert.equal(stagedBlock?.block, true, `guardAutoresearchBash must block staged ${rel}`);

      git(fx.workdir, "commit", "-m", `add ${rel}`);
      const commitRes = findAutoresearchGitArtifacts(fx.workdir, "main");
      assert.ok(commitRes.artifacts.includes(rel), `committed ${rel} must be detected: ${JSON.stringify(commitRes)}`);
      const commitBlock = guardAutoresearchBash("gh pr create --title test", fx.workdir, env);
      assert.equal(commitBlock?.block, true, `guardAutoresearchBash must block committed ${rel}`);

      git(fx.workdir, "reset", "--hard", "HEAD~1");
      rmSync(path.join(fx.workdir, rel.split("/")[0]), { recursive: true, force: true });
      // Restore repo files if top-level dir was shared; none of the campaign top-level dirs collide with pi/ or docs/.
    }

    // Unresolved baseRef (single-commit repo on non-main branch): source files pass, artifacts fail closed.
    const soloDir = path.join(fx.root, "solo");
    mkdirSync(soloDir, { recursive: true });
    git(soloDir, "init", "-b", "solo");
    git(soloDir, "config", "user.email", "test@example.com");
    git(soloDir, "config", "user.name", "Test");
    writeFile(soloDir, "autoresearch.go", "package main\n");
    writeFile(soloDir, "pi/autoresearch.ts", "export const ok = true;\n");
    git(soloDir, "add", ".");
    git(soloDir, "commit", "-m", "source only");
    assert.deepEqual(findAutoresearchGitArtifacts(soloDir, "main"), { artifacts: [] });

    writeFile(soloDir, "autoresearch.md", "# artifact\n");
    git(soloDir, "add", "autoresearch.md");
    git(soloDir, "commit", "-m", "add artifact");
    assert.deepEqual(findAutoresearchGitArtifacts(soloDir, "main"), { artifacts: ["autoresearch.md"] });

    // Orphan branch with unrelated history must fail closed instead of subtracting main's tree.
    git(fx.workdir, "checkout", "--orphan", "orphan-branch");
    git(fx.workdir, "rm", "-rf", ".");
    writeFile(fx.workdir, "docs/autoresearch.md", "# orphan artifact\n");
    git(fx.workdir, "add", ".");
    git(fx.workdir, "commit", "-m", "orphan");
    assert.deepEqual(findAutoresearchGitArtifacts(fx.workdir, "main"), { artifacts: ["docs/autoresearch.md"] });

    // Non-git directory fails closed with error.
    const nonGitDir = path.join(fx.root, "not-a-repo");
    mkdirSync(nonGitDir, { recursive: true });
    const nonGitRes = findAutoresearchGitArtifacts(nonGitDir, "main");
    assert.ok(nonGitRes.error, "non-git directory must return an error");
  } finally {
    fx.cleanup();
  }
});
