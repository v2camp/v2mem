package main

// mem review requeue 的命令面断言。
//
// 状态机的正确性在 internal/store/requeue_test.go 里测；这里只测「命令层有没有
// 把用户意图正确翻译成 store 调用」：单条、前缀、--all-failed、参数缺失、
// 以及 stale 目标不能让整批失败。

import (
	"encoding/json"
	"strings"
	"testing"
)

// 单条 requeue：failed 候选回到 pending，且 judge 能重新取到它。
func TestReviewRequeueSingle(t *testing.T) {
	st := newJudgeStore(t)
	cand := seedCandidate(t, st, "fact", "CLI 单条 requeue")
	if err := st.MarkCandidateFailed(cand.ID, "executor_timeout"); err != nil {
		t.Fatalf("MarkCandidateFailed: %v", err)
	}

	out, err := captureStdout(t, func() error {
		return cmdReview([]string{"requeue", "--db", st.Path(), cand.ID})
	})
	if err != nil {
		t.Fatalf("review requeue: %v", err)
	}
	if !strings.Contains(out, "已放回 pending") || !strings.Contains(out, "放回 1 条") {
		t.Fatalf("输出应报告放回 1 条，got:\n%s", out)
	}

	list, err := st.ListUnjudgedCandidates("", 10)
	if err != nil {
		t.Fatalf("ListUnjudgedCandidates: %v", err)
	}
	found := false
	for _, c := range list {
		if c.ID == cand.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("requeue 后 judge 应能重新取到该候选")
	}
}

// --all-failed 批量处理：这正是「一次坏输出钉死一整批」的恢复路径。
func TestReviewRequeueAllFailed(t *testing.T) {
	st := newJudgeStore(t)
	for i, content := range []string{"坏输出一", "坏输出二", "坏输出三"} {
		c := seedCandidate(t, st, "fact", content)
		if _, err := st.MarkJudgeInvalidOutput(c.ID, "judge_invalid_output: 未找到 JSON 数组"); err != nil {
			t.Fatalf("标记失败 %d: %v", i, err)
		}
	}
	// 混一条 pending 与一条 rejected，确认批量不会误伤其他状态。
	seedCandidate(t, st, "fact", "正常 pending")
	rej := seedCandidate(t, st, "fact", "已拒绝的候选")
	if _, err := st.RejectCandidate(rej.ID); err != nil {
		t.Fatalf("RejectCandidate: %v", err)
	}

	out, err := captureStdout(t, func() error {
		return cmdReview([]string{"requeue", "--all-failed", "--db", st.Path()})
	})
	if err != nil {
		t.Fatalf("review requeue --all-failed: %v", err)
	}
	if !strings.Contains(out, "放回 3 条") {
		t.Fatalf("应放回 3 条，got:\n%s", out)
	}

	var failedN int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM candidates WHERE status = 'failed'`).Scan(&failedN); err != nil {
		t.Fatalf("查 failed 数: %v", err)
	}
	if failedN != 0 {
		t.Fatalf("批量 requeue 后不应再有 failed，got %d", failedN)
	}
}

// --json 是脚本/自动化的入口：字段名与条数必须稳定可解析。
func TestReviewRequeueJSON(t *testing.T) {
	st := newJudgeStore(t)
	cand := seedCandidate(t, st, "fact", "JSON 输出 requeue")
	if err := st.MarkCandidateFailed(cand.ID, "boom"); err != nil {
		t.Fatalf("MarkCandidateFailed: %v", err)
	}

	out, err := captureStdout(t, func() error {
		return cmdReview([]string{"requeue", "--json", "--db", st.Path(), cand.ID})
	})
	if err != nil {
		t.Fatalf("review requeue --json: %v", err)
	}
	var got struct {
		Requeued int `json:"requeued"`
		Failed   int `json:"failed"`
		Items    []struct {
			ID string `json:"id"`
			OK bool   `json:"ok"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("JSON 解析失败: %v\n%s", err, out)
	}
	if got.Requeued != 1 || got.Failed != 0 || len(got.Items) != 1 || !got.Items[0].OK {
		t.Fatalf("JSON 应报 requeued=1 failed=0，got %+v", got)
	}
}

