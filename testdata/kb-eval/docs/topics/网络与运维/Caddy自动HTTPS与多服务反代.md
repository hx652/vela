---
created: 2026-06-14
updated: 2026-10-24
summary: 记录用 Caddy 替代 Nginx 处理多服务反代和自动签发 HTTPS 证书的实战配置，包含按子域名与路径分流、WebSocket 透传以及内网自签证书的注意点。
---

# Caddy 自动 HTTPS 与多服务反代

以前在单台 VPS 上跑三四个小服务，每次加新项目都要写一份 Nginx server block、跑 `certbot --nginx`、再盯着 cron 续期日志看有没有失败。换成 Caddy 之后，这套流程基本退化成了“改完 `Caddyfile` 执行 `systemctl reload caddy`”。

和 Nginx 的具体取舍我单独记在了 [Nginx与Caddy日常选型对比](./Nginx与Caddy日常选型对比.md)，这篇只留自己真正在用的配置模板和踩过的几个小坑。

## 多服务路由配置示例

下面是我现在主力机上精简后的 `Caddyfile`，同时托管了知识库服务、一个带 WebSocket 的监控面板，以及仅限内网访问的管理端点：

```caddyfile
{
	email ops@example.com
	# 调试阶段先切 staging，避免把 Let's Encrypt 正式环境的每周限额打满
	# acme_ca https://acme-staging-v02.api.letsencrypt.org/directory
}

(common_headers) {
	header {
		-Server
		X-Content-Type-Options nosniff
		Referrer-Policy strict-origin-when-cross-origin
	}
}

kb.example.com {
	import common_headers
	encode zstd gzip

	# API 和静态资源都交给后端统一处理，避免前端路由刷新 404
	reverse_proxy 127.0.0.1:8081 {
		header_up X-Real-IP {remote_host}
		transport http {
			dial_timeout 5s
			response_header_timeout 30s
		}
	}
}

# 多实例按路径前缀拆分时的写法，handle_path 会自动剥离前缀
hub.example.com {
	import common_headers

	handle_path /work/* {
		reverse_proxy 127.0.0.1:8082
	}

	handle_path /notes/* {
		reverse_proxy 127.0.0.1:8083
	}

	handle {
		respond "not found" 404
	}
}

metrics.example.com {
	# Caddy 原生支持 WebSocket Upgrade，不需要像 Nginx 那样手写 Connection/Upgrade 头
	reverse_proxy 127.0.0.1:3000
}
```

关于按路径还是按子域名路由多个知识库实例，之前在 [Caddy 多库路由草图](../../inbox/2026-10-20-caddy多库路由草图.md) 里画过一版对比。实际用下来，**能用子域名就别用路径前缀**——很多前端应用和 OAuth 回调默认假设自己挂在根路径 `/`，用 `handle_path` 剥前缀之后，后端生成的绝对路径链接经常会串掉。

## 自动签发证书的几个坑

### 80/443 端口与 DNS 校验

Caddy 默认走 HTTP-01 或 TLS-ALPN-01 挑战，前提是公网能直接访问宿主机 80 和 443 端口。如果机器藏在 Cloudflare 代理后面，或者服务只放内网（比如只走 Tailscale），HTTP-01 会直接超时，这时必须换成 DNS-01 挑战，并编译带对应 DNS 插件的 Caddy 二进制（用 `xcaddy build --with github.com/caddy-dns/cloudflare`）。

### 证书存储目录与权限

用 systemd 跑 Caddy 时，证书默认存在 `/var/lib/caddy/.local/share/caddy`。如果你图省事把 `Caddyfile` 里的配置删掉再重新加回来，证书不会重复申请，Caddy 会复用本地缓存；但重装系统或迁移容器时如果忘了持久化这个目录，频繁重启很容易触发 Let's Encrypt 的 rate limit。

### 上游绑定地址

反代的目标尽量写成 `127.0.0.1:PORT` 而不是 `localhost:PORT`。在某些配置了 IPv6 的 Linux 机器上，`localhost` 会优先解析成 `::1`，而后端服务只监听了 `127.0.0.1`，结果就是 Caddy 间歇性报 `502 Bad Gateway`（先连 `::1` 被拒或超时）。这一点和 [Docker网络模式与端口暴露坑](./Docker网络模式与端口暴露坑.md) 里要求容器显式绑 `127.0.0.1` 的思路是一致的。

## 日常运维命令

改完配置先格式化和校验，再热重载，避免语法错把在线服务搞挂：

```bash
caddy fmt --overwrite /etc/caddy/Caddyfile
caddy validate --config /etc/caddy/Caddyfile
sudo systemctl reload caddy
```

`reload` 是零中断的，老连接会自然 drain 完，新请求直接切到新配置。如果是通过 systemd 模板跑的多个后端实例，可以配合 [Systemd模板Unit管理多实例](./Systemd模板Unit管理多实例.md) 一起维护。
