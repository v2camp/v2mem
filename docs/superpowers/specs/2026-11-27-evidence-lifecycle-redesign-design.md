# 证据生命周期重构设计（v2：沿用归档道）

> **状态**：已定稿（2026-11-27），实施中。本版替换 2026-11-27 首版（`79f34cb`），替换原因见 §1。
> **日期**：2026-11-27
> **读者**：项目所有者、实现者
> **相关**：`docs/design-data-lifecycle.md` §8.1、`docs/design-storage-layering.md`、`docs/VALUE.md`

---

## 0. 决策记录

**2026-11-27 项目所有者定稿**：

1. **采用第 4–6 节「快照即归档段」**；第 11 节「只钉不复制」否决。
2. **证据批量写入默认开启**；`MEM_EVIDENCE_BATCH=0` 仅作回滚开关，不再是灰度入口。

否决 §11 的理由：批量默认开启后「段」= 一批（实测均值 25.6 条 / p95 93 条，上限 200 条），
钉住一条会连带整批；且钉住等于记忆证据继续住在采集层目录、由采集层 GC 管生命周期——
记忆证据的生死不应由采集层决定。

## 1. 为什么改掉首版

首版方案（新增 `internal/memevidence` 包、新目录、新锚点列、迁移闸门）建立在两个被代码证伪的前提上：

| 首版前提 | 代码事实 |
|---|---|
| §8.1「生产回读证明」尚未完成，故不能开 GC | 已实现：`internal/evidence/gc.go:70` 起，每轮 GC 先对**全部保留集**逐段 `VerifyRef`，任一失败即整轮拒删；`GCEvidenceBackup` 还带备份 + manifest |
| 归档写入需要新建一套 gzip + 内容寻址 + 行定位 | 已实现：`internal/evidence/archive.go:83-165` 写 `<sha256>.jsonl.gz`（临时文件 → fsync → rename），`archive.go:236` 按 `path#seq` 读回 |
| 记忆证据需要新的 `snapshot_hash` / `snapshot_ref` 锚点 | 不需要：`memory_evidence.archive_hash` + `raw_locator` 就是锚点，指向哪一段即可 |

首版还隐含一个未验证的因果：把「98% 观测受未发窗保护」当成「消费链追不上」。实际是 `maintain:last_ok` 从未有记录——消费链一次都没跑过。在存储层为它建永久副本，是最贵的兜底方式。

## 2. 问题

- 观测被 `obsRefGuard` 的「未发窗 / 被候选引用」钉死，归档又被观测钉死 → 两张表当前可删量均为 0，连 5 万条上限也被同一个 guard 挡死。
- 一旦放开引用保护，`memory_evidence.archive_hash` 指向的共享归档会在 30 天后消失，记忆证据链断裂。

## 3. 目标与非目标

**目标**

1. 观测按固定 30 天回收；非记忆引用的归档在失去观测后转为孤儿，随下一轮 GC 回收。两者都不看消费状态。
2. 记忆证据链永久可追：归档到期后，记忆仍能读到完整原文。
3. 实现面只落在现有机制上：不新增存储层、不新增锚点列、不改 accept 事务。

**非目标**

- 不为 pending 候选单独保留原文（超龄即丢，摘要仍在）。
- 不改记忆正文的规则化契约（已合入 `feat/memory-identity-and-rule`）。
- 不引入常驻进程或调度。

## 4. 核心方案：快照即归档段

**一段只被一条记忆引用的归档段，就是快照。** 不需要第二种文件格式、第二个目录、第二套读路径。

| 首版要做的事 | 本版 |
|---|---|
| 新建 `internal/memevidence` 包（gzip / 内容寻址 / `#seq` 定位 / fsync） | 复用 `evidence.writeArchiveRecords`，只需新增一个导出方法 |
| 新目录 `~/.v2mem/memory-evidence/` | 复用 `~/.v2mem/evidence/archives/` |
| 新列 `snapshot_hash` / `snapshot_ref` | 复用 `archive_hash` / `raw_locator` |
| 新的孤儿文件清扫 | 复用 `scanArchiveDir` 的「账本外残段」清扫 |
| 迁移闸门 `snapshot_backfill_done` | 不需要：未迁移的行指向旧共享段，被 `archiveRefGuard` 第 2 条钉住，天然安全 |

### 4.1 快照段的账务形态

`evidence_archives.source_id` 有外键到 `evidence_sources(id)`，且有 `UNIQUE(source_id, generation, from_seq)`。因此每条记忆的快照配一个合成源：

