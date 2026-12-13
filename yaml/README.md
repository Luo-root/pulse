[English](README_en.md) | [中文](README.md)

# yaml

`github.com/Luo-root/pulse/yaml` 将 YAML 文档装配为可重复运行的 `flow.Graph`，通过 `SeedPlan` 准备每次运行的输入并列出文档获准的出口，也提供独立于宿主注册表的静态分析。 [声明式装图指南](https://luo-root.github.io/pulse/guide/assembly)

拓扑由 YAML 声明，宿主登记的具名工厂只提供节点执行体 `flow.RunFunc`，不返回 Node，不决定接线。本包提供 YAML 入口，没有单独的 JSON 入口。

本包用 `gopkg.in/yaml.v3` 解析配置，调用 `pulse` 的构造器和 `flow` 的装配接口，使用 `fault` 的共享错误。示例通过 `pulse.NewRegistry` 创建注册表，登记类型化键和节点运行函数。

## 安装

需要 Go 1.26.0 或更新版本。请按[安装说明](../site/guide/installation.md)选择相应的 Pulse 依赖。

## 完整示例

节点将输入 `21` 加倍，宿主在执行完成后读取结果。YAML 声明输入、节点接线和出口，Go 代码登记键与执行函数，并用 `AllowedOutputs` 授权导出 `output`。 [Go 入门示例](../site/guide/quickstart.md)

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/Luo-root/pulse"
	"github.com/Luo-root/pulse/flow"
	pulseyaml "github.com/Luo-root/pulse/yaml"
)

