package main

// 周期样本（Task 3）：把「模型与人工有分歧 / 模型拿不准」的样本沉淀成明文文件。
//
// 来源限定（spec「样本来源」）：
//   1. candidates.judge_verdict='unsure'；
//   2. 自动采纳后人工 withdraw / correct；
//   3. 自动否决后人工 restore（当前数据面：记忆级 review_action=restore +
//      候选级 reopen；Task 9 的单条回捞若落成新动作，只需在这里加一条映射）；
//   4. matrix ActionConflict / ActionDefer；
//   5. 低置信理由码（low_confidence / unsure / vague_reason / self_score_low）；
//   6. 终态候选 quarantined / failed / withdrawn——Task 7 会在周期关闭后按 7 天
//      删除它们，不采样就是「没采样就删」。
//
// 所有文本在返回前统一过 scrub；去重键优先用候选 id（记忆沿用候选 id），
// 同一实体被多处命中只出现一次，字段合并而不是整条丢弃。

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/v2camp/v2mem/internal/scrub"
	"github.com/v2camp/v2mem/internal/store"
)

// 样本类型。字面值会写进 Markdown，改动须同步 templates 与测试。
const (
	sampleTypeJudgeUnsure   = "judge_unsure"
	sampleTypeDisagreement  = "disagreement"
	sampleTypeRestore       = "restore"
	sampleTypeConflict      = "conflict"
	sampleTypeDefer         = "defer"
	sampleTypeLowConfidence = "low_confidence"
	// 候选终态：进入这些状态后会被 Task 7 的 7 天保留删除，必须在关闭周期前采样。
	sampleTypeQuarantined = "quarantined"
	sampleTypeFailed      = "failed"
	sampleTypeWithdrawn   = "withdrawn"
	sampleTypeUnresolved  = "unresolved" // SQL 状态白名单之外的兜底，不应出现
)

// sampleTypePriority 决定同一实体被多源命中时保留哪个类型：终态候选最具体
// （它决定了「这条马上会被删」），其后才是分歧/unsure/回捞/conflict/defer/低置信。
var sampleTypePriority = map[string]int{
	sampleTypeQuarantined:   9,
	sampleTypeFailed:        8,
	sampleTypeWithdrawn:     7,
	sampleTypeUnresolved:    7,
	sampleTypeJudgeUnsure:   6,
	sampleTypeDisagreement:  5,
	sampleTypeRestore:       4,
	sampleTypeConflict:      3,
	sampleTypeDefer:         3,
	sampleTypeLowConfidence: 1,
}

// PeriodSample 是一条自包含样本。字段按「谁、何时、模型说了什么、人做了什么、
// 正文与证据」排列，单条即可理解，不需要回库关联。
type PeriodSample struct {
	At           int64  `json:"at"`
	Project      string `json:"project,omitempty"`
	Type         string `json:"type"`
	CandidateID  string `json:"candidate_id,omitempty"`
	MemoryID     string `json:"memory_id,omitempty"`
	ModelVerdict string `json:"model_verdict,omitempty"`
	ModelReason  string `json:"model_reason,omitempty"`
	ModelTag     string `json:"model_tag,omitempty"`
	HumanAction  string `json:"human_action,omitempty"`
	HumanReason  string `json:"human_reason,omitempty"`
	Content      string `json:"content,omitempty"`
	Evidence     string `json:"evidence,omitempty"`
}

// dedupKey 返回实体的稳定身份：候选优先，其次记忆；两者都空时退回「类型+时间」。
func (s PeriodSample) dedupKey() string {
	if id := strings.TrimSpace(s.CandidateID); id != "" && !strings.HasPrefix(id, "review:") {
		return id
	}
	if id := strings.TrimSpace(s.MemoryID); id != "" {
		return id
	}
	return s.Type + ":" + strconv.FormatInt(s.At, 10)
}

