package main

// 周期关闭触发（Task 6）：Stop / SessionEnd 末尾按 24h 冷却拉起
// `mem maintain --stage=close`，只写周期文件，不删除中间数据（删除属 Task 7）。
//
// 三条硬约束（与 judge 触发同口径）：
//   - 只挂写侧事件：读路径（SessionStart / PromptSubmit）不执行关闭；
//   - 钩子不等待：detach 子进程，失败只写 stderr，绝不阻断宿主；
//   - spawn 成功后才写冷却：一次 fork/exec 失败不该占掉 24h 窗口。
//
// 调度状态放 `~/.v2mem/close-state.json`，不写库：它回答「上次何时拉起」，
// 不是记忆，不该被同步、备份或 gc 牵动。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/v2camp/v2mem/internal/harness"
)

const (
	// closeDefaultCooldownH 是周期关闭的拉起冷却：Stop 一个会话会来很多次，
	// 没有冷却等于每轮都重写同名周期文件。
	closeDefaultCooldownH = 24
	closeStateFile        = "close-state.json"
)

// closeState 只存「上次成功拉起的时间」。
type closeState struct {
	TS int64 `json:"ts"`
}

var startCloseProc = defaultStartClose

// closeProcArgs 是周期关闭的固定 argv：只写周期文件，不删除。
func closeProcArgs() []string {
	return []string{"maintain", "--stage=close"}
}

func defaultStartClose(db string) error {
	return startMemProc(db, closeProcArgs())
}

// maybeSpawnClose 在写侧事件末尾按冷却拉起周期关闭。所有失败都静默（只写 stderr）。
func maybeSpawnClose(db string, event harness.Event) {
	// 事件判定必须最先：读路径连状态文件都不该读。
	if event != harness.EventStop && event != harness.EventSessionEnd {
		return
	}
	// 唯一总闸：自动化关掉时不再拉起任何后台写作业。
	if automationDisabled() {
		return
	}
	path := closeStatePath()
	now := time.Now().Unix()
	if !shouldSpawnClose(readCloseState(path), now, closeDefaultCooldownH*time.Hour) {
		return
	}
	if err := startCloseProc(db); err != nil {
		fmt.Fprintln(os.Stderr, "v2mem hook: 拉起周期关闭失败，已放过:", err)
		return
	}
	// 拉起成功后才占冷却窗口；写状态失败仍只记 stderr（宁可下次多跑一次）。
	if err := writeCloseState(path, now); err != nil {
		fmt.Fprintln(os.Stderr, "v2mem hook: 周期关闭写状态失败，已放过:", err)
	}
}

// shouldSpawnClose 是触发判据本身，抽成纯函数才可测。
// last==0 表示从未跑过，视为已过冷却。
func shouldSpawnClose(last, now int64, cooldown time.Duration) bool {
	if last <= 0 {
		return true
	}
	return now-last >= int64(cooldown.Seconds())
}

func closeStatePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return closeStateFile
	}
	return filepath.Join(home, ".v2mem", closeStateFile)
}

func readCloseState(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var s closeState
	if json.Unmarshal(b, &s) != nil {
		return 0
	}
	return s.TS
}

func writeCloseState(path string, ts int64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, _ := json.Marshal(closeState{TS: ts})
	return os.WriteFile(path, b, 0o644)
}
