package yaml

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/Luo-root/pulse"
	"github.com/Luo-root/pulse/fault"
	"github.com/Luo-root/pulse/flow"
	goyaml "gopkg.in/yaml.v3"
)

// Document 是声明式流程图的解码形态。
type Document struct {
	// Version 缺省、0 或 1 接受；显式数值须为 YAML 整数，浮点与越界值拒绝。
	Version int `yaml:"version"`
	// Description 是人可读的说明，落到**根图**的 `Description()`（`""` = 没写）。
	// 它不参与任何语义、校验与拓扑结果，只出现在 `Topology()` / `Snapshot()` 这类
	// 给人看的出口上。子图各写各的（`graphs.<名>.description`）。
	Description string `yaml:"description"`
	// Graphs 是可复用子图（名字在文档内唯一）：`nodes[].graph` 指向它。
	// 子图引用的是这张**扁平**的表，递归靠「图引用图」表达，环在 Load 期拦。
	Graphs map[string]GraphSpec `yaml:"graphs"`
	Seeds  []SeedSpec           `yaml:"seeds"`
	Nodes  []NodeSpec           `yaml:"nodes"`
	// Observer 仅文档提示位：Load 忽略。观察者走 LoadOptions.Graph / ObserverFor。
	Observer string `yaml:"observer"`
	// Outputs 按文档顺序声明根图的普通结果，须经 LoadOptions.AllowedOutputs 授权。
	Outputs []KeySpec `yaml:"outputs,omitempty"`
}

// KeySpec 是 YAML 中的 {name, type}。
type KeySpec struct {
	Name string `yaml:"name"`
	Type string `yaml:"type"`
}

// SeedFrom 描述 Seed 引用（宿主执行 IO）。
type SeedFrom struct {
	Kind  string `yaml:"kind"` // literal | env | file | context
	Value any    `yaml:"value,omitempty"`
	Env   string `yaml:"env,omitempty"`
	Path  string `yaml:"path,omitempty"`
	Key   string `yaml:"key,omitempty"`
}

// SeedSpec 一条 Seed / SkipSeed 计划。
type SeedSpec struct {
	Key  KeySpec  `yaml:"key"`
	From SeedFrom `yaml:"from"`
	Skip bool     `yaml:"skip"`
}

// RetrySpec 内建 Retry。
type RetrySpec struct {
	Attempts int           `yaml:"attempts"`
	Delay    time.Duration `yaml:"delay"`
}

// NodeSpec 一个声明式节点（拓扑归 YAML）。
//
// 两种形态二选一：**工厂节点**（`uses`：Run 来自注册表）或**子图节点**
// （`graph`：这张图就是这一步的拓扑，边界由 `in` / `out` 声明）。
type NodeSpec struct {
	ID string `yaml:"id"`
	// Description 落到这个节点（子图节点则落在**父侧那个挂载节点**上）的
	// `Description()`；`""` = 没写。不参与任何语义与校验。
	Description string `yaml:"description"`
	// Uses 是注册表里的工厂名（工厂节点）。
	Uses string `yaml:"uses"`
	// Graph 是 Document.Graphs 里的子图名（子图节点）：这个节点 = 装一张子图。
	Graph string `yaml:"graph"`
	// In 是父 → 子的绑定，一律 `子键: 父键`（子图要的键 ← 父图的键）。
	In map[string]string `yaml:"in"`
	// Out 是子 → 父的绑定，同样 `子键: 父键`（子图产出的键 → 父图的键）。
	Out      map[string]string `yaml:"out"`
	Requires []KeySpec         `yaml:"requires"`
	Provides []KeySpec         `yaml:"provides"`
	Timeout  time.Duration     `yaml:"timeout"`
	Retry    *RetrySpec        `yaml:"retry"`
}

// SeedPlanEntry 是装图返回给宿主的 Seed 计划项。
type SeedPlanEntry struct {
	Name string
	Type string
	Skip bool
	From SeedFrom
}

