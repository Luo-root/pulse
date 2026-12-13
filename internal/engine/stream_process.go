package engine

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/Luo-root/pulse/fault"
)

// MessageOption 配置 HandleMessage 的有限原子尝试，不改变普通 Retry。
type MessageOption func(*messageConfig)

type messageConfig struct {
	retry RetryPolicy
	limit int
}

func newMessageConfig(opts []MessageOption) messageConfig {
	defaults := messageConfig{retry: RetryPolicy{Attempts: 1}, limit: 64}
	if len(opts) == 0 {
		return defaults
	}
	// 只有需要传给选项的副本会逃逸，默认处理每条消息时免去一次分配。
	cfg := defaults
	for _, option := range opts {
		if option != nil {
			option(&cfg)
		}
	}
	return cfg
}

// WithMessageRetry 最多处理同一交付 attempts 次；非正次数按一次处理。
// delay 只在失败后的两次尝试之间等待，等待期间临时让出节点业务额度。
func WithMessageRetry(attempts int, delay time.Duration) MessageOption {
	return RetryPolicy{Attempts: attempts, Delay: delay}.MessageOption()
}

// MessageOption 将策略应用于 HandleMessage 的单条交付。多次设置策略时以最后一次为准。
// 每次等待会临时让出业务额度，写入和确认边界沿用 HandleMessage 的规则。
func (p RetryPolicy) MessageOption() MessageOption {
	p = p.normalized()
	return func(c *messageConfig) {
		c.retry = p
	}
}

// WithMessageLimit 限制一次消息尝试暂存的输出消息总数，默认 64；非正数不改变配置。
// 每个输出批次还不能超过其流的 WithBuffer 容量，超限的 Send 当场返回错误。
// 这里按消息条数计数，不深复制业务值，也不限制一条业务值的字节数。
func WithMessageLimit(n int) MessageOption {
	return func(c *messageConfig) {
		if n > 0 {
			c.limit = n
		}
	}
}

