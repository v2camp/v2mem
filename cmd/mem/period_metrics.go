package main

// 周期指标（Task 2）：从 DB 聚合，不依赖 audit.jsonl 的 accept/reject 事件。
//
// 口径约束：
//   - 时间窗是 [periodStart, periodEnd)，一律按本地时区的周期边界；
//   - 「记录数」数 distinct 实体（记忆/候选 id），不是裁决事件数：一个记忆被
//     重放裁决两次仍算一条；
//   - active 记忆 = superseded_by IS NULL AND review_state != 'withdrawn'
//     AND (expires_at IS NULL OR expires_at > now)，与检索可见性同源；
//   - 读侧指标取 read_traces（query_gate='run'），不再从审计日志反推。

import (
	"database/sql"
	"fmt"
	"math"
	"time"

	"github.com/v2camp/v2mem/internal/eval"
	"github.com/v2camp/v2mem/internal/store"
)

// PeriodMetrics 是一个周期的指标快照，可直接渲染成 `<period>.metrics.md`。
type PeriodMetrics struct {
	Period  string `json:"period"`
	StartAt int64  `json:"start_at"`
	EndAt   int64  `json:"end_at"`

	Observations int `json:"observations"`
	Bundles      int `json:"bundles"`
	Candidates   int `json:"candidates"`

	JudgeAccept int `json:"judge_accept"`
	JudgeReject int `json:"judge_reject"`
	JudgeUnsure int `json:"judge_unsure"`

	AutoAdopted   int `json:"auto_adopted"`
	HumanConfirm  int `json:"human_confirm"`
	HumanCorrect  int `json:"human_correct"`
	HumanWithdraw int `json:"human_withdraw"`

	CandidatesRejected    int `json:"candidates_rejected"`
	CandidatesFailed      int `json:"candidates_failed"`
	CandidatesQuarantined int `json:"candidates_quarantined"`

	ActiveMemories     int `json:"active_memories"`
	WithdrawnMemories  int `json:"withdrawn_memories"`
	SupersededMemories int `json:"superseded_memories"`
	ExpiredMemories    int `json:"expired_memories"`

	PendingBacklog   int           `json:"pending_backlog"`
	OldestPendingAge time.Duration `json:"oldest_pending_age"`

	Retrievals   int     `json:"retrievals"`
	EmptyHitRate float64 `json:"empty_hit_rate"`
	LatencyP50MS int64   `json:"latency_p50_ms"`
	LatencyP95MS int64   `json:"latency_p95_ms"`

	// FlowPassed/FlowTotal 复用 internal/eval 的只读动线检查；FlowError 非空时
	// 表示快照读不出来（表缺失/库损坏），指标其余部分仍然可用。
	FlowPassed int    `json:"flow_passed"`
	FlowTotal  int    `json:"flow_total"`
	FlowError  string `json:"flow_error,omitempty"`

	// Disposal 是周期关闭后的处置清单：只有 close 真正跑过清理才非空，
	// 这样文件里既能看到「删了哪些中间数据」，也能与「本周期没做清理」区分。
	Disposal *PeriodDisposal `json:"disposal,omitempty"`
}

// PeriodDisposal 是一个周期的实际处置计数（删除了哪些中间数据各多少）。
// 全部字段都写入文件，0 也显式列出：读者不需要猜「0」与「没扫这一项」的差别。
type PeriodDisposal struct {
	Observations int `json:"observations"`
	Evidence     int `json:"evidence_segments"`

	CandidatesExpired         int `json:"candidates_expired"`
	CandidatesDeletedAccepted int `json:"candidates_deleted_accepted"`
	CandidatesDeletedExpired  int `json:"candidates_deleted_expired"`
	CandidatesDeletedRejected int `json:"candidates_deleted_rejected"`
	CandidatesDeletedFailed   int `json:"candidates_deleted_failed"`
	TransientCandidates       int `json:"transient_candidates"`

	Bundles     int `json:"bundles"`
	BundleItems int `json:"bundle_items"`

	Decisions int `json:"decisions"`

	AuditDistillRuns    int `json:"audit_distill_runs"`
	AuditReadTraces     int `json:"audit_read_traces"`
	AuditReadTraceItems int `json:"audit_read_trace_items"`

	Plans           int `json:"plans"`
	Backups         int `json:"backups"`
	SpawnArchives   int `json:"spawn_archives"`
	SpoolTmp        int `json:"spool_tmp"`
	SpoolDeadLetter int `json:"spool_dead_letter"`
	Enhance         int `json:"enhance"`
	AuditArchives   int `json:"audit_archives"`
	PeriodFiles     int `json:"periods"`
	CursorsDeleted  int `json:"cursors_deleted"`

	// Error 非空表示周期文件已写成功，但清理中途失败；已完成的处置计数仍然有效。
	Error string `json:"error,omitempty"`
}

