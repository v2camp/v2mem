package main

// Task 7：周期关闭后的 7 天中间数据清理。
//
// 覆盖四件事：
//   - 样本/指标写成功后，8 天前的中间数据被删、7 天内的保留、memories 不受影响；
//   - 样本写失败（periods 目录不可建）时一条都不删；
//   - --dry-run 零写零删，只报计数；
//   - 备份失败时零删除。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/store"
)

// closeFixture 造一份「老数据该删、新数据该留」的库与文件。
type closeFixture struct {
	db    string
	root  string
	now   time.Time
	oldAt int64
	newAt int64
	memID string
}

func seedCloseFixture(t *testing.T) closeFixture {
	t.Helper()
	db := testDB(t)
	now := time.Now()
	f := closeFixture{db: db, root: filepath.Dir(db), now: now,
		oldAt: now.Add(-8 * 24 * time.Hour).Unix(),
		newAt: now.Add(-1 * 24 * time.Hour).Unix()}

	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	mem, err := st.Add(store.AddInput{Content: "周期关闭必须保留的记忆", Project: "p"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	f.memID = mem.ID

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := st.DB().Exec(q, args...); err != nil {
			t.Fatalf("插入夹具失败 (%s): %v", q, err)
		}
	}
	// 观测：老会话的旧观测删掉后，同会话旧读轨迹才会进入可回收集合。
	for i, at := range []int64{f.oldAt, f.newAt} {
		session := []string{"s-old", "s-fresh"}[i]
		exec(`INSERT INTO observations(id, session_id, project, event, content_hash, created_at)
			VALUES (?, ?, 'p', 'post-tool-use', ?, ?)`,
			"obs-close-"+string(rune('a'+i)), session, "h-obs-"+string(rune('a'+i)), at)
	}
	exec(`INSERT INTO observations(id, session_id, project, event, content_hash, created_at)
		VALUES ('obs-live', 's-live', 'p', 'post-tool-use', 'h-obs-live', ?)`, f.newAt)

	// 候选：覆盖 accepted/rejected/failed/expired（GCCandidates）与
	// quarantined/withdrawn（GCTransientCandidates），每个状态一老一新。
	statuses := []string{"accepted", "rejected", "failed", "expired", "quarantined", "withdrawn"}
	for _, status := range statuses {
		for _, at := range []int64{f.oldAt, f.newAt} {
			tag := "old"
			if at == f.newAt {
				tag = "new"
			}
			id := "c-" + status + "-" + tag
			exec(`INSERT INTO candidates
				(id, session_id, project, kind, content, content_hash, status, source, created_at, decided_at)
				VALUES (?, 's', 'p', 'fact', ?, ?, ?, 'distill', ?, ?)`,
				id, "内容 "+id, "h-"+id, status, at, at)
		}
	}

	// 裁决账：孤立超期 vs 保护期内。
	exec(`INSERT INTO commit_decisions(id, candidate_id, action, idempotency_key, created_at)
		VALUES ('d-old', 'c-gone', 'reject', 'key-d-old', ?)`, f.oldAt)
	exec(`INSERT INTO commit_decisions(id, candidate_id, action, idempotency_key, created_at)
		VALUES ('d-new', 'c-gone-2', 'reject', 'key-d-new', ?)`, f.newAt)

	// 读轨迹：旧会话（观测已被删）可回收，新轨迹保留。
	exec(`INSERT INTO read_traces(id, session_id, project, query_gate, created_at)
		VALUES ('rt-old', 's-old', 'p', 'run', ?)`, f.oldAt)
	exec(`INSERT INTO read_traces(id, session_id, project, query_gate, created_at)
		VALUES ('rt-new', 's-new', 'p', 'run', ?)`, f.newAt)

	// 蒸馏账：同一会话两条旧运行，GCAudit 只留最新游标，旧的一条应被删。
	exec(`INSERT INTO distill_runs(id, session_id, provider, status, started_at, finished_at)
		VALUES ('dr-old-1', 's-distill', 'test', 'ok', ?, ?)`, f.oldAt-3600, f.oldAt-3500)
	exec(`INSERT INTO distill_runs(id, session_id, provider, status, started_at, finished_at)
		VALUES ('dr-old-2', 's-distill', 'test', 'ok', ?, ?)`, f.oldAt, f.oldAt+10)
	exec(`INSERT INTO distill_runs(id, session_id, provider, status, started_at, finished_at)
		VALUES ('dr-new', 's-distill', 'test', 'ok', ?, ?)`, f.newAt, f.newAt+10)

	// 完成 Bundle：纯中间产物，老删新留。
	exec(`INSERT INTO evidence_sources(id, created_at, updated_at) VALUES ('src-close', ?, ?)`, f.oldAt, f.newAt)
	exec(`INSERT INTO evidence_bundles
		(id, source_id, generation, from_seq_exclusive, to_seq_inclusive, evidence_hash, status, created_at, updated_at)
		VALUES ('b-old', 'src-close', 1, 0, 1, 'h-b-old', 'ok', ?, ?)`, f.oldAt, f.oldAt)
	exec(`INSERT INTO evidence_bundles
		(id, source_id, generation, from_seq_exclusive, to_seq_inclusive, evidence_hash, status, created_at, updated_at)
		VALUES ('b-new', 'src-close', 1, 1, 2, 'h-b-new', 'ok', ?, ?)`, f.newAt, f.newAt)

	// 文件侧：各出口一老一新。
	writeAt(t, filepath.Join(f.root, "plans", "old.jsonl"), 8*testDay, now, "{}\n")
	writeAt(t, filepath.Join(f.root, "plans", "new.jsonl"), 1*testDay, now, "{}\n")
	writeAt(t, filepath.Join(f.root, "spool", "dead-letter", "old.jsonl"), 8*testDay, now, "坏行")
	writeAt(t, filepath.Join(f.root, "spool", "dead-letter", "new.jsonl"), 1*testDay, now, "坏行")
	writeAt(t, filepath.Join(f.root, "enhance", "old.jsonl"), 8*testDay, now, "旧")
	writeAt(t, filepath.Join(f.root, "enhance", "new.jsonl"), 1*testDay, now, "新")
	writeAt(t, filepath.Join(f.root, "spawn.log.1"), 8*testDay, now, "旧")
	writeAt(t, filepath.Join(f.root, "audit.jsonl.1"), 8*testDay, now, "旧")
	return f
}

func (f closeFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	db, err := openRawDB(f.db)
	if err != nil {
		t.Fatalf("打开库: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("计数失败 (%s): %v", query, err)
	}
	return n
}

// close 成功：当前周期与更早未关闭周期都写出后，超 7 天的中间数据被删，
// 7 天内的保留，memories 行一条不动。
func TestMaintainCloseDisposesTransientDataAfterSampleWrite(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := seedCloseFixture(t)
	period := periodID(f.now)

	out, err := captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", f.db, "--stage", "close", "--json"})
	})
	if err != nil {
		t.Fatalf("maintain --stage=close: %v\n%s", err, out)
	}
	got := decodeJSONOut(t, out)
	if got["period"] != period || num(got, "disposed") == 0 {
		t.Fatalf("close 应写周期并报告处置计数：%v\n%s", got, out)
	}
	if num(got, "unclosed") != 0 {
		t.Fatalf("补关完成后不应剩未关闭周期：%v", got)
	}
	if v, ok := metaValue(t, f.db, periodClosedMetaKey(period)); !ok || v == "" {
		t.Fatalf("当前周期应有关闭标记，got %q/%v", v, ok)
	}

	// 库侧：8 天前删、7 天内留。
	for _, id := range []string{"obs-close-a", "rt-old", "d-old", "b-old", "dr-old-1"} {
		table := map[string]string{
			"obs-close-a": "observations", "rt-old": "read_traces", "d-old": "commit_decisions",
			"b-old": "evidence_bundles", "dr-old-1": "distill_runs",
		}[id]
		if n := f.count(t, `SELECT COUNT(*) FROM `+table+` WHERE id = ?`, id); n != 0 {
			t.Errorf("8 天前的 %s/%s 应删除，got %d", table, id, n)
		}
	}
	for _, id := range []string{"obs-close-b", "obs-live", "rt-new", "d-new", "b-new", "dr-new"} {
		table := map[string]string{
			"obs-close-b": "observations", "obs-live": "observations", "rt-new": "read_traces",
			"d-new": "commit_decisions", "b-new": "evidence_bundles", "dr-new": "distill_runs",
		}[id]
		if n := f.count(t, `SELECT COUNT(*) FROM `+table+` WHERE id = ?`, id); n != 1 {
			t.Errorf("7 天内的 %s/%s 应保留，got %d", table, id, n)
		}
	}
	// 候选：所有老状态都删，所有新状态都留。
	for _, status := range []string{"accepted", "rejected", "failed", "expired", "quarantined", "withdrawn"} {
		if n := f.count(t, `SELECT COUNT(*) FROM candidates WHERE id = ?`, "c-"+status+"-old"); n != 0 {
			t.Errorf("8 天前的 %s 候选应删除，got %d", status, n)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM candidates WHERE id = ?`, "c-"+status+"-new"); n != 1 {
			t.Errorf("7 天内的 %s 候选应保留，got %d", status, n)
		}
	}

	// 记忆是第 1 类产物：行与正文都不受影响。
	if n := f.count(t, `SELECT COUNT(*) FROM memories`); n != 1 {
		t.Errorf("memories 行数不应变化，got %d", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM memories WHERE id = ? AND content = ?`,
		f.memID, "周期关闭必须保留的记忆"); n != 1 {
		t.Errorf("记忆正文不应被清理改动，got %d", n)
	}

	// 文件侧：超 7 天删，7 天内留。
	for _, rel := range []string{
		filepath.Join("plans", "old.jsonl"),
		filepath.Join("spool", "dead-letter", "old.jsonl"),
		filepath.Join("enhance", "old.jsonl"),
		"spawn.log.1", "audit.jsonl.1",
	} {
		if exists(filepath.Join(f.root, rel)) {
			t.Errorf("8 天前的 %s 应删除", rel)
		}
	}
	for _, rel := range []string{
		filepath.Join("plans", "new.jsonl"),
		filepath.Join("spool", "dead-letter", "new.jsonl"),
		filepath.Join("enhance", "new.jsonl"),
	} {
		if !exists(filepath.Join(f.root, rel)) {
			t.Errorf("7 天内的 %s 应保留", rel)
		}
	}

	// 指标文件里的处置清单（实际 0 也写出），权限 0600。
	metricsPath := periodMetricsPath(f.db, period)
	body := readPeriodFile(t, metricsPath)
	for _, want := range []string{
		"## 处置清单",
		"- observations：1",
		"- 证据归档段：0",
		"- 隔离/撤回候选：2",
		"- 完成 Bundle：1",
		"- 裁决账：1",
		"- 文件：plans 1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("指标文件缺少处置清单项 %q：\n%s", want, body)
		}
	}
	if fi, err := os.Stat(metricsPath); err != nil {
		t.Fatalf("Stat 指标文件: %v", err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Errorf("指标文件权限 = %o，want 0600", fi.Mode().Perm())
	}
}

// 周期关闭的证据归档窗口与其它中间数据一致：7 天。
// 1h / 6d 前的无引用归档保留，8 天前的才删；manual `mem gc --evidence` 的 1h grace 不受影响。
func TestMaintainCloseEvidenceUsesSevenDayCutoff(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db := testDB(t)
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if _, err := st.Add(store.AddInput{Content: "证据窗口测试记忆", Project: "p"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	now := time.Now()
	if _, err := st.DB().Exec(`INSERT INTO evidence_sources(id, created_at, updated_at) VALUES ('src-ev', ?, ?)`,
		now.Add(-20*24*time.Hour).Unix(), now.Add(-20*24*time.Hour).Unix()); err != nil {
		t.Fatalf("insert source: %v", err)
	}
	archives := []struct {
		hash string
		at   time.Time
	}{
		{"ah-1h", now.Add(-1 * time.Hour)},
		{"ah-6d", now.Add(-6 * 24 * time.Hour)},
		{"ah-8d", now.Add(-8 * 24 * time.Hour)},
	}
	for i, a := range archives {
		if _, err := st.DB().Exec(`INSERT INTO evidence_archives
			(archive_hash, source_id, generation, from_seq, to_seq, raw_count, byte_size, path, created_at)
			VALUES (?, 'src-ev', 1, ?, ?, 1, 1, ?, ?)`,
			a.hash, i, i+1, filepath.Join(t.TempDir(), a.hash+".jsonl.gz"), a.at.Unix()); err != nil {
			t.Fatalf("insert archive %s: %v", a.hash, err)
		}
	}
	st.Close()

	out, err := captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", db, "--stage", "close", "--json"})
	})
	if err != nil {
		t.Fatalf("maintain --stage=close: %v\n%s", err, out)
	}
	got := decodeJSONOut(t, out)
	if num(stageCounts(t, got, "close"), "evidence_segments") != 1 {
		t.Fatalf("只应回收 8 天前的归档段：%v", got["stages"])
	}
	raw, err := openRawDB(db)
	if err != nil {
		t.Fatalf("打开库: %v", err)
	}
	defer raw.Close()
	for hash, want := range map[string]int{"ah-1h": 1, "ah-6d": 1, "ah-8d": 0} {
		var n int
		if err := raw.QueryRow(`SELECT COUNT(*) FROM evidence_archives WHERE archive_hash = ?`, hash).Scan(&n); err != nil {
			t.Fatalf("统计 %s: %v", hash, err)
		}
		if n != want {
			t.Errorf("归档 %s 行数 = %d，want %d", hash, n, want)
		}
	}
	body := readPeriodFile(t, periodMetricsPath(db, periodID(now)))
	if !strings.Contains(body, "- 证据归档段：1") {
		t.Errorf("指标文件应记录证据归档处置：\n%s", body)
	}
}

// 清理中断：已完成的处置仍写进指标文件，并把 dispose_error 一并落盘（不掩盖）。
func TestMaintainCloseWritesDisposalErrorToMetrics(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := seedCloseFixture(t)
	// 一条被记忆引用、但归档文件读不回的段：证据回收会拒绝删除并中断。
	raw, err := openRawDB(f.db)
	if err != nil {
		t.Fatalf("打开库: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO evidence_archives
		(archive_hash, source_id, generation, from_seq, to_seq, raw_count, byte_size, path, created_at)
		VALUES ('ah-bad', 'src-close', 2, 0, 1, 1, 1, ?, ?)`,
		filepath.Join(t.TempDir(), "missing.jsonl.gz"), f.oldAt); err != nil {
		raw.Close()
		t.Fatalf("insert archive: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO memory_evidence(memory_id, evidence_id, archive_hash, created_at)
		VALUES (?, 'ev-bad', 'ah-bad', ?)`, f.memID, f.oldAt); err != nil {
		raw.Close()
		t.Fatalf("insert memory_evidence: %v", err)
	}
	raw.Close()

	out, err := captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", f.db, "--stage", "close", "--json"})
	})
	if err != nil {
		t.Fatalf("close 清理中断不应让周期关闭整体失败: %v\n%s", err, out)
	}
	got := decodeJSONOut(t, out)
	if !strings.Contains(fmt.Sprint(got["dispose_error"]), "保留集回读校验失败") {
		t.Fatalf("报告应带 dispose_error：%v\n%s", got["dispose_error"], out)
	}
	body := readPeriodFile(t, periodMetricsPath(f.db, periodID(f.now)))
	for _, want := range []string{"## 处置清单", "- observations：1", "- 清理中断：", "保留集回读校验失败"} {
		if !strings.Contains(body, want) {
			t.Errorf("指标文件缺少 %q：\n%s", want, body)
		}
	}
}

