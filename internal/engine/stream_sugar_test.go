package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Luo-root/pulse/fault"
)

func TestStreamSourceRequiresWriter(t *testing.T) {
	g := mustNew(t, t.Context(), "source")
	in, out := NewKey[Stream[int]]("in"), NewKey[Stream[int]]("out")
	sink := func(*RunCtx, int) error { return nil }
	for _, opt := range []StreamOption{WithStreamSource("orders", true), WithStreamSource("", false)} {
		for _, err := range []error{
			ConsumeStream(g, "reader", "", out, sink, opt),
			Consume(g, "reader", "", NewKey[<-chan int]("native"), sink, opt),
		} {
			if err == nil || !strings.Contains(err.Error(), "WithStreamSource") || !strings.Contains(err.Error(), "ProduceStream") {
				t.Fatalf("source on reader: %v", err)
			}
		}
	}
	managedTestOK(t, ProduceStream(g, "producer", "", in, func(_ *RunCtx, w *StreamWriter[int]) error {
		return w.Send(42)
	}, WithStreamSource("orders", true)))
	managedTestOK(t, TeeStream(g, "tee", "", in, Keys(out), WithStreamSource("copy", true)))
	managedTestOK(t, ConsumeStream(g, "reader", "", out, sink))
	managedTestOK(t, g.Run(t.Context(), Inputs{}))
}

func TestProduceStreamCancellationDuringOpen(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	host := delayedHostContext{Context: ctx, done: make(chan struct{}), release: make(chan struct{})}
	defer close(host.release)
	g := mustNew(t, host, "source")
	key := NewKey[Stream[int]]("out")
	managedTestOK(t, g.DeclareOutput(NewPort(key)))
	hooks := checkpointStreamTestHooks(new(checkpointProbe))
	open := hooks.StreamHooks.Open
	hooks.StreamHooks.Open = func(ctx context.Context, request CheckpointStreamOpen) (CheckpointStreamRecord, error) {
		record, err := open(ctx, request)
		cancel()
		close(host.done)
		return record, err
	}
	calls := 0
	managedTestOK(t, ProduceStream(g, "producer", "", key, func(*RunCtx, *StreamWriter[int]) error {
		calls++
		return nil
	}, WithStreamSource("source", true)))
	e, err := g.NewExecution(host, Inputs{}, WithExecCheckpoint("root", hooks))
	managedTestOK(t, err)
	defer e.Cancel()
	defer time.AfterFunc(5*time.Second, e.Cancel).Stop()
	_, err = SubscribeStream(e, key)
	managedTestOK(t, err)
	managedTestOK(t, e.Start())
	err = e.Wait()
	state, _ := e.slotOf(key.asRef()).snapshot()
	if !errors.Is(err, context.Canceled) || calls != 0 || state != slotReady {
		t.Fatalf("Wait=%v, calls=%d, state=%v", err, calls, state)
	}
}

func TestTeeExplicitEmptySourceCannotClaimResumability(t *testing.T) {
	g := mustNew(t, t.Context(), "tee-source")
	in, out := NewKey[Stream[int]]("in"), NewKey[Stream[int]]("out")
	managedTestOK(t, ProduceStream(g, "source", "", in, func(*RunCtx, *StreamWriter[int]) error {
		return nil
	}, WithStreamSource("source", false)))
	managedTestOK(t, TeeStream(g, "tee", "", in, Keys(out), WithStreamSource("", false)))
	managedTestOK(t, ConsumeStream(g, "sink", "", out, func(*RunCtx, int) error { return nil }))
	err := g.Run(checkpointTestContext(t), Inputs{}, WithExecCheckpoint("root", checkpointStreamTestHooks(new(checkpointProbe))))
	if !isCheckpointFailure(err) || !strings.Contains(err.Error(), "WithStreamSource") {
		t.Fatalf("empty source: %v", err)
	}
}

