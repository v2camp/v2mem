# 周期产物与 7 天中间数据保留 Spec

## Why

当前系统已经能由模型自动裁决候选，但"最终产物"没有边界：记忆、候选、证据、裁决账、审计和日志混在一个库里，保留期分散在 30 / 90 / 720 天，且没有周期文件。结果是：

- 人工无法按周看到"记录数 / 通过数 / 错误样本"；
- 与模型不同意见、模型拿不定主意的样本没有稳定落点，RSI / 提示词迭代没有输入；
- 大量中间数据长期滞留，无法回答"哪些数据该留、哪些该清"；
- judge 的 20 条积压门槛与 7 天保留直接冲突：低量用户会出现"候选还没准入就被清掉"。

本 Spec 把产品产物收敛为 3 类，并引入"周期关闭"作为唯一的抽取与清理入口。

## What Changes

- 定义**周期**：默认 ISO 周（本地时区），周期标识形如 `2026-W48`。
- 新增 `mem maintain --stage=close`：幂等的周期关闭阶段，负责写周期文件、标记周期关闭、再清理中间数据。
- 产物固定为 3 类：
  1. **记忆内容**：`memories` 全表（含 withdrawn / superseded 历史）+ 最小归因（`model_tag` / `prompt_hash` / `actor`），不适用 7 天规则。
  2. **周期指标**：`~/.v2mem/periods/<period>.metrics.md`，一周一个文件，数据从 DB 聚合，不从 `audit.jsonl` 单独推算。
  3. **周期样本**：`~/.v2mem/periods/<period>.samples.md`，明文，一周一个文件；来源限定为 `unsure`、模型与人工不同意见、`conflict/defer`。
- **BREAKING** 保留期统一：除第 1/2/3 类外的中间数据默认最多保留 **7 天**；包括 observations、candidates、commit_decisions、read_traces、distill_runs、证据归档/Bundle、plans、backup、spool/dead-letter、enhance 归档、spawn.log、audit 轮转。
- **BREAKING** 准入触发从"全局 pending ≥20"改为"按最老 pending 年龄 / 本轮新候选"触发，保证候选在 7 天内被判定。
- 修复第 3 类样本来源：judge 产物进入复核摘要；`unsure` 候选在 `review ls` 可见且可 requeue/重判；被 judge reject 的候选可单条回捞。
- 归因前移：自动采纳时把 `model_tag`、`prompt_hash`、`actor` 写进 `memories.provenance`；`review rollback --model-tag` 改为按记忆归因回滚，降低对 7 天 `commit_decisions` 的依赖。
- 安全清理：
  - `read_traces.raw_query` 写入前打码（或只存脱敏摘要）；
  - `review correct --content` / `review withdraw --reason` 写入前打码；
  - 周期指标/样本写入器统一再打码一次，文件权限 0600。
- 可观测性同步：R8 / R15 / R17 的 15 天、14 天、6/16 条阈值改为 7 天窗口与年龄口径；`docs/ops-watch.md` 与 `scripts/watch-v2mem.sh` 两处同改。
- `mem setup` 的自动化告知改为真实行为：自动 judge 会 accept/reject 并写入未审核记忆，不再宣称"默认影子"。

## Impact

- Affected specs：
  - 数据动线：准入 → 自动裁决 → 后审核 → 准出 → 周期关闭；
  - 运行观测：R8 / R15 / R17 与周期指标文件；
  - 人工后审核：unsure / 不同意见样本与回捞路径；
  - 隐私与清理：read_traces、review 动作、周期文件。
- Affected code：
  - `cmd/mem/maintain.go`（新增 `close` 阶段与触发）
  - `cmd/mem/judge_hook.go`（年龄触发、7 天兼容）
  - `cmd/mem/retention.go`、`cmd/mem/main.go`（7 天保留与 dry-run）
  - `cmd/mem/review.go`（unsure 可见/requeue、rejected 回捞、打码）
  - `cmd/mem/setup.go`（真实告知）
  - `internal/store/candidates.go`、`retention.go`、`review.go`、`store.go`、`audit_gc.go`、`readtrace.go`（保留、归因、可见性、打码）
  - `docs/ops-watch.md`、`scripts/watch-v2mem.sh`、`scripts/test-watch*.sh`
  - `README.md`、`docs/design-data-lifecycle.md`、`docs/design-admission.md`、`AGENTS.md`
- 不新增 Go 包；若实现时新增包，必须同步登记 `coverage-policy.txt`（AGENTS.md 硬约束）。
- 不改动：active `memories` 的 TTL / 衰减逻辑；`memories` 行本身不按 7 天删除；不建设 RSI 引擎；不删除 `accept/reject/judge` 兼容命令（后续单独处理）。

## ADDED Requirements

### Requirement: 周期关闭
系统 SHALL 提供幂等的周期关闭能力 `mem maintain --stage=close`，在同一周期内可重复执行并得到相同结果。

#### Scenario: 正常关闭
- **WHEN** 用户或定时任务执行 `mem maintain --stage=close`
- **THEN** 系统计算当前周期指标、抽取样本、原子写入两个周期文件，并在全部成功后写入 `period_closed` 标记

#### Scenario: dry-run
- **WHEN** 执行 `mem maintain --stage=close --dry-run`
- **THEN** 只输出将写入的指标/样本计数与将删除的数据量，不写文件、不删数据、不写 `period_closed`

#### Scenario: 关闭失败
- **WHEN** 指标计算、样本抽取或文件写入任一失败
- **THEN** 本轮不删除任何中间数据，不写 `period_closed`，错误可见

### Requirement: 周期指标
系统 SHALL 生成 `~/.v2mem/periods/<period>.metrics.md`，数据来自 DB，按周期过滤。

