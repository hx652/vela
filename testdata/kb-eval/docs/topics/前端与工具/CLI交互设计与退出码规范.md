---
created: 2025-07-03
updated: 2026-03-01
summary: 整理命令行工具在流分离（stdout/stderr）、TTY 感知、信号优雅退出与退出码约定上的实战规范，确保工具既适合人直接看，也能安全放进脚本和管道。
---

# CLI 交互设计与退出码规范

写内部工具或开发辅助 CLI 时，最容易犯的错是把命令行当成“带颜色的日志打印器”：进度条、警告信息、最终结果全往 `stdout` 里倒。人肉眼看好像没问题，但只要有人把它放进 `Makefile`、CI 脚本或者管道 `mycli list --json | jq .`，脚本立刻就会因为混入了一条 `INFO: loading config...` 而解析崩溃。

## `stdout` 与 `stderr` 的职责边界

铁律只有一条：**`stdout` 只放给下游程序消费的数据，一切给“人”看的东西全部走 `stderr`。**

- **`stdout`**：结构化结果（JSON / TSV / 纯路径列表）、明确请求导出的文件内容。
- **`stderr`**：错误信息、警告、调试日志、进度条、spinner、交互式提示（`Confirm? [y/N]`）。

### TTY 检测与降级

好的 CLI 会检查输出目标是不是交互式终端（`isatty(stdout)` / `isatty(stderr)`）：
- 当 `stdout` 被重定向到文件或管道时，自动关闭 ANSI 颜色转义码、禁用表格对齐里的装饰边框，避免把 `\x1b[32m` 写进日志文件。
- 同时尊重行业约定环境变量：`NO_COLOR` 只要非空就强制禁色；`FORCE_COLOR=1` 则允许在 CI 日志里保留色彩（因为 CI runner 通常不是 TTY，但网页端支持渲染 ANSI 颜色）。

```go
// Go 里区分数据输出与诊断输出的最简约定
enc := json.NewEncoder(os.Stdout)
if err := enc.Encode(result); err != nil {
    fmt.Fprintf(os.Stderr, "error: encode json: %v\n", err)
    os.Exit(1)
}
```

## Ctrl-C 与优雅取消

很多 CLI 没处理信号，用户按 `Ctrl-C` 直接被操作系统杀掉，留下一堆没删的临时文件、没释放的锁文件，或者远端还在跑的孤儿请求。

标准做法是把 `SIGINT` 和 `SIGTERM` 接到根 `context.Context` 上，但一定要区分**第一次**和**第二次** `Ctrl-C`：
1. 第一次按下 `Ctrl-C`：取消 context，向 `stderr` 打印一句 `Shutting down... (press Ctrl-C again to force)`，给清理逻辑（关闭句柄、刷盘、删锁）一个合理超时窗口。
2. 第二次按下 `Ctrl-C`：恢复默认信号处理并立刻强制退出，绝不能让用户陷入“按十次 Ctrl-C 都退不出去、只能开另一个终端 `kill -9`”的绝望境地。

```go
ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
defer stop()

go func() {
    <-ctx.Done()
    // 第一次信号到达后立刻 stop()，这样第二次 Ctrl-C 会走 OS 默认终止行为
    stop()
    fmt.Fprintln(os.Stderr, "\ninterrupted, cleaning up... (press Ctrl-C again to force)")
}()
```

## 退出码（Exit Code）规范

脚本编排器（如 [Makefile 与 Justfile 对比](Makefile与Justfile对比.md) 里的任务链）几乎完全依赖退出码判断上一步成败。不要所有错误都一股脑 `os.Exit(1)`，至少区分清楚这几个核心码：

| 退出码 | 含义 | 使用场景 |
| --- | --- | --- |
| `0` | 成功 | 正常完成（注意：像 `grep` 没匹配到返回 `1` 是特例，普通查询工具空结果一般应返回 `0`） |
| `1` | 通用运行期错误 | 网络超时、文件读写失败、业务校验未通过 |
| `2` | 用法 / 参数错误 | 缺少必填 flag、未知子命令、配置文件语法错（照搬 POSIX / Go `flag` 习惯） |
| `130` | 被 `SIGINT` 中断 | `128 + 2`，让父脚本知道是用户主动取消而不是程序崩溃 |
| `143` | 被 `SIGTERM` 终止 | `128 + 15`，容器或调度器优雅停机时常见 |

把退出码和 `stderr` 分清之后，哪怕只是包装一连串 Git 操作（比如 [Git Worktree 与 Rebase 日常流](Git-Worktree与Rebase日常流.md) 里的辅助脚本），组合起来也会非常可靠。
