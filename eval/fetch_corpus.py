#!/usr/bin/env python3
"""Deterministically fetch pinned multi-domain Markdown corpus + referenced attachments into eval/corpus/.

Supports two source types in sources.json:
- github (default): fetches only the commit tree via git partial clone (--filter=blob:none),
  selects .md files deterministically, downloads selected .md files and their referenced local
  attachments in parallel from raw.githubusercontent.com, places attachments under
  eval/corpus/attachments/<source>/, and rewrites relative links in the .md files.
- mediawiki: fetches pinned (host, revid) pages via MediaWiki API (zh-cn) and converts them
  to clean GFM Markdown via pandoc.
"""

import concurrent.futures
import hashlib
import json
import os
import posixpath
import re
import shutil
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

EVAL_DIR = Path(__file__).resolve().parent
SOURCES_FILE = EVAL_DIR / "sources.json"
CORPUS_DIR = EVAL_DIR / "corpus"
CACHE_DIR = EVAL_DIR / ".cache"
GIT_CACHE_DIR = CACHE_DIR / "v3-sources"
WIKI_CACHE_DIR = CACHE_DIR / "mediawiki"
USER_AGENT = "VelaEvalCorpusBuilder/1.0 (https://github.com/fainic/vela; local research)"
MAX_ATTACHMENT_BYTES = 5 * 1024 * 1024  # 5 MiB per attachment
WIKI_LOCK = threading.Lock()

# Matches Markdown links/images ![alt](target) / [text](target) and HTML <img src="target">
MD_LINK_RE = re.compile(r"(!?\[[^\]]*\]\()([^)\s]+)((?:\s+\"[^\"]*\")?\))")
HTML_SRC_RE = re.compile(r"(<(?:img|a)\b[^>]*?\b(?:src|href)=[\"'])([^\"']+)([\"'])", re.I)


def select_files(matched: list[str], max_files: int, mode: str) -> list[str]:
    """Deterministically select up to max_files paths from sorted matched list."""
    n = len(matched)
    if max_files >= n:
        return matched
    if mode == "even":
        if max_files == 1:
            return [matched[0]]
        indices = [round(i * (n - 1) / (max_files - 1)) for i in range(max_files)]
        seen = set()
        out = []
        for idx in indices:
            if idx not in seen:
                seen.add(idx)
                out.append(matched[idx])
        return out
    return matched[-max_files:]


def download_raw(repo: str, commit: str, rel: str, max_bytes: int | None = None) -> bytes | None:
    quoted = urllib.parse.quote(rel, safe="/")
    url = f"https://raw.githubusercontent.com/{repo}/{commit}/{quoted}"
    req = urllib.request.Request(url, headers={"User-Agent": USER_AGENT})
    with urllib.request.urlopen(req, timeout=60) as resp:
        cl = resp.headers.get("Content-Length")
        if max_bytes and cl and int(cl) > max_bytes:
            return None
        data = resp.read(max_bytes + 1 if max_bytes else -1)
        if max_bytes and len(data) > max_bytes:
            return None
        return data


def resolve_repo_attachment(md_rel: str, raw_target: str, tree_paths: set[str]) -> str | None:
    """Resolve a relative/site-root link target to an existing non-md attachment path in the repo."""
    target = raw_target.strip()
    if not target or target.startswith(("#", "http://", "https://", "mailto:", "data:", "//")):
        return None
    # Strip query/fragment and URL-decode
    clean = urllib.parse.unquote(target.split("#", 1)[0].split("?", 1)[0])
    if not clean or clean.lower().endswith(".md"):
        return None

    candidates = []
    if clean.startswith("/"):
        stripped = clean.lstrip("/")
        candidates.extend([stripped, f"static/{stripped}", f"public/{stripped}", f"source/{stripped}"])
    else:
        md_dir = posixpath.dirname(md_rel)
        joined = posixpath.normpath(posixpath.join(md_dir, clean)) if md_dir else posixpath.normpath(clean)
        if not joined.startswith(".."):
            candidates.append(joined)

    for cand in candidates:
        if cand in tree_paths:
            return cand
    return None


