package engine

import (
	"context"
	"fmt"
	"reflect"
	"sync"

	"github.com/Luo-root/pulse/fault"
)

// 由端点提供泛型 factory。这里只认包内标记，普通 channel 和藏在普通值里的端点
// 仍走递归拒绝；applyRestoreLocked 只建本地结构，不在装配锁内调用可靠钩子。
type checkpointStreamFactory interface {
	pulseRestoreCheckpoint(*Execution, CheckpointStreamDescriptor, *checkpointStreamCache) any
}

type checkpointEndpoint interface {
	pulseCheckpointDescriptor() *CheckpointStreamDescriptor
	pulseEnsureCheckpoint(context.Context) error
}

// 树缓存共用逻辑来源的一份端点。reference 在 Open 前累积约束（不等于授权）；
// opened 后每条新引用对已安装的权威状态核验。字段由 checkpointFailure.mu 保护。
type checkpointStreamCache struct {
	endpoint     checkpointEndpoint
	reference    CheckpointStreamDescriptor
	hasReference bool
	opened       bool
	resumed      bool
}

func checkpointStreamLogicalID(id CheckpointStreamID) CheckpointStreamID {
	id.Generation = 0 // 仅包内索引；公开流身份及交付仍保留权威代际。
	return id
}

type checkpointStream struct {
	exec       *Execution
	descriptor CheckpointStreamDescriptor
	cursor     any // 由所属 managedStream.mu 保护
	restore    bool
	request    *CheckpointStreamOpen // 实际写端先创建时的首次 Open，与恢复路径共用初始化。
	cached     *checkpointStreamCache
	initMu     sync.Mutex
	attempt    *checkpointStreamAttempt
}

// checkpointStreamAttempt is one private initialization generation. It is
// deliberately separate from the persistent stream Generation. A generation
// can be withdrawn before the hook is admitted, while the next attempt keeps
// the endpoint identity and its accumulated alias constraints.
type checkpointStreamAttempt struct {
	ready    chan struct{}
	waiters  int
	admitted bool
	closed   bool
	err      error
	stop     context.CancelFunc
}

func (e *Execution) openCheckpointStream(ctx, control context.Context, request CheckpointStreamOpen) (record CheckpointStreamRecord, err error) {
	err = e.callCheckpoint(ctx, control, "", "open stream", func(ctx context.Context) error {
		var err error
		record, err = e.checkpoint.hooks.StreamHooks.Open(ctx, request)
		if err != nil {
			return err
		}
		return checkCheckpointStreamRecord(request, record)
	})
	return record, err
}

// openManagedStreamCheckpoint 在端点发布前调用；本地模式返回 nil，仍走原实现。
func openManagedStreamCheckpoint[T any](rc *RunCtx, ref keyRef, cfg streamConfig) (*managedStream[T], error) {
	if rc.exec.checkpoint == nil {
		return nil, nil
	}
	if !rc.exec.checkpoint.hooks.StreamHooks.complete() || cfg.checkpointSource.ID == "" {
		return nil, rc.exec.stopCheckpoint("open stream", fmt.Errorf("OpenStream %q requires complete StreamHooks and WithStreamSource", ref.name))
	}
	request := CheckpointStreamOpen{Site: rc.exec.site, Scope: rc.exec.checkpoint.scope, Attempt: rc.checkpointAttempt.Scope,
		NodeID: rc.NodeID(), Key: checkpointKey(ref), Group: "default", Source: cfg.checkpointSource, Capacity: cfg.buf}
	declaration := CheckpointStreamDescriptor{
		ID:    CheckpointStreamID{Scope: request.Scope, NodeID: request.NodeID, Key: ref.name, Group: request.Group},
		Graph: request.Site.Graph, Path: request.Site.Path, Attempt: request.Attempt, Element: request.Key.Element,
		Source: request.Source, Capacity: request.Capacity,
	}
	failure := rc.exec.checkpoint.failure
	failure.mu.Lock()
	logical := checkpointStreamLogicalID(declaration.ID)
	cached := failure.streams[logical]
	var s *managedStream[T]
	var err error
	if cached != nil {
		endpoint, ok := cached.endpoint.(Stream[T])
		if !ok || !sameCheckpointStreamSource(*cached.endpoint.pulseCheckpointDescriptor(), declaration) {
			err = fmt.Errorf("OpenStream %q does not match the restored persistent source", ref.name)
		} else {
			s = endpoint.state
		}
	} else {
		cached = &checkpointStreamCache{}
		s = newManagedStream[T](cfg.buf)
		s.sourceKey = ref.name
		s.checkpoint = &checkpointStream{exec: rc.exec, descriptor: declaration, request: &request, cached: cached}
		cached.endpoint = Stream[T]{state: s}
		if failure.streams == nil {
			failure.streams = make(map[CheckpointStreamID]*checkpointStreamCache)
		}
		failure.streams[logical] = cached
	}
	failure.mu.Unlock()
	if err != nil {
		return nil, rc.exec.stopCheckpoint("open stream", err)
	}
	// 与历史别名共用一次 Open 和一次尾部安装；等待时不持树锁或状态锁。
	if err := s.ensureCheckpoint(rc.ctx); err != nil {
		return nil, rc.streams.classifyFailure(err)
	}
	return s, nil
}

