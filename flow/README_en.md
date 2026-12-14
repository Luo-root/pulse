[English](README_en.md) | [中文](README.md)

# flow

`github.com/Luo-root/pulse/flow` provides workflow types, dependency declarations, slot access, execution control, and output reads. Create objects with `New`, `NewNode`, `NewKey`, `NewPort`, and `NewRegistry` from the root package `pulse`, then assemble and run workflows using `flow` and the methods on those objects.

Run `go doc github.com/Luo-root/pulse/flow Graph` in your application module to read about methods such as `Add` and `Validate`. Substitute `Execution`, `RunCtx`, or `Stream` for `Graph` to look up those types. Aliases give the public package and engine the same objects and method sets. [Error contracts](../fault/README_en.md) · [Package boundaries](../docs/design/package-boundaries.md)

## Run a workflow

This program declares an integer inlet and outlet, adds a node, and supplies `21` as input for one execution. After the execution succeeds, `ReadOutput` returns `42` with a `ready` slot state.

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

`Graph` owns the topology and ports. Each `Execution` owns its inputs, slots, cancellation, and outcome. After assembly, call `Graph.Validate` to inspect `Errors` and `Warnings`, or use `Err()` on the report to retrieve the first blocking error. Successful validation seals the definition tree. `Execution.Start` also checks the inputs and conditions for that execution. [Lifecycle reference](../site/en/reference/lifecycle.md)

## Retry selected failures

Use `Retry` or `WithMessageRetry` for a fixed interval. `RetryPolicy` adds error filtering, exponential backoff, a delay cap and jitter. Apply `policy.Aspect()` to a node or pass `policy.MessageOption()` to `HandleMessage` or `WithMessageHandling`. Each boundary owns its attempts, with separate node writes and message acknowledgement. Checkpointed runs support fixed delays and `MaxDelay`. [Examples and restrictions](../site/en/guide/retry-cancellation.md)

## Implementation ownership

| Capability | API and implementation |
| --- | --- |
| Graph definition and execution | `Graph` stores declarations and `Execution` manages one run. `Graph.NewExecution` creates an execution and `Execution.Graph` returns its definition. `Validate` returns blocking errors and conditional warnings. [Definition](../internal/engine/graph.go) · [Validation plan](../internal/engine/validation_plan.go) · [Execution](../internal/engine/execution.go) |
| Nodes, keys, and ports | `Node` and `RunCtx` define nodes and their read and write boundaries. `Key[T]` is the typed key used by nodes and hosts, `Port` declares a graph boundary, and `Inputs` supplies values for the current run. [Nodes](../internal/engine/node.go) · [Keys, ports, and Registry](../internal/engine/key.go) · [Inputs](../internal/engine/inputs.go) |
| Subgraphs and composition | `Sub` mounts an existing definition. `In`, `Out`, and `Fix` describe bindings at the mount. `Join` and `FanOut` arrange batch inputs and processing. [Subgraphs](../internal/engine/sub.go) · [Composition helpers](../internal/engine/sugar.go) |
| Node dispatch, aspects, retries, and cancellation | `Aspect` wraps node execution. `Retry` isolates failed attempts' engine outputs, and `Timeout` sets a cooperative limit on the wrapped operation. [Aspects](../internal/engine/aspect.go) · [Node execution and quotas](../internal/engine/execution_run.go) |
| Streams and messages | `Produce`, `Consume`, and `Tee` use Go channels. Managed streams deliver and acknowledge messages through `OpenStream`, `Stream.Receive`, and `Delivery.Ack` or `Nack`. The host can register its reading group with `SubscribeStream` before startup. Nodes can use `HandleMessage` to process deliveries and stage writes. [Native streams](../internal/engine/stream.go) · [Managed streams](../internal/engine/managed_stream.go) · [Deliveries](../internal/engine/managed_delivery.go) · [Host subscriptions](../internal/engine/host_stream.go) · [Message processing](../internal/engine/stream_process.go) |
| Child execution and stream completion | Child executions bind live streams and bridge ordinary outputs after success. The runtime finishes stream readers and writers. [Child execution](../internal/engine/execution_sub.go) · [Stream completion](../internal/engine/execution_stream.go) |
| Node and child checkpoints | Supply `CheckpointHooks` through `WithExecCheckpoint`. Integrators provide persistent storage. [Checkpoint bridge](../internal/engine/checkpoint.go) · [Node attempts](../internal/engine/checkpoint_run.go) · [Restore and value checks](../internal/engine/checkpoint_restore.go) · [Child scopes](../internal/engine/checkpoint_sub.go) |
| Managed stream checkpoints | `CheckpointStreamHooks` provides persistence boundaries for managed streams. [Protocol and records](../internal/engine/checkpoint_stream.go) · [Shared Open and endpoint recovery](../internal/engine/checkpoint_stream_open.go) · [Send, acknowledgement, and completion](../internal/engine/checkpoint_stream_io.go) · [Message attempts and commit](../internal/engine/checkpoint_message.go) |
| Events and queries | `Observer` receives lifecycle events and `AspectObserver` receives aspect events. `Graph.Topology` exposes the static graph and `Topology.Mermaid` renders it. `Execution.Snapshot` reads progress and `ReadOutput` reads declared outlets. [Events](../internal/engine/observer.go) · [Topology](../internal/engine/topology.go) · [Rendering](../internal/engine/mermaid.go) · [Snapshots and outputs](../internal/engine/snapshot.go) |

