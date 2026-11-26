---
created: 2026-04-06
updated: 2026-09-25
summary: 整理 Linux 新一代防火墙 nftables 的核心结构（table/chain/hook）、单机基础配置模板、安全热加载技巧以及与 Docker iptables 规则共存时的注意事项。
---

# Linux 防火墙 nftables 速记

Debian 10+ 和 Ubuntu 22.04+ 底层早就把 `iptables` 切成了 `iptables-nft` 兼容层。以前懒得学新语法一直凑合用 UFW，但真碰到多网卡、IPv4/IPv6 双栈统一规则、或者要搞清楚为什么容器端口没被拦住（见 [Docker网络模式与端口暴露坑](./Docker网络模式与端口暴露坑.md)）时，直接看 `nftables` 反而比隔着一层封装清晰得多。

## 核心概念：比 iptables 干净在哪里

`nftables` 去掉了 `iptables` 里预置死板的 `filter`/`nat`/`mangle` 表结构，所有表和链都是按需创建的，而且引入了 **`inet` 族**——写一条规则就能同时管 IPv4 和 IPv6，再也不用 `iptables` 和 `ip6tables` 各维护一套。

三个基本层级：
- **Table（表）**：指定地址族（最常用 `inet`），只是命名空间容器。
- **Chain（链）**：挂载到 Netfilter 的某个 `hook`（如 `input`、`forward`、`output`）并指定 `priority`（数字越小越先执行）。
- **Rule（规则）**：匹配条件 + 动作（`accept` / `drop` / `reject`），支持内联集合（set）比如 `{ 22, 80, 443 }`，不用像 `iptables` 那样写三行。

## 一份够用的单机 `/etc/nftables.conf` 模板

下面这份配置适合跑普通 Web 服务的公网 VPS（默认拒绝入站，放行本机回环、已建立连接、ICMP 和指定端口）：

```nftables
#!/usr/sbin/nft -f

# 注意：如果机器上同时跑了 Docker，千万不要在顶部写 flush ruleset！
# flush ruleset 会把 Docker 写入的 nat/filter 规则一锅端掉。
# 正确做法是只刷新自己维护的那张表：
table inet my_host
delete table inet my_host

table inet my_host {
	chain input {
		type filter hook input priority 0; policy drop;

		# 放行回环与已建立/关联的连接
		iif "lo" accept
		ct state established,related accept
		ct state invalid drop

		# 放行基本 ICMP / ICMPv6（别全禁，否则 Path MTU Discovery 和 IPv6 邻居发现会坏）
		ip protocol icmp icmp type { echo-request, destination-unreachable, time-exceeded } accept
		ip6 nexthdr icmpv6 accept

		# 放行 SSH、HTTP、HTTPS
		tcp dport { 22, 80, 443 } accept

		# 如果机器装了 Tailscale，直接放行 tailscale0 网卡上的内网管理流量
		iifname "tailscale0" accept

		# 其余流量记录限频日志后丢弃，方便排查误杀
		limit rate 5/minute log prefix "nft-drop: " flags all
	}

	chain forward {
		type filter hook forward priority 0; policy accept;
	}

	chain output {
		type filter hook output priority 0; policy accept;
	}
}
```

## 远程改防火墙的保命技巧

给公网 VPS 改防火墙规则，最怕手滑把 22 端口封死，把自己锁在外面。每次应用新规则前务必按这两步走：

```bash
# 1. 先做语法检查（-c 只校验不生效）
sudo nft -c -f /etc/nftables.conf

# 2. 留一条 60 秒后自动清空自建表的“保险丝”，确认新 SSH 能连上再取消定时任务
sudo systemd-run --on-active=60s /usr/sbin/nft delete table inet my_host
sudo nft -f /etc/nftables.conf
```

如果新开的 SSH 窗口能正常登录，说明规则没问题，立刻执行 `systemctl stop` 停掉刚才那个一次性 timer；如果真把自己锁死了，等 60 秒就能自动恢复。

## 常用排查命令

```bash
# 查看当前内核里生效的全部规则（包括 Docker 通过 iptables-nft 写入的规则）
sudo nft list ruleset

# 只看自己维护的表，并带上 handle 编号（方便单条删除）
sudo nft -a list table inet my_host

# 临时封禁某个恶意扫描 IP（直接追加到链头部）
sudo nft insert rule inet my_host input ip saddr 198.51.100.42 drop
```