func TestStreamSugarMessageOptionCopies(t *testing.T) {
	caller := []MessageOption{WithMessageRetry(2, 0)}
	option := WithMessageHandling(caller...)
	caller[0] = WithMessageRetry(99, 0)
	base := streamConfig{messageOptions: make([]MessageOption, 1, 8)}
	base.messageOptions[0] = WithMessageRetry(3, 0)
	first, second := base, base
	option(&first)
	option(&second)
	first.messageOptions[0], first.messageOptions[1] = WithMessageRetry(99, 0), WithMessageRetry(99, 0)
	for _, cfg := range []streamConfig{second, newStreamConfig([]StreamOption{WithMessageHandling(), option})} {
		var message messageConfig
		for _, apply := range cfg.messageOptions {
			apply(&message)
		}
		if message.retry.Attempts != 2 {
			t.Fatalf("message option applications share caller storage: attempts=%d", message.retry.Attempts)
		}
	}
	open := newStreamConfig([]StreamOption{streamOpenOption(streamConfig{
		buf: 7, checkpointSource: CheckpointStreamSource{ID: "source", Resumable: true},
		aspects: []Aspect{Retry(2, 0)}, messageOptions: []MessageOption{WithMessageRetry(2, 0)},
	})})
	if len(open.aspects) != 0 || len(open.messageOptions) != 0 || open.buf != 7 || open.checkpointSource.ID != "source" || !open.checkpointSource.Resumable {
		t.Fatalf("OpenStream helper changed endpoint configuration: %+v", open)
	}
}

