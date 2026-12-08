package health

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func sampleState() State {
	checked := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	return State{
		Version: 1,
		Report: Report{
			CheckedAt:   checked,
			Blocking:    []Finding{{Code: "model_unusable", Detail: "primary 与 fallback 均失败", Suggestion: "终端运行 codebuddy 后 /login"}},
			Warnings:    []Finding{{Code: "no_fallback", Detail: "未配置 API fallback"}},
			Suggestions: []string{"终端运行 codebuddy 后 /login"},
		},
		Primary:  ProbeResult{Source: "codebuddy", ModelTag: "codebuddy@2.188.0+tpl2", Configured: true, Error: "Authentication required", MS: 3000},
		Fallback: ProbeResult{Source: "deepseek", Configured: true, OK: true, MS: 900},
	}
}

func TestStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "health-state.json")
	want := sampleState()
	if err := SaveState(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("state = %+v, want %+v", got, want)
	}
}

func TestLoadStateMissingIsNotAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "health-state.json")
	got, err := LoadState(path)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want fs.ErrNotExist", err)
	}
	if got.Version != 1 || !got.Report.CheckedAt.IsZero() {
		t.Fatalf("state = %+v", got)
	}
}

func TestLoadStateMalformedStillReturnsVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "health-state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState(path)
	if err == nil {
		t.Fatal("want a parse error")
	}
	if got.Version != 1 {
		t.Fatalf("version = %d", got.Version)
	}
}

func TestLoadStateFillsVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "health-state.json")
	body := `{"checked_at":"2026-12-08T03:00:00Z","primary":{"ok":true}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 || !got.Primary.OK || got.Report.CheckedAt.IsZero() {
		t.Fatalf("state = %+v", got)
	}
}

// The file is a public contract (hooks, --json, reviewers): exactly these keys,
// no secrets, no internal-only fields.
func TestSaveStateJSONShape(t *testing.T) {
	path := filepath.Join(t.TempDir(), "health-state.json")
	if err := SaveState(path, sampleState()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"version": true, "checked_at": true, "primary": true,
		"fallback": true, "blocking": true, "warnings": true, "suggestions": true,
	}
	for key := range raw {
		if !want[key] {
			t.Fatalf("unexpected key %q in %s", key, data)
		}
	}
	for key := range want {
		if _, ok := raw[key]; !ok {
			t.Fatalf("missing key %q in %s", key, data)
		}
	}
	for _, secret := range []string{"api_key", "sk-", "stale", "duration_ms"} {
		if contains(string(data), secret) {
			t.Fatalf("%q leaked into %s", secret, data)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("perm = %o", perm)
	}
}

func TestSaveStateEmptyListsAreArrays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "health-state.json")
	if err := SaveState(path, State{Version: 1, Report: Report{CheckedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"blocking", "warnings", "suggestions"} {
		if string(raw[key]) != "[]" {
			t.Fatalf("%s = %s, want []", key, raw[key])
		}
	}
}

func TestSaveStateOverwritesAtomically(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "health-state.json")
	if err := SaveState(path, sampleState()); err != nil {
		t.Fatal(err)
	}
	next := sampleState()
	next.Report.Warnings = nil
	next.Primary.OK = true
	if err := SaveState(path, next); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Primary.OK || len(got.Report.Warnings) != 0 {
		t.Fatalf("state = %+v", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %d entries", len(entries))
	}
}

func contains(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}

func TestSaveStateErrorWhenDirIsAFile(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "blocker")
	if err := os.WriteFile(parent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveState(filepath.Join(parent, "health-state.json"), sampleState()); err == nil {
		t.Fatal("want error when the parent cannot be created")
	}
}

func TestLoadStateReadError(t *testing.T) {
	dir := t.TempDir()
	got, err := LoadState(dir)
	if err == nil {
		t.Fatal("want error reading a directory")
	}
	if got.Version != 1 {
		t.Fatalf("version = %d", got.Version)
	}
}

func TestSaveStateRenameFailsWhenTargetIsDir(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "health-state.json")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SaveState(target, sampleState()); err == nil {
		t.Fatal("want error replacing a directory")
	}
}
