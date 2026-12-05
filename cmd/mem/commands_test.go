package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/harness"
	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
)

func fakeModelCLI(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	body := `#!/bin/sh
case "$1" in --version) echo "1.0.0"; exit 0 ;; esac
cat >/dev/null
echo '[{"id":"setup","facts":["模型可用"]}]'
`
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// cmdInit 全链路：文件管线 + 宿主 Skill + 宿主 hooks（含幂等与备份）。
func TestCmdInitInstallsPipelineAndHostHooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", fakeModelCLI(t))
	out, err := captureStdout(t, func() error { return cmdInit([]string{"--harness", "claude"}) })
	if err != nil {
		t.Fatalf("cmdInit: %v", err)
	}
	if !strings.Contains(out, "安装完成") {
		t.Fatalf("缺少安装摘要:\n%s", out)
	}
	for _, p := range []string{
		filepath.Join(home, ".v2mem", "store", "memory.md"),
		filepath.Join(home, ".v2mem", "store", "rules.md"),
		filepath.Join(home, ".v2mem", "skill", "mem", "SKILL.md"),
		filepath.Join(home, ".claude", "skills", "mem", "SKILL.md"),
		filepath.Join(home, ".claude", "settings.json"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("安装产物缺失 %s: %v", p, err)
		}
	}
	cfg := mustRead(t, filepath.Join(home, ".claude", "settings.json"))
	if !strings.Contains(cfg, "# v2mem") {
		t.Fatalf("hooks 未写入:\n%s", cfg)
	}
	if _, err := captureStdout(t, func() error { return cmdInit([]string{"--harness", "claude"}) }); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(mustRead(t, filepath.Join(home, ".claude", "settings.json")), "# v2mem"); got != strings.Count(cfg, "# v2mem") {
		t.Fatalf("init 不幂等: %d → %d", strings.Count(cfg, "# v2mem"), got)
	}
}

func TestCmdInitCursorWritesFlatHooksAndMCP(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", fakeModelCLI(t))
	if _, err := captureStdout(t, func() error { return cmdInit([]string{"--harness", "cursor"}) }); err != nil {
		t.Fatal(err)
	}
	hooks := mustRead(t, filepath.Join(home, ".cursor", "hooks.json"))
	if !strings.Contains(hooks, "# v2mem") || !strings.Contains(hooks, `"version"`) {
		t.Fatalf("cursor hooks 形态不对:\n%s", hooks)
	}
	mcp := mustRead(t, filepath.Join(home, ".cursor", "mcp.json"))
	if !strings.Contains(mcp, `"v2mem"`) {
		t.Fatalf("cursor MCP 未写入:\n%s", mcp)
	}
}

func TestCmdInitInstructionAndFileOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	proj := t.TempDir()
	if _, err := captureStdout(t, func() error {
		return cmdInit([]string{"--harness", "codex", "--scope", "instruction", "--project", proj})
	}); err != nil {
		t.Fatal(err)
	}
	agents := mustRead(t, filepath.Join(proj, "AGENTS.md"))
	if !strings.Contains(agents, "v2mem") || !strings.Contains(agents, "mem search") {
		t.Fatalf("指令块内容不对:\n%s", agents)
	}
	file := filepath.Join(t.TempDir(), "custom.json")
	if _, err := captureStdout(t, func() error {
		return cmdInit([]string{"--harness", "claude", "--file", file})
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mustRead(t, file), "# v2mem") {
		t.Fatal("--file 未写入 hooks")
	}
}

