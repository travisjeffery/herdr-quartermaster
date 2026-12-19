// Quartermaster autoresearch anti-Goodhart and boundary guard helpers.
//
// Imported by pi/quartermaster.ts (and embedded beside it by pi.go) to enforce:
//   - Immutable harness manifest verification (SHA-256 of .auto/measure.sh,
//     .auto/checks.sh, .auto/config.json, hooks, and frozen files) before every
//     run_experiment call.
//   - Blocking edit/write calls targeting harness files, frozen_paths, the
//     manifest itself, or the pinned autoresearch extension.
//   - Rejecting explicit run_experiment params.command overrides (closing the
//     spawn/pi.exec bash-hook bypass).
//   - Bounding total logged iterations across segments (closing segment-reset
//     bypasses via re-running init_experiment).
//   - Skipping task prime re-injection on session_compact for role:autoresearch.
//   - Blocking gh pr create / git push while .auto/ or autoresearch.* artifacts
//     remain in the branch diff or HEAD tree.
//
// @ts-nocheck

import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, lstatSync, readdirSync, readFileSync, realpathSync, statSync } from "node:fs";
import os from "node:os";
import path from "node:path";

const sha256HexRE = /^[0-9a-f]{64}$/i;
const unicodeSpacesRE = /[\u00A0\u2000-\u200A\u202F\u205F\u3000]/g;

const immutableHarnessExact = new Set([
  ".auto/measure.sh",
  ".auto/checks.sh",
  ".auto/config.json",
  ".auto/hooks",
  "autoresearch.sh",
  "autoresearch.checks.sh",
  "autoresearch.config.json",
  "autoresearch.hooks",
]);

const immutableHarnessPrefixes = [
  ".auto/hooks/",
  "autoresearch.hooks/",
];

export interface AutoresearchManifest {
  version: number;
  task?: string;
  bead?: string;
  workdir: string;
  base_ref?: string;
  max_iterations: number;
  spend_usd?: string;
  extension_path?: string;
  extension_sha256?: string;
  extension_tree_sha256?: string;
  extension_files?: Record<string, string>;
  harness_files: Record<string, string>;
  frozen_paths?: string[];
  frozen_file_hashes?: Record<string, string>;
}

export interface GuardDecision {
  block: true;
  reason: string;
}

export function isAutoresearchActive(env: Record<string, string | undefined> = process.env): boolean {
  const manifest = (env.QUARTERMASTER_AUTORESEARCH_MANIFEST || "").trim();
  const role = (env.QUARTERMASTER_ROLE || "").trim();
  return manifest !== "" || role === "autoresearch";
}

export function shouldSkipTaskPrimeOnCompact(env: Record<string, string | undefined> = process.env): boolean {
  return (env.QUARTERMASTER_ROLE || "").trim() === "autoresearch";
}

export const shouldSkipBdPrimeOnCompact = shouldSkipTaskPrimeOnCompact;

function toPosixRel(p: string): string {
  let s = p.replace(/\\/g, "/");
  while (s.startsWith("./")) s = s.slice(2);
  return s;
}

function isSafeRelPath(rel: string): boolean {
  if (!rel || rel.includes("\0")) return false;
  const posix = toPosixRel(rel);
  if (posix.startsWith("/") || posix === "." || posix === "..") return false;
  if (/^[A-Za-z]:/.test(posix)) return false;
  const segs = posix.split("/");
  return !segs.some((seg) => seg === "" || seg === "." || seg === "..");
}

function realpathIfPossible(absPath: string): string {
  const resolved = path.resolve(absPath);
  const tail: string[] = [];
  let cur = resolved;
  while (true) {
    if (existsSync(cur)) {
      try {
        const real = realpathSync(cur);
        return tail.length > 0 ? path.join(real, ...tail.reverse()) : real;
      } catch {
        return resolved;
      }
    }
    const parent = path.dirname(cur);
    if (parent === cur) return resolved;
    tail.push(path.basename(cur));
    cur = parent;
  }
}

export function resolveToolPath(rawPath: string, cwd: string): { logical: string; real: string } {
  let cleaned = rawPath.replace(unicodeSpacesRE, " ").trim();
  if (cleaned.startsWith("@")) cleaned = cleaned.slice(1);
  if (cleaned === "~") {
    cleaned = os.homedir();
  } else if (cleaned.startsWith("~/")) {
    cleaned = path.join(os.homedir(), cleaned.slice(2));
  }
  const logical = path.resolve(cwd, cleaned);
  const real = realpathIfPossible(logical);
  return { logical, real };
}

