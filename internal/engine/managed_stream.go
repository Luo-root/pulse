package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"

	"github.com/Luo-root/pulse/fault"
)

// 仅包内的组合读取使用；分支变化后重新判断是否仍有读取义务。
var errStreamReceiveInterrupted = errors.New("pulse: stream receive interrupted by branch change")

// StreamTerminal 是实际生产节点完整链的终态；空值表示生产尚未结束。
type StreamTerminal string

const (
	StreamCompleted StreamTerminal = "completed"
	StreamFailed    StreamTerminal = "failed"
	StreamCanceled  StreamTerminal = "canceled"
	StreamStopped   StreamTerminal = "stopped"
)

// StreamSnapshot 是一眼取得的流事实副本，不包含业务值。
// Stopped 表示读取组已退出，与生产完整链是否结束分别记录。
// AckedThrough 只跨过连续确认的消息，Stop 清理义务不会把消息算作确认。
type StreamSnapshot struct {
	Terminal     StreamTerminal
	Err          error
	LastSequence uint64
	AckedThrough uint64
	InFlight     int
	Stopped      bool
}

// Stream 是一次执行里的受管流端点，以 Key[Stream[T]] 声明和传递。
// 值复制共享同一读取组；FanOut 的多个 worker 竞争读取，不隐式广播。
// 即使经不同 Key 取得同一端点，运行时也会拒绝独立读取组。
// T 中的指针、slice、map 等引用共享业务值，不做深复制。
// 零值未打开，Receive、Messages、Stop 会返回具体错误。
type Stream[T any] struct {
	state *managedStream[T]
}

func (Stream[T]) pulseStreamElement() reflect.Type { return reflect.TypeFor[T]() }

// StreamWriter 绑定打开它的 RunCtx，写入仍属于该节点的完整执行链。
// 不要把写端留到节点返回后的 goroutine；同一 RunCtx（含 Fork）的 I/O 串行使用。
type StreamWriter[T any] struct {
	state *managedStream[T]
	rc    *RunCtx
}

type managedStream[T any] struct {
	mu          sync.Mutex
	operation   streamOperation
	checkpoint  *checkpointStream
	sourceKey   string
	queue       chan Delivery[T]
	changed     chan struct{}
	teeChanged  chan<- struct{} // 仅 Tee 拥有的写端设置，与 changed 共用状态锁。
	done        chan struct{}
	capacity    int
	pending     map[uint64]*managedMessage[T]
	pendingHead *managedMessage[T]
	pendingTail *managedMessage[T]
	last        uint64
	frontier    uint64
	finished    bool
	closed      bool
	stopped     bool
	terminal    StreamTerminal
	err         error
	sendErr     error
	readerErr   error
	readers     map[managedReaderID]bool // false = 尚未退出；成员含尚未开始的同组 worker
	firstReader managedReaderID
	nativeOwner managedReaderID
	nativeCtx   *RunCtx
}

func newManagedStream[T any](capacity int) *managedStream[T] {
	return &managedStream[T]{
		queue:    make(chan Delivery[T], capacity),
		done:     make(chan struct{}),
		capacity: capacity,
		pending:  make(map[uint64]*managedMessage[T]),
	}
}

type managedReaderID struct {
	exec   *Execution
	node   string
	outlet string
}

func (id managedReaderID) String() string {
	if id.outlet != "" {
		return fmt.Sprintf("host output %q in %s", id.outlet, id.exec.site)
	}
	return fmt.Sprintf("node %q in %s", id.node, id.exec.site)
}

func (rc *RunCtx) managedReaderID() managedReaderID {
	if rc.host {
		return managedReaderID{exec: rc.exec, outlet: rc.node.requires[0].name}
	}
	return managedReaderID{exec: rc.exec, node: rc.NodeID()}
}

