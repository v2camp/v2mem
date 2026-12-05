// MCP server（stdio）：让支持 MCP 的 AI 工具直接调用 mem 的检索与写入。
//
// 为什么自实现而不是引 SDK：项目纪律是「直接依赖只有 1 个、零外部服务」，
// MCP stdio 只是 newline-delimited JSON-RPC 2.0 的一个小子集（initialize /
// tools/list / tools/call / ping），自实现约 250 行且可纯函数单测；引 mcp-go
// 会破坏单文件轻量卖点，换来的流式/采样能力当前用不上。
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/audit"
	"github.com/v2camp/v2mem/internal/recall"
	"github.com/v2camp/v2mem/internal/scrub"
	"github.com/v2camp/v2mem/internal/store"
)

const (
	// mcpProtocolVersion 取 MCP 规范 2025-06-18 版（stdio 传输与 tools 能力自该版稳定）。
	mcpProtocolVersion = "2025-06-18"
	mcpVersion         = "0.1.0"
)

// mcpTool 描述暴露给 MCP 客户端的工具。Schema 是 JSON Schema 的 properties 部分。
type mcpTool struct {
	Name        string
	Description string
	Schema      map[string]any
}

// mcpTools 是 mem 暴露给 MCP 的工具清单 —— 只放「记忆本身的操作」，
// 评测/运维（audit、eval、gc、consolidate）不进工具面，保持工具语义最小。
// S12 统一（§12.3）：candidates_ls / accept / reject 三件被复核视图取代——
// 人工唯一剩余的否定动作是事后撤回，日常只看四态队列；maintain_wake 是
// 无钩子 Harness 的兜底（§4）。distill 仍不进 MCP。
var mcpTools = []mcpTool{
	{
		Name:        "search",
		Description: "当用户问及过去做过什么、某个决定为什么这么定、上次做到哪、之前踩过什么坑，而当前上下文没有答案时，先用它检索，不要凭空回答。layer=memory（默认）只查已定记忆；layer=observation 查近期操作痕迹；layer=both 两层交错并在每条带 layer。开场注入不会自动带痕迹，要查「刚才做了什么 / 改过哪个文件」时把 layer 设为 observation。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":   map[string]any{"type": "string", "description": "检索词"},
				"limit":   map[string]any{"type": "number", "description": "返回条数，默认 10"},
				"scope":   map[string]any{"type": "string", "description": "current=当前工程+全局 / global=只要全局 / all=跨工程（默认）"},
				"project": map[string]any{"type": "string", "description": "限定工程（默认不限）"},
				"layer":   map[string]any{"type": "string", "description": "memory=已定记忆（默认）/ observation=近期痕迹 / both=两层。别名 recent、all"},
			},
			"required": []string{"query"},
		},
	},
	{
		Name:        "add",
		Description: "当本次会话产生了值得跨会话复用的结论、决定、踩过的坑或用户偏好时，写入一条记忆（一条只写一个原子事实；相同内容自动覆盖，不会重复）。content 必填。默认 source=llm、channel=agent，写入前打码密钥。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"content":  map[string]any{"type": "string", "description": "原子事实正文（必填）"},
				"kind":     map[string]any{"type": "string", "description": "preference|decision|pitfall|task|fact，默认 fact"},
				"project":  map[string]any{"type": "string", "description": "工程标记，默认取当前 git 仓库名"},
				"global":   map[string]any{"type": "boolean", "description": "写入全局记忆（对所有工程生效），与 project 互斥"},
				"salience": map[string]any{"type": "number", "description": "重要性 0..1，默认 0.5"},
				"channel":  map[string]any{"type": "string", "description": "写时通道 user|agent|tool|import，默认 agent"},
			},
			"required": []string{"content"},
		},
	},
	{
		Name:        "ls",
		Description: "需要总览库里有哪些记忆、或不确定该用什么检索词时，用它列出（不需要查询词）。默认按工程分组列出全部。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "限定工程（默认不限）"},
				"kind":    map[string]any{"type": "string", "description": "限定类型"},
				"scope":   map[string]any{"type": "string", "description": "current / global / all"},
				"limit":   map[string]any{"type": "number", "description": "最多列出多少条，默认 50"},
			},
		},
	},
	{
		Name:        "touch",
		Description: "当检索结果或开场注入中的某条记忆被实际用于回答或决策时调用：刷新 last_seen_at、累加 access_count，防止该记忆被遗忘机制回收。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": map[string]any{"type": "string", "description": "记忆 id 或前缀"},
			},
			"required": []string{"id"},
		},
	},
	{
		Name:        "recall_context",
		Description: "只读。开场注入未覆盖、需要带类码的完整片段时，按 query 检索并拼成一段可注入文本；注入已覆盖时不要重复调用。layer 与 search 相同，默认 memory。不写库。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":        map[string]any{"type": "string", "description": "检索词（必填）"},
				"scope":        map[string]any{"type": "string", "description": "current|global|all，默认 current"},
				"project":      map[string]any{"type": "string", "description": "限定工程"},
				"layer":        map[string]any{"type": "string", "description": "memory|observation|both，默认 memory"},
				"budget_chars": map[string]any{"type": "number", "description": "注入文本的字符预算，默认 1200"},
			},
			"required": []string{"query"},
		},
	},
	{
		Name:        "review_ls",
		Description: "只读。一屏四态复核队列：pending（模型没跑）+ summary（未审核摘要，例外式）+ quarantined（隔离）+ failed（失败）。用 state 只看某一态。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"state": map[string]any{"type": "string", "description": "all（默认）|pending|summary|quarantined|failed"},
				"limit": map[string]any{"type": "number", "description": "每态最多列出多少条（计数不受影响），默认 50"},
			},
		},
	},
	{
		Name:        "review_withdraw",
		Description: "把一条已入库的可疑记忆撤回：立即退出检索，行与证据保留（可 restore）。这是人工唯一剩余的否定动作，单事务完成状态迁移与候选终态恢复。id 必填（完整记忆 id，不接受前缀）。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":     map[string]any{"type": "string", "description": "完整记忆 id（必填）"},
				"reason": map[string]any{"type": "string", "description": "撤回原因（可空，写进裁决账）"},
			},
			"required": []string{"id"},
		},
	},
	{
		Name:        "status",
		Description: "只读。返回面板四项状态：今日/窗口沉淀数、有效命中、淘汰数，以及索引与模型、同步可用状态。",
		Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	},
	{
		Name:        "closeout",
		Description: "只写。任务收尾时提交本次任务总结，写入 pending 候选，不直接写正式记忆。summary 必填；project 默认取当前工程；source 默认 closeout。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"summary": map[string]any{"type": "string", "description": "任务收尾总结（必填）"},
				"project": map[string]any{"type": "string", "description": "工程标记，默认当前 git 仓库名"},
				"session": map[string]any{"type": "string", "description": "会话 id（可选）"},
				"source":  map[string]any{"type": "string", "description": "候选来源，默认 closeout"},
			},
			"required": []string{"summary"},
		},
	},
	{
		Name:        "maintain_wake",
		Description: "无钩子 Harness 的兜底：唤醒一次 mem maintain（最老优先连续追账，幂等）。以短命子进程运行，不阻塞本次调用；无待处理窗口时自然 skipped。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"max_bundles": map[string]any{"type": "number", "description": "本次最多处理几个 Bundle（默认 20）"},
			},
		},
	},
}