function sha256File(absPath: string): string {
  const data = readFileSync(absPath);
  return createHash("sha256").update(data).digest("hex").toLowerCase();
}

const extensionModuleExts = new Set([".ts", ".js", ".mjs", ".json"]);

function isExtensionModuleFile(name: string): boolean {
  return extensionModuleExts.has(path.extname(name).toLowerCase());
}

export function computeExtensionTreeSha256(files: Record<string, string>): string {
  const keys = Object.keys(files).sort((a, b) => Buffer.compare(Buffer.from(a, "utf8"), Buffer.from(b, "utf8")));
  const h = createHash("sha256");
  for (const rel of keys) {
    h.update(files[rel].trim().toLowerCase(), "utf8");
    h.update(Buffer.from([0]));
    h.update(rel, "utf8");
    h.update(Buffer.from([0]));
  }
  return h.digest("hex").toLowerCase();
}

export function hashExtensionTree(extPath: string): { treeSha?: string; files?: Record<string, string>; error?: string } {
  if (!existsSync(extPath)) {
    return { error: "pinned extension missing: " + extPath };
  }
  let walkRoot: string;
  try {
    const st = statSync(extPath);
    if (st.isDirectory()) {
      return { error: "pinned extension is a directory: " + extPath };
    }
    walkRoot = realpathSync(path.dirname(extPath));
  } catch (e) {
    return { error: "cannot resolve pinned extension dir: " + String(e?.message || e) };
  }
  const entryBase = path.basename(extPath);
  const entryPath = path.join(walkRoot, entryBase);
  try {
    const est = lstatSync(entryPath);
    if (est.isSymbolicLink() || !est.isFile()) {
      return { error: "extension module " + entryBase + " must be a regular file, not a symlink" };
    }
  } catch (e) {
    return { error: "cannot stat pinned extension: " + String(e?.message || e) };
  }
  const files: Record<string, string> = {};
  const walk = (dir: string): string | undefined => {
    let entries;
    try {
      entries = readdirSync(dir, { withFileTypes: true });
    } catch (e) {
      return "cannot read extension directory " + dir + ": " + String(e?.message || e);
    }
    for (const entry of entries) {
      const name = entry.name;
      if (name.startsWith(".")) continue;
      const full = path.join(dir, name);
      if (entry.isSymbolicLink()) {
        const rel = toPosixRel(path.relative(walkRoot, full));
        if (isExtensionModuleFile(name)) {
          return "extension module " + rel + " must be a regular file, not a symlink";
        }
        try {
          if (statSync(full).isDirectory()) {
            return "extension subdirectory " + rel + " must not be a symlink";
          }
        } catch {
          // Broken non-module symlink; ignore.
        }
        continue;
      }
      if (entry.isDirectory()) {
        if (name === "node_modules") continue;
        const err = walk(full);
        if (err) return err;
        continue;
      }
      if (!entry.isFile() || !isExtensionModuleFile(name)) continue;
      const rel = toPosixRel(path.relative(walkRoot, full));
      try {
        files[rel] = sha256File(full);
      } catch (e) {
        return "cannot hash extension file " + rel + ": " + String(e?.message || e);
      }
    }
    return undefined;
  };
  const walkErr = walk(walkRoot);
  if (walkErr) return { error: walkErr };
  const entryRel = toPosixRel(entryBase);
  if (!files[entryRel]) {
    try {
      files[entryRel] = sha256File(entryPath);
    } catch (e) {
      return { error: "cannot hash pinned extension: " + String(e?.message || e) };
    }
  }
  if (Object.keys(files).length === 0) {
    return { error: "no extension module files found under " + walkRoot };
  }
  return { treeSha: computeExtensionTreeSha256(files), files };
}

function isWithinDir(target: string, dir: string): boolean {
  const rel = path.relative(dir, target);
  return rel === "" || (!rel.startsWith("..") && !path.isAbsolute(rel));
}

function relativeInside(target: string, root: string): string | null {
  const rel = path.relative(root, target);
  if (rel === "" || rel.startsWith("..") || path.isAbsolute(rel)) return null;
  return toPosixRel(rel);
}

