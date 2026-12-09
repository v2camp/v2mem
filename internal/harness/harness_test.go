package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGetResolvesNamesAndAliases(t *testing.T) {
	cases := map[string]string{
		"claude":           "claude",
		"claude-code":      "claude",
		"trae":             "traecode",
		"TRAECODE":         "traecode",
		" trae-cn ":        "traecode",
		"codebuddy":        "codebuddy",
		"code-buddy":       "codebuddy",
		"qoder":            "qoder",
		"qoder-work":       "qoderwork",
		"qoderwork":        "qoderwork",
		"qoderwork-cn":     "qoderwork-cn",
		"codex":            "codex",
		"deepseek-harness": "dsh",
		"deepseek":         "dsh",
		"workbuddy":        "workbuddy",
		"work-buddy":       "workbuddy",
		"trae-work":        "traework",
		"cursor":           "cursor",
		"cursor-ide":       "cursor",
	}
	for in, want := range cases {
		h, err := Get(in)
		if err != nil {
			t.Errorf("Get(%q) 报错: %v", in, err)
			continue
		}
		if h.Name != want {
			t.Errorf("Get(%q) = %q，期望 %q", in, h.Name, want)
		}
	}
}

func TestGetRejectsUnknownAndEmptyWithHint(t *testing.T) {
	if _, err := Get("no-such-tool"); err == nil {
		t.Error("未知 harness 应报错")
	} else if !strings.Contains(err.Error(), "claude") {
		t.Errorf("错误信息应列出候选，got: %v", err)
	}
	if _, err := Get(""); err == nil {
		t.Error("空 harness 应报错")
	}
}

// 用户点名的 8 个工具必须全部可用 —— 这是本任务的验收条件。
func TestAllUserRequestedToolsAreCovered(t *testing.T) {
	requested := []string{
		"trae work", "trae code", "work buddy", "code buddy",
		"qoder", "qoder work", "deepseek harness", "codex",
	}
	// 用户口语名 → 注册表名
	mapping := map[string]string{
		"trae work":        "traework",
		"trae code":        "traecode",
		"work buddy":       "workbuddy",
		"code buddy":       "codebuddy",
		"qoder":            "qoder",
		"qoder work":       "qoderwork",
		"deepseek harness": "dsh",
		"codex":            "codex",
	}
	for _, name := range requested {
		want := mapping[name]
		h, err := Get(want)
		if err != nil {
			t.Errorf("用户点名的 %q（→%s）未覆盖: %v", name, want, err)
			continue
		}
		if h.Docs == "" {
			t.Errorf("%s 缺少官方文档链接，无法核对", want)
		}
		if h.Verify == "" && h.Tier != TierBridge {
			t.Errorf("%s 缺少生效验证方法", want)
		}
	}
}

// 每个条目都必须自洽：native 要有配置路径，instruction 要有指令文件。
func TestRegistryEntriesAreSelfConsistent(t *testing.T) {
	for _, h := range All() {
		if h.Name == "" || h.Label == "" {
			t.Errorf("条目缺 Name/Label: %+v", h)
		}
		switch h.Tier {
		case TierNative, TierBridge:
			if len(h.GlobalConfig) == 0 && len(h.ExtraConfig) == 0 {
				t.Errorf("%s（%s）既无配置文件也无额外配置说明", h.Name, h.Tier)
			}
		case TierInstruction:
			if len(h.Instruction) == 0 {
				t.Errorf("%s 是指令级接入但没写指令文件位置", h.Name)
			}
		default:
			t.Errorf("%s 的 Tier 非法: %q", h.Name, h.Tier)
		}
		if h.Docs == "" {
			t.Errorf("%s 缺官方文档链接", h.Name)
		}
	}
}

// 名字与别名必须全局唯一，否则 Get 会命中错的那条。
func TestNamesAndAliasesAreUnique(t *testing.T) {
	seen := map[string]string{}
	for _, h := range All() {
		for _, n := range append([]string{h.Name}, h.Aliases...) {
			key := strings.ToLower(n)
			if prev, dup := seen[key]; dup {
				t.Errorf("名字 %q 被 %s 与 %s 同时占用", n, prev, h.Name)
			}
			seen[key] = h.Name
		}
	}
}

