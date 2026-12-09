> **历史文档**：本文描述 v2mem 0.1 的 SQLite 主库架构，相关代码已在 0.2 删除。
> 当前实现见 [DESIGN.md](./DESIGN.md)、[VALUE.md](./VALUE.md) 与 [README.md](../README.md)。

# 数据动线与统一维护（design-data-lifecycle）

> **定位**：回答「每一份存储从准入到准出的动线是什么、如何自动闭环、保留与超期怎么定义」。
> **来源**：2026-11-24 全量数据审计（21 类表 + 持久化文件逐项矩阵）与 2026-11-25 产品边界裁决。
> **读者**：实现者。本文件是 P0–P4 的实施依据，另一台机器照此开发。
> **相关**：[`VALUE.md`](./VALUE.md)（红线）、[`design-write-governance.md`](./design-write-governance.md)
> （三态链路）、[`design-admission.md`](./design-admission.md)（判定器现状）、
> [`ops-watch.md`](./ops-watch.md)（巡检判据）、[`contracts/storage-layering.md`](../contracts/storage-layering.md)（外置口径）。

---

## 0. 裁决摘要与取代声明

**已由所有者裁定的产品边界（2026-11-25，2026-11-28 增补周期产物）**：

1. **人工门槛取消**：候选由模型基于**可配置提示词**自动处理，产出的记忆由人工**后审核**
   （确认 / 修正 / 撤回），人工根据错误样例迭代提示词。不是事前授权，是事后治理。
2. **休眠 / 关机期间不承诺处理时限**，不为此保留外部调度。
3. **持续故障**由人工修复后 `mem maintain --catch-up` 一键批量追账。
4. **7 天是中间数据的保留上限**：观测、候选、裁决账、读轨迹、证据归档、plans、backup 等
   周期关闭成功后按 7 天回收；记忆内容与周期文件不适用。详见
   [`design-period-artifacts.md`](./design-period-artifacts.md)。
5. **LLM Judge 做语义裁决（accept / reject / unsure）**，但仍必须过提交矩阵；
   调度、幂等、重试、GC、引用保护、提交与回滚由确定性维护系统负责。

**取代声明**：`VALUE.md` §4 例外 (b)(c) 与 `design-admission.md` §2/§3 的影子期门槛由 §6 后审核治理取代；
`design-write-governance.md` §12.2 的「不自动授予」改为「自动授予 + 后审核」；
`internal/commit/policy.go` 的 `ActionHumanAccept` 语义由 §6.3 矩阵改造覆盖。P0 落地第一步按 §10 同步修订原文。

**不变**：`VALUE.md` §4 例外 (a) 按版本隔离（升级为提示词版本归因，见 §6.2）；
全部红线保留（钩子绝不阻断宿主、不做云服务/常驻进程、向量不进检索关键路径、L1 不接收细节、
二级索引只指向不判定、归档字节口径）。

---

## 1. 目标动线（唯一一条证据流）

```text
捕获/补写 → observations + 原始归档 → 连续 Bundle → executor（规则或模型）
  → candidates → 提交矩阵（确定性）× 模型自动裁决（提示词）
  → memories(未审核) / rejected / failed→quarantined
  → 人工后审核：确认 / 修正 / 撤回 → 最终记忆生命周期（检索、GC、同步）
```

**单轨规则**：

1. **Proposal 独占证据消费进度**。旧规则蒸馏改造成 executor 之一；
   `distill_runs` 只作运行账；消费水位只认 `evidence_sources.cursor_seq`。
   schema v5 起 `distill_runs` 不再有 `UNIQUE(session_id, started_at)` 与 `window_key`：
   同 session 同一秒多条运行账是 `maintain` 连续追账的合法形态（见
   [design-db-stamp.md](./design-db-stamp.md)）。
2. **0 条有效提案也必须形成 noop 完成水位**。禁止「过滤后为空就不记进度」的空转。
3. 发窗水位 = 已发放，Bundle 完成状态 = 已处理，两者语义分离但不再存在第二条旧规则消费链。
4. 每源有界重试、退避、最大 attempt；超限进入**可回捞隔离区**。
   单个坏 Bundle、坏 spool 段或序号洞不得永久阻塞健康源。
5. **7 天内必须得到处置**（自动提交 / 自动拒绝 / 转 quarantine），不是必须采纳。
   最老 pending 满 1 天即触发判定；超期 pending 进可回捞待人工/隔离，
   **禁止把改状态伪装成已消费**（`expired` 不得充当消费水位）。

---

## 2. 状态机与终态

### 2.1 候选与记忆

