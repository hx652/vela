#!/usr/bin/env python3
"""Deterministically fetch pinned Creative-Commons-licensed Markdown blog corpus into eval/corpus/.

Each pinned (repo, commit) is one GitHub tarball, cached under eval/.cache/ and reused on
later runs. If downloading from here is slow or blocked, download the tarballs by hand to
the paths this script prints and run it again.
"""

import hashlib
import json
import os
import shutil
import sys
import tarfile
import urllib.request
from pathlib import Path

EVAL_DIR = Path(__file__).resolve().parent
SOURCES_FILE = EVAL_DIR / "sources.json"
CORPUS_DIR = EVAL_DIR / "corpus"
CACHE_DIR = EVAL_DIR / ".cache"


def tarball_path(src) -> Path:
    owner, name = src["repo"].split("/")
    return CACHE_DIR / f"{owner}__{name}__{src['commit'][:12]}.tar.gz"


def tarball_url(src) -> str:
    return f"https://codeload.github.com/{src['repo']}/tar.gz/{src['commit']}"


def ensure_tarball(src) -> Path:
    path = tarball_path(src)
    if path.exists():
        return path
    CACHE_DIR.mkdir(parents=True, exist_ok=True)
    url = tarball_url(src)
    print(f"[download] {url}\n        -> {path}", flush=True)
    tmp = path.with_suffix(".part")
    with urllib.request.urlopen(url, timeout=60) as resp, open(tmp, "wb") as f:
        shutil.copyfileobj(resp, f)
    tmp.rename(path)
    return path


def read_markdown_members(tar_path: Path) -> dict:
    """Return {repo-relative path: bytes} for every .md file in a GitHub tarball."""
    files = {}
    with tarfile.open(tar_path, "r:gz") as tar:
        for m in tar.getmembers():
            if not m.isfile() or not m.name.endswith(".md"):
                continue
            # GitHub tarballs wrap everything in a single "<repo>-<commit>/" directory.
            rel = m.name.split("/", 1)[1]
            files[rel] = tar.extractfile(m).read()
    return files


def main():
    with open(SOURCES_FILE, encoding="utf-8") as f:
        cfg = json.load(f)

    if "--print-urls" in sys.argv:
        for src in {s["repo"] + s["commit"]: s for s in cfg["sources"]}.values():
            print(f"curl -L -o {tarball_path(src)} {tarball_url(src)}")
        return

    repo_files = {}
    for src in cfg["sources"]:
        key = (src["repo"], src["commit"])
        if key not in repo_files:
            repo_files[key] = read_markdown_members(ensure_tarball(src))

    if CORPUS_DIR.exists():
        shutil.rmtree(CORPUS_DIR)
    CORPUS_DIR.mkdir(parents=True, exist_ok=True)

    manifest_files = []
    summary = []
    for src in cfg["sources"]:
        all_files = repo_files[(src["repo"], src["commit"])]
        prefixes = src["include_prefixes"]
        excludes = set(src.get("exclude_names", []))
        # Annotators must be able to read every corpus file in full, so oversized files are dropped.
        max_bytes = src.get("max_bytes")
        matched = [
            p for p in sorted(all_files)
            if any(p.startswith(pref) for pref in prefixes)
            and os.path.basename(p) not in excludes
            and (not max_bytes or len(all_files[p]) <= max_bytes)
        ]
        if not matched:
            raise RuntimeError(f"source {src['name']} matched 0 markdown files")
        max_files = src.get("max_files", len(matched))
        # Take the most recent/lexicographically last max_files deterministically
        selected = matched[-max_files:]

        dst_root = CORPUS_DIR / src["name"]
        for rel in selected:
            data = all_files[rel]
            dst_path = dst_root / rel
            dst_path.parent.mkdir(parents=True, exist_ok=True)
            dst_path.write_bytes(data)
            manifest_files.append({
                "path": f"{src['name']}/{rel}",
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
        "total_bytes": sum(f["bytes"] for f in manifest_files),
        "sources": summary,
        "files": manifest_files,
    }
    with open(CORPUS_DIR / "MANIFEST.json", "w", encoding="utf-8") as f:
        json.dump(manifest, f, ensure_ascii=False, indent=2)

    print(f"\nDone! {len(manifest_files)} markdown files, {manifest['total_bytes']} bytes "
          f"in {CORPUS_DIR} (corpus_sha={corpus_sha})")


if __name__ == "__main__":
    main()
