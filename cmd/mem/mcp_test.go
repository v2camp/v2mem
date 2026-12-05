package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/audit"
	"github.com/v2camp/v2mem/internal/store"
)

// ---------- 协议级（dispatch 是纯函数，直接喂 map 断言响应） ----------

func newMCPServer(t *testing.T) (*mcpServer, string) {
	t.Helper()
	db := testDB(t)
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return &mcpServer{st: st, auditFile: filepath.Join(t.TempDir(), "audit.jsonl")}, db
}

func mcpReq(id any, method string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
}

func mcpNotif(method string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
}

// mcpCall 执行 tools/call 并断言无错误，返回 result。
func mcpCall(t *testing.T, s *mcpServer, name string, args map[string]any) map[string]any {
	t.Helper()
	resp := s.dispatch(mcpReq(1, "tools/call", map[string]any{"name": name, "arguments": args}))
	if errObj, hasErr := resp["error"]; hasErr {
		t.Fatalf("tools/call %s 返回错误: %v", name, errObj)
	}
	return resp["result"].(map[string]any)
}

func mcpText(result map[string]any) string {
	// 直呼 dispatch 时 content 是 []map[string]any；经 JSON round-trip 后是 []any。
	switch c := result["content"].(type) {
	case []map[string]any:
		return c[0]["text"].(string)
	case []any:
		return c[0].(map[string]any)["text"].(string)
	}
	return ""
}

func TestMCPInitialize(t *testing.T) {
	s, _ := newMCPServer(t)
	resp := s.dispatch(mcpReq(1, "initialize", nil))
	if resp["error"] != nil {
		t.Fatalf("initialize 不应报错: %v", resp["error"])
	}
	result := resp["result"].(map[string]any)
	if result["protocolVersion"] != mcpProtocolVersion {
		t.Errorf("protocolVersion 应为 %s，got %v", mcpProtocolVersion, result["protocolVersion"])
	}
	info := result["serverInfo"].(map[string]any)
	if info["name"] != "v2mem" {
		t.Errorf("serverInfo.name 应为 v2mem，got %v", info["name"])
	}
}

func TestMCPToolsList(t *testing.T) {
	s, _ := newMCPServer(t)
	resp := s.dispatch(mcpReq(1, "tools/list", nil))
	result := resp["result"].(map[string]any)
	tools := result["tools"].([]map[string]any)
	if len(tools) != len(mcpTools) {
		t.Fatalf("应列出 %d 个工具，got %d", len(mcpTools), len(tools))
	}
	names := map[string]bool{}
	for _, tl := range tools {
		names[tl["name"].(string)] = true
		if tl["inputSchema"] == nil {
			t.Errorf("工具 %v 缺 inputSchema", tl["name"])
		}
	}
	// §12.3 目标面：读写核心 5 件 + closeout/status + review_ls / review_withdraw / maintain_wake。
	for _, want := range []string{
		"search", "add", "ls", "touch", "recall_context", "closeout", "status",
		"review_ls", "review_withdraw", "maintain_wake",
	} {
		if !names[want] {
			t.Errorf("工具清单缺 %s，got %v", want, names)
		}
	}
	if len(names) != 10 {
		t.Fatalf("工具面应为 10，got %v", names)
	}
	// §12.3 收编：candidates_ls / accept / reject 被复核视图取代；distill 仍不进工具面。
	for _, banned := range []string{"distill", "candidates_ls", "accept", "reject"} {
		if names[banned] {
			t.Errorf("MCP 不得暴露 %s（§12.3 已收编）", banned)
		}
	}
}

func TestMCPSearchObservationLayer(t *testing.T) {
	s, _ := newMCPServer(t)
	if _, err := s.st.AppendObservation(store.ObsInput{
		SessionID: "s", Project: "demo", Event: "post-tool-use", ToolName: "Edit",
		Summary: "Edit routes/billing.ts 还剩两条路由",
	}); err != nil {
		t.Fatalf("AppendObservation: %v", err)
	}

	miss := mcpCall(t, s, "search", map[string]any{"query": "billing"})
	if strings.Contains(mcpText(miss), "billing") {
		t.Fatalf("默认 search 不应返回痕迹，got %s", mcpText(miss))
	}
	hit := mcpCall(t, s, "search", map[string]any{"query": "billing", "layer": "observation"})
	text := mcpText(hit)
	if !strings.Contains(text, "billing") || !strings.Contains(text, "observation") {
		t.Fatalf("observation 层应返回痕迹，got %s", text)
	}
	bad := s.callTool(1, "search", map[string]any{"query": "billing", "layer": "graph"})
	if bad["error"] == nil {
		t.Fatal("未知 layer 应报错")
	}
}

