#!/usr/bin/env python3
"""Deterministically fetch pinned Creative-Commons-licensed Markdown blog corpus into eval/corpus/."""

import hashlib
import json
import os
import shutil
import subprocess
import sys
from pathlib import Path

EVAL_DIR = Path(__file__).resolve().parent
SOURCES_FILE = EVAL_DIR / "sources.json"
CORPUS_DIR = EVAL_DIR / "corpus"
TMP_DIR = EVAL_DIR / ".tmp"


def run(cmd, cwd=None):
    res = subprocess.run(cmd, cwd=cwd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    if res.returncode != 0:
        raise RuntimeError(f"command failed ({' '.join(cmd)}): {res.stderr.strip()}")
    return res.stdout


def main():
    with open(SOURCES_FILE, encoding="utf-8") as f:
        cfg = json.load(f)

    if CORPUS_DIR.exists():
        shutil.rmtree(CORPUS_DIR)
    CORPUS_DIR.mkdir(parents=True, exist_ok=True)
    TMP_DIR.mkdir(parents=True, exist_ok=True)

    # Reuse one local shallow clone per (url, commit)
    repo_cache = {}
    manifest_files = []
    summary = []

    for src in cfg["sources"]:
        key = (src["url"], src["commit"])
        if key not in repo_cache:
            repo_dir = TMP_DIR / hashlib.sha1(f"{src['url']}@{src['commit']}".encode()).hexdigest()[:12]
            if repo_dir.exists():
                shutil.rmtree(repo_dir)
            repo_dir.mkdir(parents=True, exist_ok=True)
            run(["git", "init", "-q"], cwd=repo_dir)
            run(["git", "remote", "add", "origin", src["url"]], cwd=repo_dir)
            print(f"[fetch] {src['repo']} @ {src['commit'][:10]} ...", flush=True)
            run(["git", "fetch", "-q", "--depth=1", "--filter=blob:none", "origin", src["commit"]], cwd=repo_dir)
            repo_cache[key] = repo_dir

        repo_dir = repo_cache[key]
        tree_out = run(["git", "ls-tree", "-r", "--name-only", "FETCH_HEAD"], cwd=repo_dir)
        all_files = [line.strip() for line in tree_out.splitlines() if line.strip().endswith(".md")]

        prefixes = src["include_prefixes"]
        excludes = set(src.get("exclude_names", []))
        matched = [
            p for p in sorted(all_files)
            if any(p.startswith(pref) for pref in prefixes)
            and os.path.basename(p) not in excludes
        ]
        max_files = src.get("max_files", len(matched))
        # Take the most recent/lexicographically last max_files deterministically
        selected = matched[-max_files:] if len(matched) > max_files else matched

        if not selected:
            raise RuntimeError(f"source {src['name']} matched 0 markdown files")

        # Materialize only the selected files from FETCH_HEAD
        run(["git", "checkout", "-q", "FETCH_HEAD", "--", *selected], cwd=repo_dir)

        dst_root = CORPUS_DIR / src["name"]
        for rel in selected:
            src_path = repo_dir / rel
            dst_path = dst_root / rel
            dst_path.parent.mkdir(parents=True, exist_ok=True)
            data = src_path.read_bytes()
            dst_path.write_bytes(data)
            corpus_rel = f"{src['name']}/{rel}"
            manifest_files.append({
                "path": corpus_rel,
                "source": src["name"],
                "sha256": hashlib.sha256(data).hexdigest(),
                "bytes": len(data),
            })

        summary.append({
            "name": src["name"],
            "repo": src["repo"],
            "commit": src["commit"],
            "license": src["license"],
            "domain": src["domain"],
            "count": len(selected),
        })
        print(f"  -> {src['name']}: {len(selected)} files ({src['license']})", flush=True)

    # Compute overall corpus fingerprint
    h = hashlib.sha256()
    for item in sorted(manifest_files, key=lambda x: x["path"]):
        h.update(f"{item['path']}:{item['sha256']}\n".encode())
    corpus_sha = h.hexdigest()[:16]

    manifest = {
        "version": cfg["version"],
        "corpus_sha": corpus_sha,
        "total_files": len(manifest_files),
        "sources": summary,
        "files": manifest_files,
    }
    with open(CORPUS_DIR / "MANIFEST.json", "w", encoding="utf-8") as f:
        json.dump(manifest, f, ensure_ascii=False, indent=2)

    shutil.rmtree(TMP_DIR, ignore_errors=True)
    print(f"\nDone! {len(manifest_files)} markdown files in {CORPUS_DIR} (corpus_sha={corpus_sha})")


if __name__ == "__main__":
    main()