// OpenStream 发布一个受管端点。每个输出只能打开一次。
// WithBuffer 控制总在途量（已排队 + 已读取未确认）；未给正缓冲时上限为 1。
// 普通整节点 Retry 的写暂存不能包含流 I/O，拒绝发生在发布前。
// 检查点完整链的外帧经增量协议发布端点；普通值仍在完整链确认后发布。
// 切面属于打开它的 NewNode；WithStreamAspects 仅用于流节点构造糖，在此被拒绝。
func OpenStream[T any](rc *RunCtx, key Key[Stream[T]], opts ...StreamOption) (*StreamWriter[T], error) {
	if err := checkManagedRunCtx(rc, "OpenStream"); err != nil {
		return nil, err
	}
	ref := key.asRef()
	if err := rc.must(ref, true); err != nil {
		return nil, err
	}
	if err := rc.exec.contextErr(rc.ctx); err != nil {
		return nil, err
	}
	if rc.exec.slotOf(ref).hasSourceOrArrival() {
		return nil, fmt.Errorf("pulse: OpenStream %q: output already has a source or has arrived; a stream has one writer: %w", ref.name, fault.ErrConflict)
	}
	cfg := newStreamConfig(opts)
	if len(cfg.aspects) != 0 {
		return nil, fmt.Errorf("pulse: OpenStream: WithStreamAspects configures stream node constructors; attach aspects to the owning NewNode")
	}
	if len(cfg.messageOptions) != 0 {
		return nil, fmt.Errorf("pulse: OpenStream: WithMessageHandling configures managed consumer constructors; call HandleMessage for a NewNode")
	}
	if cfg.buf <= 0 {
		cfg.buf = 1
	}
	state, err := openManagedStreamCheckpoint[T](rc, ref, cfg)
	if err != nil {
		return nil, err
	}
	if state == nil {
		state = newManagedStream[T](cfg.buf)
		state.sourceKey = ref.name
	}
	// 端点的早发布由增量流协议确认，普通值仍留在完整链写暂存里。
	if err := rc.exec.slotOf(ref).resolveValue(Stream[T]{state: state}); err != nil {
		return nil, err
	}
	rc.streams.add(state)
	return &StreamWriter[T]{state: state, rc: rc}, nil
}

// Send 成功只表示消息已被接纳；Receive 不确认消息，Ack 才释放容量。
// 满载等待通过 RunCtx 的受管等待临时让出额度，业务代码继续前重新取得。
// 显式 Stop 返回 ErrStreamStopped，其他错误不被转换成正常停止。
func (w *StreamWriter[T]) Send(value T) error {
	if w == nil || w.state == nil {
		return fmt.Errorf("pulse: Send: unopened stream writer")
	}
	if staged, err := stageMessageValue(w.rc, w.state, value); staged {
		return err
	}
	if err := checkManagedRunCtx(w.rc, "Send"); err != nil {
		return w.recordFailure(err)
	}
	if w.state.checkpoint != nil {
		return w.sendCheckpointValue(value, nil)
	}
	for {
		if err := w.rc.exec.contextErr(w.rc.ctx); err != nil {
			return w.recordFailure(err)
		}
		s := w.state
		s.mu.Lock()
		if status, cause := s.sendStatusLocked(); status != streamSendAllowed {
			s.mu.Unlock()
			return status.sendError(cause)
		}
		if len(s.pending) < s.capacity {
			if s.last == ^uint64(0) {
				s.mu.Unlock()
				return w.recordFailure(fmt.Errorf("pulse: Send: message sequence exhausted"))
			}
			s.last++
			message := &managedMessage[T]{value: value, sequence: s.last}
			s.addPendingLocked(message)
			s.enqueueLocked(message)
			s.mu.Unlock()
			// 接纳已发生，之后的取消不能把它改报为“没有发送”。
			return nil
		}
		changed := s.watchLocked()
		s.mu.Unlock()
		if err := waitMessageCapacity(w.rc, changed, s.sourceKey); err != nil {
			return w.recordFailure(err)
		}
	}
}

type streamSendStatus uint8

const (
	streamSendAllowed streamSendStatus = iota
	streamSendStopped
	streamSendRejected
)

// sendStatusLocked 在持有 s.mu 时依次检查读取失败、Stop 和生产终态。
// Stop 状态附带生产端的错误，供 Tee 判断能否略过这一路。
func (s *managedStream[T]) sendStatusLocked() (streamSendStatus, error) {
	switch {
	case s.readerErr != nil:
		return streamSendRejected, s.readerErr
	case s.stopped:
		return streamSendStopped, s.err
	case s.finished:
		return streamSendRejected, s.err
	default:
		return streamSendAllowed, nil
	}
}

// sendError 将持锁时判定的写端状态转换为 Send 的返回错误。
func (status streamSendStatus) sendError(cause error) error {
	if status == streamSendStopped {
		return fault.ErrStreamStopped
	}
	if status == streamSendRejected && cause == nil {
		return fmt.Errorf("pulse: Send: production already finished")
	}
	return cause
}

