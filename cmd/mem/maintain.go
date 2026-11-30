package main

// S8：`mem maintain` —— 统一维护门面的第一段（design-data-lifecycle §3、§10 P2）。
//
// 本期承接的是「故障恢复」这一半：
//   - 过期租约不必专门恢复：ClaimProposalBundle / NextRunnableProposalBundle
//     已把 `lease_until <= now` 视为可重认领（进程被杀留下的 leased 会被接管）；
//   - 最老优先连续处理，预算内推进到队列清空、全源让位或出现新隔离为止；
//   - `--force` 只解除退避（not_before=0），不改 attempt——attempt 是「试过几次」的事实；
//   - 成功后写 maintain:last_ok，与 gc/consolidate 同一水位键。
//
// **提交 / 拒绝本期恒为 0**：候选的确定性提交矩阵 + 模型自动裁决由 S10 接入
// （§6），这里既不能假装提交过，也不能省略字段——输出里显式列 0 并注明，
// 让「还没接」与「接了但为 0」在机器侧可区分。
//
// 单实例租约（§3 第 1 步）不在本切片：当前并发保护是 Bundle 级租约，
// 两个 maintain 同时跑只会有一次认领成功，不会重复消费同一窗口。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/commit"
	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/evidence"
	"github.com/v2camp/v2mem/internal/proposal"
	"github.com/v2camp/v2mem/internal/store"
)

// maintainDefaultMaxBundles 是一次唤醒的默认预算。600 按每窗最多 50 条证据估算，
// 单轮可推进约 3 万条序号，足以覆盖 transcript 存量；仍只处理有限窗口，剩下的
// 留给下一轮。显式 `--max-bundles 0` 也落回默认，而不是变成「不处理」。
const maintainDefaultMaxBundles = 600

// maintainDefaultMaxAdjudications 是单次自动裁决的默认上限：
// 与 accept --all-pending 的 1000 不同，maintain 是常驻小步，200 条足够一轮灰度，
// 剩下的下一轮继续，避免一次唤醒写库过久。
const maintainDefaultMaxAdjudications = 200

// 休眠补关：一次最多补写 12 个周期；再往前只扫描 520 个周期（约 10 年）就停止，
// 避免损坏时间戳把「找未关闭周期」变成无界循环。
const (
	closeBackfillLimit     = 12
	closeBackfillScanLimit = 520
)

// 裁决范围：this-run 只覆盖本轮产出的 Bundle（默认，最小爆炸半径）；
// all 覆盖当前全部 pending（供灰度/排障显式 opt-in）。
const (
	maintainAdjudicateThisRun = "this-run"
	maintainAdjudicateAll     = "all"
)

// 维护阶段（S15）：`--stage` 只决定「本次跑哪些阶段」，默认 proposal。
// 执行顺序固定为 proposal → adjudicate → consolidate → snapshot → close → gc，
// 与书写顺序无关。close 必须排在 gc 之前：周期文件先写成功，清理才有据可依。
const (
	maintainStageProposal    = "proposal"
	maintainStageAdjudicate  = "adjudicate"
	maintainStageConsolidate = "consolidate"
	maintainStageSnapshot    = "snapshot"
	maintainStageClose       = "close"
	maintainStageGC          = "gc"
	maintainStageAll         = "all"
)

// maintainStageOrder 是唯一允许的执行顺序：依赖关系（裁决要在候选之后、
// 快照要在归并之后、close 要在 gc 之前）都编码在这里，不让调用方自己拼顺序。
var maintainStageOrder = []string{
	maintainStageProposal, maintainStageAdjudicate, maintainStageConsolidate,
	maintainStageSnapshot, maintainStageClose, maintainStageGC,
}

// parseMaintainStages 把 `--stage` 规整成固定顺序的阶段列表。
//
// 规则：
//   - 默认 / 空值 = proposal；逗号可多选，去重后按 maintainStageOrder 输出；
//   - all = proposal + consolidate + snapshot + close + gc，显式 opt-in；开启 --model-auto 时追加 adjudicate；
//   - 含 proposal 时，--model-auto 在它之后追加 adjudicate（默认路径行为不变）；
//   - 显式点名 adjudicate 必须同时给 --model-auto，否则是用例错误——单跑裁决没有
//     「本轮 Bundle」可裁，必须由用户显式确认归因与范围；
//   - close 不需要模型配置：它只从 DB 聚合并写周期文件。
func parseMaintainStages(spec string, modelAuto bool) ([]string, error) {
	if strings.TrimSpace(spec) == "" {
		spec = maintainStageProposal
	}
	parts := strings.Split(spec, ",")
	want := map[string]bool{}
	all := false
	for _, raw := range parts {
		name := strings.ToLower(strings.TrimSpace(raw))
		switch name {
		case "":
			return nil, fmt.Errorf("--stage 含空值（%q），用法：proposal|adjudicate|consolidate|snapshot|close|gc|all", spec)
		case maintainStageAll:
			all = true
			want[maintainStageProposal] = true
			want[maintainStageConsolidate] = true
			want[maintainStageSnapshot] = true
			want[maintainStageClose] = true
			want[maintainStageGC] = true
		case maintainStageProposal, maintainStageAdjudicate, maintainStageConsolidate,
			maintainStageSnapshot, maintainStageClose, maintainStageGC:
			want[name] = true
		default:
			return nil, fmt.Errorf("--stage 只支持 proposal|adjudicate|consolidate|snapshot|close|gc|all，got %q", raw)
		}
	}
	if all && len(parts) > 1 {
		return nil, errors.New("--stage=all 不能与其他阶段同用（它已包含 proposal/consolidate/snapshot/close/gc）")
	}
	if want[maintainStageProposal] && modelAuto {
		// proposal 之后的追加动作：显式 --stage 与默认路径共用同一条规则。
		want[maintainStageAdjudicate] = true
	}
	if want[maintainStageAdjudicate] && !modelAuto {
		return nil, errors.New("--stage=adjudicate 需要同时给 --model-auto 与可归因的 --model-tag")
	}
	out := make([]string, 0, len(want))
	for _, name := range maintainStageOrder {
		if want[name] {
			out = append(out, name)
		}
	}
	return out, nil
}

func hasMaintainStage(stages []string, name string) bool {
	for _, s := range stages {
		if s == name {
			return true
		}
	}
	return false
}

// maintainStageReport 是单个阶段的账目。status: ok|error|skipped。
// counts 的键随阶段而定（proposal: processed/ok/…；snapshot: scanned/snapshotted/…；
// gc: plans/backups/…；close: metrics_written/samples_written/disposed/…）。
// Period 只在 close 阶段填写。
type maintainStageReport struct {
	Name   string         `json:"name"`
	Status string         `json:"status"`
	Period string         `json:"period,omitempty"`
	Counts map[string]int `json:"counts,omitempty"`
	Error  string         `json:"error,omitempty"`
}

// maintainLocalGenerator 是「本地模型来源」的构造点。
//
// 生产与 `mem distill --proposal --executor auto` 同一条路径：model.json / 环境变量
// 解析出 provider，失败则返回不可用占位，让链路降级到规则兜底（BuildChain 的链尾）。
// 单测替换它，就能在无模型环境里覆盖 ok / partial / quarantined 分支，
// 不把「本机恰好装了 ollama」变成用例结果的一部分。
var maintainLocalGenerator = func(cfg distill.ModelConfig, model string, timeout time.Duration) proposal.Generator {
	fn, name, err := distill.PromptCompleter(proposalOptions(cfg, "ollama", model, timeout))
	if err != nil {
		return proposal.UnavailableGenerator("local", err)
	}
	return proposal.PromptGenerator(name, fn)
}

