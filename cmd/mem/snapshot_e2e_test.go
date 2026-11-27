package main

// 记忆证据快照的端到端验收（docs/superpowers/plans/2026-11-27-memory-snapshot-impl.md §5）。
//
// 这里不只依赖 internal/evidence 的库函数断言，而是用真实 CLI 入口
// （cmdRepairSnapshot / cmdMaintain / cmdGC / cmdAudit / cmdForget / cmdStats）
// 串完整生命周期：真实 Capture 落归档 → 快照复制 → 观测与旧采集段按龄回收 →
// 从锚点读回原文 → 幂等 → 维护阶段 → 积压口径 → forget 后回收快照段。
//
// 命名漂移说明：验收计划第 1 条写的是 `mem measure --read-ref`，但当前 CLI
// 没有 measure 子命令；归档回读的生产入口是 `mem audit --read-ref`
// （cmdAudit，readref_test.go 已把它认定为唯一生产回读路径）。本用例走后者，
// 不另开测试专用读路径。
//
// 「口径」场景排在 forget 之前：forget 之后 memsnap 合成源已被清掉，
// 再测「不因 memsnap 升高」就没有被测量对象了。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/evidence"
	"github.com/v2camp/v2mem/internal/store"
)

// snapshotE2EReport 是 cmdRepairSnapshot --json 的最小解析结构。
type snapshotE2EReport struct {
	Scanned     int  `json:"scanned"`
	Snapshotted int  `json:"snapshotted"`
	Pending     int  `json:"pending"`
	Skipped     int  `json:"skipped"`
	Failed      int  `json:"failed"`
	Records     int  `json:"records"`
	DryRun      bool `json:"dry_run"`
	Items       []struct {
		MemoryID string `json:"memory_id"`
		Status   string `json:"status"`
		Records  int    `json:"records"`
		Error    string `json:"error"`
	} `json:"items"`
}

type maintainE2EReport struct {
	Stages []struct {
		Name   string         `json:"name"`
		Status string         `json:"status"`
		Counts map[string]int `json:"counts"`
	} `json:"stages"`
}

type statsE2EReport struct {
	Backlog struct {
		EvidenceBacklogSources int `json:"evidence_backlog_sources"`
	} `json:"backlog"`
}

type evidenceGCE2EResult struct {
	Segments  int `json:"segments"`
	RawEvents int `json:"raw_events"`
	Sources   int `json:"sources"`
	Failed    int `json:"failed"`
}

type anchorE2E struct {
	EvidenceID string
	EventUID   string
	Hash       string
	Locator    string
	Seq        int
}

type snapshotE2EFixture struct {
	db             string
	st             *store.Store
	archDir        string
	memID          string
	refs           []evidence.Ref
	rawByUID       map[string][]byte
	originalHashes []string
	snapshotHash   string
	snapshotPath   string
	backlogBefore  int
}

