package health

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/distill"
)

func hasCode(findings []Finding, code string) bool {
	for _, f := range findings {
		if f.Code == code {
			return true
		}
	}
	return false
}

func TestDeepPrimaryOKFallbackOK(t *testing.T) {
	ok := func(context.Context, string) (string, error) {
		return `[{"id":"setup","facts":["短句偏好"]}]`, nil
	}
	st, err := Deep(context.Background(), DeepOptions{
		Model:       distill.ModelConfig{Mode: "cli", CLI: "codebuddy"},
		PrimaryName: "codebuddy", Primary: ok, Fallback: ok,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Report.Blocking) != 0 || !st.Primary.OK || !st.Fallback.OK {
		t.Fatalf("state = %+v", st)
	}
}

func TestDeepBothFailIsBlocking(t *testing.T) {
	bad := func(context.Context, string) (string, error) { return "", errors.New("Authentication required") }
	st, _ := Deep(context.Background(), DeepOptions{
		Model:       distill.ModelConfig{Mode: "cli", CLI: "codebuddy"},
		PrimaryName: "codebuddy", Primary: bad, Fallback: bad,
	}, time.Now())
	if !hasCode(st.Report.Blocking, "model_unusable") {
		t.Fatalf("blocking = %+v", st.Report.Blocking)
	}
}

func TestDeepModeOffDoesNotProbe(t *testing.T) {
	called := false
	probe := func(context.Context, string) (string, error) { called = true; return "", nil }
	st, _ := Deep(context.Background(), DeepOptions{Model: distill.ModelConfig{Mode: "off"}, Primary: probe}, time.Now())
	if called || !hasCode(st.Report.Blocking, "model_off") {
		t.Fatalf("called=%v blocking=%+v", called, st.Report.Blocking)
	}
}

func TestDeepInvalidOutputIsFailure(t *testing.T) {
	bad := func(context.Context, string) (string, error) { return "not json", nil }
	st, _ := Deep(context.Background(), DeepOptions{
		Model:       distill.ModelConfig{Mode: "cli", CLI: "codebuddy"},
		PrimaryName: "codebuddy", Primary: bad,
	}, time.Now())
	if st.Primary.OK || !hasCode(st.Report.Blocking, "model_unusable") {
		t.Fatalf("state = %+v", st)
	}
}

// 补充：ruling 明确要求「primary 失败、fallback 成功」只降级为警告。
func TestDeepPrimaryFailFallbackOKIsWarning(t *testing.T) {
	bad := func(context.Context, string) (string, error) { return "", errors.New("Authentication required") }
	ok := func(context.Context, string) (string, error) {
		return `[{"id":"setup","facts":[]}]`, nil
	}
	st, _ := Deep(context.Background(), DeepOptions{
		Model:       distill.ModelConfig{Mode: "cli", CLI: "codebuddy"},
		PrimaryName: "codebuddy", Primary: bad, Fallback: ok,
	}, time.Now())
	if len(st.Report.Blocking) != 0 || !hasCode(st.Report.Warnings, "primary_failed_fallback_ok") {
		t.Fatalf("state = %+v", st)
	}
}

// 补充：primary 成功但没有 fallback 只是警告，不能阻断。
func TestDeepNoFallbackIsWarning(t *testing.T) {
	ok := func(context.Context, string) (string, error) {
		return `[{"id":"setup","facts":[]}]`, nil
	}
	st, _ := Deep(context.Background(), DeepOptions{
		Model:       distill.ModelConfig{Mode: "cli", CLI: "codebuddy"},
		PrimaryName: "codebuddy", Primary: ok,
	}, time.Now())
	if len(st.Report.Blocking) != 0 || !hasCode(st.Report.Warnings, "no_fallback") {
		t.Fatalf("state = %+v", st)
	}
	if st.Fallback.Configured {
		t.Fatalf("fallback should be unconfigured: %+v", st.Fallback)
	}
}

// primary 根本没探测过时不能下模型结论：配置缺失归快检，深检保持沉默。
func TestDeepPrimaryUnconfiguredHasNoBlocking(t *testing.T) {
	ok := func(context.Context, string) (string, error) {
		return `[{"id":"setup","facts":[]}]`, nil
	}
	st, _ := Deep(context.Background(), DeepOptions{
		Model:    distill.ModelConfig{Mode: "cli", CLI: "codebuddy"},
		Fallback: ok,
	}, time.Now())
	if len(st.Report.Blocking) != 0 {
		t.Fatalf("blocking = %+v", st.Report.Blocking)
	}
	if st.Primary.Configured {
		t.Fatalf("primary should be unconfigured: %+v", st.Primary)
	}
}

// 只有 fallback 的机器（mode=api，没有 CLI）：fallback 是唯一来源，失败即不可用，
// 不能因为 primary 没配就报「健康」。
func TestDeepFallbackOnlyFailureIsBlocking(t *testing.T) {
	bad := func(context.Context, string) (string, error) { return "", errors.New("unauthorized") }
	st, err := Deep(context.Background(), DeepOptions{
		Model:    distill.ModelConfig{Mode: "api", Provider: "deepseek", Model: "deepseek-chat", APIKey: "sk-test"},
		Fallback: bad,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !hasCode(st.Report.Blocking, "model_unusable") {
		t.Fatalf("blocking = %+v", st.Report.Blocking)
	}
	if st.Primary.Configured || !st.Fallback.Configured || st.Fallback.OK {
		t.Fatalf("probe results = primary=%+v fallback=%+v", st.Primary, st.Fallback)
	}
	var detail string
	for _, f := range st.Report.Blocking {
		if f.Code == "model_unusable" {
			detail = f.Detail
		}
	}
	if !strings.Contains(detail, "仅配置了 fallback") || !strings.Contains(detail, "unauthorized") {
		t.Fatalf("detail = %q", detail)
	}
}

// 反过来：只有 fallback 且它可用时，深检不能发明任何模型结论。
func TestDeepFallbackOnlySuccessIsQuiet(t *testing.T) {
	ok := func(context.Context, string) (string, error) {
		return `[{"id":"setup","facts":[]}]`, nil
	}
	st, _ := Deep(context.Background(), DeepOptions{
		Model:    distill.ModelConfig{Mode: "api", Provider: "deepseek", Model: "deepseek-chat", APIKey: "sk-test"},
		Fallback: ok,
	}, time.Now())
	if len(st.Report.Blocking) != 0 || len(st.Report.Warnings) != 0 {
		t.Fatalf("blocking=%+v warnings=%+v", st.Report.Blocking, st.Report.Warnings)
	}
	if !st.Fallback.OK {
		t.Fatalf("fallback should be OK: %+v", st.Fallback)
	}
}

// `null` 能被 json 解码成 nil 切片且不报错，但它不是可用的提炼结论：
// 探测进程退出 0 也必须判失败。
func TestDeepNullOutputIsUnusable(t *testing.T) {
	nullProbe := func(context.Context, string) (string, error) { return " null \n", nil }
	st, _ := Deep(context.Background(), DeepOptions{
		Model:       distill.ModelConfig{Mode: "cli", CLI: "codebuddy"},
		PrimaryName: "codebuddy", Primary: nullProbe,
	}, time.Now())
	if st.Primary.OK {
		t.Fatalf("null output marked OK: %+v", st.Primary)
	}
	if !hasCode(st.Report.Blocking, "model_unusable") {
		t.Fatalf("blocking = %+v", st.Report.Blocking)
	}
}

// 错误文本落盘前必须脱敏并截断：状态文件会被 --json 与复核脚本转发出去。
//
// key 刻意放在最前面：截断只会砍掉尾部，只有这样 [redacted] 必须由脱敏
// 产生，删掉 safeError 里的替换这一步用例才会失败。
func TestDeepRedactsAndTruncatesError(t *testing.T) {
	const apiKey = "sk-test-secret-key"
	leaky := func(context.Context, string) (string, error) {
		return "", errors.New(apiKey + " " + strings.Repeat("x", 250))
	}
	st, _ := Deep(context.Background(), DeepOptions{
		Model:   distill.ModelConfig{Mode: "api", Provider: "deepseek", APIKey: apiKey},
		Primary: leaky,
	}, time.Now())
	if st.Primary.OK {
		t.Fatalf("primary should fail: %+v", st.Primary)
	}
	if runes := []rune(st.Primary.Error); len(runes) > 200 {
		t.Fatalf("error has %d runes: %q", len(runes), st.Primary.Error)
	}
	if strings.Contains(st.Primary.Error, apiKey) {
		t.Fatalf("error leaks api key: %q", st.Primary.Error)
	}
	if !strings.Contains(st.Primary.Error, "[redacted]") {
		t.Fatalf("error missing redaction placeholder: %q", st.Primary.Error)
	}
}
