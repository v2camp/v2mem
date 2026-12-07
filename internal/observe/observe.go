// Package observe turns local v2mem artifacts into one weekly health report.
//
// It is read-only: it never writes memory.md, pending, eviction, metrics or the
// index. Every number comes from artifacts the pipeline already produces, so a
// report can always be regenerated from the same files.
package observe

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/memory"
)

// maxSamples caps how many memory entries and eviction records a report shows.
// The report is meant for human review, so a bounded sample beats a full dump.
const maxSamples = 20

// metricWindowDays is how far back metrics are read. It matches the retention
// window enforced by memory.ReadMetrics, which rejects older days.
const metricWindowDays = 90

// Week is one ISO week in local time: [Start, End) with Monday 00:00 start.
type Week struct {
	ID    string
	Start time.Time
	End   time.Time
}

// CurrentWeek returns the ISO week containing now.
func CurrentWeek(now time.Time) Week {
	return weekOf(now)
}

func weekOf(t time.Time) Week {
	start := isoWeekStart(t)
	return Week{
		ID:    isoWeekID(start),
		Start: start,
		End:   start.AddDate(0, 0, 7),
	}
}

// isoWeekStart returns Monday 00:00 of the ISO week containing t.
func isoWeekStart(t time.Time) time.Time {
	weekday := int(t.Weekday())
	if weekday == 0 {
		weekday = 7 // ISO: Sunday is the 7th day, not the first.
	}
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	return day.AddDate(0, 0, -(weekday - 1))
}

func isoWeekID(monday time.Time) string {
	year, week := monday.ISOWeek()
	return fmt.Sprintf("%04d-W%02d", year, week)
}

// ParseWeekID resolves a strict YYYY-Www identifier into its local week range.
// Non-existent weeks such as 2021-W53 are rejected rather than silently
// shifted into the next year.
func ParseWeekID(id string) (Week, error) {
	trimmed := strings.TrimSpace(id)
	parts := strings.Split(trimmed, "-W")
	if len(parts) != 2 || len(parts[0]) != 4 || len(parts[1]) != 2 {
		return Week{}, fmt.Errorf("invalid week id %q, expected YYYY-Www", id)
	}
	year, err := strconv.Atoi(parts[0])
	if err != nil || year < 1970 {
		return Week{}, fmt.Errorf("invalid week year in %q", id)
	}
	week, err := strconv.Atoi(parts[1])
	if err != nil || week < 1 || week > 53 {
		return Week{}, fmt.Errorf("invalid week number in %q", id)
	}
	// ISO week 1 is the week containing January 4th.
	jan4 := time.Date(year, time.January, 4, 0, 0, 0, 0, time.Local)
	start := isoWeekStart(jan4).AddDate(0, 0, (week-1)*7)
	gotYear, gotWeek := start.ISOWeek()
	if gotYear != year || gotWeek != week {
		return Week{}, fmt.Errorf("week %q does not exist", id)
	}
	return Week{ID: isoWeekID(start), Start: start, End: start.AddDate(0, 0, 7)}, nil
}

// Input lists the local artifacts one report reads.
type Input struct {
	MetricsDir   string
	MemoryPath   string
	EvictionPath string
	PendingPath  string
	IndexPath    string
	DedupPath    string
	Now          time.Time
}

// Stage is one link of the pipeline with its counters and derived rate.
type Stage struct {
	Name    string         `json:"name"`
	Count   int            `json:"count"`
	Total   int            `json:"total"`
	Rate    float64        `json:"rate"`
	Detail  map[string]int `json:"detail,omitempty"`
	Comment string         `json:"comment,omitempty"`
}

// MemoryItem is one reviewed memory entry.
type MemoryItem struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	Date    string `json:"date"`
	Content string `json:"content"`
	Status  string `json:"status,omitempty"`
}

// EvictionItem is one reviewed discard sample.
type EvictionItem struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	Reason  string `json:"reason"`
	Source  string `json:"source"`
	At      string `json:"at"`
	Content string `json:"content"`
}