// newSnapshotE2EFixture 用真实捕获链路造 3 条归档证据，并把它们挂到一条记忆上。
//
// memory_evidence 的 evidence_id 来自 observations.id（Capture 生成的真实值），
// event_uid / archive_hash / raw_locator / seq 全部取自 Capture 返回的 Ref，
// 不用空 id 或假 locator —— 否则快照会退化成「能跑通但没验到真实链路」。
func newSnapshotE2EFixture(t *testing.T) *snapshotE2EFixture {
	t.Helper()
	db := testDB(t)
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("打开库: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ev := evidence.New(st)

	fx := &snapshotE2EFixture{
		db:       db,
		st:       st,
		archDir:  ev.ArchiveDir(),
		rawByUID: make(map[string][]byte, 3),
	}
	base := time.Now().Add(-2 * time.Second).UnixNano()
	uids := []string{"e2e-u1", "e2e-u2", "e2e-u3"}
	for i, uid := range uids {
		raw := []byte(fmt.Sprintf("原始字节，事件 %s：观测与旧采集段回收后仍须读回。", uid))
		ref, err := ev.Capture(evidence.RawEvent{
			EventUID:     uid,
			SourceID:     "e2e-src",
			OccurredAtNS: base + int64(i)*int64(time.Millisecond),
			SessionID:    "e2e-sess",
			Project:      "e2e-proj",
			Harness:      "workbuddy",
			EventType:    "user-prompt",
			Raw:          raw,
		})
		if err != nil {
			t.Fatalf("Capture(%s): %v", uid, err)
		}
		fx.rawByUID[uid] = raw
		fx.originalHashes = append(fx.originalHashes, ref.ArchiveHash)
		fx.refs = append(fx.refs, ref)
	}

	added, err := st.Add(store.AddInput{
		Content: "快照验收记忆：三条真实归档证据挂锚点",
		Kind:    "fact",
		Project: "e2e-proj",
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	fx.memID = added.ID
	for _, ref := range fx.refs {
		var evidenceID string
		if err := st.DB().QueryRow(
			`SELECT id FROM observations WHERE event_uid = ?`, ref.EventUID).Scan(&evidenceID); err != nil {
			t.Fatalf("读证据 %s 的 observations.id: %v", ref.EventUID, err)
		}
		if _, err := st.DB().Exec(`INSERT INTO memory_evidence(
			memory_id, evidence_id, event_uid, archive_hash, raw_locator, grade, seq, occurred_at_ns, created_at
		) VALUES (?, ?, ?, ?, ?, 'A', ?, ?, ?)`,
			fx.memID, evidenceID, ref.EventUID, ref.ArchiveHash, ref.RawLocator,
			ref.Seq, ref.OccurredAtNS, time.Now().Unix()); err != nil {
			t.Fatalf("插入锚点 %s: %v", ref.EventUID, err)
		}
	}

	// 采集源在真实链路里会被 maintain 消费；这里把游标推到 last_seq，
	// 让基线积压为 0。快照后若合成源被误计入积压，会立刻从 0 变 1——
	// 比「两条未消费源相减」更敏感，也不会受 GC 是否清掉空源影响。
	if _, err := st.DB().Exec(
		`UPDATE evidence_sources SET cursor_seq = last_seq WHERE id = 'e2e-src'`); err != nil {
		t.Fatalf("推进采集源游标: %v", err)
	}

	bl, err := st.Backlog(time.Now().Unix())
	if err != nil {
		t.Fatalf("读基线积压: %v", err)
	}
	fx.backlogBefore = bl.EvidenceBacklogSources
	return fx
}

func archiveFileNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读归档目录 %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		names = append(names, ent.Name())
	}
	return names
}

func countSQL(t *testing.T, st *store.Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("计数 %q: %v", query, err)
	}
	return n
}

func loadAnchorsE2E(t *testing.T, st *store.Store, memoryID string) []anchorE2E {
	t.Helper()
	rows, err := st.DB().Query(`SELECT evidence_id, event_uid, archive_hash, raw_locator, seq
		FROM memory_evidence WHERE memory_id = ? ORDER BY seq, evidence_id`, memoryID)
	if err != nil {
		t.Fatalf("读锚点: %v", err)
	}
	defer rows.Close()
	var out []anchorE2E
	for rows.Next() {
		var a anchorE2E
		if err := rows.Scan(&a.EvidenceID, &a.EventUID, &a.Hash, &a.Locator, &a.Seq); err != nil {
			t.Fatalf("scan 锚点: %v", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历锚点: %v", err)
	}
	return out
}

func anchorFingerprint(anchors []anchorE2E) string {
	var parts []string
	for _, a := range anchors {
		parts = append(parts, fmt.Sprintf("%s|%s|%s|%s|%d",
			a.EvidenceID, a.EventUID, a.Hash, a.Locator, a.Seq))
	}
	return strings.Join(parts, "\n")
}

func locatorPathE2E(locator string) string {
	if i := strings.LastIndex(locator, "#"); i >= 0 {
		return locator[:i]
	}
	return locator
}

func decodeJSONE2E(t *testing.T, out string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), v); err != nil {
		t.Fatalf("解析 JSON 失败: %v\n输出:\n%s", err, out)
	}
}

