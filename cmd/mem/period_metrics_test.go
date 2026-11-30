package main

// 周期指标聚合用例（Task 2）：用固定夹具断言每个计数。
//
// 重点守三条口径：
//   - active 不包含 withdrawn / superseded / expired；
//   - 记录数按 distinct 实体（记忆/候选 id），不是裁决事件数；
//   - 读侧 p50/p95 用 read_traces，不依赖 audit.jsonl。

import (
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/store"
)

const metricsTestPeriod = "2026-W48"

// periodTestWindow 返回固定周期的 [start, end)，测试里的时间都相对它构造。
func periodTestWindow(t *testing.T, period string) (time.Time, time.Time) {
	t.Helper()
	start, end, err := periodRange(period)
	if err != nil {
		t.Fatalf("periodRange(%q): %v", period, err)
	}
	return start, end
}

func periodExec(t *testing.T, st *store.Store, query string, args ...any) {
	t.Helper()
	if _, err := st.DB().Exec(query, args...); err != nil {
		t.Fatalf("执行 SQL 失败: %v\n%s", err, query)
	}
}

func insertPeriodMemory(t *testing.T, st *store.Store, id, content, review string,
	createdAt int64, expiresAt, supersededBy any) {
	t.Helper()
	periodExec(t, st, `INSERT INTO memories(id, content, content_idx, kind, content_hash, project,
			salience, created_at, updated_at, last_seen_at, expires_at, superseded_by,
			origin_device, review_state)
		VALUES (?, ?, '', 'fact', ?, 'demo', 0.5, ?, ?, ?, ?, ?, 'test', ?)`,
		id, content, id, createdAt, createdAt, createdAt, expiresAt, supersededBy, review)
}

func insertPeriodCandidate(t *testing.T, st *store.Store, id, project, content, status,
	verdict, reason, model string, createdAt int64, decidedAt any) {
	t.Helper()
	periodExec(t, st, `INSERT INTO candidates(id, session_id, project, kind, content, content_hash,
			status, source, created_at, decided_at, judge_verdict, judge_model, judge_reason)
		VALUES (?, 's-period', ?, 'fact', ?, ?, ?, 'distill', ?, ?, ?, ?, ?)`,
		id, project, content, id, status, createdAt, decidedAt, verdict, model, reason)
}

