package store

import (
	"fmt"
	"sort"
	"testing"
	"time"
)

// ---------- 记忆快照账务 ----------

// seedSnapshotLedger 直接造一条归档账与它的证据源，用于快照状态的读侧用例。
// 走 SQL 而不是 CaptureEvidence：这些用例只关心账的形状，不需要观测行。
func seedSnapshotLedger(t *testing.T, s *Store, sourceID, hash, path string, rawCount int, byteSize, createdAt int64) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO evidence_sources(
		id, kind, locator, generation, status, last_seq, cursor_seq, source_tip, created_at, updated_at
	) VALUES (?, 'snapshot', '', 1, 'active', ?, ?, '', ?, ?)`,
		sourceID, rawCount, rawCount, createdAt, createdAt); err != nil {
		t.Fatalf("insert evidence_sources(%s): %v", sourceID, err)
	}
	if _, err := s.db.Exec(`INSERT INTO evidence_archives(
		archive_hash, source_id, generation, from_seq, to_seq, raw_count, byte_size,
		path, raw_hash_concat, created_at
	) VALUES (?,?,1,1,?,?,?,?,?,?)`,
		hash, sourceID, rawCount, rawCount, byteSize, path, "concat-"+hash, createdAt); err != nil {
		t.Fatalf("insert evidence_archives(%s): %v", hash, err)
	}
}

func seedMemoryEvidence(t *testing.T, s *Store, memoryID, evidenceID, eventUID, hash, locator string, seq int, occurredNS int64) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO memory_evidence(
		memory_id, evidence_id, event_uid, archive_hash, raw_locator, grade, seq, occurred_at_ns, created_at
	) VALUES (?,?,?,?,?,'C',?,?,?)`,
		memoryID, evidenceID, eventUID, hash, locator, seq, occurredNS, time.Now().Unix()); err != nil {
		t.Fatalf("insert memory_evidence(%s/%s): %v", memoryID, evidenceID, err)
	}
}

func TestSnapshotSourceIDUsesPrefix(t *testing.T) {
	if got := SnapshotSourceID("mem-1"); got != SnapshotSourcePrefix+"mem-1" {
		t.Fatalf("SnapshotSourceID = %q", got)
	}
}

func TestListMemoryIDsWithEvidenceOrdersAndLimits(t *testing.T) {
	s := newTestStore(t)
	m1 := mustAdd(t, s, "有证据的记忆一")
	mustAdd(t, s, "没有证据的记忆")
	m3 := mustAdd(t, s, "有证据的记忆二")
	seedMemoryEvidence(t, s, m1, "ev-1", "u1", "", "", 0, 0)
	seedMemoryEvidence(t, s, m3, "ev-3", "u3", "", "", 0, 0)

	got, err := s.ListMemoryIDsWithEvidence(0)
	if err != nil {
		t.Fatalf("ListMemoryIDsWithEvidence: %v", err)
	}
	want := []string{m1, m3}
	sort.Strings(want)
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("all = %v，期望 %v（m2 无证据、按 id 升序）", got, want)
	}
	if got[0] > got[1] {
		t.Fatalf("未按 id 升序: %v", got)
	}

	// limit<=0 不限：上面已覆盖。limit>0 只取前 N 条。
	limited, err := s.ListMemoryIDsWithEvidence(1)
	if err != nil {
		t.Fatalf("ListMemoryIDsWithEvidence(1): %v", err)
	}
	if len(limited) != 1 || limited[0] != want[0] {
		t.Fatalf("limit=1 = %v，期望 [%s]", limited, want[0])
	}
}

