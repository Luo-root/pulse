[English](README_en.md) | [中文](README.md)

<p align="center">
  <img src=".github/assets/logo.svg" alt="Pulse" width="260">
</p>

<p align="center">Go 的数据驱动工作流执行库</p>

<p align="center">
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.26%2B-2563eb" alt="Go 1.26+"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-2563eb" alt="MIT license"></a>
  <a href="https://luo-root.github.io/pulse/"><img src="https://img.shields.io/badge/docs-中文%20%7C%20English-2563eb" alt="双语文档"></a>
</p>

<p align="center">
  <a href="https://github.com/Luo-root/pulse/stargazers"><img src="https://img.shields.io/github/stars/Luo-root/pulse?style=social" alt="Stars"></a>
  <a href="https://github.com/Luo-root/pulse/graphs/contributors"><img src="https://img.shields.io/github/contributors/Luo-root/pulse?style=social" alt="Contributors"></a>
</p>

Pulse 将一组 Go 函数组合为可复用的工作流。每个节点声明需要读取和产生的数据，执行依赖由这些声明推导：输入到达后，符合条件的节点开始工作。你可以在已有服务、命令行程序或 Agent 应用中使用它，无需运行独立服务。

图定义 `Graph` 与单次运行 `Execution` 分离。同一份定义可以处理不同请求、并发执行，或作为子图在多个位置复用。每次执行都有独立的输入、状态和取消域。图引擎无需第三方依赖。

## 适用场景

- **多步骤业务处理**：将下载、解析、校验、生成等步骤按数据依赖组合，独立步骤可以并行执行。
- **分支与结果汇聚**：明确表示某一路有结果或正常跳过，按业务选择收集已有结果或要求全部结果。
- **可复用的流程模块**：通过声明端口组合子图，保持内部数据与外部接线分离。
- **连续数据处理**：用受管流逐条发送、确认、广播，跨子图实时传递，并在运行中向宿主交付。
- **需要可观测的执行过程**：查看结构、运行快照与节点事件，定位等待、执行、失败和取消。

