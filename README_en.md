[English](README_en.md) | [中文](README.md)

<p align="center">
  <img src=".github/assets/logo.svg" alt="Pulse" width="260">
</p>

<p align="center">Data-driven workflow execution for Go</p>

<p align="center">
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.26%2B-2563eb" alt="Go 1.26+"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-2563eb" alt="MIT license"></a>
  <a href="https://luo-root.github.io/pulse/en/"><img src="https://img.shields.io/badge/docs-中文%20%7C%20English-2563eb" alt="Bilingual documentation"></a>
</p>

<p align="center">
  <a href="https://github.com/Luo-root/pulse/stargazers"><img src="https://img.shields.io/github/stars/Luo-root/pulse?style=social" alt="Stars"></a>
  <a href="https://github.com/Luo-root/pulse/graphs/contributors"><img src="https://img.shields.io/github/contributors/Luo-root/pulse?style=social" alt="Contributors"></a>
</p>

Pulse composes Go functions into reusable workflows. Each node declares the data it reads and produces. Those declarations determine the dependencies: when inputs arrive, eligible nodes begin work. Embed it in a service, command-line program, or Agent application without running a separate server.

A `Graph` defines the workflow. An `Execution` holds one run. Reuse the same definition for different requests, run it concurrently, or mount it as a subgraph in several places. Each execution has independent inputs, state, and cancellation. The engine has no third-party dependencies.

## When to use Pulse

- **Multi-step processing**: compose downloading, parsing, validation, and generation by data dependency, allowing independent steps to execute concurrently.
- **Branches and aggregation**: distinguish a result from a normal skip, then collect available results or explicitly require all of them.
- **Reusable workflow modules**: compose subgraphs through declared ports while keeping internal data separate from external wiring.
- **Continuous data processing**: send, acknowledge, and broadcast managed messages; pass live streams across subgraphs and deliver them to the host during execution.
- **Observable execution**: inspect structure, execution snapshots, and node events to locate waiting, running, failed, and canceled steps.

