// Package rules loads rules.md, prefilters events, and applies validated patches.
package rules

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/v2camp/v2mem/internal/scrub"
)

const (
	formatVersion      = 3
	headerPrefix       = "# v2mem-rules: "
	maxDuplicateEvents = 4096
)

// Rule is one rendered rule. Scope is "*" for global rules or "@project" for
// project rules; Project is set only for the latter.
type Rule struct {
	Scope   string `json:"scope"`
	Project string `json:"project,omitempty"`
	Text    string `json:"text"`
}

// Event contains only the inputs needed by the deterministic prefilter.
type Event struct {
	Kind string `json:"kind,omitempty"`
	Text string `json:"text"`
}

// Decision is safe for aggregated metrics: it contains no event payload.
type Decision struct {
	Drop   bool   `json:"drop"`
	Reason string `json:"reason,omitempty"`
}

// Patch is a batch of complete-line rule changes.
type Patch struct {
	Add     []Rule        `json:"add,omitempty"`
	Remove  []string      `json:"remove,omitempty"`
	Replace []Replacement `json:"replace,omitempty"`
}

// Replacement changes one complete rendered rule line to another.
type Replacement struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// UpgradeReport describes missing bundled rules without changing the file.
type UpgradeReport struct {
	NeedsMerge bool   `json:"needs_merge"`
	Added      []Rule `json:"added,omitempty"`
}

var (
	projectPattern = regexp.MustCompile(`^[^\s@]+$`)
	processPattern = regexp.MustCompile(`(?i)^(tool call|tool result|progress:|正在(运行|执行|检查|读取|写入|分析|验证|处理|构建|编译|安装)|开始(运行|执行|检查|读取|写入|分析|验证|处理|构建|编译|安装)|(完成|执行|运行|检查|读取|写入|分析|验证|处理)(测试|工具|命令|文件|检索|搜索|构建|编译|安装|脚本|代码|补丁|索引|数据库)|running|starting|finished|executing|checking|reading|writing|analyzing)`)
	secretPattern  = regexp.MustCompile(`(?i)(password|passwd|secret|token|api[_-]?key|密码|密钥|令牌)\s*[:：=]`)
	duplicateState = struct {
		sync.Mutex
		seen  map[string]bool
		order []string
	}{seen: make(map[string]bool)}
)

// Load reads and validates a rules.md file.
func Load(path string) ([]Rule, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parse(data)
}

func parse(data []byte) ([]Rule, error) {
	if !utf8.Valid(data) || bytes.ContainsRune(data, '\r') {
		return nil, errors.New("rules document must be UTF-8 with LF line endings")
	}
	if len(data) == 0 {
		return nil, nil
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if !strings.HasPrefix(lines[0], headerPrefix) {
		return nil, errors.New("rules document must start with " + strconv.Quote(headerPrefix+"<version>"))
	}
	version, err := strconv.Atoi(strings.TrimPrefix(lines[0], headerPrefix))
	if err != nil || version != formatVersion {
		return nil, fmt.Errorf("unsupported rules version %q", strings.TrimPrefix(lines[0], headerPrefix))
	}
	var rules []Rule
	seen := make(map[string]bool)
	for i, line := range lines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		rule, err := parseRuleLine(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+2, err)
		}
		rendered := renderRule(rule)
		if seen[rendered] {
			return nil, fmt.Errorf("line %d: duplicate rule %q", i+2, rendered)
		}
		seen[rendered] = true
		rules = append(rules, rule)
	}
	return rules, nil
}

func parseRuleLine(line string) (Rule, error) {
	var rule Rule
	switch {
	case strings.HasPrefix(line, "* "):
		rule = Rule{Scope: "*", Text: strings.TrimPrefix(line, "* ")}
	case strings.HasPrefix(line, "@project:"):
		marker := strings.IndexByte(line, ' ')
		if marker < 0 {
			return Rule{}, errors.New("project rule must contain text")
		}
		rule = Rule{Scope: "@project", Project: strings.TrimPrefix(line[:marker], "@project:"), Text: line[marker+1:]}
	default:
		return Rule{}, fmt.Errorf("invalid rule marker in %q", line)
	}
	if err := validateRule(rule); err != nil {
		return Rule{}, err
	}
	return rule, nil
}

