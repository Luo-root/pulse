# Migration

**This upgrade breaks source compatibility.** Pulse has removed `core/flow` and `core/errors`. The root package `pulse` exports only `New`, `NewNode`, `NewKey`, `NewPort`, and `NewRegistry`. Update application code, tests, and extensions that use the removed entries together. [Installation and versions](../guide/installation.md) · [Release history](https://github.com/Luo-root/pulse/releases)

## Check execution behavior

The following behavior changes require a minor release during 0.x. Check option builders, cancellation timing, and error handling when upgrading.

| Scenario | Migration |
| --- | --- |
| Reusing options | `WithAspects`, `WithExecAspects`, and `WithStreamAspects` copy the aspect list when you create the option. Rebuild it after editing the slice. Graph constructors skip `nil` options. |
| Host cancellation | The engine checks the original host context before entering node code or admitting new stream work, including after queueing. Settle deliveries already received as usual. After a successful `Wait`, a live read context can still receive `io.EOF`. |
| Managed streams | Move `WithStreamSource` from `ConsumeStream` to `ProduceStream`, `TeeStream`, or `OpenStream`. With checkpoints, omit the option for the default `TeeStream` source or supply a nonempty ID. Before startup, use `errors.Is(err, fault.ErrUndeclared)` for subscriptions to missing or mistyped outputs. |
| Retry and observation | A panic in `Is`, `As`, or `Unwrap` during engine error inspection stops retries. Correct the faulty method. The decision is the same with and without observation. |

## Map public entry points

| Existing code | Import | Purpose |
| --- | --- | --- |
| `New`, `NewNode`, `NewKey`, `NewPort`, `NewRegistry` from `core/flow` | `github.com/Luo-root/pulse` | Create graphs, nodes, keys, ports, and registries |
| `pulse.Get`, `pulse.Set`, `pulse.Graph`, `pulse.Node`, `pulse.Key`, `pulse.RunCtx` | `github.com/Luo-root/pulse/flow` | Read and write slots and name workflow types |
| Other `core/flow` entries or the corresponding workflow API from earlier root packages | `github.com/Luo-root/pulse/flow` | Declare dependencies, supply inputs, run, read results, use streams and checkpoints |
| `core/errors` or earlier root-package error contracts | `github.com/Luo-root/pulse/fault` | Match sentinels, inspect structured errors, and classify causes |
| `observe`, `yaml` | Original paths | Record events and assemble declarative workflows |

The old `core/flow` package also used `pulse` as its default name. Check the import path in each file before changing calls. For example, create a key with `pulse.NewKey[int]`, use `flow.Key[int]` in signatures, and call `flow.Get` and `flow.Set` in node callbacks. `Add`, `Validate`, and `NewExecution` are methods of `Graph`. `Start` and `Wait` are methods of `Execution`. [Complete example](../guide/quickstart.md)

If the compiler still reports a missing package, follow the import chain in the diagnostic. Durable users need the root module and each selected storage or distributed module to use the new imports. Run `go list -m all` in each application module to confirm the selected versions, then run `go test ./...`.

Run `go doc github.com/Luo-root/pulse/flow Graph` in your application module to see the method signatures and documentation for `Graph`. Go limits individual method lookups on aliases. Looking up the type shows the synchronized `Add` and `Validate` contracts in the public package. [flow reference](../packages/flow/)

## Migrate to the shared error package

Use `errors.Is(err, fault.ErrSkipped)` to match the skip sentinel and `errors.As` to inspect `*fault.SkipError` or `*fault.CheckpointError`. `fault.NoValue` creates a node skip signal. See the [fault reference](../packages/fault/) for the sentinels, structured errors, and their scope.

The writable sentinel variables in early root packages are now constants with an `Error()` method. Define application errors separately. Encoding a sentinel directly as JSON or YAML now produces an error string instead of an empty object. This includes cases where `Snapshot().Graph.Err` or `observe.Record.Err` holds a sentinel. Define an explicit error field when exposing a fixed wire format. The built-in `SlogSink` and `LineSink` use error text.

## Type tags and stored runs

Update Go imports and calls only. Historical paths in stored type tags contribute to definition fingerprints. Keep the original values in YAML and persisted records.

1. **Check YAML.** Use `reg.TypeTagOf(name)` to generate `requires[].type`, `provides[].type`, and `seeds[].key.type`. For example, `flow.Site` uses `pulse.Site`, `flow.Stream[int]` uses `pulse.Stream[int]`, and `fault.CheckpointError` uses `errors.CheckpointError`. In an application type such as `Payload[flow.Site]`, the type argument can still include `github.com/Luo-root/pulse/core/flow.Site`. The registry accepts known historical spellings for the registered type. Use one spelling throughout each key and its connected ports, then check the configuration with `yaml.Load` and the real registry. `yaml.Analyze` uses the labels present in the document.
2. **Check reflection and encoding.** Aliases preserve assignability and method sets. `reflect.Type.PkgPath()` reports the defining package, and `reflect.Type.String()` can differ from the stable tag. If your application encodes interface values with Gob, configure the stored name explicitly. For data written under the original root name, use `gob.RegisterName("github.com/Luo-root/pulse.Site", flow.Site{})` on both the reader and writer. Gob shares one registry across a process. Registering multiple names for the same type causes a panic.
3. **Check Durable recovery.** Use copies of stored records and the matching Durable implementation to verify `Resume`, subsequent writes, and rollback. Keep the old binary, configuration, business version, codec IDs, and codec versions. Continuing an old run preserves its recorded definition digest. A new run uses stable tags to compute its definition fingerprint. A rollback target must recognize that fingerprint. A real topology or codec change still produces `durable.ErrConflict`. Distributed tasks require workers matching the original route. [Historical record support](https://github.com/Luo-root/pulse-durable/issues/163)

## Migrate to the validation report

`(*Graph).Validate()` returns a `flow.ValidationReport`. `Errors` lists issues that prevent the definition from passing validation, and `Warnings` lists risks that depend on runtime conditions. With warnings alone, validation succeeds and seals the entire definition tree. `Err()` returns the first error, or `nil` when `Errors` is empty. Callers that use `Validate` as a `func() error` can wrap `g.Validate().Err()` in a function.

```go
report := g.Validate()
for _, warning := range report.Warnings {
    log.Print(warning)
}
if err := report.Err(); err != nil {
    return err
}
```

## Node sugar constructors gain a description

`Join`, `FanOut`, `Produce`, `Consume`, and `Tee` now take `description string` after `g, id`. Add a business description or `""` after the node ID; shift the remaining arguments one position to the right. Callbacks, aspects, and stream options keep their meanings.

```go
Join(g, id, description, ins, out, fn, aspects...)
FanOut(g, id, description, in, outs, fn, aspects...)
Produce(g, id, description, out, fn, opts...)
Consume(g, id, description, in, fn, opts...)
Tee(g, id, description, in, outs, opts...)
```

These show argument shapes. Every FanOut worker shares the description and retains its existing `id-1` through `id-N` identity. The description is static metadata in Topology / Snapshot, with no runtime setter.

## Local aspect options for stream nodes

`Produce`, `Consume`, and `Tee` accept `WithStreamAspects(aspects ...Aspect) StreamOption` for local aspects. Produce/Tee can combine it with existing `WithBuffer` options. Consume gains `opts ...StreamOption`; existing direct calls without options still work. Code storing an instantiated Consume function as a fixed function type must update that type to include variadic StreamOption or adapt it through a wrapper.

Repeated `WithStreamAspects` options append in declaration order. Graph aspects wrap execution aspects, which wrap local aspects. The option copies the input slice at creation, and applications and assembled nodes keep independent lists. Options are reusable; callers still synchronize business state captured by aspect closures. Empty configurations are valid, and nil StreamOption values are ignored.

Consume creates no send buffer: a positive `WithBuffer` fails during assembly without leaving a node. Zero and negative sizes retain the existing no-change rule. Local Timeout covers input waits, channel operations, and callbacks; expiry cancels and waits for inner work to exit, and a truncated stream remains an execution failure. Produce/Tee still reject Retry write staging. Whole-node Retry on Consume cannot rewind or replay consumed elements. See the complete [streams example](../guide/streams.md).

## Managed streams, live Sub, and incremental recovery

| Migration area | Native compatibility behavior | Managed contract |
|---|---|---|
| Keys and helpers | Key[<-chan T], Produce/Consume/Tee remain | Key[Stream[T]], ProduceStream/ConsumeStream/TeeStream, with description after id |
| Reading | Taking from a channel has no acknowledgement | Receive yields Delivery; explicit Ack releases total in-flight capacity; Nack requeues the same sequence |
| Buffer and quota | Default unbuffered, quota held throughout, conservative capacity checks | Default in-flight limit 1; managed waits release quota and reacquire before business resumes; purely managed pipelines progress with quota 1 |
| Retry | No automatic rewind or message reliability | Finite HandleMessage; progressive SendAt continues by explicit source cursor |
| Sub | Old docs described all outputs waiting for completion | In stably binds pending slots; Stream/native-channel Out binds early; ordinary Out waits for successful child.Wait |
| Host | ReadOutput only after Wait | SubscribeStream after NewExecution and before Start; consume and Ack or Stop |
| Checkpoints | Native and nested channels remain rejected | Four ordinary hooks remain valid; optional complete six-entry StreamHooks separate messages from descriptors |

Native helpers support WithStreamAspects but reject WithStreamSource/WithMessageHandling; they do not silently acquire reliability. ConsumeStream rejects positive WithBuffer; ProduceStream rejects nonempty message handling. WithMessageHandling configures finite managed consumer/Tee attempts. Failed results stay unpublished; closures and external effects do not roll back.

Sub has no aggregate input gate. All skipped inlets still create a child whose independent sources may run. Ordinary Retry rejects actual external streams; absence proven through nested bindings remains normal. Complete finite internal pipelines bridging only ordinary values may retry together. Multiple Out aliases of a completed stream share one recovery ledger; the body stays skipped while Done and the tail are rebuilt. Active sources without continuation promises reject recovery. A host subscription makes a pass-through inlet required for this run, needing Seed/SkipSeed. Wait does not drain for the host. See the [stream guide](../guide/streams.md) and [checkpoint reference](./checkpoint.md). Durable provides storage and process recovery.

## Migrate object responsibilities first

| Concern | Before migration | Current usage |
|---|---|---|
| Graph | One run's definition, slots, context, and error | Reusable static definition |
| Context | Bound when constructing the graph | Supplied to NewExecution or Run |
| External data | Written into the graph object | Declare an input, then write this run's Inputs |
| Execution control | Graph handles start, wait, and error | Execution handles Start, Wait, Err, Cancel |
| Repeated runs | Rebuild the run object | Create multiple Executions from one Graph |
| Observer callbacks | Identified by graph ID | Site carries Graph, Execution, Path |

Do not add Reset to a definition or cache the last Execution as its state. Cross-run business state belongs to the host, not implicitly to Graph slots.

## Current construction entries

Import `github.com/Luo-root/pulse` and `github.com/Luo-root/pulse/flow`. Place this fragment in an assembly function returning `error`. Pass an empty string for any description you want to omit.

```go
request := pulse.NewKey[string]("request")
result := pulse.NewKey[string]("result")
g, err := pulse.New("migration-demo", "Reusable processing flow")
if err != nil {
	return err
}
if err := g.DeclareInput(pulse.NewPort(request)); err != nil {
	return err
}
if err := g.DeclareOutput(pulse.NewPort(result)); err != nil {
	return err
}
if err := g.Add(pulse.NewNode("copy", "Forward the request",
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

Use `g.Run(ctx, in)` and handle its error when no result handle is needed. For results or progress, create an Execution, Start successfully, Wait, then call `flow.ReadOutput(e, result)`. The complete host sequence is in [inputs and outputs](../guide/inputs-outputs.md).

The first argument to Seed, SkipSeed, and both name-based input entries is now the address of Inputs. Ports belong to definitions; values belong to this run. Missing required inputs fail at NewExecution/Start rather than waiting for timeout. Zero keys, duplicate input writes, and nil interface inputs are rejected explicitly.

## Migrate topology and children

Successful Validate seals the entire subtree, as does successful Start. Move declarations that could previously be appended before the first successful validation. Use Topology to query structure and problems without assuming definitions remain mutable after validation.

Sub mounts an assembled child definition using an ID, description, binds, and child. Its interface must consist of DeclareInput/DeclareOutput ports. In carries parent values into the child; Out bridges child outputs back. Fix/FixSkip supply mount-specific inputs. Every run and mount has an independent child execution with cancellation derived from the parent node context.

Build static subtrees at assembly time. Supply per-run values through input ports rather than storing them in the child definition.

## Migrate observation, results, and retry

`WithMessageRetry` and `RetryPolicy.MessageOption()` stop local retries for engine-classified cancellations and error inspection failures. These errors bypass `RetryIf` even through `%w` wrappers. The previous message path could invoke the handler again and acknowledge the delivery. Independent RPC timeouts remain eligible for retry.

`flow.Snapshot` gains a `Waits` field. Use named fields for literal snapshots, such as `flow.Snapshot{Graph: graph, Nodes: nodes}`. Serializing the full snapshot includes this new field. Opt in to wait tracking with `flow.WithExecWaitTracking()`.

Each nested execution appends its own mount and sequence to the parent ID. For example, `root#1/a#2/a/b#3` becomes `root#1/a#2/b#3`. Use `Site.Execution` to distinguish instances, `Site.Path` to locate the mount (`a/b` here), and Durable's RunID to correlate a persisted run.

Every custom Observer callback receives Site. Preserve Execution and nonempty Path in records rather than grouping concurrent runs by Graph alone. Give each run a fresh TraceID. WithExecObserver overrides are suitable when reusing a definition.

Snapshots belong to Execution and contain no business values. Static structure belongs to Topology; pass WithMermaidSnapshot to Topology for state diagrams. Hosts read declared outputs only, checking error before ready, skipped, or optional pass-through pending. Callers of transitional value-bearing snapshots should move to ReadOutput.

Failed Retry attempts now stage and discard outputs, so downstream nodes never see failed versions. Success or normal skipping commits the write set. Custom aspects that repeatedly call next are no longer legal retries; use built-in Retry. An error chain containing CheckpointError stops Retry even when this graph has no checkpoints: an unconfirmed reliable operation may already have taken effect. Business code still owns external-effect idempotency. See [retry, timeout, and cancellation](../guide/retry-cancellation.md).

Existing Observers need no additional methods. For aspect facts, implement optional AspectObserver or use RecordObserver to receive Retry/Timeout records automatically. The original five lifecycle callback counts remain unchanged. Independent RPC context errors remain failures; local Cancel cleanup after returning does not relabel them as cancellation. See [observation](../guide/observability.md) for phases and attribution.

Timeout cancels its inner context at expiry and waits for the body to exit. Code that depended on forced return at the deadline must make blocking operations honor rc.Context and finish its own work before the node returns.

## Unicode and UTF-8 quoting in text logs

`observe.AppendTextValue` now checks non-ASCII text using the same rules as slog.TextHandler: Unicode whitespace, non-printable characters and invalid UTF-8 trigger Go string quoting and escaping. For example, `a…b` containing U+0085, U+009B, U+2028 or U+00A0 is quoted with that character escaped, and byte FF is encoded as `\xff`. The valid replacement character U+FFFD also conservatively triggers quoting. Ordinary Chinese text and printable emoji retain their original output.

The rule applies to attribute keys and string values, source, host, error, trace, and host renderers using these primitives. Corresponding fragments from the built-in LineSink and AppendTextValue / AppendAttrs / AppendAttrsExcept remain byte-identical. Text-log parsers and fixed-output assertions should update expectations for these inputs and decode quoted fields as Go string literals.

## Migrate YAML and recovery integrations

`yaml.Document` adds `Outputs` and `yaml.LoadOptions` adds `AllowedOutputs`. Switch positional Go literals for these structs to named fields, for example `yaml.LoadOptions{GraphID: "report"}`. Existing documents can continue to use host-declared outlets. Upgrade the loader and configure allowed ports before adopting root `outputs`. Older loaders reject unknown fields. To roll back, restore the previous documents and manual declarations first. [Assembly example](../guide/assembly.md)

YAML Load returns a definition and SeedPlan, with no execution context in assembly options. Resolve plan.Inputs for each run, then supply ctx and Inputs to execution. Complete added root declarations before Validate.

Analyze takes YAML bytes and LoadOptions without Registry. Its types are document labels; Load and Inputs still verify actual types and values. Install observers and per-run configuration through definition or Execution entries. Declaration preview does not execute those callbacks.

Load and Analyze now reject unknown configuration fields and additional YAML documents. Put custom business data inside `from.value`, or interpret custom `from.kind` values in a host resolver; do not add undeclared fields to configuration structures. Load separate documents separately instead of depending on the previous first-document-only behavior.

Recovery uses explicit WithExecCheckpoint and RestoreNodes. Snapshot is not a persistent recovery interface. Stable RunIDs, versions, codecs, storage, and ownership belong to Durable. Ordinary executions need no reliable hooks. See [checkpoints](./checkpoint.md).

## Validate after upgrading

1. Compile all call sites, checking context placement, descriptions, input addresses, and execution handles.
2. Verify business results for present values, normal skipping, real failure, and cancellation separately.
3. Run one definition twice and check captured business state under concurrent runs or multiple child mounts.
4. Verify that failed Retry writes are no longer visible and review external idempotency boundaries.
5. Update both languages and copyable examples, then run project tests.

Compilation alone cannot prove that skipping and failure stay distinct or that shared business objects are concurrency-safe. For execution failures, consult the [error reference](./errors.md), then [lifecycle](./lifecycle.md) for startup and finalization conditions.

## Next steps

Use the [guides](../guide/orchestration.md) to update individual topics. When reading implementation or historical designs, use this page's version scope to distinguish released APIs, current development behavior, and future plans.
