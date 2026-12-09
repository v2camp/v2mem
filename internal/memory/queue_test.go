package memory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPendingAppendReadAndConsumeIdempotently(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store", "pending.jsonl")
	first := queueCandidate(1)
	second := queueCandidate(2)
	if err := AppendPending(path, first); err != nil {
		t.Fatal(err)
	}
	if err := AppendPending(path, first); err != nil {
		t.Fatalf("duplicate append: %v", err)
	}
	if err := AppendPending(path, second); err != nil {
		t.Fatal(err)
	}
	got, err := ReadPending(path)
	if err != nil || len(got) != 2 || got[0] != first || got[1] != second {
		t.Fatalf("ReadPending = %#v, %v", got, err)
	}
	if err := ConsumePending(path, []string{first.ID, first.ID, "missing"}); err != nil {
		t.Fatal(err)
	}
	if err := ConsumePending(path, []string{first.ID}); err != nil {
		t.Fatalf("repeat consume: %v", err)
	}
	got, err = ReadPending(path)
	if err != nil || len(got) != 1 || got[0] != second {
		t.Fatalf("after consume = %#v, %v", got, err)
	}
	if err := ConsumePending(path, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.HasSuffix(string(data), "\n") {
		t.Fatalf("JSONL must end in LF: %q, %v", data, err)
	}
}

func TestPendingMissingEmptyAndMalformed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.jsonl")
	if got, err := ReadPending(path); err != nil || len(got) != 0 {
		t.Fatalf("missing ReadPending = %#v, %v", got, err)
	}
	if err := AppendPending(path, queueCandidate(1)); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if err := os.WriteFile(path, []byte("{bad json}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPending(path); err == nil {
		t.Fatal("ReadPending accepted malformed JSON")
	}
	if err := ConsumePending(path, []string{queueCandidate(1).ID}); err == nil {
		t.Fatal("ConsumePending accepted malformed JSON")
	}
	if err := AppendPending(path, queueCandidate(2)); err == nil {
		t.Fatal("AppendPending accepted malformed JSON")
	}
	after, _ := os.ReadFile(path)
	if string(before) == string(after) || string(after) != "{bad json}\n" {
		t.Fatalf("malformed original was changed: %q", after)
	}
}

func TestPendingOverflowEvictsNewCandidateOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending.jsonl")
	eviction := filepath.Join(dir, "eviction.jsonl")
	for i := 0; i < 500; i++ {
		if err := AppendPending(path, queueCandidate(i)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	overflow := queueCandidate(500)
	if err := AppendPending(path, overflow); err != nil {
		t.Fatal(err)
	}
	pending, err := ReadPending(path)
	if err != nil || len(pending) != 500 {
		t.Fatalf("pending has %d entries, want 500: %v", len(pending), err)
	}
	if pending[0] != queueCandidate(0) || pending[499] != queueCandidate(499) {
		t.Fatal("overflow changed existing pending entries")
	}
	records, err := ListEviction(eviction, EvictionFilter{})
	if err != nil || len(records) != 1 {
		t.Fatalf("overflow evictions = %#v, %v", records, err)
	}
	if records[0].Content != overflow.Content || records[0].Reason != "pending_overflow" || records[0].Project != overflow.Project || records[0].Source != overflow.Source || records[0].CreatedAt != overflow.CreatedAt {
		t.Fatalf("overflow record = %#v", records[0])
	}
	if err := ConsumePending(path, []string{pending[0].ID}); err != nil {
		t.Fatal(err)
	}
	if err := AppendPending(path, overflow); err != nil {
		t.Fatal(err)
	}
	pending, err = ReadPending(path)
	if err != nil || len(pending) != 500 || pending[499] != overflow {
		t.Fatalf("freed slot not reused: len=%d, err=%v", len(pending), err)
	}
}

func TestPendingOverflowWaitsForEvictionLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending.jsonl")
	eviction := filepath.Join(dir, "eviction.jsonl")
	fillPendingFixture(t, path)
	unlock, err := lockDocument(eviction)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	done := make(chan error, 1)
	go func() { done <- AppendPending(path, queueCandidate(500)) }()
	select {
	case err := <-done:
		t.Fatalf("overflow bypassed eviction lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("overflow did not finish after eviction lock release")
	}
}

func TestPendingOverflowConcurrentWithEvictionWriters(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending.jsonl")
	eviction := filepath.Join(dir, "eviction.jsonl")
	fillPendingFixture(t, path)
	const count = 12
	start := make(chan struct{})
	errs := make(chan error, count*2)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			<-start
			errs <- AppendPending(path, queueCandidate(500+i))
		}(i)
		go func(i int) {
			defer wg.Done()
			<-start
			errs <- AppendEviction(eviction, queueEviction(1000+i))
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	records, err := ListEviction(eviction, EvictionFilter{})
	if err != nil || len(records) != count*2 {
		t.Fatalf("concurrent eviction count = %d, want %d: %v", len(records), count*2, err)
	}
}

func TestPendingOverflowRetryIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending.jsonl")
	fillPendingFixture(t, path)
	overflow := queueCandidate(500)
	const attempts = 8
	errs := make(chan error, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- AppendPending(path, overflow)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	records, err := ListEviction(filepath.Join(dir, "eviction.jsonl"), EvictionFilter{})
	if err != nil || len(records) != 1 || records[0].ID != overflow.ID || records[0].Reason != EvictionOverflow {
		t.Fatalf("retried overflow evictions = %#v, %v", records, err)
	}
}

func TestPendingOverflowEvictionErrorsPreservePending(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		t.Run(fmt.Sprintf("malformed=%t", malformed), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "pending.jsonl")
			eviction := filepath.Join(dir, "eviction.jsonl")
			fillPendingFixture(t, path)
			if malformed {
				if err := os.WriteFile(eviction, []byte("{bad}\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(eviction, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := AppendPending(path, queueCandidate(500)); err == nil {
				t.Fatal("overflow ignored eviction error")
			}
			pending, err := ReadPending(path)
			if err != nil || len(pending) != pendingLimit || pending[0] != queueCandidate(0) {
				t.Fatalf("pending changed after eviction error: len=%d, err=%v", len(pending), err)
			}
		})
	}
}

func fillPendingFixture(t *testing.T, path string) {
	t.Helper()
	candidates := make([]Candidate, pendingLimit)
	for i := range candidates {
		candidates[i] = queueCandidate(i)
	}
	data, err := marshalJSONL(candidates)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPendingConcurrentAppendAndConsume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.jsonl")
	const count = 40
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- AppendPending(path, queueCandidate(i))
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	pending, err := ReadPending(path)
	if err != nil || len(pending) != count {
		t.Fatalf("concurrent pending has %d entries: %v", len(pending), err)
	}
	ids := make([]string, 0, count/2)
	for _, candidate := range pending[:count/2] {
		ids = append(ids, candidate.ID)
	}
	consumeErrs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			consumeErrs <- ConsumePending(path, ids)
		}()
	}
	wg.Wait()
	close(consumeErrs)
	for err := range consumeErrs {
		if err != nil {
			t.Fatal(err)
		}
	}
	pending, err = ReadPending(path)
	if err != nil || len(pending) != count/2 {
		t.Fatalf("after concurrent consume has %d entries: %v", len(pending), err)
	}
}

