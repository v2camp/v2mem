package store

// S10a 复核数据面：记忆的人工后审核状态、候选的 failed/quarantined 两档，
// 以及给 CLI/MCP 复用的四态投影（pending / summary / quarantined / failed）。
//
// 口径来源 docs/design-data-lifecycle.md §2.1 / §6.4：
//   - 未审核记忆**立即成为最终记忆**并进检索，积压不能从 pending 搬进另一个看不见的队列；
//   - 撤回（withdrawn）立即退出主检索，但行与证据保留（可追溯、可 restore）；
//   - 直写默认视为人工已审核，只有**可证明的直写来源**在迁移时回填 confirmed。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/commit"
	"github.com/v2camp/v2mem/internal/scrub"
	"github.com/v2camp/v2mem/internal/similarity"
)

// 记忆的人工后审核状态。” 表示未审核（直写来源之外的默认值）。
const (
	ReviewStateNone      = ""
	ReviewStateConfirmed = "confirmed"
	ReviewStateCorrected = "corrected"
	ReviewStateWithdrawn = "withdrawn"
)

// 复核队列的四个分段名。CLI `mem review ls --state` 与 MCP review_ls 共用这一套字面值。
const (
	ReviewQueuePending     = "pending"
	ReviewQueueSummary     = "summary"
	ReviewQueueQuarantined = "quarantined"
	ReviewQueueFailed      = "failed"
	ReviewQueueAll         = "all"
)

// directWriteSourcesSQL 是「可证明的直写来源」白名单（SQL IN 列表）。
//
// 只收 mem add / mcp add / ingest 直接落 memories 的 source 取值域
// （与 cmd/mem 的 `--source` 帮助文本一致）。distill-accept 是复核通道的产物，
// 空 source 是迁移前旧行——两者都无从证明「人看过」，一律留未审核。
const directWriteSourcesSQL = "('human','llm','ingest','harness-summary','bench','test')"

// isDirectWriteSource 与 directWriteSourcesSQL 同源（Go 侧版本），供写入路径判定。
func isDirectWriteSource(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "human", "llm", "ingest", "harness-summary", "bench", "test":
		return true
	}
	return false
}

// ReviewItem 是复核队列的一行投影。四态共用同一个形状：
// 前端/模型只需要认一套字段，不必为每种状态各写一套解析。
type ReviewItem struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Scope  string `json:"scope"`
	Status string `json:"status"`
	// Project/Content/CreatedAt 仅候选态填充：`mem review ls` 承接原 candidates ls
	// 的人与巡检视图（R8 按工程积压、R9 载荷残留、R15 TTL），不再有第二个命令面。
	Project   string `json:"project,omitempty"`
	Content   string `json:"content,omitempty"`
	CreatedAt int64  `json:"created_at,omitempty"`
	// AttributedTo 只参与 Reviewable 计算，不随 JSON 外泄。
	AttributedTo string `json:"-"`
	// Reviewable 由 CLI 用 internal/distill 的现行准入判据补算；store 不 import
	// distill（会形成循环），故不在这里算。
	Reviewable *bool `json:"reviewable,omitempty"`
	// StatusReason 是候选最后一次失败/隔离的原因（pending/summary 为空）。
	StatusReason string `json:"status_reason,omitempty"`
	Attempt      int    `json:"attempt"`
	// AgeSeconds 是这一行进入当前状态后过了多久（候选按 created_at，
	// 复核摘要按模型那次裁决的时间）。由调用方决定怎么展示（天/小时）。
	AgeSeconds int64 `json:"age_seconds"`
	// MemoryID 只在已落库的行上有值（摘要态必填），候选态通常为空。
	MemoryID string `json:"memory_id,omitempty"`
	// Actor/Action 是该行最近一次裁决；没有裁决留空。
	Actor  string `json:"actor,omitempty"`
	Action string `json:"action,omitempty"`
	// JudgeVerdict 是判定器的初判（accept/reject/unsure）；空表示模型还没跑过。
	JudgeVerdict string `json:"judge_verdict,omitempty"`
}

// ReviewQueue 是四态视图的完整投影，可直接 JSON 序列化。
//
// States 恒含四个键（空态是 []，不是 null）：输出形状稳定，前端不必判空分支。
// Counts 恒为全量计数，**不受 --state 与 limit 影响**——一屏能看到别处还压着多少等人工项。
type ReviewQueue struct {
	States map[string][]ReviewItem `json:"states"`
	Counts map[string]int          `json:"counts"`
}

// ReviewQueueStates 返回四个分段的固定顺序，供 CLI 渲染与 JSON 键校验。
func ReviewQueueStates() []string {
	return []string{ReviewQueuePending, ReviewQueueSummary, ReviewQueueQuarantined, ReviewQueueFailed}
}

// ensureReviewSchema 给旧库补 S10a 的列与索引，并在补列的那一次回填直写来源。
//
// 为什么不把列/索引写进 schema.sql：schema.sql 只对新建库生效，存量库恰恰是最需要
// 补齐的那批；而索引写在建表脚本里会先于 ALTER 执行，旧库还没有列时直接让 Open 失败。
func ensureReviewSchema(db *sql.DB) error {
	added, err := ensureColumnAdded(db, "memories", "review_state", "TEXT NOT NULL DEFAULT ''")
	if err != nil {
		return err
	}
	cols := []struct{ table, column, ddl string }{
		{"memories", "reviewed_at", "INTEGER NOT NULL DEFAULT 0"},
		{"memories", "reviewed_by", "TEXT NOT NULL DEFAULT ''"},
		{"candidates", "status_reason", "TEXT NOT NULL DEFAULT ''"},
		{"candidates", "judge_reason", "TEXT NOT NULL DEFAULT ''"},
		{"candidates", "attempt", "INTEGER NOT NULL DEFAULT 0"},
		{"commit_decisions", "model_tag", "TEXT NOT NULL DEFAULT ''"},
		{"commit_decisions", "created_memory", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, c := range cols {
		if err := ensureColumn(db, c.table, c.column, c.ddl); err != nil {
			return err
		}
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS ix_mem_review_state ON memories(review_state)`); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS ix_commit_model ON commit_decisions(model_tag, action)`); err != nil {
		return err
	}
	if added {
		return backfillDirectWriteReviews(db)
	}
	return nil
}

// ensureColumnAdded 与 ensureColumn 等价，但额外报告「这一列是不是这次刚加上」。
// 迁移期的一次性数据修补必须挂在「刚加上」这个事实上，否则每次 Open 都会重跑——
// 人工撤回过的行会被下一次打开悄悄改回 confirmed。
func ensureColumnAdded(db *sql.DB, table, column, ddl string) (bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return false, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if _, err := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, ddl)); err != nil {
		return false, err
	}
	return true, nil
}

