---
created: 2026-05-28
updated: 2026-09-12
summary: 记录 Linux 环境下排查域名解析异常的标准路径，涵盖 `/etc/resolv.conf`、`systemd-resolved` 缓存、UDP 53 污染识别以及与 Tailscale MagicDNS 冲突的定位方法。
---

# DNS 缓存污染与本地解析排查

线上遇到“浏览器打不开、curl 报 `Could not resolve host`，或者明明改了域名解析却一直连到旧 IP”时，千万别一上来就瞎改 `/etc/hosts`。按“本机解析链 → 本地缓存 → 上游递归 DNS”的顺序查，通常两分钟就能定位到根因。

## 先看清楚请求到底发给了谁

现代 Ubuntu / Debian 上，`/etc/resolv.conf` 往往是个指向 `/run/systemd/resolve/stub-resolv.conf` 的软链接，里面的 `nameserver` 写着 `127.0.0.53`。这说明所有系统级 DNS 查询都先经过了 `systemd-resolved`。

排查第一步永远是用 `resolvectl status` 看每个网卡绑定了什么上游 DNS 和搜索域：

```bash
# 查看各网卡实际的 DNS Server、DNS Domain 与是否接管了默认路由
resolvectl status

# 直接测一条域名经过 systemd-resolved 的解析结果（会显示是从哪张网卡发出去的）
resolvectl query api.example.com

# 清空本地缓存（改完 DNS 记录后急着验证时很有用）
sudo resolvectl flush-caches
```

之前遇到过一个特别隐蔽的坑：开启了 [Tailscale内网穿透与DERP中继](./Tailscale内网穿透与DERP中继.md) 的 MagicDNS 后，`tailscale0` 网卡注入了 `100.100.100.100` 作为全局 DNS，而某次网络切换导致上游超时，结果整台机器连 `github.com` 都解析失败。用 `resolvectl status` 一眼就能看到 `Global` 段的 DNS 被谁占着。

## 区分“本地配置错”还是“上游 DNS 污染”

确认本地指向没问题后，用 `dig` 绕过本地缓存直接问不同的上游，就能立刻判断是不是运营商 UDP 53 劫持/污染：

```bash
# 1. 走系统默认解析器
dig +noall +answer example.com

# 2. 指定公共 DNS，对比 UDP 和 TCP 返回的 IP 是否一致
dig @8.8.8.8 example.com +short
dig @8.8.8.8 example.com +tcp +short

# 3. 追踪从根域名服务器开始的完整递归链路，确认权威 DNS 记录是否已经生效
dig +trace example.com
```

判断经验：
- **UDP 返回一个莫名其妙的国外 IP（或者内网 IP），但 `+tcp` 超时或返回正确 IP**：典型的 UDP 53 抢答污染。解决思路是切到 DoT（DNS over TLS，853 端口）或 DoH（443 端口），别再裸奔发明文 UDP 53。
- **UDP 和 TCP 都返回旧 IP，但 `dig +trace` 里权威服务器已经返回新 IP**：纯粹是中间递归 DNS 的 TTL 缓存还没过期，耐心等原 TTL 耗尽即可。

## 几个容易忽略的边界情况

1. **Alpine 容器里的 musl libc 行为差异**：`musl` 解析器在查询多条 `nameserver` 时是并发发请求、谁先回就信谁，而不是像 glibc 那样按顺序 fallback。如果容器的 `/etc/resolv.conf` 里混了内网 DNS 和公网 `8.8.8.8`，访问内部域名时公网先回了 `NXDOMAIN`，就会出现诡异的偶发解析失败。
2. **`nsswitch.conf` 顺序**：偶尔会遇到 `dig` 正常但 `curl`/`ping` 解析出旧地址的情况。记住 `dig` **不读 `/etc/hosts`**，它直接发 DNS 包；而 `curl` 走 glibc 的 `getaddrinfo`，受 `/etc/nsswitch.conf` 里的 `hosts: files dns` 控制。遇到两边结果不一致，优先 `grep` 一下 `/etc/hosts`。
3. **Go 程序的纯 Go 解析器**：默认情况下 Go 静态编译的程序在 Linux 上优先用纯 Go 实现的 DNS resolver（不走 cgo），偶尔和带 mDNS 或自定义 NSS 插件的宿主机行为不同，排查时可以临时加 `GODEBUG=netdns=cgo+1` 对比日志。
