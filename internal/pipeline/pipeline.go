// Package pipeline turns queued candidates into formal memories or eviction
// records. Rules have already run before a candidate reaches pending.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
)

const (
	DefaultBatchSize = 3
	DefaultMaxWait   = 2 * time.Hour
)

type Config struct {
	BatchSize int
	MaxWait   time.Duration
	// Mode is "batch" (default) or "realtime".
	Mode string
	// WindowChars and WindowCandidates bound one run's pending window.
	// A non-positive value selects memory.MaxPendingChars or
	// memory.MaxPendingCandidates.
	WindowChars      int
	WindowCandidates int
}

// windowChars resolves the character budget for one pending window.
func (c Config) windowChars() int {
	if c.WindowChars <= 0 {
		return memory.MaxPendingChars
	}
	return c.WindowChars
}

// windowCandidates resolves the candidate cap for one pending window.
func (c Config) windowCandidates() int {
	if c.WindowCandidates <= 0 {
		return memory.MaxPendingCandidates
	}
	return c.WindowCandidates
}

type Input struct {
	PendingPath  string
	EvictionPath string
	MemoryPath   string
	IndexPath    string
	Project      string
	Context      string
	Completer    Completer
}

type Report struct {
	Triggered bool
	Processed int
	Adopted   int
	Evicted   int
	// Skipped counts pending lines left outside this run's window; they stay
	// pending for a later run.
	Skipped int
	// TimedOut marks a run the deadline cut short. Nothing is evicted, so the
	// whole window stays pending for a retry.
	TimedOut bool
	// Reasons counts evictions by reason. Callers need the breakdown to tell
	// "model judged it worthless" apart from "the model was down".
	Reasons map[string]int
	// ModelFailed marks a batch lost to an unavailable or unparsable model,
	// as opposed to candidates the model deliberately rejected.
	ModelFailed bool
}

// addReason records one eviction reason on the report.
func (r *Report) addReason(reason string) {
	if r.Reasons == nil {
		r.Reasons = make(map[string]int, 4)
	}
	r.Reasons[reason]++
}

func ShouldTrigger(pendingCount int, oldest, now time.Time, cfg Config) bool {
	if pendingCount <= 0 {
		return false
	}
	if cfg.Mode == "realtime" {
		return true
	}
	size := cfg.BatchSize
	if size <= 0 {
		size = DefaultBatchSize
	}
	if pendingCount >= size {
		return true
	}
	maxWait := cfg.MaxWait
	if maxWait <= 0 {
		maxWait = DefaultMaxWait
	}
	return !oldest.IsZero() && now.Sub(oldest) >= maxWait
}

func Run(ctx context.Context, cfg Config, input Input) (Report, error) {
	var report Report
	if os.Getenv("MEM_NO_AUTOMATION") == "1" {
		return report, nil
	}
	if strings.TrimSpace(input.PendingPath) == "" {
		return report, errors.New("pending path is required")
	}
	window, err := memory.ReadPendingWindow(input.PendingPath, cfg.windowChars(), cfg.windowCandidates())
	if err != nil {
		return report, err
	}
	pending := window.Candidates
	if window.Total == 0 || !ShouldTrigger(window.Total, oldestCandidate(pending), time.Now(), cfg) {
		return report, nil
	}
	if input.Completer == nil {
		return report, errors.New("model completer is required")
	}
	report.Triggered = true
	report.Processed = len(pending)
	report.Skipped = window.Skipped
	raw, err := input.Completer.Complete(ctx, buildPrompt(pending, input.Project, input.Context))
	if err != nil {
		// A timeout is a lost attempt, not a verdict: keep the window pending.
		// CLI and ollama completers flatten ctx.Err() into a plain string, so
		// the error chain alone cannot prove a deadline was hit.
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			report.TimedOut = true
			return report, nil
		}
		return finishWithEvictions(report, input, pending, memory.EvictionModelDown)
	}
	facts, err := ParseFacts(raw)
	if err != nil {
		return finishWithEvictions(report, input, pending, memory.EvictionInvalidOutput)
	}
	byID := make(map[string]FactSet, len(facts))
	for _, set := range facts {
		byID[set.ID] = set
	}
	seen := map[string]bool{}
	existing, parseErr := memory.Parse(input.MemoryPath)
	if parseErr != nil && !errors.Is(parseErr, fs.ErrNotExist) {
		return report, parseErr
	}
	for _, entry := range existing.Entries {
		seen[entry.Project+"\x00"+entry.Content] = true
	}
	var patch memory.Patch
	var evictions []memory.EvictionRecord
	evict := func(candidate memory.Candidate, reason string) {
		evictions = append(evictions, evictionFor(candidate, reason))
		report.addReason(reason)
	}
	for _, candidate := range pending {
		set, ok := byID[candidate.ID]
		if !ok {
			evict(candidate, memory.EvictionMissingCandidate)
			continue
		}
		if len(set.Facts) == 0 {
			evict(candidate, memory.EvictionLowValue)
			continue
		}
		valid := true
		for _, fact := range set.Facts {
			fact = strings.TrimSpace(fact)
			if fact == "" || strings.ContainsAny(fact, "\r\n") || memory.ValidateContent(fact) != nil {
				valid = false
				break
			}
		}
		if !valid {
			evict(candidate, memory.EvictionInvalidOutput)
			continue
		}
		date := candidateDate(candidate)
		project := projectOrGlobal(candidate.Project, input.Project)
		for _, fact := range set.Facts {
			fact = strings.TrimSpace(fact)
			key := project + "\x00" + fact
			if seen[key] {
				continue
			}
			seen[key] = true
			patch.Upsert = append(patch.Upsert, memory.Entry{
				ID: mustMemoryID(), Project: project, Date: date, Content: fact,
			})
		}
	}
	if len(patch.Upsert) > 0 {
		if _, err := memory.ApplyPatch(input.MemoryPath, patch); err != nil {
			return report, err
		}
		report.Adopted = len(patch.Upsert)
	}
	if len(evictions) > 0 {
		for _, record := range evictions {
			if err := memory.AppendEviction(input.EvictionPath, record); err != nil {
				return report, err
			}
		}
		report.Evicted = len(evictions)
	}
	if err := memory.ConsumePending(input.PendingPath, candidateIDs(pending)); err != nil {
		return report, err
	}
	if report.Adopted > 0 && strings.TrimSpace(input.IndexPath) != "" {
		if err := index.Rebuild(input.MemoryPath, input.IndexPath); err != nil {
			return report, fmt.Errorf("rebuild derived index: %w", err)
		}
	}
	return report, nil
}

