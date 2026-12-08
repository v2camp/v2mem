# v2mem 批量提炼长度上限与健康检查 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 让一次 judge 只读入不超过 200k 字符 / 500 条候选，并给 `mem status` 加本地快检、`--deep` 真实模型探测与钩子每日首检。

**Architecture:** 读取窗口在 `internal/memory` 逐行切；`internal/pipeline` 只处理窗口并把超时与模型错误分开；`internal/health` 负责快检、深检、状态文件；`cmd/mem` 把健康判定挂到 `status` 与 hooks，命令名不变。

**Tech Stack:** Go 1.x、`bufio`、`encoding/json`、`os/exec`、现有 `internal/{memory,pipeline,distill}` 包。

**Spec:** `docs/superpowers/specs/2026-12-08-pipeline-health-design.md`

## Global Constraints

- 窗口上限：**200,000 个 Unicode 字符** + **500 条**；严格逐行读取，单条消息不拆分、不截断。
- 单条超过 200k：独占窗口，原样保留；超时只报 `model_slow`，不淘汰。
- 超时（`context.DeadlineExceeded`）：留队，字符与条数同时减半（下限 20,000 / 1），10 分钟退避。
- 非超时模型错误（认证、CLI 缺失、输出不可解析）：只淘汰当前窗口。
- `mode=off`：不探测、不拉起、不外发。
- 钩子永不阻断、永不非 0 退出；注入总预算 1200 字符，健康行 ≤180 字符。
- 状态文件、日志、注入文本不得出现 API key、Token、Cookie、记忆正文。
- `mem status --line` 输出逐字节不变；`--json` 只增字段不改旧字段。
- 新包 `internal/health` 必须在 `coverage-policy.txt` 登记，下限不低于 85。

## Review Focus

- 单条 >200k 的消息：必须原样进入窗口且不被切分；测试在 Task 1。
- 500 条短候选：字符上限不生效时由条数上限兜住；测试在 Task 1/Task 2。
- 超时 vs 认证失败：前者留队、后者只淘汰窗口；测试在 Task 2。
- `mode=off`：健康深检与流水线都不得外发；测试在 Task 4/Task 6。
- 并发钩子：深检只跑一个，陈旧锁可覆盖；测试在 Task 8。
- 无记忆命中的会话：健康行仍要单独注入；测试在 Task 8。

---

### Task 1: 逐行读取窗口

**Files:**
- Create: `internal/memory/window.go`
- Test: `internal/memory/window_test.go`

**Interfaces:**
- Consumes: `Candidate`、`decodeStrict`、`pendingLimit`。
- Produces: `type PendingWindow struct { Candidates []Candidate; Total, Read, Skipped, Chars int }`；`func ReadPendingWindow(path string, maxChars, maxCandidates int) (PendingWindow, error)`。

- [ ] **Step 1: Write the failing tests**

```go
package memory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func writeWindowFixture(t *testing.T, contents ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pending.jsonl")
	var cands []Candidate
	for i, content := range contents {
		cands = append(cands, Candidate{
			ID: "c" + string(rune('1'+i)), Content: content, Project: "demo",
			Source: "closeout", CreatedAt: "2026-12-08T00:00:00Z",
		})
	}
	data, err := marshalJSONL(cands)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadPendingWindowStopsBeforeExceedingChars(t *testing.T) {
	path := writeWindowFixture(t, "第一条", "第二条", "第三条")
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	budget := utf8.RuneCountInString(lines[0]) + utf8.RuneCountInString(lines[1])

	w, err := ReadPendingWindow(path, budget, 500)
	if err != nil {
		t.Fatal(err)
	}
	if w.Read != 2 || w.Skipped != 1 || w.Total != 3 {
		t.Fatalf("window = %+v", w)
	}
	if w.Candidates[0].Content != "第一条" || w.Candidates[1].Content != "第二条" {
		t.Fatalf("FIFO order lost: %+v", w.Candidates)
	}
}

func TestReadPendingWindowSingleOversizeCandidateIsIntact(t *testing.T) {
	long := strings.Repeat("长", 100_000)
	path := writeWindowFixture(t, long)
	w, err := ReadPendingWindow(path, 10, 500)
	if err != nil {
		t.Fatal(err)
	}
	if w.Read != 1 || w.Chars <= 10 {
		t.Fatalf("window = %+v", w)
	}
	if w.Candidates[0].Content != long {
		t.Fatal("long candidate was truncated or split")
	}
}

func TestReadPendingWindowStopsAtCandidateLimit(t *testing.T) {
	path := writeWindowFixture(t, "a", "b", "c")
	w, err := ReadPendingWindow(path, 1_000_000, 2)
	if err != nil {
		t.Fatal(err)
	}
	if w.Read != 2 || w.Skipped != 1 {
		t.Fatalf("window = %+v", w)
	}
}

func TestReadPendingWindowMissingFileIsEmpty(t *testing.T) {
	w, err := ReadPendingWindow(filepath.Join(t.TempDir(), "none.jsonl"), 10, 10)
	if err != nil || w.Total != 0 || w.Read != 0 {
		t.Fatalf("window = %+v err=%v", w, err)
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/memory -run TestReadPendingWindow -v`
Expected: FAIL，`undefined: ReadPendingWindow`

