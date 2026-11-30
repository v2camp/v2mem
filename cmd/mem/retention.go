package main

// S13「保留与终态出口」：文件侧出口与 mem gc --retention 入口。
//
// 口径来自 docs/design-data-lifecycle.md §2.2 终态保留表、§8.1 顺序铁律、
// §8.2 各类出口表。只清终态、只清过保留期；--dry-run 必须零写；物理删之前
// 必须确认备份有效（cmdGC 的备份前置 + 本文件 sweepRetentionFiles 的函数级守卫）。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/store"
)

// 文件侧保留口径（常量 + 注释，不许散落魔法数）：
//   - PlansAge 与候选/决策账的 7 天对齐：plans/*.jsonl 是批量裁决的回滚凭证，
//     凭证活得和它要回滚的账一样久（§2.2）。
//   - BackupsKeep / BackupsAge：库快照按代数 + 年龄双条件轮转；归档备份目录按年龄。
//     只留最近 1 代、且不超过 7 天。
//   - SpawnMaxBytes 与 audit.MaxArchiveBytes 同一量级（5MiB），避免一处 5MiB、一处无限。
//   - SpoolTmpAge 24h：seg-*.tmp 是「写了一半」的临时段，24h 未转成 .jsonl 即视为死段。
//   - TransientAge 7 天：dead-letter / enhance / spawn.log.* / audit.jsonl.* / 旧周期文件。
//   - CursorAge 30 天：cursor 年龄线；再叠加「transcript 已不存在 / 已完全消费」
//     才删除（见 sweepRetentionFiles 第 (5) 步）。
const (
	plansRetention    = TransientRetention
	backupsKeep       = 1
	backupsRetention  = TransientRetention
	spawnRotateBytes  = 5 << 20
	spoolTmpRetention = 24 * time.Hour
	transientAge      = TransientRetention
	cursorReportAge   = 30 * 24 * time.Hour
)

// fileRetentionConfig 是文件侧保留口径，全部有默认值。
type fileRetentionConfig struct {
	PlansAge      time.Duration // plans/*.jsonl 回滚凭证，与候选/决策账一致的 7 天
	BackupsKeep   int           // backup/ 保留代数
	BackupsAge    time.Duration // backup/ 超过年龄也回收
	SpawnMaxBytes int64         // spawn.log 轮转阈值
	SpoolTmpAge   time.Duration // spool seg-*.tmp 安全回收年龄
	TransientAge  time.Duration // dead-letter / enhance / 轮转归档 / 旧周期文件的保留期
	CursorAge     time.Duration // transcript cursor 终态回收年龄线（30 天 + 完全消费）
}

func defaultFileRetentionConfig() fileRetentionConfig {
	return fileRetentionConfig{
		PlansAge:      plansRetention,
		BackupsKeep:   backupsKeep,
		BackupsAge:    backupsRetention,
		SpawnMaxBytes: spawnRotateBytes,
		SpoolTmpAge:   spoolTmpRetention,
		TransientAge:  transientAge,
		CursorAge:     cursorReportAge,
	}
}

// fileSweepReport 是一次文件侧回收的预览/结果计数。
type fileSweepReport struct {
	Plans           int `json:"plans"`
	Backups         int `json:"backups"`
	SpawnRotated    int `json:"spawn_rotated"`
	SpawnArchives   int `json:"spawn_archives"`
	SpoolTmp        int `json:"spool_tmp"`
	SpoolDeadLetter int `json:"spool_dead_letter"`
	Enhance         int `json:"enhance"`
	AuditArchives   int `json:"audit_archives"`
	Periods         int `json:"periods"`
	CursorsDeleted  int `json:"cursors_deleted"`
	CursorsListed   int `json:"cursors_listed"`
}

// deleted 汇总实际（或预览）删除的文件数，供 maintainReport.Disposed 使用。
func (r *fileSweepReport) deleted() int {
	if r == nil {
		return 0
	}
	return r.Plans + r.Backups + r.SpawnArchives + r.SpoolTmp + r.SpoolDeadLetter +
		r.Enhance + r.AuditArchives + r.Periods + r.CursorsDeleted
}

