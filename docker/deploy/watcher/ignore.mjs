import { readFileSync, statSync } from "node:fs";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import path from "node:path";

const execFileAsync = promisify(execFile);

export const WATCH_IGNORE_FILE = ".watchignore";

// Minimal safety baseline that is always excluded regardless of .watchignore.
export const BUILTIN_WATCH_IGNORE_PATTERNS = [
  ".git/",
  "*.swp",
  "*.swx",
  "*~",
  "*.tmp",
  ".DS_Store",
  ".#*",
];

function globToRegExp(pattern) {
  let re = "^";
  for (let i = 0; i < pattern.length; i++) {
    const ch = pattern[i];
    if (ch === "*") {
      re += "[^/]*";
    } else if (ch === "?") {
      re += "[^/]";
    } else if ("\\^$.|+()[]{}".includes(ch)) {
      re += "\\" + ch;
    } else {
      re += ch;
    }
  }
  re += "$";
  return new RegExp(re, "u");
}

/**
 * Parses .watchignore content using the exact same syntax subset as .velaignore:
 * - Blank lines and '#' comments are skipped.
 * - Leading '!' (negation) and '**' (globstar) are rejected with an Error.
 * - '\' is normalized to '/'; leading '/' anchors to root; trailing '/' matches dirs only.
 * - Single-segment '*' and '?' globs are supported.
 */
export function parseWatchIgnore(rawText) {
  const rules = [];
  const lines = String(rawText).split(/\r?\n/);

  for (const raw of lines) {
    let line = raw.trim();
    if (line === "" || line.startsWith("#")) {
      continue;
    }

    // Input validation: reject unsupported gitignore features fail-fast.
    if (line.startsWith("!")) {
      throw new Error(
        `unsupported negation pattern ${JSON.stringify(raw)} in ${WATCH_IGNORE_FILE}: '!' rules are not supported`
      );
    }
    if (line.includes("**")) {
      throw new Error(
        `unsupported globstar pattern ${JSON.stringify(raw)} in ${WATCH_IGNORE_FILE}: '**' is not supported`
      );
    }

    line = line.replaceAll("\\", "/");
    const leadingSlash = line.startsWith("/");
    const dirOnly = line.endsWith("/");
    line = line.replace(/^\/+/, "").replace(/\/+$/, "");
    if (line === "") {
      continue;
    }
    line = path.posix.normalize(line);
    if (line === "" || line === "." || line === ".." || line === "/" || line.startsWith("../")) {
      continue;
    }

    rules.push({
      pattern: line,
      dirOnly,
      anchored: leadingSlash || line.includes("/"),
      regex: globToRegExp(line),
    });
  }

  return rules;
}

const BUILTIN_RULES = Object.freeze(
  parseWatchIgnore(BUILTIN_WATCH_IGNORE_PATTERNS.join("\n"))
);

/**
 * Loads <kbRoot>/.watchignore and merges it with the built-in safety baseline.
 * - Returns built-in baseline only when .watchignore does not exist (ENOENT).
 * - Throws on any other read error or syntax error (fail-fast).
 */
export function loadWatchIgnore(kbRoot) {
  const filePath = path.join(kbRoot, WATCH_IGNORE_FILE);
  let rawText;
  try {
    rawText = readFileSync(filePath, "utf8");
  } catch (err) {
    if (err && err.code === "ENOENT") {
      return [...BUILTIN_RULES];
    }
    throw new Error(`failed to read ${WATCH_IGNORE_FILE}: ${err.message}`, { cause: err });
  }
  const userRules = parseWatchIgnore(rawText);
  return [...BUILTIN_RULES, ...userRules];
}

function matchesRule(rule, relSlash, base) {
  if (rule.anchored) {
    return rule.regex.test(relSlash);
  }
  return rule.regex.test(relSlash) || rule.regex.test(base);
}

