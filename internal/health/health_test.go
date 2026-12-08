package health

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/pipeline"
)

// newHealthPaths builds a Paths pointing inside one temp dir, so every case can
// assert on one tree and tests cannot leak into the real ~/.v2mem.
func newHealthPaths(t *testing.T) Paths {
	t.Helper()
	dir := t.TempDir()
	return Paths{
		Dir:               dir,
		ModelPath:         filepath.Join(dir, "model.json"),
		MemoryPath:        filepath.Join(dir, "store", "memory.md"),
		PendingPath:       filepath.Join(dir, "pending.jsonl"),
		MetricsDir:        filepath.Join(dir, "metrics"),
		StatePath:         filepath.Join(dir, "health-state.json"),
		PipelineStatePath: filepath.Join(dir, "pipeline-state.json"),
		IndexPath:         filepath.Join(dir, "index", "mem.db"),
	}
}

func writeModel(t *testing.T, path string, cfg distill.ModelConfig) {
	t.Helper()
	if err := distill.SaveModelConfig(path, cfg); err != nil {
		t.Fatalf("write model: %v", err)
	}
}

// writeMetrics appends one day's aggregate; ReadMetrics only counts the last 7
// calendar days, so today is the only day a fast check can see.
func writeMetrics(t *testing.T, dir string, metric memory.Metric) {
	t.Helper()
	day := time.Now().Format("2006-01-02")
	if err := memory.AppendMetric(dir, day, metric); err != nil {
		t.Fatalf("write metrics: %v", err)
	}
}

// writeMemory writes a one-entry document through the canonical writer, so the
// fixture is valid by construction instead of by hand-crafted Markdown.
func writeMemory(t *testing.T, path, content string) {
	t.Helper()
	doc := memory.Document{Entries: []memory.Entry{{
		ID: "mem_" + strings.Repeat("0", 26), Project: "global",
		Date: "2026-01-02", Content: content,
	}}}
	if err := memory.WriteAtomic(path, doc); err != nil {
		t.Fatalf("write memory: %v", err)
	}
}

func writePending(t *testing.T, path string, count int, createdAt time.Time) {
	t.Helper()
	candidates := make([]memory.Candidate, count)
	for i := range candidates {
		candidates[i] = memory.Candidate{
			ID:        fmt.Sprintf("cap_%04d", i),
			Content:   fmt.Sprintf("候选 %d", i),
			Project:   "global",
			Source:    "test",
			CreatedAt: createdAt.Add(time.Duration(i) * time.Second).UTC().Format(time.RFC3339),
		}
	}
	if count <= 5 {
		for _, candidate := range candidates {
			if err := memory.AppendPending(path, candidate); err != nil {
				t.Fatalf("write pending: %v", err)
			}
		}
		return
	}
	// 500 条走 append 是 O(n²) 的锁+重写；只为准备队列，直接写成品 JSONL。
	var buf strings.Builder
	for _, candidate := range candidates {
		line, err := json.Marshal(candidate)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	writeRaw(t, path, buf.String())
}

func writeIndex(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("index"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeTooLong(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not a memory document\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeRaw(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeState(t *testing.T, path string, st State) {
	t.Helper()
	if err := SaveState(path, st); err != nil {
		t.Fatalf("write health state: %v", err)
	}
}

func writePipelineState(t *testing.T, path string, st pipeline.State) {
	t.Helper()
	if err := pipeline.SaveState(path, st); err != nil {
		t.Fatalf("write pipeline state: %v", err)
	}
}

func hasFinding(findings []Finding, code string) bool {
	for _, f := range findings {
		if f.Code == code {
			return true
		}
	}
	return false
}

func codes(findings []Finding) []string {
	out := make([]string, len(findings))
	for i, f := range findings {
		out[i] = f.Code
	}
	return out
}

func TestFastBlockingRules(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, p Paths)
		code  string
		block bool
	}{
		{"mode off", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "off"})
		}, "model_off", true},
		{"no model config", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "definitely-missing-cli"})
		}, "no_model_config", true},
		{"memory empty", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh"})
			writeMetrics(t, p.MetricsDir, memory.Metric{Searches: 3, Evicted: 1})
		}, "memory_empty", true},
		{"index missing", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh"})
			writeMemory(t, p.MemoryPath, "项目规则")
			writeMetrics(t, p.MetricsDir, memory.Metric{Searches: 3})
		}, "index_missing", true},
		{"data unreadable", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
			writeTooLong(t, p.MemoryPath)
		}, "data_unreadable", true},
		{"pending overflow", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
			writePending(t, p.PendingPath, 500, time.Now().Add(-time.Hour))
		}, "pending_overflow", true},
		{"pending overdue", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
			writePending(t, p.PendingPath, 1, time.Now().Add(-8*24*time.Hour))
		}, "pending_overdue", true},
		{"fresh state both fail", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
			writeState(t, p.StatePath, State{
				Version:  1,
				Report:   Report{CheckedAt: time.Now().Add(-time.Hour)},
				Primary:  ProbeResult{Source: "codebuddy", Configured: true, Error: "Authentication required"},
				Fallback: ProbeResult{Source: "deepseek", Configured: true, Error: "unauthorized"},
			})
		}, "model_unusable", true},
		{"stale state never blocks", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
			writeState(t, p.StatePath, State{
				Version:  1,
				Report:   Report{CheckedAt: time.Now().Add(-8 * 24 * time.Hour)},
				Primary:  ProbeResult{Source: "codebuddy", Configured: true, Error: "Authentication required"},
				Fallback: ProbeResult{Source: "deepseek", Configured: true, Error: "unauthorized"},
			})
		}, "model_unusable", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newHealthPaths(t)
			tc.setup(t, p)
			r := Fast(p, time.Now())
			if got := hasFinding(r.Blocking, tc.code); got != tc.block {
				t.Fatalf("blocking %s = %v, want %v (blocking=%v warnings=%v)",
					tc.code, got, tc.block, codes(r.Blocking), codes(r.Warnings))
			}
		})
	}
}

