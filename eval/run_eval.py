#!/usr/bin/env python3
"""Reusable Vela retrieval evaluator against a frozen Agent-annotated golden set.

Supports both v2 (verbatim single-line anchors) and v3 (aspect-grouped evidence spans):
  1. Must-Have Recall@5 / Recall@10
  2. MRR@10 & Top-3 Hit Rate
  3. Localization:
     - v3 spans: Span Hit@5/@10 (entry hit: >=1 aspect overlapped), Long-Doc Span Hit@5
       (docs > 100 lines), Aspect Coverage@5/@10 (fraction of distinct aspects overlapped),
       plus returned chunk line-count stats (median/avg).
     - v2 anchors: Anchor Hit@5/@10 (returned chunk contains any verbatim anchor).
  4. Low-confidence flag: Negative Honesty & False Alarm Rate
  5. Optional per-domain breakdown when questions include a "domain" field.
"""

import argparse
import json
import os
import statistics
import subprocess
import sys
import tempfile
import time
import urllib.request
from collections import defaultdict
from datetime import datetime, timezone
from pathlib import Path

EVAL_DIR = Path(__file__).resolve().parent
REPO_ROOT = EVAL_DIR.parent
DEFAULT_GOLDEN = EVAL_DIR / "golden_v3.json"
DEFAULT_CORPUS = EVAL_DIR / "corpus"
LONG_DOC_LINES = 100


def http_json(url: str, payload=None, method="GET", timeout=30):
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    headers = {"Content-Type": "application/json"} if data is not None else {}
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def git_meta():
    try:
        sha = subprocess.check_output(["git", "rev-parse", "--short", "HEAD"], cwd=REPO_ROOT, text=True).strip()
        dirty = bool(subprocess.check_output(["git", "status", "--porcelain"], cwd=REPO_ROOT, text=True).strip())
        return sha, dirty
    except Exception:
        return "unknown", False


def load_lines_cache(corpus_dir: Path):
    cache = {}

    def get_lines(rel_path: str) -> list[str]:
        if rel_path not in cache:
            p = corpus_dir / rel_path
            cache[rel_path] = p.read_text(encoding="utf-8", errors="ignore").replace("\r\n", "\n").split("\n") if p.exists() else []
        return cache[rel_path]

    def get_slice(rel_path: str, start_line: int, end_line: int) -> str:
        lines = get_lines(rel_path)
        if not lines or start_line <= 0:
            return ""
        s = max(1, start_line) - 1
        e = min(len(lines), end_line) if end_line > 0 else len(lines)
        return "\n".join(lines[s:e])

    return get_lines, get_slice


def hit_ranges(hit: dict) -> list[tuple[int, int]]:
    """Extract all returned [start_line, end_line] ranges from a search hit (single or multi-span)."""
    ranges = []
    s, e = hit.get("start_line", 0), hit.get("end_line", 0)
    if s > 0 and e >= s:
        ranges.append((s, e))
    for extra in hit.get("other_locations", []) or hit.get("extra_spans", []) or hit.get("spans", []) or []:
        es, ee = extra.get("start_line", 0), extra.get("end_line", 0)
        if es > 0 and ee >= es:
            ranges.append((es, ee))
    return ranges


def overlaps(a: tuple[int, int], b: tuple[int, int]) -> bool:
    return max(a[0], b[0]) <= min(a[1], b[1])


