package engine

import (
	"context"
	"reflect"
	"strings"
	"sync"
)

// 受管流类型的标记由包内方法提供；普通 channel 仍可作本地实时端口，
// 但不会因此获得消息确认和持久恢复能力。
type managedStreamDeclaration interface {
	pulseStreamElement() reflect.Type
}

var managedStreamTypePackage = reflect.TypeFor[Stream[struct{}]]().PkgPath()

func isManagedStreamType(t reflect.Type) bool {
	// Go 的实例化类型名含类型实参。包路径和声明名共同标识 Stream，
	// 外层结构体提升了方法也仍使用它自己的类型名。
	return t != nil && t.Kind() == reflect.Struct && t.PkgPath() == managedStreamTypePackage && strings.HasPrefix(t.Name(), "Stream[")
}

func isLiveStreamType(t reflect.Type) bool {
	return t != nil && (t.Kind() == reflect.Chan || isManagedStreamType(t))
}

// 每个实际写端节点在完整 Aspect 链结束后终结它拥有的流。
// 这份账与 RunCtx 一起属于一次运行，Fork 共享；祖先 Sub 不属于写端链。
type streamLifecycle interface {
	failure() error
	finish(error)
}

type managedReaderLifecycle interface {
	pulseReaderFinished(*RunCtx, error) error
}

type nodeStreams struct {
	// 归因用实际节点的取消域；Fork 共享此账，它的局部取消不等于节点取消。
	exec         *Execution
	ctx          context.Context
	mu           sync.Mutex
	outputs      []streamLifecycle
	operationErr error
}

func (s *nodeStreams) classifyFailure(err error) error {
	if s == nil || !isCanceled(err) || isExecutionCancellation(err) {
		return err
	}
	if s.ctx != nil && s.ctx.Err() != nil {
		return &executionCancellation{cause: err}
	}
	if s.exec != nil {
		return s.exec.classifyFailure(err)
	}
	return err
}

func (s *nodeStreams) failOperation(err error) {
	if err == nil || isSkipped(err) {
		return
	}
	err = s.classifyFailure(err)
	s.mu.Lock()
	if s.operationErr == nil {
		s.operationErr = err
	}
	s.mu.Unlock()
}

func (s *nodeStreams) add(output streamLifecycle) {
	s.mu.Lock()
	s.outputs = append(s.outputs, output)
	s.mu.Unlock()
}

// 写端只会在末尾追加。取样后只读已有元素，调用端在锁外检查失败和执行收尾。
func (s *nodeStreams) snapshot() ([]streamLifecycle, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outputs[:len(s.outputs):len(s.outputs)], s.operationErr
}

func (s *nodeStreams) ownsOutput(output streamLifecycle) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, owned := range s.outputs {
		if owned == output {
			return true
		}
	}
	return false
}

func (rc *RunCtx) finishStreams(err error) error {
	returned := false
	err = inspectNodeError(func() error {
		result := rc.finishStreamsResult(err)
		returned = true
		return result
	})
	if !returned {
		// 第一次归类异常时，以已隔离的失败重新关闭实际流；不再检查原 error。
		return inspectNodeError(func() error { return rc.finishStreamsResult(err) })
	}
	return err
}

func (rc *RunCtx) finishStreamsResult(err error) error {
	outputs, err := rc.streamResult(err)
	for _, output := range outputs {
		output.finish(err)
	}
	return err
}

// streamResult 按节点、消息操作、写端、读取义务的顺序确定所有出口的共同结论。
// 普通执行随后关闭写端，可靠执行须等检查点确认后才能安装终态。
func (rc *RunCtx) streamResult(err error) ([]streamLifecycle, error) {
	if rc.streams == nil {
		return nil, err
	}
	err = rc.streams.classifyFailure(err)
	outputs, operationErr := rc.streams.snapshot()
	if (err == nil || isSkipped(err)) && operationErr != nil {
		err = rc.streams.classifyFailure(operationErr)
	}
	if err == nil || isSkipped(err) {
		for _, output := range outputs {
			if cause := output.failure(); cause != nil {
				err = rc.streams.classifyFailure(cause)
				break
			}
		}
	}
	return outputs, rc.finishStreamReaders(err)
}

// finishStreamReaders 共用于普通收尾和可靠 Commit 之前的判定，只记录读取端退出，
// 不开放实际写端终态。晚到端点在成功/正常跳过路径先到达，再检查读取义务。
func (rc *RunCtx) finishStreamReaders(err error) error {
	// Sub 只是接线代理，不是读取者；只有声明 Requires 的实际业务节点
	// 履行读取义务。同一端点可经不同名称出现，按端点幂等收尾。
	if rc.node != nil && !rc.node.sub {
		seen := make(map[managedReaderLifecycle]bool)
		for _, ref := range rc.node.requires {
			if !isManagedStreamType(ref.typ) {
				continue
			}
			input := rc.exec.slotOf(ref)
			st, value := input.snapshot()
			// 切面可以不推进 next 就成功或跳过。此时真实读取者已经退出，
			// 但端点可能尚未发布；在本栈等待到达后记退出账，不能漏掉义务。
			// 正常缺失不产生端点，也不产生读取义务；失败时不再等新输入。
			if st == slotPending && (err == nil || isSkipped(err)) {
				cause := rc.waitStream(func(context.Context) error {
					_, waitErr := rc.waitInput(input, ref.name)
					return waitErr
				})
				if cause != nil && !isSkipped(cause) {
					err = rc.streams.classifyFailure(cause)
				}
				st, value = input.snapshot()
			}
			reader, ok := value.(managedReaderLifecycle)
			if st != slotReady || !ok || seen[reader] {
				continue
			}
			seen[reader] = true
			if cause := reader.pulseReaderFinished(rc, err); cause != nil && (err == nil || isSkipped(err)) {
				err = rc.streams.classifyFailure(cause)
			}
		}
	}
	return err
}
