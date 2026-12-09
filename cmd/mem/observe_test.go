package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/observe"
	"github.com/v2camp/v2mem/internal/pipeline"
)

func TestCmdObserveRendersCurrentWeek(t *testing.T) {
	out, err := captureStdout(t, func() error { return cmdObserve(nil) })
	if err != nil {
		t.Fatalf("cmdObserve: %v", err)
	}
	if !strings.Contains(out, "v2mem 周观测") || !strings.Contains(out, "全链路健康度") {
		t.Fatalf("unexpected output:\n%s", out)
	}
	for _, stage := range []string{"准入", "加工", "记忆", "丢弃", "读侧", "同步"} {
		if !strings.Contains(out, stage) {
			t.Errorf("output missing stage %q:\n%s", stage, out)
		}
	}
}

func TestCmdObserveJSONIsMachineReadable(t *testing.T) {
	out, err := captureStdout(t, func() error { return cmdObserve([]string{"--json"}) })
	if err != nil {
		t.Fatalf("cmdObserve --json: %v", err)
	}
	var report observe.Report
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, out)
	}
	if report.Week == "" {
		t.Fatalf("report missing week: %+v", report)
	}
	if report.Admission.Name != "准入" || report.Process.Name != "加工" {
		t.Fatalf("stages missing: %+v", report)
	}
}

func TestCmdObserveRejectsBadArguments(t *testing.T) {
	if err := cmdObserve([]string{"--week", "not-a-week"}); err == nil {
		t.Fatal("invalid week must fail")
	}
	if err := cmdObserve([]string{"--samples", "0"}); err == nil {
		t.Fatal("non-positive samples must fail")
	}
	if err := cmdObserve([]string{"extra"}); err == nil {
		t.Fatal("positional arguments must fail")
	}
}

func TestCmdObserveAcceptsExplicitWeek(t *testing.T) {
	out, err := captureStdout(t, func() error { return cmdObserve([]string{"--week", "2026-W50", "--samples", "5"}) })
	if err != nil {
		t.Fatalf("cmdObserve --week: %v", err)
	}
	if !strings.Contains(out, "2026-W50") {
		t.Fatalf("output must show the requested week:\n%s", out)
	}
}

func TestRecordPipelineMetricPersistsProcessingCounters(t *testing.T) {
	paths := defaultNewHookPaths()
	day := time.Now().Format("2006-01-02")
	_ = os.Remove(filepath.Join(paths.MetricsDir, day+".jsonl"))

	recordPipelineMetric(pipelineReportFixture())
	metrics, err := memory.ReadMetrics(paths.MetricsDir, 1)
	if err != nil {
		t.Fatalf("ReadMetrics: %v", err)
	}
	var got memory.Metric
	for _, metric := range metrics {
		if metric.Day == day {
			got = metric
		}
	}
	if got.Distilled != 2 || got.Evicted != 1 {
		t.Fatalf("distilled/evicted = %d/%d, want 2/1", got.Distilled, got.Evicted)
	}
	if got.EvictionReasons[memory.EvictionLowValue] != 1 {
		t.Fatalf("reasons = %+v", got.EvictionReasons)
	}
	if got.ModelFailures != 0 {
		t.Fatalf("model failures = %d, want 0", got.ModelFailures)
	}

	// A model-down batch must be visible as a failure, not just an eviction.
	recordPipelineMetric(pipelineReportModelDown())
	metrics, err = memory.ReadMetrics(paths.MetricsDir, 1)
	if err != nil {
		t.Fatalf("ReadMetrics: %v", err)
	}
	got = memory.Metric{}
	for _, metric := range metrics {
		if metric.Day == day {
			got = metric
		}
	}
	if got.ModelFailures != 1 {
		t.Fatalf("model failures = %d, want 1", got.ModelFailures)
	}
}

func TestRecordSearchMetricCountsHitsAndMisses(t *testing.T) {
	paths := defaultNewHookPaths()
	day := time.Now().Format("2006-01-02")
	_ = os.Remove(filepath.Join(paths.MetricsDir, day+".jsonl"))

	recordSearchMetric(2)
	recordSearchMetric(0)
	metrics, err := memory.ReadMetrics(paths.MetricsDir, 1)
	if err != nil {
		t.Fatalf("ReadMetrics: %v", err)
	}
	var got memory.Metric
	for _, metric := range metrics {
		if metric.Day == day {
			got = metric
		}
	}
	if got.Searches != 2 || got.EffectiveHits != 1 {
		t.Fatalf("searches/hits = %d/%d, want 2/1", got.Searches, got.EffectiveHits)
	}
}

func TestRecordSyncMetricSkipsAndCounts(t *testing.T) {
	paths := defaultNewHookPaths()
	day := time.Now().Format("2006-01-02")
	_ = os.Remove(filepath.Join(paths.MetricsDir, day+".jsonl"))

	recordSyncMetric(SyncReport{Skipped: true})
	metrics, err := memory.ReadMetrics(paths.MetricsDir, 1)
	if err != nil {
		t.Fatalf("ReadMetrics: %v", err)
	}
	if len(metrics) != 0 {
		t.Fatalf("skipped sync must not write metrics, got %+v", metrics)
	}

	recordSyncMetric(SyncReport{Pushed: true, Conflicts: 2})
	recordSyncMetric(SyncReport{Paused: true})
	metrics, err = memory.ReadMetrics(paths.MetricsDir, 1)
	if err != nil {
		t.Fatalf("ReadMetrics: %v", err)
	}
	var got memory.Metric
	for _, metric := range metrics {
		if metric.Day == day {
			got = metric
		}
	}
	if got.SyncSuccesses != 1 || got.SyncConflicts != 2 || got.SyncPauses != 1 {
		t.Fatalf("sync counters = %+v", got)
	}
}

// pipelineReportFixture is a normal batch: two facts promoted, one candidate
// the model judged worthless.
func pipelineReportFixture() pipeline.Report {
	return pipeline.Report{
		Triggered: true, Processed: 3, Adopted: 2, Evicted: 1,
		Reasons: map[string]int{memory.EvictionLowValue: 1},
	}
}

// pipelineReportModelDown is a batch lost to an unavailable model.
func pipelineReportModelDown() pipeline.Report {
	return pipeline.Report{
		Triggered: true, Processed: 3, Evicted: 3, ModelFailed: true,
		Reasons: map[string]int{memory.EvictionModelDown: 3},
	}
}