func validateRule(rule Rule) error {
	if rule.Scope != "*" && rule.Scope != "@project" {
		return fmt.Errorf("invalid rule scope %q", rule.Scope)
	}
	if rule.Scope == "*" && rule.Project != "" {
		return errors.New("global rule must not have a project")
	}
	if rule.Scope == "@project" && !projectPattern.MatchString(rule.Project) {
		return fmt.Errorf("invalid project %q", rule.Project)
	}
	if rule.Text == "" || !utf8.ValidString(rule.Text) || strings.TrimSpace(rule.Text) != rule.Text || strings.ContainsAny(rule.Text, "\r\n") {
		return errors.New("rule text must be nonempty, single-line, trimmed UTF-8")
	}
	if strings.HasPrefix(rule.Text, "drop:") && strings.TrimSpace(strings.TrimPrefix(rule.Text, "drop:")) == "" {
		return errors.New("drop rule must contain a literal substring")
	}
	return nil
}

func renderRule(rule Rule) string {
	if rule.Scope == "*" {
		return "* " + rule.Text
	}
	return "@project:" + rule.Project + " " + rule.Text
}

// BuiltInRules returns the bundled natural-language prompt rules. Deterministic
// prefilter classifiers are built into Filter and do not require file entries.
func BuiltInRules() []Rule {
	return []Rule{
		{Scope: "*", Text: "不要记录进度汇报和一次性状态"},
		{Scope: "*", Text: "密钥、Token、密码不得进入记忆"},
	}
}

// Install initializes a missing file with bundled rules and reports missing
// bundled rules in an existing file. Existing content is never overwritten.
func Install(path string) (UpgradeReport, error) {
	return InstallWith(path, BuiltInRules())
}

// InstallWith is Install with an explicit set of bundled rules.
func InstallWith(path string, bundled []Rule) (UpgradeReport, error) {
	for _, rule := range bundled {
		if err := validateRule(rule); err != nil {
			return UpgradeReport{}, fmt.Errorf("invalid bundled rule: %w", err)
		}
	}
	unlock, err := lockDocument(path)
	if err != nil {
		return UpgradeReport{}, err
	}
	defer unlock()
	current, err := Load(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err := writeAtomicLocked(path, render(bundled)); err != nil {
			return UpgradeReport{}, err
		}
		return UpgradeReport{Added: append([]Rule(nil), bundled...)}, nil
	}
	if err != nil {
		return UpgradeReport{}, err
	}
	report := UpgradeReport{}
	present := make(map[string]bool, len(current))
	for _, rule := range current {
		present[renderRule(rule)] = true
	}
	for _, rule := range bundled {
		if !present[renderRule(rule)] {
			report.Added = append(report.Added, rule)
		}
	}
	report.NeedsMerge = len(report.Added) > 0
	return report, nil
}