func TestFastWarningRules(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, p Paths)
		code  string
	}{
		{"cli missing with fallback", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{
				Mode: "cli", CLI: "definitely-missing-cli", ModelTag: "cli@1+tpl1",
				Provider: "deepseek", Model: "deepseek-chat", APIKey: "sk-test",
			})
		}, "cli_missing"},
		{"zero hits", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
			writeMemory(t, p.MemoryPath, "项目规则")
			writeIndex(t, p.IndexPath)
			writeMetrics(t, p.MetricsDir, memory.Metric{Searches: 3})
		}, "zero_hits"},
		{"state missing is stale", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
		}, "deep_stale"},
		{"state too old is stale", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
			writeState(t, p.StatePath, State{
				Version: 1,
				Report:  Report{CheckedAt: time.Now().Add(-8 * 24 * time.Hour)},
				Primary: ProbeResult{Source: "codebuddy", Configured: true, OK: true},
			})
		}, "deep_stale"},
		{"state malformed is stale", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
			writeRaw(t, p.StatePath, "{not json")
		}, "deep_stale"},
		{"primary failed fallback ok", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
			writeState(t, p.StatePath, State{
				Version:  1,
				Report:   Report{CheckedAt: time.Now().Add(-time.Hour)},
				Primary:  ProbeResult{Source: "codebuddy", Configured: true, Error: "Authentication required"},
				Fallback: ProbeResult{Source: "deepseek", Configured: true, OK: true},
			})
		}, "primary_failed_fallback_ok"},
		{"primary ok without fallback", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
			writeState(t, p.StatePath, State{
				Version: 1,
				Report:  Report{CheckedAt: time.Now().Add(-time.Hour)},
				Primary: ProbeResult{Source: "codebuddy", Configured: true, OK: true},
			})
		}, "no_fallback"},
		{"timeout streak", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
			writePipelineState(t, p.PipelineStatePath, pipeline.State{
				WindowChars: 20000, WindowCandidates: 1, TimeoutStreak: 3,
			})
		}, "model_slow"},
		{"pending aging", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
			writePending(t, p.PendingPath, 1, time.Now().Add(-5*24*time.Hour))
		}, "pending_aging"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newHealthPaths(t)
			tc.setup(t, p)
			r := Fast(p, time.Now())
			if !hasFinding(r.Warnings, tc.code) {
				t.Fatalf("warnings %s missing: blocking=%v warnings=%v", tc.code, codes(r.Blocking), codes(r.Warnings))
			}
		})
	}
}