- [ ] **Step 3: Implement `ReadPendingWindow`**

`internal/memory/window.go`。算法固定如下，逐行读，不预读整文件：

```go
const (
	MaxPendingChars      = 200_000
	MaxPendingCandidates = 500
)

type PendingWindow struct {
	Candidates []Candidate
	Total      int
	Read       int
	Skipped    int
	Chars      int
}

func ReadPendingWindow(path string, maxChars, maxCandidates int) (PendingWindow, error) {
	var w PendingWindow
	if maxChars <= 0 {
		maxChars = MaxPendingChars
	}
	if maxCandidates <= 0 {
		maxCandidates = MaxPendingCandidates
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return w, nil
	}
	if err != nil {
		return w, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64*1024)
	stopped := false
	for {
		line, readErr := r.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return w, readErr
		}
		if line == "" && errors.Is(readErr, io.EOF) {
			break
		}
		if !strings.HasSuffix(line, "\n") {
			return w, errors.New("JSONL must end with LF")
		}
		body := strings.TrimSuffix(line, "\n")
		if body == "" {
			return w, fmt.Errorf("JSONL line %d is blank", w.Total+1)
		}
		w.Total++
		if stopped {
			continue
		}
		n := utf8.RuneCountInString(line)
		if len(w.Candidates) >= maxCandidates || (len(w.Candidates) > 0 && w.Chars+n > maxChars) {
			stopped = true
			continue
		}
		var c Candidate
		if err := decodeStrict([]byte(body), &c); err != nil {
			return w, err
		}
		w.Candidates = append(w.Candidates, c)
		w.Chars += n
	}
	w.Read, w.Skipped = len(w.Candidates), w.Total-len(w.Candidates)
	return w, nil
}
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/memory -run TestReadPendingWindow -v`
Expected: PASS（4 个用例）

- [ ] **Step 5: Commit**

```bash
git add internal/memory/window.go internal/memory/window_test.go
git commit -m "feat(memory): add line-by-line pending window reader"
```

---

### Task 2: 流水线只处理窗口，超时不淘汰

**Files:**
- Modify: `internal/pipeline/pipeline.go:18-53,82-202`
- Test: `internal/pipeline/pipeline_test.go`

**Interfaces:**
- Consumes: `memory.ReadPendingWindow`、`memory.PendingWindow`。
- Produces: `Config.WindowChars` / `Config.WindowCandidates`；`Report.Skipped` / `Report.TimedOut`。

- [ ] **Step 1: Write the failing tests**