// TestSnapshotE2E 是五个场景的顺序验收。子测试共用同一份库与记忆：
// 快照的幂等、回收与 forget 都依赖上一阶段留下的真实状态，拆成独立库会丢掉
// 「快照段在观测/旧段回收后仍然可读」这条最关键的因果链。
func TestSnapshotE2E(t *testing.T) {
	fx := newSnapshotE2EFixture(t)

	steps := []struct {
		name string
		run  func(t *testing.T)
	}{
		{"1_原文可读", func(t *testing.T) { snapshotE2EReadable(t, fx) }},
		{"2_幂等", func(t *testing.T) { snapshotE2EIdempotent(t, fx) }},
		{"3_维护阶段", func(t *testing.T) { snapshotE2EMaintain(t, fx) }},
		{"4_口径", func(t *testing.T) { snapshotE2EBacklog(t, fx) }},
		{"5_forget回收", func(t *testing.T) { snapshotE2EForget(t, fx) }},
	}
	for _, step := range steps {
		// 前一步失败后状态已不可信，停止后续子测试，避免级联误报。
		if !t.Run(step.name, step.run) {
			t.FailNow()
		}
	}
}

// snapshotE2EReadable 覆盖验收 1：真实 Capture → dry-run 零写 → 快照 →
// 观测与旧采集段按 30 天回收 → 从 memory_evidence 的 locator/hash 读回原字节。
func snapshotE2EReadable(t *testing.T, fx *snapshotE2EFixture) {
	filesBefore := archiveFileNames(t, fx.archDir)
	ledgerBefore := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_archives`)
	anchorsBefore := loadAnchorsE2E(t, fx.st, fx.memID)
	if len(anchorsBefore) != 3 {
		t.Fatalf("造数应有 3 条锚点，got %d", len(anchorsBefore))
	}

	// dry-run：待快照 1 条，且归档文件、账行、锚点一个都不能动。
	dryOut, err := captureStdout(t, func() error {
		return cmdRepairSnapshot([]string{"--db", fx.db, "--dry-run", "--json"})
	})
	if err != nil {
		t.Fatalf("repair snapshot --dry-run: %v", err)
	}
	var dry snapshotE2EReport
	decodeJSONE2E(t, dryOut, &dry)
	if !dry.DryRun || dry.Pending != 1 || dry.Snapshotted != 0 || dry.Records != 0 || dry.Failed != 0 {
		t.Fatalf("dry-run 计数不对: %+v", dry)
	}
	if len(dry.Items) != 1 || dry.Items[0].Status != "pending" {
		t.Fatalf("dry-run 应报告 1 条 pending: %+v", dry.Items)
	}
	if got := archiveFileNames(t, fx.archDir); len(got) != len(filesBefore) {
		t.Fatalf("dry-run 不得写归档文件：前 %d 后 %d", len(filesBefore), len(got))
	}
	if got := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_archives`); got != ledgerBefore {
		t.Fatalf("dry-run 不得写账：前 %d 后 %d", ledgerBefore, got)
	}
	if got := anchorFingerprint(loadAnchorsE2E(t, fx.st, fx.memID)); got != anchorFingerprint(anchorsBefore) {
		t.Fatalf("dry-run 不得改锚点")
	}

	// 真实执行：3 条锚点复制成一段快照，全部改写到这一段。
	snapOut, err := captureStdout(t, func() error {
		return cmdRepairSnapshot([]string{"--db", fx.db, "--json"})
	})
	if err != nil {
		t.Fatalf("repair snapshot: %v", err)
	}
	var snap snapshotE2EReport
	decodeJSONE2E(t, snapOut, &snap)
	if snap.Scanned != 1 || snap.Snapshotted != 1 || snap.Records != 3 ||
		snap.Pending != 0 || snap.Skipped != 0 || snap.Failed != 0 {
		t.Fatalf("快照报告不对: %+v", snap)
	}
	if got := archiveFileNames(t, fx.archDir); len(got) != len(filesBefore)+1 {
		t.Fatalf("应新增 1 个快照段：前 %d 后 %d", len(filesBefore), len(got))
	}
	if got := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_archives`); got != ledgerBefore+1 {
		t.Fatalf("应新增 1 行快照账：前 %d 后 %d", ledgerBefore, got)
	}
	anchors := loadAnchorsE2E(t, fx.st, fx.memID)
	if len(anchors) != 3 {
		t.Fatalf("快照后锚点行数不应变化，got %d", len(anchors))
	}
	fx.snapshotHash = anchors[0].Hash
	fx.snapshotPath = locatorPathE2E(anchors[0].Locator)
	for i, a := range anchors {
		if a.Hash != fx.snapshotHash || a.Hash == "" {
			t.Fatalf("第 %d 条锚点未指向统一快照段: %+v", i+1, a)
		}
		if a.Seq != i+1 {
			t.Fatalf("第 %d 条锚点 seq 应为 %d，got %d", i+1, i+1, a.Seq)
		}
		if want := fmt.Sprintf("%s#%d", fx.snapshotPath, i+1); a.Locator != want {
			t.Fatalf("第 %d 条 locator 应为 %s，got %s", i+1, want, a.Locator)
		}
	}
	for _, old := range fx.originalHashes {
		if old == fx.snapshotHash {
			t.Fatalf("快照必须新建段，不能复用旧采集段 %s", old)
		}
	}
	var byteSize int64
	if err := fx.st.DB().QueryRow(
		`SELECT byte_size FROM evidence_archives WHERE archive_hash = ?`, fx.snapshotHash).
		Scan(&byteSize); err != nil {
		t.Fatalf("读快照段 byte_size: %v", err)
	}
	if byteSize <= 0 {
		t.Fatalf("快照段 byte_size 应大于 0")
	}

	// 观测与旧采集段回拨 31 天：模拟 30 天窗口已过。
	old := time.Now().Add(-31 * 24 * time.Hour).Unix()
	res, err := fx.st.DB().Exec(`UPDATE observations SET created_at = ?`, old)
	if err != nil {
		t.Fatalf("回拨 observations: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 3 {
		t.Fatalf("应回拨 3 条观测，got %d", n)
	}
	res, err = fx.st.DB().Exec(`UPDATE evidence_archives SET created_at = ?
		WHERE archive_hash IN (?, ?, ?)`, old, fx.originalHashes[0], fx.originalHashes[1], fx.originalHashes[2])
	if err != nil {
		t.Fatalf("回拨旧归档段: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 3 {
		t.Fatalf("应回拨 3 段旧归档，got %d", n)
	}

	// 真实 GC：观测按龄归零，旧采集段成为无引用孤儿被回收；快照段留在盘上。
	gcOut, err := captureStdout(t, func() error {
		return cmdGC([]string{
			"--db", fx.db, "--obs", "--evidence", "--no-backup",
			"--max-age", "720h", "--evidence-grace", "0s",
		})
	})
	if err != nil {
		t.Fatalf("gc --obs --evidence: %v", err)
	}
	if !strings.Contains(gcOut, "已回收观测 3") {
		t.Fatalf("应回收 3 条观测，输出:\n%s", gcOut)
	}
	if !strings.Contains(gcOut, "已回收归档段 3") {
		t.Fatalf("应回收 3 段旧采集归档，输出:\n%s", gcOut)
	}
	files := archiveFileNames(t, fx.archDir)
	if len(files) != 1 || files[0] != fx.snapshotHash+".jsonl.gz" {
		t.Fatalf("归档目录应只剩快照段 %s.jsonl.gz，got %v", fx.snapshotHash, files)
	}
	if got := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_archives`); got != 1 {
		t.Fatalf("账本应只剩快照账 1 行，got %d", got)
	}

	// 从 memory_evidence 的真实 locator/hash 回读：CLI 生产入口 + 库层字节比对。
	anchors = loadAnchorsE2E(t, fx.st, fx.memID)
	for _, a := range anchors {
		out, err := captureStdout(t, func() error {
			return cmdAudit([]string{"--db", fx.db, "--read-ref", a.Locator, "--hash", a.Hash})
		})
		if err != nil {
			t.Fatalf("cmdAudit --read-ref %s: %v", a.Locator, err)
		}
		if !strings.Contains(out, "校验通过") {
			t.Fatalf("回读输出未报告校验通过:\n%s", out)
		}
		ev, err := evidence.ReadArchiveRecord(a.Locator)
		if err != nil {
			t.Fatalf("ReadArchiveRecord(%s): %v", a.Locator, err)
		}
		want := fx.rawByUID[a.EventUID]
		if !bytes.Equal(ev.Raw, want) {
			t.Fatalf("事件 %s 原文不一致:\n got %q\nwant %q", a.EventUID, ev.Raw, want)
		}
	}
}

