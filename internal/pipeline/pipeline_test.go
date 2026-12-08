package pipeline

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
)

type stubCompleter struct {
	reply  string
	err    error
	calls  int
	prompt string
}

func (s *stubCompleter) Complete(_ context.Context, prompt string) (string, error) {
	s.calls++
	s.prompt = prompt
	return s.reply, s.err
}

func seedPending(t *testing.T, dir string, contents ...string) string {
	t.Helper()
	path := filepath.Join(dir, "pending.jsonl")
	for i, content := range contents {
		err := memory.AppendPending(path, memory.Candidate{
			ID:        "cand-" + string(rune('a'+i)),
			Content:   content,
			Project:   "demo",
			Source:    "closeout",
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestShouldTriggerBatchSizeAndMaxWait(t *testing.T) {
	cfg := Config{BatchSize: 3, MaxWait: 2 * time.Hour, Mode: "batch"}
	now := time.Now()
	if ShouldTrigger(0, time.Time{}, now, cfg) {
		t.Fatal("empty pending must not trigger")
	}
	if ShouldTrigger(2, now.Add(-10*time.Minute), now, cfg) {
		t.Fatal("2 fresh candidates must not trigger")
	}
	if !ShouldTrigger(3, now.Add(-10*time.Minute), now, cfg) {
		t.Fatal("3 candidates must trigger")
	}
	if !ShouldTrigger(1, now.Add(-3*time.Hour), now, cfg) {
		t.Fatal("oldest beyond max wait must trigger")
	}
	cfg.Mode = "realtime"
	if !ShouldTrigger(1, now, now, cfg) {
		t.Fatal("realtime must trigger on one candidate")
	}
}

func TestRunWritesFactsAndRebuildsIndex(t *testing.T) {
	dir := t.TempDir()
	pending := seedPending(t, dir, "旧决策一", "旧决策二", "旧决策三")
	completer := &stubCompleter{reply: `[
		{"id":"cand-a","facts":["数据库不放进同步目录"]},
		{"id":"cand-b","facts":["构建默认关闭 CGO"]},
		{"id":"cand-c","facts":[]}
	]`}
	input := Input{
		PendingPath:  pending,
		EvictionPath: filepath.Join(dir, "eviction.jsonl"),
		MemoryPath:   filepath.Join(dir, "memory.md"),
		IndexPath:    filepath.Join(dir, "mem.db"),
		Project:      "demo",
		Completer:    completer,
	}
	report, err := Run(context.Background(), Config{BatchSize: 3, MaxWait: 2 * time.Hour, Mode: "batch"}, input)
	if err != nil {
		t.Fatal(err)
	}
	if !report.Triggered || report.Processed != 3 || report.Adopted != 2 || report.Evicted != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	doc, err := memory.Parse(input.MemoryPath)
	if err != nil || len(doc.Entries) != 2 {
		t.Fatalf("memory doc: %+v err=%v", doc, err)
	}
	idx, err := index.Open(input.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	hits, err := idx.Search("同步目录", index.SearchOptions{Scope: "all", Limit: 5})
	if err != nil || len(hits) != 1 {
		t.Fatalf("index not rebuilt: %+v err=%v", hits, err)
	}
	left, err := memory.ReadPending(pending)
	if err != nil || len(left) != 0 {
		t.Fatalf("pending not consumed: %+v err=%v", left, err)
	}
	records, err := memory.ListEviction(input.EvictionPath, memory.EvictionFilter{Reason: memory.EvictionLowValue})
	if err != nil || len(records) != 1 {
		t.Fatalf("low value eviction: %+v err=%v", records, err)
	}
	if strings.Contains(completer.prompt, "完整会话") {
		t.Fatalf("prompt must not request full session: %s", completer.prompt)
	}
}

func TestRunSkipsFactsAlreadyPresent(t *testing.T) {
	dir := t.TempDir()
	memoryPath := filepath.Join(dir, "memory.md")
	if err := memory.WriteAtomic(memoryPath, memory.Document{Entries: []memory.Entry{{
		ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV", Project: "demo", Date: "2026-12-05", Content: "已经存在的结论",
	}}}); err != nil {
		t.Fatal(err)
	}
	pending := seedPending(t, dir, "候选一", "候选二", "候选三")
	completer := &stubCompleter{reply: `[
		{"id":"cand-a","facts":["已经存在的结论"]},
		{"id":"cand-b","facts":["新的结论"]},
		{"id":"cand-c","facts":[]}
	]`}
	input := Input{
		PendingPath: pending, EvictionPath: filepath.Join(dir, "eviction.jsonl"),
		MemoryPath: memoryPath, Project: "demo", Completer: completer,
	}
	report, err := Run(context.Background(), Config{BatchSize: 3, MaxWait: time.Hour, Mode: "batch"}, input)
	if err != nil {
		t.Fatal(err)
	}
	if report.Adopted != 1 || report.Evicted != 1 {
		t.Fatalf("duplicate fact not skipped: %+v", report)
	}
	doc, err := memory.Parse(memoryPath)
	if err != nil || len(doc.Entries) != 2 {
		t.Fatalf("doc=%+v err=%v", doc, err)
	}
}

func TestRunModelFailureEvictsWithoutRetry(t *testing.T) {
	dir := t.TempDir()
	pending := seedPending(t, dir, "候选一", "候选二", "候选三")
	completer := &stubCompleter{err: errors.New("both unavailable")}
	input := Input{
		PendingPath:  pending,
		EvictionPath: filepath.Join(dir, "eviction.jsonl"),
		MemoryPath:   filepath.Join(dir, "memory.md"),
		Project:      "demo",
		Completer:    completer,
	}
	report, err := Run(context.Background(), Config{BatchSize: 3, MaxWait: 2 * time.Hour, Mode: "batch"}, input)
	if err != nil {
		t.Fatal(err)
	}
	if report.Evicted != 3 || report.Adopted != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if completer.calls != 1 {
		t.Fatalf("model must be called once, got %d", completer.calls)
	}
	records, err := memory.ListEviction(input.EvictionPath, memory.EvictionFilter{Reason: memory.EvictionModelDown})
	if err != nil || len(records) != 3 {
		t.Fatalf("model failure eviction: %+v err=%v", records, err)
	}
}

func TestRunInvalidOutputEvictsWholeCandidate(t *testing.T) {
	dir := t.TempDir()
	pending := seedPending(t, dir, "候选一", "候选二", "候选三")
	completer := &stubCompleter{reply: `[{"id":"cand-a","facts":["合法事实","` + strings.Repeat("太", 31) + `"]},{"id":"cand-b","facts":[]}]`}
	input := Input{
		PendingPath:  pending,
		EvictionPath: filepath.Join(dir, "eviction.jsonl"),
		MemoryPath:   filepath.Join(dir, "memory.md"),
		Project:      "demo",
		Completer:    completer,
	}
	report, err := Run(context.Background(), Config{BatchSize: 3, MaxWait: 2 * time.Hour, Mode: "batch"}, input)
	if err != nil {
		t.Fatal(err)
	}
	if report.Adopted != 0 || report.Evicted != 3 {
		t.Fatalf("unexpected report: %+v", report)
	}
	records, err := memory.ListEviction(input.EvictionPath, memory.EvictionFilter{})
	if err != nil || len(records) != 3 {
		t.Fatalf("evictions: %+v err=%v", records, err)
	}
	reasons := map[string]int{}
	for _, record := range records {
		reasons[record.Reason]++
	}
	if reasons[memory.EvictionInvalidOutput] != 1 || reasons[memory.EvictionLowValue] != 1 || reasons[memory.EvictionMissingCandidate] != 1 {
		t.Fatalf("unexpected reasons: %+v", reasons)
	}
}

func TestRunRejectsMissingInputAndCompleter(t *testing.T) {
	if _, err := Run(context.Background(), Config{}, Input{}); err == nil {
		t.Fatal("missing pending path must fail")
	}
	dir := t.TempDir()
	pending := seedPending(t, dir, "候选一", "候选二", "候选三")
	input := Input{
		PendingPath:  pending,
		EvictionPath: filepath.Join(dir, "eviction.jsonl"),
		MemoryPath:   filepath.Join(dir, "memory.md"),
	}
	if _, err := Run(context.Background(), Config{BatchSize: 3, MaxWait: time.Hour, Mode: "batch"}, input); err == nil {
		t.Fatal("missing completer must fail")
	}
}

func TestPipelineHelpersHandleFallbacksAndBadDates(t *testing.T) {
	if got := projectOrGlobal("", "fallback"); got != "fallback" {
		t.Fatalf("project fallback = %q", got)
	}
	if got := projectOrGlobal("", ""); got != "global" {
		t.Fatalf("global fallback = %q", got)
	}
	if got := candidateDate(memory.Candidate{CreatedAt: "not-a-date"}); len(got) != 10 {
		t.Fatalf("bad date fallback = %q", got)
	}
	if oldestCandidate([]memory.Candidate{{CreatedAt: "bad"}}).IsZero() != true {
		t.Fatal("bad timestamps must leave oldest zero")
	}
	if ShouldTrigger(1, time.Time{}, time.Now(), Config{BatchSize: 3, Mode: "batch"}) {
		t.Fatal("unknown oldest must not trigger batch")
	}
}

func TestRunProcessesOnlyWindowAndLeavesRest(t *testing.T) {
	dir := t.TempDir()
	path := seedPending(t, dir, "甲", "乙", "丙", "丁")
	stub := &stubCompleter{reply: `[{"id":"cand-a","facts":["一"]},{"id":"cand-b","facts":["二"]}]`}
	report, err := Run(context.Background(), Config{WindowCandidates: 2}, Input{
		PendingPath: path, MemoryPath: filepath.Join(dir, "memory.md"),
		EvictionPath: filepath.Join(dir, "eviction.jsonl"), Completer: stub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Processed != 2 || report.Skipped != 2 {
		t.Fatalf("report = %+v", report)
	}
	left, _ := memory.ReadPending(path)
	if len(left) != 2 {
		t.Fatalf("remaining = %d, want 2", len(left))
	}
}

func TestRunTimeoutLeavesWindowPending(t *testing.T) {
	dir := t.TempDir()
	path := seedPending(t, dir, "甲", "乙")
	stub := &stubCompleter{err: context.DeadlineExceeded}
	report, err := Run(context.Background(), Config{WindowCandidates: 2, BatchSize: 2}, Input{
		PendingPath: path, MemoryPath: filepath.Join(dir, "memory.md"),
		EvictionPath: filepath.Join(dir, "eviction.jsonl"), Completer: stub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !report.TimedOut || report.Evicted != 0 || report.ModelFailed {
		t.Fatalf("report = %+v", report)
	}
	if report.Processed != 2 || stub.calls != 1 {
		t.Fatalf("processed = %d calls = %d", report.Processed, stub.calls)
	}
	left, _ := memory.ReadPending(path)
	if len(left) != 2 {
		t.Fatalf("timeout must keep pending, got %d", len(left))
	}
}

// A production CLI/ollama timeout arrives as a plain error string, so the
// pipeline must also inspect the context instead of only the error chain.
func TestRunTimeoutDetectedFromContext(t *testing.T) {
	dir := t.TempDir()
	path := seedPending(t, dir, "甲", "乙")
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	stub := &stubCompleter{err: errors.New("signal: killed")}
	report, err := Run(ctx, Config{WindowCandidates: 2, BatchSize: 2}, Input{
		PendingPath: path, MemoryPath: filepath.Join(dir, "memory.md"),
		EvictionPath: filepath.Join(dir, "eviction.jsonl"), Completer: stub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !report.TimedOut || report.Evicted != 0 || report.ModelFailed {
		t.Fatalf("report = %+v", report)
	}
	left, _ := memory.ReadPending(path)
	if len(left) != 2 {
		t.Fatalf("context timeout must keep pending, got %d", len(left))
	}
}

// pendingFirstLineChars returns the rune count of the file's first raw line,
// including its trailing LF, matching memory.ReadPendingWindow's budget.
func pendingFirstLineChars(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.IndexByte(data, '\n')
	if i < 0 {
		t.Fatalf("pending file must end lines with LF: %q", data)
	}
	return utf8.RuneCountInString(string(data[:i+1]))
}

func TestRunRespectsCharWindow(t *testing.T) {
	dir := t.TempDir()
	path := seedPending(t, dir, "甲", "乙")
	stub := &stubCompleter{reply: `[{"id":"cand-a","facts":["一"]}]`}
	report, err := Run(context.Background(), Config{
		BatchSize: 2, WindowChars: pendingFirstLineChars(t, path), WindowCandidates: 500,
	}, Input{
		PendingPath: path, MemoryPath: filepath.Join(dir, "memory.md"),
		EvictionPath: filepath.Join(dir, "eviction.jsonl"), Completer: stub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Processed != 1 || report.Skipped != 1 {
		t.Fatalf("report = %+v", report)
	}
	if strings.Contains(stub.prompt, "cand-b") {
		t.Fatalf("prompt must not contain the second candidate: %s", stub.prompt)
	}
	left, _ := memory.ReadPending(path)
	if len(left) != 1 || left[0].ID != "cand-b" {
		t.Fatalf("remaining = %+v, want cand-b only", left)
	}
}

func TestRunAuthErrorEvictsOnlyWindow(t *testing.T) {
	dir := t.TempDir()
	path := seedPending(t, dir, "甲", "乙", "丙")
	stub := &stubCompleter{err: errors.New("Authentication required")}
	report, err := Run(context.Background(), Config{WindowCandidates: 2}, Input{
		PendingPath: path, MemoryPath: filepath.Join(dir, "memory.md"),
		EvictionPath: filepath.Join(dir, "eviction.jsonl"), Completer: stub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Evicted != 2 || !report.ModelFailed || report.TimedOut {
		t.Fatalf("report = %+v", report)
	}
	if report.Reasons[memory.EvictionModelDown] != 2 {
		t.Fatalf("reasons = %+v", report.Reasons)
	}
	left, _ := memory.ReadPending(path)
	if len(left) != 1 {
		t.Fatalf("remaining = %d, want 1", len(left))
	}
}

func TestRunBelowThresholdDoesNothing(t *testing.T) {
	dir := t.TempDir()
	pending := seedPending(t, dir, "候选一")
	completer := &stubCompleter{reply: `[]`}
	input := Input{
		PendingPath:  pending,
		EvictionPath: filepath.Join(dir, "eviction.jsonl"),
		MemoryPath:   filepath.Join(dir, "memory.md"),
		Project:      "demo",
		Completer:    completer,
	}
	report, err := Run(context.Background(), Config{BatchSize: 3, MaxWait: 2 * time.Hour, Mode: "batch"}, input)
	if err != nil {
		t.Fatal(err)
	}
	if report.Triggered || completer.calls != 0 {
		t.Fatalf("unexpected run: %+v calls=%d", report, completer.calls)
	}
}