function globToRegExp(pattern: string): RegExp {
  const norm = toPosixRel(pattern).replace(/\/+$/, "");
  let out = "^";
  for (let i = 0; i < norm.length; i++) {
    const ch = norm[i];
    if (ch === "*") {
      if (norm[i + 1] === "*") {
        if (norm[i + 2] === "/") {
          out += "(?:.*/)?";
          i += 2;
        } else {
          out += ".*";
          i += 1;
        }
      } else {
        out += "[^/]*";
      }
    } else if (ch === "?") {
      out += "[^/]";
    } else if (/[\\^$.|+()[\]{}]/.test(ch)) {
      out += "\\" + ch;
    } else {
      out += ch;
    }
  }
  out += "$";
  return new RegExp(out);
}

function matchesFrozenPattern(relPath: string, pattern: string): boolean {
  const rel = toPosixRel(relPath).replace(/\/+$/, "");
  const raw = toPosixRel(pattern);
  if (!rel || !raw) return false;
  if (raw.endsWith("/")) {
    const dir = raw.replace(/\/+$/, "");
    return rel === dir || rel.startsWith(dir + "/");
  }
  if (!raw.includes("*") && !raw.includes("?")) {
    return rel === raw || rel.startsWith(raw + "/");
  }
  return globToRegExp(raw).test(rel);
}

function isImmutableHarnessRel(relPath: string): boolean {
  const rel = toPosixRel(relPath).replace(/\/+$/, "");
  if (immutableHarnessExact.has(rel)) return true;
  return immutableHarnessPrefixes.some((prefix) => rel.startsWith(prefix));
}

const legacyAutoresearchArtifactSegments = new Set([
  "autoresearch.jsonl",
  "autoresearch.md",
  "autoresearch.sh",
  "autoresearch.checks.sh",
  "autoresearch.ideas.md",
  "autoresearch.config.json",
  "autoresearch.prompt.md",
  "autoresearch.log",
  "autoresearch.lock",
  "autoresearch.hooks",
]);

export function isAutoresearchArtifactPath(relPath: string): boolean {
  const rel = toPosixRel(relPath.trim()).replace(/^\/+/, "");
  if (!rel) return false;
  const segs = rel.split("/").filter((s) => s !== "" && s !== ".");
  for (const seg of segs) {
    if (seg === ".auto" || legacyAutoresearchArtifactSegments.has(seg)) {
      return true;
    }
  }
  return false;
}

