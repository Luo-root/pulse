package pulse_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Luo-root/pulse"
	"github.com/Luo-root/pulse/fault"
	"github.com/Luo-root/pulse/flow"
	"github.com/Luo-root/pulse/observe"
	pulseyaml "github.com/Luo-root/pulse/yaml"
)

func TestFlowFacadeSkipError(t *testing.T) {
	const skipped = fault.ErrSkipped
	var skip *fault.SkipError
	err := fault.NoValue("result")
	if !errors.Is(err, skipped) || !errors.As(err, &skip) || !reflect.DeepEqual(skip.Keys, []string{"result"}) {
		t.Fatalf("NoValue 未保留跳过原因和键名: %v", err)
	}
}

func TestFlowFacadeComposesGraph(t *testing.T) {
	input := pulse.NewKey[int]("input")
	argument := pulse.NewKey[int]("argument")
	label := pulse.NewKey[string]("label")
	computed := pulse.NewKey[int]("computed")
	output := pulse.NewKey[int]("output")
	registry := pulse.NewRegistry()
	managedPublicOK(t, flow.RegisterKey(registry, input))
	managedPublicOK(t, flow.RegisterKey(registry, argument))
	managedPublicOK(t, flow.RegisterKey(registry, computed))
	parentIn, err := registry.ResolveKey(input.Name(), "int")
	managedPublicOK(t, err)
	childPorts, err := registry.KeyRefs([]flow.NameType{
		{Name: argument.Name(), Type: "int"},
		{Name: computed.Name(), Type: "int"},
	})
	managedPublicOK(t, err)
	childIn, childOut := childPorts[0], childPorts[1]

	child, err := pulse.New("child", "计算子图", flow.WithMaxRunning(1))
	managedPublicOK(t, err)
	managedPublicOK(t, child.DeclareInput(flow.PortRef(childIn), pulse.NewPort(label)))
	managedPublicOK(t, child.DeclareOutput(flow.PortRef(childOut)))
	var newNode func(string, string, []flow.KeyRef, []flow.KeyRef, func(*flow.RunCtx) error, ...flow.Aspect) *flow.Node = pulse.NewNode
	var requires func(...flow.Key[int]) []flow.KeyRef = flow.Requires[int]
	inputs := flow.Deps(requires(argument), flow.Requires(label))
	managedPublicOK(t, child.Add(newNode("work", "读取动态端口与固定输入", inputs, flow.Provides(computed), func(rc *flow.RunCtx) error {
		if err := flow.WaitAll(rc, inputs...); err != nil {
			return err
		}
		value, err := flow.Get(rc, argument)
		if err != nil {
			return err
		}
		text, err := flow.Get(rc, label)
		if err != nil {
			return err
		}
		return flow.Set(rc, computed, value+len(text))
	}, flow.Retry(1, 0))))

	root, err := pulse.New("root", "挂载计算子图", flow.WithMaxRunning(2))
	managedPublicOK(t, err)
	managedPublicOK(t, root.DeclareInput(flow.PortRef(parentIn)))
	managedPublicOK(t, root.DeclareOutput(pulse.NewPort(output)))
	managedPublicOK(t, flow.Sub(root, "mount", "混用类型化键与动态绑定", []flow.SubBind{
		flow.InRef(parentIn, childIn),
		flow.Fix(label, "ok"),
		flow.OutRef(childOut, flow.Provides(output)[0]),
	}, child))
	managedPublicOK(t, root.Validate().Err())

	hooks := publicCheckpointStreamHooks()
	hooks.StreamHooks = nil
	hooks.OpenChild = func(_ context.Context, request flow.CheckpointChild) ([]flow.NodeCheckpoint, error) {
		if request.Site.Path != "mount" || len(request.Bindings) != 1 || request.Bindings[0].Child.Name != argument.Name() {
			return nil, fmt.Errorf("unexpected child checkpoint request: %+v", request)
		}
		return nil, nil
	}
	var finished flow.Site
	observer := flow.ObserverFunc{GraphFinished: func(site flow.Site, reason flow.NodeFinishReason, err error) {
		if site.Path == "" && reason == flow.NodeCompleted && err == nil {
			finished = site
		}
	}}
	var in flow.Inputs
	managedPublicOK(t, flow.Seed(&in, input, 40))
	options := []flow.ExecOption{flow.WithExecObserver(observer), flow.WithExecCheckpoint("root", hooks)}
	execution, err := root.NewExecution(managedPublicContext(t), in, options...)
	managedPublicOK(t, err)
	defer execution.Cancel()
	var graph *flow.Graph = execution.Graph()
	if graph != root {
		t.Fatalf("Execution.Graph() = %p, want %p", graph, root)
	}
	managedPublicOK(t, execution.Start())
	managedPublicOK(t, execution.Wait())
	if want := execution.Site(); finished != want {
		t.Fatalf("GraphFinished site = %+v, want %+v", finished, want)
	}
	var readOutput func(*flow.Execution, flow.Key[int]) (int, flow.SlotState, error) = flow.ReadOutput[int]
	value, state, err := readOutput(execution, output)
	managedPublicOK(t, err)
	if value != 42 || state != flow.SlotStateReady {
		t.Fatalf("ReadOutput = (%d, %s), want (42, ready)", value, state)
	}
}

