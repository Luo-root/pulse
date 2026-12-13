package pulse

import (
	"fmt"
	"go/parser"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestDocsExamplesUseCurrentSignatures 扫全仓 Markdown 与站点 Vue 的构造调用，
// 包括 Join / FanOut、原生流三糖及 ProduceStream / ConsumeStream / TeeStream，对照签名看两件事：
// **实参够不够**、**描述位上放的是不是描述**。
//
// 为什么需要它：**文档里的代码块不参与编译**，所以签名一变，漏迁移的示例不会被
// `go test ./...` 发现——阶段一给这三个构造函数加 `description` 时，Go 侧 235 处调用点
// 都迁移了，README / 站点 / 设计文档里那几十处却漏了（评审在 #308 上点出来的那条）。
// 这条用例把那次「文本搜索复核」变成常驻闸门：下次改签名，它会直接点名要去改哪个文件。
//
// 判据不只有实参个数：旧签名少一个 `description` 时，落到那个位置上的是**选项与绑定**——
//   - `New("demo", flow.WithObserver(obs))`    ← 选项落在描述位（实参个数照样是 2，只数个数看不见）
//   - `NewNode(id, nil, flow.Provides(k), run)` ← `nil` 落在描述位
//   - `Sub(g, id, []flow.SubBind{…}, child)`    ← 绑定切片落在描述位
//
// 所以描述位（`New` / `NewNode` 的第 2 个、`Sub` 的第 3 个）必须是字符串字面量
// 或变量，是 `nil` / 选项调用 / 复合字面量就报错。
//
// 判据还有第二层：描述位得是**能给出 string 的东西**。`123` / `1.5` / `0x1f` / `1e9` 与
// `true` / `false` / `iota` 看上去都「像标识符」，但一个是不合法标识符、一个是预声明常量，
// 放在这一位同样编译不过——只判「长得像标识符」会把它们当成合格的描述放过去。
// 正反两面的控制组在 TestDocsExampleGateNegativeControls，反例只活在用例里（写进文档
// 会把闸门自己弄红）。
//
// 带裸 `...` / `…` 的不完整调用是教科书式省略，跳过；真实 opts... 展开仍检查签名。
//
// 阶段 2 又把扫描面扩到**本阶段改动的入口**——五条新判据，都尽量**精确**（宁少报、不多报）：
//
//   - `New` 的第一个实参是一段 ctx（`ctx` / `context.Background()` …）：阶段 2 把 ctx
//     从 `New` 上拿掉了——定义没有生命周期，一次运行在谁的取消域里跑由 `Run` /
//     `NewExecution` 那一刻决定。旧示例的第一个实参正是它，而「少了一个实参」这条判据
//     看不见它（旧形状反而**多**一个实参）。
//   - `X.Run(` 的实参少于两件：跑一次是 `g.Run(ctx, in)`，ctx 与这一次的输入缺一不可。
//     零实参的旧形状 `g.Run()` 与只给了 ctx 的 `g.Run(ctx)` 都落在这条上。
//   - 零实参的 `X.Start()` / `X.Wait()`：这两个现在挂在 `Execution` 上。判据排除几个
//     **执行句柄**的常用名字（`e` / `ex` / `exec` / `execution`）与 `sync.WaitGroup` 的
//     `wg`——那些名字上的零实参正是当前形状；写成 `g.Start()` / `graph.Wait()` 的是没迁的。
//     散文里把接收者**类型**写出来的（`(*Graph).Start()`）另认一遍：那里直说了是 `Graph`，
//     而 `Graph` 上已经没有这三个方法。
//   - `Seed(` / `SkipSeed(` / `SeedByName(` / `SkipSeedByName(`：第一个实参必须是
//     `&…`（一次运行的 `*Inputs`）。旧形状第一个实参是图（`flow.Seed(g, k, v)`），
//     写歪了正好落在这条判据上。一个实参都没给的（散文里罗列 “ `Seed()` “）不判——
//     那条判据问的是「第一件放的是不是 `&in`」，没有第一件就无从问起。
//   - `SourceSeed`：这个概念随「外部来源不再是定义的一部分」一起删了（定义层只有
//     `SourceInput`）。但**只判能照抄的两处**——带包名或导入别名的引用，与代码块
//     里的任何写法；散文里提一句「不再是 `SourceSeed`」是历史说明（仓库里记 `SubFunc`
//     已删除也是这个写法），照抄不了，放过。
func TestDocsExamplesUseCurrentSignatures(t *testing.T) {
	// 文档瘦身仍须保留足够扫描面；首页 Vue 示例与 Markdown 共用签名判据。
	const scanFloor = 80
	findings, checked, elided, ignored, err := scanDocExamples(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		t.Error(finding)
	}
	if checked < scanFloor {
		t.Fatalf("只扫到 %d 处调用（跳过 %d 处省略写法、%d 处散文提及）——扫描面太窄，这条用例没在干活", checked, elided, ignored)
	}
	t.Logf("文档签名站点 %d；省略 %d；散文提及 %d（下限 %d）", checked, elided, ignored, scanFloor)
}

// scanDocExamples 同时覆盖 Markdown 与站点 Vue 中能照抄的调用。
// .vitepress 的源码必须进入扫描，构建产物、依赖与已同步包文档仍排除。
func scanDocExamples(root string) (findings []string, checked, elided, ignored int, err error) {
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if d.IsDir() {
			name := d.Name()
			if relative != "." && (name == "node_modules" || name == "dist" || name == "testdata" ||
				isSyncedPkgDir(relative) ||
				(strings.HasPrefix(name, ".") && name != ".github" && name != ".vitepress")) {
				return fs.SkipDir
			}
			return nil
		}
		extension := strings.ToLower(filepath.Ext(d.Name()))
		if extension != ".md" && extension != ".vue" {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		found, c, e, ig := docExampleFindings(relative, string(raw))
		findings = append(findings, found...)
		checked, elided, ignored = checked+c, elided+e, ignored+ig
		return nil
	})
	return
}

