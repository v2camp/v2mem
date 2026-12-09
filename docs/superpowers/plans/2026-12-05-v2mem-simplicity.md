# v2mem 极简化与易用性提升 Implementation Plan

- 日期：2026-12-05
- 状态：待执行
- Spec：`docs/superpowers/specs/2026-12-05-v2mem-simplicity-design.md`
- 路线：文件真理源 + 可重建 SQLite 派生索引

## Goal

把 v2mem 重构为默认无感、自动沉淀、按需治理的单文件记忆工具：一个可执行文件、一个 `mem` Skill、一个 MCP `mem` 工具，Hooks 负责确定性自动化。

## Architecture

- `memory.md` 是正式记忆唯一真理源；SQLite 只保存元数据与中文 FTS/BM25 索引。
- `pending.jsonl` 保存待批量处理候选；`eviction.jsonl` 保存全局最近 500 条淘汰记录。
- 规则统一存放在 `rules.md`，每行一条，支持全局与项目规则。
- Hooks 在规则降噪后写 pending；达到 3 条或等待 2 小时触发模型处理。
- 模型 Fallback 为 Harness CLI → LLM API；都失败则进入淘汰区并提示。
- `mem-chat` 通过唯一 MCP 工具 `mem` 完成检索、规则补丁、回放和记忆补丁。
- Git 只同步 `store/`，用户可选择不启用。

## Tech Stack

- Go 标准库：`os`、`encoding/json`、`flag`、`context`、`os/exec`、`path/filepath`。
- 现有依赖 `modernc.org/sqlite`，仅用于派生索引。
- 不新增第三方依赖，不引入常驻进程或云服务。

## Global Constraints

- 新包必须在 `coverage-policy.txt` 登记下限；现有包覆盖率不得下降。
- 所有文件写入使用单写锁 + 同目录临时文件 + 原子替换。
- 正式记忆正文不超过 30 个 Unicode 字符，标点计入；禁止截断写入。
- 淘汰区严格 500 条 FIFO、单条 4 KB、仅本地。
- 被规则降噪丢弃的内容不写 pending，也不写淘汰区，只增加聚合计数。
- pending 设置硬上限，溢出候选进入淘汰区并标记 `pending_overflow`。
- 模型失败不自动重试。
- 有效命中按「检索返回且 touch 或显式引用」计算，只观察，不设早期阈值。
- 旧 SQLite 业务层、 observations、candidates、证据链和兼容命令在迁移验收后删除。
- 每个阶段必须在独立 worktree 开发，合并提交正文按 `AGENTS.md` 记录 `Base` / `Gate` / `Closes`。

## Review Focus

1. `memory.md` 解析失败时不得覆盖原文件。
2. Hook 与 MCP 并发写入时不得丢失更新。
3. 索引删除后可从 `memory.md` 全量重建，检索结果一致。
4. 30 字符限制按 Unicode rune 计数，中文、emoji、标点均正确。
5. 淘汰区超过 500 条时只淘汰最旧，单条超过 4 KB 时截断并标记。
6. 无 Hooks 宿主明确降级为尽力而为，不宣称确定性自动保证。
7. 旧库迁移只迁移正式记忆，旧库备份保留，迁移幂等。

---

## Phase 1：文件存储、规则与派生索引

### Task 1：`memory.md` 文档模型与原子写入

**Files**
- Create: `internal/memory/document.go`
- Create: `internal/memory/document_test.go`
- Modify: `coverage-policy.txt`

**Interfaces**
- `type Entry struct { ID, Project, Date, Content, Status string }`
- `type Document struct { Entries []Entry }`
- `Parse(path string) (Document, error)`
- `ValidateContent(content string) error`
- `Render(doc Document) ([]byte, error)`
- `WriteAtomic(path string, doc Document) error`
- `ApplyPatch(path string, patch Patch) (Document, error)`

**Steps**
- [ ] 写失败测试：全局/项目分节、日期 + ID + 正文解析、withdrawn 墓碑、30 rune 边界、非法 ID、解析失败保留原文件。
- [ ] 跑测试确认失败：`go test ./internal/memory -run 'TestParse|TestValidateContent|TestWriteAtomic' -v`。
- [ ] 实现解析器与渲染器；只接受规范区块，未知格式返回错误。
- [ ] 实现文件锁、同目录临时文件、`fsync`、原子替换。
- [ ] 跑测试通过；登记 `internal/memory` 覆盖率下限。