// Artifact is one local intermediate file with its size and retention note.
type Artifact struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Bytes   int64  `json:"bytes"`
	Records int    `json:"records,omitempty"`
	Note    string `json:"note,omitempty"`
}

// Finding is one health verdict with a concrete next action.
type Finding struct {
	Level  string `json:"level"` // ok | warn | bad
	Stage  string `json:"stage"`
	Detail string `json:"detail"`
	Action string `json:"action,omitempty"`
}

// Report is the whole weekly observation.
type Report struct {
	Week      string `json:"week"`
	Start     string `json:"start"`
	End       string `json:"end"`
	Days      int    `json:"days_with_data"`
	Admission Stage  `json:"admission"`
	Process   Stage  `json:"process"`
	Retain    Stage  `json:"retain"`
	Discard   Stage  `json:"discard"`
	Usage     Stage  `json:"usage"`
	Sync      Stage  `json:"sync"`
	Memories  struct {
		Total  int          `json:"total"`
		Active int          `json:"active"`
		Week   int          `json:"added_this_week"`
		Items  []MemoryItem `json:"items"`
	} `json:"memories"`
	Evictions struct {
		Total   int            `json:"total"`
		Week    int            `json:"this_week"`
		Reasons map[string]int `json:"reasons"`
		Items   []EvictionItem `json:"items"`
	} `json:"evictions"`
	Pending struct {
		Count  int    `json:"count"`
		Oldest string `json:"oldest,omitempty"`
		Age    string `json:"age,omitempty"`
	} `json:"pending"`
	Artifacts []Artifact `json:"artifacts"`
	Findings  []Finding  `json:"findings"`
}

// Build assembles the weekly report. Missing artifacts are treated as empty:
// "nothing captured yet" is a valid state, not a failure.
func Build(input Input, week Week, samples int) (Report, error) {
	if samples <= 0 {
		samples = maxSamples
	}
	if samples > maxSamples {
		samples = maxSamples
	}
	now := input.Now
	if now.IsZero() {
		now = time.Now()
	}
	report := Report{
		Week:  week.ID,
		Start: week.Start.Format("2006-01-02"),
		End:   week.End.Add(-time.Second).Format("2006-01-02"),
	}

	metrics, err := memory.ReadMetrics(input.MetricsDir, metricWindowDays)
	if err != nil {
		return Report{}, fmt.Errorf("read metrics: %w", err)
	}
	weekMetrics := make([]memory.Metric, 0, len(metrics))
	for _, metric := range metrics {
		day, parseErr := time.ParseInLocation("2006-01-02", metric.Day, time.Local)
		if parseErr != nil {
			continue
		}
		if day.Before(week.Start) || !day.Before(week.End) {
			continue
		}
		weekMetrics = append(weekMetrics, metric)
	}
	report.Days = len(weekMetrics)
	aggregate := aggregateMetrics(weekMetrics)
	report.Admission = admissionStage(aggregate)
	report.Process = processStage(aggregate)
	report.Retain = retainStage(aggregate)
	report.Discard = discardStage(aggregate)
	report.Usage = usageStage(aggregate)
	report.Sync = syncStage(aggregate)

	if err := fillMemories(&report, input.MemoryPath, week, samples); err != nil {
		return Report{}, err
	}
	if err := fillEvictions(&report, input.EvictionPath, week, samples); err != nil {
		return Report{}, err
	}
	fillPending(&report, input.PendingPath, now)
	report.Artifacts = collectArtifacts(input)
	report.Findings = evaluate(report, aggregate, now)
	return report, nil
}

func aggregateMetrics(metrics []memory.Metric) memory.Metric {
	var out memory.Metric
	for _, metric := range metrics {
		out.Captured += metric.Captured
		out.Pending += metric.Pending
		out.Distilled += metric.Distilled
		out.Evicted += metric.Evicted
		out.ModelFailures += metric.ModelFailures
		out.Fallbacks += metric.Fallbacks
		out.Searches += metric.Searches
		out.EffectiveHits += metric.EffectiveHits
		out.SyncSuccesses += metric.SyncSuccesses
		out.SyncConflicts += metric.SyncConflicts
		out.SyncPauses += metric.SyncPauses
		out.Filtered = mergeCounts(out.Filtered, metric.Filtered)
		out.EvictionReasons = mergeCounts(out.EvictionReasons, metric.EvictionReasons)
	}
	return out
}