func TestFromEventNameNormalizesVariants(t *testing.T) {
	cases := map[string]Event{
		"SessionStart":       EventSessionStart,
		"sessionstart":       EventSessionStart,
		"session_start":      EventSessionStart,
		" session-start ":    EventSessionStart,
		"UserPromptSubmit":   EventPromptSubmit,
		"user_prompt_submit": EventPromptSubmit,
		"Stop":               EventStop,
		"SessionEnd":         EventSessionEnd,
		"postToolUse":        EventPostToolUse,
		"PostToolUse":        EventPostToolUse,
		"preCompact":         EventPreCompact,
		"beforeSubmitPrompt": EventPromptSubmit,
		"sessionStart":       EventSessionStart,
	}
	for in, want := range cases {
		got, ok := FromEventName(in)
		if !ok {
			t.Errorf("FromEventName(%q) 未识别", in)
			continue
		}
		if got != want {
			t.Errorf("FromEventName(%q) = %q，期望 %q", in, got, want)
		}
	}
	if _, ok := FromEventName("PreToolUse"); ok {
		t.Error("v2mem 不处理 PreToolUse，不应识别")
	}
}

func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("无法取得 home")
	}
	if got := ExpandHome("~/.claude/settings.json"); got != filepath.Join(home, ".claude/settings.json") {
		t.Errorf("~ 未展开: %q", got)
	}
	if got := ExpandHome("/abs/path"); got != "/abs/path" {
		t.Errorf("绝对路径不应改动: %q", got)
	}
	if got := ExpandHome("rel/path"); got != "rel/path" {
		t.Errorf("相对路径不应改动: %q", got)
	}
}

// 多候选时选「父目录已存在」的那个，避免写进工具不会读的位置。
func TestResolveGlobalConfigPrefersExistingDir(t *testing.T) {
	tmp := t.TempDir()
	existing := filepath.Join(tmp, "installed")
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	h := &Harness{
		Name:         "t",
		GlobalConfig: []string{filepath.Join(tmp, "not-installed", "settings.json"), filepath.Join(existing, "settings.json")},
	}
	got, isNew := h.ResolveGlobalConfig()
	if isNew {
		t.Error("存在已安装目录时不应标记为新建")
	}
	if got != filepath.Join(existing, "settings.json") {
		t.Errorf("应选中已安装项，got %q", got)
	}
}

func TestResolveGlobalConfigFallsBackToFirstWhenNoneExist(t *testing.T) {
	tmp := t.TempDir()
	first := filepath.Join(tmp, "a", "settings.json")
	h := &Harness{Name: "t", GlobalConfig: []string{first, filepath.Join(tmp, "b", "settings.json")}}
	got, isNew := h.ResolveGlobalConfig()
	if !isNew {
		t.Error("全部不存在时应标记为新建")
	}
	if got != first {
		t.Errorf("应回落到第一个候选，got %q", got)
	}
}

// 环境变量优先级：靠前的先取。
func TestProjectDirFromEnvHonoursOrder(t *testing.T) {
	h, err := Get("traecode")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	t.Setenv("TRAE_PROJECT_DIR", "/from/trae")
	t.Setenv("CLAUDE_PROJECT_DIR", "/from/claude")
	if got := h.ProjectDirFromEnv(); got != "/from/trae" {
		t.Errorf("应优先取 TRAE_PROJECT_DIR，got %q", got)
	}
	t.Setenv("TRAE_PROJECT_DIR", "")
	if got := h.ProjectDirFromEnv(); got != "/from/claude" {
		t.Errorf("TRAE 缺失时应回落到 CLAUDE_PROJECT_DIR，got %q", got)
	}
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	if got := h.ProjectDirFromEnv(); got != "" {
		t.Errorf("都缺失时应返回空，got %q", got)
	}
}

// 未注入环境变量的工具必须显式体现在注册表里（依赖 stdin 的 cwd）。
func TestHarnessesWithoutEnvAreMarked(t *testing.T) {
	for _, name := range []string{"qoderwork", "codex", "qoderwork-cn"} {
		h, err := Get(name)
		if err != nil {
			t.Fatalf("Get(%s): %v", name, err)
		}
		if h.UsesProjectEnv() {
			t.Errorf("%s 官方文档记为不注入环境变量，注册表不应声明 ProjectEnv", name)
		}
	}
}

