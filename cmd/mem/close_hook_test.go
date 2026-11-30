package main

// 周期关闭触发（Task 6）用例：
//   - 只在 Stop / SessionEnd 触发，读路径事件一律不拉起；
//   - MEM_NO_AUTOMATION=1 是唯一总闸；
//   - 24h 冷却内只拉起一次；
//   - spawn 成功后才写冷却（失败不占窗口）。

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/harness"
)

func TestShouldSpawnClose(t *testing.T) {
	const day = 24 * time.Hour
	now := int64(1_700_000_000)
	cases := []struct {
		name string
		last int64
		want bool
	}{
		{"从未跑过", 0, true},
		{"冷却内", now - 3600, false},
		{"刚好过冷却", now - int64(day.Seconds()), true},
		{"远超冷却", now - int64(7*day.Seconds()), true},
	}
	for _, c := range cases {
		if got := shouldSpawnClose(c.last, now, day); got != c.want {
			t.Errorf("%s: shouldSpawnClose(%d) = %v, want %v", c.name, c.last, got, c.want)
		}
	}
}

func TestCloseStateRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "close-state.json")
	if got := readCloseState(p); got != 0 {
		t.Fatalf("缺失文件应返回 0，got %d", got)
	}
	if err := writeCloseState(p, 12345); err != nil {
		t.Fatalf("writeCloseState: %v", err)
	}
	if got := readCloseState(p); got != 12345 {
		t.Fatalf("应读回 12345，got %d", got)
	}
}

func stubCloseProc(t *testing.T) *int {
	t.Helper()
	calls := 0
	old := startCloseProc
	startCloseProc = func(string) error { calls++; return nil }
	t.Cleanup(func() { startCloseProc = old })
	return &calls
}

// 只有写侧事件能触发；读路径（SessionStart / PromptSubmit）与 PostToolUse 都不执行关闭。
func TestMaybeSpawnCloseOnlyOnWriteEvents(t *testing.T) {
	cases := []struct {
		event harness.Event
		want  int
	}{
		{harness.EventStop, 1},
		{harness.EventSessionEnd, 1},
		{harness.EventSessionStart, 0},
		{harness.EventPromptSubmit, 0},
		{harness.EventPostToolUse, 0},
	}
	for _, c := range cases {
		t.Run(string(c.event), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("MEM_NO_AUTOMATION", "")
			calls := stubCloseProc(t)
			maybeSpawnClose(filepath.Join(t.TempDir(), "mem.db"), c.event)
			if *calls != c.want {
				t.Fatalf("event=%s 拉起次数 = %d，want %d", c.event, *calls, c.want)
			}
		})
	}
}

// 唯一总闸：MEM_NO_AUTOMATION=1 时连状态文件都不该写。
func TestMaybeSpawnCloseAutomationGate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEM_NO_AUTOMATION", "1")
	calls := stubCloseProc(t)
	maybeSpawnClose(filepath.Join(t.TempDir(), "mem.db"), harness.EventStop)
	if *calls != 0 {
		t.Fatalf("总闸下不得拉起，calls=%d", *calls)
	}
	if got := readCloseState(closeStatePath()); got != 0 {
		t.Fatalf("总闸下不得写冷却，got %d", got)
	}
}

// 冷却窗口内只拉起一次；窗口过后再拉起。
func TestMaybeSpawnCloseCooldown(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEM_NO_AUTOMATION", "")
	db := filepath.Join(t.TempDir(), "mem.db")
	calls := stubCloseProc(t)

	maybeSpawnClose(db, harness.EventStop)
	maybeSpawnClose(db, harness.EventStop) // 冷却内第二次
	if *calls != 1 {
		t.Fatalf("冷却内应只拉起一次，calls=%d", *calls)
	}

	// 把状态拨到 25h 前：同一状态文件路径由 closeStatePath 决定。
	if err := writeCloseState(closeStatePath(), time.Now().Add(-25*time.Hour).Unix()); err != nil {
		t.Fatalf("回拨状态: %v", err)
	}
	maybeSpawnClose(db, harness.EventSessionEnd)
	if *calls != 2 {
		t.Fatalf("过冷却后应再次拉起，calls=%d", *calls)
	}
}

// spawn 失败不占冷却窗口：下一轮仍会重试。
func TestMaybeSpawnCloseFailureKeepsCooldownFree(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEM_NO_AUTOMATION", "")
	db := filepath.Join(t.TempDir(), "mem.db")
	calls := 0
	old := startCloseProc
	startCloseProc = func(string) error { calls++; return errors.New("spawn 失败") }
	t.Cleanup(func() { startCloseProc = old })

	maybeSpawnClose(db, harness.EventStop)
	maybeSpawnClose(db, harness.EventStop)
	if calls != 2 {
		t.Fatalf("spawn 失败不应占冷却，calls=%d", calls)
	}
	if got := readCloseState(closeStatePath()); got != 0 {
		t.Fatalf("spawn 失败不得写冷却，got %d", got)
	}
	if _, err := os.Stat(closeStatePath()); !os.IsNotExist(err) {
		t.Fatalf("spawn 失败不得创建状态文件（%v）", err)
	}
}
