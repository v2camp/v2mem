// Package memory implements the Markdown source of truth for formal memories.
package memory

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const maxContentRunes = 30

var (
	idPattern          = regexp.MustCompile(`^mem_[0-9A-HJKMNP-TV-Z]{26}$`)
	projectPattern     = regexp.MustCompile(`^# @project:[^\s]+$`)
	projectNamePattern = regexp.MustCompile(`^[^\s]+$`)
	datePattern        = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
)

// Entry is one formal memory. Project is "global" or the project name without
// the "@project:" prefix. Status is empty for active entries or "withdrawn".
type Entry struct {
	ID, Project, Date, Content, Status string
}

// Document is the ordered collection of entries in memory.md.
type Document struct {
	Entries []Entry
}

// Patch describes a batch change. Upsert replaces an entry with the same ID or
// appends a new one; Delete turns existing entries into withdrawn tombstones.
// Deleting an absent ID is an idempotent no-op. IDs cannot be in both lists.
type Patch struct {
	Upsert []Entry
	Delete []string
}

// Parse reads a canonical memory.md document. Unknown syntax is rejected
// rather than silently discarded.
func Parse(path string) (Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Document{}, err
	}
	return parse(data)
}

func parse(data []byte) (Document, error) {
	if !utf8.Valid(data) || strings.ContainsRune(string(data), '\r') {
		return Document{}, errors.New("memory document must be UTF-8 with LF line endings")
	}
	if len(data) == 0 {
		return Document{}, nil
	}
	text := strings.TrimSuffix(string(data), "\n")
	lines := strings.Split(text, "\n")
	var doc Document
	project := ""
	seenProjects := map[string]bool{}
	seenIDs := map[string]bool{}
	for i := 0; i < len(lines); {
		if i == 0 && lines[i] == "" {
			return Document{}, errors.New("memory document has a leading blank line")
		}
		heading := lines[i]
		if heading == "# @global" {
			project = "global"
		} else if projectPattern.MatchString(heading) {
			project = strings.TrimPrefix(heading, "# @project:")
			if project == "global" || strings.HasPrefix(project, "@") {
				return Document{}, fmt.Errorf("line %d: invalid project section %q", i+1, heading)
			}
		} else {
			return Document{}, fmt.Errorf("line %d: unknown section %q", i+1, heading)
		}
		if seenProjects[project] {
			return Document{}, fmt.Errorf("line %d: duplicate section %q", i+1, heading)
		}
		seenProjects[project] = true
		headingLine := i + 1
		i++
		if i < len(lines) && lines[i] != "" {
			return Document{}, fmt.Errorf("line %d: expected a blank line after section heading", headingLine)
		}
		for i < len(lines) {
			if lines[i] == "" {
				i++
				if i == len(lines) {
					break
				}
				if strings.HasPrefix(lines[i], "# ") {
					break
				}
			}
			entry, err := parseEntry(lines, &i, project)
			if err != nil {
				return Document{}, err
			}
			if seenIDs[entry.ID] {
				return Document{}, fmt.Errorf("line %d: duplicate ID %q", i, entry.ID)
			}
			seenIDs[entry.ID] = true
			doc.Entries = append(doc.Entries, entry)
		}
	}
	return doc, nil
}

func parseEntry(lines []string, i *int, project string) (Entry, error) {
	lineNumber := *i + 1
	parts := strings.Split(lines[*i], " · ")
	if len(parts) < 2 || len(parts) > 3 || !strings.HasPrefix(parts[0], "## ") {
		return Entry{}, fmt.Errorf("line %d: invalid entry heading", lineNumber)
	}
	date := strings.TrimPrefix(parts[0], "## ")
	id := parts[1]
	status := ""
	if len(parts) == 3 {
		status = parts[2]
	}
	entry := Entry{ID: id, Project: project, Date: date, Status: status}
	*i++
	if status != "withdrawn" {
		if *i >= len(lines) || lines[*i] == "" {
			return Entry{}, fmt.Errorf("line %d: missing content", lineNumber)
		}
		entry.Content = lines[*i]
		if err := ValidateContent(entry.Content); err != nil {
			return Entry{}, fmt.Errorf("line %d: %w", *i+1, err)
		}
		*i++
	}
	if err := validateEntry(entry); err != nil {
		return Entry{}, fmt.Errorf("line %d: %w", lineNumber, err)
	}
	if *i < len(lines) && lines[*i] != "" && !strings.HasPrefix(lines[*i], "# ") {
		return Entry{}, fmt.Errorf("line %d: expected a blank line after entry", *i+1)
	}
	return entry, nil
}

// NewID returns a canonical memory ID. It uses crypto/rand and a 128-bit
// Crockford base32 encoding, so the first digit stays ULID-safe.
func NewID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate memory ID: %w", err)
	}
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	out := make([]byte, 26)
	value := new(big.Int).SetBytes(buf[:])
	mod := big.NewInt(32)
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = alphabet[value.Uint64()%32]
		value.Div(value, mod)
	}
	return "mem_" + string(out), nil
}

// ValidateContent rejects empty, multiline, non-UTF-8, surrounding-whitespace,
// and overlong content.
// The limit counts Unicode code points, including punctuation and emoji.
func ValidateContent(content string) error {
	if content == "" {
		return errors.New("content must not be empty")
	}
	if !utf8.ValidString(content) {
		return errors.New("content must be valid UTF-8")
	}
	if strings.ContainsAny(content, "\r\n") {
		return errors.New("content must be a single line")
	}
	if strings.TrimSpace(content) != content {
		return errors.New("content must not have surrounding whitespace")
	}
	if n := utf8.RuneCountInString(content); n > maxContentRunes {
		return fmt.Errorf("content has %d runes, maximum is %d", n, maxContentRunes)
	}
	return nil
}

