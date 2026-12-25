<p align="center">
  <img src="docs/assets/vela-icon.svg" width="128" alt="vela">
</p>

# vela

`vela` 是一个纯 CPU、自包含的本地多知识库 Markdown 检索港口（Go），通过单入口 **Streamable HTTP MCP** 为 AI Agent 提供高速、诚实的知识检索能力，并配套一个零耦合的独立 Go 多目录 `watcher`。

---

## 一、设计北极星：逼近“通读全库的 SubAgent”

如果一个知识库只有十几篇笔记，最理想的检索方式其实极其简单：单拉一个独立的 SubAgent，把问题和库里所有笔记一股脑塞给它通读一遍，让它挑出真正相关的那几篇再交回主 Agent。但笔记涨到几百上千篇后，这条路会立刻撞上延迟、token 成本和长上下文注意力衰退三堵墙。

`vela` 要做的，就是**用极低延迟、零 token 的确定性手段，去尽量逼近这个“通读全库的 SubAgent”交回来的筛选结果**——把足够好的确定性证据给到主模型，把最终理解与判断留给主模型。

---

## 二、核心定位与设计取舍

1. **单容器、单进程、进程内多实例隔离**
   所有知识库作为独立文件夹放在同一个总目录下，由单个 `vela` 容器统一托管，彻底消除端口映射难记与容器膨胀。进程内每个知识库依然各自持有独立的 SQLite 派生索引（`<index_dir>/<kb>.db`）、不可变只读内存快照和单写者同步调度器，互不串味、跨库可并行同步；磁盘上的 Markdown 始终是唯一真相来源，索引随时可删可重建，知识库总目录可 `:ro` 只读挂入容器。
2. **做“篇级筛选”，不把“块”泄漏给外部**
   `vela` 只在内部把 Markdown 切成块当“探针”，对外交卷时全部归并回**文档和行号**——每条命中附带 `summary`、`total_lines`、代表正文片段以及长文的 `other_locations`（额外命中章节与行号），且 `summary` 伪块不挤占单文档 Rerank 配额、不外露为正文行号。
3. **诚实置信度：漏掉一条的代价远大于多给一条**
   当有候选命中但整体相关性很低时，最多返回最接近的 3 条并附明确的 `low_confidence: true` 提示，把最终判断权留给主模型；仅在开启校准精排（`sigmoid`）时标记 `confidence_calibrated: true`，绝不用未校准分数装腔作势。
4. **存算分离 + 显式开关 + 全链路 Fail-fast**
   `vela` 本身纯 CPU、零本地模型/CGo 依赖。内置纯内存平滑 BM25 作为零依赖基线；全港共用一套可选的 `/v1/embeddings` 与 `/v1/rerank` 配置，开关打开但服务不可用或响应异常时一律直接报错，绝不静默降级。
5. **单端口“两扇门”，MCP 100% 纯只读**
   `vela serve` 只占一个端口，分成 `/mcp`（严格只读，固定 6 个工具：港口层 `list_kbs` + 单库层 `get_meta`/`list`/`search`/`get`/`status`）与普通 HTTP 接口（运维控制 `reload`/`sync`/`health`/`kbs` + 只读查询，供薄 CLI 与 `watcher` 调用）。服务端启动与 `reload` 均为纯本地动作、不做自动 `sync`；需要加库或变更 `meta_files` 并立即更新索引时，由薄 CLI 提供 `vela reload --sync` 组合命令。
6. **附件不进表，`get` 实时带出宿主机路径**
   `get` 直读磁盘最新原文并核对快照哈希（标出 `stale`），附带快照中的文档级入链与出链（含来源行原文），并顺手提取正文引用的本地附件、拼好宿主机映射路径并 `os.Stat` 标明 `exists`。
7. **独立、零耦合的极简多库 `watcher`**
   `vela` 本身不内置文件监听、不碰 Git。配套的 Go `watcher` 单独运行在可选容器里，只管“多目录递归监听 + `.watchignore` 过滤 + 独立防抖 + 串行执行简单 shell 命令”，随时可停可换。

