package engine

import (
	"fmt"
	"sort"
	"strings"
)

// streamTree 是一次静态检查的副本。身份是挂载位置，不是 Graph 指针：同一
// 定义挂两处，对应两份子执行、两组节点，自己的 quota 声明也各建一份池。
// 不读运行状态、不建槽位、不改变封口；每层只在自己的锁内复制定义。
type streamTree struct {
	sites  []*streamSite
	nodes  []*streamNode
	keys   []*streamKey
	pools  []*streamPool
	groups []*streamGroup
	skip   *streamSkipIndex // 冻结根复用的传播索引。开放定义按本次快照构建。

	includeUnbound bool // 仅 Topology 的根级补充检查展开漏绑子树，既有绑定仍沿真实挂载解释。
	unbound        bool // 正常检查是否因绑定失败跳过了子树。
}

type streamSite struct {
	index      int
	at         string
	graphID    string
	pool       *streamPool
	mount      *streamNode
	nodes      []*streamNode
	keys       map[string]*streamKey
	hasAspects bool
	ownAspects bool // 声明事实；冻结模型按本轮根切面重新解析继承
	aspectsCut bool
}

type streamNode struct {
	index  int
	def    *Node // 开放检查的局部副本，或封口后共享的纯声明。
	at     string
	site   *streamSite
	child  *streamSite
	sender bool // 每个节点只扫描一次 Provides，别名输出复用这个声明事实。
}

type streamKey struct {
	index     int
	ref       keyRef
	site      *streamSite
	writer    *streamNode
	parent    *streamKey // channel 别名的并查集；普通值不合并到达事件
	group     *streamGroup
	fixedSkip bool // 本挂载点的 FixSkip，供每次校验独立推导到达状态。
}

type streamPool struct {
	capacity int
	live     []*streamNode // 声明中可能持额的节点，求值时排除被跳过的 body。
}

type streamGroup struct {
	key     *streamKey
	source  *streamKey    // Produce / Tee 的真实 channel 来源；每条出口独立
	readers []*streamNode // 按声明顺序登记的可能读者。
	known   bool
}

// problemsStreamLocked 展开整个检查范围，再把诊断放回最小共同图层，保持
// 来源 → 出口 → 普通依赖环 → 流式 → 子树的既有顺序。根 capacity 已解析
// ExecOption > 定义声明；子层有声明就新建池，否则继承同一池（不能按数值合并）。
func (g *Graph) problemsStreamLocked(at string, chain mountChain, capacity int, known ...streamKnownInputs) map[string][]error {
	out, _ := g.problemsStreamModelLocked(at, chain, capacity, false, nil, known...)
	return out
}

// problemsTopologyStreamsLocked 保留正常检查的诊断与顺序，只为未覆盖的子视图补齐事实。
// 补充检查仍从真实根展开，不能把子图的出口当根出口，或丢失进入子图的 skip、别名、池与切面。
func (g *Graph) problemsTopologyStreamsLocked(at string, chain mountChain, capacity int) map[string][]error {
	out, unbound := g.problemsStreamModelLocked(at, chain, capacity, false, nil)
	if !unbound {
		return out
	}
	complete, _ := g.problemsStreamModelLocked(at, chain, capacity, true, nil)
	for site, problems := range complete {
		if _, checked := out[site]; !checked {
			out[site] = problems
		}
	}
	return out
}

