package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/v2camp/v2mem/internal/store"
)

// mem eval distill 必须是 R12 的权威源视图：读 distill_runs，而不是 audit.jsonl。
// 2026-11-29 的误报正是「自动 maintain 不写审计、判据只读审计」造成的。
func TestEvalDistillJSONReadsDistillRuns(t *testing.T) {
	db := testDB(t)
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("打开测试库: %v", err)
	}
	now := time.Now().Unix()
	if _, err := st.DB().Exec(`INSERT INTO distill_runs(
		id, session_id, provider, status, error, cand_count, started_at, finished_at,
		window_key, bundle_id, executor, model, model_version, prompt_version,
		schema_version, generated_count, valid_count, invalid_count, duplicate_count,
		attempt, source_fingerprint)
		VALUES('run-a','s','rules','noop','',0,?,?,'','bnd-a','rules','','','',0,0,0,0,0,0,'')`,
		now, now); err != nil {
		t.Fatalf("插入 noop 运行账: %v", err)
	}
	if _, err := st.DB().Exec(`INSERT INTO distill_runs(
		id, session_id, provider, status, error, cand_count, started_at, finished_at,
		window_key, bundle_id, executor, model, model_version, prompt_version,
		schema_version, generated_count, valid_count, invalid_count, duplicate_count,
		attempt, source_fingerprint)
		VALUES('run-b','s','rules','ok','',1,?,?,'','bnd-b','rules','','','',0,1,1,0,0,0,'')`,
		now, now); err != nil {
		t.Fatalf("插入 ok 运行账: %v", err)
	}
	st.Close()

	out, err := captureStdout(t, func() error {
		return cmdEvalDistill([]string{"--db", db, "--since", "1h", "--json"})
	})
	if err != nil {
		t.Fatalf("cmdEvalDistill: %v", err)
	}

	var got struct {
		Source  string `json:"source"`
		Summary struct {
			Total int `json:"total"`
			OK    int `json:"ok"`
			Noop  int `json:"noop"`
			Fail  int `json:"fail"`
			Rules int `json:"rules"`
		} `json:"summary"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("输出不是 JSON: %v\n%s", err, out)
	}
	if got.Source != "distill_runs" {
		t.Errorf("source = %q，期望 distill_runs", got.Source)
	}
	if got.Summary.Total != 2 || got.Summary.OK != 1 || got.Summary.Noop != 1 ||
		got.Summary.Fail != 0 || got.Summary.Rules != 2 {
		t.Errorf("summary 不符: %+v", got.Summary)
	}
}

func TestEvalDistillRejectsBadSince(t *testing.T) {
	err := cmdEvalDistill([]string{"--since", "0h"})
	if err == nil || !strings.Contains(err.Error(), "非法 --since") {
		t.Fatalf("非法 --since 应报错，got %v", err)
	}
}

// 只读子命令不得建库：巡检在没装过 v2mem 的机器上跑一次，store.Open 会留下一个
// 空库并把后续窗口全判成「断链」。库不存在时应当报错，文件系统不得多出东西。
func TestEvalDistillDoesNotCreateDB(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope", "mem.db")
	err := cmdEvalDistill([]string{"--db", missing, "--json"})
	if err == nil {
		t.Fatal("库不存在时应报错，而不是创建空库")
	}
	if _, statErr := os.Stat(missing); !os.IsNotExist(statErr) {
		t.Fatalf("只读子命令创建了库文件: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Dir(missing)); !os.IsNotExist(statErr) {
		t.Fatalf("只读子命令创建了数据目录: %v", statErr)
	}
}