// snapshotE2EIdempotent 覆盖验收 2：重复 repair snapshot 必须 skipped，
// 且归档文件数、账行数、锚点一个都不变。
func snapshotE2EIdempotent(t *testing.T, fx *snapshotE2EFixture) {
	filesBefore := archiveFileNames(t, fx.archDir)
	ledgerBefore := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_archives`)
	sourceBefore := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_sources WHERE id LIKE 'memsnap:%'`)
	fingerprintBefore := anchorFingerprint(loadAnchorsE2E(t, fx.st, fx.memID))

	out, err := captureStdout(t, func() error {
		return cmdRepairSnapshot([]string{"--db", fx.db, "--json"})
	})
	if err != nil {
		t.Fatalf("第二次 repair snapshot: %v", err)
	}
	var rep snapshotE2EReport
	decodeJSONE2E(t, out, &rep)
	if rep.Scanned != 1 || rep.Skipped != 1 || rep.Snapshotted != 0 || rep.Pending != 0 || rep.Failed != 0 {
		t.Fatalf("已快照记忆应 skipped=1/snapshotted=0: %+v", rep)
	}
	if got := archiveFileNames(t, fx.archDir); len(got) != len(filesBefore) {
		t.Fatalf("幂等轮不得新增归档文件：前 %d 后 %d", len(filesBefore), len(got))
	}
	if got := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_archives`); got != ledgerBefore {
		t.Fatalf("幂等轮不得新增账行：前 %d 后 %d", ledgerBefore, got)
	}
	if got := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_sources WHERE id LIKE 'memsnap:%'`); got != sourceBefore {
		t.Fatalf("幂等轮不得新增合成源：前 %d 后 %d", sourceBefore, got)
	}
	if got := anchorFingerprint(loadAnchorsE2E(t, fx.st, fx.memID)); got != fingerprintBefore {
		t.Fatalf("幂等轮不得改锚点")
	}
}

