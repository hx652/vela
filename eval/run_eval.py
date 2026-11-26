#!/usr/bin/env python3
"""Reusable Vela retrieval evaluator against a frozen Agent-annotated golden set.

Computes the 4 core metrics at K=5 and K=10:
  1. Must-Have Recall@5 / Recall@10
  2. MRR@10 & Top-3 Hit Rate
  3. Anchor Hit@5 / Anchor Hit@10 (a returned chunk of a must-have doc, read from disk by
     its [start_line, end_line], contains any of that doc's verbatim anchors)
  4. Low-confidence flag, both directions: Negative Honesty (unanswerable questions flagged)
     and False Alarm Rate (answerable questions flagged)

K counts returned hits, not distinct docs: it is what the calling Agent actually reads.
A must-have entry may give one "anchor" or a list of "anchors" (any distinct passage that
answers the question); any one of them counts as a hit.
Plus auxiliary Nice-to-Have Recall@10, missed-question details, and run-to-run diff.
"""

import argparse
import json
import os
import subprocess
import sys
import tempfile
import time
import urllib.request
from datetime import datetime, timezone
from pathlib import Path

EVAL_DIR = Path(__file__).resolve().parent
REPO_ROOT = EVAL_DIR.parent
DEFAULT_GOLDEN = EVAL_DIR / "golden.json"
DEFAULT_CORPUS = EVAL_DIR / "corpus"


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

    def get_slice(rel_path: str, start_line: int, end_line: int) -> str:
        if rel_path not in cache:
            p = corpus_dir / rel_path
            if not p.exists():
                cache[rel_path] = []
            else:
                cache[rel_path] = p.read_text(encoding="utf-8", errors="ignore").replace("\r\n", "\n").split("\n")
        lines = cache[rel_path]
        if not lines or start_line <= 0:
            return ""
        s = max(1, start_line) - 1
        e = min(len(lines), end_line) if end_line > 0 else len(lines)
        return "\n".join(lines[s:e])

    return get_slice