// PeriodSampleSet 是一个周期的样本集合。Total 是去重后的总数，Samples 是截断后的
// 前 periodSampleLimit 条；Overflow 是「抽到了但没落盘」的条数。
type PeriodSampleSet struct {
	Period   string         `json:"period"`
	Samples  []PeriodSample `json:"samples"`
	Total    int            `json:"total"`
	Overflow int            `json:"overflow"`
	// index 是去重键 → 下标；单周期候选可能上千条，线性查重会退化成 O(n²)。
	index map[string]int
}

// add 按实体去重合并：重复命中只补空字段，并把类型提升到更具体的一档。
func (set *PeriodSampleSet) add(s PeriodSample) {
	if set.index == nil {
		set.index = make(map[string]int, 8)
	}
	key := s.dedupKey()
	if i, ok := set.index[key]; ok {
		dst := &set.Samples[i]
		if sampleTypePriority[s.Type] > sampleTypePriority[dst.Type] {
			dst.Type = s.Type
		}
		if s.At > 0 && (dst.At == 0 || s.At < dst.At) {
			dst.At = s.At
		}
		mergeSampleText(dst, s)
		return
	}
	set.index[key] = len(set.Samples)
	set.Samples = append(set.Samples, s)
}

// mergeSampleText 只填空字段：先到的来源通常信息更全（例如 unsure 候选带正文），
// 后到的裁决账只补「人工动作」这类它独有的字段。
func mergeSampleText(dst *PeriodSample, src PeriodSample) {
	if dst.Project == "" {
		dst.Project = src.Project
	}
	if dst.MemoryID == "" {
		dst.MemoryID = src.MemoryID
	}
	if dst.ModelVerdict == "" {
		dst.ModelVerdict = src.ModelVerdict
	}
	if dst.ModelReason == "" {
		dst.ModelReason = src.ModelReason
	}
	if dst.ModelTag == "" {
		dst.ModelTag = src.ModelTag
	}
	if dst.HumanAction == "" {
		dst.HumanAction = src.HumanAction
	}
	if dst.HumanReason == "" {
		dst.HumanReason = src.HumanReason
	}
	if dst.Content == "" {
		dst.Content = src.Content
	}
}

// extractPeriodSamples 抽取并整理一个周期的样本（去重、排序、截断、打码、补证据）。
func extractPeriodSamples(st *store.Store, period string) (*PeriodSampleSet, error) {
	start, end, err := periodRange(period)
	if err != nil {
		return nil, err
	}
	startSec, endSec := start.Unix(), end.Unix()
	set := &PeriodSampleSet{Period: period}

	if err := collectUnsureSamples(st.DB(), startSec, endSec, set); err != nil {
		return nil, err
	}
	if err := collectUnresolvedSamples(st.DB(), startSec, endSec, set); err != nil {
		return nil, err
	}
	if err := collectDecisionSamples(st.DB(), startSec, endSec, set); err != nil {
		return nil, err
	}
	if err := collectReviewActionSamples(st.DB(), startSec, endSec, set); err != nil {
		return nil, err
	}
	if err := collectReopenSamples(st.DB(), startSec, endSec, set); err != nil {
		return nil, err
	}

	sort.Slice(set.Samples, func(i, j int) bool {
		if set.Samples[i].At != set.Samples[j].At {
			return set.Samples[i].At < set.Samples[j].At
		}
		return set.Samples[i].dedupKey() < set.Samples[j].dedupKey()
	})
	set.Total = len(set.Samples)
	if len(set.Samples) > periodSampleLimit {
		set.Overflow = len(set.Samples) - periodSampleLimit
		set.Samples = set.Samples[:periodSampleLimit]
	}
	if set.Samples == nil {
		set.Samples = []PeriodSample{}
	}

	if err := attachSampleEvidence(st.DB(), set.Samples); err != nil {
		return nil, err
	}
	for i := range set.Samples {
		s := &set.Samples[i]
		s.Project = scrub.Apply(s.Project, false)
		s.Content = scrub.Apply(s.Content, false)
		s.ModelVerdict = scrub.Apply(s.ModelVerdict, false)
		s.ModelReason = scrub.Apply(s.ModelReason, false)
		s.ModelTag = scrub.Apply(s.ModelTag, false)
		s.HumanAction = scrub.Apply(s.HumanAction, false)
		s.HumanReason = scrub.Apply(s.HumanReason, false)
		s.Evidence = scrub.Apply(s.Evidence, false)
	}
	return set, nil
}