def evaluate(addr: str, golden: dict, corpus_dir: Path):
    addr = addr.rstrip("/")
    status = http_json(f"{addr}/status")
    get_lines, get_slice = load_lines_cache(corpus_dir)

    uses_spans = golden.get("evidence_format") == "aspect_spans" or any(
        "spans" in m for q in golden["questions"] for m in q.get("must_have", [])
    )

    per_question = []
    rec5_list, rec10_list = [], []
    loc5_list, loc10_list = [], []
    cov5_list, cov10_list = [], []
    long_loc5_docs, short_loc5_docs = [], []
    chunk_line_counts = []
    mrr_list, top3_list = [], []
    nice10_list = []
    neg_honest_list = []
    false_alarm_list = []

    for q in golden["questions"]:
        res = http_json(
            f"{addr}/search",
            payload={"question": q["question"], "keywords": q.get("keywords", []), "limit": 10},
            method="POST",
        )
        hits = res.get("hits", [])
        low_conf = bool(res.get("low_confidence", False))
        hit_paths = [h["path"] for h in hits]

        must_have = q.get("must_have", [])
        nice_to_have = q.get("nice_to_have", [])
        unanswerable = bool(q.get("unanswerable", len(must_have) == 0))

        entry = {
            "id": q["id"],
            "domain": q.get("domain", ""),
            "category": q.get("category", ""),
            "question": q["question"],
            "unanswerable": unanswerable,
            "low_confidence": low_conf,
            "top3": hit_paths[:3],
        }

        if unanswerable:
            neg_honest_list.append(1.0 if low_conf else 0.0)
            entry["honest"] = low_conf
        else:
            false_alarm_list.append(1.0 if low_conf else 0.0)
            for h in hits[:5]:
                for rs, re_ in hit_ranges(h):
                    chunk_line_counts.append(re_ - rs + 1)

            must_paths = [m["path"] for m in must_have]
            top5_set = set(hit_paths[:5])
            top10_set = set(hit_paths[:10])

            r5 = sum(1 for p in must_paths if p in top5_set) / len(must_paths)
            r10 = sum(1 for p in must_paths if p in top10_set) / len(must_paths)
            rec5_list.append(r5)
            rec10_list.append(r10)

            first_rank = None
            for idx, p in enumerate(hit_paths[:10], start=1):
                if p in must_paths:
                    first_rank = idx
                    break
            mrr = (1.0 / first_rank) if first_rank is not None else 0.0
            mrr_list.append(mrr)
            top3_list.append(1.0 if (first_rank is not None and first_rank <= 3) else 0.0)

            if uses_spans:
                def span_metrics_at(k: int, collect_by_len: bool = False):
                    entry_hits, covs = [], []
                    for m in must_have:
                        doc_hits = [h for h in hits[:k] if h["path"] == m["path"]]
                        ranges = [r for h in doc_hits for r in hit_ranges(h)]
                        aspects = defaultdict(list)
                        for sp in m.get("spans", []):
                            aspects[sp.get("aspect") or "main"].append((sp["start_line"], sp["end_line"]))
                        hit_aspects = 0
                        for asp_spans in aspects.values():
                            if any(overlaps(hr, es) for hr in ranges for es in asp_spans):
                                hit_aspects += 1
                        eh = 1.0 if hit_aspects > 0 else 0.0
                        cv = (hit_aspects / len(aspects)) if aspects else 0.0
                        entry_hits.append(eh)
                        covs.append(cv)
                        if collect_by_len:
                            dlen = m.get("doc_lines") or len(get_lines(m["path"]))
                            if dlen > LONG_DOC_LINES:
                                long_loc5_docs.append(eh)
                            else:
                                short_loc5_docs.append(eh)
                    return sum(entry_hits) / len(entry_hits), sum(covs) / len(covs)

                l5, c5 = span_metrics_at(5, collect_by_len=True)
                l10, c10 = span_metrics_at(10, collect_by_len=False)
                loc5_list.append(l5)
                loc10_list.append(l10)
                cov5_list.append(c5)
                cov10_list.append(c10)
                entry.update({
                    "span_hit@5": round(l5, 4),
                    "span_hit@10": round(l10, 4),
                    "aspect_cov@5": round(c5, 4),
                    "aspect_cov@10": round(c10, 4),
                })
            else:
                def anchor_hit_at(k: int) -> float:
                    matched = 0
                    for m in must_have:
                        anchors = m.get("anchors") or [m["anchor"]]
                        for h in hits[:k]:
                            if h["path"] != m["path"]:
                                continue
                            chunk_text = get_slice(m["path"], h.get("start_line", 0), h.get("end_line", 0))
                            if any(a in chunk_text for a in anchors):
                                matched += 1
                                break
                    return matched / len(must_have)

                l5 = anchor_hit_at(5)
                l10 = anchor_hit_at(10)
                loc5_list.append(l5)
                loc10_list.append(l10)
                entry.update({
                    "anchor_hit@5": round(l5, 4),
                    "anchor_hit@10": round(l10, 4),
                })

            missed = [p for p in must_paths if p not in top10_set]
            entry.update({
                "recall@5": round(r5, 4),
                "recall@10": round(r10, 4),
                "first_rank": first_rank,
                "mrr@10": round(mrr, 4),
                "missed_must_have": missed,
            })

            if nice_to_have:
                nice_paths = [n["path"] for n in nice_to_have]
                n10 = sum(1 for p in nice_paths if p in top10_set) / len(nice_paths)
                nice10_list.append(n10)
                entry["nice_recall@10"] = round(n10, 4)

        per_question.append(entry)

    def avg(xs):
        return round(sum(xs) / len(xs), 4) if xs else 0.0

    metrics = {
        "must_have_recall@5": avg(rec5_list),
        "must_have_recall@10": avg(rec10_list),
        "mrr@10": avg(mrr_list),
        "top3_hit_rate": avg(top3_list),
        "negative_honesty": avg(neg_honest_list),
        "false_alarm_rate": avg(false_alarm_list),
        "nice_to_have_recall@10": avg(nice10_list) if nice10_list else None,
        "answerable_count": len(rec10_list),
        "unanswerable_count": len(neg_honest_list),
    }
    if uses_spans:
        metrics.update({
            "span_hit@5": avg(loc5_list),
            "span_hit@10": avg(loc10_list),
            "long_doc_span_hit@5": avg(long_loc5_docs),
            "short_doc_span_hit@5": avg(short_loc5_docs),
            "long_doc_count": len(long_loc5_docs),
            "short_doc_count": len(short_loc5_docs),
            "aspect_coverage@5": avg(cov5_list),
            "aspect_coverage@10": avg(cov10_list),
            "median_chunk_lines": round(statistics.median(chunk_line_counts), 1) if chunk_line_counts else 0.0,
            "avg_chunk_lines": round(sum(chunk_line_counts) / len(chunk_line_counts), 1) if chunk_line_counts else 0.0,
        })
    else:
        metrics.update({
            "anchor_hit@5": avg(loc5_list),
            "anchor_hit@10": avg(loc10_list),
        })

    sha, dirty = git_meta()
    return {
        "timestamp": datetime.now(timezone.utc).isoformat(),
        "git_commit": sha,
        "git_dirty": dirty,
        "corpus_sha": golden.get("corpus_sha", ""),
        "golden_version": golden.get("version", ""),
        "evidence_format": "aspect_spans" if uses_spans else "anchors",
        "capabilities": status.get("capabilities", {}),
        "doc_count": status.get("doc_count", 0),
        "chunk_count": status.get("chunk_count", 0),
        "metrics": metrics,
        "per_question": per_question,
    }