func mergeCounts(dst, src map[string]int) map[string]int {
	if len(src) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[string]int, len(src))
	}
	for key, count := range src {
		dst[key] += count
	}
	return dst
}

// admissionStage answers "what reached the queue at all". Filtered counts are
// rule drops before the queue, so the rate is the share that survived rules.
func admissionStage(m memory.Metric) Stage {
	filtered := sumCounts(m.Filtered)
	total := m.Captured + filtered
	stage := Stage{Name: "准入", Count: m.Captured, Total: total, Detail: copyCounts(m.Filtered)}
	stage.Rate = ratio(m.Captured, total)
	switch {
	case total == 0:
		stage.Comment = "本周无捕获"
	case filtered > m.Captured:
		stage.Comment = "规则丢弃多于入队，先看 detail 里的规则分布"
	default:
		stage.Comment = "规则预过滤正常"
	}
	return stage
}

// processStage answers "did the model actually run". Model failures mean whole
// batches were evicted, which is the single most damaging failure mode.
func processStage(m memory.Metric) Stage {
	stage := Stage{Name: "加工", Count: m.Distilled, Total: m.Distilled + m.ModelFailures}
	stage.Rate = ratio(m.Distilled, stage.Total)
	stage.Detail = map[string]int{"model_failures": m.ModelFailures, "fallbacks": m.Fallbacks}
	switch {
	case stage.Total == 0:
		stage.Comment = "本周未触发提炼"
	case m.ModelFailures > 0:
		stage.Comment = "模型失败导致整批淘汰，检查 mem setup"
	default:
		stage.Comment = "提炼链路正常"
	}
	return stage
}

// retainStage answers "how much became memory". Distilled is the promoted
// count, so the rate is promotion over everything the model judged.
func retainStage(m memory.Metric) Stage {
	stage := Stage{Name: "记忆", Count: m.Distilled, Total: m.Distilled + m.Evicted}
	stage.Rate = ratio(m.Distilled, stage.Total)
	if stage.Total == 0 {
		stage.Comment = "本周无裁决结果"
	}
	return stage
}

func discardStage(m memory.Metric) Stage {
	stage := Stage{Name: "丢弃", Count: m.Evicted, Total: m.Distilled + m.Evicted, Detail: copyCounts(m.EvictionReasons)}
	stage.Rate = ratio(m.Evicted, stage.Total)
	if stage.Total == 0 {
		stage.Comment = "本周无丢弃"
	}
	return stage
}

func usageStage(m memory.Metric) Stage {
	stage := Stage{Name: "读侧", Count: m.EffectiveHits, Total: m.Searches}
	stage.Rate = ratio(m.EffectiveHits, m.Searches)
	switch {
	case m.Searches == 0:
		stage.Comment = "本周无检索记录"
	case m.EffectiveHits == 0:
		stage.Comment = "有检索但零命中，检索或沉淀有问题"
	default:
		stage.Comment = "检索有命中"
	}
	return stage
}

func syncStage(m memory.Metric) Stage {
	stage := Stage{Name: "同步", Count: m.SyncSuccesses, Total: m.SyncSuccesses + m.SyncConflicts + m.SyncPauses}
	stage.Rate = ratio(m.SyncSuccesses, stage.Total)
	stage.Detail = map[string]int{"conflicts": m.SyncConflicts, "pauses": m.SyncPauses}
	if stage.Total == 0 {
		stage.Comment = "本周无同步动作"
	}
	return stage
}

