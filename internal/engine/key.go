package engine

import (
	"fmt"
	"reflect"
	"sync"

	"github.com/Luo-root/pulse/fault"
)

// Key 是类型化的数据槽标识。name 用于调试与 YAML 对账；类型用于编译期
// 安全，以及装配期的同名跨型拒绝——同名 Key 必须以同一个 T 注册
// （keyRegistry.register / RegisterKey），不做「同名换类型」
// 的静默覆盖。
type Key[T any] struct {
	name string
}

// NewKey 创建槽位键。同名必须始终对应同一 T，否则后续 Register
// 到 Graph 时会被拒绝。
func NewKey[T any](name string) Key[T] {
	return Key[T]{name: name}
}

// Name 返回键名。
func (k Key[T]) Name() string { return k.name }

func (k Key[T]) asRef() keyRef {
	return keyRef{name: k.name, typ: reflect.TypeOf((*T)(nil)).Elem()}
}

// KeyRef 是类型化键在节点依赖和动态装配中的引用。通过 [Requires]、
// [Provides] 或 [Registry.ResolveKey] 获取，零值不能用来声明端口。
type KeyRef = keyRef

// keyRef 是去掉泛型后的键指纹，供 Graph / Slot 内部使用。
type keyRef struct {
	name string
	typ  reflect.Type
}

// valid 判键指纹是否完整。泛型零值 Key[T] 仍带着 T 的类型，不能只看 typ。
func (k keyRef) valid() bool { return k.name != "" && k.typ != nil }

// String 返回键名和类型标签。没有类型信息时只返回键名。
func (k keyRef) String() string {
	if k.typ == nil {
		return k.name
	}
	return k.name + ":" + keyTypeTag(k.typ, false)
}

// keyRegistry 检测同名不同类型。
type keyRegistry struct {
	mu   sync.Mutex
	seen map[string]reflect.Type
}

func (r *keyRegistry) register(k keyRef) error {
	if err := r.check(k); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = make(map[string]reflect.Type)
	}
	r.seen[k.name] = k.typ
	return nil
}