func cmdMCP(args []string) error {
	var c common
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	c.register(fs)
	auditFile := fs.String("audit-file", "", "审计日志路径（默认 ~/.v2mem/audit.jsonl；- 关闭）")
	pipeline := fs.String("pipeline", "legacy", "legacy|new；new 暴露唯一 mem 工具")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pipeline == "new" {
		return serveNewMCP(os.Stdin, os.Stdout)
	}
	if *pipeline != "legacy" {
		return fmt.Errorf("未知 --pipeline %q（可选 legacy|new）", *pipeline)
	}

	st, err := store.Open(c.db)
	if err != nil {
		return err
	}
	defer st.Close()

	// MCP server 是长驻进程、且每个工具调用都埋点，是异步审计的天然场景：
	// 写入交给后台协程，工具调用不摊磁盘 IO。队列满时退化同步写（见 auditAppend）。
	var ap *audit.AsyncAppender
	if *auditFile != "-" {
		ap = audit.NewAsyncAppender(auditPath(*auditFile), 128)
	}

	s := &mcpServer{st: st, auditFile: *auditFile, audit: ap}
	err = s.serve(os.Stdin, os.Stdout)
	if ap != nil {
		ap.Close() // 返回前排空未落盘的审计，避免进程退出丢记录
	}
	return err
}