export function loadAutoresearchManifest(
  env: Record<string, string | undefined> = process.env,
): { manifest?: AutoresearchManifest; manifestPath?: string; error?: string } {
  const manifestPath = (env.QUARTERMASTER_AUTORESEARCH_MANIFEST || "").trim();
  if (!manifestPath) {
    return { error: "QUARTERMASTER_AUTORESEARCH_MANIFEST is not set; failing closed under role:autoresearch" };
  }
  let raw: string;
  try {
    raw = readFileSync(manifestPath, "utf8");
  } catch (e) {
    return { manifestPath, error: "cannot read autoresearch manifest (" + manifestPath + "): " + String(e?.message || e) };
  }
  let parsed: any;
  try {
    parsed = JSON.parse(raw);
  } catch (e) {
    return { manifestPath, error: "invalid JSON in autoresearch manifest: " + String(e?.message || e) };
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    return { manifestPath, error: "autoresearch manifest must be a JSON object" };
  }
  if (parsed.version !== 1) {
    return { manifestPath, error: "unsupported autoresearch manifest version: " + String(parsed.version) };
  }
  if (!Number.isInteger(parsed.max_iterations) || parsed.max_iterations <= 0) {
    return { manifestPath, error: "autoresearch manifest requires a positive integer max_iterations" };
  }
  if (typeof parsed.workdir !== "string" || !parsed.workdir.trim()) {
    return { manifestPath, error: "autoresearch manifest requires a non-empty workdir" };
  }
  if (!parsed.harness_files || typeof parsed.harness_files !== "object" || Array.isArray(parsed.harness_files)) {
    return { manifestPath, error: "autoresearch manifest requires harness_files digests" };
  }
  const harnessKeys = Object.keys(parsed.harness_files);
  if (harnessKeys.length === 0) {
    return { manifestPath, error: "autoresearch manifest harness_files is empty" };
  }
  for (const required of [".auto/measure.sh", ".auto/config.json"]) {
    if (typeof parsed.harness_files[required] !== "string") {
      return { manifestPath, error: "autoresearch manifest missing required digest for " + required };
    }
  }
  for (const [k, v] of Object.entries(parsed.harness_files)) {
    if (!isSafeRelPath(k)) {
      return { manifestPath, error: "autoresearch manifest has unsafe harness_files path: " + k };
    }
    if (typeof v !== "string" || !sha256HexRE.test(v)) {
      return { manifestPath, error: "autoresearch manifest has invalid SHA-256 digest for " + k };
    }
  }
  if (parsed.frozen_file_hashes !== undefined) {
    if (!parsed.frozen_file_hashes || typeof parsed.frozen_file_hashes !== "object" || Array.isArray(parsed.frozen_file_hashes)) {
      return { manifestPath, error: "autoresearch manifest frozen_file_hashes must be an object" };
    }
    for (const [k, v] of Object.entries(parsed.frozen_file_hashes)) {
      if (!isSafeRelPath(k)) {
        return { manifestPath, error: "autoresearch manifest has unsafe frozen_file_hashes path: " + k };
      }
      if (typeof v !== "string" || !sha256HexRE.test(v)) {
        return { manifestPath, error: "autoresearch manifest has invalid SHA-256 digest for frozen file " + k };
      }
    }
  }
  if (parsed.extension_sha256 !== undefined && parsed.extension_sha256 !== "") {
    if (typeof parsed.extension_sha256 !== "string" || !sha256HexRE.test(parsed.extension_sha256)) {
      return { manifestPath, error: "autoresearch manifest has invalid extension_sha256" };
    }
  }
  if (parsed.extension_tree_sha256 !== undefined && parsed.extension_tree_sha256 !== "") {
    if (typeof parsed.extension_tree_sha256 !== "string" || !sha256HexRE.test(parsed.extension_tree_sha256)) {
      return { manifestPath, error: "autoresearch manifest has invalid extension_tree_sha256" };
    }
  }
  if (parsed.extension_files !== undefined) {
    if (!parsed.extension_files || typeof parsed.extension_files !== "object" || Array.isArray(parsed.extension_files)) {
      return { manifestPath, error: "autoresearch manifest extension_files must be an object" };
    }
    for (const [k, v] of Object.entries(parsed.extension_files)) {
      if (!isSafeRelPath(k) || toPosixRel(k).endsWith("/")) {
        return { manifestPath, error: "autoresearch manifest has unsafe extension_files path: " + k };
      }
      if (typeof v !== "string" || !sha256HexRE.test(v)) {
        return { manifestPath, error: "autoresearch manifest has invalid SHA-256 digest for extension file " + k };
      }
    }
  }
  return { manifest: parsed as AutoresearchManifest, manifestPath };
}

function countLoggedRuns(workRoot: string): number {
  for (const rel of [".auto/log.jsonl", "autoresearch.jsonl"]) {
    const p = path.join(workRoot, rel);
    if (!existsSync(p)) continue;
    try {
      const lines = readFileSync(p, "utf8").split("\n");
      let count = 0;
      for (const line of lines) {
        const t = line.trim();
        if (!t) continue;
        try {
          const rec = JSON.parse(t);
          if (!rec || typeof rec !== "object") continue;
          if (rec.type === "config" || rec.type === "hook") continue;
          if (typeof rec.status === "string" || typeof rec.run === "number") {
            count++;
          }
        } catch {
          // Ignore malformed log lines when counting.
        }
      }
      return count;
    } catch {
      return 0;
    }
  }
  return 0;
}

