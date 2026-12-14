package engine

import (
	"context"
	"fmt"
	"reflect"
)

// CheckpointStreamID 是持久逻辑流及读取组的身份。Scope 来自持久图作用域，
// Generation 由存储分配和核验；不能使用本次 ExecutionID 代替其中任何一项。
// 恢复可以提升 Generation 以隔离旧交付，但必须保留同一逻辑流的消息与进度。
type CheckpointStreamID struct {
	Scope, NodeID, Key, Group string
	Generation                uint64
}

// CheckpointStreamSource 声明业务来源，不尝试保存 Go 闭包或调用栈。
// Resumable 表示业务能按 StreamWriter.Position 返回的位置继续；没有此承诺的
// 已完成来源仍可重放可靠尾部，活跃来源则不能假装可以中途恢复。
type CheckpointStreamSource struct {
	ID        string
	Resumable bool
}

// CheckpointStreamDescriptor 是完整节点成果里的流引用，不携带本地 channel。
// Attempt 是实际写端的完整节点尝试，祖先 Sub 不能替换它或冒充写端终态。
// Element 为消息元素的真实 Go 类型；消息内容与读取进度由独立记录保存。
// Sub 历史引用的 Terminal 可为空；它不终结实际写端，只能认回可续读 active 或成功终态。
type CheckpointStreamDescriptor struct {
	ID          CheckpointStreamID
	Graph, Path string
	Attempt     string
	Element     reflect.Type
	Source      CheckpointStreamSource
	Capacity    int
	Terminal    StreamTerminal
	Stopped     bool
}

// CheckpointStreamMessage 是一条可靠消息，Sequence 从 1 起，重投不重新编号。
// Value 的编码、版本和深复制归 Durable；钩子确认前必须完成所需编码。
type CheckpointStreamMessage struct {
	Sequence uint64
	Value    any
}

// CheckpointStreamRecord 是 Open 返回的权威恢复结果。Pending 恰好包含仍有读取
// 义务的消息，按 Sequence 递增；已确认的缺口由 LastSequence、AckedThrough 和
// Pending 的补集表示，不能把最大确认序号当成连续前沿。消息总数不超过 Capacity。
// Resumed 区分新来源与认回的活跃来源；Cursor 是最后一次可靠追加的来源位置。
type CheckpointStreamRecord struct {
	Stream                     CheckpointStreamDescriptor
	LastSequence, AckedThrough uint64
	Pending                    []CheckpointStreamMessage
	Cursor                     any
	Resumed                    bool
}

// CheckpointStreamOpen 打开或认回流。Restore 非空时必须重建记录，即使来源已 completed。
// Site.Execution 只用于观察；稳定身份是 Scope/NodeID/Key/Group 和持久 Generation。
type CheckpointStreamOpen struct {
	Site                   Site
	Scope, Attempt, NodeID string
	Key                    CheckpointKey
	Group                  string
	Source                 CheckpointStreamSource
	Capacity               int
	Restore                *CheckpointStreamDescriptor
}

// CheckpointStreamAppend 可靠追加一条消息及其来源位置；确认后才允许本地交付。
// Attempt 必须与 Stream 的来源尝试一致且全部祖先有效。
type CheckpointStreamAppend struct {
	Site    Site
	Attempt string
	Stream  CheckpointStreamID
	Message CheckpointStreamMessage
	Cursor  any
}

// CheckpointStreamAcknowledgement 确认一个读取组中的消息。Core 另核验本地当前交付；
// Durable 必须核验 Generation 以及来源和处理尝试的全部祖先。来源自身已经 confirmed
// 是合法的（completed 来源仍有尾部）；failed 来源或 failed 祖先不合法。
type CheckpointStreamAcknowledgement struct {
	Stream   CheckpointStreamID
	Sequence uint64
}

// CheckpointState 是显式受管状态的一项；完整快照参与同一次消息提交。
// 它不包含任意闭包、引用对象的隐式改动或外部系统副作用。
type CheckpointState struct {
	Name  string
	Type  reflect.Type
	Value any
}

// CheckpointMessageAttemptRequest 在回调之前认回持久预算，重启不补充 Limit。
// 同一消息的预算按持久逻辑来源、组、序号、处理节点和父尝试识别，不按回调地址识别。
// 恢复提升 Generation 只隔离旧交付，不能给同一逻辑消息补充预算。
type CheckpointMessageAttemptRequest struct {
	Site                   Site
	Scope, Attempt, NodeID string
	Input                  CheckpointStreamAcknowledgement
	Limit                  int
}

