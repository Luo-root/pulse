package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Luo-root/pulse/fault"
)

func TestRetryPolicyIntervals(t *testing.T) {
	for _, p := range []RetryPolicy{{}, {Attempts: -1, Delay: -1, MaxDelay: -1}} {
		p = p.normalized()
		if p.Attempts != 1 || p.interval(1, nil) != 0 {
			t.Fatalf("非正配置 = %+v", p)
		}
	}
	p := RetryPolicy{Delay: 10, MaxDelay: 25, Exponential: true, Jitter: true}.normalized()
	for attempt, want := range map[int]time.Duration{1: 10, 2: 20, 3: 25, math.MaxInt: 25} {
		low := p.interval(attempt, func(int64) int64 { return 0 })
		high := p.interval(attempt, func(n int64) int64 { return n - 1 })
		if low != 1 || high != want {
			t.Fatalf("尝试 %d 后的间隔范围 = %v 至 %v，期望 1ns 至 %v", attempt, low, high, want)
		}
	}
	p = RetryPolicy{Delay: 1 << 62, Exponential: true}.normalized()
	if got := p.interval(2, nil); got != math.MaxInt64 {
		t.Fatalf("翻倍溢出时的间隔 = %v", got)
	}
}

func TestRetryPolicyStopsBeforeAnotherAttempt(t *testing.T) {
	for _, mode := range []string{"skip", "unknown", "panic", "cancel", "budget"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				attempts, decisions := 0, 0
				cause := errors.New("业务失败")
				p := RetryPolicy{Attempts: 2, Delay: time.Hour, Jitter: true, RetryIf: func(error) bool {
					decisions++
					if mode == "panic" {
						panic(fault.NoValue())
					}
					return true
				}}
				if mode == "budget" {
					p.Attempts = 1
				}
				g := mustNew(t, ctx, mode, WithObserver(ObserverFunc{Aspect: func(event AspectEvent) {
					if mode == "cancel" && event.Phase == AspectBackoffStarted {
						cancel()
					}
				}}))
				mustAdd(t, g, NewNode("call", "", nil, nil, func(*RunCtx) error {
					attempts++
					switch mode {
					case "skip":
						return fault.NoValue()
					case "unknown":
						return &fault.CheckpointError{Operation: "commit", Err: cause}
					default:
						return cause
					}
				}, p.Aspect()))
				err := runOn(g)
				if attempts != 1 {
					t.Fatalf("进入了 %d 次尝试", attempts)
				}
				switch mode {
				case "cancel":
					if decisions != 1 || !errors.Is(err, context.Canceled) {
						t.Fatalf("退避取消 = %v，决策 %d 次", err, decisions)
					}
				case "panic":
					if decisions != 1 || !isErrorInspectionFailure(err) {
						t.Fatalf("策略异常 = %v，决策 %d 次", err, decisions)
					}
				default:
					if mode == "skip" {
						cause = nil
					}
					if decisions != 0 || !errors.Is(err, cause) {
						t.Fatalf("终止原因 = %v，决策 %d 次", err, decisions)
					}
				}
			})
		})
	}
}

