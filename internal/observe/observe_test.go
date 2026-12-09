package observe

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/memory"
)

func TestCurrentWeekAndParseWeekID(t *testing.T) {
	// 2026-12-07 is a Monday, so it must start its own ISO week.
	monday := time.Date(2026, time.December, 7, 9, 30, 0, 0, time.Local)
	week := CurrentWeek(monday)
	if week.ID != "2026-W50" {
		t.Fatalf("week id = %q, want 2026-W50", week.ID)
	}
	if got := week.Start.Format("2006-01-02 15:04"); got != "2026-12-07 00:00" {
		t.Fatalf("week start = %q", got)
	}
	if got := week.End.Format("2006-01-02"); got != "2026-12-14" {
		t.Fatalf("week end = %q", got)
	}

	// Sunday belongs to the week that started on the previous Monday.
	sunday := time.Date(2026, time.December, 13, 23, 0, 0, 0, time.Local)
	if got := CurrentWeek(sunday).ID; got != "2026-W50" {
		t.Fatalf("sunday week id = %q, want 2026-W50", got)
	}

	parsed, err := ParseWeekID("2026-W50")
	if err != nil {
		t.Fatalf("ParseWeekID: %v", err)
	}
	if !parsed.Start.Equal(week.Start) {
		t.Fatalf("parsed start = %v, want %v", parsed.Start, week.Start)
	}

	for _, bad := range []string{"", "2026", "2026-50", "2026-W0", "2026-W54", "2021-W53", "abcd-W01", "26-W01"} {
		if _, err := ParseWeekID(bad); err == nil {
			t.Errorf("ParseWeekID(%q) should fail", bad)
		}
	}
}

func TestParseWeekIDHandlesYearBoundary(t *testing.T) {
	// ISO week-year: 2027-01-01 belongs to 2026-W53.
	week, err := ParseWeekID("2026-W53")
	if err != nil {
		t.Fatalf("ParseWeekID(2026-W53): %v", err)
	}
	if got := week.Start.Format("2006-01-02"); got != "2026-12-28" {
		t.Fatalf("2026-W53 start = %q, want 2026-12-28", got)
	}
}

func seedMetrics(t *testing.T, dir string, day string, metric memory.Metric) {
	t.Helper()
	metric.Day = day
	if err := memory.AppendMetric(dir, day, metric); err != nil {
		t.Fatalf("AppendMetric(%s): %v", day, err)
	}
}