func TestMemoryEvidenceAnchorsOrdersByTimeSeqAndID(t *testing.T) {
	s := newTestStore(t)
	memID := mustAdd(t, s, "锚点排序")
	seedSnapshotLedger(t, s, "src-h1", "h1", "/tmp/h1.gz", 2, 128, 10)
	// 故意乱序插入：读侧必须按 (occurred_at_ns, seq, evidence_id) 升序。
	seedMemoryEvidence(t, s, memID, "ev-b", "u-b", "h1", "/tmp/h1.gz#2", 2, 200)
	seedMemoryEvidence(t, s, memID, "ev-a", "u-a", "h1", "/tmp/h1.gz#1", 1, 100)
	seedMemoryEvidence(t, s, memID, "ev-c", "u-c", "h-gone", "", 0, 300)
	// 同一发生时间与 seq：id 兜底，保证顺序确定。
	seedMemoryEvidence(t, s, memID, "ev-d", "u-d", "h-gone", "", 0, 400)
	seedMemoryEvidence(t, s, memID, "ev-e", "u-e", "h-gone", "", 0, 400)

	got, err := s.MemoryEvidenceAnchors(memID)
	if err != nil {
		t.Fatalf("MemoryEvidenceAnchors: %v", err)
	}
	wantIDs := []string{"ev-a", "ev-b", "ev-c", "ev-d", "ev-e"}
	if len(got) != len(wantIDs) {
		t.Fatalf("锚点数 = %d，期望 %d: %+v", len(got), len(wantIDs), got)
	}
	for i, id := range wantIDs {
		if got[i].EvidenceID != id {
			t.Fatalf("第 %d 条 = %s，期望 %s（顺序全量: %+v）", i, got[i].EvidenceID, id, got)
		}
	}
	if got[0].ArchivePath != "/tmp/h1.gz" || got[0].ArchiveHash != "h1" ||
		got[0].EventUID != "u-a" || got[0].Grade != "C" || got[0].Seq != 1 || got[0].OccurredAtNS != 100 {
		t.Fatalf("首条锚点字段不对: %+v", got[0])
	}
	// 账行缺失：LEFT JOIN 让 path 为空而不是丢行。
	if got[2].ArchivePath != "" {
		t.Fatalf("无账行的锚点 path 应为空，got %q", got[2].ArchivePath)
	}

	empty, err := s.MemoryEvidenceAnchors("")
	if err != nil {
		t.Fatalf("空 memory_id 不应报错: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("空 memory_id 应返回空切片，got %+v", empty)
	}
}

func TestMemorySnapshotStateNoEvidence(t *testing.T) {
	s := newTestStore(t)
	memID := mustAdd(t, s, "没有证据的记忆")
	st, ok, err := s.MemorySnapshotState(memID)
	if err != nil {
		t.Fatalf("MemorySnapshotState: %v", err)
	}
	if ok {
		t.Fatalf("无证据应 ok=false，got %+v", st)
	}
}

func TestMemorySnapshotStateSingleSegment(t *testing.T) {
	s := newTestStore(t)
	memID := mustAdd(t, s, "单段快照")
	seedSnapshotLedger(t, s, SnapshotSourceID(memID), "h1", "/archives/h1.gz", 2, 256, 10)
	seedMemoryEvidence(t, s, memID, "ev-1", "u1", "h1", "/archives/h1.gz#1", 1, 100)
	seedMemoryEvidence(t, s, memID, "ev-2", "u2", "h1", "/archives/h1.gz#2", 2, 200)

	st, ok, err := s.MemorySnapshotState(memID)
	if err != nil || !ok {
		t.Fatalf("MemorySnapshotState: ok=%v err=%v", ok, err)
	}
	if st.Hash != "h1" || st.Path != "/archives/h1.gz" || st.Count != 2 {
		t.Fatalf("单段状态应填 Hash/Path/Count，got %+v", st)
	}
	if st.Anchors != 2 || st.Segments != 1 || st.MemoryID != memID {
		t.Fatalf("计数不对: %+v", st)
	}
}

// 多段时没有「单一 Hash/Path/Count」可汇报：即使两段账行都在，也只能靠
// Segments>1 表达「还没收敛成一条快照」，调用方据此重建。
func TestMemorySnapshotStateMultipleSegments(t *testing.T) {
	s := newTestStore(t)
	memID := mustAdd(t, s, "多段快照")
	seedSnapshotLedger(t, s, "src-h1", "h1", "/archives/h1.gz", 1, 64, 10)
	seedSnapshotLedger(t, s, "src-h2", "h2", "/archives/h2.gz", 3, 192, 10)
	seedMemoryEvidence(t, s, memID, "ev-1", "u1", "h1", "/archives/h1.gz#1", 1, 100)
	seedMemoryEvidence(t, s, memID, "ev-2", "u2", "h2", "/archives/h2.gz#1", 1, 200)

	st, ok, err := s.MemorySnapshotState(memID)
	if err != nil || !ok {
		t.Fatalf("MemorySnapshotState: ok=%v err=%v", ok, err)
	}
	if st.Segments != 2 {
		t.Fatalf("Segments = %d，期望 2", st.Segments)
	}
	if st.Hash != "" || st.Path != "" || st.Count != 0 {
		t.Fatalf("多段不应填 Hash/Path/Count，got %+v", st)
	}

	// 空 hash 与有效 hash 混在一起同样是多段（COUNT(DISTINCT) 把 '' 计入）。
	mixed := mustAdd(t, s, "混有空锚点")
	seedMemoryEvidence(t, s, mixed, "ev-x", "ux", "h1", "/archives/h1.gz#1", 1, 100)
	seedMemoryEvidence(t, s, mixed, "ev-y", "uy", "", "", 0, 200)
	mst, _, err := s.MemorySnapshotState(mixed)
	if err != nil {
		t.Fatalf("MemorySnapshotState(mixed): %v", err)
	}
	if mst.Segments != 2 || mst.Hash != "" {
		t.Fatalf("空锚点应造成多段且不填 Hash，got %+v", mst)
	}

	// 全部锚点都没有 hash：Segments=1 但 hash 为空，同样不填。
	blank := mustAdd(t, s, "全部空锚点")
	seedMemoryEvidence(t, s, blank, "ev-z", "uz", "", "", 0, 100)
	bst, _, err := s.MemorySnapshotState(blank)
	if err != nil {
		t.Fatalf("MemorySnapshotState(blank): %v", err)
	}
	if bst.Segments != 1 || bst.Hash != "" || bst.Path != "" || bst.Count != 0 {
		t.Fatalf("空 hash 不应填 Hash/Path/Count，got %+v", bst)
	}
}

// 锚点还在、账行已被 GC 删掉：视为未快照（Count=0 / Path=""），必须重建。
func TestMemorySnapshotStateMissingLedger(t *testing.T) {
	s := newTestStore(t)
	memID := mustAdd(t, s, "账行缺失")
	seedMemoryEvidence(t, s, memID, "ev-1", "u1", "h-gone", "/archives/gone.gz#1", 1, 100)

	st, ok, err := s.MemorySnapshotState(memID)
	if err != nil || !ok {
		t.Fatalf("MemorySnapshotState: ok=%v err=%v", ok, err)
	}
	if st.Segments != 1 || st.Anchors != 1 {
		t.Fatalf("计数不对: %+v", st)
	}
	if st.Count != 0 || st.Path != "" || st.Hash != "" {
		t.Fatalf("账行缺失时不应填 Hash/Path/Count，got %+v", st)
	}
}

func TestCommitMemorySnapshotRewritesLedgerAndAnchors(t *testing.T) {
	s := newTestStore(t)
	memID := mustAdd(t, s, "待快照记忆")
	other := mustAdd(t, s, "别的记忆")

	// 旧状态：本记忆已有一份快照（合成源 created_at=100 用来验证保留语义）。
	oldSource := SnapshotSourceID(memID)
	seedSnapshotLedger(t, s, oldSource, "old-hash", "/archives/old.gz", 3, 300, 100)
	for i := 1; i <= 3; i++ {
		seedMemoryEvidence(t, s, memID, fmt.Sprintf("ev-%d", i), fmt.Sprintf("u-%d", i),
			"old-hash", fmt.Sprintf("/archives/old.gz#%d", i), i, int64(i)*100)
	}
	// 另一条记忆的快照账行不能被本记忆的事务删掉。
	seedSnapshotLedger(t, s, SnapshotSourceID(other), "other-hash", "/archives/other.gz", 1, 50, 50)
	seedMemoryEvidence(t, s, other, "ev-other", "u-other", "other-hash", "/archives/other.gz#1", 1, 100)

	refs := []MemorySnapshotRef{
		{EvidenceID: "ev-1", EventUID: "u-1", Seq: 1},
		{EvidenceID: "ev-2", EventUID: "u-2", Seq: 2},
		{EvidenceID: "ev-3", EventUID: "u-3", Seq: 3},
	}
	n, err := s.CommitMemorySnapshot(memID, "new-hash", "/archives/new.gz", 3, 999, "concat-new", refs)
	if err != nil {
		t.Fatalf("CommitMemorySnapshot: %v", err)
	}
	if n != 3 {
		t.Fatalf("更新行数 = %d，期望 3", n)
	}

	// 旧账行被替换：本记忆的合成源下只剩新账行。
	var oldLeft, own int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM evidence_archives WHERE archive_hash = 'old-hash'`).Scan(&oldLeft); err != nil {
		t.Fatal(err)
	}
	if oldLeft != 0 {
		t.Fatalf("旧账行应被删除，仍剩 %d 行", oldLeft)
	}
	var hash, path, concat string
	var fromSeq, toSeq, rawCount int
	var byteSize int64
	if err := s.db.QueryRow(`SELECT archive_hash, from_seq, to_seq, raw_count, byte_size, path, raw_hash_concat
		FROM evidence_archives WHERE source_id = ?`, oldSource).
		Scan(&hash, &fromSeq, &toSeq, &rawCount, &byteSize, &path, &concat); err != nil {
		t.Fatalf("读新账行: %v", err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM evidence_archives WHERE source_id = ?`, oldSource).Scan(&own); err != nil {
		t.Fatal(err)
	}
	if own != 1 {
		t.Fatalf("本记忆应恰好 1 行账，got %d", own)
	}
	if hash != "new-hash" || fromSeq != 1 || toSeq != 3 || rawCount != 3 ||
		byteSize != 999 || path != "/archives/new.gz" || concat != "concat-new" {
		t.Fatalf("新账行字段不对: hash=%s [%d,%d] count=%d bytes=%d path=%s concat=%s",
			hash, fromSeq, toSeq, rawCount, byteSize, path, concat)
	}

	// 合成源字段：kind/locator/generation/status/两段水位/source_tip，created_at 保留。
	var kind, locator, status, tip string
	var gen, lastSeq, cursorSeq int
	var createdAt int64
	if err := s.db.QueryRow(`SELECT kind, locator, generation, status, last_seq, cursor_seq, source_tip, created_at
		FROM evidence_sources WHERE id = ?`, oldSource).
		Scan(&kind, &locator, &gen, &status, &lastSeq, &cursorSeq, &tip, &createdAt); err != nil {
		t.Fatalf("读合成源: %v", err)
	}
	if kind != "snapshot" || locator != "" || gen != 1 || status != "active" ||
		lastSeq != 3 || cursorSeq != 3 || tip != "" {
		t.Fatalf("合成源字段不对: kind=%s locator=%q gen=%d status=%s last=%d cursor=%d tip=%q",
			kind, locator, gen, status, lastSeq, cursorSeq, tip)
	}
	if createdAt != 100 {
		t.Fatalf("冲突更新必须保留 created_at，got %d", createdAt)
	}

	// 锚点全部改写：hash / locator / seq 三列一起换。
	rows, err := s.db.Query(`SELECT evidence_id, archive_hash, raw_locator, seq
		FROM memory_evidence WHERE memory_id = ? ORDER BY seq`, memID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cnt := 0
	for rows.Next() {
		cnt++
		var evID, gotHash, gotLoc string
		var gotSeq int
		if err := rows.Scan(&evID, &gotHash, &gotLoc, &gotSeq); err != nil {
			t.Fatal(err)
		}
		wantLoc := fmt.Sprintf("/archives/new.gz#%d", gotSeq)
		if gotHash != "new-hash" || gotLoc != wantLoc || gotSeq != cnt {
			t.Fatalf("%s 锚点 = %s %s seq=%d，期望 new-hash %s seq=%d", evID, gotHash, gotLoc, gotSeq, wantLoc, cnt)
		}
	}
	if cnt != 3 {
		t.Fatalf("锚点数 = %d，期望 3", cnt)
	}

	// 别的记忆的账与源原样保留。
	var otherRows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM evidence_archives WHERE source_id = ?`,
		SnapshotSourceID(other)).Scan(&otherRows); err != nil {
		t.Fatal(err)
	}
	if otherRows != 1 {
		t.Fatalf("别的记忆账行被误删，剩 %d", otherRows)
	}
	var otherHash string
	if err := s.db.QueryRow(`SELECT archive_hash FROM memory_evidence WHERE memory_id = ?`, other).Scan(&otherHash); err != nil {
		t.Fatal(err)
	}
	if otherHash != "other-hash" {
		t.Fatalf("别的记忆锚点被改写: %s", otherHash)
	}

	// 提交后状态收敛为单段。
	st, ok, err := s.MemorySnapshotState(memID)
	if err != nil || !ok {
		t.Fatalf("MemorySnapshotState: ok=%v err=%v", ok, err)
	}
	if st.Hash != "new-hash" || st.Count != 3 || st.Segments != 1 || st.Anchors != 3 {
		t.Fatalf("提交后状态不对: %+v", st)
	}
}

// 同一 event_uid 的多个锚点会被快照去重成一条记录，但这些锚点仍要一起改写：
// refs 允许多对一，否则被漏掉的锚点会继续钉住旧段。
func TestCommitMemorySnapshotAllowsManyRefsToOneRecord(t *testing.T) {
	s := newTestStore(t)
	memID := mustAdd(t, s, "重复锚点")
	seedMemoryEvidence(t, s, memID, "ev-1", "u-dup", "old-hash", "/archives/old.gz#1", 1, 100)
	seedMemoryEvidence(t, s, memID, "ev-2", "u-dup", "old-hash", "/archives/old.gz#2", 2, 200)

	refs := []MemorySnapshotRef{
		{EvidenceID: "ev-1", EventUID: "u-dup", Seq: 1},
		{EvidenceID: "ev-2", EventUID: "u-dup", Seq: 1},
	}
	n, err := s.CommitMemorySnapshot(memID, "snap-hash", "/archives/snap.gz", 1, 100, "c", refs)
	if err != nil {
		t.Fatalf("CommitMemorySnapshot: %v", err)
	}
	if n != 2 {
		t.Fatalf("两个锚点都应改写，更新行数 = %d", n)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM memory_evidence
		WHERE memory_id = ? AND archive_hash = 'snap-hash' AND raw_locator = '/archives/snap.gz#1'`,
		memID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("重复锚点应全部指向快照首条，got %d", rows)
	}
}

