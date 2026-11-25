---
created: 2025-08-15
updated: 2026-03-18
summary: 系统整理基于 git worktree 的多分支并行开发目录组织方式，以及配合 interactive rebase、fixup、rerere 和 force-with-lease 维持线性干净提交历史的日常工作流。
---

# Git Worktree 与 Rebase 日常流

平时开发最打断心流的事情之一，就是正在特性分支上改到一半、代码连编译都还没过，突然被叫去紧急修一个线上 hotfix，或者要拉同事的 PR 分支下来本地跑测试。传统做法是 `git stash` 再 `git checkout`，但只要切过去装了不同的依赖、触发了 IDE 重新建索引，切回来之后 `stash pop` 再撞上几个冲突，半小时就没了。

`git worktree` 配合规范的 `rebase` 流程，基本能把这种上下文切换的摩擦降到接近于零。

## 用 Worktree 替代 `stash` 与频繁切分支

`git worktree` 的原理很简单：同一个 `.git` 对象库可以同时挂载多个独立的工作目录，每个目录检出不同的分支（Git 会强制保证同一个分支不能同时在两个 worktree 中检出，防止状态打架）。因为共享对象库，新建一个 worktree 几乎是秒级完成，而且磁盘只多占一份工作区文件，不需要重复 clone 几个 G 的历史。

### 目录布局：同级平铺 vs Bare 仓库

踩过几次坑后，我更推荐**不要把 worktree 建在主仓库的子目录里**（哪怕加了 `.gitignore`，也很容易被搜索工具、测试扫描或打包器误扫进去）。比较顺手的是“同级兄弟目录”或者“外层容器目录 + bare 仓库”两种布局。

如果已经是一个普通 clone 的仓库，直接把临时 worktree 放在父目录下带前缀的文件夹最省事：

```bash
# 当前在 ~/code/vela，为紧急修复从 origin/main 开一个独立工作目录
git fetch origin
git worktree add -b fix/token-expiry ../vela-hotfix origin/main

# 查看当前所有 worktree 及其所在分支
git worktree list

# 修完合并后，移除目录并清理残留元数据
git worktree remove ../vela-hotfix
git worktree prune
```

如果是长期需要同时维护 `main`、多个特性分支和 review 分支的主力仓库，用 bare repo 作为容器目录会更整洁：

```bash
mkdir ~/code/vela-ws && cd ~/code/vela-ws
git clone --bare git@github.com:org/vela.git .bare
echo "gitdir: ./.bare" > .git

# 修复 bare clone 默认没有 remote tracking refspec 的经典坑
git config remote.origin.fetch "+refs/heads/*:refs/remotes/origin/*"
git fetch origin

# 按需派生工作树，每个目录互不干扰
git worktree add main main
git worktree add feat-search -b feat/hybrid-search origin/main
```

配合 [Tmux 终端复用与配色踩坑](Tmux终端复用与配色踩坑.md) 里的多 window 习惯，每个 worktree 对应一个 tmux window，热修、评审和主线开发各跑各的测试进程和语言服务器，彻底告别 `git stash` 考古。

### Worktree 的两个小坑

1. **未跟踪的环境文件不会自动复制**：像 `.env.local`、本地 SQLite 数据库或 `node_modules` 都不会跟着新 worktree 过去。可以在项目里的任务脚本（见 [Makefile 与 Justfile 对比](Makefile与Justfile对比.md)）里写一个 `wt-init` 命令，软链或拷贝 `.env` 并跑依赖安装。
2. **不要直接 `rm -rf` 删目录**：手动删目录后，`.git/worktrees/` 里还残留着锁记录，导致原分支名无法再次检出。养成用 `git worktree remove` 的习惯，或者删完立刻补一句 `git worktree prune`。

## 线性历史：Rebase、Autosquash 与 `--onto`

开发过程中，小步提交非常有助于留住试错检查点；但提 PR 或合入主线前，把一串 `wip`、`fix typo`、`try again` 整理成逻辑清晰的几个原子提交，能让后续 `git blame` 和 `git bisect` 好用十倍。

### 用 `commit --fixup` + `autosquash` 无痛整理

与其等到最后对着 15 个零碎提交手动 `rebase -i` 挪顺序，不如在发现前面某个提交有小问题时，直接打 `fixup` 标记：

```bash
# 假设发现历史提交 a1b2c3d 里漏了个边界判断
git add pkg/parser/link.go
git commit --fixup a1b2c3d

# 准备提 PR 前，一次性自动归位并压缩（可以顺手变基到最新 origin/main）
git fetch origin
git rebase -i --autosquash origin/main
```

把下面两行写进全局 `~/.gitconfig` 后，连 `--autosquash` 和 `autostash` 都不用每次手打：

```ini
[rebase]
    autoSquash = true
    autoStash = true
    updateRefs = true
```

这里特别推荐开启 `rebase.updateRefs = true`（Git 2.38+）。如果你习惯做堆叠分支（stacked branches，比如 `feat/b` 基于 `feat/a` 开发），变基 `feat/b` 时 Git 会顺带把中间指向的 `feat/a` 引用一起更新，省去手工挨个重指分支的麻烦。

### 依赖分支改写后的救命稻草：`rebase --onto`

当上游特性分支被 squash merge 进 `main`，或者被强推改写了历史，直接 `git rebase origin/main` 会把上游已经合并过的旧提交再重放一遍，冒出一堆莫名其妙的冲突。这时候必须用三参数形式精确切出“只属于当前分支的那一段提交”：

```bash
# 语义：把 old-base..HEAD 之间的提交，摘出来接到 new-base 上
git rebase --onto origin/main old-base HEAD
```

记住口诀：`--onto <新底座> <旧底座（不含）> <要移动的分支尖端>`，再也不会手抖把别人改的代码重放一遍。

## 冲突复用与安全强推

### 开启 `rerere` 记住冲突解法

长生命周期分支频繁 rebase 时，最折磨人的是同一个冲突每次都要重新解一遍。打开 `git config --global rerere.enabled true`（Reuse Recorded Resolution）后，Git 会在 `.git/rr-cache` 里记录每次冲突前后的指纹和你的解法；下次遇到完全相同的冲突块，会自动套用上一次的解决结果，你只需要 `git diff` 复核一眼即可。

### 永远用 `--force-with-lease` 代替 `--force`

Rebase 会改写 commit hash，推送远端特性分支时必然需要覆盖历史。但绝对不要顺手敲 `git push -f`，如果同事刚好往这个协作分支补了一个提交，`-f` 会直接把对方的心血静默抹掉。

```bash
# 只有当远端分支仍停留在你本地上次 fetch 看到的 commit 时，才允许覆盖
git push --force-with-lease --force-if-includes
```

`--force-with-lease` 会在推送前校验远端引用是否被别人动过；配合 `--force-if-includes`（Git 2.30+）还能进一步确认远端最新的 commit 确实被整合进了你本地的 reflog，彻底堵住盲目覆盖的漏洞。如果平时自己封装了 Git 辅助脚本来自动化这套流程，记得严格遵循 [CLI 交互设计与退出码规范](CLI交互设计与退出码规范.md)，在 rebase 冲突退出非零时立刻中断，不要把半残状态继续往下推。
