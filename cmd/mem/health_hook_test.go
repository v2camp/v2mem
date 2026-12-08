package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/harness"
	"github.com/v2camp/v2mem/internal/health"
	"github.com/v2camp/v2mem/internal/memory"
)

// writeModel 写 model.json；路径用 distill.DefaultModelConfigPath()，
// setupNewHookHome 已把 HOME 指到临时目录。
func writeModel(t *testing.T, path string, cfg distill.ModelConfig) {
	t.Helper()
	if err := distill.SaveModelConfig(path, cfg); err != nil {
		t.Fatalf("write model: %v", err)
	}
}

// writeHealthState 写最近一次深检结论，供快检与钩子读取。
//
// Primary{Configured:true, OK:false} 是真实深检一定带上的探测元数据：
// 没有它，快检不知道模型被探过，就会退回本地配置推断，model_* 阻断无从产生。
func writeHealthState(t *testing.T, paths newHookPaths, report health.Report) {
	t.Helper()
	st := health.State{
		Report:  report,
		Primary: health.ProbeResult{Source: "cli", Configured: true, OK: false, Error: "probe failed"},
	}
	if err := health.SaveState(paths.HealthStatePath, st); err != nil {
		t.Fatalf("write health state: %v", err)
	}
}

// stubSpawn 把深检拉起换成永远成功的小进程，并保证用例结束后还原。
func stubSpawn(t *testing.T) {
	t.Helper()
	old := spawnDeep
	spawnDeep = func(string, ...string) *exec.Cmd { return exec.Command("true") }
	t.Cleanup(func() { spawnDeep = old })
}

