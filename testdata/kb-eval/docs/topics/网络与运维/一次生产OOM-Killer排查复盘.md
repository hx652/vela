---
created: 2026-08-17
updated: 2026-10-28
summary: 复盘一次 4GB 内存生产服务器上 Go 服务被 Linux OOM-Killer 突然终止的事故，完整记录从 `dmesg` 日志取证、`oom_score_adj` 分析、内存增长根因定位到 cgroup 限额与代码修复的全过程。
---

# 一次生产 OOM-Killer 排查复盘

8 月中旬凌晨 3 点多，线上的一台 4GB 内存应用服务器突然触发 HTTP 502 告警。虽然 systemd 在几秒内把进程重新拉了起来，服务表面上很快恢复，但应用日志里在崩溃前没有任何 panic 栈或优雅退出记录，像被直接拔了电源一样。这种“无声死亡”在 Linux 上八成就是内核 OOM-Killer 下手了。

这篇笔记把当时的取证过程、根因分析以及后续补上的几层防线完整记下来，以后再遇到类似问题可以直接按这套路查。

## 事故现场与初步取证

### 1. 确认是被 OOM-Killer 杀掉的

先看 systemd 状态和内核日志，立刻就锤实了：

```bash
systemctl status vela@prod.service
# 输出里看到 Main PID: 18422 (code=killed, signal=KILL)
# Status 下面紧跟着一行: OOM killer killed process 18422 (vela)

dmesg -T | grep -iE 'killed process|out of memory|oom_reaper'
```

把 `dmesg -T` 里那段完整的内核转储翻出来看（脱敏并精简了无关进程行）：

```text
[Mon Aug 17 03:14:22 2026] vela invoked oom-killer: gfp_mask=0x140cca(GFP_HIGHUSER_MOVABLE|__GFP_COMP), order=0, oom_score_adj=0
[Mon Aug 17 03:14:22 2026] Mem-Info:
[Mon Aug 17 03:14:22 2026] active_anon:812430 inactive_anon:142108 isolated_anon:0
[Mon Aug 17 03:14:22 2026] active_file:2840 inactive_file:1912 isolated_file:0
[Mon Aug 17 03:14:22 2026] free:19842 free_pcp:312 free_cma:0
[Mon Aug 17 03:14:22 2026] Tasks state (memory values in pages, 4KB/page):
[Mon Aug 17 03:14:22 2026] [  pid  ]   uid  tgid total_vm      rss pgtables_bytes swapents oom_score_adj name
[Mon Aug 17 03:14:22 2026] [    612]     0   612    24512     3120   180224        0          -250 systemd-journal
[Mon Aug 17 03:14:22 2026] [   1104]   110  1104   312400    48210   524288        0          -900 postgres
[Mon Aug 17 03:14:22 2026] [  18422]  1001 18422   964210   821504  6922240        0             0 vela
[Mon Aug 17 03:14:22 2026] oom-kill:constraint=CONSTRAINT_NONE,nodemask=(null),cpuset=/,mems_allowed=0,global_oom,task_memcg=/system.slice/vela@prod.service,task=vela,pid=18422,uid=1001
[Mon Aug 17 03:14:22 2026] Out of memory: Killed process 18422 (vela) total-vm:3856840kB, anon-rss:3286016kB, file-rss:0kB, shmem-rss:0kB, UID:1001 pgtables:6760kB oom_score_adj:0
```

### 2. 读懂这几行关键信息

看 OOM 日志不能只盯着“谁被杀了”，重点要看四个字段：
- **`constraint=CONSTRAINT_NONE` + `global_oom`**：说明不是某个 cgroup 自己撞了 `MemoryMax`，而是**整台机器物理内存耗尽**触发的全局 OOM。当时这台机器没有配 swap，也没给服务设 cgroup 限额，等于让单个业务进程把整机内存吃干抹净。
- **`anon-rss:3286016kB`**：`vela` 进程的匿名内存常驻集（实际占用的物理内存）飙到了 **3.28 GB**，而在 4GB 机器上平时它只占 150MB 左右。
- **`file-rss` 和 `active_file/inactive_file` 极低**：说明内核在杀人之前已经把 Page Cache 几乎全部回收光了，磁盘 IO 必然在崩溃前出现过剧烈抖动（回查监控确实看到 03:13 分起磁盘 read IOPS 暴涨，因为热点文件缓存全被挤出去了）。
- **`oom_score_adj`**：可以看到 `postgres` 的 `oom_score_adj` 是 `-900`（受保护，尽量不杀），而 `vela` 是 `0`，再加上 RSS 最高，自然成了头号靶子。