// CheckpointMessageAttempt 携带持久尝试和上次已提交的显式状态快照。
// Exhausted 时不得进入业务回调；失败确认以后才允许打开下一次尝试。
type CheckpointMessageAttempt struct {
	Attempt CheckpointAttempt
	State   []CheckpointState
}

// CheckpointMessageCommit 在一份可靠事务中确认输入、保存显式状态、普通值成果及输出
// 消息。所有记录确认后 Core 才发布输出和本地 Ack；多输出不承诺同时可见。
// 手动 Ack 没有消息 Attempt，只含 Inputs；Stops 显式结束读取义务，不伪装逐条 Ack。
// Version、所有权和外部副作用的幂等/outbox 归 Durable，不承诺通用 exactly-once。
type CheckpointMessageCommit struct {
	Site           Site
	Scope, Attempt string
	Inputs         []CheckpointStreamAcknowledgement
	State          []CheckpointState
	// Values 仅含本完整节点帧尚未随消息确认的普通键，载荷是合并后生效的首写。
	// 已确认键在后续消息中省略；普通槽位仍待完整节点 Commit 后发布。
	Values  []CheckpointOutput
	Outputs []CheckpointStreamAppend
	Stops   []CheckpointStreamID
}

// CheckpointStreamFinish 记录实际完整 Aspect 链确定的写端终态。
// 成功终态随 CheckpointCommit.Streams 原子保存；真实失败使用 Finish 同步确认。
// 返回错误可能已写成，Core 不重试，不发布成功 EOF，由恢复读取权威事实。
type CheckpointStreamFinish struct {
	Site         Site
	Attempt      string
	Stream       CheckpointStreamID
	Terminal     StreamTerminal
	LastSequence uint64
	Cursor       any
}

// CheckpointStreamHooks 是可选增量可靠边界；启用后六项必须齐备。
// 遵守 CheckpointHooks 的同步、并发、panic 和失败锁存契约；不得在普通 Codec 中编码
// 本地端点。所有修改必须核验持久代际和祖先有效性，旧交付不能推进新代际。
type CheckpointStreamHooks struct {
	Open        func(context.Context, CheckpointStreamOpen) (CheckpointStreamRecord, error)
	Append      func(context.Context, CheckpointStreamAppend) error
	Commit      func(context.Context, CheckpointMessageCommit) error
	OpenMessage func(context.Context, CheckpointMessageAttemptRequest) (CheckpointMessageAttempt, error)
	FailMessage func(context.Context, string) error
	Finish      func(context.Context, CheckpointStreamFinish) error
}

func (h *CheckpointStreamHooks) complete() bool {
	return h != nil && h.Open != nil && h.Append != nil && h.Commit != nil &&
		h.OpenMessage != nil && h.FailMessage != nil && h.Finish != nil
}

// WithStreamSource 为 OpenStream、ProduceStream 或 TeeStream 的写端声明稳定来源及业务是否能按位置续读。
// 可续读来源使用 SendAt 同步保存消息与外部游标，恢复后从 Position 继续。
// 非可续读来源也会保存消息内容，可恢复 completed 来源的未确认尾部。
func WithStreamSource(id string, resumable bool) StreamOption {
	return func(c *streamConfig) {
		c.sourceSet = true
		c.checkpointSource = CheckpointStreamSource{ID: id, Resumable: resumable}
	}
}

// StreamPosition 是最近一次可靠接纳的位置；Cursor 不深复制。
type StreamPosition struct {
	Sequence uint64
	Cursor   any
}

// Position 返回当前来源位置。恢复时包含 Open 返回的权威游标，不靠闭包计数续读。
func (w *StreamWriter[T]) Position() StreamPosition {
	if w == nil || w.state == nil {
		return StreamPosition{}
	}
	w.state.mu.Lock()
	defer w.state.mu.Unlock()
	position := StreamPosition{Sequence: w.state.last}
	if checkpoint := w.state.checkpoint; checkpoint != nil {
		position.Cursor = checkpoint.cursor
	}
	return position
}

