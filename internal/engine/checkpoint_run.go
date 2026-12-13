package engine

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/Luo-root/pulse/fault"
)

type checkpointConfig struct {
	scope   string
	hooks   CheckpointHooks
	failure *checkpointFailure
}

// 整棵执行树共享可靠失败，不受 Aspect 的错误吞并、Retry 或子图取消域截断。
type checkpointFailure struct {
	mu       sync.Mutex
	err      error
	root     *Execution
	streams  map[CheckpointStreamID]*checkpointStreamCache // 索引只用逻辑身份，Generation 由权威记录核验。
	values   map[*writeSet]map[string]bool                 // 完整节点帧中已随消息确认的普通键。
	subWaits checkpointSubWaits
}

func (e *Execution) checkpointErr() error {
	if e.checkpoint == nil {
		return nil
	}
	f := e.checkpoint.failure
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func (e *Execution) stopCheckpoint(op string, err error) error {
	f := e.checkpoint.failure
	f.mu.Lock()
	if f.err == nil {
		f.err = &fault.CheckpointError{Operation: op, Err: err}
	}
	failure := f.err
	f.mu.Unlock()
	f.root.fail(failure)
	f.root.Cancel() // 可靠失败终止整树（含已接纳 I/O），不能留下只等业务链之外的钩子。
	return failure
}

// 接纳前检查业务域；接纳后整段由调用方传入的 control 控制取消范围。内部 fail-fast 仍会立即
// 唤醒业务等待，但不能把已开始的可靠保存变成不确定结果。钩子同步结束，错误照常锁存。
func (e *Execution) callCheckpoint(ctx, control context.Context, node, op string, fn func(context.Context) error) (err error) {
	if err := e.checkpointErr(); err != nil {
		return err
	}
	if err := e.contextErr(ctx); err != nil {
		return &executionCancellation{cause: err}
	}
	if err := control.Err(); err != nil {
		return &executionCancellation{cause: err}
	}
	returned := false
	defer func() {
		if rec := recover(); !returned {
			// 不能凭 recover() != nil 判断：panicnil=1 时 panic(nil) 也未正常返回。
			err = e.stopCheckpoint(op, fmt.Errorf("hook panicked (%T)", rec))
		}
	}()
	// 共享 Open 与尾部消息确认可能晚于来源子图的 Wait。它们由根执行会合，
	// 只调整观测归属，Hook 仍使用原 Site、作用域与控制上下文。
	owner := e
	if node == "" && e.waits != nil {
		owner = e.checkpoint.failure.root
	}
	func() {
		defer owner.beginWait(node, WaitCheckpoint, op)()
		err = fn(control)
	}()
	returned = true
	if err != nil {
		if failure := e.checkpointErr(); failure != nil {
			return failure
		}
		if stopped, ok := err.(*fault.CheckpointNotStarted); ok && stopped != nil {
			// 同一父取消传播到两条链没有顺序保证；只认本次适用域的取消事实。
			cause := e.contextErr(ctx)
			if cause == nil {
				cause = control.Err()
			}
			if cause != nil {
				return &executionCancellation{cause: cause}
			}
		}
		return e.stopCheckpoint(op, err)
	}
	return e.checkpointErr()
}

func (rc *RunCtx) openCheckpointAttempt(parent, boundary string, limit int) (CheckpointAttempt, error) {
	var result CheckpointAttempt
	if err := rc.ctx.Err(); err != nil {
		return result, err
	}
	err := rc.exec.callCheckpoint(rc.ctx, rc.controlCtx, rc.NodeID(), "open attempt", func(ctx context.Context) error {
		var err error
		result, err = rc.exec.checkpoint.hooks.OpenAttempt(ctx, CheckpointAttemptRequest{
			Site: rc.exec.site, Parent: parent, NodeID: rc.node.id, Boundary: boundary, Limit: limit,
		})
		if err != nil {
			return err
		}
		if result.Scope == "" || result.Scope == parent || result.Index < 1 || result.Index > limit || (result.Exhausted && result.Index != limit) {
			return fmt.Errorf("invalid persistent attempt cursor")
		}
		if len(result.Values) != 0 && (boundary != "" || result.Exhausted) {
			return fmt.Errorf("only an active complete-chain attempt may restore message values")
		}
		if err := checkCheckpointAttemptValues(rc.node, result.Values); err != nil {
			return err
		}
		if result.Resumed != nil {
			resumed := *result.Resumed
			result.Resumed = &resumed
		}
		result.Values = append([]CheckpointOutput(nil), result.Values...)
		for i := range result.Values {
			output := &result.Values[i]
			if output.State == SlotStateReady {
				value, _ := valueForType(reflect.ValueOf(output.Value), output.Key.Type)
				output.Value = value.Interface()
			}
		}
		return nil
	})
	return result, err
}

func (rc *RunCtx) failCheckpointAttempt(scope string) error {
	return rc.exec.callCheckpoint(rc.exec.ctx, rc.exec.controlCtx, rc.NodeID(), "fail attempt", func(ctx context.Context) error {
		// 业务清理取消节点 ctx 不应阻断失败确认；仍保留所属执行的父层控制。
		return rc.exec.checkpoint.hooks.FailAttempt(ctx, scope)
	})
}

// 去重的是 Retry 切面的入口，不是入口内部的多次 OpenAttempt。
type checkpointEntryLedger struct {
	mu   sync.Mutex
	seen map[checkpointEntry]bool
}

type checkpointEntry struct {
	parent string
	index  int
}

func (rc *RunCtx) enterCheckpointRetry() error {
	le := rc.checkpointEntries
	le.mu.Lock()
	defer le.mu.Unlock()
	key := checkpointEntry{parent: rc.checkpointAttempt.Scope, index: rc.aspectIndex}
	if le.seen[key] {
		return rc.exec.stopCheckpoint("retry boundary", fmt.Errorf("node %q re-entered the same Retry boundary without a new parent attempt", rc.node.id))
	}
	if le.seen == nil {
		le.seen = make(map[checkpointEntry]bool)
	}
	le.seen[key] = true
	return nil
}

func invokeCheckpointChain(chain func(*RunCtx) error, rc *RunCtx) error {
	// 与业务体/切面共用正常返回判据，也保留 panic 的失败身份。
	return invokeNode(rc, chain)
}

// 非空 confirmed 是已经可靠确认、发布并完成流安装的成功结论；调用方只复用它，
// 不再运行会重新遍历用户 error 的通用收尾。其余路径仍走完整的失败/中断收尾。
func (e *Execution) runCheckpointChain(n *Node, rc *RunCtx, chain func(*RunCtx) error) (err error, confirmed NodeFinishReason) {
	root, err := rc.openCheckpointAttempt(e.checkpoint.scope, "", 1)
	if err != nil {
		return err, ""
	}
	if root.Exhausted {
		return fmt.Errorf("pulse: checkpoint node %q already failed; start a new durable run for a new retry budget", n.id), ""
	}
	rc.checkpointAttempt = root
	rc.checkpointEntries = &checkpointEntryLedger{}
	ws := &writeSet{}
	for _, output := range root.Values {
		ref := keyRef{name: output.Key.Name, typ: output.Key.Type}
		if output.State == SlotStateSkipped {
			_ = ws.slotOf(ref).resolveSkip()
		} else {
			_ = ws.slotOf(ref).resolveValue(output.Value)
		}
	}
	rc.writes, rc.checkpointWrites = ws, ws
	rc.confirmCheckpointValues(root.Values)
	defer rc.forgetCheckpointValues()
	err = e.classifyFailure(invokeCheckpointChain(chain, rc))
	returned, failed := false, false
	err = inspectNodeError(func() error {
		result := e.finishCheckpointChain(n, rc, ws, root, err, &failed, &confirmed)
		returned = true
		return result
	})
	if !returned {
		// 实际收尾检查异常后，以不再关联原 error 的失败确认完整节点根预算。
		// 已确认的失败不重复确认；可靠钩子的不确定结果仍由树闩立即截断。
		err = inspectNodeError(func() error { return e.finishCheckpointChain(n, rc, ws, root, err, &failed, &confirmed) })
	}
	return err, confirmed
}

func (e *Execution) finishCheckpointChain(n *Node, rc *RunCtx, ws *writeSet, root CheckpointAttempt, err error, failed *bool, confirmed *NodeFinishReason) error {
	err = checkpointChainResult(rc, err)
	if failure := e.checkpointErr(); failure != nil {
		err = failure
	}
	err, reason := e.classifyResult(err)
	normal := reason == NodeCompleted || reason == NodeSkipped
	if canceled := e.contextErr(rc.ctx); normal && canceled != nil {
		// 本地清理没有形成业务失败；不再提交，也不能确认失败耗掉根预算。
		err = &executionCancellation{cause: canceled}
	}
	if isCheckpointFailure(err) || isExecutionCancellation(err) || e.contextErr(e.ctx) != nil {
		return err // 可靠失败或执行中断不再尝试新的确认。
	}
	if normal && n.sub {
		if werr := e.settleCheckpointSubStreams(n, rc, ws); werr != nil {
			return werr
		}
	}
	finishRC := rc
	if !normal {
		// 节点局部清理不能阻断真实失败确认，取门与 Finish 共用执行取消域。
		copy := *rc
		copy.ctx = e.ctx
		finishRC = &copy
	}
	unlock, lockErr := lockCheckpointStreamFinishes(finishRC)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	if normal {
		// 等操作门期间读取组可能已经失败；持门后复核，避免把旧的成功采样
		// 确认后再让 finish 从 sendErr 改判。业务体已退出，不再有本节点写入。
		outputs, _ := rc.streams.snapshot()
		for _, output := range outputs {
			if cause := output.failure(); cause != nil {
				err, reason = e.classifyResult(cause)
				normal = reason == NodeCompleted || reason == NodeSkipped
				if !normal {
					break
				}
			}
		}
	}
	// 取门后的复核可能取得新原因；取消和可靠失败仍不能落入业务失败确认。
	if isCheckpointFailure(err) || isExecutionCancellation(err) || e.contextErr(e.ctx) != nil {
		return err
	}
	if !normal {
		// 在 fail 取消执行域之前区分外部中断与最终真实失败。
		if !isCheckpointFailure(err) && e.ctx.Err() == nil {
			for _, terminal := range checkpointFinishes(rc, err) {
				if ferr := e.callCheckpoint(e.ctx, e.controlCtx, n.id, "finish stream", func(ctx context.Context) error {
					return e.checkpoint.hooks.StreamHooks.Finish(ctx, terminal)
				}); ferr != nil {
					return ferr
				}
			}
			if !*failed {
				if ferr := rc.failCheckpointAttempt(root.Scope); ferr != nil {
					return ferr
				}
				*failed = true
			}
			installCheckpointStreamFinishes(rc, err)
		}
		return err
	}
	// 普通节点保持恢复集合依赖闭合；Sub 的 In 按绑定来源核验，不整体等待入口。
	if !n.sub {
		if _, werr := awaitAll(rc, n.requires); werr != nil {
			return werr
		}
	}
	e.settleUnwritten(n, rc)
	// normal 已包含检查过的读取义务、消息失败和输出失败；成功流只需安装完成/停止，
	// 无须在可靠确认之后再检查节点的原始 skip。节点事件仍保留原 error 身份。
	terminals := checkpointFinishes(rc, nil)
	r := NodeCheckpoint{NodeID: n.id, Reason: reason, Outputs: make([]CheckpointOutput, 0, len(n.provides))}
	for _, ref := range n.provides {
		st, value := rc.readTarget(ref).snapshot()
		o := checkpointOutput(ref, st, value)
		if o.Stream != nil {
			for _, terminal := range terminals {
				if terminal.Stream == o.Stream.ID {
					o.Stream.Terminal = terminal.Terminal
				}
			}
		}
		if cerr := checkCheckpointOutput(o); cerr != nil {
			return e.stopCheckpoint("finalize output", cerr)
		}
		if cerr := checkCommitTarget(e, ws, ref, st); cerr != nil {
			return e.stopCheckpoint("publish preflight", cerr)
		}
		r.Outputs = append(r.Outputs, o)
	}
	if cerr := rc.ctx.Err(); cerr != nil {
		return cerr
	}
	if cerr := e.callCheckpoint(rc.ctx, rc.controlCtx, n.id, "commit", func(ctx context.Context) error {
		return e.checkpoint.hooks.Commit(ctx, CheckpointCommit{Site: e.site, Scope: e.checkpoint.scope, Attempt: root.Scope, Node: r, Streams: terminals})
	}); cerr != nil {
		return cerr
	}
	if cerr := ws.commit(e); cerr != nil {
		return e.stopCheckpoint("publish", cerr)
	}
	installCheckpointStreamFinishes(rc, nil)
	*confirmed = reason
	return err
}

// retryCheckpoint 使用 Store 的活跃游标，不按本次调用循环的次数重建历史身份。
// 成功的内层尝试保持可认回，直到完整节点检查点确认；写集仍只交给外层写集。
func retryCheckpoint(rc *RunCtx, next func(*RunCtx) error, attempts int, delay time.Duration, o aspectObservation) error {
	if err := rc.enterCheckpointRetry(); err != nil {
		return err
	}
	parent := rc.checkpointAttempt
	boundary := fmt.Sprintf("aspect/%d", rc.aspectIndex)
	lastIndex := 0
	for {
		attempt, err := rc.openCheckpointAttempt(parent.Scope, boundary, attempts)
		if err != nil {
			return err
		}
		if attempt.Exhausted {
			return fmt.Errorf("pulse: checkpoint Retry on node %q exhausted after %d confirmed attempts", rc.NodeID(), attempts)
		}
		previous := rc.writes
		ws := &writeSet{outer: previous}
		rc.writes, rc.checkpointAttempt = ws, attempt
		if o.obs != nil {
			rc.aspectAttempt = attempt.Index
		}
		// 新桥以真实分配标记判定；旧桥只有本次调用已经确认失败并推进时可证明是重试。
		if attempt.Index > 1 && ((attempt.Resumed != nil && !*attempt.Resumed) ||
			(attempt.Resumed == nil && lastIndex > 0 && attempt.Index > lastIndex)) {
			o.attempt(AspectRetrying, attempt, parent.Scope, nil, time.Time{})
		}
		start := time.Now()
		o.attempt(AspectAttemptStarted, attempt, parent.Scope, nil, time.Time{})
		err = invokeCheckpointChain(next, rc)
		rc.writes, rc.checkpointAttempt = previous, parent
		if failure := rc.exec.checkpointErr(); failure != nil {
			err = failure
		}
		if canceled := rc.exec.contextErr(rc.ctx); canceled != nil && (err == nil || isSkipped(err)) {
			err = &executionCancellation{cause: canceled}
		}
		if err == nil || isSkipped(err) {
			if cerr := ws.commit(rc.exec); cerr != nil {
				err = cerr
			}
			return o.attempt(AspectAttemptFinished, attempt, parent.Scope, err, start)
		}
		if isCheckpointFailure(err) || isExecutionCancellation(err) || isErrorInspectionFailure(err) || rc.exec.contextErr(rc.ctx) != nil {
			return o.attempt(AspectAttemptFinished, attempt, parent.Scope, err, start)
		}
		// 确认失败先于下一轮；可靠失败本身也作为本次尝试的失败结果报告。
		if ferr := rc.failCheckpointAttempt(attempt.Scope); ferr != nil {
			return o.attempt(AspectAttemptFinished, attempt, parent.Scope, ferr, start)
		}
		err = o.attempt(AspectAttemptFinished, attempt, parent.Scope, err, start)
		if isErrorInspectionFailure(err) || attempt.Index == attempts {
			return err
		}
		lastIndex = attempt.Index
		if werr := o.backoff(rc, attempt, parent.Scope, delay); werr != nil {
			return werr
		}
	}
}
