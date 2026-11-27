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
import path from "node:path";
import {
  WATCH_IGNORE_FILE,
  gitCommitContent,
  isIgnoredPath,
  isIgnoredWatchEvent,
  loadWatchIgnore,
} from "./ignore.mjs";

if (!process.env.KB_PATH) {
  console.error("KB_PATH is required");
  process.exit(1);
}
const KB = path.resolve(process.env.KB_PATH);
const VELA_SYNC_URL = process.env.VELA_SYNC_URL ?? "http://vela:8182/sync";
const DEBOUNCE_MS = Number(process.env.KB_DEBOUNCE_MS ?? 30000);
const AUTO_COMMIT = (process.env.KB_AUTO_COMMIT ?? "true").toLowerCase() !== "false";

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

// Fail-fast on startup if .watchignore cannot be read or contains invalid rules.
let rules = loadWatchIgnore(KB);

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
        rules = loadWatchIgnore(KB);
        const n = await gitCommitContent(KB, rules);
        log(n ? `git committed ${n} file(s)` : "git clean");
      } catch (e) {
        log("git commit failed (continuing to vela sync):", (e.stderr || e.message).trim());
      }
    } else {
      try {
        rules = loadWatchIgnore(KB);
      } catch (e) {
        log("failed to reload .watchignore:", e.message);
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
  if (rel === WATCH_IGNORE_FILE) {
    try {
      rules = loadWatchIgnore(KB);
      log(`reloaded ${WATCH_IGNORE_FILE} (${rules.length} rules)`);
    } catch (e) {
      log(`invalid ${WATCH_IGNORE_FILE} (skipping schedule):`, e.message);
      return;
    }
    if (isIgnoredPath(rel, rules)) return;
    schedule(rel);
    return;
  }
  if (isIgnoredWatchEvent(KB, rel, rules)) return;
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

log(`watching ${KB} (debounce=${DEBOUNCE_MS}ms, autoCommit=${AUTO_COMMIT}, rules=${rules.length}, target=${VELA_SYNC_URL})`);
sync("startup");
