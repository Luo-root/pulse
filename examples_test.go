package pulse_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/Luo-root/pulse"
	"github.com/Luo-root/pulse/flow"
)

func ExampleNew() {
	resultKey := pulse.NewKey[int]("result")
	graph, err := pulse.New("basic-workflow", "生成并读取一个值")
	if err != nil {
		panic(err)
	}
	if err := graph.Add(pulse.NewNode("produce", "生成值", nil, flow.Provides(resultKey), func(rc *flow.RunCtx) error {
		return flow.Set(rc, resultKey, 42)
	})); err != nil {
		panic(err)
	}
	if err := graph.Add(pulse.NewNode("consume", "读取值", flow.Requires(resultKey), nil, func(rc *flow.RunCtx) error {
		value, err := flow.Get(rc, resultKey)
		if err != nil {
			return err
		}
		fmt.Println(value)
		return nil
	})); err != nil {
		panic(err)
	}
	if err := graph.Run(context.Background(), flow.Inputs{}); err != nil {
		panic(err)
	}
	// Output: 42
}

func ExampleNew_retryPolicy() {
	busy := errors.New("服务繁忙")
	policy := flow.RetryPolicy{
		Attempts: 3,
		RetryIf:  func(err error) bool { return errors.Is(err, busy) },
	}
	g, err := pulse.New("order", "查询订单")
	if err != nil {
		panic(err)
	}
	calls := 0
	if err := g.Add(pulse.NewNode("fetch", "读取订单", nil, nil, func(*flow.RunCtx) error {
		calls++
		if calls == 1 {
			return busy
		}
		return nil
	}, policy.Aspect())); err != nil {
		panic(err)
	}
	if err := g.Run(context.Background(), flow.Inputs{}); err != nil {
		panic(err)
	}
	fmt.Println(calls)
	// Output: 2
}
