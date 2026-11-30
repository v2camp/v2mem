package main

// 周期写入器用例（Task 4）：空周期落盘、权限、原子写、重复写稳定、打码。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readPeriodFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取周期文件 %s: %v", path, err)
	}
	return string(b)
}

func TestWritePeriodArtifactsEmptyPeriod(t *testing.T) {
	st := newJudgeStore(t)
	now, _, err := periodRange(metricsTestPeriod)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(48 * time.Hour)
	arts, err := writePeriodArtifacts(st, metricsTestPeriod, now)
	if err != nil {
		t.Fatalf("writePeriodArtifacts: %v", err)
	}
	if arts.Period != metricsTestPeriod || arts.Samples != 0 || arts.Overflow != 0 {
		t.Fatalf("写出结果异常: %+v", arts)
	}
	dir := periodsDir(st.Path())
	if arts.MetricsPath != filepath.Join(dir, metricsTestPeriod+".metrics.md") ||
		arts.SamplesPath != filepath.Join(dir, metricsTestPeriod+".samples.md") {
		t.Fatalf("文件路径不在周期目录下: %+v", arts)
	}

	if di, err := os.Stat(dir); err != nil {
		t.Fatalf("周期目录不存在: %v", err)
	} else if perm := di.Mode().Perm(); perm != 0o700 {
		t.Errorf("周期目录权限 = %o，want 700", perm)
	}
	for _, p := range []string{arts.MetricsPath, arts.SamplesPath} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("周期文件不存在 %s: %v", p, err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s 权限 = %o，want 600", p, perm)
		}
	}

	metrics := readPeriodFile(t, arts.MetricsPath)
	if !strings.Contains(metrics, "# 周期指标 "+metricsTestPeriod) ||
		!strings.Contains(metrics, "观测数：0") {
		t.Errorf("空周期指标内容异常:\n%s", metrics)
	}
	samples := readPeriodFile(t, arts.SamplesPath)
	if !strings.Contains(samples, "本周期无样本") {
		t.Errorf("空周期样本文件应显式注明无样本:\n%s", samples)
	}
}

func TestWritePeriodArtifactsRepeatable(t *testing.T) {
	st := newJudgeStore(t)
	seedPeriodSampleFixture(t, st)
	start, _ := periodTestWindow(t, metricsTestPeriod)
	now := start.Add(72 * time.Hour)

	first, err := writePeriodArtifacts(st, metricsTestPeriod, now)
	if err != nil {
		t.Fatalf("首次写出: %v", err)
	}
	firstMetrics := readPeriodFile(t, first.MetricsPath)
	firstSamples := readPeriodFile(t, first.SamplesPath)
	if first.Samples != 7 {
		t.Fatalf("样本数 = %d，want 7", first.Samples)
	}

	second, err := writePeriodArtifacts(st, metricsTestPeriod, now)
	if err != nil {
		t.Fatalf("重复写出: %v", err)
	}
	if got := readPeriodFile(t, second.MetricsPath); got != firstMetrics {
		t.Errorf("同一周期重复写的指标不一致:\n--- first ---\n%s\n--- second ---\n%s", firstMetrics, got)
	}
	if got := readPeriodFile(t, second.SamplesPath); got != firstSamples {
		t.Errorf("同一周期重复写的样本不一致")
	}

	// 假 key 不得以明文进文件。
	for _, bad := range []string{"supersecretvalue123", "api_key=supersecretvalue123"} {
		if strings.Contains(firstSamples, bad) {
			t.Errorf("样本文件出现明文密钥 %q:\n%s", bad, firstSamples)
		}
	}
	if !strings.Contains(firstSamples, "[redacted]") {
		t.Errorf("样本文件应出现打码标记:\n%s", firstSamples)
	}
	if !strings.Contains(firstSamples, "类型分布") {
		t.Errorf("非空样本文件应输出类型分布:\n%s", firstSamples)
	}
}

func TestWriteFileAtomicFailureLeavesNoPartialFile(t *testing.T) {
	dir := t.TempDir()
	// 目标是一个已存在的目录：rename 必然失败，临时文件必须被清掉。
	target := filepath.Join(dir, "occupied")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(target, []byte("half written")); err == nil {
		t.Fatal("对目录 rename 应失败")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("失败后残留临时文件: %s", e.Name())
		}
	}
	// 目录不存在时 CreateTemp 直接失败，同样不该留下任何文件。
	if err := writeFileAtomic(filepath.Join(dir, "missing", "x.md"), []byte("x")); err == nil {
		t.Fatal("目录不存在时应失败")
	}
}

func TestWritePeriodArtifactsRejectsBadPeriod(t *testing.T) {
	st := newJudgeStore(t)
	if _, err := writePeriodArtifacts(st, "2026-W99", time.Now()); err == nil {
		t.Fatal("非法周期应报错")
	}
	if _, err := os.Stat(periodsDir(st.Path())); !os.IsNotExist(err) {
		t.Errorf("失败时不应创建周期目录，stat err = %v", err)
	}
}

func TestPeriodRenderHelpers(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{0, "刚刚"},
		{-time.Hour, "刚刚"},
		{30 * time.Minute, "30 分钟"},
		{5 * time.Hour, "5 小时"},
		{3 * 24 * time.Hour, "3 天"},
	}
	for _, c := range cases {
		if got := formatPeriodAge(c.d); got != c.want {
			t.Errorf("formatPeriodAge(%s) = %q，want %q", c.d, got, c.want)
		}
	}
	if got := dashIfEmpty("  "); got != "—" {
		t.Errorf("dashIfEmpty 空串 = %q", got)
	}
	if got := dashIfEmpty("x"); got != "x" {
		t.Errorf("dashIfEmpty 非空 = %q", got)
	}
	if got := indentBlock(""); !strings.Contains(got, "（无正文）") {
		t.Errorf("indentBlock 空正文 = %q", got)
	}
	if got := indentBlock("第一行\n第二行"); got != "    第一行\n    第二行\n" {
		t.Errorf("indentBlock 缩进异常: %q", got)
	}

	m := &PeriodMetrics{Period: metricsTestPeriod, StartAt: 0, EndAt: 0, FlowError: "表缺失"}
	if got := renderMetricsMarkdown(m); !strings.Contains(got, "不可用：表缺失") {
		t.Errorf("flow 错误应写进指标文件:\n%s", got)
	}
}
