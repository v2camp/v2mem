package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/harness"
	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/pipeline"
	"github.com/v2camp/v2mem/internal/rules"
)

type installOptions struct {
	Harnesses []string
	GitRemote string
	NoGit     bool
	Migrate   bool
}

type installReport struct {
	StoreDir   string   `json:"store_dir"`
	SkillDir   string   `json:"skill_dir"`
	GitEnabled bool     `json:"git_enabled"`
	Migrated   bool     `json:"migrated"`
	Smoke      []string `json:"smoke"`
	Hosts      []string `json:"hosts,omitempty"`
	MCPHosts   []string `json:"mcp_hosts,omitempty"`
}

func installCore(opts installOptions) (installReport, error) {
	var report installReport
	paths := defaultNewHookPaths()
	report.StoreDir = paths.StoreDir
	report.SkillDir = filepath.Join(paths.Dir, "skill", "mem")
	for _, dir := range []string{paths.StoreDir, filepath.Dir(paths.IndexPath), paths.MetricsDir, report.SkillDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return report, err
		}
	}
	if err := installSkillAssets(report.SkillDir); err != nil {
		return report, err
	}
	if err := installHostSkills(opts.Harnesses, &report); err != nil {
		return report, err
	}
	if err := installHostMCP(opts.Harnesses, &report); err != nil {
		return report, err
	}
	if _, err := rules.Install(paths.RulesPath); err != nil {
		return report, err
	}
	if _, err := os.Stat(paths.MemoryPath); errors.Is(err, fs.ErrNotExist) {
		if err := memory.WriteAtomic(paths.MemoryPath, memory.Document{}); err != nil {
			return report, err
		}
	} else if err != nil {
		return report, err
	}
	cfg, err := distill.LoadModelConfig(distill.DefaultModelConfigPath())
	if err != nil {
		return report, err
	}
	fallback := pipeline.NewFallbackFromConfig(cfg)
	if fallback.Primary == nil && fallback.Secondary == nil {
		return report, errors.New("未检测到可用模型：先运行 mem setup，或配置 LLM API")
	}
	if err := smokeInstall(paths, report.SkillDir, &report); err != nil {
		return report, err
	}
	if !opts.NoGit && strings.TrimSpace(opts.GitRemote) != "" {
		if err := setupStoreGit(paths.StoreDir, opts.GitRemote); err != nil {
			return report, err
		}
		report.GitEnabled = true
	}
	if opts.Migrate {
		legacy := filepath.Join(paths.Dir, "mem.db")
		if _, err := os.Stat(legacy); err == nil {
			if err := cmdMigrate([]string{"--db", legacy, "--store", paths.StoreDir, "--index", paths.IndexPath}); err != nil {
				return report, err
			}
			report.Migrated = true
		}
	}
	data, err := jsonMarshal(report)
	if err != nil {
		return report, err
	}
	if err := os.WriteFile(filepath.Join(paths.Dir, "install-report.json"), data, 0o600); err != nil {
		return report, err
	}
	return report, nil
}

func installHostSkills(names []string, report *installReport) error {
	byName := map[string]harness.Harness{}
	for _, h := range harness.All() {
		byName[h.Name] = h
		for _, alias := range h.Aliases {
			byName[alias] = h
		}
	}
	for _, name := range names {
		h, ok := byName[name]
		if !ok {
			return fmt.Errorf("unknown harness %q", name)
		}
		dir := h.SkillDir()
		if dir == "" {
			return fmt.Errorf("harness %q has no skill directory", name)
		}
		if err := installSkillAssets(filepath.Join(dir, "mem")); err != nil {
			return err
		}
		report.Hosts = append(report.Hosts, h.Name)
	}
	return nil
}

func installHostMCP(names []string, report *installReport) error {
	for _, name := range names {
		switch name {
		case "workbuddy", "work-buddy", "wb":
			path := filepath.Join(os.Getenv("HOME"), ".workbuddy", "mcp.json")
			if err := writeMCPJSON(path); err != nil {
				return err
			}
			report.MCPHosts = append(report.MCPHosts, "workbuddy")
		case "cursor", "cursor-ide":
			path := filepath.Join(os.Getenv("HOME"), ".cursor", "mcp.json")
			if err := writeMCPJSON(path); err != nil {
				return err
			}
			report.MCPHosts = append(report.MCPHosts, "cursor")
		}
	}
	return nil
}

func writeMCPJSON(path string) error {
	cfg := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	servers, _ := cfg["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
		cfg["mcpServers"] = servers
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	servers["v2mem"] = map[string]any{"type": "stdio", "command": exe, "args": []string{"mcp", "--pipeline", "new"}}
	data, err := jsonMarshal(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func installSkillAssets(dest string) error {
	return fs.WalkDir(skillAssets, "skilldata/mem", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel("skilldata/mem", path)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := skillAssets.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func smokeInstall(paths newHookPaths, skillDir string, report *installReport) error {
	skill, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
	if err != nil || !strings.Contains(string(skill), "name: mem") {
		return errors.New("smoke: skill not readable")
	}
	report.Smoke = append(report.Smoke, "skill")
	tools := newMCPDispatch(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	result, _ := tools["result"].(map[string]any)
	if list, _ := result["tools"].([]any); len(list) != 1 {
		return errors.New("smoke: MCP tool list is not single mem")
	}
	report.Smoke = append(report.Smoke, "mcp")
	if text, err := handleNewHook(hookInput{}, harness.EventSessionStart, "smoke", defaultHookBudget); err != nil || !detectCloseout(text) {
		return errors.New("smoke: hook injection failed")
	}
	report.Smoke = append(report.Smoke, "hook")
	cfg, err := distill.LoadModelConfig(distill.DefaultModelConfigPath())
	if err != nil {
		return err
	}
	fallback := pipeline.NewFallbackFromConfig(cfg)
	if fallback.Primary == nil && fallback.Secondary == nil {
		return errors.New("smoke: model unavailable")
	}
	report.Smoke = append(report.Smoke, "model")
	return nil
}

func setupStoreGit(dir, remote string) error {
	if _, err := os.Stat(filepath.Join(dir, ".git")); errors.Is(err, fs.ErrNotExist) {
		if _, err := runGitStoreCommand(dir, "init"); err != nil {
			return err
		}
	}
	if _, err := runGitStoreCommand(dir, "remote", "get-url", "origin"); err != nil {
		if _, err := runGitStoreCommand(dir, "remote", "add", "origin", remote); err != nil {
			return err
		}
	}
	return nil
}

func runGitStoreCommand(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func jsonMarshal(v any) ([]byte, error) {
	return json.MarshalIndent(v, "", "  ")
}
