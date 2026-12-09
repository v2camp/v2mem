package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/v2camp/v2mem/internal/harness"
)

// queueCloseout records one explicit task closeout as a pending candidate.
// It does not write memory.md; the normal pipeline model extracts atomic facts.
func queueCloseout(summary, project, session, source string) error {
	summary = stripCloseoutMarker(summary)
	if strings.TrimSpace(summary) == "" {
		return errors.New("closeout summary must not be empty")
	}
	if strings.TrimSpace(project) == "" {
		return errors.New("closeout project must not be empty")
	}
	if strings.TrimSpace(session) == "" {
		session = "anonymous"
	}
	if strings.TrimSpace(source) == "" {
		source = "closeout"
	}
	paths := defaultNewHookPaths()
	return captureText(paths, hookInput{SessionID: session}, harness.EventStop, project, summary, "assistant", source)
}

func cmdCloseout(args []string) error {
	fs := flag.NewFlagSet("closeout", flag.ContinueOnError)
	summary := fs.String("summary", "", "任务收尾总结；留空时读 stdin")
	project := fs.String("project", "", "项目名（默认按当前目录推断）")
	session := fs.String("session", "", "会话 id（可选）")
	source := fs.String("source", "closeout", "候选来源标记")
	if err := fs.Parse(args); err != nil {
		return err
	}
	text := *summary
	if strings.TrimSpace(text) == "" {
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, 64*1024))
		if err != nil {
			return err
		}
		text = string(raw)
	}
	proj := *project
	if proj == "" {
		proj = detectProject()
	}
	if err := queueCloseout(text, proj, *session, *source); err != nil {
		return err
	}
	fmt.Printf("已记录收尾候选 [%s]\n", proj)
	return nil
}
