// Package flow 提供工作流类型、依赖声明、节点读写和执行控制。
// 使用 [github.com/Luo-root/pulse] 的构造函数创建图、节点、键、端口和注册表。
//
// # 图定义与执行
//
// [Graph] 保存可复用的定义。用 [Requires] 和 [Provides] 声明 [Node] 的输入和输出，
// 调用 Graph.Add 登记节点。节点通过 [RunCtx]、[Get] 和 [Set] 操作本轮数据。
// Graph.Validate 返回 [ValidationReport]，校验通过后封闭整棵定义树。
//
// 用 [Seed] 或 [SkipSeed] 准备本轮 [Inputs]。只需等待完成时调用 Graph.Run。
// 需要读取结果时，用 Graph.NewExecution 创建 [Execution]，成功 Start 后调用 Wait。
// Wait 成功后，用 [ReadOutput] 读取已声明的出口。Graph.Topology 展示静态接线，
// Execution.Snapshot 展示当前进度，[Observer] 接收生命周期事件。
// 设置正数并发额度后，可用 [WithExecWorkerReuse] 让就绪的普通节点复用工作协程。
// [RetryPolicy] 用同一套错误判定和退避参数配置节点切面与单条消息处理。
//
// # 流与检查点
//
// [Stream] 由生产者写入，由读取者接收并确认交付。宿主用 [SubscribeStream]
// 在 Start 前登记读取组。每个读取组负责读完并确认消息，或显式停止。
// [WithExecCheckpoint] 为本轮执行安装 [CheckpointHooks]，由集成方负责可靠存储。
//
// 工作流类型通过别名共享同一套实现。用 go doc github.com/Luo-root/pulse/flow Graph
// 等类型查询命令查看方法签名与说明。
package flow
