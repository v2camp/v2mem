package main

import (
	"flag"
	"fmt"
	"time"

	"github.com/v2camp/v2mem/internal/store"
)

// cmdEvalDistill 输出 R12 的权威源视图：窗口内 distill_runs 的计数。
//
// 为什么不是 mem eval activity：activity 只读 audit.jsonl，而自动写侧
// （mem maintain --stage=proposal）不写审计。2026-11-29 实测库内 41 条
// noop、审计 0 条，巡检据此误报「自动蒸馏未推进」。判据必须读事实账，
// 投影只在子命令不可用时降级使用（见 docs/ops-watch.md §3 R12）。
//
// 只读：走 store.OpenReadOnly（`mode=ro`），不建表、不迁移、不写写者戳——
// 巡检每 12h 跑一次，用 store.Open 会把只读判据变成周期性写者。
func cmdEvalDistill(args []string) error {
	var c common
	fs := flag.NewFlagSet("eval distill", flag.ContinueOnError)
	c.register(fs)
	since := fs.String("since", "12h", "时间窗，如 30m / 2h / 24h")
	if err := fs.Parse(args); err != nil {
		return err
	}
	d, err := time.ParseDuration(*since)
	if err != nil || d <= 0 {
		return fmt.Errorf("非法 --since: %q（需为 30m / 2h / 24h 这类正时长）", *since)
	}
	cutoff := time.Now().Add(-d).Unix()

	st, err := store.OpenReadOnly(c.db)
	if err != nil {
		return err
	}
	defer st.Close()
	s, err := st.SummarizeDistillRuns(cutoff)
	if err != nil {
		return err
	}

	if c.json {
		// summary 与 mem eval activity 同形，脚本按 .summary.* 取数。
		return printJSON(map[string]any{
			"since": *since, "cutoff": cutoff, "source": "distill_runs",
			"summary": s,
		})
	}

	fmt.Printf("mem 蒸馏运行账（窗口 %s）\n", *since)
	fmt.Printf("数据源    : distill_runs（权威）\n")
	fmt.Printf("运行      : %d 次（ok %d / noop %d / empty %d / rules %d）\n",
		s.Total, s.OK, s.Noop, s.Empty, s.Rules)
	fmt.Printf("失败      : %d 次（fail %d / backlog %d）\n",
		s.Fail+s.Backlog, s.Fail, s.Backlog)
	if s.Quarantined > 0 {
		fmt.Printf("隔离      : %d 个（人工出口，不计入失败率；mem distill --quarantined 查看）\n", s.Quarantined)
	}
	fmt.Printf("覆盖窗口  : %d 个 bundle\n", s.Bundles)
	if s.LastStartedAt != nil {
		fmt.Printf("最近一次  : %s\n", formatUnix(*s.LastStartedAt))
	}
	return nil
}