### Task 2：pending、eviction 与每日指标

**Files**
- Create: `internal/memory/queue.go`
- Create: `internal/memory/queue_test.go`
- Create: `internal/memory/metrics.go`
- Create: `internal/memory/metrics_test.go`

**Interfaces**
- `AppendPending(path string, candidate Candidate) error`
- `ReadPending(path string) ([]Candidate, error)`
- `ConsumePending(path string, ids []string) error`
- `AppendEviction(path string, record EvictionRecord) error`
- `ListEviction(path string, filter EvictionFilter) ([]EvictionRecord, error)`
- `AppendMetric(dir, day string, metric Metric) error`
- `ReadMetrics(dir string, days int) ([]Metric, error)`

**Steps**
- [ ] 写失败测试：pending 追加/消费幂等、pending 上限溢出、eviction 500 FIFO、单条 4 KB、原因枚举、90 天指标清理。
- [ ] 实现 JSONL 有界写入；pending 溢出进入淘汰区，eviction 超限时重写为最近 500 条；eviction 不进入 Git 同步。
- [ ] 实现指标聚合，只存计数不存过程正文。
- [ ] 验证命令：`go test ./internal/memory -run 'TestPending|TestEviction|TestMetrics' -v`。

### Task 3：规则文件、降噪与批量补丁

**Files**
- Create: `internal/rules/rules.go`
- Create: `internal/rules/rules_test.go`
- Modify: `coverage-policy.txt`

**Interfaces**
- `type Rule struct { Scope, Project, Text string }`
- `Load(path string) ([]Rule, error)`
- `Filter(rules []Rule, project string, event Event) Decision`
- `ProposePatch(current []Rule, request string) (Patch, error)`
- `ApplyPatch(path string, patch Patch) error`
- `Backup(path string) error`

**Steps**
- [ ] 写失败测试：`*` 全局规则、`@project:<名称>` 项目规则、每行一条、空行/注释、非法标记、补丁校验、最近一次备份。
- [ ] 实现规则解析与匹配；内置规则在首次安装时写入 `rules.md`。
- [ ] 实现降噪：过程消息、重复、敏感、低价值；返回计数原因，不返回正文。
- [ ] 实现批量补丁：新增/修改/删除整体校验后应用；保留 `rules.md.bak`。
- [ ] 实现升级检测：程序携带的新内置规则与旧文件比较，展示差异并提示合并，不静默覆盖。
- [ ] 验证命令：`go test ./internal/rules -v`。

### Task 4：派生 SQLite 索引与中文检索

**Files**
- Create: `internal/index/index.go`
- Create: `internal/index/index_test.go`
- Create: `internal/index/search.go`
- Create: `internal/index/search_test.go`
- Modify: `coverage-policy.txt`

**Interfaces**
- `Open(path string) (*Index, error)`
- `Rebuild(memoryPath, indexPath string) error`
- `Upsert(entry memory.Entry) error`
- `Withdraw(id string) error`
- `Search(query string, opts SearchOptions) ([]Hit, error)`
- `QueryGate(query string) Gate`
- `AnalyzeQuery(query string) QueryProfile`
- `Touch(id string) error`
- `Close() error`

**Steps**
- [ ] 写失败测试：从 `memory.md` 重建、中文一元组/二元组、BM25 排序、项目/全局作用域、withdrawn 不检索、索引损坏可重建。
- [ ] 实现最小 schema：`memory_meta` + `fts_memory` + `usage`，不保存观测、候选或证据。
- [ ] 将现有中文分词与 `internal/recall` 的 QueryGate/AnalyzeQuery 迁入 `internal/index`，删除对旧 store/recall 的依赖。
- [ ] 实现重建：临时库构建成功后原子替换正式索引。
- [ ] 验证命令：`go test ./internal/index -v`；`make eval-gate` 不得退化。

### Task 5：旧库一次性迁移

**Files**
- Create: `internal/memory/migrate_legacy.go`
- Create: `internal/memory/migrate_legacy_test.go`
- Create: `cmd/mem/migrate.go`
- Create: `cmd/mem/migrate_test.go`

**Interfaces**
- `MigrateLegacy(dbPath, storeDir string, splitter func(string) ([]string, error)) (MigrationReport, error)`
- `cmdMigrate(args []string) error`

