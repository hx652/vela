---
created: 2026-07-02
updated: 2026-10-19
summary: 拆解 Docker 容器以非 root 用户（如 UID 1000）运行并挂载宿主机卷或命名卷时的权限报错根因，包含 Go 构建容器写 `/go/pkg/sumdb` 失败的排查与修复方案。
---

# 容器卷权限 UID 与 GID 踩坑

在容器安全规范里，一直提倡 Dockerfile 最后切到非 root 用户（`USER 1000:1000`）来跑进程。但只要加上宿主机目录绑定（bind mount）或者复用持久化缓存卷，十次里有八次会迎面撞上 `permission denied`。

## 一次典型的报错：非 root 容器写 `/go/pkg/sumdb` 失败

之前把一个 Go 服务的 CI 构建镜像改成非 root 运行（UID `1000`），同时为了加速依赖下载，把 `/go/pkg` 挂成了一个持久化缓存卷。结果流水线一跑 `go mod download` 就直接报错退出：

```text
verifying github.com/xxx/yyy@v1.2.3: open /go/pkg/sumdb/sum.golang.org/latest: permission denied
```

排查后发现根因特别经典：
1. 官方 `golang` 镜像里 `/go/pkg` 默认是 `root:root`（`0:0`）且权限为 `0755`。
2. 即使我们在 Dockerfile 里执行了 `RUN chown -R 1000:1000 /go`，但如果挂的是一个**之前已经被旧 root 容器初始化过的命名卷**，Docker 不会用新镜像里的目录权限去覆盖已有卷的权限——卷里原有的 `sumdb/` 和 `mod/` 目录 owner 仍然是 `0:0`。
3. 切到 UID `1000` 的进程尝试往 `/go/pkg/sumdb` 下写 checksum 缓存时，内核按**数字 UID** 校验权限，直接拒绝。

## 本质原因：容器和宿主机共享同一个内核 UID 空间

Linux 内核根本不认用户名（`appuser`、`node`、`fainic`），只认数字 **UID 和 GID**。容器内进程看到的挂载目录 inode 元数据，就是宿主机文件系统上的原始数字 UID/GID。

常见的三种错位场景：
- **宿主机 bind mount**：宿主机上目录是 `root:root`（比如 Docker 自动创建的不存在路径），容器里用 `UID 1000` 启动，立刻无法写入。
- **CI runner 与镜像 UID 不一致**：GitHub Actions 或自建 GitLab Runner 的宿主机用户可能是 `UID 1001`，而镜像里 `USER` 写死了 `1000`，挂载工作区后互相写不了对方创建的文件。
- **命名卷历史遗留**：如上面 `/go/pkg/sumdb` 的例子，老卷的 owner 是 `root`，升级镜像切非 root 后忘记清理或修正卷权限。

## 几种靠谱的解法（按推荐顺序）

### 1. 构建镜像时就提前建好目录并显式 `chown`

对全新命名卷（Docker 首次挂载空卷时会把镜像对应路径的权限拷贝进去），确保 Dockerfile 里在切换 `USER` 之前把缓存和数据目录都建好并改好属主：

```dockerfile
FROM golang:1.23-bookworm

RUN groupadd -g 1000 app && useradd -u 1000 -g 1000 -m app \
    && mkdir -p /go/pkg/mod /go/pkg/sumdb /app/data \
    && chown -R 1000:1000 /go /app

USER 1000:1000
WORKDIR /app
```

如果旧命名卷已经脏了，最干净的做法是直接 `docker volume rm` 重建，或者用临时容器 `docker run --rm -v go-pkg-cache:/go/pkg alpine chown -R 1000:1000 /go/pkg` 刷一遍。

### 2. 开发机 bind mount：启动时动态传入宿主机 UID

本地开发挂载源码或缓存目录时，在 `docker compose` 或 `docker run` 里直接指定当前用户，避免容器里生成一堆宿主机删不掉的 `root` 文件：

```bash
docker run --rm -u "$(id -u):$(id -g)" \
  -e HOME=/tmp \
  -e GOPATH=/tmp/go \
  -v "$PWD:/work" -w /work \
  golang:1.23 go test ./...
```

注意顺手把 `HOME` 和 `GOPATH` 指到 `/tmp`（或已授权的缓存路径），因为 `/etc/passwd` 里可能没有你宿主机对应的 UID，Go 或 npm 找不到可写的 `$HOME` 还是会报错。

### 3. 生产服务：入口脚本降权（`gosu` / `su-exec`）

像官方 `postgres`、`redis` 镜像那样，容器以 `root` 身份进入 `entrypoint.sh`，先 `chown` 一下数据卷目录，再用 `exec gosu app "$@"` 降权成非 root 进程运行主程序。这样既保证了主服务非 root，又不用运维每次上线手动去宿主机 `chown`。

顺带一提，容器挂载卷和端口暴露是部署阶段最容易一起踩的两个坑，网络层的注意事项记在了 [Docker网络模式与端口暴露坑](./Docker网络模式与端口暴露坑.md)。