/**
 * Evaluates whether a relative path is ignored by the given rules.
 * Checks every ancestor directory prefix against all rules, then checks the
 * path itself (skipping dirOnly rules unless isDir is true or path ends with '/').
 */
export function isIgnoredPath(relSlash, rules, options = {}) {
  if (!rules || rules.length === 0 || !relSlash) {
    return false;
  }

  let normalized = String(relSlash).replaceAll("\\", "/");
  while (normalized.startsWith("./")) {
    normalized = normalized.slice(2);
  }
  normalized = normalized.replace(/^\/+/, "");
  const trailingSlash = normalized.endsWith("/");
  normalized = normalized.replace(/\/+$/, "");
  if (!normalized || normalized === ".") {
    return false;
  }

  const isDir = options.isDir ?? trailingSlash;
  const parts = normalized.split("/");

  // Check every ancestor directory prefix first (matches all rules including dirOnly).
  for (let i = 1; i < parts.length; i++) {
    const prefix = parts.slice(0, i).join("/");
    const prefixBase = parts[i - 1];
    for (const rule of rules) {
      if (matchesRule(rule, prefix, prefixBase)) {
        return true;
      }
    }
  }

  const base = parts[parts.length - 1];
  for (const rule of rules) {
    if (rule.dirOnly && !isDir) {
      continue;
    }
    if (matchesRule(rule, normalized, base)) {
      return true;
    }
  }

  return false;
}

/**
 * Checks whether a relative path emitted by fs.watch should be ignored.
 * For paths that do not match as files, checks whether the path is a directory
 * matching a dirOnly rule.
 */
export function isIgnoredWatchEvent(kbRoot, relSlash, rules) {
  if (isIgnoredPath(relSlash, rules, { isDir: false })) {
    return true;
  }
  if (!isIgnoredPath(relSlash, rules, { isDir: true })) {
    return false;
  }
  try {
    return statSync(path.join(kbRoot, relSlash)).isDirectory();
  } catch {
    return false;
  }
}

/**
 * Parses `git status --porcelain=v1 -z -uall` output into structured entries
 * preserving XY status codes and rename/copy original paths.
 */
export function parsePorcelainZEntries(stdout) {
  const entries = [];
  if (!stdout) return entries;
  const tokens = stdout.split("\0");

  for (let i = 0; i < tokens.length; i++) {
    const entry = tokens[i];
    if (!entry) continue;
    const x = entry[0];
    const y = entry[1];
    const filePath = entry.slice(3);
    let origPath = "";
    // In porcelain v1 -z, renames/copies emit the original path as the next NUL token.
    if (x === "R" || x === "C" || y === "R" || y === "C") {
      i += 1;
      origPath = tokens[i] || "";
    }
    if (filePath) {
      entries.push({ x, y, filePath, origPath });
    }
  }

  return entries;
}

function isUnmergedEntry(x, y) {
  return (
    x === "U" ||
    y === "U" ||
    (x === "A" && y === "A") ||
    (x === "D" && y === "D")
  );
}

function isExistingDir(kbRoot, relPath) {
  try {
    return fs.lstatSync(path.join(kbRoot, relPath)).isDirectory();
  } catch {
    return false;
  }
}

const GIT_ENV = { ...process.env, GIT_LITERAL_PATHSPECS: "1" };

async function runGit(kbRoot, args, input) {
  if (input === undefined) {
    return execFileAsync("git", args, {
      cwd: kbRoot,
      env: GIT_ENV,
      maxBuffer: 64 * 1024 * 1024,
    });
  }
  return new Promise((resolve, reject) => {
    const child = execFile(
      "git",
      args,
      { cwd: kbRoot, env: GIT_ENV, maxBuffer: 64 * 1024 * 1024 },
      (err, stdout, stderr) => {
        if (err) {
          err.stdout = stdout;
          err.stderr = stderr;
          reject(err);
          return;
        }
        resolve({ stdout, stderr });
      }
    );
    child.stdin.end(input);
  });
}

