---
created: 2026-08-22
updated: 2026-11-11
summary: 分析 Embedding 模型、推理引擎及量化参数变化导致的向量坐标系漂移问题，并整理基于配置指纹与内容哈希的分块向量复用方案。
---

# Embedding 坐标系漂移与向量复用

做本地知识库索引时，最容易产生的一个错觉是：“向量就是文本的某种通用语义指纹，算出来存进数据库，以后增量更新就行了。”实际上，向量从来不是脱离模型独立存在的客观坐标，它只在**同一套生成环境**定义的坐标系里才有可比性。

## 什么会触发坐标系漂移

把两条文本分别映射成 1024 维浮点数后，我们做的是余弦相似度比较。只要下面任意一个环节变了，新算出来的 query 向量和库里存的旧文档向量就不再对齐：

1. **更换 Embedding 模型或版本**：哪怕维度恰好一样（比如都是 1024 维），两个模型的隐空间旋转角度和语义聚类完全无关，直接算点积跟随机数没区别。
2. **修改量化格式或 pooling 策略**：在 [本地LLM量化Q4与Q8实测](本地LLM量化Q4与Q8实测.md) 里看到，Q4 和 Q8 的向量本身就有明显偏移；另外 `llama-server` 的 `--pooling` 参数（`mean` vs `last` vs `cls`）一旦配错或改动，输出向量直接面目全非。
3. **推理后端与前缀模板变更**：不少检索模型要求 query 加 `Instruct: ... Query:` 前缀而 document 不加；或者从 SentenceTransformers 换到 llama.cpp，因为 tokenizer 对特殊符号、换行符的细微处理差异，也会造成局部漂移。

最危险的不是“彻底崩掉”——彻底崩掉一测就发现；最危险的是**静默退化**，比如升级了模型小版本或改了量化，旧文档还留在库里，新文档用新模型入库，结果新旧文档在检索打分时处于两套略微错位的坐标系里，排序莫名其妙偏心。

## 用配置指纹强制全量重算

为了杜绝“半新半旧”的脏索引，索引库里必须把当前向量空间的身份信息固化下来。我的做法是在本地 SQLite 元数据表（存储选型背景见 [本地存储引擎选型复盘](../后端与数据库/本地存储引擎选型复盘.md)）里记录一个 `embedding_fingerprint`：

```go
type EmbeddingProfile struct {
    ModelName     string `json:"model_name"`
    Quantization  string `json:"quantization"`
    Dimensions    int    `json:"dimensions"`
    Pooling       string `json:"pooling"`
    QueryPrefix   string `json:"query_prefix"`
    DocPrefix     string `json:"doc_prefix"`
}

func (p EmbeddingProfile) Fingerprint() string {
    raw, _ := json.Marshal(p)
    sum := sha256.Sum256(raw)
    return hex.EncodeToString(sum[:8])
}
```

每次执行增量同步前，先校验当前配置的 `Fingerprint()` 与数据库 `meta` 表里记录的是否一致：
- **一致**：走常规增量路径，只处理新增和修改的文件。
- **不一致**：直接拒绝局部写入，提示或自动触发全量重建向量表，把旧坐标系的残留彻底清干净。

## 同一坐标系下的内容哈希复用

强制全量重算解决的是“跨坐标系安全”，而在**同一坐标系内部**，日常编辑笔记时其实有大量重复计算可以省掉。

假设一篇 3000 字的长笔记被切成了 6 个 chunk，今天我只改了第 5 个小节里的两句话，或者仅仅在 frontmatter 里更新了 `updated` 日期。如果按文件粒度重算，剩下 5 个纹丝不动的 chunk 都要白白再过一遍模型。

### Chunk 级 content-hash 复用逻辑

把每个 chunk 真正送进 Embedding 模型的完整输入文本（包含标题面包屑和正文）做一次 `sha256` 得到 `content_hash`，同时把 `(embedding_fingerprint, content_hash)` 作为查表键：

```sql
-- 在向量表保留指纹与内容哈希，方便跨文档或重排 chunk 时直接复用
CREATE TABLE chunk_vectors (
    chunk_id      TEXT PRIMARY KEY,
    doc_path      TEXT NOT NULL,
    content_hash  TEXT NOT NULL,
    emb_profile   TEXT NOT NULL,
    vector        BLOB NOT NULL
);

CREATE INDEX idx_chunk_reuse ON chunk_vectors(emb_profile, content_hash);
```

这样做带来了三个实打实的好处：

1. **改文件局部只算变更块**：未改动的小节直接命中 `content_hash`，直接复用已有向量，同步耗时从几秒降到几十毫秒。
2. **重构目录和重命名文件零重算**：整理知识库时经常把笔记从 `inbox/` 移动到 `topics/`，只要切块逻辑不把文件路径硬拼进正文（只拼 `# 标题` 面包屑），移动文件后向量 100% 复用。
3. **重跑切块实验成本可控**：哪怕调整了某些非内容元数据的存储结构，只要分块文本和 `emb_profile` 没变，就不需要重新烧显卡。

唯一要注意的是垃圾回收：当文档被删除或 chunk 被改写后，旧的 `chunk_id` 要及时清理，避免向量表无限膨胀。把“坐标系隔离”和“块级哈希复用”这两件事分开看清楚后，本地索引维护既不会出现隐蔽漂移，又足够轻快。