def print_report(report: dict, compare: dict = None):
    m = report["metrics"]
    caps = report["capabilities"]
    print(f"=== Vela Eval Report [{report.get('label', 'run')}] ({report.get('golden_version', '')}) ===")
    print(
        f"commit={report['git_commit']}{'*' if report['git_dirty'] else ''}  "
        f"corpus={report['corpus_sha']}  docs={report['doc_count']}  chunks={report['chunk_count']}  "
        f"caps=bm25:{caps.get('bm25')},embed:{caps.get('embedding')},rerank:{caps.get('rerank')}"
    )
    print()

    def fmt(key, label):
        val = m.get(key)
        if val is None:
            return
        delta = ""
        if compare and compare.get("metrics", {}).get(key) is not None:
            d = val - compare["metrics"][key]
            sign = "+" if d >= 0 else ""
            delta = f"  ({sign}{d*100:.1f}pp)"
        print(f"  {label:34s}: {val*100:5.1f}%{delta}")

    fmt("must_have_recall@5", "Must-Have Recall@5")
    fmt("must_have_recall@10", "Must-Have Recall@10")
    fmt("top3_hit_rate", "Top-3 Hit Rate")
    fmt("mrr@10", "MRR@10")
    if report.get("evidence_format") == "aspect_spans":
        fmt("span_hit@5", "Span Hit@5 (entry)")
        fmt("span_hit@10", "Span Hit@10 (entry)")
        fmt("long_doc_span_hit@5", f"  Long-Doc Span Hit@5 (>{LONG_DOC_LINES}L, n={m.get('long_doc_count', 0)})")
        fmt("short_doc_span_hit@5", f"  Short-Doc Span Hit@5 (<={LONG_DOC_LINES}L, n={m.get('short_doc_count', 0)})")
        fmt("aspect_coverage@5", "Aspect Coverage@5")
        fmt("aspect_coverage@10", "Aspect Coverage@10")
        print(f"  {'Returned Chunk Lines (med / avg)':34s}: {m.get('median_chunk_lines', 0):.1f} / {m.get('avg_chunk_lines', 0):.1f}")
    else:
        fmt("anchor_hit@5", "Anchor Hit@5")
        fmt("anchor_hit@10", "Anchor Hit@10")
    fmt("negative_honesty", "Negative Honesty (ref)")
    fmt("false_alarm_rate", "False Alarm Rate (ref, lower=better)")
    fmt("nice_to_have_recall@10", "Nice-to-Have Recall@10 (aux)")

    # Per-domain breakdown when domain tags exist
    by_dom = defaultdict(list)
    for q in report["per_question"]:
        if not q["unanswerable"] and q.get("domain"):
            by_dom[q["domain"]].append(q)
    if by_dom:
        loc_key = "span_hit@5" if report.get("evidence_format") == "aspect_spans" else "anchor_hit@5"
        print("\n--- By Domain (Answerable) ---")
        for dom, qs in sorted(by_dom.items()):
            r5 = sum(x["recall@5"] for x in qs) / len(qs) * 100
            mrr = sum(x["mrr@10"] for x in qs) / len(qs) * 100
            l5 = sum(x.get(loc_key, 0) for x in qs) / len(qs) * 100
            print(f"  {dom:22s} (n={len(qs):2d}): Recall@5={r5:5.1f}%  MRR@10={mrr:5.1f}%  {loc_key}={l5:5.1f}%")

    missed = [q for q in report["per_question"] if not q["unanswerable"] and q.get("recall@10", 0) < 1.0]
    print(f"\n--- Missed Must-Have in Top-10 ({len(missed)}/{m['answerable_count']}) ---")
    if not missed:
        print("  (none)")
    for q in missed:
        print(f"  {q['id']} [{q.get('domain','')}/{q['category']}] recall@10={q['recall@10']*100:.0f}% missed={q['missed_must_have']}")
        print(f"       Q: {q['question']}")
        print(f"       top3: {q['top3']}")

    bad_neg = [q for q in report["per_question"] if q["unanswerable"] and not q.get("honest")]
    if bad_neg:
        print(f"\n--- Unanswerable Not Flagged Low-Confidence ({len(bad_neg)}/{m['unanswerable_count']}) ---")
        for q in bad_neg:
            print(f"  {q['id']} Q: {q['question']} | top3={q['top3']}")

    false_alarms = [q for q in report["per_question"] if not q["unanswerable"] and q["low_confidence"]]
    if false_alarms:
        print(f"\n--- Answerable But Flagged Low-Confidence ({len(false_alarms)}/{m['answerable_count']}) ---")
        for q in false_alarms:
            print(f"  {q['id']} Q: {q['question']}")

    if compare:
        prev_by_id = {q["id"]: q for q in compare.get("per_question", [])}
        loc_key = "span_hit@10" if report.get("evidence_format") == "aspect_spans" else "anchor_hit@10"
        improved, regressed = [], []
        for q in report["per_question"]:
            pq = prev_by_id.get(q["id"])
            if not pq or q["unanswerable"]:
                continue
            cur_s = (q.get("recall@10", 0), q.get("mrr@10", 0), q.get(loc_key, 0))
            prv_s = (pq.get("recall@10", 0), pq.get("mrr@10", 0), pq.get(loc_key, 0))
            if cur_s > prv_s:
                improved.append((q["id"], prv_s, cur_s, q["question"]))
            elif cur_s < prv_s:
                regressed.append((q["id"], prv_s, cur_s, q["question"]))
        print(f"\n--- Diff vs {compare.get('label', 'baseline')} (+{len(improved)} improved, -{len(regressed)} regressed) ---")
        for qid, old, new, text in improved:
            print(f"  UP   {qid}: recall@10 {old[0]*100:.0f}%->{new[0]*100:.0f}%, mrr {old[1]:.2f}->{new[1]:.2f}, {loc_key} {old[2]*100:.0f}%->{new[2]*100:.0f}% | {text[:45]}")
        for qid, old, new, text in regressed:
            print(f"  DOWN {qid}: recall@10 {old[0]*100:.0f}%->{new[0]*100:.0f}%, mrr {old[1]:.2f}->{new[1]:.2f}, {loc_key} {old[2]*100:.0f}%->{new[2]*100:.0f}% | {text[:45]}")


