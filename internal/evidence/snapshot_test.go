package evidence

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/store"
)

// ---------- 造数与读取 helper ----------

// openSnapshotDB 直连引擎同一个库文件。快照用例需要造 memories / memory_evidence
// 与检查账本，这些都是 store 包的私有 SQL；测试里用独立连接直写比给 Store 开
// 测试专用 API 更轻，也不会污染生产接口。
func openSnapshotDB(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("直连库失败: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`PRAGMA busy_timeout=5000`); err != nil {
		t.Fatalf("设置 busy_timeout: %v", err)
	}
	// 与 Store.Open 一致：memory_evidence 靠外键级联跟随 memories 删除。
	if _, err := db.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		t.Fatalf("开启外键: %v", err)
	}
	return db
}

func seedSnapshotMemory(t *testing.T, db *sql.DB, memoryID string) {
	t.Helper()
	now := time.Now().Unix()
	if _, err := db.Exec(`INSERT INTO memories(
		id, content, content_hash, origin_device, created_at, updated_at, last_seen_at
	) VALUES (?,?,?,'test',?,?,?)`,
		memoryID, "记忆 "+memoryID, "content-"+memoryID, now, now, now); err != nil {
		t.Fatalf("insert memories(%s): %v", memoryID, err)
	}
}

func seedMemoryAnchor(t *testing.T, db *sql.DB, memoryID, evidenceID, eventUID,
	hash, locator string, seq int, occurredNS int64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO memory_evidence(
		memory_id, evidence_id, event_uid, archive_hash, raw_locator, grade, seq, occurred_at_ns, created_at
	) VALUES (?,?,?,?,?,'C',?,?,?)`,
		memoryID, evidenceID, eventUID, hash, locator, seq, occurredNS, time.Now().Unix()); err != nil {
		t.Fatalf("insert memory_evidence(%s/%s): %v", memoryID, evidenceID, err)
	}
}

type anchorRow struct {
	evidenceID string
	hash       string
	locator    string
	seq        int
}

func loadAnchors(t *testing.T, db *sql.DB, memoryID string) []anchorRow {
	t.Helper()
	rows, err := db.Query(`SELECT evidence_id, archive_hash, raw_locator, seq
		FROM memory_evidence WHERE memory_id = ? ORDER BY seq, evidence_id`, memoryID)
	if err != nil {
		t.Fatalf("读锚点: %v", err)
	}
	defer rows.Close()
	var out []anchorRow
	for rows.Next() {
		var a anchorRow
		if err := rows.Scan(&a.evidenceID, &a.hash, &a.locator, &a.seq); err != nil {
			t.Fatalf("scan 锚点: %v", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历锚点: %v", err)
	}
	return out
}

func countRows(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("计数 %q: %v", query, err)
	}
	return n
}

func mustSnapshot(t *testing.T, e *Engine, ids []string, all, dryRun bool) *SnapshotReport {
	t.Helper()
	rep, err := e.SnapshotMemories(ids, all, dryRun)
	if err != nil {
		t.Fatalf("SnapshotMemories: %v", err)
	}
	return rep
}

// locatorPath 取 locator 的文件部分（快照段一律 "<path>#<seq>"）。
func locatorPath(locator string) string {
	if i := strings.LastIndex(locator, "#"); i >= 0 {
		return locator[:i]
	}
	return locator
}

// ---------- 用例 ----------

// 去重口径：同 event_uid 只保留首条；event_uid 为空的条目不参与去重。
// 被去重掉的锚点不动（它仍指向旧段，下一轮会因多段而重建）。
func TestSnapshotMemoriesDedupesEventUID(t *testing.T) {
	e, dbPath := newTestEngine(t)
	r1, err := e.Capture(rawEvent("uid-1"))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := e.Capture(rawEvent("uid-2"))
	if err != nil {
		t.Fatal(err)
	}
	r3, err := e.Capture(rawEvent("uid-3"))
	if err != nil {
		t.Fatal(err)
	}
	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-dup")
	seedMemoryAnchor(t, db, "mem-dup", "ev-1", "uid-dup", r1.ArchiveHash, r1.RawLocator, r1.Seq, 100)
	seedMemoryAnchor(t, db, "mem-dup", "ev-2", "uid-dup", r2.ArchiveHash, r2.RawLocator, r2.Seq, 200)
	seedSnapshotMemory(t, db, "mem-no-uid")
	seedMemoryAnchor(t, db, "mem-no-uid", "ev-3", "", r1.ArchiveHash, r1.RawLocator, r1.Seq, 100)
	seedMemoryAnchor(t, db, "mem-no-uid", "ev-4", "", r3.ArchiveHash, r3.RawLocator, r3.Seq, 200)

	rep := mustSnapshot(t, e, []string{"mem-dup", "mem-no-uid"}, false, false)
	if rep.Snapshotted != 2 || rep.Records != 3 || rep.Failed != 0 {
		t.Fatalf("去重后应为 1+2 条: %+v", rep)
	}
	if rep.Items[0].Records != 1 || rep.Items[1].Records != 2 {
		t.Fatalf("每条记忆的记录数不对: %+v", rep.Items)
	}

	dup := loadAnchors(t, db, "mem-dup")
	if len(dup) != 2 {
		t.Fatalf("锚点行数不应因去重减少: %+v", dup)
	}
	snapHash := dup[0].hash
	if snapHash == r1.ArchiveHash || snapHash == r2.ArchiveHash {
		t.Fatalf("锚点必须指向新建的快照段: %+v", dup)
	}
	for i, a := range dup {
		if a.hash != snapHash || a.seq != 1 || !strings.HasSuffix(a.locator, "#1") {
			t.Fatalf("去重锚点 %d 应全部改写到快照首条（否则会继续钉住旧段）: %+v", i, a)
		}
	}
	// 全部锚点（含被去重的那条）都指向快照后，下一轮必须收敛为 skipped。
	again := mustSnapshot(t, e, []string{"mem-dup"}, false, false)
	if again.Skipped != 1 || again.Snapshotted != 0 || again.Failed != 0 {
		t.Fatalf("重复锚点改写后应幂等收敛: %+v", again)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM evidence_archives WHERE source_id = ?`,
		store.SnapshotSourceID("mem-dup")); n != 1 {
		t.Fatalf("收敛后合成源下仍应只有 1 行账，got %d", n)
	}

	noUID := loadAnchors(t, db, "mem-no-uid")
	for i, want := range [][]byte{rawEvent("uid-1").Raw, rawEvent("uid-3").Raw} {
		ev, err := ReadArchiveRecord(noUID[i].locator)
		if err != nil {
			t.Fatalf("空 event_uid 第 %d 条回读: %v", i+1, err)
		}
		if !bytes.Equal(ev.Raw, want) {
			t.Fatalf("空 event_uid 第 %d 条原文不对: %q", i+1, ev.Raw)
		}
	}
}

