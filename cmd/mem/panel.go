package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/memory"
)

type Status struct {
	Captured      int    `json:"captured"`
	EffectiveHits int    `json:"effective_hits"`
	Evicted       int    `json:"evicted"`
	Index         string `json:"index"`
	Model         string `json:"model"`
	Sync          string `json:"sync"`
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

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "JSON 输出")
	oneLine := fs.Bool("line", false, "单行输出（GUI 降级）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := StatusSnapshot()
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(s)
	}
	if *oneLine {
		fmt.Println(RenderOneLine(s))
		return nil
	}
	fmt.Println(RenderPanel(s))
	return nil
}
