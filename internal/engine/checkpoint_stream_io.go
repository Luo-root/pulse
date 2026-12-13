package engine

import (
	"context"
	"fmt"
	"reflect"
)

// sendCheckpointValue 由 Send/SendAt 共用；钩子在流锁外，确认前不改序号、不入队。
// 写端串行；并发 Ack 只释放容量，不会抢走已经预检的位置。Stop 的可靠记录与本地
// 退出可能发生在确认之后，此时消息已经接纳，按显式 Stop 清理而不伪装发送失败。
func (w *StreamWriter[T]) sendCheckpointValue(value T, cursor any) error {
	if err := checkManagedRunCtx(w.rc, "Send"); err != nil {
		return w.recordFailure(err)
	}
	s := w.state
	if err := checkCheckpointPayload(reflect.TypeFor[T](), value); err != nil {
		return s.checkpoint.exec.stopCheckpoint("append stream", err)
	}
	if err := checkCheckpointCursor(cursor); err != nil {
		return s.checkpoint.exec.stopCheckpoint("append stream", err)
	}
	for {
		if err := w.rc.Context().Err(); err != nil {
			return w.recordFailure(err)
		}
		s.mu.Lock()
		changed, err := s.checkpointSendReadyLocked()
		s.mu.Unlock()
		if err != nil {
			return w.recordFailure(err)
		}
		if changed != nil {
			if err := waitMessageCapacity(w.rc, changed, s.sourceKey); err != nil {
				return w.recordFailure(err)
			}
			continue
		}
		// 等待操作门会让出额度，不能持流锁，也不能占着门等 Ack 释放容量。
		if err := s.operation.lock(w.rc); err != nil {
			return w.recordFailure(err)
		}
		s.mu.Lock()
		changed, err = s.checkpointSendReadyLocked()
		if canceled := w.rc.Context().Err(); canceled != nil {
			err = canceled
		}
		if changed != nil || err != nil {
			s.mu.Unlock()
			s.operation.unlock()
			if err != nil {
				return w.recordFailure(err)
			}
			if err := waitMessageCapacity(w.rc, changed, s.sourceKey); err != nil {
				return w.recordFailure(err)
			}
			continue
		}
		sequence, checkpoint := s.last+1, s.checkpoint
		append := CheckpointStreamAppend{Site: w.rc.exec.site, Attempt: checkpoint.descriptor.Attempt,
			Stream: checkpoint.descriptor.ID, Message: CheckpointStreamMessage{Sequence: sequence, Value: value}, Cursor: cursor}
		s.mu.Unlock()
		if err := w.rc.exec.callCheckpoint(w.rc.ctx, w.rc.controlCtx, w.rc.NodeID(), "append stream", func(ctx context.Context) error {
			return w.rc.exec.checkpoint.hooks.StreamHooks.Append(ctx, append)
		}); err != nil {
			s.operation.unlock()
			return err
		}
		s.mu.Lock()
		s.last, checkpoint.cursor = sequence, cursor
		message := &managedMessage[T]{value: value, sequence: sequence}
		s.addPendingLocked(message)
		s.enqueueLocked(message)
		s.mu.Unlock()
		s.operation.unlock()
		return nil
	}
}

func (s *managedStream[T]) checkpointSendReadyLocked() (<-chan struct{}, error) {
	if status, cause := s.sendStatusLocked(); status != streamSendAllowed {
		return nil, status.sendError(cause)
	}
	if s.last == ^uint64(0) {
		return nil, fmt.Errorf("pulse: Send: message sequence exhausted")
	}
	if len(s.pending) >= s.capacity {
		return s.watchLocked(), nil
	}
	return nil, nil
}

func (a *managedAck[T]) checkpointAcknowledgement() CheckpointStreamAcknowledgement {
	return CheckpointStreamAcknowledgement{Stream: a.stream.checkpoint.descriptor.ID, Sequence: a.message.sequence}
}

// checkpointAck 与 checkpointStop 只执行可靠边界，不改本地确认状态。调用者必须先核验
// 当前交付并排斥其并发 Nack/Stop，锁外调用，确认后再做原有本地状态变更。
func (a *managedAck[T]) checkpointAck(rc *RunCtx) error {
	checkpoint := a.stream.checkpoint
	if checkpoint == nil {
		return nil
	}
	ctx, control := checkpointActorContexts(rc, checkpoint)
	if err := ctx.Err(); err != nil {
		return err
	}
	e := checkpoint.exec
	return e.commitCheckpointMessage(ctx, control, CheckpointMessageCommit{Site: e.site, Scope: checkpoint.descriptor.ID.Scope,
		Inputs: []CheckpointStreamAcknowledgement{a.checkpointAcknowledgement()}})
}

