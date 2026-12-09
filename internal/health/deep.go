package health

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/pipeline"
)

// Probe 是一次真实模型探测。返回模型原始输出，由 Deep 用 pipeline.ParseFacts
// 校验；探测实现只负责「把 prompt 发出去、把回答拿回来」。
type Probe func(context.Context, string) (string, error)

// DeepOptions 是深检的全部输入。两个 Probe 为 nil 表示该来源未配置 ——
// 未配置不是失败，调用方（mem setup / mem status --deep）决定要不要配。
type DeepOptions struct {
	Model           distill.ModelConfig
	PrimaryName     string
	Primary         Probe
	Fallback        Probe
	PrimaryTimeout  time.Duration
	FallbackTimeout time.Duration
}

const (
	// 默认超时与 setup 的探测一致：CLI 首次冷启动要拉起会话，API 则要跨网络。
	defaultPrimaryTimeout  = 30 * time.Second
	defaultFallbackTimeout = 15 * time.Second
	// errorMaxRunes 限制落盘错误长度：够定位问题，又不至于把整段模型输出写进状态。
	errorMaxRunes = 200
)

// errNullModelOutput 把「模型只回了一个 null」判成不可用：json 解码它会得到
// 一个 nil 切片且不报错，但真正的提炼拿到这种回答等于一无所获。
var errNullModelOutput = errors.New("模型输出为 null，没有可解析的结论")

// Deep 跑一次真实探测：primary 与 fallback 各用真实 prompt 验证，结论写入 State。
//
// 探测失败本身不是错误 —— 返回 (state, nil)，让失败成为可展示的 Finding；
// 只有内部不可能（这里没有）才返回 error。
func Deep(ctx context.Context, opt DeepOptions, now time.Time) (State, error) {
	st := State{Version: stateVersion, Report: Report{CheckedAt: now, Stale: false}}

	if opt.Model.Mode == "off" {
		// 关闭模型是用户的明确选择：不探测，也不假装 primary/fallback 可用。
		st.Primary.Configured = false
		st.Fallback.Configured = false
		st.Report.add(&st.Report.Blocking, codeModelOff, "model.json 的 mode=off，模型已关闭")
		st.Report.Suggestions = collectSuggestions(st.Report)
		return st, nil
	}

	prompt := pipeline.ProbePrompt()

	if opt.Primary != nil {
		st.Primary = probeModel(ctx, opt.Primary, prompt, primaryTimeout(opt),
			opt.PrimaryName, opt.Model.ModelTag, opt.Model.APIKey)
	}
	if opt.Fallback != nil {
		st.Fallback = probeModel(ctx, opt.Fallback, prompt, fallbackTimeout(opt),
			fallbackLabel(opt.Model), "", opt.Model.APIKey)
	}

	addModelFindings(&st.Report, st.Primary, st.Fallback)
	st.Report.Suggestions = collectSuggestions(st.Report)
	return st, nil
}

func primaryTimeout(opt DeepOptions) time.Duration {
	if opt.PrimaryTimeout > 0 {
		return opt.PrimaryTimeout
	}
	return defaultPrimaryTimeout
}

func fallbackTimeout(opt DeepOptions) time.Duration {
	if opt.FallbackTimeout > 0 {
		return opt.FallbackTimeout
	}
	return defaultFallbackTimeout
}

// probeModel 执行一次探测并把结果收敛成 ProbeResult。错误统一截断、脱敏，
// 因为状态文件会被 --json、日志与复核脚本转发出去。
func probeModel(ctx context.Context, probe Probe, prompt string, timeout time.Duration,
	source, modelTag, apiKey string) ProbeResult {
	res := ProbeResult{Configured: true, Source: source, ModelTag: modelTag}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	raw, err := probe(probeCtx, prompt)
	res.MS = time.Since(start).Milliseconds()
	if err == nil {
		// 输出过了契约校验才算「可用」：探测进程退出 0 但回答不是 FactSet
		// 时，真正的提炼仍然会失败，不能算通过。
		facts, parseErr := pipeline.ParseFacts(raw)
		switch {
		case parseErr != nil:
			err = parseErr
		case facts == nil:
			// `null` 能被 json 解码成 nil 切片且不报错，但这不是一次可用的
			// 提炼：判它失败，免得健康的机器在真正提炼时整批落空。
			err = errNullModelOutput
		}
	}
	if err != nil {
		res.Error = safeError(err, apiKey)
		return res
	}
	res.OK = true
	return res
}

// safeError 截断错误文本并抹掉 API key，避免密钥随状态文件外泄。
func safeError(err error, apiKey string) string {
	msg := strings.TrimSpace(err.Error())
	if key := strings.TrimSpace(apiKey); key != "" {
		msg = strings.ReplaceAll(msg, key, "[redacted]")
	}
	return truncate(msg, errorMaxRunes)
}

// fallbackLabel 给 fallback 一个可读来源，没有 provider 时退回 model 或占位。
func fallbackLabel(cfg distill.ModelConfig) string {
	provider := strings.TrimSpace(cfg.Provider)
	model := strings.TrimSpace(cfg.Model)
	switch {
	case provider != "" && model != "":
		return provider + "/" + model
	case provider != "":
		return provider
	case model != "":
		return model
	default:
		return "fallback"
	}
}

// addModelFindings 只产出模型相关结论。primary 与 fallback 都没配置时保持沉默：
// 配置缺失由快检的 no_model_config / cli_missing 负责，深检不发明新代码。
//
// 只有 fallback 的机器（mode=api）是唯一来源都在 fallback 上：它失败就是
// 模型不可用，不能因为「primary 没配」就报「健康」。
func addModelFindings(r *Report, primary, fallback ProbeResult) {
	if !primary.Configured {
		if !fallback.Configured || fallback.OK {
			return
		}
		r.add(&r.Blocking, codeModelUnusable, "仅配置了 fallback（%s），且 fallback 探测失败：%s",
			orUnknown(fallback.Source), firstNonEmpty(fallback.Error, "fallback 探测失败"))
		return
	}
	primaryErr := firstNonEmpty(primary.Error, "primary 探测失败")
	if primary.OK {
		if !fallback.Configured {
			r.add(&r.Warnings, codeNoFallback, "primary（%s）可用，但未配置 API fallback", orUnknown(primary.Source))
		}
		return
	}
	if fallback.Configured {
		if fallback.OK {
			r.add(&r.Warnings, codePrimaryFailedFallback, "primary（%s）失败：%s；fallback（%s）正常",
				orUnknown(primary.Source), primaryErr, orUnknown(fallback.Source))
			return
		}
		r.add(&r.Blocking, codeModelUnusable, "primary（%s）与 fallback（%s）均失败：%s；%s",
			orUnknown(primary.Source), orUnknown(fallback.Source), primaryErr,
			firstNonEmpty(fallback.Error, "fallback 探测失败"))
		return
	}
	r.add(&r.Blocking, codeModelUnusable, "primary（%s）失败：%s；且未配置 fallback", orUnknown(primary.Source), primaryErr)
}