// SeedPlan 保存根图的输入计划和文档声明的出口。每次执行前用 Inputs 准备值，
// 执行成功收尾后可按 Outputs 返回的端口读取结果。
type SeedPlan struct {
	Entries []SeedPlanEntry
	reg     *flow.Registry
	outputs []flow.Port
}

// Outputs 按文档顺序返回获准的根图出口副本。只列出 outputs 请求的端口，
// 宿主另行声明的出口由宿主自行管理。用每个端口的 Read 读取本次执行的结果。
func (p *SeedPlan) Outputs() []flow.Port {
	if p == nil {
		return nil
	}
	return slices.Clone(p.outputs)
}

// Inputs 把计划解析成一次运行的输入。resolve 负责 literal 以外的取值。
//
// 取值前按键名预检整份计划，重复声明时返回两处条目的位置。
// 每条条目按登记表解析键名与类型记号（`reg.ResolveKey`），值再按目标类型做形状对齐
// ——与 [flow.SeedByName] 使用同一条判据。
func (p *SeedPlan) Inputs(resolve func(SeedFrom) (any, error)) (flow.Inputs, error) {
	var in flow.Inputs
	if p == nil {
		return in, nil
	}
	firstByName := make(map[string]int, len(p.Entries))
	for i, e := range p.Entries {
		if first, duplicate := firstByName[e.Name]; duplicate {
			return in, fmt.Errorf("pulse/yaml: seeds[%d]: duplicate key %q (first declared at seeds[%d])", i, e.Name, first)
		}
		firstByName[e.Name] = i
	}
	for _, e := range p.Entries {
		if e.Skip {
			if err := flow.SkipSeedByName(&in, p.reg, e.Name, e.Type); err != nil {
				return in, err
			}
			continue
		}
		var v any
		switch e.From.Kind {
		case "literal", "":
			v = e.From.Value
		default:
			if resolve == nil {
				return in, fmt.Errorf("pulse/yaml: seed kind %q needs resolve func", e.From.Kind)
			}
			got, err := resolve(e.From)
			if err != nil {
				return in, err
			}
			v = got
		}
		if err := flow.SeedByName(&in, p.reg, e.Name, e.Type, v); err != nil {
			return in, err
		}
	}
	return in, nil
}

// LoadOptions 装图选项。GraphID 必填（图身份，空串 Load 报错）——
// 观测记录靠它区分「运行的是哪张图」。
type LoadOptions struct {
	// GraphID 是**根图**的身份（必填，空串 Load 报错）——观测记录靠它区分「运行的是
	// 哪张图」。**一次运行**的身份由引擎给（`Execution.ID()`），同一张图跑两次靠它分开。
	GraphID string
	// Graph 配置根图。子图通过继承获得观察者、并发额度和图级切面，
	// 避免在每一层重复应用同一组切面。并发额度建议只用 MaxRunning 配置。
	Graph []flow.Option
	// MaxRunning 限制整棵声明树同时运行的业务节点数。挂载节点自身不占额度。
	// 正值覆盖 Graph 中的 flow.WithMaxRunning，零值和负值沿用 Graph 的设置。
	// 两处都省略时并发不限。
	MaxRunning int
	// ObserverFor 可选地为不同子图挂载点选择不同观察者或记录出口。
	// 默认继承父图观察者即可：引擎的每条回调已带 Site.Path，同一个观察者
	// 能服务多层，无需为记录层级逐层另建出口或填写 ObserveConfig.Path。
	// path 是这一处的挂载路径（一层为节点 id，更深为 "outer/inner"）。
	//
	// **调用时机**：子图在 `Load` 装到那一层时各调一次（每处挂载一次——同一张 spec
	// 挂两处就是两个出口实例，path 各是各自的挂载路径）。只装不跑的校验树**不调**它：
	// 宿主收到的回调次数不会因为「多校验一遍」而变。
	//
	// 返回 nil = 这一层按继承走（子图会继承父图的观察者）。
	ObserverFor func(path string) flow.Observer
	// AllowedOutputs 指定文档可请求的普通出口。默认拒绝所有请求，按键名和真实 Go
	// 类型核对。授权本身不声明端口。Analyze 只检查文档与接线，忽略此字段。
	AllowedOutputs []flow.Port
}