// collectUnsureSamples 取 judge 判为 unsure 的候选。
//
// 时间只能用候选 created_at：判定痕迹（judge_verdict）没有独立时间列，
// 这与周期指标里 judge 计数的归属口径一致。
func collectUnsureSamples(db *sql.DB, startSec, endSec int64, set *PeriodSampleSet) error {
	rows, err := db.Query(`SELECT id, COALESCE(project, ''), content,
			COALESCE(judge_model, ''), COALESCE(judge_reason, ''), created_at
		FROM candidates
		WHERE judge_verdict = 'unsure' AND created_at >= ? AND created_at < ?`,
		startSec, endSec)
	if err != nil {
		return fmt.Errorf("抽取 unsure 样本: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s PeriodSample
		s.Type = sampleTypeJudgeUnsure
		s.ModelVerdict = "unsure"
		if err := rows.Scan(&s.CandidateID, &s.Project, &s.Content,
			&s.ModelTag, &s.ModelReason, &s.At); err != nil {
			return fmt.Errorf("抽取 unsure 样本: %w", err)
		}
		set.add(s)
	}
	return rows.Err()
}

// collectUnresolvedSamples 取 quarantined / failed / withdrawn 的候选。
//
// 为什么必须在关闭周期前采样：Task 7 会在指标/样本写成功之后删除超过 7 天的
// 这些终态候选；不采样就等于「没采样就删」，模型/系统拿不定主意与输出非法的
// 原始样本会永久消失。
//
// 时间口径：优先 decided_at（进入当前终态的时间），没有决定时间的旧行/异常行
// 退回 created_at。这样既能覆盖「上周创建、本周才失败」的候选，也不会把上周
// 已经采过的终态在每周重复计入（decided_at 固定在上周窗口内）。
func collectUnresolvedSamples(db *sql.DB, startSec, endSec int64, set *PeriodSampleSet) error {
	rows, err := db.Query(`SELECT id, COALESCE(project, ''), content, status,
			COALESCE(status_reason, ''), COALESCE(judge_verdict, ''),
			COALESCE(judge_reason, ''), COALESCE(judge_model, ''), created_at, decided_at
		FROM candidates
		WHERE status IN ('quarantined', 'failed', 'withdrawn')
		  AND ((decided_at IS NOT NULL AND decided_at >= ? AND decided_at < ?)
		       OR (decided_at IS NULL AND created_at >= ? AND created_at < ?))`,
		startSec, endSec, startSec, endSec)
	if err != nil {
		return fmt.Errorf("抽取终态候选样本: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			s            PeriodSample
			status       string
			statusReason string
			judgeReason  string
			judgeModel   string
			createdAt    int64
			decidedAt    sql.NullInt64
		)
		if err := rows.Scan(&s.CandidateID, &s.Project, &s.Content, &status, &statusReason,
			&s.ModelVerdict, &judgeReason, &judgeModel, &createdAt, &decidedAt); err != nil {
			return fmt.Errorf("抽取终态候选样本: %w", err)
		}
		s.Type = sampleTypeForCandidateStatus(status)
		s.ModelTag = judgeModel
		s.At = createdAt
		if decidedAt.Valid {
			s.At = decidedAt.Int64
		}
		// 理由放在 ModelReason：status_reason 回答「为什么进这个终态」，judge_reason
		// 是同一条候选上模型的判定理由；两者都在时合并，避免为多一个字段改渲染层。
		switch {
		case statusReason != "" && judgeReason != "" && statusReason != judgeReason:
			s.ModelReason = statusReason + "；judge: " + judgeReason
		case statusReason != "":
			s.ModelReason = statusReason
		default:
			s.ModelReason = judgeReason
		}
		set.add(s)
	}
	return rows.Err()
}

// sampleTypeForCandidateStatus 把候选终态映射成样本类型。
func sampleTypeForCandidateStatus(status string) string {
	switch status {
	case "quarantined":
		return sampleTypeQuarantined
	case "failed":
		return sampleTypeFailed
	case "withdrawn":
		return sampleTypeWithdrawn
	default:
		return sampleTypeUnresolved
	}
}

// collectDecisionSamples 取 matrix conflict/defer 与带低置信理由码的裁决。
func collectDecisionSamples(db *sql.DB, startSec, endSec int64, set *PeriodSampleSet) error {
	rows, err := db.Query(`SELECT d.candidate_id, COALESCE(d.memory_id, ''), COALESCE(d.model_tag, ''),
			COALESCE(d.reason_codes_json, '[]'), d.action, d.created_at,
			COALESCE(c.project, ''), COALESCE(c.content, ''), COALESCE(c.judge_verdict, ''),
			COALESCE(c.judge_reason, ''), COALESCE(c.judge_model, ''),
			COALESCE(m.project, ''), COALESCE(m.content, '')
		FROM commit_decisions d
		LEFT JOIN candidates c ON c.id = d.candidate_id
		LEFT JOIN memories m ON m.id = d.memory_id
		WHERE d.created_at >= ? AND d.created_at < ?
		  AND d.action IN ('conflict', 'defer', 'auto_commit', 'reject')
		  AND (d.action IN ('conflict', 'defer')
		       OR d.reason_codes_json LIKE '%low_confidence%'
		       OR d.reason_codes_json LIKE '%vague_reason%'
		       OR d.reason_codes_json LIKE '%self_score_low%'
		       OR d.reason_codes_json LIKE '%"unsure"%')`,
		startSec, endSec)
	if err != nil {
		return fmt.Errorf("抽取裁决样本: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			s                                     PeriodSample
			action, reasonsRaw                    string
			judgeVerdict, judgeReason, judgeModel string
			memProject, memContent                string
		)
		if err := rows.Scan(&s.CandidateID, &s.MemoryID, &s.ModelTag, &reasonsRaw, &action, &s.At,
			&s.Project, &s.Content, &judgeVerdict, &judgeReason, &judgeModel,
			&memProject, &memContent); err != nil {
			return fmt.Errorf("抽取裁决样本: %w", err)
		}
		switch action {
		case "conflict":
			s.Type = sampleTypeConflict
		case "defer":
			s.Type = sampleTypeDefer
		default:
			s.Type = sampleTypeLowConfidence
		}
		if s.Project == "" {
			s.Project = memProject
		}
		if s.Content == "" {
			s.Content = memContent
		}
		s.ModelVerdict = judgeVerdict
		s.ModelReason = judgeReason
		if s.ModelTag == "" {
			s.ModelTag = judgeModel
		}
		set.add(s)
	}
	return rows.Err()
}

// collectReviewActionSamples 取「自动采纳之后、人工 withdraw/correct/restore」。
//
// 用 EXISTS 限制在「先有非人工 auto_commit」的记忆上：人工撤回自己写入的记忆
// 不属于模型分歧样本，混进来只会稀释 RSI 输入。
func collectReviewActionSamples(db *sql.DB, startSec, endSec int64, set *PeriodSampleSet) error {
	rows, err := db.Query(`SELECT d.memory_id, COALESCE(d.reason_codes_json, '[]'),
			d.created_at, COALESCE(d.model_tag, ''), COALESCE(m.project, ''), COALESCE(m.content, '')
		FROM commit_decisions d
		LEFT JOIN memories m ON m.id = d.memory_id
		WHERE d.action = 'review_action' AND d.actor = 'human' AND d.memory_id <> ''
		  AND d.created_at >= ? AND d.created_at < ?
		  AND EXISTS (SELECT 1 FROM commit_decisions a
		               WHERE a.memory_id = d.memory_id AND a.action = 'auto_commit'
		                 AND a.created_memory = 1 AND a.actor <> 'human'
		                 AND a.created_at <= d.created_at)`,
		startSec, endSec)
	if err != nil {
		return fmt.Errorf("抽取人工复核样本: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			s       PeriodSample
			reasons string
		)
		if err := rows.Scan(&s.MemoryID, &reasons, &s.At, &s.ModelTag, &s.Project, &s.Content); err != nil {
			return fmt.Errorf("抽取人工复核样本: %w", err)
		}
		action, detail := parseReviewReasons(reasons)
		switch action {
		case "withdraw", "correct":
			s.Type = sampleTypeDisagreement
		case "restore":
			s.Type = sampleTypeRestore
		default:
			continue // confirm 不是分歧样本
		}
		s.HumanAction = action
		s.HumanReason = detail
		set.add(s)
	}
	return rows.Err()
}

// collectReopenSamples 取「自动 reject 之后人工回捞」的候选。
//
// 这是 restore 的候选级形态：当前数据面无单独动作字面值，靠 actor=human 的
// reopen（review_rollback / requeue_failed）表达。Task 9 若新增
// `review restore <candidateID>`，在 parseReviewReasons 的映射里加一条即可，
// 不必改这里的查询结构。
func collectReopenSamples(db *sql.DB, startSec, endSec int64, set *PeriodSampleSet) error {
	rows, err := db.Query(`SELECT d.candidate_id, d.created_at, COALESCE(d.reason_codes_json, '[]'),
			COALESCE(d.model_tag, ''), COALESCE(c.project, ''), COALESCE(c.content, ''),
			COALESCE(c.judge_verdict, ''), COALESCE(c.judge_reason, ''), COALESCE(c.judge_model, '')
		FROM commit_decisions d
		JOIN candidates c ON c.id = d.candidate_id
		WHERE d.action = 'reopen' AND d.actor = 'human'
		  AND d.created_at >= ? AND d.created_at < ?
		  AND EXISTS (SELECT 1 FROM commit_decisions r
		               WHERE r.candidate_id = d.candidate_id AND r.action = 'reject'
		                 AND r.actor <> 'human' AND r.created_at <= d.created_at)`,
		startSec, endSec)
	if err != nil {
		return fmt.Errorf("抽取回捞样本: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			s          PeriodSample
			reasons    string
			judgeModel string
		)
		if err := rows.Scan(&s.CandidateID, &s.At, &reasons, &s.ModelTag,
			&s.Project, &s.Content, &s.ModelVerdict, &s.ModelReason, &judgeModel); err != nil {
			return fmt.Errorf("抽取回捞样本: %w", err)
		}
		if s.ModelTag == "" {
			s.ModelTag = judgeModel
		}
		s.Type = sampleTypeRestore
		s.HumanAction = "reopen"
		s.HumanReason = strings.Join(parseReasonCodes(reasons), "; ")
		set.add(s)
	}
	return rows.Err()
}

// parseReviewReasons 拆 review_action 的 reason_codes_json：
// 返回动作名与人可读的补充理由（去掉 before/after state 这类迁移元数据）。
func parseReviewReasons(raw string) (action, detail string) {
	var extras []string
	for _, r := range parseReasonCodes(raw) {
		switch {
		case strings.HasPrefix(r, "review_action="):
			action = strings.TrimPrefix(r, "review_action=")
		case strings.HasPrefix(r, "before_state="), strings.HasPrefix(r, "after_state="):
			// 状态迁移不是人的理由，丢掉
		case strings.HasPrefix(r, "reason="):
			extras = append(extras, strings.TrimPrefix(r, "reason="))
		default:
			extras = append(extras, r)
		}
	}
	return action, strings.Join(extras, "; ")
}

// parseReasonCodes 解 JSON 数组；坏行按空数组处理（指标文件不能因一条脏数据失败）。
func parseReasonCodes(raw string) []string {
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return []string{}
	}
	return out
}

