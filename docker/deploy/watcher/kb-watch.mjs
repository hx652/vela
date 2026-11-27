#!/usr/bin/env node
// Lightweight knowledge-base watcher:
// On file change -> debounce -> optional git auto-commit -> POST /sync to vela.
//
// Env:
//   KB_PATH         (required) Mounted knowledge base root inside container, e.g. /kb
//   VELA_SYNC_URL   (default: http://vela:8182/sync)
//   KB_DEBOUNCE_MS  (default: 30000)
//   KB_AUTO_COMMIT  (default: "true"; set "false" to only trigger vela sync)

import { watch } from "node:fs";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import path from "node:path";

const run = promisify(execFile);

if (!process.env.KB_PATH) {
  console.error("KB_PATH is required");
  process.exit(1);
}
const KB = path.resolve(process.env.KB_PATH);
const VELA_SYNC_URL = process.env.VELA_SYNC_URL ?? "http://vela:8182/sync";
const DEBOUNCE_MS = Number(process.env.KB_DEBOUNCE_MS ?? 30000);
const AUTO_COMMIT = (process.env.KB_AUTO_COMMIT ?? "true").toLowerCase() !== "false";

// Auto-commit covers notes/content only; repo metadata, infra, large assets, and editor temp files stay out.
const META_FILES = ["AGENTS.md", "CLAUDE.md", "GEMINI.md", "README.md", ".gitignore", ".velaignore", ".vela.env"];
const CONTENT = [
  "--", ".",
  ":(exclude)docker",
  ":(exclude)assets/large",
  ":(exclude).obsidian/workspace*",
  ":(exclude)**/.qmd",
  ":(exclude)**/*.swp",
  ":(exclude)**/*.swx",
  ":(exclude)**/*~",
  ":(exclude)**/*.tmp",
  ":(exclude)**/.DS_Store",
  ...META_FILES.map((f) => `:(exclude,literal)${f}`),
  ...META_FILES.map((f) => `:(exclude)**/${f}`),
];

const IGNORED = [
  /^\.git(\/|$)/,
  /^docker(\/|$)/,
  /^(AGENTS|CLAUDE|GEMINI)\.md$/,
  /^\.gitignore$/,
  /^\.vela\.env$/,
  /^assets\/large(\/|$)/,
  /(^|\/)\.qmd(\/|$)/,
  /\.swp$/, /\.swx$/, /~$/, /(^|\/)\.#/, /\.tmp$/,
  /(^|\/)\.DS_Store$/,
  /^\.obsidian\/workspace/,
];

function localTimestamp() {
  const d = new Date();
  const pad = (n) => String(n).padStart(2, "0");
  const off = -d.getTimezoneOffset();
  const sign = off >= 0 ? "+" : "-";
  const hh = pad(Math.floor(Math.abs(off) / 60));
  const mm = pad(Math.abs(off) % 60);
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}${sign}${hh}:${mm}`;
}

const log = (...a) => console.log(localTimestamp(), ...a);

let timer = null;
let running = false;
let pending = false;

function schedule(reason) {
  if (timer) clearTimeout(timer);
  timer = setTimeout(() => {
    timer = null;
    sync(reason);
  }, DEBOUNCE_MS);
}

async function sh(cmd, args) {
  return run(cmd, args, { cwd: KB, maxBuffer: 64 * 1024 * 1024 });
}

async function gitCommit() {
  await sh("git", ["add", "-A", ...CONTENT]);
  const { stdout } = await sh("git", [
    "-c", "core.quotePath=false",
    "diff", "--cached", "--name-status",
    ...CONTENT,
  ]);
  const lines = stdout.trim().split("\n").filter(Boolean);
  if (lines.length === 0) return 0;
  const shown = lines.slice(0, 50).join("\n");
  const more = lines.length > 50 ? `\n... and ${lines.length - 50} more` : "";
  const noun = lines.length === 1 ? "file" : "files";
  const msg = `auto: update ${lines.length} ${noun}\n\n${shown}${more}`;
  await sh("git", ["commit", "-q", "--no-verify", "-m", msg, ...CONTENT]);
  return lines.length;
}

async function triggerVelaSync() {
  const res = await fetch(VELA_SYNC_URL, { method: "POST" });
  const text = await res.text();
  if (!res.ok) {
    throw new Error(`vela sync HTTP ${res.status}: ${text.trim()}`);
  }
  return text.trim();
}

async function sync(reason) {
  if (running) {
    pending = true;
    return;
  }
  running = true;
  try {
    log(`sync start (${reason})`);
    if (AUTO_COMMIT) {
      try {
        const n = await gitCommit();
        log(n ? `git committed ${n} file(s)` : "git clean");
      } catch (e) {
        log("git commit failed (continuing to vela sync):", (e.stderr || e.message).trim());
      }
    }
    const summary = await triggerVelaSync();
    log("vela synced:", summary);
  } catch (e) {
    log("sync failed:", (e.stderr || e.message).toString().trim());
  } finally {
    running = false;
    if (pending) {
      pending = false;
      schedule("changes arrived during sync");
    }
  }
}

const watcher = watch(KB, { recursive: true }, (_event, file) => {
  if (!file) return schedule("unknown change");
  const rel = file.split(path.sep).join("/");
  if (IGNORED.some((re) => re.test(rel))) return;
  schedule(rel);
});
watcher.on("error", (e) => {
  log("watcher error:", e.message);
  process.exit(1);
});

for (const sig of ["SIGINT", "SIGTERM"]) {
  process.on(sig, () => {
    log("exiting");
    watcher.close();
    process.exit(0);
  });
}

log(`watching ${KB} (debounce=${DEBOUNCE_MS}ms, autoCommit=${AUTO_COMMIT}, target=${VELA_SYNC_URL})`);
sync("startup");