type mcpServer struct {
	st        *store.Store
	auditFile string
	audit     *audit.AsyncAppender
}

// auditAppend 优先投递到异步通道；通道满或未启用时退回同步写。
// 审计是交叉验证的事实记录，宁可用同步写补一次也不丢弃。
func (s *mcpServer) auditAppend(rec audit.Record) {
	if s.audit != nil && s.audit.Append(rec) {
		return
	}
	_ = audit.Append(auditPath(s.auditFile), rec)
}

// serve 跑 stdio 主循环：逐行读请求，逐行写响应（newline-delimited JSON-RPC 2.0）。
func (s *mcpServer) serve(r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	enc := json.NewEncoder(w)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req map[string]any
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			if err := enc.Encode(mcpError(nil, -32700, "parse error: "+err.Error())); err != nil {
				return err
			}
			continue
		}
		resp := s.dispatch(req)
		if resp == nil {
			continue // 通知：无需响应
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

// dispatch 是协议的核心纯函数：入请求 map，出响应 map（nil = 通知不响应）。
func (s *mcpServer) dispatch(req map[string]any) map[string]any {
	method, _ := req["method"].(string)
	id, hasID := req["id"]
	params, _ := req["params"].(map[string]any)
	if params == nil {
		params = map[string]any{}
	}

	switch method {
	case "initialize":
		if !hasID {
			return nil
		}
		return mcpResult(id, map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "v2mem", "version": mcpVersion},
		})
	case "notifications/initialized":
		return nil
	case "ping":
		if !hasID {
			return nil
		}
		return mcpResult(id, map[string]any{})
	case "tools/list":
		if !hasID {
			return nil
		}
		tools := make([]map[string]any, 0, len(mcpTools))
		for _, t := range mcpTools {
			tools = append(tools, map[string]any{
				"name": t.Name, "description": t.Description, "inputSchema": t.Schema,
			})
		}
		return mcpResult(id, map[string]any{"tools": tools})
	case "tools/call":
		if !hasID {
			return nil
		}
		name, _ := params["name"].(string)
		args, _ := params["arguments"].(map[string]any)
		return s.callTool(id, name, args)
	default:
		if !hasID {
			return nil
		}
		return mcpError(id, -32601, "method not found: "+method)
	}
}

func (s *mcpServer) callTool(id any, name string, args map[string]any) map[string]any {
	switch name {
	case "search":
		return s.toolSearch(id, args)
	case "add":
		return s.toolAdd(id, args)
	case "ls":
		return s.toolLS(id, args)
	case "touch":
		return s.toolTouch(id, args)
	case "recall_context":
		return s.toolRecall(id, args)
	case "closeout":
		return s.toolCloseout(id, args)
	case "status":
		return s.toolStatus(id)
	case "review_ls":
		return s.toolReviewLS(id, args)
	case "review_withdraw":
		return s.toolReviewWithdraw(id, args)
	case "maintain_wake":
		return s.toolMaintainWake(id, args)
	default:
		return mcpError(id, -32602, "unknown tool: "+name)
	}
}

// ---------- 工具实现 ----------

func (s *mcpServer) toolStatus(id any) map[string]any {
	status, err := StatusSnapshot()
	if err != nil {
		return mcpError(id, -32603, "status 失败: "+err.Error())
	}
	return toolResult(id, status, false)
}

func (s *mcpServer) toolCloseout(id any, args map[string]any) map[string]any {
	summary := argString(args, "summary")
	if strings.TrimSpace(summary) == "" {
		return mcpError(id, -32602, "closeout 需要非空的 summary")
	}
	project := argString(args, "project")
	if project == "" {
		project = detectProject()
	}
	if err := queueCloseout(summary, project, argString(args, "session"), argString(args, "source")); err != nil {
		return mcpError(id, -32603, "closeout 失败: "+err.Error())
	}
	return toolResult(id, map[string]any{"queued": true, "project": project}, false)
}