/**
 * Stages all working-tree changes (additions, modifications, deletions) that
 * pass `isIgnoredPath(rel, rules)` and returns the paths eligible for commit.
 * Skips staging if unmerged conflict entries exist, handles staged deletes /
 * renames cleanly without failing `git add`, and avoids recursing into
 * directories that replaced tracked files.
 */
export async function gitAddContent(kbRoot, rules) {
  const { stdout } = await runGit(kbRoot, [
    "status",
    "--porcelain=v1",
    "-z",
    "-uall",
  ]);

  const entries = parsePorcelainZEntries(stdout);
  if (entries.some((e) => isUnmergedEntry(e.x, e.y))) {
    throw new Error("repository has unmerged conflict entries; skipping auto-commit");
  }

  const toAdd = new Set();
  const toRemove = new Set();
  const toCommit = new Set();

  for (const e of entries) {
    const fileAllowed = !isIgnoredPath(e.filePath, rules);
    const origAllowed = e.origPath ? !isIgnoredPath(e.origPath, rules) : false;

    if (fileAllowed) {
      if (e.y === "D") {
        // Tracked file deleted in worktree (or replaced by a directory):
        // remove from index explicitly without recursing into any replacement dir.
        toRemove.add(e.filePath);
        toCommit.add(e.filePath);
      } else if (e.y !== " " && !isExistingDir(kbRoot, e.filePath)) {
        toAdd.add(e.filePath);
        toCommit.add(e.filePath);
      } else if (e.x !== " " && e.x !== "?") {
        // Already staged (e.g. staged delete 'D ', staged rename 'R ', staged add 'A ').
        toCommit.add(e.filePath);
      }
    }

    if (e.x === "R" && origAllowed) {
      toCommit.add(e.origPath);
    }
  }

  if (toRemove.size > 0) {
    const nulList = [...toRemove].join("\0") + "\0";
    await runGit(
      kbRoot,
      ["rm", "--cached", "--ignore-unmatch", "-q", "--pathspec-from-file=-", "--pathspec-file-nul"],
      nulList
    );
  }

  if (toAdd.size > 0) {
    const nulList = [...toAdd].join("\0") + "\0";
    await runGit(
      kbRoot,
      ["add", "--pathspec-from-file=-", "--pathspec-file-nul"],
      nulList
    );
  }

  return [...toCommit];
}

const DIFF_CHUNK_SIZE = 200;

/**
 * Stages and commits all non-ignored changes in kbRoot using the provided rules.
 * Returns the number of committed files (0 when nothing allowed changed).
 */
export async function gitCommitContent(kbRoot, rules) {
  const allowed = await gitAddContent(kbRoot, rules);
  if (allowed.length === 0) {
    return 0;
  }

  const lines = [];
  for (let i = 0; i < allowed.length; i += DIFF_CHUNK_SIZE) {
    const chunk = allowed.slice(i, i + DIFF_CHUNK_SIZE);
    const { stdout } = await runGit(kbRoot, [
      "-c",
      "core.quotePath=false",
      "diff",
      "--cached",
      "--name-status",
      "--",
      ...chunk,
    ]);
    for (const line of stdout.trim().split("\n")) {
      if (line) lines.push(line);
    }
  }

  if (lines.length === 0) {
    return 0;
  }

  const shown = lines.slice(0, 50).join("\n");
  const more = lines.length > 50 ? `\n... and ${lines.length - 50} more` : "";
  const noun = lines.length === 1 ? "file" : "files";
  const msg = `auto: update ${lines.length} ${noun}\n\n${shown}${more}`;

  const nulList = allowed.join("\0") + "\0";
  await runGit(
    kbRoot,
    [
      "commit",
      "-q",
      "--no-verify",
      "-m",
      msg,
      "--pathspec-from-file=-",
      "--pathspec-file-nul",
    ],
    nulList
  );
  return lines.length;
}