// Receive 取得当前读取组的一次交付。成功后由调用方 Ack 或 Nack。
// 取消只打断尚未完成的等待，不确认消息。取得交付后即保留成功，
// 包括恢复额度期间取消；调用方可明确 Nack，不能将已取得改报成未取得。
// 仅生产正常结束且义务已确认，或显式 Stop 后返回精确的 io.EOF。
// 生产失败若恰为 io.EOF，返回包装后的错误，errors.Is 仍可追溯原因。
func (s Stream[T]) Receive(rc *RunCtx) (Delivery[T], error) {
	return s.receive(rc, nil)
}

func (s Stream[T]) receive(rc *RunCtx, branchChanged <-chan struct{}) (Delivery[T], error) {
	var delivery Delivery[T]
	if err := s.checkReader(rc, "Receive"); err != nil {
		return delivery, err
	}
	owner, _, err := s.state.registerReader(rc)
	if err != nil {
		return delivery, err
	}
	for {
		if err := rc.streamReadErr(); err != nil {
			return delivery, s.state.receiveError(err)
		}
		var ok, received bool
		var changed <-chan struct{}
		// 队列、失败和下一次通知同眼采样，避免失败发生在检查后、入睡前。
		// 已排队的交付仍优先；生产结束后也允许显式 Nack 沿原队列重投。
		s.state.mu.Lock()
		select {
		case delivery, ok = <-s.state.queue:
			received = true
		default:
			if err := s.state.err; err != nil {
				s.state.mu.Unlock()
				return Delivery[T]{}, managedReceiveFailure(err)
			}
			changed = s.state.watchLocked()
		}
		s.state.mu.Unlock()
		var err error
		if !received {
			err = rc.waitStream(func(ctx context.Context) error {
				defer rc.beginWait(WaitStreamMessage, s.state.sourceKey)()
				select {
				case delivery, ok = <-s.state.queue:
					received = true
					return nil
				case <-changed:
					return nil
				case <-branchChanged:
					return errStreamReceiveInterrupted
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		}
		if err != nil {
			return Delivery[T]{}, s.state.receiveError(err)
		}
		if !received {
			continue // 正常完成且仍有未确认消息时继续等 Ack / Nack。
		}
		if !ok {
			return Delivery[T]{}, s.state.receiveError(io.EOF)
		}
		// Stop 可以与原生 channel 的读取相遇；已作废的交付不能再交给业务。
		if delivery.claim(owner, rc) {
			return delivery, nil
		}
	}
}

// Messages 返回与 Receive 相同的原生通道，没有转发 goroutine。
// 该视图不自动让出业务额度。自写 select 的等待用 rc.WaitStream 包住；
// 回调只等待，取得交付后回到回调外执行业务并 Ack / Nack。
// 通道关闭后读取 Snapshot.Err 判断生产结论，关闭本身不代表成功。
// 原生竞争读取无法登记交付属于哪个 worker，多 worker 的 FanOut 请用 Receive。
func (s Stream[T]) Messages(rc *RunCtx) (<-chan Delivery[T], error) {
	if err := s.checkReader(rc, "Messages"); err != nil {
		return nil, err
	}
	owner, readers, err := s.state.registerReader(rc)
	if err != nil {
		return nil, err
	}
	if readers > 1 {
		return nil, fmt.Errorf("pulse: Messages cannot track delivery ownership for competing FanOut workers; use Receive")
	}
	if err := rc.exec.contextErr(rc.ctx); err != nil {
		return nil, s.state.receiveError(err)
	}
	s.state.mu.Lock()
	s.state.nativeOwner, s.state.nativeCtx = owner, rc
	for _, message := range s.state.pending {
		message.current.owner, message.current.rc = owner, rc
	}
	s.state.mu.Unlock()
	return s.state.queue, nil
}

// Stop 显式结束整个读取组，作废未确认交付并唤醒满载的 Send。
// 它不把清理过的消息算成 Ack，也不把生产完整链的其他错误变成正常结束。
// 实际写端可停止自己打开的流，不计为一个读取者。
func (s Stream[T]) Stop(rc *RunCtx) error {
	if err := s.checkReader(rc, "Stop"); err != nil {
		return err
	}
	state := s.state
	if !rc.streams.ownsOutput(state) {
		if _, _, err := state.registerReader(rc); err != nil {
			return err
		}
	}
	state.mu.Lock()
	if checkpoint := state.checkpoint; checkpoint != nil && checkpoint.descriptor.Terminal == StreamFailed {
		err := state.err
		state.mu.Unlock()
		return err // 恢复的只读失败端点不能因清理 Stop 发出可靠写。
	}
	stopped := state.stopped
	state.mu.Unlock()
	if stopped {
		return nil // 已停止读取组的重复 Stop 不再产生可靠写。
	}
	if state.checkpoint != nil && rc.host {
		if !rc.exec.beginStreamWork() {
			state.mu.Lock()
			stopped = state.stopped
			state.mu.Unlock()
			if stopped {
				return nil
			}
			return fmt.Errorf("pulse: Stop: execution has completed")
		}
		defer rc.exec.streamWork.Done()
	}
	if err := state.operation.lock(rc); err != nil {
		return err
	}
	defer state.operation.unlock()
	state.mu.Lock()
	if state.stopped {
		state.mu.Unlock()
		return nil
	}
	state.mu.Unlock()
	// 等待操作门时可能发生取消。已有的 Stop 幂等返回，新操作在清理交付前复核。
	if err := rc.streamReadErr(); err != nil {
		return err
	}
	if err := state.checkpointStop(rc); err != nil {
		return err
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	state.stopped = true
	for sequence, message := range state.pending {
		message.current.state = deliveryExpired
		var zero T
		message.value = zero
		message.prev, message.next = nil, nil
		delete(state.pending, sequence)
	}
	state.pendingHead, state.pendingTail = nil, nil
	for {
		select {
		case _, ok := <-state.queue:
			if !ok {
				state.signalLocked()
				return nil
			}
		default:
			state.closeQueueLocked()
			state.signalLocked()
			return nil
		}
	}
}

// Snapshot 返回生产结论和交付进度副本；零端点的 Err 说明尚未打开。
func (s Stream[T]) Snapshot() StreamSnapshot {
	if s.state == nil {
		return StreamSnapshot{Err: fmt.Errorf("pulse: Snapshot: unopened stream")}
	}
	state := s.state
	state.mu.Lock()
	defer state.mu.Unlock()
	return StreamSnapshot{
		Terminal:     state.terminal,
		Err:          state.err,
		LastSequence: state.last,
		AckedThrough: state.frontier,
		InFlight:     len(state.pending),
		Stopped:      state.stopped,
	}
}

// Done 在实际生产节点的完整链结束后关闭；与消息是否已经确认分别记录。
// 零端点返回 nil。生产正常结束时本地 RunCtx 清理取消不会撤销已接纳消息。
func (s Stream[T]) Done() <-chan struct{} {
	if s.state == nil {
		return nil
	}
	return s.state.done
}

func checkManagedRunCtx(rc *RunCtx, operation string) error {
	if rc == nil || rc.exec == nil || rc.node == nil || rc.ctx == nil {
		return fmt.Errorf("pulse: %s: a node RunCtx is required", operation)
	}
	if rc.message != nil {
		return fmt.Errorf("pulse: %s on node %q: cannot open, receive, expose or stop a stream inside a message attempt", operation, rc.NodeID())
	}
	if rc.writes != nil && (rc.exec.checkpoint == nil || rc.writes != rc.checkpointWrites) {
		return fmt.Errorf("pulse: %s on node %q: managed stream I/O cannot run inside a per-attempt write set "+
			"(ordinary whole-node Retry or checkpoint staging); use an explicit message attempt instead", operation, rc.NodeID())
	}
	return nil
}

func (s Stream[T]) checkReader(rc *RunCtx, operation string) error {
	if s.state == nil {
		return fmt.Errorf("pulse: %s: unopened stream", operation)
	}
	if err := checkManagedRunCtx(rc, operation); err != nil {
		return err
	}
	// 挂载接线可改键名，权限依本 RunCtx 声明的真实槽来源判断；
	// 不能凭名字放行别次 Execution 的同名端点。
	for _, keys := range [][]keyRef{rc.node.requires, rc.node.provides} {
		for _, ref := range keys {
			if ref.typ != reflect.TypeFor[Stream[T]]() {
				continue
			}
			st, raw := rc.exec.slotOf(ref).snapshot()
			if endpoint, ok := raw.(Stream[T]); st == slotReady && ok && endpoint.state == s.state {
				return rc.streams.classifyFailure(s.state.ensureCheckpoint(rc.Context()))
			}
		}
	}
	return fmt.Errorf("pulse: %s on node %q: stream is not a declared endpoint of this execution: %w", operation, rc.NodeID(), fault.ErrUndeclared)
}

func (s *managedStream[T]) registerReader(rc *RunCtx) (managedReaderID, int, error) {
	id := rc.managedReaderID()
	count, err := s.admitReader(id, rc.node.compete, false)
	if err != nil {
		if rc.host {
			rc.exec.fail(err)
		} else if rc.streams != nil {
			rc.streams.failOperation(err)
		}
	}
	return id, count, err
}

// admitReader 首次登记时固定本端点的读取组；后续操作只查其成员，不重扫定义。
func (s *managedStream[T]) admitReader(id managedReaderID, compete string, finishing bool) (int, error) {
	s.mu.Lock()
	if s.readers != nil {
		count, err := s.checkReaderGroupLocked(id, finishing)
		s.mu.Unlock()
		return count, err
	}
	s.mu.Unlock()
	members := []managedReaderID{id}
	if compete != "" {
		id.exec.graph.mu.Lock()
		for _, node := range id.exec.graph.nodes {
			// 已恢复节点只报告 Finished，不再执行读取或收尾，不能登记成仍会接手的成员。
			// restored 按本次 Execution 的节点指针核验，其他挂载的同名 worker 不受影响。
			if _, restored := id.exec.restored[node]; restored {
				continue
			}
			if node.compete == compete && node.id != id.node {
				members = append(members, managedReaderID{exec: id.exec, node: node.id})
			}
		}
		id.exec.graph.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readers == nil {
		s.firstReader = id
		s.readers = make(map[managedReaderID]bool, len(members))
		for _, member := range members {
			s.readers[member] = false
		}
	}
	return s.checkReaderGroupLocked(id, finishing)
}

func (s *managedStream[T]) checkReaderGroupLocked(id managedReaderID, finishing bool) (int, error) {
	exited, member := s.readers[id]
	if !member {
		return len(s.readers), fmt.Errorf("pulse: managed stream %q has independent readers %s and %s; use TeeStream to broadcast or one FanOut group to compete",
			s.sourceKey, s.firstReader, id)
	}
	if exited && !finishing {
		return len(s.readers), fmt.Errorf("pulse: stream reader %q has already finished", id.node)
	}
	return len(s.readers), nil
}

// pulseReaderFinished 由完整读取节点链收尾调用，不与用户 Run 并发。
// 同一端点的多个别名会重复到这里，退出账以执行和节点身份幂等。
func (s Stream[T]) pulseReaderFinished(rc *RunCtx, err error) error {
	if s.state == nil {
		return fmt.Errorf("pulse: reader %q finished with an unopened stream", rc.NodeID())
	}
	state := s.state
	// 错误分类可能通过业务 Unwrap 读取同一流；在进入状态锁和操作门前完成。
	err = rc.streams.classifyFailure(err)
	normal := err == nil || isSkipped(err)
	// 恢复槽位先发布本地端点，权威 Open 可能仍在进行。成功/正常跳过必须先
	// 认回生产终态和未确认尾部；失败不等恢复，也不持状态锁或 operation 门等待。
	if normal {
		if restoreErr := state.ensureCheckpoint(rc.Context()); restoreErr != nil {
			return rc.streams.classifyFailure(restoreErr)
		}
	}
	id := rc.managedReaderID()
	if _, err := state.admitReader(id, rc.node.compete, true); err != nil {
		return err
	}
	if operationErr := state.operation.lock(rc); operationErr != nil {
		if !normal {
			return nil // 执行已失败/取消，保留原始原因和未确认记录。
		}
		return rc.streams.classifyFailure(operationErr)
	}
	defer state.operation.unlock()
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.readers[id] {
		return nil
	}
	state.readers[id] = true
	remaining := false
	for _, exited := range state.readers {
		remaining = remaining || !exited
	}
	if remaining {
		for _, message := range state.pending {
			if message.current.owner == id && message.current.activeLocked() {
				message.current.state = deliveryExpired
				state.enqueueLocked(message)
			}
		}
		return nil
	}
	if state.stopped || state.err != nil || (state.finished && len(state.pending) == 0) {
		return nil
	}
	cause := state.sendErr
	if cause == nil && !normal {
		cause = err
	}
	if cause == nil {
		cause = fmt.Errorf("pulse: stream reading group finished at node %q without fulfilling its reading obligations "+
			"(production finished=%t, unacknowledged=%d); continue to Receive and Ack until EOF or explicitly Stop", id.node, state.finished, len(state.pending))
	}
	// err 已在锁外归因，sendErr 也在首次记录时归因；新建的义务错误始终是失败。
	state.readerErr = cause
	if state.sendErr == nil {
		state.sendErr = cause
	}
	state.signalLocked()
	return cause
}

// watchLocked 在判定需要等待的同一把锁内登记，所有等待者共享下一次状态变化。
func (s *managedStream[T]) watchLocked() <-chan struct{} {
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

func (s *managedStream[T]) signalLocked() {
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
	// 槽中已有通知时，Tee 会在下一轮一起重读所有分支状态。
	if s.teeChanged != nil {
		select {
		case s.teeChanged <- struct{}{}:
		default:
		}
	}
}

func (s *managedStream[T]) closeQueueLocked() {
	if !s.closed {
		s.closed = true
		close(s.queue)
	}
}

func (w *StreamWriter[T]) recordFailure(err error) error {
	return w.state.recordFailure(w.rc.streams.classifyFailure(err))
}

func (s *managedStream[T]) recordFailure(err error) error {
	if err != nil && err != fault.ErrStreamStopped {
		s.mu.Lock()
		if s.sendErr == nil {
			s.sendErr = err
		}
		s.mu.Unlock()
	}
	return err
}

func (s *managedStream[T]) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sendErr
}

func (s *managedStream[T]) finish(err error) {
	// 分类会遍历业务错误链，必须在状态锁外进行。
	normal := err == nil || isSkipped(err)
	canceled := !normal && isCanceled(err)
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	if normal {
		err = s.sendErr
		if err != nil {
			// sendErr 只锁存首次错误，不会被后续写替换。解锁分类不会丢掉
			// 同期新到的首错；若已有另一条收尾完成，重新取锁后直接退出。
			s.mu.Unlock()
			canceled = isCanceled(err)
			s.mu.Lock()
			if s.finished {
				s.mu.Unlock()
				return
			}
		}
	}
	defer s.mu.Unlock()
	s.err = err
	s.finished = true
	switch {
	case canceled:
		s.terminal = StreamCanceled
	case err != nil:
		s.terminal = StreamFailed
	case s.stopped:
		s.terminal = StreamStopped
	default:
		s.terminal = StreamCompleted
	}
	// 先锁存生产原因，再开放终态通知。仍有义务时保留唯一队列，
	// 这样生产结束后的 Nack 仍可重投；最后一次 Ack 才关闭它。
	close(s.done)
	if len(s.pending) == 0 {
		s.closeQueueLocked()
	}
	s.signalLocked()
}

func (s *managedStream[T]) receiveError(fallback error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return managedReceiveFailure(s.err)
	}
	return fallback
}

func managedReceiveFailure(err error) error {
	if err == io.EOF {
		return fmt.Errorf("pulse: stream producer failed: %w", err)
	}
	return err
}

// streamOperation 串行化会作废交付或可靠提交的操作。它与状态锁不同：
// 持此门时允许锁外同步调用可靠钩子；等待门时让位，避免持额等正在恢复额度的提交。
// 单写端与固定锁序保证消息事务不会与另一事务反向持门。
type streamOperation struct {
	once sync.Once
	gate chan struct{}
}

func (o *streamOperation) tryLock() bool {
	o.once.Do(func() { o.gate = make(chan struct{}, 1) })
	select {
	case o.gate <- struct{}{}:
		return true
	default:
		return false
	}
}

func (o *streamOperation) lock(rc *RunCtx) error {
	ctx := context.Background()
	if rc != nil {
		ctx = rc.Context()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if o.tryLock() {
		return nil
	}
	wait := func(ctx context.Context) error {
		select {
		case o.gate <- struct{}{}:
			return nil // 取得门后保留已完成结果，由调用方在提交前复查取消。
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if rc != nil {
		return rc.waitStream(wait)
	}
	return wait(ctx)
}

func (o *streamOperation) unlock() { <-o.gate }
