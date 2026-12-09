package index

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/memory"
)

const (
	testID1 = "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	testID2 = "mem_01ARZ3NDEKTSV4RRFFQ69G5FAW"
	testID3 = "mem_01ARZ3NDEKTSV4RRFFQ69G5FAX"
	testID4 = "mem_01ARZ3NDEKTSV4RRFFQ69G5FAY"
)

func TestRebuildIndexesCanonicalDocument(t *testing.T) {
	memoryPath, indexPath := fixturePaths(t)
	writeMemoryFile(t, memoryPath, `# @global

## 2026-12-05 · `+testID1+`
全局目录规则

## 2026-12-04 · `+testID2+` · withdrawn

# @project:alpha

## 2026-12-03 · `+testID3+`
项目配置路径
`)
	if err := Rebuild(memoryPath, indexPath); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	idx := openIndex(t, indexPath)
	assertHitIDs(t, mustSearch(t, idx, "目录", SearchOptions{Project: "alpha", Scope: "current"}), testID1)
	assertHitIDs(t, mustSearch(t, idx, "配置", SearchOptions{Project: "alpha", Scope: "current"}), testID3)
	assertNoTempFiles(t, indexPath)
}

func TestUpsertWithdrawAndTouchOnlyMutateIndex(t *testing.T) {
	memoryPath, indexPath := fixturePaths(t)
	original := []byte("# @global\n\n## 2026-12-05 · " + testID1 + "\n原始目录规则\n")
	if err := os.WriteFile(memoryPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Rebuild(memoryPath, indexPath); err != nil {
		t.Fatal(err)
	}
	idx := openIndex(t, indexPath)

	entry := memory.Entry{ID: testID2, Project: "alpha", Date: "2026-12-05", Content: "新增配置路径"}
	if err := idx.Upsert(entry); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	assertMemoryFile(t, memoryPath, original)
	assertHitIDs(t, mustSearch(t, idx, "配置", SearchOptions{Project: "alpha", Scope: "current"}), testID2)

	entry.Content = "更新检索规则"
	if err := idx.Upsert(entry); err != nil {
		t.Fatalf("Upsert update: %v", err)
	}
	assertNoHits(t, mustSearch(t, idx, "配置", SearchOptions{Project: "alpha", Scope: "all"}))
	assertHitIDs(t, mustSearch(t, idx, "检索", SearchOptions{Project: "alpha", Scope: "current"}), testID2)

	if err := idx.Withdraw(testID2); err != nil {
		t.Fatalf("Withdraw: %v", err)
	}
	if err := idx.Withdraw(testID2); err != nil {
		t.Fatalf("Withdraw idempotent: %v", err)
	}
	assertNoHits(t, mustSearch(t, idx, "检索", SearchOptions{Project: "alpha", Scope: "all"}))
	assertMemoryFile(t, memoryPath, original)

	if err := idx.Touch(testID1); err != nil {
		t.Fatalf("Touch: %v", err)
	}
	if err := idx.Touch(testID1); err != nil {
		t.Fatalf("Touch twice: %v", err)
	}
	var hits int
	var lastUsed int64
	if err := idx.db.QueryRow(`SELECT hits, last_used_at FROM usage WHERE id = ?`, testID1).Scan(&hits, &lastUsed); err != nil {
		t.Fatal(err)
	}
	if hits != 2 || lastUsed <= 0 {
		t.Fatalf("usage = hits %d, last_used_at %d", hits, lastUsed)
	}
	if err := idx.Touch(testID2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("Touch withdrawn error = %v, want sql.ErrNoRows", err)
	}
	assertMemoryFile(t, memoryPath, original)
}

func TestUpsertWithdrawnRemovesFromIndex(t *testing.T) {
	idx := openIndex(t, filepath.Join(t.TempDir(), "index.db"))
	entry := memory.Entry{ID: testID1, Project: "global", Date: "2026-12-05", Content: "目录规则"}
	if err := idx.Upsert(entry); err != nil {
		t.Fatal(err)
	}
	entry.Content = ""
	entry.Status = "withdrawn"
	if err := idx.Upsert(entry); err != nil {
		t.Fatal(err)
	}
	assertNoHits(t, mustSearch(t, idx, "目录", SearchOptions{Scope: "all"}))
}

func TestUpsertRejectsInvalidEntryWithoutMutation(t *testing.T) {
	idx := openIndex(t, filepath.Join(t.TempDir(), "index.db"))
	valid := memory.Entry{ID: testID1, Project: "global", Date: "2026-12-05", Content: "目录规则"}
	if err := idx.Upsert(valid); err != nil {
		t.Fatal(err)
	}
	invalid := valid
	invalid.Content = strings.Repeat("字", 31)
	if err := idx.Upsert(invalid); err == nil {
		t.Fatal("invalid Upsert succeeded")
	}
	assertHitIDs(t, mustSearch(t, idx, "目录", SearchOptions{Scope: "all"}), testID1)
}

func TestRebuildReplacesCorruptIndex(t *testing.T) {
	memoryPath, indexPath := fixturePaths(t)
	writeMemoryFile(t, memoryPath, "# @global\n\n## 2026-12-05 · "+testID1+"\n损坏后重建\n")
	if err := os.WriteFile(indexPath, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(indexPath); err == nil {
		t.Fatal("Open corrupt index succeeded")
	}
	if err := Rebuild(memoryPath, indexPath); err != nil {
		t.Fatalf("Rebuild corrupt index: %v", err)
	}
	idx := openIndex(t, indexPath)
	assertHitIDs(t, mustSearch(t, idx, "重建", SearchOptions{Scope: "current"}), testID1)
	assertNoTempFiles(t, indexPath)
}

func TestRebuildRejectsMemoryAsIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.md")
	original := []byte("# @global\n\n## 2026-12-05 · " + testID1 + "\n不能覆盖真源\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Rebuild(path, path); err == nil {
		t.Fatal("Rebuild with memory.md as index path succeeded")
	}
	assertMemoryFile(t, path, original)
	assertNoTempFiles(t, path)
}

func TestRebuildRejectsIndexAliasOfMemory(t *testing.T) {
	dir := t.TempDir()
	memoryPath := filepath.Join(dir, "memory.md")
	indexPath := filepath.Join(dir, "index.db")
	original := []byte("# @global\n\n## 2026-12-05 · " + testID1 + "\n不能覆盖真源\n")
	if err := os.WriteFile(memoryPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(memoryPath, indexPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := Rebuild(memoryPath, indexPath); err == nil {
		t.Fatal("Rebuild with an index alias of memory.md succeeded")
	}
	assertMemoryFile(t, memoryPath, original)
	assertNoTempFiles(t, indexPath)
}

func TestRebuildFailurePreservesExistingIndex(t *testing.T) {
	memoryPath, indexPath := fixturePaths(t)
	writeMemoryFile(t, memoryPath, "# @global\n\n## 2026-12-05 · "+testID1+"\n保留旧索引\n")
	if err := Rebuild(memoryPath, indexPath); err != nil {
		t.Fatal(err)
	}
	writeMemoryFile(t, memoryPath, "# unknown\n")
	if err := Rebuild(memoryPath, indexPath); err == nil {
		t.Fatal("Rebuild malformed memory succeeded")
	}
	idx := openIndex(t, indexPath)
	assertHitIDs(t, mustSearch(t, idx, "旧索引", SearchOptions{Scope: "current"}), testID1)
	assertNoTempFiles(t, indexPath)
}

func TestRebuildReplacesIndexWithStaleWAL(t *testing.T) {
	memoryPath, indexPath := fixturePaths(t)
	writeMemoryFile(t, memoryPath, "# @global\n\n## 2026-12-05 · "+testID1+"\n旧索引\n")
	if err := Rebuild(memoryPath, indexPath); err != nil {
		t.Fatal(err)
	}
	old := openIndex(t, indexPath)
	if err := old.Upsert(memory.Entry{ID: testID2, Project: "global", Date: "2026-12-05", Content: "旧索引追加"}); err != nil {
		t.Fatal(err)
	}
	writeMemoryFile(t, memoryPath, "# @global\n\n## 2026-12-05 · "+testID1+"\n新索引\n")
	if err := Rebuild(memoryPath, indexPath); err != nil {
		t.Fatal(err)
	}
	fresh := openIndex(t, indexPath)
	assertHitIDs(t, mustSearch(t, fresh, "新索引", SearchOptions{Scope: "current"}), testID1)
	assertNoHits(t, mustSearch(t, fresh, "追加", SearchOptions{Scope: "all"}))
}

func TestRebuildEmptyDocumentReplacesIndex(t *testing.T) {
	memoryPath, indexPath := fixturePaths(t)
	writeMemoryFile(t, memoryPath, "")
	if err := Rebuild(memoryPath, indexPath); err != nil {
		t.Fatal(err)
	}
	idx := openIndex(t, indexPath)
	assertNoHits(t, mustSearch(t, idx, "目录", SearchOptions{Scope: "all"}))
}

func TestOpenErrorsAndClose(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("Open empty path succeeded")
	}
	dir := t.TempDir()
	blocked := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(blocked, "index.db")); err == nil {
		t.Fatal("Open through non-directory succeeded")
	}
	idx := openIndex(t, filepath.Join(dir, "index.db"))
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	if err := idx.Close(); err == nil {
		t.Fatal("second Close succeeded")
	}
	if _, err := idx.Search("目录", SearchOptions{}); err == nil {
		t.Fatal("Search on closed index succeeded")
	}
}

func TestSchemaContainsOnlyIndexTables(t *testing.T) {
	idx := openIndex(t, filepath.Join(t.TempDir(), "index.db"))
	rows, err := idx.db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'fts_memory_%' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names, ","); got != "fts_memory,memory_meta,usage" {
		t.Fatalf("tables = %s", got)
	}
}

