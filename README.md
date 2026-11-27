<p align="center">
  <img src="docs/assets/vela-icon.svg" width="128" alt="vela">
</p>

# vela

`vela` 是一个纯 CPU、单二进制、自包含的本地 Markdown 知识库检索服务（Go），通过 **Streamable HTTP MCP** 为 AI Agent 提供高速、诚实的知识检索能力。

---

## 一、设计北极星：逼近“通读全库的 SubAgent”

如果一个知识库只有十几篇笔记，最理想的检索方式其实极其简单：单拉一个独立的 SubAgent，把问题和库里所有笔记一股脑塞给它通读一遍，让它挑出真正相关的那几篇再交回主 Agent。但笔记涨到几百上千篇后，这条路会立刻撞上延迟、token 成本和长上下文注意力衰退三堵墙。

`vela` 要做的，就是**用极低延迟、零 token 的确定性手段，去尽量逼近这个“通读全库的 SubAgent”交回来的筛选结果**——把足够好的确定性证据给到主模型，把最终理解与判断留给主模型。

---

## 二、产品原型与核心取舍

相比直接堆砌传统 RAG 或把所有功能塞进一个大工具，`vela` 在设计上做了几条非常克制的取舍：

1. **做“篇级筛选”，不把“块”泄漏给外部**
   对现在的大模型来说，读一篇笔记的一小段还是读整篇，上下文开销差距不大，而且读全篇才能避免断章取义；真正扛不住的是把全库几百篇全塞进去。因此 `vela` 只在内部把 Markdown 切成块当“探针”（防止长文语义稀释、适配模型长度上限），对外交卷时全部归并回**文档和行号**——每条命中附带 `summary`、`total_lines`、代表正文片段以及长文的 `other_locations`（额外命中章节与行号），防止 Agent 仅凭单一片段误杀好文章。
2. **漏掉一条的代价远大于多给一条**
   当有候选命中但整体相关性很低时，`vela` 不会一刀切返回空集装作什么都没看见，而是最多返回最接近的 3 条并附明确的 `low_confidence` 提示（仅在零命中时返回空结果与 `low_confidence: true`），把“库里到底有没有”的最终判断权留给主模型；未开启精排模型时，通过 `confidence_calibrated: false` 老实交代当前分数仅供相对排序，不用假阈值装腔作势。
3. **单库单实例物理隔离，SQLite 只是可丢弃缓存**
   磁盘上的 Markdown 永远是唯一真相来源。一个 Markdown 目录对应一个 `vela serve` 进程和一个独立的 SQLite 缓存文件（删掉随时重建），彻底杜绝多知识库之间 BM25 词频与向量空间串味。
4. **存算分离 + 显式开关 + 全链路 Fail-fast**
   `vela` 本身纯 CPU、零本地模型/CGo 依赖。内置纯内存 BM25 作为零依赖基线；外部标准的 `/v1/embeddings` 与 `/v1/rerank` 作为显式可选开关，多知识库共享同一套本地或远程推理算力。开关打开但配置非法时启动即报错，外部服务在实际同步新向量或查询时不可用也直接报错，绝不静默降级。
5. **MCP 100% 纯只读，把监听与 Git 留给外部**
   MCP 工具面只暴露四个只读操作（`list`、`search`、`get`、`status`），`sync` 留在本地 HTTP / CLI。`get` 读磁盘原文时顺手核对快照哈希，若文件在同步后被修改会主动提醒行号可能偏移，同时自动附带文档级**入链与出链（含来源行原文）**，让 Agent 读旧笔记时一眼看到后续演进或推翻。`vela` 自身不内置文件监听、不碰 Git，把同步时机完全交给外部工作流（个人库配轻量 watcher，代码库配 git hook 或手动触发）。

详细运行时实例模型与 8 包静态架构见 [docs/architecture.md](./docs/architecture.md)。

---

## 三、部署（多知识库复用同一份模板）

仓库将**开发容器**与**部署容器**完全分离：
- `docker/deploy/`：面向最终部署，多份知识库共享同一套模板，各自在自己目录里放一份 `.vela.env` 和 `.velaignore` 即可，无需复制 Docker 配置；
- `docker/dev/`：面向开发与跑测试，不混入部署逻辑。

### 1. 准备知识库的 `.vela.env`

参考 [docker/deploy/kb.env.example](./docker/deploy/kb.env.example)，在你的知识库目录放一份 `.vela.env`（只需填三行）：

```dotenv
COMPOSE_PROJECT_NAME=vela-personal
KB_ROOT=/home/fainic/data/knowledge-base
VELA_PORT=8181
```

`COMPOSE_PROJECT_NAME` 会自动为该知识库隔离出独立的容器、私有内部网络和 SQLite 命名卷，无需每次手动传 `-p`。

> **前置条件**：`docker/deploy/compose.yml` 默认连接共享的本地推理 Docker 网络（`llama-inference-docker_default`）及 `http://llama-router:8080`。启动前请确认本地推理栈已运行；如需纯 BM25 模式，可直接运行 `vela serve --root ... --db ...`（不传 `--embed-*` / `--rerank-*`）。

