package store

import "testing"

// R12 的权威源视图：窗口过滤、状态分档、rules 计数与 bundle 去重。
// 失败集合必须与审计口径一致（fail/partial/invalid/backlog），
// quarantined 单列且不计失败率——判级阈值不因换源而漂移。
func TestSummarizeDistillRuns(t *testing.T) {
	s := newTestStore(t)
	const cut = int64(1_800_000_000)

	insertRun := func(id, status, executor, bundle string, at int64) {
		t.Helper()
		if _, err := s.db.Exec(`INSERT INTO distill_runs(
			id, session_id, provider, status, error, cand_count, started_at, finished_at,
			window_key, bundle_id, executor, model, model_version, prompt_version,
			schema_version, generated_count, valid_count, invalid_count, duplicate_count,
			attempt, source_fingerprint)
			VALUES(?, 'sess', 'test', ?, '', 0, ?, ?, '', ?, ?, '', '', '', 0, 0, 0, 0, 0, 0, '')`,
			id, status, at, at, bundle, executor); err != nil {
			t.Fatalf("插入 distill_run %s 失败: %v", id, err)
		}
	}

	insertRun("r-old", "ok", "rules", "b-old", cut-1) // 窗口外，必须排除
	insertRun("r-ok", "ok", "rules", "b1", cut)
	insertRun("r-noop", "noop", "rules", "b2", cut+1)
	insertRun("r-fail", "fail", "", "b3", cut+2)
	insertRun("r-partial", "partial", "rules", "b4", cut+3)
	insertRun("r-invalid", "invalid", "rules", "b5", cut+4)
	insertRun("r-backlog", "backlog", "", "b6", cut+5)
	insertRun("r-quar", "quarantined", "rules", "b7", cut+6)
	insertRun("r-empty", "empty", "", "", cut+7)      // 空 bundle_id 不计入 Bundles
	insertRun("r-same", "noop", "rules", "b7", cut+8) // 与 r-quar 同窗口，去重

	got, err := s.SummarizeDistillRuns(cut)
	if err != nil {
		t.Fatalf("SummarizeDistillRuns: %v", err)
	}

	if got.Total != 9 || got.OK != 1 || got.Noop != 2 || got.Fail != 3 ||
		got.Backlog != 1 || got.Quarantined != 1 || got.Empty != 1 {
		t.Errorf("状态分档不符: %+v", got)
	}
	if got.Rules != 6 {
		t.Errorf("rules 计数 = %d，期望 6", got.Rules)
	}
	if got.Bundles != 7 {
		t.Errorf("bundle 去重 = %d，期望 7（空 bundle 不计）", got.Bundles)
	}
	if got.LastStartedAt == nil || *got.LastStartedAt != cut+8 {
		t.Errorf("LastStartedAt = %v，期望 %d", got.LastStartedAt, cut+8)
	}
}

// 空窗口必须报 0 与 nil，而不是 0 时刻：R12 要把「没跑」和「跑了但时间是 1970」分开。
func TestSummarizeDistillRunsEmptyWindow(t *testing.T) {
	s := newTestStore(t)
	got, err := s.SummarizeDistillRuns(1_800_000_000)
	if err != nil {
		t.Fatalf("SummarizeDistillRuns: %v", err)
	}
	if got.Total != 0 || got.Bundles != 0 {
		t.Errorf("空窗口应为 0: %+v", got)
	}
	if got.LastStartedAt != nil {
		t.Errorf("空窗口 LastStartedAt 应为 nil，got %v", *got.LastStartedAt)
	}
}
