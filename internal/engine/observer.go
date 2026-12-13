package engine

import (
	"context"
	"fmt"
	"time"
)

// NodeFinishReason 是 NodeFinished / GraphFinished 的终止原因。
//
// 图级只会出现三个：completed / failed / canceled——「跳过」是节点级的事实
// （一次运行不会因为某些节点跳过就整体跳过）。
type NodeFinishReason string

const (
	// NodeCompleted：Run 正常返回。返回后仍未写的 Provides 会被自动跳过，
	// 那不算失败。
	NodeCompleted NodeFinishReason = "completed"
	// NodeSkipped：全部 Requires 都以跳过到达，或节点/切面返回正常跳过
	// （如 NoValue 或 *SkipError）。输入只要有一条值就进入 Run，到几个收几个。
	// 单独 Skip 某条输出后返回 nil 仍是 NodeCompleted；可靠提交失败仍是失败。
	NodeSkipped NodeFinishReason = "skipped"
	// NodeFailed：节点返回了真实错误——含 panic 被转成的错误，以及
	// Timeout 切面的节点超时。
	NodeFailed NodeFinishReason = "failed"
	// NodeCanceled：这一轮被别人拆掉了——首错取消整图、父 ctx 被取消或
	// 截止时间到期、排队等名额期间被取消。独立 RPC 的 context 错误在执行域仍
	// 有效时属于 NodeFailed；归因在引擎自行取消前锁存，判据见 isCanceled。
	NodeCanceled NodeFinishReason = "canceled"
)

// 观测 Attrs 键契约（归属 pulse 层）：字段语义的知识留在事实归属包，
// 折叠适配（observe.NewRecordObserver）只消费不定义——「同一出口 ≠
// Record 变万能袋」。
//
// key 约定 <组件>.<字段> 点分，各组件独立 key 空间互不冲突。
const (
	// AttrNode 是产生生命周期事件的节点 ID。
	AttrNode = "pulse.node"
	// AttrGraph 是产生生命周期事件的图 ID（New 的 graphID）：不同业务
	// 用不同图组装（node 可跨图复用），多图共用 scope 时区分所属图。
	AttrGraph = "pulse.graph"
	// AttrPath 是产生生命周期事件的**嵌套层级路径**：不透明字符串，`/` 连接
	// 各层（每一层是子图在它父图里的那个节点 id），**层级由出口自行拆分**——
	// 引擎不提供结构化树，也不定义「第几段」的语义。
	//
	// 值与 `Site.Path` 同源同格式（根图 `""`、一层 `"step1"`、再深
	// `"step1/inner"`）：出口直接从回调拿到的 `Site` 里读，不必再按层建出口。
	// 根图的记录**不写**这个 key（`Attrs` 是「有才有」，空串会让「根」与
	// 「忘了传」长得一样）。
	//
	// 与 AttrGraph / AttrExecution 的分工：`pulse.graph` 是**你起的图 id**（定义身份），
	// `pulse.path` 是**挂载位置**（同一张子图挂两处就是两条 path），
	// `pulse.execution` 是**这一次运行**（同一位置跑两次是两个执行）。
	AttrPath = "pulse.path"
	// AttrExecution 是产生生命周期事件的**本次运行身份**（`Site.Execution`）：
	// 同一张图跑两次是两个不同的值。并发跑同一张图时，只靠 graph + path
	// 两份记录会合并成一份——归因要靠它分开。
	//
	// 它只在**运行期**的出口上有值：静态出口（`Topology`）只有定义身份。
	AttrExecution = "pulse.execution"
)