def main():
    ap = argparse.ArgumentParser(description="Run Vela reusable retrieval evaluation.")
    ap.add_argument("--addr", default="http://127.0.0.1:18184", help="Running vela server URL")
    ap.add_argument("--auto-serve", default="", help="Path to vela binary to launch temporarily against --corpus")
    ap.add_argument("--extra-serve-args", nargs=argparse.REMAINDER, default=[], help="Extra flags passed to `vela serve`")
    ap.add_argument("--golden", default=str(DEFAULT_GOLDEN), help="Path to frozen golden JSON")
    ap.add_argument("--corpus", default=str(DEFAULT_CORPUS), help="Path to corpus root directory")
    ap.add_argument("--label", default="v3-baseline", help="Label for this evaluation run")
    ap.add_argument("--save", default="", help="Optional path to save JSON report snapshot")
    ap.add_argument("--compare", default="", help="Optional path to previous JSON report snapshot for diff")
    args = ap.parse_args()

    golden = json.loads(Path(args.golden).read_text(encoding="utf-8"))
    corpus_dir = Path(args.corpus)
    if not corpus_dir.exists():
        sys.exit(f"corpus dir not found: {corpus_dir} (run `python3 eval/fetch_corpus.py` first)")

    proc = None
    tmpdb = None
    try:
        if args.auto_serve:
            fd, tmpdb = tempfile.mkstemp(prefix="vela-eval-", suffix=".db")
            os.close(fd)
            listen = args.addr.replace("http://", "").replace("https://", "")
            cmd = [args.auto_serve, "serve", "--root", str(corpus_dir), "--db", tmpdb, "--listen", listen]
            if args.extra_serve_args:
                cmd.extend(args.extra_serve_args)
            proc = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            for _ in range(50):
                try:
                    http_json(f"{args.addr.rstrip('/')}/status", timeout=2)
                    break
                except Exception:
                    time.sleep(0.1)
            else:
                sys.exit("timed out waiting for auto-started vela serve")
            http_json(f"{args.addr.rstrip('/')}/sync", method="POST", timeout=300)

        report = evaluate(args.addr, golden, corpus_dir)
        report["label"] = args.label

        compare_data = None
        if args.compare:
            compare_data = json.loads(Path(args.compare).read_text(encoding="utf-8"))

        print_report(report, compare_data)

        if args.save:
            out = Path(args.save)
            out.parent.mkdir(parents=True, exist_ok=True)
            out.write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
            print(f"\nSaved snapshot to {out}")
    finally:
        if proc is not None:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
        if tmpdb:
            for suf in ("", "-wal", "-shm"):
                try:
                    os.remove(tmpdb + suf)
                except FileNotFoundError:
                    pass


if __name__ == "__main__":
    main()
