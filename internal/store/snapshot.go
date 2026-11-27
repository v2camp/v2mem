package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 记忆证据快照的账务层（docs/superpowers/specs/2026-11-27-evidence-lifecycle-redesign-design.md §4）。
//
// 快照段本身是普通归档段，由 internal/evidence 用 writeArchiveRecords 落盘；
// 本文件只负责账：每条记忆一个合成源 memsnap:<memory_id>、一行归档账，
// 并把该记忆的全部锚点（memory_evidence.archive_hash / raw_locator / seq）
// 改写到这一段上。这样观测与采集段按 30 天回收后，记忆仍能读回原文。

// SnapshotSourcePrefix 是快照合成源的 id 前缀。合成源不是采集源，不进
// 「未消费证据」口径（cursor_seq = last_seq），也不参与 Bundle。
const SnapshotSourcePrefix = "memsnap:"

// SnapshotSourceID 返回某条记忆的快照合成源 id。
func SnapshotSourceID(memoryID string) string {
	return SnapshotSourcePrefix + memoryID
}

// MemoryEvidenceAnchor 是一条记忆证据锚点及其归档定位。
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

// MemorySnapshot 是某条记忆当前的快照状态。
//
// Hash/Path/Count 只在「全部锚点指向同一个非空 archive_hash，且该段账行存在」
// 时有值：多段、空锚点或账行缺失都会让这三个字段留空，调用方据此判定需要重建。
type MemorySnapshot struct {
	MemoryID string
	Hash     string // 全部锚点唯一 archive_hash；多段时为空
	Path     string
	Count    int // 账行 raw_count
	Anchors  int // 该记忆 memory_evidence 行数
	Segments int // 不同 archive_hash 数
}

// MemorySnapshotRef 是一条锚点在快照段里的新位置。
type MemorySnapshotRef struct {
	EvidenceID string
	EventUID   string
	Seq        int // 快照段内 1-based 行号
}

