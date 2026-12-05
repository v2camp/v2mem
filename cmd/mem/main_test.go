package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
)

// 命令面收编：旧架构命令已彻底删除，不留「已下线」壳。
// 调用它们与其它未知子命令同级：退出码 2，提示未知命令。
func TestRemovedSubcommandsAreUnknown(t *testing.T) {
	for _, name := range []string{
		"add", "ls", "touch", "show", "gc", "consolidate", "maintain",
		"distill", "judge", "accept", "reject", "review", "repair",
		"lexicon", "ingest", "audit", "eval", "stats", "export", "import",
		"asset", "notes", "budget",
	} {
		t.Run(name, func(t *testing.T) {
			if code := run([]string{name}); code != 2 {
				t.Fatalf("已删除命令 %q 应以用法错误退出（2），got %d", name, code)
			}
		})
	}
}

func TestKnownSubcommandsAreDispatched(t *testing.T) {
	// help 单独验证；其余命令用 --help 触发 flag.ErrHelp（退出码 0），
	// 证明清单里的每个名字都真的接上了 dispatch。
	for _, name := range knownSubcommands {
		if name == "help" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			if code := run([]string{name, "--help"}); code != 0 {
				t.Fatalf("%q --help 应退出 0，got %d", name, code)
			}
		})
	}
}

func TestUsageMentionsEveryKnownSubcommand(t *testing.T) {
	for _, name := range knownSubcommands {
		if !strings.Contains(usageText, "mem "+name) {
			t.Errorf("usage 未提到命令 %q", name)
		}
	}
}

func TestHelpExitsZero(t *testing.T) {
	out, err := captureStdout(t, func() error { return dispatch([]string{"help"}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "v2mem") {
		t.Fatalf("help 输出异常: %q", out)
	}
}

// mem search 读派生索引：写入 memory.md 后重建索引，应能命中中文双字。
func TestCmdSearchReadsDerivedIndex(t *testing.T) {
	paths := setupNewHookHome(t)
	if err := memory.WriteAtomic(paths.MemoryPath, memory.Document{Entries: []memory.Entry{{
		ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV", Project: "demo", Date: "2026-12-05",
		Content: "同步目录必须放在本地磁盘",
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := index.Rebuild(paths.MemoryPath, paths.IndexPath); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error { return cmdSearch([]string{"同步目录"}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "同步目录必须放在本地磁盘") {
		t.Fatalf("search 未命中: %q", out)
	}
	if err := cmdSearch(nil); err == nil {
		t.Fatal("空查询应报用法错误")
	}
	if err := cmdSearch([]string{"--scope", "bogus", "x"}); err == nil {
		t.Fatal("未知 scope 应报错")
	}
	if err := cmdSearch([]string{"--limit", "0", "x"}); err == nil {
		t.Fatal("limit=0 应报错")
	}
}

func TestDetectProjectAtFindsRepositoryRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := detectProjectAt(deep); got != filepath.Base(root) {
		t.Fatalf("detectProjectAt = %q, want %q", got, filepath.Base(root))
	}
}
