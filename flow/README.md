[English](README_en.md) | [中文](README.md)

# flow

`github.com/Luo-root/pulse/flow` 提供工作流类型、依赖声明、节点读写、执行控制和结果查询。使用根包 `pulse` 的 `New`、`NewNode`、`NewKey`、`NewPort`、`NewRegistry` 创建对象，再用 `flow` 或对象方法完成装配和运行。

在应用模块中执行 `go doc github.com/Luo-root/pulse/flow Graph` 可查 `Add`、`Validate` 等方法。把 `Graph` 换成 `Execution`、`RunCtx` 或 `Stream` 即可查询对应类型。引擎定义与公开包通过别名共享同一个对象和方法集。 [错误判据](../fault/README.md) · [包边界](../docs/design/package-boundaries.md)

## 运行一次工作流

下面的程序声明一个整数入口和一个整数出口，装配节点，将 `21` 作为本轮输入。成功收尾后，`ReadOutput` 返回 `42`，槽状态为 `ready`。

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/Luo-root/pulse"
	"github.com/Luo-root/pulse/flow"
)

func main() {
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	g, err := pulse.New("double", "Double an input")
	if err != nil {
		return err
	}
	input := pulse.NewKey[int]("input")
	result := pulse.NewKey[int]("result")
	if err := g.DeclareInput(pulse.NewPort(input)); err != nil {
		return err
	}
	if err := g.DeclareOutput(pulse.NewPort(result)); err != nil {
		return err
	}
	node := pulse.NewNode("calculate", "Double the value", flow.Requires(input), flow.Provides(result), func(rc *flow.RunCtx) error {
		value, err := flow.Get(rc, input)
		if err != nil {
			return err
		}
		return flow.Set(rc, result, value*2)
	})
	if err := g.Add(node); err != nil {
		return err
	}

	var inputs flow.Inputs
	if err := flow.Seed(&inputs, input, 21); err != nil {
		return err
	}
	exec, err := g.NewExecution(ctx, inputs)
	if err != nil {
		return err
	}
	if err := exec.Start(); err != nil {
		return err
	}
	if err := exec.Wait(); err != nil {
		return err
	}
	value, state, err := flow.ReadOutput(exec, result)
	if err != nil {
		return err
	}
	if state != flow.SlotStateReady {
		return fmt.Errorf("result slot is %s", state)
	}
	fmt.Printf("result=%d\n", value)
	return nil
}
```

布局和端口属于 `Graph`，输入、槽位、取消与终态属于每次新建的 `Execution`。装配完后可调用 `Graph.Validate`，从报告读取 `Errors`、`Warnings`，或用 `Err()` 取得首个阻断错误。校验通过时封口定义树，`Execution.Start` 还会检查本轮的输入和执行条件。 [生命周期参考](../site/reference/lifecycle.md)

## 按错误选择重试

固定次数与间隔可直接用 `Retry` 或 `WithMessageRetry`。需要按错误停止、指数退避、间隔上限或随机抖动时，使用 `RetryPolicy`。`policy.Aspect()` 包住节点，`policy.MessageOption()` 传给 `HandleMessage` 或 `WithMessageHandling`。两个入口各自计算尝试次数，分别维护节点写集和消息确认。检查点执行支持固定间隔和 `MaxDelay`。 [重试示例与限制](../site/guide/retry-cancellation.md)

## 实现归属

| 能力 | 入口与实现 |
| --- | --- |
| 图定义和单次执行 | `Graph` 保存声明，`Execution` 管理单轮状态。`Graph.NewExecution` 创建执行，`Execution.Graph` 返回所属定义。校验报告和条件性告警由 `Validate` 返回。 [定义](../internal/engine/graph.go) · [校验计划](../internal/engine/validation_plan.go) · [执行](../internal/engine/execution.go) |
| 节点、键与端口 | `Node` 和 `RunCtx` 定义节点和读写边界。`Key[T]` 是节点及宿主调用使用的类型化键，`Port` 声明图的接线面，`Inputs` 提供本轮的值。 [节点](../internal/engine/node.go) · [键、端口和 Registry](../internal/engine/key.go) · [输入](../internal/engine/inputs.go) |
| 子图与组合 | `Sub` 挂载已有的图定义。`In`、`Out` 和 `Fix` 描述挂载点的绑定。`Join` 与 `FanOut` 组织批量输入及处理。 [子图](../internal/engine/sub.go) · [组合函数](../internal/engine/sugar.go) |
| 节点调度、切面、重试与取消 | `Aspect` 包裹节点执行。`Retry` 隔离失败尝试的引擎输出，`Timeout` 为内层执行设置协作式时限。节点运行和并发配额共用运行时入口。 [切面](../internal/engine/aspect.go) · [节点执行与配额](../internal/engine/execution_run.go) |
| 流与消息 | `Produce`、`Consume` 和 `Tee` 使用原生 channel。受管流通过 `OpenStream`、`Stream.Receive` 和 `Delivery.Ack` 或 `Nack` 传递与确认消息。宿主可在启动前用 `SubscribeStream` 登记读取组，节点可用 `HandleMessage` 处理交付及暂存写入。 [原生流](../internal/engine/stream.go) · [受管流](../internal/engine/managed_stream.go) · [交付](../internal/engine/managed_delivery.go) · [宿主订阅](../internal/engine/host_stream.go) · [消息处理](../internal/engine/stream_process.go) |
| 子执行与流收尾 | 子执行绑定实时流，成功后桥接普通输出。运行期流收尾处理读者与写者的终态。 [子执行](../internal/engine/execution_sub.go) · [流收尾](../internal/engine/execution_stream.go) |
| 节点和子图检查点 | 用 `WithExecCheckpoint` 提供 `CheckpointHooks`。持久化存储由集成方提供。 [检查点桥](../internal/engine/checkpoint.go) · [节点尝试](../internal/engine/checkpoint_run.go) · [恢复与值校验](../internal/engine/checkpoint_restore.go) · [子图作用域](../internal/engine/checkpoint_sub.go) |
| 受管流检查点 | `CheckpointStreamHooks` 提供受管流的持久化边界。 [协议与记录](../internal/engine/checkpoint_stream.go) · [共享 Open 与端点恢复](../internal/engine/checkpoint_stream_open.go) · [发送、确认与收尾](../internal/engine/checkpoint_stream_io.go) · [消息尝试与提交](../internal/engine/checkpoint_message.go) |
| 事件与查询 | `Observer` 接收生命周期事件，`AspectObserver` 接收切面事件。`Graph.Topology` 提供静态图，`Topology.Mermaid` 可将其渲染为 Mermaid。`Execution.Snapshot` 读取进度，`ReadOutput` 读取声明出口。 [事件](../internal/engine/observer.go) · [拓扑](../internal/engine/topology.go) · [渲染](../internal/engine/mermaid.go) · [快照与输出](../internal/engine/snapshot.go) |

## 复用工作协程

普通节点数量远多于并发额度时，可以让就绪的节点依次使用本次执行的工作协程。下面的执行最多同时运行 4 个业务回调。图已声明正数 `WithMaxRunning` 时，调用方只需传 `flow.WithExecWorkerReuse()`。

```go
err := g.Run(ctx, inputs, flow.WithExecMaxRunning(4), flow.WithExecWorkerReuse())
```

`Graph.NewExecution` 接受同一组选项。每个 `FanOut` 分片都有自己的 `RunCtx`、输出和终态。把 `pprof` 标签放到传入的 `ctx` 上，工作协程每次进入普通节点都会恢复这些标签。依赖独立协程或线程绑定的业务使用默认启动方式。

子图继承复用选项。挂载步骤、带切面的节点和流参与者各自启动。启用观察者、图级切面、检查点或无限额度的执行逐节点启动。`WithExecWaitTracking` 可以与复用同时开启。[执行条件与收尾](../site/reference/lifecycle.md) · [调度实现](../internal/engine/dispatch.go)

## 定位执行等待

创建执行时传入 `flow.WithExecWaitTracking()`，从 `exec.Snapshot().Waits` 查看当前等待。每项包含 `NodeID`、`Reason`、`Target` 和 `Since`。例如 `running` 节点的 `stream_capacity` 表示正等待发送容量。子执行继承设置，通过 `Child.Snapshot()` 查看相应挂载位置。默认关闭跟踪。[等待原因与边界](../site/guide/observability.md)

## 动态装配与类型身份

`KeyRef` 是键引用的公开别名，引用内容由引擎维护。用 `Requires` 和 `Provides` 从类型化键生成依赖列表，或用 `Registry.ResolveKey` 和 `Registry.KeyRefs` 解析动态声明。有效的引用可传给 `PortRef`、`InRef` 和 `OutRef`。零值引用不能声明端口。

动态装配的普通出口可用 `port.Read(e)` 读取，返回 `(any, SlotState, error)`。端口按执行所属图的出口名和真实类型匹配，与 `ReadOutput` 共用权限与终态检查。成功收尾后先看状态，`ready` 的值可以是 `nil`，`skipped` 和 `pending` 返回 `nil`。`port.IsStream()` 识别声明为受管流或原生 channel 的端口，受管流须在启动前调用 `SubscribeStream` 登记宿主读取组。 [YAML 装配示例](../site/guide/assembly.md)

`Registry.TypeTagOf` 与 Go 图的 `KeyShape.Type` 使用相同的标签。比如 `flow.Site` 和 `flow.Stream[int]` 的标签分别为 `pulse.Site` 和 `pulse.Stream[int]`。这些标签与 Go 的导入别名、运行时定义路径相互独立。 [迁移说明](../site/reference/migration.md) · [Go API 文档](https://pkg.go.dev/github.com/Luo-root/pulse/flow)