// maintainReport 是文本与 `--json` 的共同账目。
//
// Committed 在未开 --model-auto 时恒 0（S10 之前的口径保留）；开启后是自动裁决
// 真正落库的条数。AdjudicateScope 为空即「本轮没跑裁决」，与「跑了但为 0」可区分。
type maintainReport struct {
	DryRun             bool   `json:"dry_run"`
	CatchUp            bool   `json:"catch_up"`
	Forced             int    `json:"forced_retry"`
	Processed          int    `json:"processed"`
	OK                 int    `json:"ok"`
	Noop               int    `json:"noop"`
	Fail               int    `json:"fail"`
	Partial            int    `json:"partial"`
	Quarantine         int    `json:"quarantine"`
	Backlog            int    `json:"backlog"`
	WouldGenerate      int    `json:"would_generate"`
	Committed          int    `json:"committed"`
	Rejected           int    `json:"rejected"`
	AdjudicateScope    string `json:"adjudicate_scope"`
	WouldAdjudicate    int    `json:"would_adjudicate"`
	Adjudicated        int    `json:"adjudicated"`
	Deferred           int    `json:"deferred"`
	Conflict           int    `json:"conflict"`
	AdjudicationErrors int    `json:"adjudication_errors"`
	Remaining          int    `json:"remaining"`
	Blocked            string `json:"blocked,omitempty"`
	// 周期关闭账目：Period 为空即「本轮没跑 close」，与「跑了但样本为 0」可区分。
	Period         string `json:"period"`
	MetricsWritten int    `json:"metrics_written"`
	SamplesWritten int    `json:"samples_written"`
	Disposed       int    `json:"disposed"`
	Backfilled     int    `json:"backfilled"`
	Unclosed       int    `json:"unclosed"`
	// AlreadyClosed/AlreadyDisposed 表示同周期重复 close：文件不再重写、处置不再执行。
	AlreadyClosed   int `json:"already_closed"`
	AlreadyDisposed int `json:"already_disposed"`
	// DisposeError 非空表示周期文件已写成功，但清理阶段中途失败（已删部分保留计数）。
	// 它不把 close 阶段判为失败：周期关闭的成立条件是两个文件与标记写成功。
	DisposeError string                `json:"dispose_error,omitempty"`
	Stages       []maintainStageReport `json:"stages,omitempty"`
	Results      []maintainStep        `json:"results,omitempty"`
}

// maintainStep 是单个 Bundle 的处理账目。error 必须逐窗保留：
// 汇成总数就只剩「失败 2」，没人知道是哪一窗、为什么。
type maintainStep struct {
	Bundle       string `json:"bundle"`
	Session      string `json:"session,omitempty"`
	Executor     string `json:"executor,omitempty"`
	Status       string `json:"status"`
	BundleStatus string `json:"bundle_status,omitempty"`
	Inserted     int    `json:"inserted"`
	Attempt      int    `json:"attempt"`
	Error        string `json:"error,omitempty"`
}

func cmdMaintain(args []string) (retErr error) {
	var c common
	fs := flag.NewFlagSet("maintain", flag.ContinueOnError)
	c.register(fs)
	// --catch-up 与默认行为等价：保留它是为了让 Harness / SOP 明示「这是故障恢复」，
	// 而不是新增一条只有名字不同的路径。
	catchUp := fs.Bool("catch-up", false, "故障恢复：恢复过期租约后最老优先重试可恢复窗口（与默认行为等价）")
	dry := fs.Bool("dry-run", false, "只读预演：不认领、不落候选、不写库")
	force := fs.Bool("force", false, "把退避中的 fail/partial/backlog 清零 not_before，本轮立即重试（不改 attempt）")
	maxBundles := fs.Int("max-bundles", maintainDefaultMaxBundles, "本次最多处理几个 Bundle")
	// S10：proposal 之后的自动裁决。默认关——灰度通过前保持 proposal-only。
	modelAuto := fs.Bool("model-auto", false, "proposal 之后按提交矩阵自动裁决候选（默认关；Conflict/Defer 保留）")
	modelTag := fs.String("model-tag", "", "裁决归因 model@promptver（默认取 model.json 的 model_tag）")
	adjudicateScope := fs.String("adjudicate-scope", maintainAdjudicateThisRun, "裁决范围：this-run（只本轮 Bundle）| all（全部 pending）")
	maxAdjudications := fs.Int("max-adjudications", maintainDefaultMaxAdjudications, "单次最多裁决多少条候选")
	// S15：阶段选择。默认 proposal（与历史行为一致）；逗号可多选，顺序固定。
	stageSpec := fs.String("stage", maintainStageProposal, "阶段：proposal|adjudicate|consolidate|snapshot|close|gc|all（默认 proposal；逗号可多选）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	stageExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "stage" {
			stageExplicit = true
		}
	})
	stages, err := parseMaintainStages(*stageSpec, *modelAuto)
	if err != nil {
		return err
	}
	runProposal := hasMaintainStage(stages, maintainStageProposal)
	runAdjudicate := hasMaintainStage(stages, maintainStageAdjudicate)

	if *dry && *force {
		return errors.New("--dry-run 与 --force 不能同用：前者只读，后者会写 not_before")
	}
	if *adjudicateScope != maintainAdjudicateThisRun && *adjudicateScope != maintainAdjudicateAll {
		return fmt.Errorf("--adjudicate-scope 只支持 %s|%s，got %q",
			maintainAdjudicateThisRun, maintainAdjudicateAll, *adjudicateScope)
	}
	limit := *maxBundles
	if limit <= 0 {
		limit = maintainDefaultMaxBundles
	}
	adjLimit := *maxAdjudications
	if adjLimit <= 0 {
		adjLimit = maintainDefaultMaxAdjudications
	}

	st, err := store.Open(c.db)
	if err != nil {
		return err
	}
	defer st.Close()
	// 失败点亮（S11 触达面）：任何已开库后的失败都写 last_fail_at + 简短原因，
	// 下一次 SessionStart 就能在注入行里看到「维护失败」。成功路径由 markMaintainOK
	// 写 last_ok，触达面按 last_ok >= last_fail 判恢复，不需要手动清键。
	defer func() {
		if retErr != nil {
			markMaintainFail(st, retErr)
		}
	}()

	// 只有 proposal/adjudicate 需要模型来源；consolidate/snapshot/gc 单跑时不为无关的
	// model.json 买单（配置坏了也不该挡住纯文件回收与快照复制）。
	var tag string
	var runner *proposal.Runner
	if runProposal || runAdjudicate {
		model, timeout := distill.LoadConfig(distill.ConfigPath())
		cfg, err := distill.LoadModelConfig("")
		if err != nil {
			// 与 distill 同一条 fail-closed：非法 model.json 当「没配」会静默外发。
			return fmt.Errorf("读取模型配置失败（%s）: %w", distill.DefaultModelConfigPath(), err)
		}
		// 归因优先级：显式 --model-tag > model.json.model_tag。开启自动裁决却没有可
		// 归因的 tag 时必须报错——写空 tag 等于放弃「按版本回滚」的唯一凭据。
		tag = strings.TrimSpace(*modelTag)
		if tag == "" && *modelAuto {
			tag = strings.TrimSpace(cfg.ModelTag)
		}
		if runAdjudicate && tag == "" {
			return errors.New("--model-auto 需要可归因的 model tag：请传 --model-tag 或在 model.json 配置 model_tag")
		}
		if runProposal {
			ev := evidence.New(st)
			// auto（本地模型）+ 规则兜底：模型不可用时仍能把决策/踩坑类证据落成候选，
			// 而不是让整条队列停在 backlog。
			chain, err := proposal.BuildChain("auto", ev, proposal.Deps{
				Local: maintainLocalGenerator(cfg, model, timeout),
				Rules: proposal.NewRulesGenerator(),
			})
			if err != nil {
				return err
			}
			runner = &proposal.Runner{
				St: st, Reader: ev, Chain: chain, Owner: "cli",
				LeaseTTL: 2 * time.Minute, Limit: evidence.DefaultBundleLimit,
				MaxBytes: evidence.DefaultBundleBytes,
			}
		}
	}

	rep := &maintainReport{DryRun: *dry, CatchUp: *catchUp}
	if *force && runProposal {
		n, ferr := st.ForceRetryHeads(time.Now().Unix())
		if ferr != nil {
			return ferr
		}
		rep.Forced = n
	}

	// 阶段按固定顺序执行；任一步出错立即停止，已完成阶段的账目原样保留。
	var stageErr error
	failedStage := ""
	for _, stage := range stages {
		entry := maintainStageReport{Name: stage, Counts: map[string]int{}}
		var serr error
		switch stage {
		case maintainStageProposal:
			// dry-run 用 Peek 预演，不认领、不落库。
			if *dry {
				serr = maintainPreview(st, runner, rep, limit)
			} else {
				serr = maintainRun(st, runner, rep, limit)
			}
			if serr == nil {
				bl, berr := st.Backlog(time.Now().Unix())
				if berr != nil {
					serr = berr
				} else {
					rep.Remaining = bl.OpenBundles
				}
			}
			entry.Counts = map[string]int{
				"processed": rep.Processed, "ok": rep.OK, "noop": rep.Noop,
				"fail": rep.Fail, "partial": rep.Partial, "quarantine": rep.Quarantine,
				"backlog": rep.Backlog, "would_generate": rep.WouldGenerate,
				"remaining": rep.Remaining,
			}
		case maintainStageAdjudicate:
			// 只有本轮真的产出过候选，this-run 才有东西可裁；单条失败聚合返回、
			// 不阻断其余，已成功的裁决留在库里（与 accept 逐条语义一致）。
			serr = adjudicateRun(st, rep, adjudicateOptions{
				Scope: *adjudicateScope, Tag: tag, Limit: adjLimit, DryRun: *dry,
				Bundles: maintainProcessedBundles(rep),
			})
			entry.Counts = map[string]int{
				"would_adjudicate": rep.WouldAdjudicate, "adjudicated": rep.Adjudicated,
				"committed": rep.Committed, "deferred": rep.Deferred,
				"conflict": rep.Conflict, "errors": rep.AdjudicationErrors,
			}
		case maintainStageConsolidate:
			var cres *consolidateReport
			cres, serr = runConsolidate(st, consolidateOptions{DryRun: *dry})
			if cres != nil {
				if cres.Skipped {
					entry.Status = "skipped"
				}
				entry.Counts = map[string]int{
					"scanned": cres.Result.Scanned, "groups": cres.Result.Groups,
					"superseded": cres.Result.Superseded,
				}
			}
		case maintainStageSnapshot:
			ev := evidence.New(st)
			var srep *evidence.SnapshotReport
			srep, serr = ev.SnapshotMemories(nil, true, *dry)
			if srep != nil {
				// 与 consolidate 一致：没有可处理的记忆就标 skipped，
				// 让「跑了但无事可做」与「真的快照了 0 条」可区分。
				if srep.Scanned == 0 {
					entry.Status = "skipped"
				}
				entry.Counts = map[string]int{
					"scanned": srep.Scanned, "snapshotted": srep.Snapshotted,
					"skipped": srep.Skipped, "failed": srep.Failed, "records": srep.Records,
				}
			}
		case maintainStageClose:
			// 只写周期文件，不删除中间数据（删除属 Task 7，接在同一成功路径之后）。
			serr = maintainCloseStage(st, time.Now(), *dry, rep, entry.Counts)
			entry.Period = rep.Period
		case maintainStageGC:
			// 还有未关闭周期时不做终态回收：close 已为它们跳过删除，gc 尾随再来一遍
			// 会把「样本还没写成功」的中间数据按 7 天规则清掉。
			if rep.Unclosed > 0 {
				entry.Status = "skipped"
				entry.Error = fmt.Sprintf("还有 %d 个未关闭周期，跳过终态回收", rep.Unclosed)
			} else {
				serr = maintainRetentionStage(st, c.db, *dry, entry.Counts)
			}
		}
		if serr != nil {
			entry.Status = "error"
			entry.Error = serr.Error()
			rep.Stages = append(rep.Stages, entry)
			stageErr = serr
			failedStage = stage
			break
		}
		if entry.Status == "" {
			entry.Status = "ok"
		}
		rep.Stages = append(rep.Stages, entry)
	}

	if !*dry && stageErr == nil {
		// 只有命令成功返回才打点；阶段有错时留给 markMaintainFail，不写成功水位。
		markMaintainOK(st)
	}
	// 默认 proposal-only 的错误路径保持历史行为：不打印半截报告，直接返回错误。
	if stageErr != nil && !stageExplicit && failedStage == maintainStageProposal {
		return stageErr
	}
	if err := printMaintainReport(rep, c.json, stageExplicit); err != nil {
		return err
	}
	return stageErr
}

