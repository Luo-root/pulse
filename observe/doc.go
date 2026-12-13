// Package observe 把工作流事件转换为结构化的 [Record]，写入宿主指定的 [Sink]。
//
// # 与图执行核心的关系
//
// [NewRecordObserver] 返回 flow.Observer，将节点的等待和执行分别记录为
// `pulse.node_wait_finished` 和 `pulse.node_run_finished`。切面在 next 前失败或取消时另发
// `pulse.node_finished`，未测量的 Duration 留零；正常跳过的 Err 为 nil。
// 内置 Retry/Timeout 与显式 NamedAspect 另经可选 AspectObserver 输出 `pulse.aspect`，
// 实际边界、阶段、尝试与持久游标经 Attrs 传递；不重复生命周期，不补造恢复前历史。
// 归因维度走 Attrs（`pulse.graph` / `pulse.node` / `pulse.execution` /
// `pulse.path`，key 契约由引擎定义）。
//
// # 三个概念
//
//   - [Record] 用通用字段记录事件，业务属性放在 [Attrs] 中。
//
//   - [Sink] 是宿主选择的出口。[LineSink] 的默认版式每条记录输出一行，
//     按插入序写出属性，仅在终端上色。默认缓冲 32 KiB，常规渲染热路径零分配。
//
//   - [NewRecordObserver] 将五种生命周期回调和可选的切面事件转换成记录。
//
// # 为一次执行安装观察者
//
//	func run(ctx context.Context, g *flow.Graph, inputs flow.Inputs) error {
//		sink := observe.NewLineSink(os.Stdout)
//		obs, err := observe.NewRecordObserver(observe.ObserveConfig{
//			Sink: sink, HostID: "host-1", TraceID: observe.NewTraceID(),
//		})
//		if err != nil {
//			return err
//		}
//		err = g.Run(ctx, inputs, flow.WithExecObserver(obs))
//		return errors.Join(err, sink.Flush())
//	}
//
// 需要接宿主既有 logger 或输出 JSON 时可选 [SlogSink]。它和 [LineSink] 的
// 默认版式在错误的 Error 方法 panic 时保留记录，用错误类型和失败标记替代错误正文。
// [LineSink.Err] 可查首个写错误。使用 [AsyncSink] 时还应检查刷新或关闭结果和
// [AsyncSink.Dropped]。writer 可能在写出内容后 panic，计数无法推断实际丢失的行数。
//
// # 宿主自带出口
//
// 上面的列式版式是**默认**的，不是唯一的。宿主想让域事实进列时用
// WithRenderer 换掉行体渲染器，用本包导出的编码原语拼自己的列——出口
// 仍然不认识任何业务语义，域语义留在宿主手里。
//
// 渲染器的契约只有四条：**只产行体**（行首标识与结尾换行由 sink 加）；
// 拿到的 color 是 sink 解析好的结论（不必自己判终端，也不会把 ANSI 写进
// 重定向到文件的日志）；不缓冲、不写 w（写出时机归 sink，WithImmediate
// 控制即时性）；**在 sink 的内部锁内被调用**——别在渲染器里回调 sink 的
// Write / Flush / Err（sync.Mutex 不可重入，会安静挂住），也别长时间阻塞。
//
//	render := func(dst []byte, r observe.Record, color bool) []byte {
//		dst = r.Time.AppendFormat(dst, "2006/01/02 - 15:04:05.000")
//		dst = append(dst, " | "...)
//		node, _ := observe.Get[string](r.Attrs, flow.AttrNode)
//		dst = observe.AppendTextValue(dst, node)
//		dst = append(dst, " | "...)
//		return observe.AppendDuration(dst, r.Duration)
//	}
//	sink := observe.NewLineSink(os.Stdout,
//		observe.WithImmediate(),
//		observe.WithRenderer(render))
//
// 导出原语（AppendDuration / AppendTextValue / AppendAttrs /
// AppendAttrsExcept / AppendPadding / DisplayWidth）与内置版式**同形**：
// 同一条记录在两种版式下，耗时、属性组、列补齐逐字节一致——一致性由基座
// 保证，宿主只决定「我这个域有哪些列」。可运行的完整示例（含四列与零分配
// 写法）见 Example_hostRenderer。
//
// # TraceID 生成
//
// TraceID 由宿主单一生成源注入：宿主每次运行调用 NewTraceID 一次即构成
// 单一生成源，也可以完全自带方案（宿主自有格式，如 hostID 前缀 + 自增
// 序号）。返回值无契约语义，消费方不要解析其结构。
//
// 需要 W3C trace context 的宿主注入自己的 trace id（OTel SDK 的
// span.SpanContext().TraceID().String()，或按 W3C 规范生成的 32 位小写
// hex）：NewTraceID 的形状是「时间戳-随机段-序号」，不是 W3C 格式；而且
// 只有 trace-id 也发不出一条合法 traceparent——parent-id 与 trace-flags
// 是 span 语义，归宿主（本包只有「一次运行」，没有 span）。
//
// # 隐私边界
//
// Attrs 只接受标量，字符串和 Record.Err 的错误正文仍可能包含敏感内容。
// 宿主应在写入前处理这些内容，或通过自定义 Sink 过滤后再输出。
//
// 设计全貌见 docs/design/pulse.md。
package observe
