// Package scheduler 管理单次执行中普通节点的输入计数、就绪顺序和派发位置。
// 调用者串行更新队列，在锁外执行节点，并负责实际业务额度和生命周期。
package scheduler