const document = `
version: 1
seeds:
  - key: {name: input, type: int}
    from: {value: 21}
nodes:
  - id: double
    uses: demo.double
    requires: [{name: input, type: int}]
    provides: [{name: output, type: int}]
outputs: [{name: output, type: int}]
`

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	input := pulse.NewKey[int]("input")
	output := pulse.NewKey[int]("output")
	reg := pulse.NewRegistry()
	for _, key := range flow.Keys(input, output) {
		if err := flow.RegisterKey(reg, key); err != nil {
			return err
		}
	}
	if err := reg.Register("demo.double", func(rc *flow.RunCtx) error {
		value, err := flow.Get(rc, input)
		if err != nil {
			return err
		}
		return flow.Set(rc, output, value*2)
	}); err != nil {
		return err
	}

	g, plan, err := pulseyaml.Load([]byte(document), reg, pulseyaml.LoadOptions{
		GraphID:        "double",
		AllowedOutputs: []flow.Port{pulse.NewPort(output)},
	})
	if err != nil {
		return err
	}
	in, err := plan.Inputs(nil)
	if err != nil {
		return err
	}
	e, err := g.NewExecution(context.Background(), in)
	if err != nil {
		return err
	}
	defer e.Cancel()
	if err := e.Start(); err != nil {
		return err
	}
	if err := e.Wait(); err != nil {
		return err
	}
	for _, port := range plan.Outputs() {
		value, state, err := port.Read(e)
		if err != nil {
			return err
		}
		fmt.Println(value, state)
	}
	return nil
}
```

程序输出 `42 ready`。`plan.Inputs(nil)` 直接使用文档里的字面量。`plan.Outputs()` 按文档顺序列出获准的普通出口，`Wait` 成功后即可读取每个出口的值和状态。

只关心执行是否成功时，可以用 `return g.Run(context.Background(), in)` 简写从 `NewExecution` 到 `Wait` 的流程。

## API 与装配阶段

| 入口 | 结果 | 何时使用 |
|---|---|---|
| `Load(data, reg, opts)` | `(*flow.Graph, *SeedPlan, error)` | 已有 YAML 字节和宿主 Registry，准备执行 |
| `LoadFile(path, reg, opts)` | 与 Load 相同 | 先读取 YAML 文件，再按 Load 规则装配 |
| `Analyze(data, opts)` | `(*flow.Topology, error)` | 无宿主 Registry，检查文档并查看静态结构 |
| `plan.Inputs(resolve)` | `(flow.Inputs, error)` | 在每轮执行前获取本轮输入 |
| `plan.Outputs()` | `[]flow.Port` | 按文档顺序列出获准的根图出口，返回独立副本 |

Load 要求非 nil Registry；GraphID 对 Load 和 Analyze 都必填。Load 不创建 Execution，不执行工厂或切面，也不解析顶层外部 seed。失败时返回 `nil, nil, err`，调用方应先检查错误再使用产物。根 seed 与节点产出同一键的来源冲突，会在校验树阶段拒绝，先于真图的 ObserverFor 构造。

| 阶段 | 主要检查 |
|---|---|
| 登记 Registry | 工厂名不为空、不重复，执行体非 nil；同名键必须具有相同真实 Go 类型 |
| Load | 文档版本与节点形态、登记的工厂与键、类型记号、绑定、子图引用与引用环、子图固定输入及每处挂载的静态问题 |
| SeedPlan.Inputs | 顶层 resolver 的结果、字面量可赋值性、nil 值、重复输入 |
| Graph.Validate | 完整图定义的来源、出口、依赖环等静态问题；通过后封定整棵定义树 |
| Run / NewExecution / Start | 本轮必需入口是否已供值或显式跳过；Start 再做定义静态校验并封定定义 |

Load 不提前判定根层的全部静态问题，例如根层缺来源和依赖环；宿主在 Load 后仍可补充根图输入声明。可在补充声明后调用 `g.Validate()` 查看 `ValidationReport`，或由执行启动时校验。子图的接口已由具体引用点确定，因此其静态问题在 Load 时报告，并带挂载路径。

同一份 SeedPlan 每次调用 Inputs 都创建独立输入表，可为同一图定义的多份 Execution 提供不同值。输入表隔离不代表深拷贝：宿主值中的指针、map 等可变对象仍由宿主管理。

### LoadOptions

| 字段 | 用途 | 规则 |
|---|---|---|
| `GraphID` | 根图定义身份 | 必填；每轮的执行身份另由引擎生成 |
| `Graph` | 根图的 `[]flow.Option` | 用于 `flow.WithObserver`、`flow.WithAspects` 等，子图通过有效执行环境继承 |
| `MaxRunning` | 整棵声明树共享的运行节点额度 | 挂载节点自身不占额度 |
| `ObserverFor` | `func(path string) flow.Observer` | 为子图挂载点选择独立观察者；不需要不同出口时可省略 |
| `AllowedOutputs` | `[]flow.Port` | 宿主允许文档导出的普通端口，按名称和真实 Go 类型匹配。默认拒绝全部请求 |

建议只用 `LoadOptions.MaxRunning` 配置并发额度。正值覆盖 `Graph` 中的 `flow.WithMaxRunning`，零值和负值沿用 `Graph` 的设置。两处都省略时并发不限。

ObserverFor 在真图装配时对每个子图挂载点调用一次，路径如 `step`、`outer/inner`。根图观察者通过 Graph 配置，不通过此回调。返回 nil 表示该处继承父执行的观察者。只装不跑的校验树及 Analyze 都不调用 ObserverFor，也不产生观察事件。继承的观察者仍能从每条回调的 Site.Path 区分层级。

LoadOptions 没有 context 字段。图定义不持有生命周期；执行的 context 在 Run / NewExecution 时提供，子执行从挂载节点的 context 派生。

## Registry 与 Go 类型

### 登记接口

| 接口 | 契约 |
|---|---|
| `pulse.NewRegistry()` | 创建独立的装配期注册表 |
| `flow.RegisterKey(reg, key)` | 登记 Key 的名字与真实 Go 类型；同名同类型重复登记允许，同名异类型报错 |
| `reg.Register(name, run)` | 登记具名 `flow.RunFunc`，即 `func(*flow.RunCtx) error`；同名重复报错 |
| `reg.TypeTagOf(name)` | 返回 `(string, bool)`，用于获取文档应使用的类型记号 |
| `reg.ResolveKey(name, typeTag)` | 按名字与非空类型记号对账；未登记或类型不符报错 |
| `flow.MustRegisterKey` / `reg.MustRegister` | 相应登记接口的 panic 版本，适合已知无误的静态初始化 |

“工厂”在此是具名 Run 执行体，不是返回 Node 的构造函数。Load 查找它并按 YAML 的 requires / provides 建立节点。执行体通过 `flow.Get` / `flow.Set` 使用声明过的键；漏声明或类型不符仍由核心契约拒绝。

### type 记号

`Load` 通过 `Registry.ResolveKey` 解析 `KeySpec` 中的 `name` 和 `type`。用 `reg.TypeTagOf(name)` 查询登记键的稳定标签。已知的历史拼写可用于读取旧配置，编写新配置时请在同一键和绑定两端统一使用查询到的标签。

| 登记的 Go 类型 | 常见 type 记号 |
|---|---|
| `string` | `string` |
| `[]string` | `[]string` |
| `map[string]int` | `map[string]int` |
| 当前 main 包中定义的 `Doc` | `main.Doc`，列表为 `[]main.Doc` |
| model 包中定义的 `Doc` | `model.Doc`，列表为 `[]model.Doc` |
| `any` | `interface {}` |
| `flow.Site` | `pulse.Site` |
| `flow.Stream[int]` | `pulse.Stream[int]` |
| `fault.CheckpointError` | `errors.CheckpointError` |

导入别名不影响类型标签。包含 Pulse 类型的复合类型或泛型，当前的反射字符串可能与稳定标签不同。`Analyze` 按文档中的标签检查一致性。`Load` 还会核对登记的真实 Go 类型。 [迁移说明](../site/reference/migration.md)

## YAML 字段参考

以下字段对应当前的 [Document / NodeSpec / SeedSpec](load.go) 和 [GraphSpec](subgraph.go)。节点声明顺序不决定执行顺序，数据依赖决定何时进入 Run。

Load 与 Analyze 都只接受一份 YAML 文档；用 `---` 追加第二份（包括空文档）会报错。尾随空白、注释和单份文档的结束标记可以保留。配置结构中的未知字段也会报错，例如把 `timeout` 写成 `timeuot`、把 `retry.attempts` 写成 `attmpts`，避免重要设置静默失效。`from.kind` 的自定义值与 `from.value` 内的任意业务字段仍由宿主解释，不受配置字段白名单限制。

根图和所有模板（含未引用模板）的 `nodes`、`seeds`、`requires`、`provides` 及根图 `outputs` 都会拒绝列表中的 `null`，错误指向原始下标，如 `graphs.child.nodes[1].requires[0]`。整个可选列表写成 `null` 等同于省略。`from.value` 内的业务数据可以包含空项。

`version` 与各层节点的 `retry.attempts` 填写数值时，只接受本机 Go `int` 范围内的 YAML 整数标量；小数、整数形浮点（如 `1.0`、`2e0`）、数字字符串及越界数值都报错，不会截断。省略或 `null` 沿用未设置语义；version 的 0 / 1 与 attempts <= 0 的默认规则不变。此限制不作用于业务 `from.value`，其数值仍按下方的字面量形状对齐规则处理。

### 文档与子图声明

| 位置 / 字段 | 语法 | 含义 |
|---|---|---|
| `version` | 整数，建议 `1` | 省略、0 或 1 接受，其他版本拒绝 |
| `description` | 字符串 | 根图的人类可读说明，进入 Topology / Snapshot，不影响运行语义 |
| `nodes` | NodeSpec 列表 | 根图至少一个节点 |
| `seeds` | SeedSpec 列表 | 根图输入声明和 SeedPlan 条目，按文档顺序保留 |
| `outputs` | `[{name, type}, ...]` | 根图普通出口，同名重复报错。子图出口使用挂载点的 `out` |
| `graphs` | 名字 → GraphSpec | 文档内可复用子图的扁平表 |
| `graphs.<name>.description` | 字符串 | 每处装配出的子图说明 |
| `graphs.<name>.nodes` | NodeSpec 列表 | 每张子图至少一个节点 |
| `graphs.<name>.seeds` | SeedSpec 列表 | 子图挂载点的固定输入，只允许 literal 或 skip |
| `observer` | 字符串 | 仅文档提示，Load 忽略；观察者通过 LoadOptions 配置 |

GraphSpec 不再包含自己的 graphs 表；嵌套通过引用顶层 graphs 中的名字表达。

### 节点

| 字段 | 工厂节点（uses） | 子图节点（graph） |
|---|---|---|
| `id` | 必填，当前图内唯一；允许含 `/` | 必填，当前图内唯一，不能含 `/`；用作挂载路径段 |
| `description` | 可选的节点说明 | 父侧挂载节点的说明；子图本身的说明在 GraphSpec |
| `uses` | 必填的登记工厂名 | 不允许与 graph 同时填写 |
| `graph` | 不允许与 uses 同时填写 | 必填的子图名 |
| `requires` | `[{name, type}, ...]`；省略表示空集 | 非空声明拒绝；输入由 in 推导 |
| `provides` | `[{name, type}, ...]`；省略表示空集 | 非空声明拒绝；输出由 out 推导 |
| `in` | 非空声明拒绝 | `{子键: 父键}`，把父值接入子图 |
| `out` | 非空声明拒绝 | `{子键: 父键}`，把子图产物桥回父图 |
| `timeout` | Go duration 字符串，如 `30s` | 限制整张子图这一步的时长 |
| `retry` | `{attempts: 3, delay: 100ms}` | 重试整张子图这一步 |

每个节点必须在 uses 与 graph 中选择一个。子图节点至少有一条 in 或 out 绑定。requires / provides 可显式写 `[]`，便于显示没有输入或输出。

### 根图结果

`provides` 声明节点可写的键。根层 `outputs: [{name: report, type: string}]` 请求把 `report` 作为宿主结果。宿主将 `pulse.NewPort(report)` 放入 `LoadOptions.AllowedOutputs`。`Load` 从注册表解析每个请求，拒绝未授权端口（`fault.ErrUndeclared`）、重复键、声明为受管流或原生 channel 的端口。任何一项失败都在创建子图观察者之前返回。仅列入允许范围的键需经文档请求才会被声明。

`Analyze` 按文档显示请求的端口与标签，实际授权和 Go 类型检查由 `Load` 完成。根出口可来自节点、子图 `out` 或同名入口透传。缺少来源时检查 `Topology.Problems`，补齐后再调用 `Validate` 或 `Start`。

成功完成 `e.Wait()` 后，遍历 `plan.Outputs()`，每个端口的 `port.Read(e)` 返回 `(any, flow.SlotState, error)`。先检查错误，再判断 `ready`（含零值与合法的 nil）、`skipped` 或 `pending`（可选透传未供值）。提前读取报错，执行失败或取消时返回原始原因。宿主也可自行调用 `DeclareOutput` 和 `flow.ReadOutput`，这些额外端口由宿主管理。受管流由宿主在 `Start` 前调用 `SubscribeStream` 订阅。 [类型化读取示例](../flow/examples_test.go)

### timeout 与 retry

时间字段使用 Go 的 `time.ParseDuration` 形式，例如 `30s`、`100ms`，不使用裸数字。timeout 大于 0 时才安装切面；retry 存在时安装 Retry，attempts 包括第一次尝试，<= 0 按一次处理，delay <= 0 不等待。

装配顺序固定为 **Timeout 在外、Retry 在内**，与 YAML 字段书写顺序无关。因此 timeout 覆盖等待输入、全部重试尝试及其间隔，并非“每次尝试各有这么久”。超时采用协作式取消：内层须响应 context；若执行体忽略取消，框架仍等待它返回，不会强制终止 goroutine。

正常跳过和已取消的上下文不触发重试。Retry 为每次尝试暂存引擎输出，失败尝试的输出不发布给下游；外部 HTTP、数据库或文件等副作用不自动回滚。更多规则见[重试与取消](../site/guide/retry-cancellation.md)。

### KeySpec、SeedSpec 与 SeedFrom

| 字段 | 含义 |
|---|---|
| `key: {name, type}` | 必填的已登记键名与类型记号 |
| `skip: true` | 本轮输入显式跳过，from 的内容不使用 |
| `from.kind` | `literal` 或空字符串直接取 value；其他值交给宿主 resolver |
| `from.value` | literal 的 YAML 值 |
| `from.env` | 供 env resolver 使用的变量名 |
| `from.path` | 供 file resolver 使用的路径 |
| `from.key` | 供 context 等 resolver 使用的宿主键 |

顶层 env、file、context 是传给 resolver 的描述，不是框架内置 IO。其他非 literal kind 也交由 resolver 判断。Inputs 的回调形态为 `func(from pulseyaml.SeedFrom) (any, error)`：宿主决定如何读取及处理缺值，返回错误会终止 Inputs。需要请求 context 时可由回调闭包持有。

literal 或 skip 条目不调用 resolver；只使用这些条目时可传 nil。非 literal 条目未提供 resolver 会报错。LoadFile 只负责读取 YAML 文档本身，不代为读取 seed 引用的文件。

### 字面量形状对齐

Inputs 通过与 `flow.SeedByName` 相同的转换规则，将 YAML 解码结果递归对齐到登记类型。子图 literal 则在 Load 时通过 FixByName 对齐。

| YAML 值 → 登记类型 | 结果 |
|---|---|
| `[a, b]` → `[]string` | 逐元素转换 |
| `{a: 1}` → `map[string]int` | 逐键、逐值转换 |
| 对应长度列表 → 数组 | 逐元素转换，长度须匹配 |
| 数值 → 数值类型 | 做范围检查；浮点转整数要求整值，不截断小数 |
| map → struct | 不猜字段，报错；由 resolver 返回正确的 struct |
| 字符串 ↔ 数字 | 不自动互转，报错 |

数值转浮点遵循 Go 转换口径，整数可能损失精度。nil 接口不能作为宿主输入值，缺值应显式 skip。根层重复写同一输入在 Inputs 时拒绝；子图重复 seed 在 Load / Analyze 时拒绝。

## Analyze：无需 Registry 的静态视图

下面是可放入程序中的分析函数，需要导入 fmt 和本包：

```go
func describe(doc []byte) error {
	top, err := pulseyaml.Analyze(doc, pulseyaml.LoadOptions{GraphID: "demo"})
	if err != nil {
		return err
	}
	if len(top.Problems) > 0 {
		return fmt.Errorf("static problems: %v", top.Problems)
	}
	if _, err := fmt.Print(top.Mermaid()); err != nil {
		return err
	}
	return nil
}
```

Analyze 与 Load 共用解码、装配、端口、绑定及不依赖真实键类型的核心静态判据，返回 `*flow.Topology`。它不创建 Execution，不运行工厂或切面，不解析外部 seed，不调用 ObserverFor 或 Observer。Graph 选项仍会应用；其中预置的节点、端口和 Sub 接线也转为 `any` 占位，能与 YAML 的同名键一起装配。标签沿宿主 Sub 的非固定绑定传播；宿主内部键按挂载位置区分，固定输入不会连接父图的同名键。宿主 Go 类型不参与文档标签校验，真实类型与运行配置仍须由 Load / Validate / Start 检查。

| 检查项 | Analyze | Load / Inputs / Validate / Start |
|---|---|---|
| YAML 形态、节点、引用、绑定 | 检查 | 检查 |
| 不依赖真实键类型的根层静态问题 | 保留在 Topology.Problems，调用方须读取 | Load 不提前判全部问题；Validate / Start 检查 |
| 上述范围内的子图与装配错误 | 返回 error | 返回 error |
| 同名键及绑定两端的已知类型标签 | 要求一致，并沿绑定传播 | 按 Registry 的真实类型对账 |
| 工厂是否登记 | 不检查，未知名字可通过 | Load 检查 |
| 类型标签是否是实际 Go 类型 | 无法证明 | Load 检查登记表 |
| literal 是否能赋值到目标类型 | 不推断、不检查 | 根层 Inputs、子图 Load 检查 |
| 流消费者、共享额度和生命周期等依赖真实类型的约束 | 不检查；显式 Stream / channel 标签也不例外 | Load 使用真实类型，子图在 Load 检查；根层看 Topology.Problems，并经 Validate / Start 检查 |
| 工厂内的流式读写行为 | 不推断 | 同样无法从 Run 推断 |

显式 KeySpec 仍须填写 type。Analyze 将 `example.Item` 之类的标签原样保留，不从 literal 猜类型。只出现在接线中、且不能从任何已知声明推导类型的键，返回的 Type 为空字符串。分析装配时所有键都用 `any` 占位，返回前恢复标签不会重新执行依赖真实类型的检查；**类型标签不等于静态安全证明**。例如：

```yaml
nodes:
  - id: writer
    uses: write
    provides: [{name: stream, type: "pulse.Stream[int]"}]
