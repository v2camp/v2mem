package pipeline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/distill"
)

func TestResolvePrimaryCLIPrefersConfiguredCLI(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"codebuddy", "claude"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	got, ok := ResolvePrimaryCLI(distill.ModelConfig{Mode: "cli", CLI: "claude"})
	if !ok || got != "claude" {
		t.Fatalf("got %q ok=%v", got, ok)
	}
	// codebuddy 在 ProbeAll 白名单里排在 claude 之后：配置了它就必须优先用配置值。
	if got, ok := ResolvePrimaryCLI(distill.ModelConfig{Mode: "cli", CLI: "codebuddy"}); !ok || got != "codebuddy" {
		t.Fatalf("configured codebuddy: got %q ok=%v", got, ok)
	}
	// 配置的 CLI 不在 PATH 时退回 ProbeAll 的第一名，而不是当作没有模型。
	if got, ok := ResolvePrimaryCLI(distill.ModelConfig{Mode: "cli", CLI: "not-installed-cli"}); !ok || got != "claude" {
		t.Fatalf("fallback to probe: got %q ok=%v", got, ok)
	}
	// mode=off 一律不解析 primary，哪怕 PATH 里有可用 CLI。
	if got, ok := ResolvePrimaryCLI(distill.ModelConfig{Mode: "off", CLI: "claude"}); ok || got != "" {
		t.Fatalf("mode=off: got %q ok=%v", got, ok)
	}
}

func TestNewFallbackFromConfigOffHasNoCompleters(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\necho '[]'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	f := NewFallbackFromConfig(distill.ModelConfig{Mode: "off"})
	if f.Primary != nil || f.Secondary != nil {
		t.Fatalf("mode=off must build no completer, got primary=%v secondary=%v", f.Primary, f.Secondary)
	}
	if _, err := f.Complete(context.Background(), "x"); err == nil {
		t.Fatal("mode=off must not call any model")
	}
}

func testModelConfig() distill.ModelConfig {
	return distill.ModelConfig{Mode: "api", Provider: "deepseek", Model: "deepseek-flash", APIKey: "test-key"}
}

func TestFallbackUsesSecondaryAfterPrimaryFailure(t *testing.T) {
	primaryCalls, secondaryCalls := 0, 0
	primary := completerFunc(func(context.Context, string) (string, error) {
		primaryCalls++
		return "", errors.New("harness down")
	})
	secondary := completerFunc(func(context.Context, string) (string, error) {
		secondaryCalls++
		return `[{"id":"cand-a","facts":["备用模型输出"]}]`, nil
	})
	got, err := (Fallback{Primary: primary, Secondary: secondary}).Complete(context.Background(), "p")
	if err != nil || !strings.Contains(got, "备用模型输出") {
		t.Fatalf("got %q err=%v", got, err)
	}
	if primaryCalls != 1 || secondaryCalls != 1 {
		t.Fatalf("calls primary=%d secondary=%d", primaryCalls, secondaryCalls)
	}
}

func TestFallbackReturnsSecondaryErrorWhenBothFail(t *testing.T) {
	primary := completerFunc(func(context.Context, string) (string, error) { return "", errors.New("cli") })
	secondary := completerFunc(func(context.Context, string) (string, error) { return "", errors.New("api") })
	_, err := (Fallback{Primary: primary, Secondary: secondary}).Complete(context.Background(), "p")
	if err == nil || !strings.Contains(err.Error(), "api") {
		t.Fatalf("got %v", err)
	}
}

func TestFallbackSkipsMissingPrimary(t *testing.T) {
	secondary := completerFunc(func(context.Context, string) (string, error) { return "ok", nil })
	got, err := (Fallback{Secondary: secondary}).Complete(context.Background(), "p")
	if err != nil || got != "ok" {
		t.Fatalf("got %q err=%v", got, err)
	}
}

func TestParseFactsAcceptsFencedJSONAndRejectsInvalidShape(t *testing.T) {
	out, err := ParseFacts("```json\n[{\"id\":\"a\",\"facts\":[\"事实一\"]}]\n```")
	if err != nil || len(out) != 1 || out[0].ID != "a" || out[0].Facts[0] != "事实一" {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if _, err := ParseFacts(`{"id":"a"}`); err == nil {
		t.Fatal("object shape must fail")
	}
	if _, err := ParseFacts(`[{"id":"a","facts":["x"],"extra":1}]`); err == nil {
		t.Fatal("unknown field must fail")
	}
}

func TestNewFallbackFromConfigBuildsAPISecondary(t *testing.T) {
	f := NewFallbackFromConfig(testModelConfig())
	if f.Secondary == nil {
		t.Fatal("API secondary should be configured")
	}
}

func TestFallbackWithoutCompletersFails(t *testing.T) {
	if _, err := (Fallback{}).Complete(context.Background(), "p"); err == nil {
		t.Fatal("empty fallback must fail")
	}
}

func TestParseFactsRejectsTrailingJSON(t *testing.T) {
	if _, err := ParseFacts(`[{"id":"a","facts":[]}] []`); err == nil {
		t.Fatal("trailing JSON must fail")
	}
}
