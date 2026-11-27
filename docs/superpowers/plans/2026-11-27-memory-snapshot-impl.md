# 记忆证据快照・实施计划（并行推进）

> **依据**：`docs/superpowers/specs/2026-11-27-evidence-lifecycle-redesign-design.md`（v2）
> **决策**：2026-11-27 项目所有者定稿 —— ① 按原计划做「快照即归档段」，不采用 §11「只钉不复制」；② 证据批量写入默认开启，`MEM_EVIDENCE_BATCH=0` 仅作回滚开关。
> **目标**：观测与归档按 30 天回收，记忆证据链永久可读；实现面只落在现有归档道。

## 1. 不变量（所有分支共同遵守）

1. **快照段是复制**：每条记忆一个 `memsnap:<memory_id>` 合成源、一段归档、一行账。
2. **只改自己的账**：快照事务只允许删/插 `source_id = memsnap:<mid>` 的账行；别的记忆共享的旧段一行都不动，交给 GC 按引用回收。
3. **先落文件、后写账**：文件写失败不改锚点；事务失败留下的新文件是「账本外残段」，由 `scanArchiveDir` 在 1h 保护期后清扫。
4. **回读失败整条跳过**：任一锚点读不回原文，本轮不动这条记忆，计入 `failed`。
5. **幂等**：全部锚点已指向同一快照段且文件 hash 校验通过 → `skipped`，不新增段/源/账行。
6. **合成源不进积压**：`cursor_seq = last_seq = raw_count`，不参与 Bundle、不计「未消费证据」。
7. **唯一红线**：`archiveRefGuard` 只保留 `memory_evidence.archive_hash`；`obsRefGuard` 整体删除。

## 2. 接口契约（两波并行开发的唯一交界面）

### 2.1 `internal/store/snapshot.go`（波 1-D）

```go
const SnapshotSourcePrefix = "memsnap:"

func SnapshotSourceID(memoryID string) string // prefix + memoryID

type MemoryEvidenceAnchor struct {
    EvidenceID   string
    EventUID     string
    ArchiveHash  string
    RawLocator   string
    ArchivePath  string // LEFT JOIN evidence_archives；账行缺失时为空
    Grade        string
    Seq          int
    OccurredAtNS int64
}

type MemorySnapshot struct {
    MemoryID string
    Hash     string // 全部锚点唯一 archive_hash；多段时为空
    Path     string
    Count    int // 账行 raw_count
    Anchors  int // 该记忆 memory_evidence 行数
    Segments int // 不同 archive_hash 数
}

func (s *Store) ListMemoryIDsWithEvidence(limit int) ([]string, error) // limit<=0 不限，按 id 升序
func (s *Store) MemoryEvidenceAnchors(memoryID string) ([]MemoryEvidenceAnchor, error)
func (s *Store) MemorySnapshotState(memoryID string) (MemorySnapshot, bool, error) // 无证据 ok=false

type MemorySnapshotRef struct {
    EvidenceID string
    EventUID   string
    Seq        int // 快照段内 1-based 行号
}

// 单事务：删本记忆旧合成源账行 → upsert 合成源（kind=snapshot, gen=1,
// last_seq=cursor_seq=rawCount）→ 插新账行（from_seq=1,to_seq=rawCount）→
// 逐条 UPDATE memory_evidence(archive_hash,raw_locator,seq)。返回更新行数。
func (s *Store) CommitMemorySnapshot(memoryID, hash, path string, rawCount int,
    byteSize int64, rawHashConcat string, refs []MemorySnapshotRef) (int, error)
```

### 2.2 `internal/evidence/snapshot.go`（波 2-E）

```go
type SnapshotItem struct {
    MemoryID string `json:"memory_id"`
    Status   string `json:"status"` // snapshotted|pending|skipped|failed
    Records  int    `json:"records,omitempty"`
    Error    string `json:"error,omitempty"`
}
type SnapshotReport struct {
    Scanned, Snapshotted, Pending, Skipped, Failed, Records int
    DryRun bool          `json:"dry_run"`
    Items  []SnapshotItem `json:"items,omitempty"`
}

// all=true 时扫描全库记忆；否则只处理 ids（精确 id）。dryRun 只回读、不写盘不写库。
func (e *Engine) SnapshotMemories(ids []string, all, dryRun bool) (*SnapshotReport, error)
```