// 样本写失败：periods 目录被普通文件占住，close 报错且一条中间数据都不删。
func TestMaintainCloseKeepsTransientWhenSampleWriteFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := seedCloseFixture(t)
	if err := os.WriteFile(periodsDir(f.db), []byte("占位"), 0o600); err != nil {
		t.Fatalf("占位 periods: %v", err)
	}

	out, err := captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", f.db, "--stage", "close", "--json"})
	})
	if err == nil {
		t.Fatalf("周期文件写失败应非零退出\n%s", out)
	}
	got := decodeJSONOut(t, out)
	entry := stageEntry(got, "close")
	if entry == nil || entry["status"] != "error" {
		t.Fatalf("close 阶段应报错：%v", entry)
	}
	if num(got, "disposed") != 0 {
		t.Errorf("写失败时 disposed 必须为 0，got %v", num(got, "disposed"))
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM observations WHERE id='obs-close-a'`,
		`SELECT COUNT(*) FROM candidates WHERE id='c-quarantined-old'`,
		`SELECT COUNT(*) FROM candidates WHERE id='c-rejected-old'`,
		`SELECT COUNT(*) FROM commit_decisions WHERE id='d-old'`,
		`SELECT COUNT(*) FROM read_traces WHERE id='rt-old'`,
		`SELECT COUNT(*) FROM evidence_bundles WHERE id='b-old'`,
		`SELECT COUNT(*) FROM distill_runs WHERE id='dr-old-1'`,
	} {
		if n := f.count(t, q); n != 1 {
			t.Errorf("样本写失败时数据必须原样保留（%s），got %d", q, n)
		}
	}
	if !exists(filepath.Join(f.root, "plans", "old.jsonl")) {
		t.Error("样本写失败时文件侧也不许删")
	}
}

// dry-run：零写零删，只报计数。
func TestMaintainCloseDryRunDisposesNothing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := seedCloseFixture(t)
	period := periodID(f.now)

	out, err := captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", f.db, "--stage", "close", "--dry-run", "--json"})
	})
	if err != nil {
		t.Fatalf("--dry-run: %v\n%s", err, out)
	}
	got := decodeJSONOut(t, out)
	if num(got, "disposed") != 0 || num(got, "metrics_written") != 0 || num(got, "samples_written") != 0 {
		t.Fatalf("dry-run 不得声明写入或删除：%v", got)
	}
	if _, ok := metaValue(t, f.db, periodClosedMetaKey(period)); ok {
		t.Fatal("dry-run 不得写 period_closed")
	}
	if _, err := os.Stat(periodsDir(f.db)); !os.IsNotExist(err) {
		t.Error("dry-run 不得创建 periods 目录")
	}
	counts := stageCounts(t, got, "close")
	if num(counts, "observations") == 0 || num(counts, "transient_candidates") == 0 ||
		num(counts, "would_dispose") == 0 {
		t.Errorf("dry-run 应报告将删计数：%v", counts)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM observations WHERE id='obs-close-a'`,
		`SELECT COUNT(*) FROM candidates WHERE id='c-quarantined-old'`,
		`SELECT COUNT(*) FROM read_traces WHERE id='rt-old'`,
	} {
		if n := f.count(t, q); n != 1 {
			t.Errorf("dry-run 必须零删（%s），got %d", q, n)
		}
	}
	if !exists(filepath.Join(f.root, "plans", "old.jsonl")) {
		t.Error("dry-run 不许删文件")
	}
}

