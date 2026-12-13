package yaml

import (
	"strings"
	"testing"

	"github.com/Luo-root/pulse"
	"github.com/Luo-root/pulse/flow"
)

// 流的两端需要同时运行。用 Produce 的装配期检查验证根图和模板的有效额度，
// 额度 1 时拒绝，额度至少为 2 或不限时放行。
func TestLoadOptionsQuotaPrecedence(t *testing.T) {
	limit := func(n int) []flow.Option { return []flow.Option{flow.WithMaxRunning(n)} }

	cases := []struct {
		name         string
		opts         LoadOptions
		wantRejected bool
	}{
		{"都不写 = 不限", LoadOptions{}, false},
		{"MaxRunning=1", LoadOptions{MaxRunning: 1}, true},
		{"MaxRunning=2", LoadOptions{MaxRunning: 2}, false},
		{"Graph(1) + MaxRunning=0 ⇒ 仍是 1", LoadOptions{Graph: limit(1)}, true},
		{"Graph(1) + MaxRunning=-1 ⇒ 仍是 1", LoadOptions{Graph: limit(1), MaxRunning: -1}, true},
		{"Graph(1) + MaxRunning=2 ⇒ 2 生效", LoadOptions{Graph: limit(1), MaxRunning: 2}, false},
		{"Graph(3) + MaxRunning=1 ⇒ 1 生效（更小也压）", LoadOptions{Graph: limit(3), MaxRunning: 1}, true},
	}

	src := pulse.NewKey[<-chan int]("quota.probe")
	need2 := func(rc *flow.RunCtx, send func(int) error) error { return nil }

	for _, c := range cases {
		for _, template := range []bool{false, true} {
			g, err := newRootGraph("quota-probe", "", c.opts)
			if err != nil {
				t.Fatalf("%s: newRootGraph: %v", c.name, err)
			}
			if template {
				g, err = newTemplateGraph("template-probe", g)
				if err != nil {
					t.Fatalf("%s: newTemplateGraph: %v", c.name, err)
				}
			}
			err = flow.Produce(g, "p", "", src, need2)
			if rejected := err != nil; rejected != c.wantRejected {
				t.Fatalf("%s (template=%t): 装配期 %v，want rejected=%v（err=%v）", c.name, template, rejected, c.wantRejected, err)
			}
			if err != nil && !strings.Contains(err.Error(), "cannot host this stream") {
				t.Fatalf("%s: 拒的理由不对：%v", c.name, err)
			}
		}
	}
}
