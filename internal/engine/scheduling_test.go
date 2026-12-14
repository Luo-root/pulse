package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 前一分片即使修改了所在协程的标签，下一分片也要看到本执行的标签。
func TestSchedulingWorkerIsolation(t *testing.T) {
	ctx := pprof.WithLabels(t.Context(), pprof.Labels("pulse-test-scope", "execution"))
	g := mustNew(t, ctx, "labels", WithMaxRunning(1))
	key := NewKey[int]("in")
	declareIn(t, g, NewPort(key))
	var in Inputs
	managedTestOK(t, Seed(&in, key, 42))
	var first *RunCtx
	outs := []Key[int]{NewKey[int]("a"), NewKey[int]("b")}
	managedTestOK(t, FanOut(g, "shard", "", key, outs, func(rc *RunCtx, shard, v int) (int, error) {
		if first == nil {
			first = rc
			pprof.SetGoroutineLabels(pprof.WithLabels(rc.Context(), pprof.Labels("pulse-test-scope", "shard")))
		} else {
			if first == rc || first.Context().Err() == nil || rc.Context().Err() != nil {
				return 0, errors.New("分片上下文未独立收尾")
			}
			var profile bytes.Buffer
			if err := pprof.Lookup("goroutine").WriteTo(&profile, 1); err != nil {
				return 0, err
			}
			if !strings.Contains(profile.String(), `"pulse-test-scope":"execution"`) || strings.Contains(profile.String(), `"pulse-test-scope":"shard"`) {
				return 0, errors.New("工作协程未恢复执行标签")
			}
		}
		return v + shard, nil
	}))
	managedTestOK(t, g.Run(ctx, in, WithExecWorkerReuse()))
}

