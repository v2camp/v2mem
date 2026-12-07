package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/pipeline"
)

// pipelineTimeout 是 Hook 内联跑批量提炼的预算。宿主给钩子的超时通常 20s，
// 这里留 5s 余量；超时导致模型失败时，候选会进入淘汰区而不是无限堆积。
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
	report, err := runPipeline(ctx, paths, fallback, time.Now(), pipeline.Config{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "v2mem pipeline:", err)
		return
	}
	recordPipelineMetric(report)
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
