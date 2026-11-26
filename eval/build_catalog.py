#!/usr/bin/env python3
"""Extract a compact (path, title, summary/tags/first_paragraph) catalog from eval/corpus/
for the isolated Question-Generation Agent (so it never sees full article bodies)."""

import json
import re
from pathlib import Path

EVAL_DIR = Path(__file__).resolve().parent
CORPUS_DIR = EVAL_DIR / "corpus"
OUT_FILE = EVAL_DIR / ".tmp" / "catalog.json"


def parse_preview(text: str, rel_path: str) -> dict:
    lines = text.replace("\r\n", "\n").split("\n")
    title = ""
    summary = ""
    tags = []
    body_start = 0

    # Parse YAML frontmatter if present
    if len(lines) >= 3 and lines[0].strip() == "---":
        end_idx = -1
        for i in range(1, min(len(lines), 80)):
            if lines[i].strip() == "---":
                end_idx = i
                break
        if end_idx > 0:
            body_start = end_idx + 1
            fm_lines = lines[1:end_idx]
            for l in fm_lines:
                m = re.match(r"^(title|summary|description)\s*:\s*(.+)$", l.strip(), re.I)
                if m:
                    k, v = m.group(1).lower(), m.group(2).strip().strip("'\"")
                    if k == "title" and not title:
                        title = v
                    elif k in ("summary", "description") and not summary:
                        summary = v
                m_tags = re.match(r"^(tags|categories)\s*:\s*\[(.+)\]$", l.strip(), re.I)
                if m_tags:
                    tags.extend([t.strip().strip("'\"") for t in m_tags.group(2).split(",") if t.strip()])

    # Extract first H1 if title missing, and first non-empty body paragraph if summary missing
    in_fence = False
    para_lines = []
    for l in lines[body_start:]:
        s = l.strip()
        if s.startswith("```") or s.startswith("~~~"):
            in_fence = not in_fence
            continue
        if in_fence:
            continue
        if not title and s.startswith("# "):
            title = s[2:].strip()
            continue
        if not s:
            if para_lines:
                break
            continue
        if s.startswith("#") or s.startswith("![") or s.startswith(">") or s.startswith("|"):
            if para_lines:
                break
            continue
        para_lines.append(s)
        if sum(len(x) for x in para_lines) >= 180:
            break

    first_para = " ".join(para_lines)[:200]
    if not title:
        title = Path(rel_path).stem

    entry = {"path": rel_path, "title": title}
    if summary:
        entry["summary"] = summary[:220]
    elif first_para:
        entry["first_paragraph"] = first_para
    if tags:
        entry["tags"] = tags[:6]
    return entry


def main():
    manifest_path = CORPUS_DIR / "MANIFEST.json"
    with open(manifest_path, encoding="utf-8") as f:
        manifest = json.load(f)

    catalog = []
    for item in manifest["files"]:
        rel = item["path"]
        raw = (CORPUS_DIR / rel).read_text(encoding="utf-8", errors="ignore")
        catalog.append(parse_preview(raw, rel))

    OUT_FILE.parent.mkdir(parents=True, exist_ok=True)
    with open(OUT_FILE, "w", encoding="utf-8") as f:
        json.dump({
            "corpus_sha": manifest["corpus_sha"],
            "total_files": len(catalog),
            "items": catalog,
        }, f, ensure_ascii=False, indent=2)
    print(f"Wrote {len(catalog)} catalog entries to {OUT_FILE}")


if __name__ == "__main__":
    main()
