// Package health implements v2mem's health model: a strictly local fast check
// and the one-line summary the host hook injects.
//
// 为什么快检必须只读：它跑在每个会话的开头与每次提示之前，一旦写盘或出网，
// 就会和钩子预算、模型调用互相干扰。所以这里只有 os.ReadFile 级别的操作：
// 不写状态、不探测 CLI 的登录态、不调用模型。深检的结论由 state.go 持久化，
// 快检只负责读它并判断新鲜度。
package health

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/pipeline"
)

const (
	// stateStaleAfter 与 metrics 的 7 天窗口一致：更早的深检结果已经不能代表
	// 当前机器，继续拿它阻断等于让一次过期结论永久卡住用户。
	stateStaleAfter = 7 * 24 * time.Hour
	// pendingOverflow 是 memory 的硬上限（500 条），到了这个数新候选只能进淘汰区。
	pendingOverflow     = 500
	pendingOverdueAfter = 7 * 24 * time.Hour
	pendingAgingAfter   = 3 * 24 * time.Hour
	// slowTimeoutStreak 与 pipeline 的「连续 3 次超时」提示线一致。
	slowTimeoutStreak = 3
	lineMaxRunes      = 180
)

// 健康代码。深检（deep.go）会复用同一批常量，保证两边口径不漂移。
const (
	codeModelUnusable         = "model_unusable"
	codeModelOff              = "model_off"
	codeNoModelConfig         = "no_model_config"
	codeCLIMissing            = "cli_missing"
	codeDataUnreadable        = "data_unreadable"
	codeMemoryEmpty           = "memory_empty"
	codeIndexMissing          = "index_missing"
	codePendingOverflow       = "pending_overflow"
	codePendingOverdue        = "pending_overdue"
	codePendingAging          = "pending_aging"
	codePrimaryFailedFallback = "primary_failed_fallback_ok"
	codeNoFallback            = "no_fallback"
	codeModelSlow             = "model_slow"
	codeDeepStale             = "deep_stale"
	codeZeroHits              = "zero_hits"
)

// Paths 由调用方按真实安装目录填；Fast 只读这些位置，不做任何拼接猜测。
type Paths struct {
	Dir               string
	ModelPath         string
	MemoryPath        string
	PendingPath       string
	MetricsDir        string
	StatePath         string
	PipelineStatePath string
	IndexPath         string
}

