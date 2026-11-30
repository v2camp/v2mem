package main

// 周期样本抽取用例（Task 3）：来源覆盖、按 id 去重、时间排序、上限与打码。

import (
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/store"
)

// seedPeriodSampleFixture 造一套覆盖全部来源的库：
// unsure、自动采纳后 withdraw/correct、restore、conflict、defer、低置信理由码、
// 以及「自动 reject 后人工 reopen」。
func seedPeriodSampleFixture(t *testing.T, st *store.Store) {
	t.Helper()
	start, _ := periodTestWindow(t, metricsTestPeriod)
	at := func(hours int) int64 { return start.Add(time.Duration(hours) * time.Hour).Unix() }

	// 记忆：自动采纳后的撤回 / 修正 / 恢复各一条。
	insertPeriodMemory(t, st, "m-auto", "自动采纳后人工撤回的正文", "", at(0), nil, nil)
	insertPeriodMemory(t, st, "m-correct", "自动采纳后被修正的正文", "", at(0), nil, nil)
	insertPeriodMemory(t, st, "m-restore", "误撤回后恢复的正文", "", at(0), nil, nil)

	// 候选：unsure / conflict / defer / reopen。
	insertPeriodCandidate(t, st, "c-unsure", "demo",
		"接口密钥 api_key=supersecretvalue123 必须打码", "pending",
		"unsure", "unsure", "ollama:qwen2.5@judge-v1", at(1), nil)
	insertPeriodCandidate(t, st, "c-conflict", "demo", "范围冲突的候选", "pending",
		"", "", "", at(2), nil)
	insertPeriodCandidate(t, st, "c-defer", "demo", "证据不足的候选", "pending",
		"", "", "", at(3), nil)
	insertPeriodCandidate(t, st, "c-reopen", "demo", "被 judge 驳回后又回捞的候选", "pending",
		"reject", "process_narrative", "ollama:qwen2.5@judge-v1", at(4), nil)

	// 证据：只给 unsure 候选挂一条，断言证据摘要不是「无证据记录」。
	periodExec(t, st, `INSERT INTO candidate_evidence(candidate_id, evidence_id, created_at)
		VALUES ('c-unsure','ev-1',?)`, at(1))

	// matrix conflict / defer 裁决。
	insertPeriodDecision(t, st, "d-conflict", "c-conflict", "", "conflict",
		"auto", `["conflict"]`, "", false, at(2))
	insertPeriodDecision(t, st, "d-defer", "c-defer", "", "defer",
		"model-auto", `["missing_evidence"]`, "m@v1", false, at(3))
	// 低置信理由码：与 c-unsure 同一实体，用于验证「同一 id 只出现一次」。
	insertPeriodDecision(t, st, "d-low", "c-unsure", "", "auto_commit",
		"model-auto", `["low_confidence"]`, "m@v1", false, at(5))

	// 自动采纳 → 人工动作。
	insertPeriodDecision(t, st, "d-auto-withdraw", "c-auto-1", "m-auto", "auto_commit",
		"model-auto", `["auto_eligible"]`, "m@v1", true, at(0))
	insertPeriodDecision(t, st, "d-review-withdraw", "review:1", "m-auto", "review_action",
		"human", `["review_action=withdraw","reason=内容过时"]`, "", false, at(6))
	// confirm 不是分歧样本，即使命中也不能多出一条。
	insertPeriodDecision(t, st, "d-review-confirm", "review:2", "m-auto", "review_action",
		"human", `["review_action=confirm"]`, "", false, at(7))
	insertPeriodDecision(t, st, "d-auto-correct", "c-auto-2", "m-correct", "auto_commit",
		"model-auto", `["auto_eligible"]`, "m@v1", true, at(0))
	insertPeriodDecision(t, st, "d-review-correct", "review:3", "m-correct", "review_action",
		"human", `["review_action=correct","reason=改错别字"]`, "", false, at(7))
	insertPeriodDecision(t, st, "d-auto-restore", "c-auto-3", "m-restore", "auto_commit",
		"model-auto", `["auto_eligible"]`, "m@v1", true, at(0))
	insertPeriodDecision(t, st, "d-review-restore", "review:4", "m-restore", "review_action",
		"human", `["review_action=restore"]`, "", false, at(8))

	// 自动 reject → 人工 reopen（候选级 restore）。
	insertPeriodDecision(t, st, "d-judge-reject", "c-reopen", "", "reject",
		"judge", `["judge_reject"]`, "ollama:qwen2.5@judge-v1", false, at(4))
	insertPeriodDecision(t, st, "d-reopen", "c-reopen", "", "reopen",
		"human", `["review_rollback"]`, "", false, at(10))
}

