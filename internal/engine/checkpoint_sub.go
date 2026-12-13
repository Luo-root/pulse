package engine

import (
	"context"
	"fmt"
	"sort"

	"github.com/Luo-root/pulse/fault"
)

// 子图已经会合，出口沿内部绑定遇到的未到达槽再无生产者。到 In 的父槽就停止，
// 只登记本子树有权发布的来源。经父侧绕回的出口最终也会追到这里的某个来源。
func (ws *writeSet) collectUnopenedSubSources(outputs []liveSubOutput, bound map[keyRef]*slot) {
	external := make(map[*slot]struct{}, len(bound))
	for _, source := range bound {
		external[source] = struct{}{}
	}
	for _, output := range outputs {
		source, state, _, _ := output.child.view(external, false)
		if source == nil || state != slotPending {
			continue
		}
		if ws.unopenedSubSources == nil {
			ws.unopenedSubSources = make(map[*slot]struct{})
		}
		ws.unopenedSubSources[source] = struct{}{}
	}
}

// 父切面正常返回后，实时流先等实际来源。已会合子树的空槽可以先暂存跳过，
// 直到完整链经 Commit 确认才在原槽发布，以免同批别名互相等待。
func (e *Execution) settleCheckpointSubStreams(n *Node, rc *RunCtx, ws *writeSet) error {
	waits := &e.checkpoint.failure.subWaits
	var wait *checkpointSubWait
	defer func() {
		if wait != nil {
			waits.remove(wait)
		}
	}()
	for _, ref := range n.provides {
		if !isManagedStreamType(ref.typ) {
			continue
		}
		output := rc.readTarget(ref)
		if !output.isBound() {
			continue
		}
		_, source, err := output.waitArrival(rc.ctx, ws.unopenedSubSources, func(source *slot, done <-chan struct{}) error {
			if wait == nil {
				wait = &checkpointSubWait{ctx: rc.ctx, path: joinPath(e.site.Path, n.id)}
				waits.add(wait, rc, ws)
			}
			if cycle := waits.block(wait, ref.name, source, done); cycle != nil {
				if err := rc.ctx.Err(); err != nil {
					return err
				}
				return e.stopCheckpoint("settle sub streams", cycle)
			}
			return nil
		})
		if err != nil && err != fault.ErrSkipped {
			return err
		}
		if source == nil {
			continue
		}
		if err := ws.slotOf(ref).resolveSkip(); err != nil {
			return e.stopCheckpoint("stage child stream skip", fmt.Errorf("pulse: stream output %s: %w", ref, err))
		}
		if ws.skipTargets == nil {
			ws.skipTargets = make(map[string]*slot)
		}
		ws.skipTargets[ref.name] = source
	}
	return nil
}

