// Package yaml 解析和装配声明式工作流。
//
// [Analyze] 按文档中的类型标签预览接线。[Load] 和 [LoadFile] 结合注册表
// 解析键、普通节点的 uses 和子图挂载，返回可复用的图定义与 [SeedPlan]。
// 用 Registry.TypeTagOf 查询配置中的类型标签。每次执行前调用 [SeedPlan.Inputs]
// 解析本轮输入，再将其交给 Graph.Run 或 Graph.NewExecution。文档的根图 outputs
// 须经 [LoadOptions] 的 AllowedOutputs 授权。保留执行句柄并成功完成 Wait 后，
// 用 [SeedPlan.Outputs] 返回的端口逐个读取本次结果。
//
// 本包使用 gopkg.in/yaml.v3 解码配置，通过 [github.com/Luo-root/pulse] 构造对象，
// 并使用 [github.com/Luo-root/pulse/flow] 的工作流类型。
package yaml