func TestDocsExampleScanIncludesHomepage(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte(`pulse.New("demo", "演示图")`), 0600); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "site", ".vitepress", "theme", "components")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(directory, "Home.vue")
	for _, tc := range []struct {
		name string
		call string
		want int
	}{
		{name: "首页旧调用必须拒绝", call: `pulse.New(ctx, "demo")`, want: 1},
		{name: "首页当前调用必须放行", call: `pulse.New("demo", "演示图")`, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(home, []byte("<template><code>"+tc.call+"</code></template>"), 0600); err != nil {
				t.Fatal(err)
			}
			findings, checked, _, _, err := scanDocExamples(root)
			if err != nil {
				t.Fatal(err)
			}
			if checked != 2 || len(findings) != tc.want {
				t.Fatalf("首页与 README 扫描：checked=%d findings=%v，期望 2 处、%d 个错误", checked, findings, tc.want)
			}
			if tc.want != 0 && (!strings.Contains(findings[0], "Home.vue") || !strings.Contains(findings[0], "ctx")) {
				t.Fatalf("没有定位首页的旧调用：%v", findings)
			}
		})
	}
}

func TestDocsExampleScanIncludesCIGuideButNotGeneratedDocs(test *testing.T) {
	root := test.TempDir()
	guide := filepath.FromSlash(".github/CI.md")
	for _, relative := range []string{
		guide,
		"site/packages/observe/index.md",
		"site/en/packages/yaml/index.md",
		"site/packages/flow/index.md",
		"site/en/packages/fault/index.md",
		"site/node_modules/example/README.md",
	} {
		path := filepath.Join(root, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			test.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`pulse.New(ctx, "demo")`), 0600); err != nil {
			test.Fatal(err)
		}
	}

	findings, checked, _, _, err := scanDocExamples(root)
	if err != nil {
		test.Fatal(err)
	}
	if checked != 1 || len(findings) != 1 || !strings.HasPrefix(findings[0], guide+":") {
		test.Fatalf("应只报告 CI 指南中的旧签名：checked=%d findings=%v", checked, findings)
	}
}