// normalizeCheckpointStreamRecord 在安装前按声明类型赋值，不原地改钩子的 Pending。
// 整批成功才返回可安装记录；复制消息容器，但保留业务值的共享引用。
func normalizeCheckpointStreamRecord[T any](record CheckpointStreamRecord) (CheckpointStreamRecord, error) {
	if record.Stream.Element != reflect.TypeFor[T]() {
		return CheckpointStreamRecord{}, fmt.Errorf("checkpoint stream %q: element type does not match %s", record.Stream.ID.Key, reflect.TypeFor[T]())
	}
	record.Pending = append([]CheckpointStreamMessage(nil), record.Pending...)
	for i := range record.Pending {
		assigned, ok := valueForType(reflect.ValueOf(record.Pending[i].Value), record.Stream.Element)
		if !ok {
			return CheckpointStreamRecord{}, fmt.Errorf("checkpoint stream %q: payload type does not match %s", record.Stream.ID.Key, record.Stream.Element)
		}
		record.Pending[i].Value = assigned.Interface()
	}
	return record, nil
}

func (s *managedStream[T]) installCheckpointRecord(record CheckpointStreamRecord) error {
	record, err := normalizeCheckpointStreamRecord[T](record)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last, s.frontier, s.stopped = record.LastSequence, record.AckedThrough, record.Stream.Stopped
	for _, saved := range record.Pending {
		var value T
		if saved.Value != nil { // nil 接口元素是合法值。
			value = saved.Value.(T)
		}
		message := &managedMessage[T]{value: value, sequence: saved.Sequence}
		s.addPendingLocked(message)
		s.enqueueLocked(message)
	}
	// 持久写端终态与读取组 Stop 是独立事实；不能重新按当前 stopped 推导终态。
	if record.Stream.Terminal != "" {
		s.finished, s.terminal = true, record.Stream.Terminal
		close(s.done)
	}
	if s.stopped || (s.finished && len(s.pending) == 0) {
		s.closeQueueLocked()
	}
	s.signalLocked()
	return nil
}

func (Stream[T]) pulseRestoreCheckpoint(e *Execution, descriptor CheckpointStreamDescriptor, cached *checkpointStreamCache) any {
	e.slotsMu.Lock()
	defer e.slotsMu.Unlock()
	if endpoint, exists := e.checkpointStreams[descriptor.ID]; exists {
		return endpoint
	}
	s := newManagedStream[T](descriptor.Capacity)
	s.sourceKey = descriptor.ID.Key
	s.checkpoint = &checkpointStream{exec: e, descriptor: descriptor, restore: true, cached: cached}
	if descriptor.Terminal == StreamFailed {
		// 集成层已验证并确认来源根失败。历史别名只恢复只读失败端点，
		// 不 Open、不安装消息，也不复活生产/Ack；中间 Sub 的父链仍可处理失败。
		s.checkpoint.restore = false
		s.finish(&fault.CheckpointScopeFailure{Scope: descriptor.ID.Scope})
	}
	endpoint := Stream[T]{state: s}
	if e.checkpointStreams == nil {
		e.checkpointStreams = make(map[CheckpointStreamID]any)
	}
	e.checkpointStreams[descriptor.ID] = endpoint
	return endpoint
}

