package engine

import (
	"fmt"

	"github.com/Luo-root/pulse/fault"
)

// runStaticSub 是挂子图那一步的运行体：绑定来源 → 建一份子执行 → 跑 → 桥回普通值。
//
// 每个挂载点按父执行环境和子图声明创建独立执行，分别持有槽位和运行状态。
// 子执行从父节点派生上下文，随父侧取消。所有挂载点共享只读定义。
func runStaticSub(rc *RunCtx, id string, binds []SubBind, child *Graph) error {
	// 外接流既不能撤回已经发布的出口，也不能倒带已经消费的入口。
	// 仅可靠完整链的外帧使用独立增量协议，不能借它放行 Retry 的内层新帧。
	var streamBoundary *subStreamBoundary
	for _, b := range binds {
		ports := []keyRef{b.child}
		if b.fix != nil {
			ports = b.fixKeys()
		}
		for _, port := range ports {
			if rc.writes == nil || !isLiveStreamType(port.typ) {
				continue
			}
			if rc.exec.checkpoint != nil && rc.writes == rc.checkpointWrites && isManagedStreamType(port.typ) {
				continue
			}
			if streamBoundary == nil {
				var err error
				streamBoundary, err = child.subStreamBoundary(rc, binds)
				if err != nil {
					return err
				}
			}
			if streamBoundary.absent(b, port) {
				continue // 没有消息的正常缺失不需要倒带，未使用入口也没有流 I/O。
			}
			kind, name := "input", port.name
			if !b.intoChild() {
				kind, name = "output", b.parent.name
			}
			return fmt.Errorf("pulse: Sub %q: live stream %s %q cannot run inside a per-attempt write set: "+
				"a Retry or another write-staging aspect cannot retract published messages or rewind an external stream; "+
				"use message attempts, an explicit resumable source, or keep the whole finite stream inside the retried child", id, kind, name)
		}
	}
	// In 绑定真实父槽，允许 pending；Fix / FixSkip 仍是本挂载这次执行的输入。
	var in Inputs
	bound := make(map[keyRef]*slot)
	for _, b := range binds {
		if b.fix != nil {
			if b.fix.bad != nil {
				return fmt.Errorf("pulse: Sub %q: %w", id, b.fix.bad)
			}
			for _, ref := range b.fixKeys() {
				en := b.fix.in.entries[ref.name]
				if err := in.set(en.ref, en.value, en.skip); err != nil {
					return fmt.Errorf("pulse: Sub %q: %w", id, err)
				}
			}
			continue
		}
		if !b.in {
			continue
		}
		bound[b.child] = rc.exec.slotOf(b.parent)
	}

	// 2) 为这个挂载位置建一份子执行。父节点这一层的 ctx 是它的取消域：父侧被取消
	//    （含这一步上的 `Timeout` 切面）子图当场停。
	//
	//    这一步还会判子图那侧的启动条件（每条被 `Requires` 的进口都要有交代）：
	//    父图没绑、子图里也没人产出的进口在这里报，而不是让子图跑起来之后挂死。
	sub, err := child.newChildExecution(rc, in, bound)
	if err != nil {
		return fmt.Errorf("pulse: Sub %q: %w", id, err)
	}
	defer sub.Cancel()
	rc.exec.recordChild(rc.node, sub)

	// 预检整批实时输出。正常启动路径在子执行通过启动校验后发布绑定。
	var outputs []liveSubOutput
	for _, b := range binds {
		if b.intoChild() || !isLiveStreamType(b.child.typ) {
			continue
		}
		if rc.writes != nil && rc.writes != rc.checkpointWrites {
			continue // 守卫只放行了确定缺失的流出口，仍随尝试暂存 Skip，不安装永久别名。
		}
		if rc.writes != nil && rc.writes.peek(b.parent) != nil {
			return fmt.Errorf("pulse: Sub %q: bind live output %q: %w", id, b.parent.name, fault.ErrConflict)
		}
		outputs = append(outputs, liveSubOutput{b.parent.name, b.child, rc.exec.slotOf(b.parent), sub.slotOf(b.child)})
	}
	if err := bindLiveSubOutputs(id, outputs, false); err != nil {
		return err
	}
	if nested, err := rc.prepareChildCheckpoint(sub); err != nil {
		if _, confirmed := err.(*fault.CheckpointScopeFailure); confirmed {
			if bindErr := sub.bindCheckpointPassThrough(id, outputs, nested); bindErr != nil {
				return bindErr
			}
		}
		return err
	}

	// 3) 跑子执行：Start + Wait。失败原样冒泡（首错就是子图的首错）。
	if err := sub.start(func() error { return bindLiveSubOutputs(id, outputs, true) }); err != nil {
		return err
	}
	if err := sub.Wait(); err != nil {
		if rc.checkpointWrites != nil && len(outputs) != 0 {
			rc.checkpointWrites.collectUnopenedSubSources(outputs, bound)
		}
		if canceled, ok := err.(*executionCancelCause); ok {
			return canceled.result
		}
		return err
	}

	// 4) 桥回父侧：就绪 → Set，跳过 → Skip；**全部**输出都跳 → 本节点以跳过收尾。
	return bridgeOutputs(rc, id, binds, sub)
}

