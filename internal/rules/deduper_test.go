package rules

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func TestDeduperSuppressesDuplicatesAcrossProcessesAndProjects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deduper.json")
	first := runDeduperProcess(t, path, "one", "决定 使用 SQLite", "")
	if first.Drop {
		t.Fatalf("first event = %#v", first)
	}
	second := runDeduperProcess(t, path, "one", "决定 使用 sqlite", "")
	if !second.Drop || second.Reason != "duplicate" {
		t.Fatalf("cross-process duplicate = %#v", second)
	}
	other := runDeduperProcess(t, path, "two", "决定 使用 SQLite", "")
	if other.Drop {
		t.Fatalf("other project = %#v", other)
	}
}

func TestDeduperRecordsOnlyKeptEventsAcrossProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deduper.json")
	for _, tt := range []struct {
		rule, kind, text, reason string
	}{
		{"drop:临时", "", "临时草稿", "drop"},
		{"", "process", "正在运行测试", "process"},
		{"", "", "api_key=sk-123456789", "sensitive"},
		{"", "", "谢谢", "low_value"},
	} {
		rules := []Rule(nil)
		if tt.rule != "" {
			rules = []Rule{{Scope: "*", Text: tt.rule}}
		}
		before, _ := os.ReadFile(path)
		got := runDeduperProcessWith(t, path, "one", Event{Kind: tt.kind, Text: tt.text}, rules)
		if !got.Drop || got.Reason != tt.reason {
			t.Fatalf("classifier decision = %#v, want %q", got, tt.reason)
		}
		if after, err := os.ReadFile(path); err == nil && string(after) != string(before) {
			t.Fatal("dropped event changed history")
		} else if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if tt.rule != "" {
			kept := runDeduperProcess(t, path, "one", tt.text, "")
			if kept.Drop {
				t.Fatalf("previously dropped event was remembered: %#v", kept)
			}
		}
	}
}

func TestDeduperRetainsOnlyLatest4096Hashes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deduper.json")
	hashes := make([]string, maxDuplicateEvents)
	for i := range hashes {
		hashes[i] = eventHash("one", "内容"+strconv.Itoa(i))
	}
	data, err := json.Marshal(hashes)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	deduper := NewDeduper(path)
	if got, err := deduper.Filter(nil, "one", Event{Text: "新内容"}); err != nil || got.Drop {
		t.Fatalf("new event = %#v, %v", got, err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var retained []string
	if err := json.Unmarshal(data, &retained); err != nil {
		t.Fatal(err)
	}
	if len(retained) != maxDuplicateEvents {
		t.Fatalf("history length = %d, want %d", len(retained), maxDuplicateEvents)
	}
	for _, hash := range retained {
		if len(hash) != 64 {
			t.Fatalf("history contains a non-hash value: %q", hash)
		}
	}
	if got, err := deduper.Filter(nil, "one", Event{Text: "内容0"}); err != nil || got.Drop {
		t.Fatalf("oldest event was retained: %#v, %v", got, err)
	}
	if got, err := deduper.Filter(nil, "one", Event{Text: "内容4095"}); err != nil || !got.Drop || got.Reason != "duplicate" {
		t.Fatalf("latest seeded event was not retained: %#v, %v", got, err)
	}
}

func TestDeduperConcurrentProcessesDoNotLoseHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deduper.json")
	const count = 12
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := runDeduperProcessWithError(path, "one", Event{Text: fmt.Sprintf("结论%d", i)}, nil)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var hashes []string
	if err := json.Unmarshal(data, &hashes); err != nil || len(hashes) != count {
		t.Fatalf("concurrent history = %d hashes, %v", len(hashes), err)
	}
}

func TestDeduperConcurrentProcessesKeepExactlyOneCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deduper.json")
	const count = 8
	decisions := make(chan Decision, count)
	errs := make(chan error, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := runDeduperProcessWithError(path, "one", Event{Text: "同一个结论"}, nil)
			decisions <- got
			errs <- err
		}()
	}
	wg.Wait()
	close(decisions)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	kept := 0
	for got := range decisions {
		if !got.Drop {
			kept++
		} else if got.Reason != "duplicate" {
			t.Fatalf("unexpected decision = %#v", got)
		}
	}
	if kept != 1 {
		t.Fatalf("kept %d copies, want 1", kept)
	}
}