func (s *mcpServer) toolSearch(id any, args map[string]any) map[string]any {
	q := argString(args, "query")
	if q == "" {
		return mcpError(id, -32602, "search 需要非空的 query")
	}
	limit := argInt(args, "limit", 10)
	if limit <= 0 {
		return mcpError(id, -32602, "limit 应为正数")
	}
	scope := argString(args, "scope")
	switch scope {
	case "", "all", "current", "global":
	default:
		return mcpError(id, -32602, fmt.Sprintf("scope 可选 current|global|all，got %q", scope))
	}
	project := argString(args, "project")
	if scope == "current" && project == "" {
		project = detectProject()
	}
	layer := argString(args, "layer")
	if _, err := store.CanonicalLayer(layer); err != nil {
		return mcpError(id, -32602, err.Error())
	}

	started := time.Now()
	hits, err := s.st.Search(store.SearchQuery{Query: q, Project: project, Scope: scope, Limit: limit, Layer: layer})
	if err != nil {
		return mcpError(id, -32603, "search 失败: "+err.Error())
	}
	if err := hydrateHits(s.st.Path(), hits); err != nil {
		return mcpError(id, -32603, "读取外置摘要失败: "+err.Error())
	}
	// 审计：与 CLI 手工检索同一埋点，MCP 使用也进评测样本（不写则 MCP 通道不可观测）
	if s.auditFile != "-" {
		rec := audit.Record{
			TS: started.Unix(), Event: "manual-search", Project: project,
			Query: scrub.Text(q), Empty: len(hits) == 0, MS: time.Since(started).Milliseconds(),
		}
		for _, h := range hits {
			rec.Hashes = append(rec.Hashes, h.ID)
			rec.Kinds = append(rec.Kinds, h.Kind)
		}
		s.auditAppend(rec)
	}
	return toolResult(id, hits, false)
}

func (s *mcpServer) toolAdd(id any, args map[string]any) map[string]any {
	content := argString(args, "content")
	if content == "" {
		return mcpError(id, -32602, "add 需要非空的 content")
	}
	kind := argString(args, "kind")
	if kind == "" {
		kind = "fact"
	}
	project := argString(args, "project")
	global := argBool(args, "global", false)
	if global && project != "" {
		return mcpError(id, -32602, "global 与 project 互斥")
	}
	if global {
		project = ""
	} else if project == "" {
		project = detectProject()
	}
	salience := argFloat(args, "salience", 0.5)
	if salience < 0 || salience > 1 {
		return mcpError(id, -32602, "salience 应落在 [0,1]")
	}

	content = scrub.Text(content)
	channel := argString(args, "channel")
	res, err := s.st.Add(store.AddInput{
		Content: content, Kind: kind, Project: project,
		Tool: "mcp", Source: "llm", Channel: channel, Salience: salience,
	})
	if err != nil {
		return mcpError(id, -32603, "add 失败: "+err.Error())
	}
	if s.auditFile != "-" {
		mode := "create"
		if !res.Created {
			mode = "overwrite"
		}
		s.auditAppend(audit.Record{
			TS: time.Now().Unix(), Event: "manual-add", Project: project,
			Hashes: []string{res.Hash}, Kinds: []string{kind}, Mode: mode,
			Source: "llm",
		})
	}
	return toolResult(id, res, false)
}

func (s *mcpServer) toolLS(id any, args map[string]any) map[string]any {
	limit := argInt(args, "limit", 50)
	if limit <= 0 {
		return mcpError(id, -32602, "limit 应为正数")
	}
	scope := argString(args, "scope")
	switch scope {
	case "", "all", "current", "global":
	default:
		return mcpError(id, -32602, fmt.Sprintf("scope 可选 current|global|all，got %q", scope))
	}
	project := argString(args, "project")
	if scope == "current" && project == "" {
		project = detectProject()
	}
	hits, err := s.st.List(store.ListQuery{
		Scope: scope, Project: project, Kind: argString(args, "kind"), Limit: limit,
	})
	if err != nil {
		return mcpError(id, -32603, "ls 失败: "+err.Error())
	}
	if hits == nil {
		hits = []store.Hit{}
	}
	return toolResult(id, hits, false)
}

