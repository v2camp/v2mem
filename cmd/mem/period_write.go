package main

// 周期明文写入器（Task 4）：把指标与样本渲染成 Markdown，原子落盘。
//
// 三条硬约束：
//   - 目录 0700、文件 0600；
//   - 原子写：同目录 CreateTemp → chmod → rename，失败不留半截文件；
//   - 空周期也写文件，样本文件明确写「本周期无样本」——「文件不存在」与
//     「本周期确实没有样本」是两件事，不能靠缺文件表达。
//
// 两个文件各自原子；跨文件的强一致由调用方（close 阶段）保证：任一步失败就
// 不写 period_closed，下一轮重写覆盖，读者不会把半套结果当成已关闭周期。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/store"
)

// PeriodArtifacts 是一次周期写出的结果，供 close 阶段写报告与 period_closed 标记。
type PeriodArtifacts struct {
	Period      string `json:"period"`
	MetricsPath string `json:"metrics_path"`
	SamplesPath string `json:"samples_path"`
	Samples     int    `json:"samples"`
	Overflow    int    `json:"samples_overflow"`
}

// periodArtifactText 是「已渲染、未落盘」的周期产物。
// close 的 --dry-run 只需要它回答「将写哪些文件、多少条样本」，不触碰文件系统。
type periodArtifactText struct {
	Metrics     *PeriodMetrics
	Samples     *PeriodSampleSet
	MetricsText string
	SamplesText string
}

// buildPeriodArtifacts 计算指标与样本并渲染成文本，但不写任何文件。
func buildPeriodArtifacts(st *store.Store, period string, now time.Time) (*periodArtifactText, error) {
	metrics, err := computePeriodMetrics(st, period, now)
	if err != nil {
		return nil, err
	}
	samples, err := extractPeriodSamples(st, period)
	if err != nil {
		return nil, err
	}
	return &periodArtifactText{
		Metrics:     metrics,
		Samples:     samples,
		MetricsText: renderMetricsMarkdown(metrics),
		SamplesText: renderSamplesMarkdown(samples),
	}, nil
}

// writePeriodArtifacts 计算指标与样本并写出两个周期文件。
func writePeriodArtifacts(st *store.Store, period string, now time.Time) (*PeriodArtifacts, error) {
	build, err := buildPeriodArtifacts(st, period, now)
	if err != nil {
		return nil, err
	}
	return writeBuiltPeriodArtifacts(st, period, build)
}

// writeBuiltPeriodArtifacts 把已渲染的产物原子落盘；dry-run 不经过这里。
func writeBuiltPeriodArtifacts(st *store.Store, period string, build *periodArtifactText) (*PeriodArtifacts, error) {
	dir := periodsDir(st.Path())
	if err := ensurePeriodsDir(dir); err != nil {
		return nil, err
	}
	metricsPath := filepath.Join(dir, period+periodMetricsSuffix)
	samplesPath := filepath.Join(dir, period+periodSamplesSuffix)
	if err := writeFileAtomic(metricsPath, []byte(build.MetricsText)); err != nil {
		return nil, fmt.Errorf("写周期指标失败: %w", err)
	}
	if err := writeFileAtomic(samplesPath, []byte(build.SamplesText)); err != nil {
		return nil, fmt.Errorf("写周期样本失败: %w", err)
	}
	return &PeriodArtifacts{
		Period: period, MetricsPath: metricsPath, SamplesPath: samplesPath,
		Samples: len(build.Samples.Samples), Overflow: build.Samples.Overflow,
	}, nil
}

// writePeriodDisposalFile 把处置清单追加/替换到已有的指标文件末尾。
//
// 不重新渲染整份指标：基础指标必须以「首次关闭时的快照」为准，
// oldest_pending_age 等字段不能因为第二次 close 的时钟不同而变化。
// 同目录 tmp + rename，权限 0600；重复调用会用最新处置段替换旧段。
func writePeriodDisposalFile(st *store.Store, period string, d *PeriodDisposal) error {
	dir := periodsDir(st.Path())
	if err := ensurePeriodsDir(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, period+periodMetricsSuffix)
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取周期指标失败: %w", err)
	}
	base := stripDisposalSection(string(raw))
	var b strings.Builder
	b.WriteString(strings.TrimRight(base, "\n"))
	b.WriteString("\n\n")
	renderDisposalSection(&b, d)
	if err := writeFileAtomic(path, []byte(b.String())); err != nil {
		return fmt.Errorf("写周期处置清单失败: %w", err)
	}
	return nil
}

// stripDisposalSection 去掉已有的处置段：重复调用只保留最新一份，
// 也覆盖掉人工编辑留下的同名段落。
func stripDisposalSection(s string) string {
	if i := strings.Index(s, disposalSectionHeader); i >= 0 {
		return strings.TrimRight(s[:i], "\n\t ")
	}
	return s
}

