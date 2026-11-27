# 证据生命周期重构设计

> **状态**：设计已确认，待评审后进入实现计划。
> **日期**：2026-11-27
> **读者**：项目所有者、实现者
> **相关**：`docs/design-data-lifecycle.md`（现行生命周期与 §8.1 顺序铁律）、
> `docs/design-storage-layering.md`（账与正文分离）、`docs/VALUE.md`（红线）

---

## 1. 问题：未发窗保护造成的回收死锁

本机库实测（2026-11-27）：

| 表 | 行数 | 时间跨度 | 当前可删 |
|---|---|---|---|
| `observations` | 5559 | 14.2 天 | 0 |
| `evidence_archives` | 5559 | 14.2 天 | 0 |

原因不是年龄（最老 14.2 天，未到 30 天门槛），而是 **98% 的观测落在 `(cursor_seq, last_seq]` 未发窗范围内**：72 个证据源里只有 1 个 transcript 源被消费过，其余 35 个 transcript 源 `cursor_seq=0`、`last_seq` 累计 5319 条。

现行 `obsRefGuard` / `archiveRefGuard` 把「未消费」列为保护理由，于是：

- 不跑 distill → cursor 不推进 → 观测是「未消费证据」→ 永不删；
- 观测不删 → 归档永远有引用 → 归档永不删；
- `mem maintain --stage=gc` 只回收终态账，不碰这两张表。

结果是磁盘增长只受采集量约束，不受时间或容量约束。按 391 条/天估算，5 万条上限约 114 天后触发，归档届时约 200 MB。

## 2. 目标与非目标

**目标**

1. 观测与归档按固定保留期回收，到期时间与可预期性明确。
2. 最终记忆的证据链**永久可追**：归档被删后仍能读到完整原文。
3. pending 候选在模型可用时当轮清零；模型不可用时显式告知用户，不静默吞掉。
4. 把 §8.1 的顺序铁律从「GC 前置流程」重构为「写入时已完成的验证」。

**非目标**

- 不为 pending 候选单独保留原始证据（靠及时流转而非存储兜底）。
- 不改记忆正文的规则化契约（见 `feat/memory-identity-and-rule` 已合入内容）。
- 不引入常驻进程或自动调度（沿用「唤醒后追赶」语义）。

## 3. 已确认的设计决策

| 编号 | 决策 | 选择 |
|---|---|---|
| D1 | §8.1 顺序铁律是否可重构 | 可重构，它是手段不是目的 |
| D2 | 新设计的不变量 | **记忆证据链永久可追**；观测/归档可按龄回收 |
| D3 | 证据固化形态 | **完整证据副本**（记忆专属 gzip 快照包） |
| D4 | 回收条件 | **超龄即可回收**，不看消费状态 |
| D5 | 模型不可用的兜底 | hooks 向 Harness 对话框反馈错误，让用户及时处理；不伪造裁决 |

## 4. 架构：三层生命周期

| 层 | 对象 | 职责 | 保留 |
|---|---|---|---|
| 采集层 | `observations`、`evidence_archives` | 原样落盘、内容寻址，只负责「采到了」 | 固定 30 天，到期回收；保留 1h 写入保护 |
| 处理层 | `candidates`、Bundle | 提炼与裁决，短生命周期 | 沿用 90 天 / 30 天终态策略 |
| 记忆层 | `memories`、`memory_evidence`、快照包 | 永久事实与证据 | 记忆在，证据在 |

关键变化：`memory_evidence` 不再只靠 `archive_hash` 指向共享归档，而是记自己的快照锚点。共享归档删除不再造成证据悬空。

### 4.1 组件边界

新增 `internal/memevidence` 包，单一职责：快照的写、读、内容寻址与校验。

- 输入：`[]EvidenceRecord`（含 `archive_hash`、`raw_ref`、`event_uid`、`grade`、`occurred_at_ns`）。
- 输出：`{snapshot_hash, snapshot_ref}`，以及可选的原文读取接口 `Read(snapshot_hash, ref)`。
- 依赖：`internal/evidence` 的归档回读能力；不依赖 `store`。
- `store` 只存锚点，不管理文件；CLI/MCP 复用同一 store API。

## 5. 数据流：accept 时的证据固化

```
candidate_evidence (archive_hash / raw_ref)
  → ReadArchiveRecord 回读原文，校验 archive_hash
  → 组装快照行：
    {event_uid, project, grade, occurred_at_ns, raw, source_archive_hash}
  → gzip + 内容寻址命名
    ~/.v2mem/memory-evidence/<sha256>.jsonl.gz
  → memory_evidence 写 snapshot_hash + snapshot_ref（包内行号）
  → 与候选状态更新同一事务提交
```