// TestDocsExampleGateNegativeControls 给上面那条闸门自己上保险：**反例必须判红、正例必须
// 放过**。两面都断言，是为了让「一律判红」这种最省事的实现也过不了关——那种实现会让闸门
// 变成噪声源，下次改签名时没人再信它。
//
// 反例只活在这里：写进仓库文档的话，闸门当场就红了（这正是它要拦的东西）。
func TestDocsExampleGateNegativeControls(t *testing.T) {
	cases := []struct {
		name   string
		doc    string // 合成的示例片段
		want   string // 期望命中的判据片段；空串表示这段合规、不许报
		count  int    // 默认一处；嵌套的视图调用各自计数
		elided int    // 只有语法不完整的示例省略才计入
	}{
		// —— 正例：描述位确实给得出 string ——
		{name: "字符串字面量", doc: `pulse.New("demo", "演示图")`},
		{name: "图构造器属于根包", doc: `flow.New("demo", "演示图")`, want: "pulse.New"},
		{name: "节点构造器属于根包", doc: `flow.NewNode(id, desc, nil, nil, run)`, want: "pulse.NewNode"},
		{name: "裸字符串字面量", doc: "pulse.New(\"demo\", `演示图`)"},
		{name: "变量", doc: `pulse.New("demo", desc)`},
		{name: "选项跟在描述之后", doc: `pulse.New("demo", "演示图", flow.WithMaxRunning(4))`},
		{name: "限定变量", doc: `pulse.NewNode("load", cfg.Desc, flow.Provides(k), run)`},
		{name: "描述里带括号", doc: `pulse.New("demo", "演示 (v2) 图")`},
		{name: "子图组合的描述变量", doc: `flow.Sub(g, "child", desc, binds, child)`},
		{name: "Join 描述", doc: `flow.Join(g, "join", "收集结果", ins, out, fn)`},
		{name: "FanOut 描述变量", doc: `flow.FanOut(g, "workers", cfg.Desc, in, outs, fn)`},
		{name: "Produce 空描述", doc: `flow.Produce(g, "source", "", out, fn)`},
		{name: "Consume 描述", doc: `flow.Consume(g, "sink", "消费结果", in, fn)`},
		{name: "Tee 描述", doc: `flow.Tee(g, "tee", desc, in, outs)`},
		{name: "显式复杂类型参数", doc: `flow.Join[[]string, map[string]int](g, "join", "汇聚", ins, out, fn)`},
		{name: "跨行类型参数新签名", doc: "flow.Consume[\n int,\n](g, \"sink\", \"消费\", in, fn)"},
		{name: "跨行类型参数旧签名", doc: "flow.Consume[\n int,\n](g, \"sink\", in, fn)", want: "只给了 4 个实参"},
		{name: "构造名与类型参数间空格", doc: `flow.Join [int, int] (g, "join", "汇聚", ins, out, fn)`},
		{name: "Join 真实变参展开", doc: `flow.Join(g, "join", "汇聚", ins, out, fn, aspects...)`},
		{name: "FanOut 真实变参展开", doc: `flow.FanOut(g, "workers", "处理", in, outs, fn, aspects...)`},
		{name: "Produce 真实变参展开", doc: `flow.Produce(g, "source", "生成", out, fn, opts...)`},
		{name: "Tee 真实变参展开", doc: `flow.Tee(g, "tee", "广播", in, outs, opts...)`},
		{name: "Join 旧签名变参展开", doc: `flow.Join(g, "join", ins, out, fn, aspects...)`, want: "description 位"},
		{name: "FanOut 旧签名变参展开", doc: `flow.FanOut(g, "workers", in, outs, fn, aspects...)`, want: "description 位"},
		{name: "Produce 旧签名变参展开", doc: `flow.Produce(g, "source", out, fn, opts...)`, want: "description 位"},
		{name: "Tee 旧签名变参展开", doc: `flow.Tee(g, "tee", in, outs, opts...)`, want: "description 位"},
		{name: "描述中的省略符是字符串", doc: `flow.Consume(g, "sink", "处理中 ... …", in, fn)`},
		{name: "裸英文省略符", doc: `flow.Join(g, "join", ...)`, count: -1, elided: 1},
		{name: "裸中文省略符", doc: `flow.Join(g, "join", …)`, count: -1, elided: 1},
		{name: "Join 旧签名", doc: `flow.Join(g, "join", ins, out, fn)`, want: "只给了 5 个实参"},
		{name: "FanOut 旧签名", doc: `flow.FanOut(g, "workers", in, outs, fn)`, want: "只给了 5 个实参"},
		{name: "Produce 旧签名", doc: `flow.Produce(g, "source", out, fn)`, want: "只给了 4 个实参"},
		{name: "Consume 旧签名", doc: `flow.Consume(g, "sink", in, fn)`, want: "只给了 4 个实参"},
		{name: "Tee 旧签名", doc: `flow.Tee(g, "tee", in, outs)`, want: "只给了 4 个实参"},
		{name: "Join 旧签名含切面", doc: `flow.Join(g, "join", ins, out, fn, aspect)`, want: "description 位"},
		{name: "Produce 旧签名含选项", doc: `flow.Produce(g, "source", out, fn, option)`, want: "description 位"},
		{name: "Tee 旧签名含选项", doc: `flow.Tee(g, "tee", in, outs, option)`, want: "description 位"},
		{name: "显式类型的旧签名", doc: `flow.Consume[int](g, "sink", in, fn)`, want: "只给了 4 个实参"},
		{name: "语法糖描述不能是 nil", doc: `flow.Join(g, "join", nil, ins, out, fn)`, want: "description 位"},
		{name: "非 Pulse 的 strings.Join", doc: `strings.Join(values, ",")`, count: -1},
		{name: "非 Pulse 的 errors.Join", doc: `errors.Join(err, other)`, count: -1},
		{name: "非 Pulse 的 filepath.Join", doc: `filepath.Join(dir, "state")`, count: -1},
		{name: "前缀相同的长名字", doc: `myJoin(g, "join", ins, out, fn)`, count: -1},

		// —— 受管流三糖复用同一 description / 固定参数闸门 ——
		{name: "受管生产", doc: `flow.ProduceStream(g, "source", "生成", out, fn)`},
		{name: "受管消费空描述", doc: `flow.ConsumeStream(g, "sink", "", in, fn)`},
		{name: "受管广播描述变量", doc: `flow.TeeStream(g, "tee", cfg.Desc, in, outs)`},
		{name: "受管显式类型参数", doc: `flow.ProduceStream[map[string][]int](g, "source", "生成", out, fn)`},
		{name: "受管跨行类型参数", doc: "flow.ConsumeStream[\n int,\n](g, \"sink\", \"消费\", in, fn)"},
		{name: "受管生产变参", doc: `flow.ProduceStream(g, "source", "生成", out, fn, opts...)`},
		{name: "受管消费变参", doc: `flow.ConsumeStream(g, "sink", "消费", in, fn, opts...)`},
		{name: "受管广播变参", doc: `flow.TeeStream(g, "tee", "广播", in, outs, opts...)`},
		{name: "受管生产漏描述", doc: `flow.ProduceStream(g, "source", out, fn)`, want: "只给了 4 个实参"},
		{name: "受管消费漏描述", doc: `flow.ConsumeStream[int](g, "sink", in, fn)`, want: "只给了 4 个实参"},
		{name: "受管广播漏描述", doc: `flow.TeeStream(g, "tee", in, outs)`, want: "只给了 4 个实参"},
		{name: "受管生产旧形状变参", doc: `flow.ProduceStream(g, "source", out, fn, opts...)`, want: "description 位"},
		{name: "受管消费旧形状变参", doc: `flow.ConsumeStream(g, "sink", in, fn, opts...)`, want: "description 位"},
		{name: "受管广播旧形状变参", doc: `flow.TeeStream(g, "tee", in, outs, opts...)`, want: "description 位"},
		{name: "受管生产描述不能是 nil", doc: `flow.ProduceStream(g, "source", nil, out, fn)`, want: "description 位"},
		{name: "受管消费描述不能是选项", doc: `flow.ConsumeStream(g, "sink", flow.WithBuffer(1), in, fn)`, want: "description 位"},
		{name: "受管广播描述不能是切片", doc: `flow.TeeStream(g, "tee", []flow.Key[int]{}, in, outs)`, want: "description 位"},
		{name: "受管裸省略", doc: `flow.TeeStream(g, "tee", ...)`, count: -1, elided: 1},
		{name: "受管长名字", doc: `myProduceStream(g, "source", out, fn)`, count: -1},
		{name: "非 Pulse 的同名受管糖", doc: `other.ConsumeStream(g, "sink", in, fn)`, count: -1},

		// —— 反例：像标识符，却给不出 string ——
		{name: "整数", doc: `pulse.New("demo", 123)`, want: "description 位"},
		{name: "浮点数", doc: `pulse.New("demo", 1.5)`, want: "description 位"},
		{name: "十六进制", doc: `pulse.New("demo", 0x1f)`, want: "description 位"},
		{name: "科学计数", doc: `pulse.New("demo", 1e9)`, want: "description 位"},
		{name: "下划线分隔的数字", doc: `pulse.New("demo", 1_000)`, want: "description 位"},
		{name: "布尔真", doc: `pulse.New("demo", true)`, want: "description 位"},
		{name: "布尔假", doc: `pulse.NewNode("sum", false, flow.Provides(k), run)`, want: "description 位"},
		{name: "iota", doc: `pulse.New("demo", iota)`, want: "description 位"},

		// —— 反例：旧签名退化到这一位的东西 ——
		{name: "nil", doc: `pulse.NewNode("sum", nil, flow.Provides(k), run)`, want: "description 位"},
		{name: "选项调用", doc: `pulse.New("demo", flow.WithObserver(obs))`, want: "description 位"},
		{name: "子图组合的绑定切片", doc: `flow.Sub(g, "child", []flow.SubBind{In(a, b)}, child)`, want: "description 位"},
		{name: "形参名占位", doc: `pulse.NewNode("sum", requires, provides, run)`, want: "description 位"},

		// —— 反例：ctx 还在 New 上（阶段 2 拿掉的那个参数）——
		{name: "New 的第一个实参是 ctx", doc: `pulse.New(ctx, "demo", "演示图")`, want: "ctx 已经不在这里了"},
		{name: "New 的第一个实参是 context.Background()",
			doc: `pulse.New(context.Background(), "demo", "演示图")`, want: "ctx 已经不在这里了"},
		{name: "New 的第一个实参是别的 ctx 变量", doc: `pulse.New(rootCtx, "demo", "演示图")`, want: "ctx 已经不在这里了"},

		// —— 反例：实参根本不够 ——
		{name: "实参不够", doc: `pulse.New("demo")`, want: "只给了 1 个实参"},
		{name: "子图组合实参不够", doc: `flow.Sub(g, "child")`, want: "只给了 2 个实参"},

		// —— 阶段 2：生命周期调用 ——
		{name: "跑一次的新形状", doc: `if err := g.Run(ctx, in); err != nil { return err }`},
		{name: "分步控制的新形状", doc: `_ = e.Start()`},
		{name: "执行句柄的另一个名字", doc: `_ = execution.Wait()`},
		{name: "执行句柄的缩写", doc: `_ = exec.Wait()`},
		{name: "sync.WaitGroup 的 Wait", doc: `wg.Wait()`},
		{name: "类型写出来的 Execution.Start", doc: "`(*Execution).Start()`"},
		{name: "直接写类型名的 Execution.Start", doc: "`Execution.Start()` 提交全部节点"},
		{name: "零实参的 Run", doc: `if err := g.Run(); err != nil {`, want: "Run 只给了 0 个实参"},
		{name: "只给 ctx 的 Run", doc: `g.Run(ctx)`, want: "Run 只给了 1 个实参"},
		{name: "图上的 Start", doc: `g.Start()`, want: "现在挂在 Execution 上"},
		{name: "子图上的 Wait", doc: `child.Wait()`, want: "现在挂在 Execution 上"},
		{name: "类型写出来的 Graph.Start", doc: "`(*Graph).Start()`", want: "Graph 上没有 Start()"},
		{name: "类型写出来的 Graph.Run", doc: "`(*Graph).Run()`", want: "Graph 上没有 Run()"},

		// —— 阶段 2：种值入口的第一件 ——
		{name: "种值的新形状", doc: `_ = flow.Seed(&in, Docs, []string{"a"})`},
		{name: "flow 别名种值", doc: `_ = flow.Seed(&in, Topic, "x")`},
		{name: "flow 别名种值第一件是图", doc: `_ = flow.Seed(g, Topic, "x")`, want: "第一个实参"},
		{name: "跳过的种值", doc: `_ = flow.SkipSeed(&in, Optional)`},
		{name: "按名种值", doc: `_ = flow.SeedByName(&in, reg, "k", "int", 1)`},
		{name: "无包名前缀的旧形状", doc: `_ = Seed(g, Topic, "x")`, want: "第一个实参"},
		{name: "旧形状：第一件是名字", doc: `flow.SkipSeed(Optional)`, want: "第一个实参"},

		// —— 阶段 2：已删除的 SourceSeed ——
		{name: "代码块里的 SourceSeed", doc: "```go\nkind := SourceSeed\n```", want: "SourceSeed 已经删除"},
		{name: "带包名的 SourceSeed", doc: "`pulse.SourceSeed`", want: "SourceSeed 已经删除"},
		{name: "flow 别名的 SourceSeed", doc: "`flow.SourceSeed`", want: "SourceSeed 已经删除"},
		{name: "散文里的历史说明", doc: "静态来源只有 `SourceInput`，不再是 `SourceSeed`"},

		// —— 阶段 4：快照、Mermaid 与 registry-free Analyze ——
		{name: "执行快照", doc: `e.Snapshot()`},
		{name: "活子句柄快照", doc: `state.Child.Snapshot()`},
		{name: "记录副本同名方法", doc: `sink.Snapshot()`},
		{name: "类型写出来的执行快照", doc: "`(*Execution).Snapshot()`"},
		{name: "历史图快照说明", doc: "旧的 `Graph.Snapshot()` 已被替换"},
		{name: "历史指针类型快照", doc: "旧的 `(*Graph).Snapshot()` 已被替换"},
		{name: "旧图快照代码", doc: "```go\ng.Snapshot()\n```", want: "Graph 不持有运行快照"},
		{name: "旧类型快照代码", doc: "```go\n(*Graph).Snapshot()\n```", want: "Graph 不持有运行快照"},
		{name: "带值快照", doc: `e.Snapshot(true)`, want: "Snapshot 不收实参"},
		{name: "静态形状不能拍运行快照", doc: `topology.Snapshot()`, want: "Snapshot 挂在 Execution 上"},
		{name: "静态 Mermaid", doc: `g.Topology().Mermaid()`},
		{name: "核心包使用声明的包名叠加快照", doc: `top.Mermaid(pulse.WithMermaidSnapshot(e.Snapshot()))`, count: 2},
		{name: "核心包叠加快照选项", doc: `top.Mermaid(flow.WithMermaidSnapshot(e.Snapshot()))`, count: 2},
		{name: "不能给执行渲染结构", doc: `exec.Mermaid()`, want: "Mermaid 挂在 Topology 上"},
		{name: "不能给图定义渲染结构", doc: `g.Mermaid()`, want: "Mermaid 也应从 Topology 生成"},
		{name: "裸传快照", doc: `top.Mermaid(e.Snapshot())`, count: 2, want: "WithMermaidSnapshot 选项"},
		{name: "裸传使用核心包名的快照字面量", doc: `top.Mermaid(&pulse.Snapshot{})`, want: "WithMermaidSnapshot 选项"},
		{name: "裸传核心包快照字面量", doc: `top.Mermaid(&flow.Snapshot{})`, want: "WithMermaidSnapshot 选项"},
		{name: "分析选项", doc: `pulseyaml.Analyze(data, pulseyaml.LoadOptions{GraphID: "demo"})`},
		{name: "分析选项变量", doc: `pulseyaml.Analyze(data, opts)`},
		{name: "分析缺少身份选项", doc: `pulseyaml.Analyze(data)`, want: "Analyze 要 data 与 LoadOptions"},
		{name: "分析错传注册表", doc: `pulseyaml.Analyze(data, reg)`, want: "不吃 Registry"},
		{name: "分析沿用 Load 参数表", doc: `pulseyaml.Analyze(data, reg, opts)`, want: "不吃 Registry"},
		{name: "宿主出口读取", doc: `flow.ReadOutput(e, result)`},
		{name: "出口读取显式类型", doc: `flow.ReadOutput[map[string]int](exec, result)`},
		{name: "出口读取函数名含前缀", doc: `customReadOutput(e, result)`, count: -1},
		{name: "出口读取不能用图", doc: `flow.ReadOutput(g, result)`, want: "ReadOutput 需要 Execution"},
		{name: "出口读取不能用节点上下文", doc: `ReadOutput(rc, result)`, want: "ReadOutput 需要 Execution"},
		{name: "出口读取不能用快照", doc: `flow.ReadOutput(e.Snapshot(), result)`, count: 2, want: "ReadOutput 需要 Execution"},
		{name: "出口读取不能用字符串", doc: `flow.ReadOutput(e, "result")`, want: "类型化 Key"},
		{name: "出口读取缺键", doc: `flow.ReadOutput(e)`, want: "Execution 与 Key 两件实参"},
		{name: "出口读取显式类型缺键", doc: `flow.ReadOutput[int](e)`, want: "Execution 与 Key 两件实参"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			found, checked, elided, _ := docExampleFindings("synthetic.md", tc.doc)
			if elided != tc.elided {
				t.Fatalf("省略计数=%d，期望 %d：%s", elided, tc.elided, tc.doc)
			}
			wantCount := tc.count
			if wantCount == 0 {
				wantCount = 1
			} else if wantCount < 0 {
				wantCount = 0 // 长标识符不是这个入口，扫描数也必须为零。
			}
			if checked != wantCount {
				t.Fatalf("合成片段里应当扫到 %d 处调用，实扫到 %d 处：%s", wantCount, checked, tc.doc)
			}
			switch {
			case tc.want == "" && len(found) != 0:
				t.Fatalf("合法示例被判红：%s", found[0])
			case tc.want != "" && len(found) == 0:
				t.Fatalf("这条本该判红却没报：%s", tc.doc)
			case tc.want != "" && !strings.Contains(found[0], tc.want):
				t.Fatalf("报出的判据不对，期望含 %q，实际是：%s", tc.want, found[0])
			}
		})
	}
}

