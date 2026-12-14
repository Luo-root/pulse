package engine

import (
	"context"
	"fmt"

	"github.com/Luo-root/pulse/fault"
)

// Delivery 是一条消息的当前交付。Sequence 从 1 起，Nack 重投保留原序号。
// 复制 Delivery 共享同一确认凭据；修改 Value / Sequence 不会改写引擎的消息身份。
type Delivery[T any] struct {
	Value    T
	Sequence uint64
	ack      *managedAck[T]
}

type managedDeliveryState uint8

const (
	deliveryActive managedDeliveryState = iota
	deliveryAcknowledged
	deliveryExpired
)

type managedMessage[T any] struct {
	value      T
	sequence   uint64
	current    *managedAck[T]
	prev, next *managedMessage[T] // 按序号排列的未确认消息；Nack 不改变此链。
}

type managedAck[T any] struct {
	stream            *managedStream[T]
	message           *managedMessage[T]
	state             managedDeliveryState // 受 stream.mu 保护
	owner             managedReaderID
	rc                *RunCtx // 读取者的额度账；宿主等待上下文不控制后续显式确认。
	inMessageCallback bool    // 受 stream.mu 保护，在消息回调期间保留输入的确认权。
	confirming        bool    // 受 stream.mu 保护，手动 Ack 已开始确认当前交付。
}

// enqueueLocked 总在途不超过通道容量；Nack 重投沿用原在途义务。
// 所以这次发送一定有位置，不等待，也不会新增一份消息保留。
func (s *managedStream[T]) enqueueLocked(message *managedMessage[T]) {
	ack := &managedAck[T]{stream: s, message: message, owner: s.nativeOwner, rc: s.nativeCtx}
	message.current = ack
	s.queue <- Delivery[T]{Value: message.value, Sequence: message.sequence, ack: ack}
}

// Ack 确认本次有效交付并释放一个在途位置；重复 Ack 幂等成功。
// 已 Nack / Stop 的旧交付返回 ErrDeliveryExpired，不影响后来那次交付。
// HandleMessage 回调执行期间，当前输入由消息处理流程负责确认，手动 Ack 返回错误。
// 可靠模式先同步确认，再推进本地前沿；钩子不在流状态锁中运行。
func (d Delivery[T]) Ack() error {
	if d.ack == nil {
		return fmt.Errorf("pulse: Ack: zero stream delivery")
	}
	ack, s := d.ack, d.ack.stream
	s.mu.Lock()
	if ack.inMessageCallback {
		s.mu.Unlock()
		return fmt.Errorf("pulse: Ack: input confirmation belongs to the active HandleMessage callback")
	}
	if ack.state == deliveryAcknowledged {
		s.mu.Unlock()
		return nil
	}
	active := ack.activeLocked()
	// 本地显式确认不受取消限制。持状态锁时只尝试取门，遇到竞争先释放锁，
	// 让等待路径照常归还额度并在取门后复核交付。
	if active && s.checkpoint == nil && s.operation.tryLock() {
		ack.confirmMessageLocked()
		s.mu.Unlock()
		s.operation.unlock()
		return nil
	}
	rc := ack.operationContextLocked()
	s.mu.Unlock()
	if !active {
		return fault.ErrDeliveryExpired
	}
	if s.checkpoint != nil && rc != nil && rc.host {
		if !rc.exec.beginStreamWork() {
			s.mu.Lock()
			acknowledged := ack.state == deliveryAcknowledged
			s.mu.Unlock()
			if acknowledged {
				return nil
			}
			return fmt.Errorf("pulse: Ack: execution has completed")
		}
		defer rc.exec.streamWork.Done()
	}
	if err := s.operation.lock(rc); err != nil {
		return err
	}
	defer s.operation.unlock()
	s.mu.Lock()
	if ack.inMessageCallback {
		s.mu.Unlock()
		return fmt.Errorf("pulse: Ack: input confirmation belongs to the active HandleMessage callback")
	}
	if ack.state == deliveryAcknowledged {
		s.mu.Unlock()
		return nil
	}
	active = ack.activeLocked()
	if active {
		ack.confirming = true
	}
	s.mu.Unlock()
	if !active {
		return fault.ErrDeliveryExpired
	}
	defer func() {
		s.mu.Lock()
		ack.confirming = false
		s.mu.Unlock()
	}()
	if err := ack.checkpointAck(rc); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ack.confirmMessageLocked()
	return nil
}