// Fresh deep results own the model verdict; quick checks must not second-guess
// them with a stale local guess.
func TestFastFreshStateSuppressesLocalModelGuess(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "definitely-missing-cli", ModelTag: "cli@1+tpl1"})
	writeState(t, p.StatePath, State{
		Version: 1,
		Report:  Report{CheckedAt: time.Now().Add(-time.Hour)},
		Primary: ProbeResult{Source: "codebuddy", Configured: true, OK: true},
	})
	r := Fast(p, time.Now())
	if hasFinding(r.Blocking, "no_model_config") || hasFinding(r.Warnings, "cli_missing") {
		t.Fatalf("local guess leaked: blocking=%v warnings=%v", codes(r.Blocking), codes(r.Warnings))
	}
	if r.Stale {
		t.Fatal("fresh state must not be stale")
	}
}

func TestFastReportsCheckTimeAndNoErrors(t *testing.T) {
	p := newHealthPaths(t)
	now := time.Now()
	writeRaw(t, p.PipelineStatePath, "{not json")
	writeRaw(t, p.PendingPath, "garbage\n")
	writeRaw(t, p.MetricsDir+"/2026-01-01.jsonl", "garbage\n")
	r := Fast(p, now)
	if !r.CheckedAt.Equal(now) {
		t.Fatalf("CheckedAt = %v, want %v", r.CheckedAt, now)
	}
	// Unreadable inputs must degrade to "no signal", not to invented codes.
	for _, code := range []string{"pending_overflow", "pending_overdue", "model_slow", "memory_empty", "index_missing"} {
		if hasFinding(r.Blocking, code) || hasFinding(r.Warnings, code) {
			t.Fatalf("%s invented from unreadable input: %v", code, codes(r.Blocking))
		}
	}
}

func TestFastReadOnly(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
	writeMemory(t, p.MemoryPath, "项目规则")
	writeIndex(t, p.IndexPath)
	writeMetrics(t, p.MetricsDir, memory.Metric{Searches: 3})
	writePending(t, p.PendingPath, 1, time.Now().Add(-time.Hour))
	before := snapshotTree(t, p.Dir)
	Fast(p, time.Now())
	if after := snapshotTree(t, p.Dir); after != before {
		t.Fatalf("Fast mutated the tree:\nbefore=%s\nafter=%s", before, after)
	}
}