func TestEvictionFIFOLimitAndFilters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eviction.jsonl")
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 501; i++ {
		record := queueEviction(i)
		record.CreatedAt = base.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
		if i%2 == 0 {
			record.Project = "global"
		}
		if err := AppendEviction(path, record); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	records, err := ListEviction(path, EvictionFilter{})
	if err != nil || len(records) != 500 {
		t.Fatalf("eviction count = %d, %v", len(records), err)
	}
	if records[0] != queueEviction(1) && records[0].ID != queueEviction(1).ID || records[499].ID != queueEviction(500).ID {
		t.Fatalf("FIFO bounds = %s .. %s", records[0].ID, records[499].ID)
	}
	filtered, err := ListEviction(path, EvictionFilter{Project: "global", Reason: "duplicate", Since: base.Add(2 * time.Second)})
	if err != nil || len(filtered) != 250 {
		t.Fatalf("filtered count = %d, %v", len(filtered), err)
	}
	if filtered[0].ID != queueEviction(2).ID || filtered[len(filtered)-1].ID != queueEviction(500).ID {
		t.Fatal("filter did not preserve FIFO order")
	}
	until, err := ListEviction(path, EvictionFilter{Until: base.Add(2 * time.Second)})
	if err != nil || len(until) != 2 || until[0].ID != queueEviction(1).ID || until[1].ID != queueEviction(2).ID {
		t.Fatalf("until filter = %#v, %v", until, err)
	}
}

func TestEvictionValidationSizeAndLocalPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eviction.jsonl")
	valid := queueEviction(1)
	for _, reason := range []string{"low_value", "duplicate", "sensitive", "model_unavailable", "user_deleted", "pending_overflow", "unsplittable"} {
		record := valid
		record.Reason = reason
		if err := AppendEviction(path, record); err != nil {
			t.Fatalf("reason %s: %v", reason, err)
		}
	}
	before, _ := os.ReadFile(path)
	bad := valid
	bad.Reason = "unknown"
	if err := AppendEviction(path, bad); err == nil {
		t.Fatal("unknown reason accepted")
	}
	bad = valid
	bad.Content = strings.Repeat("x", 4096)
	if err := AppendEviction(path, bad); err == nil {
		t.Fatal("oversized record accepted")
	}
	bad = valid
	bad.CreatedAt = "not-a-time"
	if err := AppendEviction(path, bad); err == nil {
		t.Fatal("invalid timestamp accepted")
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("invalid append changed eviction file")
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("eviction permissions = %v, %v", info, err)
	}
	var record EvictionRecord
	if err := json.Unmarshal([]byte(strings.Split(string(before), "\n")[0]), &record); err != nil {
		t.Fatal(err)
	}
}

func TestEvictionFourKiBBoundaryUsesStoredEncoding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eviction.jsonl")
	record := queueEviction(1)
	record.Content = strings.Repeat("<", 660)
	var stored bytes.Buffer
	encoder := json.NewEncoder(&stored)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(record); err != nil {
		t.Fatal(err)
	}
	if stored.Len() >= maxEvictionBytes {
		t.Fatalf("fixture is not near the boundary: %d", stored.Len())
	}
	if err := AppendEviction(path, record); err != nil {
		t.Fatalf("HTML escaping inflated stored record size: %v", err)
	}
	got, err := ListEviction(path, EvictionFilter{})
	if err != nil || len(got) != 1 || got[0].Content != record.Content {
		t.Fatalf("boundary record = %#v, %v", got, err)
	}
}

func TestEvictionExactFourKiBAccepted(t *testing.T) {
	record := queueEviction(1)
	for size := 1; size <= maxEvictionBytes; size++ {
		record.Content = strings.Repeat("x", size)
		var stored bytes.Buffer
		encoder := json.NewEncoder(&stored)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(record); err != nil {
			t.Fatal(err)
		}
		if stored.Len() == maxEvictionBytes {
			path := filepath.Join(t.TempDir(), "eviction.jsonl")
			if err := AppendEviction(path, record); err != nil {
				t.Fatalf("exact 4 KiB record rejected: %v", err)
			}
			record.Content += "x"
			if err := AppendEviction(path, record); err == nil {
				t.Fatal("4 KiB + 1 record accepted")
			}
			return
		}
	}
	t.Fatal("could not construct exact 4 KiB fixture")
}

func TestEvictionConcurrentAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eviction.jsonl")
	const count = 30
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- AppendEviction(path, queueEviction(i))
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	records, err := ListEviction(path, EvictionFilter{})
	if err != nil || len(records) != count {
		t.Fatalf("concurrent eviction count = %d, %v", len(records), err)
	}
	seen := map[string]bool{}
	for _, record := range records {
		if seen[record.ID] {
			t.Fatalf("duplicate record %s", record.ID)
		}
		seen[record.ID] = true
	}
}

