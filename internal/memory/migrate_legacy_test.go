package memory

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

type legacyRow struct {
	id, project, content string
	created              int64
	superseded           string
	expiresAt            *int64
	reviewState          string
}

func makeLegacyDB(t *testing.T, rows []legacyRow) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mem.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE memories (
		id TEXT PRIMARY KEY, content TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
		last_seen_at INTEGER NOT NULL, expires_at INTEGER, superseded_by TEXT,
		origin_device TEXT NOT NULL, origin_tool TEXT NOT NULL DEFAULT '',
		source TEXT NOT NULL DEFAULT '', channel TEXT NOT NULL DEFAULT '',
		provenance TEXT, access_count INTEGER NOT NULL DEFAULT 0,
		review_state TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE observations (id TEXT PRIMARY KEY, content TEXT);
	CREATE TABLE candidates (id TEXT PRIMARY KEY, content TEXT);
	CREATE TABLE evidence (id TEXT PRIMARY KEY, content TEXT);
	CREATE TABLE audit (id TEXT PRIMARY KEY, content TEXT);`)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		var expiresAt any
		if row.expiresAt != nil {
			expiresAt = *row.expiresAt
		}
		_, err = db.Exec(`INSERT INTO memories
			(id, content, project, created_at, updated_at, last_seen_at, superseded_by, origin_device, expires_at, review_state)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'test', ?, ?)`, row.id, row.content, row.project,
			row.created, row.created, row.created, row.superseded, expiresAt, row.reviewState)
		if err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestMigrateLegacyReadsOnlyMemoriesAndLeavesSourceUnchanged(t *testing.T) {
	dbPath := makeLegacyDB(t, []legacyRow{
		{id: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV", project: "alpha", content: "保留正式记忆", created: 1700000000},
		{id: "other", project: "alpha", content: "另一条正式记忆", created: 1700000000},
		{id: "old", project: "alpha", content: "已被归并记忆", created: 1700000000, superseded: "new"},
	})
	before, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	infoBefore, _ := os.Stat(dbPath)
	store := t.TempDir()
	report, err := MigrateLegacy(dbPath, store, func(string) ([]string, error) {
		t.Fatal("short memories must not call the splitter")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.SourceRows != 3 || report.Migrated != 2 || report.Skipped != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	doc, err := Parse(filepath.Join(store, "memory.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(doc.Entries))
	}
	after, _ := os.ReadFile(dbPath)
	infoAfter, _ := os.Stat(dbPath)
	if string(before) != string(after) || !infoBefore.ModTime().Equal(infoAfter.ModTime()) {
		t.Fatal("source database was modified")
	}
	ro, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err := ro.Exec(`INSERT INTO memories (id) VALUES ('write-check')`); err == nil {
		t.Fatal("source unexpectedly writable")
	}
	if _, err := os.Stat(filepath.Join(store, "pending.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("migration must not copy pending: %v", err)
	}
}

func TestMigrateLegacySkipsExpiredAndWithdrawnRows(t *testing.T) {
	past := time.Now().Add(-time.Hour).Unix()
	future := time.Now().Add(time.Hour).Unix()
	dbPath := makeLegacyDB(t, []legacyRow{
		{id: "active", project: "alpha", content: "有效记忆", created: 1700000000},
		{id: "expired", project: "alpha", content: "已过期记忆", created: 1700000000, expiresAt: &past},
		{id: "future", project: "alpha", content: "未过期记忆", created: 1700000000, expiresAt: &future},
		{id: "withdrawn", project: "alpha", content: "已撤回记忆", created: 1700000000, reviewState: "withdrawn"},
		{id: "superseded", project: "alpha", content: "已归并记忆", created: 1700000000, superseded: "active"},
	})
	store := t.TempDir()
	report, err := MigrateLegacy(dbPath, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if report.SourceRows != 5 || report.Migrated != 2 || report.Skipped != 3 {
		t.Fatalf("expired/withdrawn rows resurrected: %+v", report)
	}
	doc, err := Parse(filepath.Join(store, "memory.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range doc.Entries {
		if entry.Content == "已过期记忆" || entry.Content == "已撤回记忆" || entry.Content == "已归并记忆" {
			t.Fatalf("inactive legacy row migrated: %+v", entry)
		}
	}
}

func TestMigrateLegacySupportsSchemaWithoutReviewState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE memories (
		id TEXT PRIMARY KEY, content TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL, expires_at INTEGER, superseded_by TEXT
	);
	INSERT INTO memories VALUES ('active', '旧版有效记忆', 'alpha', 1700000000, NULL, NULL);
	INSERT INTO memories VALUES ('expired', '旧版过期记忆', 'alpha', 1700000000, 1, NULL);`)
	if err != nil {
		t.Fatal(err)
	}
	store := t.TempDir()
	report, err := MigrateLegacy(path, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if report.Migrated != 1 || report.Skipped != 1 {
		t.Fatalf("legacy schema without review_state not supported: %+v", report)
	}
}