**Steps**
- [ ] 写失败测试：只读正式记忆、超长内容调用 splitter、无法拆分进入淘汰区、旧库备份、重复迁移零新增。
- [ ] 实现只读 SQLite 迁移器，仅读取 `memories`，不依赖旧 store 包。
- [ ] 实现 `mem migrate`：dry-run、备份旧库、生成 `memory.md`、重建索引、输出报告。
- [ ] 迁移验收后删除旧 `internal/store` 业务代码，仅保留迁移器。
- [ ] 验证命令：`go test ./internal/memory ./cmd/mem -run 'TestMigrate' -v`。

---

## Phase 2：自动沉淀管线

### Task 6：批量触发与模型 Fallback

**Files**
- Create: `internal/pipeline/pipeline.go`
- Create: `internal/pipeline/pipeline_test.go`
- Create: `internal/pipeline/model.go`
- Create: `internal/pipeline/model_test.go`
- Modify: `internal/distill/completer.go`
- Modify: `coverage-policy.txt`

**Interfaces**
- `type Config struct { BatchSize int; MaxWait time.Duration; Mode string }`
- `Run(ctx context.Context, cfg Config, input Input) (Report, error)`
- `ShouldTrigger(pendingCount int, oldest time.Time, now time.Time, cfg Config) bool`
- `Complete(ctx context.Context, prompt string) (string, error)`

**Steps**
- [ ] 写失败测试：3 条触发、2 小时触发、实时模式、Harness 失败转 API、API 失败进入淘汰区、禁止自动重试。
- [ ] 实现批处理：读取 pending、调用模型、校验 30 rune、写正式记忆或淘汰区。
- [ ] 模型输入仅包含候选与必要项目上下文，不发送完整会话。
- [ ] 复用 `internal/distill` 的 CLI/API 调用能力，新增 Fallback 编排，不保留旧 judge 流程。
- [ ] 验证命令：`go test ./internal/pipeline ./internal/distill -v`。

### Task 7：重写 Hook 自动链路

**Files**
- Modify: `cmd/mem/hook.go`
- Create: `cmd/mem/hook_capture.go`
- Create: `cmd/mem/hook_capture_test.go`
- Delete after Task 15: `cmd/mem/observe.go`、`cmd/mem/distill_hook.go`、`cmd/mem/judge_hook.go`、`cmd/mem/close_hook.go`

**Interfaces**
- `Capture(event harness.Event, in hookInput, project string) error`
- `Inject(event harness.Event, project, query string) (string, error)`
- `DetectCloseout(event harness.Event, in hookInput) bool`

**Steps**
- [ ] 写失败测试：SessionStart 注入反思约定、PromptSubmit 按需检索、过程消息只计数、Stop 无信号时捕获最终回复、Hook 永不阻断宿主。
- [ ] 将读路径切换到 `internal/index`，写路径切换到 `internal/rules` + pending。
- [ ] 删除旧 observations、spool、证据 Bundle 和自动 judge 调用。
- [ ] 验证命令：`go test ./cmd/mem -run 'TestHook|TestCapture|TestCloseout' -v`；`make eval-hook-ab`。

### Task 8：`closeout` 双通道

**Files**
- Create: `cmd/mem/closeout.go`
- Create: `cmd/mem/closeout_test.go`
- Modify: `cmd/mem/hook.go`
- Modify: `cmd/mem/mcp.go`

**Interfaces**
- `HandleCloseout(input CloseoutInput) error`
- `DetectReflectMarker(text string) bool`
- MCP action: `closeout`

**Steps**
- [ ] 写失败测试：MCP closeout、`V2MEM_REFLECT` 标记、无标记 Stop 捕获最终回复、重复 closeout 幂等。
- [ ] 实现统一 closeout 入口，写 pending 或直接进入批量管线。
- [ ] 验证命令：`go test ./cmd/mem -run 'TestCloseout|TestReflectMarker' -v`。

### Task 9：指标、面板与总开关

**Files**
- Create: `cmd/mem/panel.go`
- Create: `cmd/mem/panel_test.go`
- Modify: `cmd/mem/main.go`
- Modify: `cmd/mem/mcp.go`

**Interfaces**
- `Status() (Status, error)`
- `RenderPanel(status Status) string`
- `RenderOneLine(status Status) string`
- MCP action: `status`