// newRootGraph 为校验根与真实根应用同一份选项。未引用模板只取校验根的 Defaults。
//
// 额度必须一起给：核心的流式检查展开整棵挂载树，沿 In/Out/透传追踪 channel
// 别名和实际读取者，按共享额度池身份计数（Sub 不占额），并检查已知发送/关闭、
// 子图完成与 Wait 后 Out 桥回形成的生命周期等待环。校验树与真图必须使用同一套
// 静态选项推导，否则继承池和有效容量的判断会漂。
//
// YAML 目前没有 Produce/Consume/Tee 声明语法，普通工厂只提供 Run；静态装配不能
// 推断工厂回调或切面中隐藏的 channel 等待和手写关闭时机。此处不声称能校验那些
// 行为；它保留校验树与真图的静态配置一致性（TestCheckGraphCarriesCapacity）。
func newRootGraph(id, description string, opts LoadOptions) (*flow.Graph, error) {
	o := append([]flow.Option(nil), opts.Graph...)
	if opts.MaxRunning > 0 {
		o = append(o, flow.WithMaxRunning(opts.MaxRunning))
	}
	return pulse.New(id, description, o...)
}

// newTemplateGraph 只借用根的默认声明；模板不携带宿主节点、端口或共享子图。
func newTemplateGraph(id string, root *flow.Graph) (*flow.Graph, error) {
	return pulse.New(id, "", root.Defaults())
}

// Load 把 YAML 文档装成 Graph + SeedPlan。
func Load(data []byte, reg *flow.Registry, opts LoadOptions) (*flow.Graph, *SeedPlan, error) {
	if reg == nil {
		return nil, nil, fmt.Errorf("pulse/yaml: nil registry")
	}
	doc, err := decodeDocument(data, opts)
	if err != nil {
		return nil, nil, err
	}
	return loadDocument(doc, reg, opts, newRootGraph, nil)
}

// configInteger 只校验配置整数，不改变公开 Document / RetrySpec 的 int 字段。
// yaml.v3 直接解码 int 会截断浮点；必须先看原标量的标签，再按本机 int 范围对账。
// null 仍沿用 yaml.v3 的未设置语义，不调用这个方法。
type configInteger struct{}

func (*configInteger) UnmarshalYAML(n *goyaml.Node) error {
	if n.Kind != goyaml.ScalarNode || n.Tag != "!!int" {
		return fmt.Errorf("line %d: %q must be a YAML integer in the Go int range", n.Line, n.Value)
	}
	var value int
	if err := n.Decode(&value); err != nil {
		return fmt.Errorf("line %d: invalid or out-of-range YAML integer %q: %w", n.Line, n.Value, err)
	}
	return nil
}

// yaml.v3 解码到结构体切片时会丢掉 null。预检用指针保留原下标，
// 只检查声明列表，seeds.from.value 中的同名字段仍是任意业务数据。
type preflightGraph struct {
	Seeds []*struct{} `yaml:"seeds"`
	Nodes []*struct {
		Requires []*struct{} `yaml:"requires"`
		Provides []*struct{} `yaml:"provides"`
		Retry    *struct {
			Attempts configInteger `yaml:"attempts"`
		} `yaml:"retry"`
	} `yaml:"nodes"`
}

