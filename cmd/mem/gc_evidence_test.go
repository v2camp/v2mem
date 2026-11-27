package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/store"
)

// seedArchivedEvent 在库与磁盘上同时造一段证据：真实链路也是「先落文件、再写账」。
// 段内容是合法 gzip JSONL、archive_hash 取压缩字节 sha256（与 writeArchiveRecords
// 同口径）——GCEvidence 的保留集回读校验按这个口径验，假文件会被当成坏段拒删。
// 返回 archive_hash，供用例把段钉进记忆证据链。
func seedArchivedEvent(t *testing.T, st *store.Store, archDir, uid string) string {
	t.Helper()
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	raw := base64.StdEncoding.EncodeToString([]byte("原始字节 " + uid))
	if _, err := fmt.Fprintf(zw, `{"v":1,"seq":1,"event_uid":%q,"raw":%q}`+"\n", uid, raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	body := buf.Bytes()
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	path := filepath.Join(archDir, hash+".jsonl.gz")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("写归档文件: %v", err)
	}
	if _, _, err := st.CaptureEvidence(store.EvidenceCaptureInput{
		EventUID: uid, SourceID: "src-a", SourceKind: "hook",
		OccurredAtNS: time.Now().UnixNano(), SessionID: "sess-1",
		Project: "proj", Harness: "workbuddy", EventType: "user-prompt",
		Channel: "user", ParserVersion: "evidence/v1", ProposalEligible: true,
		Summary: "摘要 " + uid, ArchiveHash: hash, ArchivePath: path,
		RawRecordHash: "rh-" + uid, RawHashConcat: "rh-" + uid,
		ByteSize: int64(len(body)), RawCount: 1,
	}); err != nil {
		t.Fatalf("CaptureEvidence(%s): %v", uid, err)
	}
	return hash
}

// pinArchiveToMemory 造一条记忆并写 memory_evidence，把归档段钉进保留集。
// 这是 archiveRefGuard 唯一认的引用（spec §5）。
func pinArchiveToMemory(t *testing.T, st *store.Store, db, archiveHash string) {
	t.Helper()
	mem, err := st.Add(store.AddInput{Content: "钉住归档 " + archiveHash, Project: "proj"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	raw, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatalf("打开库: %v", err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`INSERT INTO memory_evidence(
		memory_id, evidence_id, event_uid, archive_hash, raw_locator, grade, seq, occurred_at_ns, created_at
	) VALUES (?, '', '', ?, '', 'C', 0, 0, ?)`,
		mem.ID, archiveHash, time.Now().Unix()); err != nil {
		t.Fatalf("插入 memory_evidence: %v", err)
	}
}

func setupArchiveDB(t *testing.T) (db, archDir string) {
	t.Helper()
	db = testDB(t)
	archDir = filepath.Join(filepath.Dir(db), "evidence", "archives")
	if err := os.MkdirAll(archDir, 0o700); err != nil {
		t.Fatalf("建归档目录: %v", err)
	}
	return db, archDir
}

// 只回收「没有记忆证据指向」的段：账本行与磁盘文件必须一起消失，
// 否则会留下「账本说没有、文件还在」的残渣。memory_evidence 钉住的段留下。
func TestCmdGCEvidenceReclaimsArchivesAndDiskFiles(t *testing.T) {
	db, archDir := setupArchiveDB(t)
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	seedArchivedEvent(t, st, archDir, "u1")
	pinned := seedArchivedEvent(t, st, archDir, "u2")
	pinArchiveToMemory(t, st, db, pinned)
	// 观测回收与归档去留无关，仍跑一步模拟真实顺序（--obs 之后 --evidence）。
	if _, err := st.GCObservations(0, 1); err != nil {
		t.Fatalf("GCObservations: %v", err)
	}
	st.Close()

	// 保护期按秒比较，等一秒才进得了回收窗口。
	time.Sleep(1100 * time.Millisecond)

	out, err := captureStdout(t, func() error {
		return cmdGC([]string{"--db", db, "--evidence", "--evidence-grace", "1ms"})
	})
	if err != nil {
		t.Fatalf("cmdGC --evidence: %v", err)
	}
	if !strings.Contains(out, "已回收归档段 1") {
		t.Fatalf("应报回收 1 段，输出: %q", out)
	}
	entries, err := os.ReadDir(archDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("归档目录应只剩 1 个段，got %d", len(entries))
	}
	if entries[0].Name() != pinned+".jsonl.gz" {
		t.Fatalf("留下的应是被记忆证据钉住的段 %s，got %s", pinned, entries[0].Name())
	}
}

// --obs 与 --evidence 合跑的顺序是「先观测、后归档」：被删观测对应的段
// 这一轮才成为孤儿。反过来跑就要等下一次，等于多跑一遍。
func TestCmdGCObsThenEvidenceInOneRun(t *testing.T) {
	db, archDir := setupArchiveDB(t)
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	seedArchivedEvent(t, st, archDir, "u1")
	seedArchivedEvent(t, st, archDir, "u2")
	st.Close()

	time.Sleep(1100 * time.Millisecond)

	out, err := captureStdout(t, func() error {
		return cmdGC([]string{"--db", db, "--obs", "--max-age", "1ms", "--evidence", "--evidence-grace", "1ms"})
	})
	if err != nil {
		t.Fatalf("cmdGC --obs --evidence: %v", err)
	}
	if !strings.Contains(out, "已回收观测 2") {
		t.Fatalf("应先回收 2 条观测，输出: %q", out)
	}
	if !strings.Contains(out, "已回收归档段 2") {
		t.Fatalf("同一轮应回收 2 段归档，输出: %q", out)
	}
	if !strings.Contains(out, "空转证据源 1") {
		t.Fatalf("无归档无观测的证据源应被回收，输出: %q", out)
	}
	entries, err := os.ReadDir(archDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("归档目录应被清空，还剩 %d 个文件", len(entries))
	}
}