def collect_md_attachments(md_rel: str, md_bytes: bytes, tree_paths: set[str]) -> set[str]:
    """Return the set of repo-relative attachment paths referenced by md_bytes."""
    try:
        text = md_bytes.decode("utf-8")
    except UnicodeDecodeError:
        return set()
    found: set[str] = set()
    for m in MD_LINK_RE.finditer(text):
        att = resolve_repo_attachment(md_rel, m.group(2), tree_paths)
        if att:
            found.add(att)
    for m in HTML_SRC_RE.finditer(text):
        att = resolve_repo_attachment(md_rel, m.group(2), tree_paths)
        if att:
            found.add(att)
    return found


def rewrite_md_attachments(
    source_name: str,
    md_rel: str,
    md_bytes: bytes,
    available_atts: set[str],
) -> bytes:
    """Rewrite links to downloaded attachments so they point to corpus/attachments/<source>/..."""
    try:
        text = md_bytes.decode("utf-8")
    except UnicodeDecodeError:
        return md_bytes

    md_corpus_dir = posixpath.dirname(f"{source_name}/{md_rel}")

    def make_rel_link(att_repo_rel: str) -> str:
        att_corpus_path = f"attachments/{source_name}/{att_repo_rel}"
        rel_link = posixpath.relpath(att_corpus_path, md_corpus_dir)
        return urllib.parse.quote(rel_link, safe="/._-~")

    def sub_link(m):
        prefix, target, suffix = m.group(1), m.group(2), m.group(3)
        att = resolve_repo_attachment(md_rel, target, available_atts)
        if not att:
            return m.group(0)
        return f"{prefix}{make_rel_link(att)}{suffix}"

    new_text = MD_LINK_RE.sub(sub_link, text)
    new_text = HTML_SRC_RE.sub(sub_link, new_text)
    return new_text.encode("utf-8")


def source_cache_dir(src) -> Path:
    owner, name = src["repo"].split("/")
    key_material = json.dumps({
        "v": 2,  # includes attachments rewrite
        "repo": src["repo"],
        "commit": src["commit"],
        "include_prefixes": src.get("include_prefixes", []),
        "exclude_prefixes": src.get("exclude_prefixes", []),
        "exclude_names": src.get("exclude_names", []),
        "min_bytes": src.get("min_bytes", 0),
        "max_bytes": src.get("max_bytes"),
        "sample": src.get("sample", "tail"),
        "max_files": src.get("max_files"),
    }, sort_keys=True)
    sig = hashlib.sha256(key_material.encode()).hexdigest()[:10]
    return GIT_CACHE_DIR / f"{src['name']}__{owner}__{name}__{src['commit'][:10]}_{sig}"