// snapshotE2EMaintain 覆盖验收 3：maintain --stage=snapshot 在已快照库上
// 返回 ok/skipped，不再写新段；dry-run 也不写。
//
// 不用 --stage=all：proposal 仍会读 model.json，测试机不保证有模型配置，
// 会把「快照阶段没问题」误报成「维护失败」。阶段本身已由 --stage=snapshot 单跑覆盖。
func snapshotE2EMaintain(t *testing.T, fx *snapshotE2EFixture) {
	filesBefore := archiveFileNames(t, fx.archDir)
	ledgerBefore := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_archives`)

	out, err := captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", fx.db, "--stage", "snapshot", "--json"})
	})
	if err != nil {
		t.Fatalf("maintain --stage snapshot: %v", err)
	}
	var rep maintainE2EReport
	decodeJSONE2E(t, out, &rep)
	if len(rep.Stages) != 1 {
		t.Fatalf("应只跑 snapshot 一个阶段: %+v", rep.Stages)
	}
	st := rep.Stages[0]
	if st.Name != "snapshot" || (st.Status != "ok" && st.Status != "skipped") {
		t.Fatalf("snapshot 阶段应 ok/skipped，got %+v", st)
	}
	if st.Counts["snapshotted"] != 0 || st.Counts["skipped"] != 1 {
		t.Fatalf("已快照库不应再写新段: %+v", st.Counts)
	}
	if got := archiveFileNames(t, fx.archDir); len(got) != len(filesBefore) {
		t.Fatalf("maintain 不得新增归档文件：前 %d 后 %d", len(filesBefore), len(got))
	}
	if got := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_archives`); got != ledgerBefore {
		t.Fatalf("maintain 不得新增账行：前 %d 后 %d", ledgerBefore, got)
	}

	// dry-run 同口径：识别为已收敛，不落盘。
	dryOut, err := captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", fx.db, "--stage", "snapshot", "--dry-run", "--json"})
	})
	if err != nil {
		t.Fatalf("maintain --stage snapshot --dry-run: %v", err)
	}
	var dry maintainE2EReport
	decodeJSONE2E(t, dryOut, &dry)
	if len(dry.Stages) != 1 || dry.Stages[0].Counts["snapshotted"] != 0 {
		t.Fatalf("dry-run 不应报告新快照: %+v", dry.Stages)
	}
	if got := archiveFileNames(t, fx.archDir); len(got) != len(filesBefore) {
		t.Fatalf("dry-run 不得新增归档文件：前 %d 后 %d", len(filesBefore), len(got))
	}
}

