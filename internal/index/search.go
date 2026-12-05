package index

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// Hit is one ranked memory result. Score is positive BM25 relevance; larger
// values rank first.
type Hit struct {
	ID      string
	Content string
	Project string
	Date    string
	Score   float64
}

// SearchOptions controls project visibility and result count. Scope is
// current (the selected project plus global), global, or all. Empty scope
// defaults to current; a non-positive limit defaults to 10.
type SearchOptions struct {
	Project string
	Scope   string
	Limit   int
}

// Search performs Chinese FTS retrieval with BM25 ranking. It first requires
// every bigram within each query group, then falls back to OR recall only when
// the precise query returns nothing.
func (idx *Index) Search(query string, opts SearchOptions) ([]Hit, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("query is empty")
	}
	expr := queryExpr(query)
	if expr == "" {
		return nil, errors.New("query has no searchable letters or digits")
	}
	where, args, err := searchScope(opts)
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 10
	}
	hits, err := idx.searchExpr(expr, where, args, limit)
	if err != nil {
		return nil, err
	}
	if len(hits) != 0 {
		return hits, nil
	}
	if broad := queryExprBroad(query); broad != "" && broad != expr {
		return idx.searchExpr(broad, where, args, limit)
	}
	return hits, nil
}

func searchScope(opts SearchOptions) (string, []any, error) {
	switch opts.Scope {
	case "", "current":
		return "(m.project = ? OR m.project = 'global')", []any{opts.Project}, nil
	case "global":
		return "m.project = 'global'", nil, nil
	case "all":
		return "1 = 1", nil, nil
	default:
		return "", nil, fmt.Errorf("unknown search scope %q", opts.Scope)
	}
}