// attachSampleEvidence 批量补证据摘要，避免逐条往返查询。
func attachSampleEvidence(db *sql.DB, samples []PeriodSample) error {
	if len(samples) == 0 {
		return nil
	}
	candIDs := make([]string, 0, len(samples))
	memIDs := make([]string, 0, len(samples))
	seenCand, seenMem := map[string]bool{}, map[string]bool{}
	for _, s := range samples {
		if id := s.CandidateID; id != "" && !seenCand[id] {
			seenCand[id] = true
			candIDs = append(candIDs, id)
		}
		if id := s.MemoryID; id != "" && !seenMem[id] {
			seenMem[id] = true
			memIDs = append(memIDs, id)
		}
	}
	candSummary, err := loadEvidenceSummary(db, "candidate_evidence", "candidate_id", candIDs)
	if err != nil {
		return err
	}
	memSummary, err := loadEvidenceSummary(db, "memory_evidence", "memory_id", memIDs)
	if err != nil {
		return err
	}
	for i := range samples {
		if s, ok := candSummary[samples[i].CandidateID]; ok {
			samples[i].Evidence = s
			continue
		}
		if s, ok := memSummary[samples[i].MemoryID]; ok {
			samples[i].Evidence = s
			continue
		}
		samples[i].Evidence = "无证据记录"
	}
	return nil
}