func fillMemories(report *Report, path string, week Week, samples int) error {
	doc, err := memory.Parse(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("parse memory document: %w", err)
	}
	report.Memories.Total = len(doc.Entries)
	items := make([]MemoryItem, 0, len(doc.Entries))
	for _, entry := range doc.Entries {
		if entry.Status != "withdrawn" {
			report.Memories.Active++
		}
		inWeek := entryInWeek(entry.Date, week)
		if inWeek {
			report.Memories.Week++
		}
		items = append(items, MemoryItem{
			ID: entry.ID, Project: entry.Project, Date: entry.Date,
			Content: entry.Content, Status: entry.Status,
		})
	}
	// Newest first: review cares about what just landed, not the oldest entry.
	sort.SliceStable(items, func(i, j int) bool { return items[i].Date > items[j].Date })
	if len(items) > samples {
		items = items[:samples]
	}
	report.Memories.Items = items
	return nil
}

func entryInWeek(date string, week Week) bool {
	day, err := time.ParseInLocation("2006-01-02", date, time.Local)
	if err != nil {
		return false
	}
	return !day.Before(week.Start) && day.Before(week.End)
}

func fillEvictions(report *Report, path string, week Week, samples int) error {
	records, err := memory.ListEviction(path, memory.EvictionFilter{})
	if err != nil {
		return fmt.Errorf("read eviction queue: %w", err)
	}
	report.Evictions.Total = len(records)
	report.Evictions.Reasons = map[string]int{}
	items := make([]EvictionItem, 0, len(records))
	for _, record := range records {
		at, parseErr := time.Parse(time.RFC3339, record.CreatedAt)
		if parseErr == nil && !at.Before(week.Start) && at.Before(week.End) {
			report.Evictions.Week++
			report.Evictions.Reasons[record.Reason]++
		}
		items = append(items, EvictionItem{
			ID: record.ID, Project: record.Project, Reason: record.Reason,
			Source: record.Source, At: record.CreatedAt, Content: record.Content,
		})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].At > items[j].At })
	if len(items) > samples {
		items = items[:samples]
	}
	report.Evictions.Items = items
	return nil
}

func fillPending(report *Report, path string, now time.Time) {
	pending, err := memory.ReadPending(path)
	if err != nil {
		return
	}
	report.Pending.Count = len(pending)
	var oldest time.Time
	for _, candidate := range pending {
		at, parseErr := time.Parse(time.RFC3339, candidate.CreatedAt)
		if parseErr != nil {
			continue
		}
		if oldest.IsZero() || at.Before(oldest) {
			oldest = at
		}
	}
	if oldest.IsZero() {
		return
	}
	report.Pending.Oldest = oldest.Local().Format(time.RFC3339)
	report.Pending.Age = now.Sub(oldest).Round(time.Minute).String()
}

func collectArtifacts(input Input) []Artifact {
	specs := []struct {
		name string
		path string
		note string
	}{
		{"memory.md", input.MemoryPath, "唯一真理源，随 store 同步"},
		{"pending.jsonl", input.PendingPath, "待提炼候选，上限 500"},
		{"eviction.jsonl", input.EvictionPath, "丢弃样本，上限 500"},
		{"index/mem.db", input.IndexPath, "派生索引，可由 memory.md 重建"},
		{"dedup.json", input.DedupPath, "去重历史，上限 4096 条"},
	}
	artifacts := make([]Artifact, 0, len(specs))
	for _, spec := range specs {
		if spec.path == "" {
			continue
		}
		info, err := os.Stat(spec.path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		artifacts = append(artifacts, Artifact{
			Name: spec.name, Path: spec.path, Bytes: info.Size(), Note: spec.note,
		})
	}
	if input.MetricsDir != "" {
		entries, err := os.ReadDir(input.MetricsDir)
		if err == nil {
			var total int64
			count := 0
			for _, entry := range entries {
				if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
					continue
				}
				if info, statErr := entry.Info(); statErr == nil {
					total += info.Size()
					count++
				}
			}
			if count > 0 {
				artifacts = append(artifacts, Artifact{
					Name: "metrics/", Path: input.MetricsDir, Bytes: total, Records: count,
					Note: "每日计数，保留 90 天",
				})
			}
		}
	}
	return artifacts
}