func TestMCPRecallContext(t *testing.T) {
	s, db := newMCPServer(t)
	if err := cmdAdd([]string{"--db", db, "--project", "demo", "--kind", "decision",
		"检索预算默认走类码"}); err != nil {
		t.Fatal(err)
	}
	errResp := s.callTool(1, "recall_context", map[string]any{"query": "  "})
	if errResp["error"] == nil {
		t.Fatal("空 query 应报错")
	}
	result := mcpCall(t, s, "recall_context", map[string]any{
		"query": "类码", "project": "demo", "scope": "all", "budget_chars": 800,
	})
	text := mcpText(result)
	if !strings.Contains(text, "P preference") || !strings.Contains(text, "类码") {
		t.Fatalf("recall 应含类码与命中，got %s", text)
	}
}

func TestMCPCallSearch(t *testing.T) {
	s, db := newMCPServer(t)
	if err := cmdAdd([]string{"--db", db, "--project", "demo", "--kind", "pitfall",
		"活库 mem.db 不能放进 iCloud 同步目录"}); err != nil {
		t.Fatalf("cmdAdd: %v", err)
	}
	result := mcpCall(t, s, "search", map[string]any{"query": "iCloud", "project": "demo"})
	text := mcpText(result)
	if !strings.Contains(text, "iCloud") {
		t.Errorf("search 应命中记忆，got: %s", text)
	}
	if result["isError"] == true {
		t.Errorf("正常检索不应标 isError")
	}
}

func TestMCPCallAddAndDedup(t *testing.T) {
	s, _ := newMCPServer(t)
	r1 := mcpCall(t, s, "add", map[string]any{"content": "MCP 写入的原子事实", "project": "demo"})
	if !strings.Contains(mcpText(r1), `"created":true`) {
		t.Errorf("首次写入应 created=true，got: %s", mcpText(r1))
	}
	r2 := mcpCall(t, s, "add", map[string]any{"content": "MCP 写入的原子事实", "project": "demo"})
	if !strings.Contains(mcpText(r2), `"created":false`) {
		t.Errorf("相同内容应覆盖（created=false），got: %s", mcpText(r2))
	}
	// 库里只有 1 条
	hits, err := s.st.List(store.ListQuery{Scope: "all", Limit: 100})
	if err != nil || len(hits) != 1 {
		t.Errorf("去重后应只有 1 条，got %d（err=%v）", len(hits), err)
	}
}

func TestMCPCallLS(t *testing.T) {
	s, db := newMCPServer(t)
	for _, c := range []string{"甲项目的事实", "乙项目的事实"} {
		if err := cmdAdd([]string{"--db", db, "--project", "demo", c}); err != nil {
			t.Fatalf("cmdAdd: %v", err)
		}
	}
	result := mcpCall(t, s, "ls", map[string]any{"project": "demo"})
	if !strings.Contains(mcpText(result), "甲项目的事实") {
		t.Errorf("ls 应列出记忆，got: %s", mcpText(result))
	}
}

func TestMCPCallTouch(t *testing.T) {
	s, db := newMCPServer(t)
	if err := cmdAdd([]string{"--db", db, "--project", "demo", "要被 touch 的记忆"}); err != nil {
		t.Fatalf("cmdAdd: %v", err)
	}
	hits, _ := s.st.List(store.ListQuery{Scope: "all", Limit: 10})
	prefix := hits[0].ID[:8]
	result := mcpCall(t, s, "touch", map[string]any{"id": prefix})
	if !strings.Contains(mcpText(result), `"touched":"true"`) {
		t.Errorf("touch 应返回 touched=true，got: %s", mcpText(result))
	}
	// 命中计数应累加
	full, err := s.st.Touch(prefix)
	if err != nil || full == "" {
		t.Errorf("库内记录应可继续命中，err=%v", err)
	}
}