// HandleMessage 显式处理一次有效交付：失败只重做当前消息，成功才发布输出并 Ack。
// 默认只尝试一次；NoValue / Skip 是正常处理，零条输出也能成功确认。
// 耗尽预算或提交失败会锁存节点失败，即使外层忽略返回错误也不能把这一轮报成成功。
//
// 回调的 Set / Skip 和 StreamWriter.Send 暂存于本次尝试；失败成果对下游不可见。
// 输出写端须在回调之前由同一 RunCtx 打开。回调不得接收下一条消息、打开新流、
// 嵌套 HandleMessage 或套普通 Retry；确认由本函数完成，不在回调中手动 Ack / Nack。
// 渐进输出应在此边界外逐条 Send。启用 checkpoint 时，输入确认、显式状态和输出消息
// 先一次可靠确认；普通值并入完整节点外帧，仍待完整链确认后才发布。持久预算不因重启补充。
// 闭包变量、业务值中的引用和外部副作用不回滚；不要并发使用同一 RunCtx（含 Fork）。
//
// 成功提交先等待每个批次的足够容量，再整批预检普通槽位、接纳全部输出并确认输入。
// 多流输出不承诺同一瞬间可见；取消发生在提交之前则不发布、不自动确认，已提交不改报失败。
func HandleMessage[T any](rc *RunCtx, delivery Delivery[T], fn func(*RunCtx, T) error, opts ...MessageOption) (err error) {
	defer func() {
		if err == nil || err == errTeeOutputsStopped || rc == nil {
			return
		}
		// 返回值和消息失败账携带同一来源；否则真实节点取消透传到
		// 健康执行域时，会被重新解释为独立业务失败。
		if rc.streams != nil {
			err = rc.streams.classifyFailure(err)
		}
		if rc.message != nil {
			rc.message.fail(err)
		} else if rc.streams != nil {
			rc.streams.failOperation(err)
		}
	}()
	if err = checkManagedRunCtx(rc, "HandleMessage"); err != nil {
		return err
	}
	if rc.message != nil {
		return fmt.Errorf("pulse: HandleMessage: nested message attempts are not allowed")
	}
	if fn == nil {
		return fmt.Errorf("pulse: HandleMessage: nil callback")
	}
	if delivery.ack == nil {
		return fmt.Errorf("pulse: HandleMessage: zero stream delivery")
	}
	input := delivery.ack.stream
	if err = (Stream[T]{state: input}).checkReader(rc, "HandleMessage"); err != nil {
		return err
	}
	if _, err = input.admitReader(rc.managedReaderID(), rc.node.compete, false); err != nil {
		return err
	}
	cfg := newMessageConfig(opts)
	var inputID CheckpointStreamAcknowledgement
	if rc.exec.checkpoint != nil {
		if err := cfg.retry.checkCheckpoint(rc.exec); err != nil {
			return err
		}
		if input.checkpoint == nil {
			return rc.exec.stopCheckpoint("open message attempt", fmt.Errorf("message input has no checkpoint stream identity"))
		}
		inputID = delivery.ack.checkpointAcknowledgement()
	}
	for attempt := 0; attempt < cfg.retry.Attempts; attempt++ {
		if err = rc.exec.contextErr(rc.Context()); err != nil {
			return err
		}
		if !delivery.active() {
			return fault.ErrDeliveryExpired
		}
		checkpoint, openErr := rc.openCheckpointMessage(inputID, cfg.retry.Attempts)
		if openErr != nil {
			return openErr
		}
		index := attempt + 1
		if checkpoint != nil {
			if checkpoint.attempt.Exhausted {
				return fmt.Errorf("pulse: HandleMessage on node %q exhausted after %d confirmed attempts", rc.NodeID(), cfg.retry.Attempts)
			}
			index = checkpoint.attempt.Index
		}
		frame := &messageAttempt{
			writes: &writeSet{outer: rc.checkpointWrites}, input: &input.mu, limit: cfg.limit,
			checkpoint: checkpoint, outputs: make(map[any]messageBatch),
		}
		// 回调返回的业务错误与完整节点链采用同一个执行域判据。
		// 回调的 defer Cancel 已经执行，不能把它当成 RPC 失败的来源；
		// 已携带的真实取消来源仍保留，帧内 I/O/提交的取消另按发生处归因。
		if err = delivery.ack.beginMessageCallback(rc); err != nil {
			return err
		}
		err = rc.exec.classifyFailure(func() error {
			defer delivery.ack.endMessageCallback()
			return runMessageAttempt(rc, frame, func() error { return fn(rc, delivery.Value) })
		}())
		if frame.err != nil {
			err = frame.err // 吞掉 Send 错误也不能确认这一条消息。
		}
		if failure := rc.exec.checkpointErr(); failure != nil {
			return failure
		}
		if frame.err == nil && (err == nil || isSkipped(err)) {
			return frame.commit(rc, delivery.ack)
		}
		if canceled := rc.exec.Context().Err(); canceled != nil {
			return canceled // 宿主中断保留持久 active 尝试，不消耗下一次预算。
		}
		if isCheckpointFailure(err) || rc.exec.contextErr(rc.exec.ctx) != nil {
			return err
		}
		if failure := rc.failCheckpointMessage(checkpoint); failure != nil {
			return failure // 存储失败不在本地循环重试。
		}
		// 同步失败确认期间也可能发生宿主中断；确认已完成的消息失败
		// 不撤销，但完整节点仍保留 active，不消耗它的失败预算。
		if canceled := rc.exec.contextErr(rc.exec.ctx); canceled != nil {
			return canceled
		}
		if rc.Context().Err() != nil {
			// 本次失败已确认；本层清理阻止下一次尝试，不能替换
			// 回调或帧已确定的失败。宿主中断在上面单独处理。
			return err
		}
		delay, stop := cfg.retry.next(index, err)
		if stop != nil {
			return stop
		}
		if delay > 0 {
			if waitErr := rc.waitStream(func(ctx context.Context) error {
				defer rc.beginWait(WaitRetry, "message")()
				timer := time.NewTimer(delay)
				defer timer.Stop()
				select {
				case <-timer.C:
					return ctx.Err()
				case <-ctx.Done():
					return ctx.Err()
				}
			}); waitErr != nil {
				return waitErr
			}
		}
	}
	return err
}

// messageAttempt 只由当前节点的一条调用栈使用；RunCtx.Fork 保留同一帧视图。
// writes 必须仍是当前帧，防止普通 Retry 的写暂存借本帧放行流 I/O。
type messageAttempt struct {
	writes     *writeSet
	input      *sync.Mutex
	limit      int
	count      int
	active     bool
	err        error
	checkpoint *checkpointMessage
	outputs    map[any]messageBatch
	batches    []messageBatch
	// 仅显式广播使用：已 Stop 的分支不再有交付义务，其它分支继续。
	allowStoppedOutputs bool
	// Tee 至少要有一支接纳才可确认输入；普通零输出处理仍可正常确认。
	requireActiveOutput bool
}

func (m *messageAttempt) fail(err error) error {
	if m.err == nil {
		m.err = err
	}
	return m.err
}

func runMessageAttempt(rc *RunCtx, frame *messageAttempt, fn func() error) error {
	previousWrites, previousMessage := rc.writes, rc.message
	rc.writes, rc.message, frame.active = frame.writes, frame, true
	defer func() {
		frame.active = false
		rc.writes, rc.message = previousWrites, previousMessage
	}()
	return fn()
}

