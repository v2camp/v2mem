package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/rules"
)

var newMCPTool = map[string]any{
	"name":        "mem",
	"description": "v2mem 唯一工具。按 action 检索记忆、查看淘汰区、提案/应用规则、回放规则、更新记忆、声明 closeout 或读取状态。",
	"inputSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type": "string",
				"enum": []string{"closeout", "search", "eviction", "rules_propose", "rules_apply", "replay", "memory_apply", "status"},
			},
			"input": map[string]any{"type": "object", "description": "按 action 变化的参数"},
		},
		"required": []string{"action"},
	},
}

func serveNewMCP(in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(out)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req map[string]any
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}})
			continue
		}
		resp := newMCPDispatch(req)
		if resp != nil {
			if err := enc.Encode(resp); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

func newMCPDispatch(req map[string]any) map[string]any {
	id := req["id"]
	method, _ := req["method"].(string)
	switch method {
	case "initialize":
		return mcpResult(id, map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "v2mem", "version": mcpVersion},
		})
	case "notifications/initialized":
		return nil
	case "ping":
		return mcpResult(id, map[string]any{})
	case "tools/list":
		return mcpResult(id, map[string]any{"tools": []any{newMCPTool}})
	case "tools/call":
		params, _ := req["params"].(map[string]any)
		name, _ := params["name"].(string)
		if name != "mem" {
			return mcpError(id, -32602, "unknown tool: "+name)
		}
		args, _ := params["arguments"].(map[string]any)
		return newMCPCall(id, args)
	default:
		return mcpError(id, -32601, "unknown method: "+method)
	}
}

func newMCPCall(id any, args map[string]any) map[string]any {
	action, _ := args["action"].(string)
	input, _ := args["input"].(map[string]any)
	if input == nil {
		input = args
	}
	switch action {
	case "search":
		return newMCPActionSearch(id, input)
	case "eviction":
		return newMCPActionEviction(id, input)
	case "rules_propose":
		return newMCPActionRulesPropose(id, input)
	case "rules_apply":
		return newMCPActionRulesApply(id, input)
	case "closeout":
		return newMCPActionCloseout(id, input)
	case "status":
		s, err := StatusSnapshot()
		if err != nil {
			return mcpError(id, -32603, "status 失败: "+err.Error())
		}
		return toolResult(id, s, false)
	case "replay":
		return newMCPActionReplay(id, input)
	case "memory_apply":
		report, err := applyMemoryPatch(input)
		if err != nil {
			return mcpError(id, -32603, "memory_apply 失败: "+err.Error())
		}
		return toolResult(id, report, false)
	default:
		return mcpError(id, -32602, fmt.Sprintf("unknown action: %q", action))
	}
}

func newMCPActionSearch(id any, input map[string]any) map[string]any {
	query, _ := input["query"].(string)
	if strings.TrimSpace(query) == "" {
		return mcpError(id, -32602, "search 需要非空的 query")
	}
	limit := mcpInt(input, "limit", 10)
	if limit <= 0 {
		return mcpError(id, -32602, "limit 应为正数")
	}
	scope, _ := input["scope"].(string)
	if scope == "" {
		scope = "all"
	}
	project, _ := input["project"].(string)
	paths := defaultNewHookPaths()
	if _, err := os.Stat(paths.IndexPath); errors.Is(err, fs.ErrNotExist) {
		return toolResult(id, []any{}, false)
	} else if err != nil {
		return mcpError(id, -32603, "search 失败: "+err.Error())
	}
	idx, err := index.Open(paths.IndexPath)
	if err != nil {
		return mcpError(id, -32603, "search 失败: "+err.Error())
	}
	defer idx.Close()
	hits, err := idx.Search(query, index.SearchOptions{Project: project, Scope: scope, Limit: limit})
	if err != nil {
		return mcpError(id, -32603, "search 失败: "+err.Error())
	}
	return toolResult(id, hits, false)
}