// 审计埋点：MCP 的读/写必须与 CLI 同一条埋点，否则 MCP 通道不可评测。
func TestMCPWritesAuditRecords(t *testing.T) {
	s, _ := newMCPServer(t)
	mcpCall(t, s, "add", map[string]any{"content": "审计样本", "project": "demo"})
	mcpCall(t, s, "search", map[string]any{"query": "审计", "project": "demo"})

	rs, err := audit.Read(s.auditFile, 0)
	if err != nil {
		t.Fatalf("audit.Read: %v", err)
	}
	if len(rs) != 2 {
		t.Fatalf("MCP 读写应各留 1 条审计，got %d", len(rs))
	}
	var hasRead, hasWrite bool
	for _, r := range rs {
		hasRead = hasRead || (r.Event == "manual-search" && strings.Contains(r.Query, "审计"))
		hasWrite = hasWrite || (r.Event == "manual-add" && r.Mode == "create")
	}
	if !hasRead || !hasWrite {
		t.Errorf("审计应同时有读/写记录，got %+v", rs)
	}
}

func TestMCPCallRejectsBadArgs(t *testing.T) {
	s, _ := newMCPServer(t)
	cases := []struct {
		name string
		args map[string]any
	}{
		{"search", map[string]any{}},                                            // 缺 query
		{"search", map[string]any{"query": "q", "scope": "bogus"}},              // 非法 scope
		{"search", map[string]any{"query": "q", "limit": 0}},                    // limit 非正
		{"add", map[string]any{"content": ""}},                                  // content 为空
		{"add", map[string]any{"content": "x", "global": true, "project": "p"}}, // 互斥
		{"add", map[string]any{"content": "x", "salience": 2}},                  // salience 越界
		{"touch", map[string]any{}},                                             // 缺 id
	}
	for _, c := range cases {
		resp := s.dispatch(mcpReq(1, "tools/call", map[string]any{"name": c.name, "arguments": c.args}))
		if resp["error"] == nil {
			t.Errorf("tools/call %s %v 应报参数错误，got 成功", c.name, c.args)
			continue
		}
		code := resp["error"].(map[string]any)["code"]
		if code != -32602 {
			t.Errorf("tools/call %s 应返回 -32602，got %v", c.name, code)
		}
	}
}

func TestMCPUnknownMethodAndTool(t *testing.T) {
	s, _ := newMCPServer(t)
	resp := s.dispatch(mcpReq(1, "frobnicate", nil))
	if resp["error"] == nil || resp["error"].(map[string]any)["code"] != -32601 {
		t.Errorf("未知方法应返回 -32601，got %v", resp)
	}
	resp = s.dispatch(mcpReq(1, "tools/call", map[string]any{"name": "nope", "arguments": map[string]any{}}))
	if resp["error"] == nil || resp["error"].(map[string]any)["code"] != -32602 {
		t.Errorf("未知工具应返回 -32602，got %v", resp)
	}
}

func TestMCPPing(t *testing.T) {
	s, _ := newMCPServer(t)
	resp := s.dispatch(mcpReq(1, "ping", nil))
	if resp["error"] != nil {
		t.Fatalf("ping 不应报错: %v", resp["error"])
	}
	if resp["result"] == nil {
		t.Error("ping 应返回空 result")
	}
}

// 通知（无 id）不得产生响应 —— 这是 MCP stdio 半双工的关键，否则客户端读挂。
func TestMCPNotificationsSilent(t *testing.T) {
	s, _ := newMCPServer(t)
	for _, method := range []string{"notifications/initialized", "ping", "tools/list"} {
		if resp := s.dispatch(mcpNotif(method, nil)); resp != nil {
			t.Errorf("通知 %s 不应有响应，got %v", method, resp)
		}
	}
}

// ---------- serve 传输层（stdin 逐行 / stdout 逐行） ----------

