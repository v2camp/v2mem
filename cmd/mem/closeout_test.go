package main

import (
	"os"
	"strings"
	"testing"

	"github.com/v2camp/v2mem/internal/harness"
	"github.com/v2camp/v2mem/internal/memory"
)

func TestQueueCloseoutStripsMarkerAndUsesCloseoutSource(t *testing.T) {
	paths := setupNewHookHome(t)
	if err := queueCloseout("本次结论。V2MEM_REFLECT", "demo", "s1", ""); err != nil {
		t.Fatal(err)
	}
	pending, err := memory.ReadPending(paths.PendingPath)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending: %+v err=%v", pending, err)
	}
	if pending[0].Content != "本次结论。" || pending[0].Source != "closeout" {
		t.Fatalf("candidate = %+v", pending[0])
	}
}

func TestQueueCloseoutIsIdempotentAndRejectsEmpty(t *testing.T) {
	paths := setupNewHookHome(t)
	if err := queueCloseout("同一收尾", "demo", "s1", ""); err != nil {
		t.Fatal(err)
	}
	if err := queueCloseout("同一收尾", "demo", "s1", ""); err != nil {
		t.Fatal(err)
	}
	pending, err := memory.ReadPending(paths.PendingPath)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending: %+v err=%v", pending, err)
	}
	if err := queueCloseout("  ", "demo", "s1", ""); err == nil {
		t.Fatal("empty summary must fail")
	}
}

func TestStopMarkerRoutesToCloseout(t *testing.T) {
	paths := setupNewHookHome(t)
	in := hookInput{SessionID: "s1", LastAssistantMessage: "完成结论。V2MEM_REFLECT"}
	if err := captureNewObservation(paths, in, harness.EventStop, "demo"); err != nil {
		t.Fatal(err)
	}
	pending, err := memory.ReadPending(paths.PendingPath)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending: %+v err=%v", pending, err)
	}
	if pending[0].Source != "closeout" || strings.Contains(pending[0].Content, "V2MEM_REFLECT") {
		t.Fatalf("marker not handled: %+v", pending[0])
	}
}

func TestMCPCloseoutQueuesCandidate(t *testing.T) {
	paths := setupNewHookHome(t)
	s := &mcpServer{}
	resp := s.toolCloseout(1, map[string]any{"summary": "MCP 收尾结论", "project": "demo", "session": "mcp-s1"})
	if resp["error"] != nil {
		t.Fatalf("mcp closeout error: %+v", resp)
	}
	pending, err := memory.ReadPending(paths.PendingPath)
	if err != nil || len(pending) != 1 || pending[0].Content != "MCP 收尾结论" {
		t.Fatalf("pending: %+v err=%v", pending, err)
	}
}

func TestCmdCloseoutReadsStdin(t *testing.T) {
	paths := setupNewHookHome(t)
	old := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin = r
	defer func() { os.Stdin = old }()
	if _, err := w.WriteString("stdin 收尾结论\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := cmdCloseout([]string{"--project", "demo"}); err != nil {
		t.Fatal(err)
	}
	pending, err := memory.ReadPending(paths.PendingPath)
	if err != nil || len(pending) != 1 || pending[0].Content != "stdin 收尾结论" {
		t.Fatalf("pending: %+v err=%v", pending, err)
	}
}