func (rc *RunCtx) prepareChildCheckpoint(sub *Execution) (bool, error) {
	if rc.exec.checkpoint == nil {
		return false, nil
	}
	c := *rc.exec.checkpoint
	c.scope = rc.checkpointAttempt.Scope
	sub.checkpoint = &c
	request := CheckpointChild{Site: sub.site, Attempt: c.scope, NodeID: rc.node.id, Graph: sub.site.Graph}
	for _, bind := range rc.node.binds {
		if bind.fix != nil {
			for _, ref := range bind.fixKeys() {
				entry := bind.fix.in.entries[ref.name]
				state := slotReady
				if entry.skip {
					state = slotSkipped
				}
				output := checkpointOutput(ref, state, entry.value)
				if err := checkCheckpointOutput(output); err != nil {
					return false, rc.exec.stopCheckpoint("child fixed input", err)
				}
				request.Inputs = append(request.Inputs, output)
			}
		} else if bind.in {
			request.Bindings = append(request.Bindings, CheckpointBinding{Source: rc.exec.site,
				Scope: rc.exec.checkpoint.scope, Attempt: c.scope, Parent: checkpointKey(bind.parent), Child: checkpointKey(bind.child)})
			if state, value := rc.readTarget(bind.parent).snapshot(); state != slotPending {
				request.Inputs = append(request.Inputs, checkpointOutput(bind.child, state, value))
			}
		}
	}
	sort.Slice(request.Inputs, func(i, j int) bool { return request.Inputs[i].Key.Name < request.Inputs[j].Key.Name })
	var records []NodeCheckpoint
	var scopeFailure *fault.CheckpointScopeFailure
	var nestedPassThrough bool
	if err := rc.exec.callCheckpoint(rc.ctx, rc.controlCtx, rc.NodeID(), "open child", func(ctx context.Context) error {
		var err error
		records, err = c.hooks.OpenChild(ctx, request)
		// 只接受本次请求的精确信号。包装错误与 panic 仍锁存为可靠故障。
		var failure *fault.CheckpointScopeFailure
		switch signal := err.(type) {
		case *fault.CheckpointScopeFailure:
			failure = signal
		case *checkpointNestedPassThroughFailure:
			if signal != nil {
				failure = &signal.CheckpointScopeFailure
				nestedPassThrough = true
			}
		}
		if failure != nil && failure.Scope != "" && failure.Scope == request.Attempt && len(records) == 0 {
			scopeFailure = failure
			return nil
		}
		return err
	}); err != nil {
		return false, err
	}
	if scopeFailure != nil {
		return nestedPassThrough, scopeFailure // 父完整链作业务决策；不安装或运行这张已失败子图。
	}
	if err := sub.RestoreNodes(records); err != nil {
		return false, rc.exec.stopCheckpoint("restore child", err)
	}
	return false, nil
}

// 子执行不会启动。直接 In 已接好；嵌套出口只沿无切面的中间挂载回溯到本次真实的 In 槽。
func (e *Execution) bindCheckpointPassThrough(id string, outputs []liveSubOutput, nested bool) error {
	var root *streamSite
	var incoming map[*streamKey]*streamKey
	var path []*streamKey
	bound := outputs[:0]
	for _, output := range outputs {
		if !output.child.isBound() {
			if !nested || len(e.aspects) != 0 {
				continue // 这一层的任意切面都可能接管中间挂载的输出。
			}
			if root == nil {
				// 根执行已完成整树校验并封口，复用同一份只读接线声明。
				tree := streamTree{}
				root = tree.collectValidation(e.graph.validationDefinition, "", &streamPool{}, nil, false)
				incoming = tree.checkpointPassThroughBindings()
			}
			key := root.keys[output.port.name]
			// 有向边已经过生命周期环校验。记下终点，多个出口共用的中转段只展开一次。
			path = path[:0]
			for upstream := incoming[key]; upstream != nil; upstream = incoming[key] {
				path = append(path, key)
				key = upstream
			}
			for _, alias := range path {
				incoming[alias] = key
			}
			if key == nil || key.site != root {
				continue
			}
			source := e.slotOf(key.ref)
			if !source.isBound() {
				continue
			}
			output.child = source
		}
		bound = append(bound, output)
	}
	return bindLiveSubOutputs(id, bound, true)
}

// 反向记录 In 和 Out 的来源。校验中的无向别名组也包含可能被切面改写的出口。
func (t *streamTree) checkpointPassThroughBindings() map[*streamKey]*streamKey {
	incoming := make(map[*streamKey]*streamKey)
	for _, mount := range t.nodes {
		if mount.child == nil || mount.site.hasAspects || len(mount.def.aspects) != 0 {
			continue
		}
		for _, b := range mount.def.binds {
			if b.fix != nil || !isLiveStreamType(b.child.typ) {
				continue
			}
			parent, child := mount.site.keys[b.parent.name], mount.child.keys[b.child.name]
			if b.in {
				incoming[child] = parent
			} else {
				incoming[parent] = child
			}
		}
	}
	return incoming
}