// olderThan 判断文件 mtime 是否早于 now-age。保留期未配置（<=0）时一律不删，
// 宁可保守；stat 不到的文件也跳过，不让一个坏条目毁掉整轮扫描。
func olderThan(path string, now time.Time, age time.Duration) bool {
	if age <= 0 {
		return false
	}
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	return fi.ModTime().Before(now.Add(-age))
}

// sweepRetentionFiles 扫描并（在非 dry-run 且备份有效时）回收文件侧终态出口。
//
// 先只读扫描、把待删项收进列表，最后统一执行：dry-run 天然零写，实删也不会
// 边遍历边删。§8.1 守卫放在最前面，备份未确认有效时一个字节都不碰。
func sweepRetentionFiles(root string, now time.Time, cfg fileRetentionConfig, dryRun, backupReady bool) (*fileSweepReport, error) {
	// §8.1：破坏性 GC 前必须确认备份有效；--dry-run 零写，不受此限。
	if !dryRun && !backupReady {
		return nil, errors.New("§8.1：备份未确认有效，拒绝物理删（先做库备份再执行 mem gc --retention）")
	}

	rep := &fileSweepReport{}
	var toDelete []string     // 待删普通文件
	var toDeleteDirs []string // 待删目录（backup/ 下的 evidence-gc-*）
	rotateSpawn := false

	// (1) plans/*.jsonl：批量裁决的回滚凭证，按与候选一致的 7 天回收。
	planDir := filepath.Join(root, "plans")
	planEntries, err := readDirIfExists(planDir)
	if err != nil {
		return nil, err
	}
	for _, e := range planEntries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		p := filepath.Join(planDir, e.Name())
		if olderThan(p, now, cfg.PlansAge) {
			rep.Plans++
			toDelete = append(toDelete, p)
		}
	}

	// (2) backup/：库快照 mem-*.db 按「代数 + 年龄」双条件轮转；归档备份目录
	//     evidence-gc-* 按年龄回收。最新一代永不被代数规则挤掉（它就是刚做的备份）。
	backupDir := filepath.Join(root, "backup")
	backupEntries, err := readDirIfExists(backupDir)
	if err != nil {
		return nil, err
	}
	type snapshot struct {
		path string
		mod  time.Time
	}
	var snaps []snapshot
	for _, e := range backupEntries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, "mem-") || !strings.HasSuffix(name, ".db") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return nil, err
		}
		snaps = append(snaps, snapshot{filepath.Join(backupDir, name), fi.ModTime()})
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].mod.After(snaps[j].mod) })
	for i, s := range snaps {
		byGen := cfg.BackupsKeep > 0 && i >= cfg.BackupsKeep
		byAge := cfg.BackupsAge > 0 && s.mod.Before(now.Add(-cfg.BackupsAge))
		if byGen || byAge {
			rep.Backups++
			toDelete = append(toDelete, s.path)
		}
	}
	for _, e := range backupEntries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "evidence-gc-") {
			continue
		}
		p := filepath.Join(backupDir, e.Name())
		if olderThan(p, now, cfg.BackupsAge) {
			rep.Backups++
			toDeleteDirs = append(toDeleteDirs, p)
		}
	}

	// (3) spawn.log：超过体量阈值就轮转为 .1（写入侧 openSpawnLog 直接 append，
	//     重建空当前日志维持「当前日志恒存在」）。
	spawnPath := filepath.Join(root, "spawn.log")
	if fi, err := os.Stat(spawnPath); err == nil && cfg.SpawnMaxBytes > 0 && fi.Size() > cfg.SpawnMaxBytes {
		rotateSpawn = true
		rep.SpawnRotated = 1
	}

	// (4) spool/seg-*.tmp：只回收「半截段」临时文件；完整 .jsonl / .processing
	//     与保护期内的 .tmp 一律不动。递归到 spool/<session>/ 子目录。
	spoolRoot := filepath.Join(root, "spool")
	_ = filepath.WalkDir(spoolRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil // 不存在/不可读的分支跳过，不让一个坏目录毁掉整轮
		}
		name := d.Name()
		if !strings.HasPrefix(name, "seg-") || !strings.HasSuffix(name, ".tmp") {
			return nil
		}
		if olderThan(path, now, cfg.SpoolTmpAge) {
			rep.SpoolTmp++
			toDelete = append(toDelete, path)
		}
		return nil
	})

	// (5) evidence/transcripts/*.cursor：游标只有 Path/Offset/Tools，没有显式「会话
	//     终态」字段。用「文件年龄 + transcript 消费状态」判定终态：超过 CursorAge
	//     且（transcript 已不存在，或 stat.Size() <= Offset 即完全消费）才回收。
	//     30 天远大于任何活动会话；Size > Offset（有未读余量）或文件不可读时保留，
	//     只删明确终态，绝不猜着删。dry-run 下同样只计数（下面统一跳过物理删）。
	cursorRoot := filepath.Join(root, "evidence", "transcripts")
	_ = filepath.WalkDir(cursorRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".cursor") || !olderThan(path, now, cfg.CursorAge) {
			return nil
		}
		rep.CursorsListed++
		if cursorReclaimable(path) {
			rep.CursorsDeleted++
			toDelete = append(toDelete, path)
		}
		return nil
	})

	// (6) spool/dead-letter：坏行/坏段原文保留 7 天供人工修复，超期回收。
	deadLetterRoot := filepath.Join(spoolRoot, "dead-letter")
	_ = filepath.WalkDir(deadLetterRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if olderThan(path, now, cfg.TransientAge) {
			rep.SpoolDeadLetter++
			toDelete = append(toDelete, path)
		}
		return nil
	})

	// (7) enhance/*.jsonl：正文改写归档，保留 7 天；只认顶层 .jsonl，不碰其它文件。
	enhanceEntries, err := readDirIfExists(filepath.Join(root, "enhance"))
	if err != nil {
		return nil, err
	}
	for _, e := range enhanceEntries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		p := filepath.Join(root, "enhance", e.Name())
		if olderThan(p, now, cfg.TransientAge) {
			rep.Enhance++
			toDelete = append(toDelete, p)
		}
	}

	// (8)(9) spawn.log.* / audit.jsonl.*：轮转归档超过 7 天回收。当前日志不动，
	// 体量轮转仍由 rotateSpawnLog 与 internal/audit 负责，这里只清历史档。
	rootEntries, err := readDirIfExists(root)
	if err != nil {
		return nil, err
	}
	for _, e := range rootEntries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		p := filepath.Join(root, name)
		switch {
		case isRotationArchive(name, "spawn.log"):
			if olderThan(p, now, cfg.TransientAge) {
				rep.SpawnArchives++
				toDelete = append(toDelete, p)
			}
		case isRotationArchive(name, "audit.jsonl"):
			if olderThan(p, now, cfg.TransientAge) {
				rep.AuditArchives++
				toDelete = append(toDelete, p)
			}
		}
	}

	// (10) periods/<period>.{metrics,samples}.md：按「最近 N 个周期」保留，
	// 当前与上一周期永不删除。文件必须同时超 7 天才回收，避免刚补写的旧周期文件
	// 在本轮被计数规则顺手删掉。
	toDelete = append(toDelete, sweepOldPeriodFiles(root, now, cfg.TransientAge, rep)...)

	// --dry-run：报告已就绪，直接返回，盘上一个字节都不改。
	if dryRun {
		return rep, nil
	}

	for _, p := range toDelete {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return rep, err
		}
	}
	for _, p := range toDeleteDirs {
		if err := os.RemoveAll(p); err != nil {
			return rep, err
		}
	}
	if rotateSpawn {
		if err := rotateSpawnLog(spawnPath); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// cursorReclaimable 判断超龄 cursor 是否已到终态：transcript 不存在，或已被
// 完全消费（Size <= Offset）。坏 JSON、读不到 cursor、transcript 不可读时一律
// 返回 false（保留）——判不准就不删。
func cursorReclaimable(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var cur transcriptCursor
	if err := json.Unmarshal(b, &cur); err != nil {
		return false
	}
	fi, err := os.Stat(cur.Path)
	if err != nil {
		return os.IsNotExist(err) // 只有「确实不存在」算终态；权限等不可读保留
	}
	return fi.Size() <= cur.Offset
}

// readDirIfExists 读目录；目录不存在视为空，不报错（新库还没建 plans/backup 是常态）。
func readDirIfExists(dir string) ([]fs.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return entries, nil
}

// isRotationArchive 判断 name 是否为 base 的数字后缀轮转档（spawn.log.1 / audit.jsonl.3）。
// 只认纯数字后缀：spawn.log.tmp 之类的临时文件不在回收口径里。
func isRotationArchive(name, base string) bool {
	prefix := base + "."
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	suffix := strings.TrimPrefix(name, prefix)
	if suffix == "" {
		return false
	}
	for _, r := range suffix {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// sweepOldPeriodFiles 收集超过「最近 N 个周期」且超 7 天的周期文件。
//
// metrics 保留最近 MetricsRetention 个周期，samples 保留最近 SamplesRetention 个；
// 当前与上一周期无条件保留（避免在边界上把刚写出的文件按计数规则删掉）。
// 只计数不删除，物理删仍由调用方统一执行（dry-run 天然零写）。
func sweepOldPeriodFiles(root string, now time.Time, age time.Duration, rep *fileSweepReport) []string {
	dir := filepath.Join(root, "periods")
	entries, err := readDirIfExists(dir)
	if err != nil {
		return nil
	}
	type periodFile struct {
		path   string
		period string
	}
	var metrics, samples []periodFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		switch {
		case strings.HasSuffix(name, periodMetricsSuffix):
			p := strings.TrimSuffix(name, periodMetricsSuffix)
			if _, _, err := parsePeriodID(p); err == nil {
				metrics = append(metrics, periodFile{filepath.Join(dir, name), p})
			}
		case strings.HasSuffix(name, periodSamplesSuffix):
			p := strings.TrimSuffix(name, periodSamplesSuffix)
			if _, _, err := parsePeriodID(p); err == nil {
				samples = append(samples, periodFile{filepath.Join(dir, name), p})
			}
		}
	}
	current := periodID(now)
	previous := ""
	if start, _, err := periodRange(current); err == nil {
		previous = periodID(start.Add(-time.Second))
	}

	var out []string
	for _, group := range []struct {
		files []periodFile
		keep  int
	}{
		{metrics, MetricsRetention},
		{samples, SamplesRetention},
	} {
		sort.Slice(group.files, func(i, j int) bool { return group.files[i].period > group.files[j].period })
		keep := make(map[string]bool, group.keep+2)
		for i, f := range group.files {
			if i < group.keep || f.period == current || f.period == previous {
				keep[f.period] = true
			}
		}
		for _, f := range group.files {
			if keep[f.period] || !olderThan(f.path, now, age) {
				continue
			}
			rep.Periods++
			out = append(out, f.path)
		}
	}
	return out
}

// rotateSpawnLog 把当前 spawn.log 轮转为 .1 并重建空文件（与 audit.rotate 同口径）。
func rotateSpawnLog(path string) error {
	if err := os.Remove(path + ".1"); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(path, path+".1"); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return f.Close()
}

// dbRetentionReport 是库侧三个回收方法的结果汇总。
type dbRetentionReport struct {
	Candidates *store.CandGCResult     `json:"candidates"`
	Bundles    *store.BundleGCResult   `json:"bundles"`
	Decisions  *store.DecisionGCResult `json:"decisions"`
}

// retentionResult 是一次终态保留回收的汇总：文件侧 + 库侧。
type retentionResult struct {
	DryRun     bool
	BackupRoot string
	Files      *fileSweepReport
	DB         *dbRetentionReport
}

// runRetention 是 cmdGCRetention 的执行核心（供 mem gc --retention 与
// maintain --stage=gc 复用）。
//
// dry-run：只做文件侧预览，库侧三个方法没有预览模式，一律跳过（零写）；
// 此时 st 允许为 nil，调用方无需为了预览去 Open（Open 会跑迁移）。
// 实删：沿用 §8.1 顺序——文件侧 → 完成 Bundle → 候选 → 决策账；st 必须已打开，
// backupRoot 非空只是「真做过备份」的凭证（备份前置仍在调用方）。
func runRetention(st *store.Store, dbPath string, dryRun bool, backupRoot string) (*retentionResult, error) {
	cfg := defaultFileRetentionConfig()
	if dbPath == "" {
		dbPath = store.DefaultPath()
	}
	root := filepath.Dir(dbPath)

	if dryRun {
		rep, err := sweepRetentionFiles(root, time.Now(), cfg, true, false)
		if err != nil {
			return nil, err
		}
		return &retentionResult{DryRun: true, BackupRoot: backupRoot, Files: rep}, nil
	}
	if st == nil {
		return nil, errors.New("runRetention: 非 dry-run 需要已打开的库")
	}

	rep, err := sweepRetentionFiles(root, time.Now(), cfg, false, true)
	if err != nil {
		return nil, err
	}
	bundles, err := st.GCTerminalBundles(0)
	if err != nil {
		return nil, err
	}
	cand, err := st.GCCandidates(TransientRetention, TransientRetention)
	if err != nil {
		return nil, err
	}
	decisions, err := st.GCCommitDecisions(0)
	if err != nil {
		return nil, err
	}
	return &retentionResult{
		BackupRoot: backupRoot,
		Files:      rep,
		DB: &dbRetentionReport{
			Candidates: cand, Bundles: bundles, Decisions: decisions,
		},
	}, nil
}

// cmdGCRetention 是 mem gc --retention 的 CLI 包装：只负责打开库与打印。
//
// 实删：cmdGC 只在备份前置通过（或 --no-backup 显式豁免，既有逃生口）后才派发
// 到这里，故非 dry-run 视为 §8.1 已满足。
func cmdGCRetention(c common, dryRun bool, backupRoot string) error {
	dbPath := c.db
	if dbPath == "" {
		dbPath = store.DefaultPath()
	}
	if dryRun {
		res, err := runRetention(nil, dbPath, true, backupRoot)
		if err != nil {
			return err
		}
		return printRetentionReport(c, res)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	res, err := runRetention(st, dbPath, false, backupRoot)
	if err != nil {
		return err
	}
	return printRetentionReport(c, res)
}

// printRetentionReport 输出文件侧 + 库侧的预览/结果计数。
func printRetentionReport(c common, r *retentionResult) error {
	if c.json {
		return printJSON(struct {
			DryRun     bool               `json:"dry_run"`
			BackupRoot string             `json:"backup_root,omitempty"`
			Files      *fileSweepReport   `json:"files"`
			DB         *dbRetentionReport `json:"db,omitempty"`
		}{r.DryRun, r.BackupRoot, r.Files, r.DB})
	}
	rep, db := r.Files, r.DB
	if r.DryRun {
		fmt.Println("dry-run 预览（零写：不删文件、不写库、不生成备份快照）")
	} else {
		shown := r.BackupRoot
		if shown == "" {
			shown = "（--no-backup 逃生口）"
		}
		fmt.Printf("备份根：%s\n", shown)
	}
	fmt.Printf("文件侧：plans %d，backup %d，spawn 轮转 %d / 归档 %d，spool .tmp %d / dead-letter %d，enhance %d，audit 归档 %d，periods %d，cursor 报数 %d（删除 %d）\n",
		rep.Plans, rep.Backups, rep.SpawnRotated, rep.SpawnArchives, rep.SpoolTmp,
		rep.SpoolDeadLetter, rep.Enhance, rep.AuditArchives, rep.Periods, rep.CursorsListed, rep.CursorsDeleted)
	if db == nil {
		fmt.Println("库侧：dry-run 跳过（GCCandidates / GCTerminalBundles / GCCommitDecisions 无预览模式）")
		return nil
	}
	fmt.Printf("库侧：候选 过期%d/删已采纳%d/删过期%d/删已拒%d/删失败%d，完成 Bundle %d（items %d，引用保护跳过 %d），孤立决策 %d\n",
		db.Candidates.Expired, db.Candidates.Deleted, db.Candidates.DeletedExpired,
		db.Candidates.DeletedRejected, db.Candidates.DeletedFailed,
		db.Bundles.Bundles, db.Bundles.Items, db.Bundles.SkippedReferenced, db.Decisions.Deleted)
	return nil
}