// loadEvidenceSummary 按实体分组返回「N 条证据（首条 id）」。
// table/keyCol 只接受本文件内的字面量，不接受外部输入。
func loadEvidenceSummary(db *sql.DB, table, keyCol string, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	const batch = 200
	for start := 0; start < len(ids); start += batch {
		end := start + batch
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		ph := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			ph[i] = "?"
			args[i] = id
		}
		query := fmt.Sprintf(`SELECT %s, COUNT(*), COALESCE(MIN(evidence_id), '')
			FROM %s WHERE %s IN (%s) GROUP BY %s`,
			keyCol, table, keyCol, strings.Join(ph, ","), keyCol)
		rows, err := db.Query(query, args...)
		if err != nil {
			return nil, fmt.Errorf("读取证据摘要(%s): %w", table, err)
		}
		for rows.Next() {
			var id, first string
			var n int
			if err := rows.Scan(&id, &n, &first); err != nil {
				rows.Close()
				return nil, fmt.Errorf("读取证据摘要(%s): %w", table, err)
			}
			out[id] = fmt.Sprintf("%d 条证据（首条 %s）", n, first)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("读取证据摘要(%s): %w", table, err)
		}
		rows.Close()
	}
	return out, nil
}

// sampleTypeCounts 返回「类型 → 条数」，供文件头摘要使用（Map 输出顺序不稳定，
// 渲染时按固定类型顺序取）。
func sampleTypeCounts(samples []PeriodSample) map[string]int {
	out := make(map[string]int, len(samples))
	for _, s := range samples {
		out[s.Type]++
	}
	return out
}

// sampleTypeOrder 是渲染时类型摘要的固定顺序。终态候选排在最前：它们是
// 「本期将被删除、必须留档」的样本。
var sampleTypeOrder = []string{
	sampleTypeQuarantined, sampleTypeFailed, sampleTypeWithdrawn, sampleTypeUnresolved,
	sampleTypeJudgeUnsure, sampleTypeDisagreement, sampleTypeRestore,
	sampleTypeConflict, sampleTypeDefer, sampleTypeLowConfidence,
}
