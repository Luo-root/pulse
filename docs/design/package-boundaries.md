# 包边界与对象模型

从 [flow 的完整用例](../../flow/README.md) 可以跑通一次计算。本文解释公开名称归属、实现位置和扩展边界。[执行模型](pulse.md) 讨论一次运行中的数据、错误和取消。[检查点](checkpoint.md) 讨论跨进程恢复。[系统分工](workflow-foundation.md) 讨论宿主、Pulse 与 Durable 如何协作。

## 读代码的起点

一张图可以同时服务多次请求。节点声明要读写哪些键，引擎根据这些声明推导依赖。每次请求都创建独立执行，持有这次的输入、槽、取消域和结果。因此，改接线时从 `Graph` 看起，排查一次运行时从 `Execution` 看起。

| 开发任务 | 对外入口 | 规则的维护位置 |
| --- | --- | --- |
| 创建图、节点、键、端口或注册表 | `pulse.New`、`NewNode`、`NewKey`、`NewPort`、`NewRegistry` | [根包](../../pulse.go) 声明签名，引擎在类型定义处初始化私有字段 |
| 声明输入和依赖 | `flow.Requires`、`Provides`、`Deps`、`Seed`、`Registry` | [键与端口](../../internal/engine/key.go)、[本次输入](../../internal/engine/inputs.go) |
| 装配、校验和复用子图 | `Graph.Add`、`DeclareInput`、`DeclareOutput`、`Validate`、`flow.Sub` | [图](../../internal/engine/graph.go)、[校验计划](../../internal/engine/validation_plan.go)、[挂载](../../internal/engine/sub.go) |
| 创建执行、启动、取消和收尾 | `Graph.NewExecution`、`Execution.Start`、`Cancel`、`Wait` | [执行](../../internal/engine/execution.go)、[节点调度](../../internal/engine/execution_run.go) |
| 按输入派发并复用工作协程 | `flow.WithExecWorkerReuse` | [读者索引](../../internal/engine/dispatch_plan.go)、[派发与收尾](../../internal/engine/dispatch.go)、[就绪队列](../../internal/engine/scheduler/README.md) |
| 节点读写和失败重试 | `flow.Get`、`Set`、`Skip`、`Retry`、`Timeout` | [节点](../../internal/engine/node.go)、[槽与尝试写集](../../internal/engine/slot.go)、[切面](../../internal/engine/aspect.go) |
| 消费消息或观察终态 | `Stream.Receive`、`Delivery.Ack`、`flow.HandleMessage` | [受管流](../../internal/engine/managed_stream.go)、[交付](../../internal/engine/managed_delivery.go)、[消息处理](../../internal/engine/stream_process.go) |
| 观察结构、状态和结果 | `Graph.Topology`、`Execution.Snapshot`、`flow.ReadOutput` | [静态拓扑](../../internal/engine/topology.go)、[运行视图](../../internal/engine/snapshot.go) |
| 记录事件、解析配置、匹配错误 | `observe`、`yaml`、`fault` | [记录和输出](../../observe/README.md)、[声明式装配](../../yaml/README.md)、[错误契约](../../fault/README.md) |

## 依赖方向

箭头从导入方指向其直接依赖。图中列出正式包的模块内依赖，YAML 还使用 `gopkg.in/yaml.v3`。

```mermaid
flowchart LR
    yaml --> pulse
    yaml --> flow
    yaml --> fault
    observe --> flow
    pulse --> flow
    pulse --> engine[internal/engine]
    flow --> engine
    engine --> fault
    engine --> scheduler[internal/engine/scheduler]
```

`Graph.NewExecution` 返回 `*Execution`，`Execution.Graph` 又返回 `*Graph`。节点读写、挂载、流和检查点还共享槽位与写集。把这组实现放在同一 Go 包，可以在类型所在处维护私有约束，也能避免相互导入。包内按状态归属拆文件，应用经公开包访问。

`scheduler` 只处理下标、输入计数和派发位置。`engine` 掌握槽位首次发布、节点调用与取消边界，负责把就绪下标交给现有节点入口。每个 `Execution` 持有自己的队列，只有封口图上的静态读者索引可以共享。