func TestFlowFacadeComposesManagedStream(t *testing.T) {
	ctx := managedPublicContext(t)
	g, err := pulse.New("stream", "从宿主订阅受管流")
	managedPublicOK(t, err)
	key := pulse.NewKey[flow.Stream[int]]("messages")
	managedPublicOK(t, g.DeclareOutput(pulse.NewPort(key)))
	managedPublicOK(t, flow.ProduceStream(g, "source", "发送一条消息", key, func(_ *flow.RunCtx, writer *flow.StreamWriter[int]) error {
		return writer.Send(7)
	}, flow.WithBuffer(1)))

	execution, err := g.NewExecution(ctx, flow.Inputs{}, flow.WithExecMaxRunning(1))
	managedPublicOK(t, err)
	defer execution.Cancel()
	var subscribe func(*flow.Execution, flow.Key[flow.Stream[int]]) (*flow.StreamSubscription[int], error) = flow.SubscribeStream[int]
	subscription, err := subscribe(execution, key)
	managedPublicOK(t, err)
	managedPublicOK(t, execution.Start())
	var delivery flow.Delivery[int]
	delivery, err = subscription.Receive(ctx)
	managedPublicOK(t, err)
	if delivery.Value != 7 || delivery.Sequence != 1 {
		t.Fatalf("Receive = %+v, want value 7 at sequence 1", delivery)
	}
	managedPublicOK(t, delivery.Ack())
	if _, err := subscription.Receive(ctx); err != io.EOF {
		t.Fatalf("Receive after Ack = %v, want io.EOF", err)
	}
	managedPublicOK(t, execution.Wait())
}