```go
func TestRunProcessesOnlyWindowAndLeavesRest(t *testing.T) {
	dir := t.TempDir()
	path := seedPending(t, dir, "甲", "乙", "丙", "丁")
	stub := &stubCompleter{reply: `[{"id":"cand-a","facts":["一"]},{"id":"cand-b","facts":["二"]}]`}
	report, err := Run(context.Background(), Config{WindowCandidates: 2}, Input{
		PendingPath: path, MemoryPath: filepath.Join(dir, "memory.md"),
		EvictionPath: filepath.Join(dir, "eviction.jsonl"), Completer: stub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Processed != 2 || report.Skipped != 2 {
		t.Fatalf("report = %+v", report)
	}
	left, _ := memory.ReadPending(path)
	if len(left) != 2 {
		t.Fatalf("remaining = %d, want 2", len(left))
	}
}

func TestRunTimeoutLeavesWindowPending(t *testing.T) {
	dir := t.TempDir()
	path := seedPending(t, dir, "甲", "乙")
	stub := &stubCompleter{err: context.DeadlineExceeded}
	report, err := Run(context.Background(), Config{WindowCandidates: 2}, Input{
		PendingPath: path, MemoryPath: filepath.Join(dir, "memory.md"),
		EvictionPath: filepath.Join(dir, "eviction.jsonl"), Completer: stub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !report.TimedOut || report.Evicted != 0 || report.ModelFailed {
		t.Fatalf("report = %+v", report)
	}
	left, _ := memory.ReadPending(path)
	if len(left) != 2 {
		t.Fatalf("timeout must keep pending, got %d", len(left))
	}
}

func TestRunAuthErrorEvictsOnlyWindow(t *testing.T) {
	dir := t.TempDir()
	path := seedPending(t, dir, "甲", "乙", "丙")
	stub := &stubCompleter{err: errors.New("Authentication required")}
	report, err := Run(context.Background(), Config{WindowCandidates: 2}, Input{
		PendingPath: path, MemoryPath: filepath.Join(dir, "memory.md"),
		EvictionPath: filepath.Join(dir, "eviction.jsonl"), Completer: stub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Evicted != 2 || !report.ModelFailed || report.TimedOut {
		t.Fatalf("report = %+v", report)
	}
	left, _ := memory.ReadPending(path)
	if len(left) != 1 {
		t.Fatalf("remaining = %d, want 1", len(left))
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/pipeline -run 'TestRun(ProcessesOnlyWindow|Timeout|AuthError)' -v`
Expected: FAIL，`Config` 没有 `WindowCandidates`，`Report` 没有 `Skipped` / `TimedOut`

- [ ] **Step 3: Implement window + timeout in `Run`**

- `Config` 增加 `WindowChars int`、`WindowCandidates int`；零值取 `memory.MaxPendingChars` / `memory.MaxPendingCandidates`。
- `Report` 增加 `Skipped int`、`TimedOut bool`。
- `Run` 用 `memory.ReadPendingWindow(input.PendingPath, cfg.windowChars(), cfg.windowCandidates())`；`ShouldTrigger(window.Total, oldestCandidate(window.Candidates), time.Now(), cfg)`。
- `report.Processed = len(window.Candidates)`，`report.Skipped = window.Skipped`。
- `Complete` 返回错误时：

```go
if errors.Is(err, context.DeadlineExceeded) {
	report.TimedOut = true
	return report, nil
}
return finishWithEvictions(report, input, window.Candidates, memory.EvictionModelDown)
```