type liveSubOutput struct {
	name          string
	port          keyRef
	parent, child *slot
}

// bindLiveSubOutputs 先检查整批边，再锁住所有本来无来源的父输出并发布。
// 后一条出口冲突时，前面的出口也仍未绑定，可以按普通槽位收尾。
func bindLiveSubOutputs(id string, outputs []liveSubOutput, publish bool) error {
	if len(outputs) == 0 {
		return nil
	}
	slotBindMu.Lock()
	defer slotBindMu.Unlock()
	planned := make(map[*slot]*slot, len(outputs))
	for _, output := range outputs {
		if err := output.parent.checkBindingTarget(output.child, planned); err != nil {
			return fmt.Errorf("pulse: Sub %q: bind live output %q: %w", id, output.name, err)
		}
		if planned[output.parent] != nil || output.parent.hasSourceOrArrival() {
			return fmt.Errorf("pulse: Sub %q: bind live output %q: %w", id, output.name, fault.ErrConflict)
		}
		planned[output.parent] = output.child
	}
	if !publish {
		return nil
	}
	locked := 0
	defer func() {
		for _, output := range outputs[:locked] {
			output.parent.mu.Unlock()
		}
	}()
	for _, output := range outputs {
		output.parent.mu.Lock()
		locked++
		if output.parent.state != slotPending {
			return fmt.Errorf("pulse: Sub %q: bind live output %q: %w", id, output.name, fault.ErrConflict)
		}
	}
	for _, output := range outputs {
		output.parent.target = output.child
		output.parent.signalLocked()
	}
	return nil
}

// bridgeOutputs 把子执行跑完之后的结果桥回父侧：就绪 → `Set`，跳过 → `Skip`；
// **全部**输出都以跳过收尾 → 这一步以节点级跳过收尾（`NoValue()`，未发布的输出由引擎自动跳过）。
//
// 读的是**子执行**的槽位（这一次挂载位置那一份），不是子图定义——同一张子图挂在两处时，
// 两处各读各的那一份。
func bridgeOutputs(rc *RunCtx, id string, binds []SubBind, sub *Execution) error {
	hasOut, allSkipped := false, true
	for _, b := range binds {
		if b.intoChild() {
			continue // `In` 与 `Fix` / `FixSkip` 都是「往子图送」，不是输出
		}
		hasOut = true
		s := sub.slotOf(b.child)
		st, _ := s.snapshot()
		if st == slotPending {
			// 无节点的透传 child 可以先完成，而所绑定的来源仍在运行。
			// Wait 的清理已取消 child.ctx，故这里用挂载节点的取消域等真实来源。
			if _, err := rc.waitInput(s, b.parent.name); err != nil && !isSkipped(err) {
				return err
			}
			st, _ = s.snapshot()
		}
		switch st {
		case slotReady:
			allSkipped = false
		case slotSkipped:
		default:
			return fmt.Errorf("pulse: Sub %q: the child finished but its output key %s "+
				"never arrived (neither written nor skipped)", id, b.child)
		}
	}
	if hasOut && allSkipped {
		return fault.NoValue() // 节点级跳过；未发布的输出由引擎自动跳过
	}
	for _, b := range binds {
		if b.intoChild() {
			continue
		}
		if isLiveStreamType(b.child.typ) {
			if rc.writes != nil && rc.writes != rc.checkpointWrites {
				if err := skipRef(rc, b.parent); err != nil {
					return err
				}
			}
			continue // 真正实时流已绑定；确定缺失的尝试输出则仅暂存 Skip。
		}
		st, v := sub.slotOf(b.child).snapshot()
		if st == slotSkipped {
			if err := skipRef(rc, b.parent); err != nil {
				return err
			}
			continue
		}
		if err := b.push(rc, v); err != nil {
			return err
		}
	}
	return nil
}

