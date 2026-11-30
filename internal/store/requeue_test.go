package store

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
)

// requeueFixture 造一条 failed 候选：先 pending，再走 MarkJudgeInvalidOutput 的真实路径，
// 保证 attempt/status_reason/judge 痕迹都跟生产一致，而不是直接 UPDATE 出个假状态。
func requeueFixture(t *testing.T, s *Store, content string) string {
	t.Helper()
	c := newCandidate(t, s, "fact", "p", content)
	if got, err := s.MarkJudgeInvalidOutput(c.Candidate.ID, "judge_invalid_output: 未找到 JSON 数组"); err != nil {
		t.Fatalf("MarkJudgeInvalidOutput: %v", err)
	} else if got != "failed" {
		t.Fatalf("首次非法输出应转 failed，got %s", got)
	}
	return c.Candidate.ID
}

// RequeueFailedCandidate 的核心契约：failed→pending 且把「会让 judge 跳过它」的痕迹清干净。
// attempt 不归零的话，一次上游故障留下的计数会永久吃掉重试预算；judge_verdict 不清空的话，
// judge 的「只取未判」会直接跳过，requeue 变成只改了个 status 的假动作。
func TestRequeueFailedCandidateResetsTraceAndAttempt(t *testing.T) {
	s := newTestStore(t)
	id := requeueFixture(t, s, "requeue 要把判定痕迹清干净")

	// 先人为塞一份判定痕迹，模拟「前一轮判过 reject、随后又因坏输出转 failed」的真实序列。
	if _, err := s.db.Exec(`UPDATE candidates SET judge_verdict = 'reject',
		judge_model = 'm@v1', judge_reason = 'old' WHERE id = ?`, id); err != nil {
		t.Fatalf("预置 judge 痕迹: %v", err)
	}
	var revBefore int
	if err := s.db.QueryRow(`SELECT revision FROM candidates WHERE id = ?`, id).Scan(&revBefore); err != nil {
		t.Fatalf("读 requeue 前 revision: %v", err)
	}

	got, err := s.RequeueFailedCandidate(id)
	if err != nil {
		t.Fatalf("RequeueFailedCandidate: %v", err)
	}
	if got.Status != "pending" {
		t.Fatalf("status 应回到 pending，got %s", got.Status)
	}
	// 落库断言（Candidate 视图不含 attempt/judge_* 列，直接查真值更可靠）。
	var (
		verdict, model, reason, statusReason string
		attempt                              int
		revision                             int
		decidedAt                            sql.NullInt64
	)
	if err := s.db.QueryRow(`SELECT judge_verdict, judge_model, judge_reason,
			attempt, status_reason, revision, decided_at FROM candidates WHERE id = ?`, id).
		Scan(&verdict, &model, &reason, &attempt, &statusReason, &revision, &decidedAt); err != nil {
		t.Fatalf("查落库字段: %v", err)
	}
	if verdict != "" || model != "" || reason != "" {
		t.Fatalf("judge 痕迹应清空，got verdict=%q model=%q reason=%q", verdict, model, reason)
	}
	if attempt != 0 {
		t.Fatalf("attempt 应归零，got %d", attempt)
	}
	if statusReason != "" {
		t.Fatalf("status_reason 应清空，got %q", statusReason)
	}
	if decidedAt.Valid {
		t.Fatalf("decided_at 应清空，got %d", decidedAt.Int64)
	}
	if revision != revBefore+1 || revision != got.Revision {
		t.Fatalf("revision 应 +1（%d→%d），got %d（视图 %d）", revBefore, revBefore+1, revision, got.Revision)
	}

	// 真正的不变量：judge 的取数能重新看到它。只断言字段不够——取数 SQL 里
	// 还有 status/judge_verdict 两个条件，任何一个没清都会让它永久失联。
	list, err := s.ListUnjudgedCandidates("", 10)
	if err != nil {
		t.Fatalf("ListUnjudgedCandidates: %v", err)
	}
	found := false
	for _, c := range list {
		if c.ID == id {
			found = true
		}
	}
	if !found {
		t.Fatalf("requeue 后 judge 应能重新取到候选 %s", id)
	}
}

