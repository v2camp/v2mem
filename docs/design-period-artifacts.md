> **历史文档**：本文描述 v2mem 0.1 的 SQLite 主库架构，相关代码已在 0.2 删除。
> 当前实现见 [DESIGN.md](./DESIGN.md)、[VALUE.md](./VALUE.md) 与 [README.md](../README.md)。

# 周期产物与 7 天中间数据（design-period-artifacts）

> **定位**：回答「最终留下什么、周期文件长什么样、其余数据什么时候删」。
> **权威**：[周期产物与 7 天中间数据保留 Spec](../.trae/specs/build-period-artifact-pipeline/spec.md)；
> 本文件是实现口径说明，与代码冲突时以代码为准并回改本文件。
> **相关**：[`design-data-lifecycle.md`](./design-data-lifecycle.md)（准入 → 准出主链）、
> [`design-admission.md`](./design-admission.md)（判定器与复核）、[`ops-watch.md`](./ops-watch.md)（巡检判据）。

---

## 1. 三类最终产物

产品只承诺留下三类东西，其余都是「最多 7 天」的中间数据。

| 产物 | 载体 | 保留 | 说明 |
|:---|:---|:---|:---|
| **记忆内容** | `mem.db` 的 `memories`（含 withdrawn / superseded 历史） | 按记忆生命周期，**不适用 7 天规则** | 最小归因随行保存：`provenance.model_tag` / `prompt_hash` / `actor` |
| **周期指标** | `<db 目录>/periods/<period>.metrics.md` | 最近 8 个周期 | 一周一个文件，数据从 DB 聚合 |
| **周期样本** | `<db 目录>/periods/<period>.samples.md` | 最近 4 个周期 | 明文，一周一个文件；给提示词迭代 / RSI 用 |

除这三类外的数据——观测、候选、裁决账、读轨迹、蒸馏运行、证据归档/Bundle、plans、
backup、spool/dead-letter、enhance 归档、`spawn.log` / audit 轮转——都属于中间数据，
周期关闭成功后按 **7 天**回收。

周期文件落在库同根目录（`--db` 指向临时库时也落临时目录），不是 `~/.v2mem` 的硬编码。
目录权限 `0700`，文件权限 `0600`。

---

## 2. 周期定义

- 默认 **ISO 周（本地时区）**，标识形如 `2026-W48`；跨年周带 ISO week-year
  （2027-01-01 可能属于 `2026-W53`）。解析只接受 `YYYY-Www` 严格格式。
- 周期区间是本地时间周一 00:00 起的 `[start, end)` 左闭右开区间。
- 核心实现：[`cmd/mem/period.go`](../cmd/mem/period.go)（`periodID` / `periodRange` / 保留常量与路径）。
- 周期标识必须可逆：`parsePeriodID` 拒绝 `2021-W53` 这类不存在的周，避免产生假区间。

---

## 3. 周期关闭：先写后删

唯一入口是幂等的 `mem maintain --stage=close`。固定顺序如下，任一步失败就停：

1. **计算**：`buildPeriodArtifacts` 从 DB 聚合当前周期指标、抽取样本，只渲染不落盘；
2. **写文件**：先 `.metrics.md`、再 `.samples.md`，同目录临时文件 → `fsync` → `rename` 原子落盘；
3. **写关闭标记**：只有两个文件都写成功后，才写 `db_meta['period_closed:<period>']`；
4. **休眠补关**：对更早、未关闭、且确有中间数据的周期，最老优先补写（见 §6）；
5. **闸门**：只要还有未关闭周期（`unclosed > 0`），本轮**不删任何中间数据**，
   同批 `gc` 阶段也会被跳过；
6. **备份**：`backupBeforeMutating` 确认备份有效，失败则一个字节都不删；
7. **清理**：`disposeTransient` 按固定顺序删除超过 7 天的中间数据（见 §4）。

失败语义：

- 指标计算、样本抽取、任一文件写入失败 → 不写 `period_closed`、不备份、不删数据，错误可见；
- 文件与标记已成功、清理中途失败 → 关闭仍算成立，报告里记 `dispose_error`，
  已删部分保留计数，下一轮继续；
- `--dry-run` 只输出「将写哪些文件、多少样本、将删多少」：不建目录、不写文件、
  不写标记、不备份、不删数据。

