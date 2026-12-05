package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/distill"
)

func TestInstallCoreCreatesStoreSkillAndPassesSmoke(t *testing.T) {
	setupNewHookHome(t)
	if err := distill.SaveModelConfig(distill.DefaultModelConfigPath(), distill.ModelConfig{
		Mode: "api", Provider: "deepseek", Model: "deepseek-flash", APIKey: "test-key",
	}); err != nil {
		t.Fatal(err)
	}
	report, err := installCore(installOptions{NoGit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Smoke) != 4 {
		t.Fatalf("smoke = %+v", report.Smoke)
	}
	for _, file := range []string{"memory.md", "rules.md"} {
		if _, err := os.Stat(filepath.Join(report.StoreDir, file)); err != nil {
			t.Fatalf("missing %s: %v", file, err)
		}
	}
	skill, err := os.ReadFile(filepath.Join(report.SkillDir, "SKILL.md"))
	if err != nil || !strings.Contains(string(skill), "name: mem") {
		t.Fatalf("skill = %q err=%v", skill, err)
	}
	if _, err := os.Stat(filepath.Join(defaultNewHookPaths().Dir, "install-report.json")); err != nil {
		t.Fatal(err)
	}
}

func TestInstallCoreInstallsHostSkill(t *testing.T) {
	setupNewHookHome(t)
	if err := distill.SaveModelConfig(distill.DefaultModelConfigPath(), distill.ModelConfig{
		Mode: "api", Provider: "deepseek", Model: "deepseek-flash", APIKey: "test-key",
	}); err != nil {
		t.Fatal(err)
	}
	report, err := installCore(installOptions{Harnesses: []string{"workbuddy"}, NoGit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Hosts) != 1 || report.Hosts[0] != "workbuddy" {
		t.Fatalf("hosts = %+v", report.Hosts)
	}
	hostSkill := filepath.Join(os.Getenv("HOME"), ".workbuddy", "skills", "mem", "SKILL.md")
	if _, err := os.Stat(hostSkill); err != nil {
		t.Fatalf("host skill missing: %v", err)
	}
	if len(report.MCPHosts) != 1 || report.MCPHosts[0] != "workbuddy" {
		t.Fatalf("mcp hosts = %+v", report.MCPHosts)
	}
	mcpCfg, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".workbuddy", "mcp.json"))
	if err != nil || !strings.Contains(string(mcpCfg), `"--pipeline"`) {
		t.Fatalf("mcp config = %q err=%v", mcpCfg, err)
	}
}

func TestInstallCoreRequiresModel(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	if _, err := installCore(installOptions{NoGit: true}); err == nil || !strings.Contains(err.Error(), "mem setup") {
		t.Fatalf("missing model error = %v", err)
	}
}

func TestInstallCoreConfiguresGitRemote(t *testing.T) {
	setupNewHookHome(t)
	if err := distill.SaveModelConfig(distill.DefaultModelConfigPath(), distill.ModelConfig{
		Mode: "api", Provider: "deepseek", Model: "deepseek-flash", APIKey: "test-key",
	}); err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(t.TempDir(), "remote.git")
	gitRun(t, t.TempDir(), "init", "--bare", remote)
	report, err := installCore(installOptions{GitRemote: remote})
	if err != nil {
		t.Fatal(err)
	}
	if !report.GitEnabled {
		t.Fatal("git not enabled")
	}
	out := gitRun(t, report.StoreDir, "remote", "get-url", "origin")
	if strings.TrimSpace(out) != remote {
		t.Fatalf("origin = %q", out)
	}
}