- 后续所有 `pending` 循环、`candidateIDs`、`finishWithEvictions` 都改用 `window.Candidates`。
- 不改 `buildPrompt`，不做二次裁剪。

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/pipeline -v`
Expected: PASS，原有用例不回归

- [ ] **Step 5: Commit**

```bash
git add internal/pipeline/pipeline.go internal/pipeline/pipeline_test.go
git commit -m "feat(pipeline): process char/candidate window and keep pending on timeout"
```

---

### Task 3: 窗口状态与 10 分钟退避

**Files:**
- Create: `internal/pipeline/state.go`
- Test: `internal/pipeline/state_test.go`
- Modify: `cmd/mem/pipeline_trigger.go:20-70`
- Test: `cmd/mem/pipeline_trigger_test.go`（文件不存在则新建）

**Interfaces:**
- Produces: `pipeline.State{WindowChars, WindowCandidates, TimeoutStreak int; NextAttemptAt string}`；`LoadState(path) (State, error)`；`SaveState(path, State) error`；`(State).Halve() State`；`(State).Reset() State`；`NextState(st, report, now) State`。
- Consumes: `pipeline.Report.TimedOut`。

- [ ] **Step 1: Write the failing tests**

```go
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
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/pipeline -run 'TestState|TestNextState' -v`
Expected: FAIL，`undefined: LoadState`

- [ ] **Step 3: Implement state and trigger wiring**

`internal/pipeline/state.go`：默认值 200000/500；`LoadState` 缺失或解析失败返回默认值（解析错误一并返回）；`SaveState` 用临时文件 + rename、0600；`Halve` 下限 20000/1；`Reset` 回默认；`NextState` 见测试。

`cmd/mem/pipeline_trigger.go`：

```go
statePath := filepath.Join(paths.Dir, "pipeline-state.json")
now := time.Now()
st, _ := pipeline.LoadState(statePath)
if at, err := time.Parse(time.RFC3339, st.NextAttemptAt); err == nil && now.Before(at) {
	return
}
report, err := runPipeline(ctx, paths, fallback, now, pipeline.Config{
	WindowChars: st.WindowChars, WindowCandidates: st.WindowCandidates,
})
if err != nil {
	fmt.Fprintln(os.Stderr, "v2mem pipeline:", err)
	return
}
st = pipeline.NextState(st, report, now)
_ = pipeline.SaveState(statePath, st)
recordPipelineMetric(report)
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/pipeline ./cmd/mem -run 'State|Pipeline' -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/pipeline/state.go internal/pipeline/state_test.go cmd/mem/pipeline_trigger.go cmd/mem/pipeline_trigger_test.go
git commit -m "feat(pipeline): persist window size and back off after timeout"
```

---

### Task 4: 统一 primary 解析并尊重 mode=off

**Files:**
- Modify: `internal/pipeline/model.go:49-70`
- Test: `internal/pipeline/model_test.go`

**Interfaces:**
- Produces: `func ResolvePrimaryCLI(cfg distill.ModelConfig) (string, bool)`。
- 行为：`cfg.CLI` 非空且 `exec.LookPath` 成功 → 用它；否则 `distill.ProbeAll()[0]`；`mode=off` → 零 `Fallback`。

- [ ] **Step 1: Write the failing tests**

```go
func TestResolvePrimaryCLIPrefersConfiguredCLI(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"codebuddy", "claude"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	got, ok := ResolvePrimaryCLI(distill.ModelConfig{Mode: "cli", CLI: "claude"})
	if !ok || got != "claude" {
		t.Fatalf("got %q ok=%v", got, ok)
	}
}

