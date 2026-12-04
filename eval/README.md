# Vela 可复用评测套件（`eval/`）

基于**两段式隔离 Agent 评测法**（出题 Agent 仅看标题+摘要/首段 → 分批通读标注 Agent 产带原文锚点或 aspect 行区间的冻结标尺 → 秒级可复跑黑盒打分器 `run_eval.py`），用于跨版本客观对比 `vela` 检索质量。

## 文件说明

- `sources.json`：v3 多领域真实语料清单（19 个来源、共 443 篇 Markdown，覆盖美食/饮品、游记/影评/书评、人文历史哲学音乐、中文维基旅游/文化、运动健身、英文非技术及降比例保留的技术文档），分别锁定 GitHub commit SHA 与 MediaWiki `revid`；语料和关联附件只在本地缓存（`eval/corpus/`），不进仓库。
- `fetch_corpus.py`：按 `sources.json` 拉取 `.md` 正文及其引用的本地附件，以及通过 MediaWiki API 拉取简体维基条目转 Markdown，输出到 `eval/corpus/`（已 `.gitignore`）。
- `build_catalog.py`：提取仅含“标题 + 摘要/标签/首段”的目录（供隔离出题使用）。
- `golden_v3.json`：当前默认冻结标尺（v3：75 题，58 题可回答 + 17 题无答案，按 aspect 分组行区间 spans，统计 Recall@5/10、MRR@10、Span Hit@5/10、Long/Short-Doc Span Hit@5、Aspect Coverage@5/10、Negative Honesty 与 False Alarm Rate）。
- `golden.json`：v2 冻结标尺（53 题，单行原文锚点）。
- `annotations/` 与 `merge_annotations.py`：原始标注与合并核对脚本。
- `run_eval.py`：黑盒打分器，直接调用 HTTP `/status` 与 `/search`（兼容 v2 多库端口 `/kbs/<kb>` 前缀），支持 `--compare` 逐题升降对比。
- `results/`：历次跑分基线快照（含 `v3-bm25-polished-golden-v3.json` 与 `v3-hybrid-rerank-polished-golden-v3.json`）。

## v2 多知识库港口评测方法

1. 拉取锁定版本的语料（首次执行）：
   ```bash
   python3 eval/fetch_corpus.py
   ```
2. 启动 v2 `vela serve`（在临时 `kbs.yaml` 中将 `eval/corpus` 挂载为名为 `eval` 的知识库）并完成一次同步：
   ```bash
   ./bin/vela --addr http://127.0.0.1:18281 sync eval
   ```
3. 直接用 `--addr http://127.0.0.1:18281/kbs/eval` 跑黑盒评测并与基线对比：
   ```bash
   python3 eval/run_eval.py \
     --addr http://127.0.0.1:18281/kbs/eval \
     --golden eval/golden_v3.json \
     --corpus eval/corpus \
     --label v2-hybrid-rerank \
     --compare eval/results/v3-hybrid-rerank-polished-golden-v3.json
   ```
