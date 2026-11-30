package evidence

import (
	"errors"
	"fmt"
	"strings"

	"github.com/v2camp/v2mem/internal/store"
)

// 记忆证据快照（docs/superpowers/plans/2026-11-27-memory-snapshot-impl.md §2.2/§3）。
//
// 观测与采集段按 30 天回收，记忆的证据链必须独立于采集层存活：这里把一条记忆
// 的全部锚点回读成原始字节，复制成它独占的一段归档（source_id = memsnap:<mid>），
// 再把锚点整体改写到这段上。快照段是普通归档段，格式与采集侧一致，不引入新的
// 读路径。
//
// 关键约束：
//   - 先落文件、后写账：写盘失败不动锚点；事务失败留下的新文件是「账本外残段」，
//     由 scanArchiveDir 在写入保护期后清扫。
//   - 回读失败整条跳过：任一锚点读不回原文，本轮不改这条记忆，计 failed，
//     旧锚点仍被 archiveRefGuard 钉住，不产生悬空。
//   - 幂等：已指向同一快照段且文件 hash 校验通过 → skipped，不新增段/源/账行。
//   - 单条记忆失败不阻断其余：只有参数非法或列记忆失败才让整次调用返回 error。

const (
	snapshotStatusSnapshotted = "snapshotted"
	snapshotStatusPending     = "pending"
	snapshotStatusSkipped     = "skipped"
	snapshotStatusFailed      = "failed"
)

// SnapshotItem 是一条记忆的快照结果。
type SnapshotItem struct {
	MemoryID string `json:"memory_id"`
	Status   string `json:"status"` // snapshotted|pending|skipped|failed
	Records  int    `json:"records,omitempty"`
	Error    string `json:"error,omitempty"`
}

// SnapshotReport 是一次快照调用的汇总。Records 只累加成功写账的记录数。
type SnapshotReport struct {
	Scanned     int            `json:"scanned"`
	Snapshotted int            `json:"snapshotted"`
	Pending     int            `json:"pending"`
	Skipped     int            `json:"skipped"`
	Failed      int            `json:"failed"`
	Records     int            `json:"records"`
	DryRun      bool           `json:"dry_run"`
	Items       []SnapshotItem `json:"items,omitempty"`
}

// SnapshotMemories 给记忆建立/刷新证据快照。
//
// all=true 时扫描全库有证据的记忆；否则只处理 ids（trim、去重、保序）。
// dryRun 只回读与计数，不写盘、不写库。
func (e *Engine) SnapshotMemories(ids []string, all, dryRun bool) (*SnapshotReport, error) {
	targets, err := e.snapshotTargets(ids, all)
	if err != nil {
		return nil, err
	}
	rep := &SnapshotReport{
		Scanned: len(targets),
		DryRun:  dryRun,
		Items:   make([]SnapshotItem, 0, len(targets)),
	}
	for _, memoryID := range targets {
		item := e.snapshotMemory(memoryID, dryRun)
		rep.Items = append(rep.Items, item)
		switch item.Status {
		case snapshotStatusSnapshotted:
			rep.Snapshotted++
			rep.Records += item.Records
		case snapshotStatusPending:
			rep.Pending++
		case snapshotStatusSkipped:
			rep.Skipped++
		default:
			rep.Failed++
		}
	}
	return rep, nil
}

// snapshotTargets 归一化待处理的目标记忆。
//
// all=true 只按库内清单走（不合并显式 id）；否则 trim、去重并保留调用方顺序。
// 两种参数都没给出才算参数非法——all 命中空库是合法的「零条」。
func (e *Engine) snapshotTargets(ids []string, all bool) ([]string, error) {
	if all {
		return e.st.ListMemoryIDsWithEvidence(0)
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, errors.New("快照需要记忆 id 或 --all")
	}
	return out, nil
}

// snapshotMemory 处理一条记忆：读锚点 → 判幂等 → 回读去重 → 落段 → 写账。
func (e *Engine) snapshotMemory(memoryID string, dryRun bool) SnapshotItem {
	item := SnapshotItem{MemoryID: memoryID}
	anchors, err := e.st.MemoryEvidenceAnchors(memoryID)
	if err != nil {
		return snapshotFailed(item, fmt.Errorf("读证据锚点失败: %w", err))
	}
	if len(anchors) == 0 {
		item.Status = snapshotStatusSkipped
		return item
	}
	done, err := e.snapshotUpToDate(memoryID, len(anchors))
	if err != nil {
		return snapshotFailed(item, err)
	}
	if done {
		item.Status = snapshotStatusSkipped
		return item
	}
	recs, refs, err := e.snapshotRecords(memoryID, anchors)
	if err != nil {
		return snapshotFailed(item, err)
	}
	if dryRun {
		item.Status = snapshotStatusPending
		item.Records = len(recs)
		return item
	}
	seg, err := e.writeArchiveRecords(recs)
	if err != nil {
		return snapshotFailed(item, fmt.Errorf("写快照段失败: %w", err))
	}
	// 与采集侧同口径：按记录顺序拼接每条 Raw 的 sha256。
	var concat strings.Builder
	for _, rec := range recs {
		concat.WriteString(sha256Hex(rec.Raw))
	}
	if _, err := e.st.CommitMemorySnapshot(memoryID, seg.hash, seg.path, len(recs),
		seg.size, concat.String(), refs); err != nil {
		return snapshotFailed(item, fmt.Errorf("写快照账失败: %w", err))
	}
	item.Status = snapshotStatusSnapshotted
	item.Records = len(recs)
	return item
}