func TestDeduperRejectsCorruptHistoryWithoutOverwriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deduper.json")
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewDeduper(path).Filter(nil, "one", Event{Text: "结论"}); err == nil {
		t.Fatal("corrupt history accepted")
	}
	if data, _ := os.ReadFile(path); string(data) != "not json" {
		t.Fatal("corrupt history was overwritten")
	}
}

func TestDeduperRejectsInvalidHistory(t *testing.T) {
	tooMany, err := json.Marshal(make([]string, maxDuplicateEvents+1))
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{`["bad"]`, string(tooMany)} {
		path := filepath.Join(t.TempDir(), "deduper.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readHashes(path); err == nil {
			t.Fatalf("readHashes accepted %d bytes", len(content))
		}
		if _, err := NewDeduper(path).Filter(nil, "one", Event{Text: "结论"}); err == nil {
			t.Fatal("Filter accepted invalid history")
		}
	}
}

func TestDeduperHistoryIOErrors(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(parent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewDeduper(filepath.Join(parent, "deduper.json")).Filter(nil, "one", Event{Text: "结论"}); err == nil {
		t.Fatal("lock failure was ignored")
	}
	if _, err := NewDeduper(t.TempDir()).Filter(nil, "one", Event{Text: "结论"}); err == nil {
		t.Fatal("history read failure was ignored")
	}
}

func TestDeduperProcessHelper(t *testing.T) {
	if os.Getenv("V2MEM_DEDUPER_HELPER") != "1" {
		return
	}
	decision, err := NewDeduper(os.Getenv("V2MEM_DEDUPER_PATH")).Filter(helperRules(os.Getenv("V2MEM_DEDUPER_RULE"), os.Getenv("V2MEM_DEDUPER_KIND")), os.Getenv("V2MEM_DEDUPER_PROJECT"), Event{Kind: os.Getenv("V2MEM_DEDUPER_KIND"), Text: os.Getenv("V2MEM_DEDUPER_TEXT")})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(decision)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("V2MEM_DEDUPER_RESULT"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func helperRules(rule, kind string) []Rule {
	if rule == "" {
		return nil
	}
	return []Rule{{Scope: "*", Text: rule}}
}

func runDeduperProcess(t *testing.T, path, project, text, rule string) Decision {
	t.Helper()
	return runDeduperProcessWith(t, path, project, Event{Text: text}, helperRules(rule, ""))
}

func runDeduperProcessWith(t *testing.T, path, project string, event Event, rules []Rule) Decision {
	t.Helper()
	got, err := runDeduperProcessWithError(path, project, event, rules)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func runDeduperProcessWithError(path, project string, event Event, rules []Rule) (Decision, error) {
	resultFile, err := os.CreateTemp(filepath.Dir(path), "result-*.json")
	if err != nil {
		return Decision{}, err
	}
	result := resultFile.Name()
	resultFile.Close()
	os.Remove(result)
	defer os.Remove(result)
	rule := ""
	if len(rules) > 0 {
		rule = rules[0].Text
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDeduperProcessHelper$")
	cmd.Env = append(os.Environ(),
		"V2MEM_DEDUPER_HELPER=1",
		"V2MEM_DEDUPER_PATH="+path,
		"V2MEM_DEDUPER_PROJECT="+project,
		"V2MEM_DEDUPER_TEXT="+event.Text,
		"V2MEM_DEDUPER_KIND="+event.Kind,
		"V2MEM_DEDUPER_RULE="+rule,
		"V2MEM_DEDUPER_RESULT="+result,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		return Decision{}, fmt.Errorf("helper failed: %w\n%s", err, output)
	}
	data, err := os.ReadFile(result)
	if err != nil {
		return Decision{}, err
	}
	var decision Decision
	if err := json.Unmarshal(data, &decision); err != nil {
		return Decision{}, err
	}
	return decision, nil
}