To continue after a process exits, use the separate [pulse-durable](https://github.com/Luo-root/pulse-durable) library. It provides storage, encoding, local `Run/Resume`, and managed-stream process recovery through Pulse's checkpoint bridge. For multi-machine coordination, the experimental [distributed module](https://github.com/Luo-root/pulse-durable/blob/main/distributed/README.md) on main provides `Submit/Worker`, using PostgreSQL for whole-workflow claiming, leases, fencing, and failover through the same checkpoint bridge. It does not dispatch individual workflow nodes across machines. The module has not been released. Use the tested dependency combination in the [Durable installation guide](https://github.com/Luo-root/pulse-durable/blob/main/site/en/guide/installation.md); actual tags/releases determine release status. Unconfirmed steps may execute again; application code still needs idempotency or transactions for external side effects.

## Installation

Pulse requires **Go 1.26.0 or later**. Select a matching dependency using the [installation guide](site/en/guide/installation.md). See the [migration guide](site/en/reference/migration.md) before upgrading.

## Your first workflow

This complete program accepts an integer, doubles it, and reads the result from this execution. Save it as `main.go` and run `go run .`.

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
	g, err := pulse.New("double", "Double the input")
	if err != nil {
		log.Fatal(err)
	}
	if err := g.DeclareInput(pulse.NewPort(input)); err != nil {
		log.Fatal(err)
	}
	if err := g.DeclareOutput(pulse.NewPort(output)); err != nil {
		log.Fatal(err)
	}
	if err := g.Add(pulse.NewNode("double", "Compute twice the value",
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

Expected output:

```text
42 ready
```

A `Key[T]` identifies typed data. A `Node` declares read/write permissions and a function. The `Graph` holds the definition; the `Execution` holds this run's state. `DeclareInput` / `DeclareOutput` define the host-facing interface, `Seed` supplies this run's input, and `ReadOutput` reads a declared outlet after `Wait` finalizes the execution.

Use `g.Run(ctx, in)` when you only need to wait for completion. Use `NewExecution`, `Start`, and `Wait` as above when you need the execution handle, output values, or lifecycle control. See the [quick start](site/en/guide/quickstart.md) for the full walkthrough.

## Packages and scope

| Import path | Purpose | Common entries |
| --- | --- | --- |
| `github.com/Luo-root/pulse` | Create workflow objects | `New`, `NewNode`, `NewKey`, `NewPort`, `NewRegistry` |
| [github.com/Luo-root/pulse/flow](flow/README_en.md) | Declare dependencies, read and write data, run workflows, and handle streams and checkpoints | `Requires`, `Get`, `Set`, `ReadOutput`, `Stream` |
| [github.com/Luo-root/pulse/fault](fault/README_en.md) | Identify skips, business failures, and checkpoint errors | `NoValue`, `ErrSkipped`, `CheckpointError` |
| [github.com/Luo-root/pulse/observe](observe/README_en.md) | Send execution events to logs or custom sinks | `NewRecordObserver`, `Sink` |
| [github.com/Luo-root/pulse/yaml](yaml/README_en.md) | Analyze configuration, assemble graphs, prepare inputs and list authorized outlets | `Analyze`, `Load`, `SeedPlan.Inputs`, `SeedPlan.Outputs` |

Call methods such as `g.Add(node)` and `g.Validate()` on the graph. Run `go doc github.com/Luo-root/pulse/flow Graph` in your application module to see their signatures and behavior.

## Documentation

| What you need to do | Start here |
| --- | --- |
| Evaluate the library, install it, and complete a first run | [Introduction](site/en/guide/index.md) · [Installation](site/en/guide/installation.md) · [Quick start](site/en/guide/quickstart.md) |
| Understand definitions, executions, data, and normal skips | [Core concepts](site/en/guide/concepts.md) |
| Supply inputs, read results, and build branches and joins | [Inputs and outputs](site/en/guide/inputs-outputs.md) · [Branches and joins](site/en/guide/branching.md) |
| Configure retries, timeouts, and concurrency; compose subgraphs or streams | [Retries and cancellation](site/en/guide/retry-cancellation.md) · [Subgraphs](site/en/guide/subgraphs.md) · [Streams](site/en/guide/streams.md) |
| Compose approvals, input-dependent batches, or Graph tool loops | [Business composition](site/en/guide/composition.md) |
| Define workflows in YAML and integrate events or logs | [YAML assembly](site/en/guide/assembly.md) · [Observation](site/en/guide/observability.md) |
| Look up lifecycle rules, errors, the recovery bridge, or version differences | [Reference index](site/en/reference/index.md) |
| Evaluate execution, resource, SQLite and recovery costs | [Unified production comparison](site/en/reference/production-comparison.md) · [Benchmark source and method](benchmarks/README_en.md) |

Read online: [English documentation](https://luo-root.github.io/pulse/en/) · [中文文档](https://luo-root.github.io/pulse/).

For implementation details, start with the [package boundaries and object model](docs/design/package-boundaries.md). See also the [execution design](docs/design/pulse.md), [checkpoint bridge](docs/design/checkpoint.md), and [responsibilities of Pulse and Durable](docs/design/workflow-foundation.md).

## Development and contributions

From the repository root:

```sh
go build ./...
go vet ./...
go test -race -count=1 ./...
```

Run the examples with `go test -run '^Example' -v . ./flow ./observe`. Bilingual guides live under `site/`. The site generates package references from each package's README. Read the [contributing guide](CONTRIBUTING.md) before proposing changes and report security issues according to the [security policy](SECURITY.md).

Pulse is licensed under [MIT](LICENSE).

## ⭐ Support Pulse

You can star the repository, [open an issue](https://github.com/Luo-root/pulse/issues), or [start a discussion](https://github.com/Luo-root/pulse/discussions).