// stageMessageValue 在 Send 的普通写暂存检查之前调用。处理过的错误只归本消息帧，
// 不能写进真实流的 sendErr，否则失败后成功的重试仍会把整条流终结成失败。
func stageMessageValue[T any](rc *RunCtx, s *managedStream[T], value T) (bool, error) {
	if rc == nil || rc.message == nil {
		return false, nil
	}
	m := rc.message
	if m.err != nil {
		return true, m.err
	}
	if !m.active || rc.writes != m.writes {
		return true, m.fail(fmt.Errorf("pulse: Send: only the active message write set can stage stream output; ordinary Retry is not allowed"))
	}
	if err := rc.Context().Err(); err != nil {
		return true, m.fail(err)
	}
	if &s.mu == m.input {
		return true, m.fail(fmt.Errorf("pulse: Send: a message input cannot also be its output stream"))
	}
	if m.allowStoppedOutputs {
		s.mu.Lock()
		status, cause := s.sendStatusLocked()
		s.mu.Unlock()
		if status == streamSendStopped && cause == nil {
			return true, nil // 正常分支退出，不把丢弃算作消息确认。
		}
	}
	if m.count >= m.limit {
		return true, m.fail(fmt.Errorf("pulse: Send: message output limit %d exceeded", m.limit))
	}
	batch, exists := m.outputs[s]
	if !exists {
		batch = &messageOutput[T]{stream: s, ignoreStopped: m.allowStoppedOutputs}
	}
	output := batch.(*messageOutput[T])
	if len(output.values) >= s.capacity {
		return true, m.fail(fmt.Errorf("pulse: Send: message output batch exceeds stream capacity %d", s.capacity))
	}
	s.mu.Lock()
	err := output.productionErrorLocked()
	if err == nil && uint64(len(output.values)+1) > ^uint64(0)-s.last {
		err = fmt.Errorf("pulse: Send: message sequence exhausted")
	}
	s.mu.Unlock()
	if err != nil {
		return true, m.fail(err)
	}
	if !exists {
		m.outputs[s] = output
		m.batches = append(m.batches, output)
	}
	output.values = append(output.values, value)
	m.count++
	return true, nil
}

type messageBatch interface {
	sourceKey() string
	streamLock() streamLock
	readyLocked() (<-chan struct{}, error)
	acceptsMessageLocked() bool
	checkpointAppends(Site) []CheckpointStreamAppend
	publishLocked()
}

type messageOutput[T any] struct {
	stream        *managedStream[T]
	values        []T
	ignoreStopped bool
}

func (b *messageOutput[T]) streamLock() streamLock { return b.stream.streamLock() }

func (b *messageOutput[T]) sourceKey() string { return b.stream.sourceKey }

func (b *messageOutput[T]) productionErrorLocked() error {
	status, cause := b.stream.sendStatusLocked()
	if b.ignoreStopped && status == streamSendStopped && cause == nil {
		return nil
	}
	return status.sendError(cause)
}

func (b *messageOutput[T]) readyLocked() (<-chan struct{}, error) {
	if err := b.productionErrorLocked(); err != nil {
		return nil, err
	}
	s := b.stream
	if b.ignoreStopped && s.stopped {
		return nil, nil
	}
	if len(b.values) > s.capacity {
		return nil, fmt.Errorf("pulse: Send: message output batch exceeds stream capacity %d", s.capacity)
	}
	if uint64(len(b.values)) > ^uint64(0)-s.last {
		return nil, fmt.Errorf("pulse: Send: message sequence exhausted")
	}
	if len(s.pending) > s.capacity-len(b.values) {
		return s.watchLocked(), nil
	}
	return nil, nil
}

func (b *messageOutput[T]) acceptsMessageLocked() bool {
	return !b.ignoreStopped || !b.stream.stopped
}

func (b *messageOutput[T]) publishLocked() {
	s := b.stream
	if b.ignoreStopped && s.stopped {
		return
	}
	for _, value := range b.values {
		s.last++
		if s.checkpoint != nil {
			// 消息批次只允许 Send；对应可靠追加的 Cursor 为 nil。
			// 与序号一起在确认后安装，不能沿用此前 SendAt 的位置。
			s.checkpoint.cursor = nil
		}
		message := &managedMessage[T]{value: value, sequence: s.last}
		s.addPendingLocked(message)
		s.enqueueLocked(message)
	}
}

