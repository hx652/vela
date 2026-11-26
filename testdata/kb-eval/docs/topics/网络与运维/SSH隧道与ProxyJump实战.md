---
created: 2026-03-22
updated: 2026-08-30
summary: 整理日常排查线上问题最常用的 SSH 本地/远程/动态端口转发命令，以及用 ProxyJump 和 ControlMaster 简化多层跳板机登录的配置。
---

# SSH 隧道与 ProxyJump 实战

即使平时主力靠 [Tailscale内网穿透与DERP中继](./Tailscale内网穿透与DERP中继.md) 互联，进客户内网或者临时连一台没装 Tailscale 的隔离机时，SSH 隧道依然是最趁手的瑞士军刀——只要能连上 22 端口，数据库调试、内网 Web 面板访问、临时代理全都能一条命令搞定。

## 三种端口转发的速记口诀

很多人老是记混 `-L` 和 `-R` 的方向，其实只要记住**基准永远是“你当前敲命令的这台机器（本地）”**：

- **`-L`（Local Forward，本地拉回来）**：在本地开一个端口，访问它等于访问远端内网里的某个目标。最常用来连线上只绑了 `127.0.0.1` 的数据库或监控面板。
- **`-R`（Remote Forward，本地推出去）**：在远端服务器上开一个端口，把流量转回你本地机器。最常用来临时把本地开发机上的 Webhook 回调暴露给公网调试。
- **`-D`（Dynamic Forward，SOCKS5 代理）**：在本地开一个 SOCKS5 代理端口，让浏览器或 curl 借道远端机器访问内网一堆 Web 服务，省得一个个配 `-L`。

```bash
# 本地 15432 -> 通过 prod-web 访问其内网的 10.0.1.5:5432
# -N 不执行远程命令，-f 放后台（调试时建议先不加 -f，方便 Ctrl-C 关掉）
ssh -N -L 127.0.0.1:15432:10.0.1.5:5432 ops@prod-web

# 把本地 3000 端口映射到公网跳板机的 8080（需要远端 sshd_config 开 GatewayPorts yes 才能被外网访问）
ssh -N -R 8080:127.0.0.1:3000 ops@bastion

# 本地起 SOCKS5 代理，配合 curl --socks5-hostname 127.0.0.1:1080 访问内网域名
ssh -N -D 127.0.0.1:1080 ops@bastion
```

一个小细节：用 `curl` 走 `-D` 代理时，如果要让远端机器去解析内网域名，必须用 `--socks5-hostname` 而不是 `--socks5`，后者会在本地做 DNS 解析导致报 `Could not resolve host`。

## ProxyJump 取代老旧的 ProxyCommand

以前经跳板机连内网机器，要在 `~/.ssh/config` 里写一长串 `ProxyCommand ssh -W %h:%p bastion`。OpenSSH 7.3 之后直接用 `ProxyJump`（命令行 `-J`）就行，可读性好太多，而且支持多级串联：

```sshconfig
Host bastion
    HostName 203.0.113.20
    User ops
    IdentityFile ~/.ssh/id_ed25519_work
    # 复用 TCP 连接，后续经此跳板机开新终端或 scp 秒连
    ControlMaster auto
    ControlPath ~/.ssh/cm-%r@%h:%p
    ControlPersist 10m

Host prod-db
    HostName 10.0.2.15
    User dbadmin
    ProxyJump bastion
    IdentityFile ~/.ssh/id_ed25519_work

# 如果有两层跳板，直接逗号分隔
Host isolated-node
    HostName 192.168.50.8
    User root
    ProxyJump bastion,prod-db
```

### 为什么不要用 `ForwardAgent yes` 偷懒

`ProxyJump` 的安全性比早年流行的“先 SSH 到跳板机，再从跳板机 SSH 到目标机 + `ForwardAgent yes`”高一个量级：
- 使用 `ProxyJump` 时，目标机的加密会话是在你**本地**直接建立的，跳板机只负责透传加密字节流，看不到明文，也碰不到你的私钥。
- 使用 `ForwardAgent` 时，跳板机上只要有 root 权限的人，就能借你的 agent socket 冒充你去登录其他机器。

## 断线保活与常见卡顿

隧道放着不动经常被中间 NAT 路由器掐断，导致终端假死。建议在 `~/.ssh/config` 的 `Host *` 里加上心跳：

```sshconfig
Host *
    ServerAliveInterval 30
    ServerAliveCountMax 3
    TCPKeepAlive yes
```

如果是长期挂在后台的端口转发（比如持续把内网监控推到另一台机器），单靠 `ssh` 断了不会自己重连，这时换 `autossh` 或者直接写个 systemd unit 配合 `Restart=always` 来拉起更稳妥。
