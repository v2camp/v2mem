package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestOpenStampsSchemaUserVersion(t *testing.T) {
	s := newTestStore(t)
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != CurrentSchemaVersion {
		t.Fatalf("user_version = %d, want %d", v, CurrentSchemaVersion)
	}
}

// 版本已是最新时不再跑迁移：删掉一个热点索引后重开，索引不应被补回来。
func TestOpenSkipsMigrationsWhenUserVersionCurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DROP INDEX ix_obs_source_seq`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='ix_obs_source_seq'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("user_version 已是最新时不应再跑索引迁移")
	}
}

// 派生边没有读侧消费者，candidates.memory_id + memory_evidence 已足够表达来源。
// 留表只会让每个采纳/GC 事务多一次写和一次清理。
func TestSchemaHasNoEdgesTable(t *testing.T) {
	s := newTestStore(t)
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='edges'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("edges 表应删除，got %d", n)
	}
}

// 旧窗口游标已由 evidence_sources.cursor_seq 接管，distill_runs 不再需要 window_key。
func TestSchemaHasNoDistillWindowKey(t *testing.T) {
	s := newTestStore(t)
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('distill_runs') WHERE name='window_key'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("distill_runs.window_key 应删除，got %d", n)
	}
}