func (s Stream[T]) pulseCheckpointDescriptor() *CheckpointStreamDescriptor {
	if s.state == nil || s.state.checkpoint == nil {
		return nil
	}
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	descriptor := s.state.checkpoint.descriptor
	if s.state.finished {
		descriptor.Terminal = s.state.terminal
	}
	descriptor.Stopped = s.state.stopped
	return &descriptor
}

func (s Stream[T]) pulseEnsureCheckpoint(ctx context.Context) error {
	return s.state.ensureCheckpoint(ctx)
}

// restoreCheckpointStreams 由 restored 节点的运行分支在锁外调用，早于完成事件。
// 已完成来源不重跑；历史 active 别名与续跑写端共享尾部和进度，不代替写端终结 Done。
func (e *Execution) restoreCheckpointStreams(n *Node) error {
	for _, output := range e.restored[n].Outputs {
		if output.Stream == nil {
			continue
		}
		_, value := e.slotOf(keyRef{name: output.Key.Name, typ: output.Key.Type}).snapshot()
		endpoint, ok := value.(checkpointEndpoint)
		if !ok {
			return e.stopCheckpoint("restore stream", fmt.Errorf("restored stream %q has no local endpoint factory", output.Key.Name))
		}
		if err := endpoint.pulseEnsureCheckpoint(e.ctx); err != nil {
			// 只有等待分支返回本域的裸 ctx.Err；ready 的可靠结果保留原归因。
			// 恢复节点没有 RunCtx，须在传播给健康父执行前保存自己的取消来源。
			if err == e.ctx.Err() {
				return &executionCancellation{cause: err}
			}
			return err
		}
	}
	return nil
}

