package rules

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestLoadGlobalProjectCommentsAndEmptyLines(t *testing.T) {
	path := fixture(t, "# v2mem-rules: 3\n\n# comment\n* 全局规则\n\n@project:v2mem 项目规则\n* 第二条\n")
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []Rule{
		{Scope: "*", Text: "全局规则"},
		{Scope: "@project", Project: "v2mem", Text: "项目规则"},
		{Scope: "*", Text: "第二条"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Load = %#v, want %#v", got, want)
	}
}

func TestLoadEmptyAndMissing(t *testing.T) {
	if got, err := Load(fixture(t, "")); err != nil || len(got) != 0 {
		t.Fatalf("empty Load = %#v, %v", got, err)
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing error = %v", err)
	}
}

func TestLoadRejectsInvalidDocuments(t *testing.T) {
	bad := []string{
		"# v2mem-rules: two\n",
		"# v2mem-rules: 2\n",
		"# v2mem-rules: 4\n",
		"# v2mem-rules: 3\r\n",
		string([]byte("# v2mem-rules: 3\n* \xff")),
		"# v2mem-rules: 3\n@project: 规则\n",
		"# v2mem-rules: 3\n@project:v2mem\n",
		"# v2mem-rules: 3\n* \n",
		"# v2mem-rules: 3\n*  规则\n",
		"# v2mem-rules: 3\n* 规则 \n",
		"# v2mem-rules: 3\n* 规则\n* 规则\n",
		"# v2mem-rules: 3\n@project:v2mem 规则\n@project:v2mem 规则\n",
		"# v2mem-rules: 3\n@project:@v2mem 规则\n",
	}
	for _, input := range bad {
		if _, err := Load(fixture(t, input)); err == nil {
			t.Errorf("Load(%q) succeeded", input)
		}
	}
}

func TestFilterBuiltInClassifiers(t *testing.T) {
	tests := []struct {
		name, kind, text, reason string
	}{
		{"tool process kind", "process", "已经读取了配置文件", "process"},
		{"progress", "", "正在运行测试", "process"},
		{"duplicate", "", "决定使用 SQLite", "duplicate"},
		{"secret", "", "api_key=sk-123456789", "sensitive"},
		{"password", "", "密码：hunter2", "sensitive"},
		{"acknowledgement", "", "谢谢", "low_value"},
		{"one-time state", "", "这次先这样。", "low_value"},
		{"empty", "", "  ", "low_value"},
		{"ordinary rule text not guessed", "", "不要记录进度汇报", ""},
		{"substantive", "", "数据库必须支持中文检索", ""},
		{"completion conclusion", "", "完成迁移后必须重建索引", ""},
	}
	rules := []Rule{{Scope: "*", Text: "不要记录进度汇报"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			duplicateState.Lock()
			duplicateState.seen = make(map[string]bool)
			duplicateState.order = nil
			duplicateState.Unlock()
			event := Event{Kind: tt.kind, Text: tt.text}
			if tt.reason == "duplicate" {
				Filter(rules, "v2mem", event)
			}
			got := Filter(rules, "v2mem", event)
			wantDrop := tt.reason != ""
			if got.Drop != wantDrop || got.Reason != tt.reason {
				t.Fatalf("Filter = %#v, want drop=%v reason=%q", got, wantDrop, tt.reason)
			}
		})
	}
}

func TestFilterDropRulesAndProjectScope(t *testing.T) {
	duplicateState.Lock()
	duplicateState.seen = make(map[string]bool)
	duplicateState.order = nil
	duplicateState.Unlock()
	rules := []Rule{
		{Scope: "*", Text: "drop:DEBUG"},
		{Scope: "@project", Project: "v2mem", Text: "drop:临时"},
	}
	for _, tt := range []struct {
		project, text, reason string
	}{
		{"v2mem", "debug: hello", "drop"},
		{"v2mem", "临时尝试", "drop"},
		{"other", "临时尝试", ""},
		{"other", "debug: hello", "drop"},
		{"v2mem", "普通结论", ""},
	} {
		duplicateState.Lock()
		duplicateState.seen = make(map[string]bool)
		duplicateState.Unlock()
		got := Filter(rules, tt.project, Event{Text: tt.text})
		if got.Drop != (tt.reason != "") || got.Reason != tt.reason {
			t.Errorf("Filter(%q, %q) = %#v", tt.project, tt.text, got)
		}
	}
}