func (s *mcpServer) toolTouch(id any, args map[string]any) map[string]any {
	tid := argString(args, "id")
	if tid == "" {
		return mcpError(id, -32602, "touch 需要 id（记忆 id 或前缀）")
	}
	// touch 是 adopted 的兼容别名：只有采纳才更新 adopted_count / last_adopted_at。
	full, adopted, err := s.st.Adopt(tid)
	if err != nil {
		return mcpError(id, -32603, "touch 失败: "+err.Error())
	}
	return toolResult(id, map[string]any{
		"id": full, "touched": "true", "adopted_count": adopted,
	}, false)
}

// toolRecall 是 search 的编排糖：返回一段可注入文本，不写库。
func (s *mcpServer) toolRecall(id any, args map[string]any) map[string]any {
	q := argString(args, "query")
	if q == "" {
		return mcpError(id, -32602, "recall_context 需要非空的 query")
	}
	scope := argString(args, "scope")
	if scope == "" {
		scope = "current"
	}
	switch scope {
	case "all", "current", "global":
	default:
		return mcpError(id, -32602, fmt.Sprintf("scope 可选 current|global|all，got %q", scope))
	}
	project := argString(args, "project")
	if scope == "current" && project == "" {
		project = detectProject()
	}
	budget := argInt(args, "budget_chars", defaultHookBudget)
	if budget <= 0 {
		return mcpError(id, -32602, "budget_chars 应为正数")
	}
	layer := argString(args, "layer")
	canon, err := store.CanonicalLayer(layer)
	if err != nil {
		return mcpError(id, -32602, err.Error())
	}
	started := time.Now()

	// 已定记忆走与 hook 同一套供给管线（gate 由 Explicit 关闭：MCP 是用户显式检索）；
	// 痕迹层没有信号/质量判据，保持原有的直接检索。
	if canon == "memory" {
		codes := renderKindCodes()
		left := budget - runeLen(codes)
		if left <= 0 {
			left = -1
		}
		res, qerr := recall.Query(s.st, recall.QueryOptions{
			Query: q, Project: project, Scope: scope,
			Limit: defaultHookLimit, Budget: left, ContentRunes: maxHitRunes, Explicit: true,
		})
		if qerr != nil {
			return mcpError(id, -32603, "recall_context 失败: "+qerr.Error())
		}
		var b strings.Builder
		b.WriteString(codes)
		hits := make([]store.Hit, 0, len(res.Injected))
		for _, in := range res.Injected {
			b.WriteString(recall.RenderLine(in.Hit, in.Provenance, maxHitRunes))
			hits = append(hits, in.Hit)
		}
		if len(hits) == 0 {
			line := "（无命中）\n"
			if runeLen(b.String())+runeLen(line) <= budget {
				b.WriteString(line)
			}
		}
		s.auditSearch(started, project, q, hits)
		return toolResult(id, map[string]string{"text": b.String()}, false)
	}

	hits, err := s.st.Search(store.SearchQuery{Query: q, Project: project, Scope: scope, Limit: defaultHookLimit, Layer: layer})
	if err != nil {
		return mcpError(id, -32603, "recall_context 失败: "+err.Error())
	}
	if err := hydrateHits(s.st.Path(), hits); err != nil {
		return mcpError(id, -32603, "读取外置摘要失败: "+err.Error())
	}
	s.auditSearch(started, project, q, hits)
	text := recallText(s.st, hits, budget)
	return toolResult(id, map[string]string{"text": text}, false)
}

// auditSearch 收口 MCP 读侧审计，避免两条分支各写一遍埋点。
func (s *mcpServer) auditSearch(started time.Time, project, q string, hits []store.Hit) {
	if s.auditFile == "-" {
		return
	}
	rec := audit.Record{
		TS: started.Unix(), Event: "manual-search", Project: project,
		Query: scrub.Text(q), Empty: len(hits) == 0, MS: time.Since(started).Milliseconds(),
	}
	for _, h := range hits {
		rec.Hashes = append(rec.Hashes, h.ID)
		rec.Kinds = append(rec.Kinds, h.Kind)
	}
	s.auditAppend(rec)
}

func recallText(st *store.Store, hits []store.Hit, budget int) string {
	var b strings.Builder
	b.WriteString(renderKindCodes())
	if len(hits) == 0 {
		line := "（无命中）\n"
		if runeLen(b.String())+runeLen(line) <= budget {
			b.WriteString(line)
		}
		return b.String()
	}
	prov := recall.ProvenanceFor(st, hits)
	block, _ := formatHits("相关记忆", hits, prov, budget-runeLen(b.String()))
	b.WriteString(block)
	return b.String()
}

