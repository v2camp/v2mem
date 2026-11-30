package main

// 批量写入默认开启的 hook 层回归：未设置 / "1" / "0" 三种取值都必须
// 走对路径，且审计里的 batch 字段与实际路径一致。

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/v2camp/v2mem/internal/audit"
	"github.com/v2camp/v2mem/internal/store"
)

func TestObserveStopEvidenceBatchSwitch(t *testing.T) {
	const n = 20
	for _, tc := range []struct {
		name      string
		setEnv    bool
		batch     string
		wantFiles int
		wantBatch bool
	}{
		{"未设置默认批量", false, "", 2, true},
		{"显式开启批量", true, "1", 2, true},
		{"显式关闭回滚逐条", true, "0", n + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setEnv {
				t.Setenv("MEM_EVIDENCE_BATCH", tc.batch)
			} else {
				unsetGrayEnv(t, "MEM_EVIDENCE_BATCH")
			}
			db := testDB(t)
			proj, _ := hookProjectDir(t, "demo-repo")
			path := filepath.Join(t.TempDir(), "tx-batch.jsonl")
			auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
			sid := "tx-batch"
			lines := make([]string, 0, n)
			for i := 0; i < n; i++ {
				lines = append(lines, fmt.Sprintf(
					`{"role":"user","content":"第%d行","sessionId":"%s"}`, i, sid))
			}
			writeClaudeTranscript(t, path, lines...)
			stop := hookJSON(t, map[string]any{
				"hook_event_name": "Stop", "cwd": proj, "session_id": sid,
				"status": "completed", "transcript_path": path,
			})
			if _, err := withStdin(t, stop, func() error {
				return cmdHook([]string{"--db", db, "--harness", "claude", "--dedup-window", "0", "--audit", auditPath})
			}); err != nil {
				t.Fatalf("Stop: %v", err)
			}

			st, err := store.Open(db)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			obs, err := st.ListObservations(sid, 200)
			if err != nil {
				t.Fatal(err)
			}
			if len(obs) != n+1 {
				t.Fatalf("两条路径都应写入 %d 条观测（%d 行 transcript + 1 条 stop），got %d", n+1, n, len(obs))
			}

			archiveDir := filepath.Join(filepath.Dir(db), "evidence", "archives")
			entries, err := os.ReadDir(archiveDir)
			if err != nil {
				t.Fatal(err)
			}
			files := 0
			for _, x := range entries {
				if !x.IsDir() && filepath.Ext(x.Name()) == ".gz" {
					files++
				}
			}
			if files != tc.wantFiles {
				t.Fatalf("归档文件数 want %d got %d", tc.wantFiles, files)
			}

			// 审计里的 batch 必须与实际路径一致：默认/显式开启为 true，回滚为 false。
			recs, err := audit.Read(auditPath, 0)
			if err != nil {
				t.Fatal(err)
			}
			var stopRec *audit.Record
			for i := range recs {
				if recs[i].Event == "stop" {
					stopRec = &recs[i]
				}
			}
			if stopRec == nil {
				t.Fatalf("审计里没有 stop 记录: %+v", recs)
			}
			if stopRec.Batch != tc.wantBatch {
				t.Fatalf("审计 batch want %v got %v", tc.wantBatch, stopRec.Batch)
			}
			if stopRec.Rows != n+1 {
				t.Fatalf("审计 rows want %d got %d", n+1, stopRec.Rows)
			}

			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			cur := readTranscriptCursor(transcriptCursorPath(db, sid))
			if cur.Offset != fi.Size() {
				t.Fatalf("批量成功时游标应走到文件末尾，got %d want %d", cur.Offset, fi.Size())
			}
		})
	}
}