```

这里没有读取者，Analyze 仍会得到空的 Problems 并保留流标签。用真实 `Key[flow.Stream[int]]` 登记后 Load，同一根图的 Topology.Problems 会报告流无人读取，Validate 也会拒绝；这些检查不需要执行工厂。因此 Analyze 成功仍需经有 Registry 的 Load、Inputs 和 Validate / Start 检查真实类型、值及流约束。

拓扑保留每处挂载的完整输入、输出和透传端口，内部键不会自动变成出口。Go 端口按首次成功声明序；YAML 的 in / out 映射按键名排序，根 seeds 按文档序，子图固定输入在 in 之后按键名声明。对**不含流的图**，标签可知且身份、接线、静态选项一致时，Analyze、Load 与手写 Go 的拓扑可逐字段比较。包含流时仍可预览装配形状，但 Problems 不承诺一致；类型标签预检查更早，多种错误并存时也不承诺首条诊断相同。

YAML 不声明 Produce / Consume / Tee 等 Go 流糖标记。静态校验不能推断工厂或切面内部隐藏的 channel 等待、手写 close 时机等行为。

## 可复用静态子图

graphs 声明拓扑模板，nodes[].graph 在某一步静态挂载它。下面的模板挂载两次，子图的 prefix 是固定输入，topic 来自每处 in 接线：

```yaml
version: 1
graphs:
  enrich:
    description: Add a prefix
    seeds:
      - key: {name: sg.prefix, type: string}
        from: {kind: literal, value: "Summary: "}
    nodes:
      - id: work
        uses: demo.enrich
        requires:
          - {name: sg.topic, type: string}
          - {name: sg.prefix, type: string}
        provides: [{name: sg.summary, type: string}]