// Observer 观察单次运行：图级两条 + 每个节点三条。
// 默认无观察者（空操作）。实现必须并发安全：节点回调在各自的节点 goroutine
// 上，图回调在 Start / Wait 的调用方 goroutine 上。panic / error 不得升格为
// 节点失败（由 Execution 吞掉）。
//
// 每条回调带一个 `Site`：定义身份（`New` 的 graphID）+ 本次运行身份 + 挂载位置。
// 实现侧无需从构造参数另行携带——多图、同一张图多跑几次，归因都不漂移
// （同一张图跑两次各是一个执行，见 `Site.Execution`）。
//
// 次数契约（冻结面）：
//
//   - 图级（E0）：GraphStarted ≤ 1、GraphFinished ≤ 1；
//   - 节点级（E1）：Waiting ≤ 1、Running ≤ 1、Finished = 1，
//     Retry 多次 attempt 不重复打 Waiting/Running。
//
// 时序：GraphStarted 在提交**任何**节点 goroutine 之前发出，GraphFinished 在
// **全部**节点终止之后发出——一段完整的观测里，图的两条天然把节点事件夹在中间。
// 并发 / 重复 `Wait` 都在 GraphFinished 那一发返回之后才返回（任何一个 Wait
// 返回时，本轮的收尾都已经在出口落地）。
//
// 图级两条在 `Start` / `Wait` 的调用路径上同步执行——所以**别在回调里调同一个
// 执行的 `Start` / `Wait`**：那是同一个 goroutine 等自己，会死等。
type Observer interface {
	// OnGraphStarted 在这次运行通过启动校验、开始提交节点时发出一次。
	// 校验失败与重复 Start 都到不了这里（那时这次运行没有启动）。
	OnGraphStarted(site Site)
	// OnGraphFinished 在 Wait 返回前发出一次：reason 是运行终态（图只会是
	// completed / failed / canceled），err 是最终结果（即 Execution.Err()）；
	// 可靠模式优先保留该执行收尾时已锁存的树级可靠首错。
	// 只 Start 不 Wait 的宿主收不到它；重复 Wait 不重复发。
	OnGraphFinished(site Site, reason NodeFinishReason, err error)
	OnNodeWaiting(site Site, nodeID string)
	OnNodeRunning(site Site, nodeID string)
	OnNodeFinished(site Site, nodeID string, reason NodeFinishReason, err error)
}

// Site 是「谁在哪里」——一次回调、一次运行都靠它说位置。
//
// 它是**稳定的位置视图**，只描述定义身份、本次运行身份与挂载位置，**不带任何 Key 的值**：
// 「绕开声明权限去读值」在这条路上没有入口（需要值的集成走各自类型校验过的出口）。
//
// 三处出口共用同一份位置记号，且必须逐字一致：`Topology().Graph.Path`（静态全树）、
// `Observer` 回调里的 `Site.Path`（运行期）、以及后续的快照（一次运行的进度）。
// 路径格式是契约：根图 `""`、一层子图是那一步的节点 id（`"step"`）、再深一层
// `"step/inner"`，用 `/` 连接——子图挂载节点 id 里不许出现 `/` 就是为了让它两两可分。
//
// `Execution` 为空串表示「不在运行中」：静态出口（`Topology`）只有定义身份。
type Site struct {
	// Graph 是定义身份（`New` 的 graphID）。
	Graph string
	// Execution 是**本次运行**的身份，对每个执行实例唯一。同一张定义跑两次
	// 得到两个不同的值——观测记录靠它把两次运行分开（否则同位置的两份记录会合并）。
	Execution string
	// Path 是挂载位置：根图 `""`、一层子图 `"step"`、再深 `"step/inner"`。
	Path string
}

// String 是给人看的写法（日志与报错用），不是身份本身。
func (s Site) String() string {
	path := s.Path
	if path == "" {
		path = "<root>"
	}
	if s.Execution == "" {
		return fmt.Sprintf("graph %q at %s", s.Graph, path)
	}
	return fmt.Sprintf("execution %q (graph %q) at %s", s.Execution, s.Graph, path)
}