// SendAt 在检查点模式原子保存消息及其来源位置，确认后才交付；本地模式等同 Send，
// 不保存可恢复游标。它用于渐进来源，不用于有限消息回调（后者一次提交全部成果）。
func (w *StreamWriter[T]) SendAt(value T, cursor any) error {
	if w == nil || w.state == nil {
		return fmt.Errorf("pulse: SendAt: unopened stream writer")
	}
	if w.rc.message != nil {
		return w.rc.message.fail(fmt.Errorf("pulse: SendAt cannot advance a source cursor inside HandleMessage"))
	}
	if w.state.checkpoint == nil {
		return w.Send(value)
	}
	return w.sendCheckpointValue(value, cursor)
}

func checkCheckpointDeclaration(config *checkpointConfig, ref keyRef) error {
	if element := checkpointKey(ref).Element; element != nil {
		if !config.hooks.StreamHooks.complete() {
			return fmt.Errorf("checkpoint stream key %q requires complete StreamHooks", ref.name)
		}
		if checkpointChannelType(element, nil) {
			return fmt.Errorf("checkpoint stream key %q element contains a channel", ref.name)
		}
		return nil
	}
	if checkpointChannelType(ref.typ, nil) {
		return fmt.Errorf("checkpoint mode does not support key %q containing a channel or stream endpoint", ref.name)
	}
	return nil
}

func checkpointKey(ref keyRef) CheckpointKey {
	key := CheckpointKey{Name: ref.name, Type: ref.typ}
	if isManagedStreamType(ref.typ) {
		key.Element = reflect.Zero(ref.typ).Interface().(managedStreamDeclaration).pulseStreamElement()
	}
	return key
}

func checkpointOutput(ref keyRef, state slotState, value any) CheckpointOutput {
	output := CheckpointOutput{Key: checkpointKey(ref), State: publicSlotState(state), Value: value}
	if endpoint, ok := value.(checkpointEndpoint); ok && output.Key.Element != nil {
		output.Stream, output.Value = endpoint.pulseCheckpointDescriptor(), nil
	}
	return output
}

func checkCheckpointStreamDescriptor(key CheckpointKey, descriptor CheckpointStreamDescriptor) error {
	element := checkpointKey(keyRef{name: key.Name, typ: key.Type}).Element
	id := descriptor.ID
	if id.Scope == "" || id.NodeID == "" || id.Key == "" || id.Group == "" || id.Generation == 0 ||
		descriptor.Attempt == "" || descriptor.Graph == "" || descriptor.Source.ID == "" || descriptor.Capacity < 1 ||
		element == nil || descriptor.Element != element || (key.Element != nil && key.Element != element) {
		return fmt.Errorf("checkpoint stream %q has an invalid identity, source or element type", key.Name)
	}
	if descriptor.Terminal != "" && descriptor.Terminal != StreamCompleted && descriptor.Terminal != StreamStopped &&
		descriptor.Terminal != StreamFailed && descriptor.Terminal != StreamCanceled {
		return fmt.Errorf("checkpoint stream %q has an invalid terminal", key.Name)
	}
	if descriptor.Terminal == StreamStopped && !descriptor.Stopped {
		return fmt.Errorf("checkpoint stream %q has a stopped writer without a stopped reading group", key.Name)
	}
	if checkpointChannelType(element, nil) {
		return fmt.Errorf("checkpoint stream %q element contains a channel", key.Name)
	}
	return nil
}

// 历史 Sub 别名可能早于写端完成或读取组 Stop；这些快照仍引用同一来源。
// 稳定来源（含代际）必须完全一致，已知写端终态不能互相矛盾；Stop 只向前累积。
func mergeCheckpointStreamReference(previous, next CheckpointStreamDescriptor) (CheckpointStreamDescriptor, error) {
	left, right := previous, next
	left.Terminal, right.Terminal = "", ""
	left.Stopped, right.Stopped = false, false
	if left != right || (previous.Terminal != "" && next.Terminal != "" && previous.Terminal != next.Terminal) {
		return previous, fmt.Errorf("pulse: restore stream %q: aliases contain conflicting source descriptors", previous.ID.Key)
	}
	if previous.Terminal == "" {
		previous.Terminal = next.Terminal
	}
	previous.Stopped = previous.Stopped || next.Stopped
	return previous, nil
}

