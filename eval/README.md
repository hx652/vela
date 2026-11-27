# Vela 可复用评测套件（`eval/`）

基于**两段式隔离 Agent 评测法**（出题 Agent 仅看标题+摘要/首段 → 分批通读标注 Agent 产带原文锚点的冻结标尺 `golden.json` → 秒级可复跑打分器 `run_eval.py`），用于跨阶段客观对比 `vela`（及未来的 `qmd` 基线）。

## 文件说明

- `sources.json`：v3 多领域真实语料清单（19 个来源、共 443 篇 Markdown，覆盖美食/饮品、游记/影评/书评、人文历史哲学音乐、中文维基旅游/文化、运动健身、英文非技术及降比例保留的技术文档），分别锁定 GitHub commit SHA 与 MediaWiki `revid`；语料和关联附件只在本地缓存（`eval/corpus/`），不进仓库。
- `fetch_corpus.py`：按 `sources.json` 通过 git blobless 拉取 `.md` 正文及其引用的本地附件（统一归档到 `eval/corpus/attachments/<source>/` 并改写相对链接），以及通过 MediaWiki API 拉取简体维基条目转 Markdown，输出到 `eval/corpus/`（已 `.gitignore`）。
- `build_catalog.py`：提取仅含“标题 + 摘要/标签/首段”的目录（供隔离出题使用）。
- `golden.json`：冻结的黄金标尺（v2：53 题，40 题可回答 + 13 题无答案）。题型有沿用 v1 的旧题、换说法（paraphrase）、跨领域歧义词（cross_domain）、多篇才能答全（multi_doc）、模糊回忆（vague_memory）和无答案（unanswerable）。每个必中文档可有多个原文锚点，命中任意一个即算锚点命中。
- `annotations/v2/`：生成 `golden.json` 的原始材料。`questions.json` 是题目（新题由只看 `catalog.json` 的出题 Agent 给出），`ann_*.json` 是 10 个分批通读全文的标注 Agent 的逐条标注和理由。
- `merge_annotations.py`：把 `annotations/v2/` 合并成 `golden.json`，并逐字核对锚点。合并规则写在脚本开头。
- `run_eval.py`：轻量可复跑打分器，输出 K=5/K=10 的 4 个核心指标、漏召回明细与跨版本升降对比。
- `results/`：历次跑分快照（含 `git_commit`、`corpus_sha`、能力开关与逐题明细）。`stage1-bm25.json` 是 v1 考卷和 v1 语料（192 篇）上的结果，不能和 v2 的结果直接比较。

## 使用方法

```bash
# 1. 拉取锁定版本的真实博客语料（首次执行）
python3 eval/fetch_corpus.py

# 2. 自动启动当前编译好的 bin/vela 跑一轮评测并保存快照
python3 eval/run_eval.py --auto-serve ./bin/vela --label stage1-bm25 --save eval/results/stage1-bm25.json

# 3. 改动代码后重跑，并与历史基线逐题对比
python3 eval/run_eval.py --auto-serve ./bin/vela --label my-experiment --compare eval/results/stage1-bm25.json
```
