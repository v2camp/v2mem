package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// 证据归档准出的数据面。
//
// 设计约束（docs/VALUE.md「证据不能被悬空」的同一根）：删除一段归档的唯一
// 合法理由是「没有任何引用指向它」。引用还在、归档没了，读侧就会显示
// 「有证据」却打不开原始记录，比没有证据更具误导性。因此这里的删除都以
// 引用图反查为前置条件，绝不做「按年龄直接删段」。
//
// 但「引用」只认一条：memory_evidence.archive_hash（最终记忆的证据链）。
// 观测按 7 天窗口回收，候选按 7 天窗口回收，Bundle 是有界保留的派生物；
// 它们都不再钉住归档。候选原文超龄即丢是已接受的代价（spec §3 非目标：
// 不为 pending 候选保留原文），摘要仍在。
//
// 与 GCObservations 的配合：先回收观测（--obs），被删观测对应的归档段下一轮
// 才成为孤儿（--evidence）。两步分开是有意的——中间态可观察，也能只跑一步。

// ArchivedSegment 是证据归档账本里的一行（只取准出所需字段）。
// 刻意不带 raw_hash_concat 等大字段：这个结构只用于「删不删」的判断与统计。
type ArchivedSegment struct {
	Hash     string `json:"archive_hash"`
	Path     string `json:"path"`
	RawCount int    `json:"raw_count"`
	ByteSize int64  `json:"byte_size"`
}

// archiveRefGuard 是归档段唯一的引用红线（design-data-lifecycle §8.1）：
// 只有 memory_evidence.archive_hash 指向的段才算「有引用」，绝不进回收集合。
//
// 为什么只剩这一条：
//   - 观测（observations.archive_hash）只承载 7 天采集窗口，超龄即回收。
//     记忆原文由归档段承载（memory_evidence.archive_hash），快照后更与采集层
//     解耦；观测行在不在都不构成对归档的引用。
//   - 候选（candidate_evidence.archive_hash）是 spec §3 明确的非目标：不为
//     pending 候选保留原文，超龄即丢，摘要仍在。
//   - Bundle（evidence_bundle_items / evidence_bundles）是有界保留的派生物，
//     不是证据本身；Bundle 回收不需要归档段继续存在。
//   - 未发窗的活跃序号范围（evidence_sources.cursor_seq/last_seq）同样不钉住
//     归档：观测消失后段自然成为孤儿。
//
// 放宽这一条等于允许自动 GC 挖断最终记忆的证据链；恢复旧的多条保护则会让
// 采集/候选层把归档永久钉住，7 天窗口就失去意义。
const archiveRefGuard = `EXISTS (SELECT 1 FROM memory_evidence m WHERE m.archive_hash = a.archive_hash)`

// UnreferencedArchives 列出没有任何记忆证据指向、且创建时间早于 cutoff 的归档段。
//
// cutoff 是写入保护期（unix 秒）：真实捕获顺序是「先落归档文件，再写账」，
// 中间那一瞬段还没有账行。没有保护期就会误删正在提交的证据。
// 引用判定见 archiveRefGuard（唯一红线：memory_evidence.archive_hash）。
func (s *Store) UnreferencedArchives(cutoff int64) ([]ArchivedSegment, error) {
	rows, err := s.db.Query(`
		SELECT a.archive_hash, a.path, a.raw_count, a.byte_size
		  FROM evidence_archives a
		 WHERE a.created_at < ?
		   AND NOT (`+archiveRefGuard+`)
		 ORDER BY a.created_at ASC, a.archive_hash ASC`, cutoff)
	if err != nil {
		return nil, err
	}
	return scanArchivedSegments(rows)
}

