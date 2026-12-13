package yaml_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Luo-root/pulse"
	"github.com/Luo-root/pulse/fault"
	"github.com/Luo-root/pulse/flow"
	pulseyaml "github.com/Luo-root/pulse/yaml"
)

// 同一宿主运行多份文档。结果通过计划枚举，只有业务体需要预先知道键的类型。
func TestLoadRootOutputs(t *testing.T) {
	reg := pulse.NewRegistry()
	count := pulse.NewKey[int]("count")
	optional := pulse.NewKey[int]("optional")
	missing := pulse.NewKey[int]("missing")
	topic := pulse.NewKey[string]("topic")
	report := pulse.NewKey[string]("report")
	private := pulse.NewKey[string]("private")
	for _, key := range flow.Keys(count, optional, missing) {
		flow.MustRegisterKey(reg, key)
	}
	for _, key := range flow.Keys(topic, report, private) {
		flow.MustRegisterKey(reg, key)
	}
	reg.MustRegister("zero", func(rc *flow.RunCtx) error { return flow.Set(rc, count, 0) })
	reg.MustRegister("echo", func(rc *flow.RunCtx) error {
		s, err := flow.Get(rc, topic)
		if err != nil {
			return err
		}
		return flow.Set(rc, private, s)
	})
	opts := pulseyaml.LoadOptions{
		GraphID: "host",
		Graph: []flow.Option{func(g *flow.Graph) {
			if err := g.DeclareInput(pulse.NewPort(optional)); err != nil {
				t.Fatal(err)
			}
		}},
		AllowedOutputs: []flow.Port{pulse.NewPort(count), pulse.NewPort(missing), pulse.NewPort(optional), pulse.NewPort(report)},
	}
	type result struct {
		name  string
		value any
		state flow.SlotState
	}
	for _, tc := range []struct {
		doc  string
		want []result
	}{
		{`
nodes: [{id: source, uses: zero, provides: [{name: count, type: int}, {name: missing, type: int}]}]
outputs: [{name: optional, type: int}, {name: count, type: int}, {name: missing, type: int}]
`, []result{{"optional", nil, flow.SlotStatePending}, {"count", 0, flow.SlotStateReady}, {"missing", nil, flow.SlotStateSkipped}}},
		{`
seeds: [{key: {name: topic, type: string}, from: {kind: external}}]
graphs:
  child:
    nodes: [{id: echo, uses: echo, requires: [{name: topic, type: string}], provides: [{name: private, type: string}]}]
nodes: [{id: mounted, graph: child, in: {topic: topic}, out: {private: report}}]
outputs: [{name: report, type: string}]
`, []result{{"report", "ok", flow.SlotStateReady}}},
		{`
graphs:
  child:
    seeds: [{key: {name: topic, type: string}, from: {value: fixed}}]
    nodes: [{id: source, uses: zero, provides: [{name: count, type: int}]}]
nodes: [{id: mounted, graph: child, out: {topic: report}}]
outputs: [{name: report, type: string}]
`, []result{{"report", "fixed", flow.SlotStateReady}}},
		{`
seeds: [{key: {name: topic, type: string}, from: {value: forwarded}}]
graphs:
  child:
    nodes: [{id: source, uses: zero, provides: [{name: count, type: int}]}]
nodes: [{id: mounted, graph: child, in: {topic: topic}, out: {topic: report}}]
outputs: [{name: report, type: string}]
`, []result{{"report", "forwarded", flow.SlotStateReady}}},
	} {
		g, plan, err := pulseyaml.Load([]byte(tc.doc), reg, opts)
		if err != nil {
			t.Fatal(err)
		}
		top, err := pulseyaml.Analyze([]byte(tc.doc), opts)
		if err != nil || !reflect.DeepEqual(top.Graph.OutPorts, g.Topology().Graph.OutPorts) {
			t.Fatalf("预览出口和真实出口应一致：%+v, %v", top, err)
		}
		in, err := plan.Inputs(func(pulseyaml.SeedFrom) (any, error) { return "ok", nil })
		if err != nil {
			t.Fatal(err)
		}
		e, err := g.NewExecution(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		if err := e.Wait(); err != nil {
			t.Fatal(err)
		}
		ports := plan.Outputs()
		if len(ports) != len(tc.want) {
			t.Fatalf("出口数量不符：%+v", ports)
		}
		ports[0] = flow.Port{} // 调用方修改副本不能影响后续读取。
		for i, port := range plan.Outputs() {
			value, state, err := port.Read(e)
			if got := (result{port.Name(), value, state}); err != nil || got != tc.want[i] {
				t.Fatalf("输出 %d 得到 %+v, %v，预期 %+v", i, got, err, tc.want[i])
			}
		}
		if _, _, err := pulse.NewPort(private).Read(e); !errors.Is(err, fault.ErrUndeclared) {
			t.Fatalf("内部键不应可读：%v", err)
		}
	}
}

func TestRootOutputPreflight(t *testing.T) {
	reg := pulse.NewRegistry()
	value := pulse.NewKey[int]("value")
	stream := pulse.NewKey[flow.Stream[int]]("stream")
	native := pulse.NewKey[chan int]("native")
	flow.MustRegisterKey(reg, value)
	flow.MustRegisterKey(reg, stream)
	flow.MustRegisterKey(reg, native)
	reg.MustRegister("noop", func(*flow.RunCtx) error { t.Error("装配时不应运行节点"); return nil })
	const prefix = `
graphs:
  child:
    nodes: [{id: noop, uses: noop, provides: [{name: value, type: int}]}]
nodes: [{id: sub, graph: child, out: {value: value}}]
outputs: `
	allowed := []flow.Port{pulse.NewPort(value), pulse.NewPort(stream), pulse.NewPort(native)}
	for i, outputs := range []string{"[null]", "[{name: value, type: int}, null]"} {
		doc := []byte(prefix + outputs)
		opts := pulseyaml.LoadOptions{GraphID: "check", AllowedOutputs: allowed}
		_, previewErr := pulseyaml.Analyze(doc, opts)
		_, _, loadErr := pulseyaml.Load(doc, reg, opts)
		for _, err := range []error{previewErr, loadErr} {
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("outputs[%d]", i)) {
				t.Fatalf("空出口应指向原下标 %d，实际为 %v", i, err)
			}
		}
	}
	for _, tc := range []struct {
		name    string
		outputs string
		allow   []flow.Port
		preview bool
	}{
		{"default", "[{name: value, type: int}]", nil, true},
		{"different-type", "[{name: value, type: int}]", []flow.Port{pulse.NewPort(pulse.NewKey[string]("value"))}, true},
		{"duplicate", "[{name: value, type: int}, {name: value, type: int}]", allowed, false},
		{"missing-tag", "[{name: value}]", allowed, false},
		{"conflicting-tag", "[{name: value, type: string}]", allowed, false},
		{"stream", `[{name: stream, type: "pulse.Stream[int]"}]`, allowed, true},
		{"native", "[{name: native, type: chan int}]", allowed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := []byte(prefix + tc.outputs)
			opts := pulseyaml.LoadOptions{GraphID: "check", AllowedOutputs: tc.allow, ObserverFor: func(string) flow.Observer {
				t.Error("校验失败前不应创建观察者")
				return nil
			}}
			top, err := pulseyaml.Analyze(doc, opts)
			if (err == nil) != tc.preview || (top != nil) != tc.preview {
				t.Fatalf("静态预览结果异常：%+v, %v", top, err)
			}
			g, plan, err := pulseyaml.Load(doc, reg, opts)
			if err == nil || g != nil || plan != nil || !strings.Contains(err.Error(), "outputs[") {
				t.Fatalf("装配应拒绝出口：%v %v %v", g, plan, err)
			}
			if (tc.name == "default" || tc.name == "different-type") && !errors.Is(err, fault.ErrUndeclared) {
				t.Fatalf("未授权时须保留 ErrUndeclared：%v", err)
			}
		})
	}
}