// evaluate turns counters into verdicts. Every non-ok finding carries an
// action, because a warning without a next step is not actionable.
func evaluate(report Report, m memory.Metric, now time.Time) []Finding {
	findings := make([]Finding, 0, 8)
	add := func(level, stage, detail, action string) {
		findings = append(findings, Finding{Level: level, Stage: stage, Detail: detail, Action: action})
	}

	if report.Days == 0 {
		add("warn", "观测", "本周没有任何指标落盘", "确认钩子已启用；新开会话后跑 mem status 看沉淀是否增长")
	}
	if m.ModelFailures > 0 {
		add("bad", "加工", fmt.Sprintf("模型失败 %d 次，整批候选被淘汰", m.ModelFailures),
			"跑 mem setup --status 检查模型来源；恢复前可设 MEM_NO_AUTOMATION=1 避免候选空转")
	}
	if report.Admission.Total > 0 && report.Admission.Rate < 0.2 {
		add("warn", "准入", fmt.Sprintf("准入率 %.0f%%，规则丢弃远多于入队", report.Admission.Rate*100),
			"看 admission.detail 的规则分布，用 mem replay 验证规则是否误杀")
	}
	if m.Searches > 0 && m.EffectiveHits == 0 {
		add("bad", "读侧", fmt.Sprintf("%d 次检索零命中", m.Searches),
			"确认索引已重建且 memory.md 非空；必要时跑 mem migrate 触发重建")
	}
	if m.Searches == 0 && report.Memories.Active > 0 {
		add("warn", "读侧", "有记忆但本周无检索记录", "确认 UserPromptSubmit 钩子已启用；检索指标缺失时无法评估注入效果")
	}
	if report.Pending.Count >= 3 {
		add("warn", "加工", fmt.Sprintf("pending 积压 %d 条（最老 %s）", report.Pending.Count, report.Pending.Age),
			"满 3 条或等满 2 小时才提炼；积压不降说明钩子触发不足或模型不可用")
	}
	if m.SyncPauses > 0 {
		add("bad", "同步", fmt.Sprintf("同步暂停 %d 次", m.SyncPauses),
			"看 git -C ~/.v2mem/store status 处理冲突后重跑 mem sync")
	}
	if m.SyncSuccesses == 0 && m.SyncConflicts == 0 && m.SyncPauses == 0 {
		add("warn", "同步", "本周无同步动作，多机记忆未合流",
			"用 mem init --harness <宿主> --git-remote <私有仓库> 启用 store 同步")
	}
	if reasons := report.Evictions.Reasons; reasons[memory.EvictionUnsplittable] > 0 {
		add("warn", "丢弃", fmt.Sprintf("本周 %d 条因超长无法拆分被丢弃", reasons[memory.EvictionUnsplittable]),
			"模型拆分失败或内容确实过碎；检查模型可用性后再判断是否调整 30 字上限")
	}
	if reasons := report.Evictions.Reasons; reasons[memory.EvictionMissingCandidate] > 0 {
		add("warn", "丢弃", fmt.Sprintf("本周 %d 条候选模型未回应", reasons[memory.EvictionMissingCandidate]),
			"模型漏掉了候选 id，属于提示词契约问题；考虑收紧 buildPrompt 的返回格式")
	}
	if report.Memories.Active == 0 && report.Evictions.Total > 0 {
		add("bad", "记忆", "正式记忆为空，全部内容都在丢弃区",
			"先跑 mem observe 看丢弃原因；模型恢复后重跑迁移或等待下一批提炼")
	}
	if len(report.Artifacts) == 0 {
		add("warn", "瘦身", "未发现本机中间产物", "确认 ~/.v2mem 路径可读")
	}
	return findings
}

func ratio(part, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(part) / float64(total)
}

func sumCounts(counts map[string]int) int {
	total := 0
	for _, count := range counts {
		total += count
	}
	return total
}

func copyCounts(counts map[string]int) map[string]int {
	if len(counts) == 0 {
		return nil
	}
	out := make(map[string]int, len(counts))
	for key, count := range counts {
		out[key] = count
	}
	return out
}

