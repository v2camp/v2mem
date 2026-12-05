//go:build e2e

// 端到端测试：黑盒跑真实二进制，覆盖
// 安装 → 配模型 → 初始化（文件管线 + 宿主 hooks）→ 钩子捕获 → 批量提炼 →
// 检索 → 状态 → 卸载 的完整动线。不 import 内部包，只断言命令输出与文件副作用。
package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var repoRoot string

// go 构建缓存路径：HOME 重定向后 Go 工具的默认 GOMODCACHE/GOPATH/GOCACHE
// 会跟着落到空的临时 HOME 下，导致 install 阶段联网重新下载依赖 —— 这里显式保留原值。
var goModCache, goPath, goCache string

func TestMain(m *testing.M) {
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Getwd:", err)
		os.Exit(1)
	}
	repoRoot = filepath.Dir(filepath.Dir(cwd)) // test/e2e → 仓库根
	if out, err := exec.Command("go", "env", "GOMODCACHE", "GOPATH", "GOCACHE").Output(); err == nil {
		fields := strings.Fields(string(out))
		if len(fields) >= 3 {
			goModCache, goPath, goCache = fields[0], fields[1], fields[2]
		}
	}
	os.Exit(m.Run())
}

type env struct {
	home string
	bin  string
	path string // 额外的 PATH 前缀（假 CLI）
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return &env{home: t.TempDir()}
}

// run 执行命令并返回合并输出；HOME 重定向到隔离目录。
func (e *env) run(t *testing.T, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = repoRoot
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "PATH=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "HOME="+e.home)
	cmd.Env = append(cmd.Env, "PATH="+e.path+string(os.PathListSeparator)+os.Getenv("PATH"))
	if goModCache != "" {
		cmd.Env = append(cmd.Env, "GOMODCACHE="+goModCache, "GOPATH="+goPath, "GOCACHE="+goCache)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", name, err, out)
	}
	return string(out)
}

func (e *env) mem(t *testing.T, args ...string) string {
	t.Helper()
	if e.bin == "" {
		t.Fatal("mem 二进制未就绪（构建阶段未运行）")
	}
	return e.run(t, e.bin, args...)
}

