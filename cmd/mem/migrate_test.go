package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
	_ "modernc.org/sqlite"
)

func makeMigrateLegacyDB(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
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
		provenance TEXT, access_count INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("需要模型拆分的旧记忆", 5)
	for _, row := range []struct{ id, content string }{{"short", "旧库短期记忆"}, {"long", long}} {
		if _, err := db.Exec(`INSERT INTO memories
			(id, content, project, created_at, updated_at, last_seen_at, origin_device)
			VALUES (?, ?, 'alpha', 1700000000, 1700000000, 1700000000, 'test')`, row.id, row.content); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrateCommandDefaultsSplitAndRebuildIndex(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{"V2MEM_PROVIDER", "V2MEM_MODEL", "OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_MODEL"} {
		t.Setenv(key, "")
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if len(body.Messages) == 0 || !strings.Contains(body.Messages[len(body.Messages)-1].Content, "需要模型拆分") {
			t.Errorf("model did not receive legacy content: %+v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"[\"拆分事实一\",\"拆分事实二\"]"}}]}`)
	}))
	defer server.Close()
	cfg := map[string]any{"mode": "api", "provider": "deepseek", "model": "deepseek-flash", "api_key": "test", "base_url": server.URL}
	if err := os.MkdirAll(filepath.Join(home, ".v2mem"), 0o755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(home, ".v2mem", "model.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, ".v2mem", "mem.db")
	makeMigrateLegacyDB(t, dbPath)
	indexPath := filepath.Join(home, ".v2mem", "index", "mem.db")
	if err := os.MkdirAll(filepath.Dir(indexPath), 0o755); err != nil {
		t.Fatal(err)
	}
	stale, err := sql.Open("sqlite", indexPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = stale.Exec(`CREATE TABLE memory_meta (id TEXT, content TEXT, content_idx TEXT, project TEXT, date TEXT);
		INSERT INTO memory_meta VALUES ('stale', 'obsolete', 'obsolete', 'alpha', '2026-01-01');`)
	stale.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := captureStdout(t, func() error { return cmdMigrate(nil) }); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("model calls = %d, want 1", calls.Load())
	}
	doc, err := memory.Parse(filepath.Join(home, ".v2mem", "store", "memory.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Entries) != 3 {
		t.Fatalf("got %d entries, want 3", len(doc.Entries))
	}
	idx, err := index.Open(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	hits, err := idx.Search("obsolete", index.SearchOptions{Scope: "all"})
	if err != nil || len(hits) != 0 {
		t.Fatalf("stale index row survived rebuild: hits=%+v err=%v", hits, err)
	}
	hits, err = idx.Search("拆分事实", index.SearchOptions{Project: "alpha"})
	if err != nil || len(hits) != 2 {
		t.Fatalf("rebuilt index missing split memories: hits=%+v err=%v", hits, err)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("legacy DB removed: %v", err)
	}
}

func TestMigrateCommandDryRunDoesNotCallModelOrWrite(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dbPath := filepath.Join(home, ".v2mem", "mem.db")
	makeMigrateLegacyDB(t, dbPath)
	// An invalid model config proves dry-run never initializes the model.
	if err := os.WriteFile(filepath.Join(home, ".v2mem", "model.json"), []byte(`{"mode":"bad"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error { return cmdMigrate([]string{"--dry-run", "--json"}) })
	if err != nil {
		t.Fatal(err)
	}
	var report memory.MigrationReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("bad JSON report %q: %v", out, err)
	}
	if !report.DryRun || report.Migrated != 1 || report.Unsplittable != 1 {
		t.Fatalf("unexpected dry-run report: %+v", report)
	}
	for _, path := range []string{
		filepath.Join(home, ".v2mem", "store", "memory.md"),
		filepath.Join(home, ".v2mem", "store", "eviction.jsonl"),
		filepath.Join(home, ".v2mem", "index", "mem.db"),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("dry-run wrote %s: %v", path, err)
		}
	}
}

func TestMigrateCommandIsDispatched(t *testing.T) {
	if err := dispatch([]string{"migrate", "--help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("migrate dispatch = %v, want flag.ErrHelp", err)
	}
}

func TestMigrateCommandMalformedModelOutputEvictsOriginal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"not a JSON array"}}]}`)
	}))
	defer server.Close()
	if err := os.MkdirAll(filepath.Join(home, ".v2mem"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{"mode": "api", "provider": "deepseek", "model": "deepseek-flash", "api_key": "test", "base_url": server.URL}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(home, ".v2mem", "model.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, ".v2mem", "mem.db")
	makeMigrateLegacyDB(t, dbPath)
	out, err := captureStdout(t, func() error { return cmdMigrate([]string{"--json"}) })
	if err != nil {
		t.Fatalf("malformed model output aborted migration: %v", err)
	}
	var report memory.MigrationReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if report.Migrated != 1 || report.Unsplittable != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	records, err := memory.ListEviction(filepath.Join(home, ".v2mem", "store", "eviction.jsonl"), memory.EvictionFilter{Reason: memory.EvictionUnsplittable})
	if err != nil || len(records) != 1 || !strings.Contains(records[0].Content, "需要模型拆分") {
		t.Fatalf("original legacy row not evicted: %+v %v", records, err)
	}
}

func TestMigrateCommandRejectsMissingSourceAndUnknownFlags(t *testing.T) {
	if err := cmdMigrate([]string{"--db", filepath.Join(t.TempDir(), "missing.db")}); err == nil {
		t.Fatal("expected missing source error")
	}
	if err := cmdMigrate([]string{"--unknown"}); err == nil {
		t.Fatal("expected unknown flag error")
	}
	if err := cmdMigrate([]string{"unexpected"}); err == nil {
		t.Fatal("expected positional argument error")
	}
}

func TestParseLegacySplit(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []string
		bad  bool
	}{
		{raw: `["第一条","第二条"]`, want: []string{"第一条", "第二条"}},
		{raw: "```json\n[\"代码块\"]\n```", want: []string{"代码块"}},
		{raw: `[]`, want: []string{}},
		{raw: `not json`, bad: true},
		{raw: `{"content":"wrong shape"}`, bad: true},
	} {
		got, err := parseLegacySplit(tc.raw)
		if tc.bad {
			if err == nil {
				t.Errorf("parseLegacySplit(%q) should fail", tc.raw)
			}
			continue
		}
		if err != nil || strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("parseLegacySplit(%q) = %v, %v; want %v", tc.raw, got, err, tc.want)
		}
	}
}

func TestMigrateCommandUsesModelAndReportsUnsplittableWhenUnavailable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".v2mem"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".v2mem", "model.json"), []byte(`{"mode":"off"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, ".v2mem", "mem.db")
	makeMigrateLegacyDB(t, dbPath)
	out, err := captureStdout(t, func() error { return cmdMigrate([]string{"--json"}) })
	if err != nil {
		t.Fatal(err)
	}
	var report memory.MigrationReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if report.Migrated != 1 || report.Unsplittable != 1 || report.BackupPath == "" {
		t.Fatalf("unexpected report: %+v", report)
	}
	records, err := memory.ListEviction(filepath.Join(home, ".v2mem", "store", "eviction.jsonl"), memory.EvictionFilter{Reason: memory.EvictionUnsplittable})
	if err != nil || len(records) != 1 {
		t.Fatalf("missing unsplittable eviction: %+v %v", records, err)
	}
}
