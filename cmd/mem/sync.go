package main

import (
	"errors"
	"flag"
	"fmt"

	"github.com/v2camp/v2mem/internal/memory"
)

// cmdSync 只同步 store/ 里的 memory.md 与 rules.md。
// 其它文件（pending/eviction/metrics/index）是本地可再生产物，不入 Git。
func cmdSync(args []string) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	branch := fs.String("branch", "main", "远端分支名")
	noPush := fs.Bool("no-push", false, "只合并不推送（调试/测试用）")
	noAI := fs.Bool("no-ai", false, "冲突时不调用模型，直接失败保留现场")
	jsonOut := fs.Bool("json", false, "JSON 输出")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) == 0 {
		return usageError{msg: "用法: mem sync <远端url> [分支]"}
	}
	if len(pos) > 1 {
		*branch = pos[1]
	}
	var resolver ConflictResolver
	if *noAI {
		resolver = func(path, _ string) (string, error) {
			return "", errors.New("冲突未解决（--no-ai）：" + path)
		}
	}
	report, err := SyncStore(pos[0], *branch, true, !*noPush, resolver)
	if err != nil {
		recordMetric(memory.Metric{SyncPauses: 1})
		return err
	}
	recordSyncMetric(report)
	if *jsonOut {
		return printJSON(report)
	}
	if report.Skipped {
		fmt.Println("同步未启用：store/ 不是 git 仓库（先 mem init --git-remote）")
		return nil
	}
	fmt.Printf("提交 %v ｜ 冲突 %d ｜ 推送 %v ｜ 暂停 %v\n",
		report.Committed, report.Conflicts, report.Pushed, report.Paused)
	return nil
}

// recordSyncMetric persists one sync outcome so multi-machine convergence is
// observable instead of inferred from git history.
func recordSyncMetric(report SyncReport) {
	if report.Skipped {
		return
	}
	metric := memory.Metric{}
	if report.Paused {
		metric.SyncPauses = 1
	}
	if report.Conflicts > 0 {
		metric.SyncConflicts = report.Conflicts
	}
	if report.Pushed {
		metric.SyncSuccesses = 1
	}
	if metric.SyncPauses == 0 && metric.SyncConflicts == 0 && metric.SyncSuccesses == 0 {
		return
	}
	recordMetric(metric)
}