## Reuse workers

When ordinary nodes greatly outnumber the concurrency limit, ready nodes can take turns on workers owned by one execution. This call allows up to four concurrent business callbacks. If the graph already declares a positive `WithMaxRunning` limit, pass just `flow.WithExecWorkerReuse()`.

```go
err := g.Run(ctx, inputs, flow.WithExecMaxRunning(4), flow.WithExecWorkerReuse())
```

`Graph.NewExecution` accepts the same options. Each `FanOut` shard has a separate `RunCtx`, output and terminal state. Pass `pprof` labels in `ctx`. Workers restore them before each ordinary node. Use the default mode for callbacks that depend on goroutine identity or OS thread affinity.

Children inherit the option. Mount steps, nodes with aspects and stream participants keep dedicated goroutines. Executions with an observer, graph-wide aspects, checkpoints or unlimited concurrency launch each node independently. `WithExecWaitTracking` works with worker reuse. [Lifecycle](../site/en/reference/lifecycle.md) · [Dispatch](../internal/engine/dispatch.go)

## Inspect waits

Pass `flow.WithExecWaitTracking()` when creating an execution and inspect `exec.Snapshot().Waits`. Each entry has a `NodeID`, `Reason`, `Target`, and `Since`. A `running` producer with `stream_capacity` is waiting for room to send. Children inherit the option. Inspect each mount through `Child.Snapshot()`. Tracking is off by default. [Reasons and scope](../site/en/guide/observability.md)

## Dynamic assembly and type identity

`KeyRef` is the public alias for an opaque key reference. Obtain dependency lists from typed keys with `Requires` and `Provides`, or resolve dynamic declarations with `Registry.ResolveKey` and `Registry.KeyRefs`. Use valid references with `PortRef`, `InRef`, and `OutRef`. A zero reference cannot declare a port.

For dynamically assembled ordinary outlets, `port.Read(e)` returns `(any, SlotState, error)`. It matches the outlet name and actual type on the execution's graph and shares access and completion checks with `ReadOutput`. After successful completion, inspect the state. A `ready` value can be `nil`. Both `skipped` and `pending` return `nil`. `port.IsStream()` identifies ports declared as managed streams or native channels. Host readers of managed streams register with `SubscribeStream` before starting. [YAML example](../site/en/guide/assembly.md)

`Registry.TypeTagOf` and `KeyShape.Type` on a Go graph use the same labels. For example, `flow.Site` and `flow.Stream[int]` have the tags `pulse.Site` and `pulse.Stream[int]`. These labels are independent of Go import aliases and the engine's defining package path. [Migration guide](../site/en/reference/migration.md) · [Go API documentation](https://pkg.go.dev/github.com/Luo-root/pulse/flow)