func TestMCPServeRoundTrip(t *testing.T) {
	s, _ := newMCPServer(t)
	var sb strings.Builder
	reqs := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}` + "\n" +
		"\n" // 空行应跳过
	if err := s.serve(strings.NewReader(reqs), &sb); err != nil {
		t.Fatalf("serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(sb.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("应只响应 2 个带 id 的请求（通知与空行不响应），got %d 行:\n%s", len(lines), sb.String())
	}
	for _, l := range lines {
		var resp map[string]any
		if err := json.Unmarshal([]byte(l), &resp); err != nil {
			t.Fatalf("响应应为合法 JSON: %v", err)
		}
	}
}

func TestMCPServeParseError(t *testing.T) {
	s, _ := newMCPServer(t)
	var sb strings.Builder
	if err := s.serve(strings.NewReader("这不是 JSON\n"), &sb); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if !strings.Contains(sb.String(), "-32700") {
		t.Errorf("非法输入应回 -32700 解析错误，got: %s", sb.String())
	}
}

// ---------- cmdMCP 端到端（经真实 stdin/stdout） ----------

func TestCmdMCPEndToEnd(t *testing.T) {
	db := testDB(t)
	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"add","arguments":{"content":"经 MCP 写入","project":"demo"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search","arguments":{"query":"MCP","project":"demo"}}}` + "\n"
	out, err := withStdin(t, input, func() error {
		return cmdMCP([]string{"--db", db, "--audit-file", filepath.Join(t.TempDir(), "audit.jsonl")})
	})
	if err != nil {
		t.Fatalf("cmdMCP: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("3 个请求应得 3 行响应，got %d:\n%s", len(lines), out)
	}
	var last map[string]any
	if err := json.Unmarshal([]byte(lines[2]), &last); err != nil {
		t.Fatalf("响应应为合法 JSON: %v", err)
	}
	var addResp map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &addResp); err != nil {
		t.Fatalf("add 响应应为合法 JSON: %v", err)
	}
	text := mcpText(addResp["result"].(map[string]any))
	if !strings.Contains(text, `"created":true`) {
		t.Errorf("add 应回写 created=true，got: %s", text)
	}
}

// ---------- 工具错误路径与辅助函数补覆盖 ----------

func TestMCPToolLSErrors(t *testing.T) {
	s, _ := newMCPServer(t)
	if resp := s.dispatch(mcpReq(1, "tools/call", map[string]any{"name": "ls", "arguments": map[string]any{"limit": 0}})); resp["error"] == nil {
		t.Error("ls limit=0 应报参数错误")
	}
	if resp := s.dispatch(mcpReq(1, "tools/call", map[string]any{"name": "ls", "arguments": map[string]any{"scope": "bogus"}})); resp["error"] == nil {
		t.Error("ls scope=bogus 应报参数错误")
	}
	// current 作用域：无 project 时按 cwd 推断工程，应正常返回
	resp := s.dispatch(mcpReq(1, "tools/call", map[string]any{"name": "ls", "arguments": map[string]any{"scope": "current"}}))
	if resp["error"] != nil {
		t.Errorf("ls --scope current 不应报错: %v", resp["error"])
	}
}

func TestMCPToolResultMarshalError(t *testing.T) {
	// chan 无法 JSON 序列化，应回 -32603 而非崩溃
	resp := toolResult(1, make(chan int), false)
	if resp["error"] == nil || resp["error"].(map[string]any)["code"] != -32603 {
		t.Errorf("不可序列化结果应回 -32603，got %v", resp)
	}
}

func TestMCAuditPathDefault(t *testing.T) {
	if auditPath("") == "" {
		t.Error("空值应返回默认审计路径")
	}
	if got := auditPath("/x/audit.jsonl"); got != "/x/audit.jsonl" {
		t.Errorf("显式路径应原样返回，got %q", got)
	}
}

func TestMCPArgNumberCoercion(t *testing.T) {
	if got := argInt(map[string]any{"n": int64(7)}, "n", 0); got != 7 {
		t.Errorf("int64 应解析为 7，got %d", got)
	}
	if got := argInt(map[string]any{}, "n", 3); got != 3 {
		t.Errorf("缺省应回默认值 3，got %d", got)
	}
	if got := argFloat(map[string]any{"f": int64(7)}, "f", 0); got != 7 {
		t.Errorf("int64 应解析为 7，got %f", got)
	}
	if got := argFloat(map[string]any{"f": "bad"}, "f", 0.5); got != 0.5 {
		t.Errorf("非法类型应回默认值 0.5，got %f", got)
	}
}