func finishWithEvictions(report Report, input Input, pending []memory.Candidate, reason string) (Report, error) {
	for _, candidate := range pending {
		if err := memory.AppendEviction(input.EvictionPath, evictionFor(candidate, reason)); err != nil {
			return report, err
		}
		report.addReason(reason)
	}
	if err := memory.ConsumePending(input.PendingPath, candidateIDs(pending)); err != nil {
		return report, err
	}
	report.Evicted = len(pending)
	report.ModelFailed = true
	return report, nil
}

func buildPrompt(pending []memory.Candidate, project, contextText string) string {
	var b strings.Builder
	b.WriteString("You extract durable atomic memories from candidates.\n")
	b.WriteString("Return ONLY a JSON array. Each item: {\"id\":\"<candidate id>\",\"facts\":[\"<fact>\"]}.\n")
	b.WriteString("Rules: one fact per item; at most 30 Unicode characters including punctuation; no progress, tool chatter, secrets, or transient state; use [] when nothing is durable.\n")
	if project != "" {
		fmt.Fprintf(&b, "Project: %s\n", project)
	}
	if contextText != "" {
		fmt.Fprintf(&b, "Context (not a transcript): %s\n", contextText)
	}
	b.WriteString("Candidates:\n")
	for _, candidate := range pending {
		fmt.Fprintf(&b, "- id=%s project=%s content=%q\n", candidate.ID, candidate.Project, candidate.Content)
	}
	return b.String()
}

func oldestCandidate(pending []memory.Candidate) time.Time {
	var oldest time.Time
	for _, candidate := range pending {
		at, err := time.Parse(time.RFC3339, candidate.CreatedAt)
		if err != nil {
			continue
		}
		if oldest.IsZero() || at.Before(oldest) {
			oldest = at
		}
	}
	return oldest
}

func candidateIDs(pending []memory.Candidate) []string {
	ids := make([]string, len(pending))
	for i, candidate := range pending {
		ids[i] = candidate.ID
	}
	return ids
}

func evictionFor(candidate memory.Candidate, reason string) memory.EvictionRecord {
	return memory.EvictionRecord{
		ID: "ev_" + candidate.ID, Content: candidate.Content, Reason: reason,
		Project: candidate.Project, Source: candidate.Source,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
}

func candidateDate(candidate memory.Candidate) string {
	if at, err := time.Parse(time.RFC3339, candidate.CreatedAt); err == nil {
		return at.UTC().Format("2006-01-02")
	}
	return time.Now().UTC().Format("2006-01-02")
}

func projectOrGlobal(project, fallback string) string {
	if strings.TrimSpace(project) != "" {
		return project
	}
	if strings.TrimSpace(fallback) != "" {
		return fallback
	}
	return "global"
}

func mustMemoryID() string {
	id, err := memory.NewID()
	if err != nil {
		panic(err)
	}
	return id
}