func TestCommitMemorySnapshotRejectsBadArgsWithoutWriting(t *testing.T) {
	s := newTestStore(t)
	memID := mustAdd(t, s, "参数校验")
	ref := []MemorySnapshotRef{{EvidenceID: "ev-1", EventUID: "u1", Seq: 1}}

	cases := []struct {
		name string
		call func() (int, error)
	}{
		{"空 memory_id", func() (int, error) {
			return s.CommitMemorySnapshot("", "h", "/p.gz", 1, 1, "", ref)
		}},
		{"空 hash", func() (int, error) {
			return s.CommitMemorySnapshot(memID, "", "/p.gz", 1, 1, "", ref)
		}},
		{"空 path", func() (int, error) {
			return s.CommitMemorySnapshot(memID, "h", "", 1, 1, "", ref)
		}},
		{"raw_count 为 0", func() (int, error) {
			return s.CommitMemorySnapshot(memID, "h", "/p.gz", 0, 1, "", nil)
		}},
		{"refs 为空", func() (int, error) {
			return s.CommitMemorySnapshot(memID, "h", "/p.gz", 1, 1, "", nil)
		}},
		{"refs seq 越界", func() (int, error) {
			return s.CommitMemorySnapshot(memID, "h", "/p.gz", 1, 1, "",
				[]MemorySnapshotRef{{EvidenceID: "ev-1", EventUID: "u1", Seq: 2}})
		}},
		{"refs 重复锚点", func() (int, error) {
			return s.CommitMemorySnapshot(memID, "h", "/p.gz", 1, 1, "",
				[]MemorySnapshotRef{
					{EvidenceID: "ev-1", EventUID: "u1", Seq: 1},
					{EvidenceID: "ev-1", EventUID: "u1", Seq: 1},
				})
		}},
	}
	for _, c := range cases {
		if _, err := c.call(); err == nil {
			t.Fatalf("%s 应报错", c.name)
		}
	}

	// 参数错误不得开启事务、不得写任何账。
	var archives, sources int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM evidence_archives`).Scan(&archives); err != nil {
		t.Fatal(err)
	}
	if archives != 0 {
		t.Fatalf("参数错误写了 %d 行归档账", archives)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM evidence_sources WHERE id = ?`,
		SnapshotSourceID(memID)).Scan(&sources); err != nil {
		t.Fatal(err)
	}
	if sources != 0 {
		t.Fatalf("参数错误建了合成源")
	}
}