// T4：recall_context 的注入行必须带 mem:<id8> 与紧凑 provenance。
func TestMCPRecallIncludesMemIDAndProvenance(t *testing.T) {
	s, db := newMCPServer(t)
	if err := cmdAdd([]string{"--db", db, "--project", "demo", "--kind", "decision",
		"检索预算默认走类码表"}); err != nil {
		t.Fatal(err)
	}
	hits, _ := s.st.List(store.ListQuery{Scope: "all", Limit: 10})
	if len(hits) != 1 {
		t.Fatalf("前置条件不成立: %d", len(hits))
	}
	text := mcpText(mcpCall(t, s, "recall_context", map[string]any{
		"query": "类码", "project": "demo", "scope": "all", "budget_chars": 800,
	}))
	if !strings.Contains(text, "mem:"+hits[0].ID[:8]) {
		t.Fatalf("注入文本应带 mem:<id8>，got %s", text)
	}
	if !strings.Contains(text, " · ") {
		t.Fatalf("注入文本应带紧凑 provenance，got %s", text)
	}
}

// T4：search / ls 是只读检索，不得自动 touch 或采纳。
func TestMCPReadToolsDoNotAutoAdopt(t *testing.T) {
	s, db := newMCPServer(t)
	if err := cmdAdd([]string{"--db", db, "--project", "demo", "MCP 只读检索的记忆"}); err != nil {
		t.Fatal(err)
	}
	hits, _ := s.st.List(store.ListQuery{Scope: "all", Limit: 10})
	if len(hits) != 1 {
		t.Fatalf("前置条件不成立: %d", len(hits))
	}
	id := hits[0].ID

	mcpCall(t, s, "search", map[string]any{"query": "只读检索", "project": "demo"})
	mcpCall(t, s, "ls", map[string]any{"project": "demo"})

	d, err := s.st.MemoryDetailByID(id)
	if err != nil {
		t.Fatalf("MemoryDetailByID: %v", err)
	}
	if d.AccessCount != 0 || d.AdoptedCount != 0 || d.LastAdopted != nil {
		t.Fatalf("search/ls 不得自动 touch: %+v", d)
	}

	// 显式 touch 才累加采纳计数。
	mcpCall(t, s, "touch", map[string]any{"id": id[:8]})
	d, _ = s.st.MemoryDetailByID(id)
	if d.AdoptedCount != 1 || d.LastAdopted == nil {
		t.Fatalf("touch 应作为 adopted 别名: %+v", d)
	}
}

// ---------- §12.3 MCP 统一：review_ls / review_withdraw / maintain_wake ----------

