package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/rules"
)

func mcpNewCall(id any, action string, input map[string]any) map[string]any {
	return newMCPDispatch(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": "mem", "arguments": map[string]any{"action": action, "input": input}},
	})
}

func mcpToolJSON(t *testing.T, resp map[string]any) string {
	t.Helper()
	if resp["error"] != nil {
		t.Fatalf("mcp error: %+v", resp)
	}
	result, _ := resp["result"].(map[string]any)
	content, _ := result["content"].([]map[string]any)
	if len(content) == 0 {
		t.Fatalf("missing content: %+v", resp)
	}
	return content[0]["text"].(string)
}

func TestNewMCPToolsListHasSingleMemTool(t *testing.T) {
	resp := newMCPDispatch(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	result := resp["result"].(map[string]any)
	tools := result["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %+v", tools)
	}
	tool := tools[0].(map[string]any)
	if tool["name"] != "mem" {
		t.Fatalf("tool name = %v", tool["name"])
	}
}

func TestNewMCPActionsSearchEvictionCloseoutStatus(t *testing.T) {
	paths := setupNewHookHome(t)
	if err := memory.WriteAtomic(paths.MemoryPath, memory.Document{Entries: []memory.Entry{{
		ID: "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV", Project: "demo", Date: "2026-12-05", Content: "数据库不放进同步目录",
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := index.Rebuild(paths.MemoryPath, paths.IndexPath); err != nil {
		t.Fatal(err)
	}
	if err := memory.AppendEviction(paths.EvictionPath, memory.EvictionRecord{
		ID: "ev1", Content: "淘汰样本", Reason: memory.EvictionLowValue, Project: "demo", CreatedAt: "2026-12-05T00:00:00Z", Source: "test",
	}); err != nil {
		t.Fatal(err)
	}
	searchJSON := mcpToolJSON(t, mcpNewCall(2, "search", map[string]any{"query": "同步目录", "project": "demo", "scope": "current"}))
	if !strings.Contains(searchJSON, "数据库不放进同步目录") {
		t.Fatalf("search result: %s", searchJSON)
	}
	evictionJSON := mcpToolJSON(t, mcpNewCall(3, "eviction", map[string]any{"project": "demo"}))
	if !strings.Contains(evictionJSON, "淘汰样本") {
		t.Fatalf("eviction result: %s", evictionJSON)
	}
	closeoutJSON := mcpToolJSON(t, mcpNewCall(4, "closeout", map[string]any{"summary": "MCP 收尾", "project": "demo"}))
	if !strings.Contains(closeoutJSON, "queued") {
		t.Fatalf("closeout result: %s", closeoutJSON)
	}
	statusJSON := mcpToolJSON(t, mcpNewCall(5, "status", nil))
	if !strings.Contains(statusJSON, "captured") {
		t.Fatalf("status result: %s", statusJSON)
	}
}

func TestNewMCPRulesProposeAndApply(t *testing.T) {
	paths := setupNewHookHome(t)
	request := `{"add":[{"scope":"*","text":"不要记录临时路径"}]}`
	proposed := mcpToolJSON(t, mcpNewCall(6, "rules_propose", map[string]any{"request": request}))
	var patch rules.Patch
	if err := json.Unmarshal([]byte(proposed), &patch); err != nil || len(patch.Add) != 1 {
		t.Fatalf("patch: %s err=%v", proposed, err)
	}
	applied := mcpToolJSON(t, mcpNewCall(7, "rules_apply", map[string]any{"request": request}))
	if !strings.Contains(applied, "applied") {
		t.Fatalf("apply result: %s", applied)
	}
	loaded, err := rules.Load(paths.RulesPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, rule := range loaded {
		if rule.Text == "不要记录临时路径" {
			found = true
		}
	}
	if !found {
		t.Fatalf("rule not applied: %+v", loaded)
	}
}

func TestNewMCPReplayUsesSelectedSamples(t *testing.T) {
	paths := setupNewHookHome(t)
	request := `{"add":[{"scope":"*","text":"drop:临时路径"}]}`
	current, err := rules.Load(paths.RulesPath)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := rules.ProposePatch(current, request)
	if err != nil {
		t.Fatal(err)
	}
	if err := rules.ApplyPatch(paths.RulesPath, patch); err != nil {
		t.Fatal(err)
	}
	samples := []any{
		map[string]any{"id": "p1", "text": "持久结论", "should_keep": true},
		map[string]any{"id": "n1", "text": "临时路径", "should_keep": false},
		map[string]any{"id": "p2", "text": "临时路径", "should_keep": true},
	}
	out := mcpToolJSON(t, mcpNewCall(10, "replay", map[string]any{"samples": samples}))
	if !strings.Contains(out, `"rescued":["p1"]`) || !strings.Contains(out, `"false_rejects":["p2"]`) {
		t.Fatalf("replay report: %s", out)
	}
}

func TestNewMCPMemoryApplyModifiesMemory(t *testing.T) {
	paths, first, _ := seedMemoryApply(t)
	out := mcpToolJSON(t, mcpNewCall(11, "memory_apply", map[string]any{
		"modify": []any{map[string]any{"id": first, "content": "MCP 修改后的结论"}},
	}))
	if !strings.Contains(out, "modified") {
		t.Fatalf("memory_apply result: %s", out)
	}
	doc, err := memory.Parse(paths.MemoryPath)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Entries[0].Content != "MCP 修改后的结论" {
		t.Fatalf("memory not modified: %+v", doc.Entries[0])
	}
}

func TestNewMCPRejectsUnknownActionAndBadTool(t *testing.T) {
	resp := mcpNewCall(8, "bogus", nil)
	if resp["error"] == nil {
		t.Fatalf("unknown action must fail: %+v", resp)
	}
	resp = newMCPDispatch(map[string]any{
		"jsonrpc": "2.0", "id": 9, "method": "tools/call",
		"params": map[string]any{"name": "other", "arguments": map[string]any{}},
	})
	if resp["error"] == nil {
		t.Fatalf("unknown tool must fail: %+v", resp)
	}
}
