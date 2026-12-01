# 开发者指南（v2mem）

面向要改代码、补测试、跑门禁的开发者。使用者入口见 [README](../README.md)。

## 构建与常用命令

```bash
make test        # go test ./...（CGO_ENABLED=0）
make test-install # 安装脚本 dry-run / mock（不联网）
make test-watch  # 巡检判据分级回归 + 判据表↔脚本同步检查（临时库 + mem stub，不触碰 ~/.v2mem）
make build       # → bin/mem
make smoke       # 造一个临时库跑 add/search/stats
make build-linux # 交叉编译（Go 内建，无需交叉工具链）
make build-win
make cover       # 覆盖率报告：终端汇总 + coverage.html 逐行可视化
make cover-gate  # 覆盖率门禁：逐包校验下限，不达标退出 1
make cover-update # 用当前实测值刷新下限（棘轮：只允许上调；降标须 FORCE=1）
```

提交前必跑 `make cover-gate`。阈值单一真理源是 `coverage-policy.txt`，不在 README 重复。

维护入口示例：`mem maintain --stage=proposal,adjudicate --model-auto --model-tag dev@v1`
（阶段顺序固定 proposal→adjudicate→consolidate→gc；`--dry-run` 全阶段零写）。

正文提炼（`mem repair content`）示例，细节见 [design-content-enhance.md](./design-content-enhance.md)：

```bash
mem repair content --dry-run                  # 只列过程叙述候选，不调模型、不写库
mem repair content --preview --limit 5        # 调模型出 before/after，不写库
mem repair content --filter=all --limit 20    # 正式改写并归档到 <db 目录>/enhance/
mem repair content --rollback <tag|file> --dry-run   # 核对可还原条目，再摘掉 --dry-run
```

`--model-tag` 缺省取 `model.json` 的 `model_tag`；缺失即报错，不静默兜底。

## 安装 / 更新 / 部署

### 本地调试部署（开发时推荐）

**本地只要管"调试部署"，发布的版本走远程路径见下节。** 软链让 `$GOPATH/bin/mem` 指向仓库构建产物，值随代码变。

1. **装（一次性）**：`make build` → `bin/mem`，再软链进 PATH：
   ```bash
   make build                                    # → bin/mem
   ln -sf "$PWD/bin/mem" "$(go env GOPATH)/bin/mem"
   ```
2. **每次改动的「改 → 编 → 验」循环**：
   ```bash
   make build      # 重新编译 → bin/mem（软链自动跟到新产物）
   mem --help      # 子命令清单应包含本次改动项
   make smoke      # 独立临时库跑 add→search→stats，先拦明显回归
   ```
3. **观测读/写是否按预期留痕**（写侧治理是否有回归就看这里）：
   ```bash
   mem audit --tail 5     # 最近审计事件：read（search/注入）与 write（add）各归其位
   ```
4. **调试隔离**：别把测试数据写进真实长期库，用 `--db` 指独立测试库（`--db` 对所有数据命令通用，`-json` 便于脚本解析）：
   ```bash
   DB=/tmp/v2mem-debug.db; rm -f "$DB" "$DB-wal" "$DB-shm"
   mem add    --db "$DB" --kind decision "隔离测试：不进长期库"
   mem search --db "$DB" "隔离测试"
   ```
5. **切回发布版 / 撤销本地**：`make install`（写真实文件）或重跑 curl 安装即脱离软链。
   ⚠️ 软链状态下别跑 `make install`：`go install` 会写真实文件**覆盖软链**，之后改动不再自动跟随；
   想再回开发软链就重跑第 1 步的 `ln -sf`。

### 远程发布版（使用者路径）