// pulseQualifier 匹配示例里的 pulse 和 flow 包名。
const pulseQualifier = `((?:pulse|flow)\.)?`

// ctorCall 支持显式类型参数；名字必须完整匹配，不能把 NewKey 当作 New。
var ctorCall = regexp.MustCompile(pulseQualifier + `(New|NewNode|Sub|Join|FanOut|ProduceStream|ConsumeStream|TeeStream|Produce|Consume|Tee)[ \t]*(\[[\s\S]+?\])?[ \t]*\(`)

// ctorDescAt 是 description 的下标（0 起）：普通构造器在 id 后，语法糖在 g、id 后。
var ctorDescAt = map[string]int{
	"New": 1, "NewNode": 1, "Sub": 2,
	"Join": 2, "FanOut": 2, "Produce": 2, "Consume": 2, "Tee": 2,
	"ProduceStream": 2, "ConsumeStream": 2, "TeeStream": 2,
}

// 糖的旧调用可能仍在描述位放了一个变量；同时检查固定参数个数，不能只看它像不像字符串。
var sugarMinArgs = map[string]int{
	"Join": 6, "FanOut": 6, "Produce": 5, "Consume": 5, "Tee": 5,
	"ProduceStream": 5, "ConsumeStream": 5, "TeeStream": 5,
}