## 根因定位：为什么凌晨 3 点内存暴涨 20 倍

拉出崩溃前 10 分钟的访问日志和定时任务记录，很快锁定了凌晨 03:10 触发的定时全量重建索引任务，叠加了两个放大器：

### 问题一：无界并发读取大文件

重建索引时，代码用 `filepath.WalkDir` 扫完目录后，为每个文件开了一个 goroutine（虽然挂了 worker pool，但当时图省事把 channel buffer 和并发度都设大了），而且每个 worker 直接 `os.ReadFile` 把整份文档连同内嵌的 base64 图片一股脑读进内存。偏偏前一天有同事往知识库里扔了几个几十 MB 的导出文档和日志文件，十几个大文件同时在内存里展开，再经过正则切分和切片扩容，瞬时分配直接炸开。

### 问题二：Go 运行时默认 `GOGC=100` 与缺乏 `GOMEMLIMIT`

Go 的 GC 默认在堆内存翻倍时才触发下一次回收。假设某一瞬间活跃堆涨到了 1.2GB，下一次触发 GC 的阈值就变成了 2.4GB；在还没达到 2.4GB 之前，即使大量临时切片已经变成垃圾，GC 也不会主动介入。在容器或小内存 VPS 上，如果没设置 `GOMEMLIMIT`，Go 运行时完全不知道自己离 4GB 物理天花板只剩几百 MB，一脚油门就直接撞进内核 OOM。

## 止血与长期改造

这次事故虽然只中断了不到 10 秒，但暴露出资源隔离、运行时配置和代码边界三个层面的缺口，复盘后分三步补齐：

### 1. 代码层：流式读取 + 文件大小上限 + 严格并发控制

- 索引扫描阶段先 `stat` 检查文件大小，超过阈值（如 10MB）的文本直接跳过或只抽样前 N KB，并打告警日志，绝不无条件 `os.ReadFile`。
- 重建索引的 worker 并发数收紧到 `min(runtime.NumCPU(), 2)`，且按批次顺序送入单写者落盘，避免解析速度远大于写入速度导致中间结果全积压在内存队列里。

### 2. 运行时层：给 Go 进程配置 `GOMEMLIMIT`

在 systemd 的环境文件里显式加上 Go 1.19+ 引入的软内存上限 `GOMEMLIMIT`，把它设在 cgroup `MemoryMax` 的 75%～80% 左右（例如限额 512M 时设 `GOMEMLIMIT=384MiB`）。这样当堆内存逼近上限时，Go 运行时会主动提高 GC 频率、更积极地把空闲内存归还给操作系统（`madvise(MADV_DONTNEED)`），而不是坐等内核发 `SIGKILL`。

### 3. 系统层：用 Systemd cgroup 限额隔离爆炸半径

给所有业务实例都补上了 `MemoryHigh` 和 `MemoryMax`（具体写法见 [Systemd模板Unit管理多实例](./Systemd模板Unit管理多实例.md)），同时保留 `OOMScoreAdjust=200`，确保万一业务进程再次泄漏，只会在自己的 cgroup 内被精准干掉重启，**绝不连累同一台机器上的数据库、Caddy 和 SSH 守护进程**。

另外，在宿主机上补开了 2GB 的 swap（并将 `vm.swappiness` 调低到 `10`）。以前总觉得服务器不该开 swap，但实际经验是：少量 swap 不是用来当内存用的，而是给内核一个缓冲垫——在瞬时峰值时能把真正冷门的内存页换出去，给监控告警和人工介入争取几分钟窗口，而不是直接脆断。

## 附：日常巡检 `oom_score` 的小命令

平时怀疑某台机器内存紧张时，可以用下面这条命令按当前 OOM 击杀优先级从高到低排个序，提前看清如果发生 OOM 内核会先杀谁：

```bash
printf "%-8s %-8s %-10s %s\n" "PID" "SCORE" "ADJ" "CMD"
for p in /proc/[0-9]*; do
  pid=${p##*/}
  score=$(cat "$p/oom_score" 2>/dev/null) || continue
  adj=$(cat "$p/oom_score_adj" 2>/dev/null) || continue
  cmd=$(tr '\0' ' ' < "$p/cmdline" 2>/dev/null | cut -c1-60)
  printf "%-8s %-8s %-10s %s\n" "$pid" "$score" "$adj" "${cmd:-$(cat "$p/comm" 2>/dev/null)}"
done | sort -k2 -nr | head -n 15
```