// Nack 作废本次交付，立即把同一条消息重新排入同一读取组。
// 它不释放容量、不推进确认前沿，也不等待一个已经由自己占据的容量位置。
func (d Delivery[T]) Nack() error {
	if d.ack == nil {
		return fmt.Errorf("pulse: Nack: zero stream delivery")
	}
	ack, s := d.ack, d.ack.stream
	s.mu.Lock()
	rc := ack.operationContextLocked()
	s.mu.Unlock()
	if err := s.operation.lock(rc); err != nil {
		return err
	}
	defer s.operation.unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !ack.activeLocked() {
		return fault.ErrDeliveryExpired
	}
	ack.state = deliveryExpired
	s.enqueueLocked(ack.message)
	s.signalLocked()
	return nil
}

func (a *managedAck[T]) activeLocked() bool {
	return a.state == deliveryActive && a.message.current == a &&
		a.stream.pending[a.message.sequence] == a.message
}

func (a *managedAck[T]) messageChangedLocked() <-chan struct{} { return a.stream.watchLocked() }

func (a *managedAck[T]) messageLock() streamLock { return a.stream.streamLock() }

func (a *managedAck[T]) beginMessageCallback(rc *RunCtx) error {
	s := a.stream
	if err := rc.exec.contextErr(rc.ctx); err != nil {
		return err
	}
	// 只协调同一交付。此流的其他发送和确认可以与回调并行。
	s.mu.Lock()
	defer s.mu.Unlock()
	if !a.activeLocked() {
		return fault.ErrDeliveryExpired
	}
	if a.confirming {
		return fmt.Errorf("pulse: HandleMessage: input delivery is being acknowledged")
	}
	if a.inMessageCallback {
		return fmt.Errorf("pulse: HandleMessage: input delivery already has an active callback")
	}
	a.inMessageCallback = true
	return nil
}

func (a *managedAck[T]) endMessageCallback() {
	a.stream.mu.Lock()
	a.inMessageCallback = false
	a.stream.mu.Unlock()
}

func (a *managedAck[T]) operationContextLocked() *RunCtx {
	if a.rc == nil {
		return nil
	}
	copy := *a.rc
	if copy.host {
		copy.ctx = copy.exec.ctx
	}
	if a.stream.checkpoint == nil {
		// 显式确认与取消不自动确认是两件事；本地交付仍可由业务明确处置。
		copy.ctx = context.WithoutCancel(copy.ctx)
	}
	return &copy
}

func (d Delivery[T]) claim(owner managedReaderID, contexts ...*RunCtx) bool {
	if d.ack == nil {
		return false
	}
	s := d.ack.stream
	s.mu.Lock()
	defer s.mu.Unlock()
	if !d.ack.activeLocked() {
		return false
	}
	d.ack.owner = owner
	if len(contexts) != 0 {
		d.ack.rc = contexts[0]
	}
	return true
}

func (d Delivery[T]) active() bool {
	if d.ack == nil {
		return false
	}
	s := d.ack.stream
	s.mu.Lock()
	defer s.mu.Unlock()
	return d.ack.activeLocked()
}

// addPendingLocked 按已接纳序号追加；普通发送、消息批次和已校验的恢复记录
// 都按严格递增序号安装。链只保留当前未确认消息，空间受在途容量限制。
func (s *managedStream[T]) addPendingLocked(message *managedMessage[T]) {
	message.prev = s.pendingTail
	if s.pendingTail == nil {
		s.pendingHead = message
	} else {
		s.pendingTail.next = message
	}
	s.pendingTail = message
	s.pending[message.sequence] = message
}

// 与 Delivery.Ack 相同的连续前沿规则；本方法仅在交付和全部输出都预检成功后调用。
func (a *managedAck[T]) confirmMessageLocked() {
	s, message := a.stream, a.message
	a.state = deliveryAcknowledged
	delete(s.pending, message.sequence)
	if message.prev == nil {
		s.pendingHead = message.next
	} else {
		message.prev.next = message.next
	}
	if message.next == nil {
		s.pendingTail = message.prev
	} else {
		message.next.prev = message.prev
	}
	message.prev, message.next = nil, nil
	var zero T
	message.value = zero
	// 最早未确认消息之前都已确认。O(1) 找到前沿，不重扫 pending，
	// 也不逐个遍历稀疏恢复记录里的已确认大区间；不计算 last+1，避免序号溢出。
	s.frontier = s.last
	if s.pendingHead != nil {
		s.frontier = s.pendingHead.sequence - 1
	}
	if s.finished && len(s.pending) == 0 {
		s.closeQueueLocked()
	}
	s.signalLocked()
}