### 2.3 CLI（波 2-F）

- `mem repair snapshot [id...] [--all] [--dry-run] [--json]`，形态复用 `mem repair evidence`，无参数且 <100 条默认全量。
- `mem maintain --stage=snapshot`；`maintainStageOrder` 插在 `consolidate` 之后、`gc` 之前；`--stage=all` 包含它；默认仍是 `proposal`。

## 3. 快照记录形态（E 实现）

- 逐条 `ReadArchiveRecord(raw_locator)`；`raw_locator` 为空时退回 `ArchivePath#Seq`。
- 同一 `archive_hash` 先用 `RefHealth` 整文件校验一次（map 缓存），再逐条读。
- 按 `event_uid` 去重（保留首条）。
- 复制记录：`EventUID`、`OccurredAtNS`、`SessionID`、`Project`、`Harness`、`EventType`、`ParserVersion`、`ProposalEligible`、`SummaryOverride`、`Raw` 原样保留；`SourceID = memsnap:<mid>`、`Generation = 1`、`Seq = 1..N`。
- `raw_hash_concat` = 各条 `sha256(Raw)` 拼接，与采集侧口径一致。
- 段文件仍走 `writeArchiveRecords`（临时文件 → fsync → rename）。

## 4. 波次与文件归属

| 波 | 分支 | 负责人 | 独占文件 |
|---|---|---|---|
| 1-A | `feat/evidence-gc-guard-scope` | subagent | `internal/store/evidence_gc.go`、`internal/store/observe.go`、`internal/store/retention.go` + 受影响测试 |
| 1-B | `feat/evidence-batch-default-on` | subagent | `cmd/mem/observe.go`、`cmd/mem/observe_batch_test.go`、`internal/evidence/engine.go`（仅注释）、`internal/audit/audit.go`（仅注释）、`docs/design-write-batch.md` |
| 1-C | `docs/evidence-lifecycle-decisions` | subagent | v2 规格、`docs/design-data-lifecycle.md`、`docs/design-storage-layering.md` |
| 1-D | `feat/memory-snapshot-ledger` | subagent | `internal/store/snapshot.go`、`internal/store/snapshot_test.go`、`internal/store/schema.sql`（kind 注释） |
| 2-E | `feat/memory-snapshot-engine` | subagent | `internal/evidence/snapshot.go`、`internal/evidence/snapshot_test.go` |
| 2-F | `feat/snapshot-cli` | subagent | `cmd/mem/repair.go`、`cmd/mem/maintain.go`、`cmd/mem/main.go` + 对应测试 |
| 3-G | `test/memory-snapshot-e2e` | subagent | `cmd/mem/snapshot_e2e_test.go`（新） |
| 4 | main | 主 agent | 合并、`make test`、`make cover-gate`、构建安装、本机迁移与验收 |

## 5. 验收（G + 主 agent）

1. accept → `mem repair snapshot` → 删除全部 `observations` 与非快照归档 → `mem measure --read-ref <memory_evidence.raw_locator> --hash <archive_hash>` 仍读回原始字节。
2. 重复执行 `mem repair snapshot` → `skipped`，不新增段/源/账行。
3. 30 天边界：观测按龄归零；快照段一条不少；每轮 GC 保留集校验通过。
4. `mem forget` → GC 后快照段回收、`memsnap:` 合成源被清。
5. `mem stats` 的「未消费证据」不含合成源；`mem backlog` 不因快照升高。
6. 覆盖率门禁不降标：store ≥88、evidence ≥85、cmd/mem ≥85。

## 6. 回滚

- 批量：`MEM_EVIDENCE_BATCH=0` 仅作回滚（默认开启）。
- 快照：删 `memsnap:` 源与账行前先备份库（`mem gc` 已有备份机制）；快照段本身是普通归档文件，不引入新格式。
