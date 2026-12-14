package engine

// dispatchPlan 按键反查本层的读者。拓扑边会合并同一来源的多个键，
// 调度则需逐键处理首次到达，宿主入口与子图入口也参与计数。
type dispatchPlan struct {
	index   map[string]int
	offsets []int // 键 i 的读者区间为 [offsets[i], offsets[i+1])。
	nodes   []int // 每个区间内按图的节点声明顺序排列。
}

// dispatchPlanLocked 仅在封口后首次使用按需调度时构建。调用方持 g.mu。
// 各挂载点和各次执行共用声明索引，输入状态和调度资格由每次执行判断。
func (g *Graph) dispatchPlanLocked() *dispatchPlan {
	if g.dispatch != nil {
		return g.dispatch
	}

	// 先用同一张表计数，再将计数替换为区间编号，避免逐键扩容。
	index := make(map[string]int)
	for _, node := range g.nodes {
		for _, key := range node.requires {
			index[key.name]++
		}
	}
	offsets := make([]int, 0, len(index)+1)
	total := 0
	for name, count := range index {
		total += count
		index[name] = len(offsets)
		offsets = append(offsets, total)
	}
	offsets = append(offsets, total)

	// 从每段末端倒序填入读者，填完的位置即为该段起点。最后一项保留总长。
	nodes := make([]int, total)
	for i := len(g.nodes) - 1; i >= 0; i-- {
		for _, key := range g.nodes[i].requires {
			id := index[key.name]
			offsets[id]--
			nodes[offsets[id]] = i
		}
	}
	g.dispatch = &dispatchPlan{index: index, offsets: offsets, nodes: nodes}
	return g.dispatch
}

// readers 返回只读的节点下标，容量止于当前键的最后一名读者。
func (p *dispatchPlan) readers(name string) []int {
	id, ok := p.index[name]
	if !ok {
		return nil
	}
	start, end := p.offsets[id], p.offsets[id+1]
	return p.nodes[start:end:end]
}