```text
candidates: pending
  ├─ 模型 accept → CommitAccept → memories（未审核，可检索可注入）
  │     └─ 人工：确认 → confirmed ｜ 修正 → corrected（记 actor，保留模型原提案）
  │              ｜ 撤回 → withdrawn（退出主检索，恢复 rejected 或其他明确终态）
  ├─ 模型 reject → rejected（保留证据，可回捞）
  └─ 调用/输出校验失败 → failed（等待重试；不能当成 reject）
        └─ 重试超限 → quarantined（人工确认修复后显式重放）
```

- 未审核记忆**立即成为最终记忆**并进检索——积压不能从 pending 搬进另一个看不见的队列。
- 证据缺失、冲突、输出校验失败**不得为了消灭 pending 强行写入**：矩阵的
  `ActionDefer` / `ActionConflict` 与 failed 路径保留。
- 模型自动拒绝保留证据；判错可原路退回（候选仍在）。

### 2.2 终态保留（周期关闭统一清理）

中间数据（含 rejected / quarantined / failed / withdrawn 候选、完成 Bundle、`commit_decisions`、
`plans/*.jsonl`）默认在周期关闭成功后按 **7 天**回收，不再各自定 30 / 90 天。
`rejected` 的证据引用随候选回收，原文由快照段承载；`quarantined` / `withdrawn` 不再是
「永不 GC」——它们先进入周期样本，样本写成功后才允许删除。

最终记忆及其有效证据按记忆生命周期保留，不适用 7 天。完整 TTL 表、关闭顺序与样本来源见
[`design-period-artifacts.md`](./design-period-artifacts.md)。

---

## 3. `mem maintain`：统一维护入口

短命、幂等、单实例。一条命令承接全部写侧维护；Hook 与巡检只负责唤醒与判级。

**一次唤醒后的内部顺序**（固定，可从中断点恢复）：

1. 获取单实例租约（防多 Hook 并发制造维护风暴）；
2. 恢复 spool `.processing`、过期租约、transcript 中断水位与上次检查点；
3. 补齐 transcript，连续生成 Bundle（含 noop 完成水位）；
4. **最老优先**执行就绪 Bundle（规则或模型只是 executor）；
5. 对候选走**确定性提交矩阵 + 模型自动裁决**（§6），自动提交合格项；
6. 其余项进入明确终态：`rejected` / `failed`（重试）/ `quarantined`；
7. **周期关闭**（`--stage=close`）：写指标/样本 → 写关闭标记 → 无未关闭周期时才清理中间数据
   （顺序与 TTL 见 [`design-period-artifacts.md`](./design-period-artifacts.md)）；
8. 在完整引用保护（§8）下回收观测、归档与终态账本；
9. 保存检查点；队列空则退出，未空但有预算则继续 drain。

**两个模式**：

| 模式 | 语义 |
|:---|:---|
| `mem maintain --catch-up` | 故障恢复：恢复过期租约/中断水位 → 最老优先重试可恢复 failed/backlog → 连续完成到队列清空或遇仍需人工的错误 → 输出处理/提交/拒绝/隔离/剩余数量。必须幂等，不重复提交 |
| 巡检（watch 脚本） | **只读**判级：脚本正文不得出现任何写子命令（S3 已删 `--no-gc`，写侧维护单独授权）；状态迁移与物理删除分属 maintain，巡检只报 |

**边界**：

- 瞬时故障（网络抖动）自动有限重试，不必都麻烦人工；持续故障达上限停止空转，等人工修复。
- `quarantine` 默认不盲目重放；数据库物理损坏先恢复备份，`--catch-up` 不能代替灾备。
- **统一暴露**：最老 pending 年龄、最老未消费 evidence、最老 Bundle/spool、隔离量、
  最后成功维护时间。没有这些指标，「命令存在」会被误认为 SLA 已满足。

### 3.1 统一触达面（问题找人，零认知负荷的核心）

所有「等人工」出口——quarantine、failed 超限、未审核积压、模型不可用、备份/轮转失败、
处理超期——**只经一行触达用户**，不得要求人主动巡检或记得跑命令：

- 形态：SessionStart 注入行 `待人工 N 项（隔离 x ｜ 未审核最老 y 天 ｜ 模型不可用）`，
  仅 N>0 时出现；沿用 `design-write-governance.md` §12.2 点 1 的固定预算让路逻辑，
  与 pending 计数合并展示，不新增第二条注入。
- 指标（上一条）面向机器与告警，注入行面向人；**命令行输出不算触达**。
- 没有这一行，删掉定时巡检后「出问题到被发现」之间无界，自动化只完成了一半。