详细运行时模型与 10 包严格单向 DAG 架构见 [docs/architecture.md](./docs/architecture.md)。

---

## 三、部署（单港口 + 可选单 Watcher）

仓库将**开发容器**与**部署容器**完全分离：
- `docker/deploy/`：面向最终部署，1 个 `vela` 容器 + 可选 1 个 `vela-watcher` 容器托管全部知识库；
- `docker/dev/`：面向开发与跑测试，不混入部署逻辑。

### 1. 准备配置目录（示例：`/home/fainic/data/kbs/.vela`）

从 [docker/deploy/examples/](./docker/deploy/examples/) 复制 4 份模板并按需修改：

```bash
mkdir -p /home/fainic/data/kbs/.vela
cp docker/deploy/examples/env.example          /home/fainic/data/kbs/.vela/.env
cp docker/deploy/examples/server.yaml.example  /home/fainic/data/kbs/.vela/server.yaml
cp docker/deploy/examples/kbs.yaml.example     /home/fainic/data/kbs/.vela/kbs.yaml
cp docker/deploy/examples/watcher.yaml.example /home/fainic/data/kbs/.vela/watcher.yaml
```

两份 `vela` 配置职责分明（配置中所有相对路径均**相对于各自配置文件所在目录**解析，仅 `path_mappings[].host_prefix` 必须为绝对路径）：
- **`server.yaml`（静态服务配置，改动需重启容器）**：监听地址、索引目录、`kbs_file`、宿主机路径映射前缀，以及全港共用的 Embedding / Rerank 开关与模型配置。
- **`kbs.yaml`（知识库清单，所有条目支持热 `reload`）**：声明每个库的 `name`、`path`、`summary`（库级简介）以及可选的 `meta_files`（库级元数据/协作约定文件列表，如 `AGENTS.md`；自动排除出正文索引，通过 `get_meta` 实时读取，不可同时写入 `.velaignore`）。
- **`watcher.yaml`（独立 `watcher` 配置，改动直接重启 `watcher` 容器）**：声明各目标目录、防抖时间、忽略文件名与串行执行的 shell 命令列表。

> **前置条件**：示例 `server.yaml` 默认连接共享的本地推理 Docker 网络（`llama-inference-docker_default`）及 `http://llama-router:8080`。如需纯 BM25 模式，在 `server.yaml` 中将 `embedding.enabled` 和 `rerank.enabled` 设为 `false` 即可。

### 2. 启动与日常运维

```bash
# 仅启动主港口（知识库总目录 :ro 只读挂载，索引落在独立卷）
docker compose -f docker/deploy/compose.yml \
  --env-file /home/fainic/data/kbs/.vela/.env -p vela up -d --build

# 同时叠加启动独立多库 watcher（防抖后串行执行 git commit + curl /sync）
docker compose -f docker/deploy/compose.yml \
  -f docker/deploy/compose.watcher.yml \
  --env-file /home/fainic/data/kbs/.vela/.env -p vela up -d --build
```

常用薄 CLI 运维命令（通过 `docker exec vela` 直接调用，无需宿主机装二进制）：

```bash
# 查看港口健康与在线知识库列表
docker exec vela vela health
docker exec vela vela kbs

# 首次或手动触发单库同步（加 --full 强制全量重算）
docker exec vela vela sync personal-kb

# 修改 kbs.yaml 后热重载（--sync 会顺手同步本次新增及 meta_files 范围变动的库）
docker exec vela vela reload --sync

# 查看单库元数据/协作约定、状态、最近更新文档、调试检索与读原文
docker exec vela vela meta personal-kb
docker exec vela vela status personal-kb
docker exec vela vela list personal-kb --sort updated --limit 10
docker exec vela vela search personal-kb "多知识库港口"
docker exec vela vela get personal-kb topics/示例.md
```

> **提示**：修改 `kbs.yaml` 时，不支持单次 `reload` 直接把同名库改指另一个目录（防误删/串库）；如需换路径，先移除并 `reload`（同步清理旧 `.db`），再以新路径加回并 `reload --sync`。