// Finding 是一条健康结论。Suggestion 是可直接照做的一句命令，尽量随 code 固定，
// 不让调用方各自编文案。
type Finding struct {
	Code       string `json:"code"`
	Detail     string `json:"detail,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
}

// Report 是快检结果。Stale 表示唯一可用的深检结论已过期，此时模型类阻断已降级为提示。
type Report struct {
	CheckedAt   time.Time `json:"checked_at"`
	Stale       bool      `json:"stale"`
	Blocking    []Finding `json:"blocking"`
	Warnings    []Finding `json:"warnings"`
	Suggestions []string  `json:"suggestions"`
}

// suggestion 是每个代码的唯一建议文案。同一件事只说一句，避免报告里出现三句近似的话。
func suggestion(code string) string {
	switch code {
	case codeModelUnusable, codeNoModelConfig, codePrimaryFailedFallback:
		return "终端运行 codebuddy 后 /login；或 mem setup --mode api --provider deepseek 配 fallback"
	case codeCLIMissing:
		return "mem setup --mode cli 重新探测；或在用 API fallback 期间忽略"
	case codeModelOff:
		return "确认是否有意关闭；要恢复跑 mem setup --mode cli，或 --mode api --provider deepseek"
	case codeNoFallback:
		return "mem setup --mode api --provider deepseek（会先用真实 prompt 验证 key，通过才写盘）"
	case codeMemoryEmpty:
		return "先修模型，再重跑 mem migrate；用 mem observe 看丢弃原因"
	case codePendingOverflow, codePendingOverdue, codePendingAging:
		return "mem observe 看积压；下一轮提炼会按 200k 分批消费"
	case codeDataUnreadable:
		return "先备份 ~/.v2mem/store/memory.md，再检查文件格式"
	case codeIndexMissing:
		return "mem migrate 重建索引；索引可由 memory.md 重建"
	case codeZeroHits:
		return "mem search 试一次；仍 0 命中就跑 mem migrate 重建索引"
	case codeModelSlow, codeDeepStale:
		return "mem status --deep 复验；持续慢先查网络，或配 API fallback"
	default:
		return ""
	}
}

// Fast 跑一次纯本地快检。任何输入缺失或不可读都降级为「没有信号」，
// 绝不让一份坏文件把整个钩子拖垮 —— 返回 Report 而不是 error 就是为了这个。
func Fast(p Paths, now time.Time) Report {
	r := Report{CheckedAt: now}

	// 连续超时是 pipeline 自己在本地记录的，不依赖深检是否新鲜。
	if ps, err := pipeline.LoadState(p.PipelineStatePath); err == nil && ps.TimeoutStreak >= slowTimeoutStreak {
		r.add(&r.Warnings, codeModelSlow, "连续 %d 次提炼超时，窗口已缩到 %d 字符 / %d 条候选",
			ps.TimeoutStreak, ps.WindowChars, ps.WindowCandidates)
	}

	cfg, cfgErr := distill.LoadModelConfig(p.ModelPath)
	modelPresent := modelFileExists(p.ModelPath)
	st, stErr := LoadState(p.StatePath)
	stale := stErr != nil || !freshAt(st.Report.CheckedAt, now)
	if stale {
		r.Stale = true
		r.add(&r.Warnings, codeDeepStale, "深检结果缺失、损坏或已超过 7 天")
	}

	// probed 表示这份新鲜状态里确实有模型探测结论。没有结论的「新鲜」状态
	// （全新机器上跑过 --deep、或 mode=off 时期写下的状态）不能拿来顶替本地配置判断：
	// 那会让 no_model_config 被静默 7 天，过期后又突然冒出来。
	// 只有 fallback 的机器（mode=api）也叫探过：那份状态里 fallback 的结论
	// 就是模型可用性的全部依据。
	probed := !stale && (st.Primary.Configured || st.Fallback.Configured)
	switch {
	case cfgErr != nil && probed:
		// 深检确实探过模型时它才是模型结论的唯一来源：刚跑过的探测已经覆盖了
		// model.json 的本地推断，不让两者互相打脸。
	case cfgErr != nil:
		r.add(&r.Blocking, codeNoModelConfig, "model.json 无法读取或无效：%v", cfgErr)
	case cfg.Mode == "off":
		r.add(&r.Blocking, codeModelOff, "model.json 的 mode=off，模型已关闭")
	case probed:
		modelFromState(&r, st)
	default:
		modelFromConfig(&r, cfg, p.ModelPath, modelPresent)
	}

	dataOut(&r, p, now)
	r.Suggestions = collectSuggestions(r)
	return r
}

func (r *Report) add(dst *[]Finding, code, format string, args ...any) {
	*dst = append(*dst, Finding{
		Code:       code,
		Detail:     strings.TrimSpace(fmt.Sprintf(format, args...)),
		Suggestion: suggestion(code),
	})
}

// modelFromState 用新鲜深检的结论说话。规则与 spec 一致：
// primary 失败且 fallback 未配置或也失败才算不可用。
//
// 调用方保证 st.Primary.Configured || st.Fallback.Configured：没有探测结论的状态
// （mode=off 时期写入的、或全新机器上跑过 --deep 但根本没有来源）不能拿来断言
// 模型好坏，那种情况由 Fast 回落到 modelFromConfig。
func modelFromState(r *Report, st State) {
	if !st.Primary.Configured {
		// 只有 fallback 的机器：fallback 成功即静默，失败就是模型不可用。
		if st.Fallback.Configured && !st.Fallback.OK {
			r.add(&r.Blocking, codeModelUnusable, "仅配置了 fallback（%s），且 fallback 探测失败：%s",
				orUnknown(st.Fallback.Source), firstNonEmpty(st.Fallback.Error, "fallback 探测失败"))
		}
		return
	}
	if st.Primary.OK {
		if !st.Fallback.Configured {
			r.add(&r.Warnings, codeNoFallback, "primary（%s）可用，但未配置 API fallback", orUnknown(st.Primary.Source))
		}
		return
	}
	detail := firstNonEmpty(st.Primary.Error, "primary 探测失败")
	if st.Fallback.Configured && st.Fallback.OK {
		r.add(&r.Warnings, codePrimaryFailedFallback, "primary（%s）失败：%s；fallback 正常", orUnknown(st.Primary.Source), detail)
		return
	}
	if !st.Fallback.Configured {
		r.add(&r.Blocking, codeModelUnusable, "primary（%s）失败：%s；且未配置 fallback", orUnknown(st.Primary.Source), detail)
		return
	}
	r.add(&r.Blocking, codeModelUnusable, "primary 与 fallback 均失败：%s；%s",
		detail, firstNonEmpty(st.Fallback.Error, "fallback 探测失败"))
}

// modelFromConfig 在没有新鲜深检时的本地推断。它不猜登录态：
// CLI 在 PATH 上只说明「可执行」，是否已登录由深检回答。
//
// present 表示 model.json 是否真的存在：LoadModelConfig 的零值契约把「没有文件」
// 与「文件里什么都没写」都归一成零值配置，但两者的建议文案不同 —— 前者是没配模型，
// 后者是配了但缺字段。
func modelFromConfig(r *Report, cfg distill.ModelConfig, modelPath string, present bool) {
	if cfg.Mode == "cli" {
		cli := strings.TrimSpace(cfg.CLI)
		if cliOnPath(cli) {
			return
		}
		if name, ok := apiFallback(cfg); ok {
			r.add(&r.Warnings, codeCLIMissing, "CLI %q 不在 PATH，正靠 API fallback（%s）", cli, name)
			return
		}
		r.add(&r.Blocking, codeNoModelConfig, "mode=cli 但 CLI %q 不在 PATH，且未配置 API fallback", cli)
		return
	}
	if !present {
		r.add(&r.Blocking, codeNoModelConfig, "未配置模型来源：%s 不存在，也没有 provider/api_key", filepath.Base(modelPath))
		return
	}
	if strings.TrimSpace(cfg.Provider) == "" {
		r.add(&r.Blocking, codeNoModelConfig, "model.json 的 mode=api 但未配置 provider")
		return
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		r.add(&r.Blocking, codeNoModelConfig, "model.json 的 mode=api 但未配置 api_key（provider=%s）", cfg.Provider)
	}
}

func cliOnPath(name string) bool {
	if name == "" {
		return false
	}
	_, err := exec.LookPath(name)
	return err == nil
}

// modelFileExists 区分「没有 model.json」与「model.json 存在但缺字段」。
// LoadModelConfig 对两者都返回零值配置 + nil error，单看配置判断不出来。
func modelFileExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// apiFallback 返回配置好的 API fallback 描述。没有 key 的 fallback 起不来，
// 不能算「已配置」——那会把真正的阻断藏起来。
func apiFallback(cfg distill.ModelConfig) (string, bool) {
	provider := strings.TrimSpace(cfg.Provider)
	if provider == "" || strings.TrimSpace(cfg.APIKey) == "" {
		return "", false
	}
	return provider + "/" + strings.TrimSpace(cfg.Model), true
}

// dataOut 收集本地数据面的结论：memory.md、索引、pending、metrics。
func dataOut(r *Report, p Paths, now time.Time) {
	lib := readLibrary(p.MemoryPath)
	if !lib.readable {
		r.add(&r.Blocking, codeDataUnreadable, "%s 存在但无法解析，先备份再检查格式", filepath.Base(p.MemoryPath))
	}

	var searches, hits, evicted int
	if metrics, err := memory.ReadMetrics(p.MetricsDir, 7); err == nil {
		for _, m := range metrics {
			searches += m.Searches
			hits += m.EffectiveHits
			evicted += m.Evicted
		}
	}
	// IndexPath 为空表示调用方没有提供索引位置：此时既不能断言「索引缺失」，
	// 也不能断言「索引 ready」，两条依赖索引的规则都跳过（宁可不说，不可说错）。
	indexChecked := p.IndexPath != ""
	indexReady := indexChecked && indexOnDisk(p.IndexPath)

	if lib.readable {
		switch {
		case lib.active == 0 && searches > 0 && evicted > 0:
			r.add(&r.Blocking, codeMemoryEmpty, "memory.md 无有效条目，近 7 天有 %d 次淘汰、%d 次检索", evicted, searches)
		case indexChecked && lib.active > 0 && searches > 0 && !indexReady:
			r.add(&r.Blocking, codeIndexMissing, "近 7 天有 %d 次检索，但索引文件缺失", searches)
		case indexChecked && lib.active > 0 && searches > 0 && hits == 0:
			r.add(&r.Warnings, codeZeroHits, "近 7 天 %d 次检索、0 次有效命中", searches)
		}
	}

	// 队列读不出来只当作「没有信号」：坏 pending 文件不该再派生出新的代码。
	candidates, err := memory.ReadPending(p.PendingPath)
	if err != nil {
		return
	}
	if len(candidates) >= pendingOverflow {
		r.add(&r.Blocking, codePendingOverflow, "待提炼候选 %d 条（上限 %d）", len(candidates), pendingOverflow)
	}
	if oldest, ok := oldestCandidate(candidates); ok {
		age := now.Sub(oldest)
		switch {
		case age >= pendingOverdueAfter:
			r.add(&r.Blocking, codePendingOverdue, "最老候选已等待 %s", humanAge(age))
		case age >= pendingAgingAfter:
			r.add(&r.Warnings, codePendingAging, "最老候选已等待 %s", humanAge(age))
		}
	}
}

type library struct {
	readable bool
	active   int
}

// readLibrary 区分「文件不存在（正常的空库）」与「文件坏了（数据问题）」。
// 解析失败时条目数未知，active 保持 0，但不参与后续「空库」判断。
func readLibrary(path string) library {
	doc, err := memory.Parse(path)
	if errors.Is(err, fs.ErrNotExist) {
		return library{readable: true}
	}
	if err != nil {
		return library{}
	}
	active := 0
	for _, entry := range doc.Entries {
		if entry.Status != "withdrawn" {
			active++
		}
	}
	return library{readable: true, active: active}
}

func indexOnDisk(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func oldestCandidate(candidates []memory.Candidate) (time.Time, bool) {
	var oldest time.Time
	for _, candidate := range candidates {
		created, err := time.Parse(time.RFC3339, candidate.CreatedAt)
		if err != nil {
			continue
		}
		if oldest.IsZero() || created.Before(oldest) {
			oldest = created
		}
	}
	return oldest, !oldest.IsZero()
}

func freshAt(checkedAt, now time.Time) bool {
	if checkedAt.IsZero() {
		return false
	}
	return now.Sub(checkedAt) <= stateStaleAfter
}

func humanAge(d time.Duration) string {
	hours := int(d.Hours())
	if hours < 48 {
		return fmt.Sprintf("%d 小时", hours)
	}
	return fmt.Sprintf("%d 天", hours/24)
}

func collectSuggestions(r Report) []string {
	seen := map[string]bool{}
	var out []string
	for _, group := range [][]Finding{r.Blocking, r.Warnings} {
		for _, f := range group {
			s := f.Suggestion
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func orUnknown(value string) string {
	if strings.TrimSpace(value) == "" {
		return "未知来源"
	}
	return value
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// linePriority 是 spec 固定的钩子展示顺序：只取最高优先级的一条。
var linePriority = []string{
	codeModelUnusable, codeModelOff, codeNoModelConfig, codeDataUnreadable,
	codeMemoryEmpty, codeIndexMissing, codePendingOverflow, codePendingOverdue,
}

var lineTitles = map[string]string{
	codeModelUnusable:   "模型不可用",
	codeModelOff:        "模型已关闭",
	codeNoModelConfig:   "未配置模型",
	codeDataUnreadable:  "记忆文件不可读",
	codeMemoryEmpty:     "记忆为空",
	codeIndexMissing:    "索引缺失",
	codePendingOverflow: "候选队列已满",
	codePendingOverdue:  "候选严重逾期",
}

// Line renders the single hook line: the highest-priority blocking finding,
// plus the total count so the user knows there is more. No blocking → "" so the
// hook injects nothing.
func Line(r Report) string {
	var top *Finding
	for _, code := range linePriority {
		for i := range r.Blocking {
			if r.Blocking[i].Code == code {
				top = &r.Blocking[i]
				break
			}
		}
		if top != nil {
			break
		}
	}
	if top == nil {
		// 未知代码不在优先级表里，但阻断不能因此被静默丢掉：退回第一条。
		if len(r.Blocking) == 0 {
			return ""
		}
		top = &r.Blocking[0]
	}
	title, ok := lineTitles[top.Code]
	if !ok {
		title = top.Code
	}
	sugg := top.Suggestion
	if sugg == "" {
		sugg = suggestion(top.Code)
	}
	line := fmt.Sprintf("v2mem 健康 阻断%d：%s", len(r.Blocking), title)
	if sugg != "" {
		line += "。建议：" + sugg
	}
	return truncate(line, lineMaxRunes)
}

func truncate(text string, max int) string {
	runes := []rune(text)
	if len(runes) <= max {
		return text
	}
	return string(runes[:max-1]) + "…"
}