func TestExtractPeriodSamplesSourcesAndDedup(t *testing.T) {
	st := newJudgeStore(t)
	seedPeriodSampleFixture(t, st)

	set, err := extractPeriodSamples(st, metricsTestPeriod)
	if err != nil {
		t.Fatalf("extractPeriodSamples: %v", err)
	}
	if set.Total != 7 || len(set.Samples) != 7 || set.Overflow != 0 {
		t.Fatalf("样本数 = total %d / kept %d / overflow %d，want 7/7/0",
			set.Total, len(set.Samples), set.Overflow)
	}

	seen := map[string]bool{}
	byKey := map[string]PeriodSample{}
	lastAt := int64(0)
	for _, s := range set.Samples {
		key := s.dedupKey()
		if seen[key] {
			t.Errorf("同一实体重复出现: %s", key)
		}
		seen[key] = true
		byKey[key] = s
		if s.At < lastAt {
			t.Errorf("样本未按时间升序: %d 出现在 %d 之后", s.At, lastAt)
		}
		lastAt = s.At
		if s.HumanAction == "confirm" {
			t.Errorf("confirm 不应成为分歧样本: %+v", s)
		}
	}

	unsure, ok := byKey["c-unsure"]
	if !ok {
		t.Fatalf("缺 unsure 样本，got keys %v", keysOf(byKey))
	}
	if unsure.Type != sampleTypeJudgeUnsure || unsure.ModelVerdict != "unsure" {
		t.Errorf("unsure 样本字段异常: %+v", unsure)
	}
	if !strings.Contains(unsure.Evidence, "1 条证据") {
		t.Errorf("unsure 证据摘要 = %q，want 含「1 条证据」", unsure.Evidence)
	}
	if strings.Contains(unsure.Content, "supersecretvalue123") {
		t.Errorf("样本正文未打码: %q", unsure.Content)
	}

	if s := byKey["c-conflict"]; s.Type != sampleTypeConflict {
		t.Errorf("conflict 样本类型 = %q", s.Type)
	}
	if s := byKey["c-defer"]; s.Type != sampleTypeDefer {
		t.Errorf("defer 样本类型 = %q", s.Type)
	}
	if s := byKey["m-auto"]; s.Type != sampleTypeDisagreement || s.HumanAction != "withdraw" {
		t.Errorf("withdraw 样本异常: %+v", s)
	} else if !strings.Contains(s.HumanReason, "内容过时") {
		t.Errorf("withdraw 理由丢失: %q", s.HumanReason)
	}
	if s := byKey["m-correct"]; s.Type != sampleTypeDisagreement || s.HumanAction != "correct" {
		t.Errorf("correct 样本异常: %+v", s)
	}
	if s := byKey["m-restore"]; s.Type != sampleTypeRestore || s.HumanAction != "restore" {
		t.Errorf("restore 样本异常: %+v", s)
	}
	if s := byKey["c-reopen"]; s.Type != sampleTypeRestore || s.HumanAction != "reopen" {
		t.Errorf("reopen 样本异常: %+v", s)
	}
}