// review_ls 复用 store.ListReviewQueue 的一屏四态投影：pending（模型没跑）+
// 复核摘要（例外式）+ quarantined + failed。造库 → 调用 → 断言四态。
func TestMCPReviewLSShowsFourStates(t *testing.T) {
	s, _ := newMCPServer(t)
	seedVia(t, s.st, twoProjectSpec("alpha", "beta"))
	// 终态两档：一条 failed、一条 quarantined（S13 已定稿的候选终态，直接置状态）。
	if _, err := s.st.DB().Exec(`UPDATE candidates SET status='failed', status_reason='judge_invalid_output: bad json' WHERE project='alpha' AND id=(SELECT id FROM candidates WHERE project='alpha' LIMIT 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.st.DB().Exec(`UPDATE candidates SET status='quarantined', status_reason='attempt 超上限' WHERE project='beta' AND id=(SELECT id FROM candidates WHERE project='beta' LIMIT 1)`); err != nil {
		t.Fatal(err)
	}

	var q store.ReviewQueue
	mcpJSON(t, mcpCall(t, s, "review_ls", map[string]any{}), &q)
	if q.Counts[store.ReviewQueuePending] != 3 || q.Counts[store.ReviewQueueFailed] != 1 ||
		q.Counts[store.ReviewQueueQuarantined] != 1 || q.Counts[store.ReviewQueueSummary] != 0 {
		t.Fatalf("四态计数不对: %v", q.Counts)
	}
	for _, st := range store.ReviewQueueStates() {
		if _, ok := q.States[st]; !ok {
			t.Errorf("四态键 %s 缺失（空态也要是 [] 而不是 null）", st)
		}
	}

	var pendingOnly store.ReviewQueue
	mcpJSON(t, mcpCall(t, s, "review_ls", map[string]any{"state": "pending"}), &pendingOnly)
	if pendingOnly.Counts[store.ReviewQueuePending] != 3 || len(pendingOnly.States[store.ReviewQueueQuarantined]) != 0 {
		t.Fatalf("state=pending 应只给 pending 段: %v / %v", pendingOnly.Counts, pendingOnly.States)
	}

	if got := mcpErrCode(t, s, "review_ls", map[string]any{"state": "bogus"}); got != -32602 {
		t.Errorf("非法 state 应 -32602，got %d", got)
	}
	if got := mcpErrCode(t, s, "review_ls", map[string]any{"limit": 0}); got != -32602 {
		t.Errorf("limit<=0 应 -32602，got %d", got)
	}
}

// review_withdraw 走 store.ApplyMemoryReview 单事务：撤回退出检索、行与证据保留。
func TestMCPReviewWithdrawEndToEnd(t *testing.T) {
	s, db := newMCPServer(t)
	if err := cmdAdd([]string{"--db", db, "--project", "demo", "--kind", "decision",
		"误入库要撤回的记忆"}); err != nil {
		t.Fatal(err)
	}
	hits, err := s.st.List(store.ListQuery{Scope: "all", Limit: 10})
	if err != nil || len(hits) != 1 {
		t.Fatalf("前置条件不成立: %d %v", len(hits), err)
	}
	id := hits[0].ID

	if got := mcpErrCode(t, s, "review_withdraw", map[string]any{}); got != -32602 {
		t.Errorf("缺 id 应 -32602，got %d", got)
	}
	if got := mcpErrCode(t, s, "review_withdraw", map[string]any{"id": "deadbeef00000000"}); got != -32603 {
		t.Errorf("不存在的 id 应 -32603，got %d", got)
	}

	var rep store.MemoryReviewReport
	mcpJSON(t, mcpCall(t, s, "review_withdraw", map[string]any{"id": id, "reason": "误入库"}), &rep)
	if rep.Action != store.ReviewActionWithdraw || rep.After.ReviewState != store.ReviewStateWithdrawn {
		t.Fatalf("撤回后应为 withdrawn: %+v", rep)
	}
	out, err := captureStdout(t, func() error {
		return cmdSearch([]string{"--db", db, "误入库要撤回"})
	})
	if err != nil || strings.Contains(out, "误入库要撤回") {
		t.Fatalf("撤回后必须退出检索，got %q %v", out, err)
	}
	d, err := s.st.MemoryDetailByID(id)
	if err != nil || d == nil || d.Content != "误入库要撤回的记忆" {
		t.Fatalf("撤回只退检索，行与正文必须保留: %+v %v", d, err)
	}
}

// maintain_wake 是无钩子 Harness 的兜底（§4）：唤醒一次 mem maintain 子进程，
// 不在 MCP 进程内联跑（maintain 会打 stdout，而 MCP 的 stdout 是协议通道）。
func TestMCPMaintainWake(t *testing.T) {
	s, _ := newMCPServer(t)
	var called int
	var gotDB string
	var gotMax int
	prev := startMaintainProc
	startMaintainProc = func(db string, maxBundles int) error {
		called++
		gotDB, gotMax = db, maxBundles
		return nil
	}
	t.Cleanup(func() { startMaintainProc = prev })

	res := mcpCall(t, s, "maintain_wake", map[string]any{"max_bundles": 5})
	if !strings.Contains(mcpText(res), `"waked":true`) {
		t.Fatalf("应回 waked=true，got %s", mcpText(res))
	}
	if called != 1 || gotDB != s.st.Path() || gotMax != 5 {
		t.Fatalf("应拉起一次 maintain（db=%s max=5），got called=%d db=%s max=%d",
			s.st.Path(), called, gotDB, gotMax)
	}

	// 缺省走默认预算。
	res = mcpCall(t, s, "maintain_wake", map[string]any{})
	if !strings.Contains(mcpText(res), `"waked":true`) || called != 2 {
		t.Fatalf("缺省参数也应唤醒，got %s called=%d", mcpText(res), called)
	}

	if got := mcpErrCode(t, s, "maintain_wake", map[string]any{"max_bundles": -1}); got != -32602 {
		t.Errorf("负 max_bundles 应 -32602，got %d", got)
	}
}