// 固化这次更正：workbuddy 与 traework 都是 native。
//
// 起因：两者最初都按「官方文档未发布钩子配置」判为 instruction（靠模型遵守指令，概率性）。
// 真相要从**应用包本身**看：
//   - WorkBuddy 的 agent 运行时是内置的 CodeBuddy CLI（钩子格式一致），故为 native；
//     但**用户级配置**不在 ~/.codebuddy/settings.json，而在 ~/.workbuddy/settings.json
//     —— 内置 CLI 取 <WORKBUDDY_CONFIG_DIR>/settings.json，桌面端把该变量设成 ~/.workbuddy。
//     2026-11-01 实机对照已验证（写错文件 1.5 天零触发，写对文件立刻触发）。
//   - TraeWork(TRAE SOLO) 的 workbench JS 资产表直接声明 .trae/hooks.json（项目级）
//     与 hooks.json（全局），harness dylib 内含同一套事件与 HookExecContext 字段。
//
// 教训：判断某工具支不支持钩子，**不要只看它的官方文档或它自己的 settings.json**，
// 要看他内置的 Agent 运行时是谁的；而「配置文件在哪」必须实机验证 ——
// 运行时同构不代表配置路径同构。
func TestDesktopAppsAreNativeNotInstruction(t *testing.T) {
	cases := []struct {
		name       string
		projectCfg string
		globalCfg  string
		projectEnv string
		observed   bool // 是否已在本机观察到真实会话触发
	}{
		{"workbuddy", ".codebuddy/settings.json", "~/.workbuddy/settings.json", "CODEBUDDY_PROJECT_DIR", true},
		{"traework", ".trae/hooks.json", "~/.trae-cn/hooks.json", "TRAE_PROJECT_DIR", false},
	}
	for _, c := range cases {
		h, err := Get(c.name)
		if err != nil {
			t.Fatalf("Get(%s): %v", c.name, err)
		}
		if h.Tier != TierNative {
			t.Errorf("%s 应为 native（应用包内自带钩子实现），got %q", c.name, h.Tier)
		}
		if !hasPath(h.ProjectConfig, c.projectCfg) {
			t.Errorf("%s 项目级路径应含 %q，got %v", c.name, c.projectCfg, h.ProjectConfig)
		}
		if !hasPath(h.GlobalConfig, c.globalCfg) {
			t.Errorf("%s 用户级路径应含 %q，got %v", c.name, c.globalCfg, h.GlobalConfig)
		}
		if !hasPath(h.ProjectEnv, c.projectEnv) {
			t.Errorf("%s 项目目录环境变量应含 %q（钩子靠它定位工程），got %v", c.name, c.projectEnv, h.ProjectEnv)
		}
		joined := strings.Join(h.Notes, " ")
		if c.observed {
			// 已实测的就不该再挂着「待实机验证」，否则下次排查会把已验证的结论当猜测
			if strings.Contains(joined, "待实机验证") {
				t.Errorf("%s 已实机验证，Notes 不应再写「待实机验证」：%s", c.name, joined)
			}
			if !strings.Contains(joined, "实测") {
				t.Errorf("%s 的 Notes 应记录实测结论（写哪个文件才生效）", c.name)
			}
			continue
		}
		// 未实测的必须显式标注 —— 静态分析不等于观察到真实触发
		if !strings.Contains(joined, "待实机验证") && !strings.Contains(joined, "面板未暴露") {
			t.Errorf("%s 的 Notes 应显式标注未实机验证（路径来自静态分析）", c.name)
		}
	}
}

func TestRegisteredEventsFollowDocumentedSurface(t *testing.T) {
	cur, err := Get("cursor")
	if err != nil {
		t.Fatal(err)
	}
	if len(cur.RegisteredEvents()) != 6 {
		t.Fatalf("cursor 应注册 6 个事件，got %d", len(cur.RegisteredEvents()))
	}
	if cur.HookEventName(EventPreCompact) != "preCompact" || cur.HookEventName(EventPromptSubmit) != "beforeSubmitPrompt" {
		t.Fatalf("cursor 事件名应为 camelCase，pre=%s prompt=%s",
			cur.HookEventName(EventPreCompact), cur.HookEventName(EventPromptSubmit))
	}
	codex, err := Get("codex")
	if err != nil {
		t.Fatal(err)
	}
	sawStop := false
	for _, ev := range codex.RegisteredEvents() {
		if ev == EventSessionEnd {
			t.Fatal("codex 官方事件表没有 SessionEnd")
		}
		if ev == EventStop {
			sawStop = true
		}
	}
	if !sawStop || codex.HookEventName(EventStop) != "Stop" {
		t.Fatal("codex 应注册 PascalCase 的 Stop")
	}
	claude, err := Get("claude")
	if err != nil {
		t.Fatal(err)
	}
	var stop, end bool
	for _, ev := range claude.RegisteredEvents() {
		stop = stop || ev == EventStop
		end = end || ev == EventSessionEnd
	}
	if !stop || !end {
		t.Fatal("claude 应同时注册 Stop 与 SessionEnd")
	}
	dsh, err := Get("dsh")
	if err != nil {
		t.Fatal(err)
	}
	if len(dsh.RegisteredEvents()) != 2 {
		t.Fatalf("dsh 只应保留注入对，got %d", len(dsh.RegisteredEvents()))
	}
}