`scripts/install.sh` 优先下载 GitHub Release 上的预编译文件。`latest` 用
`/releases/latest/download/<文件名>`，不是 `/releases/download/latest/…`。
下载成功后还会取同版本的 `checksums.txt` 做 SHA256 校验：哈希不符即拒绝落地并回退源码构建；
**v0.5.1 及更早的 Release 没有该清单**，此时打印一次 WARN 后跳过校验，历史 tag 保持可安装。
清单与二进制同源于同一个 Release，只防传输损坏与错配，**不是发布者签名**。
下载前会创建安装目录。下载失败或 `--from-source` 时浅克隆到临时目录，再
`CGO_ENABLED=0 go build`（`curl|bash` 时没有仓库目录，不能在当前目录直接构建）。
已有 `GOPROXY` / `GOSUMDB` 原样保留；国内模块超时可先
`export GOPROXY=https://goproxy.cn,direct`。没有 `go` 或 `git` 时直接失败并说明原因。

带参数：`curl -fsSL …/scripts/install.sh | bash -s -- --version vX.Y.Z`。

### 发版（对外）

main 推送会跑 `make cover-gate` 与 `make eval-gate`，通过后推导 tag 并推送，然后在**同一次**
workflow 里交叉编译并上传（`GITHUB_TOKEN` 推上去的 tag 不会再触发一条 tag 流水线）。
`eval-gate` 把 `eval/sandbox` 灌进临时库再打分，**不读** `~/.v2mem/mem.db`。`gold/` 里的个人标注只给本机
`mem eval recall --gold-dir gold`，不参与发版。推送已有 `vX.Y.Z`，或在 Actions 里对 `release` 填写 tag 后手动跑
（tag 还不存在时，会在所选 ref 上创建）时，只再跑 `cover-gate`，不再跑 `eval-gate`。

产物文件名：`mem-darwin-amd64`、`mem-darwin-arm64`、`mem-linux-amd64`、
`mem-linux-arm64`、`mem-windows-amd64.exe`，以及 `checksums.txt`
（`make release-assets` 写到 `dist/`；Linux 用 `sha256sum`、macOS 用 `shasum -a 256` 生成）。
`release-assets.sh` / `publish-release.sh` / `install.sh` 三处的文件名是同一份契约，由 `make test-install` 断言。

验证：`curl -fsSL …/scripts/install.sh | bash -s -- --version vX.Y.Z`。
脚本断言：`make test-install`（覆盖校验通过、清单缺失降级、哈希不符拒绝落地三条分支）。
CI job `install-script` 额外跑 shellcheck。

Windows 预编译只有 amd64；安装脚本只支持 Git Bash / MSYS，没有 Windows runner 实测。

## 目录结构

```
cmd/mem/            CLI 入口（命令名 mem）
  main.go           add/search/touch/forget/gc/export/import/stats + help
  hook.go           钩子入口（读 stdin、注入、审计埋点）
  init.go           配置生成：扫描选择、合并写入、指令块
  level1.go         ingest（机械化搬运）与 budget（体量守卫）
  measure.go        audit / eval recall / eval write / eval activity / eval flow
  eval_distill.go   eval distill：窗口内 distill_runs 汇总（R12 权威源，mode=ro 只读）
  mcp.go            MCP stdio server（initialize/tools list/call，读写 5 工具 + 候选裁决 3 工具）
internal/
  store/            SQLite + FTS5、schema、生命周期、跨设备归并、相似归并
  similarity/       字符 n-gram + MinHash + 四条护栏（纯算法，无 IO）
  harness/          12 个工具入口的接入注册表（纯数据）
  audit/            审计日志读写与汇总
  eval/             评测指标（纯函数，口径可独立测试）
scripts/
  install.sh        curl 一键安装：预编译下载 + SHA256 校验，失败则浅克隆再构建
  release-assets.sh 交叉编译五个 Release 文件并生成 checksums.txt
  publish-release.sh 把 dist/（含 checksums.txt）上传到 GitHub Release
  cover-gate.sh     覆盖率门禁实现
```

## 覆盖率纪律