// check 是 register 的**只读预演**：判据与错误文案同源，但不改表。
// 供「先全量校验、再提交」的两段式装配（Graph.Add / seedRef）用——
// 半途失败不能让图留下改了一半的登记表。
func (r *keyRegistry) check(k keyRef) error {
	if !k.valid() {
		return fmt.Errorf("pulse: %s: zero key: build it with NewKey[T] and pass it whole", k)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.seen[k.name]; ok && old != k.typ {
		return fmt.Errorf("pulse: key %q already registered as %s, cannot reuse as %s", k.name, old, k.typ)
	}
	return nil
}

// typeOf 返回这个键名在本图里登记过的类型；没登记过返回 false。
// 供图即节点（sub.go）比对「父侧绑定的类型」与「子图声明的类型」用——两条槽
// 属于两张图，各自登记，所以这里必须是显式的一问一答，不能靠注册表拒绝。
func (r *keyRegistry) typeOf(name string) (reflect.Type, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.seen[name]
	return t, ok
}

type requiredInlet struct {
	ref    keyRef
	nodeID string
}

// requiredInputsLocked 按读取节点的声明顺序访问必须供给的进口。调用方持 g.mu。
// 开放图读当前声明，封口后按需索引每个被读取的进口及其第一个读取节点。
func (g *Graph) requiredInputsLocked(yield func(keyRef, string) bool) {
	if len(g.inPorts) == 0 {
		return
	}
	if !g.sealed {
		g.scanRequiredInputsLocked(yield)
		return
	}
	if g.requiredInlets == nil {
		inlets := []requiredInlet{}
		seen := make(map[string]struct{})
		g.scanRequiredInputsLocked(func(ref keyRef, id string) bool {
			if _, exists := seen[ref.name]; !exists {
				seen[ref.name] = struct{}{}
				inlets = append(inlets, requiredInlet{ref: ref, nodeID: id})
			}
			return true
		})
		g.requiredInlets = inlets
	}
	for _, inlet := range g.requiredInlets {
		if !yield(inlet.ref, inlet.nodeID) {
			return
		}
	}
}

// scanRequiredInputsLocked 只访问有读者的声明进口。未声明且没有来源的键由静态校验报告。
func (g *Graph) scanRequiredInputsLocked(yield func(keyRef, string) bool) {
	for _, n := range g.nodes {
		for _, ref := range n.requires {
			if _, declared := g.inPorts[ref.name]; declared && !g.producer[ref.name].present() {
				if !yield(ref, n.id) {
					return
				}
			}
		}
	}
}

// Port 是一条**端口声明**：这张图对外接受 / 产出的那条 Key。方向由声明它的方法决定
// （`DeclareInput` 是入口、`DeclareOutput` 是出口），所以端口本身不记方向——同一条键
// 可以既是入口又是出口（透传）。
//
// 用 `NewPort` 从已有的 `Key[T]` 造：名字与类型都从那条 Key 拿，**只写一遍**。写字符串
// 名字的那种形状（`DeclareInput("topic")`）要到装图期才能对出类型，写歪了只能等到那时。
//
// 端口描述静态接线。宿主通过 [Seed] 将本次执行的入口值写入 [Inputs]。
type Port struct {
	ref keyRef
}

// NewPort 从一条 `Key[T]` 造端口声明。以下示例将本包导入为 flow。
//
//	g.DeclareInput(pulse.NewPort(topic), pulse.NewPort(user))
//	g.DeclareOutput(pulse.NewPort(summary))
func NewPort[T any](k Key[T]) Port { return Port{ref: k.asRef()} }

// PortRef 是 `NewPort` 的**动态版**：从已解析的 key 记号造端口声明。
//
// 给声明式装配（`pulse/yaml`）用——那边子图的端口面是 `in` / `out` 两张映射表，
// 两端是 `{name, type}` 记号，编译期拿不到 `T`。与 `InRef` / `OutRef` 同一命名口径
// （`Ref` 后缀 = 收已解析的记号），手写装配仍然优先用 `NewPort`。
func PortRef(ref KeyRef) Port { return Port{ref: ref} }

// Name 是这条端口声明的键名（与 `Key.Name()` 同一个名字）。
func (p Port) Name() string { return p.ref.name }

// IsStream 报告端口的声明类型是否为受管流或原生 channel。
func (p Port) IsStream() bool { return isLiveStreamType(p.ref.typ) }

// String 是给人看的写法（与 `Key` 的 `String()` 同形）。
func (p Port) String() string { return p.ref.String() }

// declared 说端口的键名与类型是否完整；Port{} 与 NewPort(Key[T]{}) 都不是有效声明。
func (p Port) declared() bool { return p.ref.valid() }

// DeclareInput 声明「这张图接受外部喂这几条 Key」（入口）。
//
// 声明过之后，那几个 `Requires` **不再**算「无来源」：`Validate` 因此分得清「你忘了接线」
// 与「这本来就是外部输入」——前者是装配错，后者是这张图的接口。静态拓扑里它们的来源是
// `flow.SourceInput`——定义层「外部来源」只有这一种写法：`Seed` 是运行期的动作，
// 值活在一次运行的 `Inputs` 里，不进定义的结构。
//
// 再声明一次同一条键是幂等的（同名同类型）；同名不同类型报错。**改不了定义的时机有两个**：
// 定义封口之后（`Validate` 通过过一次）与图跑起来之后（`Start` 成功）——两者都被拒，
// 共用 `ErrGraphStarted`，报文里分得出是哪一种（封口那句写着 sealed）。
//
// **一个键恰好一个来源**：这条键在图内已经有节点 `Provides` 时，声明成进口会被拒
// （`ErrDuplicateSource`）——那样的声明只会得到一个**用不了的入口**：喂值会撞「图内已有
// 来源」，不喂又等于白声明。反过来也拒：先声明进口，再 `Add` 一个产出它的节点，同样报
// （见 `Add`）。想要「子图自己有一个默认值」就在子图里放一个产出它的节点（那是产出，不是
// 外部来源）；想要「这一处挂载换个值」用挂载点的 `Fix` / `FixSkip`。
func (g *Graph) DeclareInput(ports ...Port) error { return g.declarePorts(ports, true) }

// DeclareOutput 声明「这张图对外产出这几条 Key」（出口）。
//
// 与 `DeclareInput` 对称：组合这张图时 `Out(子, 父)` 只能绑**声明过的出口**——绑到子图
// 内部的中间 Key（某个节点 `Provides` 但没声明成出口的）是静态错。想让父图用中间 Key 就
// 显式把它声明成出口，意图明确；不声明等于「这是我的实现细节，不承诺」。
func (g *Graph) DeclareOutput(ports ...Port) error { return g.declarePorts(ports, false) }

// hasOutputPortLocked 检查给定键是否与已声明出口同名同类型。调用方须持有 g.mu。
func (g *Graph) hasOutputPortLocked(ref keyRef) bool {
	declared, ok := g.outPorts[ref.name]
	return ref.valid() && ok && declared == ref
}

// declarePorts 是两段式：先全量校验（只读），全部通过才提交——半途失败不能在图里留下
// 改了一半的端口表（与 `addAll` 同一条纪律：失败那次不留痕迹）。
//
// 「全量」也包括**同一批内部**：`DeclareInput(NewPort(NewKey[string]("x")),
// NewPort(NewKey[int]("x")))` 的第一条会在提交段真的写进登记表，只查**旧**表的话第二条
// 要到提交时才炸——那时第一条已经进表了，「全部成功或全部失败」的保证就落空了（实测：失败之后再单独
// 声明一次 `int x`，报的还是「already registered as string」）。所以校验段带一张
// **本批次**的 name → 声明 表。
func (g *Graph) declarePorts(ports []Port, input bool) error {
	if len(ports) == 0 {
		return nil
	}
	what := "DeclareOutput"
	if input {
		what = "DeclareInput"
	}

	// 改定义：与 `Validate` / `Start` 的「判 + 封」共用装配锁，见 assemblyMu。
	assemblyMu.Lock()
	defer assemblyMu.Unlock()

	g.mu.Lock()
	defer g.mu.Unlock()
	// 「已经开始过」不再单独判：某次运行 `Start()` 成功会顺带把整棵树封口，
	// 所以它一定落在 `sealed` 里；`errSealed` 的报文两个触发点都点了名。
	if g.sealed {
		return errSealed(what)
	}

	table := &g.outPorts
	other := &g.inPorts
	order := &g.outPortOrder
	if input {
		table, other = &g.inPorts, &g.outPorts
		order = &g.inPortOrder
	}

	// 校验段：只读。零值端口、键登记表冲突、**本批次内同名跨型**、与既有声明冲突，都在这段报完。
	batch := make(map[string]keyRef, len(ports))
	for _, p := range ports {
		if !p.declared() {
			return fmt.Errorf("pulse: %s: zero Port{}: build ports with NewPort(k)", what)
		}
		if err := g.keys.check(p.ref); err != nil {
			return err
		}
		if old, ok := batch[p.ref.name]; ok && old.typ != p.ref.typ {
			return fmt.Errorf("pulse: %s: key %q is declared twice in this call, as %s and as %s: "+
				"one key has exactly one type", what, p.ref.name, typeName(old.typ), typeName(p.ref.typ))
		}
		if old, ok := (*table)[p.ref.name]; ok && old.typ != p.ref.typ {
			return errPortType(what, p.ref, old)
		}
		if old, ok := (*other)[p.ref.name]; ok && old.typ != p.ref.typ {
			return errPortType(what, p.ref, old)
		}
		// 一个键恰好一个来源，而**节点产出**也是来源：这条键在图内已经有人产出时，声明成
		// 进口只会得到一个用不了的入口（喂值撞「图内已有来源」，不喂又等于白声明），所以
		// 装配期就拒。判据的另一面（先声明、后产出）在 `addAllLocked`，两条同一句话、
		// 都撞 `ErrDuplicateSource`。**出口**不受这条限制：同一个节点产出这条键正是出口
		// 想要的形状。
		if input {
			if prev, ok := g.producer[p.ref.name]; ok && prev.present() {
				return fmt.Errorf("pulse: %s: key %q is provided inside this graph by %s, so it "+
					"cannot also be declared as an input: a value fed from outside would be "+
					"silently ignored (%w)", what, p.ref.name, prev, fault.ErrDuplicateSource)
			}
		}
		batch[p.ref.name] = p.ref
	}

	// 提交段。
	if *table == nil {
		*table = make(map[string]keyRef, len(ports))
	}
	for _, p := range ports {
		if err := g.keys.register(p.ref); err != nil {
			return err
		}
		if _, exists := (*table)[p.ref.name]; !exists {
			*order = append(*order, p.ref)
		}
		(*table)[p.ref.name] = p.ref
	}
	return nil
}

// errPortType 说清「同一条键被声明成两个类型」：这类错直接决定接线对不上，所以要在声明处
// 就报，别留到绑定时才说「类型不符」。
func errPortType(what string, got, old keyRef) error {
	return fmt.Errorf("pulse: %s: key %q is already declared as %s, cannot declare it as %s",
		what, got.name, typeName(old.typ), typeName(got.typ))
}

// typeName 是报错里用的类型短名。
func typeName(t reflect.Type) string {
	if t == nil {
		return "unknown"
	}
	return t.String()
}

// errSealed 说清「定义已封口」这条：它是 `ErrGraphStarted` 的**第二个触发点**——
// 不是「这一次运行已经启动」（那是 `Start` 的判据），而是「这张**定义**不再变化」。
// 两者共用同一个哨兵（冻结面里七条哨兵不新增、不改名），语义分开写在各自的 godoc 与
// 迁移说明里。
//
// 句子里两个触发点都点出来：`Validate()` 通过过一次，或这张图已经启动过（`Start` 成功
// 会顺带封整棵树，见 Validate / Start）。单独看报文的人要能知道自己是踩了哪一个。
func errSealed(what string) error {
	return fmt.Errorf("pulse: %s: the graph definition is sealed: Validate() already passed "+
		"(or the graph has started, which seals the tree too), so the definition no longer "+
		"changes (declare and add before the first successful Validate, or build a new graph) (%w)",
		what, fault.ErrGraphStarted)
}

// RunFunc 是节点到达后的执行体，同时也是 YAML 具名工厂的形态：
// 工厂只给 Run，「读哪些 Key、写哪些 Key」的拓扑归属装配期
// （YAML / Registry）持有。
type RunFunc func(*RunCtx) error

// Registry 是装配期对象：具名 Run 工厂 + Key 登记表（供 YAML 的 name/type 对账）。
// 必须用 NewRegistry 建实例，禁止包级全局表（测试隔离）。
type Registry struct {
	mu        sync.Mutex
	factories map[string]RunFunc
	keys      map[string]keyRef
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry {
	return &Registry{
		factories: make(map[string]RunFunc),
		keys:      make(map[string]keyRef),
	}
}

// Register 登记具名 Run 工厂。同名重复返回错误。
func (r *Registry) Register(name string, f RunFunc) error {
	if r == nil {
		return fmt.Errorf("pulse: nil registry")
	}
	if name == "" {
		return fmt.Errorf("pulse: empty factory name")
	}
	if f == nil {
		return fmt.Errorf("pulse: nil factory %q", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.factories[name]; dup {
		return fmt.Errorf("pulse: factory %q already registered", name)
	}
	r.factories[name] = f
	return nil
}

// MustRegister 同 Register，冲突时 panic。
func (r *Registry) MustRegister(name string, f RunFunc) {
	if err := r.Register(name, f); err != nil {
		panic(err)
	}
}

// Lookup 返回具名工厂。
func (r *Registry) Lookup(name string) (RunFunc, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f, ok := r.factories[name]
	return f, ok
}

// RegisterKey 登记 Key[T]，YAML 的 type 可通过 [Registry.TypeTagOf] 查询。
// 同名必须以同一 T 再登记，否则错误。
func RegisterKey[T any](r *Registry, k Key[T]) error {
	if r == nil {
		return fmt.Errorf("pulse: nil registry")
	}
	if k.name == "" {
		return fmt.Errorf("pulse: empty key name")
	}
	ref := k.asRef()
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.keys[k.name]; ok {
		if old.typ != ref.typ {
			return fmt.Errorf("pulse: key %q already registered as %s, cannot reuse as %s", k.name, old.typ, ref.typ)
		}
		return nil
	}
	r.keys[k.name] = ref
	return nil
}

// MustRegisterKey 同 RegisterKey，冲突时 panic。
func MustRegisterKey[T any](r *Registry, k Key[T]) {
	if err := RegisterKey(r, k); err != nil {
		panic(err)
	}
}

// ResolveKey 按 YAML 的 name + type 查表；未登记或类型不符返回错误。
func (r *Registry) ResolveKey(name, typeTag string) (KeyRef, error) {
	var zero keyRef
	if r == nil {
		return zero, fmt.Errorf("pulse: nil registry")
	}
	if name == "" {
		return zero, fmt.Errorf("pulse: empty key name in document")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ref, ok := r.keys[name]
	if !ok {
		return zero, fmt.Errorf("pulse: key %q not registered", name)
	}
	want := keyTypeTag(ref.typ, false)
	if typeTag == "" {
		return zero, fmt.Errorf("pulse: key %q missing type tag (want %s)", name, want)
	}
	if typeTag != want && typeTag != keyTypeTag(ref.typ, true) && typeTag != ref.typ.String() {
		return zero, fmt.Errorf("pulse: key %q type %q does not match registered %q", name, typeTag, want)
	}
	return ref, nil
}

// TypeTagOf 返回与拓扑一致的 YAML 类型记号。Pulse 自身类型沿用稳定的
// 历史拼写，调用方可据此生成配置。未登记或缺少类型信息时 ok=false。
//
// 给**宿主做诊断**用：YAML 里的 `{name, type}` 与登记表对不上时（`ResolveKey`
// 报「type %q does not match registered %q」），宿主可以拿它把「登记表认为
// 应该是什么」打出来——错误信息里已经有期望值，但排查一批文档时按名字逐个
// 查更顺手。装配本身不需要它：`ResolveKey` / `KeyRefs` 已经做完对账。
func (r *Registry) TypeTagOf(name string) (string, bool) {
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ref, ok := r.keys[name]
	if !ok || ref.typ == nil {
		return "", false
	}
	return keyTypeTag(ref.typ, false), true
}

// NameType 是 YAML / 装图用的 name+type 对。
type NameType struct {
	Name string
	Type string
}

// KeyRefs 把若干 NameType 解析为 pulse.NewNode 可用的键引用。
func (r *Registry) KeyRefs(pairs []NameType) ([]KeyRef, error) {
	out := make([]keyRef, 0, len(pairs))
	for _, p := range pairs {
		ref, err := r.ResolveKey(p.Name, p.Type)
		if err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, nil
}