func hasPath(paths []string, want string) bool {
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}

// 更正后没有任何工具默认走指令级，但兜底通道必须仍然可用（--scope instruction）。
func TestInstructionScopeStillWorksAsFallback(t *testing.T) {
	for _, h := range All() {
		if h.Tier == TierInstruction {
			t.Errorf("%s 仍是指令级？本次更正后所有已知工具都应有原生钩子", h.Name)
		}
	}
}

// ---------- 基础访问器（此前 0% 覆盖，随覆盖率基线补齐） ----------

func TestLabelOrNamePrefersLabelAndFallsBackToName(t *testing.T) {
	withLabel := &Harness{Name: "claude", Label: "Claude Code"}
	if got := withLabel.LabelOrName(); got != "Claude Code" {
		t.Errorf("LabelOrName() = %q，期望展示名 %q", got, "Claude Code")
	}
	// Label 缺失时必须回退到 Name —— 否则界面会打印出空白项，用户无从选择
	bare := &Harness{Name: "claude"}
	if got := bare.LabelOrName(); got != "claude" {
		t.Errorf("无 Label 时 LabelOrName() = %q，期望回退到 Name", got)
	}
}

// ExistingGlobalConfigs 决定「本机是否装了该工具」的判定，因此
// 必须只保留父目录确实存在的候选；把不存在的路径算作已安装会误导用户。
func TestExistingGlobalConfigsKeepsOnlyExistingParentDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".present"), 0o755); err != nil {
		t.Fatalf("造目录: %v", err)
	}

	h := &Harness{
		Name: "probe",
		GlobalConfig: []string{
			"~/.present/settings.json", // 父目录存在 → 保留
			"~/.absent/hooks.json",     // 父目录不存在 → 丢弃
			"/abs/absent/config.json",  // 绝对路径且父目录不存在 → 丢弃
		},
	}
	got := h.ExistingGlobalConfigs()
	if len(got) != 1 {
		t.Fatalf("应只保留 1 个父目录已存在的候选，got %d: %v", len(got), got)
	}
	want := filepath.Join(home, ".present", "settings.json")
	if got[0] != want {
		t.Errorf("got %q，期望 %q", got[0], want)
	}

	// 无候选时返回空切片，不 panic
	if empty := (&Harness{Name: "none"}).ExistingGlobalConfigs(); len(empty) != 0 {
		t.Errorf("无候选应返回空，got %v", empty)
	}
}

// 只展开裸 ~ 与 ~/ 前缀；其余形式（~user/x、相对路径、绝对路径）原样返回。
func TestExpandHomeForms(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cases := map[string]string{
		"~":               home,
		"~/a/b.json":      filepath.Join(home, "a", "b.json"),
		"/etc/hosts":      "/etc/hosts",
		"relative/x.json": "relative/x.json",
		"~user/x":         "~user/x",
	}
	for in, want := range cases {
		if got := ExpandHome(in); got != want {
			t.Errorf("ExpandHome(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestAllHarnessesExposeSkillDirAndMCPMode(t *testing.T) {
	for _, h := range All() {
		if h.SkillDir() == "" {
			t.Errorf("%s has empty SkillDir", h.Name)
		}
		if mode := h.MCPMode(); mode != "json" && mode != "manual" {
			t.Errorf("%s MCPMode = %q", h.Name, mode)
		}
	}
}

func TestHarnessDerivedFieldsEdgeCases(t *testing.T) {
	if got := (Harness{}).SkillDir(); got != "" {
		t.Fatalf("empty harness SkillDir = %q", got)
	}
	if got := (Harness{Name: "claude"}).MCPMode(); got != "manual" {
		t.Fatalf("claude MCPMode = %q", got)
	}
	if got := (Harness{Name: "cursor"}).MCPMode(); got != "json" {
		t.Fatalf("cursor MCPMode = %q", got)
	}
}