> **S11 已落地**：SessionStart 单行注入（`待人工 N 项（隔离 x ｜ 未审核最老 y 天 ｜
> 模型不可用 ｜ 维护失败）`，仅 N>0 时出现，与 `[待裁决]` 计数合并为同一条、沿用固定
> 预算让路）+ 唯一总闸 `MEM_NO_AUTOMATION=1`（只拦 proposal spawn / 冷启动 / judge spawn，
> 不拦 spool drain 等数据通路与任何手动命令）。

### 3.2 积压指标口径（S4）

`mem stats` 的文本三行（积压 / 隔离 / 维护）与 `--json` 顶层 `backlog` 对象暴露下列原始值。
**不判级、不设阈值**——判级仍由巡检的 R7/R8/R15 承担；这里只回答「现在积压多少、多久了」。

| 指标 | 口径 | 数据源 | 空值 |
|:---|:---|:---|:---|
| pending | 全部 `status='pending'`，不套 R8 的 reviewable 过滤 | `candidates` | 0 |
| 最老 pending 年龄 | `now - MIN(created_at)`，负值夹 0 | `candidates` | 无 pending → `null` |
| 未消费证据源数 | `last_seq > cursor_seq` 的源数 | `evidence_sources` | 0 |
| 最老未消费证据年龄 | 代际匹配（`s.generation = a.generation`）且 `a.to_seq > s.cursor_seq` 的 `MIN(a.created_at)` | `evidence_archives` ⋈ `evidence_sources` | 无匹配 → `null` |
| open Bundle | `status IN ('pending','leased','fail','partial','backlog')`（复用 `proposalOpenStatuses`，含 partial） | `evidence_bundles` | 0 |
| 最老 open Bundle 年龄 | 同上集合的 `MIN(created_at)` | `evidence_bundles` | 无 open → `null` |
| spool 段 | `<db-dir>/spool/<session>/seg-*.jsonl[.processing]` 的文件数；`.tmp` 不计 | 文件系统 | `0` 段 |
| 最老 spool 段年龄 | 上述文件的 `MIN(mtime)` | 文件系统 | `null` |
| 隔离量 | candidates `('quarantined','failed')` + bundles `'quarantined'` 两个计数 | `candidates` / `evidence_bundles` | 0 |
| 最后成功维护 | `db_meta['maintain:last_ok']`（unix 秒），`cmdGC` / `cmdConsolidate` 成功返回后写 | `db_meta` | 从未维护 → `null` |

两条口径说明：

- **Bundle 隔离由重试超限自动写入（S6a）；候选隔离待 S10**：`fail` / `partial` 累计到最大 attempt 后由
  runner 自动写 `quarantined`，可用 `mem distill --quarantined` 查看、`--requeue` 回捞
  （重置 attempt，不动 cursor 与 Bundle 条目）。候选侧 `quarantined` / `failed` 的写入者仍未
  落地（S10 引入）；先暴露计数是为了让后续切片有稳定读数面，而不是让「没有指标」被误读成
  「没有隔离」。
- **源数与年龄是两个口径，并列不合并**：源数按 `last_seq > cursor_seq`（源还有未发放的序号），
  年龄按归档的 `to_seq > cursor_seq`（确实有未消费的字节）。二者回答的问题不同，合成的单一
  「积压量」会掩盖「源在增长但归档未落」或反之的异常。

---

## 4. Harness 触发拓扑（唯一主触发面）

**原则：Hook 只负责捕获和唤醒；一次唤醒后由 maintain 连续处理到底，不逐阶段等下一次 Hook。**

| 事件 | 职责 |
|:---|:---|
| `SessionStart` | 恢复崩溃租约、处理 spool、检查上次未完成水位；必要时**异步**启动 maintain。保持轻量 |
| `UserPromptSubmit` | 写用户证据、检索注入；若维护未运行且已有积压，可异步唤醒。不阻塞提问 |
| `PostToolUse` | 只捕获证据。不承担维护，不作为正确性依赖 |
| `Stop` | 补写 transcript 与 stop 观测，**主要 maintain/drain 触发点** |
| `SessionEnd` | 最后补写、排空 audit、再次 drain；尾部证据处理完后才清理会话游标 |
| `PreCompact` | 读侧重注入；可选唤醒维护，正确性不依赖它 |

- 无 `SessionEnd` 的 Harness（TraeCode 现状）用 `Stop` 作降级入口，能力矩阵里注明语义较弱。
- **无任何原生钩子的 Harness**（如 freebuff：仅 MCP + knowledge.md/AGENTS.md 规则）：
  Hook 触发面整体缺失，不能按确定性 SLA 承诺。两条兜底：(a) **MCP 机会唤醒**——
  工具调用本身是触点，累计 N 次后顺手唤醒 maintain；(b) L1 文本钩子写明
  「无原生钩子时由 agent 任务收尾代跑 `mem maintain --wake`」。能力矩阵如实标注上限。
