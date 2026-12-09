package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/harness"
	"github.com/v2camp/v2mem/internal/health"
	"github.com/v2camp/v2mem/internal/memory"
)

func TestStatusSnapshotAndRenderers(t *testing.T) {
	paths := setupNewHookHome(t)
	if err := memory.AppendMetric(paths.MetricsDir, time.Now().Format("2006-01-02"), memory.Metric{Captured: 3, EffectiveHits: 2, Evicted: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.IndexPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.IndexPath, []byte("index"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := distill.SaveModelConfig(distill.DefaultModelConfigPath(), distill.ModelConfig{Mode: "api", Provider: "deepseek", Model: "deepseek-flash"}); err != nil {
		t.Fatal(err)
	}
	s, err := StatusSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.Captured != 3 || s.EffectiveHits != 2 || s.Evicted != 1 || s.Index != "ready" || s.Model != "ready" {
		t.Fatalf("status = %+v", s)
	}
	if !strings.Contains(RenderPanel(s), "沉淀 3") || !strings.Contains(RenderOneLine(s), "v2mem:") {
		t.Fatalf("renderers: %q / %q", RenderPanel(s), RenderOneLine(s))
	}
}

func TestAutomationSwitchStopsAutomaticCaptureButNotCloseout(t *testing.T) {
	paths := setupNewHookHome(t)
	t.Setenv("MEM_NO_AUTOMATION", "1")
	in := hookInput{SessionID: "s1", LastAssistantMessage: "决定：这条不应自动入库"}
	if err := captureNewObservation(paths, in, harness.EventStop, "demo"); err != nil {
		t.Fatal(err)
	}
	if pending, err := memory.ReadPending(paths.PendingPath); err != nil || len(pending) != 0 {
		t.Fatalf("automatic capture ignored switch: %+v err=%v", pending, err)
	}
	if err := queueCloseout("显式收尾仍应记录", "demo", "s1", ""); err != nil {
		t.Fatal(err)
	}
	pending, err := memory.ReadPending(paths.PendingPath)
	if err != nil || len(pending) != 1 {
		t.Fatalf("closeout blocked by switch: %+v err=%v", pending, err)
	}
}

// TestStatusLineUnchanged 固定 --line 的逐字节契约：GUI 只解析这一行，
// 追加健康摘要就是破坏兼容。
func TestStatusLineUnchanged(t *testing.T) {
	setupNewHookHome(t)
	s, err := StatusSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	got := RenderOneLine(s)
	if !strings.HasPrefix(got, "v2mem: 沉淀 ") || strings.Contains(got, "健康") {
		t.Fatalf("line = %q", got)
	}
	want := fmt.Sprintf("v2mem: 沉淀 %d · 命中 %d · 淘汰 %d · %s/%s",
		s.Captured, s.EffectiveHits, s.Evicted, s.Index, s.Model)
	if got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
}

// TestStatusJSONIncludesHealth 要求 --json 原有六项不变，新增 health 对象。
func TestStatusJSONIncludesHealth(t *testing.T) {
	setupNewHookHome(t)
	s, err := StatusSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.Health == nil {
		t.Fatal("health must be present")
	}
	if s.Health.CheckedAt.IsZero() {
		t.Fatal("health.checked_at must be set")
	}
	out, err := captureStdout(t, func() error { return cmdStatus([]string{"--json"}) })
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("json = %q err = %v", out, err)
	}
	for _, key := range []string{"captured", "effective_hits", "evicted", "index", "model", "sync", "health"} {
		if _, ok := got[key]; !ok {
			t.Fatalf("json missing %q: %s", key, out)
		}
	}
}

// TestStatusDefaultPrintsHealthSummary：默认输出在六项面板后补两行——摘要与一条建议。
func TestStatusDefaultPrintsHealthSummary(t *testing.T) {
	setupNewHookHome(t)
	// 没有 model.json 也没有深检状态：快检给出 no_model_config 阻断。
	out, err := captureStdout(t, func() error { return cmdStatus(nil) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "沉淀 0 ｜ 命中 0 ｜ 淘汰 0 ｜ 索引 missing ｜ 模型 off ｜ 同步 off") {
		t.Fatalf("panel = %q", out)
	}
	if !strings.Contains(out, "健康 阻断 1 ｜ 提示 1") {
		t.Fatalf("summary = %q", out)
	}
	if !strings.Contains(out, "建议 ") {
		t.Fatalf("suggestion = %q", out)
	}
}

// TestStatusHealthyPrintsOnlyNormal：没有阻断时只留一行「健康 正常」，不追加建议。
func TestStatusHealthyPrintsOnlyNormal(t *testing.T) {
	paths := setupNewHookHome(t)
	if err := health.SaveState(paths.HealthStatePath, health.State{
		Version:  1,
		Report:   health.Report{CheckedAt: time.Now()},
		Primary:  health.ProbeResult{Configured: true, OK: true, Source: "codebuddy"},
		Fallback: health.ProbeResult{Configured: true, OK: true, Source: "deepseek"},
	}); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error { return cmdStatus(nil) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "健康 正常\n") || strings.Contains(out, "建议 ") || strings.Contains(out, "阻断") {
		t.Fatalf("out = %q", out)
	}
}

// TestStatusDeepQuietWritesStateSilently：后台调用形态——只写状态，一个字都不打印。
func TestStatusDeepQuietWritesStateSilently(t *testing.T) {
	paths := setupNewHookHome(t)
	if err := distill.SaveModelConfig(distill.DefaultModelConfigPath(), distill.ModelConfig{
		Mode: "api", Provider: "deepseek", Model: "deepseek-chat", APIKey: "sk-test",
	}); err != nil {
		t.Fatal(err)
	}
	origDeep, origSave := healthDeep, healthSave
	t.Cleanup(func() { healthDeep, healthSave = origDeep, origSave })

	var calls int
	var gotOpt health.DeepOptions
	var savedPath string
	var saved health.State
	healthDeep = func(_ context.Context, opt health.DeepOptions, now time.Time) (health.State, error) {
		calls++
		gotOpt = opt
		return health.State{Version: 1, Report: health.Report{CheckedAt: now}}, nil
	}
	healthSave = func(path string, st health.State) error {
		savedPath, saved = path, st
		return nil
	}

	out, err := captureStdout(t, func() error { return cmdStatus([]string{"--deep", "--quiet"}) })
	if err != nil {
		t.Fatal(err)
	}
	if out != "" {
		t.Fatalf("quiet printed %q", out)
	}
	if calls != 1 {
		t.Fatalf("deep calls = %d", calls)
	}
	if gotOpt.Model.Provider != "deepseek" || gotOpt.Fallback == nil {
		t.Fatalf("deep options = %+v", gotOpt)
	}
	if savedPath != paths.HealthStatePath {
		t.Fatalf("saved to %q, want %q", savedPath, paths.HealthStatePath)
	}
	if saved.Report.CheckedAt.IsZero() {
		t.Fatal("saved state lost checked_at")
	}
}

// TestStatusDeepPrintsFreshHealth：深检结论落盘后，同一条命令打印的摘要必须用它，
// 不需要用户再跑一次 mem status。
// TestStatusDeepCapsTotalProbeTime：单探超时是 30s/15s，但整次深检必须有
// 60s 总预算——两个探测串行挂住时不能拖过一分钟。
func TestStatusDeepCapsTotalProbeTime(t *testing.T) {
	setupNewHookHome(t)
	origDeep, origSave := healthDeep, healthSave
	t.Cleanup(func() { healthDeep, healthSave = origDeep, origSave })

	var sawDeadline bool
	healthDeep = func(ctx context.Context, _ health.DeepOptions, now time.Time) (health.State, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Error("deep context has no deadline")
		} else {
			sawDeadline = true
			if left := time.Until(deadline); left > 60*time.Second || left < 50*time.Second {
				t.Errorf("deep budget = %v, want ~60s", left)
			}
		}
		return health.State{Version: 1, Report: health.Report{CheckedAt: now}}, nil
	}
	healthSave = func(string, health.State) error { return nil }

	if err := runStatusDeep(); err != nil {
		t.Fatal(err)
	}
	if !sawDeadline {
		t.Fatal("deep was never called")
	}
}

func TestStatusDeepPrintsFreshHealth(t *testing.T) {
	paths := setupNewHookHome(t)
	origDeep, origSave := healthDeep, healthSave
	t.Cleanup(func() { healthDeep, healthSave = origDeep, origSave })

	healthDeep = func(_ context.Context, _ health.DeepOptions, now time.Time) (health.State, error) {
		return health.State{
			Version: 1,
			Report:  health.Report{CheckedAt: now},
			Primary: health.ProbeResult{Configured: true, Source: "codebuddy", Error: "Authentication required"},
		}, nil
	}
	healthSave = func(path string, st health.State) error { return health.SaveState(path, st) }

	out, err := captureStdout(t, func() error { return cmdStatus([]string{"--deep"}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "沉淀 0") {
		t.Fatalf("panel missing: %q", out)
	}
	if !strings.Contains(out, "健康 阻断 1 ｜ 提示 0") {
		t.Fatalf("summary = %q", out)
	}
	if !strings.Contains(out, "· 阻断 model_unusable") || !strings.Contains(out, "Authentication required") {
		t.Fatalf("detail = %q", out)
	}
	if st, err := health.LoadState(paths.HealthStatePath); err != nil || !st.Primary.Configured {
		t.Fatalf("state not persisted: %+v err=%v", st, err)
	}
}

// TestRenderHealthShapes 固定三种摘要形状与详情行，避免「健康」文案随实现漂移。
func TestRenderHealthShapes(t *testing.T) {
	blocking := health.Report{
		Blocking:    []health.Finding{{Code: "model_unusable", Detail: "primary 失败", Suggestion: "去登录"}},
		Warnings:    []health.Finding{{Code: "deep_stale"}},
		Suggestions: []string{"去登录"},
	}
	cases := []struct {
		name  string
		offer health.Report
		want  string
	}{
		{"healthy", health.Report{}, "健康 正常"},
		{"warnings-only", health.Report{Warnings: []health.Finding{{Code: "no_fallback", Suggestion: "配 fallback"}}}, "健康 正常 ｜ 提示 1"},
		{"blocking", blocking, "健康 阻断 1 ｜ 提示 1\n建议 去登录"},
	}
	for _, tc := range cases {
		if got := RenderHealth(tc.offer); got != tc.want {
			t.Fatalf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
	if got := RenderHealthDetail(blocking); got != "· 阻断 model_unusable primary 失败\n· 提示 deep_stale" {
		t.Fatalf("detail = %q", got)
	}
	if got := RenderHealthDetail(health.Report{}); got != "" {
		t.Fatalf("empty detail = %q", got)
	}
}