// 阶段 2 的三类新判据（来历见文件头）。
var (
	// memberCall 认 `接收者.方法(`：接收者只取最后一个点号前那一段（`a.b.Run(` 认作 `b`）。
	memberCall = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\.(Run|Start|Wait)\(`)
	// ptrMemberCall 认把接收者**类型**写出来的散文写法（`(*Graph).Start()`）——那种写法
	// 不经过变量名，按名字排除接收者的办法看不见它。
	ptrMemberCall = regexp.MustCompile(`\(\*([A-Za-z_][A-Za-z0-9_]*)\)\.(Run|Start|Wait)\(`)
	// seedCall 认四个「往这一次运行的输入里放值」的入口。长的写在前面，免得 `SeedByName`
	// 被 `Seed` 先截走。
	seedCall = regexp.MustCompile(pulseQualifier + `(SeedByName|SkipSeedByName|SkipSeed|Seed)\(`)
	// staleSourceSeed 认已删除的 `SourceSeed`（带不带包名都算同一处）。
	staleSourceSeed = regexp.MustCompile(pulseQualifier + `SourceSeed`)
	// 阶段 4：括号接收者覆盖 g.Topology().Mermaid() / Child.Snapshot() 等表达式。
	viewCall              = regexp.MustCompile(`(\(\*[A-Za-z_][A-Za-z0-9_]*\)|[A-Za-z_][A-Za-z0-9_]*|\))\.(Snapshot|Mermaid)\(`)
	snapshotLiteral       = regexp.MustCompile(`^&` + pulseQualifier + `Snapshot\{`)
	mermaidSnapshotOption = regexp.MustCompile(`^` + pulseQualifier + `WithMermaidSnapshot\(`)
	analyzeCall           = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*\.)?Analyze\(`)
	outputCall            = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*\.)?ReadOutput(\[[^\n]+?\])?\(`)
)

// execSideNames 是「接收者写出来就是执行侧」的那些名字：执行句柄（`e` / `exec` …）、
// 直接写类型名 `Execution`，以及 `sync.WaitGroup` 的 `wg`。它们上面零实参的
// `Start()` / `Wait()` 正是当前形状，不能误报；`Graph` 不在里面——那正是要抓的旧形状。
var execSideNames = map[string]bool{
	"e": true, "ex": true, "exec": true, "execution": true,
	"Execution": true, "wg": true,
}

// docExampleFindings 扫一段文档或站点示例文本，返回里面**不合当前签名 / 已删除**的示例
// （空切片即合规），外带「判据站点 / 省略写法 / 散文提及」三个计数。
//
// 抽成纯函数是为了能给闸门自己上保险：反例不能写进仓库文档（写进去闸门当场就红了），
// 只能拿合成文本喂进来——见 TestDocsExampleGateNegativeControls。
func docExampleFindings(path, text string) (findings []string, checked, elided, ignored int) {
	count := func(why string) {
		if why == "elided" {
			elided++
			return
		}
		ignored++
	}

	// —— 一、构造函数的 description 位 ——
	for _, loc := range ctorCall.FindAllStringSubmatchIndex(text, -1) {
		if loc[0] > 0 && (isIdentByte(text[loc[0]-1]) || text[loc[0]-1] == '.') {
			continue // 长名字或别的包：strings.Join / errors.Join / filepath.Join 不属于 Pulse。
		}
		call := text[loc[4]:loc[5]]
		args, frag, why := parseCall(text, loc[0], loc[1]-1)
		if why != "" {
			count(why)
			continue
		}
		checked++
		line, at := lineAt(text, loc[0]), ctorDescAt[call]
		minimum := at + 1
		if n := sugarMinArgs[call]; n > minimum {
			minimum = n
		}
		switch {
		case strings.HasPrefix(frag, "flow.New"):
			findings = append(findings, fmt.Sprintf("%s:%d：使用根包构造器 pulse.%s：%s", path, line, call, oneLine(frag)))
		case len(args) < minimum:
			findings = append(findings, fmt.Sprintf(
				"%s:%d：%s 只给了 %d 个实参（当前签名要求至少 %d 个，第 %d 个是 description）"+
					"——照抄这段示例会编译不过：%s", path, line, call, len(args), minimum, at+1, oneLine(frag)))
		case call == "New" && looksLikeContext(args[0]):
			findings = append(findings, fmt.Sprintf(
				"%s:%d：New 的第一个实参是 %s——ctx 已经不在这里了（第一个参数是 graphID）："+
					"定义没有生命周期，一次运行在谁的取消域里跑由 Run(ctx, in) / NewExecution(ctx, in) "+
					"那一刻决定——照抄这段会编译不过：%s",
				path, line, oneLine(args[0]), oneLine(frag)))
		case !looksLikeDescription(args[at]):
			findings = append(findings, fmt.Sprintf(
				"%s:%d：%s 的第 %d 个实参是 %s（description 位）——当前签名要求那里是描述，"+
					"旧签名遗留的选项 / 绑定退化到这里就会编译不过：%s",
				path, line, call, at+1, oneLine(args[at]), oneLine(frag)))
		}
	}

	// —— 二、生命周期调用：`Run` 要两件实参，`Start` / `Wait` 挂在执行句柄上 ——
	for _, loc := range memberCall.FindAllStringSubmatchIndex(text, -1) {
		if loc[0] > 0 && isIdentByte(text[loc[0]-1]) {
			continue // 长标识符的一部分（`myg.Run(`）
		}
		recv, method := text[loc[2]:loc[3]], text[loc[4]:loc[5]]
		args, frag, why := parseCall(text, loc[0], loc[1]-1)
		if why != "" {
			count(why)
			continue
		}
		checked++
		switch {
		case method == "Run" && len(args) < 2:
			findings = append(findings, fmt.Sprintf(
				"%s:%d：Run 只给了 %d 个实参（现在跑一次要 ctx 与这一次的输入两件：g.Run(ctx, in)）"+
					"——照抄这段会编译不过：%s", path, lineAt(text, loc[0]), len(args), oneLine(frag)))
		case method != "Run" && len(args) == 0 && !execSideNames[recv]:
			findings = append(findings, fmt.Sprintf(
				"%s:%d：%s() 现在挂在 Execution 上（%s 不是执行句柄）：跑一次是 g.Run(ctx, in)，"+
					"要分步就 e := g.NewExecution(ctx, in) 之后 e.Start() / e.Wait()"+
					"——照抄这段会编译不过：%s", path, lineAt(text, loc[0]), method, recv, oneLine(frag)))
		}
	}

	// —— 三、把接收者类型写出来的散文写法：`(*Graph).Start()` ——
	for _, loc := range ptrMemberCall.FindAllStringSubmatchIndex(text, -1) {
		_, frag, why := parseCall(text, loc[0], loc[1]-1)
		if why != "" {
			count(why)
			continue
		}
		checked++
		if text[loc[2]:loc[3]] != "Graph" {
			continue // `(*Execution).Start()` 正是当前形状；别的类型不归这条判据管
		}
		findings = append(findings, fmt.Sprintf(
			"%s:%d：Graph 上没有 %s()：定义侧只剩 Validate，跑一次的入口是 g.Run(ctx, in)，"+
				"分步控制挂在 Execution 上（e.Start() / e.Wait()）——照抄这段会编译不过：%s",
			path, lineAt(text, loc[0]), text[loc[4]:loc[5]], oneLine(frag)))
	}

	// —— 四、种值入口的第一件：`&…`（这一次运行的 `*Inputs`）——
	for _, loc := range seedCall.FindAllStringSubmatchIndex(text, -1) {
		if loc[0] > 0 && isIdentByte(text[loc[0]-1]) {
			continue // 长标识符的一部分（`plan.Seed(`）
		}
		args, frag, why := parseCall(text, loc[0], loc[1]-1)
		if why != "" {
			count(why)
			continue
		}
		checked++
		// 只问「第一件放的是不是 &in」：一个实参都没给的（散文里罗列 `` `Seed()` ``）不判——
		// 没有第一件就无从问起，报了只会是噪声。
		if len(args) == 0 || strings.HasPrefix(strings.TrimSpace(args[0]), "&") {
			continue
		}
		findings = append(findings, fmt.Sprintf(
			"%s:%d：%s 的第一个实参是 %s——这里要的是**这一次运行的输入**（写成 `&in`："+
				"flow.Seed(&in, k, v)），旧形状第一件是图（flow.Seed(g, k, v)）"+
				"——照抄这段会编译不过：%s",
			path, lineAt(text, loc[0]), text[loc[4]:loc[5]], oneLine(args[0]), oneLine(frag)))
	}

	// —— 五、已删除的 `SourceSeed`：只判能照抄的那两处 ——
	for _, loc := range staleSourceSeed.FindAllStringSubmatchIndex(text, -1) {
		if loc[0] > 0 && isIdentByte(text[loc[0]-1]) {
			continue
		}
		if loc[1] < len(text) && isIdentByte(text[loc[1]]) {
			continue // `SourceSeeds` 这样的长标识符
		}
		checked++
		if loc[2] < 0 && !insideFence(text, loc[0]) {
			continue // 散文里的历史说明：照抄不了，放过（见文件头）
		}
		findings = append(findings, fmt.Sprintf(
			"%s:%d：SourceSeed 已经删除——外部来源不再是定义的一部分（进口由 DeclareInput 声明、"+
				"值由 Seed(&in, k, v) 给，定义层的来源只有 SourceInput）——照抄这段会编译不过：%s",
			path, lineAt(text, loc[0]), text[loc[0]:loc[1]]))
	}
	// —— 六、视图：Snapshot 是执行侧，Mermaid 是 Topology 的序列化 ——
	for _, loc := range viewCall.FindAllStringSubmatchIndex(text, -1) {
		if loc[0] > 0 && isIdentByte(text[loc[0]-1]) {
			continue
		}
		recv, method := text[loc[2]:loc[3]], text[loc[4]:loc[5]]
		args, frag, why := parseCall(text, loc[0], loc[1]-1)
		if why != "" {
			count(why)
			continue
		}
		checked++
		recv = strings.TrimSuffix(strings.TrimPrefix(recv, "(*"), ")")
		if recv == "Graph" && !insideFence(text, loc[0]) {
			continue // 阶段史的类型写法可作历史说明，代码块里的旧调用仍拒。
		}
		bad := ""
		if recv == "g" || recv == "graph" || recv == "Graph" {
			bad = "Graph 不持有运行快照，Mermaid 也应从 Topology 生成"
		} else if method == "Snapshot" && (recv == "Topology" || recv == "topology" || recv == "top") {
			bad = "Snapshot 挂在 Execution 上，不挂在 Topology 上"
		} else if method == "Snapshot" && len(args) != 0 {
			bad = "Snapshot 不收实参，也不提供带值快照开关"
		} else if method == "Mermaid" {
			if execSideNames[recv] && recv != "wg" {
				bad = "Mermaid 挂在 Topology 上，不挂在 Execution 上"
			}
			for _, arg := range args {
				arg = strings.TrimSpace(arg)
				if (strings.Contains(arg, ".Snapshot(") || snapshotLiteral.MatchString(arg)) && !mermaidSnapshotOption.MatchString(arg) {
					bad = "Mermaid 叠加快照要用 WithMermaidSnapshot 选项"
				}
			}
		}
		if bad != "" {
			findings = append(findings, fmt.Sprintf("%s:%d：%s——照抄会违反当前视图契约：%s", path, lineAt(text, loc[0]), bad, oneLine(frag)))
		}
	}
	// —— 七、Analyze 不吃注册表，但需要 LoadOptions 的身份 / 静态参数 ——
	for _, loc := range analyzeCall.FindAllStringSubmatchIndex(text, -1) {
		if loc[0] > 0 && isIdentByte(text[loc[0]-1]) {
			continue
		}
		args, frag, why := parseCall(text, loc[0], loc[1]-1)
		if why != "" {
			count(why)
			continue
		}
		checked++
		if len(args) != 2 || args[1] == "nil" || args[1] == "reg" || args[1] == "registry" {
			findings = append(findings, fmt.Sprintf("%s:%d：Analyze 要 data 与 LoadOptions 两件实参，不吃 Registry——照抄会编译不过：%s", path, lineAt(text, loc[0]), oneLine(frag)))
		}
	}
	// —— 八、宿主结果只从 Execution 按类型化 Key 读取 ——
	for _, loc := range outputCall.FindAllStringIndex(text, -1) {
		if loc[0] > 0 && isIdentByte(text[loc[0]-1]) {
			continue
		}
		args, frag, why := parseCall(text, loc[0], loc[1]-1)
		if why != "" {
			count(why)
			continue
		}
		checked++
		bad := ""
		if len(args) != 2 {
			bad = "ReadOutput 要 Execution 与 Key 两件实参"
		} else {
			first, key := strings.TrimSpace(args[0]), strings.TrimSpace(args[1])
			switch first {
			case "g", "graph", "Graph", "rc", "RunCtx", "ctx", "snapshot", "progress", "Snapshot":
				bad = "ReadOutput 需要 Execution，不能传图定义、节点上下文或快照"
			}
			if strings.Contains(first, ".Snapshot(") || strings.Contains(first, ".Topology(") {
				bad = "ReadOutput 需要 Execution，不能传图定义、节点上下文或快照"
			}
			if key == "nil" || strings.HasPrefix(key, "\"") || strings.HasPrefix(key, "`") || strings.HasPrefix(key, "'") {
				bad = "ReadOutput 的第二件必须是类型化 Key，不能是字符串名字或 nil"
			}
		}
		if bad != "" {
			findings = append(findings, fmt.Sprintf("%s:%d：%s——照抄会违反结果读取契约：%s", path, lineAt(text, loc[0]), bad, oneLine(frag)))
		}
	}
	return findings, checked, elided, ignored
}

// parseCall 解析 start 处那一次调用的实参表，并按「该不该判」分三类：
//
//   - `why == ""`：正常调用，照判，实参与**整段调用文本**（含接收者，报文里要引它）都给出来；
//   - `why == "elided"`：带裸 `…` / `...` 的不完整示例；真实变参展开仍正常检查；
//   - `why == "ignored"`：括号不闭合——那是**散文里的罗列**（“ `New(` “ 这种），
//     不是调用。真示例的括号一定闭得上；代价是把「示例真的漏了右括号」也一起放过，
//     那不是这条闸门要管的事。
func parseCall(text string, start, open int) (args []string, frag, why string) {
	args, inner, ok := splitCallArgs(text, open)
	frag = text[start : open+len(inner)]
	if !ok {
		return nil, frag, "ignored"
	}
	if strings.Contains(inner, "...") || strings.Contains(inner, "…") {
		// 只判语法，不解析名字或类型。f(opts...)、字符串中的省略符、数组的 [...]
		// 都可能是完整 Go；f(...) / f(…) 才是不能直接复制的省略片段。
		if _, err := parser.ParseExpr("f" + inner); err != nil {
			return nil, frag, "elided"
		}
	}
	return args, frag, ""
}

// lineAt 是 pos 所在的行号（1 起）——报错要点得到文件里的位置。
func lineAt(text string, pos int) int { return 1 + strings.Count(text[:pos], "\n") }

// insideFence 判 pos 是不是落在 ``` 围栏之间：判据用它把「代码块里能照抄的引用」与
// 「散文里的历史说明」分开。
func insideFence(text string, pos int) bool {
	return strings.Count(text[:pos], "```")%2 == 1
}

func isIdentStart(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isIdentByte(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

// looksLikeDescription 判「这一位像不像 description」——**位置上放的能不能是 string**：
//
//   - 字符串字面量（`"demo"` / 裸串）与普通变量（`desc` / `cfg.Desc`）像；
//   - `nil`、选项调用（`flow.WithObserver(…)`）、复合字面量（`[]flow.SubBind{…}`）不像；
//   - 形参名占位符（`requires` / `provides` / `run` …）不像——那是旧签名留在这一位上的
//     东西（`NewNode("wait-forever", requires, provides, run, …)` 就这么来的），而示例里
//     真要传变量时用的名字不会恰好是形参名；
//   - **像标识符但给不出 string 的写法**也不像：数字字面量（`123` / `1.5` / `0x1f` / `1e9`
//     ——首字符就不是标识符起始位）与预声明常量 `true` / `false` / `iota`。
func looksLikeDescription(arg string) bool {
	s := strings.TrimSpace(arg)
	if s == "" || paramNames[s] || nonStringArgs[s] {
		return false
	}
	if s[0] == '"' || s[0] == '`' {
		return true
	}
	if !isIdentStart(s[0]) {
		return false // 数字字面量、负号、`.` 开头——都不可能求值成 string
	}
	for i := 0; i < len(s); i++ {
		if !isIdentByte(s[i]) && s[i] != '.' {
			return false
		}
	}
	return true
}

var paramNames = map[string]bool{
	"requires": true, "provides": true, "run": true, "binds": true,
	"in": true, "ins": true, "out": true, "outs": true, "fn": true,
	// 签名表里的形参写法（`pulse.NewNode(id, Requires, Provides, run)`）也是同一类占位。
	"Requires": true, "Provides": true, "Run": true,
}

// looksLikeContext 判这一位像不像一个 `context.Context`——`ctx` / `rootCtx` /
// `context.Background()` / `context.TODO()` / `rc.Context()`。
//
// 阶段 2 把 ctx 从 `New` 上拿掉了，旧示例的第一个实参正是它；而「实参够不够」这条判据
// 看不见它（旧形状是**多**一个实参，不是少一个）。
func looksLikeContext(arg string) bool {
	s := strings.TrimSpace(arg)
	return s != "" && (strings.HasSuffix(s, "ctx") || strings.HasSuffix(s, "Ctx") ||
		strings.HasPrefix(s, "context.") || strings.HasSuffix(s, ".Context()"))
}

// nonStringArgs = 长得像标识符、但求值结果不可能是 string 的那几个：`nil` 是无类型零值，
// `true` / `false` / `iota` 是预声明常量。
var nonStringArgs = map[string]bool{
	"nil": true, "true": true, "false": true, "iota": true,
}

// isSyncedPkgDir 识别站点双语包参考的生成目录，包含 `core` 下的子包。
// `site/scripts/sync-docs.mjs` 从各包 README 生成这些页面（唯一来源是仓库里的 README，已经被扫到），
// 是构建产物、不入库，本地残留一份旧的会让这条用例假红。
func isSyncedPkgDir(path string) bool {
	norm := filepath.ToSlash(path)
	for _, prefix := range []string{"site/packages/", "site/en/packages/"} {
		if rest := strings.TrimPrefix(norm, prefix); rest != norm {
			return !strings.Contains(rest, "/")
		}
	}
	return false
}

// splitCallArgs 从 `(` 起解析平衡的实参表，返回顶层实参（已去掉首尾空白）与整段文本。
// 跳过字符串 / 字节串 / 符文量与注释，所以示例注释里的括号不会把切分带偏。
func splitCallArgs(text string, open int) ([]string, string, bool) {
	var args []string
	depth, start := 0, open+1
	for i := open; i < len(text); i++ {
		switch c := text[i]; {
		case c == '"' || c == '`':
			for i++; i < len(text); i++ {
				if text[i] == '\\' && c == '"' {
					i++
					continue
				}
				if text[i] == c {
					break
				}
			}
		case c == '\'':
			for i++; i < len(text); i++ {
				if text[i] == '\\' {
					i++
					continue
				}
				if text[i] == '\'' {
					break
				}
			}
		case c == '/' && i+1 < len(text) && text[i+1] == '/':
			for i++; i < len(text) && text[i] != '\n'; i++ {
			}
		case c == '/' && i+1 < len(text) && text[i+1] == '*':
			for i += 2; i+1 < len(text) && !(text[i] == '*' && text[i+1] == '/'); i++ {
			}
			i++
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
			if depth == 0 {
				last := strings.TrimSpace(text[start:i])
				if last != "" {
					args = append(args, last)
				}
				return args, text[open : i+1], true
			}
		case c == ',' && depth == 1:
			args = append(args, strings.TrimSpace(text[start:i]))
			start = i + 1
		}
	}
	return args, text[open:], false
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