func TestMigrateLegacyDeterministicIDsAndSplitter(t *testing.T) {
	content := strings.Repeat("需要拆分的记忆内容", 5)
	dbPath := makeLegacyDB(t, []legacyRow{{id: "legacy random id", project: "alpha", content: content, created: 1700000000}})
	calls := 0
	splitter := func(got string) ([]string, error) {
		calls++
		if got != content {
			t.Fatalf("splitter input = %q", got)
		}
		return []string{"第一条原子事实", "第二条原子事实"}, nil
	}
	store := t.TempDir()
	report, err := MigrateLegacy(dbPath, store, splitter)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || report.Migrated != 2 {
		t.Fatalf("calls=%d report=%+v", calls, report)
	}
	doc, err := Parse(filepath.Join(store, "memory.md"))
	if err != nil {
		t.Fatal(err)
	}
	pattern := regexp.MustCompile(`^mem_[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	for _, entry := range doc.Entries {
		if !pattern.MatchString(entry.ID) || !utf8.ValidString(entry.ID) {
			t.Fatalf("non-canonical generated ID %q", entry.ID)
		}
	}
	if doc.Entries[0].ID == doc.Entries[1].ID {
		t.Fatal("pieces must have different IDs")
	}
	firstIDs := []string{doc.Entries[0].ID, doc.Entries[1].ID}
	second, err := MigrateLegacy(dbPath, store, splitter)
	if err != nil {
		t.Fatal(err)
	}
	if second.Migrated != 0 || second.Skipped != 2 || calls != 2 {
		t.Fatalf("rerun was not idempotent: report=%+v calls=%d", second, calls)
	}
	again, _ := Parse(filepath.Join(store, "memory.md"))
	for i := range firstIDs {
		if again.Entries[i].ID != firstIDs[i] {
			t.Fatalf("ID changed on rerun: %q != %q", again.Entries[i].ID, firstIDs[i])
		}
	}
	// A fresh destination must derive exactly the same IDs from the source.
	freshStore := t.TempDir()
	if _, err := MigrateLegacy(dbPath, freshStore, splitter); err != nil {
		t.Fatal(err)
	}
	freshDoc, err := Parse(filepath.Join(freshStore, "memory.md"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range firstIDs {
		if freshDoc.Entries[i].ID != firstIDs[i] {
			t.Fatalf("fresh migration ID = %q, want %q", freshDoc.Entries[i].ID, firstIDs[i])
		}
	}
}

func TestMigrateLegacyCanonicalSplitPiecesHaveUniqueDeterministicIDs(t *testing.T) {
	canonical := "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	dbPath := makeLegacyDB(t, []legacyRow{{id: canonical, project: "alpha", content: strings.Repeat("长", 31), created: 1700000000}})
	splitter := func(string) ([]string, error) {
		return []string{"第一片事实", "第二片事实"}, nil
	}
	store := t.TempDir()
	report, err := MigrateLegacy(dbPath, store, splitter)
	if err != nil {
		t.Fatal(err)
	}
	if report.Migrated != 2 {
		t.Fatalf("canonical ID split skipped pieces: %+v", report)
	}
	doc, err := Parse(filepath.Join(store, "memory.md"))
	if err != nil || len(doc.Entries) != 2 {
		t.Fatalf("unexpected document: %+v %v", doc, err)
	}
	ids := []string{doc.Entries[0].ID, doc.Entries[1].ID}
	if ids[0] == ids[1] || ids[0] == canonical || ids[1] == canonical {
		t.Fatalf("split pieces reused legacy ID: %v", ids)
	}
	freshStore := t.TempDir()
	if _, err := MigrateLegacy(dbPath, freshStore, splitter); err != nil {
		t.Fatal(err)
	}
	fresh, err := Parse(filepath.Join(freshStore, "memory.md"))
	if err != nil || fresh.Entries[0].ID != ids[0] || fresh.Entries[1].ID != ids[1] {
		t.Fatalf("split IDs not deterministic: %+v %v", fresh, err)
	}
	second, err := MigrateLegacy(dbPath, store, splitter)
	if err != nil || second.Migrated != 0 || second.Skipped != 2 {
		t.Fatalf("canonical split rerun not idempotent: %+v %v", second, err)
	}
}

func TestMigrateLegacyUnsplittableEvictionIsIdempotent(t *testing.T) {
	long := strings.Repeat("不能拆分", 12)
	dbPath := makeLegacyDB(t, []legacyRow{{id: "long-legacy", project: "alpha", content: long, created: 1700000000}})
	store := t.TempDir()
	report, err := MigrateLegacy(dbPath, store, func(string) ([]string, error) {
		return []string{strings.Repeat("仍然太长", 8)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Unsplittable != 1 || report.Migrated != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	evPath := filepath.Join(store, "eviction.jsonl")
	records, err := ListEviction(evPath, EvictionFilter{Reason: EvictionUnsplittable})
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Source != "migration" || records[0].Project != "alpha" {
		t.Fatalf("unexpected eviction records: %+v", records)
	}
	if _, err := Parse(filepath.Join(store, "memory.md")); err != nil {
		t.Fatal(err)
	}
	second, err := MigrateLegacy(dbPath, store, func(string) ([]string, error) {
		return []string{strings.Repeat("仍然太长", 8)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.Unsplittable != 0 {
		t.Fatalf("rerun evicted again: %+v", second)
	}
	records, _ = ListEviction(evPath, EvictionFilter{})
	if len(records) != 1 {
		t.Fatalf("duplicate eviction records: %+v", records)
	}
}

func TestMigrateLegacyEvictionCapacityPreflightHasNoPartialWrites(t *testing.T) {
	store := t.TempDir()
	evictionPath := filepath.Join(store, "eviction.jsonl")
	for i := 0; i < evictionLimit-1; i++ {
		if err := AppendEviction(evictionPath, queueEviction(i)); err != nil {
			t.Fatal(err)
		}
	}
	memoryPath := filepath.Join(store, "memory.md")
	existing := Document{Entries: []Entry{{ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV", Project: "alpha", Date: "2026-01-01", Content: "已有记忆"}}}
	if err := WriteAtomic(memoryPath, existing); err != nil {
		t.Fatal(err)
	}
	beforeMemory, _ := os.ReadFile(memoryPath)
	beforeEviction, _ := os.ReadFile(evictionPath)
	dbPath := makeLegacyDB(t, []legacyRow{
		{id: "long-1", project: "alpha", content: strings.Repeat("长", 31), created: 1700000000},
		{id: "long-2", project: "alpha", content: strings.Repeat("短", 31), created: 1700000001},
	})
	beforeBackups := migrationBackupArtifacts(t, filepath.Dir(dbPath))
	for attempt := 0; attempt < 2; attempt++ {
		_, err := MigrateLegacy(dbPath, store, nil)
		if err == nil || !strings.Contains(err.Error(), "501") || !strings.Contains(err.Error(), "500") {
			t.Fatalf("attempt %d: capacity error must report required 501 / limit 500, got %v", attempt, err)
		}
		afterMemory, _ := os.ReadFile(memoryPath)
		afterEviction, _ := os.ReadFile(evictionPath)
		if string(beforeMemory) != string(afterMemory) || string(beforeEviction) != string(afterEviction) {
			t.Fatalf("attempt %d: capacity failure partially wrote outputs", attempt)
		}
		afterBackups := migrationBackupArtifacts(t, filepath.Dir(dbPath))
		if len(afterBackups) != len(beforeBackups) {
			t.Fatalf("attempt %d: capacity failure left backup artifacts: %v", attempt, afterBackups)
		}
	}
	records, err := ListEviction(evictionPath, EvictionFilter{})
	if err != nil || len(records) != evictionLimit-1 {
		t.Fatalf("FIFO records were trimmed: count=%d err=%v", len(records), err)
	}
}

func TestAppendMigrationEvictionsPreflightsCapacity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eviction.jsonl")
	for i := 0; i < evictionLimit; i++ {
		if err := AppendEviction(path, queueEviction(i)); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := os.ReadFile(path)
	err := appendMigrationEvictions(path, []EvictionRecord{queueEviction(999)})
	if err == nil || !strings.Contains(err.Error(), "501") {
		t.Fatalf("expected required capacity 501, got %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("capacity preflight trimmed or modified existing records")
	}
}

func TestAppendMigrationEvictionsRechecksBeforeFinalizingBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eviction.jsonl")
	for i := 0; i < evictionLimit; i++ {
		if err := AppendEviction(path, queueEviction(i)); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(dir, "backup-finalized")
	finalize := func() error {
		return os.WriteFile(marker, []byte("finalized"), 0o600)
	}
	err := appendMigrationEvictionsWithFinalize(path, []EvictionRecord{queueEviction(999)}, finalize)
	if err == nil || !strings.Contains(err.Error(), "501") {
		t.Fatalf("expected locked capacity error, got %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup finalized before locked capacity recheck: %v", err)
	}
	successPath := filepath.Join(dir, "success.jsonl")
	if err := appendMigrationEvictionsWithFinalize(successPath, []EvictionRecord{queueEviction(1000)}, finalize); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("backup not finalized after successful recheck: %v", err)
	}
}

func TestBackupLegacyDBCreatesFinalizedConsistentCopy(t *testing.T) {
	dbPath := makeLegacyDB(t, []legacyRow{{id: "source", project: "alpha", content: "备份内容", created: 1700000000}})
	backup, err := backupLegacyDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(backup) != filepath.Dir(dbPath) {
		t.Fatalf("backup must live beside the source: %s", backup)
	}
	info, err := os.Stat(backup)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup permissions = %o, want 600", info.Mode().Perm())
	}
	db, err := sql.Open("sqlite", "file:"+backup+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var content string
	if err := db.QueryRow(`SELECT content FROM memories WHERE id = 'source'`).Scan(&content); err != nil || content != "备份内容" {
		t.Fatalf("backup content = %q err=%v", content, err)
	}
}

func TestLegacyBackupHelpersRejectInvalidPaths(t *testing.T) {
	if _, err := createLegacyBackup(filepath.Join(t.TempDir(), "missing.db")); err == nil {
		t.Fatal("missing source must fail")
	}
	temp := filepath.Join(t.TempDir(), "backup.tmp")
	if err := os.WriteFile(temp, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingDir := filepath.Join(t.TempDir(), "missing", "mem.db")
	if _, err := finalizeLegacyBackup(temp, missingDir); err == nil {
		t.Fatal("missing destination directory must fail")
	}
}

func TestMigrateLegacyReadsOnlyConsistentBackup(t *testing.T) {
	long := strings.Repeat("需要拆分的旧记忆", 5)
	dbPath := makeLegacyDB(t, []legacyRow{
		{id: "long", project: "alpha", content: long, created: 1700000000},
		{id: "short", project: "alpha", content: "备份时的原始内容", created: 1700000001},
	})
	store := t.TempDir()
	report, err := MigrateLegacy(dbPath, store, func(string) ([]string, error) {
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			return nil, err
		}
		defer db.Close()
		if _, err := db.Exec(`UPDATE memories SET content = '扫描后的实时修改' WHERE id = 'short';
			INSERT INTO memories (id, content, project, created_at, updated_at, last_seen_at, origin_device)
			VALUES ('late', '扫描后新增的行', 'alpha', 1700000002, 1700000002, 1700000002, 'test')`); err != nil {
			return nil, err
		}
		return []string{"拆分事实一", "拆分事实二"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.SourceRows != 2 || report.Migrated != 3 {
		t.Fatalf("migration did not use the backup snapshot: %+v", report)
	}
	doc, err := Parse(filepath.Join(store, "memory.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range doc.Entries {
		if entry.Content == "扫描后的实时修改" || entry.Content == "扫描后新增的行" {
			t.Fatalf("live write leaked into migration: %+v", entry)
		}
	}
	backup, err := sql.Open("sqlite", "file:"+report.BackupPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var content string
	if err := backup.QueryRow(`SELECT content FROM memories WHERE id = 'short'`).Scan(&content); err != nil || content != "备份时的原始内容" {
		t.Fatalf("backup differs from migrated snapshot: %q %v", content, err)
	}
	var late int
	if err := backup.QueryRow(`SELECT COUNT(*) FROM memories WHERE id = 'late'`).Scan(&late); err != nil || late != 0 {
		t.Fatalf("backup contains post-snapshot row: count=%d err=%v", late, err)
	}
}

func TestMigrateLegacyReadFailureCleansTemporaryBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "broken.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE memories (id TEXT, content TEXT, project TEXT, created_at INTEGER, expires_at INTEGER, superseded_by TEXT, review_state TEXT);
		INSERT INTO memories (id) VALUES (NULL)`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateLegacy(path, t.TempDir(), nil); err == nil {
		t.Fatal("expected legacy row scan error")
	}
	if artifacts := migrationBackupArtifacts(t, dir); len(artifacts) != 0 {
		t.Fatalf("temporary backup leaked after read failure: %v", artifacts)
	}
}

func migrationBackupArtifacts(t *testing.T, dir string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, ".mem.pre-migration-*"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestMigrateLegacyBackupBeforeOutputsAndNeverDeletesSource(t *testing.T) {
	dbPath := makeLegacyDB(t, []legacyRow{{id: "legacy", project: "alpha", content: "需要备份的记忆", created: 1700000000}})
	before, _ := os.ReadFile(dbPath)
	store := t.TempDir()
	report, err := MigrateLegacy(dbPath, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if report.BackupPath == "" {
		t.Fatal("missing backup path")
	}
	backupDB, err := sql.Open("sqlite", "file:"+report.BackupPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer backupDB.Close()
	var content string
	if err := backupDB.QueryRow(`SELECT content FROM memories WHERE id = 'legacy'`).Scan(&content); err != nil || content != "需要备份的记忆" {
		t.Fatalf("backup missing source memory: content=%q err=%v", content, err)
	}
	after, _ := os.ReadFile(dbPath)
	if string(before) != string(after) {
		t.Fatal("backup modified source database")
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("source was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(store, "memory.md")); err != nil {
		t.Fatalf("missing output: %v", err)
	}
}

func TestMigrateLegacyMergesNormalizedContentAndPreservesExisting(t *testing.T) {
	dbPath := makeLegacyDB(t, []legacyRow{
		{id: "new", project: "alpha", content: "  已有   相同内容  ", created: 1700000000},
		{id: "new-2", project: "alpha", content: "新增记忆", created: 1700000001},
		{id: "new-3", project: "beta", content: "已有相同内容", created: 1700000002},
	})
	store := t.TempDir()
	existing := Document{Entries: []Entry{{ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV", Project: "alpha", Date: "2026-01-01", Content: "已有 相同内容"}}}
	if err := WriteAtomic(filepath.Join(store, "memory.md"), existing); err != nil {
		t.Fatal(err)
	}
	report, err := MigrateLegacy(dbPath, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if report.Migrated != 2 || report.Skipped != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	doc, _ := Parse(filepath.Join(store, "memory.md"))
	if len(doc.Entries) != 3 || doc.Entries[0].Content != "已有 相同内容" {
		t.Fatalf("existing document not preserved: %+v", doc)
	}
}

func TestMigrateLegacyDryRunHasNoSideEffects(t *testing.T) {
	dbPath := makeLegacyDB(t, []legacyRow{{id: "legacy", project: "alpha", content: "只读预演记忆", created: 1700000000}})
	store := filepath.Join(t.TempDir(), "store")
	report, err := MigrateLegacyWithOptions(dbPath, store, func(string) ([]string, error) {
		t.Fatal("dry-run called splitter")
		return nil, nil
	}, LegacyMigrationOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !report.DryRun || report.Migrated != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if _, err := os.Stat(store); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run created store: %v", err)
	}
}

func TestMigrateLegacyRejectsSourceAsOutputPath(t *testing.T) {
	dbPath := makeLegacyDB(t, nil)
	store := t.TempDir()
	if err := os.Rename(dbPath, filepath.Join(store, "memory.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateLegacy(filepath.Join(store, "memory.md"), store, nil); err == nil {
		t.Fatal("expected source/output collision rejection")
	}
}

func TestMigrateLegacyBackupFailureWritesNoOutputs(t *testing.T) {
	dbPath := makeLegacyDB(t, []legacyRow{{id: "legacy", project: "alpha", content: "备份失败时不写输出", created: 1700000000}})
	if err := os.Chmod(filepath.Dir(dbPath), 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Dir(dbPath), 0o700)
	store := t.TempDir()
	if _, err := MigrateLegacy(dbPath, store, nil); err == nil {
		t.Fatal("expected backup failure")
	}
	if _, err := os.Stat(filepath.Join(store, "memory.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("output written after backup failure: %v", err)
	}
}

func TestMigrateLegacySplitterFailuresEvictWholeRowAndContinue(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pieces []string
		err    error
	}{
		{name: "model error", err: errors.New("model failed")},
		{name: "malformed JSON", err: errors.New("invalid JSON")},
		{name: "empty output"},
		{name: "empty piece", pieces: []string{"  "}},
		{name: "partial invalid", pieces: []string{"有效短事实", strings.Repeat("仍然太长", 8)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := strings.Repeat("必须完整保留的原始记忆", 3)
			dbPath := makeLegacyDB(t, []legacyRow{
				{id: "legacy", project: "alpha", content: original, created: 1700000000},
				{id: "after", project: "alpha", content: "后续正常记忆", created: 1700000001},
			})
			store := t.TempDir()
			report, err := MigrateLegacy(dbPath, store, func(string) ([]string, error) {
				return tc.pieces, tc.err
			})
			if err != nil {
				t.Fatalf("splitter failure aborted migration: %v", err)
			}
			if report.Migrated != 1 || report.Unsplittable != 1 {
				t.Fatalf("unexpected report: %+v", report)
			}
			records, err := ListEviction(filepath.Join(store, "eviction.jsonl"), EvictionFilter{Reason: EvictionUnsplittable})
			if err != nil || len(records) != 1 || records[0].Content != original {
				t.Fatalf("original row not preserved: %+v %v", records, err)
			}
			doc, err := Parse(filepath.Join(store, "memory.md"))
			if err != nil || len(doc.Entries) != 1 || doc.Entries[0].Content != "后续正常记忆" {
				t.Fatalf("migration did not continue: %+v %v", doc, err)
			}
		})
	}
}

func TestMigrateLegacyRejectsInvalidInputs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		project string
		empty   bool
	}{
		{name: "invalid project", content: "有效内容", project: "@bad"},
		{name: "empty project token", content: "有效内容", project: "two words"},
		{name: "empty content", content: "   ", project: "alpha", empty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := makeLegacyDB(t, []legacyRow{{id: "legacy", project: tc.project, content: tc.content, created: 1700000000}})
			store := t.TempDir()
			opts := LegacyMigrationOptions{DryRun: true}
			if tc.empty {
				opts.DryRun = false
			}
			if _, err := MigrateLegacyWithOptions(dbPath, store, nil, opts); err == nil {
				t.Fatal("expected invalid legacy row error")
			}
		})
	}
	if _, err := MigrateLegacy("", t.TempDir(), nil); err == nil {
		t.Fatal("expected empty path error")
	}
}

func TestMigrateLegacyRejectsMalformedExistingFiles(t *testing.T) {
	dbPath := makeLegacyDB(t, nil)
	store := t.TempDir()
	if err := os.WriteFile(filepath.Join(store, "memory.md"), []byte("not canonical"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateLegacy(dbPath, store, nil); err == nil {
		t.Fatal("expected existing document parse error")
	}
	store = t.TempDir()
	if err := os.WriteFile(filepath.Join(store, "eviction.jsonl"), []byte("not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateLegacy(dbPath, store, nil); err == nil {
		t.Fatal("expected existing eviction parse error")
	}
}

func TestMigrateLegacyPartialInvalidSplitEvictsWholeMemory(t *testing.T) {
	dbPath := makeLegacyDB(t, []legacyRow{{id: "legacy", project: "alpha", content: strings.Repeat("长", 31), created: 1700000000}})
	store := t.TempDir()
	report, err := MigrateLegacy(dbPath, store, func(string) ([]string, error) {
		return []string{"有效短事实", strings.Repeat("仍然太长", 8)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Migrated != 0 || report.Unsplittable != 1 {
		t.Fatalf("partial split silently dropped content: %+v", report)
	}
	records, _ := ListEviction(filepath.Join(store, "eviction.jsonl"), EvictionFilter{Reason: EvictionUnsplittable})
	if len(records) != 1 {
		t.Fatalf("whole original memory not preserved: %+v", records)
	}
}

func TestMigrateLegacySkipsIDCollisionAndDuplicatePieces(t *testing.T) {
	id := "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	dbPath := makeLegacyDB(t, []legacyRow{{id: id, project: "alpha", content: "不同的新内容", created: 1700000000}})
	store := t.TempDir()
	doc := Document{Entries: []Entry{{ID: id, Project: "alpha", Date: "2026-01-01", Content: "已有内容"}}}
	if err := WriteAtomic(filepath.Join(store, "memory.md"), doc); err != nil {
		t.Fatal(err)
	}
	report, err := MigrateLegacy(dbPath, store, nil)
	if err != nil || report.Skipped != 1 || report.Migrated != 0 {
		t.Fatalf("ID collision not skipped: %+v %v", report, err)
	}
	dbPath = makeLegacyDB(t, []legacyRow{{id: "legacy", project: "alpha", content: strings.Repeat("长", 31), created: 1700000000}})
	report, err = MigrateLegacy(dbPath, t.TempDir(), func(string) ([]string, error) {
		return []string{"相同事实", " 相同事实 "}, nil
	})
	if err != nil || report.Migrated != 1 || report.Skipped != 1 {
		t.Fatalf("duplicate pieces not skipped: %+v %v", report, err)
	}
}

func TestMigrateLegacyEmptySourceCreatesCanonicalDocument(t *testing.T) {
	dbPath := makeLegacyDB(t, nil)
	store := t.TempDir()
	report, err := MigrateLegacy(dbPath, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Parse(filepath.Join(store, "memory.md"))
	if err != nil || len(doc.Entries) != 0 || report.SourceRows != 0 {
		t.Fatalf("unexpected empty migration: %+v %+v %v", report, doc, err)
	}
}

func TestMigrateLegacyRejectsOversizedEvictionAndBadStore(t *testing.T) {
	dbPath := makeLegacyDB(t, []legacyRow{{id: "legacy", project: "alpha", content: strings.Repeat("长", 2000), created: 1700000000}})
	if _, err := MigrateLegacy(dbPath, t.TempDir(), nil); err == nil {
		t.Fatal("expected oversized eviction error")
	}
	dbPath = makeLegacyDB(t, []legacyRow{{id: "legacy", project: "alpha", content: "正常内容", created: 1700000000}})
	store := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(store, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateLegacy(dbPath, store, nil); err == nil {
		t.Fatal("expected invalid store path error")
	}
}

func TestMigrateLegacyHelpersRejectInvalidSources(t *testing.T) {
	dir := t.TempDir()
	if _, err := readLegacyMemories(dir); err == nil {
		t.Fatal("expected directory source error")
	}
	if _, err := readLegacyMemories(filepath.Join(dir, "missing.db")); err == nil {
		t.Fatal("expected missing source error")
	}
	if _, err := backupLegacyDB(dir); err == nil {
		t.Fatal("expected backup failure for directory")
	}
	emptyDB := filepath.Join(dir, "empty.db")
	empty, err := sql.Open("sqlite", emptyDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := empty.Exec(`CREATE TABLE unrelated (id TEXT)`); err != nil {
		t.Fatal(err)
	}
	empty.Close()
	if _, err := readLegacyMemories(emptyDB); err == nil {
		t.Fatal("expected missing memories table error")
	}
	plain := filepath.Join(dir, "plain.db")
	if err := os.WriteFile(plain, []byte("not sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readLegacyMemories(plain); err == nil {
		t.Fatal("expected query failure for non-SQLite source")
	}
	if _, err := backupLegacyDB(plain); err == nil {
		t.Fatal("expected VACUUM failure for non-SQLite source")
	}
	if err := appendMigrationEvictions(dir, nil); err == nil {
		t.Fatal("expected eviction lock failure")
	}
	bad := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(bad, []byte("bad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendMigrationEvictions(bad, nil); err == nil {
		t.Fatal("expected eviction parse failure")
	}
}

func TestMigrateLegacyDryRunValidatesEvictionCapacity(t *testing.T) {
	dbPath := makeLegacyDB(t, []legacyRow{{id: "legacy", project: "alpha", content: strings.Repeat("长", 2000), created: 1700000000}})
	if _, err := MigrateLegacyWithOptions(dbPath, t.TempDir(), nil, LegacyMigrationOptions{DryRun: true}); err == nil {
		t.Fatal("dry-run must report content that cannot fit in eviction")
	}
}

func TestMigrateLegacyReadAndWriteFailures(t *testing.T) {
	if _, err := MigrateLegacyWithOptions(filepath.Join(t.TempDir(), "missing.db"), t.TempDir(), nil, LegacyMigrationOptions{DryRun: true}); err == nil {
		t.Fatal("expected dry-run source read error")
	}
	badSchema := filepath.Join(t.TempDir(), "scan.db")
	db, err := sql.Open("sqlite", badSchema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE memories (id TEXT, content TEXT, project TEXT, created_at INTEGER, superseded_by TEXT);
		INSERT INTO memories (id) VALUES (NULL)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := readLegacyMemories(badSchema); err == nil {
		t.Fatal("expected row scan error")
	}
	for _, withEntry := range []bool{false, true} {
		dbPath := makeLegacyDB(t, nil)
		if withEntry {
			dbPath = makeLegacyDB(t, []legacyRow{{id: "legacy", project: "alpha", content: "有效内容", created: 1700000000}})
		}
		store := t.TempDir()
		if err := os.Chmod(store, 0o500); err != nil {
			t.Fatal(err)
		}
		_, err := MigrateLegacy(dbPath, store, nil)
		os.Chmod(store, 0o700)
		if err == nil {
			t.Fatalf("expected output write failure (withEntry=%v)", withEntry)
		}
	}
}

func TestAppendMigrationEvictionsRejectsInvalidRecordAndPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eviction.jsonl")
	if err := appendMigrationEvictions(path, []EvictionRecord{{ID: "bad"}}); err == nil {
		t.Fatal("expected invalid eviction error")
	}
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendMigrationEvictions(filepath.Join(blocked, "eviction.jsonl"), nil); err == nil {
		t.Fatal("expected eviction lock error")
	}
}

func TestMigrateLegacyUsesUTCAndEvictionTimestamp(t *testing.T) {
	dbPath := makeLegacyDB(t, []legacyRow{{id: "long", project: "", content: strings.Repeat("长", 31), created: 1700000000}})
	store := t.TempDir()
	if _, err := MigrateLegacy(dbPath, store, nil); err != nil {
		t.Fatal(err)
	}
	records, _ := ListEviction(filepath.Join(store, "eviction.jsonl"), EvictionFilter{})
	if len(records) != 1 || records[0].Project != "global" {
		t.Fatalf("unexpected records: %+v", records)
	}
	if _, err := time.Parse(time.RFC3339, records[0].CreatedAt); err != nil {
		t.Fatal(err)
	}
}
