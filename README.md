# vela

基于 Go 编写的纯 CPU、自包含本地 Markdown 检索工具。

## 开发与构建（Docker）

所有测试、编译与运行镜像构建均通过 `docker/` 目录下的配置完成：

```bash
# 在开发容器中运行测试（开启竞态检测）
docker compose -f docker/docker-compose.yml run --rm dev go test -race ./...

# 在开发容器中编译本地二进制
docker compose -f docker/docker-compose.yml run --rm dev go build -o bin/vela ./cmd/vela

# 构建多阶段运行镜像
docker build -f docker/Dockerfile -t vela:dev .
```
