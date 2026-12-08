package memory

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"unicode/utf8"
)

const (
	// MaxPendingChars is the default character budget for one pending window.
	MaxPendingChars = 200_000
	// MaxPendingCandidates is the default candidate cap for one pending window.
	// It matches the hard cap enforced by AppendPending.
	MaxPendingCandidates = pendingLimit
)

// PendingWindow is one bounded, FIFO-ordered view of the pending queue.
// Total counts every line in the file, Read counts accepted candidates,
// Skipped counts lines left out by maxCandidates or maxChars, and Chars is
// the consumed character budget: each accepted raw line's runes, counted
// including its trailing LF, so the whole file length equals wc -m.
type PendingWindow struct {
	Candidates []Candidate
	Total      int
	Read       int
	Skipped    int
	Chars      int
}

// ReadPendingWindow reads the pending queue line by line without loading the
// whole file or taking the document lock. AppendPending publishes by atomic
// rename, so a reader always sees a complete file.
//
// A non-positive maxChars or maxCandidates selects MaxPendingChars or
// MaxPendingChars or MaxPendingCandidates. Character budget counts each raw
// line including its LF, matching the file's wc -m length. A single line larger
// than maxChars is still read alone
// and kept byte-for-byte when it is the first accepted line; content is never
// truncated, split or dropped. A missing file yields an empty window.
func ReadPendingWindow(path string, maxChars, maxCandidates int) (PendingWindow, error) {
	var w PendingWindow
	if maxChars <= 0 {
		maxChars = MaxPendingChars
	}
	if maxCandidates <= 0 {
		maxCandidates = MaxPendingCandidates
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return w, nil
	}
	if err != nil {
		return w, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64*1024)
	stopped := false
	for {
		line, readErr := r.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return w, readErr
		}
		if line == "" && errors.Is(readErr, io.EOF) {
			break
		}
		if !strings.HasSuffix(line, "\n") {
			return w, errors.New("JSONL must end with LF")
		}
		body := strings.TrimSuffix(line, "\n")
		if body == "" {
			return w, fmt.Errorf("JSONL line %d is blank", w.Total+1)
		}
		w.Total++
		if stopped {
			continue
		}
		n := utf8.RuneCountInString(line)
		if len(w.Candidates) >= maxCandidates || (len(w.Candidates) > 0 && w.Chars+n > maxChars) {
			stopped = true
			continue
		}
		var c Candidate
		if err := decodeStrict([]byte(body), &c); err != nil {
			// Same wording as readPendingLocked; Total is this line's 1-based number.
			return w, fmt.Errorf("pending line %d: %w", w.Total, err)
		}
		w.Candidates = append(w.Candidates, c)
		w.Chars += n
	}
	w.Read, w.Skipped = len(w.Candidates), w.Total-len(w.Candidates)
	return w, nil
}