def evaluate(addr: str, golden: dict, corpus_dir: Path):
    addr = addr.rstrip("/")
    status = http_json(f"{addr}/status")
    get_slice = load_lines_cache(corpus_dir)

    per_question = []
    rec5_list, rec10_list = [], []
    anch5_list, anch10_list = [], []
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
            must_paths = [m["path"] for m in must_have]
            top5_set = set(hit_paths[:5])
            top10_set = set(hit_paths[:10])

            r5 = sum(1 for p in must_paths if p in top5_set) / len(must_paths)
            r10 = sum(1 for p in must_paths if p in top10_set) / len(must_paths)
            rec5_list.append(r5)
            rec10_list.append(r10)

            # First rank of any must-have doc
            first_rank = None
            for idx, p in enumerate(hit_paths[:10], start=1):
                if p in must_paths:
                    first_rank = idx
                    break
            mrr = (1.0 / first_rank) if first_rank is not None else 0.0
            mrr_list.append(mrr)
            top3_list.append(1.0 if (first_rank is not None and first_rank <= 3) else 0.0)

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

            a5 = anchor_hit_at(5)
            a10 = anchor_hit_at(10)
            anch5_list.append(a5)
            anch10_list.append(a10)

            missed = [p for p in must_paths if p not in top10_set]
            entry.update({
                "recall@5": round(r5, 4),
                "recall@10": round(r10, 4),
                "anchor_hit@5": round(a5, 4),
                "anchor_hit@10": round(a10, 4),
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
        "anchor_hit@5": avg(anch5_list),
        "anchor_hit@10": avg(anch10_list),
        "negative_honesty": avg(neg_honest_list),
        "false_alarm_rate": avg(false_alarm_list),
        "nice_to_have_recall@10": avg(nice10_list) if nice10_list else None,
        "answerable_count": len(rec10_list),
        "unanswerable_count": len(neg_honest_list),
    }

    sha, dirty = git_meta()
    return {
        "timestamp": datetime.now(timezone.utc).isoformat(),
        "git_commit": sha,
        "git_dirty": dirty,
        "corpus_sha": golden.get("corpus_sha", ""),
        "golden_version": golden.get("version", ""),
        "capabilities": status.get("capabilities", {}),
        "doc_count": status.get("doc_count", 0),
        "chunk_count": status.get("chunk_count", 0),
        "metrics": metrics,
        "per_question": per_question,
    }


def print_report(report: dict, compare: dict = None):
    m = report["metrics"]
    caps = report["capabilities"]
    print(f"=== Vela Eval Report [{report.get('label', 'run')}] ===")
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
        print(f"  {label:28s}: {val*100:5.1f}%{delta}")

    fmt("must_have_recall@5", "Must-Have Recall@5")
    fmt("must_have_recall@10", "Must-Have Recall@10")
    fmt("top3_hit_rate", "Top-3 Hit Rate")
    fmt("mrr@10", "MRR@10")
    fmt("anchor_hit@5", "Anchor Hit@5")
    fmt("anchor_hit@10", "Anchor Hit@10")
    fmt("negative_honesty", "Negative Honesty (ref)")
    fmt("false_alarm_rate", "False Alarm Rate (ref, lower=better)")
    fmt("nice_to_have_recall@10", "Nice-to-Have Recall@10 (aux)")

    missed = [q for q in report["per_question"] if not q["unanswerable"] and q.get("recall@10", 0) < 1.0]
    print(f"\n--- Missed Must-Have in Top-10 ({len(missed)}/{m['answerable_count']}) ---")
    if not missed:
        print("  (none)")
    for q in missed:
        print(f"  {q['id']} [{q['category']}] recall@10={q['recall@10']*100:.0f}% missed={q['missed_must_have']}")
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
        improved, regressed = [], []
        for q in report["per_question"]:
            pq = prev_by_id.get(q["id"])
            if not pq or q["unanswerable"]:
                continue
            cur_s = (q.get("recall@10", 0), q.get("mrr@10", 0), q.get("anchor_hit@10", 0))
            prv_s = (pq.get("recall@10", 0), pq.get("mrr@10", 0), pq.get("anchor_hit@10", 0))
            if cur_s > prv_s:
                improved.append((q["id"], prv_s, cur_s, q["question"]))
            elif cur_s < prv_s:
                regressed.append((q["id"], prv_s, cur_s, q["question"]))
        print(f"\n--- Diff vs {compare.get('label', 'baseline')} (+{len(improved)} improved, -{len(regressed)} regressed) ---")
        for qid, old, new, text in improved:
            print(f"  UP   {qid}: recall@10 {old[0]*100:.0f}%->{new[0]*100:.0f}%, mrr {old[1]:.2f}->{new[1]:.2f}, anchor@10 {old[2]*100:.0f}%->{new[2]*100:.0f}% | {text[:45]}")
        for qid, old, new, text in regressed:
            print(f"  DOWN {qid}: recall@10 {old[0]*100:.0f}%->{new[0]*100:.0f}%, mrr {old[1]:.2f}->{new[1]:.2f}, anchor@10 {old[2]*100:.0f}%->{new[2]*100:.0f}% | {text[:45]}")


def main():
    ap = argparse.ArgumentParser(description="Run Vela reusable retrieval evaluation.")
    ap.add_argument("--addr", default="http://127.0.0.1:18184", help="Running vela server URL")
    ap.add_argument("--auto-serve", default="", help="Path to vela binary to launch temporarily against --corpus")
    ap.add_argument("--golden", default=str(DEFAULT_GOLDEN), help="Path to frozen golden.json")
    ap.add_argument("--corpus", default=str(DEFAULT_CORPUS), help="Path to corpus root directory")
    ap.add_argument("--label", default="stage1-bm25", help="Label for this evaluation run")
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
            proc = subprocess.Popen(
                [args.auto_serve, "serve", "--root", str(corpus_dir), "--db", tmpdb, "--listen", listen],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            for _ in range(50):
                try:
                    http_json(f"{args.addr.rstrip('/')}/status", timeout=2)
                    break
                except Exception:
                    time.sleep(0.1)
            else:
                sys.exit("timed out waiting for auto-started vela serve")
            http_json(f"{args.addr.rstrip('/')}/sync", method="POST", timeout=120)

        report = evaluate(args.addr, golden, corpus_dir)
        report["label"] = args.label

        compare_data = None
        if args.compare:
            compare_data = json.loads(Path(args.compare).read_text(encoding="utf-8"))

        print_report(report, compare_data)

        if args.save:
            out = Path(args.save)
            out.parent.mkdir(parents=True, exist_ok=True)
            out.write_text(json.dumps(report, ensure_ascii=False, indent=2), encoding="utf-8")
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