// snapshotE2EBacklog 覆盖验收 5（必须趁 memsnap 还在时测）：
// cmdStats --json 的 evidence_backlog_sources 不因合成源升高，
// 合成源自身 cursor_seq == last_seq，不参与 Bundle。
func snapshotE2EBacklog(t *testing.T, fx *snapshotE2EFixture) {
	out, err := captureStdout(t, func() error {
		return cmdStats([]string{"--db", fx.db, "--json"})
	})
	if err != nil {
		t.Fatalf("stats --json: %v", err)
	}
	var sv statsE2EReport
	decodeJSONE2E(t, out, &sv)
	if fx.backlogBefore != 0 {
		t.Fatalf("造数基线积压应为 0（采集源已消费），got %d", fx.backlogBefore)
	}
	if sv.Backlog.EvidenceBacklogSources != fx.backlogBefore {
		t.Fatalf("快照把未消费证据源从 %d 抬到了 %d（合成源不应进积压）",
			fx.backlogBefore, sv.Backlog.EvidenceBacklogSources)
	}

	sourceID := store.SnapshotSourceID(fx.memID)
	var lastSeq, cursorSeq int
	if err := fx.st.DB().QueryRow(
		`SELECT last_seq, cursor_seq FROM evidence_sources WHERE id = ?`, sourceID).
		Scan(&lastSeq, &cursorSeq); err != nil {
		t.Fatalf("读合成源水位: %v", err)
	}
	if lastSeq != 3 || cursorSeq != lastSeq {
		t.Fatalf("合成源水位应 cursor=last=3，got last=%d cursor=%d", lastSeq, cursorSeq)
	}
	if n := countSQL(t, fx.st,
		`SELECT COUNT(*) FROM evidence_sources WHERE id LIKE 'memsnap:%' AND last_seq > cursor_seq`); n != 0 {
		t.Fatalf("memsnap 合成源不应出现在未消费集合，got %d", n)
	}
}