// problemsStreamModelLocked 的第二个返回值表示有子树因绑定失败而未纳入正常检查。
// 只在 Topology 的例外路径展开这些子树；Validate / Start 始终使用正常模型。
func (g *Graph) problemsStreamModelLocked(at string, chain mountChain, capacity int, includeUnbound bool, warnings *[]error, known ...streamKnownInputs) (map[string][]error, bool) {
	if !g.needsWaitTreeLocked() {
		return nil, false
	}
	t := &streamTree{includeUnbound: includeUnbound}
	pool := &streamPool{capacity: capacity}
	t.pools = append(t.pools, pool)
	facts := streamKnownInputs{hasAspects: len(g.aspects) != 0}
	if len(known) != 0 {
		facts = known[0]
	}
	root := t.collectLocked(g, at, chain, pool, nil, facts.hasAspects)
	var hostOutlets []keyRef
	if len(known) == 0 {
		// 定义尚无这轮宿主的注册事实，只接受声明出口的连接可能。
		// 不把它算成一次订阅；Start 总会以本轮 known 重新严格核查。
		for _, ref := range g.outPortOrder {
			if isManagedStreamType(ref.typ) {
				t.key(root, ref)
				hostOutlets = append(hostOutlets, ref)
			}
		}
	}
	t.connectAliases()
	t.collectReaders()
	evaluation, _ := t.evaluateSkips(facts.hasAspects, facts.skipped)
	// 键存在表示这一处挂载已纳入事件模型；没有诊断也登记，不能与未检查的子树混淆。
	out := make(map[string][]error, len(t.sites))
	for _, site := range t.sites {
		out[site.at] = nil
	}
	evaluation.problemsSlots(out, capacity)
	evaluation.problemsReaders(out, t.outletAliases(hostOutlets, facts.hostReads), len(known) == 0, facts.hostReads)
	evaluation.problemsLifecycle(out, facts.checkpoint, warnings)
	return out, t.unbound
}

// 没有流声明且没有 Sub 的普通图沿用原 DAG 快路；结构 Sub 的实际输入依赖
// 即便都是普通值也必须展开（可选、未读取的 In 不是整个 child 的启动门）。
// 不复制未使用端口；Validate / Start 的 assemblyMu 保证整个检查版本一致。
func (g *Graph) needsWaitTreeLocked() bool {
	for _, n := range g.nodes {
		if n.needsWaitTree() {
			return true
		}
	}
	return false
}

func (n *Node) needsWaitTree() bool {
	if n.child != nil || n.streamKind != "" {
		return true
	}
	for _, ref := range n.requires {
		if isLiveStreamType(ref.typ) {
			return true
		}
	}
	for _, ref := range n.provides {
		if isLiveStreamType(ref.typ) {
			return true
		}
	}
	return false
}

// 调用方持 g.mu。Node 在入图后不可改；仍复制切片，后续推导只读这份副本。
// checkBinds 自己取子锁，必须在 collect 的子锁之外调用；组合环先挡住重入。
func (t *streamTree) collectLocked(g *Graph, at string, chain mountChain, pool *streamPool, mount *streamNode, hasAspects bool) *streamSite {
	s := &streamSite{index: len(t.sites), at: at, graphID: g.id, pool: pool, mount: mount, keys: make(map[string]*streamKey),
		hasAspects: hasAspects, ownAspects: len(g.aspects) != 0, aspectsCut: g.aspectsCut}
	t.sites = append(t.sites, s)
	for _, n := range g.nodes {
		def := *n
		def.requires = append([]keyRef(nil), n.requires...)
		def.provides = append([]keyRef(nil), n.provides...)
		def.binds = append([]SubBind(nil), n.binds...)
		t.addNode(s, &def, nodeStreamSender(&def))
	}
	// 只取节点声明和这一处实际绑定涉及的键。未使用端口不参与等待，
	// 不应让不断增长的可选端口表放大每次 Topology 的流检查。
	t.collectMountKeys(s, mount)
	for _, n := range s.nodes {
		child := n.def.child
		if child == nil || chain.has(child) {
			continue
		}
		if checkBinds(child, n.def.id, n.def.binds) != nil {
			t.unbound = true
			if !t.includeUnbound || !n.def.sub {
				continue // 正常检查仍由原有子树判据报绑定错误。
			}
			// Sub 初装已校验并复制全部绑定；公开装配只能追加声明和节点，不能改型或删除端口。
			// 新增必需入口漏绑不使既有绑定失效。补充视图只沿这些真实绑定展开，不猜新入口的值。
		}
		child.mu.Lock()
		childPool := pool
		if child.limSet {
			childPool = &streamPool{capacity: child.declaredCapacity()}
			t.pools = append(t.pools, childPool)
		}
		childAspects := (hasAspects && !child.aspectsCut) || len(child.aspects) != 0
		n.child = t.collectLocked(child, n.at, chain.push(child), childPool, n, childAspects)
		child.mu.Unlock()
	}
	return s
}