// 任一锚点更新 0 行（这里先删掉一条 memory_evidence）必须整体回滚：
// 已改写的锚点要恢复，新账行与新源都不能落库。
func TestCommitMemorySnapshotRollsBackWhenAnchorChanged(t *testing.T) {
	s := newTestStore(t)
	memID := mustAdd(t, s, "锚点变化")
	for i := 1; i <= 3; i++ {
		seedMemoryEvidence(t, s, memID, fmt.Sprintf("ev-%d", i), fmt.Sprintf("u-%d", i),
			"old-hash", fmt.Sprintf("/archives/old.gz#%d", i), i, int64(i)*100)
	}
	if _, err := s.db.Exec(`DELETE FROM memory_evidence WHERE memory_id = ? AND evidence_id = 'ev-2'`, memID); err != nil {
		t.Fatal(err)
	}

	refs := []MemorySnapshotRef{
		{EvidenceID: "ev-1", EventUID: "u-1", Seq: 1},
		{EvidenceID: "ev-2", EventUID: "u-2", Seq: 2}, // 已被删：更新 0 行
		{EvidenceID: "ev-3", EventUID: "u-3", Seq: 3},
	}
	n, err := s.CommitMemorySnapshot(memID, "new-hash", "/archives/new.gz", 3, 999, "concat-new", refs)
	if err == nil {
		t.Fatalf("锚点缺失应报错，got n=%d", n)
	}
	if n != 0 {
		t.Fatalf("失败时不应返回更新行数，got %d", n)
	}

	var archives, sources int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM evidence_archives`).Scan(&archives); err != nil {
		t.Fatal(err)
	}
	if archives != 0 {
		t.Fatalf("回滚后不应有新账行，got %d", archives)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM evidence_sources WHERE id = ?`,
		SnapshotSourceID(memID)).Scan(&sources); err != nil {
		t.Fatal(err)
	}
	if sources != 0 {
		t.Fatalf("回滚后不应有合成源")
	}

	// 先于失败点执行过的 ev-1 必须回滚回旧锚点。
	rows, err := s.db.Query(`SELECT evidence_id, archive_hash, raw_locator, seq FROM memory_evidence
		WHERE memory_id = ? ORDER BY seq`, memID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		seen++
		var evID, hash, loc string
		var seq int
		if err := rows.Scan(&evID, &hash, &loc, &seq); err != nil {
			t.Fatal(err)
		}
		if hash != "old-hash" || loc != fmt.Sprintf("/archives/old.gz#%d", seq) {
			t.Fatalf("%s 锚点未回滚: %s %s seq=%d", evID, hash, loc, seq)
		}
	}
	if seen != 2 {
		t.Fatalf("剩余锚点 = %d，期望 2", seen)
	}
}

