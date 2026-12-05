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