| 字段 | 值 |
|---|---|
| `evidence_sources.id` | `memsnap:<memory_id>` |
| `kind` | `snapshot` |
| `generation` | `1` |
| `from_seq` / `to_seq` | `1` / `len(records)` |
| `cursor_seq` / `last_seq` | `len(records)` / `len(records)`（标成已消费，不进「未消费证据」口径） |
| `evidence_archives.from_seq` / `to_seq` / `raw_count` | 同上 |

一条记忆 = 一段 = 一行账 = 一个合成源。同一条原文被 N 条记忆引用就存 N 份——用可读性换掉去重逻辑，量级可忽略。

### 4.2 写入顺序

```
memory_evidence (archive_hash, raw_locator)
  → evidence.ReadArchiveRecord(raw_locator) 逐条回读
  → 去重（同 memory 内按 event_uid）
  → writeArchiveRecords 落成新段（fsync + rename，返回 hash/path）
  → 单事务：
       upsert evidence_sources(memsnap:<mid>)
       删旧账行（若该记忆已有快照段）
       插新账行
       UPDATE memory_evidence 指向新 hash + 新 locator
```

- 回读失败 → 本轮不动这条记忆的锚点，旧段仍被钉住，不产生悬空。
- 文件已落、事务失败 → 文件成为「账本外残段」，`scanArchiveDir` 在 1h 写入保护期后清扫。
- 重复执行是幂等的：已是快照段的记忆直接跳过，不重写。

### 4.3 为什么不在 accept 里做

`internal/evidence` 依赖 `internal/store`（`evidence.New(st)`），store 无法反向调用。硬要在 `commitAcceptView` 里固化，只能在 Store 上开一个函数型注入点，或把 gzip 写入复制进 store——两者都比「接受后由维护链快照」更重。

延后不产生风险：从 accept 到首次快照之间，`memory_evidence` 指向共享段，而 `archiveRefGuard` 第 2 条**恰好**把它钉住。这个窗口里唯一的变化是「多占一段的磁盘」，不是「可能丢证据」。

## 5. 回收规则

只有两处净变化，都是**删**：

| 位置 | 现状 | 改为 |
|---|---|---|
| `obsRefGuard`（`internal/store/observe.go:269-282`） | 记忆/候选/Bundle/未发窗四类保护 | 整体删除，`GCObservations` 按 30 天年龄 + 5 万条上限回收 |
| `archiveRefGuard`（`internal/store/evidence_gc.go:46`） | 五类引用保护 | 只保留第 2 条（`memory_evidence.archive_hash`） |

`GCEvidence` 的 cutoff 不变（1 小时写入保护期，不是年龄门槛）：归档段的回收资格仍由「无引用」决定，只是观测行消失后它们自然成为孤儿，时点因此跟随 30 天观测保留期。

**顺带的好处**：改动后「保留集」就等于「记忆证据段」。`GCEvidenceBackup` 的 step 0 每轮都验这些段读得回，§8.1 从「开 GC 前证明一次」变成「每轮持续证明」，比首版把校验前移到 accept 更强。

两处常量的注释必须同时改写：它们现在的措辞是「放宽任何一条都等于让自动 GC 挖断还在用的证据链」，改动后唯一红线只剩 `memory_evidence`，不改注释就是让下一个人读到与代码相反的规则。`retention.go:16` 里引用该口径的注释同理。

## 6. 触发点

| 入口 | 行为 |
|---|---|
| `mem repair snapshot [id...] [--all] [--dry-run] [--json]` | 手动/历史迁移；形态复用 `mem repair evidence`，无参数时 < 100 条直接全量 |
| `mem maintain --stage=snapshot` | 加入维护链；`maintainStageOrder` 固定为 proposal → adjudicate → consolidate → snapshot → gc（`--stage=all` 含它，默认仍是 proposal） |

不做 accept 内联，也不新增 hook 注入面。

## 7. pending 流转（独立议题，可单独落地）

存储改动本身不要求 pending 清零。以下来自已确认的 D5，实施时可拆成独立提交：

- `adjudicate` 设为维护链默认阶段，模型可用时当轮清空 pending。
- 模型不可用时通过现有 `markMaintainFail` / 提示行通道告知用户，不伪造裁决。
- 若评审认为它扩大了本次改动面，先行落地第 4–6 节，本项另开一支。

## 8. 错误处理