- **五小时巡检退出主数据面**：删除，或降级为只读 watchdog；SLA 不再靠它兜底
  （休眠期本就豁免，见 §5）。
- **前置验证项（采用 Harness-only 前必测）**：detach 子进程在宿主退出、机器睡眠、
  强制结束时的存活与恢复行为。结论进 `design-harness.md`。

---

## 5. 保留与超期口径

> **系统活跃且依赖可用时持续自动处理；休眠期（项目无会话、宿主退出、关机）不计入
> 自动处理承诺，唤醒后自动从持久化水位恢复并追赶。**

- 活跃期：证据从准入到准出持续闭环，非最终记忆数据不积压超过 **7 天**（保留上限）。
  最老 pending 满 1 天即拉起 judge，保证候选在被清理前得到 accept / reject / unsure。
- 唤醒追赶：下次 Harness 唤醒时立即发现超期并 catch-up；**可以显示「已超期」**，
  但不承诺在无人运行时消灭超期。休眠第 30 天打开项目，第 7 天的墙钟目标已错过——
  如实展示，不宣称未超期。
- 最终记忆（`memories` 及有效证据）与周期文件豁免 7 天，按各自保留期处理。

完整口径见 [`design-period-artifacts.md`](./design-period-artifacts.md) §4。

---

## 6. 模型自动提交与人工后审核

### 6.1 与旧准入的关系

正式替代 `design-admission.md` 的两条：decision/preference/rule、global/cross_project
**不再事前人工**；「影子期 ≥95%、样本 ≥200 才放行自动」不再作为放行门槛。
新底线四条：**版本可归因、未审核可识别、错误可撤回、人工修正不被批量回滚覆盖**。

### 6.2 提示词治理

- **`mem setup` 自带默认提示词**（版本化）：开箱即自动化，提示词是可选定制项，
  不是自动化的前置条件——「配好提示词才有自动化」等于把自动化建在人肉前置上。
- **提示词文件化、版本化**（Harness 不继承交互 shell 环境）：`~/.v2mem/prompts/` 或
  `model.json` 内嵌字段，`mem setup` 管理。每次裁决记录 `judge_model=provider:model@promptver`
  与内容哈希；改提示词只影响后续裁决，不改写历史归因。
- **模型只输出结构化 accept/reject + 闭集理由码**，由现有提交代码完成校验、幂等写入
  与证据关联——模型不直接写库。
- **提示词迭代阈值触发，不是例行工作台**：撤回率/修正率/误拒率越线才自动生成
  错误摘要包，人坐下一次改完；平时不打扰，按版本比较新旧指标。模型不得自行修改提示词。

### 6.3 提交矩阵改造（`internal/commit/policy.go`）

| 现状 | 改造 |
|:---|:---|
| `manualKinds`（decision/preference/rule）→ `ActionHumanAccept` | 模型可自动 accept（提示词归因），落 `memories` 未审核态 |
| global / cross_project / project 缺失 → `ActionHumanAccept` | 同上；全局类错误面大，**撤回与回滚优先级最高** |
| `ActionDefer`（证据缺失/等级不足/pitfall 缺 error 或 resolution/task 状态非法） | **保留**：不得为消灭 pending 强行写入 |
| `ActionConflict` | **保留**：冲突优先于一切 |
| actor 集合 `auto` / `human` / `human-reviewed-llm` / `judge` | 新增 `model-auto`（模型自动采纳）；后审核动作记 `human` + `review_action` |

- 自动 accept 仍走 `CommitAccept`：revision CAS、幂等键、记忆 id 继承候选、
  `memory_evidence` 绑定全部保留。
- 幂等键纳入提示词版本（或独立 `prompt_hash` 维度），避免换提示词后误判重放。

> **S10b 已落地（提交矩阵改造）**：`commit.Matrix` 增加可注入开关 `AllowModelAuto`
> （默认 false，零值行为与改造前逐字一致）；打开后 manualKinds / global /
> cross_project / project 缺失分支可模型自动 accept，**Conflict / Defer 仍提前返回
> 优先保留**。幂等键纳入 `model_tag` 维度（`IdempotencyKeyWithModel`），换提示词后
> 同候选同 revision 的新裁决不被旧键挡成重放；不带版本的路径键值逐字节不变。
> 生产开关挂 `mem accept --model-auto --model-tag <model@promptver>`（默认关），
> 裁决 actor=`model-auto`、`model_tag` 落 `commit_decisions`，记忆留未审核态供后审核。