// stepWithBusyRetry 对 SQLITE_BUSY 做小步重试：短命维护进程被锁时
// 直接整轮早停会让积压永远消化不动；非瞬时错误仍如实返回。
func stepWithBusyRetry(ctx context.Context, runner *proposal.Runner) (*proposal.Outcome, error) {
	var out *proposal.Outcome
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		out, err = runner.Step(ctx)
		if err == nil || !isTransientDBError(err) {
			return out, err
		}
		time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
	}
	return out, err
}

// maintainCloseStage 执行 close 阶段：写周期文件、标记关闭，再清理超过 7 天的中间数据。
//
// 顺序铁律（spec「7 天中间数据保留」）：
//  1. 先关当前周期；已有 period_closed 且两个文件都在时不重建（保证重复执行字节一致）；
//  2. 若存在更早的未关闭且有数据的周期，按最老优先补写（最多 12 个）；
//  3. 只有当前与补写周期都写成功、且没有剩余未关闭周期时，才做删除；
//  4. 删除前先 backupBeforeMutating，备份失败则一个字节都不删；
//  5. 每轮都只读评估是否有新的可处置数据；有才 backup+dispose 并把本轮计数累加进
//     周期处置清单（原子更新指标文件），没有则不改文件，保证重复 close 字节稳定。
//
// dry-run 只渲染与计数：不建目录、不写文件、不写 period_closed/period_disposed、不做备份、不删数据。
func maintainCloseStage(st *store.Store, now time.Time, dryRun bool, rep *maintainReport, counts map[string]int) error {
	period := periodID(now)
	rep.Period = period
	counts["metrics_written"] = 0
	counts["samples_written"] = 0
	counts["samples_overflow"] = 0
	counts["disposed"] = 0
	counts["backfilled"] = 0
	counts["unclosed"] = 0
	counts["already_closed"] = 0
	counts["already_disposed"] = 0

	// 当前周期已关闭且两个文件都在：不再重建/重写，文件必须保持首次关闭时的字节。
	currentClosed, err := periodIsClosed(st, period)
	if err != nil {
		return err
	}
	skipCurrent := currentClosed && periodArtifactsExist(st, period)
	if skipCurrent {
		counts["already_closed"] = 1
		rep.AlreadyClosed = 1
	}

	// 休眠补关候选：更早、未关闭、且本周期确有中间数据的周期（最老优先）。
	pending, err := unclosedPeriodsBefore(st, period)
	if err != nil {
		return err
	}
	wouldBackfill := len(pending)
	if wouldBackfill > closeBackfillLimit {
		wouldBackfill = closeBackfillLimit
	}
	counts["would_backfill"] = wouldBackfill
	remainingAfterBackfill := len(pending) - wouldBackfill
	rep.Unclosed = len(pending)

	disposed, err := periodIsDisposed(st, period)
	if err != nil {
		return err
	}
	if disposed {
		counts["already_disposed"] = 1
		rep.AlreadyDisposed = 1
	}

	// 只有确实要写当前周期时才计算指标：已有文件时不触碰快照口径。
	var build *periodArtifactText
	sampleCount := 0
	if !skipCurrent {
		build, err = buildPeriodArtifacts(st, period, now)
		if err != nil {
			return err
		}
		sampleCount = len(build.Samples.Samples)
		counts["samples"] = sampleCount
		counts["samples_overflow"] = build.Samples.Overflow
	}

	if dryRun {
		// 预演口径：metrics_written / samples_written 仍为 0（真的没写）。
		if !skipCurrent {
			counts["would_write_metrics"] = 1
			counts["would_write_samples"] = sampleCount
		}
		// 每轮都只读评估「还有没有新的可处置数据」（含 pending 过期）；
		// 补关未完成时 close 不会删，故只有剩余为 0 才预览。
		if remainingAfterBackfill == 0 {
			dis, derr := previewCloseDisposal(st, st.Path(), now)
			if derr != nil {
				return derr
			}
			mergeDisposalCounts(counts, dis)
			counts["would_dispose"] = dis.total()
			if dis.CandidatesExpired > 0 {
				counts["would_expire_candidates"] = dis.CandidatesExpired
			}
		}
		counts["unclosed"] = remainingAfterBackfill
		return nil
	}

	if !skipCurrent {
		arts, werr := writeBuiltPeriodArtifacts(st, period, build)
		if werr != nil {
			return werr
		}
		rep.MetricsWritten = 1
		rep.SamplesWritten = arts.Samples
		counts["metrics_written"] = 1
		counts["samples_written"] = arts.Samples

		// 标记只在两个文件都写成功后落库：失败留空，下一轮重写覆盖。
		if err := st.MetaSet(periodClosedMetaKey(period), strconv.FormatInt(now.Unix(), 10)); err != nil {
			return fmt.Errorf("写周期关闭标记失败: %w", err)
		}
		counts["closed"] = 1
	}

	// 补写更早的周期：每个周期写完立刻落标记；任一失败立即返回，本轮不删。
	backfilled := 0
	for _, p := range pending {
		if backfilled >= closeBackfillLimit {
			break
		}
		if _, err := writePeriodArtifacts(st, p, now); err != nil {
			return fmt.Errorf("补写周期 %s 失败: %w", p, err)
		}
		if err := st.MetaSet(periodClosedMetaKey(p), strconv.FormatInt(now.Unix(), 10)); err != nil {
			return fmt.Errorf("写周期 %s 关闭标记失败: %w", p, err)
		}
		backfilled++
	}
	rep.Backfilled = backfilled
	counts["backfilled"] = backfilled
	remaining := len(pending) - backfilled
	rep.Unclosed = remaining
	counts["unclosed"] = remaining
	if remaining > 0 {
		// 还有未关闭周期：即使数据已超 7 天也不删，等下一轮继续补写。
		return nil
	}
	// 每轮都只读评估是否出现新的可处置数据（删除或 pending 过期）。
	// 没有新数据时不动 metrics/samples，保证同周期重复 close 字节稳定。
	dbPath := st.Path()
	preview, perr := previewCloseDisposal(st, dbPath, now)
	if perr != nil {
		return perr
	}
	if preview.total() == 0 && preview.CandidatesExpired == 0 {
		return nil
	}

	// 备份前置：沿用 gc 的同一道门；失败直接返回，本轮零删除。
	bak, err := backupBeforeMutating(dbPath, false, "")
	if err != nil {
		return err
	}
	backupRoot := ""
	if bak != "" {
		backupRoot = backupDirFor(dbPath, "")
	}

	dis, disposeErr := disposeTransient(st, dbPath, now, backupRoot)
	// 处置清单是累计值：把本轮实际处置叠加到 db_meta 里的历史计数上，绝不清零。
	accum, lerr := loadPeriodDisposal(st, period)
	if lerr != nil {
		return lerr
	}
	addPeriodDisposal(accum, periodDisposalFromClose(dis))
	if disposeErr != nil {
		accum.Error = joinDisposalError(accum.Error, disposeErr.Error())
	}
	writeErr := writeDisposalToMetrics(st, period, accum)
	if writeErr == nil {
		if serr := savePeriodDisposal(st, period, accum); serr != nil {
			writeErr = serr
		}
	}
	if writeErr == nil {
		// 处置清单已落盘（含「清理中断」原因）：后续同周期 close 仍会评估新数据，
		// 但不会重复累计已经写入的计数。
		if merr := st.MetaSet(periodDisposedMetaKey(period), strconv.FormatInt(now.Unix(), 10)); merr != nil {
			writeErr = fmt.Errorf("写周期处置标记失败: %w", merr)
		}
	}
	mergeDisposalCounts(counts, dis)
	rep.Disposed = dis.total()
	counts["disposed"] = rep.Disposed
	if combined := errors.Join(disposeErr, writeErr); combined != nil {
		// 周期文件与标记已经写成功：清理/回写失败只记在报告里，不把整个关闭判为失败。
		rep.DisposeError = combined.Error()
		fmt.Fprintf(os.Stderr, "v2mem maintain: 周期关闭后清理中断: %v\n", combined)
		return nil
	}
	return nil
}