// 提交可以清掉「旧账行不存在」的记忆：删旧账是 no-op，随后照常建源/账并改锚点。
func TestCommitMemorySnapshotWithoutPreviousLedger(t *testing.T) {
	s := newTestStore(t)
	memID := mustAdd(t, s, "首次快照")
	seedMemoryEvidence(t, s, memID, "ev-1", "u-1", "shared-hash", "/archives/shared.gz#1", 1, 100)

	n, err := s.CommitMemorySnapshot(memID, "snap-hash", "/archives/snap.gz", 1, 42, "c1",
		[]MemorySnapshotRef{{EvidenceID: "ev-1", EventUID: "u-1", Seq: 1}})
	if err != nil {
		t.Fatalf("CommitMemorySnapshot: %v", err)
	}
	if n != 1 {
		t.Fatalf("更新行数 = %d，期望 1", n)
	}
	var hash, loc string
	var seq int
	if err := s.db.QueryRow(`SELECT archive_hash, raw_locator, seq FROM memory_evidence WHERE memory_id = ?`, memID).
		Scan(&hash, &loc, &seq); err != nil {
		t.Fatal(err)
	}
	if hash != "snap-hash" || loc != "/archives/snap.gz#1" || seq != 1 {
		t.Fatalf("锚点 = %s %s seq=%d", hash, loc, seq)
	}
}