#### Scenario: 指标口径
- **WHEN** 生成周期指标
- **THEN** 至少包含：观测数、提案数、候选数、judge accept/reject/unsure、自动采纳数、人工 confirm/correct/withdraw、rejected/failed/quarantined、active 记忆数、空检索率、读侧 p50/p95、pending 积压与最老年龄、flow 检查通过数、处置清单（删除了哪些中间数据各多少）

#### Scenario: active 记忆口径
- **WHEN** 统计记忆数
- **THEN** active = `superseded_by IS NULL AND review_state != 'withdrawn' AND (expires_at IS NULL OR expires_at > now)`，并同时单列 withdrawn/superseded/expired 数量

### Requirement: 周期样本
系统 SHALL 生成 `~/.v2mem/periods/<period>.samples.md`，明文、一周一个文件、权限 0600。

#### Scenario: 样本来源
- **WHEN** 抽取样本
- **THEN** 至少包含：
  - `candidates.judge_verdict='unsure'`
  - 自动 accept 后人工 withdraw / correct
  - 自动 reject 后人工 restore（先补单条回捞路径）
  - matrix `ActionConflict` / `ActionDefer`
  - 模型低置信理由码

#### Scenario: 样本格式
- **WHEN** 写入样本
- **THEN** 每个样本一个自包含区块：时间、工程、类型、候选/记忆 id、模型 verdict/理由码/model_tag、人工动作/理由、正文、证据摘要；按时间排序、按 id 去重、超出上限写溢出计数

#### Scenario: 安全
- **WHEN** 样本包含疑似密钥
- **THEN** 写入前统一打码，文件中不得出现明文密钥

### Requirement: 7 天中间数据保留
系统 SHALL 在周期关闭成功后，删除超过 7 天的非产物数据。

#### Scenario: 删除范围
- **WHEN** 周期关闭成功
- **THEN** 删除超过 7 天的 observations、candidates（含 quarantined/withdrawn）、commit_decisions、read_traces / read_trace_items、distill_runs、证据归档与 Bundle、plans、spool/dead-letter、enhance 归档、spawn.log 轮转、audit 轮转；backup 只保留最近 1 代且不超过 7 天

#### Scenario: 抽后删除
- **WHEN** 某条数据属于样本来源但尚未被成功写入周期文件
- **THEN** 即使超过 7 天也不删除，直到样本写入成功

#### Scenario: 休眠唤醒
- **WHEN** 机器休眠超过 7 天后唤醒
- **THEN** 先关闭最老周期并写文件，再删除；如实记录超期，不伪装成按时处理

### Requirement: 7 天内完成准入
系统 SHALL 保证候选在保留期内被判定。

#### Scenario: 低量工程
- **WHEN** 某工程每天产生少量候选、累计不足 20 条
- **THEN** 最老 pending 达到触发年龄（默认 1 天）时拉起判定，而不是等累计 20 条

#### Scenario: judge 不可用
- **WHEN** 模型不可用
- **THEN** 候选不被静默删除；周期样本记录 `failed` / `unsure`，并在周期指标中体现

### Requirement: 归因前移
系统 SHALL 在自动采纳时把 `model_tag`、`prompt_hash`、`actor` 写入 `memories.provenance`。

#### Scenario: 7 天后回滚
- **WHEN** 超过 7 天、`commit_decisions` 已被清理
- **THEN** `mem review rollback --model-tag` 仍能按记忆 provenance 找到并撤回该版本自动采纳的记忆；人工已确认/修正的跳过

### Requirement: 安全清理
系统 SHALL 在写入持久化载体前对用户提供的文本打码。

#### Scenario: read_traces
- **WHEN** 钩子写入 read_traces
- **THEN** `raw_query` / `focus_query` 为打码后的值，或只存脱敏摘要

#### Scenario: review 动作
- **WHEN** 执行 `review correct --content` 或 `review withdraw --reason`
- **THEN** 正文与理由写入前打码，裁决账与记忆正文均不含明文密钥

### Requirement: 观测同步
系统 SHALL 让巡检判据与 7 天保留一致。

#### Scenario: 阈值
- **WHEN** 7 天保留生效
- **THEN** R15 改为 pending 年龄 >3 天 / >6 天；R17 改为未消费证据 >3 天 / >7 天；R8 以最老 pending 年龄为主，不再用 6/16 条作为唯一阈值；`docs/ops-watch.md` 与脚本两处同步

## MODIFIED Requirements

### Requirement: 复核队列
`mem review ls` 的 pending 段 SHALL 包含 `judge_verdict='unsure'` 的候选；摘要段 SHALL 包含 `actor IN ('judge','model-auto')` 的自动采纳记忆；quarantined/rejected 的候选 SHALL 有明确回捞/单条处置路径。

### Requirement: GC 默认值
`mem gc` 与 `mem maintain --stage=gc` 的默认中间数据保留期 SHALL 为 7 天；`mem gc` 的手动 flag 仍可覆盖，但周期关闭使用固定 7 天。

### Requirement: setup 告知
`mem setup` 的成功告知 SHALL 说明自动 judge 会 accept/reject 并写入未审核记忆，给出回滚命令，不再指向已退役的 `mem judge --stats`。

## REMOVED Requirements

### Requirement: quarantined/withdrawn 永不 GC
**Reason**: 与"其余中间数据最多 7 天"冲突；它们不是 3 类产物。
**Migration**: 周期关闭先写入样本/指标，再删除；`memories` 中的 withdrawn 历史仍保留。

### Requirement: 15 天活动数据 SLA
**Reason**: 由 7 天中间数据保留与周期关闭取代。
**Migration**: 文档与巡检判据改为 7 天窗口；休眠期仍豁免。
