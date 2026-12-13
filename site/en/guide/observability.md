# Observation and diagnostics

This page is for developers inspecting progress, recording outcomes, or diagnosing flow problems. It requires Go 1.26+ and familiarity with [inputs and outputs](./inputs-outputs.md).

Pulse offers three complementary views: `Topology` inspects the definition, `Snapshot` reads one execution's current state, and `Observer` receives lifecycle callbacks. `ReadOutput` separately provides business results. Structure and progress views contain no business values.

## Complete example: record two independent runs

The program reuses one graph twice. Each run creates a fresh observer configuration and TraceID, keeping request correlation separate from execution identity. Save it as `main.go` in an empty directory:

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/Luo-root/pulse"
	"github.com/Luo-root/pulse/flow"
	"github.com/Luo-root/pulse/observe"
)

func run() error {
	result := pulse.NewKey[int]("result")
	g, err := pulse.New("observe-demo", "Record independent executions")
	if err != nil {
		return err
	}
	if err := g.DeclareOutput(pulse.NewPort(result)); err != nil {
		return err
	}
	if err := g.Add(pulse.NewNode("answer", "Produce the answer", nil,
		flow.Provides(result), func(rc *flow.RunCtx) error {
			return flow.Set(rc, result, 42)
		})); err != nil {
		return err
	}
	for i := 1; i <= 2; i++ {
		sink := &observe.MemorySink{}
		obs, err := observe.NewRecordObserver(observe.ObserveConfig{
			Sink: sink, HostID: "docs", TraceID: observe.NewTraceID(),
		})
		if err != nil {
			return err
		}
		e, err := g.NewExecution(context.Background(), flow.Inputs{},
			flow.WithExecObserver(obs))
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
		value, state, err := flow.ReadOutput(e, result)
		if err != nil {
			return err
		}
		progress := e.Snapshot()
		fmt.Printf("run=%d status=%s value=%d state=%s records=%d\n",
			i, progress.Graph.Status, value, state, sink.Len())
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
```

Run in that directory:

Follow [Installation and versions](installation.md) to select the matching Pulse dependency.

```sh
go mod init example.com/pulse-observation
# Select the Pulse dependency as described in Installation and versions.
go mod tidy
go run .
```

Expected output:

```text
run=1 status=completed value=42 state=ready records=4
run=2 status=completed value=42 state=ready records=4
```

Each run records graph start, node wait completion, node run completion, and graph finish. Graph IDs match across runs; Execution IDs and TraceIDs differ. When Wait returns, the graph finish callback has also returned. An asynchronous sink still needs host Flush or Close to drain actual delivery.

## Identify the definition, execution, and mount

Every engine callback carries `flow.Site`:

| Field | Meaning | Record attribute |
|---|---|---|
| `Graph` | Definition identity supplied to New | `pulse.graph` |
| `Execution` | This execution's identity, unique per instance within the process | `pulse.execution` |
| `Path` | Mount position; empty at root, nested as `outer/inner` | `pulse.path` when nonempty |

Two mounts of one child may share Graph but have different Path and Execution values. Retry at one mount creates another child Execution ID. An Execution ID is not a durable RunID across processes.

Children inherit observers by default. One sink can serve the complete execution tree without an observer per layer. `ObserveConfig.Path` is only a fallback when Site has no path and is normally empty for engine runs. A nonempty fallback also applies to root records.

## Read Retry and Timeout directly

Keep existing `flow.Retry(3, time.Second)` usage on nodes. Installing RecordObserver as above adds `pulse.aspect` records automatically. One failed attempt followed by success produces these phases:

```text
started
attempt_started  attempt=1 origin=new
attempt_finished attempt=1 status=failed
backoff_started → backoff_finished
retry           attempt=2 origin=new
attempt_started  attempt=2 origin=new
attempt_finished attempt=2 status=completed
finished        status=completed
```

Attempt includes the first try, and limit is the total budget. First-attempt success has no retry or backoff records. Normal skipping ends as skipped with Err=nil and never retries. Nested Retry boundaries are unique within Execution + NodeID and separately reference the parent boundary and attempt; do not add counts by node name alone. The five Observer callback counts stay unchanged, and node run segments still cover all attempts.

Timeout automatically reports its own started, deadline when its timer actually expires, and finished. Deadline does not mean business exit: cooperative cancellation still waits for the inner chain, whose final error may retain a panic or reliable failure. Parent cancellation and outer timeout expiry do not count as this Timeout's own deadline.

An independent RPC returning context.Canceled / DeadlineExceeded while the execution domain remains valid is recorded as failed. Business cleanup with `defer rc.Cancel()` after returning does not change it to canceled. Host cancellation, an actual outer control deadline, or an explicit cancellation origin already latched by the engine remains canceled. An unmarked local Fork cancellation does not establish host interruption from final context state alone.

Wrap custom aspects explicitly with `flow.NamedAspect("approval", approvalAspect)` to report entry/exit. Bare functions have no inferred names or approval reasons. Use `rc.Site()` and `rc.NodeID()` inside an aspect for actual attribution. Fork and Timeout retain Site; the returned copy contains no business values.

To consume Core facts directly, additionally implement `flow.AspectObserver` on an Observer or set `flow.ObserverFunc.Aspect`. Install through the same observer options. MultiObserver isolates each member's panic; extra callbacks and Sink reentry into Snapshot run outside engine state locks. Without an observer, no logs are written.

Checkpoint numbering comes from persistent cursors. Origin distinguishes new and resumed; an older bridge omitting optional `CheckpointAttempt.Resumed` yields unknown. Reclaiming attempt 2 does not imply a fresh retry just occurred, and fully restored nodes replay no aspect history. Scope / ParentScope come from the bridge; Durable's Sink adapter supplies a stable RunID. See the [observe package reference](../packages/observe/index.md) for fields, timing and phases.

## Inspect progress and Mermaid

This fragment belongs in a host program with existing `g`, `e`, and the `fmt` import:

```go
progress := e.Snapshot()
fmt.Println(progress.Graph.Status)
fmt.Println(g.Topology().Mermaid())
fmt.Println(g.Topology().Mermaid(flow.WithMermaidSnapshot(progress)))
```

Topology includes all declared ports, nodes, binds, the static child tree, and `Problems`. Reading does not seal definitions and can report problems during incomplete assembly. Mermaid derives its structure from Topology and adds no execution state without a snapshot.

Snapshot nodes follow declaration order. `waiting` and `running` are lifecycle states. Pass `flow.WithExecWaitTracking()` to inspect actual waits. Tracking is off by default. When enabled the engine records a target and start time during each wait and removes the entry on return.

```go
exec, err := g.NewExecution(ctx, in, flow.WithExecWaitTracking())
if err != nil {
    return err
}
if err := exec.Start(); err != nil {
    return err
}
snapshot := exec.Snapshot()
for _, w := range snapshot.Waits {
    fmt.Println(snapshot.Graph.Path, w.NodeID, w.Reason, w.Target, w.Since)
}
return exec.Wait()
```

| `Reason` | Meaning and `Target` |
| --- | --- |
| `input` | Key awaiting a value or a skip |
| `quota` | Acquiring a permit, including after a stream wait. The target is empty |
| `stream_capacity` | Source key of a stream waiting for send capacity |
| `stream_message` | Source key awaiting a delivery or stream termination |
| `retry` | `node` or `message` backoff |
| `checkpoint` | Operation name for the duration of a synchronous checkpoint call. Shared `open stream` and `commit message` calls appear in the root snapshot with an empty `NodeID` |

Entries follow start time. Children inherit the option. Inspect `Child.Snapshot()` for each mount's path and waits. Instrument application I/O, custom `select` blocks and custom aspect code in the application. A sample can miss short waits and a disabled tracker also yields an empty list.

Stream wait entries cover managed sends and receives by nodes. When investigating `Wait`, also check host subscription receives, outstanding host acknowledgements and unresolved sources during checkpointed child pass-through. These can be outstanding even with an empty `Waits` list.

A snapshot is not an atomic sample of every layer and slot, and it contains no business values. A running node may have ready outputs while others remain pending. Unpublished Retry staging does not appear in snapshots.

`NodeState.Child` is the latest child execution already created. It remains available after failure or cancellation and is nil when no child was created. Calling its Snapshot samples another time. Mermaid with a snapshot matches states by graph ID, Path, and node ID and samples children separately. Fixed values and error text are excluded from the diagram.

## Choose a record sink

`observe.NewRecordObserver` converts engine callbacks into `Record` values delivered through `Sink.Write(Record)`.

| Sink | Use | Finalization |
|---|---|---|
| `MemorySink` | Tests, demonstrations, assertions | Snapshot reads collected records |
| `LineSink` | Terminal or text logs | Check Flush errors |
| `SlogSink` | Existing slog logger, text or JSON | Follow the host handler's policy |
| `MultiSink` | Several destinations | Finalize each destination |
| `AsyncSink` | Bounded queue around a slow sink | Context-aware Flush/Close |

This helper demonstrates LineSink finalization. It needs `context`, `errors`, `os`, `pulse`, and `observe`; `g` is an assembled graph:

```go
func runLogged(ctx context.Context, g *flow.Graph, in flow.Inputs) error {
	sink := observe.NewLineSink(os.Stdout)
	obs, err := observe.NewRecordObserver(observe.ObserveConfig{
		Sink: sink, HostID: "app", TraceID: observe.NewTraceID(),
	})
	if err != nil {
		return err
	}
	runErr := g.Run(ctx, in, flow.WithExecObserver(obs))
	return errors.Join(runErr, sink.Flush())
}
```

Observer callbacks are synchronous on the execution path, so slow sinks extend wall-clock durations. AsyncSink moves delivery to a worker and backpressures when its queue is full by default. `DropOnFull` permits dropping; inspect Dropped. Flush waits for the enqueue boundary captured at the call, so later writes do not extend it. Close stops acceptance and performs final draining. Canceling the wait cannot forcibly stop a blocking inner operation that accepts no context.

## Records, callbacks, and recovery

A normally completed node usually produces a wait segment and a run segment. All-skipped inputs produce no run segment. A body returning NoValue still has a run segment, with skipped status. An aspect failing before waiting produces `pulse.node_finished`, with zero duration because timing was not measured. Exact callback counts, order, and the event table are in the [lifecycle reference](../reference/lifecycle.md).

Observer has no error return. Its panics are isolated and do not change node results. Check delivery failures through the sink's own error interface. Do not call Start or Wait on the same execution inside a callback; it runs on that execution's call path and may wait for itself.

A confirmed restored node emits Finished once without repeating its body, aspects, or Commit. It invents no Waiting, Running, or lifecycle events for children that were never created. RecordObserver does not generate business timing records from this lone completed/skipped Finished. Durable reports restoration through its own recovery events and persistent records.

## Attributes and data boundaries

Business dimensions belong in `Attrs`, with names such as `<component>.<field>`. Values support string, int64, float64, bool, and named versions of these types. Record fields do not store arbitrary business objects. Strings and errors can still contain sensitive data; hosts should supply processed attributes and error summaries.

The host generates a TraceID for one run or extracts it from incoming tracing data. Do not reuse it across unrelated requests. `observe.NewTraceID` does not produce a W3C trace-id. Supply host trace IDs and span semantics when integrating with W3C or OTel.

## Common errors and next steps

When logs mix runs, group by Execution and TraceID. For missing child records, check observer overrides and paths. If the graph stays running after nodes finish, confirm the host called Wait. Do not use snapshots as recovery plans or result containers.

The [lifecycle reference](../reference/lifecycle.md) gives exact facts, and the [error reference](../reference/errors.md) gives follow-up actions. [YAML assembly](./assembly.md) also provides Analyze without business execution.