// 根图在 Load 后仍可补齐来源，缺失时预览与校验都应诊断问题。
func TestRootOutputSource(t *testing.T) {
	doc := []byte("nodes: [{id: n, uses: noop}]\noutputs: [{name: result, type: int}]")
	reg := pulse.NewRegistry()
	key := pulse.NewKey[int]("result")
	flow.MustRegisterKey(reg, key)
	reg.MustRegister("noop", func(*flow.RunCtx) error { return nil })
	opts := pulseyaml.LoadOptions{GraphID: "source", AllowedOutputs: []flow.Port{pulse.NewPort(key)}}
	top, err := pulseyaml.Analyze(doc, opts)
	if err != nil || len(top.Problems) != 1 || !strings.Contains(top.Problems[0].Error(), "result") {
		t.Fatalf("缺失来源的预览：%v %v", top, err)
	}
	g, _, err := pulseyaml.Load(doc, reg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Validate().Err(); err == nil || err.Error() != top.Problems[0].Error() {
		t.Fatalf("缺失来源的校验：%v", err)
	}
	if err := g.DeclareInput(pulse.NewPort(key)); err != nil {
		t.Fatal(err)
	}
	if err := g.Validate().Err(); err != nil {
		t.Fatalf("补齐透传入口后应能校验：%v", err)
	}
}

func TestLoadLinearThreeNodes(t *testing.T) {
	in := pulse.NewKey[string]("demo.user_input")
	q := pulse.NewKey[string]("demo.query_text")
	docs := pulse.NewKey[string]("demo.context_docs")
	out := pulse.NewKey[string]("demo.final_text")

	reg := pulse.NewRegistry()
	flow.MustRegisterKey(reg, in)
	flow.MustRegisterKey(reg, q)
	flow.MustRegisterKey(reg, docs)
	flow.MustRegisterKey(reg, out)

	reg.MustRegister("demo.extract_text", func(rc *flow.RunCtx) error {
		v, err := flow.Get(rc, in)
		if err != nil {
			return err
		}
		return flow.Set(rc, q, strings.TrimSpace(v))
	})
	reg.MustRegister("demo.retrieve", func(rc *flow.RunCtx) error {
		v, err := flow.Get(rc, q)
		if err != nil {
			return err
		}
		return flow.Set(rc, docs, "doc:"+v)
	})
	var final string
	reg.MustRegister("demo.answer", func(rc *flow.RunCtx) error {
		d, err := flow.Get(rc, docs)
		if err != nil {
			return err
		}
		final = "ans:" + d
		return flow.Set(rc, out, final)
	})

	doc := []byte(`
version: 1
seeds:
  - key: { name: demo.user_input, type: string }
    from: { kind: literal, value: "  hello  " }
nodes:
  - id: extract_text
    uses: demo.extract_text
    requires: [{ name: demo.user_input, type: string }]
    provides: [{ name: demo.query_text, type: string }]
  - id: retrieve
    uses: demo.retrieve
    requires: [{ name: demo.query_text, type: string }]
    provides: [{ name: demo.context_docs, type: string }]
  - id: answer
    uses: demo.answer
    requires:
      - { name: demo.user_input, type: string }
      - { name: demo.query_text, type: string }
      - { name: demo.context_docs, type: string }
    provides: [{ name: demo.final_text, type: string }]
`)

	g, plan, err := pulseyaml.Load(doc, reg, pulseyaml.LoadOptions{GraphID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := plan.Inputs(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Run(context.Background(), inputs); err != nil {
		t.Fatal(err)
	}
	if final != "ans:doc:hello" {
		t.Fatalf("final = %q", final)
	}
}

func TestLoadTypeMismatch(t *testing.T) {
	reg := pulse.NewRegistry()
	flow.MustRegisterKey(reg, pulse.NewKey[string]("demo.q"))
	reg.MustRegister("n", func(*flow.RunCtx) error { return nil })
	doc := []byte(`
nodes:
  - id: n
    uses: n
    requires: [{ name: demo.q, type: int }]
    provides: []
`)
	_, _, err := pulseyaml.Load(doc, reg, pulseyaml.LoadOptions{GraphID: "test"})
	if err == nil || !strings.Contains(err.Error(), "type") {
		t.Fatalf("want type error, got %v", err)
	}
}

func TestLoadMissingUses(t *testing.T) {
	reg := pulse.NewRegistry()
	doc := []byte(`
nodes:
  - id: n
    requires: []
    provides: []
`)
	_, _, err := pulseyaml.Load(doc, reg, pulseyaml.LoadOptions{GraphID: "test"})
	if err == nil || !strings.Contains(err.Error(), "uses") {
		t.Fatalf("want uses error, got %v", err)
	}
}

func TestLoadUnknownFactory(t *testing.T) {
	reg := pulse.NewRegistry()
	doc := []byte(`
nodes:
  - id: n
    uses: missing
    requires: []
    provides: []
`)
	_, _, err := pulseyaml.Load(doc, reg, pulseyaml.LoadOptions{GraphID: "test"})
	if err == nil || !strings.Contains(err.Error(), "unknown factory") {
		t.Fatalf("want unknown factory, got %v", err)
	}
}

func TestLoadTimeoutRetryOrderCompiles(t *testing.T) {
	// 只验证 timeout+retry 能装上并跑通空图节点（无边）。
	reg := pulse.NewRegistry()
	out := pulse.NewKey[string]("demo.out")
	flow.MustRegisterKey(reg, out)
	reg.MustRegister("ok", func(rc *flow.RunCtx) error {
		return flow.Set(rc, out, "x")
	})
	doc := []byte(`
nodes:
  - id: n
    uses: ok
    requires: []
    provides: [{ name: demo.out, type: string }]
    timeout: 2s
    retry: { attempts: 2, delay: 1ms }
`)
	g, plan, err := pulseyaml.Load(doc, reg, pulseyaml.LoadOptions{GraphID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	_ = plan
	if err := g.Run(context.Background(), flow.Inputs{}); err != nil {
		t.Fatal(err)
	}
}

func TestApplyResolveAndSkip(t *testing.T) {
	reg := pulse.NewRegistry()
	a := pulse.NewKey[string]("demo.a")
	b := pulse.NewKey[string]("demo.b")
	flow.MustRegisterKey(reg, a)
	flow.MustRegisterKey(reg, b)
	reg.MustRegister("pass", func(rc *flow.RunCtx) error {
		if _, err := flow.Get(rc, a); err != nil {
			return err
		}
		// b 被 SkipSeed：下游不应依赖它；本节点只读 a
		return nil
	})
	doc := []byte(`
seeds:
  - key: { name: demo.a, type: string }
    from: { kind: env, env: PULSE_YAML_TEST_A }
  - key: { name: demo.b, type: string }
    skip: true
nodes:
  - id: n
    uses: pass
    requires: [{ name: demo.a, type: string }]
    provides: []
`)
	g, plan, err := pulseyaml.Load(doc, reg, pulseyaml.LoadOptions{GraphID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := plan.Inputs(func(from pulseyaml.SeedFrom) (any, error) {
		if from.Kind != "env" || from.Env != "PULSE_YAML_TEST_A" {
			t.Fatalf("unexpected from: %+v", from)
		}
		return "from-env", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Run(context.Background(), inputs); err != nil {
		t.Fatal(err)
	}
}

func TestLoadFileAndBadVersion(t *testing.T) {
	reg := pulse.NewRegistry()
	out := pulse.NewKey[string]("demo.out")
	flow.MustRegisterKey(reg, out)
	reg.MustRegister("ok", func(rc *flow.RunCtx) error {
		return flow.Set(rc, out, "x")
	})
	dir := t.TempDir()
	path := dir + "/g.yaml"
	body := []byte(`
version: 1
nodes:
  - id: n
    uses: ok
    requires: []
    provides: [{ name: demo.out, type: string }]
`)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	g, plan, err := pulseyaml.LoadFile(path, reg, pulseyaml.LoadOptions{GraphID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	_ = plan
	if err := g.Run(context.Background(), flow.Inputs{}); err != nil {
		t.Fatal(err)
	}

	_, _, err = pulseyaml.Load([]byte("version: 99\nnodes: [{id: n, uses: ok, requires: [], provides: []}]"), reg, pulseyaml.LoadOptions{GraphID: "test"})
	if err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("want version error, got %v", err)
	}
}

func TestLoadYAMLTimeoutFires(t *testing.T) {
	reg := pulse.NewRegistry()
	in := pulse.NewKey[string]("demo.wait")
	out := pulse.NewKey[string]("demo.out")
	flow.MustRegisterKey(reg, in)
	flow.MustRegisterKey(reg, out)
	reg.MustRegister("blocked", func(rc *flow.RunCtx) error {
		t.Fatal("should not run")
		return nil
	})
	// demo.wait 有来源（Start 的来源校验要求每个 Requires 都有来源），但它迟迟
	// 不写：n 会真的**在等**，这条用例测的就是 YAML 声明的 timeout 能不能打断等待段。
	reg.MustRegister("late", func(rc *flow.RunCtx) error {
		<-rc.Context().Done()
		return rc.Context().Err()
	})
	doc := []byte(`
nodes:
  - id: late
    uses: late
    requires: []
    provides: [{ name: demo.wait, type: string }]
  - id: n
    uses: blocked
    requires: [{ name: demo.wait, type: string }]
    provides: [{ name: demo.out, type: string }]
    timeout: 30ms
`)
	g, _, err := pulseyaml.Load(doc, reg, pulseyaml.LoadOptions{GraphID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	err = g.Run(context.Background(), flow.Inputs{})
	if err == nil {
		t.Fatal("want timeout error")
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("want timeout in error, got %v", err)
	}
}

func TestLoadAddRejectsDuplicateProvide(t *testing.T) {
	reg := pulse.NewRegistry()
	k := pulse.NewKey[string]("demo.dup")
	flow.MustRegisterKey(reg, k)
	reg.MustRegister("a", func(*flow.RunCtx) error { return nil })
	reg.MustRegister("b", func(*flow.RunCtx) error { return nil })
	doc := []byte(`
nodes:
  - id: n1
    uses: a
    requires: []
    provides: [{ name: demo.dup, type: string }]
  - id: n2
    uses: b
    requires: []
    provides: [{ name: demo.dup, type: string }]
`)
	_, _, err := pulseyaml.Load(doc, reg, pulseyaml.LoadOptions{GraphID: "test"})
	if err == nil {
		t.Fatal("want Add duplicate source error")
	}
}

func TestLoadGraphIDRequired(t *testing.T) {
	reg := pulse.NewRegistry()
	doc := []byte(`
nodes:
  - id: n
    uses: missing
    requires: []
    provides: []
`)
	_, _, err := pulseyaml.Load(doc, reg, pulseyaml.LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "graph id is required") {
		t.Fatalf("want graph id required error, got %v", err)
	}
}

// 字面量列表 seed：YAML 解出的 []any 由 SeedByName 对齐成登记的 []string，
// 开箱即用（不需要 resolve）。
func TestApplyLiteralListSeed(t *testing.T) {
	reg := pulse.NewRegistry()
	in := pulse.NewKey[[]string]("demo.in")
	count := pulse.NewKey[int]("demo.count")
	flow.MustRegisterKey(reg, in)
	flow.MustRegisterKey(reg, count)
	got := -1
	reg.MustRegister("count", func(rc *flow.RunCtx) error {
		v, err := flow.Get(rc, in) // 写入的不是 []string 就会在这里报错
		if err != nil {
			return err
		}
		got = len(v)
		return flow.Set(rc, count, got)
	})
	doc := []byte(`
version: 1
seeds:
  - key: {name: demo.in, type: "[]string"}
    from: {kind: literal, value: ["a", "b", "c"]}
nodes:
  - id: count
    uses: count
    requires: [{name: demo.in, type: "[]string"}]
    provides: [{name: demo.count, type: int}]
`)
	g, plan, err := pulseyaml.Load(doc, reg, pulseyaml.LoadOptions{GraphID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := plan.Inputs(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Run(context.Background(), inputs); err != nil {
		t.Fatal(err)
	}
	if got != 3 {
		t.Fatalf("node saw %d items, want 3", got)
	}
}

// 结构性元素（map→struct）不做字段猜测：报错指明元素与目标类型，
// 取值应由宿主的 resolve 回调给出。
func TestApplyLiteralStructElementNeedsResolve(t *testing.T) {
	type doc0 struct{ Name string }
	reg := pulse.NewRegistry()
	docs := pulse.NewKey[[]doc0]("demo.docs")
	out := pulse.NewKey[string]("demo.out")
	flow.MustRegisterKey(reg, docs)
	flow.MustRegisterKey(reg, out)
	reg.MustRegister("noop", func(rc *flow.RunCtx) error {
		return flow.Set(rc, out, "x")
	})
	tag := reflect.TypeOf([]doc0{}).String()
	doc := []byte(fmt.Sprintf(`
version: 1
seeds:
  - key: {name: demo.docs, type: %q}
    from: {kind: literal, value: [{name: x}]}
nodes:
  - id: n
    uses: noop
    requires: []
    provides: [{name: demo.out, type: string}]
`, tag))
	_, plan, err := pulseyaml.Load(doc, reg, pulseyaml.LoadOptions{GraphID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	// 值按目标类型形状对齐的失败（map 元素塞进 struct 字段）在建输入那一刻报。
	_, err = plan.Inputs(nil)
	if err == nil {
		t.Fatal("want error for map element into struct")
	}
	if !strings.Contains(err.Error(), "element 0") || !strings.Contains(err.Error(), "not assignable") {
		t.Fatalf("error should name the element and the mismatch: %v", err)
	}
}

// 一次 `Load` 的产物跑两次：两次各自正确、互不影响。
//
// 这是本阶段的验收项之一（「yaml 两条路一致」）：`SeedPlan` 只**产出一次运行的输入**，
// 不再往图里写值——所以同一份 `(g, plan)` 可以反复用，两轮的值由 resolve 每次给。
func TestLoadProductRunsTwice(t *testing.T) {
	ctx := context.Background()
	in := pulse.NewKey[string]("tw.in")
	out := pulse.NewKey[string]("tw.out")
	reg := pulse.NewRegistry()
	flow.MustRegisterKey(reg, in)
	flow.MustRegisterKey(reg, out)
	var seen []string
	reg.MustRegister("tw.echo", func(rc *flow.RunCtx) error {
		v, err := flow.Get(rc, in)
		if err != nil {
			return err
		}
		seen = append(seen, v)
		return flow.Set(rc, out, v+"!")
	})
	doc := []byte(`
version: 1
seeds:
  - key: {name: tw.in, type: string}
    from: {kind: caller}
nodes:
  - id: echo
    uses: tw.echo
    requires: [{name: tw.in, type: string}]
    provides: [{name: tw.out, type: string}]
`)

	g, plan, err := pulseyaml.Load(doc, reg, pulseyaml.LoadOptions{GraphID: "tw"})
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range []string{"a", "b"} {
		inputs, err := plan.Inputs(func(from pulseyaml.SeedFrom) (any, error) {
			if from.Kind != "caller" {
				t.Fatalf("第 %d 轮：unexpected from %+v", i+1, from)
			}
			return v, nil
		})
		if err != nil {
			t.Fatalf("第 %d 轮 Inputs: %v", i+1, err)
		}
		if err := g.Run(ctx, inputs); err != nil {
			t.Fatalf("第 %d 轮 Run: %v", i+1, err)
		}
	}
	if !reflect.DeepEqual(seen, []string{"a", "b"}) {
		t.Fatalf("两轮各该读到自己那一份，got %v", seen)
	}
	// 定义也没被这两轮写脏：同一份产物还能再取输入、再跑。
	again, err := plan.Inputs(func(pulseyaml.SeedFrom) (any, error) { return "c", nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Run(ctx, again); err != nil {
		t.Fatalf("第三轮 Run: %v", err)
	}
	if !reflect.DeepEqual(seen, []string{"a", "b", "c"}) {
		t.Fatalf("第三轮没读到自己那一份，got %v", seen)
	}
}