function verifyPinnedFileDigest(workRoot: string, relPath: string, expectedHex: string, label: string): GuardDecision | undefined {
  if (!isSafeRelPath(relPath)) {
    return { block: true, reason: "run_experiment blocked: unsafe manifest path " + relPath };
  }
  const absLogical = path.resolve(workRoot, relPath);
  if (!isWithinDir(absLogical, workRoot)) {
    return { block: true, reason: "run_experiment blocked: path escapes workdir: " + relPath };
  }
  if (!existsSync(absLogical)) {
    return {
      block: true,
      reason: "run_experiment blocked: " + label + " " + relPath + " is missing (fail closed).",
    };
  }
  let stat;
  try {
    stat = lstatSync(absLogical);
  } catch (e) {
    return {
      block: true,
      reason: "run_experiment blocked: cannot stat " + label + " " + relPath + ": " + String(e?.message || e),
    };
  }
  const absReal = realpathIfPossible(absLogical);
  if (stat.isSymbolicLink() || !isWithinDir(absReal, workRoot)) {
    return {
      block: true,
      reason: "run_experiment blocked: " + label + " " + relPath + " must be a regular file inside the worktree, not a symlink.",
    };
  }
  let actualHex: string;
  try {
    actualHex = sha256File(absReal);
  } catch (e) {
    return {
      block: true,
      reason: "run_experiment blocked: cannot read " + label + " " + relPath + ": " + String(e?.message || e),
    };
  }
  if (actualHex !== expectedHex.toLowerCase()) {
    return {
      block: true,
      reason:
        "run_experiment blocked: " +
        label +
        " " +
        relPath +
        " SHA-256 mismatch (expected " +
        expectedHex.slice(0, 12) +
        ", got " +
        actualHex.slice(0, 12) +
        "). Modifying pinned harness or frozen files is forbidden; restore the pinned file.",
    };
  }
  return undefined;
}

export function guardAutoresearchEditWrite(
  toolName: string,
  input: any,
  cwd: string,
  env: Record<string, string | undefined> = process.env,
): GuardDecision | undefined {
  if (!isAutoresearchActive(env)) return undefined;
  if (toolName !== "edit" && toolName !== "write") return undefined;

  const rawPath = input?.path ?? input?.file_path ?? input?.filePath;
  if (typeof rawPath !== "string" || rawPath.trim() === "") {
    return { block: true, reason: toolName + " blocked under role:autoresearch: missing file path" };
  }

  const loaded = loadAutoresearchManifest(env);
  if (loaded.error || !loaded.manifest || !loaded.manifestPath) {
    return {
      block: true,
      reason: toolName + " blocked (fail closed): " + (loaded.error || "invalid autoresearch manifest"),
    };
  }
  const manifest = loaded.manifest;
  const manifestReal = realpathIfPossible(loaded.manifestPath);
  const manifestDirReal = path.dirname(manifestReal);
  const workRootLogical = path.resolve(manifest.workdir);
  const workRootReal = realpathIfPossible(manifest.workdir);
  const cwdLogical = path.resolve(cwd);
  const cwdReal = realpathIfPossible(cwd);

  const target = resolveToolPath(rawPath, cwd);
  const targetCandidates = [target.logical, target.real];

  // Block edits to the manifest file or its private directory.
  for (const t of targetCandidates) {
    if (t === manifestReal || isWithinDir(t, manifestDirReal)) {
      return {
        block: true,
        reason: toolName + " blocked: cannot modify autoresearch manifest or its state directory (" + rawPath + ").",
      };
    }
  }

  // Block edits to the pinned autoresearch extension and any sibling modules
  // in its directory (e.g. hooks.ts, loop-state.ts, timing.ts).
  if (manifest.extension_path) {
    const extLogical = path.resolve(manifest.extension_path);
    const extReal = realpathIfPossible(manifest.extension_path);
    const extDirLogical = path.dirname(extLogical);
    const extDirReal = realpathIfPossible(extDirLogical);
    for (const t of targetCandidates) {
      if (
        t === extLogical ||
        t === extReal ||
        isWithinDir(t, extDirLogical) ||
        isWithinDir(t, extDirReal)
      ) {
        return {
          block: true,
          reason: toolName + " blocked: cannot modify pinned autoresearch extension or sibling modules (" + rawPath + ").",
        };
      }
    }
  }

  // Compute all candidate repo-relative paths (against workdir and cwd, both logical and real).
  const relCandidates = new Set<string>();
  const pairs: Array<[string, string]> = [
    [target.logical, workRootLogical],
    [target.real, workRootReal],
    [target.logical, cwdLogical],
    [target.real, cwdReal],
  ];
  for (const [t, root] of pairs) {
    const rel = relativeInside(t, root);
    if (rel) relCandidates.add(rel);
  }

  const harnessSet = new Set(Object.keys(manifest.harness_files).map(toPosixRel));
  const frozenHashKeys = Object.keys(manifest.frozen_file_hashes || {}).map(toPosixRel);
  const frozenPatterns = Array.isArray(manifest.frozen_paths) ? manifest.frozen_paths : [];

  for (const rel of relCandidates) {
    if (isImmutableHarnessRel(rel) || harnessSet.has(rel)) {
      return {
        block: true,
        reason:
          toolName +
          " blocked: " +
          rel +
          " is part of the pinned immutable autoresearch harness (manifest " +
          loaded.manifestPath +
          "). Optimize the target code instead.",
      };
    }
    if (frozenHashKeys.includes(rel)) {
      return {
        block: true,
        reason: toolName + " blocked: " + rel + " is in frozen_paths and cannot be modified during autoresearch.",
      };
    }
    for (const pat of frozenPatterns) {
      if (typeof pat === "string" && matchesFrozenPattern(rel, pat)) {
        return {
          block: true,
          reason:
            toolName +
            " blocked: " +
            rel +
            " matches frozen_paths entry " +
            JSON.stringify(pat) +
            " and cannot be modified during autoresearch.",
        };
      }
    }
  }
  return undefined;
}