// writeDisposalToMetrics 把累计处置清单原子写入当前周期指标文件。
// 返回值只表示文件写失败。
func writeDisposalToMetrics(st *store.Store, period string, pd *PeriodDisposal) error {
	return writePeriodDisposalFile(st, period, pd)
}

// loadPeriodDisposal 读取该周期的累计处置 JSON；不存在时返回空清单。
func loadPeriodDisposal(st *store.Store, period string) (*PeriodDisposal, error) {
	raw, ok, err := st.MetaGet(periodDisposalMetaKey(period))
	if err != nil {
		return nil, fmt.Errorf("读周期累计处置失败: %w", err)
	}
	pd := &PeriodDisposal{}
	if ok && strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), pd); err != nil {
			return nil, fmt.Errorf("解析周期累计处置失败: %w", err)
		}
	}
	return pd, nil
}

// savePeriodDisposal 把累计处置 JSON 写回 db_meta，供下轮 close 继续累加。
func savePeriodDisposal(st *store.Store, period string, pd *PeriodDisposal) error {
	b, err := json.Marshal(pd)
	if err != nil {
		return fmt.Errorf("序列化周期累计处置失败: %w", err)
	}
	if err := st.MetaSet(periodDisposalMetaKey(period), string(b)); err != nil {
		return fmt.Errorf("保存周期累计处置失败: %w", err)
	}
	return nil
}

// addPeriodDisposal 把本轮处置累加进累计清单（所有计数字段相加）。
func addPeriodDisposal(dst, src *PeriodDisposal) {
	if dst == nil || src == nil {
		return
	}
	dst.Observations += src.Observations
	dst.Evidence += src.Evidence
	dst.CandidatesExpired += src.CandidatesExpired
	dst.CandidatesDeletedAccepted += src.CandidatesDeletedAccepted
	dst.CandidatesDeletedExpired += src.CandidatesDeletedExpired
	dst.CandidatesDeletedRejected += src.CandidatesDeletedRejected
	dst.CandidatesDeletedFailed += src.CandidatesDeletedFailed
	dst.TransientCandidates += src.TransientCandidates
	dst.Bundles += src.Bundles
	dst.BundleItems += src.BundleItems
	dst.Decisions += src.Decisions
	dst.AuditDistillRuns += src.AuditDistillRuns
	dst.AuditReadTraces += src.AuditReadTraces
	dst.AuditReadTraceItems += src.AuditReadTraceItems
	dst.Plans += src.Plans
	dst.Backups += src.Backups
	dst.SpawnArchives += src.SpawnArchives
	dst.SpoolTmp += src.SpoolTmp
	dst.SpoolDeadLetter += src.SpoolDeadLetter
	dst.Enhance += src.Enhance
	dst.AuditArchives += src.AuditArchives
	dst.PeriodFiles += src.PeriodFiles
	dst.CursorsDeleted += src.CursorsDeleted
}

// joinDisposalError 保留历次清理中断原因：同一原因不重复追加。
func joinDisposalError(old, next string) string {
	next = strings.TrimSpace(next)
	if next == "" || old == next {
		return old
	}
	if old == "" {
		return next
	}
	return old + "; " + next
}