func (g preflightGraph) checkDeclarations(prefix string) error {
	if i := slices.Index(g.Seeds, nil); i >= 0 {
		return fmt.Errorf("pulse/yaml: decode: %sseeds[%d]: expected a seed specification, got null", prefix, i)
	}
	for i, node := range g.Nodes {
		if node == nil {
			return fmt.Errorf("pulse/yaml: decode: %snodes[%d]: expected a node specification, got null", prefix, i)
		}
		if j := slices.Index(node.Requires, nil); j >= 0 {
			return fmt.Errorf("pulse/yaml: decode: %snodes[%d].requires[%d]: expected a key specification, got null", prefix, i, j)
		}
		if j := slices.Index(node.Provides, nil); j >= 0 {
			return fmt.Errorf("pulse/yaml: decode: %snodes[%d].provides[%d]: expected a key specification, got null", prefix, i, j)
		}
	}
	return nil
}

// decodeDocument 是 Load / Analyze 共用的解码与文档级检查，顺序与 Load 一致。
func decodeDocument(data []byte, opts LoadOptions) (Document, error) {
	// 先检查整数标量和结构列表的空项，别名与 merge 由同一个 YAML 解码器处理。
	var preflight struct {
		Version configInteger             `yaml:"version"`
		Graphs  map[string]preflightGraph `yaml:"graphs"`
		Root    preflightGraph            `yaml:",inline"`
		Outputs []*struct{}               `yaml:"outputs"`
	}
	decoder := goyaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&preflight); err != nil && err != io.EOF {
		return Document{}, fmt.Errorf("pulse/yaml: decode: %w", err)
	}
	if i := slices.Index(preflight.Outputs, nil); i >= 0 {
		return Document{}, fmt.Errorf("pulse/yaml: outputs[%d]: expected a key specification, got null", i)
	}
	if err := preflight.Root.checkDeclarations(""); err != nil {
		return Document{}, err
	}
	for _, name := range sortedMapKeys(preflight.Graphs) {
		if err := preflight.Graphs[name].checkDeclarations("graphs." + name + "."); err != nil {
			return Document{}, err
		}
	}

	var doc Document
	decoder = goyaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&doc); err != nil && err != io.EOF {
		return Document{}, fmt.Errorf("pulse/yaml: decode: %w", err)
	}
	var extra goyaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return Document{}, fmt.Errorf("pulse/yaml: decode: %w", err)
		}
		return Document{}, fmt.Errorf("pulse/yaml: decode: multiple documents are not supported")
	}
	if doc.Version != 0 && doc.Version != 1 {
		return Document{}, fmt.Errorf("pulse/yaml: unsupported version %d (want 0 or 1)", doc.Version)
	}
	if len(doc.Nodes) == 0 {
		return Document{}, fmt.Errorf("pulse/yaml: document has no nodes")
	}
	if opts.GraphID == "" {
		return Document{}, fmt.Errorf("pulse/yaml: graph id is required (LoadOptions.GraphID, observe instance identity)")
	}
	_ = doc.Observer // 明确忽略；宿主用 LoadOptions.Graph / ObserverFor 挂 Observer

	// 子图先做静态校验：引用、环、seed 取值方式三类都是「装不出图」或
	// 「跑到一半才炸」的病，而都能在这一刻判定（C4 / C5）。
	if err := checkGraphRefs(doc.Graphs); err != nil {
		return Document{}, err
	}
	if err := checkSubSeeds(doc.Graphs); err != nil {
		return Document{}, err
	}
	return doc, nil
}

