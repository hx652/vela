---
created: 2026-10-02
updated: 2026-11-15
summary: 对比 MCP 的 stdio 传输与 Streamable HTTP 传输在冷启动开销、并发共享与连接生命周期管理上的差异，说明本地知识库常驻服务更适合 HTTP 模式。
---

# MCP Streamable HTTP 协议细节

早期接入 MCP（Model Context Protocol）工具时，绝大多数示例都用 `stdio` 模式：宿主客户端（比如 IDE 或 CLI Agent）在启动时直接 `fork/exec` 拉起一个子进程，通过标准输入输出发 JSON-RPC 消息。对于纯无状态小脚本，`stdio` 确实零配置、最省心；但放到带向量索引、数据库连接和本地模型缓存的知识库服务上，`stdio` 的短板很快就藏不住了。

## stdio 模式的三个现实痛点

1. **冷启动与重复初始化**：每开一个新的 Agent 会话或终端窗口，客户端都要重新起一遍 MCP 进程。如果服务端启动时需要打开 SQLite WAL、预热 FTS5 索引甚至校验本地推理服务健康状态，每次会话开场都要卡顿一两秒。
2. **多客户端无法共享状态与锁冲突**：我经常同时开着两个编码 Agent 窗口和一个聊天终端，它们都需要查同一份本地知识库。用 `stdio` 会起三个独立进程，各自维护一份内存缓存不说，一旦有后台增量同步在写库，多进程竞争文件锁和连接池非常容易撞车。
3. **日志与标准输出污染**：`stdio` 模式下 `stdout` 是协议通道，任何第三方依赖不小心往标准输出打了一行 debug 日志，客户端的 JSON-RPC 解析器当场就断连，排查起来极其烦人。

## Streamable HTTP 的核心机制

MCP 规范后来用 **Streamable HTTP** 取代了早期略显笨重的双端点 `HTTP + SSE` 方案。它的设计干净很多，所有交互收拢到单一 HTTP 端点（例如 `POST /mcp`）：

- **常规短请求直接走标准 HTTP 响应**：客户端 `POST` 一个 JSON-RPC 请求（比如 `tools/call` 调 `search`），如果服务端能快速算完，直接返回 `application/json`，不需要强制建立长连接 SSE。
- **需要流式推送时按需升级为 SSE**：当某个调用耗时较长需要发进度通知，或者服务端要主动推事件时，响应头切为 `text/event-stream`，在同一条连接里流式吐出事件。
- **基于 `Mcp-Session-Id` 的有状态会话管理**：服务端在 `initialize` 响应里通过 `Mcp-Session-Id` header 下发会话 ID，后续请求带上该 header 即可复用会话上下文；客户端结束时发一个 `DELETE /mcp` 显式清理。

```http
POST /mcp HTTP/1.1
Host: 127.0.0.1:8765
Content-Type: application/json
Accept: application/json, text/event-stream
Mcp-Session-Id: 7f3c9b12-4a8e-4d21-9c05-1e8b3a2d6f10

{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"search","arguments":{"query":"Reranker 极化"}}}
```

## 本地常驻部署的实践经验

把知识库 MCP 改成常驻的 Streamable HTTP 服务（配合 `systemd --user` 或后台守护进程）后，整体体验稳了一个量级：

- **瞬时响应**：服务常驻内存，SQLite 连接池和热索引一直是温的，客户端连上来第一次 `tools/call` 几乎零额外开销（如果底层模型休眠了，也只需等 [llama-server与llama-swap按需加载](llama-server与llama-swap按需加载.md) 拉起推理进程）。
- **多端复用同一份只读视图**：桌面端、终端 Agent、子 Agent 全部指向 `http://127.0.0.1:8765/mcp`，内存只占一份，日志统一写文件或 `stderr`，再也不会因为一行 `fmt.Println` 把协议通道炸断。
- **安全边界不能松懈**：即使只监听本机，也必须显式绑定 `127.0.0.1` 而非 `0.0.0.0`，并校验 `Origin` 头防止浏览器页面通过 DNS rebinding 或跨站脚本探测本地 MCP 端口。工具本身也应保持严格只读（见 [Prompt注入与只读工具边界](Prompt注入与只读工具边界.md)）。
