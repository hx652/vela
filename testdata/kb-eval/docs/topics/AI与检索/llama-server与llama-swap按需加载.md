---
created: 2026-09-03
updated: 2026-11-05
summary: 对比 vLLM 与 llama-server 搭配 llama-swap 在本地偶发查询场景下的显存策略与冷启动耗时，说明按需加载更适合个人知识库检索。
---

# llama-server 与 llama-swap 按需加载

个人开发机和生产推理集群最大的区别不是算力，而是**流量形态**。生产环境追求高并发吞吐和 continuous batching；本地知识库一天可能只被查二三十次，每次间隔几十分钟，中间机器还要跑 IDE、编译、浏览器甚至偶尔打一把游戏。在这种稀疏请求下，把 vLLM 常驻在显存里是非常别扭的架构。

## vLLM 在本地偶发场景的水土不服

最开始图省事，直接拿 vLLM 起过 Embedding 和 Reranker 服务，很快遇到三个实际痛点：

- **显存预占太激进**：vLLM 默认会把 `gpu_memory_utilization` 拉到 0.9，哪怕你手动压到 0.25，两个独立实例（Embedding + Reranker）加起来也白白锁死 4~6 GB 显存，且空闲时不会释放给桌面和其他进程。
- **冷启动太慢**：如果不常驻而是按需拉起，Python 运行时加载、`torch` 初始化加上权重读取和 CUDA graph 捕获，动辄 15~25 秒，Agent 调一次检索直接超时。
- **多模型切换笨重**：本地除了检索，偶尔还会跑个 7B/14B 模型做离线整理，vLLM 并不擅长单卡上多个模型毫秒/秒级互相让位。

## llama-server + llama-swap 的组合拳

后来切回 C++ 生态的 `llama-server`，前面套一层轻量反向代理 `llama-swap`，体验立刻顺畅很多。

`llama-swap` 的核心机制其实很朴素：它监听一个统一的 OpenAI 兼容端口，根据请求体里的 `model` 字段决定把请求转给哪个下游 `llama-server` 进程；如果对应模型没启动，就先停掉同组里互斥的旧模型，再拉起目标进程并等 `/health` 就绪；超过设定的 `ttl` 没流量就自动杀掉子进程释放显存。

```yaml
# llama-swap 精简配置示例
healthCheckTimeout: 30
models:
  qwen3-emb:
    cmd: >-
      llama-server -m /models/Qwen3-Embedding-0.6B-Q8_0.gguf
      --port ${PORT} --embeddings --pooling last -c 8192 -ngl 99
    ttl: 300
  qwen3-rerank:
    cmd: >-
      llama-server -m /models/Qwen3-Reranker-0.6B-Q8_0.gguf
      --port ${PORT} --reranking -c 8192 -ngl 99
    ttl: 300
groups:
  retrieval:
    swap: false          # 检索链路里 emb 和 rerank 允许短暂共存
    members: ["qwen3-emb", "qwen3-rerank"]
```

### 实测冷启动耗时

在 NVMe SSD + 页面缓存温热的情况下，配合 `Q8_0` 权重（参见 [本地LLM量化Q4与Q8实测](本地LLM量化Q4与Q8实测.md)）：

- `Qwen3-Embedding-0.6B-Q8_0` 从拉起到 `/health` 返回 200：**约 1.1 秒**。
- `Qwen3-Reranker-0.6B-Q8_0` 从拉起到就绪：**约 1.3 秒**。
- 如果操作系统刚开机、文件不在 page cache 里，首次加载大约 2.4 秒，之后都在 1.5 秒以内。

这个延迟放在 Agent 一次完整思考循环（通常 5~15 秒）里几乎无感，换来的却是平时空闲 5 分钟后显存归零。

## 踩过的两个小坑

1. **Embedding 和 Reranker 别放进互斥 swap 组**：一次标准混合检索是“先算 query embedding，再把召回的 Top-30 送进 reranker”。如果两个模型互相踢掉对方，每次查询都会触发两次冷启动，平白多出 2.5 秒。0.6B 两个 Q8 模型并存才占 2.2GB，设成 `swap: false` 一起保活 5 分钟，和大对话模型互斥就行。
2. **注意客户端的超时配置**：上游 MCP 服务（见 [MCP-Streamable-HTTP协议细节](MCP-Streamable-HTTP协议细节.md)）调用本地推理接口时，连接超时和首字节超时不能设得太紧（比如 2 秒），要给冷启动留出至少 10 秒余量，否则第一次提问必报错，第二次重试又好了，这种偶发故障最容易误导排查方向。
