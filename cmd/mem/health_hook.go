package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/health"
)

// 钩子的健康侧纪律：全部只读或后台拉起，任何失败都只写 stderr。
// 钩子跑在宿主的每个会话开头与每次提问之前，一次异常不能让用户没法工作。

const (
	// deepFreshAfter 与 health 包的过期口径一致（7 天）。这里单独写一份是因为
	// 钩子要在「合并深检结论」时判断新鲜度，而 health.Report.Stale 只描述
	// Fast 自己的判断，拿不到「状态文件里这份结论还算不算数」。
	deepFreshAfter = 7 * 24 * time.Hour
	// deepDailyAfter 是「跨夜长会话」的兜底：本地日期没变但已满 24h 仍要复验。
	deepDailyAfter = 24 * time.Hour
	// deepBlockingRetry 让「上次为阻断」的机器在 1h 后自动复验，不等 24h。
	deepBlockingRetry = time.Hour
	// healthLockTTL 之后锁视为陈旧：深检挂掉不会留下永久占用的锁。
	healthLockTTL = 10 * time.Minute
)

// nowFunc 便于测试把「现在」固定住。
var nowFunc = time.Now

// spawnDeep 是包内变量，测试据此注入 stub，避免单测真的拉起子进程。
//
// go test 的可执行文件就是 mem 自己：真按 os.Executable() 拉起，会把整个
// 测试套件再跑一遍。因此测试二进制里返回 nil 表示「不拉起」，生产二进制
// 没有 -test.* 标志，守卫不生效。
var spawnDeep = func(name string, args ...string) *exec.Cmd {
	if flag.CommandLine.Lookup("test.v") != nil {
		return nil
	}
	return exec.Command(name, args...)
}

// healthLine 是 SessionStart / UserPromptSubmit 前置的那一行（≤180 字符）。
// 无阻断时返回 ""，钩子不注入任何健康文本。
func healthLine(paths newHookPaths, now time.Time) string {
	return health.Line(healthReport(paths, now))
}

// healthReport 把快检结论与「仍新鲜」的深检结论合并。
//
// 为什么要合并：health.Fast 对 model_* 的推断只在深检确实探过模型时让位
// （State.Primary.Configured），而深检落盘的 Blocking 才是那一轮的完整结论。
// 只认 Fast 会让一份刚写下的深检阻断在下一次 `--deep` 之前消失，正好违背
// 「深检新鲜时其结论覆盖快检推断」。合并以 code 去重，计数仍按条数。
func healthReport(paths newHookPaths, now time.Time) health.Report {
	report := health.Fast(healthPaths(paths), now)
	st, err := health.LoadState(paths.HealthStatePath)
	if err != nil || !deepFresh(st.Report, now) {
		return report
	}
	report.Blocking = mergeFindings(report.Blocking, st.Report.Blocking)
	return report
}

func deepFresh(report health.Report, now time.Time) bool {
	if report.CheckedAt.IsZero() {
		return false
	}
	return now.Sub(report.CheckedAt) <= deepFreshAfter
}

func mergeFindings(base, extra []health.Finding) []health.Finding {
	seen := make(map[string]bool, len(base))
	for _, f := range base {
		seen[f.Code] = true
	}
	for _, f := range extra {
		if seen[f.Code] {
			continue
		}
		seen[f.Code] = true
		base = append(base, f)
	}
	return base
}

// maybeSpawnDeep 在「该复验」时后台拉起 `mem status --deep --quiet`。
//
// 判断依据只看深检状态与本地文件，不靠快检看起来恢复了来猜认证状态：
// 状态缺失、跨本地日期、满 24h、model.json 刚改过、上次阻断已过 1h。
func maybeSpawnDeep(paths newHookPaths, report health.Report, now time.Time) {
	if !deepDue(paths, report, now) {
		return
	}
	lock, ok := acquireHealthLock(paths.HealthLockPath, now)
	if !ok {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "v2mem hook: 无法定位自身可执行文件，跳过深检:", err)
		lock.Close()
		_ = os.Remove(paths.HealthLockPath)
		return
	}
	cmd := spawnDeep(exe, "status", "--deep", "--quiet")
	if cmd == nil {
		// 测试二进制：不拉起，也不留锁，免得影响后续用例。
		lock.Close()
		_ = os.Remove(paths.HealthLockPath)
		return
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "v2mem hook: 深检拉起失败，已跳过:", err)
		lock.Close()
		_ = os.Remove(paths.HealthLockPath)
		return
	}
	// 不 Wait：深检可能跑几十秒，钩子不能等它。Release 让子进程脱离本进程，
	// 锁文件留在盘上，由下一次会话按 10 分钟 TTL 接管。
	_ = cmd.Process.Release()
	lock.Close()
}

// deepDue 是复验条件表，条件之间是「或」，任一条成立就值得再探一次。
func deepDue(paths newHookPaths, report health.Report, now time.Time) bool {
	checked := report.CheckedAt
	if checked.IsZero() {
		return true
	}
	if localDate(checked) != localDate(now) {
		return true
	}
	if now.Sub(checked) >= deepDailyAfter {
		return true
	}
	if modelTouchedAfter(checked) {
		return true
	}
	return len(report.Blocking) > 0 && now.Sub(checked) >= deepBlockingRetry
}

func localDate(t time.Time) string {
	return t.Local().Format("2006-01-02")
}

