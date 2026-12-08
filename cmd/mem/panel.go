package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/health"
	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/pipeline"
)

type Status struct {
	Captured      int            `json:"captured"`
	EffectiveHits int            `json:"effective_hits"`
	Evicted       int            `json:"evicted"`
	Index         string         `json:"index"`
	Model         string         `json:"model"`
	Sync          string         `json:"sync"`
	Health        *health.Report `json:"health,omitempty"`
}

// healthPaths 把 hook 路径翻译成快检测需要的位置。ModelPath 走 distill 的
// 唯一实现，避免这里和 setup / 深检各拼一份 ~/.v2mem/model.json。
func healthPaths(paths newHookPaths) health.Paths {
	return health.Paths{
		Dir:               paths.Dir,
		ModelPath:         distill.DefaultModelConfigPath(),
		MemoryPath:        paths.MemoryPath,
		PendingPath:       paths.PendingPath,
		MetricsDir:        paths.MetricsDir,
		StatePath:         paths.HealthStatePath,
		PipelineStatePath: paths.PipelineStatePath,
		IndexPath:         paths.IndexPath,
	}
}

func StatusSnapshot() (Status, error) {
	paths := defaultNewHookPaths()
	var s Status
	metrics, err := memory.ReadMetrics(paths.MetricsDir, 1)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return s, err
	}
	for _, metric := range metrics {
		s.Captured += metric.Captured
		s.EffectiveHits += metric.EffectiveHits
		s.Evicted += metric.Evicted
	}
	s.Index = "missing"
	if info, err := os.Stat(paths.IndexPath); err == nil && info.Mode().IsRegular() {
		s.Index = "ready"
	}
	s.Model = "off"
	cfg, err := distill.LoadModelConfig(distill.DefaultModelConfigPath())
	if err != nil {
		return s, err
	}
	if cfg.AutoSpawnEnabled() {
		s.Model = "ready"
	}
	s.Sync = "off"
	if info, err := os.Stat(filepath.Join(paths.StoreDir, ".git")); err == nil && info.IsDir() {
		s.Sync = "on"
	}
	report := health.Fast(healthPaths(paths), time.Now())
	s.Health = &report
	return s, nil
}

func RenderPanel(s Status) string {
	return fmt.Sprintf("沉淀 %d ｜ 命中 %d ｜ 淘汰 %d ｜ 索引 %s ｜ 模型 %s ｜ 同步 %s",
		s.Captured, s.EffectiveHits, s.Evicted, s.Index, s.Model, s.Sync)
}

func RenderOneLine(s Status) string {
	return fmt.Sprintf("v2mem: 沉淀 %d · 命中 %d · 淘汰 %d · %s/%s",
		s.Captured, s.EffectiveHits, s.Evicted, s.Index, s.Model)
}

// healthSummary 是一行摘要。阻断为 0 时不再报「阻断 0 ｜ 提示 0」：
// 干净机器上多一个 0 只会让人以为哪里出了问题。
func healthSummary(r health.Report) string {
	switch {
	case len(r.Blocking) > 0:
		return fmt.Sprintf("健康 阻断 %d ｜ 提示 %d", len(r.Blocking), len(r.Warnings))
	case len(r.Warnings) > 0:
		return fmt.Sprintf("健康 正常 ｜ 提示 %d", len(r.Warnings))
	default:
		return "健康 正常"
	}
}

// RenderHealth 渲染摘要与第一条建议：默认 `mem status` 的收尾两行。
// 没有阻断就没有要修的东西，建议行一并省掉（提示的处置见 --deep 详情）。
func RenderHealth(r health.Report) string {
	summary := healthSummary(r)
	if len(r.Blocking) == 0 || len(r.Suggestions) == 0 {
		return summary
	}
	return summary + "\n建议 " + r.Suggestions[0]
}

// RenderHealthDetail 逐条列出阻断与提示，供 `mem status --deep` 打印详情：
// 深检刚跑过，此时用户要的是每条结论的原文，而不是再猜一次。
func RenderHealthDetail(r health.Report) string {
	var lines []string
	for _, f := range r.Blocking {
		lines = append(lines, "· 阻断 "+findingLine(f))
	}
	for _, f := range r.Warnings {
		lines = append(lines, "· 提示 "+findingLine(f))
	}
	return strings.Join(lines, "\n")
}