func (s *managedStream[T]) checkpointStop(rc *RunCtx) error {
	if s.checkpoint == nil {
		return nil
	}
	checkpoint := s.checkpoint
	ctx, control := checkpointActorContexts(rc, checkpoint)
	if err := ctx.Err(); err != nil {
		return err
	}
	return checkpoint.exec.commitCheckpointMessage(ctx, control, CheckpointMessageCommit{Site: checkpoint.exec.site,
		Scope: checkpoint.descriptor.ID.Scope, Stops: []CheckpointStreamID{checkpoint.descriptor.ID}})
}

// 来源子执行的成功 Wait 会正常取消其 ctx，不能用它阻断父侧尾部确认。
// 宿主 Receive 的 RunCtx 只管理一次等待，返回时即取消；其交付确认使用执行 ctx。
func checkpointActorContexts(rc *RunCtx, checkpoint *checkpointStream) (context.Context, context.Context) {
	if rc != nil && rc.exec != nil {
		if rc.host {
			return rc.exec.ctx, rc.exec.controlCtx
		}
		return rc.ctx, rc.controlCtx
	}
	root := checkpoint.exec.checkpoint.failure.root
	return root.ctx, root.controlCtx
}

func (s *managedStream[T]) checkpointFinish(err error) (CheckpointStreamFinish, bool) {
	if s.checkpoint == nil {
		return CheckpointStreamFinish{}, false
	}
	// 业务 Unwrap 可读取流快照；错误链分类不进入流状态锁。
	terminal := StreamCompleted
	switch {
	case isCanceled(err):
		terminal = StreamCanceled
	case err != nil && !isSkipped(err):
		terminal = StreamFailed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if terminal == StreamCompleted && s.stopped {
		terminal = StreamStopped
	}
	checkpoint := s.checkpoint
	return CheckpointStreamFinish{Site: checkpoint.exec.site, Attempt: checkpoint.descriptor.Attempt,
		Stream: checkpoint.descriptor.ID, Terminal: terminal, LastSequence: s.last, Cursor: checkpoint.cursor}, true
}

// lockCheckpointStreamFinishes 与消息事务按状态锁地址取同一组操作门。
// 完整链从终态取样直到可靠确认、本地安装都持门；Stop 只能在整段之前或之后发生。
func lockCheckpointStreamFinishes(rc *RunCtx) (func(), error) {
	outputs, _ := rc.streams.snapshot()
	if len(outputs) == 0 {
		return func() {}, nil
	}
	locks := make(streamLocks, 0, len(outputs))
	for _, output := range outputs {
		if stream, ok := output.(interface{ streamLock() streamLock }); ok {
			locks = append(locks, stream.streamLock())
		}
	}
	locks = locks.ordered()
	if err := locks.lockOperations(rc); err != nil {
		return nil, err
	}
	return locks.unlockOperations, nil
}

// installCheckpointStreamFinishes 在完整链确认之后、释放操作门之前安装写端终态。
// 外层 finishStreams 随后仍做原有收尾，端点的 finish 按已安装事实幂等。
func installCheckpointStreamFinishes(rc *RunCtx, err error) {
	outputs, _ := rc.streams.snapshot()
	for _, output := range outputs {
		output.finish(err)
	}
}

func checkpointFinishes(rc *RunCtx, err error) []CheckpointStreamFinish {
	outputs, _ := rc.streams.snapshot()
	var records []CheckpointStreamFinish
	for _, output := range outputs {
		if stream, ok := output.(interface {
			checkpointFinish(error) (CheckpointStreamFinish, bool)
		}); ok {
			if finish, present := stream.checkpointFinish(err); present {
				finish.Site = rc.exec.site // 缓存可能由历史别名创建，写端归属始终取实际拥有者。
				records = append(records, finish)
			}
		}
	}
	return records
}

// checkpointChainResult 先确定完整链及读取义务的结论，不开放写端终态。
// finishStreams 在可靠确认后做本地收尾；重复读取退出检查按端点幂等。
func checkpointChainResult(rc *RunCtx, err error) error {
	if rc.streams == nil {
		return err
	}
	err = rc.streams.classifyFailure(err)
	outputs, operationErr := rc.streams.snapshot()
	if err == nil || isSkipped(err) {
		if operationErr != nil {
			err = rc.streams.classifyFailure(operationErr)
		}
		for _, output := range outputs {
			if cause := output.failure(); cause != nil && (err == nil || isSkipped(err)) {
				err = rc.streams.classifyFailure(cause)
			}
		}
	}
	return rc.finishStreamReaders(err)
}