// modelTouchedAfter 判断 model.json 是否在上次深检之后被改过。
//
// 比较前把 mtime 截到秒：health-state.json 的 checked_at 落盘时也截到秒，
// 不截会让「与深检同一秒内写下的配置」永远显得更新，每个会话都重复拉起。
func modelTouchedAfter(checked time.Time) bool {
	info, err := os.Stat(distill.DefaultModelConfigPath())
	if err != nil {
		return false
	}
	return info.ModTime().Truncate(time.Second).After(checked)
}

// acquireHealthLock 用 O_EXCL 抢深检锁。返回的 *os.File 由调用方关闭；
// 文件本身留在盘上作为 TTL 依据，不在成功路径删除。
func acquireHealthLock(path string, now time.Time) (*os.File, bool) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "v2mem hook: 深检锁目录不可写，已跳过:", err)
		return nil, false
	}
	lock, ok := createLock(path)
	if ok {
		return lock, true
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, false
	}
	if now.Sub(info.ModTime()) <= healthLockTTL {
		// 有活着的深检在跑：并发会话只允许一个。
		return nil, false
	}
	// 陈旧锁：上一次深检可能被强杀。先删再抢，抢不到就让给别人。
	if err := os.Remove(path); err != nil {
		return nil, false
	}
	return createLock(path)
}

func createLock(path string) (*os.File, bool) {
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, false
	}
	return lock, true
}

// healthSession 是 health/session.json 的内容：这一轮会话何时开始、
// 异步深检的结论是否已经补投过。
type healthSession struct {
	SessionID string    `json:"session_id"`
	StartedAt time.Time `json:"started_at"`
	Surfaced  bool      `json:"surfaced"`
}

func writeSessionMarker(paths newHookPaths, sessionID string, now time.Time) error {
	return saveSessionMarker(paths.HealthSessionPath, healthSession{
		SessionID: sessionID, StartedAt: now, Surfaced: false,
	})
}

// saveSessionMarker 原子写：同目录临时文件 + rename，权限 0600。
// UserPromptSubmit 会读改写 surfaced，半截文件会让补投判断失误。
func saveSessionMarker(path string, marker healthSession) error {
	data, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(append(data, '\n')); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func readSessionMarker(path string) (healthSession, error) {
	var marker healthSession
	data, err := os.ReadFile(path)
	if err != nil {
		return marker, err
	}
	if err := json.Unmarshal(data, &marker); err != nil {
		return healthSession{}, err
	}
	return marker, nil
}

// surfaceAsyncHealth 是 UserPromptSubmit 的一次性补投：本会话开始之后
// 深检才写出阻断结论、且还没投递过时，返回同一行并写回 surfaced=true。
// 其余情况返回 "" —— 同一结论不在同一会话里刷第二遍。
func surfaceAsyncHealth(paths newHookPaths, sessionID string, now time.Time) string {
	marker, err := readSessionMarker(paths.HealthSessionPath)
	if err != nil {
		// 没跑过 SessionStart（或标记损坏）时当作「本会话没有基线」，不补投。
		if !errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintln(os.Stderr, "v2mem hook: 会话标记不可读，跳过健康补投:", err)
		}
		return ""
	}
	if marker.Surfaced {
		return ""
	}
	// 标记只描述一个会话；别的会话留下的标记不能拿来给当前会话补投。
	if marker.SessionID != "" && sessionID != "" && marker.SessionID != sessionID {
		return ""
	}
	st, err := health.LoadState(paths.HealthStatePath)
	if err != nil {
		return ""
	}
	// 过期的深检结论不必再补投：它已经不能代表当前机器。
	if !deepFresh(st.Report, now) {
		return ""
	}
	if !st.Report.CheckedAt.After(marker.StartedAt) {
		return ""
	}
	if len(st.Report.Blocking) == 0 {
		return ""
	}
	line := health.Line(st.Report)
	if line == "" {
		return ""
	}
	marker.Surfaced = true
	if err := saveSessionMarker(paths.HealthSessionPath, marker); err != nil {
		// 写不回去就还没投递过：宁可这次不投，也不在同一会话里重复刷屏。
		fmt.Fprintln(os.Stderr, "v2mem hook: 会话标记写回失败，跳过健康补投:", err)
		return ""
	}
	return line
}

// composeSessionStart 拼 SessionStart 的注入内容，健康行独立于记忆命中：
// 没有 memories 时也保留 line。超预算先砍 memories，最后才截 line。
func composeSessionStart(line, memories string, maxChars int) string {
	fixed := reflectionInstruction
	if line != "" {
		fixed += "\n\n" + line
	}
	if memories == "" {
		return fixed
	}
	// maxChars<=0 表示不限预算，与 recentMemoryContext 的口径一致。
	if maxChars <= 0 || runeLen(fixed)+2+runeLen(memories) <= maxChars {
		return fixed + "\n\n" + memories
	}
	if budget := maxChars - runeLen(fixed) - 2; budget > 0 {
		return fixed + "\n\n" + truncateRunes(memories, budget)
	}
	return truncateRunes(fixed, maxChars)
}

// composePromptContext 把补投的健康行前置到检索结果。健康行总是保留：
// 它只有一行，且是用户唯一能知道「模型不可用」的入口。
func composePromptContext(line, text string, maxChars int) string {
	switch {
	case line == "":
		return text
	case text == "":
		return line
	}
	if budget := maxChars - runeLen(line) - 2; maxChars > 0 && budget > 0 {
		text = truncateRunes(text, budget)
	}
	return line + "\n\n" + text
}

func runeLen(s string) int {
	return len([]rune(s))
}

// truncateRunes 按字符截断并补省略号；max<=1 时只留省略号，
// 用于健康行本身超预算的极端情况。
func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if max <= 0 {
		return ""
	}
	if len(runes) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return string(runes[:max-1]) + "…"
}