func (t *streamTree) addNode(s *streamSite, def *Node, sender bool) {
	n := &streamNode{index: len(t.nodes), def: def, at: joinPath(s.at, def.id), site: s, sender: sender}
	s.nodes = append(s.nodes, n)
	t.nodes = append(t.nodes, n)
	for _, ref := range def.requires {
		t.key(s, ref)
	}
	for _, ref := range def.provides {
		t.key(s, ref).writer = n
	}
}

func (t *streamTree) collectMountKeys(s *streamSite, mount *streamNode) {
	if mount == nil {
		return
	}
	for _, b := range mount.def.binds {
		if b.fix != nil {
			for _, ref := range b.fixKeys() {
				t.key(s, ref).fixedSkip = b.fix.in.entries[ref.name].skip
			}
		} else {
			t.key(s, b.child)
		}
	}
}

func (t *streamTree) key(s *streamSite, ref keyRef) *streamKey {
	if k := s.keys[ref.name]; k != nil {
		return k
	}
	k := &streamKey{index: len(t.keys), ref: ref, site: s}
	k.parent = k
	s.keys[ref.name] = k
	t.keys = append(t.keys, k)
	return k
}

func streamChannel(k *streamKey) bool {
	return k != nil && isLiveStreamType(k.ref.typ)
}

func (k *streamKey) root() *streamKey {
	if k.parent != k {
		k.parent = k.parent.root()
	}
	return k.parent
}

func (t *streamTree) connectAliases() {
	for _, n := range t.nodes {
		if n.child == nil {
			continue
		}
		for _, b := range n.def.binds {
			if b.fix != nil {
				continue // 固定值不推断实际 channel 指针；它不是静态接线
			}
			p, c := n.site.keys[b.parent.name], n.child.keys[b.child.name]
			if streamChannel(p) && streamChannel(c) && p.ref.typ == c.ref.typ {
				// 透传和多层出口可能已经属于同组，不能给并查集制造自引用。
				pr, cr := p.root(), c.root()
				if pr != cr {
					cr.parent = pr
				}
			}
		}
	}
	byRoot := make(map[*streamKey]*streamGroup)
	for _, k := range t.keys {
		if !streamChannel(k) {
			continue
		}
		r := k.root()
		gr := byRoot[r]
		if gr == nil {
			gr = &streamGroup{key: k, known: isManagedStreamType(k.ref.typ)}
			byRoot[r] = gr
			t.groups = append(t.groups, gr)
		}
		k.group = gr
		if w := k.writer; w != nil && streamSender(w) && (w.def.streamKind != "" || isManagedStreamType(k.ref.typ)) {
			gr.source, gr.key, gr.known = k, k, true
		}
	}
}