关闭报告字段（`maintain --json` 的 close 阶段）：`period`、`metrics_written`、
`samples_written`、`disposed`、`backfilled`、`unclosed`、`dispose_error`。
指标文件本身包含「## 处置清单」，列出 observations / 证据归档段 / 候选（标过期与各态删除）/
隔离撤回候选 / Bundle / 裁决账 / 审计账 / 文件侧的累计处置计数；清理中断时在清单里写
`清理中断：<原因>`。close 只在当轮确有新的可处置数据时，才把累计计数原子更新到该指标文件。

实现：[`cmd/mem/maintain.go`](../cmd/mem/maintain.go) 的
`maintainCloseStage` / `unclosedPeriodsBefore` / `disposeTransient`。

---

## 4. 7 天 TTL 表

周期关闭成功且没有未关闭周期时，才执行下列删除。库侧顺序：
观测 → 证据归档 → 候选 → 隔离/撤回候选 → 完成 Bundle → 裁决账 → 审计账 → 文件侧。

| 数据 | 默认保留 | 出口 / 备注 |
|:---|:---|:---|
| `observations` | 7 天（另有 5 万条上限） | `GCObservations` |
| 证据归档 / `evidence_bundles` / items | 最多 7 天 | 失去 `memory_evidence.archive_hash` 引用后回收（有写入保护期）；删除前备份并校验读回 |
| `candidates`（pending） | 7 天后转 `expired` | `GCCandidates`，过期是状态迁移，不计入「删除」 |
| `candidates`（accepted / rejected / expired / failed） | 7 天 | 已裁决行按 `decided_at` 回收 |
| `candidates`（quarantined / withdrawn） | 7 天 | `GCTransientCandidates`；**样本写成功后才允许删** |
| `commit_decisions` | 7 天 | `GCCommitDecisions`；归因已前移到记忆 `provenance`，回滚不再依赖它 |
| `read_traces` / `read_trace_items` | 7 天 | `GCAudit` |
| `distill_runs` | 7 天 | `GCAudit`；每会话保留的蒸馏游标按活跃会话保护 |
| `plans/*.jsonl`（回滚凭证） | 7 天 | 文件侧 sweep |
| `backup/` 库快照 | 最近 1 代且不超过 7 天 | 双条件轮转 |
| `spool/dead-letter`、`spool/seg-*.tmp` | 7 天 / 24 小时 | 半截 `.tmp` 单独按 24h 回收 |
| `enhance/*.jsonl` | 7 天 | 正文改写归档 |
| `spawn.log.*`、`audit.jsonl.*` 轮转档 | 7 天 | 当前日志按体量轮转，不受 7 天影响 |
| 旧周期文件 | 超出保留周期数且超 7 天 | 见 §6.1 |

**不适用 7 天**：`memories` 行、周期指标/样本文件、当前 `spool` 段、
`evidence/transcripts/*.cursor`（30 天 + 已完全消费才删）、宿主配置与 `.bak`。

**抽后删除**：某条数据属于样本来源但样本尚未成功写入周期文件时，即使超过 7 天也不删。
样本抽取失败或关闭失败，本轮删除整体不发生。

**judge 不可用**：候选不被静默删除；周期指标记录 pending 积压与最老年龄，
状态为 `failed` / `unsure` 的候选进入样本，等模型恢复后重判。

---

## 5. 周期文件格式

### 5.1 指标 `<period>.metrics.md`

固定小节，人可读；同一周期、同一快照重复写出的字节一致（不写生成时刻）：

- 周期起止（本地时区，左闭右开）；
- **数据动线**：观测、Bundle、候选、judge accept/reject/unsure、自动采纳、
  人工 confirm/correct/withdraw、终态 rejected/failed/quarantined；
- **记忆**：active（`superseded_by IS NULL` 且非 withdrawn、未过期）、withdrawn、
  superseded、expired、pending 积压与最老年龄；
- **读侧**：检索次数、空命中率、p50 / p95；
- **flow 检查**：`mem eval flow` 的通过数；读不出来时记「不可用」，不阻断关闭；
- **处置清单**：清理完成后列出各中间数据的实际删除计数；清理中断时写中断原因。

### 5.2 样本 `<period>.samples.md`

- 头部：样本数、单周期上限（200）、溢出条数、类型分布；
- 空周期也落盘，并明确写「本周期无样本」——「文件不存在」不等于「没有样本」；
- 每条样本自包含：时间、工程、类型、候选 id、记忆 id、模型 verdict / 理由码 /
  model_tag、人工动作 / 理由、证据摘要、正文（缩进代码块）；
- 类型（按优先级）：`quarantined` / `failed` / `withdrawn` / `judge_unsure` /
  `disagreement` / `restore` / `conflict` / `defer` / `low_confidence`；