// seedSessionMarker 模拟 SessionStart 在本会话开头写下的标记。
func seedSessionMarker(t *testing.T, paths newHookPaths, sessionID string, started time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(paths.HealthSessionPath), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{
		"session_id": sessionID, "started_at": started, "surfaced": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.HealthSessionPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSessionStartInjectsHealthWithoutMemoryHits(t *testing.T) {
	paths := setupNewHookHome(t)
	stubSpawn(t)
	writeModel(t, distill.DefaultModelConfigPath(), distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
	writeHealthState(t, paths, health.Report{CheckedAt: time.Now(), Blocking: []health.Finding{
		{Code: "model_unusable", Suggestion: "终端运行 codebuddy 后 /login"},
	}})
	out, err := handleNewHook(hookInput{EventName: "SessionStart"}, harness.EventSessionStart, "demo", defaultHookBudget)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "v2mem 健康") || !strings.Contains(out, "/login") {
		t.Fatalf("missing health line: %q", out)
	}
}

func TestSessionStartKeepsHealthLineWhenBudgetTight(t *testing.T) {
	paths := setupNewHookHome(t)
	stubSpawn(t)
	writeModel(t, distill.DefaultModelConfigPath(), distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
	writeHealthState(t, paths, health.Report{CheckedAt: time.Now(), Blocking: []health.Finding{
		{Code: "model_unusable", Suggestion: "终端运行 codebuddy 后 /login"},
	}})
	var entries []memory.Entry
	for i := 0; i < 5; i++ {
		entries = append(entries, memory.Entry{
			ID:      "mem_01ARZ3NDEKTSV4RRFFQ69G5FA" + string(rune('A'+i)),
			Project: "demo", Date: "2026-12-05", Content: strings.Repeat("长记忆", 10),
		})
	}
	if err := memory.WriteAtomic(paths.MemoryPath, memory.Document{Entries: entries}); err != nil {
		t.Fatal(err)
	}
	out, err := handleNewHook(hookInput{EventName: "SessionStart"}, harness.EventSessionStart, "demo", 260)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "v2mem 健康") {
		t.Fatalf("health line must survive budget: %q", out)
	}
	if len([]rune(out)) > 260 {
		t.Fatalf("over budget: %d runes", len([]rune(out)))
	}
}

func TestPromptSubmitSurfacesAsyncResultOnce(t *testing.T) {
	paths := setupNewHookHome(t)
	writeModel(t, distill.DefaultModelConfigPath(), distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
	seedSessionMarker(t, paths, "s1", time.Now().Add(-time.Minute))
	writeHealthState(t, paths, health.Report{CheckedAt: time.Now(), Blocking: []health.Finding{
		{Code: "model_unusable", Suggestion: "终端运行 codebuddy 后 /login"},
	}})
	first, _ := handleNewHook(hookInput{EventName: "UserPromptSubmit", SessionID: "s1", Prompt: "你好"}, harness.EventPromptSubmit, "demo", defaultHookBudget)
	second, _ := handleNewHook(hookInput{EventName: "UserPromptSubmit", SessionID: "s1", Prompt: "再说一次"}, harness.EventPromptSubmit, "demo", defaultHookBudget)
	if !strings.Contains(first, "v2mem 健康") {
		t.Fatalf("first = %q", first)
	}
	if strings.Contains(second, "v2mem 健康") {
		t.Fatalf("second must not repeat: %q", second)
	}
}

func TestPromptSubmitWithoutSessionIDDoesNotSurface(t *testing.T) {
	paths := setupNewHookHome(t)
	writeModel(t, distill.DefaultModelConfigPath(), distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
	seedSessionMarker(t, paths, "s1", time.Now().Add(-time.Minute))
	writeHealthState(t, paths, health.Report{CheckedAt: time.Now(), Blocking: []health.Finding{
		{Code: "model_unusable"},
	}})
	out, _ := handleNewHook(hookInput{EventName: "UserPromptSubmit", Prompt: "你好"}, harness.EventPromptSubmit, "demo", defaultHookBudget)
	if strings.Contains(out, "v2mem 健康") {
		t.Fatalf("no session id must not surface: %q", out)
	}
}

// 深检落在会话开始后的「同一秒」不算旧：checked_at 落盘只到秒，
// 标记也截到秒，补投必须用 !Before 才不会丢掉这条结论。
func TestPromptSubmitSurfacesSameSecondDeepResult(t *testing.T) {
	paths := setupNewHookHome(t)
	writeModel(t, distill.DefaultModelConfigPath(), distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
	second := time.Now().Truncate(time.Second)
	seedSessionMarker(t, paths, "s1", second)
	writeHealthState(t, paths, health.Report{CheckedAt: second, Blocking: []health.Finding{
		{Code: "model_unusable", Suggestion: "终端运行 codebuddy 后 /login"},
	}})
	first, _ := handleNewHook(hookInput{EventName: "UserPromptSubmit", SessionID: "s1", Prompt: "你好"}, harness.EventPromptSubmit, "demo", defaultHookBudget)
	if !strings.Contains(first, "v2mem 健康") {
		t.Fatalf("same-second result lost: %q", first)
	}
	again, _ := handleNewHook(hookInput{EventName: "UserPromptSubmit", SessionID: "s1", Prompt: "再说一次"}, harness.EventPromptSubmit, "demo", defaultHookBudget)
	if strings.Contains(again, "v2mem 健康") {
		t.Fatalf("same-second result surfaced twice: %q", again)
	}
}

// SessionStart 写下的标记必须截到秒，否则 checked_at（只到秒）永远早于标记，
// 同一秒内写出的深检结果照样补投不出来。
func TestSessionMarkerTruncatedToSecond(t *testing.T) {
	paths := setupNewHookHome(t)
	start := time.Now()
	if err := writeSessionMarker(paths, "s1", start); err != nil {
		t.Fatal(err)
	}
	marker, err := readSessionMarker(paths.HealthSessionPath)
	if err != nil {
		t.Fatal(err)
	}
	if !marker.StartedAt.Equal(start.Truncate(time.Second)) {
		t.Fatalf("started_at = %v, want %v", marker.StartedAt, start.Truncate(time.Second))
	}
}

func TestComposePromptContextTruncatesToBudget(t *testing.T) {
	line := "v2mem 健康 阻断1：模型不可用"
	out := composePromptContext(line, strings.Repeat("命中", 100), runeLen(line)+10)
	if runeLen(out) > runeLen(line)+10 {
		t.Fatalf("over budget: %d", runeLen(out))
	}
	if !strings.HasPrefix(out, line) {
		t.Fatalf("health line must stay first: %q", out)
	}
	if got := composePromptContext(line, "x", runeLen(line)+2); got != line {
		t.Fatalf("zero budget must drop text, got %q", got)
	}
}

func TestPromptSubmitSkipsStateOlderThanSession(t *testing.T) {
	paths := setupNewHookHome(t)
	writeModel(t, distill.DefaultModelConfigPath(), distill.ModelConfig{Mode: "cli", CLI: "sh", ModelTag: "sh@1+tpl1"})
	seedSessionMarker(t, paths, "s1", time.Now())
	writeHealthState(t, paths, health.Report{CheckedAt: time.Now().Add(-time.Hour), Blocking: []health.Finding{
		{Code: "model_unusable", Suggestion: "终端运行 codebuddy 后 /login"},
	}})
	out, _ := handleNewHook(hookInput{EventName: "UserPromptSubmit", SessionID: "s1", Prompt: "你好"}, harness.EventPromptSubmit, "demo", defaultHookBudget)
	if strings.Contains(out, "v2mem 健康") {
		t.Fatalf("stale session must not surface old state: %q", out)
	}
}

// 锁必须是「真的会拉起」的前提下才有验证意义：状态取 now-25h，
// 否则同日、未满 24h，锁断言就是空测。
func TestMaybeSpawnDeepRespectsFreshLock(t *testing.T) {
	paths := setupNewHookHome(t)
	calls := 0
	old := spawnDeep
	spawnDeep = func(string, ...string) *exec.Cmd { calls++; return exec.Command("true") }
	defer func() { spawnDeep = old }()
	if err := os.WriteFile(paths.HealthLockPath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	maybeSpawnDeep(paths, health.Report{CheckedAt: now.Add(-25 * time.Hour)}, now)
	if calls != 0 {
		t.Fatalf("spawned %d times despite lock", calls)
	}
}

func TestMaybeSpawnDeepStaleStateSpawnsOnce(t *testing.T) {
	paths := setupNewHookHome(t)
	calls := 0
	old := spawnDeep
	spawnDeep = func(string, ...string) *exec.Cmd { calls++; return exec.Command("true") }
	defer func() { spawnDeep = old }()
	now := time.Now()
	maybeSpawnDeep(paths, health.Report{CheckedAt: now.Add(-25 * time.Hour)}, now)
	if calls != 1 {
		t.Fatalf("spawned %d times, want 1", calls)
	}
}

// mode=off 是「不对外发一个字」的授权：哪怕状态很旧、该复验，也不能抢锁、
// 不能拉起深检进程。
func TestMaybeSpawnDeepSkipsModeOff(t *testing.T) {
	paths := setupNewHookHome(t)
	writeModel(t, distill.DefaultModelConfigPath(), distill.ModelConfig{Mode: "off"})
	calls := 0
	old := spawnDeep
	spawnDeep = func(string, ...string) *exec.Cmd { calls++; return exec.Command("true") }
	defer func() { spawnDeep = old }()
	now := time.Now()
	// 状态缺失 + 25 小时前：不拦的话两条条件都会拉起。
	maybeSpawnDeep(paths, health.Report{}, now)
	maybeSpawnDeep(paths, health.Report{CheckedAt: now.Add(-25 * time.Hour)}, now)
	if calls != 0 {
		t.Fatalf("spawned %d times with mode=off", calls)
	}
	if _, err := os.Stat(paths.HealthLockPath); !os.IsNotExist(err) {
		t.Fatalf("lock must not be created with mode=off: %v", err)
	}
}

func TestMaybeSpawnDeepSkipsFreshState(t *testing.T) {
	paths := setupNewHookHome(t)
	calls := 0
	old := spawnDeep
	spawnDeep = func(string, ...string) *exec.Cmd { calls++; return exec.Command("true") }
	defer func() { spawnDeep = old }()
	now := time.Now()
	maybeSpawnDeep(paths, health.Report{CheckedAt: now.Add(-time.Minute)}, now)
	if calls != 0 {
		t.Fatalf("spawned %d times on fresh state", calls)
	}
	if _, err := os.Stat(paths.HealthLockPath); !os.IsNotExist(err) {
		t.Fatalf("lock must not be created: %v", err)
	}
}