// snapshotE2EForget 覆盖验收 4：forget → GC 后快照段文件、账行、
// memsnap: 合成源全部消失（空源只在 updated_at 早于 cutoff 时才清，这里把时间回拨）。
func snapshotE2EForget(t *testing.T, fx *snapshotE2EFixture) {
	sourceID := store.SnapshotSourceID(fx.memID)
	if got := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_archives WHERE source_id = ?`, sourceID); got != 1 {
		t.Fatalf("forget 前快照账应为 1 行，got %d", got)
	}
	if _, err := os.Stat(fx.snapshotPath); err != nil {
		t.Fatalf("forget 前快照段应存在: %v", err)
	}

	out, err := captureStdout(t, func() error {
		return cmdForget([]string{"--db", fx.db, fx.memID})
	})
	if err != nil {
		t.Fatalf("forget: %v", err)
	}
	if !strings.Contains(out, "已删除") {
		t.Fatalf("forget 输出异常:\n%s", out)
	}
	if got := countSQL(t, fx.st, `SELECT COUNT(*) FROM memories WHERE id = ?`, fx.memID); got != 0 {
		t.Fatalf("记忆应被删除，got %d", got)
	}
	// 外键级联：锚点随记忆一起消失，快照段暂时成为无引用段（等 GC 回收）。
	if got := countSQL(t, fx.st, `SELECT COUNT(*) FROM memory_evidence WHERE memory_id = ?`, fx.memID); got != 0 {
		t.Fatalf("锚点应随记忆级联删除，got %d", got)
	}
	if _, err := os.Stat(fx.snapshotPath); err != nil {
		t.Fatalf("GC 前快照段文件应仍在盘上: %v", err)
	}

	// GC 的 cutoff=now，快照是刚写的；把账行与合成源的更新时间回拨到窗口外，
	// 等价于「这条记忆已经忘了 30 天」。否则同秒内 created_at < now 不成立，
	// 回收会假失败。
	old := time.Now().Add(-31 * 24 * time.Hour).Unix()
	if _, err := fx.st.DB().Exec(
		`UPDATE evidence_archives SET created_at = ? WHERE source_id = ?`, old, sourceID); err != nil {
		t.Fatalf("回拨快照账行: %v", err)
	}
	if _, err := fx.st.DB().Exec(
		`UPDATE evidence_sources SET updated_at = ? WHERE id = ?`, old, sourceID); err != nil {
		t.Fatalf("回拨合成源: %v", err)
	}

	gcOut, err := captureStdout(t, func() error {
		return cmdGC([]string{"--db", fx.db, "--evidence", "--no-backup", "--evidence-grace", "0s", "--json"})
	})
	if err != nil {
		t.Fatalf("gc --evidence: %v", err)
	}
	var gcr evidenceGCE2EResult
	decodeJSONE2E(t, gcOut, &gcr)
	if gcr.Segments != 1 || gcr.RawEvents != 3 || gcr.Failed != 0 {
		t.Fatalf("应回收 1 段 3 条原始事件且零失败，got %+v", gcr)
	}
	if gcr.Sources < 1 {
		t.Fatalf("memsnap 空转合成源应在这一轮被清掉，got sources=%d", gcr.Sources)
	}
	if got := archiveFileNames(t, fx.archDir); len(got) != 0 {
		t.Fatalf("快照段文件应被回收，归档目录还剩 %v", got)
	}
	if got := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_archives WHERE source_id = ?`, sourceID); got != 0 {
		t.Fatalf("快照账行应被删除，got %d", got)
	}
	if got := countSQL(t, fx.st, `SELECT COUNT(*) FROM evidence_sources WHERE id = ?`, sourceID); got != 0 {
		t.Fatalf("memsnap 合成源应被清掉，got %d", got)
	}
}
