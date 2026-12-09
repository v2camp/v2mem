package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/v2camp/v2mem/internal/distill"
	"github.com/v2camp/v2mem/internal/memory"
)

// Completer turns one prompt into one raw model response.
type Completer interface {
	Complete(ctx context.Context, prompt string) (string, error)
}

type completerFunc func(context.Context, string) (string, error)

func (f completerFunc) Complete(ctx context.Context, prompt string) (string, error) {
	return f(ctx, prompt)
}

// Fallback tries Primary and then Secondary. A nil Primary is skipped.
type Fallback struct {
	Primary   Completer
	Secondary Completer
}

func (f Fallback) Complete(ctx context.Context, prompt string) (string, error) {
	var primaryErr error
	if f.Primary != nil {
		out, err := f.Primary.Complete(ctx, prompt)
		if err == nil {
			return out, nil
		}
		primaryErr = err
	}
	if f.Secondary != nil {
		return f.Secondary.Complete(ctx, prompt)
	}
	if primaryErr != nil {
		return "", primaryErr
	}
	return "", errors.New("no model completer configured")
}

// ResolvePrimaryCLI 决定判定/蒸馏走哪个本机 CLI。唯一实现点：
//   - mode=off 一律不选（关掉模型来源就该停止一切外发）；
//   - 配置了 CLI 且本机真能起（exec.LookPath 成功）就用它——这是用户显式选择；
//   - 否则退回 ProbeAll() 的第一名（白名单顺序即优先级）；
//   - 一个都没有 → false，调用方按「无模型」处理。
//
// 为什么不直接 ProbeAll()[0]：配置里写了 cli=codebuddy 却在装了 claude 的机器上
// 静默改用 claude，会让归因与用户预期同时错位。
func ResolvePrimaryCLI(cfg distill.ModelConfig) (string, bool) {
	if cfg.Mode == "off" {
		return "", false
	}
	if name := strings.TrimSpace(cfg.CLI); name != "" {
		if _, err := exec.LookPath(name); err == nil {
			return name, true
		}
	}
	names := distill.ProbeAll()
	if len(names) == 0 {
		return "", false
	}
	return names[0], true
}

// NewFallbackFromConfig builds Harness CLI -> LLM API fallback from model.json.
// It does not call either provider; PromptCompleter only resolves configuration.
// mode=off 返回零值 Fallback：Primary/Secondary 都空，Complete 直接报错。
func NewFallbackFromConfig(cfg distill.ModelConfig) Fallback {
	var f Fallback
	if cfg.Mode == "off" {
		return f
	}
	if name, ok := ResolvePrimaryCLI(cfg); ok {
		tag := distill.VersionTag(name)
		if complete, _, err := distill.PromptCompleter(distill.Options{CLI: name, ModelTag: tag}); err == nil {
			f.Primary = completerFunc(complete)
		}
	}
	api := distill.ResolveOptions(distill.ModelConfig{
		Mode: "api", Provider: cfg.Provider, Model: cfg.Model,
		APIKey: cfg.APIKey, BaseURL: cfg.BaseURL,
	}, "", "")
	if complete, _, err := distill.PromptCompleter(api); err == nil {
		f.Secondary = completerFunc(complete)
	}
	return f
}

// ProbePrompt returns a synthetic prompt in the exact shape used by Run, so
// setup can verify the model against the real contract instead of a lookalike.
func ProbePrompt() string {
	return buildPrompt([]memory.Candidate{{
		ID: "setup", Project: "setup", Content: "我偏好所有回复都用短句，不要长段落",
	}}, "setup", "")
}

// FactSet is one candidate's promoted facts. An empty Facts list means the
// candidate was judged not worth remembering.
type FactSet struct {
	ID    string   `json:"id"`
	Facts []string `json:"facts"`
}

// ParseFacts accepts a JSON array or a fenced JSON array. Unknown fields are
// rejected so a model cannot silently change the contract.
func ParseFacts(raw string) ([]FactSet, error) {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("empty model response")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var out []FactSet
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("parse model facts: %w", err)
	}
	if dec.More() {
		return nil, errors.New("model response has trailing JSON")
	}
	return out, nil
}