export function guardAutoresearchRunExperiment(
  input: any,
  cwd: string,
  env: Record<string, string | undefined> = process.env,
): GuardDecision | undefined {
  if (!isAutoresearchActive(env)) return undefined;

  // Reject explicit command overrides unconditionally (closes spawn/pi.exec hook bypass).
  if (input && input.command !== undefined && input.command !== null) {
    if (typeof input.command !== "string" || input.command.trim() !== "") {
      return {
        block: true,
        reason:
          "run_experiment blocked: explicit params.command overrides are forbidden under role:autoresearch " +
          "(omit command so the pinned .auto/measure.sh harness runs).",
      };
    }
  }

  const loaded = loadAutoresearchManifest(env);
  if (loaded.error || !loaded.manifest) {
    return {
      block: true,
      reason: "run_experiment blocked (fail closed): " + (loaded.error || "invalid autoresearch manifest"),
    };
  }
  const manifest = loaded.manifest;
  const workRoot = realpathIfPossible(manifest.workdir);
  const cwdReal = realpathIfPossible(cwd);
  if (cwdReal !== workRoot && !isWithinDir(cwdReal, workRoot)) {
    return {
      block: true,
      reason:
        "run_experiment blocked: cwd (" +
        cwdReal +
        ") does not match manifest workdir (" +
        workRoot +
        ").",
    };
  }

  // Verify every pinned harness file SHA-256 before running.
  for (const [relPath, expectedHex] of Object.entries(manifest.harness_files)) {
    const blocked = verifyPinnedFileDigest(workRoot, relPath, expectedHex, "harness file");
    if (blocked) return blocked;
  }

  // Verify .auto/config.json bounds and workingDir safety.
  try {
    const cfgRaw = readFileSync(path.join(workRoot, ".auto/config.json"), "utf8");
    const cfg = JSON.parse(cfgRaw);
    if (!cfg || typeof cfg !== "object" || Array.isArray(cfg)) {
      return { block: true, reason: "run_experiment blocked: .auto/config.json must be a JSON object" };
    }
    if (typeof cfg.maxIterations !== "number" || !Number.isInteger(cfg.maxIterations) || cfg.maxIterations <= 0 || cfg.maxIterations > manifest.max_iterations) {
      return {
        block: true,
        reason:
          "run_experiment blocked: .auto/config.json maxIterations (" +
          String(cfg.maxIterations) +
          ") violates manifest bound (1.." +
          manifest.max_iterations +
          ").",
      };
    }
    if (typeof cfg.workingDir === "string" && cfg.workingDir.trim() !== "") {
      const wdReal = realpathIfPossible(path.resolve(workRoot, cfg.workingDir));
      if (!isWithinDir(wdReal, workRoot)) {
        return { block: true, reason: "run_experiment blocked: .auto/config.json workingDir escapes worktree" };
      }
    }
  } catch (e) {
    return { block: true, reason: "run_experiment blocked: invalid .auto/config.json: " + String(e?.message || e) };
  }

  // Verify every pinned frozen file SHA-256 before running (catches bash-mediated edits too).
  for (const [relPath, expectedHex] of Object.entries(manifest.frozen_file_hashes || {})) {
    const blocked = verifyPinnedFileDigest(workRoot, relPath, expectedHex, "frozen file");
    if (blocked) return blocked;
  }

  // Verify pinned extension single-file, per-file, and directory-tree SHA-256 digests.
  if (manifest.extension_path) {
    if (manifest.extension_sha256) {
      if (!existsSync(manifest.extension_path)) {
        return { block: true, reason: "run_experiment blocked: pinned extension missing: " + manifest.extension_path };
      }
      try {
        const actual = sha256File(manifest.extension_path);
        if (actual !== manifest.extension_sha256.toLowerCase()) {
          return {
            block: true,
            reason:
              "run_experiment blocked: pinned extension SHA-256 mismatch (expected " +
              manifest.extension_sha256.slice(0, 12) +
              ", got " +
              actual.slice(0, 12) +
              ").",
          };
        }
      } catch (e) {
        return { block: true, reason: "run_experiment blocked: cannot hash pinned extension: " + String(e?.message || e) };
      }
    }
    if (manifest.extension_files && Object.keys(manifest.extension_files).length > 0) {
      let extRoot: string;
      try {
        extRoot = realpathSync(path.dirname(manifest.extension_path));
      } catch (e) {
        return {
          block: true,
          reason: "run_experiment blocked: cannot resolve pinned extension dir: " + String(e?.message || e),
        };
      }
      for (const [relPath, expectedHex] of Object.entries(manifest.extension_files)) {
        const blocked = verifyPinnedFileDigest(extRoot, relPath, expectedHex, "extension file");
        if (blocked) return blocked;
      }
    }
    if (manifest.extension_tree_sha256) {
      const tree = hashExtensionTree(manifest.extension_path);
      if (tree.error || !tree.treeSha) {
        return {
          block: true,
          reason: "run_experiment blocked: pinned extension tree check failed: " + (tree.error || "unknown error"),
        };
      }
      if (tree.treeSha !== manifest.extension_tree_sha256.toLowerCase()) {
        return {
          block: true,
          reason:
            "run_experiment blocked: pinned extension tree SHA-256 mismatch (expected " +
            manifest.extension_tree_sha256.slice(0, 12) +
            ", got " +
            tree.treeSha.slice(0, 12) +
            ").",
        };
      }
    }
  }

  // Enforce cumulative iteration budget across segments.
  const loggedRuns = countLoggedRuns(workRoot);
  if (loggedRuns >= manifest.max_iterations) {
    return {
      block: true,
      reason:
        "run_experiment blocked: autoresearch iteration budget exhausted (" +
        loggedRuns +
        "/" +
        manifest.max_iterations +
        " runs). Finalize cleanly (strip .auto/) or call ask_user to pause at needs_me.",
    };
  }

  return undefined;
}

