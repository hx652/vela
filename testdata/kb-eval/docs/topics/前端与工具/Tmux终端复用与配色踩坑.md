---
created: 2025-09-02
updated: 2026-01-25
summary: 记录在 SSH 远程开发与本地多窗口场景下配置 Tmux 24 位真彩色、下波浪线（undercurl）与 OSC 52 剪贴板同步时踩过的坑及最小可用配置。
---

# Tmux 终端复用与配色踩坑

远程 SSH 写代码或本地同时维护多个分支工作区（见 [Git Worktree 与 Rebase 日常流](Git-Worktree与Rebase日常流.md)）时，Tmux 几乎是刚需：断网重连现场还在，切窗口零延迟。但刚装好 Tmux 打开 Neovim 或现代 CLI 工具时，十有八九会遇到主题发灰、颜色错乱、LSP 报错的红色波浪线变成丑陋的纯色块，或者复制不到系统剪贴板。

## `TERM` 与 24 位真彩色（Truecolor）

配色出问题，90% 是外层终端、Tmux 内部 `$TERM` 和应用程序三者之间的 terminfo 没对齐。

不要在 `.bashrc` / `.zshrc` 里硬编码 `export TERM=xterm-256color`，这会直接把 Tmux 内部的终端能力探测搞乱。正确做法是在 `~/.tmux.conf` 里设置默认终端类型为 `tmux-256color`，并告诉 Tmux 外层终端支持 RGB 真彩色：

```tmux
# 1. Tmux 内部统一声明为 tmux-256color（比 screen-256color 支持斜体和更多现代特性）
set -g default-terminal "tmux-256color"

# 2. 告诉 Tmux 外层终端支持 24-bit Truecolor（Tmux 3.2+ 推荐用 terminal-features）
set -as terminal-features ",xterm-256color:RGB,alacritty:RGB,xterm-ghostty:RGB"

# 3. 启用 undercurl（彩色波浪下划线，Neovim 诊断提示必备）
set -as terminal-overrides ',*:Smulx=\E[4::%p1%dm'
set -as terminal-overrides ',*:Setulc=\E[58::2::%p1%{65536}%/%d::%p1%{256}%/%{255}%&%d::%p1%{255}%&%d%;m'
```

排查真彩色是否生效最简单的方法，是在 Tmux 里跑一段 24-bit 渐变色脚本，如果看到一条顺滑的彩虹条带而不是断层色块，就说明链路打通了。另外在 Neovim 里记得跑一次 `:checkhealth`，它会自动检查 `$TERM` 和 `escape-time`（Tmux 默认 `escape-time` 是 500ms，会导致按 `Esc` 退出插入模式有明显卡顿，必须设为 `set -sg escape-time 10`）。

## 远程 SSH 下的剪贴板同步（OSC 52）

本地用 `pbcopy` / `wl-copy` 很容易，但 SSH 连到 Linux 开发机后，Tmux 里的复制模式怎么把文本直接送回本地电脑的系统剪贴板？

以前流行配 X11 转发或反向隧道端口转发，脆得一碰就断。现在最干净的方案是利用 **OSC 52** 转义序列：终端模拟器只要支持 OSC 52（Alacritty、WezTerm、Ghostty、iTerm2、Windows Terminal 都支持），远端 Tmux 就能通过标准输出流直接把选中文本写进你本地电脑的剪贴板。

```tmux
set -g set-clipboard on
set -g allow-passthrough on
```

如果发现嵌套 Tmux（本地一层 + 远端一层）时 OSC 52 失效，就是因为外层 Tmux 拦截了控制序列，开启 `allow-passthrough on` 才能透传。

## 日常顺手的几条细节

- **降低按键延迟与冲突**：把默认的 `Ctrl-b` 改成 `Ctrl-a` 或 `Alt` 组合键，并把窗口起始编号从 `0` 改成 `1`（`set -g base-index 1`），毕竟键盘上 `0` 在最右边，按起来太别扭。
- **保留足够的历史滚动缓冲**：默认 `history-limit` 只有 2000 行，跑一次测试或构建日志直接被顶没了，建议拉到 `50000`。
- **注意非 TTY 下的颜色降级**：在 Tmux 里调试自己写的命令行工具时，别忘了同时测一下把输出重定向到文件后的效果，详见 [CLI 交互设计与退出码规范](CLI交互设计与退出码规范.md)。
