package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/harness"
	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
	"github.com/v2camp/v2mem/internal/rules"
)

const reflectionInstruction = "记忆约定：任务收尾时优先调用 mem 工具 closeout；不可用时在回复末尾输出 V2MEM_REFLECT。命中偏好/决策/踩坑/任务状态时先查记忆。"

type newHookPaths struct {
	Dir          string
	StoreDir     string
	MemoryPath   string
	RulesPath    string
	PendingPath  string
	EvictionPath string
	IndexPath    string
	MetricsDir   string
	DedupPath    string
	// 健康状态与锁的位置由这里统一定义：深检（mem status --deep）、钩子与
	// 快检读写的是同一批文件，各命令自己拼路径必然漂移。
	HealthStatePath   string
	PipelineStatePath string
	HealthLockPath    string
	HealthSessionPath string
}

func defaultNewHookPaths() newHookPaths {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	dir := filepath.Join(home, ".v2mem")
	return newHookPaths{
		Dir:          dir,
		StoreDir:     filepath.Join(dir, "store"),
		MemoryPath:   filepath.Join(dir, "store", "memory.md"),
		RulesPath:    filepath.Join(dir, "store", "rules.md"),
		PendingPath:  filepath.Join(dir, "pending.jsonl"),
		EvictionPath: filepath.Join(dir, "eviction.jsonl"),
		IndexPath:    filepath.Join(dir, "index", "mem.db"),
		MetricsDir:   filepath.Join(dir, "metrics"),
		DedupPath:    filepath.Join(dir, "dedup.json"),

		HealthStatePath:   filepath.Join(dir, "health-state.json"),
		PipelineStatePath: filepath.Join(dir, "pipeline-state.json"),
		HealthLockPath:    filepath.Join(dir, "health.lock"),
		HealthSessionPath: filepath.Join(dir, "health", "session.json"),
	}
}

// handleNewHook is the deterministic Hook path used by `mem hook --pipeline=new`.
// It never writes stdout for observation events and never blocks the host.
func handleNewHook(in hookInput, event harness.Event, project string, maxChars int) (string, error) {
	paths := defaultNewHookPaths()
	switch event {
	case harness.EventSessionStart:
		text, err := recentMemoryContext(paths, project, maxChars)
		if err != nil {
			return reflectionInstruction, nil
		}
		if text == "" {
			return reflectionInstruction, nil
		}
		return reflectionInstruction + "\n\n" + text, nil
	case harness.EventPromptSubmit, harness.EventPreCompact:
		return injectNewContext(paths, project, in.Prompt, maxChars)
	default:
		if isNewCaptureEvent(event) {
			return "", captureNewObservation(paths, in, event, project)
		}
		return "", nil
	}
}

func isNewCaptureEvent(event harness.Event) bool {
	switch event {
	case harness.EventPostToolUse, harness.EventStop, harness.EventSessionEnd:
		return true
	default:
		return false
	}
}

func recentMemoryContext(paths newHookPaths, project string, maxChars int) (string, error) {
	doc, err := memory.Parse(paths.MemoryPath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var picked []memory.Entry
	for _, entry := range doc.Entries {
		if entry.Status == "withdrawn" {
			continue
		}
		if entry.Project == project || entry.Project == "global" {
			picked = append(picked, entry)
		}
	}
	if len(picked) > 3 {
		picked = picked[len(picked)-3:]
	}
	var b strings.Builder
	for _, entry := range picked {
		line := fmt.Sprintf("- [%s] %s", entry.Project, entry.Content)
		if maxChars > 0 && b.Len()+len(line)+1 > maxChars/2 {
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

func injectNewContext(paths newHookPaths, project, query string, maxChars int) (string, error) {
	gate := index.QueryGate(query)
	if gate.Skipped() {
		return "", nil
	}
	if _, err := os.Stat(paths.IndexPath); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	idx, err := index.Open(paths.IndexPath)
	if err != nil {
		return "", err
	}
	defer idx.Close()
	limit := 3
	if maxChars > 0 && maxChars < 300 {
		limit = 1
	}
	hits, err := idx.Search(query, index.SearchOptions{Project: project, Scope: "current", Limit: limit})
	if err != nil {
		return "", err
	}
	// Injection is the main read path; without this counter the read side of
	// the chain would only reflect manual `mem search` calls.
	recordSearchMetric(len(hits))
	if len(hits) == 0 {
		return "", nil
	}
	var b strings.Builder
	for _, hit := range hits {
		fmt.Fprintf(&b, "- [%s] %s\n", hit.Project, hit.Content)
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

func captureNewObservation(paths newHookPaths, in hookInput, event harness.Event, project string) error {
	if automationDisabled() {
		return nil
	}
	text, kind := newObservationText(in, event)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	source := string(event)
	if event == harness.EventStop || event == harness.EventSessionEnd {
		if detectCloseout(text) {
			text = stripCloseoutMarker(text)
			source = "closeout"
		}
	}
	return captureText(paths, in, event, project, text, kind, source)
}

func captureText(paths newHookPaths, in hookInput, event harness.Event, project, text, kind, source string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	loaded, err := rules.Load(paths.RulesPath)
	if errors.Is(err, fs.ErrNotExist) {
		loaded = nil
	} else if err != nil {
		return err
	}
	decision, err := rules.NewDeduper(paths.DedupPath).Filter(loaded, project, rules.Event{Kind: kind, Text: text})
	if err != nil {
		return err
	}
	day := time.Now().Format("2006-01-02")
	if decision.Drop {
		reason := decision.Reason
		if reason == "" {
			reason = "low_value"
		}
		return memory.AppendMetric(paths.MetricsDir, day, memory.Metric{Filtered: map[string]int{reason: 1}})
	}
	candidate := memory.Candidate{
		ID: candidateID(in, event, project, text), Content: text, Project: project,
		Source: source, CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := memory.AppendPending(paths.PendingPath, candidate); err != nil {
		return err
	}
	return memory.AppendMetric(paths.MetricsDir, day, memory.Metric{Captured: 1, Pending: 1})
}

func stripCloseoutMarker(text string) string {
	text = strings.ReplaceAll(text, "V2MEM_REFLECT", "")
	return strings.TrimSpace(text)
}

func newObservationText(in hookInput, event harness.Event) (string, string) {
	switch event {
	case harness.EventPostToolUse:
		payload := strings.TrimSpace(string(in.ToolOutput))
		if payload == "" {
			payload = strings.TrimSpace(string(in.ToolInput))
		}
		if payload == "" {
			return "", ""
		}
		return "tool " + in.ToolName + ": " + payload, "process"
	case harness.EventStop, harness.EventSessionEnd:
		text := strings.TrimSpace(in.LastAssistantMessage)
		if text == "" {
			text = strings.TrimSpace(in.TextContent)
		}
		if text == "" {
			return "", ""
		}
		return text, "assistant"
	default:
		return "", ""
	}
}

func candidateID(in hookInput, event harness.Event, project, text string) string {
	seed := in.sessionID() + "\x00" + string(event) + "\x00" + project + "\x00" + text
	sum := sha256.Sum256([]byte(seed))
	return "cand_" + hex.EncodeToString(sum[:12])
}

func detectCloseout(text string) bool {
	return strings.Contains(text, "V2MEM_REFLECT")
}