// resolveOutputs 用注册表核对真实类型，按同名同类型的端口匹配宿主授权。
func resolveOutputs(specs []KeySpec, reg *flow.Registry, allowed []flow.Port) ([]flow.Port, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	permitted := make(map[flow.Port]bool, len(allowed))
	for _, port := range allowed {
		permitted[port] = true
	}
	ports := make([]flow.Port, 0, len(specs))
	for i, spec := range specs {
		ref, err := reg.ResolveKey(spec.Name, spec.Type)
		if err != nil {
			return nil, fmt.Errorf("pulse/yaml: outputs[%d]: %w", i, err)
		}
		port := flow.PortRef(ref)
		unused, ok := permitted[port]
		if !ok {
			return nil, fmt.Errorf("pulse/yaml: outputs[%d]: %q is not allowed by the host (%w)", i, spec.Name, fault.ErrUndeclared)
		}
		if !unused {
			return nil, fmt.Errorf("pulse/yaml: outputs[%d]: duplicate key %q", i, spec.Name)
		}
		if port.IsStream() {
			return nil, fmt.Errorf("pulse/yaml: outputs[%d]: %q is a stream, expected an ordinary output", i, spec.Name)
		}
		permitted[port] = false
		ports = append(ports, port)
	}
	return ports, nil
}