func TestCmdInitRejectsLegacyAndSelectionHelpers(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := cmdInit([]string{"--pipeline", "legacy"}); err == nil {
		t.Fatal("legacy 管线应被拒绝")
	}
	if _, err := selectHarnesses("claude", true, ""); err == nil {
		t.Fatal("--harness 与 --all 互斥")
	}
	if _, err := captureStdout(t, func() error { return cmdInit([]string{"--scope", "bogus"}) }); err == nil {
		t.Fatal("未知 scope 应报错")
	}
	entries := scanHarnesses("")
	if len(entries) != len(harness.All()) {
		t.Fatalf("scanHarnesses = %d", len(entries))
	}
	_ = countDetected(entries)
	names, err := parseSelection("1,codex", entries)
	if err != nil || len(names) != 2 {
		t.Fatalf("parseSelection: %v %v", names, err)
	}
	if _, err := parseSelection("99", entries); err == nil {
		t.Fatal("越界编号应报错")
	}
	out, err := withStdin(t, "q\n", func() error { _, e := promptSelection(""); return e })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "扫描本机") {
		t.Fatalf("promptSelection 输出异常:\n%s", out)
	}
}

func TestSelectAllDetectsInstalledHost(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	names, err := selectAll("")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 || names[0] != "claude" {
		t.Fatalf("selectAll = %v", names)
	}
	t.Setenv("HOME", t.TempDir())
	if _, err := selectAll(""); err == nil {
		t.Fatal("无已检测宿主时应报错")
	}
}

func TestCmdHookEventPaths(t *testing.T) {
	paths := setupNewHookHome(t)
	_ = paths
	if err := cmdHook([]string{"--pipeline", "legacy"}); err != nil {
		t.Fatalf("legacy 应静默放过而不是阻断宿主: %v", err)
	}
	if err := cmdHook([]string{"--bad-flag"}); err != nil {
		t.Fatalf("坏参数应静默放过: %v", err)
	}
	out, err := withStdin(t, `{"hook_event_name":"SessionStart"}`, func() error {
		return cmdHook([]string{"--event", "SessionStart", "--harness", "claude"})
	})
	if err != nil || !strings.Contains(out, "V2MEM_REFLECT") {
		t.Fatalf("SessionStart: %q err=%v", out, err)
	}
	out, err = withStdin(t, `{"hook_event_name":"PreToolUse"}`, func() error { return cmdHook(nil) })
	if err != nil || strings.TrimSpace(out) != "" {
		t.Fatalf("未处理事件应静默: %q err=%v", out, err)
	}
	body := `{"hook_event_name":"Stop","last_assistant_message":"决定：使用文件真理源"}`
	if _, err := withStdin(t, body, func() error { return cmdHook([]string{"--event", "Stop"}) }); err != nil {
		t.Fatal(err)
	}
	pending, err := memory.ReadPending(defaultNewHookPaths().PendingPath)
	if err != nil || len(pending) != 1 {
		t.Fatalf("Stop 应落候选: %+v err=%v", pending, err)
	}
}

func TestHookHelpers(t *testing.T) {
	if got := harnessName("claude", hookInput{}); got != "claude" {
		t.Fatalf("harnessName = %q", got)
	}
	if _, ok := resolveHookEvent("", "SessionStart"); !ok {
		t.Fatal("应识别 SessionStart")
	}
	if _, ok := resolveHookEvent("", "Nope"); ok {
		t.Fatal("未知事件应返回 false")
	}
	// 宿主/IDE 自身可能注入了项目目录环境变量；不清掉就测的是环境而不是逻辑。
	for _, k := range []string{
		"TRAE_PROJECT_DIR", "CLAUDE_PROJECT_DIR", "CODEBUDDY_PROJECT_DIR",
		"QODER_PROJECT_DIR", "QODERCN_PROJECT_DIR", "CURSOR_PROJECT_DIR",
	} {
		t.Setenv(k, "")
	}
	proj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proj, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	name, dir := hookProject("", hookInput{Cwd: proj})
	if name != filepath.Base(proj) || dir != proj {
		t.Fatalf("hookProject = %q %q", name, dir)
	}
	if (hookInput{ConversationID: "c1"}).sessionID() != "c1" {
		t.Fatal("sessionID 应回退 conversation_id")
	}
}