// 没有任何定位信息的锚点、以及无 hash 且文件不存在的锚点，都要落到 failed，
// 报错信息指出具体证据。
func TestSnapshotMemoriesReportsUnreadableAnchors(t *testing.T) {
	e, dbPath := newTestEngine(t)
	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-noloc")
	seedSnapshotMemory(t, db, "mem-unreadable")
	seedMemoryAnchor(t, db, "mem-noloc", "ev-noloc", "uid-n", "", "", 0, 100)
	missing := filepath.Join(t.TempDir(), "missing.jsonl.gz") + "#1"
	seedMemoryAnchor(t, db, "mem-unreadable", "ev-miss", "uid-m", "", missing, 0, 100)

	rep := mustSnapshot(t, e, []string{"mem-noloc", "mem-unreadable"}, false, false)
	if rep.Failed != 2 || rep.Snapshotted != 0 {
		t.Fatalf("两条都应 failed: %+v", rep)
	}
	if !strings.Contains(rep.Items[0].Error, "缺少归档定位") {
		t.Fatalf("缺定位的报错不对: %+v", rep.Items[0])
	}
	if !strings.Contains(rep.Items[1].Error, "回读证据 ev-miss") {
		t.Fatalf("回读失败的报错不对: %+v", rep.Items[1])
	}
}

