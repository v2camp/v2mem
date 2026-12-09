package memory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	testID1 = "mem_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	testID2 = "mem_01ARZ3NDEKTSV4RRFFQ69G5FAW"
	testID3 = "mem_01ARZ3NDEKTSV4RRFFQ69G5FAX"
)

func TestParseSectionsEntriesAndWithdrawn(t *testing.T) {
	path := writeFixture(t, `# @global

## 2026-12-05 · `+testID1+`
全局记忆

## 2026-12-04 · `+testID2+` · withdrawn

# @project:v2mem

## 2026-12-03 · `+testID3+`
项目记忆
`)
	doc, err := Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Entries) != 3 {
		t.Fatalf("got %d entries: %#v", len(doc.Entries), doc.Entries)
	}
	if got := doc.Entries[0]; got != (Entry{ID: testID1, Project: "global", Date: "2026-12-05", Content: "全局记忆"}) {
		t.Fatalf("global entry = %#v", got)
	}
	if got := doc.Entries[1]; got.Status != "withdrawn" || got.Content != "" {
		t.Fatalf("tombstone = %#v", got)
	}
	if doc.Entries[2].Project != "v2mem" || doc.Entries[2].Content != "项目记忆" {
		t.Fatalf("project entry = %#v", doc.Entries[2])
	}
}

func TestParseEmptyAndMissing(t *testing.T) {
	path := writeFixture(t, "")
	doc, err := Parse(path)
	if err != nil || len(doc.Entries) != 0 {
		t.Fatalf("empty Parse = %#v, %v", doc, err)
	}
	if _, err := Parse(filepath.Join(t.TempDir(), "missing.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing error = %v", err)
	}
}

func TestParseRejectsNonCanonicalInput(t *testing.T) {
	tests := map[string]string{
		"unknown heading":             "# @other\n\n## 2026-12-05 · " + testID1 + "\n正文\n",
		"leading blank":               "\n# @global\n",
		"CRLF":                        "# @global\r\n",
		"invalid UTF-8":               string([]byte{0xff}),
		"bad project":                 "# @project:\n",
		"reserved project":            "# @project:global\n",
		"prefixed project":            "# @project:@global\n",
		"space in project":            "# @project:two words\n",
		"duplicate section":           "# @global\n\n# @global\n",
		"entry no section":            "## 2026-12-05 · " + testID1 + "\n正文\n",
		"entry after global heading":  "# @global\n## 2026-12-05 · " + testID1 + "\n正文\n",
		"entry after project heading": "# @global\n\n# @project:v2mem\n## 2026-12-05 · " + testID1 + "\n正文\n",
		"bad heading":                 "# @global\n\n### 2026-12-05 · " + testID1 + "\n正文\n",
		"bad date":                    "# @global\n\n## 2026-02-30 · " + testID1 + "\n正文\n",
		"bad date format":             "# @global\n\n## 2026-2-05 · " + testID1 + "\n正文\n",
		"bad ID":                      "# @global\n\n## 2026-12-05 · mem_nope\n正文\n",
		"unknown status":              "# @global\n\n## 2026-12-05 · " + testID1 + " · deleted\n正文\n",
		"empty content":               "# @global\n\n## 2026-12-05 · " + testID1 + "\n",
		"content with space":          "# @global\n\n## 2026-12-05 · " + testID1 + "\n 正文\n",
		"multiline content":           "# @global\n\n## 2026-12-05 · " + testID1 + "\n第一行\n第二行\n",
		"extra text":                  "# @global\n\n注释\n",
		"duplicate ID":                "# @global\n\n## 2026-12-05 · " + testID1 + "\n一\n\n## 2026-12-05 · " + testID1 + "\n二\n",
		"overlong content":            "# @global\n\n## 2026-12-05 · " + testID1 + "\n" + strings.Repeat("字", 31) + "\n",
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			path := writeFixture(t, input)
			if _, err := Parse(path); err == nil {
				t.Fatal("Parse succeeded, want error")
			}
		})
	}
}

func TestValidateContentUnicodeBoundary(t *testing.T) {
	for _, content := range []string{strings.Repeat("a", 30), strings.Repeat("字", 30), strings.Repeat("🙂", 30), strings.Repeat("，", 30)} {
		if err := ValidateContent(content); err != nil {
			t.Errorf("ValidateContent(%q) = %v", content, err)
		}
	}
	for _, content := range []string{"", strings.Repeat("a", 31), strings.Repeat("字", 31), strings.Repeat("🙂", 31), "第一行\n第二行", "回车\r", string([]byte{0xff})} {
		if err := ValidateContent(content); err == nil {
			t.Errorf("ValidateContent(%q) succeeded", content)
		}
	}
}