func findingLine(f health.Finding) string {
	if f.Detail == "" {
		return f.Code
	}
	return f.Code + " " + f.Detail
}

// 包内变量，测试据此注入 stub，避免 `--deep` 在单测里真调模型。
var (
	healthDeep = health.Deep
	healthSave = health.SaveState
)

// statusDeepProbeTimeout 与 setup 的 CLI 探测一致：首次冷启动要拉起会话。
const statusDeepProbeTimeout = 30 * time.Second

// statusDeepDeadline 是整次深检的总预算，而不是只靠单个探测的超时：
// primary 30s 与 fallback 15s 串行起来，两个都挂住时进程会拖到 45s+，
// 钩子拉起的那次 --quiet 还可能撞上下一轮会话。60s 是 spec 的 CLI 基线。
const statusDeepDeadline = 60 * time.Second

// runStatusDeep 真实探测 primary/fallback 并把结论落盘。
// 探测失败不是错误——它会变成 Findings；只有状态文件写不进去才返回 error。
func runStatusDeep() error {
	paths := defaultNewHookPaths()
	cfg, err := distill.LoadModelConfig(distill.DefaultModelConfigPath())
	if err != nil {
		return err
	}
	var primary, fallback health.Probe
	name, ok := pipeline.ResolvePrimaryCLI(cfg)
	if ok {
		complete, _, err := distill.PromptCompleter(distill.Options{
			CLI: name, ModelTag: distill.VersionTag(name), Timeout: statusDeepProbeTimeout,
		})
		if err == nil {
			primary = func(ctx context.Context, p string) (string, error) { return complete(ctx, p) }
		}
	}
	// mode=off 是「不对外发一个字」的明确授权：连 completer 都不构造，
	// 免得 ollama 这类来源在关闭状态下仍去探本机端口。
	if cfg.Mode != "off" && cfg.Provider != "" && cfg.Model != "" && cfg.APIKey != "" {
		api := distill.ResolveOptions(distill.ModelConfig{
			Mode: "api", Provider: cfg.Provider, Model: cfg.Model, APIKey: cfg.APIKey, BaseURL: cfg.BaseURL,
		}, "", "")
		complete, _, err := distill.PromptCompleter(api)
		if err == nil {
			fallback = func(ctx context.Context, p string) (string, error) { return complete(ctx, p) }
		}
	}
	// 总预算优先于单探超时：ctx 到期后两个探测都立刻返回，深检不会拖过 60s。
	ctx, cancel := context.WithTimeout(context.Background(), statusDeepDeadline)
	defer cancel()
	st, err := healthDeep(ctx, health.DeepOptions{
		Model: cfg, PrimaryName: name, Primary: primary, Fallback: fallback,
	}, time.Now())
	if err != nil {
		return err
	}
	return healthSave(paths.HealthStatePath, st)
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "JSON 输出")
	oneLine := fs.Bool("line", false, "单行输出（GUI 降级）")
	deep := fs.Bool("deep", false, "真实探测 primary/fallback")
	quiet := fs.Bool("quiet", false, "只写状态不打印")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// 先深检再快照：一次命令里打印的摘要就是刚探测出来的结论。
	if *deep {
		if err := runStatusDeep(); err != nil {
			return err
		}
	}
	s, err := StatusSnapshot()
	if err != nil {
		return err
	}
	if *quiet {
		return nil
	}
	if *jsonOut {
		return printJSON(s)
	}
	if *oneLine {
		fmt.Println(RenderOneLine(s))
		return nil
	}
	fmt.Println(RenderPanel(s))
	if s.Health == nil {
		return nil
	}
	fmt.Println(RenderHealth(*s.Health))
	if *deep {
		if detail := RenderHealthDetail(*s.Health); detail != "" {
			fmt.Println(detail)
		}
	}
	return nil
}