func TestRetryPolicyNodeAndMessage(t *testing.T) {
	for _, kind := range []string{"node", "message"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transient := errors.New("暂时失败")
				cause := &time.ParseError{Value: "非法日期"}
				permanent := fmt.Errorf("参数错误: %w", cause)
				decisions := 0
				policy := RetryPolicy{
					Attempts: 6, Delay: time.Millisecond, Exponential: true, MaxDelay: 3 * time.Millisecond,
					RetryIf: func(err error) bool {
						decisions++
						return errors.Is(err, transient)
					},
				}
				key := NewKey[int]("value")
				start := time.Now()
				var elapsed []time.Duration
				run := func(rc *RunCtx) error {
					elapsed = append(elapsed, time.Since(start))
					if err := Set(rc, key, len(elapsed)); err != nil {
						return err
					}
					if len(elapsed) == 4 {
						return permanent
					}
					return transient
				}
				var err error
				if kind == "node" {
					trace := &aspectTrace{}
					g := mustNew(t, t.Context(), "policy", WithObserver(trace.observer()))
					mustAdd(t, g, NewNode("call", "", nil, Provides(key), run, policy.Aspect()))
					err = runOn(g)
					if state, _ := slotOn(g, key.asRef()); state != slotSkipped {
						t.Fatalf("失败写集泄漏，状态 = %v", state)
					}
					var delays []time.Duration
					for _, event := range trace.snapshot() {
						if event.Phase == AspectBackoffStarted {
							delays = append(delays, event.Delay)
						}
					}
					if !reflect.DeepEqual(delays, []time.Duration{time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond}) {
						t.Fatalf("观察到退避 = %v", delays)
					}
				} else {
					f := newMessageTestFixture(t, 1)
					key = f.value
					err = HandleMessage(f.rc, f.delivery(t, 42), func(rc *RunCtx, value int) error {
						if err := f.writer.Send(value); err != nil {
							return err
						}
						return run(rc)
					}, policy.MessageOption())
					messageTestNoCommit(t, f)
				}
				var parsed *time.ParseError
				if !errors.Is(err, permanent) || !errors.As(err, &parsed) || parsed != cause || decisions != 4 {
					t.Fatalf("提前停止 = %v，决策 %d 次", err, decisions)
				}
				want := []time.Duration{0, time.Millisecond, 3 * time.Millisecond, 6 * time.Millisecond}
				if !reflect.DeepEqual(elapsed, want) {
					t.Fatalf("尝试时刻 = %v，期望 %v", elapsed, want)
				}
			})
		})
	}
}

func TestRetryPolicyNestedBudgets(t *testing.T) {
	cause := errors.New("业务失败")
	inner := RetryPolicy{Attempts: 5, RetryIf: func(error) bool { return false }}
	outer := RetryPolicy{Attempts: 2, RetryIf: func(err error) bool { return errors.Is(err, cause) }}
	g := mustNew(t, t.Context(), "nested")
	calls := 0
	mustAdd(t, g, NewNode("call", "", nil, nil, func(*RunCtx) error {
		calls++
		return cause
	}, outer.Aspect(), inner.Aspect()))
	if err := runOn(g); calls != 2 || !errors.Is(err, cause) {
		t.Fatalf("内层提前停止后外层调用 %d 次，结果 = %v", calls, err)
	}
}

func TestRetryPolicyMessageTerminalError(t *testing.T) {
	for _, cause := range []error{
		&executionCancellation{cause: context.Canceled},
		&nodePanicError{inspection: true, value: "error"},
	} {
		for _, mode := range []string{"legacy", "default", "allow"} {
			t.Run(fmt.Sprintf("%T/%s", cause, mode), func(t *testing.T) {
				f := newMessageTestFixture(t, 1)
				calls, decisions := 0, 0
				policy := RetryPolicy{Attempts: 2}
				if mode == "allow" {
					policy.RetryIf = func(error) bool { decisions++; return true }
				}
				option := policy.MessageOption()
				if mode == "legacy" {
					option = WithMessageRetry(2, 0)
				}
				err := HandleMessage(f.rc, f.delivery(t, 42), func(*RunCtx, int) error {
					calls++
					if calls == 1 {
						return fmt.Errorf("内层执行: %w", cause)
					}
					return nil
				}, option)
				if !errors.Is(err, cause) || calls != 1 || decisions != 0 || f.input.Snapshot().AckedThrough != 0 {
					t.Fatalf("终止错误被重试或确认，调用 %d，决策 %d，结果 %v，状态 %+v", calls, decisions, err, f.input.Snapshot())
				}
			})
		}
	}
}