覆盖率不是目标，是**防回退的闸门**。门槛写在 `coverage-policy.txt`（单一真理源），
由 `make cover-gate` 逐包校验 —— 任一项低于下限即非零退出。

门槛按**代码性质**分层，而不是给全仓一刀切一个数字：

| 包 | 下限 | 目标 | 为什么是这个量级 |
|:---|---:|---:|:---|
| `internal/eval` | 97% | 98% | 纯函数指标（命中率/漏记/碎片），输入空间可穷举 |
| `internal/similarity` | 96% | 97% | 纯算法、无 IO，n-gram 与护栏都可用构造数据打满 |
| `internal/harness` | 93% | 96% | 纯数据注册表，条目自洽性本身就可断言 |
| `internal/audit` | 86% | 90% | 日志读写；剩余主要是 IO 错误分支 |
| `internal/store` | 82% | 88% | SQL 与事务，含大量 sqlite 错误路径 |
| `cmd/mem` | 81% | 85% | CLI 编配层，职责是接线而非承载逻辑 |
| **整体** | **83%** | **88%** | |

三条纪律：

- **口径是包内视角**（`go test ./... -coverprofile`）：每个包由自己的测试负责，
  跨包调用产生的覆盖不计入被调方。所以「`cmd/mem` 的测试跑到了 `harness` 的代码」
  不算 `harness` 的覆盖率 —— 它需要自己的单元测试。这是 Go 的标准语义，
  也是唯一能让「哪个包该补测试」有确定答案的口径
- **棘轮只允许上调**：`make cover-update` 用实测值刷新下限，但拒绝下调。
  确需降标要显式写 `make cover-update FORCE=1`，并在提交信息里说明原因 ——
  门槛的松动必须是人为决定，不能顺手发生
- **新包必须登记**：门禁拒绝任何未出现在 `coverage-policy.txt` 里的包，
  不允许存在无门槛的包（同 Makefile 里「宁可没有目标，也不留静默的假目标」）

当前 0% 覆盖的只剩 4 个 CLI 入口与调度函数：`main`、`cmdGC`、`cmdStats`、`cmdEval`。
其中 `cmdStats` 由 `make smoke` 端到端跑到，其余是进程入口与低频子命令 ——
**已知欠账，不是遗漏**：给它们写单元测试等于重测 flag 解析，收益低于维护成本。

## 测试纪律

不是建议，是踩过坑后固化的：

- **测试必须隔离 `HOME`**：`mem init` 在未给 `--project` 时写"用户级配置"路径。
  曾因未隔离，测试二进制路径被写进了真实的 `~/.claude/settings.json`。
  现在 `TestMain` 把 `HOME` 指向临时目录，并有护栏用例固化这一点
- **变异测试要能编译**：用 `if false` 屏蔽分支会让变量变成未使用 → 编译失败 →
  测试根本没跑（失败行还会被 `grep` 过滤掉），得到的是假结论。变异要保留变量使用
- **负向断言要枚举全库**，不能只看检索返回的条目 —— 标题行本就不会被任何查询命中，
  用它做负向断言等于没检查

## MCP server 实现说明

`mem mcp` 暴露给支持 MCP 的 AI 工具：检索与写入走标准协议，配置只需一行进程启动。

- **自实现而非引 SDK**：项目纪律是「直接依赖只有 1 个、零外部服务」。
  MCP stdio 只是 newline-delimited JSON-RPC 2.0 的一个小子集（`initialize` /
  `tools/list` / `tools/call` / `ping`），自实现约 250 行且可纯函数单测；
  引 mcp-go 会破坏单文件轻量卖点，换来的流式/采样能力当前用不上
- **工具面刻意最小**：`search` / `add` / `ls` / `touch` + 只读 `recall_context`，
  再加复核面 `review_ls` / `review_withdraw` 与无钩子兜底 `maintain_wake`
  （见 design-write-governance.md §12）。`distill` 与评测/运维（audit、eval、gc、consolidate）仍不进工具面