func TestQueueErrorsPreserveFiles(t *testing.T) {
	dir := t.TempDir()
	blocked := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AppendPending(filepath.Join(blocked, "pending.jsonl"), queueCandidate(1)); err == nil {
		t.Fatal("append through non-directory succeeded")
	}
	if err := AppendEviction(filepath.Join(blocked, "eviction.jsonl"), queueEviction(1)); err == nil {
		t.Fatal("eviction through non-directory succeeded")
	}
	path := filepath.Join(dir, "pending.jsonl")
	if err := AppendPending(path, queueCandidate(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPending(path); err != nil {
		t.Fatal(err)
	}
}

func TestQueueValidationAndJSONLErrors(t *testing.T) {
	dir := t.TempDir()
	validCandidate := queueCandidate(1)
	invalidCandidates := []Candidate{
		{Content: "x", Source: "hook", CreatedAt: validCandidate.CreatedAt},
		{ID: "id", Source: "hook", CreatedAt: validCandidate.CreatedAt},
		{ID: "id", Content: "x", CreatedAt: validCandidate.CreatedAt},
		{ID: "id", Content: "x", Source: "hook", CreatedAt: validCandidate.CreatedAt},
		{ID: "id", Content: "x", Source: "hook", Project: "bad project", CreatedAt: validCandidate.CreatedAt},
		{ID: "id", Content: "x", Source: "hook", Project: "@global", CreatedAt: validCandidate.CreatedAt},
		{ID: "id", Content: "x\ny", Source: "hook", Project: "global", CreatedAt: validCandidate.CreatedAt},
		{ID: "id", Content: string([]byte{0xff}), Source: "hook", Project: "global", CreatedAt: validCandidate.CreatedAt},
	}
	for _, candidate := range invalidCandidates {
		if err := AppendPending(filepath.Join(dir, "pending.jsonl"), candidate); err == nil {
			t.Errorf("AppendPending(%#v) succeeded", candidate)
		}
	}
	validEviction := queueEviction(1)
	invalidEvictions := []EvictionRecord{
		{Content: "x", Reason: EvictionLowValue, Source: "hook", CreatedAt: validEviction.CreatedAt},
		{ID: "id", Reason: EvictionLowValue, Source: "hook", CreatedAt: validEviction.CreatedAt},
		{ID: "id", Content: "x", Reason: EvictionLowValue, CreatedAt: validEviction.CreatedAt},
		{ID: "id", Content: "x", Reason: EvictionLowValue, Source: "hook", Project: "bad project", CreatedAt: validEviction.CreatedAt},
		{ID: "id", Content: "x", Reason: EvictionLowValue, Source: "hook", Project: "global", CreatedAt: validEviction.CreatedAt, RuleVersion: -1},
		{ID: "id", Content: "x\ny", Reason: EvictionLowValue, Source: "hook", Project: "global", CreatedAt: validEviction.CreatedAt},
		{ID: "id", Content: string([]byte{0xff}), Reason: EvictionLowValue, Source: "hook", Project: "global", CreatedAt: validEviction.CreatedAt},
	}
	for _, record := range invalidEvictions {
		if err := AppendEviction(filepath.Join(dir, "eviction.jsonl"), record); err == nil {
			t.Errorf("AppendEviction(%#v) succeeded", record)
		}
	}
	if _, err := ListEviction(filepath.Join(dir, "eviction.jsonl"), EvictionFilter{Reason: "bad"}); err == nil {
		t.Fatal("invalid filter reason accepted")
	}
	now := time.Now()
	if _, err := ListEviction(filepath.Join(dir, "eviction.jsonl"), EvictionFilter{Since: now, Until: now.Add(-time.Second)}); err == nil {
		t.Fatal("inverted filter range accepted")
	}
	for _, content := range []string{"{}\n\n", "{} {}", `{"id":"x","unknown":1}` + "\n"} {
		path := filepath.Join(dir, "bad.jsonl")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadPending(path); err == nil {
			t.Errorf("ReadPending accepted %q", content)
		}
		if _, err := ListEviction(path, EvictionFilter{}); err == nil {
			t.Errorf("ListEviction accepted %q", content)
		}
	}
}

func queueCandidate(i int) Candidate {
	return Candidate{
		ID:        fmt.Sprintf("cand_%026d", i),
		Content:   fmt.Sprintf("候选%d", i),
		Project:   "v2mem",
		Source:    "closeout",
		CreatedAt: time.Date(2026, 12, 5, 10, 0, i, 0, time.UTC).Format(time.RFC3339),
	}
}

func queueEviction(i int) EvictionRecord {
	candidate := queueCandidate(i)
	return EvictionRecord{
		ID:          fmt.Sprintf("ev_%026d", i),
		Content:     candidate.Content,
		Reason:      "duplicate",
		Project:     candidate.Project,
		Source:      candidate.Source,
		CreatedAt:   candidate.CreatedAt,
		RuleVersion: 3,
	}
}