---

## 四、排除规则（`.velaignore` 与 `.watchignore`）

两者采用**一致的精简语法子集**，但语义分离：
- **`.velaignore`**：控制 `vela` 检索服务的索引与 `get` 只读访问范围（非 `.md` 文件、隐藏文件/目录与 `node_modules` 默认自动排除；库内软链指向被排除或非 `.md` 目标同样被拦截）；
- **`.watchignore`**：仅控制独立 `watcher` 忽略哪些文件的变动触发（内置排除 `.git` 与隐藏目录）；Git 实际提交哪些文件由仓库自己的 `.gitignore` 或 `watcher.yaml` 中的命令决定。

共同语法子集（均支持动态热加载）：
- 空行与 `#` 开头的注释行会被忽略；
- 尾部 `/` 仅匹配目录（如 `docker/`、`assets/`），并自动覆盖其下全部祖先匹配；
- 前导 `/` 锚定到知识库根目录（如 `/AGENTS.md`、`/README.md`）；
- 支持单段通配符 `*` / `?` / `[...]`（Go `path.Match` 语义）；
- **明确不支持** `!` 取反规则与 `**` 跨目录通配（globstar），一旦出现会在解析时直接 fail-fast 报错。

---

## 五、接入 Agent（单入口 Streamable HTTP MCP）

`vela` 提供无状态、严格只读的单入口 Streamable HTTP MCP：`http://127.0.0.1:8180/mcp`（仅放行本机或无 `Origin` 请求）。无论港口托管多少个知识库，每家 Agent 宿主只需配置这一条地址，工具数永远固定为 6 个：

以 Claude Code 为例：
```bash
claude mcp add --transport http vela http://127.0.0.1:8180/mcp
```

暴露的 6 个只读工具：
- **港口层（1 个）**：
  - `list_kbs`：列出港口所有在线知识库（`name`、`summary`、`host_path`、`doc_count`、`last_sync`、`meta_files`）。
- **单库层（5 个，均必填 `kb`）**：
  - `get_meta`：实时读取该库在 `kbs.yaml` 中显式声明的全部元数据/协作约定文件（按声明顺序返回 `path`、`host_path`、`content`，合计硬上限 256 KiB）；建议首次操作某库前先调用；
  - `list`：按可选 `path` 过滤、`sort`（`path` / `updated` / `created`）排序与 `limit` 截断，返回精简文档清单（顶层提升 `created`/`updated`/`mtime`、`frontmatter` 去重仅留扩展字段，附带 `total` 与 `count`）；
  - `search`：接收自然语言 `question` 与可选纯词组 `keywords`、`limit`，返回带 `summary`、`total_lines`、代表正文片段与 `other_locations` 的篇级探针线索；
  - `get`：按路径与可选行号范围读实时原文，附带 `stale` 标记、文档级 `inlinks`/`outlinks`（含来源行原文）以及实时提取的本地 `attachments`（含宿主机路径与 `exists`）；
  - `status`：查看文档/块/链接规模、轻量 `stat` 待同步变更、能力开关、指纹匹配及推理服务实时健康状态。

---

## 六、开发、测试与评测

宿主机已装 Go（1.24+）可直接运行，或使用开发容器 [docker/dev/compose.yml](./docker/dev/compose.yml)：

```bash
# 运行全部单测、E2E 与架构单向依赖 DAG 守卫测试（开启竞态检测）
go vet ./... && go test -race -count=1 ./...

# 编译本地二进制
go build -o bin/vela ./cmd/vela
go build -o bin/watcher ./cmd/watcher
```

可复用评测套件用法见 [eval/README.md](./eval/README.md)（v2 在 `golden_v3` 443 篇 / 75 题黑盒评测上实测 Hybrid+Rerank Recall@5 **98.3%**、Span Hit@5 **98.3%**、Long-Doc Span Hit@5 **100.0%**、Negative Honesty **94.1%**）。