### 6.4 人工后审核（例外式保险，不是例行工序）

**默认信任自动入库**——后审核是出错时的保险，不是每条必经的工序。例行审核队列
= 把「没人点按钮」的病换个位置复发。只有三类进复核摘要（阈值触发，见 §6.2）：

1. 低置信（模型 self-score 低 / 理由码含糊）；
2. 高影响抽样：`global` / `cross_project` / `decision` / `preference` / `rule`
   按约 10% 比例抽样（落地按实际撤回率调）；
3. 冲突标记（`ActionConflict` 同源信号）。

| 动作 | 语义 |
|:---|:---|
| 确认 | 标记人工已审核（`reviewed_at` / `reviewed_by`） |
| 修正 | 保存人工修订内容并记 actor，保留模型原提案供比较 |
| 撤回 | 立即退出主检索，恢复 `rejected` 或其他明确终态 |

- **负反馈一步可达**：检索命中后 agent 应能一句话问出「依据哪条记忆」（读侧溯源），
  错了 `mem review withdraw <id>` 一步撤回。撤回率同时是提示词迭代的输入（§6.2）。
- **未审核只作观测不作义务**：注入行显示计数与最老年龄（§3.1），不要求人定期清空。
- **按版本回滚**：`mem review --rollback <model@promptver>` 撤回一批自动记忆；
  **已被人工确认或修正的条目跳过并报告**，不得盲目删除。
- 直写治理口径一并明确：显式 `mem add`、MCP `add`、`ingest`/`import` 仍可直接写最终记忆
  （`source` 已区分）；直写默认视为人工已审核，不进复核摘要。

> **S10a / S10b 已落地（复核数据面 + 动作面）**：`memories.review_state` / `reviewed_at` /
> `reviewed_by` 与候选的 `status_reason` / `judge_reason` / `attempt`、裁决账的 `model_tag` /
> `created_memory` 由 `store.Open` 幂等补列；直写（`mem add` / MCP / `ingest` / 白名单来源）
> 写入即标 `confirmed`，`distill-accept` 与空 `source` 的 legacy 行留未审核。
> 四动作 `mem review confirm|correct|withdraw|restore <memoryID>` 全部 `--json`；动作记
> `commit_decisions`（`review_action`，actor=`human`），correct 的 before/after 进
> `reason_codes_json`。`review rollback --model-tag` 只撤未被人审改的自动采纳记忆，
> dry-run 零写、重跑幂等；`review stats` 按 tag 给 confirm/correct/withdraw 与 restore 数（只读）。
> 复核摘要只含低置信、冲突、高影响确定性抽样，其余 model-auto 默认信任；G9/G12 回滚后仍全绿。

### 6.5 自动 reject、数据外发、跨设备同步

三者**分别授权，不捆绑开启**：Judge 自动 reject（可回捞，风险低）可单独开；
候选正文外发到远端模型已在 `VALUE.md` §4 例外边界内；**候选与裁决账的跨设备同步默认关**
（先定冲突与归并语义再开）。已入库正文的语义提炼（`mem repair content`）与回滚归入后审核治理，见 [`design-content-enhance.md`](./design-content-enhance.md)。

---

## 7. Judge 定位与扩权前置

**定位**：Proposal/候选的语义建议器。`maintain` 与提交矩阵是确定性控制者。
Judge 可以给 verdict 与理由建议，**不承担**调度、幂等、重试、GC、引用保护、提交权限。

现状差距（扩权前必须补齐，来自审计勘误）——**P4 已落地（2026-11-27）**：
CAS / 一输入一输出 / 上下文 / 标定 / 按 model-tag 回滚已补齐；Judge 自动 reject +
矩阵门控 accept 默认启用（见 `acceptance-automation.md` §9）。

1. 按 `judge_model`（含 prompt 版本）分组的标定统计——现有聚合无法按模型版本独立验证；
2. `status`/`revision` CAS，防并发裁决覆盖；
3. 「一输入必一输出」完整性校验与未知 ID 错误处理；
4. 裁决上下文补齐：原始证据、已有记忆、task_state、revision；
5. **独立的 Judge 理由字段**，不覆盖提案 `rationale`；
6. 按 `judge_model` 的 rollback（§6.4 已列，Judge 视角同一能力）；
7. 自动 accept 必须再过提交矩阵，不得把 Judge accept 直接映射为 `CommitAccept`。