- 按时间排序、按候选 / 记忆 id 去重（`dedupKey`；两者都空才退回「类型 + 时间」）；
  同一实体被多源命中时保留更具体的类型优先级；超过上限只计数，不再落正文。

实现：[`cmd/mem/period_metrics.go`](../cmd/mem/period_metrics.go)、
[`cmd/mem/period_samples.go`](../cmd/mem/period_samples.go)、
[`cmd/mem/period_write.go`](../cmd/mem/period_write.go)。

---

## 6. 周期文件保留与休眠补关

### 6.1 保留期

- 指标保留最近 **8** 个周期（`MetricsRetention`），样本保留最近 **4** 个周期
  （`SamplesRetention`）；
- **当前周期与上一周期无条件保留**，避免边界上把刚写出的文件按计数规则删掉；
- 旧周期文件还必须 **mtime 超过 7 天** 才回收，避免刚补写的旧周期文件被顺手删掉；
- 回收只计数、不边遍历边删；`--dry-run` 零写。

### 6.2 休眠补关

- 机器休眠或长期无会话后，`close` 会先补写更早的未关闭周期：**最老优先**，
  一轮最多补 **12** 个周期，最多向前扫描 **520** 个周期（约 10 年），
  防止坏时间戳把「找未关闭周期」变成无界循环；
- 只有「有中间数据」的周期才补写，空周期不为凑文件而写盘；
- 补写期间任一周期失败即停，本轮不删；剩余未关闭周期让 `gc` 阶段跳过；
- 超期如实记录（`backfilled` / `unclosed`），不伪装成按时处理。

---

## 7. 安全清理

1. **删除前备份**：沿用 `mem gc` 的同一道门（`backupBeforeMutating`）；备份失败零删除。
   `--dry-run` 不备份、不删除。
2. **先写后删**：周期文件与 `period_closed` 都成功后才清理；样本未落盘的数据不删。
3. **引用保护**：证据归档只由 `memory_evidence.archive_hash` 保护，读回校验失败即整轮拒删。
4. **打码**：样本在写出前统一过 `internal/scrub`（工程、正文、模型 verdict/理由/tag、
   人工动作/理由、证据摘要）；文件中不得出现明文密钥。
5. **权限**：`periods/` 目录 `0700`，文件 `0600`；原子写失败不留半截文件。
6. **钩子不阻断**：关闭在 `Stop` / `SessionEnd` 末尾 detach 拉起，失败只写 stderr，
   不阻断宿主；读路径（`SessionStart` / `PromptSubmit`）永不执行关闭。

---

## 8. 触发与按需补跑

- **写侧触发**：`Stop` / `SessionEnd` 末尾按 **24h 冷却** detach 拉起
  `mem maintain --stage=close`；冷却状态在 `~/.v2mem/close-state.json`（不写库）。
  实现：[`cmd/mem/close_hook.go`](../cmd/mem/close_hook.go)。
- **按需补跑**：无会话时由人工补跑 `mem maintain --stage=close`（写作业），不配置定时任务。
  它不能与只读巡检 `scripts/watch-v2mem.sh` 混跑：巡检正文必须零写子命令。
- **总闸**：`MEM_NO_AUTOMATION=1` 同时关闭 proposal / judge / close 的自动拉起；
  手动执行命令不受影响。
- **幂等**：同一周期重复关闭不会重写已关闭的周期文件；只有出现新的可处置数据时才原子更新
  指标文件里的累计处置清单，无新数据时文件字节不变。已关闭周期不会重复补写。

---

## 9. 验收与实现索引

| 主题 | 实现 | 测试 |
|:---|:---|:---|
| 周期标识 / 区间 / 常量 | `cmd/mem/period.go` | `period_test.go` |
| 指标聚合 | `cmd/mem/period_metrics.go` | `period_metrics_test.go` |
| 样本抽取 / 去重 / 打码 | `cmd/mem/period_samples.go` | `period_samples_test.go` |
| 明文原子写 | `cmd/mem/period_write.go` | `period_write_test.go` |
| 关闭阶段 / 补关 / 清理 | `cmd/mem/maintain.go` | `maintain_test.go`、`close_retention_test.go` |
| 关闭触发 | `cmd/mem/close_hook.go` | `close_hook_test.go` |
| 文件侧保留 | `cmd/mem/retention.go` | `retention_test.go` |

端到端检查（临时 HOME）：造一周期数据 → `mem maintain --stage=close` →
断言两个周期文件存在、7 天内数据保留、8 天前中间数据删除、`memories` 行数不变。
`make test` / `make cover-gate` / `make test-watch` 为提交门禁。