// Render prints the report as plain text for human review.
func Render(report Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "== v2mem 周观测 %s（%s ~ %s，有数据 %d 天）==\n\n",
		report.Week, report.Start, report.End, report.Days)

	b.WriteString("全链路健康度\n")
	for _, stage := range []Stage{report.Admission, report.Process, report.Retain, report.Discard, report.Usage, report.Sync} {
		fmt.Fprintf(&b, "  %-4s %4d/%-4d %5.0f%%  %s\n", stage.Name, stage.Count, stage.Total, stage.Rate*100, stage.Comment)
		if len(stage.Detail) > 0 {
			fmt.Fprintf(&b, "       明细: %s\n", formatCounts(stage.Detail))
		}
	}

	fmt.Fprintf(&b, "\n记忆明细（共 %d 条，有效 %d，本周新增 %d；展示最新 %d 条）\n",
		report.Memories.Total, report.Memories.Active, report.Memories.Week, len(report.Memories.Items))
	for _, item := range report.Memories.Items {
		status := ""
		if item.Status != "" {
			status = " · " + item.Status
		}
		fmt.Fprintf(&b, "  [%s] %s · %s%s\n       %s\n", item.Project, item.Date, shortID(item.ID), status, item.Content)
	}
	if len(report.Memories.Items) == 0 {
		b.WriteString("  （空）\n")
	}

	fmt.Fprintf(&b, "\n丢弃区（共 %d 条，本周 %d 条；展示最新 %d 条）\n",
		report.Evictions.Total, report.Evictions.Week, len(report.Evictions.Items))
	if len(report.Evictions.Reasons) > 0 {
		fmt.Fprintf(&b, "  本周原因: %s\n", formatCounts(report.Evictions.Reasons))
	}
	for _, item := range report.Evictions.Items {
		fmt.Fprintf(&b, "  [%s] %s · %s\n       %s\n", item.Reason, item.Project, shortID(item.ID), truncate(item.Content, 120))
	}
	if len(report.Evictions.Items) == 0 {
		b.WriteString("  （空）\n")
	}

	if report.Pending.Count > 0 {
		fmt.Fprintf(&b, "\n待提炼积压 %d 条，最老 %s（%s）\n", report.Pending.Count, report.Pending.Oldest, report.Pending.Age)
	}

	if len(report.Artifacts) > 0 {
		b.WriteString("\n本机过程数据\n")
		for _, artifact := range report.Artifacts {
			fmt.Fprintf(&b, "  %-16s %8s  %s\n", artifact.Name, humanBytes(artifact.Bytes), artifact.Note)
		}
	}

	if len(report.Findings) > 0 {
		b.WriteString("\n结论与动作\n")
		for _, finding := range report.Findings {
			marker := map[string]string{"ok": "✓", "warn": "!", "bad": "✗"}[finding.Level]
			if marker == "" {
				marker = "·"
			}
			fmt.Fprintf(&b, "  %s [%s] %s\n", marker, finding.Stage, finding.Detail)
			if finding.Action != "" {
				fmt.Fprintf(&b, "      → %s\n", finding.Action)
			}
		}
	}
	return b.String()
}

func formatCounts(counts map[string]int) string {
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", key, counts[key]))
	}
	return strings.Join(parts, " ")
}

func shortID(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

func truncate(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}

func humanBytes(size int64) string {
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%dB", size)
	}
	div, exp := int64(unit), 0
	for n := size / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%cB", float64(size)/float64(div), "KMGTPE"[exp])
}

// Paths resolves the default local artifact locations under root.
func Paths(root string) Input {
	return Input{
		MetricsDir:   filepath.Join(root, "metrics"),
		MemoryPath:   filepath.Join(root, "store", "memory.md"),
		EvictionPath: filepath.Join(root, "eviction.jsonl"),
		PendingPath:  filepath.Join(root, "pending.jsonl"),
		IndexPath:    filepath.Join(root, "index", "mem.db"),
		DedupPath:    filepath.Join(root, "dedup.json"),
	}
}