// periodDisposalFromClose 把内部清理账目摊平成指标文件用的处置清单。
func periodDisposalFromClose(d *closeDisposal) *PeriodDisposal {
	pd := &PeriodDisposal{}
	if d == nil {
		return pd
	}
	pd.Observations = d.Observations
	pd.Evidence = d.Evidence
	pd.CandidatesExpired = d.CandidatesExpired
	pd.CandidatesDeletedAccepted = d.CandidatesAccepted
	pd.CandidatesDeletedExpired = d.CandidatesDeletedExpired
	pd.CandidatesDeletedRejected = d.CandidatesRejected
	pd.CandidatesDeletedFailed = d.CandidatesFailed
	pd.TransientCandidates = d.Transient
	pd.Bundles = d.Bundles
	pd.BundleItems = d.BundleItems
	pd.Decisions = d.Decisions
	pd.AuditDistillRuns = d.AuditDistillRuns
	pd.AuditReadTraces = d.AuditReadTraces
	pd.AuditReadTraceItems = d.AuditReadTraceItems
	if f := d.Files; f != nil {
		pd.Plans = f.Plans
		pd.Backups = f.Backups
		pd.SpawnArchives = f.SpawnArchives
		pd.SpoolTmp = f.SpoolTmp
		pd.SpoolDeadLetter = f.SpoolDeadLetter
		pd.Enhance = f.Enhance
		pd.AuditArchives = f.AuditArchives
		pd.PeriodFiles = f.Periods
		pd.CursorsDeleted = f.CursorsDeleted
	}
	return pd
}

// unclosedPeriodsBefore 返回当前周期之前「未关闭且有中间数据」的周期，按最老优先。
//
// 「有数据」按中间数据表的 created_at/started_at 落在周期区间内判断：无数据的空周期
// 不必为了补一份空文件而写盘。从上一周期往前倒推、最多 closeBackfillScanLimit 个周期，
// 再反转成最老优先——先保护离现在最近的未关闭周，坏时间戳最多让更老的残留延后处理。
func unclosedPeriodsBefore(st *store.Store, current string) ([]string, error) {
	oldest, ok, err := oldestTransientAt(st.DB())
	if err != nil || !ok {
		return nil, err
	}
	curStart, _, err := periodRange(current)
	if err != nil {
		return nil, err
	}
	oldestPeriod := periodID(time.Unix(oldest, 0))
	p := periodID(curStart.Add(-time.Second)) // 上一周期
	var rev []string
	for i := 0; i < closeBackfillScanLimit; i++ {
		start, end, err := periodRange(p)
		if err != nil {
			return nil, fmt.Errorf("解析周期 %s 失败: %w", p, err)
		}
		if !start.Before(curStart) || p < oldestPeriod {
			break
		}
		closed, err := periodIsClosed(st, p)
		if err != nil {
			return nil, err
		}
		if !closed {
			has, err := periodHasData(st.DB(), start.Unix(), end.Unix())
			if err != nil {
				return nil, err
			}
			if has {
				rev = append(rev, p)
			}
		}
		next := periodID(start.Add(-time.Second))
		if next == p {
			break
		}
		p = next
	}
	out := make([]string, 0, len(rev))
	for i := len(rev) - 1; i >= 0; i-- {
		out = append(out, rev[i])
	}
	return out, nil
}

// oldestTransientAt 返回所有中间数据表里最早的时间戳；没有任何数据时 ok=false。
// 不把 evidence_archives 算进来：归档段本身不产生周期指标/样本，只有仍被记忆引用
// 的段例外——那种段本来也不该驱动一次补关。
func oldestTransientAt(db *sql.DB) (int64, bool, error) {
	var oldest sql.NullInt64
	err := db.QueryRow(`SELECT MIN(t) FROM (
		SELECT MIN(created_at) AS t FROM observations
		UNION ALL SELECT MIN(created_at) FROM candidates
		UNION ALL SELECT MIN(created_at) FROM commit_decisions
		UNION ALL SELECT MIN(created_at) FROM read_traces
		UNION ALL SELECT MIN(started_at) FROM distill_runs
		UNION ALL SELECT MIN(created_at) FROM evidence_bundles
	)`).Scan(&oldest)
	if err != nil {
		return 0, false, fmt.Errorf("查最老中间数据失败: %w", err)
	}
	if !oldest.Valid {
		return 0, false, nil
	}
	return oldest.Int64, true, nil
}

// periodIsClosed 读 period_closed 标记；标记存在且非空即视为已关闭。
func periodIsClosed(st *store.Store, period string) (bool, error) {
	v, ok, err := st.MetaGet(periodClosedMetaKey(period))
	if err != nil {
		return false, fmt.Errorf("读周期关闭标记 %s 失败: %w", period, err)
	}
	return ok && strings.TrimSpace(v) != "", nil
}

// periodIsDisposed 读 period_disposed 标记：表示该周期已写过至少一轮处置清单。
func periodIsDisposed(st *store.Store, period string) (bool, error) {
	v, ok, err := st.MetaGet(periodDisposedMetaKey(period))
	if err != nil {
		return false, fmt.Errorf("读周期处置标记 %s 失败: %w", period, err)
	}
	return ok && strings.TrimSpace(v) != "", nil
}

// periodArtifactsExist 判断指标与样本文件是否都在：两者齐全才允许跳过重写。
func periodArtifactsExist(st *store.Store, period string) bool {
	for _, p := range []string{
		periodMetricsPath(st.Path(), period),
		periodSamplesPath(st.Path(), period),
	} {
		if _, err := os.Stat(p); err != nil {
			return false
		}
	}
	return true
}