// build 用当前 worktree 源码构建真实二进制。install.sh --from-source 会浅克隆
// 远端 main，测的是已发布代码而不是本次改动；脚本自身由 make test-install 的
// mock 用例覆盖，这里只验证产物可用性。
func (e *env) build(t *testing.T) {
	t.Helper()
	binDir := filepath.Join(e.home, "install-bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(binDir, "mem")
	cmd := exec.Command("go", "build", "-o", dst, "./cmd/mem")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	e.bin = dst
}

// memWithStdin 把 stdin 交给钩子，返回 stdout+stderr。
func (e *env) memWithStdin(t *testing.T, name, input string, args ...string) string {
	t.Helper()
	cmd := exec.Command(e.bin, args...)
	cmd.Dir = repoRoot
	cmd.Stdin = strings.NewReader(input)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "PATH=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "HOME="+e.home)
	cmd.Env = append(cmd.Env, "PATH="+e.path+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", name, err, out)
	}
	return string(out)
}

type status struct {
	Captured int    `json:"captured"`
	Index    string `json:"index"`
	Model    string `json:"model"`
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeCLI 是「本机已登录模型 CLI」的假桩：--version 有输出，其余按真实提炼契约
// 把 prompt 里的每个候选 id 都回一条事实。
const fakeCLI = `#!/bin/sh
case "$1" in --version) echo "1.2.3"; exit 0 ;; esac
in=$(/bin/cat)
ids=$(printf '%s' "$in" | grep -o 'id=[A-Za-z0-9_]*' | cut -d= -f2)
printf '['
first=1
for id in $ids; do
  [ $first -eq 1 ] || printf ','
  first=0
  printf '{"id":"%s","facts":["批量提炼事实"]}' "$id"
done
printf ']'
`

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	return string(b)
}

func TestE2EFullLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh 是 bash 脚本，E2E 暂覆盖 unix")
	}
	e := newEnv(t)
	fakeDir := filepath.Join(e.home, "fake-bin")
	writeFile(t, filepath.Join(fakeDir, "claude"), fakeCLI)
	e.path = fakeDir

	t.Run("01 构建产物与配模型", func(t *testing.T) {
		e.build(t)
		if _, err := os.Stat(e.bin); err != nil {
			t.Fatalf("构建产物缺失: %v", err)
		}
		out := e.mem(t, "setup", "--mode", "cli")
		if !strings.Contains(out, "批量提炼") {
			t.Fatalf("setup 应说明模型用途，got:\n%s", out)
		}
		cfg := readFile(t, filepath.Join(e.home, ".v2mem", "model.json"))
		if !strings.Contains(cfg, `"mode": "cli"`) {
			t.Fatalf("model.json 未写入 cli 模式:\n%s", cfg)
		}
	})

	t.Run("02 初始化文件管线与宿主 hooks（幂等 + 备份）", func(t *testing.T) {
		cfgPath := filepath.Join(e.home, ".claude", "settings.json")
		writeFile(t, cfgPath, `{"permissions":{"allow":[]}}`)
		if err := os.Chmod(cfgPath, 0o644); err != nil {
			t.Fatal(err)
		}
		out := e.mem(t, "init", "--harness", "claude")
		if !strings.Contains(out, "安装完成") {
			t.Fatalf("init 未报告安装完成:\n%s", out)
		}
		cfg := readFile(t, cfgPath)
		if !strings.Contains(cfg, "# v2mem") || !strings.Contains(cfg, "hook --harness claude") {
			t.Fatalf("init 未写入 v2mem 钩子:\n%s", cfg)
		}
		if !strings.Contains(cfg, "permissions") {
			t.Fatal("init 不应覆盖用户已有配置")
		}
		before := strings.Count(cfg, "# v2mem")
		e.mem(t, "init", "--harness", "claude")
		after := strings.Count(readFile(t, cfgPath), "# v2mem")
		if after != before {
			t.Fatalf("init 应幂等（v2mem 标记数 %d→%d）", before, after)
		}
		if _, err := os.Stat(cfgPath + ".v2mem.bak"); err != nil {
			t.Fatalf("init 应生成备份 %s.v2mem.bak", cfgPath)
		}
		for _, p := range []string{
			filepath.Join(e.home, ".v2mem", "store", "memory.md"),
			filepath.Join(e.home, ".v2mem", "store", "rules.md"),
			filepath.Join(e.home, ".v2mem", "skill", "mem", "SKILL.md"),
		} {
			if _, err := os.Stat(p); err != nil {
				t.Fatalf("安装产物缺失 %s: %v", p, err)
			}
		}
	})

	t.Run("03 钩子注入与收尾捕获", func(t *testing.T) {
		start := e.memWithStdin(t, "session-start", `{"hook_event_name":"SessionStart"}`,
			"hook", "--harness", "claude", "--event", "SessionStart")
		if !strings.Contains(start, "V2MEM_REFLECT") {
			t.Fatalf("SessionStart 应注入反思指令:\n%s", start)
		}
		out := e.mem(t, "closeout", "--project", "demo", "--summary", "完成：记忆库改为文件真理源。V2MEM_REFLECT")
		if !strings.Contains(out, "已记录收尾候选") {
			t.Fatalf("closeout 未记录候选:\n%s", out)
		}
		if strings.Contains(readFile(t, filepath.Join(e.home, ".v2mem", "pending.jsonl")), "V2MEM_REFLECT") {
			t.Fatal("候选不应保留 V2MEM_REFLECT 标记")
		}
	})

	t.Run("04 三条候选触发批量提炼并重建索引", func(t *testing.T) {
		for i := 0; i < 2; i++ {
			body := fmt.Sprintf(`{"hook_event_name":"Stop","session_id":"s%d","last_assistant_message":"决定：第 %d 条结论"}`, i, i)
			e.memWithStdin(t, "stop", body, "hook", "--harness", "claude", "--event", "Stop")
		}
		mem := readFile(t, filepath.Join(e.home, ".v2mem", "store", "memory.md"))
		if !strings.Contains(mem, "批量提炼事实") {
			t.Fatalf("三条候选应触发提炼并写入 memory.md:\n%s", mem)
		}
		if _, err := os.Stat(filepath.Join(e.home, ".v2mem", "index", "mem.db")); err != nil {
			t.Fatalf("提炼后应重建索引: %v", err)
		}
		out := e.mem(t, "search", "批量提炼事实")
		if !strings.Contains(out, "批量提炼事实") {
			t.Fatalf("search 未命中新记忆:\n%s", out)
		}
	})

	t.Run("05 状态面板", func(t *testing.T) {
		raw := e.mem(t, "status", "--json")
		var s status
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			t.Fatalf("status --json 解析失败: %v\n%s", err, raw)
		}
		if s.Index != "ready" || s.Model != "ready" {
			t.Fatalf("status = %+v", s)
		}
		if s.Captured < 3 {
			t.Fatalf("status 沉淀计数应 ≥3，got %d", s.Captured)
		}
	})

	t.Run("06 卸载只摘自己的钩子", func(t *testing.T) {
		cfgPath := filepath.Join(e.home, ".claude", "settings.json")
		e.mem(t, "uninstall", "--harness", "claude")
		cfg := readFile(t, cfgPath)
		if strings.Contains(cfg, "# v2mem") {
			t.Fatalf("uninstall 后仍有 v2mem 标记:\n%s", cfg)
		}
		if !strings.Contains(cfg, "permissions") {
			t.Fatal("uninstall 不应动用户自己的配置")
		}
	})
}