// ObserverFunc 把五条回调及可选切面回调收成一个结构；只填要用的字段。
type ObserverFunc struct {
	Aspect        func(AspectEvent)
	GraphStarted  func(site Site)
	GraphFinished func(site Site, reason NodeFinishReason, err error)
	Waiting       func(site Site, nodeID string)
	Running       func(site Site, nodeID string)
	Finished      func(site Site, nodeID string, reason NodeFinishReason, err error)
}

// OnGraphStarted 实现 Observer。
func (o ObserverFunc) OnGraphStarted(site Site) {
	if o.GraphStarted != nil {
		o.GraphStarted(site)
	}
}

// OnGraphFinished 实现 Observer。
func (o ObserverFunc) OnGraphFinished(site Site, reason NodeFinishReason, err error) {
	if o.GraphFinished != nil {
		o.GraphFinished(site, reason, err)
	}
}

// OnNodeWaiting 实现 Observer。
func (o ObserverFunc) OnNodeWaiting(site Site, nodeID string) {
	if o.Waiting != nil {
		o.Waiting(site, nodeID)
	}
}

// OnNodeRunning 实现 Observer。
func (o ObserverFunc) OnNodeRunning(site Site, nodeID string) {
	if o.Running != nil {
		o.Running(site, nodeID)
	}
}

// OnNodeFinished 实现 Observer。
func (o ObserverFunc) OnNodeFinished(site Site, nodeID string, reason NodeFinishReason, err error) {
	if o.Finished != nil {
		o.Finished(site, nodeID, reason, err)
	}
}

// OnAspectEvent 实现可选 AspectObserver；不影响五个生命周期回调。
func (o ObserverFunc) OnAspectEvent(event AspectEvent) {
	if o.Aspect != nil {
		o.Aspect(event)
	}
}

// MultiObserver 按序扇出；nil 成员跳过。
//
// **成员的 panic 被隔离在它自己那一格**：前面的观察者抛 panic，不会让后面的
// 观察者收不到这条事件——扇出的全部意义就是「组合多个出口」（例如宿主自己的
// observer 与 observe.NewRecordObserver），一个坏掉把邻居一起带走是最坏的结果。
// 引擎侧的 notify 另有一层兜底，保证 panic 不升格为节点失败。
type MultiObserver []Observer

// OnGraphStarted 实现 Observer。
func (m MultiObserver) OnGraphStarted(site Site) {
	for _, o := range m {
		if o != nil {
			callSafely(func() { o.OnGraphStarted(site) })
		}
	}
}

// OnGraphFinished 实现 Observer。
func (m MultiObserver) OnGraphFinished(site Site, reason NodeFinishReason, err error) {
	for _, o := range m {
		if o != nil {
			callSafely(func() { o.OnGraphFinished(site, reason, err) })
		}
	}
}

// OnNodeWaiting 实现 Observer。
func (m MultiObserver) OnNodeWaiting(site Site, nodeID string) {
	for _, o := range m {
		if o != nil {
			callSafely(func() { o.OnNodeWaiting(site, nodeID) })
		}
	}
}

// OnNodeRunning 实现 Observer。
func (m MultiObserver) OnNodeRunning(site Site, nodeID string) {
	for _, o := range m {
		if o != nil {
			callSafely(func() { o.OnNodeRunning(site, nodeID) })
		}
	}
}

// OnNodeFinished 实现 Observer。
func (m MultiObserver) OnNodeFinished(site Site, nodeID string, reason NodeFinishReason, err error) {
	for _, o := range m {
		if o != nil {
			callSafely(func() { o.OnNodeFinished(site, nodeID, reason, err) })
		}
	}
}

// OnAspectEvent 仅扇出给实现了可选接口的成员，每个成员独立隔离 panic。
func (m MultiObserver) OnAspectEvent(event AspectEvent) {
	for _, o := range m {
		if extra, ok := o.(AspectObserver); ok {
			callSafely(func() { extra.OnAspectEvent(event) })
		}
	}
}

// callSafely 跑一个扇出成员的调用，把它抛出的 panic 限制在这一格内。
func callSafely(fn func()) {
	defer func() { _ = recover() }()
	fn()
}