def fetch_github_source(src) -> tuple[dict[str, bytes], dict[str, bytes]]:
    """Return ({md_rel: bytes}, {att_rel: bytes}) for a GitHub source."""
    cdir = source_cache_dir(src)
    marker = cdir / ".COMPLETE"
    if marker.exists():
        md_dir = cdir / "md"
        att_dir = cdir / "att"
        md_files = {p.relative_to(md_dir).as_posix(): p.read_bytes() for p in sorted(md_dir.rglob("*.md"))}
        att_files = {}
        if att_dir.exists():
            att_files = {p.relative_to(att_dir).as_posix(): p.read_bytes() for p in sorted(att_dir.rglob("*")) if p.is_file()}
        return md_files, att_files

    url = src.get("url") or f"https://github.com/{src['repo']}.git"
    repo = src["repo"]
    commit = src["commit"]
    print(f"[git-tree] {src['name']}: {repo}@{commit[:10]}", flush=True)

    with tempfile.TemporaryDirectory(prefix="vela_git_") as tmpdir:
        repo_dir = Path(tmpdir)
        env = {**os.environ, "GIT_TERMINAL_PROMPT": "0"}
        subprocess.run(["git", "init", "-q"], cwd=repo_dir, check=True, env=env)
        subprocess.run(
            ["git", "fetch", "-q", "--depth=1", "--filter=blob:none", url, commit],
            cwd=repo_dir, check=True, env=env,
        )
        ls_out = subprocess.check_output(
            ["git", "-c", "core.quotePath=false", "ls-tree", "-r", "FETCH_HEAD"],
            cwd=repo_dir, text=True, env=env,
        )

    tree_paths: set[str] = set()
    for line in ls_out.splitlines():
        meta, rel = line.split("\t", 1)
        parts = meta.split()
        if parts[1] != "blob":
            continue
        tree_paths.add(rel)

    prefixes = src.get("include_prefixes", [])
    exclude_prefixes = src.get("exclude_prefixes", [])
    excludes = set(src.get("exclude_names", []))
    min_bytes = src.get("min_bytes", 0)
    max_bytes = src.get("max_bytes")

    candidates = [
        rel for rel in tree_paths
        if rel.endswith(".md")
        and (not prefixes or any(rel.startswith(pref) for pref in prefixes))
        and not any(rel.startswith(ep) for ep in exclude_prefixes)
        and os.path.basename(rel) not in excludes
    ]
    candidates.sort()
    if not candidates:
        raise RuntimeError(f"source {src['name']} matched 0 markdown files")
    max_files = src.get("max_files", len(candidates))
    mode = src.get("sample", "tail")
    # Oversample slightly before size filtering so min_bytes/max_bytes drops still yield max_files.
    probe_limit = min(len(candidates), max(max_files, int(max_files * 1.5) + 5)) if (min_bytes or max_bytes) else max_files
    probed = select_files(candidates, probe_limit, mode)

    # Download probed .md files in parallel
    raw_mds: dict[str, bytes] = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=12) as pool:
        futs = {pool.submit(download_raw, repo, commit, rel, max_bytes): rel for rel in probed}
        for fut in concurrent.futures.as_completed(futs):
            rel = futs[fut]
            data = fut.result()
            if data is not None and len(data) >= min_bytes:
                raw_mds[rel] = data

    sized = sorted(raw_mds.keys())
    if not sized:
        raise RuntimeError(f"source {src['name']} had 0 markdown files within size bounds")
    selected = select_files(sized, max_files, mode)

    # Collect referenced local attachments and download them BEFORE rewriting links
    needed_atts: set[str] = set()
    for rel in selected:
        needed_atts.update(collect_md_attachments(rel, raw_mds[rel], tree_paths))

    att_files: dict[str, bytes] = {}
    if needed_atts:
        print(f"  [att] {src['name']}: downloading {len(needed_atts)} referenced attachments", flush=True)
        def fetch_att(att_rel: str) -> bytes | None:
            cached = cdir / "att" / att_rel
            if cached.is_file():
                return cached.read_bytes()
            return download_raw(repo, commit, att_rel, MAX_ATTACHMENT_BYTES)

        with concurrent.futures.ThreadPoolExecutor(max_workers=12) as pool:
            futs = {pool.submit(fetch_att, rel): rel for rel in sorted(needed_atts)}
            for fut in concurrent.futures.as_completed(futs):
                rel = futs[fut]
                data = fut.result()
                if data is not None:
                    att_files[rel] = data

    available_atts = set(att_files.keys())
    md_files: dict[str, bytes] = {
        rel: rewrite_md_attachments(src["name"], rel, raw_mds[rel], available_atts)
        for rel in selected
    }

    if cdir.exists():
        shutil.rmtree(cdir)
    for rel, data in md_files.items():
        dst = cdir / "md" / rel
        dst.parent.mkdir(parents=True, exist_ok=True)
        dst.write_bytes(data)
    for rel, data in att_files.items():
        dst = cdir / "att" / rel
        dst.parent.mkdir(parents=True, exist_ok=True)
        dst.write_bytes(data)
    marker.write_text("ok\n", encoding="utf-8")
    return md_files, att_files