// Render validates and serializes a document deterministically. The global
// section comes first, followed by project sections in lexical order; entry
// order within each section is preserved.
func Render(doc Document) ([]byte, error) {
	if err := validateDocument(doc); err != nil {
		return nil, err
	}
	projects := make(map[string][]Entry)
	for _, entry := range doc.Entries {
		projects[entry.Project] = append(projects[entry.Project], entry)
	}
	names := make([]string, 0, len(projects))
	for name := range projects {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if names[i] == "global" || names[j] == "global" {
			return names[i] == "global" && names[j] != "global"
		}
		return names[i] < names[j]
	})
	var b strings.Builder
	for _, name := range names {
		if name == "global" {
			b.WriteString("# @global\n\n")
		} else {
			fmt.Fprintf(&b, "# @project:%s\n\n", name)
		}
		for _, entry := range projects[name] {
			fmt.Fprintf(&b, "## %s · %s", entry.Date, entry.ID)
			if entry.Status == "withdrawn" {
				b.WriteString(" · withdrawn")
			}
			b.WriteByte('\n')
			if entry.Status != "withdrawn" {
				b.WriteString(entry.Content)
				b.WriteByte('\n')
			}
			b.WriteByte('\n')
		}
	}
	return []byte(strings.TrimSuffix(b.String(), "\n")), nil
}

func validateEntry(entry Entry) error {
	if !idPattern.MatchString(entry.ID) {
		return fmt.Errorf("invalid memory ID %q", entry.ID)
	}
	if entry.Project != "global" && (!projectNamePattern.MatchString(entry.Project) || strings.HasPrefix(entry.Project, "@")) {
		return fmt.Errorf("invalid project %q", entry.Project)
	}
	if !datePattern.MatchString(entry.Date) {
		return fmt.Errorf("invalid date %q", entry.Date)
	}
	if _, err := time.Parse("2006-01-02", entry.Date); err != nil {
		return fmt.Errorf("invalid date %q: %w", entry.Date, err)
	}
	switch entry.Status {
	case "":
		return ValidateContent(entry.Content)
	case "withdrawn":
		if entry.Content != "" {
			return errors.New("withdrawn entry must not have content")
		}
		return nil
	default:
		return fmt.Errorf("invalid status %q", entry.Status)
	}
}

func validateDocument(doc Document) error {
	seen := make(map[string]bool, len(doc.Entries))
	for _, entry := range doc.Entries {
		if err := validateEntry(entry); err != nil {
			return err
		}
		if seen[entry.ID] {
			return fmt.Errorf("duplicate memory ID %q", entry.ID)
		}
		seen[entry.ID] = true
	}
	return nil
}

// WriteAtomic validates doc, then replaces path using an exclusive single-writer
// lock and a fsynced temporary file in the same directory.
func WriteAtomic(path string, doc Document) error {
	data, err := Render(doc)
	if err != nil {
		return err
	}
	unlock, err := lockDocument(path)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := Parse(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeAtomicLocked(path, data)
}

// ApplyPatch parses and modifies the document while holding the same lock used
// by WriteAtomic, preventing lost updates between read and replacement.
func ApplyPatch(path string, patch Patch) (Document, error) {
	if err := validatePatch(patch); err != nil {
		return Document{}, err
	}
	unlock, err := lockDocument(path)
	if err != nil {
		return Document{}, err
	}
	defer unlock()

	doc, err := Parse(path)
	if errors.Is(err, fs.ErrNotExist) {
		doc = Document{}
	} else if err != nil {
		return Document{}, err
	}
	positions := make(map[string]int, len(doc.Entries))
	for i, entry := range doc.Entries {
		positions[entry.ID] = i
	}
	for _, id := range patch.Delete {
		if i, ok := positions[id]; ok && doc.Entries[i].Status != "withdrawn" {
			doc.Entries[i].Content = ""
			doc.Entries[i].Status = "withdrawn"
		}
	}
	for _, entry := range patch.Upsert {
		if i, ok := positions[entry.ID]; ok {
			doc.Entries[i] = entry
		} else {
			positions[entry.ID] = len(doc.Entries)
			doc.Entries = append(doc.Entries, entry)
		}
	}
	data, err := Render(doc)
	if err != nil {
		return Document{}, err
	}
	if err := writeAtomicLocked(path, data); err != nil {
		return Document{}, err
	}
	return doc, nil
}

func validatePatch(patch Patch) error {
	if err := validateDocument(Document{Entries: patch.Upsert}); err != nil {
		return err
	}
	upserts := make(map[string]bool, len(patch.Upsert))
	for _, entry := range patch.Upsert {
		upserts[entry.ID] = true
	}
	for _, id := range patch.Delete {
		if !idPattern.MatchString(id) {
			return fmt.Errorf("invalid memory ID %q", id)
		}
		if upserts[id] {
			return fmt.Errorf("ID %q cannot be both upserted and deleted", id)
		}
	}
	return nil
}

func writeAtomicLocked(path string, data []byte) error {
	dir := filepath.Dir(path)
	mode := fs.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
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
	if err := os.Rename(tempName, path); err != nil {
		return err
	}
	return syncDirectory(dir)
}
