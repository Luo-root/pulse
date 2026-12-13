# Pulse CI 检查

以 Actions 的实际运行和 GitHub Settings 为准。`main` 的必需检查为 `test` 和 `docs-check`，均来自 GitHub Actions。
用 `gh pr checks <编号> --required` 查看当前 PR 已上报的必需检查，去掉 `--required` 可查看全部已上报的检查。
必需项未出现在输出中不等于通过；请核对目标分支、当前提交和 GitHub 的合并状态。

| 检查 | 触发与运行目录 | 验证与本地复查 |
| --- | --- | --- |
| [`test`](workflows/ci.yml) | PR、推送到 `main`；Ubuntu，仓库根目录；必需。 | 用 `go.mod` 声明的工具链、`GOWORK=off`、`GOFLAGS=-mod=readonly` 跑构建、`vet`、跟踪 Go 文件格式与全量 `go test -race -count=1 ./...`。检查生产包的依赖边界，最后确认 `go.mod`、`go.sum` 未变化。 |
| [`benchmark-correctness`](workflows/ci.yml) | 同上；Ubuntu，`benchmarks/dag`；非必需。 | `GOWORK=off`，运行该模块的构建、`vet`、`go test -race -count=1 -timeout=180s ./...` 和 `python ../tools/test_tools.py`。 |
| [`production-correctness`](workflows/ci.yml) | 同上；Ubuntu 与 Windows，`benchmarks/production`；非必需。 | `GOWORK=off`，运行构建、`vet`、`go test -mod=readonly -race -count=1 -timeout=180s ./...`，以及工作流中的采样和汇总测试。 |
| [`durable-contract`](workflows/ci.yml) | PR、推送到 `main`；Ubuntu 与 Windows；非必需。 | 按工作流的 `DURABLE_SHA` 检出 Durable，用 `go.work` 绑定当前 Pulse、Durable 和 SQLite 模块。日志显示两个检出的提交和三个模块的实际 `Dir`。FileStore 要求子图、失败流、重试观测和嵌套共享 `Open` 取消四项进程恢复全部通过，并通过 `PULSE_TEST_TARGETED_OPEN=1` 启用和核对 `cancel-child-before-write` 子用例。SQLite 执行 `TestSQLiteRuntimeRecovery`。 |
| [`coverage-report`](workflows/core-coverage.yml) | 目标为 `main` 的 PR，或手动运行；Ubuntu，根目录；非必需。 | 从 `go list ./...` 枚举含生产源码的包，跨包插桩并要求每个包至少命中一条语句。检查范围包含根包、`flow`、`fault`、`internal/engine`、`observe` 和 `yaml`。`pulse-coverage-` 工件（`coverage.out`、`functions.txt`、`summary.md`）上传成功后才显示任务摘要，工件保留 7 天。 |
| [`docs-check`](workflows/docs.yml) | 目标为 `main` 的 PR，不限路径；Ubuntu；必需。 | 根目录跑 `GOWORK=off go test -mod=readonly -count=1 -run '^TestDocsExample' .`，在 `site/` 用 Node 22 跑 `npm ci`、`npm run build`。看签名或站点构建步骤，不生成发布工件。 |
| [`windows-core`](workflows/core-windows.yml) | 目标为 `main` 的 PR；Windows，根目录；非必需。 | 设置 `GOWORK=off`、`GOFLAGS=-mod=readonly` 后跑 `go test -v -count=1 ./...`；从步骤日志核对 Go 版本及实际用例，不等同于 Windows 生产适配器检查或 Ubuntu 全量竞态。 |
| [`site`](workflows/site.yml) | 命中 README、站点或工作流路径的 PR、`main` 推送；手动发布请选择 `main`；`site`；非必需。 | Node 22，`npm ci`、`npm run build`；PR 只构建和上传校验工件。只有部署任务拥有 Pages 和 OIDC 写权限，且发布须通过 `github-pages` 环境的 `main` 分支规则。`docs-check` 仍独立检查签名和站点构建。 |

三个面向 `main` 的新检查监听创建、推送更新、重开和编辑 PR。只把目标分支改为 `main` 也会请求检查，无需再推提交；
目标已为 `main` 时，编辑标题或正文也会触发。

目标为 `main` 的 fork PR 是否需要审批，由 GitHub 按上游仓库的
[Actions 审批规则](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/approve-runs-from-forks)判定。
若显示等待审批，有写权限的维护者应先核对目标和来源的仓库及分支、PR 当前提交和完整差异，尤其是工作流变更，再决定是否批准运行。
等待审批不算检查通过；验收以当前 PR 提交对应的 Actions 运行及其实际步骤结果为准。

在仓库根目录用 Bash 查看根包的直接导入和各生产包的非标准库依赖。

```bash
GOWORK=off GOFLAGS=-mod=readonly go list -f '{{join .Imports " "}}' .
GOWORK=off GOFLAGS=-mod=readonly go list -deps -f '{{if and .DepOnly (not .Standard)}}{{.ImportPath}}{{end}}' .
GOWORK=off GOFLAGS=-mod=readonly go list -deps -f '{{if and .DepOnly (not .Standard)}}{{.ImportPath}}{{end}}' ./flow
GOWORK=off GOFLAGS=-mod=readonly go list -deps -f '{{if and .DepOnly (not .Standard)}}{{.ImportPath}}{{end}}' ./internal/engine
GOWORK=off GOFLAGS=-mod=readonly go list -deps -f '{{if and .DepOnly (not .Standard)}}{{.ImportPath}}{{end}}' ./fault
GOWORK=off GOFLAGS=-mod=readonly go list -deps -f '{{if and .DepOnly (not .Standard)}}{{.ImportPath}}{{end}}' ./observe
GOWORK=off GOFLAGS=-mod=readonly go list -deps -f '{{if and .DepOnly (not .Standard)}}{{.ImportPath}}{{end}}' ./yaml
```

根包使用 `flow` 和 `internal/engine`，后者只依赖标准库和 `fault`。`observe` 读 `flow` 事件，`yaml` 使用 `pulse`、`flow`、`fault` 和 `gopkg.in/yaml.v3`。CI 检查直接导入与依赖闭包。运行 `go run ./scripts/genfacade.go -check` 校验 `flow` 的声明和方法说明，运行 `go run ./scripts/checkapi.go` 核对根包的五个构造器和所有公开包的[导出清单](../testdata/api.golden)。

CI 的 Core 竞态测试加 `-json`，原 Go 退出码仍决定测试结果。任务摘要列出包级结果或失败包与用例。
仅竞态测试步骤失败时上传诊断，保留 7 天：`pulse-core-test-logs-` 工件的 `stdout.jsonl` 为原始测试与构建事件，
`stderr.log` 保留其余诊断。更早的构建、`vet` 或格式失败看对应步骤日志；取消或 runner 强制超时不承诺上传。

只有新检查在实际 PR 上验证了成功、失败及触发范围，才讨论设为必需。如果 `docs-check` 门禁误拦，只撤回这条必需规则；
保留 `test` 的必需规则和 `docs-check` 工作流，并同步更新本指南。工作流实现问题可另行回退对应 PR。
共享 runner 的计时不是合并门槛，验收见 [#545](https://github.com/Luo-root/pulse/issues/545)。