func snapshotTree(t *testing.T, dir string) string {
	t.Helper()
	var lines []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		lines = append(lines, fmt.Sprintf("%s|%d|%d", path, info.Size(), info.ModTime().UnixNano()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func TestLinePrioritizesAndFits(t *testing.T) {
	r := Report{Blocking: []Finding{
		{Code: "memory_empty", Suggestion: "修模型后重跑迁移"},
		{Code: "model_unusable", Suggestion: "终端运行 codebuddy 后 /login"},
	}}
	line := Line(r)
	if !strings.Contains(line, "模型不可用") || strings.Contains(line, "记忆为空") {
		t.Fatalf("priority = %q", line)
	}
	if len([]rune(line)) > 180 {
		t.Fatalf("line too long: %d", len([]rune(line)))
	}
}

func TestLineEmptyWithoutBlocking(t *testing.T) {
	if got := Line(Report{Warnings: []Finding{{Code: "deep_stale"}}}); got != "" {
		t.Fatalf("line = %q, want empty", got)
	}
}

func TestLineFormatAndCount(t *testing.T) {
	r := Report{Blocking: []Finding{
		{Code: "pending_overdue", Suggestion: "mem observe 看积压；下一轮提炼会按 200k 分批消费"},
		{Code: "index_missing", Suggestion: "mem migrate 重建索引"},
		{Code: "memory_empty", Suggestion: "先修模型，再重跑 mem migrate"},
	}}
	want := "v2mem 健康 阻断3：记忆为空。建议：先修模型，再重跑 mem migrate"
	if got := Line(r); got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
}

func TestLineTruncatesLongSuggestion(t *testing.T) {
	r := Report{Blocking: []Finding{{Code: "model_off", Suggestion: strings.Repeat("长", 400)}}}
	line := Line(r)
	if n := len([]rune(line)); n > 180 {
		t.Fatalf("line has %d runes", n)
	}
	if !strings.Contains(line, "模型已关闭") {
		t.Fatalf("title lost in %q", line)
	}
}

// A parse failure in memory.md is a data problem, not an empty library: the
// entry count is unknown, so no memory-level finding may be invented.
func TestFastDataUnreadableBeatsEmpty(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "api", Provider: "deepseek", Model: "deepseek-chat", APIKey: "sk-test"})
	writeTooLong(t, p.MemoryPath)
	writeIndex(t, p.IndexPath)
	writeMetrics(t, p.MetricsDir, memory.Metric{Searches: 5, Evicted: 2})
	r := Fast(p, time.Now())
	if !hasFinding(r.Blocking, "data_unreadable") {
		t.Fatalf("blocking = %v", codes(r.Blocking))
	}
	for _, code := range []string{"memory_empty", "index_missing", "zero_hits"} {
		if hasFinding(r.Blocking, code) || hasFinding(r.Warnings, code) {
			t.Fatalf("%s invented on unreadable memory", code)
		}
	}
}

func TestFastHealthyHasNoDataFindings(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
	writeMemory(t, p.MemoryPath, "项目规则")
	writeIndex(t, p.IndexPath)
	writeMetrics(t, p.MetricsDir, memory.Metric{Searches: 2, EffectiveHits: 1})
	writePending(t, p.PendingPath, 1, time.Now().Add(-time.Minute))
	writeState(t, p.StatePath, State{
		Version:  1,
		Report:   Report{CheckedAt: time.Now().Add(-time.Hour)},
		Primary:  ProbeResult{Source: "codebuddy", Configured: true, OK: true},
		Fallback: ProbeResult{Source: "deepseek", Configured: true, OK: true},
	})
	r := Fast(p, time.Now())
	if len(r.Blocking) != 0 || len(r.Warnings) != 0 {
		t.Fatalf("healthy report = blocking=%v warnings=%v", codes(r.Blocking), codes(r.Warnings))
	}
	if got := Line(r); got != "" {
		t.Fatalf("line = %q", got)
	}
}

func TestFastMissingMemoryWithoutTrafficIsQuiet(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
	r := Fast(p, time.Now())
	for _, code := range []string{"memory_empty", "index_missing", "data_unreadable"} {
		if hasFinding(r.Blocking, code) {
			t.Fatalf("%s on a fresh install", code)
		}
	}
}

func TestFastAPIConfigGaps(t *testing.T) {
	cases := []struct {
		name string
		cfg  distill.ModelConfig
		code string
	}{
		{"api without provider", distill.ModelConfig{Mode: "api", APIKey: "sk-test"}, "no_model_config"},
		{"api without key", distill.ModelConfig{Mode: "api", Provider: "deepseek", Model: "deepseek-chat"}, "no_model_config"},
		{"cli missing without usable fallback", distill.ModelConfig{
			Mode: "cli", CLI: "definitely-missing-cli", ModelTag: "cli@1+tpl1",
			Provider: "deepseek", Model: "deepseek-chat",
		}, "no_model_config"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newHealthPaths(t)
			writeModel(t, p.ModelPath, tc.cfg)
			r := Fast(p, time.Now())
			if !hasFinding(r.Blocking, tc.code) {
				t.Fatalf("blocking = %v", codes(r.Blocking))
			}
			if hasFinding(r.Warnings, "cli_missing") {
				t.Fatalf("unusable fallback reported as configured: %v", codes(r.Warnings))
			}
		})
	}
}

func TestFastHealthyAPIConfigIsQuiet(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "api", Provider: "deepseek", Model: "deepseek-chat", APIKey: "sk-test"})
	r := Fast(p, time.Now())
	if len(r.Blocking) != 0 {
		t.Fatalf("blocking = %v", codes(r.Blocking))
	}
}

func TestFastPendingOverdueDetailUsesDays(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "api", Provider: "deepseek", Model: "deepseek-chat", APIKey: "sk-test"})
	writePending(t, p.PendingPath, 1, time.Now().Add(-9*24*time.Hour))
	r := Fast(p, time.Now())
	for _, f := range r.Blocking {
		if f.Code == "pending_overdue" && !strings.Contains(f.Detail, "天") {
			t.Fatalf("detail = %q", f.Detail)
		}
	}
	if !hasFinding(r.Blocking, "pending_overdue") {
		t.Fatalf("blocking = %v", codes(r.Blocking))
	}
}