// periodHasData 判断周期区间内是否有任一中间数据行（只读、单次查询）。
// distill_runs 用 started_at，其余用 created_at，与周期指标的口径一致。
// 归档段不算「有数据」：它不进入周期指标/样本，单独存在不构成补关理由。
func periodHasData(db *sql.DB, startSec, endSec int64) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM observations WHERE created_at >= ? AND created_at < ?)
		OR EXISTS (SELECT 1 FROM candidates WHERE created_at >= ? AND created_at < ?)
		OR EXISTS (SELECT 1 FROM commit_decisions WHERE created_at >= ? AND created_at < ?)
		OR EXISTS (SELECT 1 FROM read_traces WHERE created_at >= ? AND created_at < ?)
		OR EXISTS (SELECT 1 FROM distill_runs WHERE started_at >= ? AND started_at < ?)
		OR EXISTS (SELECT 1 FROM evidence_bundles WHERE created_at >= ? AND created_at < ?)`,
		startSec, endSec, startSec, endSec, startSec, endSec, startSec, endSec,
		startSec, endSec, startSec, endSec).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("查周期数据失败: %w", err)
	}
	return n != 0, nil
}

// closeDisposal 是一次周期关闭后清理的计数（实际删除条数/文件数）。
type closeDisposal struct {
	Observations int
	Evidence     int

	CandidatesExpired        int
	CandidatesAccepted       int
	CandidatesDeletedExpired int
	CandidatesRejected       int
	CandidatesFailed         int
	Transient                int

	Bundles        int
	BundleItems    int
	BundlesSkipped int

	Decisions int

	AuditDistillRuns    int
	AuditReadTraces     int
	AuditReadTraceItems int

	Files *fileSweepReport
}

// total 汇总实际删除的条数与文件数：过期标记是 UPDATE，不计入「删除」。
func (d *closeDisposal) total() int {
	if d == nil {
		return 0
	}
	n := d.Observations + d.Evidence + d.CandidatesAccepted + d.CandidatesDeletedExpired +
		d.CandidatesRejected + d.CandidatesFailed + d.Transient +
		d.Bundles + d.BundleItems + d.Decisions +
		d.AuditDistillRuns + d.AuditReadTraces + d.AuditReadTraceItems
	if d.Files != nil {
		n += d.Files.deleted()
	}
	return n
}

// disposeTransient 按固定顺序删除超过 7 天的中间数据：
// observations → evidence → candidates → transient candidates → terminal bundles
// → decisions → audit → 文件侧。
//
// 只由 maintainCloseStage 在周期文件与标记都写成功后调用。backupRoot 是
// backupBeforeMutating 已确认有效的凭证；文件侧 sweep 也要求 backupReady=true。
func disposeTransient(st *store.Store, dbPath string, now time.Time, backupRoot string) (*closeDisposal, error) {
	d := &closeDisposal{}
	cutoff := now.Add(-TransientRetention).Unix()

	obs, err := st.GCObservations(TransientRetention, 50000)
	if err != nil {
		return d, fmt.Errorf("回收观测失败: %w", err)
	}
	d.Observations = obs.Deleted

	ev := evidence.New(st)
	evRes, err := ev.GCEvidenceBackup(now.Add(-TransientRetention).Unix(), backupRoot)
	if err != nil {
		return d, fmt.Errorf("回收证据归档失败: %w", err)
	}
	d.Evidence = evRes.Segments

	cand, err := st.GCCandidates(TransientRetention, TransientRetention)
	if err != nil {
		return d, fmt.Errorf("回收候选失败: %w", err)
	}
	d.CandidatesExpired = cand.Expired
	d.CandidatesAccepted = cand.Deleted
	d.CandidatesDeletedExpired = cand.DeletedExpired
	d.CandidatesRejected = cand.DeletedRejected
	d.CandidatesFailed = cand.DeletedFailed

	if d.Transient, err = st.GCTransientCandidates(cutoff); err != nil {
		return d, fmt.Errorf("回收隔离/撤回候选失败: %w", err)
	}

	bundles, err := st.GCTerminalBundles(TransientRetention)
	if err != nil {
		return d, fmt.Errorf("回收完成 Bundle 失败: %w", err)
	}
	d.Bundles = bundles.Bundles
	d.BundleItems = bundles.Items
	d.BundlesSkipped = bundles.SkippedReferenced

	decisions, err := st.GCCommitDecisions(TransientRetention)
	if err != nil {
		return d, fmt.Errorf("回收裁决账失败: %w", err)
	}
	d.Decisions = decisions.Deleted

	auditRes, err := st.GCAudit(cutoff)
	if err != nil {
		return d, fmt.Errorf("回收审计账本失败: %w", err)
	}
	d.AuditDistillRuns = auditRes.DistillRuns
	d.AuditReadTraces = auditRes.ReadTraces
	d.AuditReadTraceItems = auditRes.ReadTraceItems

	files, err := sweepRetentionFiles(filepath.Dir(dbPath), now, defaultFileRetentionConfig(), false, true)
	if err != nil {
		return d, fmt.Errorf("回收文件侧失败: %w", err)
	}
	d.Files = files
	return d, nil
}

// previewCloseDisposal 是 --dry-run 的只读计数：条件与各 GC 方法保持一致，
// 但不执行任何 DELETE/UPDATE/文件操作。审计账的计数不含「会话仍活跃/保留游标」
// 这类跨表保护，属于上界；真正的删除仍由 disposeTransient 判定。
func previewCloseDisposal(st *store.Store, dbPath string, now time.Time) (*closeDisposal, error) {
	d := &closeDisposal{}
	db := st.DB()
	cutoff := now.Add(-TransientRetention).Unix()
	count := func(query string, args ...any) (int, error) {
		var n int
		err := db.QueryRow(query, args...).Scan(&n)
		return n, err
	}
	var err error
	if d.Observations, err = count(`SELECT COUNT(*) FROM observations WHERE created_at < ?`, cutoff); err != nil {
		return nil, fmt.Errorf("预览观测回收失败: %w", err)
	}
	if d.CandidatesExpired, err = count(
		`SELECT COUNT(*) FROM candidates WHERE status='pending' AND created_at < ?`, cutoff); err != nil {
		return nil, fmt.Errorf("预览候选过期失败: %w", err)
	}
	for status, dst := range map[string]*int{
		"accepted": &d.CandidatesAccepted, "expired": &d.CandidatesDeletedExpired,
		"rejected": &d.CandidatesRejected, "failed": &d.CandidatesFailed,
	} {
		n, qerr := count(`SELECT COUNT(*) FROM candidates
			WHERE status=? AND decided_at IS NOT NULL AND decided_at < ?`, status, cutoff)
		if qerr != nil {
			return nil, fmt.Errorf("预览候选回收失败: %w", qerr)
		}
		*dst = n
	}
	if d.Transient, err = count(`SELECT COUNT(*) FROM candidates
		WHERE status IN ('quarantined','withdrawn') AND COALESCE(decided_at, created_at) < ?`, cutoff); err != nil {
		return nil, fmt.Errorf("预览隔离候选回收失败: %w", err)
	}
	if d.Bundles, err = st.CountTerminalBundles(TransientRetention); err != nil {
		return nil, fmt.Errorf("预览 Bundle 回收失败: %w", err)
	}
	if d.Decisions, err = count(`SELECT COUNT(*) FROM commit_decisions
		WHERE created_at < ?
		  AND NOT EXISTS (SELECT 1 FROM candidates c WHERE c.id = commit_decisions.candidate_id)`, cutoff); err != nil {
		return nil, fmt.Errorf("预览裁决账回收失败: %w", err)
	}
	// 审计账的精确预览要复制「每会话留游标 / 活跃会话不删」两条保护；
	// 这里只报超龄行数，作为上界，不承诺等于实际删除数。
	if d.AuditDistillRuns, err = count(`SELECT COUNT(*) FROM distill_runs WHERE started_at < ?`, cutoff); err != nil {
		return nil, fmt.Errorf("预览蒸馏账回收失败: %w", err)
	}
	if d.AuditReadTraces, err = count(`SELECT COUNT(*) FROM read_traces WHERE created_at < ?`, cutoff); err != nil {
		return nil, fmt.Errorf("预览读轨迹回收失败: %w", err)
	}
	segs, err := st.UnreferencedArchives(now.Add(-TransientRetention).Unix())
	if err != nil {
		return nil, fmt.Errorf("预览证据归档回收失败: %w", err)
	}
	d.Evidence = len(segs)
	files, err := sweepRetentionFiles(filepath.Dir(dbPath), now, defaultFileRetentionConfig(), true, false)
	if err != nil {
		return nil, fmt.Errorf("预览文件侧回收失败: %w", err)
	}
	d.Files = files
	return d, nil
}

// mergeDisposalCounts 把一次清理/预览的计数摊平进阶段账目。
func mergeDisposalCounts(counts map[string]int, d *closeDisposal) {
	if d == nil {
		return
	}
	counts["observations"] = d.Observations
	counts["evidence_segments"] = d.Evidence
	counts["candidates_expired"] = d.CandidatesExpired
	counts["candidates_deleted"] = d.CandidatesAccepted
	counts["candidates_deleted_expired"] = d.CandidatesDeletedExpired
	counts["candidates_deleted_rejected"] = d.CandidatesRejected
	counts["candidates_deleted_failed"] = d.CandidatesFailed
	counts["transient_candidates"] = d.Transient
	counts["bundles"] = d.Bundles
	counts["bundle_items"] = d.BundleItems
	counts["bundles_skipped_referenced"] = d.BundlesSkipped
	counts["decisions_deleted"] = d.Decisions
	counts["audit_distill_runs"] = d.AuditDistillRuns
	counts["audit_read_traces"] = d.AuditReadTraces
	counts["audit_read_trace_items"] = d.AuditReadTraceItems
	if f := d.Files; f != nil {
		counts["plans"] = f.Plans
		counts["backups"] = f.Backups
		counts["spawn_rotated"] = f.SpawnRotated
		counts["spawn_archives"] = f.SpawnArchives
		counts["spool_tmp"] = f.SpoolTmp
		counts["spool_dead_letter"] = f.SpoolDeadLetter
		counts["enhance"] = f.Enhance
		counts["audit_archives"] = f.AuditArchives
		counts["periods"] = f.Periods
		counts["cursors_deleted"] = f.CursorsDeleted
		counts["cursors_listed"] = f.CursorsListed
	}
}

// maintainRetentionStage 执行 gc 阶段：先备份（§8.1），再走终态保留回收。
//
// dry-run 不备份、不删；非 dry-run 备份失败即整阶段失败，后续阶段不再执行。
func maintainRetentionStage(st *store.Store, dbPath string, dryRun bool, counts map[string]int) error {
	backupRoot := ""
	if !dryRun {
		if dbPath == "" {
			dbPath = store.DefaultPath()
		}
		bak, err := backupBeforeMutating(dbPath, false, "")
		if err != nil {
			return err
		}
		if bak != "" {
			backupRoot = backupDirFor(dbPath, "")
		}
	}
	res, err := runRetention(st, dbPath, dryRun, backupRoot)
	if err != nil {
		return err
	}
	if res.Files != nil {
		counts["plans"] = res.Files.Plans
		counts["backups"] = res.Files.Backups
		counts["spawn_rotated"] = res.Files.SpawnRotated
		counts["spawn_archives"] = res.Files.SpawnArchives
		counts["spool_tmp"] = res.Files.SpoolTmp
		counts["spool_dead_letter"] = res.Files.SpoolDeadLetter
		counts["enhance"] = res.Files.Enhance
		counts["audit_archives"] = res.Files.AuditArchives
		counts["periods"] = res.Files.Periods
		counts["cursors_deleted"] = res.Files.CursorsDeleted
		counts["cursors_listed"] = res.Files.CursorsListed
	}
	if res.DB != nil {
		counts["candidates_expired"] = res.DB.Candidates.Expired
		counts["candidates_deleted"] = res.DB.Candidates.Deleted
		counts["candidates_deleted_expired"] = res.DB.Candidates.DeletedExpired
		counts["candidates_deleted_rejected"] = res.DB.Candidates.DeletedRejected
		counts["candidates_deleted_failed"] = res.DB.Candidates.DeletedFailed
		counts["bundles"] = res.DB.Bundles.Bundles
		counts["bundle_items"] = res.DB.Bundles.Items
		counts["bundles_skipped_referenced"] = res.DB.Bundles.SkippedReferenced
		counts["decisions_deleted"] = res.DB.Decisions.Deleted
	}
	return nil
}

// adjudicateOptions 是一次自动裁决的输入。
type adjudicateOptions struct {
	Scope   string
	Tag     string
	Limit   int
	DryRun  bool
	Bundles []string
}

// adjudicateRun 逐条调用 ModelAutoCommit 并汇总账目。
//
// dry-run 只数 would_adjudicate：不调用 ModelAutoCommit、不写 commit_decisions、
// 不改候选（统计口径与真跑完全相同，避免「预演说 0、真跑写 20」）。
func adjudicateRun(st *store.Store, rep *maintainReport, opts adjudicateOptions) error {
	rep.AdjudicateScope = opts.Scope
	refs, err := pendingRefsForAdjudication(st, opts)
	if err != nil {
		return err
	}
	rep.WouldAdjudicate = len(refs)
	if opts.DryRun {
		return nil
	}
	var errs []error
	for _, ref := range refs {
		rev := ref.Revision
		if rev < 0 {
			// all 走 ListCandidates：它不返回 revision，这里按当前值再读一次，
			// 与 accept 单条路径一致（CAS 仍由事务内的 revision 判定）。
			view, verr := st.CommitCandidate(ref.ID)
			if verr != nil {
				rep.AdjudicationErrors++
				errs = append(errs, fmt.Errorf("%s: %w", shortID(ref.ID), verr))
				fmt.Fprintf(os.Stderr, "v2mem maintain: 裁决 %s 失败: %v\n", shortID(ref.ID), verr)
				continue
			}
			rev = view.Revision
		}
		res, cerr := st.ModelAutoCommit(ref.ID, rev, opts.Tag)
		if cerr != nil {
			rep.AdjudicationErrors++
			errs = append(errs, fmt.Errorf("%s: %w", shortID(ref.ID), cerr))
			fmt.Fprintf(os.Stderr, "v2mem maintain: 裁决 %s 失败: %v\n", shortID(ref.ID), cerr)
			continue
		}
		rep.Adjudicated++
		switch {
		case res.Committed:
			rep.Committed++
		case res.Action == commit.ActionConflict:
			rep.Conflict++
		default:
			// Defer（以及任何非提交动作）原样保留，等价于「需人工」。
			rep.Deferred++
		}
	}
	return errors.Join(errs...)
}

// pendingRefsForAdjudication 按 scope 取候选：this-run 只认本轮 Bundle；
// all 复用 ListCandidates("pending")，revision 用 -1 表示「执行时读当前值」。
func pendingRefsForAdjudication(st *store.Store, opts adjudicateOptions) ([]store.PendingCandidateRef, error) {
	if opts.Scope == maintainAdjudicateAll {
		list, err := st.ListCandidates("pending", "", opts.Limit)
		if err != nil {
			return nil, err
		}
		refs := make([]store.PendingCandidateRef, 0, len(list))
		for _, c := range list {
			refs = append(refs, store.PendingCandidateRef{ID: c.ID, Revision: -1})
		}
		return refs, nil
	}
	return st.ListPendingCandidatesByBundles(opts.Bundles, opts.Limit)
}

// maintainProcessedBundles 去重收集本轮 rep.Results 的 BundleID。
// 只取本轮真正处理过的窗口（含 noop/fail/quarantined），不读历史。
func maintainProcessedBundles(rep *maintainReport) []string {
	seen := make(map[string]bool, len(rep.Results))
	out := make([]string, 0, len(rep.Results))
	for _, r := range rep.Results {
		if r.Bundle == "" || seen[r.Bundle] {
			continue
		}
		seen[r.Bundle] = true
		out = append(out, r.Bundle)
	}
	return out
}

// maintainRun 连续 Step 到预算耗尽 / 队列清空（skipped）/ 全源让位（backlog）/
// 出现新隔离（quarantined）为止。
func maintainRun(st *store.Store, runner *proposal.Runner, rep *maintainReport, limit int) error {
	ctx := context.Background()
	var stepErrs []error
	for i := 0; i < limit; i++ {
		out, err := stepWithBusyRetry(ctx, runner)
		if err != nil {
			stepErrs = append(stepErrs, err)
			rep.Blocked = "处理中断: " + err.Error()
			break
		}
		if out == nil || out.Status == "skipped" {
			// 队列已清空是正常收尾，不算「本轮停止」：只在真的被让位
			// （退避/租约/竞态）时把原因留给输出。
			if out != nil && out.Blocked != "没有待处理的连续证据窗口" {
				rep.Blocked = out.Blocked
			}
			break
		}
		if out.Status == proposal.StatusBacklog {
			// 全源让位（头在退避/租约中）或认领竞态：本轮到此为止。
			// 这一窗没有被消费，remaining 会如实把它算回去。
			rep.Backlog++
			rep.Blocked = out.Blocked
			break
		}

		rep.Processed++
		rep.Results = append(rep.Results, maintainStep{
			Bundle: out.BundleID, Session: out.SessionID, Executor: out.Executor,
			Status: out.Status, BundleStatus: out.BundleStatus,
			Inserted: out.Inserted, Attempt: out.Attempt, Error: out.Error,
		})
		switch out.BundleStatus {
		case "ok":
			rep.OK++
		case "noop":
			rep.Noop++
		case "partial":
			rep.Partial++
		case "quarantined":
			rep.Quarantine++
		default:
			rep.Fail++
		}
		if out.Error != "" {
			// 逐窗写到 stderr：汇总数字不承担「哪一窗、为什么」。
			fmt.Fprintf(os.Stderr, "v2mem maintain: bundle %s status=%s: %s\n",
				shortID(out.BundleID), out.Status, out.Error)
		}
		if out.BundleStatus == proposal.StatusQuarantined {
			// 隔离是「需要人工」的终点：继续跑后面的窗口会把一次需要判断的失败
			// 埋在批量输出里，故立即停并如实汇报。
			rep.Blocked = fmt.Sprintf("bundle %s 已隔离，需人工处理（mem distill --quarantined）", shortID(out.BundleID))
			break
		}
	}
	if len(stepErrs) > 0 {
		if rep.Blocked == "" {
			rep.Blocked = "处理中断"
		}
		return errors.Join(stepErrs...)
	}
	return nil
}

// maintainPreview 是 --dry-run：只 Peek（不认领、不落库、不改 Bundle 状态）。
//
// 按最老优先遍历未终结窗口，而不是用 NextRunnable 找头：Peek 不推进队列，
// 重复查同一个头会死循环；预演要回答的是「队列里这些窗口若现在跑会怎样」。
func maintainPreview(st *store.Store, runner *proposal.Runner, rep *maintainReport, limit int) error {
	list, err := st.ListOpenProposalBundles(limit)
	if err != nil {
		return err
	}
	ctx := context.Background()
	for _, b := range list {
		out, err := runner.Peek(ctx, b.ID)
		step := maintainStep{Bundle: b.ID, Attempt: b.Attempt}
		if err != nil {
			step.Status = proposal.StatusFail
			step.Error = err.Error()
			rep.Fail++
		} else {
			step.Status = out.Status
			step.BundleStatus = out.BundleStatus
			step.Session = out.SessionID
			step.Executor = out.Executor
			step.Inserted = out.Inserted
			step.Error = out.Error
			switch out.Status {
			case proposal.StatusWouldGenerate:
				rep.WouldGenerate++
			case proposal.StatusNoop:
				rep.Noop++
			case proposal.StatusBacklog:
				rep.Backlog++
			default:
				rep.Fail++
			}
		}
		rep.Processed++
		rep.Results = append(rep.Results, step)
	}
	return nil
}

// printMaintainReport 输出文本或 JSON。默认（无 --stage）文本固定一行主账 +
// 可选让位/强制说明，保持历史格式不变；显式 --stage 时改为逐阶段输出。
func printMaintainReport(rep *maintainReport, asJSON, stageExplicit bool) error {
	if asJSON {
		return printJSON(rep)
	}
	if stageExplicit {
		for _, s := range rep.Stages {
			printMaintainStage(s)
		}
		if rep.Forced > 0 {
			fmt.Printf("已清除 %d 个退避窗口的 not_before（attempt 不变），本轮立即重试\n", rep.Forced)
		}
		if rep.Blocked != "" {
			fmt.Printf("本轮停止: %s\n", strings.TrimSpace(rep.Blocked))
		}
		return nil
	}
	if rep.DryRun {
		fmt.Printf("已维护（dry-run，未认领） 预演 %d（would_generate %d noop %d fail %d backlog %d）｜剩余 %d\n",
			rep.Processed, rep.WouldGenerate, rep.Noop, rep.Fail, rep.Backlog, rep.Remaining)
	} else if rep.AdjudicateScope == "" {
		fmt.Printf("已维护 处理 %d（ok %d noop %d fail %d partial %d quarantine %d）｜提交 %d 拒绝 %d（自动提交待 S10 接入）｜剩余 %d\n",
			rep.Processed, rep.OK, rep.Noop, rep.Fail, rep.Partial, rep.Quarantine,
			rep.Committed, rep.Rejected, rep.Remaining)
	} else {
		fmt.Printf("已维护 处理 %d（ok %d noop %d fail %d partial %d quarantine %d）｜提交 %d 拒绝 %d（model-auto）｜剩余 %d\n",
			rep.Processed, rep.OK, rep.Noop, rep.Fail, rep.Partial, rep.Quarantine,
			rep.Committed, rep.Rejected, rep.Remaining)
	}
	if rep.AdjudicateScope != "" {
		fmt.Printf("自动裁决（%s）检查 %d 裁决 %d（committed %d deferred %d conflict %d）错误 %d\n",
			rep.AdjudicateScope, rep.WouldAdjudicate, rep.Adjudicated,
			rep.Committed, rep.Deferred, rep.Conflict, rep.AdjudicationErrors)
	}
	if rep.Forced > 0 {
		fmt.Printf("已清除 %d 个退避窗口的 not_before（attempt 不变），本轮立即重试\n", rep.Forced)
	}
	if rep.Blocked != "" {
		fmt.Printf("本轮停止: %s\n", strings.TrimSpace(rep.Blocked))
	}
	if rep.Remaining > 0 && !rep.DryRun {
		// 预算耗尽与「全源让位」在账面上都表现为剩余 > 0：下一轮凭年龄重新排队，
		// 所以只提示「还有未终结窗口」，不承诺它们此刻可运行。
		fmt.Printf("提示: 仍有 %d 个未终结窗口（预算耗尽或让位），再跑一次 mem maintain 继续追账\n", rep.Remaining)
	}
	return nil
}

// printMaintainStage 输出单个阶段的摘要行（仅在显式 --stage 时使用）。
func printMaintainStage(s maintainStageReport) {
	c := s.Counts
	switch s.Name {
	case maintainStageProposal:
		fmt.Printf("阶段 proposal %s：处理 %d（ok %d noop %d fail %d partial %d quarantine %d backlog %d）｜剩余 %d\n",
			s.Status, c["processed"], c["ok"], c["noop"], c["fail"], c["partial"],
			c["quarantine"], c["backlog"], c["remaining"])
	case maintainStageAdjudicate:
		fmt.Printf("阶段 adjudicate %s：检查 %d 裁决 %d（committed %d deferred %d conflict %d）错误 %d\n",
			s.Status, c["would_adjudicate"], c["adjudicated"], c["committed"],
			c["deferred"], c["conflict"], c["errors"])
	case maintainStageConsolidate:
		if s.Status == "skipped" {
			fmt.Println("阶段 consolidate skipped：dry-run 无预览模式（零写）")
		} else {
			fmt.Printf("阶段 consolidate %s：扫描 %d 簇 %d 取代 %d\n",
				s.Status, c["scanned"], c["groups"], c["superseded"])
		}
	case maintainStageSnapshot:
		fmt.Printf("阶段 snapshot %s：扫描 %d 条，快照 %d 条（%d 条证据），跳过 %d，失败 %d\n",
			s.Status, c["scanned"], c["snapshotted"], c["records"], c["skipped"], c["failed"])
	case maintainStageClose:
		if c["would_write_metrics"] > 0 {
			fmt.Printf("阶段 close %s：周期 %s，dry-run 将写指标 1 个文件、样本 %d 条（溢出 %d），将处置 %d，待补关 %d，未关闭 %d\n",
				s.Status, s.Period, c["samples"], c["samples_overflow"], c["would_dispose"],
				c["would_backfill"], c["unclosed"])
		} else {
			fmt.Printf("阶段 close %s：周期 %s，指标文件 %d 个、样本 %d 条（溢出 %d），处置 %d，补关 %d，未关闭 %d\n",
				s.Status, s.Period, c["metrics_written"], c["samples_written"],
				c["samples_overflow"], c["disposed"], c["backfilled"], c["unclosed"])
		}
	case maintainStageGC:
		fmt.Printf("阶段 gc %s：文件 plans %d / backup %d / spawn 轮转 %d / spool %d / cursor 报数 %d；库侧候选 过期 %d 删 %d，Bundle %d，决策 %d\n",
			s.Status, c["plans"], c["backups"], c["spawn_rotated"], c["spool_tmp"],
			c["cursors_listed"], c["candidates_expired"], c["candidates_deleted"],
			c["bundles"], c["decisions_deleted"])
	}
	if s.Error != "" {
		fmt.Printf("  原因: %s\n", s.Error)
	}
}

// markMaintainFail 记录最近一次维护失败（S11 触达面读它决定是否点亮「维护失败」）。
//
// 与 markMaintainOK 一样：写失败只告警，不改退出码。失败本身已经返回给调用方，
// 一行元数据不该把错误类型再改一次。
// 原因只留一行、截到 120 rune：注入行只显示「维护失败」，原因供 `mem stats`/排障读取，
// 不塞进会话上下文。
func markMaintainFail(st *store.Store, cause error) {
	if err := st.MetaSet(store.MetaMaintainLastFailAt, strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
		fmt.Fprintf(os.Stderr, "警告：记录维护失败时间失败: %v\n", err)
		return
	}
	reason := strings.TrimSpace(oneLine(truncateRunes(cause.Error(), 120)))
	if err := st.MetaSet(store.MetaMaintainLastFailReason, reason); err != nil {
		fmt.Fprintf(os.Stderr, "警告：记录维护失败原因失败: %v\n", err)
	}
}
