package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/v2camp/v2mem/internal/harness"
)

const (
	defaultHookLimit = 3
	// defaultHookBudget 是注入内容的字符预算。取 1200 是权衡：
	// 约 400 个汉字，够放 3 条相关记忆与反思指令。
	defaultHookBudget = 1200
)

// hookInput 是各 harness 经 stdin 传来的 JSON。
// 字段取自多家官方文档的公共交集，未列出的字段一律忽略。
type hookInput struct {
	EventName      string          `json:"hook_event_name"`
	Cwd            string          `json:"cwd"`
	Prompt         string          `json:"prompt"`
	Source         string          `json:"source"`
	SessionID      string          `json:"session_id"`
	ConversationID string          `json:"conversation_id"`
	WorkspaceRoots []string        `json:"workspace_roots"`
	ToolName       string          `json:"tool_name"`
	ToolUseID      string          `json:"tool_use_id"`
	EventID        string          `json:"event_id"`
	Channel        string          `json:"channel"`
	ToolInput      json.RawMessage `json:"tool_input"`
	ToolOutput     json.RawMessage `json:"tool_output"`
	TranscriptPath string          `json:"transcript_path"`
	Status         string          `json:"status"`
	Reason         string          `json:"reason"`

	// Trae 的 Stop / SessionEnd 把最终回复放在这两个字段。
	LastAssistantMessage string `json:"last_assistant_message"`
	TextContent          string `json:"text_content"`
}

// sessionID 优先用 session_id，Cursor 有时只给 conversation_id。
func (in hookInput) sessionID() string {
	if s := strings.TrimSpace(in.SessionID); s != "" {
		return s
	}
	return strings.TrimSpace(in.ConversationID)
}

// cmdHook 是宿主钩子入口。纪律：**永不阻断宿主** ——
// 解析失败、模型不可用、索引损坏都只写 stderr，进程仍以 0 退出。
func cmdHook(args []string) error {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	eventFlag := fs.String("event", "", "事件名；默认从 stdin 的 hook_event_name 推断")
	harnessFlag := fs.String("harness", "", "harness 名；决定项目目录取自哪个环境变量")
	maxChars := fs.Int("max-chars", defaultHookBudget, "注入内容的字符预算")
	pipelineName := fs.String("pipeline", "new", "固定为 new；legacy 已删除")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, "v2mem hook: 参数解析失败，已静默放过:", err)
		return nil
	}
	if *pipelineName != "new" {
		fmt.Fprintln(os.Stderr, "v2mem hook: legacy 管线已删除，请移除 --pipeline legacy")
		return nil
	}

	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		fmt.Fprintln(os.Stderr, "v2mem hook: 读取 stdin 失败，已按空输入继续:", err)
		raw = nil
	}
	var in hookInput
	if len(raw) > 0 {
		// 解析失败按空输入处理：有的 harness 可能不传 stdin
		_ = json.Unmarshal(raw, &in)
	}

	event, ok := resolveHookEvent(*eventFlag, in.EventName)
	if !ok {
		// 我们不处理的事件（如 PreToolUse）保持完全静默
		return nil
	}

	project, dir := hookProject(*harnessFlag, in)
	if dir != "" {
		fmt.Fprintf(os.Stderr, "v2mem hook: event=%s project=%q dir=%s\n", event, project, dir)
	}

	out, err := handleNewHook(in, event, project, *maxChars)
	if err != nil {
		fmt.Fprintln(os.Stderr, "v2mem hook: 管线失败，已放过:", err)
		return nil
	}
	if isNewCaptureEvent(event) || event == harness.EventSessionStart {
		runPipelineIfReady()
	}
	if out != "" {
		fmt.Println(out)
	}
	return nil
}

func harnessName(flagVal string, in hookInput) string {
	if v := strings.TrimSpace(flagVal); v != "" {
		if h, err := harness.Get(v); err == nil {
			return h.Name
		}
		return v
	}
	for _, h := range harness.All() {
		if h.ProjectDirFromEnv() != "" {
			return h.Name
		}
	}
	return ""
}

// resolveHookEvent 依次尝试显式参数与 stdin 字段，容忍写法差异。
func resolveHookEvent(flagVal, stdinVal string) (harness.Event, bool) {
	for _, cand := range []string{flagVal, stdinVal} {
		if strings.TrimSpace(cand) == "" {
			continue
		}
		if ev, ok := harness.FromEventName(cand); ok {
			return ev, true
		}
	}
	return "", false
}

// hookProject 推断当前工程。
//
// 优先级：指定 harness 注入的环境变量 → stdin 的 cwd → workspace_roots → 进程工作目录。
// 指定了 harness 就只用它的环境变量，不再兜到别家 —— 否则在 Trae 里启动的终端
// 会把 CLAUDE_PROJECT_DIR 带到 QoderWork 的钩子里，工程判断就错了。
func hookProject(harnessName string, in hookInput) (name, dir string) {
	if strings.TrimSpace(harnessName) != "" {
		if h, err := harness.Get(harnessName); err == nil {
			if d := h.ProjectDirFromEnv(); d != "" {
				return detectProjectAt(d), d
			}
		}
	} else {
		for _, h := range harness.All() {
			if d := h.ProjectDirFromEnv(); d != "" {
				return detectProjectAt(d), d
			}
		}
	}

	if d := strings.TrimSpace(in.Cwd); d != "" {
		return detectProjectAt(d), d
	}
	for _, d := range in.WorkspaceRoots {
		if strings.TrimSpace(d) != "" {
			return detectProjectAt(d), d
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", ""
	}
	return detectProjectAt(wd), wd
}

// automationDisabled 是总开关：MEM_NO_AUTOMATION=1 时停止自动写侧，
// 但显式 closeout 仍可写入（用户明确要求记录）。
func automationDisabled() bool {
	return strings.TrimSpace(os.Getenv("MEM_NO_AUTOMATION")) == "1"
}
