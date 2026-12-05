package main

import (
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
)

func seedMemoryApply(t *testing.T) (newHookPaths, string, string) {
	t.Helper()
	paths := setupNewHookHome(t)
	first := "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	second := "mem_01ARZ3NDEKTSV4RRFFQ69G5FAW"
	if err := memory.WriteAtomic(paths.MemoryPath, memory.Document{Entries: []memory.Entry{
		{ID: first, Project: "demo", Date: "2026-12-05", Content: "旧结论一"},
		{ID: second, Project: "demo", Date: "2026-12-05", Content: "旧结论二"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := index.Rebuild(paths.MemoryPath, paths.IndexPath); err != nil {
		t.Fatal(err)
	}
	return paths, first, second
}

func TestApplyMemoryPatchModifyAndDelete(t *testing.T) {
	paths, first, second := seedMemoryApply(t)
	report, err := applyMemoryPatch(map[string]any{
		"modify": []any{map[string]any{"id": first, "content": "新结论一"}},
		"delete": []any{second},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Modified != 1 || report.Deleted != 1 {
		t.Fatalf("report = %+v", report)
	}
	doc, err := memory.Parse(paths.MemoryPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Entries) != 2 || doc.Entries[0].Content != "新结论一" || doc.Entries[1].Status != "withdrawn" {
		t.Fatalf("doc = %+v", doc.Entries)
	}
	evictions, err := memory.ListEviction(paths.EvictionPath, memory.EvictionFilter{Reason: memory.EvictionUserDeleted})
	if err != nil || len(evictions) != 1 || evictions[0].Content != "旧结论二" {
		t.Fatalf("evictions = %+v err=%v", evictions, err)
	}
	idx, err := index.Open(paths.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	hits, err := idx.Search("旧结论二", index.SearchOptions{Scope: "all", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range hits {
		if hit.Content == "旧结论二" {
			t.Fatalf("withdrawn memory still searchable: %+v", hit)
		}
	}
}

func TestApplyMemoryPatchMergeAndRejectBadID(t *testing.T) {
	paths, first, second := seedMemoryApply(t)
	report, err := applyMemoryPatch(map[string]any{
		"merge": []any{map[string]any{"ids": []any{first, second}, "content": "合并后的结论"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Merged != 1 || report.Created != 1 {
		t.Fatalf("report = %+v", report)
	}
	doc, err := memory.Parse(paths.MemoryPath)
	if err != nil {
		t.Fatal(err)
	}
	active := 0
	for _, entry := range doc.Entries {
		if entry.Status == "" {
			active++
			if entry.Content != "合并后的结论" || !strings.HasPrefix(entry.ID, "mem_") {
				t.Fatalf("merged entry = %+v", entry)
			}
		}
	}
	if active != 1 {
		t.Fatalf("active entries = %d", active)
	}
	if _, err := applyMemoryPatch(map[string]any{"delete": []any{"missing"}}); err == nil {
		t.Fatal("missing ID must fail")
	}
}
