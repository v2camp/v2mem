package main

import (
	"encoding/json"
	"flag"
	"os"
)

const (
	// mcpProtocolVersion 取 MCP 规范 2025-06-18 版（stdio 传输与 tools 能力自该版稳定）。
	mcpProtocolVersion = "2025-06-18"
	mcpVersion         = "0.2.0"
)

// cmdMCP 只暴露一个工具 `mem`，行为见 mcp_new.go。
// 旧的 8 工具面已随 v2mem 0.2 文件管线删除。
func cmdMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	pipelineName := fs.String("pipeline", "new", "固定为 new；legacy 已删除")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pipelineName != "new" {
		return usageError{msg: "legacy MCP 面已删除，请移除 --pipeline legacy"}
	}
	return serveNewMCP(os.Stdin, os.Stdout)
}

// ---------- 协议辅助 ----------

func mcpResult(id any, result map[string]any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
}

func mcpError(id any, code int, message string) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": message},
	}
}

// toolResult 把执行结果包成 MCP 工具响应：text 内容放紧凑 JSON（LLM 友好）。
func toolResult(id any, data any, isError bool) map[string]any {
	b, err := json.Marshal(data)
	if err != nil {
		return mcpError(id, -32603, "marshal result: "+err.Error())
	}
	return mcpResult(id, map[string]any{
		"content": []map[string]any{{"type": "text", "text": string(b)}},
		"isError": isError,
	})
}
