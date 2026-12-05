package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/distill"
)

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