def ensure_wiki_page(src, page) -> dict:
    """Fetch and cache a pinned MediaWiki revision (rendered zh-cn HTML)."""
    WIKI_CACHE_DIR.mkdir(parents=True, exist_ok=True)
    cache_file = WIKI_CACHE_DIR / f"{src['name']}__{page['revid']}.json"
    if cache_file.exists():
        with open(cache_file, encoding="utf-8") as f:
            return json.load(f)

    params = urllib.parse.urlencode({
        "action": "parse",
        "oldid": page["revid"],
        "prop": "text|displaytitle",
        "variant": src.get("variant", "zh-cn"),
        "disableeditsection": 1,
        "disabletoc": 1,
        "format": "json",
    })
    url = f"https://{src['host']}/w/api.php?{params}"
    req = urllib.request.Request(url, headers={"User-Agent": USER_AGENT})
    data = None
    with WIKI_LOCK:
        for attempt in range(5):
            print(f"[wiki] {src['host']} revid={page['revid']} ({page['title']})", flush=True)
            time.sleep(1.2)
            try:
                with urllib.request.urlopen(req, timeout=60) as resp:
                    data = json.load(resp)
                break
            except urllib.error.HTTPError as exc:
                if exc.code in (429, 502, 503, 504) and attempt < 4:
                    wait = int(exc.headers.get("Retry-After", 3 * (attempt + 1)))
                    print(f"  [wiki retry] HTTP {exc.code}, waiting {wait}s...", flush=True)
                    time.sleep(wait)
                    continue
                raise
    if not data or "parse" not in data:
        raise RuntimeError(f"MediaWiki parse failed for {src['host']} revid={page['revid']}: {data}")

    tmp = cache_file.with_suffix(".part")
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(data["parse"], f, ensure_ascii=False)
    tmp.rename(cache_file)
    return data["parse"]


def wiki_html_to_markdown(parsed: dict, host: str, revid: int) -> bytes:
    """Convert MediaWiki rendered HTML to clean GFM Markdown via pandoc."""
    html = parsed["text"]["*"]
    title = re.sub(r"<[^>]+>", "", parsed.get("displaytitle") or parsed.get("title", "")).strip()

    html = re.sub(r"<style\b[^>]*>.*?</style>", "", html, flags=re.S | re.I)
    html = re.sub(r"<script\b[^>]*>.*?</script>", "", html, flags=re.S | re.I)
    html = re.sub(r"<figure\b[^>]*>.*?</figure>", "", html, flags=re.S | re.I)
    html = re.sub(r"<img\b[^>]*>", "", html, flags=re.I)
    html = re.sub(r"<sup\b[^>]*class=\"[^\"]*reference[^\"]*\"[^>]*>.*?</sup>", "", html, flags=re.S | re.I)
    html = re.sub(r"<table\b[^>]*class=\"[^\"]*(?:infobox|navbox|metadata|ambox|sistersitebox)[^\"]*\"[^>]*>.*?</table>", "", html, flags=re.S | re.I)

    proc = subprocess.run(
        ["pandoc", "-f", "html-native_divs-native_spans", "-t", "gfm-raw_html", "--wrap=none"],
        input=html,
        text=True,
        capture_output=True,
        check=True,
    )
    body = proc.stdout
    body = re.sub(r"\n#{2,3}\s*(?:参考资料|参考文献|外部链接|外部連結|参见|參見|注释|注釋)\s*\n.*\Z", "\n", body, flags=re.S)
    body = re.sub(r"!\[[^\]]*\]\([^)]+\)", "", body)
    body = re.sub(r"\n{3,}", "\n\n", body).strip()

    page_url = f"https://{host}/w/index.php?oldid={revid}"
    safe_title = title.replace('"', "")
    md = (
        f"---\n"
        f"title: \"{safe_title}\"\n"
        f"source: {host}\n"
        f"revid: {revid}\n"
        f"url: {page_url}\n"
        f"---\n\n"
        f"# {title}\n\n"
        f"{body}\n"
    )
    return md.encode("utf-8")