// ensureCheckpoint 必须在读取/收尾使用恢复端点之前调用，且不持流锁或 operation 门。
// 恢复别名和实际写端共用一次 Open；active 来源保留 Done，真正写端结束后才开放 EOF。
// ctx 只管当前调用者等待；不能改用根或端点创建者的域，否则跨执行取消会被误归因。
func (s *managedStream[T]) ensureCheckpoint(ctx context.Context) error {
	checkpoint := s.checkpoint
	if checkpoint == nil || (!checkpoint.restore && checkpoint.request == nil) {
		return nil
	}
	root := checkpoint.exec.checkpoint.failure.root
	attempt, start, err := checkpoint.joinOpen(root, ctx.Err())
	if attempt == nil {
		return err
	}
	if start {
		go s.runCheckpointOpen(root, attempt)
	}

	// 已经发布的结果优先。只有本次等待退出时才返回调用方的裸取消。
	select {
	case <-attempt.ready:
		err = attempt.err
	default:
		select {
		case <-attempt.ready:
			err = attempt.err
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	checkpoint.releaseOpen(root, attempt, err)
	return err
}

// joinOpen 与根 Wait 的封口在 root.mu 下排序。已完成的缓存仍可读取。
// 创建代际的调用方拥有派发权，派发前先登记可靠工作。
func (c *checkpointStream) joinOpen(root *Execution, canceled error) (attempt *checkpointStreamAttempt, start bool, err error) {
	root.mu.Lock()
	defer root.mu.Unlock()
	c.initMu.Lock()
	defer c.initMu.Unlock()

	if c.attempt != nil && c.attempt.closed {
		return nil, false, c.attempt.err
	}
	if root.streamClosing {
		return nil, false, fmt.Errorf("pulse: stream initialization after execution completion")
	}
	if canceled != nil {
		return nil, false, canceled
	}
	if c.attempt != nil {
		c.attempt.waiters++
		return c.attempt, false, nil
	}
	c.attempt = &checkpointStreamAttempt{ready: make(chan struct{}), waiters: 1}
	root.streamWork.Add(1)
	return c.attempt, true, nil
}

func (c *checkpointStream) releaseOpen(root *Execution, attempt *checkpointStreamAttempt, err error) {
	businessCanceled := root.ctx.Err() != nil
	root.mu.Lock()
	c.initMu.Lock()
	attempt.waiters--
	if attempt.waiters == 0 && !attempt.admitted && !attempt.closed {
		c.attempt = nil
		attempt.err, attempt.closed = err, true
		close(attempt.ready)
	}
	var stop context.CancelFunc
	if root.streamClosing && businessCanceled {
		stop = attempt.takeOrphanedOpenCancel()
	}
	c.initMu.Unlock()
	root.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// takeOrphanedOpenCancel is called with the endpoint lock held, after root
// admission is sealed and the root business context is canceled.
func (a *checkpointStreamAttempt) takeOrphanedOpenCancel() context.CancelFunc {
	if a.waiters != 0 || a.stop == nil {
		return nil
	}
	stop := a.stop
	a.stop = nil
	return stop
}

func (s *managedStream[T]) runCheckpointOpen(root *Execution, attempt *checkpointStreamAttempt) {
	defer root.streamWork.Done()
	control, cancel := context.WithCancel(root.controlCtx)
	businessCanceled := root.ctx.Err() != nil
	checkpoint := s.checkpoint
	root.mu.Lock()
	checkpoint.initMu.Lock()
	if checkpoint.attempt != attempt {
		// 撤回已发布旧代际结果。这个 worker 只结算自己的工作登记。
		checkpoint.initMu.Unlock()
		root.mu.Unlock()
		cancel()
		return
	}
	attempt.admitted, attempt.stop = true, cancel
	stopImmediately := root.streamClosing && businessCanceled && attempt.waiters == 0
	if stopImmediately {
		attempt.stop = nil
	}
	if root.streamOpens == nil {
		root.streamOpens = make(map[*checkpointStream]*checkpointStreamAttempt)
	}
	root.streamOpens[checkpoint] = attempt
	checkpoint.initMu.Unlock()
	root.mu.Unlock()
	if stopImmediately {
		cancel()
	} else {
		defer cancel()
	}

	var result error
	returned := false
	defer func() {
		if !returned {
			// Hook 可通过 Goexit 离开，callCheckpoint 已锁存可靠失败。
			result = checkpoint.exec.checkpointErr()
		}
		root.mu.Lock()
		checkpoint.initMu.Lock()
		attempt.err, attempt.closed, attempt.stop = result, true, nil
		close(attempt.ready)
		delete(root.streamOpens, checkpoint)
		checkpoint.initMu.Unlock()
		root.mu.Unlock()
	}()
	result = s.initializeCheckpoint(root.ctx, control)
	returned = true
}

func (s *managedStream[T]) initializeCheckpoint(ctx, control context.Context) error {
	checkpoint := s.checkpoint
	descriptor := checkpoint.descriptor
	site := checkpoint.exec.site
	site.Graph, site.Path = descriptor.Graph, descriptor.Path
	request := CheckpointStreamOpen{Site: site, Scope: descriptor.ID.Scope, Attempt: descriptor.Attempt,
		NodeID: descriptor.ID.NodeID, Key: CheckpointKey{Name: descriptor.ID.Key, Type: reflect.TypeFor[Stream[T]](), Element: descriptor.Element},
		Group: descriptor.ID.Group, Source: descriptor.Source, Capacity: descriptor.Capacity, Restore: &descriptor}
	if checkpoint.request != nil {
		request = *checkpoint.request
	}
	record, err := checkpoint.exec.openCheckpointStream(ctx, control, request)
	if err == nil {
		failure := checkpoint.exec.checkpoint.failure
		err = func() error {
			failure.mu.Lock()
			defer failure.mu.Unlock()
			if checkpoint.cached != nil && checkpoint.cached.hasReference {
				if err := checkCheckpointStreamReference(record.Stream, checkpoint.cached.reference, record.Resumed); err != nil {
					return err
				}
			}
			s.mu.Lock()
			checkpoint.descriptor, checkpoint.cursor = record.Stream, record.Cursor
			s.mu.Unlock()
			if err := s.installCheckpointRecord(record); err != nil {
				return err
			}
			if checkpoint.cached != nil {
				checkpoint.cached.opened, checkpoint.cached.resumed = true, record.Resumed
			}
			return nil
		}()
		if err != nil {
			err = checkpoint.exec.stopCheckpoint("restore stream", err)
		}
	}
	return err
}