// WithObserver 声明这张**定义**的默认观察者；后写覆盖前写（单槽）。
// 需要多个时用 MultiObserver 组合后再传入。
//
// 它是**默认值**：某一次运行可以用 `WithExecObserver` 覆盖（见 ExecOption），
// 子图没自己声明时会继承父执行环境的出口。
func WithObserver(o Observer) Option {
	return func(g *Graph) { g.observer = o }
}

// notify 调用本次运行的观察者并吞掉 panic，避免只读接口边界变成节点失败。
func (e *Execution) notify(fn func(Observer)) {
	if e == nil || fn == nil {
		return
	}
	obs := e.observer
	if obs == nil {
		return
	}
	defer func() { _ = recover() }() // 只读接口边界：panic 静默，不升格为节点失败
	fn(obs)
}

// AspectObserver 是可选的切面事实出口。通过 WithObserver / WithExecObserver 安装的
// Observer 实现它即可接收；不增加原五回调的次数。与 Observer 一样须并发安全、快速返回，
// 不得在回调里等待本次执行结束；panic 被隔离。回调在引擎状态锁外执行。
type AspectObserver interface {
	OnAspectEvent(AspectEvent)
}

// AspectKind 区分内置控制事实与显式登记的自定义切面。
type AspectKind string

const (
	AspectRetry   AspectKind = "retry"
	AspectTimeout AspectKind = "timeout"
	AspectCustom  AspectKind = "custom"
)

// AspectPhase 是实际控制点，不从节点最终结果反推内部历史。
type AspectPhase string

const (
	AspectStarted         AspectPhase = "started"
	AspectFinished        AspectPhase = "finished"
	AspectAttemptStarted  AspectPhase = "attempt_started"
	AspectAttemptFinished AspectPhase = "attempt_finished"
	// AspectRetrying 只在实际分配下一次尝试后报告；首次尝试或认回活跃尝试不发。
	AspectRetrying        AspectPhase = "retry"
	AspectBackoffStarted  AspectPhase = "backoff_started"
	AspectBackoffFinished AspectPhase = "backoff_finished"
	// AspectDeadline 表示本层 Timeout 的计时器确实到期，不表示内层已经退出。
	AspectDeadline AspectPhase = "deadline"
)

// AttemptOrigin 是本次 OpenAttempt 的事实；unknown 表示旧桥没有提供标记。
// 编号大于 1 不等于本进程刚分配了重试，不能据此把 resumed 当成 new。
type AttemptOrigin string

const (
	AttemptNew     AttemptOrigin = "new"
	AttemptResumed AttemptOrigin = "resumed"
	AttemptUnknown AttemptOrigin = "unknown"
)

// AspectEvent 是一次切面控制事实的值视图，不含业务值。
// Boundary 在 (Site.Execution, NodeID) 内唯一；每次进入切面分配一次，嵌套重入不复用。
// ParentBoundary + ParentAttempt 关联直接外层切面及它的当前尝试，0 表示没有该维度。
// Scope / ParentScope 仅检查点 Retry 非空，直接来自桥的持久游标；Boundary 不是持久身份。
// 完整恢复节点不进入切面，故不补发历史事件。消息级尝试不使用本事件。
type AspectEvent struct {
	Site           Site
	NodeID         string
	Kind           AspectKind
	Name           string // 仅 NamedAspect 的显式名称；内置切面留空。
	Boundary       uint64
	ParentBoundary uint64
	ParentAttempt  int
	Attempt        int // Retry 的真实编号（包括首次），其他切面为 0。
	Limit          int // Retry 的总上限，包括首次。
	Phase          AspectPhase
	Reason         NodeFinishReason // 仅 finished、attempt_finished、backoff_finished 有值。
	Err            error            // 正常 skip 为 nil，可靠失败和 panic 保留错误。
	Time           time.Time
	Duration       time.Duration // 本次调用/尝试/等待已经观测到的耗时，不包含恢复前历史。
	Delay          time.Duration // 配置的退避时间；仅 backoff 事件。
	Timeout        time.Duration // 本层 Timeout 配置值。
	Scope          string
	ParentScope    string
	Origin         AttemptOrigin // 仅 Retry 的尝试/重试/退避事件。
}

