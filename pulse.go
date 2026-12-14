package pulse

import (
	"github.com/Luo-root/pulse/flow"
	"github.com/Luo-root/pulse/internal/engine"
)

//go:generate go run ./scripts/genfacade.go

// New 创建可复用的工作流定义。graphID 用于区分观测记录中的图，不能为空。
// description 可留空。opts 按顺序设置图的默认运行策略，忽略 nil 选项，每次执行可单独覆盖。
func New(graphID, description string, opts ...flow.Option) (*flow.Graph, error) {
	return engine.New(graphID, description, opts...)
}

// NewNode 构造节点，复制输入、输出与切面声明。description 可留空。
// 用 [flow.Requires]、[flow.Provides] 和 [flow.Deps] 声明依赖，再用图的 Add 方法登记节点。
func NewNode(id, description string, requires, provides []flow.KeyRef, run func(*flow.RunCtx) error, aspects ...flow.Aspect) *flow.Node {
	return engine.NewNode(id, description, requires, provides, run, aspects...)
}

// NewKey 创建名为 name、值类型为 T 的槽位键。同一张图中的同名键必须使用同一类型。
func NewKey[T any](name string) flow.Key[T] {
	return engine.NewKey[T](name)
}

// NewPort 从键创建静态端口，供图的 DeclareInput 和 DeclareOutput 使用。
// 每次执行的输入值通过 [flow.Seed] 或 [flow.SkipSeed] 提供。
func NewPort[T any](k flow.Key[T]) flow.Port {
	return engine.NewPort(k)
}

// NewRegistry 创建独立的注册表，供声明式装配登记节点运行函数和类型化键。
func NewRegistry() *flow.Registry {
	return engine.NewRegistry()
}
