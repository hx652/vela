---
created: 2026-05-03
updated: 2026-09-18
summary: 梳理 Tailscale 在复杂 NAT 环境下的打洞机制、DERP 中继兜底与自建策略，以及 MagicDNS 在多端联调时的实际用法与注意事项。
---

# Tailscale 内网穿透与 DERP 中继

家里 NAS、公司开发机和几台云上 VPS 之间互相访问，以前靠给每台机器配 WireGuard 静态公钥和端口转发，机器一换网络环境就得改配置。切到 Tailscale 之后，底层仍然是 WireGuard 加密隧道，但控制面把密钥分发、NAT 穿透和域名解析全接管了。

## NAT 穿透是怎么打通的

两台节点都藏在 NAT 后面时，Tailscale 会先通过控制服务器交换各自的公网映射候选地址（STUN 探测结果），然后同时向对方发送探测包，尝试在双方路由器上“撞”出一条双向映射（UDP hole punching）。

实际环境里能不能直连，主要看两侧 NAT 的类型：

- **锥形 NAT（Full/Restricted/Port-Restricted Cone）**：绝大多数家用宽带光猫和路由器属于这类，两端打洞成功率很高，通常几百毫秒内就能切到 `direct`。
- **对称型 NAT（Symmetric NAT）**：公司防火墙、部分手机 4G/5G 运营商网关属于这类。每次访问不同目标 IP:Port 都会分配新的外部端口，导致双方猜不中对方的端口。如果只有一端是对称型，Tailscale 还能靠“生日悖论”多发探测包碰运气；**两端都是对称型时，基本只能放弃直连**。

排查某台机器是不是走直连，直接看 `tailscale status` 或 `tailscale ping <node>`：

```bash
tailscale ping --c 5 home-nas
# 输出里看到 "via 203.0.113.10:41641" 说明直连成功
# 如果一直停在 "via DERP(hkg)"，就是退化成了中继
```

## DERP 中继兜底与自建取舍

打洞失败或者 UDP 被彻底封锁时，流量会自动降级走 **DERP（Designated Encrypted Relay for Packets）**。DERP 本质上是跑在 HTTPS（443 端口）上的加密包转发服务，因为走 TCP 443，几乎能穿透所有严苛的企业防火墙。

官方在全球部署了不少 DERP 节点，但国内连新加坡或香港节点晚高峰延迟经常飙到 200ms+，还容易丢包。如果经常要在对称 NAT 下传大文件或跑远程桌面，买一台国内低配轻量云（3M-5M 带宽就行，或者按流量计费）自建私有 DERP 节点体验提升非常明显。

几点自建时的实操经验：
1. 必须开启 `--verify-clients`（在同一台机器上同时跑 `tailscaled`），否则任何知道你域名和端口的人都能蹭你的中继流量。
2. 别用 443 端口硬抢已有的 Web 服务，改个高位端口（比如 8443）并在 ACL 的 `derpMap` 里填上 `DERPPort` 即可。
3. 如果只是偶尔连上去敲几条命令，其实完全没必要自建 DERP，直接走 [SSH隧道与ProxyJump实战](./SSH隧道与ProxyJump实战.md) 借一台公网跳板机反而更省心。

## MagicDNS 的便利与副作用

开启 MagicDNS 后，tailnet 里的每台设备都会自动拿到 `<hostname>.<tailnet-name>.ts.net` 的短域名和完整域名，SSH 或浏览器直接敲 `ssh home-nas` 就能连，再也不用背 `100.x.y.z` 的内网 IP。

不过 MagicDNS 在 Linux 宿主机上会接管 `/etc/resolv.conf`（或向 `systemd-resolved` 注入 `100.100.100.100` 作为解析器）。如果你的机器上还跑了自定义的本地 DNS 分流或公司内网域名解析，升级 Tailscale 或开关 `--accept-dns` 时很容易出现域名突然解析失败的情况，具体排查步骤我记在了 [DNS缓存污染与本地解析排查](./DNS缓存污染与本地解析排查.md)。

个人习惯是在服务器上跑 `tailscale up --accept-dns=false`，只保留 100.x 网段路由，不让它碰服务器本身的 DNS 配置；而在笔记本和手机这类客户端上打开 MagicDNS，兼顾方便和稳定。