// 切面事实的 Attrs 键归属 Core；observe 仅消费这些事实，不扩 Record。
const (
	AttrAspect         = "pulse.aspect"
	AttrAspectName     = "pulse.aspect.name"
	AttrBoundary       = "pulse.aspect.boundary"
	AttrParentBoundary = "pulse.aspect.parent_boundary"
	AttrParentAttempt  = "pulse.aspect.parent_attempt"
	AttrAttempt        = "pulse.attempt"
	AttrAttemptLimit   = "pulse.attempt.limit"
	AttrAttemptOrigin  = "pulse.attempt.origin"
	AttrAttemptScope   = "pulse.attempt.scope"
	AttrParentScope    = "pulse.attempt.parent_scope"
	AttrAspectPhase    = "pulse.aspect.phase"
	AttrRetryDelay     = "pulse.retry.delay_ns"
	AttrTimeout        = "pulse.timeout.duration_ns"
)

type aspectObservation struct {
	rc      *RunCtx
	obs     AspectObserver
	base    AspectEvent
	start   time.Time
	pending *aspectPendingAttempt
}

// 只有已报告进入、尚未报告结束的尝试需要异常收尾。每个 Retry 边界独有。
type aspectPendingAttempt struct {
	attempt CheckpointAttempt
	parent  string
	start   time.Time
	active  bool
}

func beginAspect(rc *RunCtx, kind AspectKind, name string, limit int) (aspectObservation, *RunCtx) {
	obs, ok := rc.exec.observer.(AspectObserver)
	if !ok {
		return aspectObservation{}, rc
	}
	cp := *rc
	id := rc.advance.aspectSeq.Add(1)
	cp.aspectBoundary, cp.aspectAttempt = id, 0
	o := aspectObservation{rc: &cp, obs: obs, start: time.Now(), base: AspectEvent{
		Site: rc.Site(), NodeID: rc.NodeID(), Kind: kind, Name: name, Limit: limit,
		Boundary: id, ParentBoundary: rc.aspectBoundary, ParentAttempt: rc.aspectAttempt,
	}}
	if kind == AspectRetry {
		o.pending = &aspectPendingAttempt{}
	}
	return o, &cp
}

// run 先经过节点原有的异常保护，再报告终态。切面自己的错误归类也可能 panic，
// 不能在尚未赋值的命名返回值上 defer 一条 completed；观察开关不改变业务结果。
// 内置控制层的 next 已就地隔离业务 panic；剩余异常来自控制层自身，
// 必须在发生处断开故障 error。NamedAspect 仍用 run 保留业务 panic(error) 的身份。
func (o aspectObservation) runControl(rc *RunCtx, run func(*RunCtx) error) error {
	return o.run(rc, func(rc *RunCtx) error {
		return inspectNodeError(func() error { return run(rc) })
	})
}

func (o aspectObservation) run(rc *RunCtx, run func(*RunCtx) error) error {
	err := invokeNode(rc, run)
	if p := o.pending; p != nil && p.active {
		err = o.attempt(AspectAttemptFinished, p.attempt, p.parent, err, p.start)
	}
	return o.finish(err)
}

