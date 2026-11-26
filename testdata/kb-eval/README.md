# Vela 可复用评测知识库（`testdata/kb-eval`）

这是一个用于验证和对比 `vela` 检索效果的 **60 篇中文技术/个人风格合成知识库**（放在 `testdata/` 下，Go 测试会自动忽略该目录，不会干扰 `go test ./...`）。

## 目录结构

- `docs/`：知识库正文根目录（启动 `vela serve --root` 时指向这里），共 60 篇 Markdown 笔记：
  - `topics/后端与数据库/`（10 篇，含 1 篇多章节长文 + 1 篇被后续推翻的旧方案）
  - `topics/网络与运维/`（10 篇，含 1 篇长文排查复盘）
  - `topics/AI与检索/`（10 篇，含 1 篇长文对比）
  - `topics/前端与工具/`（10 篇，含 1 篇长文工作流）
  - `topics/工程与思考/`（10 篇，含 1 篇长文架构笔记）
  - `inbox/`（10 篇带日期前缀的零散草稿、口语化线索、跨目录链接和 1 条刻意保留的悬空链）
- `queries.json`：16 道可复用测试题，覆盖 5 类场景：
  1. **精准术语/报错定位**（BM25 强项）
  2. **长文多章节定位与去重**
  3. **新旧演进与文内链接追踪**
  4. **口语化语义鸿沟**（留作第一阶段纯 BM25 与第二阶段 Embedding + Rerank 的对比基线）
  5. **库内无答案负样本**（测试 `low_confidence` 低置信度提示）

## 快速上手试跑

```bash
# 1. 启动常驻服务（索引写到临时文件）
./bin/vela serve --root testdata/kb-eval/docs --db /tmp/vela-eval.db --listen 127.0.0.1:8182

# 2. 另开终端同步并试用
./bin/vela sync
./bin/vela status
./bin/vela list --path topics/AI与检索
./bin/vela search --limit 5 --keyword SQLITE_BUSY "SQLite WAL 锁超时怎么解决"
./bin/vela search --limit 5 "Go 程序跑久了内存慢慢涨最后卡死没反应是什么毛病？"
./bin/vela search --limit 5 "意式浓缩咖啡萃取通道效应怎么调"
```