func TestExtractPeriodSamplesUnresolvedCandidates(t *testing.T) {
	st := newJudgeStore(t)
	start, _ := periodTestWindow(t, metricsTestPeriod)
	at := func(hours int) int64 { return start.Add(time.Duration(hours) * time.Hour).Unix() }

	// quarantined：上周创建、本周进入终态 → 按 decided_at 归本周期。
	insertPeriodCandidate(t, st, "c-quar", "demo", "隔离候选：模型输出非法", "quarantined",
		"unsure", "unsure", "m@judge-v1", at(-48), at(2))
	periodExec(t, st, `UPDATE candidates SET status_reason = ? WHERE id = ?`,
		"judge_invalid_output", "c-quar")

	// failed：本周创建、本周失败；正文带假密码，验证 scrub。
	insertPeriodCandidate(t, st, "c-fail", "demo", "失败候选 password=hunter2hunter2", "failed",
		"", "", "", at(1), at(3))
	periodExec(t, st, `UPDATE candidates SET status_reason = ? WHERE id = ?`,
		"executor_timeout", "c-fail")

	// withdrawn：本周进入终态。
	insertPeriodCandidate(t, st, "c-withdrawn", "demo", "被撤回的候选", "withdrawn",
		"", "", "", at(-24), at(4))

	// 与 unsure 来源同 id：终态类型优先，且只出现一次。
	insertPeriodCandidate(t, st, "c-quar2", "demo", "既是 unsure、又被隔离的候选", "quarantined",
		"unsure", "unsure", "m@judge-v1", at(2), at(2))
	periodExec(t, st, `UPDATE candidates SET status_reason = ? WHERE id = ?`,
		"attempts_exceeded", "c-quar2")

	// 窗口内的一条普通 unsure，证明新来源与旧来源共存。
	insertPeriodCandidate(t, st, "c-unsure2", "demo", "信息不足的候选", "pending",
		"unsure", "unsure", "m@judge-v1", at(4), nil)

	// 上周已进入终态：不应在本周期重复计入。
	insertPeriodCandidate(t, st, "c-old-fail", "demo", "上周已失败的候选", "failed",
		"", "", "", at(-72), at(-48))

	set, err := extractPeriodSamples(st, metricsTestPeriod)
	if err != nil {
		t.Fatalf("extractPeriodSamples: %v", err)
	}
	if set.Total != 5 || len(set.Samples) != 5 {
		t.Fatalf("样本数 = %d/%d，want 5/5（got %+v）", set.Total, len(set.Samples), set.Samples)
	}

	byKey := map[string]PeriodSample{}
	occurrences := map[string]int{}
	for _, s := range set.Samples {
		byKey[s.dedupKey()] = s
		occurrences[s.dedupKey()]++
	}
	for _, id := range []string{"c-quar", "c-fail", "c-withdrawn", "c-quar2", "c-unsure2"} {
		if occurrences[id] != 1 {
			t.Errorf("%s 出现 %d 次，want 恰好 1 次", id, occurrences[id])
		}
	}
	if occurrences["c-old-fail"] != 0 {
		t.Errorf("窗口外的终态候选不应被抽取: %+v", byKey["c-old-fail"])
	}

	if s := byKey["c-quar"]; s.Type != sampleTypeQuarantined {
		t.Errorf("quarantined 样本类型 = %q", s.Type)
	} else if s.At != at(2) {
		t.Errorf("quarantined 样本时间应用 decided_at(%d)，got %d", at(2), s.At)
	} else if !strings.Contains(s.ModelReason, "judge_invalid_output") ||
		!strings.Contains(s.ModelReason, "judge: unsure") {
		t.Errorf("quarantined 理由应合并 status_reason 与 judge_reason: %q", s.ModelReason)
	}
	if s := byKey["c-fail"]; s.Type != sampleTypeFailed {
		t.Errorf("failed 样本类型 = %q", s.Type)
	} else if !strings.Contains(s.ModelReason, "executor_timeout") {
		t.Errorf("failed 理由丢失: %q", s.ModelReason)
	} else if strings.Contains(s.Content, "hunter2hunter2") || !strings.Contains(s.Content, "[redacted]") {
		t.Errorf("failed 正文未打码: %q", s.Content)
	}
	if s := byKey["c-withdrawn"]; s.Type != sampleTypeWithdrawn {
		t.Errorf("withdrawn 样本类型 = %q", s.Type)
	}
	if s := byKey["c-quar2"]; s.Type != sampleTypeQuarantined {
		t.Errorf("同 id 命中 unsure 与终态时应保留终态类型，got %q", s.Type)
	}
	if s := byKey["c-unsure2"]; s.Type != sampleTypeJudgeUnsure {
		t.Errorf("普通 unsure 样本类型 = %q", s.Type)
	}

	rendered := renderSamplesMarkdown(set)
	for _, want := range []string{sampleTypeQuarantined, sampleTypeFailed, sampleTypeWithdrawn, sampleTypeJudgeUnsure} {
		if !strings.Contains(rendered, want) {
			t.Errorf("渲染结果缺少类型 %q:\n%s", want, rendered)
		}
	}

	if got := sampleTypeForCandidateStatus("mystery"); got != sampleTypeUnresolved {
		t.Errorf("未知终态应落 unresolved 兜底，got %q", got)
	}
}

