package memory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const metricRetentionDays = 90

// Metric contains aggregate counters only; process and memory content must
// never be stored in metrics. Map keys are rule IDs and eviction reasons.
type Metric struct {
	Day             string         `json:"day"`
	Captured        int            `json:"captured"`
	Filtered        map[string]int `json:"filtered,omitempty"`
	Pending         int            `json:"pending"`
	Distilled       int            `json:"distilled"`
	Evicted         int            `json:"evicted"`
	EvictionReasons map[string]int `json:"eviction_reasons,omitempty"`
	ModelFailures   int            `json:"model_failures"`
	Fallbacks       int            `json:"fallbacks"`
	Searches        int            `json:"searches"`
	EffectiveHits   int            `json:"effective_hits"`
	SyncSuccesses   int            `json:"sync_successes"`
	SyncConflicts   int            `json:"sync_conflicts"`
	SyncPauses      int            `json:"sync_pauses"`
}

// AppendMetric merges counters into one aggregate record for day. Writes and
// retention cleanup share a directory lock so concurrent Hooks cannot lose
// updates. Days older than the inclusive 90-day window are rejected.
func AppendMetric(dir, day string, metric Metric) error {
	metric.Day = day
	cutoff := metricCutoff(time.Now())
	if err := validateMetric(metric, cutoff); err != nil {
		return err
	}
	unlock, err := lockDocument(filepath.Join(dir, "metrics"))
	if err != nil {
		return err
	}
	defer unlock()
	if err := cleanMetrics(dir, cutoff); err != nil {
		return err
	}
	path := filepath.Join(dir, day+".jsonl")
	lines, err := readJSONL(path)
	if err != nil {
		return err
	}
	if len(lines) > 1 {
		return errors.New("daily metrics must contain exactly one aggregate record")
	}
	var aggregate Metric
	if len(lines) == 1 {
		if err := decodeStrict(lines[0], &aggregate); err != nil {
			return err
		}
		if err := validateMetric(aggregate, cutoff); err != nil {
			return err
		}
		if aggregate.Day != day {
			return errors.New("daily metric date does not match filename")
		}
	}
	mergeMetric(&aggregate, metric)
	data, err := marshalJSONL([]Metric{aggregate})
	if err != nil {
		return err
	}
	return writeAtomicLocked(path, data)
}

// ReadMetrics returns daily aggregates in ascending date order for the last
// days calendar days, including today. Requests over 90 days are capped.
func ReadMetrics(dir string, days int) ([]Metric, error) {
	if days <= 0 {
		return nil, errors.New("metric day count must be positive")
	}
	if days > metricRetentionDays {
		days = metricRetentionDays
	}
	cutoff := time.Now().AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	paths, err := filepath.Glob(filepath.Join(dir, "????-??-??.jsonl"))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return []Metric{}, nil
	}
	sort.Strings(paths)
	metrics := make([]Metric, 0, len(paths))
	for _, path := range paths {
		day := filepath.Base(path)
		day = day[:len(day)-len(".jsonl")]
		if day < cutoff {
			continue
		}
		lines, err := readJSONL(path)
		if err != nil {
			return nil, fmt.Errorf("metrics %s: %w", day, err)
		}
		if len(lines) != 1 {
			return nil, fmt.Errorf("metrics %s must contain exactly one aggregate record", day)
		}
		var metric Metric
		if err := decodeStrict(lines[0], &metric); err != nil {
			return nil, fmt.Errorf("metrics %s: %w", day, err)
		}
		if err := validateMetric(metric, metricCutoff(time.Now())); err != nil {
			return nil, fmt.Errorf("metrics %s: %w", day, err)
		}
		if metric.Day != day {
			return nil, fmt.Errorf("metrics %s contains date %s", day, metric.Day)
		}
		metrics = append(metrics, metric)
	}
	return metrics, nil
}

func validateMetric(metric Metric, cutoff string) error {
	if _, err := time.Parse("2006-01-02", metric.Day); err != nil {
		return fmt.Errorf("invalid metric day %q: %w", metric.Day, err)
	}
	if metric.Day < cutoff {
		return fmt.Errorf("metric day %s is outside the %d-day retention window", metric.Day, metricRetentionDays)
	}
	if metric.Day > time.Now().Format("2006-01-02") {
		return fmt.Errorf("metric day %s is in the future", metric.Day)
	}
	counts := []int{
		metric.Captured, metric.Pending, metric.Distilled, metric.Evicted,
		metric.ModelFailures, metric.Fallbacks, metric.Searches, metric.EffectiveHits,
		metric.SyncSuccesses, metric.SyncConflicts, metric.SyncPauses,
	}
	for _, count := range counts {
		if count < 0 {
			return errors.New("metric counts must not be negative")
		}
	}
	for rule, count := range metric.Filtered {
		if rule == "" || count < 0 {
			return errors.New("rule filter counts require a rule ID and nonnegative count")
		}
	}
	for reason, count := range metric.EvictionReasons {
		if !validEvictionReason(reason) || count < 0 {
			return fmt.Errorf("invalid eviction reason count %q=%d", reason, count)
		}
	}
	return nil
}

func mergeMetric(dst *Metric, src Metric) {
	if dst.Day == "" {
		dst.Day = src.Day
	}
	dst.Captured += src.Captured
	dst.Pending += src.Pending
	dst.Distilled += src.Distilled
	dst.Evicted += src.Evicted
	dst.ModelFailures += src.ModelFailures
	dst.Fallbacks += src.Fallbacks
	dst.Searches += src.Searches
	dst.EffectiveHits += src.EffectiveHits
	dst.SyncSuccesses += src.SyncSuccesses
	dst.SyncConflicts += src.SyncConflicts
	dst.SyncPauses += src.SyncPauses
	if len(src.Filtered) > 0 && dst.Filtered == nil {
		dst.Filtered = make(map[string]int)
	}
	for key, count := range src.Filtered {
		dst.Filtered[key] += count
	}
	if len(src.EvictionReasons) > 0 && dst.EvictionReasons == nil {
		dst.EvictionReasons = make(map[string]int)
	}
	for key, count := range src.EvictionReasons {
		dst.EvictionReasons[key] += count
	}
}

func metricCutoff(now time.Time) string {
	return now.AddDate(0, 0, -(metricRetentionDays - 1)).Format("2006-01-02")
}

func cleanMetrics(dir string, cutoff string) error {
	paths, err := filepath.Glob(filepath.Join(dir, "????-??-??.jsonl"))
	if err != nil {
		return err
	}
	for _, path := range paths {
		base := filepath.Base(path)
		day := base[:len(base)-len(".jsonl")]
		if _, err := time.Parse("2006-01-02", day); err != nil {
			return fmt.Errorf("invalid metrics filename %q", base)
		}
		if day < cutoff {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
