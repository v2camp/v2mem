package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/pipeline"
)

// pipelineTimeout 是 Hook 内联跑批量提炼的预算。宿主给钩子的超时通常 20s，
// 这里留 5s 余量；超时只是丢掉一次尝试，候选保持 pending，并把窗口减半、
// 退避 10 分钟，等下一轮用更小的窗口重试。
const pipelineTimeout = 15 * time.Second

// runPipelineIfReady 是自动写侧的触发点：每轮 Hook 都检查一次，满足批量条件
// （默认 3 条或最老一条已等 2 小时）才调用模型。无模型配置时保持 pending 不动。
func runPipelineIfReady() {
	if automationDisabled() {
		return
	}
	cfg, err := distill.LoadModelConfig(distill.DefaultModelConfigPath())
	if err != nil {
		return
	}
	fallback := pipeline.NewFallbackFromConfig(cfg)
	if fallback.Primary == nil && fallback.Secondary == nil {
		return
	}
	paths := defaultNewHookPaths()
	ctx, cancel := context.WithTimeout(context.Background(), pipelineTimeout)
	defer cancel()
	report, err := runPipelineWithState(ctx, paths, fallback, time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, "v2mem pipeline:", err)
		return
	}
	recordPipelineMetric(report)
}

// runPipelineWithState 在 runPipeline 外包一层窗口状态：超时退避期内直接跳过，
// 跑完按报告收窄或重置窗口。状态文件缺失时首次运行使用默认窗口。
func runPipelineWithState(ctx context.Context, paths newHookPaths, completer pipeline.Completer, now time.Time) (pipeline.Report, error) {
	statePath := filepath.Join(paths.Dir, "pipeline-state.json")
	st, _ := pipeline.LoadState(statePath)
	if at, err := time.Parse(time.RFC3339, st.NextAttemptAt); err == nil && now.Before(at) {
		return pipeline.Report{}, nil
	}
	report, err := runPipeline(ctx, paths, completer, now, pipeline.Config{
		WindowChars:      st.WindowChars,
		WindowCandidates: st.WindowCandidates,
	})
	if err != nil {
		return report, err
	}
	st = pipeline.NextState(st, report, now)
	if err := pipeline.SaveState(statePath, st); err != nil {
		fmt.Fprintln(os.Stderr, "v2mem pipeline state:", err)
	}
	return report, nil
}

// recordPipelineMetric persists one batch outcome. Without this the加工/丢弃
// halves of the chain stay invisible: only capture counters were ever written.
func recordPipelineMetric(report pipeline.Report) {
	if !report.Triggered {
		return
	}
	metric := memory.Metric{
		Distilled:       report.Adopted,
		Evicted:         report.Evicted,
		EvictionReasons: report.Reasons,
	}
	if report.ModelFailed {
		metric.ModelFailures = 1
	}
	recordMetric(metric)
}

// runPipeline 是可测形态：先按 pending 数量与等待时长判断是否触发，
// 再由 pipeline.Run 完成提炼、写记忆与重建索引。
func runPipeline(ctx context.Context, paths newHookPaths, completer pipeline.Completer, now time.Time, cfg pipeline.Config) (pipeline.Report, error) {
	pending, err := memory.ReadPending(paths.PendingPath)
	if errors.Is(err, fs.ErrNotExist) {
		return pipeline.Report{}, nil
	}
	if err != nil {
		return pipeline.Report{}, err
	}
	if len(pending) == 0 {
		return pipeline.Report{}, nil
	}
	oldest := time.Time{}
	if t, err := time.Parse(time.RFC3339, pending[0].CreatedAt); err == nil {
		oldest = t
	}
	if !pipeline.ShouldTrigger(len(pending), oldest, now, cfg) {
		return pipeline.Report{}, nil
	}
	return pipeline.Run(ctx, cfg, pipeline.Input{
		PendingPath:  paths.PendingPath,
		EvictionPath: paths.EvictionPath,
		MemoryPath:   paths.MemoryPath,
		IndexPath:    paths.IndexPath,
		Project:      pending[0].Project,
		Completer:    completer,
	})
}
