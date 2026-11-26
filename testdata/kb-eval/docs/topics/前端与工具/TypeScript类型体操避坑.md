---
created: 2025-03-14
updated: 2025-11-02
summary: 记录在大型 TypeScript 项目中控制类型复杂度、规避分布式条件类型与递归实例化爆炸的实用经验，强调“类型服务于约束而非炫技”。
---

# TypeScript 类型体操避坑

写业务代码和工具库时，很容易掉进“把一切运行期逻辑都在类型层再实现一遍”的陷阱。类型系统确实图灵完备，但 `tsc` 的类型检查器并不是为了跑复杂算法设计的，一旦超出甜蜜点，IDE 补全卡顿、CI 内存飙升、报错信息堆成几十行天书，维护成本反而高于手写少量重复类型。

## 分布式条件类型与隐式展开

最常见的坑是裸类型参数触发分布式条件类型（Distributive Conditional Types）。写 `type ToArray<T> = T extends any ? T[] : never` 时，传入 `string | number` 会得到 `string[] | number[]`，而不是 `(string | number)[]`。

想阻止分发，必须用元组把两边包起来：

```ts
type ToArrayNonDist<T> = [T] extends [any] ? T[] : never;
```

另一个经常被忽略的副作用是 `boolean` 本质上是 `true | false` 的联合类型。如果你对 `T` 做了条件分发，哪怕只传入一个 `boolean`，条件分支也会分别对 `true` 和 `false` 各求值一次再合并。搭配递归模板字面量类型时，联合类型只要有两三个成员，笛卡尔积就能瞬间把类型数量撑爆。

## 递归深度与 `tsc` 性能瓶颈

`tsc` 对尾递归条件类型有专门的优化（深度上限可到 1000 层），但只要递归调用外面套了任何一层包装（比如模板字面量拼接或交叉类型），就不再满足尾递归条件，50 层左右就会直接报 `Type instantiation is excessively deep and possibly infinite`。

排查类型检查慢，最直接的办法不是猜，而是跑一次 trace：

```bash
npx tsc --noEmit --generateTrace ./ts-trace
npx @typescript/analyze-trace ./ts-trace
```

实战里遇到过几次 `tsc` 吃满 4GB 内存的案例，最后定位出来都是同一个模式：一个核心响应对象用了多层 `DeepPartial<DeepReadonly<...>>` 叠 `Omit`，而 `Omit` 会破坏原有的同态映射（homomorphic mapped type）并强制展开所有属性。

几点能立刻见效的克制原则：
- **优先用 `interface extends` 而不是 `&` 交叉类型**：`interface` 的继承关系会被 `tsc` 缓存，而交叉类型在每次比较时往往需要重新展平。
- **导出的公共函数显式标注返回类型**：让 `tsc` 在模块边界停下来，不要把内部复杂的推断类型一路透传到所有调用方。
- **少用字符串解析类体操**：像用类型解析 URL query 或 SQL 语句，demo 看着很酷，真放进 500 个文件的仓库里，改一个字 VS Code 要转 3 秒。

## 类型检查与构建解耦

现在前端工程里构建器基本都用 esbuild / SWC 直接剥离类型（参考 [Vite 冷启动与构建优化](Vite冷启动与构建优化.md)），这带来一个隐蔽问题：开发期 `vite dev` 不会报类型错，甚至能把不合法的 `const enum` 或 `isolatedModules` 违规代码跑起来，直到提 PR 跑 CI 才炸。

因此项目初始化时一定要把 `isolatedModules: true` 和 `verbatimModuleSyntax: true` 打开，强制类型导入写成 `import type`，避免编译产物里残留空导入或循环依赖；同时在编辑器里依赖 TS Server 实时提示，CI 里单独跑 `tsc --noEmit` 兜底，不要指望打包器替你做类型守门。