// computePeriodMetrics 聚合一个周期的全部指标。now 由调用方给（close 阶段传
// 当前时刻），active/expired 与 pending 年龄都以它为准，测试才可复现。
func computePeriodMetrics(st *store.Store, period string, now time.Time) (*PeriodMetrics, error) {
	start, end, err := periodRange(period)
	if err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	nowSec := now.Unix()
	startSec, endSec := start.Unix(), end.Unix()
	m := &PeriodMetrics{Period: period, StartAt: startSec, EndAt: endSec}
	db := st.DB()

	if m.Observations, err = countPeriodRows(db,
		`SELECT COUNT(*) FROM observations WHERE created_at >= ? AND created_at < ?`,
		startSec, endSec); err != nil {
		return nil, fmt.Errorf("统计观测数: %w", err)
	}
	if m.Bundles, err = countPeriodRows(db,
		`SELECT COUNT(*) FROM evidence_bundles WHERE created_at >= ? AND created_at < ?`,
		startSec, endSec); err != nil {
		return nil, fmt.Errorf("统计提案/Bundle 数: %w", err)
	}
	if m.Candidates, err = countPeriodRows(db,
		`SELECT COUNT(*) FROM candidates WHERE created_at >= ? AND created_at < ?`,
		startSec, endSec); err != nil {
		return nil, fmt.Errorf("统计候选数: %w", err)
	}

	// judge 痕迹没有独立时间列：以候选进入系统的时间（created_at）归属周期。
	// 判定可能跨周补跑，这是已知的近似口径，文件里按「本周期新增候选的判定」读。
	judgeRows, err := db.Query(`SELECT judge_verdict, COUNT(DISTINCT id) FROM candidates
		WHERE created_at >= ? AND created_at < ? AND judge_verdict IN ('accept','reject','unsure')
		GROUP BY judge_verdict`, startSec, endSec)
	if err != nil {
		return nil, fmt.Errorf("统计 judge 判定: %w", err)
	}
	for judgeRows.Next() {
		var verdict string
		var n int
		if err := judgeRows.Scan(&verdict, &n); err != nil {
			judgeRows.Close()
			return nil, fmt.Errorf("统计 judge 判定: %w", err)
		}
		switch verdict {
		case "accept":
			m.JudgeAccept = n
		case "reject":
			m.JudgeReject = n
		case "unsure":
			m.JudgeUnsure = n
		}
	}
	if err := judgeRows.Err(); err != nil {
		judgeRows.Close()
		return nil, fmt.Errorf("统计 judge 判定: %w", err)
	}
	judgeRows.Close()

	err = db.QueryRow(`SELECT
		COUNT(DISTINCT CASE WHEN reason_codes_json LIKE '%review_action=confirm%' THEN memory_id END),
		COUNT(DISTINCT CASE WHEN reason_codes_json LIKE '%review_action=correct%' THEN memory_id END),
		COUNT(DISTINCT CASE WHEN reason_codes_json LIKE '%review_action=withdraw%' THEN memory_id END)
		FROM commit_decisions
		WHERE action = 'review_action' AND actor = 'human' AND memory_id <> ''
		  AND created_at >= ? AND created_at < ?`, startSec, endSec).
		Scan(&m.HumanConfirm, &m.HumanCorrect, &m.HumanWithdraw)
	if err != nil {
		return nil, fmt.Errorf("统计人工后审核: %w", err)
	}

	// 自动采纳按记忆实体去重：同一候选被重放裁决不会把数字抬高。
	if err = db.QueryRow(`SELECT COUNT(DISTINCT
			CASE WHEN memory_id <> '' THEN memory_id ELSE candidate_id END)
		FROM commit_decisions
		WHERE action = 'auto_commit' AND created_memory = 1 AND actor <> 'human'
		  AND created_at >= ? AND created_at < ?`, startSec, endSec).Scan(&m.AutoAdopted); err != nil {
		return nil, fmt.Errorf("统计自动采纳: %w", err)
	}

	// rejected/failed/quarantined 按「进入该状态的时间」归属周期。
	termRows, err := db.Query(`SELECT status, COUNT(*) FROM candidates
		WHERE decided_at IS NOT NULL AND decided_at >= ? AND decided_at < ?
		  AND status IN ('rejected','failed','quarantined')
		GROUP BY status`, startSec, endSec)
	if err != nil {
		return nil, fmt.Errorf("统计候选终态: %w", err)
	}
	for termRows.Next() {
		var status string
		var n int
		if err := termRows.Scan(&status, &n); err != nil {
			termRows.Close()
			return nil, fmt.Errorf("统计候选终态: %w", err)
		}
		switch status {
		case "rejected":
			m.CandidatesRejected = n
		case "failed":
			m.CandidatesFailed = n
		case "quarantined":
			m.CandidatesQuarantined = n
		}
	}
	if err := termRows.Err(); err != nil {
		termRows.Close()
		return nil, fmt.Errorf("统计候选终态: %w", err)
	}
	termRows.Close()

	// 记忆是产物的第一类，不是周期中间数据：四个数都是「关闭时刻的现状」，
	// 不按 created_at 过滤（否则历史记忆会被周期口径抹掉）。
	var withdrawn, superseded, expired sql.NullInt64
	if err = db.QueryRow(`SELECT
			COALESCE(SUM(CASE WHEN superseded_by IS NULL AND review_state <> 'withdrawn'
				AND (expires_at IS NULL OR expires_at > ?) THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN review_state = 'withdrawn' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN superseded_by IS NOT NULL THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN expires_at IS NOT NULL AND expires_at <= ? THEN 1 ELSE 0 END), 0)
		FROM memories`, nowSec, nowSec).
		Scan(&m.ActiveMemories, &withdrawn, &superseded, &expired); err != nil {
		return nil, fmt.Errorf("统计记忆状态: %w", err)
	}
	m.WithdrawnMemories = int(withdrawn.Int64)
	m.SupersededMemories = int(superseded.Int64)
	m.ExpiredMemories = int(expired.Int64)

	// 积压是全库现状（不按周期切）：它是「关闭时还压着多少」，不是本周新增。
	var oldest sql.NullInt64
	if err = db.QueryRow(`SELECT COUNT(*), MIN(created_at) FROM candidates WHERE status = 'pending'`).
		Scan(&m.PendingBacklog, &oldest); err != nil {
		return nil, fmt.Errorf("统计 pending 积压: %w", err)
	}
	if oldest.Valid && oldest.Int64 > 0 {
		if age := now.Sub(time.Unix(oldest.Int64, 0)); age > 0 {
			m.OldestPendingAge = age
		}
	}

	if err = collectReadMetrics(db, startSec, endSec, m); err != nil {
		return nil, err
	}

	// flow 检查是整库只读诊断，不是周期切片；失败只记 FlowError，不让关闭失败。
	// profile=prod + AllowEmpty：冷启动库不该因为「还没有样本」被判成指标错误。
	if snap, ferr := eval.LoadFlowSnapshot(db, nowSec); ferr != nil {
		m.FlowError = ferr.Error()
	} else {
		rep := eval.CheckFlowWithOptions(snap, end.Sub(start), eval.FlowOptions{
			Profile: "prod", AllowEmpty: true,
		})
		m.FlowPassed, m.FlowTotal = rep.Passed, len(rep.Checks)
	}
	return m, nil
}