// 按实际别名组收集声明出口或本次宿主注册名，组内按名字排序。
// 开放 Start 只使用本轮注册名。封口模型一次收下所有可注册的出口。
func (t *streamTree) outletAliases(outlets []keyRef, reads map[string]bool) map[*streamGroup][]string {
	if len(outlets) == 0 && len(reads) == 0 {
		return nil
	}
	names := make([]string, 0, len(outlets)+len(reads))
	for _, ref := range outlets {
		names = append(names, ref.name)
	}
	for name, registered := range reads {
		if registered {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	aliases := make(map[*streamGroup][]string)
	for _, name := range names {
		k := t.sites[0].keys[name]
		if k == nil || !isManagedStreamType(k.ref.typ) || k.group == nil {
			continue // 公开注册入口已核方向和类型；这里不推测未声明的宿主消费。
		}
		list := aliases[k.group]
		if len(list) == 0 || list[len(list)-1] != name {
			aliases[k.group] = append(list, name)
		}
	}
	return aliases
}

func streamSender(n *streamNode) bool { return n.sender }

func nodeStreamSender(n *Node) bool {
	if n.streamKind == "produce" || n.streamKind == "tee" {
		return true
	}
	if !n.sub {
		for _, ref := range n.provides {
			if isManagedStreamType(ref.typ) {
				return true
			}
		}
	}
	return false
}

func (t *streamTree) collectReaders() {
	// 先认出已知流，再展开所有 Requires；Sub 仅搬值，不是 channel 读取者。
	for _, n := range t.nodes {
		if n.def.streamKind != "consume" && n.def.streamKind != "tee" {
			continue
		}
		for _, ref := range n.def.requires {
			if gr := n.site.keys[ref.name].group; gr != nil {
				gr.known = true
			}
		}
	}
	for _, n := range t.nodes {
		if n.def.sub {
			continue
		}
		live := n.def.streamKind != ""
		seen := make(map[*streamGroup]bool)
		for _, ref := range n.def.requires {
			gr := n.site.keys[ref.name].group
			if gr == nil || !gr.known || seen[gr] {
				continue
			}
			seen[gr] = true
			// 原生 channel 糖整段持额，保留并发保护；受管端点的消息等待由
			// 运行期归还名额，不能把它与原生 channel 混成同一套保守计数。
			live = live || !isManagedStreamType(ref.typ)
			gr.readers = append(gr.readers, n)
		}
		if live {
			n.site.pool.live = append(n.site.pool.live, n)
		}
	}
}

// 仍保守地为同一池里的全部流参与者留名额，避免逐个抢额造成互相阻塞。
// 一名节点读几个别名也只计一次；不同池彼此独立，Sub 代理完全不占额。
func (e streamEvaluation) problemsSlots(out map[string][]error, rootCapacity int) {
	for i, p := range e.tree.pools {
		capacity := p.capacity
		if i == 0 {
			capacity = rootCapacity // 池身份不变，只替换本轮根池的有效容量。
		}
		if capacity <= 0 || capacity >= len(p.live) {
			continue
		}
		live := e.activeNodes(p.live)
		if capacity >= len(live) {
			continue
		}
		ids, at := streamNodeNames(live)
		out[at] = append(out[at], fmt.Errorf("pulse: stream needs %d slots at the same time, but WithMaxRunning(%d): %s",
			len(live), capacity, strings.Join(ids, ", ")))
	}
}

func (e streamEvaluation) problemsReaders(out map[string][]error, aliases map[*streamGroup][]string, definition bool, reads map[string]bool) {
	for _, gr := range e.tree.groups {
		var hosts []string
		names := aliases[gr]
		for _, name := range names {
			if reads[name] {
				hosts = append(hosts, name)
			}
		}
		e.problemsReader(out, gr, definition && len(names) != 0, hosts)
	}
}

func (e streamEvaluation) problemsReader(out map[string][]error, gr *streamGroup, outlet bool, hosts []string) {
	if !gr.known {
		return
	}
	readers := e.readers(gr)
	if len(hosts) != 0 && len(readers)+len(hosts) > 1 {
		ids := make([]string, 0, len(readers)+len(hosts))
		for _, name := range hosts {
			ids = append(ids, fmt.Sprintf("host output %q", name))
		}
		for _, n := range readers {
			ids = append(ids, fmt.Sprintf("node %q", n.at))
		}
		at := e.tree.sites[0].at
		out[at] = append(out[at], fmt.Errorf("pulse: stream output %q is read by %d readers (%s), "+
			"so its values would be split between them: a host subscription and graph readers, or two subscribed outlet aliases, "+
			"must use separate Tee outputs", gr.key.ref.name, len(ids), strings.Join(ids, ", ")))
		return
	}
	// 业务体被输入门跳过时，门外切面仍可发布流；只有输出确定
	// skipped（没有端点）才不需要读者，复用 propagateSkips 的事实。
	if gr.source != nil && e.keySkipped(gr.source) {
		return
	}
	if len(readers) == 0 && len(hosts) == 0 && !outlet && gr.source != nil {
		n := gr.source.writer
		out[n.site.at] = append(out[n.site.at], fmt.Errorf("pulse: node %q provides %q but nothing consumes it: "+
			"a stream output nobody reads blocks the sender forever", n.at, gr.source.ref.name))
		return
	}
	if len(readers) > 1 && !streamSameFanOut(readers) {
		ids, at := streamNodeNames(readers)
		at = streamCommonPath(at, gr.key.site.at)
		out[at] = append(out[at], fmt.Errorf("pulse: stream output %q is read by %d nodes (%s), "+
			"so its values would be split between them: one stream output feeds one downstream — "+
			"add a Tee output per downstream to broadcast, or make it one FanOut to compete",
			gr.key.ref.name, len(readers), strings.Join(ids, ", ")))
	}
}

// compete 的 id 只在一层定义内唯一；同定义的两处挂载也是两次 FanOut。
func streamSameFanOut(rs []*streamNode) bool {
	if rs[0].def.compete == "" {
		return false
	}
	for _, r := range rs[1:] {
		if r.site != rs[0].site || r.def.compete != rs[0].def.compete {
			return false
		}
	}
	return true
}

func streamNodeNames(ns []*streamNode) ([]string, string) {
	ids := make([]string, 0, len(ns))
	at := ns[0].site.at
	for _, n := range ns {
		ids = append(ids, n.at)
		at = streamCommonPath(at, n.site.at)
	}
	return ids, at
}

func streamCommonPath(a, b string) string {
	for a != "" && a != b && !strings.HasPrefix(b, a+"/") {
		if i := strings.LastIndexByte(a, '/'); i >= 0 {
			a = a[:i]
		} else {
			a = ""
		}
	}
	return a
}

// streamKnownInputs 只为流检查补充本次已供给的确定事实，不改 Graph 定义。
// Validate / Topology 没有这份执行事实，只能从 FixSkip 推导。Start 的
// hasAspects 已包含 ExecOption 和继承环境，不能只看定义自己的声明。
// checkpoint 同样只属于这次检查，完整链普通值的提交边界适用于整棵执行树。
type streamKnownInputs struct {
	skipped    map[string]bool
	hasAspects bool
	hostReads  map[string]bool
	checkpoint bool
}

// streamSkipWork 记录建索引和传播实际访问的声明数，供包内回归校验线性工作量。
// 每条键/节点至多访问两次，每条 Requires/绑定至多两次，Provides/子节点至多一次。
type streamSkipWork struct {
	inputs, keys, nodes, requires, provides, binds, mounts int
}

type streamSkipBind struct {
	mount *streamNode
	to    *streamKey
	out   bool
}

type streamSkipIndex struct {
	readers [][]*streamNode
	binds   [][]streamSkipBind
	fixed   []*streamKey
}

func (t *streamTree) indexSkips() (*streamSkipIndex, streamSkipWork) {
	index := &streamSkipIndex{
		readers: make([][]*streamNode, len(t.keys)),
		binds:   make([][]streamSkipBind, len(t.keys)),
	}
	var work streamSkipWork
	for _, k := range t.keys {
		work.keys++
		if k.fixedSkip {
			index.fixed = append(index.fixed, k)
		}
	}
	for _, n := range t.nodes {
		work.nodes++
		for _, ref := range n.def.requires {
			work.requires++
			if !n.def.sub {
				k := n.site.keys[ref.name]
				index.readers[k.index] = append(index.readers[k.index], n)
			}
		}
		if n.child == nil {
			continue
		}
		for _, b := range n.def.binds {
			work.binds++
			if b.fix != nil {
				continue // 固定输入已登记在 index.fixed。
			}
			from, to := n.site.keys[b.parent.name], n.child.keys[b.child.name]
			if from == nil || to == nil {
				continue // 缺少端点的绑定由子图诊断处理，无法传播 skip。
			}
			if !b.in {
				from, to = to, from
			}
			index.binds[from.index] = append(index.binds[from.index], streamSkipBind{mount: n, to: to, out: !b.in})
		}
	}
	return index, work
}

// streamEvaluation 为本轮保留到达状态。反向索引、读组和池成员属于挂载声明。
type streamEvaluation struct {
	tree      *streamTree
	skipped   []bool
	bodySkips []bool
}

func (e streamEvaluation) keySkipped(k *streamKey) bool {
	return len(e.skipped) != 0 && e.skipped[k.index]
}

func (e streamEvaluation) bodySkipped(n *streamNode) bool {
	return len(e.bodySkips) != 0 && e.bodySkips[n.index]
}

func (e streamEvaluation) activeNodes(nodes []*streamNode) []*streamNode {
	if len(e.bodySkips) == 0 {
		return nodes
	}
	count := 0
	for _, n := range nodes {
		if !e.bodySkipped(n) {
			count++
		}
	}
	if count == 0 || count == len(nodes) {
		return nodes[:count]
	}
	active := make([]*streamNode, 0, count)
	for _, n := range nodes {
		if !e.bodySkipped(n) {
			active = append(active, n)
		}
	}
	return active
}

func (e streamEvaluation) readers(group *streamGroup) []*streamNode {
	return e.activeNodes(group.readers)
}

// evaluateSkips 在全部输入跳过时禁用节点 body。门外切面仍可写输出，
// 因此只有无有效切面的跳过节点才推导输出 skip。新增事实只通知直接依赖者。
func (t *streamTree) evaluateSkips(rootAspects bool, rootSkipped map[string]bool) (streamEvaluation, streamSkipWork) {
	e := streamEvaluation{tree: t}
	var work streamSkipWork
	index := t.skip
	if index == nil {
		index, work = t.indexSkips()
	}
	if len(index.fixed) == 0 && len(rootSkipped) == 0 {
		return e, work
	}
	e.skipped = make([]bool, len(t.keys))
	keys := make([]*streamKey, 0, len(t.keys))
	markKey := func(k *streamKey) {
		if !e.skipped[k.index] {
			e.skipped[k.index] = true
			keys = append(keys, k)
		}
	}
	for _, k := range index.fixed {
		markKey(k)
	}
	for name, skipped := range rootSkipped {
		work.inputs++
		if k := t.sites[0].keys[name]; skipped && k != nil && k.writer == nil {
			markKey(k)
		}
	}
	if len(keys) == 0 {
		return e, work
	}
	e.bodySkips = make([]bool, len(t.nodes))
	arrived := make([]int, len(t.nodes))
	hasAspects := make([]bool, len(t.sites))
	hasAspects[0] = rootAspects
	for _, s := range t.sites[1:] {
		hasAspects[s.index] = s.ownAspects || (!s.aspectsCut && hasAspects[s.mount.site.index])
	}
	for keyAt := 0; keyAt < len(keys); keyAt++ {
		k := keys[keyAt]
		work.keys++
		for _, n := range index.readers[k.index] {
			work.requires++
			arrived[n.index]++
			if arrived[n.index] != len(n.def.requires) {
				continue
			}
			e.bodySkips[n.index] = true
			work.nodes++
			if !hasAspects[n.site.index] && len(n.def.aspects) == 0 {
				for _, ref := range n.def.provides {
					work.provides++
					markKey(n.site.keys[ref.name])
				}
			}
		}
		for _, b := range index.binds[k.index] {
			work.binds++
			if b.out && (hasAspects[b.mount.site.index] || len(b.mount.def.aspects) != 0) {
				continue // 挂载步骤的切面也可能抢先写父侧 Provides。
			}
			markKey(b.to)
		}
	}
	return e, work
}