// 快照段是 GC 的保留集：失去记忆引用的采集段被回收，快照段与合成源活着；
// 记忆被 forget 后，快照段随下一轮 GC 回收，合成源被清（spec §8、验收 4）。
func TestSnapshotSegmentsSurviveGCEvidence(t *testing.T) {
	e, dbPath := newTestEngine(t)
	r1, err := e.Capture(rawEvent("uid-1"))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := e.Capture(rawEvent("uid-2"))
	if err != nil {
		t.Fatal(err)
	}
	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-1")
	seedMemoryAnchor(t, db, "mem-1", "ev-1", "uid-1", r1.ArchiveHash, r1.RawLocator, r1.Seq, 100)
	seedMemoryAnchor(t, db, "mem-1", "ev-2", "uid-2", r2.ArchiveHash, r2.RawLocator, r2.Seq, 200)
	if rep := mustSnapshot(t, e, []string{"mem-1"}, false, false); rep.Snapshotted != 1 {
		t.Fatalf("快照失败: %+v", rep)
	}
	snap := loadAnchors(t, db, "mem-1")
	snapPath := locatorPath(snap[0].locator)

	// cutoff 取未来：所有段都在保护期外，只由「有没有记忆引用」决定去留。
	cutoff := time.Now().Add(time.Hour).Unix()
	backupRoot := t.TempDir()
	res, err := e.GCEvidenceBackup(cutoff, backupRoot)
	if err != nil {
		t.Fatalf("GCEvidenceBackup: %v", err)
	}
	if res.Segments != 2 {
		t.Fatalf("两条旧采集段应被回收，got %d", res.Segments)
	}
	if _, err := os.Stat(snapPath); err != nil {
		t.Fatalf("快照段必须被保留: %v", err)
	}
	for i, want := range [][]byte{rawEvent("uid-1").Raw, rawEvent("uid-2").Raw} {
		ev, err := ReadArchiveRecord(snap[i].locator)
		if err != nil {
			t.Fatalf("GC 后回读第 %d 条: %v", i+1, err)
		}
		if !bytes.Equal(ev.Raw, want) {
			t.Fatalf("GC 后第 %d 条原文不对: %q", i+1, ev.Raw)
		}
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM evidence_sources WHERE id = ?`,
		store.SnapshotSourceID("mem-1")); n != 1 {
		t.Fatalf("有账行的合成源不应被清，got %d", n)
	}

	// forget：记忆行删除 → 锚点级联删 → 快照段失去唯一引用。
	if _, err := db.Exec(`DELETE FROM memories WHERE id = ?`, "mem-1"); err != nil {
		t.Fatalf("删记忆: %v", err)
	}
	res, err = e.GCEvidenceBackup(cutoff, backupRoot)
	if err != nil {
		t.Fatalf("第二次 GCEvidenceBackup: %v", err)
	}
	if res.Segments != 1 || res.Sources != 1 {
		t.Fatalf("forget 后快照段与合成源都应被回收: %+v", res)
	}
	if _, err := os.Stat(snapPath); !os.IsNotExist(err) {
		t.Fatalf("快照段文件应已移走: %v", err)
	}
}

// 单条记忆：两条证据各在自己的采集段 → 合成一段快照，账行挂在合成源下，
// 锚点全部改写，且 locator 能读回原始字节。
func TestSnapshotMemoriesCopiesAnchorsIntoOwnSegment(t *testing.T) {
	e, dbPath := newTestEngine(t)
	first, second := rawEvent("uid-1"), rawEvent("uid-2")
	r1, err := e.Capture(first)
	if err != nil {
		t.Fatalf("Capture(uid-1): %v", err)
	}
	r2, err := e.Capture(second)
	if err != nil {
		t.Fatalf("Capture(uid-2): %v", err)
	}

	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-1")
	seedMemoryAnchor(t, db, "mem-1", "ev-1", "uid-1", r1.ArchiveHash, r1.RawLocator, r1.Seq, 100)
	seedMemoryAnchor(t, db, "mem-1", "ev-2", "uid-2", r2.ArchiveHash, r2.RawLocator, r2.Seq, 200)

	rep := mustSnapshot(t, e, []string{" mem-1 ", "mem-1"}, false, false)
	if rep.Scanned != 1 || rep.Snapshotted != 1 || rep.Failed != 0 || rep.Skipped != 0 || rep.Pending != 0 {
		t.Fatalf("汇总不对: %+v", rep)
	}
	if rep.Records != 2 || rep.DryRun {
		t.Fatalf("Records/DryRun 不对: %+v", rep)
	}
	if len(rep.Items) != 1 || rep.Items[0].MemoryID != "mem-1" ||
		rep.Items[0].Status != "snapshotted" || rep.Items[0].Records != 2 || rep.Items[0].Error != "" {
		t.Fatalf("条目不对: %+v", rep.Items)
	}

	got := loadAnchors(t, db, "mem-1")
	if len(got) != 2 || got[0].evidenceID != "ev-1" || got[1].evidenceID != "ev-2" {
		t.Fatalf("锚点顺序不对: %+v", got)
	}
	if got[0].hash == "" || got[0].hash != got[1].hash || got[0].hash == r1.ArchiveHash {
		t.Fatalf("锚点应统一指向新快照段: %+v", got)
	}
	path := locatorPath(got[0].locator)
	if got[0].locator != path+"#1" || got[1].locator != path+"#2" {
		t.Fatalf("locator 未按 1..N 重编: %+v", got)
	}
	if filepath.Base(path) != got[0].hash+".jsonl.gz" {
		t.Fatalf("段文件名与 hash 不符: path=%s hash=%s", path, got[0].hash)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("快照段应存在: %v", err)
	}
	for i, want := range [][]byte{first.Raw, second.Raw} {
		ev, err := ReadArchiveRecord(got[i].locator)
		if err != nil {
			t.Fatalf("回读第 %d 条: %v", i+1, err)
		}
		if !bytes.Equal(ev.Raw, want) {
			t.Fatalf("第 %d 条原始字节不一致: got %q want %q", i+1, ev.Raw, want)
		}
		if ev.SourceID != store.SnapshotSourceID("mem-1") || ev.Generation != 1 || ev.Seq != i+1 {
			t.Fatalf("第 %d 条身份不对: %+v", i+1, ev)
		}
	}

	var sourceID, concat string
	var fromSeq, toSeq, rawCount int
	if err := db.QueryRow(`SELECT source_id, from_seq, to_seq, raw_count, raw_hash_concat
		FROM evidence_archives WHERE archive_hash = ?`, got[0].hash).
		Scan(&sourceID, &fromSeq, &toSeq, &rawCount, &concat); err != nil {
		t.Fatalf("读快照账行: %v", err)
	}
	if sourceID != "memsnap:mem-1" || fromSeq != 1 || toSeq != 2 || rawCount != 2 {
		t.Fatalf("快照账行不对: source=%s [%d,%d] count=%d", sourceID, fromSeq, toSeq, rawCount)
	}
	if want := sha256Hex(first.Raw) + sha256Hex(second.Raw); concat != want {
		t.Fatalf("raw_hash_concat = %s，期望 %s", concat, want)
	}
	var kind string
	var lastSeq, cursorSeq int
	if err := db.QueryRow(`SELECT kind, last_seq, cursor_seq FROM evidence_sources WHERE id = ?`,
		store.SnapshotSourceID("mem-1")).Scan(&kind, &lastSeq, &cursorSeq); err != nil {
		t.Fatalf("读合成源: %v", err)
	}
	if kind != "snapshot" || lastSeq != 2 || cursorSeq != 2 {
		t.Fatalf("合成源不对: kind=%s last=%d cursor=%d", kind, lastSeq, cursorSeq)
	}
}

// 批量段共享：一批 3 条被两条记忆引用 → 各自一份快照，互不影响；
// 旧采集段的账行与文件都还在（快照事务只删 memsnap: 自己的账）。
func TestSnapshotMemoriesSharedBatchKeepsOriginalSegment(t *testing.T) {
	e, dbPath := newTestEngine(t)
	refs, err := e.CaptureBatch([]RawEvent{rawEvent("uid-a"), rawEvent("uid-b"), rawEvent("uid-c")})
	if err != nil {
		t.Fatalf("CaptureBatch: %v", err)
	}
	if len(refs) != 3 {
		t.Fatalf("refs = %d，期望 3", len(refs))
	}
	shared := refs[0].ArchiveHash
	for _, r := range refs {
		if r.ArchiveHash != shared {
			t.Fatalf("批量归档应在同一段: %+v", refs)
		}
	}
	sharedPath := locatorPath(refs[0].RawLocator)

	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-a")
	seedSnapshotMemory(t, db, "mem-b")
	seedMemoryAnchor(t, db, "mem-a", "ev-a", "uid-a", refs[0].ArchiveHash, refs[0].RawLocator, refs[0].Seq, 100)
	seedMemoryAnchor(t, db, "mem-a", "ev-b", "uid-b", refs[1].ArchiveHash, refs[1].RawLocator, refs[1].Seq, 200)
	seedMemoryAnchor(t, db, "mem-b", "ev-b2", "uid-b", refs[1].ArchiveHash, refs[1].RawLocator, refs[1].Seq, 100)
	seedMemoryAnchor(t, db, "mem-b", "ev-c", "uid-c", refs[2].ArchiveHash, refs[2].RawLocator, refs[2].Seq, 200)

	rep := mustSnapshot(t, e, []string{"mem-a", "mem-b"}, false, false)
	if rep.Snapshotted != 2 || rep.Records != 4 || rep.Failed != 0 {
		t.Fatalf("两条记忆都应各自快照: %+v", rep)
	}

	a, b := loadAnchors(t, db, "mem-a"), loadAnchors(t, db, "mem-b")
	if len(a) != 2 || len(b) != 2 {
		t.Fatalf("锚点数不对: a=%+v b=%+v", a, b)
	}
	if a[0].hash == b[0].hash {
		t.Fatalf("两条记忆应各有独立快照段，均为 %s", a[0].hash)
	}
	for _, c := range []struct {
		name string
		rows []anchorRow
		raws [][]byte
	}{
		{"mem-a", a, [][]byte{rawEvent("uid-a").Raw, rawEvent("uid-b").Raw}},
		{"mem-b", b, [][]byte{rawEvent("uid-b").Raw, rawEvent("uid-c").Raw}},
	} {
		for i, want := range c.raws {
			ev, err := ReadArchiveRecord(c.rows[i].locator)
			if err != nil {
				t.Fatalf("%s 回读第 %d 条: %v", c.name, i+1, err)
			}
			if !bytes.Equal(ev.Raw, want) {
				t.Fatalf("%s 第 %d 条原文不对: %q", c.name, i+1, ev.Raw)
			}
			if c.rows[i].hash == shared {
				t.Fatalf("%s 锚点未离开共享段", c.name)
			}
		}
	}

	if n := countRows(t, db, `SELECT COUNT(*) FROM evidence_archives WHERE archive_hash = ?`, shared); n != 1 {
		t.Fatalf("旧采集段账行应保留，got %d 行", n)
	}
	if _, err := os.Stat(sharedPath); err != nil {
		t.Fatalf("旧采集段文件不应被删: %v", err)
	}
}

// 幂等：第二次执行全部 skipped，段文件数/账行/锚点都不变。
func TestSnapshotMemoriesIsIdempotent(t *testing.T) {
	e, dbPath := newTestEngine(t)
	r1, err := e.Capture(rawEvent("uid-1"))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := e.Capture(rawEvent("uid-2"))
	if err != nil {
		t.Fatal(err)
	}
	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-1")
	seedMemoryAnchor(t, db, "mem-1", "ev-1", "uid-1", r1.ArchiveHash, r1.RawLocator, r1.Seq, 100)
	seedMemoryAnchor(t, db, "mem-1", "ev-2", "uid-2", r2.ArchiveHash, r2.RawLocator, r2.Seq, 200)

	first := mustSnapshot(t, e, nil, true, false)
	if first.Scanned != 1 || first.Snapshotted != 1 || first.Records != 2 {
		t.Fatalf("首次快照不对: %+v", first)
	}
	files := archiveFileCount(t, e.ArchiveDir())
	before := loadAnchors(t, db, "mem-1")

	again := mustSnapshot(t, e, nil, true, false)
	if again.Scanned != 1 || again.Skipped != 1 || again.Snapshotted != 0 ||
		again.Failed != 0 || again.Records != 0 {
		t.Fatalf("第二次应全 skipped: %+v", again)
	}
	if again.Items[0].Status != "skipped" || again.Items[0].Records != 0 {
		t.Fatalf("条目应 skipped 且不报记录数: %+v", again.Items[0])
	}
	if got := archiveFileCount(t, e.ArchiveDir()); got != files {
		t.Fatalf("幂等不应新增段文件: before=%d after=%d", files, got)
	}
	after := loadAnchors(t, db, "mem-1")
	if len(after) != len(before) {
		t.Fatalf("锚点数变化: %+v", after)
	}
	for i := range before {
		if after[i] != before[i] {
			t.Fatalf("锚点被重复改写: before=%+v after=%+v", before, after)
		}
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM evidence_archives WHERE source_id = ?`,
		store.SnapshotSourceID("mem-1")); n != 1 {
		t.Fatalf("合成源下应恰好 1 行账，got %d", n)
	}
}