// 未完成 Open 的跨作用域引用只增加待权威确认的约束；不能自行提升端点代际。
func mergeCheckpointStreamConstraints(previous, next CheckpointStreamDescriptor) (CheckpointStreamDescriptor, error) {
	generation := max(previous.ID.Generation, next.ID.Generation)
	previous.ID.Generation, next.ID.Generation = generation, generation
	return mergeCheckpointStreamReference(previous, next)
}

func sameCheckpointStreamSource(left, right CheckpointStreamDescriptor) bool {
	left.ID.Generation, right.ID.Generation = 0, 0
	left.Terminal, right.Terminal = "", ""
	left.Stopped, right.Stopped = false, false
	return left == right
}

// 历史空终态只引用来源身份，允许认回可续读的 active 来源；已知写端终态不能回退。
// 是否 Resumed 是权威 Open 的事实，热缓存同样核验，不能借缓存冒充一次恢复。
func checkCheckpointStreamReference(authoritative, reference CheckpointStreamDescriptor, resumed bool) error {
	if !sameCheckpointStreamSource(authoritative, reference) {
		return fmt.Errorf("checkpoint stream %q reference names a different persistent source", reference.ID.Key)
	}
	active := authoritative.Terminal == ""
	if !resumed || (active && (!authoritative.Source.Resumable || reference.Terminal != "")) ||
		(!active && authoritative.Terminal != StreamCompleted && authoritative.Terminal != StreamStopped) ||
		reference.ID.Generation > authoritative.ID.Generation ||
		(reference.Terminal != "" && reference.Terminal != authoritative.Terminal) ||
		(reference.Stopped && !authoritative.Stopped) {
		return fmt.Errorf("checkpoint stream %q reference contradicts authoritative completion or progress", reference.ID.Key)
	}
	return nil
}

func checkCheckpointStreamRecord(request CheckpointStreamOpen, record CheckpointStreamRecord) error {
	descriptor := record.Stream
	if err := checkCheckpointStreamDescriptor(request.Key, descriptor); err != nil {
		return err
	}
	id := descriptor.ID
	if id.Scope != request.Scope || id.NodeID != request.NodeID || id.Key != request.Key.Name || id.Group != request.Group ||
		descriptor.Attempt != request.Attempt || descriptor.Graph != request.Site.Graph || descriptor.Path != request.Site.Path ||
		descriptor.Source != request.Source || descriptor.Capacity != request.Capacity {
		return fmt.Errorf("stream Open returned a different persistent source")
	}
	if history := request.Restore; history != nil {
		if err := checkCheckpointStreamReference(descriptor, *history, record.Resumed); err != nil {
			return fmt.Errorf("stream Open did not restore the source reference: %w", err)
		}
	}
	if record.Resumed && descriptor.Terminal == "" && !descriptor.Source.Resumable {
		return fmt.Errorf("stream source %q cannot resume an active source; declare a replayable source and continue from Position", descriptor.Source.ID)
	}
	if descriptor.Terminal == StreamFailed || descriptor.Terminal == StreamCanceled {
		return fmt.Errorf("stream Open returned a failed or canceled source")
	}
	if record.AckedThrough > record.LastSequence || len(record.Pending) > descriptor.Capacity ||
		(descriptor.Stopped && len(record.Pending) != 0) {
		return fmt.Errorf("stream Open returned invalid confirmation progress or capacity")
	}
	if !descriptor.Stopped && ((len(record.Pending) == 0 && record.AckedThrough != record.LastSequence) ||
		(len(record.Pending) != 0 && record.Pending[0].Sequence != record.AckedThrough+1)) {
		return fmt.Errorf("stream Open returned a non-contiguous confirmation frontier")
	}
	previous := record.AckedThrough
	for _, message := range record.Pending {
		if message.Sequence <= previous || message.Sequence > record.LastSequence {
			return fmt.Errorf("stream Open returned duplicate or unordered pending messages")
		}
		previous = message.Sequence
		if err := checkCheckpointPayload(descriptor.Element, message.Value); err != nil {
			return err
		}
	}
	return checkCheckpointCursor(record.Cursor)
}

func checkCheckpointPayload(typ reflect.Type, value any) error {
	return checkCheckpointOutput(CheckpointOutput{Key: CheckpointKey{Name: "payload", Type: typ}, State: SlotStateReady, Value: value})
}

func checkCheckpointCursor(cursor any) error {
	if cursor != nil {
		return checkCheckpointPayload(reflect.TypeOf(cursor), cursor)
	}
	return nil
}
