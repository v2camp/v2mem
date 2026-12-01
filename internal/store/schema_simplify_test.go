package store

import "testing"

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