- `source_archive_hash` 只作来源标注，不参与任何引用判定；归档删除后它只是一个历史坐标。
- 内容寻址天然去重：同一原文被多条记忆引用只落一份文件。
- **顺序铁律的新形态**：每次固化都是一次带校验的生产回读，`写入时回读校验 → 快照落盘 → 按龄回收`。备份保留为破坏性操作兜底，但不再是开 GC 的前置条件。

## 6. 回收规则

| 对象 | 规则 | 相对现状 |
|---|---|---|
| `observations` | `created_at < 30 天` → 删 | 去掉 `obsRefGuard` 的引用/未发窗判定 |
| `evidence_archives` | `created_at < 30 天` → 删账行 + 磁盘文件 | 去掉 `archiveRefGuard`；保留 1h 写入保护 |
| 记忆快照包 | 不按龄回收，随记忆生命周期 | 新增；withdraw 不删，硬删除时按引用清理 |
| `candidates` / Bundle | 沿用现有 90 天 / 30 天终态策略 | 不变 |

接受代价：pending 候选超龄后原始证据会丢，摘要仍在。靠第 7 节的流转机制避免它成为常态。

## 7. pending 流转机制

- `adjudicate` 从 opt-in 变为维护链的**默认必跑阶段**：每次 hook 触发后的维护窗口都尝试清空 pending。
- 模型可用：按现有 `--model-auto` 流程裁决全部 pending，写最终记忆 + 人工事后审核。
- 模型不可用：不伪造裁决、不静默跳过。通过 `SessionStart` 提示行通道向 Harness 对话框注入
  「N 条 pending 未裁决：模型不可用，请处理」，用户处理后下次触发自动补裁。
- 复用现有 `markMaintainFail` / touch-line 通道，不新增注入面，不阻断宿主。
- 跨设备导出/导入时，快照原文随 JSONL 携带：导出阶段临时把原文嵌入
  `memory_evidence.snapshot_raw` 字段（**仅导出格式，不是 DB 列**），import 时按原文
  重建本地快照文件；否则 `mem sync` 会制造「记忆在、证据不在」的设备差异。

## 8. 错误处理

| 场景 | 行为 |
|---|---|
| 归档回读失败 / `archive_hash` 不匹配 | accept 整笔回滚，候选保持 pending，记审计；连续失败进 `quarantined` |
| 快照写盘失败 | 同一事务回滚，不留「记忆有、证据无」的半状态 |
| 部分证据回读失败 | 整条候选拒绝，不做部分固化 |
| DB 提交失败但文件已落 | 内容寻址文件成为孤儿，按引用清理：维护时删除无任何 `memory_evidence.snapshot_hash` 指向的包 |
| 快照迁移未完成 | `db_meta.snapshot_backfill_done` 未置位时，回收入口拒绝执行 |
| 模型不可用 | hook 提示，pending 保留，不伪造终态 |

## 9. 迁移路径

新增 `mem repair snapshot`：回读归档 → 写快照 → 回填 `snapshot_hash` / `snapshot_ref`。

- 形态复用已合入的 `mem repair evidence`：单条 / 批量 / `--all` / `--dry-run` / `--json`。
- 无参数时仍按「少于 100 条直接全量」的阈值。
- 迁移完成后置 `db_meta.snapshot_backfill_done`，此后才允许观测与归档回收。
- 现有 1 条记忆（`f0971547`）作为首批迁移对象。

## 10. 测试要求

1. **单元**：快照组装、内容寻址去重、hash 校验失败、事务回滚、导出原文重建。
2. **关键 e2e**：accept → 删除全部观测与归档 → `mem show` 仍能读到完整证据原文。
3. **GC 边界**：30 天前后各一组，断言记忆快照不受影响。
4. **pending 流转**：模型可用时当轮清零；模型不可用时 hook 出现提示且 pending 不丢。
5. **迁移**：历史记忆无快照 → 迁移后关键 e2e 通过；未迁移时 GC 拒绝执行。
6. **跨设备**：export 携带快照原文 → import 后证据链可读。

## 11. 风险与已知边界

- **磁盘仍会增长**，只是从「无限增长」变为「记忆量 × 证据量」的线性增长，且只在记忆入库时发生。
- 快照包与记忆一一绑定，`forget` 硬删除时需同步清理文件；否则留下无人引用的包。
- `adjudicate` 默认必跑会增加每次维护的模型调用量；模型不可用时靠提示而非重试风暴处理。
- 30 天是产品常量，集中定义，避免 `mem gc` 与文档两处漂移。

## 12. 验收标准

- 归档与观测全删后，任意记忆的证据原文仍可通过 `mem show` 读到。
- 30 天到期后观测/归档归零，记忆快照一条不少。
- pending 在模型可用时当轮清零；不可用时用户在对话框立即看到提示。
- 迁移前后 `mem repair snapshot --dry-run` 从「有 1 条待修」变为「0 条待修」。
- 覆盖率门禁不降标。