func waitMessageCapacity(rc *RunCtx, changed <-chan struct{}, key string) error {
	return rc.waitStream(func(ctx context.Context) error {
		defer rc.beginWait(WaitStreamCapacity, key)()
		select {
		case <-changed:
			return ctx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}

func (m *messageAttempt) waitCapacity(rc *RunCtx, changed <-chan struct{}, input messageConfirmation, key string) error {
	m.input.Lock()
	if !input.activeLocked() {
		m.input.Unlock()
		return fault.ErrDeliveryExpired
	}
	inputChanged := input.messageChangedLocked()
	m.input.Unlock()
	return rc.waitStream(func(ctx context.Context) error {
		defer rc.beginWait(WaitStreamCapacity, key)()
		select {
		case <-changed:
			return ctx.Err()
		case <-inputChanged:
			return ctx.Err() // 交付被 Ack / Nack / Stop 作废也会唤醒容量等待。
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}

// 类型不同的输入交付由包内确认接口收口，提交期间不运行用户回调。
func (m *messageAttempt) commit(rc *RunCtx, input messageConfirmation) error {
	// 容量变化只会重试预检。输入和各批次的端点在回调退出后已固定。
	var small [9]streamLock // 容纳一个输入和最多八个输出。
	locks := append(streamLocks(small[:0]), input.messageLock())
	for _, batch := range m.batches {
		locks = append(locks, batch.streamLock())
	}
	locks = locks.ordered()
	for {
		if err := rc.exec.contextErr(rc.Context()); err != nil {
			return err
		}
		for _, batch := range m.batches {
			mu := batch.streamLock().state
			mu.Lock()
			changed, err := batch.readyLocked()
			mu.Unlock()
			if err != nil {
				return err
			}
			if changed != nil {
				if err := m.waitCapacity(rc, changed, input, batch.sourceKey()); err != nil {
					return err
				}
			}
		}
		changed, err := m.commitWithOperations(rc, input, locks)
		if err != nil || changed == nil {
			return err
		}
		// 预检后容量再次变化，回到逐批检查，按真实阻塞的输出等待。
	}
}

type messageConfirmation interface {
	activeLocked() bool
	messageChangedLocked() <-chan struct{}
	messageLock() streamLock
	checkpointAcknowledgement() CheckpointStreamAcknowledgement
	confirmMessageLocked()
}

// operation 门与状态锁用同一地址顺序；容量不足时先退出本方法释放所有门，再等待。
func (m *messageAttempt) commitWithOperations(rc *RunCtx, input messageConfirmation, locks streamLocks) (<-chan struct{}, error) {
	if err := locks.lockOperations(rc); err != nil {
		return nil, err
	}
	defer locks.unlockOperations()
	locks.lockStates()
	changed, err := m.preflightLocked(rc, input)
	var acknowledgement CheckpointStreamAcknowledgement
	var appends []CheckpointStreamAppend
	if err == nil && changed == nil && m.checkpoint != nil {
		acknowledgement = input.checkpointAcknowledgement()
		for _, batch := range m.batches {
			appends = append(appends, batch.checkpointAppends(rc.exec.site)...)
		}
	}
	locks.unlockStates()
	if err != nil || changed != nil {
		return changed, err
	}
	// 持门但不持状态锁：同步确认期间 Nack / Stop / 可靠追加不能插入。
	if err := rc.Context().Err(); err != nil {
		return nil, err
	}
	if err := m.checkpointCommit(rc, acknowledgement, appends); err != nil {
		return nil, err
	}
	locks.lockStates()
	defer locks.unlockStates()
	if m.checkpoint == nil {
		if err := rc.Context().Err(); err != nil {
			return nil, err
		}
	}
	// checkpoint 写只合入完整节点外帧；单顺序写者保证预检之后目标不变。
	if err := m.writes.commit(rc.exec); err != nil {
		return nil, err
	}
	for _, batch := range m.batches {
		batch.publishLocked()
	}
	input.confirmMessageLocked()
	return nil, nil // 接纳已经完成，之后不再复查取消并改报失败。
}

func (m *messageAttempt) preflightLocked(rc *RunCtx, input messageConfirmation) (<-chan struct{}, error) {
	if err := rc.Context().Err(); err != nil {
		return nil, err
	}
	if !input.activeLocked() {
		return nil, fault.ErrDeliveryExpired
	}
	activeOutputs := false
	for _, batch := range m.batches {
		if changed, err := batch.readyLocked(); changed != nil || err != nil {
			return changed, err
		}
		activeOutputs = activeOutputs || batch.acceptsMessageLocked()
	}
	if m.requireActiveOutput && !activeOutputs {
		return nil, errTeeOutputsStopped
	}
	m.writes.mu.Lock()
	entries := make([]stagedWrite, 0, len(m.writes.staged))
	for _, entry := range m.writes.staged {
		entries = append(entries, *entry)
	}
	m.writes.mu.Unlock()
	sort.Slice(entries, func(i, j int) bool { return entries[i].ref.name < entries[j].ref.name })
	for _, entry := range entries {
		if state, _ := entry.slot.snapshot(); state != slotPending {
			if err := checkCommitTarget(rc.exec, m.writes, entry.ref, state); err != nil {
				return nil, err
			}
		}
	}
	return nil, nil
}