func snapshotFailed(item SnapshotItem, err error) SnapshotItem {
	item.Status = snapshotStatusFailed
	item.Error = err.Error()
	return item
}

// snapshotUpToDate 判定该记忆是否已经收敛成一段可读的快照。
//
// 四个条件缺一不可：唯一 archive_hash、账行 raw_count 不超过锚点数、Path/Hash
// 非空、段文件 hash 校验通过。raw_count 允许小于锚点数——同一 event_uid 的重复
// 锚点会被去重成一条记录，但它们都指向同一条记录；反过来 raw_count 大于锚点数
// 说明锚点被删过，必须重建。文件 hash 读不出来（文件被删/损坏）一律按
// 「未快照」处理，让回读阶段决定是重建还是 failed——不能在这里吞成 skipped。
//
// 最后再加一道来源校验：整文件 hash 对上只说明文件没变，不说明这一段是本记忆
// 的快照。采集段被全部锚点时 Count 也可能恰好等于锚点数（单条证据的记忆、
// 或恰好引用完整一批的记忆），只看四个条件会把它误判成「已快照」，迁移时
// 直接漏掉这条记忆。因此读首行确认 source_id 是 memsnap:<mid> 且 generation=1。
func (e *Engine) snapshotUpToDate(memoryID string, anchors int) (bool, error) {
	st, ok, err := e.st.MemorySnapshotState(memoryID)
	if err != nil {
		return false, fmt.Errorf("读快照状态失败: %w", err)
	}
	if !ok || st.Segments != 1 || st.Count <= 0 || st.Count > anchors || st.Path == "" || st.Hash == "" {
		return false, nil
	}
	okHash, err := fileHashMatches(st.Path, st.Hash)
	if err != nil || !okHash {
		return false, nil
	}
	rec, err := readArchiveRecord(fmt.Sprintf("%s#1", st.Path))
	if err != nil {
		return false, nil
	}
	return rec.SourceID == store.SnapshotSourceID(memoryID) && rec.Generation == 1, nil
}

// snapshotRecords 回读一条记忆的全部锚点，按 event_uid 去重后重编 Seq 成 1..N。
//
// 同一 archive_hash 先整文件校验一次（RefHealth）并缓存：批量段共享时 N 条锚点
// 只读一遍整文件，又能保证「段坏了就整条记忆失败」而不是读出差半个文件。
// hash 为空（账行缺失的历史数据）跳过该校验，直接按 locator 回读。
func (e *Engine) snapshotRecords(memoryID string, anchors []store.MemoryEvidenceAnchor) ([]segmentRecord, []store.MemorySnapshotRef, error) {
	sourceID := store.SnapshotSourceID(memoryID)
	recs := make([]segmentRecord, 0, len(anchors))
	refs := make([]store.MemorySnapshotRef, 0, len(anchors))
	verified := make(map[string]error, 2)
	seqByUID := make(map[string]int, len(anchors))
	for _, anchor := range anchors {
		// event_uid 为空的条目不参与去重（没有身份就无法判定重复）。
		// 重复锚点不复制第二条记录，但仍要改写到首条记录上：漏掉它就会继续
		// 钉住旧段，旧段永远进不了回收集合。
		if anchor.EventUID != "" {
			if seq, dup := seqByUID[anchor.EventUID]; dup {
				refs = append(refs, store.MemorySnapshotRef{
					EvidenceID: anchor.EvidenceID,
					EventUID:   anchor.EventUID,
					Seq:        seq,
				})
				continue
			}
		}
		locator := strings.TrimSpace(anchor.RawLocator)
		if locator == "" {
			if strings.TrimSpace(anchor.ArchivePath) == "" {
				return nil, nil, fmt.Errorf("证据 %s 缺少归档定位", anchor.EvidenceID)
			}
			locator = anchor.ArchivePath
			if anchor.Seq > 0 {
				locator = fmt.Sprintf("%s#%d", anchor.ArchivePath, anchor.Seq)
			}
		}
		if hash := strings.TrimSpace(anchor.ArchiveHash); hash != "" {
			res, cached := verified[hash]
			if !cached {
				res = RefHealth(locator, hash)
				verified[hash] = res
			}
			if res != nil {
				return nil, nil, fmt.Errorf("校验证据 %s 的归档失败: %w", anchor.EvidenceID, res)
			}
		}
		ev, err := ReadArchiveRecord(locator)
		if err != nil {
			return nil, nil, fmt.Errorf("回读证据 %s 失败: %w", anchor.EvidenceID, err)
		}
		rec := recordOf(ev)
		rec.SourceID = sourceID
		rec.Generation = 1
		rec.Seq = len(recs) + 1
		recs = append(recs, rec)
		if anchor.EventUID != "" {
			seqByUID[anchor.EventUID] = rec.Seq
		}
		refs = append(refs, store.MemorySnapshotRef{
			EvidenceID: anchor.EvidenceID,
			EventUID:   anchor.EventUID,
			Seq:        rec.Seq,
		})
	}
	return recs, refs, nil
}