func TestStreamSugarCapturedConfigurationDoesNotChangeNode(t *testing.T) {
	g, err := New("sugar-captured-config", "", WithMaxRunning(1))
	if err != nil {
		t.Fatal(err)
	}
	input, output := NewKey[Stream[int]]("input"), NewKey[Stream[int]]("output")
	var saved []*streamConfig
	capture := func(cfg *streamConfig) { saved = append(saved, cfg) }
	if err := ProduceStream(g, "source", "", input, func(_ *RunCtx, writer *StreamWriter[int]) error { return writer.Send(7) }, WithStreamAspects(), capture); err != nil {
		t.Fatal(err)
	}
	option := WithMessageHandling(WithMessageRetry(2, 0))
	if err := TeeStream(g, "tee", "", input, Keys(output), option, capture); err != nil {
		t.Fatal(err)
	}
	calls := 0
	if err := ConsumeStream(g, "sink", "", output, func(*RunCtx, int) error {
		calls++
		if calls == 1 {
			return errors.New("retry once")
		}
		return nil
	}, option, capture); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range saved {
		cfg.buf = 99
		for i := range cfg.messageOptions {
			cfg.messageOptions[i] = WithMessageRetry(1, 0)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := g.Run(ctx, Inputs{}); err != nil || calls != 2 {
		t.Fatalf("assembled configuration changed: err=%v calls=%d", err, calls)
	}
}

// 源先接纳两条，Tee 第二次提交因分支容量 1 确定阻塞。下游随后在持有唯一
// 业务额度时 Ack 第一条并 Stop，故 Tee 恢复前必定看见停止，第二条不能确认。
func TestTeeStopBeforeCommitDoesNotAckUnforwardedInput(t *testing.T) {
	for _, reliable := range []bool{false, true} {
		t.Run(fmt.Sprintf("reliable=%t", reliable), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			g, err := New("tee-commit-stop", "", WithMaxRunning(1))
			managedTestOK(t, err)
			in, out := NewKey[Stream[int]]("input"), NewKey[Stream[int]]("output")
			sent, waiting := make(chan struct{}), make(chan struct{})
			var source, branch Stream[int]
			managedTestOK(t, ProduceStream(g, "source", "", in, func(rc *RunCtx, writer *StreamWriter[int]) error {
				var err error
				source, err = Get(rc, in)
				if err != nil {
					return err
				}
				if err := writer.Send(1); err != nil {
					return err
				}
				if err := writer.Send(2); err != nil {
					return err
				}
				close(sent)
				return nil
			}, WithBuffer(2), WithStreamSource("finite", true)))
			managedTestOK(t, TeeStream(g, "tee", "", in, Keys(out), WithBuffer(1), WithStreamAspects(
				func(rc *RunCtx, next func(*RunCtx) error) error {
					if err := teeStopWait(rc, sent); err != nil {
						return err
					}
					input, err := Get(rc, in)
					if err != nil {
						return err
					}
					rc.ctx = &teeReceiveWitness{Context: rc.ctx, input: input, entered: waiting}
					return next(rc)
				})))
			managedTestOK(t, g.Add(NewNode("sink", "", Requires(out), nil, func(rc *RunCtx) error {
				var err error
				branch, err = Get(rc, out)
				if err != nil {
					return err
				}
				first, err := branch.Receive(rc)
				if err != nil {
					return err
				}
				if first.Value != 1 {
					return fmt.Errorf("first=%v", first.Value)
				}
				if err := teeStopWait(rc, waiting); err != nil {
					return err
				}
				if got := source.Snapshot(); got.LastSequence != 2 || got.AckedThrough != 1 {
					return fmt.Errorf("did not reach second pending commit: %+v", got)
				}
				if err := first.Ack(); err != nil {
					return err
				}
				return branch.Stop(rc)
			})))
			var options []ExecOption
			var mu sync.Mutex
			var acknowledged []uint64
			if reliable {
				hooks := checkpointStreamTestHooks(&checkpointProbe{})
				hooks.StreamHooks.Commit = func(_ context.Context, record CheckpointMessageCommit) error {
					mu.Lock()
					defer mu.Unlock()
					for _, ack := range record.Inputs {
						if ack.Stream.Key == "input" {
							acknowledged = append(acknowledged, ack.Sequence)
						}
					}
					return nil
				}
				options = append(options, WithExecCheckpoint("root", hooks))
			}
			managedTestOK(t, g.Run(ctx, Inputs{}, options...))
			if got := source.Snapshot(); got.LastSequence != 2 || got.AckedThrough != 1 || got.InFlight != 0 || !got.Stopped {
				t.Fatalf("discarded input was confirmed: %+v", got)
			}
			if got := branch.Snapshot(); got.LastSequence != 1 || got.AckedThrough != 1 || !got.Stopped {
				t.Fatalf("branch accepted work after Stop: %+v", got)
			}
			if reliable && !reflect.DeepEqual(acknowledged, []uint64{1}) {
				t.Fatalf("fabricated reliable acknowledgement: %v", acknowledged)
			}
		})
	}
}

func TestTeeStopBranchFailureIsNotNormalStop(t *testing.T) {
	writer, stream, writerRC, readerRC := managedTestEndpoint[int](t, 1)
	managedTestOK(t, stream.Stop(readerRC))
	cause := errors.New("branch writer failed after Stop")
	writer.state.recordFailure(cause)
	if _, err := teeActiveOutputs([]*StreamWriter[int]{writer}, nil); !errors.Is(err, cause) {
		t.Fatalf("stopped branch failure became normal stop: %v", err)
	}
	if err := writerRC.finishStreams(nil); !errors.Is(err, cause) {
		t.Fatalf("branch chain swallowed failure: %v", err)
	}
}

// 分支变化与取消均可能发生在恢复额度时；已完成的 Receive 仍须交还交付，
// 不能为避免 Tee 多确认而把它伪报成“尚未取得”，也不能自动 Ack / Nack。
func TestTeeReceiveCompletionSurvivesCancelWhileResumingQuota(t *testing.T) {
	writer, stream, writerRC, readerRC := managedTestEndpoint[int](t, 1)
	pool := newLimiter(1)
	readerRC.lease = &runLease{pool: pool}
	managedTestOK(t, readerRC.lease.acquire(readerRC.Context()))
	defer readerRC.lease.release()
	witness := &managedResumeWitness{Context: readerRC.ctx, waiting: make(chan struct{}), resuming: make(chan struct{})}
	readerRC.ctx = witness
	changed := make(chan struct{})
	type result struct {
		delivery Delivery[int]
		err      error
	}
	outcome := make(chan result, 1)
	go func() {
		delivery, err := stream.receive(readerRC, changed)
		outcome <- result{delivery, err}
	}()
	select {
	case <-witness.waiting:
	case <-writerRC.Context().Done():
		t.Fatal(writerRC.Context().Err())
	}
	managedTestOK(t, pool.acquire(writerRC.Context()))
	var once sync.Once
	release := func() { once.Do(pool.release) }
	defer release()
	managedTestOK(t, writer.Send(9))
	select {
	case <-witness.resuming:
	case <-writerRC.Context().Done():
		t.Fatal(writerRC.Context().Err())
	}
	failure := errors.New("input failed after Tee obtained delivery")
	if err := writerRC.finishStreams(failure); err != failure {
		t.Fatal(err)
	}
	readerRC.Cancel()
	close(changed)
	select {
	case got := <-outcome:
		t.Fatalf("returned without quota: %+v", got)
	default:
	}
	release()
	select {
	case got := <-outcome:
		if got.err != nil || got.delivery.Value != 9 || !got.delivery.active() {
			t.Fatalf("completed Receive changed: %+v", got)
		}
		if s := stream.Snapshot(); s.Terminal != StreamFailed || s.Err != failure || s.AckedThrough != 0 || s.InFlight != 1 || len(stream.state.queue) != 0 {
			t.Fatalf("failure/cancel settled completed delivery: %+v", s)
		}
		managedTestOK(t, got.delivery.Ack())
	case <-writerRC.Context().Done():
		t.Fatal(writerRC.Context().Err())
	}
}

func teeStopWait(rc *RunCtx, signal <-chan struct{}) error {
	return rc.WaitStream(func(ctx context.Context) error {
		select {
		case <-signal:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}

type teeBlockedReceive struct {
	input   Stream[int]
	writer  *StreamWriter[int]
	reader  *RunCtx
	outputs []*StreamWriter[int]
	waiting <-chan struct{}
	changed <-chan struct{}
	result  chan error
	cancel  context.CancelFunc
}

func newTeeBlockedReceive(t testing.TB, fanout int) teeBlockedReceive {
	t.Helper()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	g, err := New("tee-blocked", "")
	must(err)
	in := NewKey[Stream[int]]("input")
	outs := make([]Key[Stream[int]], fanout)
	for i := range outs {
		outs[i] = NewKey[Stream[int]](fmt.Sprintf("output-%d", i))
	}
	source := NewNode("source", "", nil, Provides(in), nil)
	tee := NewNode("tee", "", Requires(in), Provides(outs...), nil)
	must(g.Add(source))
	must(g.Add(tee))
	ctx, cancel := context.WithCancel(t.Context())
	e, err := g.NewExecution(ctx, Inputs{})
	must(err)
	writerRC := newRunCtx(e, source, e.Context())
	readerRC := newRunCtx(e, tee, e.Context())
	writer, err := OpenStream(writerRC, in)
	must(err)
	outputs := make([]*StreamWriter[int], fanout)
	for i, out := range outs {
		outputs[i], err = OpenStream(readerRC, out)
		must(err)
	}
	input, err := Get(readerRC, in)
	must(err)
	witness := &managedWaitWitness{Context: readerRC.ctx, entered: make(chan struct{})}
	readerRC.ctx = witness
	return teeBlockedReceive{
		input: input, writer: writer, reader: readerRC, outputs: outputs,
		waiting: witness.entered, result: make(chan error, 1), cancel: cancel,
	}
}

func (w teeBlockedReceive) receive() {
	active, err := teeActiveOutputs(w.outputs, w.changed)
	if err == nil && active == 0 {
		err = errors.New("benchmark Tee has no active outputs")
	}
	if err == nil {
		var delivery Delivery[int]
		delivery, err = w.input.receive(w.reader, w.changed)
		if err == nil {
			if delivery.Value != 42 {
				err = fmt.Errorf("Receive = %d, want 42", delivery.Value)
			} else {
				err = delivery.Ack()
			}
		}
	}
	w.result <- err
}

var errTeeBlockedProducer = errors.New("producer failed during blocked Tee Receive")
var errTeeBlockedOutput = errors.New("branch failed during blocked Tee Receive")

type teeReceiveWakeup struct {
	name string
	wake func(teeBlockedReceive) error
	want error
}

func teeReceiveWakeups() []teeReceiveWakeup {
	return []teeReceiveWakeup{
		{"message", func(w teeBlockedReceive) error { return w.writer.Send(42) }, nil},
		{"cancel", func(w teeBlockedReceive) error { w.reader.Cancel(); return nil }, context.Canceled},
		{"stop", func(w teeBlockedReceive) error { return w.input.Stop(w.writer.rc) }, io.EOF},
		{"output-stop", func(w teeBlockedReceive) error {
			last := w.outputs[len(w.outputs)-1]
			return (Stream[int]{state: last.state}).Stop(last.rc)
		}, errStreamReceiveInterrupted},
		{"output-failure", func(w teeBlockedReceive) error {
			w.outputs[len(w.outputs)-1].state.finish(errTeeBlockedOutput)
			return nil
		}, errStreamReceiveInterrupted},
		{"producer-failure", func(w teeBlockedReceive) error { w.writer.state.finish(errTeeBlockedProducer); return nil }, errTeeBlockedProducer},
	}
}

func TestTeeBlockedReceiveWakeups(t *testing.T) {
	for _, fanout := range []int{2, 8, 32, 33} {
		for _, wakeup := range teeReceiveWakeups() {
			t.Run(fmt.Sprintf("%d/%s", fanout, wakeup.name), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w := newTeeBlockedReceive(t, fanout)
					defer w.cancel()
					w.changed = teeOutputChanges(w.outputs)
					go w.receive()
					synctest.Wait()
					select {
					case <-w.waiting:
					default:
						t.Fatal("Receive did not reach its blocking select")
					}
					select {
					case err := <-w.result:
						t.Fatalf("Receive returned before wakeup: %v", err)
					default:
					}
					managedTestOK(t, wakeup.wake(w))
					if got := <-w.result; got != wakeup.want {
						t.Fatalf("Receive = %v, want %v", got, wakeup.want)
					}
					switch wakeup.name {
					case "output-stop":
						active, err := teeActiveOutputs(w.outputs, w.changed)
						if active != fanout-1 || err != nil {
							t.Fatalf("Tee branch scan = %d branches, %v", active, err)
						}
					case "output-failure":
						if _, err := teeActiveOutputs(w.outputs, w.changed); err != errTeeBlockedOutput {
							t.Fatalf("Tee branch scan = %v, want %v", err, errTeeBlockedOutput)
						}
					}
				})
			})
		}
	}
}

func TestTeeOutputChangesCoalesceAcrossScans(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newTeeBlockedReceive(t, 4)
		defer w.cancel()
		stop := func(i int) {
			output := w.outputs[i]
			managedTestOK(t, (Stream[int]{state: output.state}).Stop(output.rc))
		}

		// 流从 OpenStream 返回时已经发布，下游可以在登记通知前 Stop。
		stop(0)
		w.changed = teeOutputChanges(w.outputs)
		if active, err := teeActiveOutputs(w.outputs, w.changed); active != 3 || err != nil {
			t.Fatalf("first scan = %d, %v, want 3, nil", active, err)
		}

		// 两个分支都在扫描与等待之间变化，共用一个待接收通知。
		stop(1)
		stop(2)
		result := make(chan error, 1)
		go func() { _, err := w.input.receive(w.reader, w.changed); result <- err }()
		synctest.Wait()
		select {
		case got := <-result:
			if got != errStreamReceiveInterrupted {
				t.Fatalf("Receive = %v, want branch notification", got)
			}
		default:
			t.Fatal("Receive did not wake for branch stops after scan")
		}
		if active, err := teeActiveOutputs(w.outputs, w.changed); active != 1 || err != nil {
			t.Fatalf("second scan = %d, %v, want 1, nil", active, err)
		}

		stop(3)
		if active, err := teeActiveOutputs(w.outputs, w.changed); active != 0 || err != nil {
			t.Fatalf("third scan = %d, %v, want 0, nil", active, err)
		}
	})
}