func (idx *Index) searchExpr(expr, where string, filterArgs []any, limit int) ([]Hit, error) {
	args := []any{expr}
	args = append(args, filterArgs...)
	args = append(args, limit)
	rows, err := idx.db.Query(`
		SELECT m.id, m.content, m.project, m.date, bm25(fts_memory) AS rank
		  FROM fts_memory
		  JOIN memory_meta m ON m.rowid = fts_memory.rowid
		 WHERE fts_memory MATCH ? AND `+where+`
		 ORDER BY rank ASC, m.id ASC
		 LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("search index: %w", err)
	}
	defer rows.Close()
	var hits []Hit
	for rows.Next() {
		var hit Hit
		var rank float64
		if err := rows.Scan(&hit.ID, &hit.Content, &hit.Project, &hit.Date, &rank); err != nil {
			return nil, fmt.Errorf("scan search hit: %w", err)
		}
		hit.Score = -rank
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate search hits: %w", err)
	}
	return hits, nil
}

// Gate reports whether a query is worth sending through recall.
type Gate struct {
	Run    bool   `json:"run"`
	Reason string `json:"reason"`
}

// Skipped reports whether the gate intentionally bypassed recall.
func (g Gate) Skipped() bool { return !g.Run }

const (
	GateRun             = "run"
	GateSkipEmpty       = "empty"
	GateSkipPleasantry  = "pleasantry"
	GateSkipShortNoTech = "short_no_tech"
)

var socialTokens = map[string]bool{
	"你好": true, "您好": true, "hi": true, "hello": true, "hey": true,
	"谢谢": true, "多谢": true, "thanks": true, "thank": true, "thx": true,
	"好的": true, "好": true, "ok": true, "okay": true, "嗯": true, "嗯嗯": true,
	"收到": true, "了解": true, "明白": true, "明白了": true, "继续": true,
	"在吗": true, "在么": true, "早": true, "早上好": true, "晚安": true,
	"辛苦": true, "辛苦了": true, "没事": true, "随便": true, "可以": true,
	"行": true, "行吧": true, "再见": true, "拜拜": true,
	"你好呀": true, "您好呀": true, "嗨": true, "哈喽": true, "谢谢你": true,
	"多谢啦": true, "好滴": true, "好嘞": true, "收到啦": true, "明白啦": true,
	"继续吧": true, "在不在": true, "没问题": true, "可以呀": true,
}

var techShortTokens = map[string]bool{
	"报错": true, "异常": true, "超时": true, "崩溃": true, "卡死": true,
	"修复": true, "排查": true, "调试": true, "回滚": true, "上线": true,
	"发布": true, "提交": true, "合并": true, "分支": true, "冲突": true,
	"接口": true, "字段": true, "索引": true, "缓存": true, "日志": true,
	"依赖": true, "版本": true, "编译": true, "构建": true, "部署": true,
	"配置": true, "测试": true, "脚本": true, "路径": true, "目录": true,
	"权限": true, "环境": true, "数据": true, "查询": true, "检索": true,
	"记忆": true, "规则": true, "偏好": true, "决策": true, "任务": true,
	"问题": true, "内存": true, "线程": true, "进程": true, "网络": true,
	"端口": true, "证书": true, "密钥": true, "迁移": true, "备份": true,
	"恢复": true, "同步": true, "评审": true, "文档": true, "注释": true,
	"函数": true, "变量": true, "类型": true, "错误": true, "性能": true,
}

// QueryGate preserves the existing recall gate semantics: empty queries, pure
// pleasantries, and short non-technical queries do not enter recall.
func QueryGate(query string) Gate {
	content := gateContent(query)
	if content == "" {
		return Gate{Run: false, Reason: GateSkipEmpty}
	}
	tokens := gateTokens(strings.ToLower(query))
	allSocial := len(tokens) > 0
	for _, token := range tokens {
		if !socialTokens[token] {
			allSocial = false
			break
		}
	}
	if allSocial {
		return Gate{Run: false, Reason: GateSkipPleasantry}
	}
	n := len([]rune(content))
	if n <= 1 {
		return Gate{Run: false, Reason: GateSkipShortNoTech}
	}
	if n == 2 && !hasLatinOrDigit(content) && !techShortTokens[content] {
		return Gate{Run: false, Reason: GateSkipShortNoTech}
	}
	return Gate{Run: true, Reason: GateRun}
}

func gateContent(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case isHanRune(r), isASCIILetter(r), isASCIIDigit(r):
			b.WriteRune(r)
		}
	}
	return strings.ToLower(b.String())
}

func gateTokens(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return !(isHanRune(r) || isASCIILetter(r) || isASCIIDigit(r))
	})
}

func isHanRune(r rune) bool { return r >= 0x4E00 && r <= 0x9FFF }

func isASCIILetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func isASCIIDigit(r rune) bool { return r >= '0' && r <= '9' }

func hasLatinOrDigit(s string) bool {
	for _, r := range s {
		if isASCIILetter(r) || isASCIIDigit(r) {
			return true
		}
	}
	return false
}

// QueryProfile contains exact technical identifiers and coverage terms.
type QueryProfile struct {
	Identifiers []string
	Terms       []string
}

// AnalyzeQuery extracts ASCII technical identifiers and query coverage terms.
// Chinese terms are adjacent character bigrams; Latin and digit runs are whole
// tokens. Stop words and duplicates are omitted.
func AnalyzeQuery(query string) QueryProfile {
	var out []string
	seen := map[string]bool{}
	var cur []rune
	flush := func() {
		if len(cur) < 2 {
			cur = cur[:0]
			return
		}
		token := strings.Trim(strings.ToLower(string(cur)), "._-/:")
		cur = cur[:0]
		if len(token) < 2 || !hasASCIILetter(token) || stopIdentifiers[token] || seen[token] {
			return
		}
		seen[token] = true
		out = append(out, token)
	}
	for _, r := range query {
		if isIdentRune(r) {
			cur = append(cur, r)
			continue
		}
		flush()
	}
	flush()
	return QueryProfile{Identifiers: out, Terms: queryTerms(query)}
}

func queryTerms(query string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(term string) {
		if seen[term] {
			return
		}
		seen[term] = true
		out = append(out, term)
	}
	var cur []rune
	inHan := false
	flush := func() {
		if len(cur) == 0 {
			return
		}
		run := cur
		cur = cur[:0]
		if inHan {
			if len(run) < 2 {
				return
			}
			for i := 0; i+1 < len(run); i++ {
				add(string(run[i : i+2]))
			}
			return
		}
		token := strings.Trim(strings.ToLower(string(run)), "._-/:")
		if len(token) < 2 || stopIdentifiers[token] {
			return
		}
		add(token)
	}
	for _, r := range query {
		switch {
		case isHanRune(r):
			if !inHan {
				flush()
				inHan = true
			}
			cur = append(cur, r)
		case isIdentRune(r):
			if inHan {
				flush()
				inHan = false
			}
			cur = append(cur, r)
		default:
			flush()
		}
	}
	flush()
	return out
}

func hasASCIILetter(s string) bool {
	for _, r := range s {
		if isASCIILetter(r) {
			return true
		}
	}
	return false
}

func isIdentRune(r rune) bool {
	return isASCIILetter(r) || isASCIIDigit(r) || r == '_' || r == '.' || r == '-' || r == '/' || r == ':'
}

var stopIdentifiers = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "how": true, "what": true,
	"why": true, "this": true, "that": true, "you": true, "are": true, "was": true,
	"not": true, "use": true, "using": true, "can": true, "from": true, "into": true,
	"about": true, "please": true, "when": true, "where": true, "which": true,
	"to": true, "of": true, "in": true, "on": true, "is": true, "it": true,
	"thing": true, "things": true, "something": true, "anything": true, "stuff": true,
}

// Chinese indexing uses the existing unigram + bigram scheme. Latin letters
// and digits remain whole tokens. FTS5 therefore never needs a Chinese
// tokenizer, and two-character words remain searchable.
func isHan(r rune) bool { return unicode.Is(unicode.Han, r) }

func scanTokens(s string, onHan func([]rune), onWord func([]rune)) {
	var han, word []rune
	flushHan := func() {
		if len(han) > 0 {
			onHan(han)
			han = han[:0]
		}
	}
	flushWord := func() {
		if len(word) > 0 {
			onWord(word)
			word = word[:0]
		}
	}
	for _, r := range strings.ToLower(s) {
		switch {
		case isHan(r):
			flushWord()
			han = append(han, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			word = append(word, r)
		default:
			flushHan()
			flushWord()
		}
	}
	flushHan()
	flushWord()
}

func indexText(s string) string {
	var tokens []string
	scanTokens(s, func(han []rune) {
		for i := range han {
			tokens = append(tokens, string(han[i]))
		}
		for i := 0; i+1 < len(han); i++ {
			tokens = append(tokens, string(han[i:i+2]))
		}
	}, func(word []rune) {
		tokens = append(tokens, string(word))
	})
	return strings.Join(tokens, " ")
}

func queryExpr(query string) string {
	var groups []string
	scanTokens(query, func(han []rune) {
		var terms []string
		if len(han) == 1 {
			terms = append(terms, strconv.Quote(string(han)))
		} else {
			for i := 0; i+1 < len(han); i++ {
				terms = append(terms, strconv.Quote(string(han[i:i+2])))
			}
		}
		groups = append(groups, "("+strings.Join(terms, " AND ")+")")
	}, func(word []rune) {
		groups = append(groups, strconv.Quote(string(word))+"*")
	})
	return strings.Join(groups, " OR ")
}

func queryExprBroad(query string) string {
	var terms []string
	scanTokens(query, func(han []rune) {
		if len(han) == 1 {
			terms = append(terms, strconv.Quote(string(han)))
			return
		}
		for i := 0; i+1 < len(han); i++ {
			terms = append(terms, strconv.Quote(string(han[i:i+2])))
		}
	}, func(word []rune) {
		terms = append(terms, strconv.Quote(string(word))+"*")
	})
	return strings.Join(terms, " OR ")
}
