package main

// mem repair evidence / snapshot 的命令面测试：单条 / 批量 / 全量 / 预演，
// 以及「少于 100 条直接全量」的默认行为。

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/evidence"
	"github.com/v2camp/v2mem/internal/store"
)

func newRepairDB(t *testing.T) (string, *store.Store) {
	t.Helper()
	db := t.TempDir() + "/mem.db"
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return db, st
}

// seedRepairableMemory 造一条「缺证据但补得回来」的记忆：
// 真观测存在，候选只写 obs_ids_json（模拟规则蒸馏路径的历史形态）。
func seedRepairableMemory(t *testing.T, st *store.Store, uid string) (memID, candID string) {
	t.Helper()
	rec, _, err := st.CaptureEvidence(store.EvidenceCaptureInput{
		EventUID: uid, SourceID: "src-p", SourceKind: "hook",
		ArchiveHash: "ah-" + uid, ArchivePath: "/tmp/" + uid + ".gz",
		SessionID: "s", Project: "p", EventType: "stop",
		Summary: "证据 " + uid, OccurredAtNS: time.Now().UnixNano(),
	})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	added, err := st.Add(store.AddInput{Content: "记忆 " + uid, Project: "p", Kind: "fact"})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	memID = added.ID
	candID = "cand-" + uid
	if _, err := st.DB().Exec(`INSERT INTO candidates(
		id, session_id, project, kind, content, content_hash, status, source,
		created_at, memory_id, obs_ids_json
	) VALUES (?, 's', 'p', 'fact', ?, ?, 'accepted', 'distill', ?, ?, ?)`,
		candID, "记忆 "+uid, "h-"+uid, time.Now().Unix(), memID,
		`["`+rec.ID+`"]`); err != nil {
		t.Fatalf("insert candidate: %v", err)
	}
	return memID, candID
}

func TestRepairCLIHelpAndUnknown(t *testing.T) {
	if err := cmdRepair(nil); err == nil {
		t.Fatal("缺少子命令应报错")
	}
	if err := cmdRepair([]string{"nope"}); err == nil {
		t.Fatal("未知子命令应报错")
	}
	out, err := captureStdout(t, func() error { return cmdRepair([]string{"help"}) })
	if err != nil || !strings.Contains(out, "evidence") || !strings.Contains(out, "snapshot") ||
		!strings.Contains(out, "100") {
		t.Fatalf("help 应说明 evidence/snapshot 与 100 条阈值，got %q err=%v", out, err)
	}
}

// 少于阈值时无参数直接全量，且预演不写库。
func TestRepairEvidenceDefaultAllAndDryRun(t *testing.T) {
	db, st := newRepairDB(t)
	memID, _ := seedRepairableMemory(t, st, "u1")

	out, err := captureStdout(t, func() error {
		return cmdRepairEvidence([]string{"--db", db, "--dry-run"})
	})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if !strings.Contains(out, "按全量执行") || !strings.Contains(out, "待修复 1") {
		t.Fatalf("预演应识别出 1 条待修复，got %q", out)
	}
	var have int
	if err := st.DB().QueryRow(
		`SELECT COUNT(*) FROM memory_evidence WHERE memory_id = ?`, memID).Scan(&have); err != nil {
		t.Fatal(err)
	}
	if have != 0 {
		t.Fatalf("预演不得写库，got %d 条证据", have)
	}

	out, err = captureStdout(t, func() error {
		return cmdRepairEvidence([]string{"--db", db})
	})
	if err != nil {
		t.Fatalf("全量修复: %v", err)
	}
	if !strings.Contains(out, "修复 1 条") || !strings.Contains(out, "新增 1 条证据") {
		t.Fatalf("应修复 1 条，got %q", out)
	}
}

func TestRepairEvidenceJSONAndSingleID(t *testing.T) {
	db, st := newRepairDB(t)
	memID, _ := seedRepairableMemory(t, st, "u2")

	out, err := captureStdout(t, func() error {
		return cmdRepairEvidence([]string{memID[:8], "--db", db, "--json"})
	})
	if err != nil {
		t.Fatalf("单条: %v", err)
	}
	var rep store.MemoryRepairReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("输出应是纯 JSON: %v\n%s", err, out)
	}
	if rep.Scanned != 1 || rep.Repaired != 1 || rep.AddedEvidence != 1 {
		t.Fatalf("单条修复结果不对: %+v", rep)
	}

	// 已修过的再跑幂等：不新增，计入 skipped。
	out, err = captureStdout(t, func() error {
		return cmdRepairEvidence([]string{"--db", db, "--all", "--json"})
	})
	if err != nil {
		t.Fatalf("幂等重跑: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if rep.Repaired != 0 || rep.Skipped != 1 {
		t.Fatalf("重跑应全部跳过，got %+v", rep)
	}
}