// 无参数且无 --all-failed 必须报用法错，不能静默当成「全部」。
func TestReviewRequeueRequiresTarget(t *testing.T) {
	st := newJudgeStore(t)
	_, err := captureStdout(t, func() error {
		return cmdReview([]string{"requeue", "--db", st.Path()})
	})
	if err == nil {
		t.Fatal("缺少 id 且没有 --all-failed 应报错")
	}
	if !strings.Contains(err.Error(), "--all-failed") {
		t.Fatalf("错误应提示 --all-failed，got %v", err)
	}
}

// 混入无效目标时：有效的照常处理，无效的逐条报错，不因一条 stale 就整批回滚。
// 运维现实是「列表是几秒前拿的」，一条被并发裁决不该让另外 13 条全部失败。
func TestReviewRequeuePartialFailure(t *testing.T) {
	st := newJudgeStore(t)
	okCand := seedCandidate(t, st, "fact", "可放回的失败候选")
	if err := st.MarkCandidateFailed(okCand.ID, "boom"); err != nil {
		t.Fatalf("MarkCandidateFailed: %v", err)
	}
	pending := seedCandidate(t, st, "fact", "本来就不是 failed")

	out, err := captureStdout(t, func() error {
		return cmdReview([]string{"requeue", "--db", st.Path(), pending.ID, okCand.ID})
	})
	if err != nil {
		t.Fatalf("部分成功不应整体报错: %v", err)
	}
	if !strings.Contains(out, "放回 1 条，跳过 1 条") {
		t.Fatalf("应报告放回 1 跳过 1，got:\n%s", out)
	}
}

// unsure 也是可回捞状态：模型拿不定主意的候选能通过同一条命令重判。
func TestReviewRequeueUnsure(t *testing.T) {
	st := newJudgeStore(t)
	cand := seedCandidate(t, st, "fact", "模型不确定、需要人工放回重判")
	if err := st.MarkJudgeVerdict(cand.ID, "unsure", "m@v1", "证据不足"); err != nil {
		t.Fatalf("MarkJudgeVerdict: %v", err)
	}

	out, err := captureStdout(t, func() error {
		return cmdReview([]string{"requeue", "--db", st.Path(), cand.ID})
	})
	if err != nil {
		t.Fatalf("review requeue unsure: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已放回 pending") {
		t.Fatalf("应报告放回，got:\n%s", out)
	}
	list, err := st.ListUnjudgedCandidates("", 10)
	if err != nil {
		t.Fatalf("ListUnjudgedCandidates: %v", err)
	}
	found := false
	for _, c := range list {
		if c.ID == cand.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("requeue 后 judge 应能重新取到 unsure 候选")
	}
}

// rejected 单条回捞：judge/人工否决后反悔，不必整批 rollback。
func TestReviewRequeueRejected(t *testing.T) {
	st := newJudgeStore(t)
	cand := seedCandidate(t, st, "fact", "被拒绝后需要单条回捞的候选")
	if _, err := st.RejectCandidate(cand.ID); err != nil {
		t.Fatalf("RejectCandidate: %v", err)
	}

	out, err := captureStdout(t, func() error {
		return cmdReview([]string{"requeue", "--db", st.Path(), cand.ID})
	})
	if err != nil {
		t.Fatalf("review requeue rejected: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已放回 pending") {
		t.Fatalf("应报告放回，got:\n%s", out)
	}
	got, err := st.ResolveCandidate(cand.ID)
	if err != nil {
		t.Fatalf("ResolveCandidate: %v", err)
	}
	if got.Status != "pending" {
		t.Fatalf("rejected 应回到 pending，got %s", got.Status)
	}
}

// 全部目标都无效时必须有非零退出：脚本靠它判断「这批没救回来」。
func TestReviewRequeueAllSkippedErrors(t *testing.T) {
	st := newJudgeStore(t)
	pending := seedCandidate(t, st, "fact", "非 failed 的候选")
	_, err := captureStdout(t, func() error {
		return cmdReview([]string{"requeue", "--db", st.Path(), pending.ID})
	})
	if err == nil {
		t.Fatal("全部跳过时应返回错误")
	}
}
