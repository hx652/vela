---
created: 2026-06-29
updated: 2026-10-15
summary: 基于实际运维体验对比 Nginx 与 Caddy 在证书管理、配置心智负担、高并发调优与生态扩展上的差异，明确个人项目与生产环境的选型边界。
---

# Nginx 与 Caddy 日常选型对比

以前不管大项目小项目，装完 Linux 第一件事就是 `apt install nginx`。这几年在个人服务器和中小规模服务上陆续换成 Caddy 后，发现两者并不是“谁替代谁”的关系，而是把精力花在不同维度上的两种工具。具体的 Caddy 实战配置我放在了 [Caddy自动HTTPS与多服务反代](./Caddy自动HTTPS与多服务反代.md)，这里只记选型时的核心判断依据。

## 日常最直观的差异

| 维度 | Nginx | Caddy |
| :--- | :--- | :--- |
| HTTPS 证书 | 依赖外部 `certbot` / `acme.sh` + 定时任务续期 | 内置 ACME 客户端，自动申请、续期、OCSP Stapling 一条龙 |
| 配置心智负担 | 语法细节多（`location` 匹配优先级、`proxy_pass` 末尾斜杠陷阱、`add_header` 继承覆盖） | `Caddyfile` 接近自然语义，默认开启 HTTP/2、HTTP/3 与安全跳转 |
| 动态变更 | 改文件 + `nginx -t && nginx -s reload` | 支持文件 reload，也提供原生 REST Admin API 动态改路由 |
| 极限性能与内存 | C 编写，静态内存占用极低（几 MB），大流量长连接调优资料极丰富 | Go 编写，常驻内存略高（通常 20-40MB），高并发场景同样够用但微调旋钮更少 |
| 生态与模块 | OpenResty / Lua 脚本生态成熟，企业级 WAF、限流、灰度插件极多 | 通过 `xcaddy` 编译 Go 插件很方便，但复杂七层网关生态不如 Nginx |

## Nginx 里最容易踩的配置陷阱

回头看自己这些年修过的 Nginx bug，八成不是性能问题，而是配置语义的反直觉：

1. **`add_header` 的覆盖陷阱**：在 `server` 块里写了一堆安全响应头，只要某个 `location` 块里为了加 `Cache-Control` 单独写了一句 `add_header`，上级 `server` 块里的所有 `add_header` 都会瞬间全部失效。
2. **`proxy_pass` 末尾有没有斜杠**：`proxy_pass http://127.0.0.1:8080;` 和 `proxy_pass http://127.0.0.1:8080/;` 对路径拼接的行为完全不同，每次写路径重写都得查一遍文档或现场 `curl -v` 试。
3. **WebSocket 透传**：每次都要背那三行 `proxy_http_version 1.1`、`Upgrade` 和 `Connection "upgrade"`，漏写一行长连接就悄悄断掉。

Caddy 把这些“95% 场景下的合理默认值”直接内置了，对一个人维护七八个小服务的场景来说，省下来的不是几分钟配置时间，而是半年后回头看配置文件时不用重新猜自己当初为什么这么写。

## 我的实际选型边界

现在我的划分很简单：

- **默认选 Caddy**：个人站点、内部工具、自建知识库、需要给一堆子域名快速套 HTTPS 的中小项目。甚至在开发机上临时起一个带本地 TLS 的反代，一条 `caddy reverse-proxy --from :8443 --to :8080` 就能跑起来。
- **坚持用 Nginx / OpenResty**：
  - 公司现网已经有一整套围绕 Nginx 日志格式、Prometheus exporter、WAF 和 Lua 鉴权搭建的基建，没必要为了省个证书配置引入第二套技术栈；
  - 内存极端受限的机器（比如 256MB 内存的小鸡）或需要精细控制 `sendfile`、内核缓冲、大文件静态分发与限速的场景；
  - 团队里所有人都会排查 Nginx，但没人熟悉 Caddy 的 JSON 配置与模块机制时，**团队可维护性永远优先于个人顺手程度**。
