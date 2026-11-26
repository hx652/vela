---
created: 2026-10-14
updated: 2026-10-28
summary: 复盘 Go + SQLite WAL 模式下频繁触发 SQLITE_BUSY 的根本原因：deferred 事务升级写锁绕过 busy_timeout，以及连接池未做读写分离时的锁竞争与 SetMaxOpenConns(1) 的权衡。
---

# SQLite WAL 并发与锁超时踩坑

之前把一个本地索引服务的存储迁到 SQLite，满心以为开了 `PRAGMA journal_mode=WAL` 就能实现“读不阻塞写、写不阻塞读”，高并发下稳如泰山。结果压测还没上量，日志里就开始成片刷 `SQLITE_BUSY: database is locked`，甚至连 `busy_timeout = 5000` 都没等够 5 秒就直接报错返回了。

最初的零散排查线索记在了 [2026-10-12 sqlite 锁超时随想](../../inbox/2026-10-12-sqlite锁超时随想.md)，这篇把根因和最终的工程落地整理成完整结论。

## 为什么开了 `busy_timeout` 还是秒报 `SQLITE_BUSY`

最坑的一点在于 SQLite 默认的事务启动方式是 `BEGIN DEFERRED`。Go 标准库 `database/sql` 的 `db.Begin()` 发出的就是普通的 `BEGIN`。

当两个 goroutine 几乎同时开启事务：
1. 事务 A 先做了一次 `SELECT`（拿到共享读锁），接着准备 `UPDATE`。
2. 事务 B 也先做了一次 `SELECT`（拿到共享读锁），接着也准备 `UPDATE`。
3. 此时 A 尝试把读锁升级为写锁，但 B 还握着读锁；B 也在等 A 释放读锁。

SQLite 检测到这种**读写锁升级死锁**时，根本不会去等 `busy_timeout`，而是立刻向其中一个事务返回 `SQLITE_BUSY`（具体错误码是 `SQLITE_BUSY_SNAPSHOT`）。很多文章只说“设大 `busy_timeout` 就行”，在这个场景下完全无效。

### 正确的事务启动姿势

只要事务里包含写操作，必须显式用 `BEGIN IMMEDIATE`（在驱动 DSN 里配 `_txlock=immediate`，或者自己封装写事务入口）。`BEGIN IMMEDIATE` 会在事务一开始就去争抢 `RESERVED` 写锁；如果此时别人正在写，就会老老实实走 `busy_timeout` 的退避重试，而不会陷入快照升级死锁。

```go
// 使用 modernc.org/sqlite 或 mattn/go-sqlite3 时，写连接单独配置 immediate 锁
dsn := "file:app.db?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_txlock=immediate"
writeDB, err := sql.Open("sqlite", dsn)
if err != nil {
    return err
}
// 写连接池严格限制为 1，把锁竞争从 SQLite C/VM 层挪回 Go 进程内排队
writeDB.SetMaxOpenConns(1)
writeDB.SetMaxIdleConns(1)
```

## `SetMaxOpenConns(1)` 的两面性

网上常见的一条急救建议是直接对整个 `*sql.DB` 调用 `db.SetMaxOpenConns(1)`。我试过，确实立刻消除了所有 `SQLITE_BUSY`，但很快发现一个副作用：

**读查询也被串行化了。** WAL 模式最大的红利就是多读单写并行；如果读写共用同一个 `MaxOpenConns(1)` 的连接池，一个耗时 80ms 的复杂聚合查询会把后续所有写请求和轻量点查全堵在 Go 的连接池等待队列里，P99 延迟直接翻倍。

最后采用的折中方案是**显式拆分两个 `*sql.DB` 实例**：
- `writeDB`：`SetMaxOpenConns(1)` + `_txlock=immediate`，专门承接所有写事务和“写前必读最新状态”的强一致操作。
- `readDB`：`SetMaxOpenConns(runtime.NumCPU())` + `mode=ro`（或 `?query_only=1`），专门跑只读查询。

这样既保留了 WAL 的并发读能力，又彻底消灭了进程内多线程争抢写锁的抖动。更进一步地，如果业务上还要处理跨请求的批量落盘与合并写入，光靠 `MaxOpenConns(1)` 还是会让每个请求各自做一次 `fsync`，吞吐卡在每秒几百次事务；这部分演进记录在 [单写者架构笔记](./单写者架构笔记.md)。

## 容易被忽略的 WAL 文件膨胀问题

上线两周后还踩过另一个暗坑：`.db-wal` 文件一路涨到 1.2GB 不回落，导致后续每次读查询扫描 WAL 索引变慢。

排查发现是有个后台报表任务开了一个长事务读快照，跑了十几分钟没提交。SQLite 的自动 checkpoint（默认每 1000 页触发一次 `PASSIVE` checkpoint）只要发现还有旧的读事务停留在老快照上，就无法越过那个读游标去截断 WAL 文件。

现在的硬性规范是：
1. 任何只读查询严禁挂在长事务里，且必须带 `context.WithTimeout` 限制最大执行时间。
2. 后台维护任务定期在低峰期执行 `PRAGMA wal_checkpoint(TRUNCATE)`，并监控 `.db-wal` 文件大小，超过 128MB 直接告警。