func TestExtractPeriodSamplesLimitAndOverflow(t *testing.T) {
	st := newJudgeStore(t)
	start, _ := periodTestWindow(t, metricsTestPeriod)
	for i := 0; i < periodSampleLimit+5; i++ {
		id := "u-" + pad3(i)
		insertPeriodCandidate(t, st, id, "demo", "样本 "+id, "pending",
			"unsure", "unsure", "m@judge-v1", start.Add(time.Duration(i)*time.Minute).Unix(), nil)
	}
	set, err := extractPeriodSamples(st, metricsTestPeriod)
	if err != nil {
		t.Fatalf("extractPeriodSamples: %v", err)
	}
	if set.Total != periodSampleLimit+5 {
		t.Fatalf("去重后总数 = %d，want %d", set.Total, periodSampleLimit+5)
	}
	if len(set.Samples) != periodSampleLimit || set.Overflow != 5 {
		t.Fatalf("截断后 = %d / overflow %d，want %d/5",
			len(set.Samples), set.Overflow, periodSampleLimit)
	}
	if set.Samples[0].CandidateID != "u-000" ||
		set.Samples[len(set.Samples)-1].CandidateID != "u-"+pad3(periodSampleLimit-1) {
		t.Fatalf("应保留最早的 %d 条，got %s..%s", periodSampleLimit,
			set.Samples[0].CandidateID, set.Samples[len(set.Samples)-1].CandidateID)
	}
}

func TestExtractPeriodSamplesEmptyAndErrors(t *testing.T) {
	st := newJudgeStore(t)
	set, err := extractPeriodSamples(st, metricsTestPeriod)
	if err != nil {
		t.Fatalf("空库抽取: %v", err)
	}
	if set.Total != 0 || len(set.Samples) != 0 {
		t.Fatalf("空库应无样本，got %+v", set)
	}
	if _, err := extractPeriodSamples(st, "2026-W99"); err == nil {
		t.Fatal("非法周期应报错")
	}

	st2 := newJudgeStore(t)
	st2.Close()
	if _, err := extractPeriodSamples(st2, metricsTestPeriod); err == nil {
		t.Fatal("已关闭的库应报错")
	}
}

func keysOf(m map[string]PeriodSample) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// pad3 让测试 id 可按字符串序与时间序一致地比较。
func pad3(i int) string {
	s := ""
	for _, d := range []int{100, 10, 1} {
		s += string(rune('0' + (i/d)%10))
	}
	return s
}