// ReferencedArchives 列出仍被记忆证据保护的归档段（UnreferencedArchives 的引用侧补集）。
//
// 不带写入保护期过滤：cutoff 只拦「回收」，不改变「是否被引用」。
// 用途是 GCEvidence 删除前的保留集回读校验——留下的段必须先证明读得回，
// 证明不了就整轮拒删（§8.1 顺序铁律）。
func (s *Store) ReferencedArchives() ([]ArchivedSegment, error) {
	rows, err := s.db.Query(`
		SELECT a.archive_hash, a.path, a.raw_count, a.byte_size
		  FROM evidence_archives a
		 WHERE ` + archiveRefGuard + `
		 ORDER BY a.created_at ASC, a.archive_hash ASC`)
	if err != nil {
		return nil, err
	}
	return scanArchivedSegments(rows)
}

func scanArchivedSegments(rows *sql.Rows) ([]ArchivedSegment, error) {
	defer rows.Close()
	var out []ArchivedSegment
	for rows.Next() {
		var seg ArchivedSegment
		if err := rows.Scan(&seg.Hash, &seg.Path, &seg.RawCount, &seg.ByteSize); err != nil {
			return nil, err
		}
		out = append(out, seg)
	}
	return out, rows.Err()
}

// DeleteArchivedSegments 按 archive_hash 删除账本行，返回实际删除的行数。
//
// 只删账本，不动磁盘文件：文件删除由 internal/evidence 负责（它才知道归档目录），
// 顺序也由它保证「先删文件、再删账本」——反过来会出现「账本说没有、文件还在」
// 的残渣，下次只能靠扫目录找回来。
func (s *Store) DeleteArchivedSegments(hashes []string) (int, error) {
	if len(hashes) == 0 {
		return 0, nil
	}
	const batch = 500 // 留在 SQLite 参数上限（默认 999）以内
	total := 0
	for start := 0; start < len(hashes); start += batch {
		end := start + batch
		if end > len(hashes) {
			end = len(hashes)
		}
		chunk := hashes[start:end]
		ph := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, h := range chunk {
			ph[i] = "?"
			args[i] = h
		}
		res, err := s.db.Exec(`DELETE FROM evidence_archives WHERE archive_hash IN (`+strings.Join(ph, ",")+`)`, args...)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += int(n)
	}
	return total, nil
}

// ArchiveExists 报告某 archive_hash 是否还在账本里。
//
// 用途是识别「账本外残文件」：归档文件先于账本落盘，进程在两步之间退出就会
// 留下一个磁盘上有、账本里没有的 segment。这类残渣只能靠扫目录找出来。
func (s *Store) ArchiveExists(hash string) (bool, error) {
	if strings.TrimSpace(hash) == "" {
		return false, nil
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM evidence_archives WHERE archive_hash = ?`, hash).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// DeleteEmptyEvidenceSources 删除既无归档、也无观测、也无 Bundle/序号洞的证据源行，
// 返回删除行数。
//
// evidence_sources 是序号账本（generation / last_seq / cursor_seq）。留下一条
// 「空转」的源没有价值（它守护的数据已经全没了），但删掉仍有历史的源会让下一次
// 捕获从 seq=1 重新分配、与留存的观测撞号——所以 NOT EXISTS 必须覆盖所有引用方。
// Bundle / 洞仍引用 source_id（外键），先删源会直接触发 FK 约束失败。
func (s *Store) DeleteEmptyEvidenceSources(cutoff int64) (int, error) {
	res, err := s.db.Exec(`DELETE FROM evidence_sources
		 WHERE updated_at < ?
		   AND NOT EXISTS (SELECT 1 FROM evidence_archives a WHERE a.source_id = evidence_sources.id)
		   AND NOT EXISTS (SELECT 1 FROM observations o WHERE o.source_id = evidence_sources.id)
		   AND NOT EXISTS (SELECT 1 FROM evidence_bundles b WHERE b.source_id = evidence_sources.id)
		   AND NOT EXISTS (SELECT 1 FROM evidence_gaps g WHERE g.source_id = evidence_sources.id)`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("删除空转证据源失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}