// 只有 failed 可以 requeue。pending 被 requeue 会把 attempt 洗掉（等于凭空发重试预算），
// 而 accepted/rejected/expired/quarantined 都有明确结论，回退语义是 rollback，不是 requeue。
func TestRequeueFailedCandidateRejectsOtherStates(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, s *Store, id string)
	}{
		{"pending", func(t *testing.T, s *Store, id string) {}},
		{"quarantined", func(t *testing.T, s *Store, id string) {
			if err := s.MarkCandidateQuarantined(id, "已到上限"); err != nil {
				t.Fatalf("MarkCandidateQuarantined: %v", err)
			}
		}},
		{"rejected", func(t *testing.T, s *Store, id string) {
			if _, err := s.RejectCandidate(id); err != nil {
				t.Fatalf("RejectCandidate: %v", err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			c := newCandidate(t, s, "fact", "p", "状态边界 "+tc.name)
			tc.setup(t, s, c.Candidate.ID)
			_, err := s.RequeueFailedCandidate(c.Candidate.ID)
			if !errors.Is(err, ErrCandidateClosed) {
				t.Fatalf("%s 应报 ErrCandidateClosed，got %v", tc.name, err)
			}
			if err != nil && !strings.Contains(err.Error(), "只有 failed 可以 requeue") {
				t.Fatalf("错误应说明只有 failed 可 requeue，got %v", err)
			}
		})
	}
}

// 前缀解析复用 ResolveCandidate：歧义必须报错，不能「猜一个」把用户的意图落到别的行上。
func TestRequeueFailedCandidatePrefix(t *testing.T) {
	s := newTestStore(t)
	id := requeueFixture(t, s, "前缀定位 requeue")

	got, err := s.RequeueFailedCandidate(id[:8])
	if err != nil {
		t.Fatalf("按前缀 requeue: %v", err)
	}
	if got.ID != id || got.Status != "pending" {
		t.Fatalf("前缀应定位到 %s 并回 pending，got %s/%s", id, got.ID, got.Status)
	}

	if _, err := s.RequeueFailedCandidate("不存在的-id"); err == nil {
		t.Fatal("不存在的 id 应报错")
	}
}

// requeue 必须留下可追溯的 reopen 裁决，否则事后无法解释「这条为什么又回到 pending」。
func TestRequeueFailedCandidateRecordsReopenDecision(t *testing.T) {
	s := newTestStore(t)
	id := requeueFixture(t, s, "requeue 要留裁决账")

	if _, err := s.RequeueFailedCandidate(id); err != nil {
		t.Fatalf("RequeueFailedCandidate: %v", err)
	}
	decisions, err := s.CommitDecisions(id)
	if err != nil {
		t.Fatalf("CommitDecisions: %v", err)
	}
	if len(decisions) != 1 {
		t.Fatalf("应有 1 条 reopen 裁决，got %d", len(decisions))
	}
	d := decisions[0]
	if d.Action != "reopen" {
		t.Fatalf("action 应为 reopen，got %s", d.Action)
	}
	if d.Actor != "human" {
		t.Fatalf("actor 应为 human，got %s", d.Actor)
	}
	if len(d.ReasonCodes) != 1 || d.ReasonCodes[0] != "requeue_failed" {
		t.Fatalf("reason_codes 应为 [requeue_failed]，got %v", d.ReasonCodes)
	}
}

// RequeueCandidate 覆盖 unsure：模型拿不定主意时，pending 候选要能被人工放回重判，
// 且 judge_* 痕迹必须清空，否则 judge 的「只取未判」会直接跳过。
func TestRequeueCandidateUnsureRejudgeable(t *testing.T) {
	s := newTestStore(t)
	c := newCandidate(t, s, "fact", "p", "模型不确定、需要重判的候选")
	if err := s.MarkJudgeVerdict(c.Candidate.ID, "unsure", "m@v1", "证据不足"); err != nil {
		t.Fatalf("MarkJudgeVerdict: %v", err)
	}

	// unsure 应先在 pending 段可见（模型不确定不等于没进队列）。
	q, err := s.ListReviewQueue(ReviewQueuePending, 10)
	if err != nil {
		t.Fatalf("ListReviewQueue: %v", err)
	}
	if len(q.States[ReviewQueuePending]) != 1 || q.States[ReviewQueuePending][0].JudgeVerdict != "unsure" {
		t.Fatalf("unsure 候选应出现在 pending 且带初判，got %+v", q.States[ReviewQueuePending])
	}

	got, err := s.RequeueCandidate(c.Candidate.ID)
	if err != nil {
		t.Fatalf("RequeueCandidate: %v", err)
	}
	if got.Status != "pending" {
		t.Fatalf("status 应回到 pending，got %s", got.Status)
	}
	var verdict, model, reason string
	if err := s.db.QueryRow(`SELECT judge_verdict, judge_model, judge_reason
		FROM candidates WHERE id = ?`, c.Candidate.ID).Scan(&verdict, &model, &reason); err != nil {
		t.Fatalf("查 judge 痕迹: %v", err)
	}
	if verdict != "" || model != "" || reason != "" {
		t.Fatalf("requeue 应清空 judge 痕迹，got %q/%q/%q", verdict, model, reason)
	}
	list, err := s.ListUnjudgedCandidates("", 10)
	if err != nil {
		t.Fatalf("ListUnjudgedCandidates: %v", err)
	}
	found := false
	for _, cand := range list {
		if cand.ID == c.Candidate.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("requeue 后 judge 应能重新取到 unsure 候选")
	}
	decisions, err := s.CommitDecisions(c.Candidate.ID)
	if err != nil {
		t.Fatalf("CommitDecisions: %v", err)
	}
	if len(decisions) != 1 || decisions[0].Action != "reopen" || decisions[0].Actor != "human" ||
		len(decisions[0].ReasonCodes) != 1 || decisions[0].ReasonCodes[0] != "requeue_unsure" {
		t.Fatalf("应记一条 requeue_unsure 的 reopen 裁决，got %+v", decisions)
	}
}

// RequeueCandidate 覆盖 rejected：被 judge/人工否决后反悔的单条回捞路径。
func TestRequeueCandidateRejectedSingle(t *testing.T) {
	s := newTestStore(t)
	c := newCandidate(t, s, "fact", "p", "被拒绝但需要单条回捞的候选")
	if _, err := s.RejectCandidate(c.Candidate.ID); err != nil {
		t.Fatalf("RejectCandidate: %v", err)
	}

	got, err := s.RequeueCandidate(c.Candidate.ID)
	if err != nil {
		t.Fatalf("RequeueCandidate: %v", err)
	}
	if got.Status != "pending" {
		t.Fatalf("rejected 应回到 pending，got %s", got.Status)
	}
	decisions, err := s.CommitDecisions(c.Candidate.ID)
	if err != nil {
		t.Fatalf("CommitDecisions: %v", err)
	}
	last := decisions[len(decisions)-1]
	if last.Action != "reopen" || last.Actor != "human" ||
		len(last.ReasonCodes) != 1 || last.ReasonCodes[0] != "requeue_rejected" {
		t.Fatalf("单条回捞应记 requeue_rejected reopen，got %+v", last)
	}
}

// 不可回捞的状态必须说明当前状态：运维看到「pending（判定 accept）」才知道
// 该走 rollback 还是先处理别的，而不是面对一句「不能 requeue」。
func TestRequeueCandidateExplainsCurrentState(t *testing.T) {
	s := newTestStore(t)
	c := newCandidate(t, s, "fact", "p", "已判 accept 但仍 pending 的候选")
	if err := s.MarkJudgeVerdict(c.Candidate.ID, "accept", "m@v1", "durable"); err != nil {
		t.Fatalf("MarkJudgeVerdict: %v", err)
	}
	_, err := s.RequeueCandidate(c.Candidate.ID)
	if !errors.Is(err, ErrCandidateClosed) {
		t.Fatalf("应报 ErrCandidateClosed，got %v", err)
	}
	for _, want := range []string{"pending", "failed", "unsure", "rejected"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误应说明当前状态与可回捞状态（缺 %q），got %v", want, err)
		}
	}
}