需要在进程退出后继续工作时，使用独立的 [pulse-durable](https://github.com/Luo-root/pulse-durable)。它在 Pulse 的检查点桥上提供存储、编码、本机 `Run/Resume`，以及受管流的存储与进程恢复。需要多机协作时，main 分支的实验性 [distributed 模块](https://github.com/Luo-root/pulse-durable/blob/main/distributed/README.md)提供 `Submit/Worker`，基于 PostgreSQL 协调整工作流的领取、租约、fencing 与故障接管，并复用同一检查点桥；它不把工作流内的节点派发到不同机器。该模块尚未发布。按 [Durable 安装说明](https://github.com/Luo-root/pulse-durable/blob/main/site/guide/installation.md)使用已验证的依赖组合，发布以实际 tag/release 为准。未确认步骤可能重新执行，外部副作用仍需业务提供幂等或事务。

## 安装

Pulse 需要 **Go 1.26.0 或更新版本**。请按[安装指南](site/guide/installation.md)选择与本文相匹配的依赖。升级前请查看[迁移说明](site/reference/migration.md)。

## 第一个工作流

下面的完整程序接收一个整数，执行加倍，并从本次执行读取结果。保存为 `main.go` 后运行 `go run .`。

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
	input := pulse.NewKey[int]("input")
	output := pulse.NewKey[int]("output")
	g, err := pulse.New("double", "将输入加倍")
	if err != nil {
		log.Fatal(err)
	}
	if err := g.DeclareInput(pulse.NewPort(input)); err != nil {
		log.Fatal(err)
	}
	if err := g.DeclareOutput(pulse.NewPort(output)); err != nil {
		log.Fatal(err)
	}
	if err := g.Add(pulse.NewNode("double", "计算两倍值",
		flow.Requires(input), flow.Provides(output),
		func(rc *flow.RunCtx) error {
			value, err := flow.Get(rc, input)
			if err != nil {
				return err
			}
			return flow.Set(rc, output, value*2)
		})); err != nil {
		log.Fatal(err)
	}

	var in flow.Inputs
	if err := flow.Seed(&in, input, 21); err != nil {
		log.Fatal(err)
	}
	e, err := g.NewExecution(context.Background(), in)
	if err != nil {
		log.Fatal(err)
	}
	if err := e.Start(); err != nil {
		log.Fatal(err)
	}
	if err := e.Wait(); err != nil {
		log.Fatal(err)
	}
	value, state, err := flow.ReadOutput(e, output)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(value, state)
}
```

预期输出：

```text
42 ready
```

这里，`Key[T]` 标识一项有类型的数据；`Node` 声明读写权限与处理函数；`Graph` 保存流程定义；`Execution` 保存这一次运行的状态。`DeclareInput` / `DeclareOutput` 定义宿主可用的接口，`Seed` 提供本轮输入，`ReadOutput` 在 `Wait` 收尾后读取声明出口。

只需要等待完成、不需要执行句柄时，可以调用 `g.Run(ctx, in)`。需要查询状态、读取输出或分步控制生命周期时，使用上例的 `NewExecution`、`Start` 和 `Wait`。完整步骤与解释见[快速开始](site/guide/quickstart.md)。

## 包与能力边界

| 导入路径 | 用途 | 常用入口 |
| --- | --- | --- |
| `github.com/Luo-root/pulse` | 创建工作流对象 | `New`、`NewNode`、`NewKey`、`NewPort`、`NewRegistry` |
| [github.com/Luo-root/pulse/flow](flow/README.md) | 声明依赖、读写数据、控制执行、处理流与检查点 | `Requires`、`Get`、`Set`、`ReadOutput`、`Stream` |
| [github.com/Luo-root/pulse/fault](fault/README.md) | 判断跳过、业务失败与可靠提交错误 | `NoValue`、`ErrSkipped`、`CheckpointError` |
| [github.com/Luo-root/pulse/observe](observe/README.md) | 将运行事件写入日志或自定义出口 | `NewRecordObserver`、`Sink` |
| [github.com/Luo-root/pulse/yaml](yaml/README.md) | 分析配置、装配图、准备输入、列出获准出口 | `Analyze`、`Load`、`SeedPlan.Inputs`、`SeedPlan.Outputs` |

图的操作直接从对象上调用，例如 `g.Add(node)` 与 `g.Validate()`。在应用模块中运行 `go doc github.com/Luo-root/pulse/flow Graph`，可查阅这些方法的签名与行为。

## 阅读文档

| 你要完成的事 | 从这里开始 |
| --- | --- |
| 判断是否适合项目，安装并完成第一次运行 | [介绍](site/guide/index.md) · [安装](site/guide/installation.md) · [快速开始](site/guide/quickstart.md) |
| 理解定义、执行、数据与正常跳过 | [核心概念](site/guide/concepts.md) |
| 提供输入、读取结果、编写分支和汇聚 | [输入与输出](site/guide/inputs-outputs.md) · [分支与汇聚](site/guide/branching.md) |
| 配置重试、超时和并发，组合子图或流 | [重试与取消](site/guide/retry-cancellation.md) · [子图](site/guide/subgraphs.md) · [流式处理](site/guide/streams.md) |
| 组合审批、输入决定的批量处理或 Graph 工具循环 | [业务组合](site/guide/composition.md) |
| 用 YAML 定义流程，接入事件和日志 | [YAML 装配](site/guide/assembly.md) · [图观测](site/guide/observability.md) |
| 查阅生命周期、错误、恢复桥与版本差异 | [参考索引](site/reference/index.md) |
| 评估执行、资源、SQLite 和恢复成本 | [统一生产性能对比](site/reference/production-comparison.md) · [评测源码与方法](benchmarks/README.md) |

在线阅读：[中文文档](https://luo-root.github.io/pulse/) · [English documentation](https://luo-root.github.io/pulse/en/)。

了解实现时，从[包边界与对象模型](docs/design/package-boundaries.md)开始，再查阅[执行设计](docs/design/pulse.md)、[检查点](docs/design/checkpoint.md)和 [Pulse 与 Durable 的分工](docs/design/workflow-foundation.md)。

## 开发与贡献

在仓库根目录执行：

```sh
go build ./...
go vet ./...
go test -race -count=1 ./...
```

运行 `go test -run '^Example' -v . ./flow ./observe` 查看示例。中英文章节位于 `site/`，包文档由各包 README 同步生成。参与开发前请阅读[贡献指南](CONTRIBUTING.md)。安全问题请按[安全政策](SECURITY.md)报告。

Pulse 使用 [MIT 许可证](LICENSE)。

## ⭐ 支持 Pulse

欢迎为 Pulse 点亮 Star，也可以[提交问题](https://github.com/Luo-root/pulse/issues)或[发起讨论](https://github.com/Luo-root/pulse/discussions)。