**模型不可用是常态（key 过期、额度耗尽、CLI 掉登录），不是例外**：自动降级到
**规则 executor 继续跑**——fact/task 照常自动提交，语义裁决待模型恢复后补判，
failed 不堆积；只有降级超上限才进 §3.1 触达面。人只剩「换 key」一件事。

默认触发是**最老 pending 满 1 天** + 24 小时冷却；20 条只是单批上限，
不再是触发阈值（低量工程按条数永远等不到，而中间数据只留 7 天）。

---

## 8. 引用保护、GC 与终态出口

### 8.1 顺序铁律（P0）

**生产回读证明 → 破坏性 GC 前备份 → 才允许扩大自动物理 GC；引用保护只剩一条红线。**

1. **生产回读证明**（已实现）：每轮 GC 先对全部保留集逐段 `VerifyRef`，任一失败即整轮拒删；
   `GCEvidenceBackup` 带备份 + manifest。
2. **唯一红线 `memory_evidence.archive_hash`**：记忆原文由快照段承载（`memsnap:<memory_id>`
   合成源，见 [`证据生命周期重构 v2`](./superpowers/specs/2026-11-27-evidence-lifecycle-redesign-design.md)）。
   观测、候选、Bundle、未发窗范围都**不再**保护归档：观测按 7 天 + 5 万条上限回收，
   归档失去引用即成孤儿，随周期关闭的下一轮 `GCEvidence` 回收；`plans/` 回滚凭证仍按 §8.2 处理。
3. **破坏性 GC 前备份**：`backup/` 统一保留代数/年龄，删除前确认新备份有效。

### 8.2 各类出口（P3）

| 对象 | 出口 |
|:---|:---|
| 观测 / 归档 | 观测 7 天 + 5 万条上限；归档只由 `memory_evidence.archive_hash` 保护 |
| 完成 Bundle（ok/noop） | 7 天后回收；`quarantined` 有生产入口；坏头有界重试 + 隔离 |
| `commit_decisions` | 7 天回收（归因已前移到记忆 provenance，回滚不依赖它） |
| `read_traces` / items | 随父表 7 天回收；活跃会话的注入去重轨迹受会话游标保护 |
| `spool/*.jsonl` | 坏行/坏段进 `dead-letter`（7 天），`.drain-cursor` 轮转会话 |
| 序号洞 / `seg-*.tmp` | 洞只读出口；半截 `.tmp` 24 小时回收 |
| `evidence/transcripts/*.cursor` | 30 天 + 完全消费后删除；有未读余量/不可读时保留 |
| 审计 / spawn 日志 | 5MiB 轮转；`.1–.3` 归档 7 天后回收 |
| 同步投影 / 开发工件 | 接入 provenance/export 或在各自生命周期内回收；`mem.jsonl` 是投影不是备份 |
| Harness 安装配置 | 配置型，不设 7 天；`.bak` 限代数、安装幂等 |

---

## 9. 改造清单（按数据集，源自逐项审计）

| 组 | 对象 | 现状问题 | 改造 |
|:---|:---|:---|:---|
| 证据链 | `observations` | 双消费者、双水位；`obsRefGuard` 把表钉死 | 单证据流；删 `obsRefGuard`，按 7 天 + 5 万条回收 |
| 证据链 | `evidence_sources`（55 源全部积压） | 无自动持续 drain | Proposal 独占消费进度；按源公平调度 |
| 证据链 | `evidence_archives` | 回读已实现；五类引用保护过宽 | 只钉 `memory_evidence.archive_hash`（§8.1） |
| 证据链 | `evidence_bundles` | ok/noop 无删除；quarantined 无入口；坏头阻塞 | 有界重试、隔离、完成账回收、健康源继续 |
| 证据链 | `evidence_bundle_items` | 出口被 Bundle 阻断 | 随完成 Bundle 保留期回收 |
| 候选链 | `candidates` | 无自动 accept；rejected 长期滞留 | §6 自动裁决；终态 7 天回收（先入样本） |
| 候选链 | `candidate_evidence` | rejected 候选使其永存 | 随候选 7 天回收；不再保护归档 |
| 候选链 | `commit_decisions` | 无 GC、无查询出口 | §8.2 |
| 候选链 | `plans/*.jsonl` | 无保留期 | 与回滚保留期一致 |
| 记忆链 | `memories` / `tags` / `fts_mem` / `mem_sigs` | 派生闭环完好 | 无需独立产线；显式直写口径见 §6.4 |
| 记忆链 | `memory_evidence` | 随记忆闭环 | 归档 GC 必查 `archive_hash` |
| 账本 | `distill_runs` | 旧水位不可靠 | 退出消费游标；完成 Bundle 不永久钉住 |
| 账本 | `migration_marks` | 静态标记 | 有界、随实体生命周期 |
| 账本 | `hook_dedup` / `db_meta` | 前者有自动出口；后者固定配置 | 纳入统一维护 / 不按年龄清 |
| 轨迹 | `read_traces` / `read_trace_items` | 无自动年龄出口 | 自动维护调用 GC |
| 索引 | `fts_obs` | 派生索引完好 | 随观测统一处理 |
| 文件 | `mem.db`/-wal/-shm | 主真源 | 维护前备份；回收受引用保护 |
| 文件 | spool / transcripts / spawn.log / backup / .bak | 各自缺口 | 见 §8.2 |

