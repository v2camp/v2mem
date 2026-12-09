package memory

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	pendingLimit             = 500
	evictionLimit            = 500
	maxEvictionBytes         = 4 * 1024
	EvictionLowValue         = "low_value"
	EvictionDuplicate        = "duplicate"
	EvictionSensitive        = "sensitive"
	EvictionModelDown        = "model_unavailable"
	EvictionUserDeleted      = "user_deleted"
	EvictionOverflow         = "pending_overflow"
	EvictionUnsplittable     = "unsplittable"
	EvictionInvalidOutput    = "invalid_output"
	EvictionMissingCandidate = "missing_candidate"
)

// Candidate is one queued capture. CreatedAt is an RFC3339 timestamp.
type Candidate struct {
	ID        string `json:"id"`
	Content   string `json:"content"`
	Project   string `json:"project"`
	Source    string `json:"source"`
	CreatedAt string `json:"created_at"`
}

// EvictionRecord is a local-only sample that was not promoted to a memory.
// CreatedAt is an RFC3339 timestamp; RuleVersion is zero when no rule ran.
type EvictionRecord struct {
	ID          string `json:"id"`
	Content     string `json:"content"`
	Reason      string `json:"reason"`
	Project     string `json:"project"`
	Source      string `json:"source"`
	CreatedAt   string `json:"created_at"`
	RuleVersion int    `json:"rule_version,omitempty"`
}

// EvictionFilter selects records by exact project/reason and inclusive time
// bounds. A zero time leaves that bound open.
type EvictionFilter struct {
	Project string
	Reason  string
	Since   time.Time
	Until   time.Time
}

// AppendPending appends a candidate idempotently. At the 500-record hard cap,
// the new candidate is sent to the local eviction queue and existing pending
// records are retained.
func AppendPending(path string, candidate Candidate) error {
	if err := validateCandidate(candidate); err != nil {
		return err
	}
	unlock, err := lockDocument(path)
	if err != nil {
		return err
	}
	defer unlock()
	pending, err := readPendingLocked(path)
	if err != nil {
		return err
	}
	for _, existing := range pending {
		if existing.ID == candidate.ID {
			return nil
		}
	}
	if len(pending) >= pendingLimit {
		record := EvictionRecord{
			ID: candidate.ID, Content: candidate.Content, Reason: EvictionOverflow,
			Project: candidate.Project, Source: candidate.Source, CreatedAt: candidate.CreatedAt,
		}
		// Keep the global lock order pending -> eviction. The eviction lock
		// serializes this read-modify-write with every AppendEviction caller.
		return appendOverflowEviction(filepath.Join(filepath.Dir(path), "eviction.jsonl"), record)
	}
	pending = append(pending, candidate)
	data, err := marshalJSONL(pending)
	if err != nil {
		return err
	}
	return writeAtomicLocked(path, data)
}

// ReadPending returns queued candidates in FIFO order. A missing queue is empty.
func ReadPending(path string) ([]Candidate, error) {
	return readPendingLocked(path)
}