// ---------- 复核视图与维护兜底（S12 §12.3 统一后的工具面） ----------
//
// 全部复用 store 层方法，不重写 SQL：四态投影与撤回事务的判定口径只在 store 有一份，
// CLI（mem review …）与 MCP 共用同一套。maintain 走子进程而不是内联——
// cmdMaintain 的输出走 os.Stdout，而 MCP 的 stdout 是 JSON-RPC 通道。

// startMaintainProc 唤醒一次 mem maintain 子进程。测试可替换。
var startMaintainProc = defaultStartMaintain

func defaultStartMaintain(db string, maxBundles int) error {
	args := []string{"maintain"}
	if maxBundles > 0 {
		args = append(args, "--max-bundles", strconv.Itoa(maxBundles))
	}
	return startMemProc(db, args)
}

// toolReviewLS 只读四态复核队列，直接返回 store.ListReviewQueue 的投影。
func (s *mcpServer) toolReviewLS(id any, args map[string]any) map[string]any {
	limit := argInt(args, "limit", 50)
	if limit <= 0 {
		return mcpError(id, -32602, "limit 应为正数")
	}
	state := argString(args, "state")
	q, err := s.st.ListReviewQueue(state, limit)
	if err != nil {
		return mcpError(id, -32602, err.Error())
	}
	return toolResult(id, q, false)
}

// toolReviewWithdraw 撤回一条已入库记忆：状态迁移、候选终态恢复与裁决账
// 都在 store.ApplyMemoryReview 的单事务里。actor 记 human：MCP 是会话内
// Agent 替用户执行的人工动作，与 CLI `mem review withdraw` 同一语义。
func (s *mcpServer) toolReviewWithdraw(id any, args map[string]any) map[string]any {
	mid := argString(args, "id")
	if mid == "" {
		return mcpError(id, -32602, "review_withdraw 需要 id（记忆 id 或前缀）")
	}
	rep, err := s.st.ApplyMemoryReview(store.MemoryReviewInput{
		MemoryID: mid, Action: store.ReviewActionWithdraw,
		Reason: argString(args, "reason"), Actor: "human",
	})
	if err != nil {
		return mcpError(id, -32603, "review_withdraw 失败: "+err.Error())
	}
	if s.auditFile != "-" {
		s.auditAppend(audit.Record{
			TS: time.Now().Unix(), Event: "review-withdraw", Source: "mcp",
			Mode: store.ReviewStateWithdrawn, Count: 1, Hashes: []string{rep.MemoryID},
		})
	}
	return toolResult(id, rep, false)
}

// toolMaintainWake 唤醒维护：无钩子宿主（§4）里 Agent 的显式兜底动作。
// 不受 MEM_NO_AUTOMATION 约束——总闸拦的是钩子自动动作，这里是显式调用，
// 与手动 `mem maintain` 同级。
func (s *mcpServer) toolMaintainWake(id any, args map[string]any) map[string]any {
	maxBundles := argInt(args, "max_bundles", 0)
	if maxBundles < 0 {
		return mcpError(id, -32602, "max_bundles 不能为负")
	}
	if err := startMaintainProc(s.st.Path(), maxBundles); err != nil {
		return mcpError(id, -32603, "maintain_wake 失败: "+err.Error())
	}
	return toolResult(id, map[string]any{
		"waked": true, "max_bundles": maxBundles,
	}, false)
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

// auditPath 与 cmdAudit/cmdEvalActivity 保持一致：空值取默认审计日志位置。
func auditPath(p string) string {
	if p == "" {
		return audit.Path()
	}
	return p
}

func argString(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return strings.TrimSpace(v)
}

func argInt(args map[string]any, key string, def int) int {
	// JSON number 解到 any 是 float64；测试/直呼时 Go 字面量是 int，两者都要认。
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return def
}

func argBool(args map[string]any, key string, def bool) bool {
	v, ok := args[key].(bool)
	if !ok {
		return def
	}
	return v
}

func argFloat(args map[string]any, key string, def float64) float64 {
	switch v := args[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	}
	return def
}
