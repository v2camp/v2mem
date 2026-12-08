package pipeline

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStateDefaultsAndHalveFloor(t *testing.T) {
	st, err := LoadState(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil {
		t.Fatal(err)
	}
	if st.WindowChars != 200_000 || st.WindowCandidates != 500 {
		t.Fatalf("defaults = %+v", st)
	}
	st.WindowChars, st.WindowCandidates = 40_000, 3
	st = st.Halve()
	if st.WindowChars != 20_000 || st.WindowCandidates != 1 {
		t.Fatalf("halve = %+v", st)
	}
	st = st.Halve()
	if st.WindowChars != 20_000 || st.WindowCandidates != 1 {
		t.Fatalf("floor = %+v", st)
	}
}

func TestNextStateHalvesOnTimeoutAndResetsOnSuccess(t *testing.T) {
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	st := State{WindowChars: 200_000, WindowCandidates: 500}
	next := NextState(st, Report{Triggered: true, TimedOut: true}, now)
	if next.WindowChars != 100_000 || next.TimeoutStreak != 1 {
		t.Fatalf("next = %+v", next)
	}
	got, _ := time.Parse(time.RFC3339, next.NextAttemptAt)
	if got.Sub(now) != 10*time.Minute {
		t.Fatalf("backoff = %v", got.Sub(now))
	}
	reset := NextState(next, Report{Triggered: true}, now)
	if reset.WindowChars != 200_000 || reset.WindowCandidates != 500 || reset.TimeoutStreak != 0 {
		t.Fatalf("reset = %+v", reset)
	}
	if reset.NextAttemptAt != "" {
		t.Fatalf("reset 应清空退避时间: %+v", reset)
	}
}

func TestNextStateLeavesStateAloneWhenNotTriggered(t *testing.T) {
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	st := State{
		WindowChars:      50_000,
		WindowCandidates: 2,
		TimeoutStreak:    2,
		NextAttemptAt:    now.Add(10 * time.Minute).Format(time.RFC3339),
	}
	if got := NextState(st, Report{}, now); got != st {
		t.Fatalf("未触发时不应改写状态: %+v", got)
	}
}

func TestNextStateModelFailureKeepsWindow(t *testing.T) {
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	st := State{WindowChars: 20_000, WindowCandidates: 1, TimeoutStreak: 2}
	// 模型不可用（认证/服务故障）不是批次太大的证据，窗口必须原样保留。
	if got := NextState(st, Report{Triggered: true, ModelFailed: true, Evicted: 1}, now); got != st {
		t.Fatalf("模型失败不应重置窗口: %+v, 期望 %+v", got, st)
	}
}

func TestLoadStateMalformedJSONReturnsDefaultsAndError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pipeline-state.json")
	if err := os.WriteFile(path, []byte("{bad}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := LoadState(path)
	if err == nil {
		t.Fatal("解析失败应返回错误")
	}
	if st.WindowChars != 200_000 || st.WindowCandidates != 500 || st.TimeoutStreak != 0 {
		t.Fatalf("解析失败应回默认值: %+v", st)
	}
}

func TestSaveStateRoundTripsAt0600(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pipeline-state.json")
	want := State{WindowChars: 100_000, WindowCandidates: 250, TimeoutStreak: 1,
		NextAttemptAt: "2026-12-08T03:10:00Z"}
	if err := SaveState(path, want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != fs.FileMode(0o600) {
		t.Fatalf("状态文件权限 = %v, 期望 0600", info.Mode().Perm())
	}
	got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("往返 = %+v, 期望 %+v", got, want)
	}
	// 覆盖写后不应残留临时文件。
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "pipeline-state.json" {
			t.Fatalf("残留文件: %s", e.Name())
		}
	}
}

func TestLoadStateMissingDirIsDefault(t *testing.T) {
	st, err := LoadState(filepath.Join(t.TempDir(), "nested", "pipeline-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if st != (State{WindowChars: 200_000, WindowCandidates: 500}) {
		t.Fatalf("缺失路径应回默认值: %+v", st)
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatal("缺失文件不应返回错误")
	}
}
