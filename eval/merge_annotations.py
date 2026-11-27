#!/usr/bin/env python3
"""Merge per-batch full-read annotations into a frozen golden JSON.

Supports two annotation formats:
- v2: labels have "anchors": [verbatim single-line substrings]
- v3: labels have "spans": [{"aspect", "start_line", "end_line", "quote"}]
      where quote is verified verbatim inside lines[start_line..end_line].

Rules:
  - an answerable question needs at least one "must" doc with valid spans/anchors;
  - a question with no "must" stays as unanswerable if designed that way or no annotator
    found anything related; if it only has "nice" docs it is ambiguous and dropped;
  - MUST_OVERRIDES applies only to v2 where cross-batch must sets were manually narrowed.
"""

import argparse
import json
from collections import defaultdict
from pathlib import Path

EVAL_DIR = Path(__file__).resolve().parent

# v2-only manual narrowing overrides (kept for v2 reproducibility).
V2_MUST_OVERRIDES = {
    "n14": {
        "halfrost/contents/Protocol/TLS_1.3_0-RTT.md",
        "halfrost/contents/Protocol/TLS_1.3_Alert_Protocol.md",
        "halfrost/contents/Protocol/TLS_1.3_Backward_Compatibility.md",
        "halfrost/contents/Protocol/TLS_1.3_Record_Protocol.md",
    },
    "n16": {
        "halfrost/contents/Protocol/HTTPS-symmetric-encryption.md",
        "halfrost/contents/Protocol/HTTPS-asymmetric-encryption.md",
        "halfrost/contents/Protocol/HTTPS-digital-signature.md",
        "halfrost/contents/Protocol/HTTPS-one-way-hash.md",
    },
}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--annotations", default=str(EVAL_DIR / "annotations" / "v3"))
    ap.add_argument("--corpus", default=str(EVAL_DIR / "corpus"))
    ap.add_argument("--out", default=str(EVAL_DIR / "golden_v3.json"))
    args = ap.parse_args()

    ann_dir, corpus = Path(args.annotations), Path(args.corpus)
    questions = json.loads((ann_dir / "questions.json").read_text(encoding="utf-8"))
    manifest = json.loads((corpus / "MANIFEST.json").read_text(encoding="utf-8"))

    lines_cache = {}

    def lines_of(path: str) -> list[str]:
        if path not in lines_cache:
            lines_cache[path] = (corpus / path).read_text(encoding="utf-8", errors="ignore").replace("\r\n", "\n").split("\n")
        return lines_cache[path]

    labels = defaultdict(lambda: defaultdict(dict))  # qid -> relevance -> path -> payload
    read = set()
    dropped_evidence = []
    use_spans = False

    for f in sorted(ann_dir.glob("ann_*.json")):
        batch = json.loads(f.read_text(encoding="utf-8"))
        read.update(
            str(Path(x).resolve().relative_to(corpus.resolve())) if Path(x).is_absolute() else x
            for x in batch["files_read"]
        )
        for lab in batch["labels"]:
            rel = lab["path"]
            doc_lines = lines_of(rel)
            if "spans" in lab:
                use_spans = True
                good_spans = []
                for sp in lab["spans"]:
                    s, e, q = int(sp["start_line"]), int(sp["end_line"]), sp["quote"]
                    if 1 <= s <= e <= len(doc_lines) and any(q in ln for ln in doc_lines[s - 1 : e]):
                        good_spans.append({
                            "aspect": sp.get("aspect") or "main",
                            "start_line": s,
                            "end_line": e,
                            "quote": q,
                        })
                    else:
                        dropped_evidence.append((lab["qid"], rel, sp))
                labels[lab["qid"]][lab["relevance"]][rel] = good_spans
            else:
                good = [a for a in lab.get("anchors", []) if any(a in ln for ln in doc_lines)]
                dropped_evidence += [(lab["qid"], rel, a) for a in lab.get("anchors", []) if a not in good]
                labels[lab["qid"]][lab["relevance"]][rel] = good

    corpus_files = {x["path"] for x in manifest["files"]}
    unread = sorted(corpus_files - read)
    overrides = V2_MUST_OVERRIDES if ann_dir.name == "v2" else {}

    out_q, dropped_q = [], []
    for q in questions:
        must = dict(labels[q["id"]]["must"])
        nice = dict(labels[q["id"]]["nice"])
        if q["id"] in overrides:
            keep = overrides[q["id"]]
            nice.update({p: a for p, a in must.items() if p not in keep})
            must = {p: a for p, a in must.items() if p in keep}
        must = {p: ev for p, ev in must.items() if ev}

        designed_negative = q.get("type") == "unanswerable"
        if not must and nice and not designed_negative:
            dropped_q.append((q["id"], "only nice-to-have docs"))
            continue

        def pack_doc(path: str, ev):
            if use_spans:
                return {"path": path, "doc_lines": len(lines_of(path)), "spans": ev}
            return {"path": path, "anchors": ev}

        entry = {
            "id": q["id"],
            "category": q.get("type", ""),
            "question": q["question"],
            "keywords": [],
            "unanswerable": not must,
            "must_have": [pack_doc(p, ev) for p, ev in sorted(must.items())],
            "nice_to_have": [pack_doc(p, ev) for p, ev in sorted(nice.items())],
        }
        if q.get("domain"):
            entry["domain"] = q["domain"]
        out_q.append(entry)

    golden = {
        "version": ann_dir.name,
        "corpus_sha": manifest["corpus_sha"],
        "total_corpus_files": len(corpus_files),
        "evidence_format": "aspect_spans" if use_spans else "anchors",
        "methodology": (
            "Two isolated Agent contexts: a questioner that saw only titles/tags/first paragraphs "
            "(eval/.tmp/catalog.json), and per-batch annotators that read every corpus file in "
            "full with line numbers and annotated aspect-grouped evidence spans verified by verbatim quotes. "
            "Merged by eval/merge_annotations.py."
        ),
        "questions": out_q,
    }
    Path(args.out).write_text(json.dumps(golden, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")

    n_neg = sum(q["unanswerable"] for q in out_q)
    print(f"wrote {args.out}: {len(out_q)} questions ({len(out_q) - n_neg} answerable, {n_neg} unanswerable)")
    for qid, why in dropped_q:
        print(f"  dropped {qid}: {why}")
    for qid, path, ev in dropped_evidence:
        print(f"  bad evidence {qid} {path}: {ev!r}")
    if unread:
        print(f"  WARNING: {len(unread)} corpus files not reported as read: {unread[:5]}")


if __name__ == "__main__":
    main()
