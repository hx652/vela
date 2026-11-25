---
created: 2025-06-11
updated: 2026-02-04
summary: 对比 SSE 与 WebSocket 在流式输出、双向交互、反向代理穿透与断线重连上的工程差异，整理生产环境 Nginx 缓冲与 HTTP/1.1 连接数限制的避坑清单。
---

# SSE 与 WebSocket 选型笔记

做实时推送、任务日志流或者 LLM 流式对话时，第一反应常常是“上 WebSocket”。但真到部署运维阶段，WebSocket 带来的连接状态管理、网关超时、鉴权改造往往比业务逻辑还麻烦。如果交互本质是“客户端偶尔发请求 + 服务端持续推事件”，SSE（Server-Sent Events）绝大多数时候都是更省心的选择。

## 单向流式 vs 全双工双向

| 维度 | SSE (`text/event-stream`) | WebSocket (`ws://` / `wss://`) |
| --- | --- | --- |
| 通信方向 | 纯服务端向客户端单向推送 | 全双工双向通信 |
| 协议层 | 标准 HTTP/1.1 或 HTTP/2 | 独立协议（需 HTTP Upgrade 握手） |
| 数据格式 | UTF-8 文本（二进制需 Base64） | 文本或原生二进制帧 |
| 自动重连 | 浏览器 `EventSource` 内置重连与 `Last-Event-ID` | 需业务层手写心跳、退避重连与状态补齐 |
| 典型场景 | AI 流式输出、CI 日志、通知中心、行情推送 | 协同编辑、实时语音/游戏、高频双向控制 |

一个很实用的判断标准：**客户端发给服务端的消息频率高不高？** 如果客户端只是发起一次查询、点一下取消按钮，用普通 HTTP POST 配合 SSE 推送完全够用，还能直接复用现有的 Cookie/JWT 鉴权中间件、限流和日志审计体系。反过来，如果是协同文档每秒同步几十次光标和增量操作，或者需要传二进制帧，就别硬凑 SSE 了，直接上 WebSocket。

## 代理友好性与生产环境暗坑

SSE 最大的工程红利是它就是个长连接 HTTP 响应，绝大多数企业防火墙、CDN、API Gateway 都能直接放行，不需要专门配置 `Upgrade` 和 `Connection: upgrade` 头。

但 SSE 在反向代理下有三个经典踩坑点：

1. **Nginx 默认开启响应缓冲（Proxy Buffering）**：Nginx 会把上游吐出来的 event 攒满一个 buffer 再发给浏览器，表现出来就是前端卡住十几秒，然后突然一次性吐出一大段文字。解决方法是在服务端响应头加上 `X-Accel-Buffering: no`，或者在 Nginx 对应 location 关闭 `proxy_buffering off;` 并设置 `proxy_read_timeout`。
2. **gzip 压缩也会攒包**：开启 gzip 后压缩器会等够一定字节才 flush，SSE 响应应该显式关闭压缩或确保服务端每次写完事件都调用 `Flush()`。
3. **HTTP/1.1 的同域名 6 连接上限**：浏览器对同一域名在 HTTP/1.1 下最多开 6 个并发连接。如果用户开了 6 个标签页，每个都挂着一条 SSE，第 7 个标签页甚至连普通 API 请求都会被彻底卡死。**生产环境跑 SSE 必须上 HTTP/2**（多路复用共享单条 TCP 连接），否则只能退而求其次用 `BroadcastChannel` / `SharedWorker` 在多标签页间共享一条连接。

## 断线重连与 `fetch` 替代原生 `EventSource`

原生 `EventSource` 的优点是自带断线重连，重连时会自动在请求头带上 `Last-Event-ID`，服务端只要把事件 ID 做好（比如单调递增序号或 Redis Stream ID），就能无痛实现断点续传。

但原生 `EventSource` 有两个硬伤：**只支持 GET 请求**，且**不能自定义 HTTP Header**（放不了 `Authorization: Bearer ...`）。因此现在做 AI 对话或带复杂 body 的流式接口，主流做法都是用 `fetch` 配合 `ReadableStream` 手动按 `\n\n` 解析 `data:` 帧（或直接用 `@microsoft/fetch-event-source`）。

自己接管 `fetch` 流时，别忘了补齐原生 `EventSource` 帮我们干掉的脏活：
- 用 `AbortController` 绑定组件卸载或用户点击“停止生成”，避免幽灵连接一直占着服务端 goroutine。
- 服务端定期发一条注释心跳（`: keepalive\n\n`），防止中间代理在 60 秒空闲后静默掐断 TCP 连接。
- 指数退避重连时加一点随机抖动（jitter），避免服务端重启瞬间所有客户端同时打过来形成惊群。

顺带一提，前端开发服务器的热更新通道（HMR）本身就是 WebSocket / SSE 的典型应用，具体如何串联文件监听与客户端补丁见 [本地开发热重载底层原理](本地开发热重载底层原理.md)。
