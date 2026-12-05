package index

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/memory"
)

func TestIndexTextChineseUnigramAndBigram(t *testing.T) {
	tests := map[string]string{
		"配置目录在 ~/.config": "配 置 目 录 在 配置 置目 目录 录在 config",
		"目录":              "目 录 目录",
		"目":               "目",
		"FTS5_read/v1":    "fts5 read v1",
		"你好，world42":      "你 好 你好 world42",
		"？！":              "",
	}
	for input, want := range tests {
		if got := indexText(input); got != want {
			t.Errorf("indexText(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestQueryExpressions(t *testing.T) {
	if got, want := queryExpr("配置目录"), `("配置" AND "置目" AND "目录")`; got != want {
		t.Fatalf("queryExpr = %q, want %q", got, want)
	}
	if got, want := queryExpr("目录 FTS5"), `("目录") OR "fts5"*`; got != want {
		t.Fatalf("queryExpr mixed = %q, want %q", got, want)
	}
	if got, want := queryExpr("目"), `("目")`; got != want {
		t.Fatalf("queryExpr single = %q, want %q", got, want)
	}
	if got, want := queryExprBroad("配置目录 FTS5"), `"配置" OR "置目" OR "目录" OR "fts5"*`; got != want {
		t.Fatalf("queryExprBroad = %q, want %q", got, want)
	}
	if got, want := queryExprBroad("目"), `"目"`; got != want {
		t.Fatalf("queryExprBroad single = %q, want %q", got, want)
	}
	if got := queryExpr("？！"); got != "" {
		t.Fatalf("punctuation query = %q", got)
	}
}

func TestSearchMatchesSingleHanBigramAndPrefix(t *testing.T) {
	idx := seededIndex(t, []memory.Entry{
		{ID: testID1, Project: "global", Date: "2026-12-05", Content: "配置目录在 ~/.config"},
	})
	for _, query := range []string{"目", "目录", "配置目录", "conf"} {
		t.Run(query, func(t *testing.T) {
			assertHitIDs(t, mustSearch(t, idx, query, SearchOptions{Scope: "current"}), testID1)
		})
	}
	assertNoHits(t, mustSearch(t, idx, "不存在", SearchOptions{Scope: "all"}))
}

func TestSearchUsesBM25OrderingAndPositiveScore(t *testing.T) {
	idx := seededIndex(t, []memory.Entry{
		{ID: testID1, Project: "global", Date: "2026-12-05", Content: "SQLite 索引"},
		{ID: testID2, Project: "global", Date: "2026-12-04", Content: "SQLite 索引配置目录与中文检索"},
	})
	hits := mustSearch(t, idx, "SQLite 索引", SearchOptions{Scope: "all"})
	assertHitIDs(t, hits, testID1, testID2)
	if hits[0].Score <= hits[1].Score || hits[0].Score <= 0 {
		t.Fatalf("scores = %v, want descending positive BM25 scores", []float64{hits[0].Score, hits[1].Score})
	}
	if hits[0].Content != "SQLite 索引" || hits[0].Project != "global" || hits[0].Date != "2026-12-05" {
		t.Fatalf("hit metadata = %#v", hits[0])
	}
}

func TestSearchScopesAndLimit(t *testing.T) {
	idx := seededIndex(t, []memory.Entry{
		{ID: testID1, Project: "global", Date: "2026-12-05", Content: "目录规则"},
		{ID: testID2, Project: "alpha", Date: "2026-12-05", Content: "目录规则"},
		{ID: testID3, Project: "beta", Date: "2026-12-05", Content: "目录规则"},
	})
	current := mustSearch(t, idx, "目录", SearchOptions{Project: "alpha", Scope: "current", Limit: 1})
	assertHitIDs(t, current, testID1)
	defaultScope := mustSearch(t, idx, "目录", SearchOptions{Project: "alpha", Limit: 10})
	if len(defaultScope) != 2 {
		t.Fatalf("default scope hits = %#v, want current project + global", defaultScope)
	}
	assertHitIDs(t, mustSearch(t, idx, "目录", SearchOptions{Project: "alpha", Scope: "global"}), testID1)
	assertHitIDs(t, mustSearch(t, idx, "目录", SearchOptions{Project: "alpha", Scope: "all"}), testID1, testID2, testID3)
	if _, err := idx.Search("目录", SearchOptions{Scope: "invalid"}); err == nil {
		t.Fatal("invalid scope succeeded")
	}
}

func TestSearchBroadFallbackOnlyWhenPreciseEmpty(t *testing.T) {
	idx := seededIndex(t, []memory.Entry{
		{ID: testID1, Project: "global", Date: "2026-12-05", Content: "配置路径"},
		{ID: testID2, Project: "global", Date: "2026-12-04", Content: "配置目录"},
	})
	assertHitIDs(t, mustSearch(t, idx, "配置目录", SearchOptions{Scope: "all"}), testID2)
	if err := idx.Withdraw(testID2); err != nil {
		t.Fatal(err)
	}
	assertHitIDs(t, mustSearch(t, idx, "配置目录", SearchOptions{Scope: "all"}), testID1)
}

func TestSearchRejectsEmptyAndNonSearchableQueries(t *testing.T) {
	idx := seededIndex(t, nil)
	for _, query := range []string{"", "   ", "？！"} {
		if _, err := idx.Search(query, SearchOptions{}); err == nil {
			t.Errorf("Search(%q) succeeded", query)
		}
	}
}

func TestGateSkipped(t *testing.T) {
	if !(Gate{Reason: GateSkipEmpty}).Skipped() {
		t.Fatal("empty gate should be skipped")
	}
	if (Gate{Run: true, Reason: GateRun}).Skipped() {
		t.Fatal("run gate should not be skipped")
	}
}

func TestQueryGateRegression(t *testing.T) {
	tests := []struct {
		query  string
		run    bool
		reason string
	}{
		{"", false, GateSkipEmpty},
		{"   ？！  ", false, GateSkipEmpty},
		{"你好", false, GateSkipPleasantry},
		{"谢谢！", false, GateSkipPleasantry},
		{"ok thanks", false, GateSkipPleasantry},
		{"你好呀", false, GateSkipPleasantry},
		{"继续", false, GateSkipPleasantry},
		{"好", false, GateSkipPleasantry},
		{"天", false, GateSkipShortNoTech},
		{"天气", false, GateSkipShortNoTech},
		{"改下", false, GateSkipShortNoTech},
		{"报错", true, GateRun},
		{"db", true, GateRun},
		{"依赖怎么管", true, GateRun},
		{"iCloud 同步目录能不能放数据库", true, GateRun},
	}
	for _, tt := range tests {
		got := QueryGate(tt.query)
		if got.Run != tt.run || got.Reason != tt.reason {
			t.Errorf("QueryGate(%q) = %#v, want run=%v reason=%q", tt.query, got, tt.run, tt.reason)
		}
	}
}

func TestAnalyzeQueryFixedExpectations(t *testing.T) {
	tests := []struct {
		query       string
		identifiers []string
		terms       []string
	}{
		{
			"FTS5 的 read_traces 和 /api/v1 怎么建索引",
			[]string{"fts5", "read_traces", "api/v1"},
			[]string{"fts5", "read_traces", "api/v1", "怎么", "么建", "建索", "索引"},
		},
		{
			"临时记忆库能不能放在 iCloud 同步目录",
			[]string{"icloud"},
			[]string{"临时", "时记", "记忆", "忆库", "库能", "能不", "不能", "能放", "放在", "icloud", "同步", "步目", "目录"},
		},
		{"how to use the thing", nil, nil},
		{"记忆记忆", nil, []string{"记忆", "忆记"}},
		{"好", nil, nil},
		{"", nil, nil},
		{"123 456", nil, []string{"123", "456"}},
	}
	for _, tt := range tests {
		got := AnalyzeQuery(tt.query)
		if !slices.Equal(got.Identifiers, tt.identifiers) || !slices.Equal(got.Terms, tt.terms) {
			t.Errorf("AnalyzeQuery(%q) = %#v, want identifiers=%v terms=%v", tt.query, got, tt.identifiers, tt.terms)
		}
	}
}

func TestAnalyzeQueryRegression(t *testing.T) {
	got := AnalyzeQuery("FTS5 的 read_traces 和 /api/v1 怎么建索引")
	if strings.Join(got.Identifiers, ",") != "fts5,read_traces,api/v1" {
		t.Fatalf("Identifiers = %v", got.Identifiers)
	}
	terms := AnalyzeQuery("临时记忆库能不能放在 iCloud 同步目录").Terms
	want := []string{"临时", "时记", "记忆", "忆库", "库能", "能不", "不能", "能放", "放在", "icloud", "同步", "步目", "目录"}
	if !slices.Equal(terms, want) {
		t.Fatalf("Terms = %v, want %v", terms, want)
	}
	if got := AnalyzeQuery("记忆记忆").Terms; strings.Join(got, "|") != "记忆|忆记" {
		t.Fatalf("deduplicated Terms = %v", got)
	}
	if got := AnalyzeQuery("123 456"); len(got.Identifiers) != 0 || len(got.Terms) != 2 {
		t.Fatalf("numeric query profile = %#v", got)
	}
}

func seededIndex(t *testing.T, entries []memory.Entry) *Index {
	t.Helper()
	idx := openIndex(t, filepath.Join(t.TempDir(), "index.db"))
	for _, entry := range entries {
		if err := idx.Upsert(entry); err != nil {
			t.Fatalf("Upsert(%#v): %v", entry, err)
		}
	}
	return idx
}
