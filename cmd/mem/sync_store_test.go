package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/memory"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestSyncStoreDisabledSkips(t *testing.T) {
	report, err := SyncStore("", "main", false, true, nil)
	if err != nil || !report.Skipped {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}

func TestSyncStoreResolvesConflictThroughResolver(t *testing.T) {
	paths := setupNewHookHome(t)
	remote := filepath.Join(t.TempDir(), "remote.git")
	gitRun(t, t.TempDir(), "init", "--bare", remote)
	seed := filepath.Join(t.TempDir(), "seed")
	gitRun(t, t.TempDir(), "clone", remote, seed)
	if err := os.WriteFile(filepath.Join(seed, "memory.md"), []byte("# @global\n\n## 2026-12-05 · mem_01ARZ3NDEKTSV4RRFFQ69G5FAV\n初始结论\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "rules.md"), []byte("# v2mem-rules: 3\n* 全局规则\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, seed, "add", "memory.md", "rules.md")
	gitRun(t, seed, "commit", "-m", "seed")
	gitRun(t, seed, "branch", "-M", "main")
	gitRun(t, seed, "push", "-u", "origin", "main")

	other := filepath.Join(t.TempDir(), "other")
	gitRun(t, t.TempDir(), "clone", remote, other)
	if err := os.WriteFile(filepath.Join(other, "memory.md"), []byte("# @global\n\n## 2026-12-05 · mem_01ARZ3NDEKTSV4RRFFQ69G5FAV\n远端版本\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, other, "add", "memory.md")
	gitRun(t, other, "commit", "-m", "remote edit")
	gitRun(t, other, "push", "origin", "main")

	if err := os.RemoveAll(paths.StoreDir); err != nil {
		t.Fatal(err)
	}
	gitRun(t, t.TempDir(), "clone", remote, paths.StoreDir)
	if err := os.WriteFile(filepath.Join(other, "memory.md"), []byte("# @global\n\n## 2026-12-05 · mem_01ARZ3NDEKTSV4RRFFQ69G5FAV\n远端版本二\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, other, "add", "memory.md")
	gitRun(t, other, "commit", "-m", "remote edit two")
	gitRun(t, other, "push", "origin", "main")
	if err := os.WriteFile(paths.MemoryPath, []byte("# @global\n\n## 2026-12-05 · mem_01ARZ3NDEKTSV4RRFFQ69G5FAV\n本地版本\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, paths.StoreDir, "add", "memory.md")
	gitRun(t, paths.StoreDir, "commit", "-m", "local edit")
	resolver := func(path, content string) (string, error) {
		return "# @global\n\n## 2026-12-05 · mem_01ARZ3NDEKTSV4RRFFQ69G5FAV\n合并版本\n", nil
	}
	report, err := SyncStore(remote, "main", true, true, resolver)
	if err != nil || report.Conflicts != 1 || !report.Pushed {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	check := filepath.Join(t.TempDir(), "check")
	gitRun(t, t.TempDir(), "clone", remote, check)
	body, err := os.ReadFile(filepath.Join(check, "memory.md"))
	if err != nil || !strings.Contains(string(body), "合并版本") {
		t.Fatalf("merged memory = %q err=%v", body, err)
	}
}

func TestSyncStorePushesOnlyMemoryAndRules(t *testing.T) {
	paths := setupNewHookHome(t)
	remote := filepath.Join(t.TempDir(), "remote.git")
	gitRun(t, t.TempDir(), "init", "--bare", remote)
	gitRun(t, paths.StoreDir, "init")
	gitRun(t, paths.StoreDir, "checkout", "-b", "main")
	gitRun(t, paths.StoreDir, "remote", "add", "origin", remote)
	if err := memory.WriteAtomic(paths.MemoryPath, memory.Document{Entries: []memory.Entry{{
		ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV", Project: "demo", Date: "2026-12-05", Content: "同步前的结论",
	}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.RulesPath); err != nil {
		t.Fatal(err)
	}
	gitRun(t, paths.StoreDir, "add", "memory.md", "rules.md")
	gitRun(t, paths.StoreDir, "commit", "-m", "initial")
	gitRun(t, paths.StoreDir, "push", "-u", "origin", "main")

	if err := memory.WriteAtomic(paths.MemoryPath, memory.Document{Entries: []memory.Entry{{
		ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV", Project: "demo", Date: "2026-12-05", Content: "同步后的结论",
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.EvictionPath, []byte(`{"id":"ev1"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := SyncStore(remote, "main", true, true, nil)
	if err != nil || !report.Committed || !report.Pushed {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	clone := filepath.Join(t.TempDir(), "clone")
	gitRun(t, t.TempDir(), "clone", remote, clone)
	body, err := os.ReadFile(filepath.Join(clone, "memory.md"))
	if err != nil || !strings.Contains(string(body), "同步后的结论") {
		t.Fatalf("remote memory = %q err=%v", body, err)
	}
	if _, err := os.Stat(filepath.Join(clone, "eviction.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("eviction must not be synced: %v", err)
	}
}