// ensurePeriodsDir 建周期目录并钉死 0700：目录可能由旧版本或人工创建，
// 只 MkdirAll 不会收紧已有权限。
func ensurePeriodsDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建周期目录失败: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("设置周期目录权限失败: %w", err)
	}
	return nil
}

// writeFileAtomic 在同目录写临时文件再 rename。
//
// rename 在同一文件系统内是原子的：读者要么看到旧文件，要么看到完整新文件。
// 失败路径显式删除临时文件——留着它比没有文件更容易让人误判「写了一半」。
func writeFileAtomic(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err = f.Chmod(0o600); err != nil {
		return fmt.Errorf("设置临时文件权限失败: %w", err)
	}
	if _, err = f.Write(data); err != nil {
		return fmt.Errorf("写临时文件失败: %w", err)
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("刷盘失败: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("关闭临时文件失败: %w", err)
	}
	if err = os.Rename(tmp, path); err != nil {
		return fmt.Errorf("重命名周期文件失败: %w", err)
	}
	return nil
}

// renderMetricsMarkdown 生成人可读的指标文件。内容只由入参决定：
// 同一周期、同一快照重复写出的字节完全一致（时间范围来自周期本身，不写生成时刻）。
func renderMetricsMarkdown(m *PeriodMetrics) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# 周期指标 %s\n\n", m.Period)
	fmt.Fprintf(&b, "- 周期：%s → %s（本地时区，左闭右开）\n\n",
		formatPeriodTime(m.StartAt), formatPeriodTime(m.EndAt))

	b.WriteString("## 数据动线\n\n")
	fmt.Fprintf(&b, "- 观测数：%d\n", m.Observations)
	fmt.Fprintf(&b, "- 提案/Bundle 数：%d\n", m.Bundles)
	fmt.Fprintf(&b, "- 候选数：%d\n", m.Candidates)
	fmt.Fprintf(&b, "- judge accept / reject / unsure：%d / %d / %d\n",
		m.JudgeAccept, m.JudgeReject, m.JudgeUnsure)
	fmt.Fprintf(&b, "- 自动采纳数：%d\n", m.AutoAdopted)
	fmt.Fprintf(&b, "- 人工 confirm / correct / withdraw：%d / %d / %d\n",
		m.HumanConfirm, m.HumanCorrect, m.HumanWithdraw)
	fmt.Fprintf(&b, "- 候选终态 rejected / failed / quarantined：%d / %d / %d\n",
		m.CandidatesRejected, m.CandidatesFailed, m.CandidatesQuarantined)

	b.WriteString("\n## 记忆\n\n")
	fmt.Fprintf(&b, "- active：%d（superseded、withdrawn、已过期不计）\n", m.ActiveMemories)
	fmt.Fprintf(&b, "- withdrawn：%d\n", m.WithdrawnMemories)
	fmt.Fprintf(&b, "- superseded：%d\n", m.SupersededMemories)
	fmt.Fprintf(&b, "- expired：%d\n", m.ExpiredMemories)
	fmt.Fprintf(&b, "- pending 积压：%d（最老 %s）\n",
		m.PendingBacklog, formatPeriodAge(m.OldestPendingAge))

	b.WriteString("\n## 读侧\n\n")
	fmt.Fprintf(&b, "- 检索次数：%d\n", m.Retrievals)
	fmt.Fprintf(&b, "- 空命中率：%.1f%%\n", m.EmptyHitRate*100)
	fmt.Fprintf(&b, "- 延迟 p50 / p95：%d ms / %d ms\n", m.LatencyP50MS, m.LatencyP95MS)

	b.WriteString("\n## flow 检查\n\n")
	if m.FlowError != "" {
		fmt.Fprintf(&b, "- 不可用：%s\n", m.FlowError)
	} else {
		fmt.Fprintf(&b, "- 通过：%d/%d（prod 剖面，只读诊断，不是关闭门禁）\n",
			m.FlowPassed, m.FlowTotal)
	}
	if d := m.Disposal; d != nil {
		b.WriteString("\n")
		renderDisposalSection(&b, d)
	}
	return b.String()
}

// disposalSectionHeader 是处置清单段的固定标题，也是重复写入时的定位锚点。
const disposalSectionHeader = "## 处置清单"