func (o aspectObservation) emit(event AspectEvent) error {
	if o.obs == nil {
		return event.Err
	}
	e := o.base
	e.Phase, e.Attempt = event.Phase, event.Attempt
	e.Scope, e.ParentScope, e.Origin = event.Scope, event.ParentScope, event.Origin
	e.Duration, e.Delay, e.Timeout = event.Duration, event.Delay, event.Timeout
	e.Time = time.Now()
	// 错误归因属于引擎控制逻辑；异常必须变成隔离失败，不能和只读回调的 panic 一起丢掉。
	err := inspectNodeError(func() error {
		switch e.Phase {
		case AspectFinished, AspectAttemptFinished, AspectBackoffFinished:
			e.Reason = finishReason(event.Err)
			// 本层 Cancel 也可能只是业务返回后的清理，不能据此把独立 RPC 失败降为取消。
			// 执行域取消、外层控制时限实际到期或已锁存的取消来源才足以保留 canceled；
			// DeadlineExceeded 不会被后续清理 Cancel 覆盖。
			if e.Reason == NodeCanceled && o.rc.exec.contextErr(o.rc.exec.ctx) == nil &&
				o.rc.ctx.Err() != context.DeadlineExceeded && !isExecutionCancellation(event.Err) {
				e.Reason = NodeFailed
			}
		}
		return event.Err
	})
	if failure, ok := err.(*nodePanicError); ok && failure != nil && failure.inspection {
		e.Reason = NodeFailed
	}
	e.Err = err
	if e.Reason == NodeSkipped {
		e.Err = nil
	}
	callSafely(func() { o.obs.OnAspectEvent(e) })
	return err
}

func (o aspectObservation) finish(err error) error {
	return o.emit(AspectEvent{Phase: AspectFinished, Err: err, Duration: time.Since(o.start), Timeout: o.base.Timeout})
}

func (o aspectObservation) attempt(phase AspectPhase, a CheckpointAttempt, parent string, err error, start time.Time) error {
	if p := o.pending; p != nil {
		switch phase {
		case AspectAttemptStarted:
			*p = aspectPendingAttempt{attempt: a, parent: parent, start: time.Now(), active: true}
		case AspectAttemptFinished:
			p.active = false
		}
	}
	origin := AttemptUnknown
	if a.Resumed != nil {
		origin = AttemptNew
		if *a.Resumed {
			origin = AttemptResumed
		}
	}
	e := AspectEvent{Phase: phase, Attempt: a.Index, Scope: a.Scope, ParentScope: parent, Origin: origin, Err: err}
	if !start.IsZero() {
		e.Duration = time.Since(start)
	}
	return o.emit(e)
}

func (o aspectObservation) backoff(rc *RunCtx, a CheckpointAttempt, parent string, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	start := time.Now()
	// 延迟与尝试身份同源，但等待结束不是下一次分配成功的承诺。
	origin := AttemptUnknown
	if a.Resumed != nil {
		origin = AttemptNew
		if *a.Resumed {
			origin = AttemptResumed
		}
	}
	e := AspectEvent{Phase: AspectBackoffStarted, Attempt: a.Index, Scope: a.Scope, ParentScope: parent, Origin: origin, Delay: delay}
	o.emit(e)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	end := rc.beginWait(WaitRetry, "node")
	var err error
	select {
	case <-timer.C:
	case <-rc.ctx.Done():
		err = rc.ctx.Err()
	}
	end()
	e.Phase, e.Err, e.Duration = AspectBackoffFinished, err, time.Since(start)
	return o.emit(e)
}

// NamedAspect 显式登记自定义切面的名字并记录进出。它不猜函数名，也不声称知道
// 自定义切面内部的重试/审批原因；这些事实仍由拥有它们的业务代码报告。
// name 必须非空，aspect 必须非 nil，否则构造时 panic。
func NamedAspect(name string, aspect Aspect) Aspect {
	if name == "" || aspect == nil {
		panic("pulse: NamedAspect requires a name and an aspect")
	}
	return func(rc *RunCtx, next func(*RunCtx) error) error {
		o, inner := beginAspect(rc, AspectCustom, name, 0)
		o.emit(AspectEvent{Phase: AspectStarted})
		return o.run(inner, func(rc *RunCtx) error { return aspect(rc, next) })
	}
}