func BenchmarkTeeBlockedReceive(b *testing.B) {
	for _, fanout := range []int{2, 8, 32} {
		for _, wakeup := range teeReceiveWakeups() {
			b.Run(fmt.Sprintf("%d/%s", fanout, wakeup.name), func(b *testing.B) {
				var wakeTime time.Duration
				// 成批装配端点，计时仅覆盖分支采样、接收等待及唤醒，不混入建图成本。
				batch := make([]teeBlockedReceive, 32)
				n := 0
				for b.Loop() {
					if n%len(batch) == 0 {
						b.StopTimer()
						for i := range batch {
							batch[i] = newTeeBlockedReceive(b, fanout)
							batch[i].changed = teeOutputChanges(batch[i].outputs)
						}
						b.StartTimer()
					}
					w := batch[n%len(batch)]
					go w.receive()
					<-w.waiting
					// Done 的求值见证空队列等待。让接收者继续到 select 再发送通知。
					runtime.Gosched()
					started := time.Now()
					if err := wakeup.wake(w); err != nil {
						b.Fatal(err)
					}
					if got := <-w.result; got != wakeup.want {
						b.Fatalf("Receive = %v, want %v", got, wakeup.want)
					}
					wakeTime += time.Since(started)
					w.cancel()
					n++
				}
				for i := range batch {
					batch[i].cancel()
				}
				b.ReportMetric(float64(wakeTime.Nanoseconds())/float64(b.N), "wake-ns/op")
				b.ReportAllocs()
			})
		}
	}
}

