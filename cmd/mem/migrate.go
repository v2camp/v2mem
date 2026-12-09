package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
)

// cmdMigrate performs the one-time legacy SQLite migration. The old database
// is only read and backed up; canonical Markdown remains the source of truth.
func cmdMigrate(args []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	defaultRoot := filepath.Join(home, ".v2mem")
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	dbPath := fs.String("db", filepath.Join(defaultRoot, "mem.db"), "旧 SQLite 数据库路径")
	storeDir := fs.String("store", filepath.Join(defaultRoot, "store"), "Canonical Markdown 存储目录")
	indexPath := fs.String("index", filepath.Join(defaultRoot, "index", "mem.db"), "重建的 SQLite 索引路径")
	modelPath := fs.String("model-config", distill.DefaultModelConfigPath(), "模型配置路径（用于拆分超长记忆）")
	dryRun := fs.Bool("dry-run", false, "只读预演：不调用模型、不备份、不写文件")
	jsonOut := fs.Bool("json", false, "JSON 输出迁移报告")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("migrate 不接受位置参数")
	}
	var splitter func(string) ([]string, error)
	if !*dryRun {
		cfg, err := distill.LoadModelConfig(*modelPath)
		if err != nil {
			return err
		}
		splitter = legacyModelSplitter(cfg)
	}
	report, err := memory.MigrateLegacyWithOptions(*dbPath, *storeDir, splitter, memory.LegacyMigrationOptions{
		DryRun:       *dryRun,
		EvictionPath: defaultNewHookPaths().EvictionPath,
	})
	if err != nil {
		return err
	}
	if !*dryRun {
		if err := index.Rebuild(filepath.Join(*storeDir, "memory.md"), *indexPath); err != nil {
			return fmt.Errorf("rebuild migration index: %w", err)
		}
	}
	if *jsonOut {
		return printJSON(report)
	}
	fmt.Printf("迁移%s：读取=%d 新增=%d 跳过=%d 无法拆分=%d\n", map[bool]string{true: "预演", false: "完成"}[*dryRun],
		report.SourceRows, report.Migrated, report.Skipped, report.Unsplittable)
	if report.BackupPath != "" {
		fmt.Printf("旧库备份 → %s\n", report.BackupPath)
	}
	if !*dryRun {
		fmt.Printf("索引已重建 → %s\n", *indexPath)
	}
	return nil
}

// legacyModelSplitter lazily initializes the configured model so short-only
// migrations do not need a live model. Unavailable models leave long memories
// unsplittable; their original content is preserved in the eviction queue.
func legacyModelSplitter(cfg distill.ModelConfig) func(string) ([]string, error) {
	var complete func(context.Context, string) (string, error)
	var initErr error
	initialized := false
	return func(content string) ([]string, error) {
		if !initialized {
			initialized = true
			complete, _, initErr = distill.PromptCompleter(distill.ResolveOptions(cfg, "", ""))
		}
		if initErr != nil || complete == nil {
			return nil, nil
		}
		raw, err := complete(context.Background(), legacySplitPrompt(content))
		if err != nil {
			return nil, nil
		}
		return parseLegacySplit(raw)
	}
}

func legacySplitPrompt(content string) string {
	return "把以下旧记忆拆分为原子事实。每条必须是单行、去除首尾空白且不超过 30 个 Unicode 字符。" +
		"只返回 JSON 字符串数组，不要解释，不要遗漏信息。\n旧记忆：\n" + content
}

func parseLegacySplit(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "```") {
		lines := strings.Split(raw, "\n")
		if len(lines) >= 3 {
			raw = strings.Join(lines[1:len(lines)-1], "\n")
		}
	}
	var pieces []string
	if err := json.Unmarshal([]byte(raw), &pieces); err != nil {
		return nil, err
	}
	return pieces, nil
}