**Steps**
- [ ] 写失败测试：四项指标、GUI 一行降级、`MEM_NO_AUTOMATION=1` 只关自动写侧、手动检索仍可用。
- [ ] 实现 CLI 面板与 GUI 一行输出。
- [ ] 实现模型失败、索引重建、同步暂停的一行通知。
- [ ] 验证命令：`go test ./cmd/mem -run 'TestPanel|TestStatus|TestAutomationGate' -v`。

---

## Phase 3：单 Skill / 单 MCP 与 mem-chat

### Task 10：唯一 MCP 工具 `mem`

**Files**
- Rewrite: `cmd/mem/mcp.go`
- Rewrite: `cmd/mem/mcp_test.go`

**Interfaces**
- `tools/list` 只返回 `mem`
- `tools/call` 支持 `closeout|search|eviction|rules_propose|rules_apply|replay|memory_apply|status`
- 服务端按 action 严格校验参数

**Steps**
- [ ] 写失败测试：工具清单只有一个 mem、每个 action 的参数校验、错误返回可纠错信息、审计只写聚合指标。
- [ ] 实现统一 dispatch，删除旧 8 工具注册与 review/maintain 工具。
- [ ] 验证命令：`go test ./cmd/mem -run 'TestMCP' -v`。

### Task 11：唯一 Skill `mem`

**Files**
- Create: `skills/mem/SKILL.md`
- Create: `skills/mem/references/usage.md`
- Create: `scripts/test-skill.sh`

**Steps**
- [ ] 写 SKILL.md：name=`mem`，description 覆盖检索、mem-chat、规则、回放、更新触发词。
- [ ] 正文只描述意图到 MCP action 的映射，不复制运行逻辑。
- [ ] 实现安装脚本测试：Skill 文件存在、frontmatter 可解析、触发词覆盖、无第二套命令。
- [ ] 验证命令：`bash scripts/test-skill.sh`。

### Task 12：`mem-chat` 规则治理与回放

**Files**
- Create: `internal/rules/replay.go`
- Create: `internal/rules/replay_test.go`
- Modify: `cmd/mem/mcp.go`

**Interfaces**
- `SelectSamples(records []memory.EvictionRecord) (positive, negative []string, error)`
- `Replay(rules []Rule, samples []Sample) (ReplayReport, error)`
- MCP actions: `rules_propose`、`rules_apply`、`replay`

**Steps**
- [ ] 写失败测试：AI 正/负样本选择、旧/新规则对比、救回/误收/误拒统计、样本 ID 可复现。
- [ ] 实现规则提案预览，未确认前不写文件。
- [ ] 实现回放，只处理选中样本，输出结构化报告。
- [ ] 验证命令：`go test ./internal/rules ./cmd/mem -run 'TestReplay|TestRules' -v`。

### Task 13：正式记忆批量补丁

**Files**
- Modify: `internal/memory/document.go`
- Modify: `cmd/mem/mcp.go`

**Interfaces**
- MCP action: `memory_apply`
- `memory.Patch` 支持 modify、merge、delete

**Steps**
- [ ] 写失败测试：单条修改、LLM 合并只保留最终结果、删除正文进入本地淘汰区、删除墓碑同步、批量补丁原子应用。
- [ ] 实现补丁校验与备份，禁止整文件覆盖。
- [ ] 验证命令：`go test ./internal/memory ./cmd/mem -run 'TestMemoryApply|TestPatch' -v`。

---

## Phase 4：同步、安装与彻底清理

### Task 14：`store/` Git 同步

**Files**
- Rewrite: `cmd/mem/sync.go`
- Rewrite: `cmd/mem/sync_test.go`
- Create: `cmd/mem/sync_conflict.go`
- Create: `cmd/mem/sync_conflict_test.go`

**Interfaces**
- `SyncStore(remote string, enabled bool) (SyncReport, error)`
- `ResolveConflict(ctx context.Context, conflict string) (string, error)`

**Steps**
- [ ] 写失败测试：只同步 memory.md/rules.md、批量写入后触发、用户禁用同步、模型处理冲突、模型不可用暂停同步。
- [ ] 实现 `store/` 仓库初始化与用户私有远端配置；禁用同步时完全不初始化 Git。
- [ ] 实现批量写入后 pull → LLM 冲突处理 → push；失败保留冲突状态。
- [ ] 验证命令：`go test ./cmd/mem -run 'TestSync' -v`。

### Task 15：一条命令安装与四项冒烟

