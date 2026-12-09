package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/harness"
	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/rules"
)

func setupNewHookHome(t *testing.T) newHookPaths {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	paths := defaultNewHookPaths()
	if err := os.MkdirAll(paths.StoreDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := rules.Install(paths.RulesPath); err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestNewHookSessionStartInjectsReflectionAndRecentMemories(t *testing.T) {
	paths := setupNewHookHome(t)
	if err := memory.WriteAtomic(paths.MemoryPath, memory.Document{Entries: []memory.Entry{
		{ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV", Project: "demo", Date: "2026-12-05", Content: "本项目使用 Go"},
		{ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAW", Project: "global", Date: "2026-12-05", Content: "默认关闭 CGO"},
	}}); err != nil {
		t.Fatal(err)
	}
	out, err := handleNewHook(hookInput{EventName: "SessionStart"}, harness.EventSessionStart, "demo", defaultHookBudget)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "closeout") || !strings.Contains(out, "V2MEM_REFLECT") {
		t.Fatalf("missing reflection instruction: %q", out)
	}
	if !strings.Contains(out, "本项目使用 Go") || !strings.Contains(out, "默认关闭 CGO") {
		t.Fatalf("missing recent memories: %q", out)
	}
	// 会话标记是 UserPromptSubmit 一次性补投的基线，缺了它异步结论永远投不出来。
	if _, err := os.Stat(paths.HealthSessionPath); err != nil {
		t.Fatalf("SessionStart 必须写下会话标记: %v", err)
	}
}

func TestCaptureNewObservationDropsProcessWithoutPendingOrEviction(t *testing.T) {
	paths := setupNewHookHome(t)
	in := hookInput{ToolName: "Bash", ToolOutput: []byte(`{"output":"tool output"}`)}
	if err := captureNewObservation(paths, in, harness.EventPostToolUse, "demo"); err != nil {
		t.Fatal(err)
	}
	if pending, err := memory.ReadPending(paths.PendingPath); err != nil || len(pending) != 0 {
		t.Fatalf("process event must not create pending: %+v err=%v", pending, err)
	}
	if _, err := os.Stat(paths.EvictionPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("process event must not create eviction: %v", err)
	}
	metrics, err := memory.ReadMetrics(paths.MetricsDir, 1)
	if err != nil || len(metrics) != 1 {
		t.Fatalf("metrics: %+v err=%v", metrics, err)
	}
	if len(metrics[0].Filtered) == 0 {
		t.Fatalf("filtered reason not counted: %+v", metrics[0])
	}
}

func TestCaptureNewObservationKeepsDurableAndDedups(t *testing.T) {
	paths := setupNewHookHome(t)
	in := hookInput{SessionID: "s1", LastAssistantMessage: "决定：数据库不放进同步目录"}
	if err := captureNewObservation(paths, in, harness.EventStop, "demo"); err != nil {
		t.Fatal(err)
	}
	if err := captureNewObservation(paths, in, harness.EventStop, "demo"); err != nil {
		t.Fatal(err)
	}
	pending, err := memory.ReadPending(paths.PendingPath)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending: %+v err=%v", pending, err)
	}
	if pending[0].Content != "决定：数据库不放进同步目录" {
		t.Fatalf("content = %q", pending[0].Content)
	}
	metrics, err := memory.ReadMetrics(paths.MetricsDir, 1)
	if err != nil || len(metrics) != 1 {
		t.Fatalf("metrics: %+v err=%v", metrics, err)
	}
	if metrics[0].Captured != 1 || metrics[0].Filtered["duplicate"] != 1 {
		t.Fatalf("unexpected metrics: %+v", metrics[0])
	}
}

func TestInjectNewContextSearchesIndex(t *testing.T) {
	paths := setupNewHookHome(t)
	if err := memory.WriteAtomic(paths.MemoryPath, memory.Document{Entries: []memory.Entry{{
		ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV", Project: "demo", Date: "2026-12-05", Content: "数据库不放进同步目录",
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := index.Rebuild(paths.MemoryPath, paths.IndexPath); err != nil {
		t.Fatal(err)
	}
	out, err := injectNewContext(paths, "demo", "同步目录", defaultHookBudget)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "数据库不放进同步目录") {
		t.Fatalf("index injection missing hit: %q", out)
	}
	if out, err := injectNewContext(paths, "demo", "你好", defaultHookBudget); err != nil || out != "" {
		t.Fatalf("pleasantry must be gated: %q err=%v", out, err)
	}
}

func TestDetectCloseout(t *testing.T) {
	if !detectCloseout("已完成。V2MEM_REFLECT") {
		t.Fatal("marker not detected")
	}
	if detectCloseout("普通回复") {
		t.Fatal("false positive")
	}
}

func TestDefaultNewHookPathsStayUnderHome(t *testing.T) {
	setupNewHookHome(t)
	paths := defaultNewHookPaths()
	if paths.Dir != filepath.Join(os.Getenv("HOME"), ".v2mem") {
		t.Fatalf("dir = %q", paths.Dir)
	}
	if !strings.HasSuffix(paths.MemoryPath, filepath.Join("store", "memory.md")) {
		t.Fatalf("memory path = %q", paths.MemoryPath)
	}
}