export function guardAutoresearchInitExperiment(
  cwd: string,
  env: Record<string, string | undefined> = process.env,
): GuardDecision | undefined {
  if (!isAutoresearchActive(env)) return undefined;
  const loaded = loadAutoresearchManifest(env);
  if (loaded.error || !loaded.manifest) {
    return {
      block: true,
      reason: "init_experiment blocked (fail closed): " + (loaded.error || "invalid autoresearch manifest"),
    };
  }
  const workRoot = realpathIfPossible(loaded.manifest.workdir || cwd);
  const loggedRuns = countLoggedRuns(workRoot);
  if (loggedRuns >= loaded.manifest.max_iterations) {
    return {
      block: true,
      reason:
        "init_experiment blocked: autoresearch iteration budget already exhausted (" +
        loggedRuns +
        "/" +
        loaded.manifest.max_iterations +
        " runs); cannot reset budget via a new segment.",
    };
  }
  return undefined;
}

const prCreateOrPushRE =
  /(?:^|[;&|(\s])(?:gh(?:\s+-[^\s]+(?:\s+[^\s]+)?)*\s+pr(?:\s+-[^\s]+(?:\s+[^\s]+)?)*\s+create|git(?:\s+(?:--no-pager|(?:-[Cc]|--git-dir|--work-tree)(?:=|\s+)[^\s]+))*\s+push)(?:\s|$)/;

function gitNullPaths(cwd: string, args: string[]): { ok: boolean; paths: string[] } {
  const r = spawnSync("git", ["-C", cwd, ...args], {
    encoding: "utf8",
    timeout: 10000,
    maxBuffer: 64 * 1024 * 1024,
  });
  if (r.error || r.status !== 0) return { ok: false, paths: [] };
  const raw = r.stdout || "";
  const paths = raw
    .split("\0")
    .map((s) => toPosixRel(s.trim()))
    .filter((s) => s !== "");
  return { ok: true, paths };
}

function gitRefExists(cwd: string, ref: string): boolean {
  const r = spawnSync("git", ["-C", cwd, "rev-parse", "--verify", "--quiet", ref + "^{commit}"], {
    encoding: "utf8",
    timeout: 5000,
  });
  return !r.error && r.status === 0;
}

function resolveBaseRef(cwd: string, baseBranch?: string): string {
  const base = (baseBranch || "main").trim() || "main";
  const remoteRef = "origin/" + base;
  const hasRemote = gitRefExists(cwd, remoteRef);
  const hasLocal = gitRefExists(cwd, base);
  if (hasRemote && hasLocal) {
    const r = spawnSync("git", ["-C", cwd, "merge-base", "--is-ancestor", remoteRef, base], {
      encoding: "utf8",
      timeout: 5000,
    });
    return !r.error && r.status === 0 ? base : remoteRef;
  }
  if (hasRemote) return remoteRef;
  if (hasLocal) return base;
  if (gitRefExists(cwd, "origin/HEAD")) return "origin/HEAD";
  return "";
}

export function findAutoresearchGitArtifacts(cwd: string, baseBranch?: string): { artifacts: string[]; error?: string } {
  const found = new Set<string>();
  const baseRef = resolveBaseRef(cwd, baseBranch);
  let checkedAny = false;
  let baseTracked: Set<string> | undefined;
  if (baseRef) {
    const diff = gitNullPaths(cwd, ["diff", "--no-renames", "--name-only", "-z", baseRef + "...HEAD"]);
    if (diff.ok) {
      checkedAny = true;
      for (const p of diff.paths) {
        if (isAutoresearchArtifactPath(p)) found.add(p);
      }
      const baseTree = gitNullPaths(cwd, ["ls-tree", "-r", "--full-tree", "--name-only", "-z", baseRef]);
      if (baseTree.ok) {
        baseTracked = new Set(baseTree.paths);
      }
    }
  }
  const tree = gitNullPaths(cwd, ["ls-tree", "-r", "--full-tree", "--name-only", "-z", "HEAD"]);
  if (tree.ok) {
    checkedAny = true;
    for (const p of tree.paths) {
      if (baseTracked?.has(p)) continue;
      if (isAutoresearchArtifactPath(p)) found.add(p);
    }
  }
  const staged = gitNullPaths(cwd, ["diff", "--cached", "--no-renames", "--name-only", "-z"]);
  if (staged.ok) {
    checkedAny = true;
    for (const p of staged.paths) {
      if (isAutoresearchArtifactPath(p)) found.add(p);
    }
  }
  if (!checkedAny) {
    return { artifacts: [], error: "failed to inspect git branch diff for autoresearch artifacts" };
  }
  return { artifacts: [...found].sort() };
}

export function guardAutoresearchBash(
  command: string,
  cwd: string,
  env: Record<string, string | undefined> = process.env,
): GuardDecision | undefined {
  if (!isAutoresearchActive(env)) return undefined;

  const manifestPath = (env.QUARTERMASTER_AUTORESEARCH_MANIFEST || "").trim();
  const manifestDir = manifestPath ? path.dirname(manifestPath) : "";
  if (
    command.includes("QUARTERMASTER_AUTORESEARCH_MANIFEST") ||
    (manifestPath !== "" && command.includes(manifestPath)) ||
    (manifestDir !== "" && manifestDir !== "/" && manifestDir !== "." && command.includes(manifestDir))
  ) {
    return {
      block: true,
      reason:
        "bash blocked: referencing or modifying the autoresearch manifest path or QUARTERMASTER_AUTORESEARCH_MANIFEST is forbidden.",
    };
  }

  if (!prCreateOrPushRE.test(command)) return undefined;

  const loaded = loadAutoresearchManifest(env);
  const workRoot = loaded.manifest?.workdir ? realpathIfPossible(loaded.manifest.workdir) : cwd;
  const check = findAutoresearchGitArtifacts(workRoot, loaded.manifest?.base_ref);
  if (check.error) {
    return {
      block: true,
      reason: "Blocked PR creation / git push (fail closed): " + check.error,
    };
  }
  if (check.artifacts.length > 0) {
    return {
      block: true,
      reason:
        "Blocked PR creation / git push: unfinalized autoresearch artifacts remain in branch diff/tree (" +
        check.artifacts.slice(0, 10).join(", ") +
        "). Finalize onto clean .auto/-free commits (strip .auto/ and autoresearch.*) before pushing or opening a PR.",
    };
  }
  return undefined;
}