// renderDisposalSection 渲染处置清单。所有计数都写出，0 也显式列出。
func renderDisposalSection(b *strings.Builder, d *PeriodDisposal) {
	if d == nil {
		return
	}
	b.WriteString(disposalSectionHeader)
	b.WriteString("\n\n")
	fmt.Fprintf(b, "- observations：%d\n", d.Observations)
	fmt.Fprintf(b, "- 证据归档段：%d\n", d.Evidence)
	fmt.Fprintf(b, "- 候选标过期（pending）：%d\n", d.CandidatesExpired)
	fmt.Fprintf(b, "- 候选删除 accepted / expired / rejected / failed：%d / %d / %d / %d\n",
		d.CandidatesDeletedAccepted, d.CandidatesDeletedExpired,
		d.CandidatesDeletedRejected, d.CandidatesDeletedFailed)
	fmt.Fprintf(b, "- 隔离/撤回候选：%d\n", d.TransientCandidates)
	fmt.Fprintf(b, "- 完成 Bundle：%d（items %d）\n", d.Bundles, d.BundleItems)
	fmt.Fprintf(b, "- 裁决账：%d\n", d.Decisions)
	fmt.Fprintf(b, "- 审计账：distill_runs %d / read_traces %d（明细 %d）\n",
		d.AuditDistillRuns, d.AuditReadTraces, d.AuditReadTraceItems)
	fmt.Fprintf(b, "- 文件：plans %d / backup %d / spawn 归档 %d / spool .tmp %d / dead-letter %d / enhance %d / audit 归档 %d / periods %d / cursor %d\n",
		d.Plans, d.Backups, d.SpawnArchives, d.SpoolTmp, d.SpoolDeadLetter,
		d.Enhance, d.AuditArchives, d.PeriodFiles, d.CursorsDeleted)
	if d.Error != "" {
		fmt.Fprintf(b, "- 清理中断：%s\n", d.Error)
	}
}

// renderSamplesMarkdown 生成样本文件。空周期也必须落盘并显式注明。
func renderSamplesMarkdown(set *PeriodSampleSet) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# 周期样本 %s\n\n", set.Period)
	fmt.Fprintf(&b, "- 样本数：%d（上限 %d）\n", set.Total, periodSampleLimit)
	if set.Overflow > 0 {
		fmt.Fprintf(&b, "- 溢出：%d 条未落盘（超过单周期上限）\n", set.Overflow)
	}
	if len(set.Samples) == 0 {
		b.WriteString("\n本周期无样本。\n")
		return b.String()
	}
	counts := sampleTypeCounts(set.Samples)
	parts := make([]string, 0, len(sampleTypeOrder))
	for _, t := range sampleTypeOrder {
		if counts[t] > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", t, counts[t]))
		}
	}
	fmt.Fprintf(&b, "- 类型分布：%s\n", strings.Join(parts, " / "))

	for i, s := range set.Samples {
		fmt.Fprintf(&b, "\n## %d. %s · %s\n\n", i+1, formatPeriodTime(s.At), s.Type)
		fmt.Fprintf(&b, "- 工程：%s\n", dashIfEmpty(s.Project))
		fmt.Fprintf(&b, "- 候选：%s\n", dashIfEmpty(s.CandidateID))
		fmt.Fprintf(&b, "- 记忆：%s\n", dashIfEmpty(s.MemoryID))
		fmt.Fprintf(&b, "- 模型：verdict=%s，理由码=%s，model_tag=%s\n",
			dashIfEmpty(s.ModelVerdict), dashIfEmpty(s.ModelReason), dashIfEmpty(s.ModelTag))
		fmt.Fprintf(&b, "- 人工：%s（%s）\n",
			dashIfEmpty(s.HumanAction), dashIfEmpty(s.HumanReason))
		fmt.Fprintf(&b, "- 证据摘要：%s\n", dashIfEmpty(s.Evidence))
		b.WriteString("- 正文：\n")
		b.WriteString(indentBlock(s.Content))
	}
	return b.String()
}

// formatPeriodTime 用本地时间渲染周期边界与样本时间（秒级）。
func formatPeriodTime(unix int64) string {
	return time.Unix(unix, 0).Local().Format("2006-01-02 15:04:05")
}

// formatPeriodAge 把积压年龄压成「N 天 / N 小时 / 刚刚」。
func formatPeriodAge(d time.Duration) string {
	switch {
	case d <= 0:
		return "刚刚"
	case d >= 24*time.Hour:
		return fmt.Sprintf("%d 天", int(d/(24*time.Hour)))
	case d >= time.Hour:
		return fmt.Sprintf("%d 小时", int(d/time.Hour))
	default:
		return fmt.Sprintf("%d 分钟", int(d/time.Minute))
	}
}

// dashIfEmpty 让自包含字段在缺失时有稳定占位，不出现空冒号。
func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

// indentBlock 把正文按行缩进 4 格：Markdown 里是代码块，不会被正文里的
// `#`/`-` 打乱结构，也不依赖正文自己是否转义。
func indentBlock(s string) string {
	if strings.TrimSpace(s) == "" {
		return "    （无正文）\n"
	}
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	var b strings.Builder
	for _, line := range lines {
		b.WriteString("    ")
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}
