package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/harness"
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
