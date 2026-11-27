import test from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, mkdirSync, rmSync, unlinkSync, writeFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import os from "node:os";
import path from "node:path";
import {
  WATCH_IGNORE_FILE,
  gitCommitContent,
  isIgnoredPath,
  isIgnoredWatchEvent,
  loadWatchIgnore,
  parseWatchIgnore,
} from "./ignore.mjs";

function makeTempDir(prefix = "vela-watchignore-") {
  return mkdtempSync(path.join(os.tmpdir(), prefix));
}

function git(cwd, args) {
  return execFileSync("git", args, {
    cwd,
    encoding: "utf8",
  });
}

test("built-in safety baseline applies when .watchignore is missing", () => {
  const dir = makeTempDir();
  try {
    const rules = loadWatchIgnore(dir);

    assert.equal(isIgnoredPath(".git/HEAD", rules), true);
    assert.equal(isIgnoredPath(".git/objects/ab/cd", rules), true);
    assert.equal(isIgnoredPath(".git/", rules), true);
    assert.equal(isIgnoredPath("notes/.note.md.swp", rules), true);
    assert.equal(isIgnoredPath("notes/foo.swx", rules), true);
    assert.equal(isIgnoredPath("notes/foo.md~", rules), true);
    assert.equal(isIgnoredPath("deep/dir/cache.tmp", rules), true);
    assert.equal(isIgnoredPath(".DS_Store", rules), true);
    assert.equal(isIgnoredPath("topics/.DS_Store", rules), true);
    assert.equal(isIgnoredPath("topics/.#draft.md", rules), true);

    assert.equal(isIgnoredPath("notes/normal.md", rules), false);
    assert.equal(isIgnoredPath("AGENTS.md", rules), false);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("parseWatchIgnore supports root-anchored, unanchored globs, dir prefix, comments, and backslash normalization", () => {
  const rules = parseWatchIgnore(`
    # Root-anchored metadata and infra
    /AGENTS.md
    /README.md
    /docker/

    # Unanchored globs
    *.draft.md
    note-?.md

    # Directory prefix (anchored because it contains '/')
    assets\\large\\
  `);

  // Root-anchored files
  assert.equal(isIgnoredPath("AGENTS.md", rules), true);
  assert.equal(isIgnoredPath("README.md", rules), true);
  assert.equal(isIgnoredPath("topics/AGENTS.md", rules), false);
  assert.equal(isIgnoredPath("topics/README.md", rules), false);

  // Root-anchored dirOnly
  assert.equal(isIgnoredPath("docker/compose.yml", rules), true);
  assert.equal(isIgnoredPath("docker/sub/file.txt", rules), true);
  assert.equal(isIgnoredPath("docker/", rules), true);
  assert.equal(isIgnoredPath("docker", rules, { isDir: true }), true);
  assert.equal(isIgnoredPath("docker", rules, { isDir: false }), false);
  assert.equal(isIgnoredPath("topics/docker/notes.md", rules), false);

  // Unanchored globs
  assert.equal(isIgnoredPath("idea.draft.md", rules), true);
  assert.equal(isIgnoredPath("topics/sub/idea.draft.md", rules), true);
  assert.equal(isIgnoredPath("topics/sub/idea.md", rules), false);
  assert.equal(isIgnoredPath("note-1.md", rules), true);
  assert.equal(isIgnoredPath("topics/note-a.md", rules), true);
  assert.equal(isIgnoredPath("topics/note-10.md", rules), false);

  // Directory prefix with Windows separators normalized
  assert.equal(isIgnoredPath("assets/large/video.mp4", rules), true);
  assert.equal(isIgnoredPath("assets/large/nested/clip.mov", rules), true);
  assert.equal(isIgnoredPath("other/assets/large/video.mp4", rules), false);
});

test("parseWatchIgnore and loadWatchIgnore reject unsupported '!' and '**' syntax fail-fast", () => {
  assert.throws(
    () => parseWatchIgnore("!important.md\n"),
    /negation|'!'/i
  );
  assert.throws(
    () => parseWatchIgnore("docs/**/draft.md\n"),
    /globstar|\*\*/i
  );

  const dir = makeTempDir();
  try {
    writeFileSync(path.join(dir, WATCH_IGNORE_FILE), "!keep.md\n");
    assert.throws(() => loadWatchIgnore(dir), /'!'/);

    writeFileSync(path.join(dir, WATCH_IGNORE_FILE), "**/secret.md\n");
    assert.throws(() => loadWatchIgnore(dir), /\*\*/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("loadWatchIgnore throws on non-ENOENT read errors", () => {
  const dir = makeTempDir();
  try {
    mkdirSync(path.join(dir, WATCH_IGNORE_FILE));
    assert.throws(() => loadWatchIgnore(dir), /failed to read \.watchignore/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("loadWatchIgnore reflects dynamic edits to .watchignore without restart", () => {
  const dir = makeTempDir();
  try {
    let rules = loadWatchIgnore(dir);
    assert.equal(isIgnoredPath("scratch/todo.md", rules), false);

    writeFileSync(path.join(dir, WATCH_IGNORE_FILE), "/scratch/\n");
    rules = loadWatchIgnore(dir);
    assert.equal(isIgnoredPath("scratch/todo.md", rules), true);

    writeFileSync(path.join(dir, WATCH_IGNORE_FILE), "*.tmp.md\n");
    rules = loadWatchIgnore(dir);
    assert.equal(isIgnoredPath("scratch/todo.md", rules), false);
    assert.equal(isIgnoredPath("scratch/a.tmp.md", rules), true);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("isIgnoredWatchEvent distinguishes directories from files for dirOnly rules", () => {
  const dir = makeTempDir();
  try {
    writeFileSync(path.join(dir, WATCH_IGNORE_FILE), "/docker/\n");
    mkdirSync(path.join(dir, "docker"));
    const rules = loadWatchIgnore(dir);

    assert.equal(isIgnoredWatchEvent(dir, "docker", rules), true);
    assert.equal(isIgnoredWatchEvent(dir, "docker/compose.yml", rules), true);

    // Replace directory with regular file of the same name: dirOnly rule must not ignore it.
    rmSync(path.join(dir, "docker"), { recursive: true, force: true });
    writeFileSync(path.join(dir, "docker"), "not a dir\n");
    assert.equal(isIgnoredWatchEvent(dir, "docker", rules), false);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("gitCommitContent commits normal notes (including Chinese filenames and deletions) while skipping ignored files", async () => {
  const repo = makeTempDir("vela-watch-git-");
  try {
    git(repo, ["init"]);
    git(repo, ["config", "user.name", "Vela Test"]);
    git(repo, ["config", "user.email", "test@vela.local"]);

    writeFileSync(
      path.join(repo, WATCH_IGNORE_FILE),
      [
        "/AGENTS.md",
        "/README.md",
        "/.watchignore",
        "/docker/",
        "assets/large/",
        "*.draft.md",
      ].join("\n") + "\n"
    );

    // Ignored files (user rules + built-in baseline)
    writeFileSync(path.join(repo, "AGENTS.md"), "# Agent rules\n");
    writeFileSync(path.join(repo, "README.md"), "# Repo readme\n");
    mkdirSync(path.join(repo, "docker"), { recursive: true });
    writeFileSync(path.join(repo, "docker/compose.yml"), "services: {}\n");
    mkdirSync(path.join(repo, "assets/large"), { recursive: true });
    writeFileSync(path.join(repo, "assets/large/video.bin"), "binary\n");
    mkdirSync(path.join(repo, "topics/知识库"), { recursive: true });
    writeFileSync(path.join(repo, "topics/知识库/草稿.draft.md"), "draft\n");
    writeFileSync(path.join(repo, "topics/知识库/.swap.swp"), "swap\n");
    writeFileSync(path.join(repo, "topics/知识库/.#lock.md"), "lock\n");
    writeFileSync(path.join(repo, "topics/知识库/backup.md~"), "backup\n");

    // Allowed files (including Chinese filename and nested AGENTS.md)
    writeFileSync(path.join(repo, "topics/知识库/架构设计.md"), "# 架构设计\n");
    writeFileSync(path.join(repo, "topics/AGENTS.md"), "# Note about agents\n");

    const rules = loadWatchIgnore(repo);
    const committed1 = await gitCommitContent(repo, rules);
    assert.equal(committed1, 2);

    const filesInHead1 = git(repo, ["-c", "core.quotePath=false", "ls-tree", "-r", "--name-only", "HEAD"])
      .trim()
      .split("\n")
      .sort();
    assert.deepEqual(filesInHead1, [
      "topics/AGENTS.md",
      "topics/知识库/架构设计.md",
    ]);

    const commitMsg1 = git(repo, ["log", "-1", "--pretty=%B"]);
    assert.match(commitMsg1, /topics\/知识库\/架构设计\.md/);

    // Subsequent run with no allowed changes should be a no-op even with untracked ignored files.
    const committedNoop = await gitCommitContent(repo, rules);
    assert.equal(committedNoop, 0);
    assert.equal(git(repo, ["rev-list", "--count", "HEAD"]).trim(), "1");

    // Modify Chinese note, delete topics/AGENTS.md, and modify/stage an ignored file.
    writeFileSync(path.join(repo, "topics/知识库/架构设计.md"), "# 架构设计 v2\n");
    unlinkSync(path.join(repo, "topics/AGENTS.md"));
    writeFileSync(path.join(repo, "AGENTS.md"), "# Modified agent rules\n");
    git(repo, ["add", "AGENTS.md"]);

    const committed2 = await gitCommitContent(repo, rules);
    assert.equal(committed2, 2);
    assert.equal(git(repo, ["rev-list", "--count", "HEAD"]).trim(), "2");

    const filesInHead2 = git(repo, ["-c", "core.quotePath=false", "ls-tree", "-r", "--name-only", "HEAD"])
      .trim()
      .split("\n");
    assert.deepEqual(filesInHead2, ["topics/知识库/架构设计.md"]);

    // Manually staged ignored file must still NOT have been committed.
    const stagedAfter = git(repo, ["diff", "--cached", "--name-only"]).trim();
    assert.equal(stagedAfter, "AGENTS.md");
  } finally {
    rmSync(repo, { recursive: true, force: true });
  }
});
