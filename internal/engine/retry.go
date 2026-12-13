package engine

import (
	"errors"
	"math"
	"math/rand/v2"
	"time"
)

// RetryPolicy 为节点与消息提供相同的重试决策。零值只尝试一次。
// Aspect 和 MessageOption 按值保存配置。并发复用时，RetryIf 也须支持并发调用。
//
// 只有当前尝试失败、仍有次数且运行时允许重试时，才同步调用 RetryIf。
// 返回 false 会保留本次错误。回调应快速返回，panic 按错误检查失败处理。
// 首次重试等待 Delay，指数模式每次翻倍。先限制上限，再在 (0, 间隔] 内均匀抽取抖动值。
// 启用检查点时只支持固定间隔和 MaxDelay，设置 RetryIf、Exponential 或 Jitter
// 会在进入该重试边界时以 CheckpointError 终止执行。
type RetryPolicy struct {
	Attempts    int              // 包括首次调用，非正数按一次处理。
	Delay       time.Duration    // 初始间隔，非正数立即重试。
	MaxDelay    time.Duration    // 间隔上限，非正数采用 time.Duration 的最大值。
	Exponential bool             // 失败后逐次翻倍。
	Jitter      bool             // 对每次正间隔独立采样。
	RetryIf     func(error) bool // nil 表示允许重试所有可重试错误。
}

func (p RetryPolicy) normalized() RetryPolicy {
	p.Attempts = max(p.Attempts, 1)
	if p.MaxDelay <= 0 {
		p.MaxDelay = math.MaxInt64
	}
	p.Delay = min(max(p.Delay, 0), p.MaxDelay)
	return p
}

// 现有检查点游标只记录次数，没有提前停止决定和下次可执行时间。
// 在打开内层尝试之前锁存配置错误，防止误记为一次业务失败。
func (p RetryPolicy) checkCheckpoint(e *Execution) error {
	if p.RetryIf != nil || p.Exponential || p.Jitter {
		return e.stopCheckpoint("retry policy", errors.New("checkpoint retry requires a fixed delay without RetryIf, Exponential or Jitter"))
	}
	return nil
}

// next 的调用方已经处理成功、跳过、可靠错误和取消。attempt 从 1 开始。
func (p RetryPolicy) next(attempt int, err error) (time.Duration, error) {
	if attempt >= p.Attempts {
		return 0, err
	}
	if p.RetryIf != nil {
		stop := inspectNodeError(func() error {
			// 消息处理已给独立的 RPC 取消错误标记来源。筛选器看业务回调的
			// 原因，提前停止时仍返回带来源的错误，沿用执行终态分类。
			cause := err
			switch classified := err.(type) {
			case *executionFailure:
				cause = classified.cause
			case *executionCancellation:
				return err
			case *nodePanicError:
				if classified.inspection {
					return err
				}
			}
			if !p.RetryIf(cause) {
				return err
			}
			return nil
		})
		if stop != nil {
			return 0, stop
		}
	}
	return p.interval(attempt, rand.Int64N), nil
}

func (p RetryPolicy) interval(attempt int, sample func(int64) int64) time.Duration {
	delay := p.Delay
	if p.Exponential {
		// 先右移上限判定能否翻倍，避免大次数下左移溢出或逐次累乘。
		shift := attempt - 1
		if delay > p.MaxDelay>>shift {
			delay = p.MaxDelay
		} else {
			delay <<= shift
		}
	}
	if p.Jitter && delay > 0 {
		return time.Duration(sample(int64(delay)) + 1)
	}
	return delay
}