// backfillDirectWriteReviews 只把**可证明的直写来源**标成已审核。
//
// reviewed_by 写的是来源标记而不是人名：迁移期没有「谁审的」这回事，
// 能证明的只有「这一行是从直写通道进来的」。distill/proposal 通道一律留 ”，
// 全库历史一律标已审核会让复核摘要（summary）永远看不到模型写入的行。
func backfillDirectWriteReviews(db *sql.DB) error {
	_, err := db.Exec(`UPDATE memories
		SET review_state = ?, reviewed_at = created_at, reviewed_by = 'direct-write'
		WHERE review_state = '' AND source IN `+directWriteSourcesSQL,
		ReviewStateConfirmed)
	return err
}

// SetMemoryReviewState 设置一条记忆的人工后审核状态。
//
// state 只认 ”/confirmed/corrected/withdrawn：自由文本会让「撤回」变成搜不到的错别字。
// by/now 由调用方给（CLI 传 actor 与当前时间），这里不自己猜时钟。
func (s *Store) SetMemoryReviewState(id, state, by string, now int64) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("缺少记忆 id")
	}
	switch state {
	case ReviewStateNone, ReviewStateConfirmed, ReviewStateCorrected, ReviewStateWithdrawn:
	default:
		return fmt.Errorf("非法 review_state: %q（可选：''|confirmed|corrected|withdrawn）", state)
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	res, err := s.db.Exec(`UPDATE memories SET review_state = ?, reviewed_at = ?, reviewed_by = ?
		WHERE id = ?`, state, now, strings.TrimSpace(by), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("未找到记忆: %s", id)
	}
	return nil
}

// MarkCandidateFailed 把候选标成 failed：可重试，attempt 递增，原因落 status_reason。
//
// 只允许从 pending/failed 进入：accepted/rejected/expired/quarantined 都有明确结论，
// 被这里改写成 failed 等于把已有裁决抹平。0 行更新一律报 ErrCandidateClosed，
// 让调用方知道「状态没动」而不是以为写成功了。
func (s *Store) MarkCandidateFailed(id, reason string) error {
	return s.markCandidateTerminal(id, "failed", reason)
}

// MarkCandidateQuarantined 把候选标成 quarantined：终态，只能人工确认修复后显式重放。
//
// 与 failed 的差别只有一处：failed 还能再进来一次（attempt 继续涨），
// quarantined 进来第二次就是调用方的错——它已经不在自动重试队列里了。
func (s *Store) MarkCandidateQuarantined(id, reason string) error {
	return s.markCandidateTerminal(id, "quarantined", reason)
}

func (s *Store) markCandidateTerminal(id, status, reason string) error {
	return s.markCandidateTerminalTx(context.Background(), s.db, id, status, reason)
}

// markCandidateTerminalTx 是事务版，供复核动作面在单事务里复用（judge 非法输出链路、
// 撤回候选恢复等）。逻辑与 markCandidateTerminal 完全一致，只是执行者换成事务连接。
func (s *Store) markCandidateTerminalTx(ctx context.Context, q sqlQuerier, id, status, reason string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("缺少候选 id")
	}
	// 只允许 pending/failed 进入：其余状态都有明确结论，被改写成 failed/quarantined
	// 等于把已有裁决抹平（accepted 的记忆还在库里，状态却说它没成）。
	res, err := q.ExecContext(ctx, `UPDATE candidates
		SET status = ?, status_reason = ?, attempt = attempt + 1, decided_at = ?
		WHERE id = ? AND status IN ('pending', 'failed')`,
		status, strings.TrimSpace(reason), time.Now().Unix(), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: 候选 %s 不能在当前状态转入 %s", ErrCandidateClosed, id, status)
	}
	return nil
}

// ListReviewQueue 返回四态视图。state 取 all|pending|summary|quarantined|failed。
//
// 只做查询与投影，判定口径全部写在这里而不是 CLI：
// 未来 MCP 的 review_ls 直接复用，避免「同一状态两处给不同数」。
// limit 按**每个分段**截断（一屏四段各自的前 N 条），计数不受 limit 影响。
func (s *Store) ListReviewQueue(state string, limit int) (*ReviewQueue, error) {
	state = strings.ToLower(strings.TrimSpace(state))
	if state == "" {
		state = ReviewQueueAll
	}
	switch state {
	case ReviewQueueAll, ReviewQueuePending, ReviewQueueSummary, ReviewQueueQuarantined, ReviewQueueFailed:
	default:
		return nil, fmt.Errorf("非法复核状态: %q（可选：all|pending|summary|quarantined|failed）", state)
	}
	if limit <= 0 {
		limit = 50
	}
	now := time.Now().Unix()
	q := &ReviewQueue{
		States: make(map[string][]ReviewItem, 4),
		Counts: make(map[string]int, 4),
	}
	// 先建齐四个键：空态必须输出 [] 而不是 null。
	for _, st := range ReviewQueueStates() {
		q.States[st] = []ReviewItem{}
	}

	for _, st := range ReviewQueueStates() {
		if st == ReviewQueueSummary {
			// count 与 list 必须同源：一次取全量，计数就是 len，列表取前 limit 条。
			// S10a 的遗留是 count 只 JOIN memories、list 还 INNER JOIN candidates，
			// 候选被 GC 后出现「计数 1、列表 0」。这里从根上消除第二套口径。
			items, err := s.reviewSummaryItems(now)
			if err != nil {
				return nil, err
			}
			q.Counts[st] = len(items)
			if state != ReviewQueueAll && state != st {
				continue
			}
			if len(items) > limit {
				items = items[:limit]
			}
			q.States[st] = items
			continue
		}
		n, err := s.countReviewState(st)
		if err != nil {
			return nil, err
		}
		q.Counts[st] = n
		if state != ReviewQueueAll && state != st {
			continue
		}
		items, err := s.listReviewState(st, limit, now)
		if err != nil {
			return nil, err
		}
		q.States[st] = items
	}
	return q, nil
}