// ListMemoryIDsWithEvidence 按 id 升序列出有证据锚点的记忆。
// limit<=0 表示不限条数。
func (s *Store) ListMemoryIDsWithEvidence(limit int) ([]string, error) {
	q := `SELECT DISTINCT memory_id FROM memory_evidence ORDER BY memory_id`
	args := []any{}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("列有证据的记忆失败: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// MemoryEvidenceAnchors 返回某条记忆的全部锚点，按发生的先后排序。
//
// 排序口径是 (occurred_at_ns, seq, evidence_id)：前两者相同时用 id 兜底，
// 保证同一份数据每次读出的顺序一致——快照段的行号（Seq）就由这个顺序决定。
func (s *Store) MemoryEvidenceAnchors(memoryID string) ([]MemoryEvidenceAnchor, error) {
	if strings.TrimSpace(memoryID) == "" {
		return []MemoryEvidenceAnchor{}, nil
	}
	rows, err := s.db.Query(`SELECT m.evidence_id, m.event_uid, m.archive_hash,
			m.raw_locator, COALESCE(a.path, ''), m.grade, m.seq, m.occurred_at_ns
		FROM memory_evidence m
		LEFT JOIN evidence_archives a ON a.archive_hash = m.archive_hash
		WHERE m.memory_id = ?
		ORDER BY m.occurred_at_ns ASC, m.seq ASC, m.evidence_id ASC`, memoryID)
	if err != nil {
		return nil, fmt.Errorf("读记忆证据锚点失败: %w", err)
	}
	defer rows.Close()
	var out []MemoryEvidenceAnchor
	for rows.Next() {
		var a MemoryEvidenceAnchor
		if err := rows.Scan(&a.EvidenceID, &a.EventUID, &a.ArchiveHash, &a.RawLocator,
			&a.ArchivePath, &a.Grade, &a.Seq, &a.OccurredAtNS); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// MemorySnapshotState 汇总某条记忆的快照状态；没有证据锚点时 ok=false。
//
// Segments 按 COUNT(DISTINCT archive_hash) 计：空串也算一个取值，因此
// 「部分锚点没 hash」会自然表现为多段，Hash/Path/Count 留空，倒逼重建。
func (s *Store) MemorySnapshotState(memoryID string) (MemorySnapshot, bool, error) {
	st := MemorySnapshot{MemoryID: memoryID}
	var hash string
	err := s.db.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT archive_hash), COALESCE(MIN(archive_hash), '')
		FROM memory_evidence WHERE memory_id = ?`, memoryID).
		Scan(&st.Anchors, &st.Segments, &hash)
	if err != nil {
		return MemorySnapshot{}, false, fmt.Errorf("读记忆快照状态失败: %w", err)
	}
	if st.Anchors == 0 {
		return MemorySnapshot{}, false, nil
	}
	// 只有「唯一非空 hash」才可能已经指向一个快照段；多段时没有可汇报的单一
	// Hash/Path/Count，留给调用方按 Segments>1 重建。
	if st.Segments != 1 || hash == "" {
		return st, true, nil
	}
	var count int
	var path string
	err = s.db.QueryRow(`SELECT raw_count, path FROM evidence_archives WHERE archive_hash = ?`, hash).
		Scan(&count, &path)
	if errors.Is(err, sql.ErrNoRows) {
		// 锚点在、账行不在：视为尚未快照，Path/Count 留零值供调用方判定重建。
		return st, true, nil
	}
	if err != nil {
		return MemorySnapshot{}, false, fmt.Errorf("读快照段账行失败: %w", err)
	}
	st.Hash, st.Path, st.Count = hash, path, count
	return st, true, nil
}

// CommitMemorySnapshot 在一个事务里把某条记忆的全部锚点改写到新快照段。
//
// 顺序固定：删本记忆旧合成源的账行 → upsert 合成源 → 插新账行 → 逐条改锚点。
// 任一条锚点更新 0 行（行被删、event_uid 变了）都返回错误并整体回滚——
// 半套锚点指向新段会成为悬空证据，比整次作废更糟。
//
// 只删 source_id = memsnap:<memory_id> 的账行：别的记忆可能仍共享这条记忆
// 以前的采集段，删别人的账行会挖断它们的证据链。旧段失去最后一个引用后
// 由 GC 按引用回收。事务失败也不动磁盘文件：新段成为「账本外残段」，
// 由 scanArchiveDir 在写入保护期后清扫。
func (s *Store) CommitMemorySnapshot(memoryID, hash, path string, rawCount int,
	byteSize int64, rawHashConcat string, refs []MemorySnapshotRef) (int, error) {
	if strings.TrimSpace(memoryID) == "" {
		return 0, errors.New("memory_id 不能为空")
	}
	if strings.TrimSpace(hash) == "" {
		return 0, errors.New("archive_hash 不能为空")
	}
	if strings.TrimSpace(path) == "" {
		return 0, errors.New("archive path 不能为空")
	}
	if rawCount <= 0 {
		return 0, fmt.Errorf("raw_count 必须大于 0: %d", rawCount)
	}
	// refs 可以多于 rawCount：同一记忆内 event_uid 重复的锚点会被去重成一条记录，
	// 但这些锚点仍必须一起改写到同一条记录上，否则它们会继续钉住旧段（永远回收不掉）。
	// 允许“多对一”，但每条锚点只能出现一次，且 seq 必须落在段内。
	if len(refs) == 0 {
		return 0, errors.New("refs 不能为空")
	}
	seenRef := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		if ref.Seq < 1 || ref.Seq > rawCount {
			return 0, fmt.Errorf("refs 的 seq 超出 [1,%d]: %d", rawCount, ref.Seq)
		}
		key := ref.EvidenceID + "\x00" + ref.EventUID
		if _, dup := seenRef[key]; dup {
			return 0, fmt.Errorf("refs 重复指向同一锚点: evidence_id=%s event_uid=%s",
				ref.EvidenceID, ref.EventUID)
		}
		seenRef[key] = struct{}{}
	}

	sourceID := SnapshotSourceID(memoryID)
	updated := 0
	err := s.withImmediateTx(func(ctx context.Context, q sqlQuerier) error {
		now := time.Now().Unix()
		if _, err := q.ExecContext(ctx,
			`DELETE FROM evidence_archives WHERE source_id = ?`, sourceID); err != nil {
			return fmt.Errorf("删除旧快照账行失败: %w", err)
		}
		// 冲突时只推进水位与更新时间；created_at 保留首次建源的时间，
		// 否则每轮快照都会把它刷成「刚创建」，按龄清理就永远轮不到它。
		if _, err := q.ExecContext(ctx, `INSERT INTO evidence_sources(
			id, kind, locator, generation, status, last_seq, cursor_seq, source_tip, created_at, updated_at
		) VALUES (?, 'snapshot', '', 1, 'active', ?, ?, '', ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			last_seq = excluded.last_seq,
			cursor_seq = excluded.cursor_seq,
			updated_at = excluded.updated_at`,
			sourceID, rawCount, rawCount, now, now); err != nil {
			return fmt.Errorf("写快照合成源失败: %w", err)
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO evidence_archives(
			archive_hash, source_id, generation, from_seq, to_seq, raw_count, byte_size,
			path, raw_hash_concat, created_at
		) VALUES (?,?,1,1,?,?,?,?,?,?)`,
			hash, sourceID, rawCount, rawCount, byteSize, path, rawHashConcat, now); err != nil {
			return fmt.Errorf("写快照账行失败: %w", err)
		}
		for _, ref := range refs {
			locator := fmt.Sprintf("%s#%d", path, ref.Seq)
			res, err := q.ExecContext(ctx, `UPDATE memory_evidence
				SET archive_hash = ?, raw_locator = ?, seq = ?
				WHERE memory_id = ? AND evidence_id = ? AND event_uid = ?`,
				hash, locator, ref.Seq, memoryID, ref.EvidenceID, ref.EventUID)
			if err != nil {
				return fmt.Errorf("改写证据锚点失败: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("证据锚点已变化，整次快照作废: memory_id=%s evidence_id=%s event_uid=%s",
					memoryID, ref.EvidenceID, ref.EventUID)
			}
			updated += int(n)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return updated, nil
}