- **审计复用**：MCP 的检索/写入与 CLI 共享 `manual-search`/`manual-add` 埋点，
  MCP 通道的使用也会进入 `mem eval activity` 的评测样本，不会被悄悄漏掉
- **测试分层**：协议纯函数（`dispatch`）直接喂 map 断言响应；传输层（`serve`）
  用字符串管道测逐行 round-trip 与解析错误；`cmdMCP` 经真实 stdin/stdout 端到端

## 合并门禁与留痕

多波并行合入统一用 `git merge --no-ff`。提交正文必须**用真换行**（不要写字面量
`\n`）记录三项，否则事后无法复核：

```text
merge: T4 读侧供给与反馈闭环

Base: c1ec893
Gate: go test ./internal/recall -v PASS
      make test PASS 13 包
      make cover-gate PASS TOTAL 84.1% 下限 83
      make eval-gate PASS Recall@5=1.00
Closes: T4
```

`Gate:` 只列命令名不算留痕：必须写**通过/失败结论与关键数值**（覆盖率、Recall@5、
p95、e2e 通过数），并附本分支专属测试的输出尾部。子 Agent 的交付五项见开发计划 §8。

### 阶段 0 → T4 的门禁补记

`a5d3c57..05fbe4e` 共 9 个 merge，正文都只有命令名、`\n` 是字面量、无输出尾部，
不能作为证据。**不 rewrite 历史**，改在此补记 Base 与实测结果。

| 合并 | Base | 内容 | 正文声称的 Gate |
|:---|:---|:---|:---|
| `38ebfa8` | `a5d3c57` | T1.0 Evidence schema 与迁移 | migration / test / cover-gate / e2e / eval-gate |
| `8d31941` | `38ebfa8` | 契约冻结 | build / test / cover-gate |
| `b0d45aa` | `8d31941` | 计划外：第二波共享表 | test / cover-gate |
| `05828d5` | `b0d45aa` | T1.1 归档与连续游标 | evidence / test / cover-gate / e2e |
| `33467f9` | `05828d5` | T1.2 Hook/transcript/spool | cmd 测试 / test / cover-gate / e2e |
| `d6ab14f` | `33467f9` | T2 Proposal 执行器 | proposal / test / cover-gate |
| `c1ec893` | `d6ab14f` | T3 CommitPolicy | commit / test / cover-gate |
| `a025a3e` | `c1ec893` | T4 读侧供给 | recall / test / cover-gate / eval / e2e（local insteadOf） |
| `05fbe4e` | `a025a3e` | 计划外：Proposal Hook 开关 | cmd 测试 / test / cover-gate |

补记实测（`main@05fbe4e` 审计重跑 + 审计修正分支复跑）：

| 门禁 | 实测结果 |
|:---|:---|
| `make test` | 13 个包全绿 |
| `make cover-gate` | TOTAL 84.5% / 下限 83；`internal/store` 83.4% / 下限 82（余量 +1.4pt） |
| `make eval-gate` | Recall@5=1.00，回归 0pp |
| `make test-e2e` | 7/7 PASS。GitHub 不可达时用临时 `GIT_CONFIG_*` 的 `url.<本地路径>.insteadOf` 指向本仓库，不改全局配置 |
| `go test -race ./internal/store -run TestCommitAcceptConcurrentRevisionCASHasSingleWinner` | PASS。`Makefile` 没有 race 目标，计划 §4.4 这条必须手工跑 |
| `go test ./cmd/mem -run TestHookReadSupplyP95Under50ms -v` | p95=3.38ms（n=80，阈值 <50ms） |
| `go test ./internal/recall -run TestT4AcceptanceMetrics -v` | 供给率 100%、注入 precision 86.1%（31/36）、弃答 100% |

覆盖率、p95、T4 指标为审计修正分支上的数值；e2e 的 `insteadOf` 只作用于测试进程，
不会写进 `~/.gitconfig`。