func TestRetryPolicyMessageRPCError(t *testing.T) {
	f := newMessageTestFixture(t, 1)
	cause := fmt.Errorf("远端超时: %w", context.DeadlineExceeded)
	p := RetryPolicy{Attempts: 2, RetryIf: func(err error) bool { return err == cause }}
	calls := 0
	err := HandleMessage(f.rc, f.delivery(t, 42), func(*RunCtx, int) error {
		calls++
		if calls == 1 {
			return cause
		}
		return nil
	}, p.MessageOption())
	if err != nil || calls != 2 || f.input.Snapshot().AckedThrough != 1 {
		t.Fatalf("独立 RPC 超时后调用 %d 次，结果 = %v，状态 = %+v", calls, err, f.input.Snapshot())
	}
}

func TestRetryPolicyCheckpoint(t *testing.T) {
	for _, kind := range []string{"node", "message", "fixed"} {
		t.Run(kind, func(t *testing.T) {
			ctx := checkpointTestContext(t)
			g := mustNew(t, ctx, "policy")
			probe := &checkpointProbe{}
			hooks := checkpointStreamTestHooks(probe)
			p := RetryPolicy{Attempts: 2, Exponential: true}
			calls, opened := 0, 0
			if kind == "message" {
				p = RetryPolicy{Attempts: 2, RetryIf: func(error) bool { return false }}
				hooks.StreamHooks.OpenMessage = func(context.Context, CheckpointMessageAttemptRequest) (CheckpointMessageAttempt, error) {
					opened++
					return CheckpointMessageAttempt{}, errors.New("意外进入消息尝试")
				}
				key := NewKey[Stream[int]]("stream")
				messageTestOK(t, ProduceStream(g, "source", "", key, func(_ *RunCtx, w *StreamWriter[int]) error {
					return w.Send(42)
				}, WithStreamSource("source", true)))
				messageTestOK(t, ConsumeStream(g, "sink", "", key, func(*RunCtx, int) error {
					calls++
					return nil
				}, WithMessageHandling(p.MessageOption())))
			} else {
				if kind == "fixed" {
					p = RetryPolicy{Attempts: 2, Delay: time.Hour, MaxDelay: time.Nanosecond}
				}
				mustAdd(t, g, NewNode("call", "", nil, nil, func(*RunCtx) error {
					calls++
					if calls == 1 {
						return errors.New("第一次失败")
					}
					return nil
				}, p.Aspect()))
			}
			err := g.Run(ctx, Inputs{}, WithExecCheckpoint("root", hooks))
			if kind == "fixed" {
				if err != nil || calls != 2 || len(probe.failures) != 1 || len(probe.commits) != 1 {
					t.Fatalf("固定间隔重试 = %v，调用 %d 次，失败 %v，提交 %v", err, calls, probe.failures, probe.commits)
				}
				return
			}
			var failure *fault.CheckpointError
			if !errors.As(err, &failure) || failure.Operation != "retry policy" || calls != 0 || opened != 0 || len(probe.failures) != 0 {
				t.Fatalf("策略拒绝 = %v，调用 %d 次，打开消息 %d 次，失败 %v", err, calls, opened, probe.failures)
			}
			for _, req := range probe.opens {
				if req.Boundary != "" {
					t.Fatalf("意外打开尝试 %s", req.Boundary)
				}
			}
		})
	}
}

func BenchmarkRetryPolicy(b *testing.B) {
	for name, policy := range map[string]RetryPolicy{
		"fixed": {Attempts: 4, Delay: time.Second},
		"adaptive": {Attempts: 4, Delay: time.Second, MaxDelay: 3 * time.Second,
			Exponential: true, Jitter: true, RetryIf: func(error) bool { return true }},
	} {
		b.Run(name, func(b *testing.B) {
			p := policy.normalized()
			cause := errors.New("限流")
			b.ReportAllocs()
			for b.Loop() {
				if delay, stop := p.next(3, cause); stop != nil || delay < 1 || delay > 3*time.Second {
					b.Fatalf("间隔 %v，结果 %v", delay, stop)
				}
			}
		})
	}
}