// 读侧查询失败必须冒泡，不能伪装成「没有证据 / 没有快照」——后者会让
// 快照链把一条仍有证据的记忆判成待重建或干脆跳过。
func TestMemorySnapshotReadsSurfaceDBFailure(t *testing.T) {
	s := newTestStore(t)
	s.Close()
	if _, err := s.ListMemoryIDsWithEvidence(0); err == nil {
		t.Fatal("ListMemoryIDsWithEvidence 在库关闭后应报错")
	}
	if _, err := s.MemoryEvidenceAnchors("m1"); err == nil {
		t.Fatal("MemoryEvidenceAnchors 在库关闭后应报错")
	}
	if _, _, err := s.MemorySnapshotState("m1"); err == nil {
		t.Fatal("MemorySnapshotState 在库关闭后应报错")
	}

	// 锚点在、账行表被删：第一段查询成功，第二段必须报错而不是静默返回空 Path。
	s2 := newTestStore(t)
	memID := mustAdd(t, s2, "账行表缺失")
	seedMemoryEvidence(t, s2, memID, "ev-1", "u1", "h1", "/archives/h1.gz#1", 1, 100)
	if _, err := s2.db.Exec(`DROP TABLE evidence_archives`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s2.MemorySnapshotState(memID); err == nil {
		t.Fatal("读快照账行失败应报错")
	}
}

// 事务里每一步失败都必须回滚并冒泡：账本缺表、PK 冲突、锚点表缺失。
func TestCommitMemorySnapshotSurfacesTxFailures(t *testing.T) {
	ref := []MemorySnapshotRef{{EvidenceID: "ev-1", EventUID: "u1", Seq: 1}}

	t.Run("旧账行删除失败", func(t *testing.T) {
		s := newTestStore(t)
		if _, err := s.db.Exec(`DROP TABLE evidence_archives`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CommitMemorySnapshot("m1", "h1", "/p.gz", 1, 1, "c", ref); err == nil {
			t.Fatal("删除旧账行失败应报错")
		}
	})

	t.Run("合成源写入失败", func(t *testing.T) {
		s := newTestStore(t)
		// 用触发器拦 INSERT：直接 DROP evidence_sources 会先让外键解析失败，
		// 挂在删除那一步，验不到合成源写入的分支。
		if _, err := s.db.Exec(`CREATE TRIGGER block_snapshot_source BEFORE INSERT ON evidence_sources
			BEGIN SELECT RAISE(ABORT, 'blocked'); END`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CommitMemorySnapshot("m1", "h1", "/p.gz", 1, 1, "c", ref); err == nil {
			t.Fatal("写合成源失败应报错")
		}
	})

	t.Run("新账行写入失败", func(t *testing.T) {
		s := newTestStore(t)
		// 同一个 archive_hash 已被别的源占用（archive_hash 是主键）：插新账行必然冲突。
		seedSnapshotLedger(t, s, "other-source", "dup-hash", "/archives/other.gz", 1, 10, 10)
		if _, err := s.CommitMemorySnapshot("m1", "dup-hash", "/archives/new.gz", 1, 1, "c", ref); err == nil {
			t.Fatal("写新账行冲突应报错")
		}
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM evidence_sources WHERE id = ?`, SnapshotSourceID("m1")).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("失败后合成源应回滚，仍剩 %d 行", n)
		}
	})

	t.Run("锚点改写失败", func(t *testing.T) {
		s := newTestStore(t)
		if _, err := s.db.Exec(`DROP TABLE memory_evidence`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CommitMemorySnapshot("m1", "h1", "/p.gz", 1, 1, "c", ref); err == nil {
			t.Fatal("改写锚点失败应报错")
		}
	})
}