---

## 10. 实施顺序（P0–P4）与落地同步修改

**P0 — 防数据损失 + 权威同步**（没有这步，后面的自动化都在裸奔）：

1. 生产级归档回读与校验入口（§8.1）；
2. 引用保护收敛到 `memory_evidence.archive_hash`；
3. 破坏性 GC 前备份；拆分 R15 的状态迁移与物理删除（归 maintain）；
4. 巡检 / 维护分离：巡检正文零写子命令（S3 已删 `--no-gc`），写侧维护单独授权；
5. 最老积压指标（§3 统一暴露）；
6. **同步修订权威文档**（见下表），避免代码行为与设计权威矛盾。

**P1 — 消除双轨**：规则 executor 化、noop 推进、最老优先 + 按源公平调度、
有界重试、quarantine/dead-letter、序号洞处置。

> 按源公平调度的实现口径：每个源只看最老头，头在退避/租约中则整源让位，
> 绝不越头新建窗口（否则失败窗被同源新窗越过，连续水位即被打穿）。

**P2 — 真正无人值守**：统一 `mem maintain` 由 Harness 事件持续触发（§4），
五小时巡检退出主数据面；模型自动裁决 + 提交矩阵自动提交（§6）；
后审核 CLI 与未审核计量上线；**命令面收编（§12）随本阶段同批**。
detach 存活性验证在此期间完成。

**P3 — 终态出口**：§8.2 全表落地（rejected/Bundle/commit history/plans/日志/备份/
transcript cursor/同步审计/配置 .bak）；同步范围声明；轮转审计合并查询。

**P4 — Judge 扩权**（不作前置条件）：§7 前置项齐 + 标定与回滚验证后逐级开放。

**落地同步修改**（P0.6）。文档侧三项已在本设计内完成：`VALUE.md` §4 例外改写为后审核治理、
`design-admission.md` 头部取代声明、`design-write-governance.md` §12.2 修订注改为「自动授予 + 后审核」。
代码与判据侧随开发落地：`internal/commit/policy.go` 的矩阵改造（含 actor 与幂等键）、
命令面收编（`batch` / `candidates` / `migrate` 已下线）、动线级 e2e、`ops-watch` 与脚本两处同改、
detach 存活性结论。

---

## 11. 验收判据

1. **回滚不误删**：`--rollback <model@promptver>` 跳过人工确认/修正过的记忆并报告。
2. **追账幂等**：`mem maintain --catch-up` 连跑两次，第二次零重复提交（幂等键生效）。
3. **归档读得回**：生产入口按 `raw_ref` 读回并校验 `archive_hash`；读回失败则 GC 拒绝扩大。
4. **无空转**：0 有效提案的窗口也推进 noop 水位；`distill_runs` 不再被反复重判同一批。
5. **指标可见**：最老 pending 年龄 / 最老未消费 evidence / 最老 Bundle、spool / 隔离量 /
   最后成功维护时间可查。
6. **坏数据不阻塞**：注入一个坏 Bundle / 坏 spool 段 / 序号洞，健康源继续被处理，
   坏件进 quarantine。
7. **护栏不回退**：hooks 只读护栏、`make cover-gate`（TOTAL ≥83%）、
   `make test-watch` 判据表↔脚本同步检查全绿。
8. **保留语义**：模拟休眠 30 天后唤醒，如实显示超期并完成补关，不把改状态伪装成已消费。
9. **人工介入率**：「人工动作次数 / 自动处置次数 < 1%」；连续 30 天无人工干预全链路走完，需人工事件全部可见。

---

## 12. 命令面简化（随 P2 收编）

> 判据：**每个命令都要答「自动化环里谁调它」**——答案是「用户例行去调」的即设计味，
> 收编或退役。现状 34 个 CLI 子命令（2026-11-26 由 37 收编而来）+ 8 个 MCP 工具 → 目标约 20 + 7。
> 用户与 agent 的常规操作只剩「读写 + 出错撤回」，其余要么自动、要么一次性、
> 要么在 §3.1 触达面里找你。

