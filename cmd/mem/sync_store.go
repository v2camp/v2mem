package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/pipeline"
)

type SyncReport struct {
	Skipped   bool `json:"skipped"`
	Committed bool `json:"committed"`
	Pushed    bool `json:"pushed"`
	Conflicts int  `json:"conflicts"`
	Paused    bool `json:"paused"`
}

type ConflictResolver func(path, content string) (string, error)

// SyncStore syncs only memory.md and rules.md. All other v2mem files stay
// local. If a conflict cannot be resolved, the merge is aborted and sync pauses.
func SyncStore(remote, branch string, enabled, push bool, resolver ConflictResolver) (SyncReport, error) {
	var report SyncReport
	if !enabled || strings.TrimSpace(remote) == "" {
		report.Skipped = true
		return report, nil
	}
	paths := defaultNewHookPaths()
	dir := paths.StoreDir
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return report, fmt.Errorf("store is not a git repository: %w", err)
	}
	if branch == "" {
		branch = "main"
	}
	if resolver == nil {
		resolver = modelConflictResolver()
	}
	files := []string{filepath.Join(dir, "memory.md"), filepath.Join(dir, "rules.md")}
	for _, file := range files {
		if _, err := os.Stat(file); err == nil {
			if _, err := runGitStore(dir, "add", file); err != nil {
				return report, err
			}
		}
	}
	if changed, err := hasStagedChanges(dir); err != nil {
		return report, err
	} else if changed {
		if _, err := runGitStore(dir, "commit", "-m", "v2mem: sync store files"); err != nil {
			return report, err
		}
		report.Committed = true
	}
	if _, err := runGitStore(dir, "pull", "--no-rebase", "--no-commit", "origin", branch); err != nil {
		conflicted, listErr := unmergedFiles(dir)
		if listErr != nil || len(conflicted) == 0 {
			return report, err
		}
		report.Conflicts = len(conflicted)
		for _, file := range conflicted {
			if filepath.Base(file) != "memory.md" && filepath.Base(file) != "rules.md" {
				_, _ = runGitStore(dir, "merge", "--abort")
				report.Paused = true
				return report, fmt.Errorf("unexpected conflicted file %s", file)
			}
			data, readErr := os.ReadFile(file)
			if readErr != nil {
				_, _ = runGitStore(dir, "merge", "--abort")
				report.Paused = true
				return report, readErr
			}
			merged, resolveErr := resolver(file, string(data))
			if resolveErr != nil {
				_, _ = runGitStore(dir, "merge", "--abort")
				report.Paused = true
				return report, resolveErr
			}
			if err := os.WriteFile(file, []byte(merged), 0o600); err != nil {
				_, _ = runGitStore(dir, "merge", "--abort")
				report.Paused = true
				return report, err
			}
			if _, err := runGitStore(dir, "add", file); err != nil {
				_, _ = runGitStore(dir, "merge", "--abort")
				report.Paused = true
				return report, err
			}
		}
		if _, err := runGitStore(dir, "commit", "--no-edit"); err != nil {
			_, _ = runGitStore(dir, "merge", "--abort")
			report.Paused = true
			return report, err
		}
	}
	if push {
		if _, err := runGitStore(dir, "push", "origin", branch); err != nil {
			return report, err
		}
		report.Pushed = true
	}
	return report, nil
}

func modelConflictResolver() ConflictResolver {
	return func(path, content string) (string, error) {
		cfg, err := distill.LoadModelConfig(distill.DefaultModelConfigPath())
		if err != nil {
			return "", err
		}
		completer := pipeline.NewFallbackFromConfig(cfg)
		prompt := "Resolve this Git conflict for " + filepath.Base(path) + ". Return only the merged file content, no prose, no code fences.\n\n" + content
		return completer.Complete(context.Background(), prompt)
	}
}

func runGitStore(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_EDITOR=true", "GIT_MERGE_AUTOEDIT=no")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func hasStagedChanges(dir string) (bool, error) {
	cmd := exec.Command("git", "diff", "--cached", "--quiet")
	cmd.Dir = dir
	err := cmd.Run()
	if err == nil {
		return false, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return true, nil
	}
	return false, err
}

func unmergedFiles(dir string) ([]string, error) {
	out, err := runGitStore(dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			files = append(files, filepath.Join(dir, line))
		}
	}
	return files, nil
}
