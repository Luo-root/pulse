package pulse_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Luo-root/pulse"
	"github.com/Luo-root/pulse/fault"
	"github.com/Luo-root/pulse/flow"
)

func hostStreamGraph(t *testing.T, opts ...flow.Option) (*flow.Graph, flow.Key[flow.Stream[int]], context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	g, err := pulse.New("host-stream", "", append([]flow.Option{flow.WithMaxRunning(1)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	key := pulse.NewKey[flow.Stream[int]]("tokens")
	if err := g.DeclareOutput(pulse.NewPort(key)); err != nil {
		t.Fatal(err)
	}
	return g, key, ctx
}

func TestHostStreamReceivesBeforeWriterReturns(t *testing.T) {
	g, key, ctx := hostStreamGraph(t)
	release := make(chan struct{})
	returned := make(chan struct{})
	if err := g.Add(pulse.NewNode("source", "", nil, flow.Provides(key), func(rc *flow.RunCtx) error {
		defer close(returned)
		writer, err := flow.OpenStream(rc, key)
		if err != nil {
			return err
		}
		if err := writer.Send(7); err != nil {
			return err
		}
		select {
		case <-release:
			return nil
		case <-rc.Context().Done():
			return rc.Context().Err()
		}
	})); err != nil {
		t.Fatal(err)
	}
	e, err := g.NewExecution(ctx, flow.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Cancel()
	sub, err := flow.SubscribeStream(e, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Receive(ctx); !errors.Is(err, fault.ErrGraphNotStarted) {
		t.Fatalf("read before Start = %v", err)
	}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	message, err := sub.Receive(ctx)
	if err != nil || message.Value != 7 {
		t.Fatalf("first message=%+v err=%v", message, err)
	}
	select {
	case <-returned:
		t.Fatal("first message was delayed until source returned")
	default:
	}
	if _, _, err := flow.ReadOutput(e, key); err == nil {
		t.Fatal("ReadOutput was allowed before Wait")
	}
	if err := message.Ack(); err != nil {
		t.Fatal(err)
	}
	close(release)
	if _, err := sub.Receive(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("terminal read = %v", err)
	}
	if err := e.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestHostStreamWaitRequiresCompletedTailConfirmation(t *testing.T) {
	sourceDone := make(chan struct{})
	g, key, ctx := hostStreamGraph(t, flow.WithObserver(flow.ObserverFunc{
		Finished: func(_ flow.Site, id string, _ flow.NodeFinishReason, _ error) {
			if id == "source" {
				close(sourceDone)
			}
		},
	}))
	if err := g.Add(pulse.NewNode("source", "", nil, flow.Provides(key), func(rc *flow.RunCtx) error {
		writer, err := flow.OpenStream(rc, key, flow.WithBuffer(2))
		if err != nil {
			return err
		}
		for _, v := range []int{4, 5} {
			if err := writer.Send(v); err != nil {
				return err
			}
		}
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	e, err := g.NewExecution(ctx, flow.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := flow.SubscribeStream(e, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	defer e.Cancel()
	waited := make(chan error, 1)
	go func() { waited <- e.Wait() }()
	select {
	case <-sourceDone:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// 实际写端已完成，宿主仍欠两条确认；不能提前把整轮报成成功。
	select {
	case err := <-waited:
		t.Fatalf("Wait finished before host confirmation: %v", err)
	default:
	}
	for _, want := range []int{4, 5} {
		message, err := sub.Receive(ctx)
		if err != nil || message.Value != want {
			t.Fatalf("completed source tail: value=%d err=%v want=%d", message.Value, err, want)
		}
		if err := message.Ack(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := sub.Receive(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("tail terminal = %v", err)
	}
	select {
	case err := <-waited:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestHostStreamRegistrationAndSkip(t *testing.T) {
	g, key, ctx := hostStreamGraph(t)
	if err := g.Add(pulse.NewNode("source", "", nil, flow.Provides(key), func(*flow.RunCtx) error { return nil })); err != nil {
		t.Fatal(err)
	}
	e, err := g.NewExecution(ctx, flow.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []flow.Key[flow.Stream[int]]{pulse.NewKey[flow.Stream[int]]("internal"), {}} {
		if _, err := flow.SubscribeStream(e, invalid); err == nil ||
			!strings.Contains(err.Error(), "not a declared stream output") || !errors.Is(err, fault.ErrUndeclared) {
			t.Fatalf("SubscribeStream with key %q = %v, want the declaration error", invalid.Name(), err)
		}
	}
	wrongType := pulse.NewKey[flow.Stream[string]](key.Name())
	if _, err := flow.SubscribeStream(e, wrongType); !errors.Is(err, fault.ErrUndeclared) || !strings.Contains(err.Error(), "not a declared stream output") {
		t.Fatalf("SubscribeStream with mismatched type = %v, want the declaration error", err)
	}
	sub, err := flow.SubscribeStream(e, pulse.NewKey[flow.Stream[int]](key.Name()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := flow.SubscribeStream(e, key); err == nil || errors.Is(err, fault.ErrUndeclared) {
		t.Fatalf("duplicate subscription = %v", err)
	}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := flow.SubscribeStream(e, key); !errors.Is(err, fault.ErrGraphStarted) {
		t.Fatalf("late registration = %v", err)
	}
	if _, err := flow.SubscribeStream(e, wrongType); !errors.Is(err, fault.ErrGraphStarted) {
		t.Fatalf("late registration with mismatched type = %v, want ErrGraphStarted", err)
	}
	if _, err := sub.Receive(ctx); !errors.Is(err, fault.ErrSkipped) {
		t.Fatalf("unopened stream must be skipped: %v", err)
	}
	if err := e.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestHostStreamSubscriptionMakesPassThroughInputRequired(t *testing.T) {
	g, key, ctx := hostStreamGraph(t)
	if err := g.DeclareInput(pulse.NewPort(key)); err != nil {
		t.Fatal(err)
	}
	e, err := g.NewExecution(ctx, flow.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := flow.SubscribeStream(e, key); err != nil {
		t.Fatal(err)
	}
	if err := e.Start(); err == nil {
		e.Cancel()
		t.Fatal("required host pass-through was allowed to wait forever for an unfed inlet")
	}
	var inputs flow.Inputs
	if err := flow.SkipSeed(&inputs, key); err != nil {
		t.Fatal(err)
	}
	e, err = g.NewExecution(ctx, inputs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := flow.SubscribeStream(e, key); err != nil {
		t.Fatal(err)
	}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	if err := e.Wait(); err != nil {
		t.Fatalf("explicit normal skip = %v", err)
	}
}

func TestHostStreamCannotSplitAnInternalReader(t *testing.T) {
	g, key, ctx := hostStreamGraph(t)
	if err := g.Add(pulse.NewNode("source", "", nil, flow.Provides(key), nil)); err != nil {
		t.Fatal(err)
	}
	if err := g.Add(pulse.NewNode("sink", "", flow.Requires(key), nil, nil)); err != nil {
		t.Fatal(err)
	}
	e, err := g.NewExecution(ctx, flow.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := flow.SubscribeStream(e, key); err != nil {
		t.Fatal(err)
	}
	if err := e.Start(); err == nil {
		t.Fatal("host and graph reader silently share one group")
	}
}

func TestHostStreamRejectsRuntimeAliasReadingGroups(t *testing.T) {
	for _, readers := range []string{"two-subscriptions", "subscription-and-node"} {
		t.Run(readers, func(t *testing.T) {
			g, original, ctx := hostStreamGraph(t)
			alias := pulse.NewKey[flow.Stream[int]]("alias")
			managedPublicOK(t, g.Add(pulse.NewNode("source", "", nil, flow.Provides(original, alias), func(rc *flow.RunCtx) error {
				if _, err := flow.OpenStream(rc, original); err != nil {
					return err
				}
				stream, err := flow.Get(rc, original)
				if err != nil {
					return err
				}
				return flow.Set(rc, alias, stream)
			})))
			other := `host output "alias"`
			if readers == "two-subscriptions" {
				managedPublicOK(t, g.DeclareOutput(pulse.NewPort(alias)))
			} else {
				other = `node "<host>"`
				managedPublicOK(t, flow.ConsumeStream(g, "<host>", "", alias, func(*flow.RunCtx, int) error { return nil }))
			}
			exec, err := g.NewExecution(ctx, flow.Inputs{})
			managedPublicOK(t, err)
			defer exec.Cancel()
			_, err = flow.SubscribeStream(exec, original)
			managedPublicOK(t, err)
			if readers == "two-subscriptions" {
				_, err = flow.SubscribeStream(exec, alias)
				managedPublicOK(t, err)
			}
			managedPublicOK(t, exec.Start())
			err = exec.Wait()
			if err == nil || !strings.Contains(err.Error(), "independent readers") ||
				!strings.Contains(err.Error(), `host output "tokens"`) || !strings.Contains(err.Error(), other) {
				t.Fatalf("runtime alias conflict: Wait = %v", err)
			}
		})
	}
}
