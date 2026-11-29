package store

import (
	"database/sql"
	"fmt"
)

// DistillRunSummary 是窗口内 distill_runs 的计数快照。
//
// 为什么单独成方法而不是并进 Backlog：Backlog 是「当前积压」的全局标量，
// 而 R12 问的是「这个巡检窗口内推进了几次」，必须带时间窗。两者口径不同，
// 混在一起会让「有积压」被读成「本窗口没推进」。
//
// 它是 R12 的唯一权威源：audit.jsonl 的 event=distill 只是派生投影，
// 自动 maintain 路径不写它（2026-11-29 实证：库内 41 条 noop、审计 0 条）。
type DistillRunSummary struct {
	Total       int `json:"total"`
	OK          int `json:"ok"`
	Noop        int `json:"noop"`
	Fail        int `json:"fail"`        // fail|partial|invalid：内容类失败
	Backlog     int `json:"backlog"`     // 模型全局不可用，窗口未消费
	Quarantined int `json:"quarantined"` // 失败累计到上限的终态，不计入失败率
	Empty       int `json:"empty"`       // 旧轨「合法 0 条」
	Rules       int `json:"rules"`       // 规则兜底执行次数（executor=rules）
	Bundles     int `json:"bundles"`     // 覆盖窗口数（bundle_id 去重）
	// LastStartedAt 为 nil 表示窗口内没有任何运行账，不是 0 时刻。
	LastStartedAt *int64 `json:"last_started_at,omitempty"`
}

// SummarizeDistillRuns 统计 started_at >= cutoff 的运行账。
//
// 一次查询取全部标量：分多次查会在两次之间被并发 maintain 改写，
// 出现「总数 41、分项加起来 40」这种自相矛盾的读数。
func (s *Store) SummarizeDistillRuns(cutoff int64) (*DistillRunSummary, error) {
	var (
		out  DistillRunSummary
		last sql.NullInt64
	)
	err := s.db.QueryRow(`
		SELECT
		  COUNT(*),
		  COALESCE(SUM(CASE WHEN status = 'ok' THEN 1 ELSE 0 END), 0),
		  COALESCE(SUM(CASE WHEN status = 'noop' THEN 1 ELSE 0 END), 0),
		  COALESCE(SUM(CASE WHEN status IN ('fail','partial','invalid') THEN 1 ELSE 0 END), 0),
		  COALESCE(SUM(CASE WHEN status = 'backlog' THEN 1 ELSE 0 END), 0),
		  COALESCE(SUM(CASE WHEN status = 'quarantined' THEN 1 ELSE 0 END), 0),
		  COALESCE(SUM(CASE WHEN status = 'empty' THEN 1 ELSE 0 END), 0),
		  COALESCE(SUM(CASE WHEN executor = 'rules' THEN 1 ELSE 0 END), 0),
		  COUNT(DISTINCT NULLIF(bundle_id, '')),
		  MAX(started_at)
		FROM distill_runs
		WHERE started_at >= ?`, cutoff,
	).Scan(
		&out.Total, &out.OK, &out.Noop, &out.Fail,
		&out.Backlog, &out.Quarantined, &out.Empty, &out.Rules,
		&out.Bundles, &last,
	)
	if err != nil {
		return nil, fmt.Errorf("读取蒸馏运行账: %w", err)
	}
	if last.Valid {
		v := last.Int64
		out.LastStartedAt = &v
	}
	return &out, nil
}