func TestFastStateWithoutCheckedAtIsStale(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "api", Provider: "deepseek", Model: "deepseek-chat", APIKey: "sk-test"})
	writeRaw(t, p.StatePath, "{}")
	r := Fast(p, time.Now())
	if !r.Stale || !hasFinding(r.Warnings, "deep_stale") {
		t.Fatalf("stale = %v warnings = %v", r.Stale, codes(r.Warnings))
	}
}

func TestLineFallsBackToCodeForUnknownFinding(t *testing.T) {
	line := Line(Report{Blocking: []Finding{{Code: "custom_block"}}})
	if !strings.Contains(line, "custom_block") || !strings.HasPrefix(line, "v2mem 健康 阻断1：") {
		t.Fatalf("line = %q", line)
	}
}

// 调用方没给索引位置时，索引状态是未知而不是缺失：两条依赖索引的规则都要闭嘴。
func TestFastIgnoresEmptyIndexPath(t *testing.T) {
	p := newHealthPaths(t)
	p.IndexPath = ""
	writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "api", Provider: "deepseek", Model: "deepseek-chat", APIKey: "sk-test"})
	writeMemory(t, p.MemoryPath, "项目规则")
	writeMetrics(t, p.MetricsDir, memory.Metric{Searches: 3})
	r := Fast(p, time.Now())
	if hasFinding(r.Blocking, "index_missing") || hasFinding(r.Warnings, "zero_hits") {
		t.Fatalf("empty IndexPath invented a finding: blocking=%v warnings=%v", codes(r.Blocking), codes(r.Warnings))
	}
	if hasFinding(r.Blocking, "memory_empty") {
		t.Fatalf("memory_empty with a non-empty library: %v", codes(r.Blocking))
	}
}

// mode=off 时期写入的状态没有 primary 探测结果；用户改了 model.json 之后，
// 这份仍然「新鲜」的状态不能反过来断言模型不可用。
func TestFastIgnoresUnconfiguredStatePrimary(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
	writeState(t, p.StatePath, State{
		Version: 1,
		Report:  Report{CheckedAt: time.Now().Add(-time.Minute)},
		Primary: ProbeResult{Configured: false, OK: false, Error: "not probed"},
	})
	r := Fast(p, time.Now())
	if hasFinding(r.Blocking, "model_unusable") {
		t.Fatalf("unconfigured primary produced model_unusable: %v", codes(r.Blocking))
	}
	if r.Stale {
		t.Fatal("state is fresh; must not be stale")
	}
}

func TestFastIgnoresUnconfiguredStatePrimaryFallback(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
	writeState(t, p.StatePath, State{
		Version:  1,
		Report:   Report{CheckedAt: time.Now().Add(-time.Minute)},
		Primary:  ProbeResult{Configured: false},
		Fallback: ProbeResult{Configured: true, OK: true},
	})
	r := Fast(p, time.Now())
	if hasFinding(r.Blocking, "model_unusable") || hasFinding(r.Warnings, "primary_failed_fallback_ok") {
		t.Fatalf("blocking=%v warnings=%v", codes(r.Blocking), codes(r.Warnings))
	}
}

// 只有 fallback 的机器（mode=api）上报健康的唯一依据就是 fallback 探测：
// 它失败必须阻断，不能被「primary 没配」的沉默吞掉。
func TestFastFallbackOnlyFailureBlocks(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{
		Mode: "api", Provider: "deepseek", Model: "deepseek-chat", APIKey: "sk-test",
	})
	writeState(t, p.StatePath, State{
		Version:  1,
		Report:   Report{CheckedAt: time.Now().Add(-time.Minute)},
		Primary:  ProbeResult{Configured: false},
		Fallback: ProbeResult{Source: "deepseek/deepseek-chat", Configured: true, Error: "unauthorized"},
	})
	r := Fast(p, time.Now())
	if !hasFinding(r.Blocking, "model_unusable") {
		t.Fatalf("blocking=%v warnings=%v, want model_unusable", codes(r.Blocking), codes(r.Warnings))
	}
	var detail string
	for _, f := range r.Blocking {
		if f.Code == "model_unusable" {
			detail = f.Detail
		}
	}
	if !strings.Contains(detail, "仅配置了 fallback") {
		t.Fatalf("detail = %q", detail)
	}
}