def fetch_source(src) -> tuple[str, dict[str, bytes], dict[str, bytes]]:
    if src.get("type", "github") == "mediawiki":
        files = {}
        for page in src["pages"]:
            parsed = ensure_wiki_page(src, page)
            files[f"{page['slug']}.md"] = wiki_html_to_markdown(parsed, src["host"], page["revid"])
        return src["name"], files, {}
    md_files, att_files = fetch_github_source(src)
    return src["name"], md_files, att_files


def main():
    with open(SOURCES_FILE, encoding="utf-8") as f:
        cfg = json.load(f)

    fetched = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
        futs = {pool.submit(fetch_source, src): src["name"] for src in cfg["sources"]}
        for fut in concurrent.futures.as_completed(futs):
            name, md_files, att_files = fut.result()
            fetched[name] = (md_files, att_files)

    if CORPUS_DIR.exists():
        shutil.rmtree(CORPUS_DIR)
    CORPUS_DIR.mkdir(parents=True, exist_ok=True)

    manifest_files = []
    manifest_attachments = []
    summary = []
    for src in cfg["sources"]:
        name = src["name"]
        md_files, att_files = fetched[name]

        dst_root = CORPUS_DIR / name
        for rel in sorted(md_files):
            data = md_files[rel]
            dst_path = dst_root / rel
            dst_path.parent.mkdir(parents=True, exist_ok=True)
            dst_path.write_bytes(data)
            manifest_files.append({
                "path": f"{name}/{rel}",
                "source": name,
                "sha256": hashlib.sha256(data).hexdigest(),
                "bytes": len(data),
            })

        att_root = CORPUS_DIR / "attachments" / name
        for rel in sorted(att_files):
            data = att_files[rel]
            dst_path = att_root / rel
            dst_path.parent.mkdir(parents=True, exist_ok=True)
            dst_path.write_bytes(data)
            manifest_attachments.append({
                "path": f"attachments/{name}/{rel}",
                "source": name,
                "sha256": hashlib.sha256(data).hexdigest(),
                "bytes": len(data),
            })

        entry = {
            "name": name,
            "license": src["license"],
            "domain": src["domain"],
            "count": len(md_files),
            "attachments": len(att_files),
        }
        if src.get("type", "github") == "mediawiki":
            entry["type"] = "mediawiki"
            entry["host"] = src["host"]
        else:
            entry["repo"] = src["repo"]
            entry["commit"] = src["commit"]
        summary.append(entry)
        print(f"  -> {name}: {len(md_files)} md, {len(att_files)} attachments ({src['license']})", flush=True)

    h = hashlib.sha256()
    for item in sorted(manifest_files, key=lambda x: x["path"]):
        h.update(f"{item['path']}:{item['sha256']}\n".encode())
    corpus_sha = h.hexdigest()[:16]

    manifest = {
        "version": cfg["version"],
        "corpus_sha": corpus_sha,
        "total_files": len(manifest_files),
        "total_bytes": sum(f["bytes"] for f in manifest_files),
        "total_attachments": len(manifest_attachments),
        "total_attachment_bytes": sum(a["bytes"] for a in manifest_attachments),
        "sources": summary,
        "files": manifest_files,
        "attachments": manifest_attachments,
    }
    with open(CORPUS_DIR / "MANIFEST.json", "w", encoding="utf-8") as f:
        json.dump(manifest, f, ensure_ascii=False, indent=2)

    print(
        f"\nDone! {len(manifest_files)} markdown files ({manifest['total_bytes']} bytes), "
        f"{len(manifest_attachments)} attachments ({manifest['total_attachment_bytes']} bytes) "
        f"in {CORPUS_DIR} (corpus_sha={corpus_sha})"
    )


if __name__ == "__main__":
    main()