// loadDocument 共用装配器，不把已解码的声明再编码成 YAML。
// newRoot 只区分真实定义与 Analyze 的占位定义，后续接线和结构检查仍共用。
// inspect 可选地检查已装完的校验树（包括未引用模板）；Analyze 用它核对宿主绑定的标签。
func loadDocument(doc Document, reg *flow.Registry, opts LoadOptions, newRoot func(string, string, LoadOptions) (*flow.Graph, error), inspect func(*flow.Topology, GraphSpec, []KeySpec) error) (*flow.Graph, *SeedPlan, error) {
	outputs, err := resolveOutputs(doc.Outputs, reg, opts.AllowedOutputs)
	if err != nil {
		return nil, nil, err
	}
	referenced := referencedGraphs(doc)

	// 装图分两遍，判据只写一份：先装一棵**只装不跑的校验树**（子图一律静态挂、不建出口），
	// 等它整棵过完，再用同一段装配代码装真图。
	//
	// 两条边界的来历，写在这里免得再推一遍：
	//
	//   - **`Load` 不再碰任何 ctx**：一次运行在谁的取消域里跑是 `Run` / `NewExecution`
	//     那时候的事（`LoadOptions.Context` 因此删掉了——留着它只会是个静默失效的旋钮）。
	//     图是**定义**，定义没有生命周期；
	//   - **失败时不留下任何东西**：`Load` 失败只返回 `(nil, nil, err)`，调用方连把手都
	//     没有，所以「所有可能失败的校验」必须排在「把图交出去」之前。今天整棵装配都不碰
	//     外部资源（图是纯内存定义），所以这条是自动成立的——写下来是为了别在将来往
	//     `Load` 里塞一个需要回收的东西。
	//
	// 校验树里**每个引用点各是一张实例**：同一张 spec 挂两处，两边的 `in:` 可以不一样，
	// 而「子图里这条键有没有来源」正是按引用点成立的——有一处没喂，那张图跑到就一定会挂。
	// 按并集校验会把这种图放过去（#298 的口径）。每张实例的子图端口也按**那一处**的
	// `in:` / `out:` / `seeds:` 声明（见 assembler.declarePorts），所以两处看到的接口面
	// 本来就是两份，报错点的是各自那条挂载路径（`step1/inner`）。
	a := &assembler{doc: doc, reg: reg, opts: opts, check: true}
	checkRoot, err := newRoot(opts.GraphID, "", opts)
	if err != nil {
		return nil, nil, err
	}
	// 先完成整树装配与端口声明，再用根视图核对各挂载点。接线形状仍由
	// subBinds / Sub / Add 当场报；静态事实不能在子图未接入完整祖先链时判断。
	// 根层自己的来源 / 环 / 流式问题仍留给宿主补装后的 Topology / Validate / Start。
	if err := a.addNodes(checkRoot, doc.Nodes, mount{id: opts.GraphID}); err != nil {
		return nil, nil, err
	}
	// 根 seed 的来源声明也先对账：与节点产出冲突时，不能先调用真图的 ObserverFor。
	// 校验图和真图共用解析好的端口。业务值由宿主在每次运行前用 SeedPlan.Inputs 准备。
	inputs, err := resolveSeedPorts(doc.Seeds, reg)
	if err != nil {
		return nil, nil, fmt.Errorf("pulse/yaml: seeds: %w", err)
	}
	if err := declareRootPorts(checkRoot, inputs, outputs); err != nil {
		return nil, nil, err
	}
	checkTop := checkRoot.Topology()
	if err := a.checkSubgraphs(checkTop, doc.Nodes); err != nil {
		return nil, nil, err
	}
	if inspect != nil {
		if err := inspect(checkTop, GraphSpec{Seeds: doc.Seeds, Nodes: doc.Nodes}, doc.Outputs); err != nil {
			return nil, nil, err
		}
	}
	// 谁也引用不到的 spec：它**没有挂载点**，因此**没有接口面**——里面那些「没人提供」的键
	// 究竟是「等将来挂上去时由那一处的 `in:` 喂」还是「名字写错了」，装配期判不了。按闭合图
	// 去校验会把前者一律报成后者（正常的模板库只要有一张暂时没接上，整份文档就 `Load` 不过）。
	//
	// 所以这里只留**真判得了**的那几条：工厂名 / 重复 id / 来源冲突 / 依赖成环 / 流式那批
	// 照旧，**来源那条不作数**——它的接口面按「读到的都当入口」补上（declareSpecInputs，
	// 补在一张只装不跑的校验图上）。等它被引用时，接口面由**那一处**的 `in:` / `out:` 定，
	// 来源判据在那时按引用点生效（见 addSubNode 与 #298 的口径）。
	//
	// 只借用已经应用的默认声明，不重放可能 Add / Sub 的根 Option：宿主结构不属于模板，
	// 但额度与图级切面仍参与流检查。Analyze 的校验根已归一为 any，仍不证明真实流约束。
	for _, name := range sortedMapKeys(doc.Graphs) {
		if referenced[name] {
			continue
		}
		spec := doc.Graphs[name]
		g, err := newTemplateGraph(name, checkRoot)
		if err != nil {
			return nil, nil, err
		}
		if err := a.addNodes(g, spec.Nodes, mount{id: name, where: name}); err != nil {
			return nil, nil, err
		}
		seeded, err := seedBinds(reg, name, spec.Seeds)
		if err != nil {
			return nil, nil, fmt.Errorf("pulse/yaml: %w", err)
		}
		// seed 已明确是外部来源，即使没有挂载点，也不能与节点产出同一条键。
		// 声明进校验图，让核心判来源冲突；未知来源仍由 declareSpecInputs 补成可能的入口。
		seedPorts, err := resolveSeedPorts(spec.Seeds, reg)
		if err != nil {
			return nil, nil, fmt.Errorf("pulse/yaml: graph %q seeds: %w", name, err)
		}
		if err := g.DeclareInput(seedPorts...); err != nil {
			return nil, nil, fmt.Errorf("pulse/yaml: graph %q seeds: %w", name, err)
		}
		ports, unknown, err := a.declareSpecInputs(g, name)
		if err != nil {
			return nil, nil, err
		}
		top, err := templateTopology(g, seeded, ports, unknown)
		if err != nil {
			return nil, nil, fmt.Errorf("pulse/yaml: graph %q: %w", name, err)
		}
		if err := a.checkSubgraphs(top, spec.Nodes); err != nil {
			return nil, nil, err
		}
		// 复用同一次只读检查的 Problems；装图不需要 Validate 的整树封口副作用。
		if len(top.Problems) != 0 {
			return nil, nil, fmt.Errorf("pulse/yaml: graph %q: %w", name, top.Problems[0])
		}
		if inspect != nil {
			if err := inspect(top, spec, nil); err != nil {
				return nil, nil, fmt.Errorf("pulse/yaml: graph %q: %w", name, err)
			}
		}
	}

	// 计划保留原始声明顺序和类型记号，Inputs 在取值前按原下标诊断重复声明。
	plan := &SeedPlan{reg: reg, outputs: outputs}
	for _, s := range doc.Seeds {
		plan.Entries = append(plan.Entries, SeedPlanEntry{
			Name: s.Key.Name,
			Type: s.Key.Type,
			Skip: s.Skip,
			From: s.From,
		})
	}

	// 所有**可能失败**的校验都过了，才把真图装出来交出去。
	//
	// 真图用的是**同一段**装配代码（`a.check` 关掉即可）：装的形状、接线检查、
	// 端口声明与校验树逐字一致。两遍真正的差别只有一处：
	//
	//   - **出口**：只有真图按层建 `ObserverFor`（见 buildChild），校验树一个记录都不产生。
	//
	// ctx 两边都不碰：图是定义，一次运行在谁的取消域里跑是 `Run` / `NewExecution` 的事。
	//
	// 静态判据只读校验树的完整 Topology；真图保持开放，宿主仍可 DeclareOutput 或继续装配。
	a.check = false
	g, err := newRoot(opts.GraphID, doc.Description, opts)
	if err != nil {
		return nil, nil, err
	}
	if err := a.addNodes(g, doc.Nodes, mount{id: opts.GraphID}); err != nil {
		return nil, nil, err
	}
	// 顶层 `seeds:` 那几条键是**根图的入口**：值由宿主在运行前给（`SeedPlan.Inputs`），
	// 而「声明归端口、值归运行输入」之后不声明就成了「没人提供、也不是入口」。
	// 声明之后：`Validate()` 分得清「宿主忘了喂」与「没人会写它」，
	// `NewExecution` 也能在启动前把「这一次没喂」当场报出来。
	if err := declareRootPorts(g, inputs, outputs); err != nil {
		return nil, nil, err
	}
	return g, plan, nil
}