// 备份失败：周期文件可先写，但整轮不许删中间数据。
func TestMaintainCloseBackupFailureDisposesNothing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := seedCloseFixture(t)
	// 让 backup 目录不可写：预览仍能读目录，但 VACUUM INTO 必然失败。
	backupDir := filepath.Join(f.root, "backup")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatalf("MkdirAll backup: %v", err)
	}
	if err := os.Chmod(backupDir, 0o500); err != nil {
		t.Fatalf("Chmod backup: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(backupDir, 0o700) })

	out, err := captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", f.db, "--stage", "close", "--json"})
	})
	if err == nil || !strings.Contains(err.Error(), "备份") {
		t.Fatalf("备份失败应拒绝清理，got %v\n%s", err, out)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM observations WHERE id='obs-close-a'`,
		`SELECT COUNT(*) FROM candidates WHERE id='c-quarantined-old'`,
		`SELECT COUNT(*) FROM commit_decisions WHERE id='d-old'`,
		`SELECT COUNT(*) FROM read_traces WHERE id='rt-old'`,
		`SELECT COUNT(*) FROM evidence_bundles WHERE id='b-old'`,
	} {
		if n := f.count(t, q); n != 1 {
			t.Errorf("备份失败时必须零删（%s），got %d", q, n)
		}
	}
	if !exists(filepath.Join(f.root, "plans", "old.jsonl")) {
		t.Error("备份失败时文件侧也不许删")
	}
}

// 休眠唤醒：更早的未关闭周期最多补写 12 个；补不完时 unclosed>0 且本轮不删任何数据。
func TestMaintainCloseBackfillsAtMostTwelvePeriods(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db := testDB(t)
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := st.Add(store.AddInput{Content: "休眠补关不能删的记忆", Project: "p"}); err != nil {
		st.Close()
		t.Fatalf("Add: %v", err)
	}
	now := time.Now()
	const backlogPeriods = 13
	for i := 1; i <= backlogPeriods; i++ {
		at := now.Add(-time.Duration(i) * 7 * 24 * time.Hour).Unix()
		id := fmt.Sprintf("c-bg-%02d", i)
		if _, err := st.DB().Exec(`INSERT INTO candidates
			(id, session_id, project, kind, content, content_hash, status, source, created_at)
			VALUES (?, 's', 'p', 'fact', ?, ?, 'pending', 'distill', ?)`,
			id, "积压 "+id, "h-"+id, at); err != nil {
			st.Close()
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	st.Close()

	out, err := captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", db, "--stage", "close,gc", "--json"})
	})
	if err != nil {
		t.Fatalf("maintain --stage=close,gc: %v\n%s", err, out)
	}
	got := decodeJSONOut(t, out)
	if num(got, "backfilled") != 12 {
		t.Fatalf("一轮最多补写 12 个周期，got %v\n%s", got["backfilled"], out)
	}
	if num(got, "unclosed") != 1 {
		t.Fatalf("补不完时应报告 1 个未关闭周期，got %v", got["unclosed"])
	}
	if num(got, "disposed") != 0 {
		t.Fatalf("存在未关闭周期时本轮不得删除，got disposed=%v", got["disposed"])
	}
	if entry := stageEntry(got, "gc"); entry == nil || entry["status"] != "skipped" {
		t.Fatalf("未关闭周期存在时 gc 阶段必须跳过：%v", entry)
	}

	// 当前周期 + 补写的 12 个历史周期 = 13 份指标文件；剩下 1 个未关闭周期不写。
	entries, err := os.ReadDir(periodsDir(db))
	if err != nil {
		t.Fatalf("读周期目录: %v", err)
	}
	n := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), periodMetricsSuffix) {
			n++
		}
	}
	if n != 13 {
		t.Errorf("指标文件数 = %d，want 13（当前 + 12 个补写）", n)
	}
	var left int
	raw, err := openRawDB(db)
	if err != nil {
		t.Fatalf("打开库: %v", err)
	}
	defer raw.Close()
	if err := raw.QueryRow(`SELECT COUNT(*) FROM candidates WHERE status='pending'`).Scan(&left); err != nil {
		t.Fatalf("统计 pending: %v", err)
	}
	if left != backlogPeriods {
		t.Errorf("未补完时 pending 候选不得被删/改，got %d，want %d", left, backlogPeriods)
	}

	// 第二次 close：补齐剩余的 1 个周期并首次执行清理，写入处置清单与 disposed 标记。
	out, err = captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", db, "--stage", "close", "--json"})
	})
	if err != nil {
		t.Fatalf("第二次 close: %v\n%s", err, out)
	}
	got = decodeJSONOut(t, out)
	if num(got, "backfilled") != 1 || num(got, "unclosed") != 0 {
		t.Fatalf("第二次应补完最后 1 个周期：%v\n%s", got, out)
	}
	if num(got, "already_closed") != 1 || num(got, "metrics_written") != 0 {
		t.Fatalf("第二次不应重写当前周期：%v", got)
	}
	metricsPath := periodMetricsPath(db, periodID(now))
	body := readPeriodFile(t, metricsPath)
	if !strings.Contains(body, "## 处置清单") ||
		strings.Contains(body, "- 候选标过期（pending）：0") {
		t.Fatalf("补关完成后应写非零处置清单：\n%s", body)
	}
	metricsBytes := []byte(body)
	samplesBytes := []byte(readPeriodFile(t, periodSamplesPath(db, periodID(now))))

	// 第三次 close：已处置，零写零删，文件字节不变。
	out, err = captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", db, "--stage", "close", "--json"})
	})
	if err != nil {
		t.Fatalf("第三次 close: %v\n%s", err, out)
	}
	got = decodeJSONOut(t, out)
	if num(got, "already_closed") != 1 || num(got, "already_disposed") != 1 || num(got, "disposed") != 0 {
		t.Fatalf("第三次应跳过：%v", got)
	}
	if got := readPeriodFile(t, metricsPath); got != string(metricsBytes) {
		t.Errorf("第三次 close 不得改写指标文件")
	}
	if got := readPeriodFile(t, periodSamplesPath(db, periodID(now))); got != string(samplesBytes) {
		t.Errorf("第三次 close 不得改写样本文件")
	}
}

// 同周期重复 close 必须字节一致：已关闭+文件齐全时不再重建；
// 处置清单只在首次清理时写，第二轮不得清零。
func TestMaintainCloseSamePeriodIsByteStable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := seedCloseFixture(t)
	period := periodID(f.now)

	out, err := captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", f.db, "--stage", "close", "--json"})
	})
	if err != nil {
		t.Fatalf("首次 close: %v\n%s", err, out)
	}
	first := decodeJSONOut(t, out)
	if num(first, "disposed") == 0 {
		t.Fatalf("首次 close 应实际处置：%v", first)
	}
	metricsPath := periodMetricsPath(f.db, period)
	samplesPath := periodSamplesPath(f.db, period)
	metricsBefore := readPeriodFile(t, metricsPath)
	samplesBefore := readPeriodFile(t, samplesPath)
	if !strings.Contains(metricsBefore, "- observations：1") {
		t.Fatalf("首次处置清单应写入实际计数：\n%s", metricsBefore)
	}

	// 造一条“新但不超期”的 pending：若第二轮重建当前指标，pending 积压/最老年龄会变；
	// 但它不属于可处置数据，预览应判 0，文件必须保持不变。
	raw, err := openRawDB(f.db)
	if err != nil {
		t.Fatalf("打开库: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO candidates
		(id, session_id, project, kind, content, content_hash, status, source, created_at)
		VALUES ('c-drift', 's', 'p', 'fact', '时钟漂移证据', 'h-c-drift', 'pending', 'distill', ?)`,
		f.now.Add(-24*time.Hour).Unix()); err != nil {
		raw.Close()
		t.Fatalf("insert drift: %v", err)
	}
	raw.Close()

	// 第二次走 CLI：只允许补关更早周期，不得重写当前周期。
	out, err = captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", f.db, "--stage", "close", "--json"})
	})
	if err != nil {
		t.Fatalf("第二次 close: %v\n%s", err, out)
	}
	second := decodeJSONOut(t, out)
	if num(second, "metrics_written") != 0 || num(second, "disposed") != 0 {
		t.Fatalf("第二次 close 不得重写或再次处置：%v\n%s", second, out)
	}
	if num(second, "already_closed") != 1 {
		t.Fatalf("第二次 close 应报告 already_closed：%v", second)
	}
	if got := readPeriodFile(t, metricsPath); got != metricsBefore {
		t.Errorf("第二次 close 后指标文件字节变化")
	}
	if got := readPeriodFile(t, samplesPath); got != samplesBefore {
		t.Errorf("第二次 close 后样本文件字节变化")
	}

	// 直接换一个同周期的时钟再跑阶段，模拟机器时钟漂移；仍必须一字不差。
	st, err := store.Open(f.db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	rep := &maintainReport{}
	counts := map[string]int{}
	if err := maintainCloseStage(st, f.now.Add(2*time.Hour), false, rep, counts); err != nil {
		st.Close()
		t.Fatalf("时钟漂移 close: %v", err)
	}
	st.Close()
	if got := readPeriodFile(t, metricsPath); got != metricsBefore {
		t.Errorf("时钟漂移后指标文件字节变化")
	}
	if got := readPeriodFile(t, samplesPath); got != samplesBefore {
		t.Errorf("时钟漂移后样本文件字节变化")
	}
}

