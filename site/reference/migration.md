# 迁移指南

**这次升级会影响源码编译。** `core/flow` 和 `core/errors` 已移除。根包 `pulse` 只导出 `New`、`NewNode`、`NewKey`、`NewPort`、`NewRegistry`。升级时同步修改应用、测试和依赖这些入口的扩展包。 [安装与版本](../guide/installation.md) · [发布记录](https://github.com/Luo-root/pulse/releases)

## 核对执行行为

以下行为变更按 0.x 次版本交付。升级时检查选项构造、取消时机和错误分支。

| 场景 | 迁移办法 |
| --- | --- |
| 选项复用 | `WithAspects`、`WithExecAspects` 和 `WithStreamAspects` 都在创建选项时复制切面列表。改动原切片后应重新创建选项。图构造器会忽略 `nil` 选项。 |
| 已取消的宿主 | 进入节点业务、接纳新流操作前会复核原始宿主的取消状态，包括排队后。已经取得的交付按原协议处理。成功 `Wait` 后可继续用有效的读取上下文取得 `io.EOF`。 |
| 受管流 | 把 `WithStreamSource` 从 `ConsumeStream` 移到 `ProduceStream`、`TeeStream` 或 `OpenStream`。检查点模式下，`TeeStream` 使用默认来源时应省略此选项，显式配置须给出非空 ID。启动前订阅未声明或类型不符的出口，用 `errors.Is(err, fault.ErrUndeclared)` 判断。 |
| 重试与观测 | 业务错误的 `Is`、`As` 或 `Unwrap` 在引擎检查时触发 panic 会终止重试。修正出错的方法。开启观察和关闭观察时采用相同的判定。 |

## 对照公开入口

| 现有代码 | 迁移目标 | 用途 |
| --- | --- | --- |
| `core/flow` 中的 `New`、`NewNode`、`NewKey`、`NewPort`、`NewRegistry` | `github.com/Luo-root/pulse` | 创建图、节点、键、端口和注册表 |
| `pulse.Get`、`pulse.Set`、`pulse.Graph`、`pulse.Node`、`pulse.Key`、`pulse.RunCtx` | `github.com/Luo-root/pulse/flow` | 节点读写与公开类型 |
| `core/flow` 的其他入口，或更早根包里的同名工作流 API | `github.com/Luo-root/pulse/flow` | 依赖声明、输入、运行、结果、流和检查点 |
| `core/errors` 或更早根包里的错误契约 | `github.com/Luo-root/pulse/fault` | 哨兵、错误类型和原因判据 |
| `observe`、`yaml` | 原导入路径 | 观测记录与声明式装配 |

旧 `core/flow` 的默认包名也是 `pulse`。先检查文件的导入路径，再按用途调整调用。例如，用 `pulse.NewKey[int]` 创建键，在函数签名里写 `flow.Key[int]`，在节点回调里用 `flow.Get` 和 `flow.Set`。`Add`、`Validate`、`NewExecution` 属于 `Graph`，`Start` 和 `Wait` 属于 `Execution`。 [完整示例](../guide/quickstart.md)

如果编译器仍报告找不到旧包，检查报错的导入链。使用 Durable 时，根模块和启用的存储或分布式子模块都需要使用新入口。在各应用模块内运行 `go list -m all` 确认实际版本，再运行 `go test ./...`。

在应用模块内用 `go doc github.com/Luo-root/pulse/flow Graph` 查看 `Graph` 的方法签名和说明。Go 对别名的单方法查询有限制，查询类型名可以直接读到随公开包同步的 `Add` 和 `Validate` 契约。 [flow 包参考](../packages/flow/)

## 迁移至共享错误包

用 `errors.Is(err, fault.ErrSkipped)` 匹配跳过哨兵，用 `errors.As` 提取 `*fault.SkipError` 或 `*fault.CheckpointError`。`fault.NoValue` 创建节点级跳过信号。完整的哨兵、结构化错误及其适用范围见 [fault 包参考](../packages/fault/)。

早期根包的可赋值哨兵现为带 `Error()` 方法的常量。应用业务错误应独立定义。直接把哨兵编码为 JSON 或 YAML 时，结果从空对象变为错误字符串，影响例如直接编码的 `Snapshot().Graph.Err` 和 `observe.Record.Err`。需要固定格式时请显式定义应用的错误字段。内置 `SlogSink` 和 `LineSink` 使用错误文本。

## 类型标签与历史记录

迁移只改 Go 导入和调用。持久化类型标签中的历史路径参与定义指纹计算。请保留 YAML 和存储记录中的原值。

1. **检查 YAML。** 使用 `reg.TypeTagOf(name)` 生成 `requires[].type`、`provides[].type` 和 `seeds[].key.type`。例如 `flow.Site` 的标签为 `pulse.Site`，`flow.Stream[int]` 为 `pulse.Stream[int]`，`fault.CheckpointError` 为 `errors.CheckpointError`。应用泛型 `Payload[flow.Site]` 的类型参数仍可含 `github.com/Luo-root/pulse/core/flow.Site`。登记表按键的真实类型识别已知旧拼写。给同一个键和相连端口统一使用同一标签，再通过 `yaml.Load` 核对实际登记表。`yaml.Analyze` 使用文档中的标签做静态分析。
2. **检查反射和编码。** 方法和赋值沿用同一类型身份。`reflect.Type.PkgPath()` 指向类型的定义包，`reflect.Type.String()` 也可能与稳定标签不同。若宿主使用 Gob 对接口值编码，按实际落盘的名字显式注册。例如，旧数据中使用了根包名时，读写端使用 `gob.RegisterName("github.com/Luo-root/pulse.Site", flow.Site{})`。Gob 的注册表由进程共享，同一类型登记多个名字会 panic。
3. **检查 Durable 恢复。** 在记录副本上用配对的 Durable 验证 `Resume`、续写和回退。保留旧二进制、配置、业务版本、Codec ID 和版本。旧运行续写时保留原定义摘要。新建运行使用稳定标签计算定义指纹，回退目标须能识别这份指纹。真实拓扑或 Codec 变化仍会触发 `durable.ErrConflict`。分布式任务按原路由匹配 Worker。 [历史记录兼容范围](https://github.com/Luo-root/pulse-durable/issues/163)

## 迁移至校验报告

`(*Graph).Validate()` 返回 `flow.ValidationReport`。`Errors` 列出阻止定义通过校验的错误，`Warnings` 列出依赖运行条件的风险。仅有告警时，校验成功并封闭整棵定义树。`Err()` 返回第一个错误，`Errors` 为空时返回 `nil`。依赖 `Validate` 作为 `func() error` 的调用可用闭包返回 `g.Validate().Err()`。

```go
report := g.Validate()
for _, warning := range report.Warnings {
    log.Print(warning)
}
if err := report.Err(); err != nil {
    return err
}
```

## 节点语法糖增加说明参数

`Join`、`FanOut`、`Produce`、`Consume`、`Tee` 现在统一在 `g, id` 后接 `description string`。已有调用在节点 ID 后补业务说明或 `""`，原来的后续参数整体右移一位；回调、切面和流选项的含义不变。

```go
Join(g, id, description, ins, out, fn, aspects...)
FanOut(g, id, description, in, outs, fn, aspects...)
Produce(g, id, description, out, fn, opts...)
Consume(g, id, description, in, fn, opts...)
Tee(g, id, description, in, outs, opts...)
```

这些是参数形状示意。`FanOut` 的所有 worker 使用同一份说明，仍以原有的 `id-1` 至 `id-N` 区分。说明只作为静态元数据出现在 Topology / Snapshot；没有运行时 Setter。

## 流节点增加本地切面选项

`Produce`、`Consume`、`Tee` 统一通过 `WithStreamAspects(aspects ...Aspect) StreamOption` 配置本节点的切面。Produce/Tee 可与已有 `WithBuffer` 混用；Consume 新增 `opts ...StreamOption`，原有不传选项的直接调用仍可用。若把实例化后的 Consume 函数存为固定函数类型，需将函数类型同步改为带可变 StreamOption，或通过包装函数适配。

多次 `WithStreamAspects` 按声明顺序追加；图级、执行级切面依次在本地切面之外。选项创建时复制切片，每次应用与节点装配继续隔离；选项可复用，切面闭包内的业务状态仍由调用方同步。空配置合法，nil StreamOption 忽略。

Consume 不创建发送缓冲，正数 `WithBuffer` 会在装配时返回错误且不留下节点；零和负数沿用不改变配置的规则。节点级 Timeout 覆盖等输入、收发及回调，到期取消后等待内层退出，流被截断仍是本次执行失败。Produce/Tee 的 Retry 写暂存拒绝保留；Consume 的整节点 Retry 不能倒带或重放已消费元素。完整示例见[流式处理](../guide/streams.md)。

## 受管流、实时 Sub 与增量恢复

| 迁移位置 | 原生兼容行为 | 当前受管契约 |
|---|---|---|
| 键与糖 | Key[<-chan T]、Produce/Consume/Tee 保留 | Key[Stream[T]]、ProduceStream/ConsumeStream/TeeStream，均在 id 后接 description |
| 读取 | 收到即离开 channel，无确认 | Receive 得 Delivery，显式 Ack 释放总在途容量，Nack 同序重投 |
| 缓冲与额度 | 默认无缓冲、整段持额、保守容量检查 | 默认总在途 1，受管等待让额，业务继续前取回，纯受管 pipeline 额度 1 可推进 |
| 重试 | 无自动倒带或消息可靠性 | 有限 HandleMessage；渐进 SendAt 按显式来源游标续读 |
| Sub | 旧文档描述统一等待桥回 | In 稳定绑定可 pending；Stream/原生 channel Out 提前绑定；普通 Out 等 child.Wait 成功 |
| 宿主 | ReadOutput 仅 Wait 后读取 | 实时用 SubscribeStream，NewExecution 后、Start 前登记，必须消费 Ack 或 Stop |
| 检查点 | 原生和嵌套 channel 仍拒绝 | 普通四 hooks 保持合法，可选完整六项 StreamHooks，消息与 descriptor 分开记录 |

旧流糖支持 WithStreamAspects，但拒绝 WithStreamSource/WithMessageHandling，不会静默升级可靠性。ConsumeStream 正 WithBuffer 拒绝，ProduceStream 拒绝非空消息处理配置。用 WithMessageHandling 给受管消费/Tee 配有限尝试；失败成果不发布，闭包和副作用不回滚。

Sub 无整体输入门，全入口 skip 仍创建 child，独立自产分支可运行。普通 Retry 拒绝实际外接流，沿嵌套绑定可证明缺失的路径仍正常；完整有限内部流水线仅桥普通值才可整体重试。completed 流多个 Out 别名共用恢复账，不重跑来源体，先重建 Done 与尾部；active 来源没有续读承诺则拒绝恢复。宿主订阅使透传 inlet 成本轮必需输入，要 Seed/SkipSeed；Wait 不替宿主排空。完整程序见[流指南](../guide/streams.md)，持久集成边界见[检查点](./checkpoint.md)。存储与进程恢复由 Durable 提供。

## 先迁移对象职责

| 关注点 | 迁移前 | 当前用法 |
|---|---|---|
| Graph | 一次运行的定义、槽位、上下文与错误 | 可复用的静态定义 |
| 上下文 | 创建图时绑定 | 创建 Execution 或调用 Run 时传入 |
| 外部数据 | 写入图对象 | 先声明入口，再写本次 Inputs |
| 运行控制 | Graph 承担启动、等待与错误 | Execution 承担 Start、Wait、Err、Cancel |
| 重复运行 | 为下一轮重建运行对象 | 同一 Graph 创建多个 Execution |
| 观察回调 | 以图 ID 标识 | Site 的 Graph、Execution、Path 三个维度 |

不要给定义添加 Reset 或缓存上次 Execution。需要保存跨运行状态时由业务宿主管理，不能让它隐式进入 Graph 的运行槽位。

## 当前入口写法

导入 `github.com/Luo-root/pulse` 和 `github.com/Luo-root/pulse/flow`，把以下片段放在返回 `error` 的装配函数内。说明字段可以传入空字符串。

```go
request := pulse.NewKey[string]("request")
result := pulse.NewKey[string]("result")
g, err := pulse.New("migration-demo", "可复用处理流程")
if err != nil {
	return err
}
if err := g.DeclareInput(pulse.NewPort(request)); err != nil {
	return err
}
if err := g.DeclareOutput(pulse.NewPort(result)); err != nil {
	return err
}
if err := g.Add(pulse.NewNode("copy", "转送请求",
	flow.Requires(request), flow.Provides(result),
	func(rc *flow.RunCtx) error {
		value, err := flow.Get(rc, request)
		if err != nil {
			return err
		}
		return flow.Set(rc, result, value)
	})); err != nil {
	return err
}
var in flow.Inputs
if err := flow.Seed(&in, request, "hello"); err != nil {
	return err
}
```

不需要结果句柄时，用 `g.Run(ctx, in)` 并处理返回错误。需要结果或进度时，创建新的 Execution，成功 Start 后 Wait，再调用 `flow.ReadOutput(e, result)`。完整运行片段见[输入与输出](../guide/inputs-outputs.md)。

Seed、SkipSeed 和按名称提供输入的两个入口，其第一个参数都改为 Inputs 的地址。端口声明属于定义，值属于本次输入；必需入口漏值会在 NewExecution/Start 报出，而不是等待超时。零键、重复输入和 nil 接口值也会明确拒绝。

## 迁移拓扑与子图

装配完成后 Validate 成功会封闭整棵子树，成功 Start 也会封闭。将原来“运行前还可能继续追加”的声明放在首次成功校验之前。查询结构与问题时用 Topology，而不是依靠校验后继续改定义。

子图使用 `Sub` 挂载现成定义，提供 ID、说明、绑定与 child；接口必须是 DeclareInput/DeclareOutput 端口。父值通过 In 进入，子值通过 Out 桥回；每处固定输入通过 Fix/FixSkip 提供。每次运行和每处挂载都有独立子执行，取消自动从父节点上下文派生。

子图应在装配期构建为静态子树；每次运行的值通过输入端口传入，不保存在子图定义中。

## 迁移观测、结果与重试

`WithMessageRetry` 与 `RetryPolicy.MessageOption()` 收到带有引擎取消来源的错误或错误检查异常时，立即停止本地重试并保留失败。即使经 `%w` 包装，这两类错误也会跳过 `RetryIf`。原先消息路径可能再次调用业务并确认交付。独立 RPC 超时仍可按策略重试。

`flow.Snapshot` 增加了 `Waits` 字段。手工构造快照请使用具名字段，如 `flow.Snapshot{Graph: graph, Nodes: nodes}`。直接序列化整个快照会多出该字段。运行时通过 `flow.WithExecWaitTracking()` 选择开启等待跟踪。

多层挂载的 `Site.Execution` 现在每层只追加当前步骤与序号。例如 `root#1/a#2/a/b#3` 变为 `root#1/a#2/b#3`。日志和指标按执行 ID 区分实例，挂载位置直接读取 `Site.Path`（此例为 `a/b`）。持久运行按 Durable 的 RunID 关联。

自定义 Observer 的每个回调接收 Site。记录中保留 Execution 与非空 Path，不能只按 Graph 汇总并发运行。宿主每次运行应使用新的 TraceID；通过 WithExecObserver 给本次运行覆盖配置更适合复用定义。

快照位于 Execution，且不包含业务值。静态结构位于 Topology；状态 Mermaid 在 Topology 上传入 WithMermaidSnapshot。宿主结果只读取声明出口，先判断 error，再区分 ready、skipped 和可选透传 pending。跟踪过开发期含值快照的调用方应迁移到 ReadOutput。

Retry 的失败尝试输出现在先暂存并丢弃，下游看不到失败版本。成功或正常跳过才提交。自定义切面反复调用 next 不再是合法重试，应使用内置 Retry。错误链含 CheckpointError 时立即停止，即使本图未启用检查点也一样；未确认的可靠操作可能已经生效。外部副作用仍由业务自行保证幂等，详见[重试、超时与取消](../guide/retry-cancellation.md)。

已有 Observer 无需增加方法；需要切面事实时，实现可选 AspectObserver，或使用 RecordObserver 自动接收 Retry/Timeout 记录。原五种生命周期回调次数不变。独立 RPC 的 context 错误仍是失败，返回后的本层 Cancel 清理不会把它改记为取消；阶段与归因见[观测指南](../guide/observability.md)。

Timeout 在到期后取消内层并等待体退出。原来依赖“时限到达即函数强制返回”的业务，需要将阻塞操作改为响应 rc.Context，并确保节点返回前结束自身工作。

## 文本日志的 Unicode 与 UTF-8 引号规则

`observe.AppendTextValue` 现在按 slog.TextHandler 的口径检查非 ASCII 文本：Unicode 空白、不可打印字符和非法 UTF-8 会触发 Go 字符串引号与转义。例如，含 U+0085、U+009B、U+2028 或 U+00A0 的 `a…b` 会加引号并转义该字符，字节 FF 编码为 `\xff`。合法的替换字符 U+FFFD 也会保守地触发引号；普通中文和可打印 emoji 保持原样。

这条规则同时用于属性键与字符串值、source、host、error、trace，以及调用这些原语的宿主渲染器。内置 LineSink 与 AppendTextValue / AppendAttrs / AppendAttrsExcept 的相应片段保持逐字节一致。解析文本日志或比较固定输出的调用方，应更新包含这些输入的预期值，并按 Go 字符串字面量解码带引号的字段。

## 迁移 YAML 与恢复集成

`yaml.Document` 新增 `Outputs`，`yaml.LoadOptions` 新增 `AllowedOutputs`。按位置构造这两种结构体的 Go 代码需要改用具名字段，例如 `yaml.LoadOptions{GraphID: "report"}`。旧文档可以继续由宿主手动声明出口。采用根层 `outputs` 前先升级加载器并配置宿主允许的端口，旧加载器会拒绝未知字段。回退时先恢复原配置与手动声明。 [装配示例](../guide/assembly.md)

YAML Load 返回定义和 SeedPlan，装配选项不绑定执行上下文。每次运行调用 plan.Inputs，再把 ctx 与 Inputs 传给运行入口。根图补充声明应在 Validate 前完成。

Analyze 接收 YAML 字节与 LoadOptions，不需要 Registry；类型只是文档标签，仍需 Load 和 Inputs 核对真实类型与值。运行中的观察者与 per-run 配置通过定义或 Execution 入口安装，不能依赖声明预览执行这些回调。

Load 与 Analyze 现在拒绝未知配置字段和额外 YAML 文档。将自定义业务数据放在 `from.value` 中，或由自定义 `from.kind` 的宿主 resolver 解释；不要把它作为配置结构上的未知字段。多份文档应分别调用入口，不能再依赖只读取第一份的旧行为。

恢复集成使用显式 WithExecCheckpoint 与 RestoreNodes；Snapshot 不承担持久恢复。稳定 RunID、版本、Codec、存储与所有权属于 Durable。普通执行不必提供可靠钩子，参考[检查点](./checkpoint.md)。

## 升级后验证

1. 编译所有调用点，确认上下文、说明字段、输入地址和执行句柄已经迁移。
2. 为正常值、正常跳过、真实失败和取消分别验证业务结果。
3. 用同一定义运行两次，并测试并发运行或多处子图挂载中的业务闭包状态。
4. 检查 Retry 失败写入是否不再可见，以及外部操作的幂等边界。
5. 同步更新中英文说明和可复制示例，运行项目测试。

仅编译通过不能验证跳过和失败被正确区分，也不能证明共享业务对象并发安全。遇到运行失败，先对照[错误参考](./errors.md)，再检查[生命周期](./lifecycle.md)中的启动和收尾条件。

## 下一步

按[使用指南](../guide/orchestration.md)更新具体主题。查看实现或历史设计时，以本页版本范围区分已发布 API、当前开发实现与后续计划，不要将计划当作可调用能力。
