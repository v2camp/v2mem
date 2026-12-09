package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMetricsAggregateByDayAndRetainOnlyCounts(t *testing.T) {
	dir := t.TempDir()
	day := time.Now().Format("2006-01-02")
	first := Metric{
		Day: day, Captured: 2, Filtered: map[string]int{"progress": 1}, Pending: 2,
		Distilled: 1, Evicted: 1, EvictionReasons: map[string]int{"duplicate": 1},
	}
	second := Metric{
		Day: day, Captured: 3, Filtered: map[string]int{"progress": 2, "sensitive": 1}, Pending: 3,
		Distilled: 2, Evicted: 2, EvictionReasons: map[string]int{"duplicate": 1, "low_value": 1},
		ModelFailures: 1, Fallbacks: 1, Searches: 4, EffectiveHits: 2,
		SyncSuccesses: 1, SyncConflicts: 1, SyncPauses: 1,
	}
	for _, metric := range []Metric{first, second} {
		if err := AppendMetric(dir, day, metric); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadMetrics(dir, 1)
	if err != nil || len(got) != 1 {
		t.Fatalf("ReadMetrics = %#v, %v", got, err)
	}
	want := Metric{
		Day: day, Captured: 5, Filtered: map[string]int{"progress": 3, "sensitive": 1}, Pending: 5,
		Distilled: 3, Evicted: 3, EvictionReasons: map[string]int{"duplicate": 2, "low_value": 1},
		ModelFailures: 1, Fallbacks: 1, Searches: 4, EffectiveHits: 2,
		SyncSuccesses: 1, SyncConflicts: 1, SyncPauses: 1,
	}
	if !reflect.DeepEqual(got[0], want) {
		t.Fatalf("aggregate = %#v, want %#v", got[0], want)
	}
}

func TestMetricsAggregateConcurrentAndReadWindow(t *testing.T) {
	dir := t.TempDir()
	today := time.Now()
	day := today.Format("2006-01-02")
	const count = 20
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- AppendMetric(dir, day, Metric{
				Day: day, Captured: 1, Filtered: map[string]int{"progress": 1}, Pending: 1,
				Evicted: 1, EvictionReasons: map[string]int{"duplicate": 1},
				ModelFailures: 1, Fallbacks: 1, Searches: 1, EffectiveHits: 1,
				SyncSuccesses: 1, SyncConflicts: 1, SyncPauses: 1,
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadMetrics(dir, 1)
	if err != nil || len(got) != 1 {
		t.Fatalf("ReadMetrics = %#v, %v", got, err)
	}
	want := Metric{
		Day: day, Captured: count, Filtered: map[string]int{"progress": count}, Pending: count,
		Evicted: count, EvictionReasons: map[string]int{"duplicate": count},
		ModelFailures: count, Fallbacks: count, Searches: count, EffectiveHits: count,
		SyncSuccesses: count, SyncConflicts: count, SyncPauses: count,
	}
	if !reflect.DeepEqual(got[0], want) {
		t.Fatalf("aggregate = %#v, want %#v", got[0], want)
	}
	data, err := os.ReadFile(filepath.Join(dir, day+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "\n") != 1 || strings.Contains(string(data), "候选") || strings.Contains(string(data), "content") {
		t.Fatalf("metrics must be one aggregate line without payloads: %s", data)
	}
	var raw map[string]any
	if err := json.Unmarshal(bytesTrimLine(data), &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["content"]; ok {
		t.Fatal("metrics contain process content")
	}
	for i := 1; i < 3; i++ {
		old := today.AddDate(0, 0, -i).Format("2006-01-02")
		if err := AppendMetric(dir, old, Metric{Day: old, Captured: 1}); err != nil {
			t.Fatal(err)
		}
	}
	got, err = ReadMetrics(dir, 2)
	if err != nil || len(got) != 2 || got[0].Day != today.AddDate(0, 0, -1).Format("2006-01-02") || got[1].Day != day {
		t.Fatalf("two-day metrics = %#v, %v", got, err)
	}
}

func TestMetricsRetentionNinetyDays(t *testing.T) {
	dir := t.TempDir()
	today := time.Now()
	oldest := today.AddDate(0, 0, -89).Format("2006-01-02")
	expired := today.AddDate(0, 0, -90).Format("2006-01-02")
	future := today.AddDate(0, 0, 1).Format("2006-01-02")
	if err := os.WriteFile(filepath.Join(dir, expired+".jsonl"), []byte(`{"day":"`+expired+`","captured":1}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, day := range []string{oldest, today.Format("2006-01-02")} {
		if err := AppendMetric(dir, day, Metric{Day: day, Captured: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, expired+".jsonl")); !os.IsNotExist(err) {
		t.Fatalf("expired metrics still exist: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, oldest+".jsonl")); err != nil {
		t.Fatalf("90th-day metrics removed: %v", err)
	}
	if err := AppendMetric(dir, future, Metric{Day: future}); err == nil {
		t.Fatal("future metric accepted")
	}
	got, err := ReadMetrics(dir, 90)
	if err != nil || len(got) != 2 {
		t.Fatalf("90-day read = %#v, %v", got, err)
	}
}

func TestMetricsValidationAndMalformedPreservation(t *testing.T) {
	dir := t.TempDir()
	day := time.Now().Format("2006-01-02")
	for _, metric := range []Metric{
		{Day: "2026-02-30"},
		{Day: day, Captured: -1},
		{Day: day, Evicted: -1},
		{Day: day, Filtered: map[string]int{"": 1}},
		{Day: day, EvictionReasons: map[string]int{"unknown": 1}},
	} {
		if err := AppendMetric(dir, metric.Day, metric); err == nil {
			t.Errorf("AppendMetric(%#v) succeeded", metric)
		}
	}
	if _, err := ReadMetrics(dir, 0); err == nil {
		t.Fatal("ReadMetrics accepted zero days")
	}
	if _, err := ReadMetrics(dir, -1); err == nil {
		t.Fatal("ReadMetrics accepted negative days")
	}
	if got, err := ReadMetrics(filepath.Join(dir, "missing"), 1); err != nil || len(got) != 0 {
		t.Fatalf("missing metrics = %#v, %v", got, err)
	}
	path := filepath.Join(dir, day+".jsonl")
	if err := os.WriteFile(path, []byte("{bad}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AppendMetric(dir, day, Metric{Day: day, Captured: 1}); err == nil {
		t.Fatal("AppendMetric accepted malformed file")
	}
	if data, _ := os.ReadFile(path); string(data) != "{bad}\n" {
		t.Fatalf("malformed metric changed: %q", data)
	}
	if _, err := ReadMetrics(dir, 1); err == nil {
		t.Fatal("ReadMetrics accepted malformed file")
	}
}

func TestMetricsMissingFieldsAndExtraPayloadRejected(t *testing.T) {
	dir := t.TempDir()
	day := time.Now().Format("2006-01-02")
	if err := AppendMetric(dir, day, Metric{Day: day, Captured: 1}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, day+".jsonl")
	if err := os.WriteFile(path, []byte(`{"day":"`+day+`","captured":1,"content":"secret"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadMetrics(dir, 1); err == nil {
		t.Fatal("unknown payload field accepted")
	}
}

func TestMetricsRejectInvalidPersistedAggregates(t *testing.T) {
	dir := t.TempDir()
	day := time.Now().Format("2006-01-02")
	path := filepath.Join(dir, day+".jsonl")
	for _, content := range []string{
		"{}\n{}\n",
		`{"day":"` + day + `","captured":-1}` + "\n",
		`{"day":"` + day + `","filtered":{"progress":-1}}` + "\n",
		`{"day":"` + day + `","eviction_reasons":{"low_value":-1}}` + "\n",
		`{"day":"` + day + `"}` + " {}\n",
		`{"day":"` + time.Now().AddDate(0, 0, -1).Format("2006-01-02") + `"}` + "\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadMetrics(dir, 1); err == nil {
			t.Errorf("ReadMetrics accepted %q", content)
		}
		if err := AppendMetric(dir, day, Metric{Captured: 1}); err == nil {
			t.Errorf("AppendMetric accepted %q", content)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "2026-99-99.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AppendMetric(dir, day, Metric{Captured: 1}); err == nil {
		t.Fatal("invalid metrics filename accepted during cleanup")
	}
}

func bytesTrimLine(data []byte) []byte {
	return []byte(strings.TrimSuffix(string(data), "\n"))
}
