package health

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// stateVersion 是 health-state.json 的格式版本。字段只会加，不会改语义。
const stateVersion = 1

// ProbeResult 是一次真实探测的结果。Source 是 CLI 名或 provider 名，
// ModelTag 保留归因标签；Error 由 Deep 截断并脱敏后写入。
type ProbeResult struct {
	Source     string `json:"source,omitempty"`
	ModelTag   string `json:"model_tag,omitempty"`
	Configured bool   `json:"configured"`
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
	MS         int64  `json:"ms,omitempty"`
}

// State 是 health-state.json 的完整内容：最近一次深检的报告与两次探测。
//
// Report 之所以内嵌而不是嵌套成 "report" 对象：这个文件是钩子、--json 与
// 复核脚本共用的契约，平铺的 checked_at / blocking / warnings / suggestions
// 与 spec 的例子逐字段一致，少一层嵌套就少一次解释。
type State struct {
	Version  int
	Report   Report
	Primary  ProbeResult
	Fallback ProbeResult
}

// stateWire 是落盘用的形状。单独定义而不是给 State 打 tag，是因为 State 的
// 字段语义（Report 内嵌）与 JSON 形状（平铺）本来就不一样，靠 tag 反而更绕。
type stateWire struct {
	Version     int         `json:"version"`
	CheckedAt   time.Time   `json:"checked_at"`
	Primary     ProbeResult `json:"primary"`
	Fallback    ProbeResult `json:"fallback"`
	Blocking    []Finding   `json:"blocking"`
	Warnings    []Finding   `json:"warnings"`
	Suggestions []string    `json:"suggestions"`
}

// MarshalJSON 输出契约形状；Stale 不落盘，因为它由 checked_at 与当前时间实时算出。
func (s State) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.wire())
}

// UnmarshalJSON 接受契约形状，并把 version 缺失（老文件）补成当前版本。
func (s *State) UnmarshalJSON(data []byte) error {
	var w stateWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*s = State{
		Version: w.Version,
		Report: Report{
			CheckedAt:   w.CheckedAt,
			Blocking:    w.Blocking,
			Warnings:    w.Warnings,
			Suggestions: w.Suggestions,
		},
		Primary:  w.Primary,
		Fallback: w.Fallback,
	}
	if s.Version == 0 {
		s.Version = stateVersion
	}
	return nil
}

func (s State) wire() stateWire {
	return stateWire{
		Version:     stateVersion,
		CheckedAt:   s.Report.CheckedAt.UTC().Truncate(time.Second),
		Primary:     s.Primary,
		Fallback:    s.Fallback,
		Blocking:    nonNil(s.Report.Blocking),
		Warnings:    nonNil(s.Report.Warnings),
		Suggestions: nonNilStrings(s.Report.Suggestions),
	}
}

// nonNil 保证空列表序列化成 []：钩子与 --json 的消费方不该为 null 写分支。
func nonNil(findings []Finding) []Finding {
	if findings == nil {
		return []Finding{}
	}
	return findings
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// LoadState 读最近一次深检状态。文件不存在返回 fs.ErrNotExist —— 首次运行是
// 正常态，调用方据此只报 deep_stale 提示；损坏的文件返回错误但仍是可用的
// 零值状态，快检据此降级，而不是崩溃。
func LoadState(path string) (State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return State{Version: stateVersion}, err
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return State{Version: stateVersion}, err
	}
	if st.Version == 0 {
		st.Version = stateVersion
	}
	return st, nil
}

// SaveState 原子写状态文件：同目录临时文件 + rename，权限 0600。
// 文件不含密钥（ProbeResult 只有来源、标签、错误与耗时），但仍是本机私有数据。
func SaveState(path string, st State) error {
	if st.Version == 0 {
		st.Version = stateVersion
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(append(data, '\n')); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempName, path)
}