**Files**
- Rewrite: `cmd/mem/init.go`
- Rewrite: `cmd/mem/setup.go`
- Modify: `scripts/install.sh`
- Modify: `scripts/verify-install.sh`
- Create: `scripts/test-install-e2e.sh`
- Modify: `docs/install.md`

**Interfaces**
- `mem init` 自动完成 Skill、MCP、Hooks、模型、可选 Git、迁移、冒烟
- `VerifyInstall() ([]CheckResult, error)`

**Steps**
- [ ] 写失败测试：Skill 可发现、MCP 可调用、Hook 真实触发、模型合成样本提炼成功、Git 可选、失败项给出修复入口。
- [ ] 实现自动探测 Harness CLI，失败时引导 LLM API。
- [ ] 实现安装冒烟，全部使用内置合成样本。
- [ ] 更新 `docs/install.md` 与 `scripts/verify-install.sh` 判据。
- [ ] 验证命令：`bash scripts/test-install.sh`；`bash scripts/test-verify-install.sh`；`bash scripts/test-install-e2e.sh`。

### Task 16：12 个 Harness 适配与能力标注

**Files**
- Modify: `internal/harness/harness.go`
- Modify: `internal/harness/harness_test.go`
- Modify: `cmd/mem/init.go`
- Modify: `docs/install.md`

**Steps**
- [ ] 为 12 个 Harness 标注 `native` / `bridge` / `instruction` 与自动保证等级。
- [ ] 验证每个宿主的 Skill、MCP、Hook 配置路径与启用条件。
- [ ] 无 Hooks 宿主只安装 Skill/MCP，并明确「尽力而为」。
- [ ] 验证命令：`go test ./internal/harness ./cmd/mem -run 'TestHarness|TestInit' -v`。

### Task 17：删除旧架构与文档收口

**Files**
- Delete: `internal/store/*` 业务实现与测试（迁移器除外）
- Delete: `internal/evidence/*`、`internal/proposal/*`、`internal/commit/*`、`internal/audit/*`、`internal/recall/*`
- Delete: 旧 maintenance、review、distill、judge、accept/reject、gc、consolidate、asset、lexicon、ingest 等无消费者命令
- Modify: `cmd/mem/main.go`
- Modify: `README.md`
- Modify: `docs/DESIGN.md`
- Modify: `docs/VALUE.md`
- Modify: `scripts/release-eval.sh`
- Modify: `eval-policy.txt`
- Modify: `test/e2e/e2e_test.go`
- Modify: `test/flow/flow_test.go`
- Modify: `coverage-policy.txt`

**Steps**
- [ ] 用 `go list` 与引用搜索确认删除项无消费者。
- [ ] 删除旧 schema、迁移链、观测/候选/证据/审计代码和测试。
- [ ] 精简 CLI 到：`init`、`setup`、`hook`、`mcp`、`search`、`status`、`sync`、`migrate`、`uninstall`、`help`。
- [ ] 更新 README、DESIGN、VALUE 与文档分工，删除旧专题或标记为历史。
- [ ] 验证命令：`make test`；`make cover-gate`；`make eval-gate`；`make test-e2e`。

---

## 交付顺序与门禁

1. Phase 1 完成后，`memory.md` 与索引可独立工作，旧库可迁移。
2. Phase 2 完成后，Hooks 自动写记忆，模型失败有淘汰区与提示。
3. Phase 3 完成后，用户可通过唯一 Skill/MCP 检索、聊天、改规则、回放和更新记忆。
4. Phase 4 完成后，安装、同步、12 宿主适配与旧代码清理收口。

每个 Phase 合并前必须通过：

```bash
make test
make cover-gate
make eval-gate
make test-e2e
```

## 风险与回退

- 单 Markdown 写入回归：依赖文件锁与原子替换测试；失败时停止写入，不覆盖原文件。
- 30 字符限制导致信息丢失：LLM 拆分，无法拆分进入淘汰区，禁止截断。
- LLM 直接处理 Git 冲突：模型不可用时暂停同步，保留 Git 历史。
- 派生索引不一致：索引可重建，写入后更新，迁移与 E2E 校验搜索结果。
- 无 Hooks 宿主概率化：明确标注尽力而为，不纳入确定性自动验收。

## 待补信息

- 无阻塞性缺失。实施时以各 Harness 当前官方配置与真实冒烟结果为准。