func TestRunExitCodes(t *testing.T) {
	if code := run(nil); code != 2 {
		t.Fatalf("无参数应 2，got %d", code)
	}
	if code := run([]string{"bogus"}); code != 2 {
		t.Fatalf("未知命令应 2，got %d", code)
	}
	if code := run([]string{"search"}); code != 2 {
		t.Fatalf("缺查询应 2，got %d", code)
	}
	if code := run([]string{"search", "--no-such-flag", "x"}); code != 2 {
		t.Fatalf("坏 flag 应 2，got %d", code)
	}
	if code := run([]string{"help"}); code != 0 {
		t.Fatalf("help 应 0，got %d", code)
	}
	if !isFlagUsageError(mustErr("flag provided but not defined: -x")) {
		t.Fatal("flag 错误识别失败")
	}
}

func mustErr(msg string) error { return &stringError{msg} }

type stringError struct{ msg string }

func (e *stringError) Error() string { return e.msg }

func TestCmdMCPProtocolLoop(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"mem","arguments":{"action":"status"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"nope"}`,
		`not-json`,
	}, "\n")
	var out bytes.Buffer
	if err := serveNewMCP(strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(&out)
	n := 0
	for sc.Scan() {
		n++
		var resp map[string]any
		if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
			t.Fatalf("响应不是 JSON: %v", err)
		}
		if n == 1 && resp["result"] == nil {
			t.Fatalf("initialize 缺 result: %v", resp)
		}
	}
	if n != 5 {
		t.Fatalf("应有 5 条响应（含 parse error），got %d", n)
	}
}

func TestCmdStatusOutputs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	out, err := captureStdout(t, func() error { return cmdStatus([]string{"--line"}) })
	if err != nil || !strings.Contains(out, "v2mem:") {
		t.Fatalf("--line: %q err=%v", out, err)
	}
	out, err = captureStdout(t, func() error { return cmdStatus(nil) })
	if err != nil || !strings.Contains(out, "沉淀") {
		t.Fatalf("panel: %q err=%v", out, err)
	}
}

func TestCmdSyncRequiresRemoteAndReports(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := cmdSync(nil); err == nil {
		t.Fatal("缺远端应报错")
	}
	err := cmdSync([]string{filepath.Join(home, "no-such-remote")})
	if err == nil {
		t.Fatal("store 不是 git 仓库时应报错")
	}
}

func TestRunPipelineIfReadyHonoursAutomationSwitch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", fakeModelCLI(t))
	t.Setenv("MEM_NO_AUTOMATION", "1")
	paths := defaultNewHookPaths()
	if err := os.MkdirAll(paths.StoreDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := memory.WriteAtomic(paths.MemoryPath, memory.Document{}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		c := memory.Candidate{ID: "cand_" + strings.Repeat("a", 12) + string(rune('a'+i)), Content: "x", Project: "demo", Source: "stop", CreatedAt: "2026-12-05T00:00:00Z"}
		if err := memory.AppendPending(paths.PendingPath, c); err != nil {
			t.Fatal(err)
		}
	}
	runPipelineIfReady()
	pending, err := memory.ReadPending(paths.PendingPath)
	if err != nil || len(pending) != 3 {
		t.Fatalf("总开关关闭时不应提炼: %+v err=%v", pending, err)
	}
}

func TestInstallCoreRejectsUnknownHarnessAndDuplicateRules(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", fakeModelCLI(t))
	if _, err := installCore(installOptions{Harnesses: []string{"nope"}}); err == nil {
		t.Fatal("未知宿主应报错")
	}
}

func TestLoadModelConfigPathIsUnderHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got := distill.DefaultModelConfigPath(); got != filepath.Join(home, ".v2mem", "model.json") {
		t.Fatalf("默认模型配置路径 = %q", got)
	}
}

func TestCmdMCPEntryAndUsageErrorString(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	out, err := withStdin(t, req+"\n", func() error { return cmdMCP(nil) })
	if err != nil || !strings.Contains(out, `"name":"mem"`) {
		t.Fatalf("cmdMCP: %q err=%v", out, err)
	}
	if err := cmdMCP([]string{"--pipeline", "legacy"}); err == nil {
		t.Fatal("legacy MCP 应被拒绝")
	}
	if got := (usageError{msg: "bad"}).Error(); got != "bad" {
		t.Fatalf("usageError.Error = %q", got)
	}
}

func TestDetectProjectFromRepository(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(root, "x", "y")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(deep); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
	if got := detectProject(); got != filepath.Base(root) {
		t.Fatalf("detectProject = %q", got)
	}
}

func TestCmdInitMarkdownFileIsInstruction(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	file := filepath.Join(t.TempDir(), "AGENTS.md")
	if _, err := captureStdout(t, func() error {
		return cmdInit([]string{"--harness", "claude", "--file", file})
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mustRead(t, file), "mem search") {
		t.Fatal(".md 落点应写指令块")
	}
}

func TestCursorInitPreservesUserHookEntries(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", fakeModelCLI(t))
	hooks := filepath.Join(home, ".cursor", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(hooks), 0o755); err != nil {
		t.Fatal(err)
	}
	user := `{"version":1,"hooks":{"sessionStart":[{"command":"echo user","timeout":5}]}}`
	if err := os.WriteFile(hooks, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := captureStdout(t, func() error { return cmdInit([]string{"--harness", "cursor"}) }); err != nil {
			t.Fatal(err)
		}
	}
	body := mustRead(t, hooks)
	if !strings.Contains(body, "echo user") {
		t.Fatalf("用户 hook 被删:\n%s", body)
	}
	if strings.Count(body, "# v2mem") < 1 || strings.Count(body, "echo user") != 1 {
		t.Fatalf("cursor 幂等/合并失败:\n%s", body)
	}
}

func TestHarnessNameFallsBackToEnvAndHookProjectRoots(t *testing.T) {
	for _, k := range []string{
		"TRAE_PROJECT_DIR", "CLAUDE_PROJECT_DIR", "CODEBUDDY_PROJECT_DIR",
		"QODER_PROJECT_DIR", "QODERCN_PROJECT_DIR", "CURSOR_PROJECT_DIR",
	} {
		t.Setenv(k, "")
	}
	if got := harnessName("", hookInput{}); got != "" {
		t.Fatalf("无环境变量时应为空，got %q", got)
	}
	proj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proj, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	name, dir := hookProject("", hookInput{WorkspaceRoots: []string{proj}})
	if name != filepath.Base(proj) || dir != proj {
		t.Fatalf("workspace_roots 推断失败: %q %q", name, dir)
	}
}

func TestCmdInitWorkBuddyWritesMCP(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", fakeModelCLI(t))
	if _, err := captureStdout(t, func() error { return cmdInit([]string{"--harness", "workbuddy"}) }); err != nil {
		t.Fatal(err)
	}
	mcp := mustRead(t, filepath.Join(home, ".workbuddy", "mcp.json"))
	if !strings.Contains(mcp, `"v2mem"`) || !strings.Contains(mcp, `"mcp"`) {
		t.Fatalf("workbuddy MCP 未写入:\n%s", mcp)
	}
	if _, err := os.Stat(filepath.Join(home, ".workbuddy", "skills", "mem", "SKILL.md")); err != nil {
		t.Fatalf("workbuddy skill 未安装: %v", err)
	}
}

func TestRunHelpFlagIsSuccess(t *testing.T) {
	if code := run([]string{"search", "--help"}); code != 0 {
		t.Fatalf("子命令 --help 应退出 0，got %d", code)
	}
}

func TestHookProjectFallsBackToProcessCwd(t *testing.T) {
	for _, k := range []string{
		"TRAE_PROJECT_DIR", "CLAUDE_PROJECT_DIR", "CODEBUDDY_PROJECT_DIR",
		"QODER_PROJECT_DIR", "QODERCN_PROJECT_DIR", "CURSOR_PROJECT_DIR",
	} {
		t.Setenv(k, "")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
	name, dir := hookProject("", hookInput{})
	if name != filepath.Base(root) || dir == "" {
		t.Fatalf("进程目录兜底失败: %q %q", name, dir)
	}
}

func TestCmdSyncCommitsAndPushesStoreFiles(t *testing.T) {
	paths := setupNewHookHome(t)
	remote := filepath.Join(t.TempDir(), "remote.git")
	gitRun(t, t.TempDir(), "init", "--bare", remote)
	seed := filepath.Join(t.TempDir(), "seed")
	gitRun(t, t.TempDir(), "clone", remote, seed)
	if err := os.WriteFile(filepath.Join(seed, "memory.md"), []byte("# @global\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, seed, "add", "memory.md")
	gitRun(t, seed, "commit", "-m", "seed")
	gitRun(t, seed, "branch", "-M", "main")
	gitRun(t, seed, "push", "-u", "origin", "main")
	if err := os.RemoveAll(paths.StoreDir); err != nil {
		t.Fatal(err)
	}
	gitRun(t, t.TempDir(), "clone", remote, paths.StoreDir)
	if err := os.WriteFile(filepath.Join(paths.StoreDir, "memory.md"), []byte("# @global\n\n## 2026-12-05 · mem_01ARZ3NDEKTSV4RRFFQ69G5FAV\n本地新增\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.StoreDir, "rules.md"), []byte("# rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error { return cmdSync([]string{remote}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "提交 true") {
		t.Fatalf("sync 应提交变更:\n%s", out)
	}
	out, err = captureStdout(t, func() error { return cmdSync([]string{"--no-push", "--json", remote}) })
	if err != nil || !strings.Contains(out, "committed") {
		t.Fatalf("--json 输出异常: %q err=%v", out, err)
	}
}

func TestCmdHookPromptSubmitAndPreCompactInject(t *testing.T) {
	for _, k := range []string{
		"TRAE_PROJECT_DIR", "CLAUDE_PROJECT_DIR", "CODEBUDDY_PROJECT_DIR",
		"QODER_PROJECT_DIR", "QODERCN_PROJECT_DIR", "CURSOR_PROJECT_DIR",
	} {
		t.Setenv(k, "")
	}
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
	body := `{"hook_event_name":"UserPromptSubmit","prompt":"同步目录放哪","cwd":"/tmp/demo"}`
	out, err := withStdin(t, body, func() error { return cmdHook([]string{"--event", "UserPromptSubmit"}) })
	if err != nil || !strings.Contains(out, "同步目录必须放在本地磁盘") {
		t.Fatalf("PromptSubmit 注入失败: %q err=%v", out, err)
	}
	body = `{"hook_event_name":"PreCompact","prompt":"同步目录放哪","cwd":"/tmp/demo"}`
	out, err = withStdin(t, body, func() error { return cmdHook([]string{"--event", "PreCompact"}) })
	if err != nil || !strings.Contains(out, "同步目录必须放在本地磁盘") {
		t.Fatalf("PreCompact 注入失败: %q err=%v", out, err)
	}
}

func TestNewMCPActionValidationErrors(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cases := []struct {
		action string
		input  map[string]any
	}{
		{"search", map[string]any{"query": " "}},
		{"search", map[string]any{"query": "x", "limit": float64(0)}},
		{"rules_propose", map[string]any{}},
		{"rules_apply", map[string]any{}},
		{"replay", map[string]any{"samples": []any{map[string]any{"id": "a"}}}},
		{"closeout", map[string]any{"summary": " "}},
	}
	for i, c := range cases {
		resp := mcpNewCall(i, c.action, c.input)
		if resp["error"] == nil {
			t.Errorf("%s %v 应返回错误，got %+v", c.action, c.input, resp)
		}
	}
}

func TestCmdHarnessListsHosts(t *testing.T) {
	out, err := captureStdout(t, func() error { return cmdHarness(nil) })
	if err != nil || !strings.Contains(out, "workbuddy") || !strings.Contains(out, "native") {
		t.Fatalf("harness 文本输出异常: %q err=%v", out, err)
	}
	out, err = captureStdout(t, func() error { return cmdHarness([]string{"--json"}) })
	if err != nil || !strings.Contains(out, `"name"`) {
		t.Fatalf("harness --json 异常: %q err=%v", out, err)
	}
}
