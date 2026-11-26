---
created: 2026-09-04
updated: 2026-10-19
summary: 记录一次 Go 网关服务 Goroutine 缓慢泄漏的排查过程，给出无缓冲 channel 遇上 context 超时时的典型泄漏代码、pprof 定位方式及修复模板。
---

# Go Context 与 Goroutine 泄漏排查

线上一个负责聚合下游检索结果的 Go 服务，平时跑得好好的，每逢晚高峰过后内存曲线就悄悄抬升一截，且永远降不回去，大约跑 5 天就会触发 Kubernetes OOMKilled。这种“慢泄漏”最折磨人，单元测试根本测不出来，只有线上出现下游慢查询或超时才会一点点累积。

## 现场还原：一个极其隐蔽的 Channel 泄漏

翻代码时，肇事函数看起来非常干净，甚至可以说是很多教程里的“标准超时控制写法”：

```go
// 错误示范：下游慢于 ctx 超时时，子 goroutine 永久阻塞在 ch <- res
func fetchWithTimeout(ctx context.Context, query string) (*Result, error) {
	ch := make(chan *Result) // 无缓冲 channel！
	go func() {
		res := slowBackendCall(query)
		ch <- res // 如果外层已经因 ctx.Done() 返回，这里永远没人接收
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		return res, nil
	}
}
```

问题就出在 `make(chan *Result)` 上。平时下游 30ms 返回，外层 `select` 稳稳接住 `ch`，一切风平浪静。一旦下游抖动超过 500ms，外层走了 `case <-ctx.Done()` 直接 return；等 2 秒后 `slowBackendCall` 终于算完结果，尝试往无缓冲的 `ch` 里塞数据时，接收方早就销毁了，这个子 goroutine 就永远卡死在 `chan send` 状态，连同它引用的整个 `Result` 对象一辈子得不到 GC。

## 用 `pprof` 一锤定音

其实上线前没看出来，线上靠 `pprof` 只花了五分钟就锁死了凶手：

```bash
# 间隔 10 分钟抓两次 goroutine profile 做 diff，或者直接看 top 聚合栈
curl -s "http://127.0.0.1:6060/debug/pprof/goroutine?debug=1" | head -n 40
# 也可以直接用 go tool pprof 对比基线
go tool pprof -base goroutine_t1.pb.gz goroutine_t2.pb.gz
```

在 `debug=1` 的输出里，排第一的调用栈清晰地写着：

```text
14820 @ 0x43f2a0 0x40b8c5 0x8a1f32 ...
#	0x8a1f31	app/search.fetchWithTimeout.func1+0x51	/src/search/client.go:42
```

一万四千多个 goroutine 全挂在第 42 行的 `ch <- res` 上，证据确凿。

### 顺带排查的 `time.After` 陷阱

在同一个服务里，顺手查另一段循环监听的代码时，还揪出一个经典小坑：在 `for { select { case <-time.After(3 * time.Second): ... } }` 里，如果另一条高吞吐的 channel 分支每秒触发几千次，每次循环都会新建一个 3 秒后才到期的 Timer。虽然 Go 1.23 之后优化了未引用 Timer 的 GC 回收，但在旧版本 runtime 里或者高并发短周期下，还是直接复用 `time.NewTimer` + `Reset` 更稳妥。

## 修复与工程防线

把上面的泄漏修掉只需要两步，但缺一不可：

```go
// 修复版本：1. channel 设容量 1；2. 把 ctx 透传进下游调用，尽早中止无效计算
func fetchWithTimeout(ctx context.Context, query string) (*Result, error) {
	ch := make(chan *Result, 1) // 关键：容量为 1，写完即退，不依赖接收方在线
	go func() {
		res := slowBackendCallWithContext(ctx, query)
		ch <- res
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		return res, nil
	}
}
```

这里有两个容易被忽略的细节：
1. 仅仅把 `ch` 改成容量 1 只能保证 `ch <- res` 不阻塞，但如果 `slowBackendCall` 本身不响应 `ctx.Done()`，下游白算 10 秒的 CPU 和连接依然被浪费了。所以必须把 `ctx` 往最底层透传，超时传递的链路治理细节另见 [gRPC 超时传递与重试风暴](./gRPC超时传递与重试风暴.md)。
2. 我们在单元测试里引入了 `go.uber.org/goleak`，在关键并发包的 `TestMain` 里统一加上 `goleak.VerifyTestMain(m)`。只要有人写出漏关 channel 或忘停 ticker 的代码，CI 阶段直接红灯拦住，不再留到线上靠 `pprof` 救火。