根包只提供五个正式构造器。调用方用 `pulse.NewKey[int]` 创建键，类型写成 `flow.Key[int]`。同一个键直接传给 `flow.Requires` 和 `flow.Get`。别名具有相同的类型身份和方法集，接收者调用直接使用引擎实现。`Graph.NewExecution` 依赖已装配的图，属于图的方法。`observe.NewLineSink` 负责记录输出，归观测包。

`fault` 只依赖标准库。调用点为错误补充操作上下文并保留错误链。`errors.Is` 判断是否包含某个原因，`errors.As` 取得结构化信息。引擎结合全部原因及当前取消域决定是否跳过、重试或锁存可靠失败。存储错误的分类由 Durable 维护。

## 状态的所有者

| 对象 | 生命周期 | 持有的状态 |
| --- | --- | --- |
| `Graph`、`Node`、`Key` | 从声明到最后一次使用 | 节点、端口、默认策略和封口后的只读计划 |
| `Inputs` | 一次装配输入 | 本次入口的值或显式跳过 |
| `Execution` | 从创建到 `Wait` 收尾 | 槽、节点进度、子执行、取消和终态 |
| `RunCtx` | 一次节点回调或派生作用域 | 访问权限、有效上下文、当前尝试的写入目标 |
| `Stream`、`Delivery` | 一个读取组或一次交付 | 消息、序列、确认与停止状态 |
| `Site` | 一个执行位置 | 定义 ID、执行 ID 和挂载路径 |

管理状态的对象负责它的转换。复用节点闭包时，闭包捕获的计数器、缓存等仍由应用同步。槽传递 Go 值，指针、切片底层数组和 map 可能共享。冻结定义只保护图的内部结构。

## 设计一致性

新增能力或调整已有行为时，用同一组业务输入在相关入口之间做对照。每条原则都对应一个可以复核的问题。

| 原则 | 评审时如何验证 |
| --- | --- |
| 一个概念有一个明确的职责归属 | 按上表定位状态所有者。复用定义、再次执行和多处挂载时，检查状态是否只在所属生命周期内共享。 |
| 同一种操作遵循同一套使用习惯 | 对照构造选项的生效时机、空选项、错误身份和返回值。图、执行、流节点的切面选项都在创建时复制列表。 |
| 同一条业务规则只有一个权威实现 | 普通流和可靠流共用收尾判定。在相同的多出口失败下核对错误优先级，单独检查可靠提交时序。 |
| 专项能力通过组合已有基础能力实现 | YAML 负责解析声明并调用图与端口接口。用同一组接线在 Go 和 YAML 中验证合法透传与来源冲突。 |
| 观测、诊断和配置遵守执行契约 | 分别关闭观察、安装空观察者和记录观察者，对照业务调用次数、提交结果与终态。拓扑边表示键的来源，下游可在直接写入后先于上游完成。 |

## 维护公开契约

1. 在类型定义处改实现和注释，在所属包补充相应行为测试。运行 `go generate .` 将引擎中的公开声明、方法签名及说明同步到 `flow/api.go`。
2. 使用 `go doc ./flow Graph` 按类型查阅方法。Go 对别名的单方法查询有限制，完整索引也可在 [API 清单](../../testdata/api.golden) 中检索。
3. 运行 `go run ./scripts/genfacade.go -check` 和 `go run ./scripts/checkapi.go`。前者检查生成结果，后者从编译器读取导出数据，检查根包只公开五个构造器，并逐项核对所有公开包的 API。只有经过评审的公开变化才运行 `go run ./scripts/checkapi.go -update`，逐项检查清单差异。
4. 从[仓外调用测试](../../tests/flow_facade_test.go)检查图装配、受管流、错误匹配、观测与 YAML 的组合用法，运行 `go test -race -count=1 ./...`。修改包说明时同步中英文 README，站点构建从它们生成参考页。

旧路径、反射差异、类型标签与历史数据回退步骤集中在[迁移指南](../../site/reference/migration.md)。具体实施记录与基准见 [#593](https://github.com/Luo-root/pulse/issues/593)。