// ListFailedCandidates 是 --all-failed 的数据源：只出 failed，按最老优先，
// limit<=0 不限量（清队列的语义，不能悄悄截断）。
func TestListFailedCandidates(t *testing.T) {
	s := newTestStore(t)
	for i, content := range []string{"失败一", "失败二", "失败三"} {
		c := newCandidate(t, s, "fact", "p", content)
		if _, err := s.MarkJudgeInvalidOutput(c.Candidate.ID, "bad"); err != nil {
			t.Fatalf("标记失败 %d: %v", i, err)
		}
	}
	// 混一条 pending 进来，确认不会被带出去。
	newCandidate(t, s, "fact", "p", "这条不是 failed")

	all, err := s.ListFailedCandidates(0)
	if err != nil {
		t.Fatalf("ListFailedCandidates: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("应只出 3 条 failed，got %d", len(all))
	}
	for _, c := range all {
		if c.Status != "failed" {
			t.Fatalf("只应含 failed，got %s", c.Status)
		}
	}
	limited, err := s.ListFailedCandidates(2)
	if err != nil {
		t.Fatalf("ListFailedCandidates(2): %v", err)
	}
	if len(limited) != 2 {
		t.Fatalf("limit=2 应返回 2 条，got %d", len(limited))
	}
}