seeds:
  - key: {name: root.input, type: string}
    from: {kind: literal, value: "slot contract"}
nodes:
  - id: first
    graph: enrich
    in: {sg.topic: root.input}
    out: {sg.summary: root.first}
  - id: second
    graph: enrich
    in: {sg.topic: root.input}
    out: {sg.summary: root.second}
```

执行此片段需要登记六个 string 键：root.input、root.first、root.second、sg.topic、sg.prefix、sg.summary，以及 demo.enrich 执行体。执行体读取 sg.topic 和 sg.prefix，写出 sg.summary。

每处挂载在 Load 时创建独立图定义，并展开为引擎的静态 Sub。父侧挂载节点的 Requires / Provides 由 in / out 推导。装配后无需运行即可通过 `g.Topology().Nodes[i].Sub` 查看完整子树；子图 ID 为 `<根 id>/<挂载路径>`，路径为 first、second 或 outer/inner。

运行时，每处挂载及每次重试创建独立子 Execution，各自拥有槽位、首错和取消域。子执行 context 从挂载节点派生，父取消会传入；代码仍需协作响应取消。

### 接线与固定输入

| 声明 | 方向与规则 |
|---|---|
| `in: {child: parent}` | 父读 → 子输入；child 成为该引用点子图的入口 |
| `out: {child: parent}` | 子出口 → 父输出；child 成为该引用点子图的出口 |
| 子图 `seeds` literal | 转为挂载点的 Fix 绑定；固定值不写入图定义 |
| 子图 `seeds` skip | 转为挂载点的 FixSkip 绑定；from 忽略 |
| 同一 child 同时出现在 in 和 out | 透传：父值直接作为该子出口值，不要求内部有人读取或产出 |

两端键都必须登记且真实类型匹配。子图应读取 `in` 绑定的键，直接通过同名 `out` 透传时可以省去内部读者。若子图内部节点或固定 `seeds` 已提供同一键，`Load` 和 `Analyze` 都会拒绝这条 `in` 绑定，无论子图内部是否有读者。可用 `errors.Is(err, fault.ErrDuplicateSource)` 判断该冲突。

子图非 skip seed 只允许 literal 或省略 kind，env / file / context 等在装配期拒绝。需要外部值时，应在根 SeedPlan 中解析，再通过 in 传入。子图重复 seed、未知引用、空 nodes、无效绑定与引用环都在装配期报告；引用环会给出具体路径，嵌套本身不设固定深度上限。

### 按引用点校验

同一张 spec 的接口由每一处 in / out / seeds 分别确定。两处引用中只有一处接入某输入时，另一处仍算缺来源，诊断指向缺少接线的挂载路径。检查不会把两处输入合并后替缺少的一处放行。

每处子图的来源、出口和依赖检查复用引擎的静态判据。`out` 的值可以来自内部节点、同名 `in` 或子图固定 `seeds`。缺少来源时，`Load` 与 `Analyze` 在装配阶段报告对应的挂载路径。

所有 graphs 声明都会检查。没有任何引用的 spec 缺少挂载接口：未解决的 Requires 可能是未来的 in 输入，因此不判缺来源。已知 literal / skip seed 仍是真实外部来源；同键再有节点 Provides 时，Load 与 Analyze 都以 `ErrDuplicateSource` 拒绝。空节点、重复 id、已知来源冲突、引用与依赖环等仍检查，Load 还检查其工厂登记和实际类型。模板中的具体嵌套引用仍按其接线检查。

未引用模板自身的 seeds 也保留固定输入事实：Load 用只装不跑的临时宿主，将它们翻成与实际挂载相同的 Fix / FixSkip；未知入口只用普通 In，仍是未知，不要求未来的运行输入。无有效切面时，核心可沿普通值 relay 和嵌套绑定传播确定的 skip，免报实际不会产生的无人读取流。literal-ready 或未知输入仍可能产生流；有效切面也可能写输出，不能只凭业务体会跳过就豁免读取检查。Analyze 仍不从类型标签证明这些真实流约束。

未引用模板只借用校验根已应用的默认声明（Defaults），不会重放 Graph Option，也不会带入宿主预置的节点、端口或 Sub 接线；临时宿主不再声明一份默认值，模板数量不增加根 Option 的调用次数，根与模板可各自拥有同名节点。Load 保留额度和图级切面对静态流检查的影响。模板检查只读 Topology.Problems，不创建 Execution，也不调用 Validate 封口；临时宿主不进入返回的根图或 SeedPlan，成功或后续模板失败都不会因此封住宿主持有的共享子图。根 Option 本身的任意外部副作用不由加载器回滚。

### 子图的 timeout 与 retry

写在 graph 节点上的 timeout / retry 作用于父侧挂载节点，控制整张子图这一步；写在子图内部工厂节点上的配置只控制该内部节点。

整张子图重试时，每次尝试都有新的子 Execution。失败尝试桥回父侧的输出随该尝试写集丢弃，父侧只接收成功或正常跳过尝试提交的输出，不会混用不同尝试的版本。多键提交逐键可见，不承诺整个输出批次在同一瞬间原子可见；外部副作用不自动回滚。

## 常见问题

| 问题 | 处理 |
|---|---|
| Analyze 成功，Load 却说工厂不存在？ | Analyze 不依赖宿主 Registry；登记 uses 对应的 RunFunc |
| `[]Doc` 为什么与登记表不符？ | 通过 TypeTagOf 获取稳定标签，命名类型通常包含包名 |
| Load 成功，Run 仍报缺来源或缺输入？ | Load 留给根层后续装配和本轮供值；检查入口声明、Inputs 和根层 Topology.Problems |
| YAML 的 observer 为什么没有效果？ | 这是提示字段；根观察者用 LoadOptions.Graph，子图独立出口用 ObserverFor |
| 子图需要读取文件怎么办？ | 根层 resolver 读文件得到类型正确的值，再通过 in 传入 |
| 怎么声明宿主输出？ | 配置 `outputs` 并在 `AllowedOutputs` 授权，或在 Go 中调用 `DeclareOutput`。见[根图结果](#根图结果) |
| skip 会令整轮失败吗？ | 正常 skip 是到达，无失败错误；真实错误保持失败身份 |

## 相关资料

- [声明式装图指南](https://luo-root.github.io/pulse/guide/assembly)
- [Load、SeedPlan 与文档字段](load.go)、[Analyze](analyze.go)、[子图装配](subgraph.go)
- [Registry 与类型登记](../internal/engine/key.go)、[输入转换](../internal/engine/inputs.go)、[Retry / Timeout](../internal/engine/aspect.go)
- [静态子图核心契约](../internal/engine/sub.go)、[宿主结果读取示例](../flow/examples_test.go)
- [设计说明](../docs/design/pulse.md)中的装配部分
