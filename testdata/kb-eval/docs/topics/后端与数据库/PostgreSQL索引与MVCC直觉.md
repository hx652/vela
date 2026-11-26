---
created: 2026-09-18
updated: 2026-10-05
summary: 梳理 PostgreSQL 中 B-Tree 与 GIN 索引的适用边界，以及 MVCC 机制下死元组（dead tuples）堆积、表膨胀和 Autovacuum 调优的实操直觉。
---

# PostgreSQL 索引与 MVCC 直觉

从 MySQL（InnoDB）切到 PostgreSQL 之后，最容易用旧直觉踩坑的两件事：一是把所有查询都往 B-Tree 上硬套（或者反过来滥用 GIN），二是低估了 PG 的 MVCC 实现方式对高频更新表的杀伤力。这篇记一下自己踩过几轮慢查询和表膨胀后建立起来的心理模型。

## B-Tree 与 GIN 的真实权衡

日常 90% 的等值、范围、排序查询还是 B-Tree 的主场。但 PG 让人上瘾的地方在于原生支持数组、`jsonb` 和全文检索，而这些复合类型的倒排查询必须靠 **GIN（Generalized Inverted Index）**。

实际用下来，GIN 有两个非常具体的痛点，和 B-Tree 完全不是一个量级：

1. **写入放大严重**：B-Tree 插一行数据只改一条索引路径；GIN 插一条带 20 个 tag 的 `jsonb` 或一篇分词后的文档，要拆出几十上百个 key 更新倒排列表。为了不让写入卡死，GIN 默认开启 `fastupdate = on`，先把新条目扔进一个无序的 `pending list`，等攒够 `gin_pending_list_limit`（默认 4MB）再一次性合并进主树。
2. **毛刺延迟**：一旦某个倒霉的写请求刚好撞上 `pending list` 满额触发合并，或者某个读请求刚好扫描一个塞满 4MB 的无序 `pending list`，延迟就会突然飙高。对于写多读少的日志表，有时干脆关掉 `fastupdate` 或者调小 `gin_pending_list_limit` 到 512KB，用平稳的写入开销换掉毛刺。

另外，如果是 `jsonb` 只需要做 `@>` 包含查询，建索引时一定用 `jsonb_path_ops` 而不是默认的 `jsonb_ops`。前者只对完整路径做哈希，索引体积经常只有后者的三分之一，查询也更快，代价只是不支持 `?`、`?|` 这类存在性操作符。

## MVCC 下的死元组与更新放大

InnoDB 的 MVCC 是原地更新 + Undo Log 回滚段；而 PostgreSQL 的表是**堆表（Heap）**，每一次 `UPDATE` 本质上都是一次 `DELETE`（给旧版本打上 `xmax` 标记）加上一次 `INSERT`（写入一条全新的物理行）。

这带来两个直接后果：

- **非 HOT 更新的索引写放大**：如果被 `UPDATE` 的列上哪怕只建了一个索引，PG 就无法触发 HOT（Heap-Only Tuple）优化，必须把这张表上的**所有索引**都追加一条指向新物理位置（CTID）的指针。所以给高频更新的表乱加索引，不只是多占空间，还会直接毁掉 HOT 优化率。
- **Dead Tuples 堆积与表膨胀**：旧版本行在所有活跃事务都看不见它之后，就变成了 dead tuple。它们不会立刻被删掉，也不会自动把磁盘空间还给操作系统，必须等 `VACUUM` 来把空间标记为“可复用”。

## Autovacuum 为什么经常跟不上

PG 默认的 `autovacuum_vacuum_scale_factor` 是 `0.2`（20%）。对于几万行的小表这没问题；但一旦表涨到 5000 万行，意味着要攒够 **1000 万条死元组**才会触发一次 Autovacuum。等到那时候，表早就膨胀变形了，而且真正触发时又会瞬间吃满磁盘 IO，拖慢线上业务。

我现在给核心业务大表建表时，都会顺手覆盖表级参数，改成基于固定行数的触发策略：

```sql
ALTER TABLE order_events SET (
  autovacuum_vacuum_scale_factor = 0.01,
  autovacuum_vacuum_threshold = 5000,
  autovacuum_analyze_scale_factor = 0.005,
  fillfactor = 80
);
```

设 `fillfactor = 80` 是给每个 8KB 数据页留出 20% 的空余空间，专门用来承接同页内的 HOT 更新，能显著减少索引膨胀。

最后还有一个救命常识：常规 `VACUUM` 只是回收内部空闲空间给后续写入复用，不会缩小物理文件；只有 `VACUUM FULL` 会重写整张表并归还磁盘空间，但它会全程持 `ACCESS EXCLUSIVE` 锁把表彻底锁死。线上真遇到严重膨胀，千万别手滑跑 `VACUUM FULL`，老老实实用 `pg_repack` 在线重建。