// collectReadMetrics 取读侧检索数、空命中率与延迟分位数。
//
// 空命中只认 abstained_no_hit：abstained_low_quality 是「有命中但质量不够」，
// 混进来会把检索质量与阈值策略混成一个数。
func collectReadMetrics(db *sql.DB, startSec, endSec int64, m *PeriodMetrics) error {
	var empty int
	if err := db.QueryRow(`SELECT COUNT(*),
			COALESCE(SUM(CASE WHEN outcome = 'abstained_no_hit' THEN 1 ELSE 0 END), 0)
		FROM read_traces WHERE query_gate = 'run' AND created_at >= ? AND created_at < ?`,
		startSec, endSec).Scan(&m.Retrievals, &empty); err != nil {
		return fmt.Errorf("统计读侧检索: %w", err)
	}
	if m.Retrievals > 0 {
		m.EmptyHitRate = float64(empty) / float64(m.Retrievals)
	}

	rows, err := db.Query(`SELECT elapsed_ms FROM read_traces
		WHERE query_gate = 'run' AND created_at >= ? AND created_at < ?
		ORDER BY elapsed_ms ASC`, startSec, endSec)
	if err != nil {
		return fmt.Errorf("统计读侧延迟: %w", err)
	}
	defer rows.Close()
	var latencies []int64
	for rows.Next() {
		var ms int64
		if err := rows.Scan(&ms); err != nil {
			return fmt.Errorf("统计读侧延迟: %w", err)
		}
		latencies = append(latencies, ms)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("统计读侧延迟: %w", err)
	}
	// 查询已按升序返回，直接按最近秩取分位。
	m.LatencyP50MS = nearestRank(latencies, 0.50)
	m.LatencyP95MS = nearestRank(latencies, 0.95)
	return nil
}

// nearestRank 用最近秩法取分位（已排序输入）：idx = ceil(p*n)-1。
// 4 个样本时 p50 取第 2 个、p95 取第 4 个，比线性插值更容易与人工核对。
func nearestRank(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// countPeriodRows 是单值计数的统一入口，省掉每处 QueryRow+Scan 的重复。
func countPeriodRows(db *sql.DB, query string, args ...any) (int, error) {
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}