func TestRepairEvidenceRejectsAllWithIDs(t *testing.T) {
	db, _ := newRepairDB(t)
	if err := cmdRepairEvidence([]string{"abc", "--all", "--db", db}); err == nil {
		t.Fatal("--all 与具体 id 互斥")
	}
	if err := cmdRepairEvidence([]string{"no-such-memory", "--db", db}); err == nil {
		t.Fatal("不存在的 id 应报错")
	}
}

// renderRepairReport 的分支渲染（pending / repaired / failed）。
func TestRenderRepairReportBranches(t *testing.T) {
	rep := &store.MemoryRepairReport{
		Scanned: 3, Repaired: 1, Skipped: 1, Failed: 1, AddedEvidence: 2,
		Items: []store.MemoryRepairItem{
			{MemoryID: "aaaaaaaa1111", Status: "repaired", AddedEvidence: 2},
			{MemoryID: "bbbbbbbb2222", Status: "pending"},
			{MemoryID: "cccccccc3333", Status: "failed", Error: "boom"},
		},
	}
	out, err := captureStdout(t, func() error { return renderRepairReport(rep, false, false) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"修复 1 条", "+2 条证据", "失败: boom"} {
		if !strings.Contains(out, want) {
			t.Fatalf("执行态输出缺少 %q:\n%s", want, out)
		}
	}
	out, err = captureStdout(t, func() error { return renderRepairReport(rep, false, true) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "待修复 1 条") || !strings.Contains(out, "预演") {
		t.Fatalf("预演输出不对:\n%s", out)
	}
}

// ---------- mem repair snapshot ----------

// seedSnapshotMemory 造一条「证据可回读」的记忆：gzip JSONL + 归档账 + 锚点。
// 快照引擎按 raw_locator 回读原文并用整文件 hash 校验，因此文件 hash 必须
// 与 evidence_archives.archive_hash 一致——直接写 SQL 造账也要写真实文件。
func seedSnapshotMemory(t *testing.T, db string, st *store.Store, uid string) (memID, hash string) {
	t.Helper()
	added, err := st.Add(store.AddInput{Content: "快照记忆 " + uid, Project: "p", Kind: "fact"})
	if err != nil {
		t.Fatalf("add memory: %v", err)
	}
	memID = added.ID

	archiveDir := filepath.Join(filepath.Dir(db), "evidence", "archives")
	if err := os.MkdirAll(archiveDir, 0o700); err != nil {
		t.Fatalf("mkdir archives: %v", err)
	}
	path := filepath.Join(archiveDir, "seed-"+uid+".jsonl.gz")
	payload, err := json.Marshal(map[string]any{
		"v": 1, "event_uid": uid, "source_id": "src-snap", "generation": 1, "seq": 1,
		"occurred_at_ns": time.Now().UnixNano(), "session_id": "s", "project": "p",
		"event_type": "stop", "proposal_eligible": true, "raw": []byte("原始字节 " + uid),
	})
	if err != nil {
		t.Fatalf("marshal segment: %v", err)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Header.ModTime = time.Time{}
	zw.Header.OS = 255
	if _, err := zw.Write(payload); err != nil {
		t.Fatalf("write gzip: %v", err)
	}
	if _, err := zw.Write([]byte("\n")); err != nil {
		t.Fatalf("write gzip newline: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	data := buf.Bytes()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write archive: %v", err)
	}
	sum := sha256.Sum256(data)
	hash = hex.EncodeToString(sum[:])
	now := time.Now().Unix()

	if _, err := st.DB().Exec(`INSERT OR IGNORE INTO evidence_sources(
		id, kind, locator, generation, status, last_seq, cursor_seq, source_tip, created_at, updated_at
	) VALUES ('src-snap', 'hook', '', 1, 'active', 1, 1, '', ?, ?)`, now, now); err != nil {
		t.Fatalf("insert evidence_sources: %v", err)
	}
	if _, err := st.DB().Exec(`INSERT INTO evidence_archives(
		archive_hash, source_id, generation, from_seq, to_seq, raw_count, byte_size,
		path, raw_hash_concat, created_at
	) VALUES (?, 'src-snap', 1, 1, 1, 1, ?, ?, ?, ?)`,
		hash, int64(len(data)), path, "concat-"+uid, now); err != nil {
		t.Fatalf("insert evidence_archives: %v", err)
	}
	if _, err := st.DB().Exec(`INSERT INTO memory_evidence(
		memory_id, evidence_id, event_uid, archive_hash, raw_locator, grade, seq, occurred_at_ns, created_at
	) VALUES (?, ?, ?, ?, ?, 'C', 1, ?, ?)`,
		memID, "ev-"+uid, uid, hash, path+"#1", time.Now().UnixNano(), now); err != nil {
		t.Fatalf("insert memory_evidence: %v", err)
	}
	return memID, hash
}

func snapshotAnchorHash(t *testing.T, st *store.Store, memID string) string {
	t.Helper()
	var hash string
	if err := st.DB().QueryRow(
		`SELECT archive_hash FROM memory_evidence WHERE memory_id = ?`, memID).Scan(&hash); err != nil {
		t.Fatalf("读锚点: %v", err)
	}
	return hash
}

// 预演只识别待快照、不改锚点；随后无参数（少于 100 条）按全量执行。
func TestRepairSnapshotDryRunThenDefaultAll(t *testing.T) {
	db, st := newRepairDB(t)
	memID, before := seedSnapshotMemory(t, db, st, "snap-1")

	out, err := captureStdout(t, func() error {
		return cmdRepairSnapshot([]string{"--db", db, "--dry-run"})
	})
	if err != nil {
		t.Fatalf("snapshot dry-run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "预演（不写库）") || !strings.Contains(out, "待快照 1") ||
		!strings.Contains(out, "待快照\n") {
		t.Fatalf("预演应识别出 1 条待快照，got %q", out)
	}
	if got := snapshotAnchorHash(t, st, memID); got != before {
		t.Fatalf("预演不得改锚点：前 %s 后 %s", before, got)
	}

	out, err = captureStdout(t, func() error {
		return cmdRepairSnapshot([]string{"--db", db})
	})
	if err != nil {
		t.Fatalf("snapshot 全量: %v\n%s", err, out)
	}
	if !strings.Contains(out, "按全量执行") || !strings.Contains(out, "快照 1 条") ||
		!strings.Contains(out, "（1 条证据）") || !strings.Contains(out, "+1 条证据") {
		t.Fatalf("全量输出不对: %q", out)
	}
	if got := snapshotAnchorHash(t, st, memID); got == before {
		t.Fatalf("执行后锚点应指向新快照段，仍为 %s", got)
	}

	// 幂等：再跑一次应全部跳过，且不再改锚点。
	after := snapshotAnchorHash(t, st, memID)
	out, err = captureStdout(t, func() error {
		return cmdRepairSnapshot([]string{"--db", db})
	})
	if err != nil {
		t.Fatalf("快照重跑: %v\n%s", err, out)
	}
	if !strings.Contains(out, "跳过 1") {
		t.Fatalf("重跑应全部 skipped，got %q", out)
	}
	if got := snapshotAnchorHash(t, st, memID); got != after {
		t.Fatalf("重跑不得改锚点：前 %s 后 %s", after, got)
	}
}

// --json 直接输出 SnapshotReport；单条 id 走精确路径。
func TestRepairSnapshotJSONAndSingleID(t *testing.T) {
	db, st := newRepairDB(t)
	memID, _ := seedSnapshotMemory(t, db, st, "snap-json")

	out, err := captureStdout(t, func() error {
		return cmdRepairSnapshot([]string{memID, "--db", db, "--dry-run", "--json"})
	})
	if err != nil {
		t.Fatalf("snapshot --json: %v\n%s", err, out)
	}
	var rep evidence.SnapshotReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("输出应是纯 JSON: %v\n%s", err, out)
	}
	if rep.Scanned != 1 || rep.Pending != 1 || !rep.DryRun {
		t.Fatalf("预演 JSON 不对: %+v", rep)
	}
	if len(rep.Items) != 1 || rep.Items[0].MemoryID != memID || rep.Items[0].Status != "pending" {
		t.Fatalf("预演条目不对: %+v", rep.Items)
	}

	out, err = captureStdout(t, func() error {
		return cmdRepairSnapshot([]string{memID, "--db", db, "--json"})
	})
	if err != nil {
		t.Fatalf("单条执行: %v\n%s", err, out)
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if rep.Scanned != 1 || rep.Snapshotted != 1 || rep.Records != 1 || rep.DryRun {
		t.Fatalf("单条快照结果不对: %+v", rep)
	}
}

func TestRepairSnapshotRejectsAllWithIDs(t *testing.T) {
	db, _ := newRepairDB(t)
	err := cmdRepairSnapshot([]string{"abc", "--all", "--db", db})
	var usageErr usageError
	if err == nil || !errors.As(err, &usageErr) {
		t.Fatalf("--all 与具体 id 互斥应报 usageError，got %v", err)
	}
}

// 空库：文本给出「无需快照」，--json 也输出合法的空报告。
func TestRepairSnapshotEmptyLibrary(t *testing.T) {
	db, _ := newRepairDB(t)
	out, err := captureStdout(t, func() error {
		return cmdRepairSnapshot([]string{"--db", db})
	})
	if err != nil {
		t.Fatalf("空库不应报错: %v\n%s", err, out)
	}
	if !strings.Contains(out, "库内没有记忆证据，无需快照") {
		t.Fatalf("空库提示不对: %q", out)
	}

	out, err = captureStdout(t, func() error {
		return cmdRepairSnapshot([]string{"--db", db, "--json"})
	})
	if err != nil {
		t.Fatalf("空库 --json 不应报错: %v\n%s", err, out)
	}
	var rep evidence.SnapshotReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("空报告应是纯 JSON: %v\n%s", err, out)
	}
	if rep.Scanned != 0 || rep.Snapshotted != 0 {
		t.Fatalf("空报告计数应为 0: %+v", rep)
	}
}

// 达到阈值时无参数必须要求显式 --all（阈值以下直接全量的路径由
// TestRepairSnapshotDryRunThenDefaultAll 覆盖）。
func TestRepairSnapshotThresholdRequiresAll(t *testing.T) {
	db, st := newRepairDB(t)
	for i := 0; i < repairAllThreshold; i++ {
		added, err := st.Add(store.AddInput{
			Content: fmt.Sprintf("记忆 %d", i), Project: "p", Kind: "fact"})
		if err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
		if _, err := st.DB().Exec(`INSERT INTO memory_evidence(
			memory_id, evidence_id, created_at
		) VALUES (?, ?, ?)`, added.ID, fmt.Sprintf("ev-%d", i), time.Now().Unix()); err != nil {
			t.Fatalf("insert evidence %d: %v", i, err)
		}
	}

	_, err := captureStdout(t, func() error {
		return cmdRepairSnapshot([]string{"--db", db})
	})
	var usageErr usageError
	if err == nil || !errors.As(err, &usageErr) {
		t.Fatalf("达到阈值应报 usageError，got %v", err)
	}
	if !strings.Contains(usageErr.msg, "--all") || !strings.Contains(usageErr.msg, fmt.Sprint(repairAllThreshold)) {
		t.Fatalf("阈值提示应要求 --all 并说明数量，got %q", usageErr.msg)
	}
}

// 任一锚点读不回原文 -> failed；文本报告仍输出，命令以非零退出（与 evidence 一致）。
func TestRepairSnapshotFailureReturnsError(t *testing.T) {
	db, st := newRepairDB(t)
	added, err := st.Add(store.AddInput{Content: "坏锚点记忆", Project: "p", Kind: "fact"})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing.jsonl.gz")
	if _, err := st.DB().Exec(`INSERT INTO memory_evidence(
		memory_id, evidence_id, event_uid, archive_hash, raw_locator, grade, seq, occurred_at_ns, created_at
	) VALUES (?, 'ev-bad', 'u-bad', 'missing-hash', ?, 'C', 1, ?, ?)`,
		added.ID, missing+"#1", time.Now().UnixNano(), time.Now().Unix()); err != nil {
		t.Fatalf("insert bad anchor: %v", err)
	}

	out, err := captureStdout(t, func() error {
		return cmdRepairSnapshot([]string{"--db", db, "--all"})
	})
	if err == nil {
		t.Fatalf("有 failed 时应非零退出\n%s", out)
	}
	if !strings.Contains(out, "失败 1") || !strings.Contains(out, "失败:") {
		t.Fatalf("失败条目应逐条列出，got %q", out)
	}
}

// renderSnapshotReport 的分支渲染：执行态的 snapshotted 与预演态的 pending。
func TestRenderSnapshotReportBranches(t *testing.T) {
	rep := &evidence.SnapshotReport{
		Scanned: 3, Snapshotted: 1, Records: 2, Skipped: 1, Failed: 1,
		Items: []evidence.SnapshotItem{
			{MemoryID: "aaaaaaaa1111", Status: "snapshotted", Records: 2},
			{MemoryID: "bbbbbbbb2222", Status: "failed", Error: "boom"},
		},
	}
	out, err := captureStdout(t, func() error { return renderSnapshotReport(rep, false, false) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"快照 1 条（2 条证据）", "+2 条证据", "失败: boom"} {
		if !strings.Contains(out, want) {
			t.Fatalf("执行态输出缺少 %q:\n%s", want, out)
		}
	}

	dry := &evidence.SnapshotReport{
		Scanned: 2, Pending: 2, DryRun: true,
		Items: []evidence.SnapshotItem{
			{MemoryID: "cccccccc3333", Status: "pending"},
		},
	}
	out, err = captureStdout(t, func() error { return renderSnapshotReport(dry, false, true) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"预演（不写库）", "待快照 2", "待快照"} {
		if !strings.Contains(out, want) {
			t.Fatalf("预演输出缺少 %q:\n%s", want, out)
		}
	}
}