// 有写暂存时只判断真正跨越重试边界的端点。确定缺失和无人使用的入口没有
// 可倒带的消息；普通无流执行不走这条检查，也不恢复 Sub 的整体输入门。
type subStreamBoundary struct {
	used    map[keyRef]bool
	skipped map[keyRef]bool
}

// 复用静态流模型，一次展开实际读者和缺失传播。出口可以经过多层 In/Out
// 改名，不能只拿出口名去匹配本层 In；也不能把整个别名组无条件判成 skip，
// 因为中间节点或挂载的切面可能写出另一个结果。
func (g *Graph) subStreamBoundary(rc *RunCtx, binds []SubBind) (*subStreamBoundary, error) {
	g.mu.Lock()
	tree := &streamTree{}
	hasAspects := len(g.aspects) != 0 || (!g.aspectsCut && len(rc.exec.aspects) != 0)
	root := tree.collectLocked(g, "", mountChain{g}, &streamPool{}, nil, hasAspects)
	g.mu.Unlock()
	// 无节点的直接透传、未使用的可选入口也可能没有出现在节点声明里。
	for _, b := range binds {
		if b.fix != nil {
			for _, ref := range b.fixKeys() {
				tree.key(root, ref)
			}
		} else {
			tree.key(root, b.child)
		}
	}
	tree.connectAliases()
	// Retry 边界也必须识别手写 NewNode 的原生 channel Requires。
	for _, group := range tree.groups {
		group.known = true
	}
	tree.collectReaders()
	boundary := &subStreamBoundary{used: make(map[keyRef]bool), skipped: make(map[keyRef]bool)}
	for _, key := range root.keys {
		if key.group != nil && len(key.group.readers) != 0 {
			boundary.used[key.ref] = true
		}
	}
	exported := make(map[*streamGroup]bool)
	for _, b := range binds {
		if !b.intoChild() {
			if group := root.keys[b.child.name].group; group != nil {
				exported[group] = true
			}
		}
	}
	rootSkipped := make(map[string]bool)
	for _, b := range binds {
		if b.fix != nil {
			for _, ref := range b.fixKeys() {
				rootSkipped[ref.name] = b.fix.in.entries[ref.name].skip
			}
			continue
		}
		key := root.keys[b.child.name]
		if !b.in || !isLiveStreamType(b.child.typ) || (!boundary.used[b.child] && !exported[key.group]) {
			continue // 未读取也未导出的入口不增加整个 Sub 的等待门。
		}
		_, err := rc.waitInput(rc.readTarget(b.parent), b.parent.name)
		if isSkipped(err) {
			rootSkipped[b.child.name] = true
		} else if err != nil {
			return nil, err
		}
	}
	evaluation, _ := tree.evaluateSkips(hasAspects, rootSkipped)
	for _, key := range root.keys {
		if evaluation.keySkipped(key) {
			boundary.skipped[key.ref] = true
		}
	}
	return boundary, nil
}

func (b *subStreamBoundary) absent(bind SubBind, port keyRef) bool {
	return b.skipped[port] || (bind.intoChild() && !b.used[port])
}
