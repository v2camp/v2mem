package main

import (
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
)

// cmdSearch 是唯一的人工检索入口：读派生索引，不碰 memory.md。
// 索引缺失时 Open 会创建空索引并返回 0 条 —— 不报错，因为「还没沉淀」不是故障。
func cmdSearch(args []string) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	limit := fs.Int("limit", 10, "返回条数")
	project := fs.String("project", "", "限定工程（默认不限）")
	scope := fs.String("scope", "all", "current|global|all")
	jsonOut := fs.Bool("json", false, "JSON 输出")
	if err := fs.Parse(args); err != nil {
		return err
	}
	query := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if query == "" {
		return usageError{msg: "用法: mem search \"<查询>\""}
	}
	switch *scope {
	case "current", "global", "all":
	default:
		return usageError{msg: "未知 --scope: " + *scope + "（可选 current|global|all）"}
	}
	if *limit <= 0 {
		return usageError{msg: "--limit 应为正数"}
	}

	idx, err := index.Open(defaultNewHookPaths().IndexPath)
	if err != nil {
		return err
	}
	defer idx.Close()
	hits, err := idx.Search(query, index.SearchOptions{Project: *project, Scope: *scope, Limit: *limit})
	if err != nil {
		return err
	}
	recordSearchMetric(len(hits))
	if *jsonOut {
		return printJSON(hits)
	}
	if len(hits) == 0 {
		return errors.New("没有命中")
	}
	for _, hit := range hits {
		fmt.Printf("%s\t[%s]\t%s\n", hit.ID, hit.Project, hit.Content)
	}
	return nil
}

// recordSearchMetric counts one retrieval and whether it produced any hit.
// An empty result is a real signal — it means the query found nothing useful.
func recordSearchMetric(hits int) {
	metric := memory.Metric{Searches: 1}
	if hits > 0 {
		metric.EffectiveHits = 1
	}
	recordMetric(metric)
}
