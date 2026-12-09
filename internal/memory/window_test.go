package memory

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func writeWindowFixture(t *testing.T, contents ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pending.jsonl")
	var cands []Candidate
	for i, content := range contents {
		cands = append(cands, Candidate{
			ID: "c" + string(rune('1'+i)), Content: content, Project: "demo",
			Source: "closeout", CreatedAt: "2026-12-08T00:00:00Z",
		})
	}
	data, err := marshalJSONL(cands)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadPendingWindowStopsBeforeExceedingChars(t *testing.T) {
	path := writeWindowFixture(t, "第一条", "第二条", "第三条")
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	// Chars counts the raw line including its LF, so the budget must too.
	budget := utf8.RuneCountInString(lines[0]+"\n") + utf8.RuneCountInString(lines[1]+"\n")

	w, err := ReadPendingWindow(path, budget, 500)
	if err != nil {
		t.Fatal(err)
	}
	if w.Read != 2 || w.Skipped != 1 || w.Total != 3 {
		t.Fatalf("window = %+v", w)
	}
	if w.Chars != budget {
		t.Fatalf("chars = %d, want %d (raw lines including LF)", w.Chars, budget)
	}
	if w.Candidates[0].Content != "第一条" || w.Candidates[1].Content != "第二条" {
		t.Fatalf("FIFO order lost: %+v", w.Candidates)
	}
}

func TestReadPendingWindowSingleOversizeCandidateIsIntact(t *testing.T) {
	long := strings.Repeat("长", 100_000)
	path := writeWindowFixture(t, long)
	w, err := ReadPendingWindow(path, 10, 500)
	if err != nil {
		t.Fatal(err)
	}
	if w.Read != 1 || w.Chars <= 10 {
		t.Fatalf("window = %+v", w)
	}
	if w.Candidates[0].Content != long {
		t.Fatal("long candidate was truncated or split")
	}
}

func TestReadPendingWindowStopsAtCandidateLimit(t *testing.T) {
	path := writeWindowFixture(t, "a", "b", "c")
	w, err := ReadPendingWindow(path, 1_000_000, 2)
	if err != nil {
		t.Fatal(err)
	}
	if w.Read != 2 || w.Skipped != 1 {
		t.Fatalf("window = %+v", w)
	}
}

func TestReadPendingWindowMissingFileIsEmpty(t *testing.T) {
	w, err := ReadPendingWindow(filepath.Join(t.TempDir(), "none.jsonl"), 10, 10)
	if err != nil || w.Total != 0 || w.Read != 0 {
		t.Fatalf("window = %+v err=%v", w, err)
	}
}

func TestReadPendingWindowRejectsMissingFinalLF(t *testing.T) {
	path := writeWindowFixture(t, "第一条")
	data, _ := os.ReadFile(path)
	if err := os.WriteFile(path, bytes.TrimSuffix(data, []byte{'\n'}), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := ReadPendingWindow(path, 1_000, 500)
	if err == nil || !strings.Contains(err.Error(), "JSONL must end with LF") {
		t.Fatalf("err = %v, want missing final LF", err)
	}
	if len(w.Candidates) != 0 {
		t.Fatalf("candidates = %+v, want none", w.Candidates)
	}
}

func TestReadPendingWindowRejectsBlankLine(t *testing.T) {
	path := writeWindowFixture(t, "第一条", "第二条")
	data, _ := os.ReadFile(path)
	data = bytes.Replace(data, []byte{'\n'}, []byte{'\n', '\n'}, 1)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadPendingWindow(path, 1_000, 500)
	if err == nil || !strings.Contains(err.Error(), "blank") {
		t.Fatalf("err = %v, want blank line", err)
	}
}

func TestReadPendingWindowDefaultsWhenBudgetNonPositive(t *testing.T) {
	path := writeWindowFixture(t, "第一条", "第二条")
	w, err := ReadPendingWindow(path, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if w.Read != 2 || w.Skipped != 0 || w.Total != 2 {
		t.Fatalf("window = %+v", w)
	}
	if w.Chars <= 0 || len(w.Candidates) != 2 {
		t.Fatalf("defaults not applied: %+v", w)
	}
}
