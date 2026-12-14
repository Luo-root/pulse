package engine

import (
	"context"
	"fmt"
	"runtime/pprof"
	"sync"
	"sync/atomic"

	"github.com/Luo-root/pulse/fault"
)

func (e *Execution) fail(err error) error {
	err, _ = e.failResult(err)
	return err
}

func (e *Execution) failResult(err error) (error, NodeFinishReason) {
	// 错误方法可以 panic 或重入 Err/Snapshot；实际归因与终态判断均在锁外保护。
	err, reason := e.classifyResult(err)
	if reason == NodeCompleted || reason == NodeSkipped {
		return err, reason
	}
	result := err
	if reason == NodeCanceled {
		// fail-fast 可能早于宿主取消传播到 e.ctx。先保存图的取消原因，节点仍返回原错。
		ctx := e.ctx
		if ctx.Err() == nil && e.hostCtx != nil {
			ctx = e.hostCtx
		}
		result = cancellationResult(ctx, err)
	}
	e.mu.Lock()
	if e.err == nil {
		e.err, e.errReason = result, reason
		e.cancel()
	}
	e.mu.Unlock()
	if e.checkpoint != nil && e.checkpoint.failure.root == e {
		e.cancelOrphanedStreamOpens()
	}
	return err, reason
}

func (e *Execution) classifyResult(err error) (error, NodeFinishReason) {
	reason := NodeFailed
	err = inspectNodeError(func() error {
		err = e.classifyFailure(err)
		reason = finishReason(err)
		return err
	})
	return err, reason
}