func fixturePaths(t *testing.T) (memoryPath, indexPath string) {
	t.Helper()
	dir := t.TempDir()
	return filepath.Join(dir, "memory.md"), filepath.Join(dir, "index.db")
}

func writeMemoryFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func openIndex(t *testing.T, path string) *Index {
	t.Helper()
	idx, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	return idx
}

func mustSearch(t *testing.T, idx *Index, query string, opts SearchOptions) []Hit {
	t.Helper()
	hits, err := idx.Search(query, opts)
	if err != nil {
		t.Fatalf("Search(%q): %v", query, err)
	}
	return hits
}

func assertHitIDs(t *testing.T, hits []Hit, want ...string) {
	t.Helper()
	if len(hits) != len(want) {
		t.Fatalf("hits = %#v, want IDs %v", hits, want)
	}
	for i := range want {
		if hits[i].ID != want[i] {
			t.Fatalf("hits = %#v, want IDs %v", hits, want)
		}
	}
}

func assertNoHits(t *testing.T, hits []Hit) {
	t.Helper()
	if len(hits) != 0 {
		t.Fatalf("hits = %#v, want none", hits)
	}
}

func assertMemoryFile(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("memory.md changed: %q -> %q", want, got)
	}
}

func assertNoTempFiles(t *testing.T, indexPath string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(indexPath), "."+filepath.Base(indexPath)+".tmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("temporary files remain: %v", matches)
	}
}