### 2. 一键启动

```bash
# 仅启动检索服务（只读挂载 /kb:ro，同步由外部手动或 git hook 触发）
docker compose -f /home/fainic/data/vela/docker/deploy/compose.yml \
  --env-file /path/to/kb/.vela.env up -d --build

# 同时启动轻量 watcher（文件变动静默 30 秒后自动 git commit + POST /sync）
docker compose -f /home/fainic/data/vela/docker/deploy/compose.yml \
  -f /home/fainic/data/vela/docker/deploy/compose.watcher.yml \
  --env-file /path/to/kb/.vela.env up -d --build
```

常用运维命令（同样只需指定 `--env-file`）：
```bash
# 查看索引规模、未同步滞后与推理服务健康状态
docker compose -f /home/fainic/data/vela/docker/deploy/compose.yml \
  --env-file /path/to/kb/.vela.env exec vela vela status

# 手动触发增量同步
docker compose -f /home/fainic/data/vela/docker/deploy/compose.yml \
  --env-file /path/to/kb/.vela.env exec vela vela sync
```

---

## 四、排除规则（`.velaignore` 与 `.watchignore`）

两者采用**完全一致的精简语法子集**，但职责分离：
- **`.velaignore`**：控制 `vela` 检索服务的索引与只读访问范围（哪些文件不入索引、不可被 `get` 读取）；
- **`.watchignore`**：控制轻量 watcher 的文件监听与 Git 自动提交范围（哪些文件变动不触发自动提交，内置保底排除 `.git/`、`*.swp`、`*.swx`、`*~`、`*.tmp`、`.DS_Store`、`.#*`）。

关于 `.velaignore`：
- 所有非 `.md` 文件（图片、PDF、视频等附件）、隐藏目录（`.git`、`.serena` 等）和 `node_modules` **默认自动排除**，不会入索引，也不能被 `get` 读取。
- 额外的每库排除规则统一写在知识库根目录的 `<root>/.velaignore` 中（`sync`、`status`、`get` 每次动态读取并共用同一套判定器，修改后下次同步即生效，无需重启容器）。

共同语法子集（`.velaignore` 与 `.watchignore` 均动态重载，修改后即时生效）：
- 空行与 `#` 开头的注释行会被忽略；
- 尾部 `/` 仅匹配目录（如 `docker/`、`assets/`）；
- 前导 `/` 锚定到知识库根目录（如 `/AGENTS.md`、`/README.md`，避免误伤子目录中的同名笔记）；
- 支持单段通配符 `*` / `?`；
- **明确不支持** `!` 取反规则与 `**` 跨目录通配（globstar），一旦出现会在解析时直接 fail-fast 报错，不做静默忽略（`.watchignore` 解析失败时 watcher 也会拒绝自动提交，防止误提交敏感或元信息文件）。

示例 `<root>/.velaignore`（推荐对根目录元信息与辅助目录使用前导 `/` 根锚定）：

```text
# 根目录协作说明与元信息
/AGENTS.md
/CLAUDE.md
/GEMINI.md
/README.md

# 根目录辅助目录
/docker/
/assets/
```

示例 `<root>/.watchignore`（启用轻量 watcher 时按需放置在知识库根目录）：

```text
# 根目录元信息与配置文件不走自动提交
/AGENTS.md
/CLAUDE.md
/GEMINI.md
/README.md
/.gitignore
/.velaignore
/.watchignore
/.vela.env

# 基础设施与大文件目录
/docker/
/assets/large/
/.obsidian/workspace*
.qmd/
```

---

## 五、接入 Agent（Streamable HTTP MCP）

`vela` 提供无状态、纯只读的 Streamable HTTP MCP 端点：`http://127.0.0.1:<VELA_PORT>/mcp`。

以 Claude Code 为例：
```bash
claude mcp add --transport http vela-kb http://127.0.0.1:8181/mcp
```

暴露的 4 个只读工具：
- `list`：按可选子目录或文件路径列出文档、`summary` 与元信息；
- `search`：接收自然语言 `question` 与可选纯词组 `keywords`，返回带 `summary`、`total_lines`、代表片段与 `other_locations` 的篇级线索；
- `get`：按路径与可选行号范围读实时原文，附带哈希漂移提示与文档级出入链（含来源行原文）；
- `status`：查看文档/块/链接规模、未同步滞后数、启用的能力开关及推理服务实时健康状态。

---

## 六、开发、测试与评测

开发容器位于 [docker/dev/compose.yml](./docker/dev/compose.yml)，宿主机无需安装 Go：

```bash
# 运行全部单测、E2E 与架构分层守卫测试（开启竞态检测）
docker compose -f docker/dev/compose.yml run --rm dev sh -c 'go vet ./... && go test -race -count=1 ./...'

# 编译本地二进制
docker compose -f docker/dev/compose.yml run --rm dev go build -o bin/vela ./cmd/vela
```

可复用评测套件与合成测试知识库用法见 [eval/README.md](./eval/README.md) 与 [testdata/kb-eval/README.md](./testdata/kb-eval/README.md)。
