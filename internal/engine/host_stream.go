package engine

import (
	"context"
	"fmt"

	"github.com/Luo-root/pulse/fault"
)

type hostStreamCompletion interface {
	pulseWaitReadCompletion(context.Context, managedReaderID) error
}

// 只等待必需读取义务，不从消息队列取走数据，也不制造节点生命周期事件。
func (e *Execution) runHostStreamReader(ref keyRef) {
	defer e.wg.Done()
	value, err := e.slotOf(ref).wait(e.ctx)
	if isSkipped(err) {
		return
	}
	if err == nil {
		stream, ok := value.(hostStreamCompletion)
		if !ok {
			err = fmt.Errorf("pulse: host stream output %q did not provide a managed endpoint", ref.name)
		} else {
			err = stream.pulseWaitReadCompletion(e.ctx, managedReaderID{exec: e, outlet: ref.name})
		}
	}
	if err != nil {
		e.fail(err)
	}
}

func (s Stream[T]) pulseWaitReadCompletion(ctx context.Context, reader managedReaderID) error {
	if s.state == nil {
		return fmt.Errorf("pulse: host output contains an unopened stream")
	}
	if _, err := s.state.admitReader(reader, "", false); err != nil {
		return err
	}
	if err := s.state.ensureCheckpoint(ctx); err != nil {
		return err
	}
	for {
		state := s.state
		state.mu.Lock()
		err := state.err
		complete := state.stopped || (state.finished && len(state.pending) == 0)
		if err != nil || complete {
			state.mu.Unlock()
			return err
		}
		changed := state.watchLocked()
		state.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// StreamSubscription 是本次执行的一个真实宿主读取者。必须在 Start 前登记；
// 它与图内读取者参与同一条流的单读取组检查，不把输出声明当作有人消费。
// 宿主应持续 Receive 并确认，显式 Stop 截取，或 Cancel 执行；Wait 不替宿主排空。
// 与 ReadOutput 不同，订阅在运行中读取，ReadOutput 仍只读 Wait 后的普通结果。
type StreamSubscription[T any] struct {
	exec *Execution
	key  Key[Stream[T]]
}

// SubscribeStream 为本次执行登记实时读取者。键必须与已声明的受管流根出口同名同类型。
// 同一出口每次执行只能登记一次，订阅者参与同一条流的单读取组校验。
// 在 NewExecution 后、Start 前调用。执行启动后优先返回 fault.ErrGraphStarted。
// 启动前，未声明或类型不符的出口返回包装 fault.ErrUndeclared 的错误。
// 登记成功后才增加本次执行的宿主读取者。
func SubscribeStream[T any](e *Execution, key Key[Stream[T]]) (*StreamSubscription[T], error) {
	if e == nil || e.graph == nil {
		return nil, fmt.Errorf("pulse: SubscribeStream requires an execution")
	}
	ref := key.asRef()
	assemblyMu.Lock()
	defer assemblyMu.Unlock()
	e.graph.mu.Lock()
	defer e.graph.mu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.started {
		return nil, fault.ErrGraphStarted
	}
	if !e.graph.hasOutputPortLocked(ref) {
		return nil, fmt.Errorf("pulse: %s is not a declared stream output of this execution: %w", ref, fault.ErrUndeclared)
	}
	if _, exists := e.hostReaders[ref.name]; exists {
		return nil, fmt.Errorf("pulse: stream output %q already has a host subscriber", ref.name)
	}
	if e.hostReaders == nil {
		e.hostReaders = make(map[string]keyRef)
	}
	e.hostReaders[ref.name] = ref
	return &StreamSubscription[T]{exec: e, key: key}, nil
}

// 调用方持装配锁与 Graph.mu；订阅使原本可选的透传进口成为本次必需读取。
func (e *Execution) checkHostStreamInputsLocked() error {
	for _, ref := range e.graph.outPortOrder {
		name := ref.name
		if _, subscribed := e.hostReaders[name]; !subscribed {
			continue
		}
		if _, inlet := e.graph.inPorts[name]; !inlet {
			continue
		}
		if _, supplied := e.seeded[name]; !supplied {
			return fmt.Errorf("pulse: host stream output %q is a pass-through inlet with no value for this run; seed or skip-seed it before subscribing", name)
		}
	}
	return nil
}

func (e *Execution) hostStreamReads() map[string]bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	reads := make(map[string]bool, len(e.hostReaders))
	for name := range e.hostReaders {
		reads[name] = true
	}
	return reads
}

// Receive 取一条可确认交付；只有 Ack 才算本读取组处理完成。
// ctx 仅控制本次等待，取消不会自动确认消息或停止整个执行。
// 已成立的执行取消会阻止新读取；正常 Wait 收尾后仍可读取 EOF。
// 取消不撤销已经取得的交付，调用方仍须显式处置。
func (s *StreamSubscription[T]) Receive(ctx context.Context) (Delivery[T], error) {
	var zero Delivery[T]
	rc, release, err := s.readContext(ctx)
	if err != nil {
		return zero, err
	}
	defer release()
	stream, err := Get(rc, s.key)
	if err != nil {
		return zero, err
	}
	return stream.Receive(rc)
}

// Stop 明确结束本读取组，不把正常截取伪装成失败。未确认的消息不再属于
// 这个已结束读取组的义务；生产者会收到 ErrStreamStopped 并应明确结束生产。
func (s *StreamSubscription[T]) Stop(ctx context.Context) error {
	rc, release, err := s.readContext(ctx)
	if err != nil {
		return err
	}
	defer release()
	stream, err := Get(rc, s.key)
	if err != nil {
		return err
	}
	return stream.Stop(rc)
}

// 节点的读取随本层结束。宿主另有单次调用期限，且成功 Wait 后仍可读取 EOF。
func (rc *RunCtx) streamReadErr() error {
	if !rc.host {
		return rc.exec.contextErr(rc.ctx)
	}
	// 宿主采样也可能取消单次调用。最后复核本次等待，优先返回它的错误。
	execErr := rc.exec.hostStreamErr()
	if err := rc.ctx.Err(); err != nil {
		return err
	}
	return execErr
}

func (e *Execution) hostStreamErr() error {
	// 宿主的 Err 可能重入执行对象，在锁外采样。只有成功 Wait 的清理取消可以豁免。
	err := e.contextErr(e.ctx)
	if err == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.done && e.err == nil {
		return nil
	}
	return err
}

func (s *StreamSubscription[T]) readContext(ctx context.Context) (*RunCtx, func(), error) {
	if s == nil || s.exec == nil {
		return nil, nil, fmt.Errorf("pulse: nil stream subscription")
	}
	e := s.exec
	e.mu.Lock()
	started := e.started
	e.mu.Unlock()
	if !started {
		return nil, nil, fault.ErrGraphNotStarted
	}
	if interrupted := e.hostStreamErr(); interrupted != nil {
		return nil, nil, interrupted
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	// 继续转发同步采样之后的执行取消；成功 Wait 的清理取消仍保留正常 EOF。
	stop := context.AfterFunc(e.ctx, func() {
		e.mu.Lock()
		clean := e.done && e.err == nil
		e.mu.Unlock()
		if !clean {
			cancel()
		}
	})
	ref := s.key.asRef()
	rc := &RunCtx{
		exec: e,
		host: true,
		node: &Node{id: "<host>", requires: []keyRef{ref}},
		ctx:  ctx,
	}
	return rc, func() { stop(); cancel() }, nil
}