// 同一周期后续出现“新超期”数据：下一次 close 必须删除，并把计数累加到原处置清单；
// 再下一次无新数据时不再改文件。
func TestMaintainCloseDisposesNewStaleDataInLaterRun(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := seedCloseFixture(t)
	period := periodID(f.now)
	metricsPath := periodMetricsPath(f.db, period)

	if _, err := captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", f.db, "--stage", "close", "--json"})
	}); err != nil {
		t.Fatalf("首次 close: %v", err)
	}
	first := readPeriodFile(t, metricsPath)
	if !strings.Contains(first, "- 候选删除 accepted / expired / rejected / failed：1 / 1 / 1 / 1") {
		t.Fatalf("首次处置计数异常：\n%s", first)
	}

	// 首次 close 之后才写入一条 8 天前的 rejected 候选（属于更早周期）。
	raw, err := openRawDB(f.db)
	if err != nil {
		t.Fatalf("打开库: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO candidates
		(id, session_id, project, kind, content, content_hash, status, source, created_at, decided_at)
		VALUES ('c-extra-rejected', 's', 'p', 'fact', '迟到超期候选', 'h-c-extra', 'rejected', 'distill', ?, ?)`,
		f.now.Add(-8*24*time.Hour).Unix(), f.now.Add(-8*24*time.Hour).Unix()); err != nil {
		raw.Close()
		t.Fatalf("insert extra: %v", err)
	}
	raw.Close()

	out, err := captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", f.db, "--stage", "close", "--json"})
	})
	if err != nil {
		t.Fatalf("第二次 close: %v\n%s", err, out)
	}
	second := decodeJSONOut(t, out)
	if num(second, "disposed") == 0 {
		t.Fatalf("出现新的超期数据后必须处置：%v", second)
	}
	var n int
	raw, err = openRawDB(f.db)
	if err != nil {
		t.Fatalf("打开库: %v", err)
	}
	if err := raw.QueryRow(`SELECT COUNT(*) FROM candidates WHERE id='c-extra-rejected'`).Scan(&n); err != nil {
		raw.Close()
		t.Fatalf("统计迟到候选: %v", err)
	}
	raw.Close()
	if n != 0 {
		t.Fatalf("8 天前的迟到候选必须被删，got %d", n)
	}
	merged := readPeriodFile(t, metricsPath)
	if !strings.Contains(merged, "- 候选删除 accepted / expired / rejected / failed：1 / 1 / 2 / 1") {
		t.Fatalf("处置计数应累加而不是清零：\n%s", merged)
	}

	// 第三次：没有新的超期数据，文件字节不变。
	out, err = captureStdout(t, func() error {
		return cmdMaintain([]string{"--db", f.db, "--stage", "close", "--json"})
	})
	if err != nil {
		t.Fatalf("第三次 close: %v\n%s", err, out)
	}
	third := decodeJSONOut(t, out)
	if num(third, "disposed") != 0 || num(third, "metrics_written") != 0 {
		t.Fatalf("无新数据时不得再写/再删：%v", third)
	}
	if got := readPeriodFile(t, metricsPath); got != merged {
		t.Errorf("无新数据时指标文件字节变化")
	}
}

// 常量单一来源：cmd 与 store 的 TransientRetention 相等，文件侧默认配置引用它。
func TestTransientRetentionSingleSource(t *testing.T) {
	if TransientRetention != store.TransientRetention {
		t.Fatalf("cmd.TransientRetention = %s，store = %s", TransientRetention, store.TransientRetention)
	}
	if TransientRetention != 7*24*time.Hour {
		t.Fatalf("TransientRetention = %s，want 7d", TransientRetention)
	}
	if store.BundleTerminalRetention != store.TransientRetention ||
		store.DecisionRetention != store.TransientRetention {
		t.Fatalf("store 保留常量未引用 TransientRetention：bundle=%s decision=%s transient=%s",
			store.BundleTerminalRetention, store.DecisionRetention, store.TransientRetention)
	}
	cfg := defaultFileRetentionConfig()
	if cfg.PlansAge != TransientRetention || cfg.BackupsAge != TransientRetention ||
		cfg.TransientAge != TransientRetention {
		t.Fatalf("文件侧默认保留期未引用 TransientRetention：%+v", cfg)
	}

	// GCCandidates / GCObservations 的 0 值兜底也必须落在同一常量上：
	// 8 天前的行删、5 天前的行留，任何一处默认值漂移都会让这条断言失败。
	db := testDB(t)
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	now := time.Now()
	atOld := now.Add(-8 * 24 * time.Hour).Unix()
	atFresh := now.Add(-5 * 24 * time.Hour).Unix()
	for _, row := range []struct {
		id string
		at int64
	}{{"c-default-old", atOld}, {"c-default-fresh", atFresh}} {
		if _, err := st.DB().Exec(`INSERT INTO candidates
			(id, session_id, project, kind, content, content_hash, status, source, created_at, decided_at)
			VALUES (?, 's', 'p', 'fact', ?, ?, 'accepted', 'distill', ?, ?)`,
			row.id, "内容 "+row.id, "h-"+row.id, row.at, row.at); err != nil {
			t.Fatalf("insert %s: %v", row.id, err)
		}
	}
	for _, row := range []struct {
		id string
		at int64
	}{{"o-default-old", atOld}, {"o-default-fresh", atFresh}} {
		if _, err := st.DB().Exec(`INSERT INTO observations(id, session_id, project, event, content_hash, created_at)
			VALUES (?, 's', 'p', 'post-tool-use', ?, ?)`, row.id, "h-"+row.id, row.at); err != nil {
			t.Fatalf("insert %s: %v", row.id, err)
		}
	}
	if _, err := st.GCCandidates(0, 0); err != nil {
		t.Fatalf("GCCandidates(0,0): %v", err)
	}
	if _, err := st.GCObservations(0, 50000); err != nil {
		t.Fatalf("GCObservations(0): %v", err)
	}
	count := func(query, id string) int {
		var n int
		if err := st.DB().QueryRow(query, id).Scan(&n); err != nil {
			t.Fatalf("计数 %s: %v", id, err)
		}
		return n
	}
	if n := count(`SELECT COUNT(*) FROM candidates WHERE id = ?`, "c-default-old"); n != 0 {
		t.Errorf("GCCandidates 默认窗口应为 7 天，8 天前候选仍存在")
	}
	if n := count(`SELECT COUNT(*) FROM candidates WHERE id = ?`, "c-default-fresh"); n != 1 {
		t.Errorf("GCCandidates 默认窗口不得短于 7 天，5 天前候选被删")
	}
	if n := count(`SELECT COUNT(*) FROM observations WHERE id = ?`, "o-default-old"); n != 0 {
		t.Errorf("GCObservations 默认窗口应为 7 天，8 天前观测仍存在")
	}
	if n := count(`SELECT COUNT(*) FROM observations WHERE id = ?`, "o-default-fresh"); n != 1 {
		t.Errorf("GCObservations 默认窗口不得短于 7 天，5 天前观测被删")
	}
}