// 反过来：只有 fallback 且它可用时，快检必须完全沉默（不报 no_model_config）。
func TestFastFallbackOnlySuccessIsQuiet(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{
		Mode: "api", Provider: "deepseek", Model: "deepseek-chat", APIKey: "sk-test",
	})
	writeState(t, p.StatePath, State{
		Version:  1,
		Report:   Report{CheckedAt: time.Now().Add(-time.Minute)},
		Primary:  ProbeResult{Configured: false},
		Fallback: ProbeResult{Source: "deepseek/deepseek-chat", Configured: true, OK: true},
	})
	r := Fast(p, time.Now())
	if len(r.Blocking) != 0 || len(r.Warnings) != 0 {
		t.Fatalf("blocking=%v warnings=%v, want silence", codes(r.Blocking), codes(r.Warnings))
	}
}

func TestFastMissingModelFileDetail(t *testing.T) {
	p := newHealthPaths(t)
	r := Fast(p, time.Now())
	var detail string
	for _, f := range r.Blocking {
		if f.Code == "no_model_config" {
			detail = f.Detail
		}
	}
	if !strings.Contains(detail, "未配置模型来源") {
		t.Fatalf("detail = %q, want 未配置模型来源", detail)
	}
	if strings.Contains(detail, "mode=api") {
		t.Fatalf("missing model.json described as a broken api config: %q", detail)
	}
}

// 全新机器上跑一次 mem status --deep：状态是新鲜的，但 primary 根本没被探测过
// （没有 model.json 就没有来源）。此时快检必须回落到本地配置判断，
// 否则「未配置模型」会被这份空状态静默掉，直到 7 天后状态过期才重新报出来。
func TestFastFreshUnconfiguredStateFallsBackToConfig(t *testing.T) {
	p := newHealthPaths(t)
	writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "definitely-missing-cli", ModelTag: "cli@1+tpl1"})
	writeState(t, p.StatePath, State{
		Version: 1,
		Report:  Report{CheckedAt: time.Now().Add(-time.Minute)},
		Primary: ProbeResult{Configured: false},
	})
	r := Fast(p, time.Now())
	if !hasFinding(r.Blocking, "no_model_config") {
		t.Fatalf("blocking=%v warnings=%v, want no_model_config", codes(r.Blocking), codes(r.Warnings))
	}
	if r.Stale {
		t.Fatal("state is fresh; must not be stale")
	}
}

// 深检真的探过模型时，坏掉的 model.json 也不该抢话：探测结论比本地文件更权威。
func TestFastCorruptConfigWithProbedStateIsQuiet(t *testing.T) {
	p := newHealthPaths(t)
	writeRaw(t, p.ModelPath, "{not json")
	writeState(t, p.StatePath, State{
		Version: 1,
		Report:  Report{CheckedAt: time.Now().Add(-time.Minute)},
		Primary: ProbeResult{Source: "codebuddy", Configured: true, OK: true},
	})
	r := Fast(p, time.Now())
	if hasFinding(r.Blocking, "no_model_config") {
		t.Fatalf("probed state should own the verdict: %v", codes(r.Blocking))
	}
}

// 反过来，坏掉的 model.json 加上没探过模型的「新鲜」状态，必须把配置错误报出来 ——
// 这正是 Finding 1 的另一半：只有探过的状态才有资格顶替本地判断。
func TestFastCorruptConfigWithUnprobedStateReportsConfig(t *testing.T) {
	p := newHealthPaths(t)
	writeRaw(t, p.ModelPath, "{not json")
	writeState(t, p.StatePath, State{
		Version: 1,
		Report:  Report{CheckedAt: time.Now().Add(-time.Minute)},
		Primary: ProbeResult{Configured: false},
	})
	r := Fast(p, time.Now())
	var detail string
	for _, f := range r.Blocking {
		if f.Code == "no_model_config" {
			detail = f.Detail
		}
	}
	if !strings.Contains(detail, "无法读取或无效") {
		t.Fatalf("blocking=%v, want no_model_config about the broken file", codes(r.Blocking))
	}
}
