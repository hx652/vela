---
created: 2026-07-11
updated: 2026-10-22
summary: 记录用 systemd 模板 Unit（`service@.service`）在同一台机器上管理多个同构服务实例的写法，包含环境文件隔离、资源限额与单写者进程的安全启停。
---

# Systemd 模板 Unit 管理多实例

一台 VPS 上要同时跑多个隔离的知识库实例（比如个人笔记库 `personal` 和工作文档库 `work`），如果为每个实例复制一份 `.service` 文件，改个启动参数或内存限额就得改 N 遍。Systemd 的模板 Unit（带 `@` 后缀）正好用来解决这种“同一套二进制，多套配置与数据目录”的场景。

## `vela@.service` 模板示例

假设每个实例的数据目录放在 `/var/lib/vela/%i`，配置文件放在 `/etc/vela/%i.env`，模板文件 `/etc/systemd/system/vela@.service` 可以写成这样：

```ini
[Unit]
Description=Vela Knowledge Base Instance (%i)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=vela
Group=vela

# %i 会自动替换成 @ 后面的实例名，例如 vela@work.service 中 %i=work
EnvironmentFile=/etc/vela/%i.env
WorkingDirectory=/var/lib/vela/%i
ExecStart=/usr/local/bin/vela serve --config /etc/vela/%i.yaml

# 优雅停机：发 SIGTERM 后最多等 15 秒，确保 SQLite WAL checkpoint 和写队列落盘
KillSignal=SIGTERM
TimeoutStopSec=15

# 异常崩溃时自动拉起，但限制重启频率避免死循环打满 CPU
Restart=on-failure
RestartSec=3s
StartLimitIntervalSec=60
StartLimitBurst=5

# 基础安全加固与资源兜底
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ReadWritePaths=/var/lib/vela/%i
MemoryMax=512M
MemoryHigh=384M

[Install]
WantedBy=multi-user.target
```

对应的 `/etc/vela/work.env` 只需要放这个实例独有的变量：

```bash
VELA_LISTEN_ADDR=127.0.0.1:8082
VELA_LOG_LEVEL=info
```

## 为什么这套配置适合单写者服务

对于像 SQLite 这种强调单进程写入的服务（设计思路见 [单写者架构笔记](../后端与数据库/单写者架构笔记.md)），用 systemd 模板管理有两个明显好处：

1. **进程边界清晰**：每个实例有独立的 `WorkingDirectory` 和 `ReadWritePaths=/var/lib/vela/%i`，就算配置文件手滑写错了路径，systemd 的沙箱也会直接拦住跨库写入，避免两个实例同时去写同一个 `.db` 文件。
2. **停机信号可控**：`TimeoutStopSec=15` 配合进程内的 graceful shutdown，重启升级时能保证正在跑的索引任务或 WAL 刷盘正常结束，不会直接被 `SIGKILL` 拦腰斩断。

关于内存限额，顺便提一句：`MemoryHigh` 是软限制（触发内核回收压力和节流），`MemoryMax` 才是硬上限（超了直接触发 cgroup OOM）。之前排查过一次没设好限额把整机拖垮的事故，完整复盘在 [一次生产OOM-Killer排查复盘](./一次生产OOM-Killer排查复盘.md)。

## 常用批量管理命令

模板文件放到位后，启用和查看实例都非常直观：

```bash
sudo systemctl daemon-reload

# 启用并启动两个实例
sudo systemctl enable --now vela@personal.service vela@work.service

# 用通配符批量查看状态或批量重启
systemctl status 'vela@*.service'
sudo systemctl reload-or-restart 'vela@*.service'

# 按实例过滤 journald 日志
journalctl -u vela@work.service -n 100 -f
```

### 容易忽略的细节

- **`%i` vs `%I`**：如果实例名里包含特殊字符（比如连字符 `-` 或路径斜杠），`%i` 是转义后的字符串，`%I` 才是反转义后的原始值。一般给实例起名只用小写字母和下划线，能省去很多麻烦。
- **反代联动**：多实例各自监听 `127.0.0.1:808x` 后，统一由上层 Caddy 按子域名分发流量，配置模板见 [Caddy自动HTTPS与多服务反代](./Caddy自动HTTPS与多服务反代.md)。