func TestRenderCanonicalAndRoundTrip(t *testing.T) {
	doc := Document{Entries: []Entry{
		{ID: testID3, Project: "zeta", Date: "2026-12-05", Content: "项目"},
		{ID: testID2, Project: "global", Date: "2026-12-04", Status: "withdrawn"},
		{ID: testID1, Project: "global", Date: "2026-12-05", Content: "全局"},
	}}
	data, err := Render(doc)
	if err != nil {
		t.Fatal(err)
	}
	want := "# @global\n\n## 2026-12-04 · " + testID2 + " · withdrawn\n\n## 2026-12-05 · " + testID1 + "\n全局\n\n# @project:zeta\n\n## 2026-12-05 · " + testID3 + "\n项目\n"
	if string(data) != want {
		t.Fatalf("Render:\n%s\nwant:\n%s", data, want)
	}
	path := writeFixture(t, string(data))
	got, err := Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != len(doc.Entries) {
		t.Fatalf("round trip entries = %#v", got.Entries)
	}
	byID := make(map[string]Entry, len(doc.Entries))
	for _, entry := range got.Entries {
		byID[entry.ID] = entry
	}
	for _, want := range doc.Entries {
		got := byID[want.ID]
		if got.ID != want.ID || got.Project != want.Project || got.Date != want.Date || got.Content != want.Content || got.Status != want.Status {
			t.Fatalf("round trip entry = %#v, want %#v", got, want)
		}
	}
}

func TestRenderRejectsInvalidDocument(t *testing.T) {
	valid := Entry{ID: testID1, Project: "global", Date: "2026-12-05", Content: "正文"}
	withContent := valid
	withContent.Status = "withdrawn"
	badStatus := valid
	badStatus.Status = "deleted"
	badDate := valid
	badDate.Date = "2026-02-30"
	for _, entry := range []Entry{
		{ID: "bad", Project: "global", Date: valid.Date, Content: "正文"},
		{ID: valid.ID, Project: "@global", Date: valid.Date, Content: "正文"},
		withContent,
		badStatus,
		badDate,
		{ID: valid.ID, Project: "global", Date: valid.Date, Content: strings.Repeat("字", 31)},
	} {
		if _, err := Render(Document{Entries: []Entry{entry}}); err == nil {
			t.Errorf("Render(%#v) succeeded", entry)
		}
	}
	if _, err := Render(Document{Entries: []Entry{valid, valid}}); err == nil {
		t.Fatal("duplicate IDs rendered successfully")
	}
	if data, err := Render(Document{}); err != nil || len(data) != 0 {
		t.Fatalf("empty Render = %q, %v", data, err)
	}
}

func TestContentSurroundingWhitespaceIsRejectedEverywhere(t *testing.T) {
	for _, content := range []string{" 正文", "正文 ", "\t正文", "正文\u3000"} {
		t.Run(fmt.Sprintf("%q", content), func(t *testing.T) {
			doc := Document{Entries: []Entry{{ID: testID1, Project: "global", Date: "2026-12-05", Content: content}}}
			if err := ValidateContent(content); err == nil {
				t.Error("ValidateContent succeeded, want surrounding-whitespace error")
			}
			if _, err := Render(doc); err == nil {
				t.Error("Render succeeded, want surrounding-whitespace error")
			}
			path := writeFixture(t, "# @global\n\n## 2026-12-05 · "+testID1+"\n原文\n")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteAtomic(path, doc); err == nil {
				t.Error("WriteAtomic succeeded, want surrounding-whitespace error")
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Fatalf("invalid content changed original: %q -> %q", before, after)
			}
		})
	}
}

func TestWriteAtomicCreatesReplacesAndCleansTemps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store", "memory.md")
	doc := Document{Entries: []Entry{{ID: testID1, Project: "global", Date: "2026-12-05", Content: "旧"}}}
	if err := WriteAtomic(path, doc); err != nil {
		t.Fatal(err)
	}
	doc.Entries[0].Content = "新"
	if err := WriteAtomic(path, doc); err != nil {
		t.Fatal(err)
	}
	got, err := Parse(path)
	if err != nil || got.Entries[0].Content != "新" {
		t.Fatalf("Parse after replace = %#v, %v", got, err)
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".memory.md.tmp-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("temporary files = %v, %v", matches, err)
	}
	if err := WriteAtomic(path, Document{Entries: []Entry{{ID: testID1, Project: "global", Date: "2026-12-05", Content: strings.Repeat("字", 31)}}}); err == nil {
		t.Fatal("invalid write succeeded")
	}
	got, err = Parse(path)
	if err != nil || got.Entries[0].Content != "新" {
		t.Fatalf("invalid write changed original: %#v, %v", got, err)
	}
}

func TestWriteAtomicParseFailurePreservesOriginal(t *testing.T) {
	for _, apply := range []string{"patch", "write"} {
		t.Run(apply, func(t *testing.T) {
			path := writeFixture(t, "# unknown\n")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			doc := Document{Entries: []Entry{{ID: testID1, Project: "global", Date: "2026-12-05", Content: "新"}}}
			if apply == "patch" {
				_, err = ApplyPatch(path, Patch{Upsert: doc.Entries})
			} else {
				err = WriteAtomic(path, doc)
			}
			if err == nil {
				t.Fatal("write succeeded on malformed file")
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Fatalf("original changed: %q -> %q", before, after)
			}
		})
	}
}