func TestBuildAggregatesWeekAndFlagsModelFailure(t *testing.T) {
	root := t.TempDir()
	metricsDir := filepath.Join(root, "metrics")
	// Metrics reject future days, so the fixture week must be in the past.
	now := time.Now()
	week := CurrentWeek(now.AddDate(0, 0, -14))
	day1 := week.Start.AddDate(0, 0, 1).Format("2006-01-02")
	day2 := week.Start.AddDate(0, 0, 2).Format("2006-01-02")
	outside := week.Start.AddDate(0, 0, -3).Format("2006-01-02")
	inWeek := week.Start.AddDate(0, 0, 1)
	inWeek2 := week.Start.AddDate(0, 0, 2)

	seedMetrics(t, metricsDir, day1, memory.Metric{
		Captured: 4, Pending: 4, Filtered: map[string]int{"progress": 2},
		Distilled: 3, Evicted: 1, EvictionReasons: map[string]int{"low_value": 1},
		Searches: 5, EffectiveHits: 4,
	})
	seedMetrics(t, metricsDir, day2, memory.Metric{
		Captured: 2, Pending: 2, Distilled: 0, Evicted: 2,
		EvictionReasons: map[string]int{memory.EvictionModelDown: 2},
		ModelFailures:   1,
	})
	// Outside the target week: must not be counted.
	seedMetrics(t, metricsDir, outside, memory.Metric{Captured: 99, Distilled: 99})

	memoryPath := filepath.Join(root, "store", "memory.md")
	if err := os.MkdirAll(filepath.Dir(memoryPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := memory.WriteAtomic(memoryPath, memory.Document{Entries: []memory.Entry{
		{ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV", Project: "v2mem", Date: inWeek.Format("2006-01-02"), Content: "构建默认关闭 CGO"},
		{ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAW", Project: "global", Date: "2020-11-20", Content: "记忆库固定放 ~/.v2mem"},
		{ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAX", Project: "v2mem", Date: inWeek2.Format("2006-01-02"), Status: "withdrawn"},
	}}); err != nil {
		t.Fatal(err)
	}

	evictionPath := filepath.Join(root, "eviction.jsonl")
	for _, record := range []memory.EvictionRecord{
		{ID: "ev-1", Content: "正在运行测试", Reason: memory.EvictionLowValue, Project: "v2mem", Source: "stop", CreatedAt: inWeek.Add(10 * time.Hour).UTC().Format(time.RFC3339)},
		{ID: "ev-2", Content: "模型没响应", Reason: memory.EvictionModelDown, Project: "v2mem", Source: "stop", CreatedAt: inWeek2.Add(10 * time.Hour).UTC().Format(time.RFC3339)},
		{ID: "ev-3", Content: "上个月的丢弃", Reason: memory.EvictionDuplicate, Project: "v2mem", Source: "stop", CreatedAt: week.Start.AddDate(0, 0, -20).UTC().Format(time.RFC3339)},
	} {
		if err := memory.AppendEviction(evictionPath, record); err != nil {
			t.Fatal(err)
		}
	}

	pendingPath := filepath.Join(root, "pending.jsonl")
	if err := memory.AppendPending(pendingPath, memory.Candidate{
		ID: "cand-1", Content: "待提炼候选", Project: "v2mem", Source: "closeout",
		CreatedAt: now.Add(-3 * time.Hour).UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	input := Paths(root)
	input.Now = now
	report, err := Build(input, week, 20)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if report.Week != week.ID || report.Days != 2 {
		t.Fatalf("week=%s days=%d, want %s / 2", report.Week, report.Days, week.ID)
	}
	if report.Admission.Count != 6 || report.Admission.Total != 8 {
		t.Fatalf("admission = %d/%d, want 6/8", report.Admission.Count, report.Admission.Total)
	}
	if report.Process.Count != 3 || report.Process.Total != 4 {
		t.Fatalf("process = %d/%d, want 3/4", report.Process.Count, report.Process.Total)
	}
	if report.Retain.Count != 3 || report.Discard.Count != 3 {
		t.Fatalf("retain/discard = %d/%d, want 3/3", report.Retain.Count, report.Discard.Count)
	}
	if report.Usage.Count != 4 || report.Usage.Total != 5 {
		t.Fatalf("usage = %d/%d, want 4/5", report.Usage.Count, report.Usage.Total)
	}

	if report.Memories.Total != 3 || report.Memories.Active != 2 || report.Memories.Week != 2 {
		t.Fatalf("memories = %+v, want total 3 active 2 week 2", report.Memories)
	}
	if len(report.Memories.Items) != 3 {
		t.Fatalf("memory items = %d, want 3", len(report.Memories.Items))
	}
	// Newest first.
	if report.Memories.Items[0].Date != inWeek2.Format("2006-01-02") {
		t.Fatalf("items not sorted newest first: %+v", report.Memories.Items)
	}

	if report.Evictions.Total != 3 || report.Evictions.Week != 2 {
		t.Fatalf("evictions = %+v, want total 3 week 2", report.Evictions)
	}
	if report.Evictions.Reasons[memory.EvictionModelDown] != 1 {
		t.Fatalf("week reasons = %+v", report.Evictions.Reasons)
	}

	if report.Pending.Count != 1 || report.Pending.Age == "" {
		t.Fatalf("pending = %+v", report.Pending)
	}

	levels := map[string]string{}
	for _, finding := range report.Findings {
		levels[finding.Stage] = finding.Level
	}
	if levels["加工"] != "bad" {
		t.Fatalf("model failure must be a bad 加工 finding, got %+v", report.Findings)
	}
	if levels["同步"] != "warn" {
		t.Fatalf("missing sync must warn, got %+v", report.Findings)
	}
}

func TestBuildOnEmptyInstallationReportsGaps(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, time.December, 9, 12, 0, 0, 0, time.Local)
	input := Paths(root)
	input.Now = now
	report, err := Build(input, CurrentWeek(now), 20)
	if err != nil {
		t.Fatalf("Build on empty root must not fail: %v", err)
	}
	if report.Days != 0 || report.Memories.Total != 0 || report.Evictions.Total != 0 {
		t.Fatalf("empty report = %+v", report)
	}
	if len(report.Findings) == 0 {
		t.Fatal("empty installation must still produce findings")
	}
	rendered := Render(report)
	if !strings.Contains(rendered, "2026-W50") || !strings.Contains(rendered, "（空）") {
		t.Fatalf("render missing expected markers:\n%s", rendered)
	}
}

func TestBuildRejectsBrokenArtifacts(t *testing.T) {
	root := t.TempDir()
	storeDir := filepath.Join(root, "store")
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A memory.md that violates the format must surface as an error rather
	// than being silently reported as "no memories".
	if err := os.WriteFile(filepath.Join(storeDir, "memory.md"), []byte("## broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	input := Paths(root)
	input.Now = time.Date(2026, time.December, 9, 12, 0, 0, 0, time.Local)
	if _, err := Build(input, CurrentWeek(input.Now), 20); err == nil {
		t.Fatal("Build must fail on an unparsable memory document")
	}
}

func TestBuildCapsSamplesAtTwenty(t *testing.T) {
	root := t.TempDir()
	storeDir := filepath.Join(root, "store")
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	entries := make([]memory.Entry, 0, 30)
	for i := 0; i < 30; i++ {
		entries = append(entries, memory.Entry{
			ID:      memoryIDForTest(i),
			Project: "v2mem",
			Date:    "2026-12-08",
			Content: "记忆条目编号" + string(rune('A'+i%26)) + string(rune('a'+i/26)),
		})
	}
	if err := memory.WriteAtomic(filepath.Join(storeDir, "memory.md"), memory.Document{Entries: entries}); err != nil {
		t.Fatal(err)
	}
	evictionPath := filepath.Join(root, "eviction.jsonl")
	for i := 0; i < 30; i++ {
		if err := memory.AppendEviction(evictionPath, memory.EvictionRecord{
			ID: "ev-" + string(rune('a'+i%26)) + string(rune('a'+i/26)), Content: "丢弃样本",
			Reason: memory.EvictionLowValue, Project: "v2mem", Source: "stop",
			CreatedAt: "2026-12-08T10:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
	}
	input := Paths(root)
	input.Now = time.Date(2026, time.December, 9, 12, 0, 0, 0, time.Local)
	report, err := Build(input, CurrentWeek(input.Now), 999)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(report.Memories.Items) != maxSamples || len(report.Evictions.Items) != maxSamples {
		t.Fatalf("samples = %d/%d, want %d each",
			len(report.Memories.Items), len(report.Evictions.Items), maxSamples)
	}
}

func TestRenderShowsStagesDetailsAndFindings(t *testing.T) {
	report := Report{Week: "2026-W50", Start: "2026-12-07", End: "2026-12-13", Days: 2}
	report.Admission = Stage{Name: "准入", Count: 6, Total: 8, Rate: 0.75, Detail: map[string]int{"progress": 2}, Comment: "规则预过滤正常"}
	report.Process = Stage{Name: "加工", Count: 3, Total: 4, Rate: 0.75, Detail: map[string]int{"model_failures": 1}}
	report.Retain = Stage{Name: "记忆", Count: 3, Total: 4, Rate: 0.75}
	report.Discard = Stage{Name: "丢弃", Count: 1, Total: 4, Rate: 0.25, Detail: map[string]int{"low_value": 1}}
	report.Usage = Stage{Name: "读侧", Count: 4, Total: 5, Rate: 0.8, Comment: "检索有命中"}
	report.Sync = Stage{Name: "同步", Count: 1, Total: 1, Rate: 1}
	report.Memories.Items = []MemoryItem{{ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV", Project: "v2mem", Date: "2026-12-08", Content: "构建默认关闭 CGO"}}
	report.Evictions.Items = []EvictionItem{{ID: "ev-1", Project: "v2mem", Reason: memory.EvictionLowValue, Content: strings.Repeat("长", 200)}}
	report.Evictions.Reasons = map[string]int{memory.EvictionLowValue: 1}
	report.Artifacts = []Artifact{{Name: "memory.md", Bytes: 2048, Note: "唯一真理源"}}
	report.Findings = []Finding{
		{Level: "bad", Stage: "加工", Detail: "模型失败 1 次", Action: "跑 mem setup --status"},
		{Level: "ok", Stage: "准入", Detail: "正常"},
	}

	out := Render(report)
	for _, want := range []string{"2026-W50", "准入", "加工", "记忆", "丢弃", "读侧", "同步",
		"progress=2", "model_failures=1", "low_value=1", "构建默认关闭 CGO",
		"✗ [加工]", "→ 跑 mem setup --status", "✓ [准入]", "2.0KB", "…"} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q:\n%s", want, out)
		}
	}
}

func TestStageHelpersHandleZeroAndEdgeCounts(t *testing.T) {
	empty := aggregateMetrics(nil)
	for _, stage := range []Stage{
		admissionStage(empty), processStage(empty), retainStage(empty),
		discardStage(empty), usageStage(empty), syncStage(empty),
	} {
		if stage.Rate != 0 {
			t.Fatalf("%s rate = %v, want 0", stage.Name, stage.Rate)
		}
	}
	// Filtered outnumbering captured must be called out, not silently averaged.
	stage := admissionStage(memory.Metric{Captured: 1, Filtered: map[string]int{"duplicate": 9}})
	if !strings.Contains(stage.Comment, "规则丢弃多于入队") {
		t.Fatalf("admission comment = %q", stage.Comment)
	}
	// Zero-hit searches with traffic are a real failure signal.
	usage := usageStage(memory.Metric{Searches: 3})
	if !strings.Contains(usage.Comment, "零命中") {
		t.Fatalf("usage comment = %q", usage.Comment)
	}
}

func TestHumanBytesAndTruncate(t *testing.T) {
	cases := map[int64]string{0: "0B", 512: "512B", 2048: "2.0KB", 5 * 1024 * 1024: "5.0MB"}
	for size, want := range cases {
		if got := humanBytes(size); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", size, got, want)
		}
	}
	if got := truncate("短文本", 10); got != "短文本" {
		t.Errorf("truncate short = %q", got)
	}
	if got := truncate("一二三四五", 3); got != "一二三…" {
		t.Errorf("truncate long = %q", got)
	}
	if got := shortID("mem_01ARZ3NDEKTSV4RRFFQ69G5FAV"); got != "mem_01ARZ3ND" {
		t.Errorf("shortID = %q", got)
	}
	if got := shortID("short"); got != "short" {
		t.Errorf("shortID short = %q", got)
	}
}

// memoryIDForTest builds a canonical 26-char Crockford ID for index i.
func memoryIDForTest(i int) string {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	out := make([]byte, 26)
	for pos := range out {
		out[pos] = alphabet[(i+pos)%len(alphabet)]
	}
	return "mem_" + string(out)
}