func newMCPActionEviction(id any, input map[string]any) map[string]any {
	paths := defaultNewHookPaths()
	recordProject, _ := input["project"].(string)
	reason, _ := input["reason"].(string)
	records, err := memory.ListEviction(paths.EvictionPath, memory.EvictionFilter{Project: recordProject, Reason: reason})
	if err != nil {
		return mcpError(id, -32603, "eviction 失败: "+err.Error())
	}
	limit := mcpInt(input, "limit", 50)
	if limit > 0 && len(records) > limit {
		records = records[:limit]
	}
	return toolResult(id, records, false)
}

func newMCPActionRulesPropose(id any, input map[string]any) map[string]any {
	request, _ := input["request"].(string)
	if strings.TrimSpace(request) == "" {
		return mcpError(id, -32602, "rules_propose 需要非空的 request")
	}
	paths := defaultNewHookPaths()
	current, err := rules.Load(paths.RulesPath)
	if errors.Is(err, fs.ErrNotExist) {
		current = nil
	} else if err != nil {
		return mcpError(id, -32603, "rules_propose 失败: "+err.Error())
	}
	patch, err := rules.ProposePatch(current, request)
	if err != nil {
		return mcpError(id, -32602, err.Error())
	}
	return toolResult(id, patch, false)
}

func newMCPActionRulesApply(id any, input map[string]any) map[string]any {
	request, _ := input["request"].(string)
	if strings.TrimSpace(request) == "" {
		return mcpError(id, -32602, "rules_apply 需要非空的 request")
	}
	paths := defaultNewHookPaths()
	current, err := rules.Load(paths.RulesPath)
	if errors.Is(err, fs.ErrNotExist) {
		current = nil
	} else if err != nil {
		return mcpError(id, -32603, "rules_apply 失败: "+err.Error())
	}
	patch, err := rules.ProposePatch(current, request)
	if err != nil {
		return mcpError(id, -32602, err.Error())
	}
	if err := rules.ApplyPatch(paths.RulesPath, patch); err != nil {
		return mcpError(id, -32603, "rules_apply 失败: "+err.Error())
	}
	return toolResult(id, map[string]any{"applied": true}, false)
}

func newMCPActionReplay(id any, input map[string]any) map[string]any {
	raw, _ := input["samples"].([]any)
	if len(raw) == 0 {
		return mcpError(id, -32602, "replay 需要非空的 samples")
	}
	samples := make([]rules.Sample, 0, len(raw))
	for i, item := range raw {
		m, _ := item.(map[string]any)
		sample, err := mcpSample(m)
		if err != nil {
			return mcpError(id, -32602, fmt.Sprintf("samples[%d]: %v", i, err))
		}
		samples = append(samples, sample)
	}
	paths := defaultNewHookPaths()
	loaded, err := rules.Load(paths.RulesPath)
	if errors.Is(err, fs.ErrNotExist) {
		loaded = nil
	} else if err != nil {
		return mcpError(id, -32603, "replay 失败: "+err.Error())
	}
	return toolResult(id, rules.Replay(loaded, samples), false)
}

func mcpSample(m map[string]any) (rules.Sample, error) {
	id, _ := m["id"].(string)
	text, _ := m["text"].(string)
	if strings.TrimSpace(id) == "" || strings.TrimSpace(text) == "" {
		return rules.Sample{}, errors.New("id and text are required")
	}
	keep, ok := m["should_keep"].(bool)
	if !ok {
		return rules.Sample{}, errors.New("should_keep must be boolean")
	}
	return rules.Sample{ID: id, Text: text, ShouldKeep: keep}, nil
}

func newMCPActionCloseout(id any, input map[string]any) map[string]any {
	summary, _ := input["summary"].(string)
	if strings.TrimSpace(summary) == "" {
		return mcpError(id, -32602, "closeout 需要非空的 summary")
	}
	project, _ := input["project"].(string)
	if project == "" {
		project = detectProject()
	}
	session, _ := input["session"].(string)
	source, _ := input["source"].(string)
	if err := queueCloseout(summary, project, session, source); err != nil {
		return mcpError(id, -32603, "closeout 失败: "+err.Error())
	}
	return toolResult(id, map[string]any{"queued": true, "project": project}, false)
}

func mcpInt(args map[string]any, key string, def int) int {
	if v, ok := args[key].(float64); ok {
		return int(v)
	}
	return def
}