func TestApplyPatchUpsertAndDelete(t *testing.T) {
	path := writeFixture(t, "# @global\n\n## 2026-12-05 · "+testID1+"\n旧内容\n")
	doc, err := ApplyPatch(path, Patch{
		Upsert: []Entry{
			{ID: testID1, Project: "global", Date: "2026-12-05", Content: "新内容"},
			{ID: testID2, Project: "v2mem", Date: "2026-12-05", Content: "新增"},
		},
		Delete: []string{testID1},
	})
	if err == nil {
		t.Fatal("conflicting patch succeeded")
	}
	doc, err = ApplyPatch(path, Patch{
		Upsert: []Entry{{ID: testID1, Project: "global", Date: "2026-12-05", Content: "新内容"}},
		Delete: []string{testID2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Entries) != 1 || doc.Entries[0].Content != "新内容" {
		t.Fatalf("patched doc = %#v", doc)
	}
	if _, err := ApplyPatch(path, Patch{Delete: []string{testID1}}); err != nil {
		t.Fatal(err)
	}
	doc, err = Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Entries) != 1 || doc.Entries[0].Status != "withdrawn" || doc.Entries[0].Content != "" {
		t.Fatalf("delete did not leave tombstone: %#v", doc)
	}
}

func TestApplyPatchCreatesMissingAndRejectsInvalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.md")
	entry := Entry{ID: testID1, Project: "global", Date: "2026-12-05", Content: "正文"}
	if _, err := ApplyPatch(path, Patch{Upsert: []Entry{entry}}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	for _, patch := range []Patch{
		{Delete: []string{"bad"}},
		{Upsert: []Entry{entry, entry}},
		{Upsert: []Entry{{ID: "bad", Project: "global", Date: "2026-12-05", Content: "正文"}}},
	} {
		if _, err := ApplyPatch(path, patch); err == nil {
			t.Errorf("ApplyPatch(%#v) succeeded", patch)
		}
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("invalid patch changed file")
	}
}

func TestWriteAtomicConcurrentUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.md")
	const count = 12
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("mem_%026d", i+1)
			_, err := ApplyPatch(path, Patch{Upsert: []Entry{{ID: id, Project: "global", Date: "2026-12-05", Content: "并发"}}})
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
	doc, err := Parse(path)
	if err != nil || len(doc.Entries) != count {
		t.Fatalf("concurrent result has %d entries, want %d: %#v, %v", len(doc.Entries), count, doc, err)
	}
}

func TestWriteAtomicErrorsDoNotReplaceOriginal(t *testing.T) {
	dir := t.TempDir()
	blocked := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteAtomic(filepath.Join(blocked, "memory.md"), Document{}); err == nil {
		t.Fatal("write through non-directory succeeded")
	}
	path := filepath.Join(dir, "target")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteAtomic(path, Document{}); err == nil {
		t.Fatal("replacement of directory succeeded")
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".target.tmp-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("temporary files after failure = %v, %v", matches, err)
	}
}

func writeFixture(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "memory.md")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNewIDCanonicalAndUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id, err := NewID()
		if err != nil {
			t.Fatal(err)
		}
		if !idPattern.MatchString(id) || seen[id] {
			t.Fatalf("invalid or duplicate ID %q", id)
		}
		seen[id] = true
	}
}

func TestWriteAtomicRejectsDirectoryAndApplyPatchRejectsBadEntry(t *testing.T) {
	if err := WriteAtomic(t.TempDir(), Document{}); err == nil {
		t.Fatal("directory target must fail")
	}
	path := filepath.Join(t.TempDir(), "memory.md")
	if _, err := ApplyPatch(path, Patch{Upsert: []Entry{{ID: "bad", Project: "demo", Date: "2026-12-05", Content: "x"}}}); err == nil {
		t.Fatal("invalid entry must fail")
	}
}

func TestListEvictionRejectsCorruptJSONL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eviction.jsonl")
	if err := os.WriteFile(path, []byte("{bad}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ListEviction(path, EvictionFilter{}); err == nil {
		t.Fatal("corrupt eviction must fail")
	}
}

func TestParseAllowsSingleTrailingBlankAfterLastEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.md")
	body := "# @global\n\n## 2026-12-05 · mem_01ARZ3NDEKTSV4RRFFQ69G5FAV\n最后一条\n\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := Parse(path)
	if err != nil || len(doc.Entries) != 1 {
		t.Fatalf("doc=%+v err=%v", doc, err)
	}
}

func TestApplyPatchLockFailure(t *testing.T) {
	if _, err := ApplyPatch("/dev/null/memory.md", Patch{}); err == nil {
		t.Fatal("unwritable lock path must fail")
	}
}