type teeReceiveWitness struct {
	context.Context
	input   Stream[int]
	entered chan struct{}
	once    sync.Once
}

func (w *teeReceiveWitness) Done() <-chan struct{} {
	if w.input.Snapshot().AckedThrough == 1 {
		w.once.Do(func() { close(w.entered) })
	}
	return w.Context.Done()
}

// 下游等到 Tee 已确认第一条并进入下一次 Receive 才 Stop；无须靠 sleep 猜窗口。
func TestTeeStopInterruptsPendingReceive(t *testing.T) {
	for _, next := range []bool{false, true} {
		t.Run(fmt.Sprintf("next=%t", next), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			g, err := New("tee-stop", "", WithMaxRunning(1))
			managedTestOK(t, err)
			in, out := NewKey[Stream[int]]("input"), NewKey[Stream[int]]("output")
			waiting, stopped := make(chan struct{}), make(chan struct{})
			var endpoint Stream[int]
			managedTestOK(t, ProduceStream(g, "source", "", in, func(rc *RunCtx, writer *StreamWriter[int]) error {
				var err error
				endpoint, err = Get(rc, in)
				if err != nil {
					return err
				}
				if err := writer.Send(1); err != nil {
					return err
				}
				if err := rc.WaitStream(func(ctx context.Context) error {
					select {
					case <-stopped:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}); err != nil {
					return err
				}
				if next {
					if err := writer.Send(2); err != nil && err != fault.ErrStreamStopped {
						return err
					}
				}
				for {
					endpoint.state.mu.Lock()
					if endpoint.state.stopped {
						endpoint.state.mu.Unlock()
						return nil
					}
					changed := endpoint.state.watchLocked()
					endpoint.state.mu.Unlock()
					if err := waitMessageCapacity(rc, changed, endpoint.state.sourceKey); err != nil {
						return err
					}
				}
			}, WithBuffer(1)))
			managedTestOK(t, TeeStream(g, "tee", "", in, Keys(out), WithStreamAspects(func(rc *RunCtx, next func(*RunCtx) error) error {
				input, err := Get(rc, in)
				if err != nil {
					return err
				}
				rc.ctx = &teeReceiveWitness{Context: rc.ctx, input: input, entered: waiting}
				return next(rc)
			})))
			managedTestOK(t, g.Add(NewNode("sink", "", Requires(out), nil, func(rc *RunCtx) error {
				stream, err := Get(rc, out)
				if err != nil {
					return err
				}
				delivery, err := stream.Receive(rc)
				if err != nil {
					return err
				}
				if err := delivery.Ack(); err != nil {
					return err
				}
				if err := rc.WaitStream(func(ctx context.Context) error {
					select {
					case <-waiting:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}); err != nil {
					return err
				}
				if err := stream.Stop(rc); err != nil {
					return err
				}
				close(stopped)
				return nil
			})))
			err = g.Run(ctx, Inputs{})
			if err != nil || endpoint.Snapshot().AckedThrough != 1 || !endpoint.Snapshot().Stopped {
				t.Fatalf("all branch Stop failed to interrupt input: Run=%v input=%+v", err, endpoint.Snapshot())
			}
		})
	}
}

// 独立确认层控制，防止为修 Tee 而把普通零输出处理也拒绝。
func TestTeeStopPreservesExplicitZeroOutputHandling(t *testing.T) {
	writer, stream, writerRC, readerRC := managedTestEndpoint[int](t, 1)
	managedTestOK(t, writer.Send(7))
	delivery, err := stream.Receive(readerRC)
	managedTestOK(t, err)
	managedTestOK(t, HandleMessage(readerRC, delivery, func(*RunCtx, int) error { return fault.NoValue() }))
	managedTestOK(t, writerRC.finishStreams(nil))
	if _, err := stream.Receive(readerRC); !errors.Is(err, io.EOF) {
		t.Fatalf("Receive=%v", err)
	}
	if got := stream.Snapshot(); got.AckedThrough != 1 {
		t.Fatalf("zero-output processing=%+v", got)
	}
}