// 宿主取消可能尚未传到派生域。宿主 Err 也可能重入 Cancel，因此先调用它，
// 最后复核本层状态，保留本层已有的超时或取消原因。调用方不能持有状态锁。
func (e *Execution) contextErr(ctx context.Context) error {
	var hostErr error
	if e.hostCtx != nil {
		hostErr = e.hostCtx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return hostErr
}

// cancellationResult 为图级取消补充原因，保留节点错误和标准取消判据。
func cancellationResult(ctx context.Context, result error) error {
	status := ctx.Err()
	if status == nil {
		return result
	}
	if result == nil {
		result = status
	}
	if cause := context.Cause(ctx); cause != nil && cause != status {
		return &executionCancelCause{result: result, status: status, cause: cause}
	}
	return result
}

// classifyFailure 在向流读取者或可靠钩子传播前锁存归因。不能等 fail 自行
// cancel 后才判断，也不能先发布未经包装的上下文取消原因，让下游先取消整张图。
func (e *Execution) classifyFailure(err error) error {
	if err == nil {
		return nil
	}
	return inspectNodeError(func() error {
		if !isCheckpointFailure(err) && isCanceled(err) && !isExecutionCancellation(err) && e.ctx.Err() == nil {
			if e.hostCtx != nil && e.hostCtx.Err() != nil {
				return &executionCancellation{cause: err}
			}
			return &executionFailure{cause: err}
		}
		return err
	})
}

// executionFailure 只补充终态归因，不改变原始错误文本或 Is/As 链。
// 与 executionCancellation 一起保存来源，不随传播后接收方的取消状态变化。
type executionFailure struct{ cause error }

func (e *executionFailure) Error() string { return e.cause.Error() }
func (e *executionFailure) Unwrap() error { return e.cause }

// 真正的节点/父域取消也须带来源：传播到健康执行时不能被重判为独立 RPC 失败。
type executionCancellation struct{ cause error }

func (e *executionCancellation) Error() string { return e.cause.Error() }
func (e *executionCancellation) Unwrap() error { return e.cause }

// 宿主原因用于图终态诊断。父节点仍按原子图结果进行错误归因和重试决策。
type executionCancelCause struct {
	result, status, cause error
}

func (e *executionCancelCause) Error() string {
	return fmt.Sprintf("%v: %v", e.result, e.cause)
}

func (e *executionCancelCause) Unwrap() []error { return []error{e.result, e.status, e.cause} }

// acquire 占用这次运行的**有效**名额表里的一个名额（nil = 无限，直接放行）。
// 取消语义见 limiter.acquire。
func (e *Execution) acquire(ctx context.Context) error { return e.lim.acquire(ctx) }

// release 归还名额。没占过、或名额表无限，都安全。
func (e *Execution) release() { e.lim.release() }

func (e *Execution) runNode(n *Node, worker bool) {
	defer e.wg.Done()
	if r, ok := e.restored[n]; ok {
		if err := e.restoreCheckpointStreams(n); err != nil {
			err, reason := e.failResult(err)
			e.finishNode(n, reason, err)
			return
		}
		var err error
		if r.Reason == NodeSkipped {
			err = fault.NoValue()
		}
		e.finishNode(n, r.Reason, err)
		return
	}

	rc := newRunCtx(e, n, e.ctx)
	rc.worker = worker
	defer rc.Cancel()
	// Goexit 会运行 defer，但不会像 panic 那样被 recover 转成返回值。
	// 节点必须先锁存失败并取消未派发的读者，才能让本协程退出。
	returned := false
	defer func() {
		if !returned {
			e.abortNode(n, rc)
		}
	}()
	if worker {
		pprof.SetGoroutineLabels(e.ctx)
	}

	var err error
	var confirmed NodeFinishReason
	if len(e.aspects) == 0 && len(n.aspects) == 0 && e.checkpoint == nil {
		// 直达节点体的入口只有一次，省去闭包、重入记录和事件计数器。
		err = e.advanceNode(n, rc, nil)
	} else {
		err, confirmed = e.runNodeChain(n, rc)
	}
	if confirmed != "" {
		// 可靠收尾已安装写端终态。沿用已保存的结论，避免再次检查用户错误。
		e.finishNode(n, confirmed, err)
	} else {
		if err != nil && worker {
			// 业务已归还额度，用户的 Is/As/Unwrap 可以等待已收到输出的下游。
			e.dispatch.park()
			defer e.dispatch.resume()
		}
		if e.checkpoint == nil {
			err = e.classifyFailure(err)
		}
		// 流归实际写端的完整链所有，必须在切面和检查点返回后才终结。
		e.finishNodeResult(n, rc, rc.finishStreams(err))
	}
	returned = true
}

func (e *Execution) abortNode(n *Node, rc *RunCtx) {
	e.mu.Lock()
	status := e.states[e.graph.nodeIDs[n.id]].status
	e.mu.Unlock()
	if status != "" && status != NodeStatusWaiting && status != NodeStatusRunning {
		return // Finished 回调退出，节点已收尾。
	}
	err := fmt.Errorf("pulse: node %q exited without returning (runtime.Goexit)", n.id)
	if e.checkpoint != nil {
		err = e.stopCheckpoint("node exit", err)
	}
	e.finishNodeResult(n, rc, rc.finishStreams(err))
}

// 切面覆盖输入等待，重试重入时共用本节点的事件门闩。
type nodeEvents struct {
	waited atomic.Bool
	ran    atomic.Bool
}

func (e *Execution) runNodeChain(n *Node, rc *RunCtx) (error, NodeFinishReason) {
	var events nodeEvents
	chain := buildChain(append(append([]Aspect{}, e.aspects...), n.aspects...), func(next *RunCtx) (err error) {
		if err := next.beginAdvance(); err != nil {
			return err
		}
		defer func() { next.endAdvance(err) }()
		return e.advanceNode(n, next, &events)
	})
	if e.checkpoint != nil {
		return e.runCheckpointChain(n, rc, chain)
	}
	return chain(rc), ""
}

// advanceNode 是直接调用和切面推进的共同入口。只有进入业务才申请额度。
func (e *Execution) advanceNode(n *Node, rc *RunCtx, events *nodeEvents) error {
	if !rc.worker && (events == nil || events.waited.CompareAndSwap(false, true)) {
		e.recordNodeState(n, NodeStatusWaiting, nil)
		e.notify(func(o Observer) { o.OnNodeWaiting(e.site, n.id) })
	}
	// 挂载的输入门在子节点上。工作协程已在派发时核对所有输入，
	// 全跳过走原等待入口以保留跳过的键名。
	if !n.sub && !rc.worker {
		skipped, err := awaitAll(rc, n.requires)
		if err != nil {
			return err
		}
		if len(n.requires) > 0 && len(skipped) == len(n.requires) {
			return fault.NoValue(skipped...)
		}
	}
	if err := e.contextErr(rc.ctx); err != nil {
		return err
	}
	// 挂载只负责接线与等待子图，持额会阻塞子节点。
	if !n.sub {
		if err := rc.lease.acquire(rc.ctx); err != nil {
			return err
		}
		defer rc.lease.release()
	}
	if events == nil || events.ran.CompareAndSwap(false, true) {
		e.recordNodeState(n, NodeStatusRunning, nil)
		e.notify(func(o Observer) { o.OnNodeRunning(e.site, n.id) })
	}
	if n.run == nil {
		return nil
	}
	// 等待名额或执行观察回调期间宿主也可能取消。
	if err := e.contextErr(rc.ctx); err != nil {
		return err
	}
	return invokeNode(rc, n.run)
}

func (e *Execution) finishNodeResult(n *Node, rc *RunCtx, err error) {
	err, reason := e.failResult(err)
	e.settleUnwritten(n, rc)
	e.finishNode(n, reason, err)
}

// settleUnwritten 把这次运行里尚未写入、也未绑定真实来源的 Provide 收成跳过。
//
// 判据是**落地状态**，不是「这个节点写过谁」。这个差别是实的：一次失败的尝试写过 K、
// 而整份暂存被丢掉了，K 就仍然没有落地——它该以跳过收尾，而不是把下游永远吊在那条槽上
// （一句看不出病因的超时）。没有尝试边界时两种判据一一对应（写过 ⟺ 已就绪 / 已跳过），
// 所以不装 `Retry` 的节点行为逐条不变。
//
// 写入走**当前写入目标**（见 `RunCtx.writeTarget`）：有暂存就落暂存，没有就直写执行槽位。
// 于是 #307 的 Durable 模式下，「完整 Aspect 链结束、收敛全部 Provides 状态」这一步同样
// 落在节点暂存里，由检查点提交之后才发布——两层暂存是**按顺序组合**，不是互相替代
// （见 #317「与 Durable 输出提交的边界」）。
func (e *Execution) settleUnwritten(n *Node, rc *RunCtx) {
	for _, k := range n.provides {
		if rc.hasOutputSource(k) {
			continue
		}
		_ = rc.resolveOutput(k, slotSkipped, nil)
	}
}

// limiter 是一份并发名额表：同时在 Run 里干活的节点至多 cap(sem) 个。
// nil 表示无限（默认）。
//
// **名额是跨图共享的**：子图默认继承父图那一份（见 runSub 的继承点），所以
// 「一棵图树里同时有几个节点在跑」由根图声明的那一次 WithMaxRunning 决定，
// 而不是每张子图各算各的。挂子图那一步**不吃名额**——它整段都在等子图跑完，
// 占着就等于把父侧的额度锁在「等」上（实测：父子共用一份名额又不让位时，
// 限额 ≤ 嵌套深度必死锁）。
type limiter struct {
	sem chan struct{}
}

func newLimiter(n int) *limiter {
	if n <= 0 {
		return nil
	}
	return &limiter{sem: make(chan struct{}, n)}
}

// acquire 占用一个名额。nil 名额表直接放行。
//
// ctx 取消时不再排队，**拿到名额后再看一次**：「名额空出」与「取消」同时就绪时
// select 会随机挑一个分支，少了这一眼就会在取消之后仍进入 Run（实测这条路径
// 并不罕见）。留给调用方的名额不该用在一个已取消的节点上。
func (l *limiter) acquire(ctx context.Context) error {
	return l.acquireFor(ctx, nil)
}

func (l *limiter) acquireFor(ctx context.Context, owner *RunCtx) error {
	if l == nil {
		return nil
	}
	select {
	case l.sem <- struct{}{}:
	default:
		if owner != nil {
			defer owner.beginWait(WaitQuota, "")()
		}
		select {
		case l.sem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		<-l.sem // 放回名额
		return err
	}
	return nil
}

// release 归还一个名额。nil 名额表无需操作。
func (l *limiter) release() {
	if l == nil {
		return
	}
	<-l.sem
}

// capacity 是这份名额表的上限，0 表示无限。
func (l *limiter) capacity() int {
	if l == nil {
		return 0
	}
	return cap(l.sem)
}

// runLease 属于一个节点执行，Fork 共享。普通 Run 持有额度，只有显式的
// 受管等待暂时归还；恢复业务（包括取消后的 defer）之前必须取回额度。
// idle 允许同一 Retry 的下一次 advance 重新取额，不允许并发或嵌套等待。
type runLease struct {
	mu    sync.Mutex
	pool  *limiter
	owner *RunCtx // 仅开启等待跟踪时设置，Fork 共享节点身份。
	state leaseState
}

type leaseState uint8

const (
	leaseIdle leaseState = iota
	leaseAcquiring
	leaseHeld
	leaseParked
)

func (l *runLease) acquire(ctx context.Context) error {
	l.mu.Lock()
	if l.state != leaseIdle {
		l.mu.Unlock()
		return fmt.Errorf("pulse: concurrent node quota acquisition")
	}
	l.state = leaseAcquiring
	l.mu.Unlock()
	err := l.pool.acquireFor(ctx, l.owner)
	l.mu.Lock()
	if err != nil {
		l.state = leaseIdle
	} else {
		l.state = leaseHeld
	}
	l.mu.Unlock()
	return err
}

func (l *runLease) release() {
	l.mu.Lock()
	if l.state != leaseHeld {
		l.mu.Unlock()
		return
	}
	l.state = leaseIdle
	// 归还与状态切换一起完成，不能把别的 advance 的额度扣掉。
	l.pool.release()
	l.mu.Unlock()
}

func (l *runLease) park() (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch l.state {
	case leaseIdle:
		// 尚未进入 Run 或已从 Run 返回的切面没有持有名额。
		return false, nil
	case leaseHeld:
		l.state = leaseParked
		l.pool.release()
		return true, nil
	default:
		return false, fmt.Errorf("pulse: concurrent or nested managed stream wait on one RunCtx; use separate nodes for concurrent business work")
	}
}

func (l *runLease) resume(ctx context.Context) error {
	l.mu.Lock()
	if l.state != leaseParked {
		l.mu.Unlock()
		return fmt.Errorf("pulse: managed stream wait lost its quota lease")
	}
	l.state = leaseAcquiring
	l.mu.Unlock()
	err := l.pool.acquireFor(ctx, l.owner)
	l.mu.Lock()
	if err != nil {
		l.state = leaseParked
	} else {
		l.state = leaseHeld
	}
	l.mu.Unlock()
	return err
}

// WaitStream 仅在原生 select 等阻塞等待期间暂时归还本节点的业务额度。
// wait 只能等待与记录结果，不能执行业务、重入本方法或同时使用同一 RunCtx；
// 返回后（含 panic 展开）才恢复业务。Stream 的受管 Send/Receive 已自动使用它。
// Go 无法自动感知任意 I/O，也无法强制 wait 回调只做等待。
//
// 取消时仍先取回额度再返回；因此取消返回可能要等其它不协作的持额节点退出。
// 已经完成的交付保留原结果，不会因重新排队期间取消而被报告成“没有发送”。
func (rc *RunCtx) WaitStream(wait func(context.Context) error) error {
	if rc == nil || wait == nil {
		return fmt.Errorf("pulse: WaitStream requires a RunCtx and wait function")
	}
	return rc.waitStream(wait)
}

func (rc *RunCtx) waitStream(wait func(context.Context) error) error {
	if rc.lease == nil {
		return wait(rc.ctx)
	}
	parked, err := rc.lease.park()
	if err != nil {
		return err
	}
	if !parked {
		return wait(rc.ctx)
	}
	if rc.worker {
		rc.exec.dispatch.park()
		defer rc.exec.dispatch.resume()
	}
	defer func() {
		if err := rc.lease.resume(rc.ctx); err != nil {
			// 取消不许可业务在没有额度时继续。WithoutCancel 保留值，
			// 仅用于恢复已经释放的额度，不延长真正的流操作。
			if err := rc.lease.resume(context.WithoutCancel(rc.ctx)); err != nil {
				panic(err)
			}
		}
	}()
	return wait(rc.ctx)
}