func TestDroppedEventsDoNotPoisonDuplicateHistory(t *testing.T) {
	duplicateState.Lock()
	duplicateState.seen = make(map[string]bool)
	duplicateState.order = nil
	duplicateState.Unlock()
	text := "临时草稿"
	rules := []Rule{{Scope: "*", Text: "drop:临时"}}
	if got := Filter(rules, "", Event{Text: text}); got.Reason != "drop" {
		t.Fatalf("explicit drop = %#v", got)
	}
	if got := Filter(nil, "", Event{Text: text}); got.Drop {
		t.Fatalf("previously dropped event poisoned history: %#v", got)
	}
}

func TestDecisionJSONContainsNoPayload(t *testing.T) {
	data, err := json.Marshal(Filter(nil, "", Event{Text: "api_key=supersecret"}))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"drop":true,"reason":"sensitive"}` {
		t.Fatalf("decision JSON = %s", data)
	}
}

func TestProposePatchValidatesRequestAndCurrent(t *testing.T) {
	current := []Rule{{Scope: "*", Text: "旧规则"}, {Scope: "@project", Project: "v2mem", Text: "项目规则"}}
	request := `{"Add":[{"Scope":"*","Text":"新规则"}],"Remove":["* 旧规则"],"Replace":[{"From":"@project:v2mem 项目规则","To":"@project:v2mem 新项目规则"}]}`
	patch, err := ProposePatch(current, request)
	if err != nil {
		t.Fatal(err)
	}
	if len(patch.Add) != 1 || len(patch.Remove) != 1 || len(patch.Replace) != 1 || patch.Replace[0].To != "@project:v2mem 新项目规则" {
		t.Fatalf("patch = %#v", patch)
	}
	for _, request := range []string{
		`not json`, `{} {}`, `{} garbage`, `{"Unknown":[]}`, `{"Add":[{"Scope":"bad","Text":"x"}]}`,
		`{"Add":[{"Scope":"*","Text":"旧规则"}]}`,
		`{"Remove":["* 不存在"]}`, `{"Remove":["旧规则"]}`,
		`{"Replace":[{"From":"* 不存在","To":"* 新"}]}`,
		`{"Replace":[{"From":"* 旧规则","To":"* 旧规则"}]}`,
		`{"Add":[{"Scope":"*","Text":"x"},{"Scope":"*","Text":"x"}]}`,
		`{"Add":[{"Scope":"*","Text":"x"}],"Remove":["* 旧规则","* 旧规则"]}`,
		`{"Add":[{"Scope":"*","Text":"x"}],"Replace":[{"From":"* 旧规则","To":"* 旧规则"}]}`,
		`{"Replace":[{"From":"* 旧规则","To":"@project:v2mem 项目规则"}]}`,
		`{"Add":[{"Scope":"*","Text":"line\nbreak"}]}`,
	} {
		if _, err := ProposePatch(current, request); err == nil {
			t.Errorf("ProposePatch(%s) succeeded", request)
		}
	}
}

func TestApplyPatchBackupAndRoundTrip(t *testing.T) {
	path := fixture(t, "# v2mem-rules: 3\n* 旧规则\n@project:v2mem 项目规则\n")
	patch := Patch{
		Add:     []Rule{{Scope: "*", Text: "新规则"}},
		Remove:  []string{"* 旧规则"},
		Replace: []Replacement{{From: "@project:v2mem 项目规则", To: "@project:v2mem 新项目规则"}},
	}
	if err := ApplyPatch(path, patch); err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(path + ".bak")
	if err != nil || string(backup) != "# v2mem-rules: 3\n* 旧规则\n@project:v2mem 项目规则\n" {
		t.Fatalf("backup = %q, %v", backup, err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []Rule{{Scope: "*", Text: "新规则"}, {Scope: "@project", Project: "v2mem", Text: "新项目规则"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rules = %#v, want %#v", got, want)
	}
	if err := ApplyPatch(path, Patch{}); err != nil {
		t.Fatal(err)
	}
	latest, _ := os.ReadFile(path + ".bak")
	if string(latest) == string(backup) || !strings.Contains(string(latest), "新规则") {
		t.Fatalf("backup was not replaced: %q", latest)
	}
}

func TestApplyPatchFailurePreservesFileAndBackup(t *testing.T) {
	original := "# v2mem-rules: 3\n* 旧规则\n"
	path := fixture(t, original)
	if err := Backup(path); err != nil {
		t.Fatal(err)
	}
	backup, _ := os.ReadFile(path + ".bak")
	bad := []Patch{
		{Remove: []string{"* 不存在"}},
		{Add: []Rule{{Scope: "*", Text: "旧规则"}}},
		{Replace: []Replacement{{From: "* 不存在", To: "* 新"}}},
	}
	for _, patch := range bad {
		if err := ApplyPatch(path, patch); err == nil {
			t.Errorf("ApplyPatch(%#v) succeeded", patch)
		}
	}
	data, _ := os.ReadFile(path)
	gotBackup, _ := os.ReadFile(path + ".bak")
	if string(data) != original || !reflect.DeepEqual(gotBackup, backup) {
		t.Fatalf("failed patch changed file=%q backup=%q", data, gotBackup)
	}
	if err := ApplyPatch(fixture(t, "bad\n"), Patch{Add: []Rule{{Scope: "*", Text: "x"}}}); err == nil {
		t.Fatal("invalid existing file was overwritten")
	}
}

func TestBackupMissingAndPreservesPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.md")
	if err := Backup(path); err != nil {
		t.Fatalf("missing Backup = %v", err)
	}
	path = fixture(t, "# v2mem-rules: 3\n* 规则\n")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if err := Backup(path); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path + ".bak")
		if err != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("backup mode = %v, %v", info, err)
		}
	}
}

func TestInstallAndUpgradeNeverOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.md")
	report, err := Install(path)
	if err != nil || len(report.Added) != len(BuiltInRules()) {
		t.Fatalf("Install = %#v, %v", report, err)
	}
	original, _ := os.ReadFile(path)
	report, err = Install(path)
	if err != nil || report.NeedsMerge {
		t.Fatalf("second Install = %#v, %v", report, err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != string(original) {
		t.Fatal("Install overwrote existing rules")
	}
	if err := ApplyPatch(path, Patch{Add: []Rule{{Scope: "*", Text: "用户规则"}}}); err != nil {
		t.Fatal(err)
	}
	custom, _ := os.ReadFile(path)
	bundled := append(BuiltInRules(), Rule{Scope: "*", Text: "drop:新版本"})
	report, err = InstallWith(path, bundled)
	if err != nil || !report.NeedsMerge || len(report.Added) != 1 || report.Added[0].Text != "drop:新版本" {
		t.Fatalf("upgrade = %#v, %v", report, err)
	}
	data, _ = os.ReadFile(path)
	if string(data) != string(custom) {
		t.Fatal("upgrade modified rules file")
	}
}

func TestInstallMissingParentAndInvalidExisting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "rules.md")
	if _, err := Install(path); err != nil {
		t.Fatal(err)
	}
	bad := fixture(t, "not a header\n")
	if _, err := Install(bad); err == nil {
		t.Fatal("Install accepted invalid existing file")
	}
	if data, _ := os.ReadFile(bad); string(data) != "not a header\n" {
		t.Fatal("Install changed invalid existing file")
	}
}

func TestConcurrentPatchesDoNotLoseUpdates(t *testing.T) {
	path := fixture(t, "# v2mem-rules: 3\n")
	const count = 12
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			text := strings.Repeat("x", i+1)
			errs <- ApplyPatch(path, Patch{Add: []Rule{{Scope: "*", Text: text}}})
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := Load(path)
	if err != nil || len(got) != count {
		t.Fatalf("concurrent rules = %d, %v", len(got), err)
	}
}

func TestDuplicateHistoryIsScopedByProject(t *testing.T) {
	duplicateState.Lock()
	duplicateState.seen = make(map[string]bool)
	duplicateState.order = nil
	duplicateState.Unlock()
	text := "使用同一套规则"
	if got := Filter(nil, "one", Event{Text: text}); got.Drop {
		t.Fatalf("first event = %#v", got)
	}
	if got := Filter(nil, "two", Event{Text: text}); got.Drop {
		t.Fatalf("other project was treated as duplicate: %#v", got)
	}
	if got := Filter(nil, "one", Event{Text: text}); !got.Drop || got.Reason != "duplicate" {
		t.Fatalf("same-project duplicate = %#v", got)
	}
}

func TestDuplicateHistoryIsBounded(t *testing.T) {
	duplicateState.Lock()
	duplicateState.seen = make(map[string]bool)
	duplicateState.order = nil
	duplicateState.Unlock()
	for i := 0; i < maxDuplicateEvents+1; i++ {
		Filter(nil, "", Event{Text: "内容" + strconv.Itoa(i)})
	}
	if got := Filter(nil, "", Event{Text: "内容0"}); got.Drop {
		t.Fatalf("old event was still remembered: %#v", got)
	}
	if got := Filter(nil, "", Event{Text: "内容" + strconv.Itoa(maxDuplicateEvents)}); !got.Drop || got.Reason != "duplicate" {
		t.Fatalf("recent duplicate = %#v", got)
	}
}

func TestRuleValidation(t *testing.T) {
	for _, rule := range []Rule{
		{Scope: "bad", Text: "规则"},
		{Scope: "*", Project: "v2mem", Text: "规则"},
		{Scope: "@project", Project: "two words", Text: "规则"},
		{Scope: "@project", Project: "@v2mem", Text: "规则"},
		{Scope: "*"},
		{Scope: "*", Text: " 规则"},
		{Scope: "*", Text: "规则 "},
		{Scope: "*", Text: "规则\n第二行"},
		{Scope: "*", Text: string([]byte{0xff})},
		{Scope: "*", Text: "drop:  "},
	} {
		if err := validateRule(rule); err == nil {
			t.Errorf("validateRule(%#v) succeeded", rule)
		}
	}
}

func TestApplyPatchRejectsMalformedBatch(t *testing.T) {
	original := "# v2mem-rules: 3\n* 规则\n"
	for _, patch := range []Patch{
		{Add: []Rule{{Scope: "bad", Text: "新"}}},
		{Add: []Rule{{Scope: "*", Text: "规则"}}},
		{Remove: []string{"规则"}},
		{Replace: []Replacement{{From: "* 规则", To: "* 规则"}}},
	} {
		path := fixture(t, original)
		if err := ApplyPatch(path, patch); err == nil {
			t.Errorf("ApplyPatch(%#v) succeeded", patch)
		}
		if data, _ := os.ReadFile(path); string(data) != original {
			t.Fatalf("malformed patch changed file: %q", data)
		}
	}
}

func TestInstallRejectsInvalidBundledRulesAndLockFailure(t *testing.T) {
	if _, err := InstallWith(fixture(t, ""), []Rule{{Scope: "bad", Text: "x"}}); err == nil {
		t.Fatal("invalid bundled rule accepted")
	}
	parent := fixture(t, "not a directory")
	if _, err := Install(filepath.Join(parent, "rules.md")); err == nil {
		t.Fatal("Install with file as parent succeeded")
	}
}

func TestBackupLockFailure(t *testing.T) {
	parent := fixture(t, "not a directory")
	if err := Backup(filepath.Join(parent, "rules.md")); err == nil {
		t.Fatal("Backup with file as parent succeeded")
	}
}

func fixture(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rules.md")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