func (s *Store) countReviewState(state string) (int, error) {
	var q string
	switch state {
	case ReviewQueuePending:
		// pending 段 = 「还没结论、等人工/重判」：模型没跑（''）或模型拿不定主意（unsure）。
		q = `SELECT COUNT(*) FROM candidates WHERE status = 'pending' AND judge_verdict IN ('', 'unsure')`
	case ReviewQueueQuarantined:
		q = `SELECT COUNT(*) FROM candidates WHERE status = 'quarantined'`
	case ReviewQueueFailed:
		q = `SELECT COUNT(*) FROM candidates WHERE status = 'failed'`
	default:
		return 0, fmt.Errorf("未知复核状态: %s", state)
	}
	var n int
	if err := s.db.QueryRow(q).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// modelAutoActor / judgeActor 分别与 commit.ActorModelAuto / commit.ActorJudge 同值。
// store 不 import commit 的常量表只是为了避免把 SQL 字符串拼成变量；
// 两处一致性由 cmd/mem 的测试守卫。
const (
	modelAutoActor = "model-auto"
	judgeActor     = "judge"
)

func (s *Store) listReviewState(state string, limit int, now int64) ([]ReviewItem, error) {
	switch state {
	case ReviewQueuePending, ReviewQueueQuarantined, ReviewQueueFailed:
		return s.listReviewCandidates(state, limit, now)
	}
	return nil, fmt.Errorf("未知复核状态: %s", state)
}

func (s *Store) listReviewCandidates(state string, limit int, now int64) ([]ReviewItem, error) {
	q := `SELECT c.id, c.kind, c.scope, c.status, c.status_reason, c.attempt, c.created_at,
			COALESCE(c.memory_id, ''), COALESCE(d.actor, ''), COALESCE(d.action, ''),
			c.project, c.content, c.attributed_to, c.judge_verdict
		FROM candidates c
		LEFT JOIN commit_decisions d ON d.id = (
			SELECT d2.id FROM commit_decisions d2 WHERE d2.candidate_id = c.id
			ORDER BY d2.created_at DESC, d2.revision DESC, d2.id DESC LIMIT 1)
		WHERE c.status = ?`
	args := []any{state}
	if state == ReviewQueuePending {
		// pending 段 = 「还没结论」：模型没跑（''）或模型拿不定主意（unsure）。
		// accept/reject 已有明确初判，留在人工裁决队列而不是这里。
		q += ` AND c.judge_verdict IN ('', 'unsure')`
	}
	q += ` ORDER BY c.created_at ASC, c.id ASC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReviewItem{}
	for rows.Next() {
		var it ReviewItem
		var createdAt int64
		if err := rows.Scan(&it.ID, &it.Kind, &it.Scope, &it.Status, &it.StatusReason,
			&it.Attempt, &createdAt, &it.MemoryID, &it.Actor, &it.Action,
			&it.Project, &it.Content, &it.AttributedTo, &it.JudgeVerdict); err != nil {
			return nil, err
		}
		it.CreatedAt = createdAt
		it.AgeSeconds = ageSeconds(now, createdAt)
		out = append(out, it)
	}
	return out, rows.Err()
}

// reviewSummaryItems 是复核摘要的**唯一**查询口径：count 与 list 都从这里取。
//
// 只 JOIN memories，不 JOIN candidates：候选是终态账，会被 GC 清掉；摘要关心的是
// 「哪条记忆还没人看过」，记忆行与裁决账才是真源。kind/scope 也从 memories 取。
// 这从根上修掉 S10a 的「count 1、list 0」：两处不再有各自的 JOIN 集合。
//
// 摘要只放三类（docs/design-data-lifecycle.md §6.4，默认信任其余 model-auto 产物）：
//  1. 低置信：理由码含糊 / self-score 低（low_confidence / unsure / vague_reason / self_score_low）；
//  2. 冲突标记：action=conflict 或理由码含 conflict；
//  3. 高影响抽样：global/cross_project/decision/preference/rule，按 hash(memory_id)%10==0
//     确定性抽约 10%，不引状态列（同一 id 在任何机器、任何重跑结论一致）。
//
// 一个记忆可能被多次 model-auto 裁决（重放、多候选收敛），取每个记忆最近一条裁决。
func (s *Store) reviewSummaryItems(now int64) ([]ReviewItem, error) {
	rows, err := s.db.Query(`SELECT d.memory_id, m.kind, m.scope, d.action,
			d.reason_codes_json, d.actor, d.created_at
		FROM commit_decisions d
		JOIN memories m ON m.id = d.memory_id
		WHERE d.actor IN (?, ?) AND m.review_state = '' AND d.memory_id <> ''
		  AND d.id = (
			SELECT d2.id FROM commit_decisions d2
			WHERE d2.memory_id = d.memory_id AND d2.actor IN (?, ?)
			ORDER BY d2.created_at DESC, d2.revision DESC, d2.id DESC LIMIT 1)
		ORDER BY d.created_at ASC, d.memory_id ASC`,
		modelAutoActor, judgeActor, modelAutoActor, judgeActor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReviewItem{}
	for rows.Next() {
		var it ReviewItem
		var action, reasonsJSON string
		var at int64
		if err := rows.Scan(&it.MemoryID, &it.Kind, &it.Scope, &action,
			&reasonsJSON, &it.Actor, &at); err != nil {
			return nil, err
		}
		var reasons []string
		_ = json.Unmarshal([]byte(reasonsJSON), &reasons)
		if !reviewSummaryEligible(it.MemoryID, reasons, action, it.Kind, it.Scope) {
			continue
		}
		it.ID = it.MemoryID
		it.Status = "accepted"
		it.Action = action
		it.AgeSeconds = ageSeconds(now, at)
		out = append(out, it)
	}
	return out, rows.Err()
}

// lowConfidenceReasons 是「模型自己没把握」的闭集理由码，命中即必进摘要。
var lowConfidenceReasons = map[string]bool{
	"low_confidence": true, "unsure": true, "vague_reason": true, "self_score_low": true,
}

// reviewSummaryEligible 是三类判定的唯一入口（纯函数，count 与 list 共用）。
func reviewSummaryEligible(memoryID string, reasons []string, action, kind, scope string) bool {
	// 冲突标记优先，必进。
	if strings.EqualFold(strings.TrimSpace(action), "conflict") || hasReason(reasons, "conflict") {
		return true
	}
	// 低置信，必进。
	for _, r := range reasons {
		if lowConfidenceReasons[strings.ToLower(strings.TrimSpace(r))] {
			return true
		}
	}
	// 高影响抽样：确定性约 10%。
	if highImpactKindOrScope(kind, scope) {
		return sampleHighImpact(memoryID)
	}
	// 其余 model-auto 产物默认信任，不进摘要（例行审核队列是反模式）。
	return false
}

func hasReason(reasons []string, want string) bool {
	for _, r := range reasons {
		if strings.EqualFold(strings.TrimSpace(r), want) {
			return true
		}
	}
	return false
}

func highImpactKindOrScope(kind, scope string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "decision", "preference", "rule":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "global", "cross_project":
		return true
	}
	return false
}

// sampleHighImpact 按 hash(memory_id)%10==0 确定性抽约 10%（§6.4）。
//
// 用 sha256 首字节而不是随机数：同一 id 在任何机器、任何重跑都得到同一结论，
// 且不需要额外状态列、不会因 limit/--state 漂移。256 个取值里约 26 个命中 ≈ 10%。
func sampleHighImpact(memoryID string) bool {
	sum := sha256.Sum256([]byte(memoryID))
	return sum[0]%10 == 0
}

// ageSeconds 让「年龄」永不为负：客户机时钟回拨不该显示成「-3 天」。
func ageSeconds(now, at int64) int64 {
	if at <= 0 || now <= at {
		return 0
	}
	return now - at
}

// ---------- S10b 复核动作面（§6.4 / §11.1） ----------

// 人工后审核动作的闭集字面值。动作本身写进 commit_decisions.reason_codes_json，
// 不新增 schema 列，也不改 audit.go 的 Summarize。
const (
	ReviewActionConfirm  = "confirm"
	ReviewActionCorrect  = "correct"
	ReviewActionWithdraw = "withdraw"
	ReviewActionRestore  = "restore"
)

// reviewActionAudit 是承载人工后审核动作的裁决账 action 值。
// 一律配 actor=human（任务口径：新增审计事件用 commit_decisions 承载，不改 Summarize）。
const reviewActionAudit = "review_action"

// MemoryReviewInput 是一次人工后审核动作的输入。
type MemoryReviewInput struct {
	MemoryID string
	Action   string
	Content  string // correct：人工修订后的正文
	Reason   string // withdraw：撤回原因
	Actor    string // 默认 human
	Now      int64  // <=0 由 store 取当前时间
	ModelTag string // 可选：写进裁决账，供 stats 按版本归因
}

// MemoryReviewState 是动作前后的一行快照，供 --json 与审计比较。
type MemoryReviewState struct {
	ReviewState string `json:"review_state"`
	ReviewedAt  int64  `json:"reviewed_at"`
	ReviewedBy  string `json:"reviewed_by"`
	Content     string `json:"content,omitempty"`
}

// MemoryReviewReport 是一次动作的完整回报（--json 直接输出）。
type MemoryReviewReport struct {
	Action             string            `json:"action"`
	MemoryID           string            `json:"memory_id"`
	Before             MemoryReviewState `json:"before"`
	After              MemoryReviewState `json:"after"`
	AffectedCandidates []string          `json:"affected_candidates"`
	Reason             string            `json:"reason,omitempty"`
}

type memoryReviewRow struct {
	content, state, by string
	hash, provenance   string
	at                 int64
}

func (s *Store) memoryReviewByID(ctx context.Context, q sqlQuerier, id string) (memoryReviewRow, error) {
	var r memoryReviewRow
	err := q.QueryRowContext(ctx,
		`SELECT content, review_state, reviewed_at, reviewed_by,
		        content_hash, COALESCE(provenance, '') FROM memories WHERE id = ?`, id).
		Scan(&r.content, &r.state, &r.at, &r.by, &r.hash, &r.provenance)
	if errors.Is(err, sql.ErrNoRows) {
		return r, fmt.Errorf("未找到记忆: %s", id)
	}
	return r, err
}

// mergeProvenanceAttribution 把一次采纳的归因并入 provenance JSON。
//
// 归因前移的目的：commit_decisions 只保留 7 天，按版本回滚与标定统计不能依赖它。
// 已有键（source/preview/original_hash 等）原样保留；旧行的非 JSON 自由文本包一层
// legacy 键，不丢信息。modelTag 为空（人工 accept）时不写空的 model_tag /
// prompt_version / prompt_hash 键，避免把「没有归因」伪装成一次模型版本。
//
// prompt_hash 目前是 model_tag 的稳定指纹：提示词还没文件化，没有独立的提示词正文
// 可哈希；等提示词文件化后换成对真实 prompt 内容做 sha256。prompt_version 取
// model_tag 中 @ 之后的部分（model@promptver 约定）。
func mergeProvenanceAttribution(raw, actor, modelTag string) string {
	m := map[string]any{}
	if s := strings.TrimSpace(raw); s != "" {
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			m = map[string]any{"legacy": s}
		} else if m == nil {
			// 旧行可能是字面量 null：解出来是 nil map，赋值会 panic。
			m = map[string]any{}
		}
	}
	if a := strings.TrimSpace(actor); a != "" {
		m["actor"] = a
	}
	if tag := strings.TrimSpace(modelTag); tag != "" {
		m["model_tag"] = tag
		if at := strings.LastIndex(tag, "@"); at >= 0 {
			if v := strings.TrimSpace(tag[at+1:]); v != "" {
				m["prompt_version"] = v
			}
		}
		sum := sha256.Sum256([]byte(tag))
		m["prompt_hash"] = fmt.Sprintf("%x", sum)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return string(b)
}

// mergeAcceptProvenance 读取记忆现有 provenance（为空时用 base）并并入归因。
// base 是本次证据链生成的 provenance；已有非空 provenance 优先，保留别处写下的
// 证据链（同一记忆可能由多个候选收敛而来）。
func mergeAcceptProvenance(ctx context.Context, q sqlQuerier, memoryID, base, actor, modelTag string) (string, error) {
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(provenance, '') FROM memories WHERE id = ?`,
		memoryID).Scan(&raw); err != nil {
		return "", err
	}
	if strings.TrimSpace(raw) != "" {
		base = raw
	}
	merged := mergeProvenanceAttribution(base, actor, modelTag)
	if _, err := q.ExecContext(ctx, `UPDATE memories SET provenance = ? WHERE id = ?`, merged, memoryID); err != nil {
		return "", err
	}
	return merged, nil
}