func readPendingLocked(path string) ([]Candidate, error) {
	data, err := readJSONL(path)
	if err != nil {
		return nil, err
	}
	var candidates []Candidate
	for i, line := range data {
		var candidate Candidate
		if err := decodeStrict(line, &candidate); err != nil {
			return nil, fmt.Errorf("pending line %d: %w", i+1, err)
		}
		if err := validateCandidate(candidate); err != nil {
			return nil, fmt.Errorf("pending line %d: %w", i+1, err)
		}
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

// ConsumePending removes the requested IDs. Unknown and repeated IDs are no-ops.
func ConsumePending(path string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	unlock, err := lockDocument(path)
	if err != nil {
		return err
	}
	defer unlock()
	pending, err := readPendingLocked(path)
	if err != nil {
		return err
	}
	remove := make(map[string]bool, len(ids))
	for _, id := range ids {
		remove[id] = true
	}
	kept := pending[:0]
	for _, candidate := range pending {
		if !remove[candidate.ID] {
			kept = append(kept, candidate)
		}
	}
	if len(kept) == len(pending) {
		return nil
	}
	data, err := marshalJSONL(kept)
	if err != nil {
		return err
	}
	return writeAtomicLocked(path, data)
}

// AppendEviction adds a local record and atomically trims the queue to the most
// recent 500 records. Records larger than 4 KiB are rejected, never truncated.
func AppendEviction(path string, record EvictionRecord) error {
	unlock, err := lockDocument(path)
	if err != nil {
		return err
	}
	defer unlock()
	return appendEvictionLocked(path, record)
}

// appendOverflowEviction deduplicates retried overflow candidates while holding
// the same eviction lock used by AppendEviction. The caller holds pending's lock.
func appendOverflowEviction(path string, record EvictionRecord) error {
	unlock, err := lockDocument(path)
	if err != nil {
		return err
	}
	defer unlock()
	records, err := readEvictionLocked(path)
	if err != nil {
		return err
	}
	for _, existing := range records {
		if existing.ID == record.ID {
			return nil
		}
	}
	return appendEvictionLocked(path, record)
}

func appendEvictionLocked(path string, record EvictionRecord) error {
	if err := validateEviction(record); err != nil {
		return err
	}
	records, err := readEvictionLocked(path)
	if err != nil {
		return err
	}
	records = append(records, record)
	if len(records) > evictionLimit {
		records = records[len(records)-evictionLimit:]
	}
	data, err := marshalJSONL(records)
	if err != nil {
		return err
	}
	if err := writeAtomicLocked(path, data); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// ListEviction returns local records in FIFO order, optionally filtered.
func ListEviction(path string, filter EvictionFilter) ([]EvictionRecord, error) {
	if filter.Reason != "" && !validEvictionReason(filter.Reason) {
		return nil, fmt.Errorf("invalid eviction reason %q", filter.Reason)
	}
	if filter.Since.After(filter.Until) && !filter.Until.IsZero() {
		return nil, errors.New("eviction time range is inverted")
	}
	records, err := readEvictionLocked(path)
	if err != nil {
		return nil, err
	}
	filtered := make([]EvictionRecord, 0, len(records))
	for _, record := range records {
		if filter.Project != "" && record.Project != filter.Project {
			continue
		}
		if filter.Reason != "" && record.Reason != filter.Reason {
			continue
		}
		created, _ := time.Parse(time.RFC3339, record.CreatedAt)
		if !filter.Since.IsZero() && created.Before(filter.Since) {
			continue
		}
		if !filter.Until.IsZero() && created.After(filter.Until) {
			continue
		}
		filtered = append(filtered, record)
	}
	return filtered, nil
}

func readEvictionLocked(path string) ([]EvictionRecord, error) {
	data, err := readJSONL(path)
	if err != nil {
		return nil, err
	}
	var records []EvictionRecord
	for i, line := range data {
		var record EvictionRecord
		if err := decodeStrict(line, &record); err != nil {
			return nil, fmt.Errorf("eviction line %d: %w", i+1, err)
		}
		if err := validateEviction(record); err != nil {
			return nil, fmt.Errorf("eviction line %d: %w", i+1, err)
		}
		records = append(records, record)
	}
	return records, nil
}

func validateCandidate(candidate Candidate) error {
	if candidate.ID == "" || candidate.Content == "" || candidate.Source == "" {
		return errors.New("candidate ID, content and source are required")
	}
	if !utf8.ValidString(candidate.Content) || strings.ContainsAny(candidate.Content, "\r\n") {
		return errors.New("candidate content must be valid single-line UTF-8")
	}
	if candidate.Project != "global" && (candidate.Project == "" || strings.ContainsAny(candidate.Project, " \t\r\n") || strings.HasPrefix(candidate.Project, "@")) {
		return fmt.Errorf("invalid candidate project %q", candidate.Project)
	}
	return validateTimestamp(candidate.CreatedAt)
}

func validateEviction(record EvictionRecord) error {
	if record.ID == "" || record.Content == "" || record.Source == "" {
		return errors.New("eviction ID, content and source are required")
	}
	if !validEvictionReason(record.Reason) {
		return fmt.Errorf("invalid eviction reason %q", record.Reason)
	}
	if record.RuleVersion < 0 {
		return errors.New("eviction rule version must not be negative")
	}
	if !utf8.ValidString(record.Content) || strings.ContainsAny(record.Content, "\r\n") {
		return errors.New("eviction content must be valid single-line UTF-8")
	}
	if record.Project != "global" && (record.Project == "" || strings.ContainsAny(record.Project, " \t\r\n") || strings.HasPrefix(record.Project, "@")) {
		return fmt.Errorf("invalid eviction project %q", record.Project)
	}
	if err := validateTimestamp(record.CreatedAt); err != nil {
		return err
	}
	data, err := marshalJSONL([]EvictionRecord{record})
	if err != nil {
		return err
	}
	if len(data) > maxEvictionBytes {
		return fmt.Errorf("eviction record is %d bytes, maximum is %d", len(data), maxEvictionBytes)
	}
	return nil
}

func validEvictionReason(reason string) bool {
	switch reason {
	case EvictionLowValue, EvictionDuplicate, EvictionSensitive, EvictionModelDown, EvictionUserDeleted, EvictionOverflow, EvictionUnsplittable, EvictionInvalidOutput, EvictionMissingCandidate:
		return true
	default:
		return false
	}
}

func validateTimestamp(value string) error {
	if _, err := time.Parse(time.RFC3339, value); err != nil {
		return fmt.Errorf("invalid created_at %q: %w", value, err)
	}
	return nil
}

func marshalJSONL[T any](records []T) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	for _, record := range records {
		if err := encoder.Encode(record); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func readJSONL(path string) ([][]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	if data[len(data)-1] != '\n' {
		return nil, errors.New("JSONL must end with LF")
	}
	lines := bytes.Split(bytes.TrimSuffix(data, []byte{'\n'}), []byte{'\n'})
	for i, line := range lines {
		if len(line) == 0 {
			return nil, fmt.Errorf("JSONL line %d is blank", i+1)
		}
	}
	return lines, nil
}

func decodeStrict(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("multiple JSON values on one line")
	}
	return nil
}