// Filter applies built-in classifiers and scoped literal drop: rules. Ordinary
// natural-language rules are deliberately left to the LLM prompt. Duplicate
// history is process-local and bounded to the most recent maxDuplicateEvents.
func Filter(rules []Rule, project string, event Event) Decision {
	text := strings.TrimSpace(event.Text)
	if strings.EqualFold(event.Kind, "process") || processPattern.MatchString(text) {
		return Decision{Drop: true, Reason: "process"}
	}
	if scrub.Text(text) != text || secretPattern.MatchString(text) {
		return Decision{Drop: true, Reason: "sensitive"}
	}
	if text == "" || lowValue(text) {
		return Decision{Drop: true, Reason: "low_value"}
	}
	for _, rule := range rules {
		if rule.Scope != "*" && (rule.Scope != "@project" || rule.Project != project) {
			continue
		}
		if strings.HasPrefix(rule.Text, "drop:") && strings.Contains(strings.ToLower(text), strings.ToLower(strings.TrimPrefix(rule.Text, "drop:"))) {
			return Decision{Drop: true, Reason: "drop"}
		}
	}
	duplicateState.Lock()
	normalized := project + "\x00" + strings.ToLower(strings.Join(strings.Fields(text), " "))
	duplicate := duplicateState.seen[normalized]
	if !duplicate {
		if len(duplicateState.order) >= maxDuplicateEvents {
			delete(duplicateState.seen, duplicateState.order[0])
			duplicateState.order = duplicateState.order[1:]
		}
		duplicateState.seen[normalized] = true
		duplicateState.order = append(duplicateState.order, normalized)
	}
	duplicateState.Unlock()
	if duplicate {
		return Decision{Drop: true, Reason: "duplicate"}
	}
	return Decision{}
}

func lowValue(text string) bool {
	switch strings.ToLower(strings.TrimSuffix(text, "。")) {
	case "好", "好的", "谢谢", "感谢", "继续", "收到", "嗯", "是的", "不是", "明白了", "这次先这样", "本次到此结束", "暂时没有其他问题", "ok", "okay", "yes", "no", "thanks", "thank you":
		return true
	}
	return false
}

// ProposePatch validates a JSON-encoded Patch against a fresh rules snapshot.
// Model generation is intentionally the caller's responsibility.
func ProposePatch(current []Rule, request string) (Patch, error) {
	var patch Patch
	decoder := json.NewDecoder(strings.NewReader(request))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&patch); err != nil {
		return Patch{}, fmt.Errorf("invalid patch JSON: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil {
		return Patch{}, errors.New("patch request must contain one JSON value")
	} else if !errors.Is(err, io.EOF) {
		return Patch{}, fmt.Errorf("invalid trailing patch JSON: %w", err)
	}
	if err := validatePatch(current, patch); err != nil {
		return Patch{}, err
	}
	return patch, nil
}

func validatePatch(current []Rule, patch Patch) error {
	if err := validateRules(current); err != nil {
		return fmt.Errorf("invalid current rules: %w", err)
	}
	targets := make(map[string]bool)
	for _, rule := range patch.Add {
		if err := validateRule(rule); err != nil {
			return fmt.Errorf("invalid added rule: %w", err)
		}
		line := renderRule(rule)
		if targets[line] {
			return fmt.Errorf("duplicate patch target %q", line)
		}
		targets[line] = true
	}
	for _, line := range patch.Remove {
		rule, err := parseRuleLine(line)
		if err != nil || renderRule(rule) != line {
			return fmt.Errorf("invalid removed rule line %q", line)
		}
		if targets[line] {
			return fmt.Errorf("duplicate patch target %q", line)
		}
		targets[line] = true
	}
	for _, replacement := range patch.Replace {
		from, err := parseRuleLine(replacement.From)
		if err != nil || renderRule(from) != replacement.From {
			return fmt.Errorf("invalid replacement source %q", replacement.From)
		}
		to, err := parseRuleLine(replacement.To)
		if err != nil || renderRule(to) != replacement.To {
			return fmt.Errorf("invalid replacement target %q", replacement.To)
		}
		if replacement.From == replacement.To {
			return fmt.Errorf("replacement source and target are identical: %q", replacement.From)
		}
		if targets[replacement.From] || targets[replacement.To] {
			return fmt.Errorf("conflicting patch target %q", replacement.From)
		}
		targets[replacement.From], targets[replacement.To] = true, true
	}
	_, err := applyRules(current, patch)
	return err
}

func validateRules(rules []Rule) error {
	seen := make(map[string]bool, len(rules))
	for _, rule := range rules {
		if err := validateRule(rule); err != nil {
			return err
		}
		line := renderRule(rule)
		if seen[line] {
			return fmt.Errorf("duplicate rule %q", line)
		}
		seen[line] = true
	}
	return nil
}

