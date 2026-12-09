# 开发者指南（v2mem）

面向要改代码、补测试、跑门禁的开发者。使用者入口见 [README](../README.md)。

## 构建与门禁

```bash
make build            # → bin/mem
make test             # gofmt 检查 + go test ./...
make cover-gate       # 逐包校验覆盖率下限（coverage-policy.txt）
make eval-gate        # 沙箱 Recall@5 门禁（test/eval，临时目录，不读 ~/.v2mem）
make test-e2e         # 黑盒生命周期（构建 → setup → init → hook → 提炼 → search → status → uninstall）
make test-install     # 安装脚本 dry-run / mock（不联网）
make test-verify-install  # verify-install.sh 的回归（临时 HOME + mem stub）
make test-fmt         # 格式门禁自身的回归
make smoke            # 临时 HOME 跑 status + harness
make build-linux / build-win
```

提交前至少跑 `make test && make cover-gate && make eval-gate`；改接入/安装流程再跑
`make test-e2e && make test-install && make test-verify-install`。

### 更新本地二进制

软链（开发态）：

```bash
make build
ln -sf "$PWD/bin/mem" "$(go env GOPATH)/bin/mem"
```

worktree 里构建只更新该 worktree；要验证分支，软链必须指向该 worktree 的 `bin/mem`，
验证完切回主仓库再指一次。合入并清理后要重建主分支的 `bin/mem`。

## 目录结构

```
cmd/mem/
  main.go             命令分发与 usage
  init.go             安装入口：文件管线 + 宿主 hooks
  hooks_install.go    hooks 合并写入 / 扫描选择 / 指令块
  install_new.go      store、Skill、MCP、Git、迁移与四项冒烟
  setup.go            模型来源配置（CLI / API / off）
  hook.go             钩子入口：事件解析、注入、永不阻断宿主
  hook_capture.go     SessionStart/PromptSubmit 注入；Stop 等落候选
  pipeline_trigger.go 批量触发（3 条 / 2 小时）
  closeout.go         closeout CLI 与 MCP 共用队列写入
  memory_apply.go     批量修改/删除正式记忆
  mcp.go / mcp_new.go MCP stdio；唯一工具 mem + 8 个 action
  search.go / panel.go / harness.go   检索、状态、宿主诊断
  observe.go          按周观测：全链路健康度 + 记忆/丢弃抽样（只读）
  sync.go / sync_store.go             仅同步 memory.md 与 rules.md
  migrate.go          旧 SQLite 一次性迁移
  uninstall.go        只摘 # v2mem 条目
internal/
  memory/             memory.md 解析/原子写、pending、淘汰区、指标、旧库迁移
  index/              派生 SQLite FTS、中文一元+二元、QueryGate、Rebuild
  rules/              规则文件、预过滤、补丁、持久去重、回放
  pipeline/           批量提炼、模型 Fallback、30 字校验
  harness/            12 个宿主注册表（纯数据）
  distill/            CLI 探测与 API 报文（只负责调模型）
  eval/               评测指标（纯函数）
  observe/            周观测：ISO 周聚合、六段健康度、丢弃原因分布、过程数据体量
  scrub/              密钥/敏感信息打码
test/
  e2e/                黑盒生命周期（build tag e2e）
  eval/               沙箱 Recall@5（build tag eval）
```

## 覆盖率纪律

门槛写在 `coverage-policy.txt`（单一真理源），`make cover-gate` 逐包校验。
口径是**包内视角**：每个包由自己的测试负责，跨包调用不算被调方的覆盖。

| 包 | 下限 | 目标 |
|:---|---:|---:|
| `internal/eval` | 100% | 100% |
| `internal/scrub` | 100% | 100% |
| `internal/harness` | 93% | 96% |
| `internal/memory` | 92% | 95% |
| `internal/rules` | 91% | 95% |
| `internal/index` | 90% | 95% |
| `internal/pipeline` | 89% | 92% |
| `internal/distill` | 88% | 92% |
| `internal/observe` | 90% | 95% |
| `cmd/mem` | 81% | 85% |
| **整体** | **86%** | **88%** |

三条纪律：

- **棘轮只允许上调**：`make cover-update` 用实测值刷新下限，拒绝下调；
  确需降标写 `make cover-update FORCE=1`，并在提交信息里说明原因。
- **新包必须登记**：门禁拒绝任何未出现在 `coverage-policy.txt` 里的包。
- **删除包要同时删行**：策略里保留已删除包会以"未采集到"失败。

## 测试纪律

- **必须隔离 `HOME`**：`mem init` 会写用户级配置与 `~/.v2mem`。
  `cmd/mem` 的 `TestMain` 把 `HOME` 指到临时目录，并有护栏用例固化。
- **宿主环境变量要清掉**：`CLAUDE_PROJECT_DIR` 等会覆盖钩子的项目推断，
  测出来的会变成"宿主环境"而不是被测逻辑。
- **TDD**：先写失败的回归用例，再改实现；修复轮必须留下能复现原问题的用例。
- **变异测试要能编译**：用 `if false` 屏蔽分支会让变量未使用导致编译失败，
  测试根本没跑，得到假结论。

## MCP 实现

- 自实现 JSON-RPC（`initialize` / `tools/list` / `tools/call` / `ping`），不引 SDK；
- 工具面固定一个 `mem`，`action` 枚举见 `mcp_new.go`；未知 action 返回 `-32602`；
- 协议纯函数 `newMCPDispatch` 可用 map 直接断言；传输层 `serveNewMCP` 用管道测逐行 round-trip；
- 工具的写操作与 CLI 共享同一套 `memory` / `rules` 实现，不维护第二套语义。

## 合并门禁与留痕

多波并行合入统一用 `git merge --no-ff`。提交正文必须**用真换行**（不要字面量 `\n`）
记录三项：

```text
merge: Task 17 删除旧架构与文档收口

Base: <sha>
Gate: make test PASS（9 包）
      make cover-gate PASS TOTAL 86.9% 下限 86
      make eval-gate PASS Recall@5=1.0000
      make test-e2e PASS 6/6
Closes: 17
```

`Gate:` 只列命令名不算留痕：必须写通过/失败结论与关键数值，并附本分支测试输出尾部。

## 发版

main 推送会跑 `cover-gate` 与 `eval-gate`，通过后推导 tag 并交叉编译上传。
`eval-gate` 只读 `eval/sandbox`，不读个人数据。

产物：`mem-darwin-amd64`、`mem-darwin-arm64`、`mem-linux-amd64`、
`mem-linux-arm64`、`mem-windows-amd64.exe`、`checksums.txt`。
`release-assets.sh` / `publish-release.sh` / `install.sh` 的文件名是同一份契约，
由 `make test-install` 断言。

Windows 只保证交叉编译；文件锁与原子替换未在 Windows runner 实测。

## 历史

0.1 的 `internal/store`、`evidence`、`proposal`、`commit`、`audit`、`recall`、
`similarity`、`transcript`、`testkit` 已删除；对应设计文档与验收记录保留在 `docs/` 下，
开头标记「历史文档」。判断该不该做以 `docs/VALUE.md` 为准。