func insertPeriodDecision(t *testing.T, st *store.Store, id, candidateID, memoryID,
	action, actor, reasonsJSON, modelTag string, createdMemory bool, createdAt int64) {
	t.Helper()
	created := 0
	if createdMemory {
		created = 1
	}
	periodExec(t, st, `INSERT INTO commit_decisions(id, candidate_id, revision, evidence_hash,
			action, actor, reason_codes_json, memory_id, model_tag, created_memory,
			idempotency_key, created_at)
		VALUES (?, ?, 0, '', ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, candidateID, action, actor, reasonsJSON, memoryID, modelTag, created, id, createdAt)
}

func TestComputePeriodMetricsCounts(t *testing.T) {
	st := newJudgeStore(t)
	start, end := periodTestWindow(t, metricsTestPeriod)
	now := start.Add(3 * 24 * time.Hour)
	inside := func(offset time.Duration) int64 { return start.Add(offset).Unix() }

	// ---- 观测与 Bundle：窗口内 2 / 2，窗口外各 1 不计 ----
	periodExec(t, st, `INSERT INTO observations(id, session_id, event, content_hash, created_at)
		VALUES ('obs-1','s','stop','h1',?), ('obs-2','s','stop','h2',?), ('obs-old','s','stop','h3',?)`,
		inside(time.Hour), inside(2*time.Hour), inside(-time.Hour))
	periodExec(t, st, `INSERT INTO evidence_sources(id, kind, created_at, updated_at)
		VALUES ('src-period','hook',?,?)`, inside(0), inside(0))
	periodExec(t, st, `INSERT INTO evidence_bundles(id, source_id, generation,
			from_seq_exclusive, to_seq_inclusive, evidence_hash, status, created_at, updated_at)
		VALUES ('b1','src-period',1,0,1,'eh1','ok',?,?),
		       ('b2','src-period',1,1,2,'eh2','ok',?,?),
		       ('b-old','src-period',1,2,3,'eh3','ok',?,?)`,
		inside(time.Hour), inside(time.Hour), inside(2*time.Hour), inside(2*time.Hour),
		inside(-time.Hour), inside(-time.Hour))

	// ---- 候选：judge 三个 verdict 各 1，窗口外与 pending 不计入 judge ----
	insertPeriodCandidate(t, st, "c-accept", "demo", "可复用的事实", "accepted",
		"accept", "durable", "m@judge-v1", inside(time.Hour), nil)
	insertPeriodCandidate(t, st, "c-reject", "demo", "过程叙述", "rejected",
		"reject", "process_narrative", "m@judge-v1", inside(2*time.Hour), inside(2*time.Hour))
	insertPeriodCandidate(t, st, "c-unsure", "demo", "信息不足", "pending",
		"unsure", "unsure", "m@judge-v1", inside(3*time.Hour), nil)
	insertPeriodCandidate(t, st, "c-outside", "demo", "上周候选", "accepted",
		"accept", "durable", "m@judge-v1", inside(-time.Hour), nil)
	insertPeriodCandidate(t, st, "c-pending-new", "demo", "新积压", "pending",
		"", "", "", inside(4*time.Hour), nil)
	insertPeriodCandidate(t, st, "c-pending-old", "demo", "老积压", "pending",
		"", "", "", start.Add(-10*24*time.Hour).Unix(), nil)

	// ---- 记忆：active / withdrawn / superseded / expired 各 1 ----
	insertPeriodMemory(t, st, "m-active", "活跃记忆", "", inside(time.Hour), nil, nil)
	insertPeriodMemory(t, st, "m-withdrawn", "被撤回的记忆", "withdrawn",
		inside(time.Hour), nil, nil)
	insertPeriodMemory(t, st, "m-superseded", "被取代的记忆", "",
		inside(time.Hour), nil, "m-active")
	insertPeriodMemory(t, st, "m-expired", "已过期记忆", "",
		inside(time.Hour), now.Add(-time.Hour).Unix(), nil)

	// ---- 裁决账：自动采纳按记忆去重；人工 confirm/correct/withdraw 各 1 ----
	insertPeriodDecision(t, st, "d-auto-1", "c-accept", "m-active", "auto_commit",
		"model-auto", `["auto_eligible"]`, "m@v1", true, inside(4*time.Hour))
	// 同一记忆的重复裁决：distinct 口径下仍然只算 1 条自动采纳。
	insertPeriodDecision(t, st, "d-auto-2", "c-accept", "m-active", "auto_commit",
		"model-auto", `["auto_eligible"]`, "m@v2", true, inside(5*time.Hour))
	insertPeriodDecision(t, st, "d-confirm", "review:1", "m-active", "review_action",
		"human", `["review_action=confirm"]`, "", false, inside(6*time.Hour))
	insertPeriodDecision(t, st, "d-correct", "review:2", "m-superseded", "review_action",
		"human", `["review_action=correct"]`, "", false, inside(7*time.Hour))
	insertPeriodDecision(t, st, "d-withdraw", "review:3", "m-withdrawn", "review_action",
		"human", `["review_action=withdraw"]`, "", false, inside(8*time.Hour))
	// 窗口外的人工动作不计。
	insertPeriodDecision(t, st, "d-withdraw-old", "review:4", "m-expired", "review_action",
		"human", `["review_action=withdraw"]`, "", false, inside(-time.Hour))
	// 人工采纳不算自动采纳。
	insertPeriodDecision(t, st, "d-human-accept", "c-accept", "m-human", "human_accept",
		"human", `[]`, "", true, inside(9*time.Hour))

	// ---- 读侧：4 次 run + 1 次 skip + 1 次窗口外 ----
	for i, latency := range []int64{10, 20, 30, 100} {
		outcome := "injected"
		if i == 0 {
			outcome = "abstained_no_hit"
		}
		periodExec(t, st, `INSERT INTO read_traces(id, query_gate, outcome, elapsed_ms, injected, created_at)
			VALUES (?, 'run', ?, ?, 1, ?)`,
			"rt-"+string(rune('a'+i)), outcome, latency, inside(time.Duration(i+1)*time.Hour))
	}
	periodExec(t, st, `INSERT INTO read_traces(id, query_gate, outcome, elapsed_ms, created_at)
		VALUES ('rt-skip','skip','skipped_gate',999,?)`, inside(time.Hour))
	periodExec(t, st, `INSERT INTO read_traces(id, query_gate, outcome, elapsed_ms, created_at)
		VALUES ('rt-old','run','injected',999,?)`, inside(-time.Hour))

	m, err := computePeriodMetrics(st, metricsTestPeriod, now)
	if err != nil {
		t.Fatalf("computePeriodMetrics: %v", err)
	}
	if m.StartAt != start.Unix() || m.EndAt != end.Unix() {
		t.Fatalf("周期区间 = [%d, %d)，want [%d, %d)", m.StartAt, m.EndAt, start.Unix(), end.Unix())
	}
	checks := []struct {
		name string
		got  int
		want int
	}{
		{"观测数", m.Observations, 2},
		{"提案/Bundle 数", m.Bundles, 2},
		{"候选数", m.Candidates, 4},
		{"judge accept", m.JudgeAccept, 1},
		{"judge reject", m.JudgeReject, 1},
		{"judge unsure", m.JudgeUnsure, 1},
		{"自动采纳（按记忆去重）", m.AutoAdopted, 1},
		{"人工 confirm", m.HumanConfirm, 1},
		{"人工 correct", m.HumanCorrect, 1},
		{"人工 withdraw", m.HumanWithdraw, 1},
		{"rejected", m.CandidatesRejected, 1},
		{"failed", m.CandidatesFailed, 0},
		{"quarantined", m.CandidatesQuarantined, 0},
		{"active 记忆", m.ActiveMemories, 1},
		{"withdrawn 记忆", m.WithdrawnMemories, 1},
		{"superseded 记忆", m.SupersededMemories, 1},
		{"expired 记忆", m.ExpiredMemories, 1},
		{"pending 积压", m.PendingBacklog, 3},
		{"检索次数", m.Retrievals, 4},
		{"flow 检查总数", m.FlowTotal, 13},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d，want %d", c.name, c.got, c.want)
		}
	}
	if m.OldestPendingAge < 12*24*time.Hour {
		t.Errorf("最老 pending 年龄 = %s，应至少 12 天", m.OldestPendingAge)
	}
	if m.EmptyHitRate != 0.25 {
		t.Errorf("空命中率 = %v，want 0.25", m.EmptyHitRate)
	}
	if m.LatencyP50MS != 20 || m.LatencyP95MS != 100 {
		t.Errorf("延迟分位 = p50 %d / p95 %d，want 20/100", m.LatencyP50MS, m.LatencyP95MS)
	}
	if m.FlowError != "" {
		t.Errorf("flow 快照不应失败: %s", m.FlowError)
	}
}

func TestComputePeriodMetricsEmptyStore(t *testing.T) {
	st := newJudgeStore(t)
	now, _, err := periodRange(metricsTestPeriod)
	if err != nil {
		t.Fatal(err)
	}
	m, err := computePeriodMetrics(st, metricsTestPeriod, now.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("空库也应给出零指标: %v", err)
	}
	if m.Observations != 0 || m.Candidates != 0 || m.ActiveMemories != 0 || m.Retrievals != 0 {
		t.Fatalf("空库指标应为 0，got %+v", m)
	}
	if m.FlowTotal != 13 || m.FlowPassed < 0 || m.FlowPassed > m.FlowTotal {
		t.Fatalf("flow 计数异常: passed=%d total=%d", m.FlowPassed, m.FlowTotal)
	}
}

func TestComputePeriodMetricsRejectsBadPeriodAndClosedDB(t *testing.T) {
	st := newJudgeStore(t)
	if _, err := computePeriodMetrics(st, "2026-W99", time.Now()); err == nil {
		t.Fatal("非法周期应报错")
	}
	st.Close()
	if _, err := computePeriodMetrics(st, metricsTestPeriod, time.Now()); err == nil {
		t.Fatal("已关闭的库应报错")
	}
}
