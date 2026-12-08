package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/pipeline"
)

func pipelineTestConfig() pipeline.Config { return pipeline.Config{} }

type fixedCompleter string

func (f fixedCompleter) Complete(context.Context, string) (string, error) {
	return string(f), nil
}

func seedPending(t *testing.T, paths newHookPaths, n int) []memory.Candidate {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	var out []memory.Candidate
	for i := 0; i < n; i++ {
		c := memory.Candidate{
			ID:      "cand_" + strings.Repeat("0", 12) + string(rune('a'+i)),
			Content: "候选内容", Project: "demo", Source: "stop", CreatedAt: now,
		}
		if err := memory.AppendPending(paths.PendingPath, c); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func TestRunPipelineSkipsBelowBatchThreshold(t *testing.T) {
	paths := setupNewHookHome(t)
	seedPending(t, paths, 1)
	report, err := runPipeline(context.Background(), paths, fixedCompleter(`[]`), time.Now(), pipelineTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	if report.Triggered {
		t.Fatal("1 条候选不应触发批量提炼")
	}
	pending, err := memory.ReadPending(paths.PendingPath)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending 应保留: %+v err=%v", pending, err)
	}
}

func TestRunPipelineWritesFactsAndRebuildsIndex(t *testing.T) {
	paths := setupNewHookHome(t)
	cands := seedPending(t, paths, 3)
	var promptSeen string
	completer := recordingCompleter(func(prompt string) (string, error) {
		promptSeen = prompt
		var b strings.Builder
		b.WriteString("[")
		for i, c := range cands {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(`{"id":"` + c.ID + `","facts":["批量提炼事实"]}`)
		}
		b.WriteString("]")
		return b.String(), nil
	})

	report, err := runPipeline(context.Background(), paths, completer, time.Now(), pipelineTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	if !report.Triggered || report.Adopted == 0 {
		t.Fatalf("应触发并写入事实: %+v", report)
	}
	if !strings.Contains(promptSeen, "30 Unicode characters") {
		t.Errorf("提示词应包含 30 字约束，got %q", promptSeen)
	}
	doc, err := memory.Parse(paths.MemoryPath)
	if err != nil || len(doc.Entries) == 0 {
		t.Fatalf("memory.md 未写入: %+v err=%v", doc, err)
	}
	pending, err := memory.ReadPending(paths.PendingPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("成功后应消费 pending: %+v", pending)
	}
	if _, err := os.Stat(filepath.Join(paths.Dir, "index", "mem.db")); err != nil {
		t.Fatalf("应重建索引: %v", err)
	}
	if _, err := os.Stat(paths.EvictionPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("成功路径不应写淘汰区: %v", err)
	}
}

func TestRunPipelineModelFailureEvicts(t *testing.T) {
	paths := setupNewHookHome(t)
	seedPending(t, paths, 3)
	completer := recordingCompleter(func(string) (string, error) { return "", errors.New("model down") })
	report, err := runPipeline(context.Background(), paths, completer, time.Now(), pipelineTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	if report.Evicted != 3 {
		t.Fatalf("模型失败应全部进淘汰区，got %+v", report)
	}
	records, err := memory.ListEviction(paths.EvictionPath, memory.EvictionFilter{Reason: memory.EvictionModelDown})
	if err != nil || len(records) != 3 {
		t.Fatalf("淘汰记录: %+v err=%v", records, err)
	}
}

type recordingCompleter func(string) (string, error)

func (r recordingCompleter) Complete(_ context.Context, prompt string) (string, error) {
	return r(prompt)
}

// readPipelineState 读取 Hook 写下的状态文件，供退避相关断言使用。
func readPipelineState(t *testing.T, paths newHookPaths) pipeline.State {
	t.Helper()
	st, err := pipeline.LoadState(filepath.Join(paths.Dir, "pipeline-state.json"))
	if err != nil {
		t.Fatalf("状态文件应可解析: %v", err)
	}
	return st
}

func TestRunPipelineWithStateFirstRunUsesDefaults(t *testing.T) {
	paths := setupNewHookHome(t)
	seedPending(t, paths, 1)
	report, err := runPipelineWithState(context.Background(), paths, fixedCompleter(`[]`), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if report.Triggered {
		t.Fatal("1 条候选不应触发")
	}
	st := readPipelineState(t, paths)
	if st.WindowChars != 200_000 || st.WindowCandidates != 500 {
		t.Fatalf("首次运行应采用默认窗口: %+v", st)
	}
	if st.NextAttemptAt != "" || st.TimeoutStreak != 0 {
		t.Fatalf("未超时不应写退避: %+v", st)
	}
}

func TestRunPipelineWithStateBacksOffAfterTimeout(t *testing.T) {
	paths := setupNewHookHome(t)
	seedPending(t, paths, 3)
	now := time.Now()
	failing := recordingCompleter(func(string) (string, error) { return "", context.DeadlineExceeded })
	report, err := runPipelineWithState(context.Background(), paths, failing, now)
	if err != nil {
		t.Fatal(err)
	}
	if !report.TimedOut {
		t.Fatalf("应标记为超时: %+v", report)
	}
	st := readPipelineState(t, paths)
	if st.WindowChars != 100_000 || st.WindowCandidates != 250 || st.TimeoutStreak != 1 {
		t.Fatalf("超时应减半窗口并累计连击: %+v", st)
	}
	at, err := time.Parse(time.RFC3339, st.NextAttemptAt)
	if err != nil || at.Sub(now) < 10*time.Minute-time.Second {
		t.Fatalf("退避应约 10 分钟: %q err=%v", st.NextAttemptAt, err)
	}
	if pending, err := memory.ReadPending(paths.PendingPath); err != nil || len(pending) != 3 {
		t.Fatalf("超时不应消费 pending: %d err=%v", len(pending), err)
	}

	// 退避窗口内再次触发应直接跳过，不调用模型。
	calls := 0
	counting := recordingCompleter(func(string) (string, error) { calls++; return `[]`, nil })
	if _, err := runPipelineWithState(context.Background(), paths, counting, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("退避期内不应调用模型, got %d 次", calls)
	}
}

func TestRunPipelineWithStateResetsAfterSuccess(t *testing.T) {
	paths := setupNewHookHome(t)
	statePath := filepath.Join(paths.Dir, "pipeline-state.json")
	if err := pipeline.SaveState(statePath, pipeline.State{
		WindowChars: 20_000, WindowCandidates: 1, TimeoutStreak: 3,
	}); err != nil {
		t.Fatal(err)
	}
	cands := seedPending(t, paths, 3)
	report, err := runPipelineWithState(context.Background(), paths,
		fixedCompleter(`[{"id":"`+cands[0].ID+`","facts":["事实"]}]`), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !report.Triggered || report.TimedOut {
		t.Fatalf("应正常触发: %+v", report)
	}
	// 状态文件里的 1 条候选上限必须真的走到 pipeline.Run，否则窗口接线被删掉
	// 也照样通过：3 条 pending 只处理窗口内 1 条，其余 2 条留在 pending。
	if report.Processed != 1 || report.Skipped != 2 {
		t.Fatalf("窗口应只处理 1 条并跳过 2 条: %+v", report)
	}
	st := readPipelineState(t, paths)
	if st.WindowChars != 200_000 || st.WindowCandidates != 500 || st.TimeoutStreak != 0 || st.NextAttemptAt != "" {
		t.Fatalf("成功应重置窗口与退避: %+v", st)
	}
}