// provenanceWithOriginalHash 把「修正前的 content_hash」并入 provenance。
//
// content_hash 同时是跨设备归并的身份键（sync.go 头部），人工修正会让本机换一个
// 身份；original_hash 让 sync 与排障还能回答「这条是哪条改写来的」。只写一次：
// 连续修正保留最初那次的 hash，而不是被上一次的中间值覆盖。
func provenanceWithOriginalHash(raw, originalHash string) string {
	originalHash = strings.TrimSpace(originalHash)
	if originalHash == "" {
		return raw
	}
	m := map[string]any{}
	if s := strings.TrimSpace(raw); s != "" {
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			// 旧行可能是非 JSON 的自由文本：不丢它，包一层保留。
			m = map[string]any{"legacy": s}
		}
	}
	if _, ok := m["original_hash"]; !ok {
		m["original_hash"] = originalHash
	}
	b, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return string(b)
}

// ApplyMemoryReview 在单事务里完成一次人工后审核动作：状态迁移 +（withdraw）候选
// 恢复明确终态 + 一条 review_action 裁决账。全部校验在事务内读到的当前行上做，
// 避免并发下「读到旧状态、覆写别人的决定」。
func (s *Store) ApplyMemoryReview(in MemoryReviewInput) (*MemoryReviewReport, error) {
	in.MemoryID = strings.TrimSpace(in.MemoryID)
	if in.MemoryID == "" {
		return nil, errors.New("缺少记忆 id")
	}
	// 与其他读入口一致支持前缀：mem ls 默认只展示前 8 位，复核动作必须能直接接住它，
	// 否则用户得先 mem show 拿全 id 才能动作——这正是「不便于追踪」的一处断裂。
	resolved, err := s.resolveID(in.MemoryID)
	if err != nil {
		return nil, err
	}
	in.MemoryID = resolved
	// 写库前统一打码：correct 的正文与 withdraw 的原因都来自用户输入，
	// 不能让明文密钥进 memories.content 或 commit_decisions.reason_codes_json。
	in.Content = scrub.Apply(in.Content, false)
	in.Reason = scrub.Apply(in.Reason, false)
	switch in.Action {
	case ReviewActionConfirm, ReviewActionCorrect, ReviewActionWithdraw, ReviewActionRestore:
	default:
		return nil, fmt.Errorf("非法复核动作 %q（可选：confirm|correct|withdraw|restore）", in.Action)
	}
	if in.Action == ReviewActionCorrect && strings.TrimSpace(in.Content) == "" {
		return nil, errors.New("correct 需要 --content 人工修订正文")
	}
	if in.Actor == "" {
		in.Actor = "human"
	}
	if in.Now <= 0 {
		in.Now = time.Now().Unix()
	}

	var rep *MemoryReviewReport
	err = s.withImmediateTx(func(ctx context.Context, q sqlQuerier) error {
		cur, err := s.memoryReviewByID(ctx, q, in.MemoryID)
		if err != nil {
			return err
		}
		before := MemoryReviewState{
			ReviewState: cur.state, ReviewedAt: cur.at, ReviewedBy: cur.by, Content: cur.content,
		}
		after := before
		switch in.Action {
		case ReviewActionRestore:
			if cur.state != ReviewStateWithdrawn {
				return fmt.Errorf("记忆 %s 当前 review_state=%q，restore 只能用于已撤回的记忆", in.MemoryID, cur.state)
			}
			// 撤回的逆动作：回到未审核并清掉 reviewed_*。
			after = MemoryReviewState{Content: cur.content}
		case ReviewActionWithdraw:
			if cur.state == ReviewStateWithdrawn {
				return fmt.Errorf("记忆 %s 已撤回，不得重复撤回", in.MemoryID)
			}
			after.ReviewState, after.ReviewedAt, after.ReviewedBy = ReviewStateWithdrawn, in.Now, in.Actor
		case ReviewActionConfirm:
			if cur.state == ReviewStateWithdrawn {
				return fmt.Errorf("记忆 %s 已撤回，请先 restore 再确认", in.MemoryID)
			}
			after.ReviewState, after.ReviewedAt, after.ReviewedBy = ReviewStateConfirmed, in.Now, in.Actor
		case ReviewActionCorrect:
			if cur.state == ReviewStateWithdrawn {
				return fmt.Errorf("记忆 %s 已撤回，请先 restore 再修正", in.MemoryID)
			}
			after.ReviewState, after.ReviewedAt, after.ReviewedBy = ReviewStateCorrected, in.Now, in.Actor
			after.Content = strings.TrimSpace(in.Content)
		}

		if in.Action == ReviewActionCorrect {
			// 修正后的正文是新的内容指纹：content_hash 必须跟着变。否则
			// 「同 (content_hash, project) 不重复」仍按旧文本判定，库里会同时存在
			// 「旧 hash + 新正文」和「新 hash 的同内容候选」两个身份。
			// 原始 hash 留在 provenance.original_hash，跨设备仍能认出这是哪一条。
			newHash := HashOf(after.Content)
			var conflict string
			switch err := q.QueryRowContext(ctx, `SELECT id FROM memories
				WHERE content_hash = ? AND id <> ?
				  AND project = (SELECT project FROM memories WHERE id = ?)`,
				newHash, in.MemoryID, in.MemoryID).Scan(&conflict); {
			case err == nil:
				return fmt.Errorf("修正后的正文与记忆 %s 内容相同，应先撤回本条再合并到该条", conflict)
			case errors.Is(err, sql.ErrNoRows):
			default:
				return err
			}
			// content_idx 必须同步，FTS 触发器据此重建索引。
			if _, err := q.ExecContext(ctx, `UPDATE memories
				SET content = ?, content_idx = ?, content_hash = ?, provenance = ?,
				    review_state = ?, reviewed_at = ?, reviewed_by = ?, updated_at = ?
				WHERE id = ?`, after.Content, indexText(after.Content), newHash,
				provenanceWithOriginalHash(cur.provenance, cur.hash),
				after.ReviewState, after.ReviewedAt, after.ReviewedBy, in.Now, in.MemoryID); err != nil {
				return err
			}
			// 签名与正文同事务更新。sync.go 头部约定「凡是改 content 的分支都会同步
			// mem_sigs 签名与 content_idx」，这里此前漏了签名：修正过的记忆仍拿旧文本
			// 的 MinHash 参与模糊检索，改完反而搜不到。content_hash 不动——它是身份键，
			// 人工换写法不改变「这是哪条事实」。
			if _, err := q.ExecContext(ctx,
				`INSERT OR REPLACE INTO mem_sigs(memory_id, sig) VALUES (?, ?)`,
				in.MemoryID, encodeSig(similarity.Sign(after.Content))); err != nil {
				return err
			}
		} else if _, err := q.ExecContext(ctx, `UPDATE memories
			SET review_state = ?, reviewed_at = ?, reviewed_by = ? WHERE id = ?`,
			after.ReviewState, after.ReviewedAt, after.ReviewedBy, in.MemoryID); err != nil {
			return err
		}

		affected := []string{}
		if in.Action == ReviewActionWithdraw {
			ids, err := s.recoverCandidatesForMemory(ctx, q, in.MemoryID, in.Reason, in.Now)
			if err != nil {
				return err
			}
			affected = ids
		}

		// 归因：未显式带 model_tag 时沿用产生该记忆的 model@promptver，
		// 让 restore（误拒回捞）等动作也能按版本计入标定统计。
		if strings.TrimSpace(in.ModelTag) == "" {
			var tag string
			_ = q.QueryRowContext(ctx, `SELECT model_tag FROM commit_decisions
				WHERE memory_id = ? AND model_tag <> '' ORDER BY created_at DESC, id DESC LIMIT 1`,
				in.MemoryID).Scan(&tag)
			in.ModelTag = tag
		}

		// 人工动作记一条 review_action：动作、前后状态、原提案（correct 的 before/after）、
		// 撤回原因都进 reason_codes_json，不新增 schema 列。
		reasons := []string{"review_action=" + in.Action,
			"before_state=" + before.ReviewState, "after_state=" + after.ReviewState}
		if in.Action == ReviewActionCorrect {
			reasons = append(reasons, "before="+truncateForAudit(before.Content),
				"after="+truncateForAudit(after.Content))
		}
		if r := strings.TrimSpace(in.Reason); r != "" {
			reasons = append(reasons, "reason="+r)
		}
		if err := s.recordReviewAction(ctx, q, in, reasons); err != nil {
			return err
		}

		rep = &MemoryReviewReport{
			Action: in.Action, MemoryID: in.MemoryID,
			Before: before, After: after,
			AffectedCandidates: affected, Reason: strings.TrimSpace(in.Reason),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rep, nil
}

// recordReviewAction 写一条 action=review_action 的裁决账。
//
// candidate_id 用 "review:<newID>" 而不是真实候选 id：这是**记忆级**动作而不是
// 候选裁决，挂到任何候选上都会让 eval flow 的 G9/G10 把它误读成一次裁决。
// memory_id 保留关联，按版本统计靠 model_tag；每次动作一条唯一 idempotency_key。
func (s *Store) recordReviewAction(ctx context.Context, q sqlQuerier, in MemoryReviewInput, reasons []string) error {
	raw, err := json.Marshal(reasons)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT OR IGNORE INTO commit_decisions(
		id, candidate_id, revision, evidence_hash, action, actor, reason_codes_json,
		memory_id, model_tag, created_memory, idempotency_key, created_at
	) VALUES (?,?,0,'',?,?,?,?,?,0,?,?)`,
		"dec_"+newID(), "review:"+newID(), reviewActionAudit, in.Actor,
		string(raw), in.MemoryID, strings.TrimSpace(in.ModelTag), "ra_"+newID(), in.Now)
	return err
}

// truncateForAudit 把正文收成有界片段：原提案/修订正文只用于比较，不该把整篇
// 记忆塞进 reason_codes_json。
func truncateForAudit(s string) string {
	r := []rune(s)
	if len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}

// recoverCandidatesForMemory 把产生该记忆的候选恢复 rejected 明确终态（withdraw /
// 按版本回滚共用）。放 review.go 而不是 candidates.go：这是复核动作面的专属迁移。
//
// 同时写一条 reject 终态裁决：eval flow 的 G9 要求 rejected 候选必须有匹配裁决，
// 这里不放宽 G 断言，也不用「为了过闸伪造裁决」——撤回记忆本就是人工否决了那条候选。
func (s *Store) recoverCandidatesForMemory(ctx context.Context, q sqlQuerier,
	memoryID, reason string, now int64) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, status FROM candidates WHERE memory_id = ?`, memoryID)
	if err != nil {
		return nil, err
	}
	type candRow struct{ id, status string }
	var cands []candRow
	for rows.Next() {
		var c candRow
		if err := rows.Scan(&c.id, &c.status); err != nil {
			rows.Close()
			return nil, err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	statusReason := "review_withdraw"
	if r := strings.TrimSpace(reason); r != "" {
		statusReason = r
	}
	out := []string{}
	for _, c := range cands {
		if c.status == "quarantined" {
			continue // 隔离是明确终态，撤回不得覆盖它
		}
		if _, err := q.ExecContext(ctx, `UPDATE candidates
			SET status = 'rejected', status_reason = ?, decided_at = ? WHERE id = ?`,
			statusReason, now, c.id); err != nil {
			return nil, err
		}
		// revision 用 0：不推进 CAS，也不与历史采纳裁决的 revision 混淆。
		if err := recordDecision(ctx, q, c.id, 0, "", commit.ActionReject, "human",
			[]string{"review_withdraw"}, memoryID, "", false); err != nil {
			return nil, err
		}
		out = append(out, c.id)
	}
	return out, nil
}

// ---------- 候选回捞（failed / unsure / rejected） ----------

// RequeueCandidate 把一条可回捞的候选放回 pending 重判。
//
// 可回捞的三种状态（与 docs/design-data-lifecycle.md §6.4 的样本来源对齐）：
//   - failed：上游故障（CLI 未认证、网络、模板漂移）留下的可重试项；
//   - pending + judge_verdict='unsure'：模型拿不定主意，人工要求再判一次；
//   - rejected：被 judge 或人工否决后反悔，需要单条回捞（批量走 rollback）。
//
// 与 RequeueFailedCandidate 同一条痕迹清理规则：attempt 归零、judge_* 清空、
// decided_at 清空、revision+1（并发裁决靠 CAS 落败），并记一条 reopen 裁决账。
// 放 review.go 而不是 judge.go：它是复核动作面的专属回捞路径。
func (s *Store) RequeueCandidate(idOrPrefix string) (*Candidate, error) {
	view, err := s.ResolveCandidate(idOrPrefix)
	if err != nil {
		return nil, err
	}
	var reasonCode string
	err = s.withImmediateTx(func(ctx context.Context, q sqlQuerier) error {
		var status, verdict string
		if err := q.QueryRowContext(ctx,
			`SELECT status, judge_verdict FROM candidates WHERE id = ?`, view.ID).
			Scan(&status, &verdict); err != nil {
			return err
		}
		switch {
		case status == "failed":
			reasonCode = "requeue_failed"
		case status == "pending" && verdict == "unsure":
			reasonCode = "requeue_unsure"
		case status == "rejected":
			reasonCode = "requeue_rejected"
		default:
			return fmt.Errorf("%w: 候选 %s 状态为 %s（判定 %q），只有 failed、unsure 或 rejected 可以 requeue",
				ErrCandidateClosed, view.ID, status, verdict)
		}
		res, err := q.ExecContext(ctx, `UPDATE candidates
			SET status = 'pending', decided_at = NULL, status_reason = '',
			    attempt = 0, judge_verdict = '', judge_model = '', judge_reason = '',
			    revision = revision + 1
			WHERE id = ? AND revision = ?`, view.ID, view.Revision)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: 候选 %s 在 requeue 期间被并发修改", ErrRevisionConflict, view.ID)
		}
		return recordDecision(ctx, q, view.ID, view.Revision, "",
			commit.ActionReopen, commit.ActorHuman, []string{reasonCode}, "", "", false)
	})
	if err != nil {
		return nil, err
	}
	return s.candidateByID(view.ID)
}

// ---------- 按版本回滚（§6.4 / §11.1） ----------

// RollbackReport 是按 model@promptver 回滚的完整回报（--json 直接输出）。
// 计数是数字，明细在 *_ids；matched = withdrawn + skipped + already。
//
// JudgeReopened/JudgeSkipped 是第二段（Judge 驳回）的计数，与上面记忆级口径并列：
// judge 驳回不新建记忆，只能把候选退回 pending，混进 matched 会让两件事都没法解释。
type RollbackReport struct {
	ModelTag      string `json:"model_tag"`
	Matched       int    `json:"matched"`
	Withdrawn     int    `json:"withdrawn"`
	Skipped       int    `json:"skipped"`
	Already       int    `json:"already"`
	Reopened      int    `json:"reopened"`
	JudgeReopened int    `json:"judge_reopened"`
	JudgeSkipped  int    `json:"judge_skipped"`
	// ProvenanceMatched 是只靠记忆 provenance 命中、第一段没找到的条数
	// （commit_decisions 已被 7 天保留清理时的主要路径）。这些行同时计入
	// Matched 与 Withdrawn/Skipped/Already。
	ProvenanceMatched int      `json:"provenance_matched"`
	DryRun            bool     `json:"dry_run"`
	WithdrawnIDs      []string `json:"withdrawn_ids"`
	SkippedIDs        []string `json:"skipped_ids"`
	AlreadyIDs        []string `json:"already_ids"`
	ReopenedIDs       []string `json:"reopened_ids"`
	JudgeReopenedIDs  []string `json:"judge_reopened_ids"`
	JudgeSkippedIDs   []string `json:"judge_skipped_ids"`
}

// RollbackModelTag 撤回某个 model@promptver 的自动产物（只撤回、不删行）。
//
// 三段命中，同一事务语义、同一份报告：
//  1. 记忆级：created_memory=1 且 model_tag 精确相等的自动记忆。人工已确认/修正的跳过
//     并报告（不得盲目删除），已撤回的计入 already；其余标 withdrawn + 候选回 rejected
//     + 写一条 reopen 决策（保 G9 口径）。
//  2. 候选级：该 tag 下 actor=judge 的 reject 且候选仍 rejected。人工之后接手过
//     （reopen/accept/reject）的跳过并报告；其余退回 pending 并记 reopen。
//  3. 记忆 provenance 补扫：commit_decisions 被 7 天保留清理后，按 memories.provenance
//     里前移的 model_tag 找回目标，规则与第一段相同；seen 去重，不重复动作。
//
// dryRun 时三段都只算报告、零业务写入；重跑因状态已变（withdrawn / pending）天然幂等。
func (s *Store) RollbackModelTag(modelTag string, dryRun bool, now int64) (*RollbackReport, error) {
	modelTag = strings.TrimSpace(modelTag)
	if modelTag == "" {
		return nil, errors.New("缺少 --model-tag")
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	rep := &RollbackReport{
		ModelTag: modelTag, DryRun: dryRun,
		WithdrawnIDs: []string{}, SkippedIDs: []string{}, AlreadyIDs: []string{}, ReopenedIDs: []string{},
		JudgeReopenedIDs: []string{}, JudgeSkippedIDs: []string{},
	}
	err := s.withImmediateTx(func(ctx context.Context, q sqlQuerier) error {
		rows, err := q.QueryContext(ctx, `SELECT d.memory_id, d.candidate_id
			FROM commit_decisions d
			JOIN memories m ON m.id = d.memory_id
			WHERE d.model_tag = ? AND d.created_memory = 1 AND d.memory_id <> ''
			ORDER BY d.memory_id, d.created_at`, modelTag)
		if err != nil {
			return err
		}
		type hit struct{ memID, candID string }
		var hits []hit
		for rows.Next() {
			var h hit
			if err := rows.Scan(&h.memID, &h.candID); err != nil {
				rows.Close()
				return err
			}
			hits = append(hits, h)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		// processHit 是记忆级命中共用的迁移：状态判定 + 撤回 + 候选恢复 + reopen。
		// 第一段（commit_decisions）与第三段（provenance）必须同一口径。
		processHit := func(memID string) error {
			var state string
			if err := q.QueryRowContext(ctx,
				`SELECT review_state FROM memories WHERE id = ?`, memID).Scan(&state); err != nil {
				return err
			}
			rep.Matched++
			switch state {
			case ReviewStateConfirmed, ReviewStateCorrected:
				rep.Skipped++
				rep.SkippedIDs = append(rep.SkippedIDs, memID)
				return nil // 人工决定不得被批量回滚覆盖
			case ReviewStateWithdrawn:
				rep.Already++
				rep.AlreadyIDs = append(rep.AlreadyIDs, memID)
				return nil
			}
			rep.Withdrawn++
			rep.WithdrawnIDs = append(rep.WithdrawnIDs, memID)
			if dryRun {
				return nil // 零写入：只报计划动作
			}
			if _, err := q.ExecContext(ctx, `UPDATE memories
				SET review_state = ?, reviewed_at = ?, reviewed_by = ? WHERE id = ?`,
				ReviewStateWithdrawn, now, "human", memID); err != nil {
				return err
			}
			ids, err := s.recoverCandidatesForMemory(ctx, q, memID, "review_rollback:"+modelTag, now)
			if err != nil {
				return err
			}
			for _, cid := range ids {
				// reopen 决策：把「这条按版本被重开/撤回」留在裁决历史里（保 G9 口径）。
				if err := recordDecision(ctx, q, cid, 0, "", commit.ActionReopen, "human",
					[]string{"review_rollback", modelTag}, memID, modelTag, false); err != nil {
					return err
				}
				rep.Reopened++
				rep.ReopenedIDs = append(rep.ReopenedIDs, cid)
			}
			return nil
		}

		seen := map[string]bool{}
		for _, h := range hits {
			if seen[h.memID] {
				continue // 同一记忆被多条裁决命中只处理一次
			}
			seen[h.memID] = true
			if err := processHit(h.memID); err != nil {
				return err
			}
		}

		// 第三段：按记忆 provenance 补扫。commit_decisions 被 7 天保留清理后，
		// 这是按版本回滚的唯一入口。SQL LIKE 只做粗筛（通配符只会多不会少），
		// 再解析 JSON 精确比对 model_tag，避免把相似 tag 误撤回。
		prows, err := q.QueryContext(ctx, `SELECT id, COALESCE(provenance, '') FROM memories
			WHERE provenance LIKE ?`, "%"+modelTag+"%")
		if err != nil {
			return err
		}
		var provIDs []string
		for prows.Next() {
			var id, prov string
			if err := prows.Scan(&id, &prov); err != nil {
				prows.Close()
				return err
			}
			if seen[id] {
				continue
			}
			var m map[string]any
			if json.Unmarshal([]byte(prov), &m) != nil {
				continue // legacy 非 JSON 行没有 model_tag，无从归因
			}
			if tag, _ := m["model_tag"].(string); strings.TrimSpace(tag) != modelTag {
				continue
			}
			provIDs = append(provIDs, id)
		}
		if err := prows.Err(); err != nil {
			prows.Close()
			return err
		}
		prows.Close()
		// 收齐后再逐条处理：避免在未关闭的 rows 上执行写语句。
		for _, id := range provIDs {
			seen[id] = true
			rep.ProvenanceMatched++
			if err := processHit(id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// 第二段：Judge 驳回的候选退回 pending。这类裁决 created_memory=0、没有 memory_id，
	// 进不了上面的记忆口径；回滚方式是 RollbackCandidate（不删记忆、expectedRevision CAS）。
	hits, err := s.judgeRejectHits(modelTag)
	if err != nil {
		return nil, err
	}
	for _, h := range hits {
		touched, err := s.humanTouchedAfter(h.candID, h.decidedAt)
		if err != nil {
			return nil, err
		}
		if touched {
			rep.JudgeSkipped++
			rep.JudgeSkippedIDs = append(rep.JudgeSkippedIDs, h.candID)
			continue // 人工已经接手，批量回滚不得覆盖
		}
		rep.JudgeReopened++
		rep.JudgeReopenedIDs = append(rep.JudgeReopenedIDs, h.candID)
		if dryRun {
			continue
		}
		if _, err := s.RollbackCandidate(h.candID, commit.ActorHuman, false, h.revision); err != nil {
			return nil, err
		}
	}
	return rep, nil
}

// judgeRejectHit 是一条待回滚的 Judge 驳回：candID 当前 revision 与最后一次
// judge reject 的时间（判断人工是否在其后接手）。
type judgeRejectHit struct {
	candID    string
	revision  int
	decidedAt int64
}

// judgeRejectHits 取该 tag 下「actor=judge 的 reject + 候选仍 rejected」的候选。
// 只认候选当前仍 rejected：已回滚成 pending / 人工改判过的不再出现，重跑天然幂等。
func (s *Store) judgeRejectHits(modelTag string) ([]judgeRejectHit, error) {
	rows, err := s.db.Query(`SELECT c.id, c.revision, MAX(d.created_at)
		FROM commit_decisions d
		JOIN candidates c ON c.id = d.candidate_id
		WHERE d.action = ? AND d.actor = ? AND d.model_tag = ? AND c.status = 'rejected'
		GROUP BY c.id, c.revision
		ORDER BY c.id`, string(commit.ActionReject), commit.ActorJudge, modelTag)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []judgeRejectHit
	for rows.Next() {
		var h judgeRejectHit
		if err := rows.Scan(&h.candID, &h.revision, &h.decidedAt); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// humanTouchedAfter 判断候选在 judge 驳回之后是否有人工动作（reopen/accept/reject）。
//
// 用 >= 而不是 >：同秒内的先后无法从整数时间戳分辨，宁可跳过（少撤一条），
// 也不能把人工已经处理过的候选退回 pending。
func (s *Store) humanTouchedAfter(candID string, after int64) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM commit_decisions
		WHERE candidate_id = ? AND actor = ? AND action IN (?,?,?) AND created_at >= ?`,
		candID, commit.ActorHuman,
		string(commit.ActionReopen), string(commit.ActionHumanAccept),
		string(commit.ActionReject), after).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ---------- 标定统计（§6.2 / §7 第 1 条） ----------

// ReviewStatsRow 是按 judge_model/model_tag 分组的标定统计。
// 阈值只置 Warn 提示：不改提示词、不自动动作、stats 本身只读（§6.2）。
type ReviewStatsRow struct {
	ModelTag     string  `json:"model_tag"`
	Samples      int     `json:"samples"`
	Confirmed    int     `json:"confirmed"`
	Corrected    int     `json:"corrected"`
	Withdrawn    int     `json:"withdrawn"`
	ConfirmRate  float64 `json:"confirm_rate"`
	CorrectRate  float64 `json:"correct_rate"`
	WithdrawRate float64 `json:"withdraw_rate"`
	Recovered    int     `json:"recovered"` // 误拒回捞（restore）数
	Warn         bool    `json:"warn"`
}

const (
	reviewWarnWithdrawRate = 0.20
	reviewWarnCorrectRate  = 0.30
)

// ReviewStats 按 model_tag 分组汇总样本与三种后审核率。
//
// 分组维度取 commit_decisions.model_tag（model-auto 采纳时落的 provider:model@promptver）；
// candidates.judge_model 是同一条归因链在判定器侧的写法，二者按版本可比。
// 只读单次聚合：JudgeStats 的口径保留给影子判定，这里专供后审核标定。
func (s *Store) ReviewStats() ([]ReviewStatsRow, error) {
	counts := map[string]map[string]int{}
	rows, err := s.db.Query(`SELECT d.model_tag, m.review_state, COUNT(DISTINCT d.memory_id)
		FROM commit_decisions d
		JOIN memories m ON m.id = d.memory_id
		WHERE d.model_tag <> '' AND d.created_memory = 1 AND d.memory_id <> ''
		GROUP BY d.model_tag, m.review_state`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var tag, state string
		var n int
		if err := rows.Scan(&tag, &state, &n); err != nil {
			rows.Close()
			return nil, err
		}
		if counts[tag] == nil {
			counts[tag] = map[string]int{}
		}
		counts[tag][state] += n
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	recovered := map[string]int{}
	rrows, err := s.db.Query(`SELECT model_tag, COUNT(*) FROM commit_decisions
		WHERE action = ? AND reason_codes_json LIKE '%review_action=restore%'
		GROUP BY model_tag`, reviewActionAudit)
	if err != nil {
		return nil, err
	}
	for rrows.Next() {
		var tag string
		var n int
		if err := rrows.Scan(&tag, &n); err != nil {
			rrows.Close()
			return nil, err
		}
		recovered[tag] = n
	}
	if err := rrows.Err(); err != nil {
		rrows.Close()
		return nil, err
	}
	rrows.Close()

	tags := make([]string, 0, len(counts))
	for tag := range counts {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	out := make([]ReviewStatsRow, 0, len(tags))
	for _, tag := range tags {
		c := counts[tag]
		samples := c[ReviewStateNone] + c[ReviewStateConfirmed] + c[ReviewStateCorrected] + c[ReviewStateWithdrawn]
		row := ReviewStatsRow{
			ModelTag: tag, Samples: samples,
			Confirmed: c[ReviewStateConfirmed], Corrected: c[ReviewStateCorrected],
			Withdrawn: c[ReviewStateWithdrawn], Recovered: recovered[tag],
		}
		if samples > 0 {
			row.ConfirmRate = float64(row.Confirmed) / float64(samples)
			row.CorrectRate = float64(row.Corrected) / float64(samples)
			row.WithdrawRate = float64(row.Withdrawn) / float64(samples)
		}
		row.Warn = row.WithdrawRate > reviewWarnWithdrawRate || row.CorrectRate > reviewWarnCorrectRate
		out = append(out, row)
	}
	return out, nil
}

// JudgeCalibrationRow 是按 candidates.judge_model 分组的 Judge 标定行。
//
// 与 ReviewStatsRow 并列而不是合并：后者衡量「自动采纳的记忆后来被人工怎么处理」，
// 这一行衡量「判定器自己判了多少、否了多少、是否被落库/重开」。分组键带 prompt
// 版本（judge_model），提示词一改历史即可分段比较；阈值只观察，不做任何动作。
type JudgeCalibrationRow struct {
	JudgeModel string `json:"judge_model"`
	Verdicts   int    `json:"verdicts"` // judge_verdict 非空的候选数
	Reject     int    `json:"reject"`   // judge_verdict = 'reject'
	Applied    int    `json:"applied"`  // 该组候选上 actor='judge' 的 accept/reject 裁决数
	Reopened   int    `json:"reopened"` // 该组候选后续被 reopen 的裁决数
}

// JudgeCalibrationStats 按 judge_model 汇总判定器的裁决面。
//
// 只读单次聚合；judge_model 为空表示尚未判定，不成组。applied 取 actor='judge'
// 且动作为 accept/reject 的裁决账，与 Wave 2 的落库路径（actor=judge）同源。
func (s *Store) JudgeCalibrationStats() ([]JudgeCalibrationRow, error) {
	rows, err := s.db.Query(`SELECT c.judge_model, COUNT(*),
		SUM(CASE WHEN c.judge_verdict = 'reject' THEN 1 ELSE 0 END),
		SUM((SELECT COUNT(*) FROM commit_decisions d
			WHERE d.candidate_id = c.id AND d.actor = 'judge' AND d.action IN (?, ?, ?))),
		SUM((SELECT COUNT(*) FROM commit_decisions d
			WHERE d.candidate_id = c.id AND d.action = ?))
		FROM candidates c
		WHERE c.judge_model <> ''
		GROUP BY c.judge_model
		ORDER BY c.judge_model`,
		string(commit.ActionAutoCommit), string(commit.ActionHumanAccept),
		string(commit.ActionReject), string(commit.ActionReopen))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []JudgeCalibrationRow{}
	for rows.Next() {
		var r JudgeCalibrationRow
		if err := rows.Scan(&r.JudgeModel, &r.Verdicts, &r.Reject, &r.Applied, &r.Reopened); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