### 12.1 移除

| 命令 | 理由 | 去向 |
|:---|:---|:---|
| `batch`（--plan/--dry-run/--rollback/--reject-judged） | 「AI 出方案、人给授权」的批量清积压，是「没人点按钮」的补丁 | 已下线；归档+回滚内迁 `review rollback` |
| `accept` / `reject`（CLI + MCP） | 单条裁决按钮被模型裁决取代；人工唯一剩余否定动作是事后撤回 | `review withdraw`；误拒例外口 `review requeue <candidateID>`（rejected 回捞重判） |
| `judge` 执行面 | 判跑内联 maintain，不再是「记得去跑」的命令 | 标定统计并入 `review stats`；`--apply` 已撤、永不恢复 |
| `migrate` | 静态标记随旧库迁移完成退役 | — |

> **S12 已落地（旧轨蒸馏单轨）**：`mem distill --session/--pending` 与 `import-transcript
> --into candidates|both` 删除，`distillOne` / `SessionsNeedingDistill` / `ObservationsForDistill`
> 一并退役——自动写侧只剩 proposal 单轨（SessionStart spawn + 一次性冷启动），手动入口
> 只剩 `distill --proposal/--bundle` 与三个运维出口。`judge --stats` 退役，标定统计由
> `mem review stats` 承接（judge 命令本体保留，判跑内联 maintain 属 §12.2 随 P2）。
> CLI `batch` / `migrate` / `candidates` 已下线（`batch --rollback` 由 `review rollback`
> 承接，候选查看并入 `review ls --state pending|all`）；`accept` / `reject` / `judge` /
> `distill` / `gc` / `consolidate` 兼容保留，下一轮随 P4/灰度删除。

### 12.2 收编进 `mem maintain`

`distill` / `gc`（含 R15 的 `gc --candidates` 手动路径）/ `consolidate` / 判跑——
都是维护阶段，降为内部步骤；`maintain --stage=…` 按固定顺序执行——S15 已落地（opt-in）——保留 `--no-gc` 调试口。

### 12.3 合并成一个待处置视图

`candidates` 系列（ls/triage/policy）+ `review` = 一屏四态 `mem review ls`：
pending（模型没跑）+ 复核摘要（例外式）+ quarantined + failed。
MCP：`candidates_ls`/`accept`/`reject`（3）→ `review_ls`/`review_withdraw`（2）
+ `maintain_wake`（§4 无钩子 Harness 兜底）。

> **S12 已落地（MCP 面）**：`candidates_ls` / `accept` / `reject` 已删除；`review_ls`、`review_withdraw`、
> `maintain_wake` 上线，工具面维持 8 件（读写核心 5 + 复核 3）。

### 12.4 开关收敛

`MEM_DISTILL_SPAWN`、`MEM_NO_DISTILL`、`MEM_NO_COLDSTART` 退役——
双轨时代各链路各自的闸。收敛为 maintain 统一预算/冷却（落 `model.json`）
+ **唯一总闸** `MEM_NO_AUTOMATION=1`。开关越多，「自动化在不在跑」越难一句话回答。

> **S12 已落地**：三个散闸及测试/脚本/文档出现点已清干净；`MEM_JUDGE_SPAWN` /
> `MEM_JUDGE_MIN_PENDING` / `MEM_JUDGE_COOLDOWN_H` 保留为配置（`model.json` 授权语义），
> 裸跑行为由 `automation_gate_test` 锁定，残留值一律无视。

### 12.5 保留不动

读写核心 `add`/`search`/`ls`/`touch`/`show`/`forget`/`feedback` · 一次性配置
`init`/`setup`/`uninstall`/`harness`/`hook` · 诊断门禁 `audit`/`stats`/`eval`/
`lexicon`/`asset`/`notes`/`ingest`/`budget` · 灾备同步 `export`/`import`/`import-transcript`/`sync` · `mcp`。

### 12.6 已知代价

模型整体失效期间无单条人工放行口（修模型后 `--catch-up`）；若需逃生口，`accept` 降级为
debug override（actor=human 记账）即可，默认不做。

---

## 13. 动线级端到端评测（TDD 视角）

> 完整方案（指标口径、U1–U8 用户动线矩阵、逐跳内容流转 case、账本对账形态、
> 随 P 阶段交付节奏）见 [`design-eval-flows.md`](./design-eval-flows.md)。
> 一句话：单元覆盖率守包内逻辑，动线 e2e 守**准出率 100%**（豁免关机等客观场景）；
> **先写 case 后写实现**，case 不绿不算完成。
