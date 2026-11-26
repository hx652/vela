---
created: 2025-10-12
updated: 2026-02-20
summary: 从设计初衷、语法陷阱、参数传递与跨平台体验对比 Makefile 与 Justfile，明确何时继续用 Make 做增量构建、何时切到 Just 做项目任务编排。
---

# Makefile 与 Justfile 对比

几乎每个后端或全栈仓库根目录都躺着一个 `Makefile`，但仔细一看里面 90% 的目标都是 `.PHONY`：`make dev`、`make test`、`make lint`、`make docker-up`。本质上大家是拿一个 1976 年发明的“文件时间戳增量构建工具”当“项目命令脚本入口”在用，结果一边忍受 Tab 缩进报错，一边和各种隐式变量展开斗智斗勇。

## Makefile 当任务运行器的四个痛点

1. **必须声明 `.PHONY`**：如果你写了一个 `build:` 目标，而目录里恰好后来新建了一个叫 `build/` 的文件夹，`make build` 会直接告诉你 `make: 'build' is up to date.` 然后什么都不干。每次加新命令都得记得同步补到 `.PHONY` 里。
2. **Tab 与空格的祖传雷区**：命令块必须用硬 Tab 缩进，粘贴一段代码或者编辑器自动转空格后，直接报 `missing separator`。
3. **每行命令在独立 subshell 执行**：你在第一行 `cd ./web`，第二行 `npm run build` 依然是在根目录跑的；想共享 shell 变量必须用 `\` 和 `&&` 拼成一整行，或者配 `.ONESHELL:`，可读性很差。
4. **传参别扭**：Make 本身没有位置参数概念，想给测试命令传个包路径，只能写成 `make test PKG=./internal/search` 这种环境变量覆盖风格，还要小心 `=`（递归延迟展开）和 `:=`（立即展开）的区别。

## Justfile 解决了什么

`just`（用 Rust 写的单文件二进制）外观刻意模仿了 Make，但定位非常纯粹：**它只做 Command Runner，不做基于文件 mtime 的构建系统**。

几个用过就回不去的特性：
- **原生位置参数与默认值**：直接写 `test pkg="./..." flags="":`，命令行 `just test ./pkg/kb -v` 就能直传。
- **自动加载 `.env`**：文件顶部加一句 `set dotenv-load`，本地调试的环境变量自动生效，不用在每个命令前面手动 `source .env`。
- **内置跨平台 Shell 与多语言 Recipe**：可以直接用 shebang 写 Python / Node / Bash 整段脚本，不需要满屏反斜杠续行。
- **自带 `just --list` 帮助文档**：每条 recipe 上面的注释会自动变成优雅的命令行菜单，团队新人进项目敲一下 `just` 就知道能跑哪些任务。

```just
set dotenv-load
set positional-arguments

# 列出所有可用任务
default:
    @just --list

# 运行指定包的单元测试
test pkg="./...":
    go test -race -count=1 {{pkg}}

# 为新分支快速准备 worktree（示例）
wt name base="origin/main":
    git worktree add -b {{name}} ../repo-{{name}} {{base}}
```

## 选型结论：不要一刀切

- **坚持用 `Makefile` 的场景**：
  - 真正的 C/C++/Protobuf/代码生成流水线，需要利用文件时间戳依赖图跳过未变更产物。
  - 开源仓库或极简容器环境，要求“用户机器上不装任何额外工具就能跑”——Linux/macOS 基本自带 `make`，但 `just` 仍需要额外安装。
- **果断切 `Justfile` 的场景**：
  - 团队内部项目、个人主力仓库、复杂多服务编排，或者需要频繁传参、读 `.env`、配合 [Git Worktree 与 Rebase 日常流](Git-Worktree与Rebase日常流.md) 做环境初始化脚本。

无论用 Make 还是 Just，底层调用的各个子命令都要遵守清晰的错误退出码约定，否则任务链在中间一步失败时不会及时中止，相关规范见 [CLI 交互设计与退出码规范](CLI交互设计与退出码规范.md)。