func TestFlowFacadeComposesAdapters(t *testing.T) {
	const document = `
version: 1
seeds:
  - key: {name: input, type: int}
    from: {kind: literal, value: 40}
graphs:
  child:
    nodes:
      - id: work
        uses: increment
        requires: [{name: argument, type: int}]
        provides: [{name: computed, type: int}]
nodes:
  - id: mount
    graph: child
    in: {argument: input}
    out: {computed: output}
`
	input := pulse.NewKey[int]("input")
	argument := pulse.NewKey[int]("argument")
	computed := pulse.NewKey[int]("computed")
	output := pulse.NewKey[int]("output")
	registry := pulse.NewRegistry()
	managedPublicOK(t, flow.RegisterKey(registry, input))
	managedPublicOK(t, flow.RegisterKey(registry, argument))
	managedPublicOK(t, flow.RegisterKey(registry, computed))
	managedPublicOK(t, flow.RegisterKey(registry, output))
	var runs atomic.Int32
	var increment flow.RunFunc = func(rc *flow.RunCtx) error {
		runs.Add(1)
		value, err := flow.Get(rc, argument)
		if err != nil {
			return err
		}
		return flow.Set(rc, computed, value+2)
	}
	managedPublicOK(t, registry.Register("increment", increment))

	sink := &observe.MemorySink{}
	observer, err := observe.NewRecordObserver(observe.ObserveConfig{Sink: sink})
	managedPublicOK(t, err)
	var mounts []string
	opts := pulseyaml.LoadOptions{
		GraphID: "adapter",
		Graph: []flow.Option{flow.WithObserver(observer), func(g *flow.Graph) {
			managedPublicOK(t, g.DeclareOutput(pulse.NewPort(output)))
		}},
		ObserverFor: func(path string) flow.Observer {
			mounts = append(mounts, path)
			return observer
		},
	}
	analyzed, err := pulseyaml.Analyze([]byte(document), opts)
	managedPublicOK(t, err)
	if len(mounts) != 0 || sink.Len() != 0 || runs.Load() != 0 {
		t.Fatalf("Analyze caused side effects: observers=%v records=%d runs=%d", mounts, sink.Len(), runs.Load())
	}
	var graph *flow.Graph
	graph, plan, err := pulseyaml.Load([]byte(document), registry, opts)
	managedPublicOK(t, err)
	if loaded := graph.Topology(); !reflect.DeepEqual(analyzed, loaded) || len(analyzed.Problems) != 0 {
		t.Fatalf("Analyze topology = %+v, Load topology = %+v", analyzed, loaded)
	}
	if !reflect.DeepEqual(mounts, []string{"mount"}) || sink.Len() != 0 || runs.Load() != 0 {
		t.Fatalf("Load side effects: observers=%v records=%d runs=%d", mounts, sink.Len(), runs.Load())
	}

	// 把子图自产的 computed 再接成输入，两个入口都应返回同一来源冲突。
	conflict := strings.Replace(document, "in: {argument: input}", "in: {argument: input, computed: input}", 1)
	badTopology, analyzeErr := pulseyaml.Analyze([]byte(conflict), opts)
	badGraph, badPlan, loadErr := pulseyaml.Load([]byte(conflict), registry, opts)
	for _, result := range []struct {
		entry string
		err   error
	}{{"Analyze", analyzeErr}, {"Load", loadErr}} {
		if !errors.Is(result.err, fault.ErrDuplicateSource) {
			t.Errorf("%s conflict = %v, want ErrDuplicateSource", result.entry, result.err)
		}
	}
	if badTopology != nil || badGraph != nil || badPlan != nil || len(mounts) != 1 || sink.Len() != 0 || runs.Load() != 0 {
		t.Fatal("rejected assembly returned partial results or invoked observers or nodes")
	}

	in, err := plan.Inputs(nil)
	managedPublicOK(t, err)
	execution, err := graph.NewExecution(managedPublicContext(t), in)
	managedPublicOK(t, err)
	defer execution.Cancel()
	managedPublicOK(t, execution.Start())
	managedPublicOK(t, execution.Wait())
	value, state, err := flow.ReadOutput(execution, output)
	managedPublicOK(t, err)
	if value != 42 || state != flow.SlotStateReady || runs.Load() != 1 {
		t.Fatalf("ReadOutput = (%d, %s), runs = %d; want (42, ready), 1 run", value, state, runs.Load())
	}

	nodes := execution.Snapshot().Nodes
	if len(nodes) != 1 || nodes[0].Child == nil {
		t.Fatalf("root nodes = %+v, want mount with its child execution", nodes)
	}
	child := nodes[0].Child.Site()
	if child.Execution == execution.ID() || child.Path != "mount" || child.Graph != "adapter/mount" {
		t.Fatalf("unexpected child execution site: %+v", child)
	}
	records := sink.Snapshot()
	wantEvents := []string{observe.EventGraphStarted, observe.EventNodeWaitFinished, observe.EventNodeRunFinished, observe.EventGraphFinished}
	for _, site := range []flow.Site{execution.Site(), child} {
		var events []string
		for _, record := range records {
			id, _ := observe.Get[string](record.Attrs, flow.AttrExecution)
			if id != site.Execution {
				continue
			}
			graphID, _ := observe.Get[string](record.Attrs, flow.AttrGraph)
			path, hasPath := observe.Get[string](record.Attrs, flow.AttrPath)
			if graphID != site.Graph || path != site.Path || hasPath != (site.Path != "") || record.Err != nil {
				t.Fatalf("unexpected observer record for %v: %+v", site, record)
			}
			events = append(events, record.Event)
		}
		if !reflect.DeepEqual(events, wantEvents) {
			t.Fatalf("events for %v = %v, want %v", site, events, wantEvents)
		}
	}
	if len(records) != 2*len(wantEvents) {
		t.Fatalf("record count = %d, want %d", len(records), 2*len(wantEvents))
	}
}

func TestFlowFacadeStopUsesCanonicalSentinel(t *testing.T) {
	g, key, ctx := hostStreamGraph(t)
	stopped := make(chan struct{})
	sendResult := make(chan error, 1)
	managedPublicOK(t, flow.ProduceStream(g, "source", "宿主停止后尝试发送", key, func(rc *flow.RunCtx, writer *flow.StreamWriter[int]) error {
		select {
		case <-stopped:
			err := writer.Send(1)
			sendResult <- err
			return err
		case <-rc.Context().Done():
			return rc.Context().Err()
		}
	}))
	execution, err := g.NewExecution(ctx, flow.Inputs{})
	managedPublicOK(t, err)
	defer execution.Cancel()
	subscription, err := flow.SubscribeStream(execution, key)
	managedPublicOK(t, err)
	managedPublicOK(t, execution.Start())
	managedPublicOK(t, subscription.Stop(ctx))

	close(stopped)
	managedPublicOK(t, execution.Wait())
	select {
	case err := <-sendResult:
		if err != fault.ErrStreamStopped {
			t.Fatalf("Send after Stop = %v, want %v", err, fault.ErrStreamStopped)
		}
	default:
		t.Fatal("producer did not attempt Send after Stop")
	}
}
