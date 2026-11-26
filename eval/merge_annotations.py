#!/usr/bin/env python3
"""Merge per-batch full-read annotations into a frozen golden.json.

Inputs (eval/annotations/<version>/):
  questions.json  all questions: {"id", "question", "type"}; type "unanswerable" marks the
                  questions designed to have no answer in the corpus
  ann_*.json      one file per batch from an annotator that read every file of that batch:
                  {"files_read": [...], "labels": [{"qid", "path", "relevance", "anchors", "reason"}]}

Rules:
  - an answerable question needs at least one "must" doc somewhere in the corpus;
  - a question with no "must" stays in the set as unanswerable if it was designed that way
    or no annotator found anything related; if it only has "nice" docs it is ambiguous and
    is dropped;
  - anchors that are not a verbatim substring of a single line of the file are dropped;
  - MUST_OVERRIDES pins the must set where annotators across batches marked more docs as
    "must" than the question needs (the rest become "nice").
"""

import argparse
import json
from collections import defaultdict
from pathlib import Path

EVAL_DIR = Path(__file__).resolve().parent

# n14 names four topics (0-RTT, Alert, backward compatibility, record protocol); batches
# 04, 06 and 07 together marked 7 docs as must. Keep the TLS 1.3 series doc for each topic.
# n16 asks for one series that ties four primitives together; batches 03 and 04 together
# marked 7 docs as must. Keep the one doc per primitive.
MUST_OVERRIDES = {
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
    ap.add_argument("--annotations", default=str(EVAL_DIR / "annotations" / "v2"))
    ap.add_argument("--corpus", default=str(EVAL_DIR / "corpus"))
    ap.add_argument("--out", default=str(EVAL_DIR / "golden.json"))
    args = ap.parse_args()

    ann_dir, corpus = Path(args.annotations), Path(args.corpus)
    questions = json.loads((ann_dir / "questions.json").read_text(encoding="utf-8"))
    manifest = json.loads((corpus / "MANIFEST.json").read_text(encoding="utf-8"))

    lines_cache = {}

    def lines_of(path):
        if path not in lines_cache:
            lines_cache[path] = (corpus / path).read_text(encoding="utf-8").split("\n")
        return lines_cache[path]

    labels = defaultdict(lambda: defaultdict(dict))  # qid -> relevance -> path -> anchors
    read = set()
    dropped_anchors = []
    for f in sorted(ann_dir.glob("ann_*.json")):
        batch = json.loads(f.read_text(encoding="utf-8"))
        # some annotators reported absolute paths
        read.update(str(Path(x).resolve().relative_to(corpus.resolve())) if Path(x).is_absolute() else x
                    for x in batch["files_read"])
        for lab in batch["labels"]:
            good = [a for a in lab["anchors"] if any(a in ln for ln in lines_of(lab["path"]))]
            dropped_anchors += [(lab["qid"], lab["path"], a) for a in lab["anchors"] if a not in good]
            labels[lab["qid"]][lab["relevance"]][lab["path"]] = good

    corpus_files = {x["path"] for x in manifest["files"]}
    unread = sorted(corpus_files - read)

    out_q, dropped_q = [], []
    for q in questions:
        must = dict(labels[q["id"]]["must"])
        nice = dict(labels[q["id"]]["nice"])
        if q["id"] in MUST_OVERRIDES:
            keep = MUST_OVERRIDES[q["id"]]
            nice.update({p: a for p, a in must.items() if p not in keep})
            must = {p: a for p, a in must.items() if p in keep}
        must = {p: a for p, a in must.items() if a}  # a must doc without a valid anchor cannot be scored

        designed_negative = q.get("type") == "unanswerable"
        if not must and nice and not designed_negative:
            dropped_q.append((q["id"], "only nice-to-have docs"))
            continue
        out_q.append({
            "id": q["id"],
            "category": q.get("type", ""),
            "question": q["question"],
            "keywords": [],
            "unanswerable": not must,
            "must_have": [{"path": p, "anchors": a} for p, a in sorted(must.items())],
            "nice_to_have": [{"path": p, "anchors": a} for p, a in sorted(nice.items())],
        })

    golden = {
        "version": ann_dir.name,
        "corpus_sha": manifest["corpus_sha"],
        "total_corpus_files": len(corpus_files),
        "methodology": (
            "Two isolated Agent contexts: a questioner that saw only titles/tags/first paragraphs "
            "(eval/.tmp/catalog.json), and per-batch annotators that read every corpus file in "
            "full and gave verbatim anchors for each relevant doc. Merged by eval/merge_annotations.py."
        ),
        "questions": out_q,
    }
    Path(args.out).write_text(json.dumps(golden, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")

    n_neg = sum(q["unanswerable"] for q in out_q)
    print(f"wrote {args.out}: {len(out_q)} questions ({len(out_q) - n_neg} answerable, {n_neg} unanswerable)")
    for qid, why in dropped_q:
        print(f"  dropped {qid}: {why}")
    for qid, path, a in dropped_anchors:
        print(f"  bad anchor {qid} {path}: {a!r}")
    if unread:
        print(f"  WARNING: {len(unread)} corpus files not reported as read: {unread[:5]}")


if __name__ == "__main__":
    main()