| 场景 | 行为 |
|---|---|
| 回读失败 / hash 不匹配 | 该记忆本轮跳过，锚点不动（原段仍被钉住），计入 `failed` |
| 写盘失败 | 同上，不改锚点 |
| 账行或锚点更新失败 | 事务回滚；新文件成残段，按 1h 保护期清扫 |
| 合成源存在但段已丢失 | 视为未快照，重建 |
| 记忆被 forget | 无需专门代码：证据行消失 → 段失去引用 → 按龄回收；`DeleteEmptyEvidenceSources` 清掉合成源 |

## 9. 迁移

现有 1 条记忆（`f0971547`）的 `memory_evidence` 指向共享段 `1436aee1…`。

1. `mem repair snapshot --dry-run` → 报「1 条待快照」。
2. `mem repair snapshot` → 写段、改锚点。
3. 原共享段失去记忆引用，30 天后随观测一起回收。

无闸门、无停机窗口：迁移前后两种状态都是安全的。

## 10. 测试

1. **单元**：N 条记录合成 1 段；合成源命名与 `UNIQUE` 约束；重复执行幂等（不新增段/源）。
2. **关键 e2e**：accept → 快照 → 删除全部 `observations` 与非快照归档 → `mem audit --read-ref` 仍读回完整原文。
3. **GC 边界**：30 天前后各一组；断言快照段一条不少、非记忆引用的段到期清零。
4. **forget**：删记忆后快照段在下一轮 GC 被回收，`evidence_sources` 的合成源被清。
5. **迁移**：dry-run 计数正确；执行后锚点改写、旧段失去引用。

## 11. 已否决的备选：只钉不复制

> **结论（2026-11-27）：不选它。** 理由见 §0；以下实测数据与两面权衡保留作史料。

最小做法是**一行代码都不新增**：删 `obsRefGuard` 整条，`archiveRefGuard` 只留第 2 条。记忆证据直接钉在原采集段上，不复制。

先看段到底是什么（本机 5903 段实测）：

| 指标 | 值 |
|---|---|
| 单段内容 | 中位 1.4 KB / 均值 2.3 KB / 最大 33 KB |
| 每段记录数 | 抽 800 段，**全部为 1 条**（`writeArchive` 一条一文件） |
| `du` 报 25 MB 的原因 | 4 KB 块粒度：1.4 KB 的文件占 4 KB，5903 × 4 KB ≈ 23 MB |

即「段」目前等于「一条事件」，钉住一段没有连带浪费。复制与只钉在今天的成本几乎相同：复制多写一个 4 KB 文件，同时原段可被回收，净占用≈0。

否决它的两条依据：

1. **批量化已经落地并默认开启**。`Engine.CaptureBatch` 在 `cmd/mem/observe.go:501` 已接线，默认走批量（显式 `MEM_EVIDENCE_BATCH=0` 回滚到逐条）；批边界是**一次 Stop 的 transcript 增量**（均值 25.6 条 / p95 93 条），上限 200 条或 1 MiB（`observe.go:48`）。批量路径下，段就从「1 条」变成「一批」，钉住一条要连带整批。
2. **层的独立性**。钉住意味着记忆证据继续存放在采集层目录、由采集层 GC 管生命周期；未来做轮转、压缩或备份搬迁都会波及它。

这两条在 2026-11-27 均已成立（批量默认开启；快照段独立于采集层），因此采用第 4–6 节，本节仅存档。

## 12. 风险与已知边界

- **每记忆一段，不跨记忆去重**：同一条原文被 N 条记忆引用存 N 份（当前 1 条记忆 1 份，约 4 KB）。
- **`mem stats` 口径**：合成源会计入 `evidence_sources`，统计需按 `memsnap:` 前缀排除，否则「未消费证据」虚高。
- **D4 的直接后果**：30 天后未消费的 transcript（当前 5319 条）永久消失。这是「超龄即可回收」的代价，不是缺陷。建议实施前先跑一次 `mem maintain --stage=proposal` 观察 cursor 是否推进，确认稳态。
- 30 天是产品常量，集中定义，避免 `mem gc` 与文档两处漂移。

## 13. 验收

- 删除全部 `observations` 与非快照归档后，任意记忆的原文仍可通过 `mem audit --read-ref` 读到。
- 30 天到期后观测与非记忆归档归零，快照段一条不少；每轮 GC 的保留集校验通过。
- `mem repair snapshot --dry-run` 从「1 条待快照」变为「0 条」。
- 覆盖率门禁不降标。