func TestNewFallbackFromConfigOffHasNoCompleters(t *testing.T) {
	f := NewFallbackFromConfig(distill.ModelConfig{Mode: "off"})
	if _, err := f.Complete(context.Background(), "x"); err == nil {
		t.Fatal("mode=off must not call any model")
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/pipeline -run 'TestResolvePrimary|TestNewFallbackFromConfigOff' -v`
Expected: FAIL，`undefined: ResolvePrimaryCLI`

- [ ] **Step 3: Implement**

```go
func ResolvePrimaryCLI(cfg distill.ModelConfig) (string, bool) {
	if cfg.Mode == "off" {
		return "", false
	}
	if name := strings.TrimSpace(cfg.CLI); name != "" {
		if _, err := exec.LookPath(name); err == nil {
			return name, true
		}
	}
	names := distill.ProbeAll()
	if len(names) == 0 {
		return "", false
	}
	return names[0], true
}
```

`NewFallbackFromConfig` 开头 `if cfg.Mode == "off" { return Fallback{} }`；primary 分支改用 `ResolvePrimaryCLI`。

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/pipeline -run 'ResolvePrimary|Fallback' -v`
Expected: PASS，原有 fallback 用例不回归

- [ ] **Step 5: Commit**

```bash
git add internal/pipeline/model.go internal/pipeline/model_test.go
git commit -m "fix(pipeline): honor configured CLI and mode=off"
```

---

### Task 5: `internal/health` 快检与一行文案

**Files:**
- Create: `internal/health/health.go`
- Create: `internal/health/state.go`
- Test: `internal/health/health_test.go`
- Test: `internal/health/state_test.go`

**Interfaces:**
- Consumes: `memory.Parse`、`memory.ReadPending`、`memory.ReadMetrics`、`distill.LoadModelConfig`、`pipeline.LoadState`。
- Produces:
  - `type Paths struct { Dir, ModelPath, MemoryPath, PendingPath, MetricsDir, StatePath, PipelineStatePath string }`
  - `type Finding struct { Code, Detail, Suggestion string }`
  - `type Report struct { CheckedAt time.Time; Stale bool; Blocking, Warnings []Finding; Suggestions []string }`
  - `func Fast(p Paths, now time.Time) Report`
  - `func Line(r Report) string`
  - `type State struct { Version int; Report Report; Primary ProbeResult; Fallback ProbeResult }`
  - `type ProbeResult struct { Source, ModelTag string; Configured, OK bool; Error string; MS int64 }`
  - `func LoadState(path string) (State, error)`；`func SaveState(path string, s State) error`

- [ ] **Step 1: Write the failing tests**

先写一个固定 helper，再写表驱动用例：

```go
func newHealthPaths(t *testing.T) Paths {
	t.Helper()
	dir := t.TempDir()
	return Paths{
		Dir: dir, ModelPath: filepath.Join(dir, "model.json"),
		MemoryPath: filepath.Join(dir, "store", "memory.md"),
		PendingPath: filepath.Join(dir, "pending.jsonl"),
		MetricsDir: filepath.Join(dir, "metrics"),
		StatePath: filepath.Join(dir, "health-state.json"),
		PipelineStatePath: filepath.Join(dir, "pipeline-state.json"),
	}
}

func TestFastBlockingRules(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, p Paths)
		code  string
		block bool
	}{
		{"mode off", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "off"})
		}, "model_off", true},
		{"no model config", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "definitely-missing-cli"})
		}, "no_model_config", true},
		{"memory empty", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh"})
			writeMetrics(t, p.MetricsDir, memory.Metric{Searches: 3, Evicted: 1})
		}, "memory_empty", true},
		{"index missing", func(t *testing.T, p Paths) {
			writeModel(t, p.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh"})
			writeMemory(t, p.MemoryPath, "项目规则")
			writeMetrics(t, p.MetricsDir, memory.Metric{Searches: 3})
		}, "index_missing", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newHealthPaths(t)
			tc.setup(t, p)
			r := Fast(p, time.Now())
			if hasFinding(r.Blocking, tc.code) != tc.block {
				t.Fatalf("blocking = %+v warnings = %+v", r.Blocking, r.Warnings)
			}
		})
	}
}
```

补齐其余用例，期望如下：

| 场景 | 期望 |
|:--|:--|
| CLI 不在 PATH、fallback 已配 | `cli_missing` warning |
| state 新鲜、primary+fallback 都失败 | `model_unusable` blocking |
| `memory.md` 内容坏 | `data_unreadable` blocking |
| pending 500 条 | `pending_overflow` blocking |
| pending 最老 8 天 | `pending_overdue` blocking |
| 有检索、命中 0、索引 ready、memory 非空 | `zero_hits` warning |
| state 超过 7 天 | `deep_stale` warning，且 `model_unusable` 不出现 |

测试文件内提供 `writeModel` / `writeMetrics` / `writeMemory` 三个 helper：分别写 `distill.SaveModelConfig`、`memory.AppendMetric`、`memory.WriteAtomic`。

```go
func TestLinePrioritizesAndFits(t *testing.T) {
	r := Report{Blocking: []Finding{
		{Code: "memory_empty", Suggestion: "修模型后重跑迁移"},
		{Code: "model_unusable", Suggestion: "终端运行 codebuddy 后 /login"},
	}}
	line := Line(r)
	if !strings.Contains(line, "模型不可用") || strings.Contains(line, "记忆为空") {
		t.Fatalf("priority = %q", line)
	}
	if len([]rune(line)) > 180 {
		t.Fatalf("line too long: %d", len([]rune(line)))
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/health -v`
Expected: FAIL，包不存在

- [ ] **Step 3: Implement fast checks and state**

- `Paths` 由调用方填；`Fast` 只读，不写文件。
- 先读 `pipeline.LoadState(p.PipelineStatePath)` 得 `model_slow`；再读 `LoadState(p.StatePath)`；`checked_at` 超过 7 天或解析失败 → `Stale=true`，把 `model_unusable` 降级为 `deep_stale`。
- `memory.Parse` 区分 `fs.ErrNotExist`（空文档）与解析错误（`data_unreadable`）。
- `ReadMetrics(p.MetricsDir, 7)` 汇总 `Searches` / `EffectiveHits` / `Evicted`。
- `Line` 按 spec 优先级取第一条，标题映射固定为：`model_unusable→模型不可用`、`model_off→模型已关闭`、`no_model_config→未配置模型`、`data_unreadable→记忆文件不可读`、`memory_empty→记忆为空`、`index_missing→索引缺失`、`pending_overflow→候选队列已满`、`pending_overdue→候选严重逾期`。格式：`v2mem 健康 阻断N：<标题>。建议：<suggestion>`；没有阻断返回 `""`。

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/health -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/health/health.go internal/health/state.go internal/health/health_test.go internal/health/state_test.go
git commit -m "feat(health): add fast checks and one-line summary"
```

---

### Task 6: `--deep` 真实探测

**Files:**
- Create: `internal/health/deep.go`
- Test: `internal/health/deep_test.go`

**Interfaces:**
- Produces:
  - `type Probe func(context.Context, string) (string, error)`
  - `type DeepOptions struct { Model distill.ModelConfig; PrimaryName string; Primary Probe; Fallback Probe; PrimaryTimeout, FallbackTimeout time.Duration }`
  - `func Deep(ctx context.Context, opt DeepOptions, now time.Time) (State, error)`

- [ ] **Step 1: Write the failing tests**

```go
func TestDeepPrimaryOKFallbackOK(t *testing.T) {
	ok := func(context.Context, string) (string, error) {
		return `[{"id":"setup","facts":["短句偏好"]}]`, nil
	}
	st, err := Deep(context.Background(), DeepOptions{
		Model: distill.ModelConfig{Mode: "cli", CLI: "codebuddy"},
		PrimaryName: "codebuddy", Primary: ok, Fallback: ok,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Report.Blocking) != 0 || !st.Primary.OK || !st.Fallback.OK {
		t.Fatalf("state = %+v", st)
	}
}

func TestDeepBothFailIsBlocking(t *testing.T) {
	bad := func(context.Context, string) (string, error) { return "", errors.New("Authentication required") }
	st, _ := Deep(context.Background(), DeepOptions{
		Model: distill.ModelConfig{Mode: "cli", CLI: "codebuddy"},
		PrimaryName: "codebuddy", Primary: bad, Fallback: bad,
	}, time.Now())
	if !hasCode(st.Report.Blocking, "model_unusable") {
		t.Fatalf("blocking = %+v", st.Report.Blocking)
	}
}

func TestDeepModeOffDoesNotProbe(t *testing.T) {
	called := false
	probe := func(context.Context, string) (string, error) { called = true; return "", nil }
	st, _ := Deep(context.Background(), DeepOptions{Model: distill.ModelConfig{Mode: "off"}, Primary: probe}, time.Now())
	if called || !hasCode(st.Report.Blocking, "model_off") {
		t.Fatalf("called=%v blocking=%+v", called, st.Report.Blocking)
	}
}

func TestDeepInvalidOutputIsFailure(t *testing.T) {
	bad := func(context.Context, string) (string, error) { return "not json", nil }
	st, _ := Deep(context.Background(), DeepOptions{
		Model: distill.ModelConfig{Mode: "cli", CLI: "codebuddy"},
		PrimaryName: "codebuddy", Primary: bad,
	}, time.Now())
	if st.Primary.OK || !hasCode(st.Report.Blocking, "model_unusable") {
		t.Fatalf("state = %+v", st)
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/health -run TestDeep -v`
Expected: FAIL，`undefined: Deep`

- [ ] **Step 3: Implement `Deep`**

- `Mode=="off"`：直接返回 `State{Version:1, Report: Report{CheckedAt: now, Blocking: []Finding{{Code:"model_off", Suggestion:"确认是否有意关闭；要恢复跑 mem setup --mode cli"}}}}`，不调用 probe。
- primary：`context.WithTimeout(ctx, 30s)`；调用 `opt.Primary(ctx, pipeline.ProbePrompt())`；`pipeline.ParseFacts` 校验。
- fallback：`opt.Fallback == nil` → `Configured=false`；否则 15s 超时、同样校验。
- 生成 findings：`model_unusable`、`primary_failed_fallback_ok`、`no_fallback`、`deep_stale` 不在此处；`Deep` 只产出模型相关项。
- `State.Version=1`、`CheckedAt=now`、`Stale=false`；错误字符串截断 200 字符。

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/health -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/health/deep.go internal/health/deep_test.go
git commit -m "feat(health): add deep primary/fallback probe"
```

---

### Task 7: `mem status` 接入快检与 `--deep`

**Files:**
- Modify: `cmd/mem/panel.go:15-90`
- Modify: `cmd/mem/hook_capture.go:20-45`（`newHookPaths` 增加健康路径）
- Test: `cmd/mem/panel_test.go`

**Interfaces:**
- Consumes: `health.Fast`、`health.Deep`、`health.LoadState`、`health.SaveState`。
- Produces: `Status.Health *health.Report`；`cmdStatus` 支持 `--deep`、`--quiet`；`RenderHealth(r) string`。

- [ ] **Step 1: Write the failing tests**

```go
func TestStatusLineUnchanged(t *testing.T) {
	paths := setupNewHookHome(t)
	s, err := StatusSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	got := RenderOneLine(s)
	if !strings.HasPrefix(got, "v2mem: 沉淀 ") || strings.Contains(got, "健康") {
		t.Fatalf("line = %q", got)
	}
}

func TestStatusJSONIncludesHealth(t *testing.T) {
	setupNewHookHome(t)
	s, err := StatusSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.Health == nil {
		t.Fatal("health must be present")
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/mem -run 'TestStatusLine|TestStatusJSON' -v`
Expected: FAIL，`Status` 没有 `Health`

- [ ] **Step 3: Implement**

- `newHookPaths` 增加 `HealthStatePath`、`PipelineStatePath`、`HealthLockPath`、`HealthSessionPath`，在 `defaultNewHookPaths` 分别填 `health-state.json`、`pipeline-state.json`、`health.lock`、`health/session.json`（都在 `~/.v2mem/` 下）。
- `healthPaths(paths)` 组装 `health.Paths`。
- `Status` 增加 `Health *health.Report` 字段，JSON tag 为 `health,omitempty`；`StatusSnapshot` 末尾 `r := health.Fast(healthPaths(paths), time.Now()); s.Health = &r`。
- `cmdStatus` 增加 `deep := fs.Bool("deep", false, "真实探测 primary/fallback")`、`quiet := fs.Bool("quiet", false, "只写状态不打印")`。
- `--deep` 时构造 primary/fallback probe：

```go
var primary, fallback health.Probe
name, ok := pipeline.ResolvePrimaryCLI(cfg)
if ok {
	complete, _, err := distill.PromptCompleter(distill.Options{
		CLI: name, ModelTag: distill.VersionTag(name), Timeout: 30 * time.Second,
	})
	if err == nil {
		primary = func(ctx context.Context, p string) (string, error) { return complete(ctx, p) }
	}
}
if cfg.Provider != "" && cfg.Model != "" && cfg.APIKey != "" {
	api := distill.ResolveOptions(distill.ModelConfig{
		Mode: "api", Provider: cfg.Provider, Model: cfg.Model, APIKey: cfg.APIKey, BaseURL: cfg.BaseURL,
	}, "", "")
	complete, _, err := distill.PromptCompleter(api)
	if err == nil {
		fallback = func(ctx context.Context, p string) (string, error) { return complete(ctx, p) }
	}
}
```

调 `health.Deep`，`health.SaveState`；`--quiet` 不打印。
- 非 quiet 时在 `RenderPanel` 后追加 `RenderHealth(*s.Health)`；`--line` 分支保持原样。
- 测试可用包内变量 `healthDeepFn` 注入 stub，避免真调模型。

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./cmd/mem -run 'Status' -v`
Expected: PASS，`--line` 原断言不变

- [ ] **Step 5: Commit**

```bash
git add cmd/mem/panel.go cmd/mem/hook_capture.go cmd/mem/panel_test.go
git commit -m "feat(status): add fast health summary and --deep"
```

---

### Task 8: 钩子首检、异步深检与一次补投

**Files:**
- Create: `cmd/mem/health_hook.go`
- Test: `cmd/mem/health_hook_test.go`
- Modify: `cmd/mem/hook_capture.go:55-75`
- Test: `cmd/mem/hook_capture_test.go`

**Interfaces:**
- Produces:
  - `func healthLine(paths newHookPaths, now time.Time) string`
  - `func maybeSpawnDeep(paths newHookPaths, report health.Report, now time.Time)`
  - `func surfaceAsyncHealth(paths newHookPaths, sessionID string, now time.Time) string`
- 包内变量便于测试：`var spawnDeep = func(name string, args ...string) *exec.Cmd { return exec.Command(name, args...) }`；`var nowFunc = time.Now`。

- [ ] **Step 1: Write the failing tests**

```go
func TestSessionStartInjectsHealthWithoutMemoryHits(t *testing.T) {
	paths := setupNewHookHome(t)
	writeModel(t, paths.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh"})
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

func TestPromptSubmitSurfacesAsyncResultOnce(t *testing.T) {
	paths := setupNewHookHome(t)
	writeModel(t, paths.ModelPath, distill.ModelConfig{Mode: "cli", CLI: "sh"})
	writeSessionMarker(t, paths, "s1", time.Now().Add(-time.Minute))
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

func TestMaybeSpawnDeepRespectsFreshLock(t *testing.T) {
	paths := setupNewHookHome(t)
	calls := 0
	old := spawnDeep
	spawnDeep = func(string, ...string) *exec.Cmd { calls++; return exec.Command("true") }
	defer func() { spawnDeep = old }()
	if err := os.WriteFile(paths.HealthLockPath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	maybeSpawnDeep(paths, health.Report{CheckedAt: time.Now()}, time.Now())
	if calls != 0 {
		t.Fatalf("spawned %d times despite lock", calls)
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/mem -run 'Health|SessionStartInjectsHealth' -v`
Expected: FAIL，`healthLine` undefined

- [ ] **Step 3: Implement**

- 测试文件内提供 `writeModel`、`writeHealthState`、`writeSessionMarker` 三个 helper；`spawnDeep` 是包内变量，测试可替换。
- `healthLine`：`health.Fast(healthPaths(paths), now)` → `health.Line`。
- SessionStart：`reflectionInstruction + "\n\n" + line + "\n\n" + memories`；预算裁剪先砍 memories，再砍 line；没有 memories 也保留 line。
- `maybeSpawnDeep`：条件见 spec §4.4 step 4；`O_EXCL` 锁；`spawnDeep(os.Executable(), "status", "--deep", "--quiet")`；`Start()` + `Process.Release()`。
- Session marker：`{session_id, started_at, surfaced}` 写 `paths.HealthSessionPath`。
- UserPromptSubmit：state.checked_at 晚于 marker.started_at 且有阻断且 `surfaced=false` → 返回 line 并写回 `surfaced=true`。
- 所有错误只写 stderr，返回 `""`，不改变 hook 的 0 退出。

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./cmd/mem -run 'Health|Hook' -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add cmd/mem/health_hook.go cmd/mem/health_hook_test.go cmd/mem/hook_capture.go cmd/mem/hook_capture_test.go
git commit -m "feat(hook): inject health line and async daily deep check"
```

---

### Task 9: 文档、覆盖率与门禁

**Files:**
- Modify: `README.md:67,129`
- Modify: `AGENTS.md:31`
- Modify: `docs/DESIGN.md`（新增 health 小节）
- Modify: `docs/install.md:133,207`
- Modify: `coverage-policy.txt`

**Interfaces:**
- 无新代码；只同步文档与阈值。

- [ ] **Step 1: Update docs**

- README 命令表：`mem status [--json|--line|--deep]` 说明改为「六项计数 + 健康摘要；`--deep` 真实探测 primary/fallback」。
- AGENTS「看一眼就够」改为「`mem status` 给出六项 + 阻断/提示；有阻断按建议处理」。
- DESIGN 增加一节：快检/深检边界、状态文件、每日语义。
- install.md 两处 `mem status` 说明同步。

- [ ] **Step 2: Register coverage**

在 `coverage-policy.txt` 增加：

```text
github.com/v2camp/v2mem/internal/health	85	92
```

- [ ] **Step 3: Run full gates**

Run: `make test`
Expected: PASS

Run: `make cover-gate`
Expected: PASS；`internal/health` ≥85，TOTAL 不低于 86

- [ ] **Step 4: Commit**

```bash
git add README.md AGENTS.md docs/DESIGN.md docs/install.md coverage-policy.txt
git commit -m "docs: document status health checks and register coverage"
```

---

## 验收对照

| Spec 条目 | 覆盖任务 |
|:--|:--|
| 200k / 500 窗口、逐行、不截断 | Task 1 |
| 超时留队、减半、退避 | Task 2 / 3 |
| 非超时只淘汰窗口 | Task 2 |
| primary 解析一致、mode=off | Task 4 |
| 快检规则、一行文案 | Task 5 |
| 深检 30s/15s、状态文件 | Task 6 |
| status CLI 兼容 | Task 7 |
| 钩子首检、异步、补投 | Task 8 |
| 文档与覆盖率 | Task 9 |