func TestSchedulingGoexit(t *testing.T) {
	for _, mode := range []string{"default", "reuse", "timeout", "checkpoint"} {
		t.Run(mode, func(t *testing.T) {
			g := mustNew(t, t.Context(), "exit", WithMaxRunning(1))
			key := NewKey[int]("out")
			var opts []ExecOption
			var aspects []Aspect
			var probe checkpointProbe
			if mode != "default" {
				opts = append(opts, WithExecWorkerReuse())
			}
			if mode == "timeout" || mode == "checkpoint" {
				aspects = []Aspect{Retry(2, 0), Timeout(time.Second)}
			}
			if mode == "checkpoint" {
				opts = append(opts, WithExecCheckpoint("root", probe.hooks()))
			}
			var calls atomic.Int32
			mustAdd(t, g, NewNode("source", "", nil, Provides(key), func(*RunCtx) error {
				if calls.Add(1) == 1 {
					runtime.Goexit()
				}
				return nil
			}, aspects...))
			mustAdd(t, g, NewNode("reader", "", Requires(key), nil, nil))
			e := snapshotExec(t, g, Inputs{}, opts...)
			managedTestOK(t, e.Start())
			finished := make(chan error, 1)
			go func() { finished <- e.Wait() }()
			select {
			case err := <-finished:
				if err == nil || !strings.Contains(err.Error(), "Goexit") || calls.Load() != 1 || snapshotNode(t, e.Snapshot(), "source").Status != NodeStatusFailed {
					t.Fatalf("异常退出后执行了 %d 次，错误 %v", calls.Load(), err)
				}
				if mode == "checkpoint" && (!isCheckpointFailure(err) || len(probe.failures) != 0 || len(probe.commits) != 0) {
					t.Fatalf("异常退出消耗了可靠尝试或提交结果，错误 %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("节点退出后仍在等待")
			}
		})
	}
}

func TestSchedulingSkippedNeedsNoQuota(t *testing.T) {
	g := mustNew(t, t.Context(), "skips", WithMaxRunning(math.MaxInt))
	key := NewKey[int]("empty")
	declareIn(t, g, NewPort(key))
	check := scheduledReaders(t, g, key)
	var in Inputs
	managedTestOK(t, SkipSeed(&in, key))
	e := snapshotExec(t, g, in, WithExecWorkerReuse(), WithExecWaitTracking())
	managedTestOK(t, e.Start())
	if waits := e.Snapshot().Waits; len(waits) != 0 {
		t.Fatalf("全跳过被登记为等额度 %v", waits[0])
	}
	managedTestOK(t, e.Wait())
	check(0)
}

func TestSchedulingCancelPending(t *testing.T) {
	g := mustNew(t, t.Context(), "cancel", WithMaxRunning(1))
	key := NewKey[int]("out")
	check := scheduledReaders(t, g, key)
	started := make(chan struct{})
	mustAdd(t, g, NewNode("producer", "", nil, Provides(key), func(rc *RunCtx) error {
		close(started)
		<-rc.Context().Done()
		return rc.Context().Err()
	}))
	ctx, cancel := context.WithCancelCause(checkpointTestContext(t))
	defer cancel(nil)
	e, err := g.NewExecution(ctx, Inputs{}, WithExecWorkerReuse(), WithExecWaitTracking())
	managedTestOK(t, err)
	managedTestOK(t, e.Start())
	<-started
	cause := errors.New("宿主撤销")
	var waiters sync.WaitGroup
	for range 3 {
		waiters.Go(func() {
			if err := e.Wait(); !errors.Is(err, cause) || err != e.Err() {
				t.Errorf("取消归因不一致 %v", err)
			}
		})
	}
	cancel(cause)
	waiters.Wait()
	if e.dispatch != nil {
		t.Fatal("执行结束后仍保留派发队列")
	}
	for _, n := range e.Snapshot().Nodes {
		if n.Status != NodeStatusCanceled {
			t.Fatalf("节点 %s 终态 %s", n.ID, n.Status)
		}
	}
	check(0)
}

// 给每个分片独立核对输入、节点身份和执行次数。先装下游，让声明顺序也覆盖反向依赖。
func scheduledReaders(t *testing.T, g *Graph, key Key[int]) func(int32) {
	t.Helper()
	var calls [128]atomic.Int32
	outputs := make([]Key[int], len(calls))
	for i := range outputs {
		outputs[i] = NewKey[int]("part-" + strconv.Itoa(i+1))
	}
	managedTestOK(t, FanOut(g, "read", "", key, outputs, func(rc *RunCtx, shard, v int) (int, error) {
		calls[shard-1].Add(1)
		if v != 42 || rc.NodeID() != "read-"+strconv.Itoa(shard) {
			return 0, fmt.Errorf("分片 %d 在节点 %s 读到 %d", shard, rc.NodeID(), v)
		}
		return v, nil
	}))
	return func(want int32) {
		t.Helper()
		for i := range calls {
			if got := calls[i].Load(); got != want {
				t.Fatalf("分片 %d 执行 %d 次，预期 %d 次", i+1, got, want)
			}
		}
	}
}

// 一个读者的 Waiting 回调可以等待另一个读者完成。回调也必须在输入到达前触发。
func TestSchedulingObserverRendezvous(t *testing.T) {
	ctx := checkpointTestContext(t)
	entered, finished := make(chan struct{}), make(chan struct{})
	g := mustNew(t, ctx, "observed", WithMaxRunning(1), WithObserver(ObserverFunc{
		Waiting: func(_ Site, id string) {
			if id == "read-1" {
				close(entered)
				select {
				case <-finished:
				case <-ctx.Done():
					t.Error("另一个读者无法在等待回调期间完成")
				}
			}
		},
		Finished: func(_ Site, id string, _ NodeFinishReason, _ error) {
			if id == "read-2" {
				close(finished)
			}
		},
	}))
	key := NewKey[int]("value")
	check := scheduledReaders(t, g, key)
	mustAdd(t, g, NewNode("source", "", nil, Provides(key), func(rc *RunCtx) error {
		select {
		case <-entered:
			return Set(rc, key, 42)
		case <-rc.Context().Done():
			return rc.Context().Err()
		}
	}))
	managedTestOK(t, g.Run(ctx, Inputs{}, WithExecWorkerReuse()))
	check(1)
}

func TestSchedulingWaitTracking(t *testing.T) {
	g := mustNew(t, t.Context(), "tracking", WithMaxRunning(1))
	early, late := NewKey[int]("early"), NewKey[int]("late")
	check := scheduledReaders(t, g, early)
	mustAdd(t, g, NewNode("pending", "", Requires(early, late), nil, nil))
	release := make(chan struct{})
	mustAdd(t, g, NewNode("source", "", nil, Provides(early, late), func(rc *RunCtx) error {
		if err := Set(rc, early, 42); err != nil {
			return err
		}
		select {
		case <-release:
			return Set(rc, late, 1)
		case <-rc.Context().Done():
			return rc.Context().Err()
		}
	}))
	e := snapshotExec(t, g, Inputs{}, WithExecWorkerReuse(), WithExecWaitTracking())
	managedTestOK(t, e.Start())
	snapshotWait(t, e, "pending", WaitInput, "late")
	snapshotWait(t, e, "read-128", WaitQuota, "")
	close(release)
	managedTestOK(t, e.Wait())
	check(1)
	if len(e.Snapshot().Waits) != 0 {
		t.Fatal("执行结束后仍有等待记录")
	}
}

func TestSchedulingTimeoutCoversInput(t *testing.T) {
	g := mustNew(t, t.Context(), "timeout", WithMaxRunning(1))
	key := NewKey[int]("late")
	check := scheduledReaders(t, g, key)
	mustAdd(t, g, NewNode("source", "", nil, Provides(key), func(rc *RunCtx) error {
		<-rc.Context().Done()
		return rc.Context().Err()
	}))
	mustAdd(t, g, NewNode("deadline", "", Requires(key), nil, nil, Timeout(20*time.Millisecond)))
	e := snapshotExec(t, g, Inputs{}, WithExecWorkerReuse())
	managedTestOK(t, e.Start())
	err := e.Wait()
	s := e.Snapshot()
	if err == nil || snapshotNode(t, s, "deadline").Status != NodeStatusFailed || snapshotNode(t, s, "source").Status != NodeStatusCanceled {
		t.Fatalf("等待超时归因异常，执行状态 %s，错误 %v", s.Graph.Status, err)
	}
	check(0)
}

func TestSchedulingInlineRetry(t *testing.T) {
	ctx := checkpointTestContext(t)
	g := mustNew(t, ctx, "retry", WithMaxRunning(1))
	key, skipped := NewKey[int]("value"), NewKey[int]("absent")
	check := scheduledReaders(t, g, key)
	mustAdd(t, g, NewNode("omitted", "", Requires(skipped), nil, func(*RunCtx) error {
		return errors.New("跳过的输出被当作值发布")
	}))
	mustAdd(t, g, NewNode("source", "", nil, Provides(key, skipped), func(rc *RunCtx) error {
		attempt := 0
		return Retry(2, 0)(rc, func(outer *RunCtx) error {
			attempt++
			if err := Retry(1, 0)(outer, func(inner *RunCtx) error {
				if err := Skip(inner, skipped); err != nil {
					return err
				}
				return Set(inner, key, 21*attempt)
			}); err != nil {
				return err
			}
			if attempt == 1 {
				return errors.New("丢弃第一次暂存")
			}
			return nil
		})
	}))
	managedTestOK(t, g.Run(ctx, Inputs{}, WithExecWorkerReuse()))
	check(1)
}

func TestSchedulingCheckpointRestore(t *testing.T) {
	g := mustNew(t, t.Context(), "restore", WithMaxRunning(1))
	key := NewKey[int]("saved")
	check := scheduledReaders(t, g, key)
	mustAdd(t, g, NewNode("source", "", nil, Provides(key), func(*RunCtx) error {
		return errors.New("重跑了已恢复节点")
	}))
	probe := &checkpointProbe{}
	e := snapshotExec(t, g, Inputs{}, WithExecWorkerReuse(), WithExecCheckpoint("root", probe.hooks()))
	managedTestOK(t, e.RestoreNodes([]NodeCheckpoint{{
		NodeID: "source", Reason: NodeCompleted,
		Outputs: []CheckpointOutput{{Key: checkpointKey(key.asRef()), State: SlotStateReady, Value: 42}},
	}}))
	managedTestOK(t, e.Start())
	managedTestOK(t, e.Wait())
	check(1)
	if len(probe.opens) != 128 || len(probe.commits) != 128 {
		t.Fatalf("恢复后进入 %d 次尝试，提交 %d 次", len(probe.opens), len(probe.commits))
	}
}

// In 尚在等待时，子图内的独立源也应运行。父槽随后到达，子图和父图都须看到真实值。
func TestSchedulingSubPendingInput(t *testing.T) {
	ctx := checkpointTestContext(t)
	g := mustNew(t, ctx, "parent", WithMaxRunning(1))
	child := mustNew(t, ctx, "child")
	input, port, output := NewKey[int]("input"), NewKey[int]("port"), NewKey[int]("output")
	declareIn(t, child, NewPort(port))
	declareOut(t, child, NewPort(port))
	checkParent := scheduledReaders(t, g, output)
	checkChild := scheduledReaders(t, child, port)
	ready := make(chan struct{})
	mustAdd(t, child, NewNode("signal", "", nil, nil, func(*RunCtx) error {
		close(ready)
		return nil
	}))
	managedTestOK(t, Sub(g, "mount", "", []SubBind{In(input, port), Out(port, output)}, child))
	mustAdd(t, g, NewNode("source", "", nil, Provides(input), func(rc *RunCtx) error {
		if err := rc.WaitStream(func(ctx context.Context) error {
			select {
			case <-ready:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}); err != nil {
			return err
		}
		return Set(rc, input, 42)
	}))
	managedTestOK(t, g.Run(ctx, Inputs{}, WithExecWorkerReuse()))
	checkChild(1)
	checkParent(1)
}

// 容量为 1 的原生流必须在子图结束前完成绑定，否则第二次发送无法继续。
func TestSchedulingNativeSub(t *testing.T) {
	ctx := checkpointTestContext(t)
	g := mustNew(t, ctx, "parent", WithMaxRunning(2))
	child := mustNew(t, ctx, "child")
	value := NewKey[int]("value")
	check := scheduledReaders(t, g, value)
	inside, outside := NewKey[<-chan int]("inside"), NewKey[<-chan int]("outside")
	declareOut(t, child, NewPort(inside), NewPort(value))
	streamTestProduce(t, child, "producer", inside, 3, 1)
	mustAdd(t, child, NewNode("source", "", nil, Provides(value), func(rc *RunCtx) error {
		return Set(rc, value, 42)
	}))
	managedTestOK(t, Sub(g, "mount", "", []SubBind{Out(inside, outside), Out(value, value)}, child))
	values := &streamTestValues{}
	streamTestConsume(t, g, "consumer", outside, values, "out")
	managedTestOK(t, g.Run(ctx, Inputs{}, WithExecWorkerReuse()))
	values.full(t, 3, "out")
	check(1)
}

// 手写节点直接开流和确认。一个业务额度下，Send、Receive 和 EOF 都要能让对端推进。
func TestSchedulingInlineStream(t *testing.T) {
	ctx := checkpointTestContext(t)
	g := mustNew(t, ctx, "inline-stream", WithMaxRunning(1))
	sum, messages := NewKey[int]("sum"), NewKey[Stream[int]]("messages")
	check := scheduledReaders(t, g, sum)
	mustAdd(t, g, NewNode("writer", "", nil, Provides(messages), func(rc *RunCtx) error {
		w, err := OpenStream(rc, messages, WithBuffer(1))
		if err != nil {
			return err
		}
		if err := w.Send(11); err != nil {
			return err
		}
		return w.Send(31)
	}))
	mustAdd(t, g, NewNode("reader", "", Requires(messages), Provides(sum), func(rc *RunCtx) error {
		s, err := Get(rc, messages)
		if err != nil {
			return err
		}
		total := 0
		for {
			d, err := s.Receive(rc)
			if err == io.EOF {
				return Set(rc, sum, total)
			}
			if err != nil {
				return err
			}
			total += d.Value
			if err := d.Ack(); err != nil {
				return err
			}
		}
	}))
	managedTestOK(t, g.Run(ctx, Inputs{}, WithExecWorkerReuse()))
	check(1)
}

// 所有节点都进入等待后才放行，单额度下必须把派发机会交给后面的节点。
func TestSchedulingWaitStreamRendezvous(t *testing.T) {
	ctx := checkpointTestContext(t)
	g := mustNew(t, ctx, "park", WithMaxRunning(1))
	var started, resumed atomic.Int32
	all := make(chan struct{})
	for i := range 128 {
		mustAdd(t, g, NewNode(strconv.Itoa(i), "", nil, nil, func(rc *RunCtx) error {
			if started.Add(1) == 128 {
				close(all)
			}
			if err := rc.WaitStream(func(ctx context.Context) error {
				select {
				case <-all:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}); err != nil {
				return err
			}
			resumed.Add(1)
			return nil
		}))
	}
	managedTestOK(t, g.Run(ctx, Inputs{}, WithExecWorkerReuse()))
	if resumed.Load() != 128 {
		t.Fatalf("仅有 %d 个节点取回额度", resumed.Load())
	}
}