// 失败隔离：一条记忆的锚点读不回原文 → 该条 failed 且账/锚点原样；
// 另一条照常快照成功。
func TestSnapshotMemoriesFailureIsolation(t *testing.T) {
	e, dbPath := newTestEngine(t)
	good1, err := e.Capture(rawEvent("good-1"))
	if err != nil {
		t.Fatal(err)
	}
	good2, err := e.Capture(rawEvent("good-2"))
	if err != nil {
		t.Fatal(err)
	}
	bad1, err := e.Capture(rawEvent("bad-1"))
	if err != nil {
		t.Fatal(err)
	}
	bad2, err := e.Capture(rawEvent("bad-2"))
	if err != nil {
		t.Fatal(err)
	}

	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-good")
	seedSnapshotMemory(t, db, "mem-bad")
	seedMemoryAnchor(t, db, "mem-good", "ev-g1", "good-1", good1.ArchiveHash, good1.RawLocator, good1.Seq, 100)
	seedMemoryAnchor(t, db, "mem-good", "ev-g2", "good-2", good2.ArchiveHash, good2.RawLocator, good2.Seq, 200)
	seedMemoryAnchor(t, db, "mem-bad", "ev-b1", "bad-1", bad1.ArchiveHash, bad1.RawLocator, bad1.Seq, 100)
	gone := filepath.Join(t.TempDir(), "gone.jsonl.gz") + "#1"
	seedMemoryAnchor(t, db, "mem-bad", "ev-b2", "bad-2", bad2.ArchiveHash, gone, bad2.Seq, 200)
	badBefore := loadAnchors(t, db, "mem-bad")

	rep := mustSnapshot(t, e, []string{"mem-bad", "mem-good"}, false, false)
	if rep.Scanned != 2 || rep.Failed != 1 || rep.Snapshotted != 1 || rep.Records != 2 {
		t.Fatalf("应一败一成: %+v", rep)
	}
	if rep.Items[0].MemoryID != "mem-bad" || rep.Items[0].Status != "failed" ||
		!strings.Contains(rep.Items[0].Error, "校验证据 ev-b2") {
		t.Fatalf("失败条目不对: %+v", rep.Items[0])
	}
	if rep.Items[1].MemoryID != "mem-good" || rep.Items[1].Status != "snapshotted" {
		t.Fatalf("成功条目不对: %+v", rep.Items[1])
	}

	badAfter := loadAnchors(t, db, "mem-bad")
	if len(badAfter) != len(badBefore) {
		t.Fatalf("失败记忆锚点数变化: %+v", badAfter)
	}
	for i := range badBefore {
		if badAfter[i] != badBefore[i] {
			t.Fatalf("失败记忆锚点被改动: before=%+v after=%+v", badBefore, badAfter)
		}
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM evidence_archives WHERE source_id = ?`,
		store.SnapshotSourceID("mem-bad")); n != 0 {
		t.Fatalf("失败记忆不应写账，got %d 行", n)
	}
	if _, err := os.Stat(locatorPath(good1.RawLocator)); err != nil {
		t.Fatalf("成功记忆的原段不应受影响: %v", err)
	}
	if _, err := os.Stat(locatorPath(bad1.RawLocator)); err != nil {
		t.Fatalf("失败记忆的旧段必须仍在（锚点还钉着它）: %v", err)
	}
}

// 账行声称已快照（合成源 + 账行都在），但段文件被删 → 不能 skipped，必须重建。
// 这里把段内容复制到别处、锚点 locator 改指副本（hash 不变），模拟「账行的
// Path 指向的文件已丢，但锚点原文另有可读副本」：重建后的记录与首次快照
// 逐字节一致，文件被原子写回原 Path。
func TestSnapshotMemoriesRebuildsWhenSnapshotFileGone(t *testing.T) {
	e, dbPath := newTestEngine(t)
	r1, err := e.Capture(rawEvent("uid-1"))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := e.Capture(rawEvent("uid-2"))
	if err != nil {
		t.Fatal(err)
	}
	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-1")
	seedMemoryAnchor(t, db, "mem-1", "ev-1", "uid-1", r1.ArchiveHash, r1.RawLocator, r1.Seq, 100)
	seedMemoryAnchor(t, db, "mem-1", "ev-2", "uid-2", r2.ArchiveHash, r2.RawLocator, r2.Seq, 200)

	if rep := mustSnapshot(t, e, []string{"mem-1"}, false, false); rep.Snapshotted != 1 {
		t.Fatalf("首次快照失败: %+v", rep)
	}
	snap := loadAnchors(t, db, "mem-1")
	snapPath := locatorPath(snap[0].locator)
	body, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatalf("读快照段: %v", err)
	}
	copyPath := filepath.Join(t.TempDir(), "copy.jsonl.gz")
	if err := os.WriteFile(copyPath, body, 0o600); err != nil {
		t.Fatalf("复制快照段: %v", err)
	}
	if err := os.Remove(snapPath); err != nil {
		t.Fatalf("删快照段: %v", err)
	}
	// 锚点原文改从副本读；archive_hash 仍指向合成快照账（账行还在，Path 已失效）。
	for i, evidenceID := range []string{"ev-1", "ev-2"} {
		locator := fmt.Sprintf("%s#%d", copyPath, i+1)
		if _, err := db.Exec(`UPDATE memory_evidence SET raw_locator = ? WHERE memory_id = ? AND evidence_id = ?`,
			locator, "mem-1", evidenceID); err != nil {
			t.Fatal(err)
		}
	}

	rep := mustSnapshot(t, e, []string{"mem-1"}, false, false)
	if rep.Snapshotted != 1 || rep.Skipped != 0 || rep.Failed != 0 || rep.Records != 2 {
		t.Fatalf("段文件丢失应重建而不是 skipped: %+v", rep)
	}
	if _, err := os.Stat(snapPath); err != nil {
		t.Fatalf("快照段应被写回: %v", err)
	}
	after := loadAnchors(t, db, "mem-1")
	if after[0].hash != snap[0].hash || after[1].hash != snap[0].hash {
		t.Fatalf("重建应回到同一 hash: before=%s after=%+v", snap[0].hash, after)
	}
	if after[0].locator != snapPath+"#1" || after[1].locator != snapPath+"#2" {
		t.Fatalf("锚点未指回快照段: %+v", after)
	}
}

// dry-run：只回读与计数，零文件、零账行、锚点不变。
func TestSnapshotMemoriesDryRun(t *testing.T) {
	e, dbPath := newTestEngine(t)
	r1, err := e.Capture(rawEvent("uid-1"))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := e.Capture(rawEvent("uid-2"))
	if err != nil {
		t.Fatal(err)
	}
	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-1")
	seedMemoryAnchor(t, db, "mem-1", "ev-1", "uid-1", r1.ArchiveHash, r1.RawLocator, r1.Seq, 100)
	seedMemoryAnchor(t, db, "mem-1", "ev-2", "uid-2", r2.ArchiveHash, r2.RawLocator, r2.Seq, 200)
	files := archiveFileCount(t, e.ArchiveDir())
	before := loadAnchors(t, db, "mem-1")

	rep := mustSnapshot(t, e, []string{"mem-1"}, false, true)
	if !rep.DryRun || rep.Scanned != 1 || rep.Pending != 1 || rep.Snapshotted != 0 ||
		rep.Failed != 0 || rep.Records != 0 {
		t.Fatalf("dry-run 汇总不对: %+v", rep)
	}
	if rep.Items[0].Status != "pending" || rep.Items[0].Records != 2 {
		t.Fatalf("dry-run 条目不对: %+v", rep.Items[0])
	}
	if got := archiveFileCount(t, e.ArchiveDir()); got != files {
		t.Fatalf("dry-run 不应写段: before=%d after=%d", files, got)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM evidence_archives`); n != 2 { // 两条采集段的账
		t.Fatalf("dry-run 不应写快照账，账行数=%d", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM evidence_sources WHERE id = ?`,
		store.SnapshotSourceID("mem-1")); n != 0 {
		t.Fatalf("dry-run 不应建合成源")
	}
	after := loadAnchors(t, db, "mem-1")
	for i := range before {
		if after[i] != before[i] {
			t.Fatalf("dry-run 不应改锚点: before=%+v after=%+v", before, after)
		}
	}
}

// 记录重编号：一批 3 条只引用第 1、3 条 → 快照段内 seq 必须是 1..2，
// 且 ReadArchiveRecord(path#k) 能读回第 k 条原文。
func TestSnapshotMemoriesRenumbersRecords(t *testing.T) {
	e, dbPath := newTestEngine(t)
	refs, err := e.CaptureBatch([]RawEvent{rawEvent("uid-a"), rawEvent("uid-b"), rawEvent("uid-c")})
	if err != nil {
		t.Fatal(err)
	}
	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-1")
	seedMemoryAnchor(t, db, "mem-1", "ev-a", "uid-a", refs[0].ArchiveHash, refs[0].RawLocator, refs[0].Seq, 100)
	seedMemoryAnchor(t, db, "mem-1", "ev-c", "uid-c", refs[2].ArchiveHash, refs[2].RawLocator, refs[2].Seq, 300)

	rep := mustSnapshot(t, e, []string{"mem-1"}, false, false)
	if rep.Snapshotted != 1 || rep.Records != 2 {
		t.Fatalf("应快照 2 条: %+v", rep)
	}
	got := loadAnchors(t, db, "mem-1")
	path := locatorPath(got[0].locator)
	wantRaws := [][]byte{rawEvent("uid-a").Raw, rawEvent("uid-c").Raw}
	for i := 1; i <= 2; i++ {
		locator := path + "#" + fmt.Sprint(i)
		rec, err := readArchiveRecord(locator)
		if err != nil {
			t.Fatalf("读 %s: %v", locator, err)
		}
		if rec.Seq != i || rec.SourceID != store.SnapshotSourceID("mem-1") || rec.Generation != 1 {
			t.Fatalf("第 %d 条身份不对: %+v", i, rec)
		}
		if !bytes.Equal(rec.Raw, wantRaws[i-1]) {
			t.Fatalf("第 %d 条原文不对: %q", i, rec.Raw)
		}
		if got[i-1].locator != locator || got[i-1].seq != i {
			t.Fatalf("锚点第 %d 条未重编号: %+v", i, got[i-1])
		}
	}
}

// 采集段不一定从 seq=1 开始（同一证据源的第二批从 last_seq+1 续编）。一条记忆
// 恰好引用了整段这种段时，账行 raw_count 与锚点数相等、文件 hash 也对，但它是
// 采集段不是快照段 —— 必须重建，不能凭「四个条件成立」就 skipped。
func TestSnapshotMemoriesRebuildsSharedBatchBeyondFirstSeq(t *testing.T) {
	e, dbPath := newTestEngine(t)
	if _, err := e.CaptureBatch([]RawEvent{rawEvent("uid-1"), rawEvent("uid-2"), rawEvent("uid-3")}); err != nil {
		t.Fatal(err)
	}
	second, err := e.CaptureBatch([]RawEvent{rawEvent("uid-4"), rawEvent("uid-5"), rawEvent("uid-6")})
	if err != nil {
		t.Fatal(err)
	}
	if second[0].Seq != 4 {
		t.Fatalf("第二批应从 seq=4 续编: %+v", second)
	}
	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-1")
	for i, ref := range second {
		seedMemoryAnchor(t, db, "mem-1", fmt.Sprintf("ev-%d", i+4), rawEvent(fmt.Sprintf("uid-%d", i+4)).EventUID,
			ref.ArchiveHash, ref.RawLocator, ref.Seq, int64(100*(i+1)))
	}

	rep := mustSnapshot(t, e, []string{"mem-1"}, false, false)
	if rep.Snapshotted != 1 || rep.Skipped != 0 || rep.Records != 3 {
		t.Fatalf("引用整段采集段也必须快照: %+v", rep)
	}
	rows := loadAnchors(t, db, "mem-1")
	if rows[0].seq != 1 || rows[2].seq != 3 {
		t.Fatalf("快照段内 seq 应从 1 重新编号: %+v", rows)
	}
	ev, err := ReadArchiveRecord(rows[0].locator)
	if err != nil {
		t.Fatalf("回读首条: %v", err)
	}
	if !bytes.Equal(ev.Raw, rawEvent("uid-4").Raw) || ev.Seq != 1 {
		t.Fatalf("首条应为 uid-4 且 seq=1: %+v", ev)
	}
}

// 快照账行读不出来（如 raw_count 无法解析）→ 该记忆 failed，不静默当成
// 「未快照」继续写一段新账：账本已不可信，继续写只会掩盖故障。
func TestSnapshotMemoriesSurfacesSnapshotStateErrors(t *testing.T) {
	e, dbPath := newTestEngine(t)
	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-1")
	seedMemoryAnchor(t, db, "mem-1", "ev-1", "uid-1", "h1", "/tmp/x.gz#1", 1, 100)

	// 用一个会让 raw_count 扫描失败的视图替代账本表。
	if _, err := db.Exec(`DROP TABLE evidence_archives`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE VIEW evidence_archives AS
		SELECT 'h1' AS archive_hash, '/tmp/x.gz' AS path, NULL AS raw_count`); err != nil {
		t.Fatal(err)
	}

	rep := mustSnapshot(t, e, []string{"mem-1"}, false, false)
	if rep.Failed != 1 || rep.Snapshotted != 0 || !strings.Contains(rep.Items[0].Error, "读快照状态失败") {
		t.Fatalf("状态读失败应计 failed: %+v", rep)
	}
}

// 参数校验与空证据记忆：没有 id 也没有 --all 才报错；空锚点是 skipped；
// all 扫描空库返回零条报告；单条记忆读失败只计 failed，不冒泡成 error。
func TestSnapshotMemoriesEmptyTargetsAndSkipped(t *testing.T) {
	e, dbPath := newTestEngine(t)

	if _, err := e.SnapshotMemories(nil, false, false); err == nil ||
		!strings.Contains(err.Error(), "快照需要记忆 id 或 --all") {
		t.Fatalf("无参数应报错，got %v", err)
	}
	if _, err := e.SnapshotMemories([]string{"  ", ""}, false, false); err == nil {
		t.Fatal("全空白 id 应报错")
	}

	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-empty")
	rep := mustSnapshot(t, e, []string{"mem-empty"}, false, false)
	if rep.Scanned != 1 || rep.Skipped != 1 || rep.Failed != 0 || rep.Items[0].Status != "skipped" {
		t.Fatalf("无证据的记忆应 skipped: %+v", rep)
	}

	empty := mustSnapshot(t, e, nil, true, false)
	if empty.Scanned != 0 || len(empty.Items) != 0 {
		t.Fatalf("全库无有证据的记忆应返回空报告: %+v", empty)
	}

	// 库已关闭：单条记忆读锚点失败 → failed 条目，整次调用仍返回 nil error。
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closed := mustSnapshot(t, e, []string{"mem-1"}, false, false)
	if closed.Failed != 1 || closed.Items[0].Status != "failed" || closed.Items[0].Error == "" {
		t.Fatalf("读锚点失败应计 failed: %+v", closed)
	}
}

// locator 为空时退回 ArchivePath#Seq；Seq<=0 时只用 ArchivePath。
func TestSnapshotMemoriesLocatorFallbacks(t *testing.T) {
	e, dbPath := newTestEngine(t)
	r1, err := e.Capture(rawEvent("uid-1"))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := e.Capture(rawEvent("uid-2"))
	if err != nil {
		t.Fatal(err)
	}
	r3, err := e.Capture(rawEvent("uid-3"))
	if err != nil {
		t.Fatal(err)
	}
	r4, err := e.Capture(rawEvent("uid-4"))
	if err != nil {
		t.Fatal(err)
	}

	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-seq")
	// 第一条正常，第二条 raw_locator 为空 → 用账行 path + seq 拼。
	seedMemoryAnchor(t, db, "mem-seq", "ev-1", "uid-1", r1.ArchiveHash, r1.RawLocator, r1.Seq, 100)
	seedMemoryAnchor(t, db, "mem-seq", "ev-2", "uid-2", r2.ArchiveHash, "", r2.Seq, 200)
	seedSnapshotMemory(t, db, "mem-noseq")
	// 第一条 raw_locator 为空且 seq=0 → 只用账行 path（单条归档可读首行）。
	seedMemoryAnchor(t, db, "mem-noseq", "ev-3", "uid-3", r3.ArchiveHash, "", 0, 100)
	seedMemoryAnchor(t, db, "mem-noseq", "ev-4", "uid-4", r4.ArchiveHash, r4.RawLocator, r4.Seq, 200)

	rep := mustSnapshot(t, e, []string{"mem-seq", "mem-noseq"}, false, false)
	if rep.Snapshotted != 2 || rep.Records != 4 || rep.Failed != 0 {
		t.Fatalf("两条记忆都应快照成功: %+v", rep)
	}
	for _, c := range []struct {
		memoryID string
		want     [][]byte
	}{
		{"mem-seq", [][]byte{rawEvent("uid-1").Raw, rawEvent("uid-2").Raw}},
		{"mem-noseq", [][]byte{rawEvent("uid-3").Raw, rawEvent("uid-4").Raw}},
	} {
		rows := loadAnchors(t, db, c.memoryID)
		for i, want := range c.want {
			ev, err := ReadArchiveRecord(rows[i].locator)
			if err != nil {
				t.Fatalf("%s 回读第 %d 条: %v", c.memoryID, i+1, err)
			}
			if !bytes.Equal(ev.Raw, want) {
				t.Fatalf("%s 第 %d 条原文不对: %q", c.memoryID, i+1, ev.Raw)
			}
		}
	}
}

// 写盘失败：failed 且锚点原样（不产生悬空），也不写账。
func TestSnapshotMemoriesWriteFailureKeepsAnchors(t *testing.T) {
	e, dbPath := newTestEngine(t)
	r1, err := e.Capture(rawEvent("uid-1"))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := e.Capture(rawEvent("uid-2"))
	if err != nil {
		t.Fatal(err)
	}
	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-1")
	seedMemoryAnchor(t, db, "mem-1", "ev-1", "uid-1", r1.ArchiveHash, r1.RawLocator, r1.Seq, 100)
	seedMemoryAnchor(t, db, "mem-1", "ev-2", "uid-2", r2.ArchiveHash, r2.RawLocator, r2.Seq, 200)
	before := loadAnchors(t, db, "mem-1")

	dir := e.ArchiveDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod 归档目录: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	rep := mustSnapshot(t, e, []string{"mem-1"}, false, false)
	if rep.Failed != 1 || rep.Snapshotted != 0 ||
		!strings.Contains(rep.Items[0].Error, "写快照段失败") {
		t.Fatalf("写盘失败应计 failed: %+v", rep)
	}
	after := loadAnchors(t, db, "mem-1")
	for i := range before {
		if after[i] != before[i] {
			t.Fatalf("写盘失败不得改锚点: before=%+v after=%+v", before, after)
		}
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM evidence_archives WHERE source_id = ?`,
		store.SnapshotSourceID("mem-1")); n != 0 {
		t.Fatalf("写盘失败不应写账")
	}
}

// 写账失败：事务回滚、锚点原样；已落的新段成为「账本外残段」。
func TestSnapshotMemoriesCommitFailureLeavesOrphanSegment(t *testing.T) {
	e, dbPath := newTestEngine(t)
	r1, err := e.Capture(rawEvent("uid-1"))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := e.Capture(rawEvent("uid-2"))
	if err != nil {
		t.Fatal(err)
	}
	db := openSnapshotDB(t, dbPath)
	seedSnapshotMemory(t, db, "mem-1")
	seedMemoryAnchor(t, db, "mem-1", "ev-1", "uid-1", r1.ArchiveHash, r1.RawLocator, r1.Seq, 100)
	seedMemoryAnchor(t, db, "mem-1", "ev-2", "uid-2", r2.ArchiveHash, r2.RawLocator, r2.Seq, 200)
	before := loadAnchors(t, db, "mem-1")
	files := archiveFileCount(t, e.ArchiveDir())

	if _, err := db.Exec(`CREATE TRIGGER block_snapshot_source BEFORE INSERT ON evidence_sources
		BEGIN SELECT RAISE(ABORT, 'blocked'); END`); err != nil {
		t.Fatalf("建触发器: %v", err)
	}

	rep := mustSnapshot(t, e, []string{"mem-1"}, false, false)
	if rep.Failed != 1 || !strings.Contains(rep.Items[0].Error, "写快照账失败") {
		t.Fatalf("写账失败应计 failed: %+v", rep)
	}
	after := loadAnchors(t, db, "mem-1")
	for i := range before {
		if after[i] != before[i] {
			t.Fatalf("写账失败不得改锚点: before=%+v after=%+v", before, after)
		}
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM evidence_archives WHERE source_id = ?`,
		store.SnapshotSourceID("mem-1")); n != 0 {
		t.Fatalf("事务回滚后不应有快照账行")
	}
	if got := archiveFileCount(t, e.ArchiveDir()); got != files+1 {
		t.Fatalf("写账失败应留下 1 个账本外残段: before=%d after=%d", files, got)
	}
}
