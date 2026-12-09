package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/observe"
)

// cmdObserve prints one weekly health report. It is read-only: it never writes
// memory.md, pending, eviction, metrics or the index.
func cmdObserve(args []string) error {
	fs := flag.NewFlagSet("observe", flag.ContinueOnError)
	weekFlag := fs.String("week", "", "ISO 周标识 YYYY-Www（默认当前周）")
	samples := fs.Int("samples", 20, "记忆与丢弃区各展示的条数（上限 20）")
	jsonOut := fs.Bool("json", false, "JSON 输出")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return usageError{msg: "observe 不接受位置参数"}
	}
	if *samples <= 0 {
		return usageError{msg: "--samples 应为正数"}
	}

	now := time.Now()
	week := observe.CurrentWeek(now)
	if *weekFlag != "" {
		parsed, err := observe.ParseWeekID(*weekFlag)
		if err != nil {
			return usageError{msg: err.Error()}
		}
		week = parsed
	}

	paths := defaultNewHookPaths()
	input := observe.Paths(paths.Dir)
	input.Now = now
	report, err := observe.Build(input, week, *samples)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(report)
	}
	fmt.Print(observe.Render(report))
	return nil
}

// recordMetric appends counters for today. Metric failures never block a
// command or a hook: observability must not become a new failure mode.
func recordMetric(metric memory.Metric) {
	paths := defaultNewHookPaths()
	if err := memory.AppendMetric(paths.MetricsDir, time.Now().Format("2006-01-02"), metric); err != nil {
		fmt.Fprintln(os.Stderr, "v2mem metric:", err)
	}
}