func applyRules(current []Rule, patch Patch) ([]Rule, error) {
	existing := make(map[string]bool, len(current))
	for _, rule := range current {
		existing[renderRule(rule)] = true
	}
	for _, line := range patch.Remove {
		if !existing[line] {
			return nil, fmt.Errorf("removed rule does not exist: %q", line)
		}
	}
	for _, replacement := range patch.Replace {
		if !existing[replacement.From] {
			return nil, fmt.Errorf("replacement source does not exist: %q", replacement.From)
		}
	}
	removed := make(map[string]bool, len(patch.Remove))
	for _, line := range patch.Remove {
		removed[line] = true
	}
	replacements := make(map[string]string, len(patch.Replace))
	for _, replacement := range patch.Replace {
		replacements[replacement.From] = replacement.To
	}
	next := make([]Rule, 0, len(current)+len(patch.Add))
	present := make(map[string]bool, len(current)+len(patch.Add))
	addLine := func(rule Rule) error {
		line := renderRule(rule)
		if present[line] {
			return fmt.Errorf("patch would create duplicate rule %q", line)
		}
		present[line] = true
		next = append(next, rule)
		return nil
	}
	for _, rule := range current {
		line := renderRule(rule)
		if removed[line] {
			continue
		}
		if to, ok := replacements[line]; ok {
			rule, _ = parseRuleLine(to)
		}
		if err := addLine(rule); err != nil {
			return nil, err
		}
	}
	for _, rule := range patch.Add {
		if err := addLine(rule); err != nil {
			return nil, err
		}
	}
	return next, nil
}

// ApplyPatch validates the whole batch against the file while holding the
// single-writer lock, saves the latest backup, and atomically replaces it.
func ApplyPatch(path string, patch Patch) error {
	unlock, err := lockDocument(path)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := Load(path)
	if errors.Is(err, fs.ErrNotExist) {
		current = nil
	} else if err != nil {
		return err
	}
	if err := validatePatch(current, patch); err != nil {
		return err
	}
	next, err := applyRules(current, patch)
	if err != nil {
		return err
	}
	if err := backupLocked(path); err != nil {
		return err
	}
	return writeAtomicLocked(path, render(next))
}

func render(rules []Rule) []byte {
	groups := make(map[string][]Rule)
	for _, rule := range rules {
		groups[rule.Scope+"\x00"+rule.Project] = append(groups[rule.Scope+"\x00"+rule.Project], rule)
	}
	names := make([]string, 0, len(groups))
	for name := range groups {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		iGlobal := strings.HasPrefix(names[i], "*\x00")
		jGlobal := strings.HasPrefix(names[j], "*\x00")
		if iGlobal != jGlobal {
			return iGlobal
		}
		return names[i] < names[j]
	})
	var b strings.Builder
	b.WriteString(headerPrefix + strconv.Itoa(formatVersion) + "\n")
	for _, name := range names {
		for _, rule := range groups[name] {
			b.WriteString(renderRule(rule))
			b.WriteByte('\n')
		}
	}
	return []byte(b.String())
}

// Backup copies the latest file bytes to path+".bak" using an atomic replace.
// A missing source is a no-op so first-time installation can share the path.
func Backup(path string) error {
	unlock, err := lockDocument(path)
	if err != nil {
		return err
	}
	defer unlock()
	return backupLocked(path)
}

func backupLocked(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	mode := fs.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeAtomic(path+".bak", mode, data)
}

func writeAtomicLocked(path string, data []byte) error {
	mode := fs.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeAtomic(path, mode, data)
}

func writeAtomic(path string, mode fs.FileMode, data []byte) error {
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if err := temp.Chmod(mode); err != nil {
		return err
	}
	if _, err := temp.Write(data); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return err
	}
	return syncDirectory(dir)
}