func declareRootPorts(g *flow.Graph, inputs, outputs []flow.Port) error {
	if err := g.DeclareInput(inputs...); err != nil {
		return fmt.Errorf("pulse/yaml: seeds: %w", err)
	}
	if err := g.DeclareOutput(outputs...); err != nil {
		return fmt.Errorf("pulse/yaml: outputs: %w", err)
	}
	return nil
}

// resolveSeedPorts 按调用方给出的顺序解析本层入口，根图和子图使用同一套注册表判据。
func resolveSeedPorts(seeds []SeedSpec, reg *flow.Registry) ([]flow.Port, error) {
	ports := make([]flow.Port, 0, len(seeds))
	for _, s := range seeds {
		ref, err := reg.ResolveKey(s.Key.Name, s.Key.Type)
		if err != nil {
			return nil, err
		}
		ports = append(ports, flow.PortRef(ref))
	}
	return ports, nil
}

// at 给一条装图期报错标出「这是哪张 spec 里的」：根层为空串（不写），子图写
// `graph "name": `。
func at(where string) string {
	if where == "" {
		return ""
	}
	return fmt.Sprintf("graph %q: ", where)
}

// nodeAspects 是节点切面：先列的更靠外 → Timeout 在外、Retry 在内。
// 子图节点同样适用——那里的 `timeout: 30s` 意思是「整张子图限时」。
func nodeAspects(n NodeSpec) []flow.Aspect {
	var aspects []flow.Aspect
	if n.Timeout > 0 {
		aspects = append(aspects, flow.Timeout(n.Timeout))
	}
	if n.Retry != nil {
		aspects = append(aspects, flow.Retry(n.Retry.Attempts, n.Retry.Delay))
	}
	return aspects
}

// LoadFile 读路径再 Load。
func LoadFile(path string, reg *flow.Registry, opts LoadOptions) (*flow.Graph, *SeedPlan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	return Load(data, reg, opts)
}

func toNameTypes(specs []KeySpec) []flow.NameType {
	out := make([]flow.NameType, len(specs))
	for i, s := range specs {
		out[i] = flow.NameType{Name: s.Name, Type: s.Type}
	}
	return out
}
