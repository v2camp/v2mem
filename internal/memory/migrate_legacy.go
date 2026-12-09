package memory

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

// MigrationReport summarizes one legacy memories-table migration. Migrated and
// Unsplittable count this run only; Skipped includes duplicates and non-live rows.
type MigrationReport struct {
	SourceRows   int    `json:"source_rows"`
	Migrated     int    `json:"migrated"`
	Skipped      int    `json:"skipped"`
	Unsplittable int    `json:"unsplittable"`
	BackupPath   string `json:"backup_path,omitempty"`
	DryRun       bool   `json:"dry_run"`
}

// LegacyMigrationOptions controls the optional non-writing preview.
type LegacyMigrationOptions struct {
	DryRun bool
	// EvictionPath overrides where unsplittable rows are queued. The runtime
	// keeps the eviction queue outside store/ (it is a local-only artifact and
	// must never be synced), so callers that know the real runtime path must
	// pass it; otherwise discards would land in the synced Git repository and
	// stay invisible to `mem eviction` and to weekly observation.
	EvictionPath string
}

// MigrateLegacy merges live rows from a legacy SQLite memories table into the
// canonical store. The source is opened read-only; other legacy tables are not
// read. A consistent SQLite backup is made before any output is written.
func MigrateLegacy(dbPath, storeDir string, splitter func(string) ([]string, error)) (MigrationReport, error) {
	return MigrateLegacyWithOptions(dbPath, storeDir, splitter, LegacyMigrationOptions{})
}

// MigrateLegacyWithOptions is MigrateLegacy with an optional side-effect-free
// preview. Dry-run never invokes splitter, creates a backup, or writes files.
func MigrateLegacyWithOptions(dbPath, storeDir string, splitter func(string) ([]string, error), opts LegacyMigrationOptions) (MigrationReport, error) {
	var report MigrationReport
	report.DryRun = opts.DryRun
	if strings.TrimSpace(dbPath) == "" || strings.TrimSpace(storeDir) == "" {
		return report, errors.New("legacy database and store paths are required")
	}
	memoryPath := filepath.Join(storeDir, "memory.md")
	if samePath(dbPath, memoryPath) {
		return report, errors.New("legacy database must differ from memory.md")
	}
	// A real migration serializes the whole operation. The backup is the
	// snapshot every decision is based on, so a live write between backup and
	// read cannot leak into the migrated document.
	sourcePath := dbPath
	var unlock func()
	var err error
	if !opts.DryRun {
		unlock, err = lockDocument(filepath.Join(storeDir, ".migration.lock"))
		if err != nil {
			return report, err
		}
		defer unlock()
		sourcePath, err = createLegacyBackup(dbPath)
		if err != nil {
			return report, err
		}
	}
	backupFinalized := false
	defer func() {
		if sourcePath != dbPath && !backupFinalized {
			_ = os.Remove(sourcePath)
		}
	}()
	rows, err := readLegacyMemories(sourcePath)
	if err != nil {
		return report, err
	}
	report.SourceRows = len(rows)
	doc, err := Parse(memoryPath)
	if errors.Is(err, fs.ErrNotExist) {
		doc = Document{}
	} else if err != nil {
		return report, fmt.Errorf("parse existing memory document: %w", err)
	}
	seenContent := make(map[string]bool, len(doc.Entries))
	seenIDs := make(map[string]bool, len(doc.Entries))
	for _, entry := range doc.Entries {
		seenContent[contentKey(entry.Project, entry.Content)] = true
		seenIDs[entry.ID] = true
	}
	evictionPath := strings.TrimSpace(opts.EvictionPath)
	if evictionPath == "" {
		evictionPath = filepath.Join(storeDir, "eviction.jsonl")
	}
	evictions, err := ListEviction(evictionPath, EvictionFilter{})
	if err != nil {
		return report, err
	}
	evicted := make(map[string]bool, len(evictions))
	for _, record := range evictions {
		if record.Source == "migration" {
			evicted[record.ID] = true
		}
	}
	var patch Patch
	var newEvictions []EvictionRecord
	now := time.Now().Unix()
	for _, row := range rows {
		if (row.Superseded.Valid && row.Superseded.String != "") ||
			(row.ExpiresAt.Valid && row.ExpiresAt.Int64 <= now) || row.ReviewState == "withdrawn" {
			report.Skipped++
			continue
		}
		project, content, err := normalizeLegacyRow(row)
		if err != nil {
			return report, fmt.Errorf("legacy memory %q: %w", row.ID, err)
		}
		date := time.Unix(row.CreatedAt, 0).UTC().Format("2006-01-02")
		evictionID := migrationEvictionID(row.ID, project, content)
		if seenContent[contentKey(project, content)] {
			report.Skipped++
			continue
		}
		if evicted[evictionID] {
			report.Skipped++
			continue
		}
		pieces := []string{content}
		needsSplit := utf8.RuneCountInString(content) > maxContentRunes
		if needsSplit {
			if splitter == nil {
				pieces = nil
			} else if split, splitErr := splitter(content); splitErr != nil {
				// Model/transport/JSON failures are local eviction cases, not a
				// reason to abort unrelated rows in the migration.
				pieces = nil
			} else {
				pieces = split
			}
		}
		valid := make([]string, 0, len(pieces))
		allValid := true
		for _, piece := range pieces {
			piece = normalizeContent(piece)
			if piece == "" {
				allValid = false
				continue
			}
			if ValidateContent(piece) == nil {
				valid = append(valid, piece)
			} else {
				allValid = false
			}
		}
		// A partial split would silently discard the invalid pieces. Preserve
		// the complete original in eviction unless every piece is promotable.
		if len(valid) == 0 || !allValid {
			report.Unsplittable++
			newEvictions = append(newEvictions, EvictionRecord{
				ID: evictionID, Content: content, Reason: EvictionUnsplittable,
				Project: project, Source: "migration", CreatedAt: time.Now().UTC().Format(time.RFC3339),
			})
			evicted[evictionID] = true
			continue
		}
		for i, piece := range valid {
			key := contentKey(project, piece)
			if seenContent[key] {
				report.Skipped++
				continue
			}
			id := row.ID
			if !idPattern.MatchString(id) || needsSplit {
				// Split pieces always get fresh deterministic IDs, even when
				// the source row already carries a canonical ID.
				id = migrationMemoryID(row.ID, project, i, piece)
			}
			if seenIDs[id] {
				// Never replace an existing canonical entry with a different row.
				report.Skipped++
				continue
			}
			patch.Upsert = append(patch.Upsert, Entry{ID: id, Project: project, Date: date, Content: piece})
			seenContent[key] = true
			seenIDs[id] = true
			report.Migrated++
		}
	}
	// Validate the complete plan before previewing or creating any output.
	if _, err := Render(Document{Entries: patch.Upsert}); err != nil {
		return report, err
	}
	for _, record := range newEvictions {
		if err := validateEviction(record); err != nil {
			return report, fmt.Errorf("cannot queue unsplittable legacy memory %q: %w", record.ID, err)
		}
	}
	if _, err := checkEvictionCapacity(evictions, newEvictions); err != nil {
		return report, err
	}
	if opts.DryRun {
		return report, nil
	}
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		return report, err
	}
	finalize := func() error {
		finalPath, err := finalizeLegacyBackup(sourcePath, dbPath)
		if err != nil {
			return err
		}
		report.BackupPath = finalPath
		backupFinalized = true
		return nil
	}
	if len(newEvictions) > 0 {
		if err := appendMigrationEvictionsWithFinalize(evictionPath, newEvictions, finalize); err != nil {
			return report, err
		}
	} else if err := finalize(); err != nil {
		return report, err
	}
	if len(patch.Upsert) > 0 {
		if _, err := ApplyPatch(memoryPath, patch); err != nil {
			return report, err
		}
	} else if _, err := os.Stat(memoryPath); errors.Is(err, fs.ErrNotExist) {
		if err := WriteAtomic(memoryPath, Document{}); err != nil {
			return report, err
		}
	}
	return report, nil
}

type legacyMemory struct {
	ID, Project, Content string
	CreatedAt            int64
	Superseded           sql.NullString
	ExpiresAt            sql.NullInt64
	ReviewState          string
}

func readLegacyMemories(path string) ([]legacyMemory, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("legacy database must be a regular file")
	}
	uri := (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}).String() + "?mode=ro"
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA query_only=ON`); err != nil {
		return nil, err
	}
	hasReviewState, err := legacyHasColumn(db, "review_state")
	if err != nil {
		return nil, err
	}
	reviewStateExpr := "''"
	if hasReviewState {
		reviewStateExpr = "COALESCE(review_state, '')"
	}
	rows, err := db.Query(`SELECT id, content, COALESCE(project, ''), created_at, superseded_by, expires_at, ` +
		reviewStateExpr + ` FROM memories ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("read legacy memories: %w", err)
	}
	defer rows.Close()
	var result []legacyMemory
	for rows.Next() {
		var row legacyMemory
		if err := rows.Scan(&row.ID, &row.Content, &row.Project, &row.CreatedAt, &row.Superseded, &row.ExpiresAt, &row.ReviewState); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func legacyHasColumn(db *sql.DB, column string) (bool, error) {
	rows, err := db.Query(`PRAGMA table_info(memories)`)
	if err != nil {
		return false, fmt.Errorf("inspect legacy memories columns: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, fmt.Errorf("scan legacy memories columns: %w", err)
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// backupLegacyDB creates a finalized consistent backup. It is kept for tests
// and one-shot callers; migration itself uses createLegacyBackup + finalize.
func backupLegacyDB(path string) (string, error) {
	temp, err := createLegacyBackup(path)
	if err != nil {
		return "", err
	}
	final, err := finalizeLegacyBackup(temp, path)
	if err != nil {
		_ = os.Remove(temp)
		return "", err
	}
	return final, nil
}

func createLegacyBackup(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("legacy database must be a regular file")
	}
	dir := filepath.Dir(abs)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, ".mem.pre-migration-*.tmp")
	if err != nil {
		return "", err
	}
	temp := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(temp)
		return "", err
	}
	// VACUUM INTO requires a non-existent destination.
	if err := os.Remove(temp); err != nil {
		return "", err
	}
	uri := (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}).String() + "?mode=ro"
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return "", err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	// mode=ro guarantees the source cannot change; query_only must stay off
	// because SQLite implements VACUUM INTO as a write to the destination.
	if _, err := db.Exec(`VACUUM INTO ?`, temp); err != nil {
		_ = os.Remove(temp)
		return "", fmt.Errorf("backup legacy database: %w", err)
	}
	if err := os.Chmod(temp, 0o600); err != nil {
		_ = os.Remove(temp)
		return "", err
	}
	return temp, nil
}

func finalizeLegacyBackup(temp, dbPath string) (string, error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return "", err
	}
	final := filepath.Join(filepath.Dir(abs), ".mem.pre-migration-"+time.Now().UTC().Format("20060102T150405.000000000")+".db")
	if err := os.Rename(temp, final); err != nil {
		return "", err
	}
	if err := os.Chmod(final, 0o600); err != nil {
		_ = os.Remove(final)
		return "", err
	}
	return final, nil
}

func appendMigrationEvictions(path string, additions []EvictionRecord) error {
	return appendMigrationEvictionsWithFinalize(path, additions, nil)
}

func appendMigrationEvictionsWithFinalize(path string, additions []EvictionRecord, finalize func() error) error {
	unlock, err := lockDocument(path)
	if err != nil {
		return err
	}
	defer unlock()
	records, err := readEvictionLocked(path)
	if err != nil {
		return err
	}
	if _, err := checkEvictionCapacity(records, additions); err != nil {
		return err
	}
	if finalize != nil {
		if err := finalize(); err != nil {
			return err
		}
	}
	seen := make(map[string]bool, len(records))
	for _, record := range records {
		seen[record.ID] = true
	}
	for _, record := range additions {
		if !seen[record.ID] {
			if err := appendEvictionLocked(path, record); err != nil {
				return err
			}
			seen[record.ID] = true
		}
	}
	return nil
}

// checkEvictionCapacity rejects a migration that would trigger the general
// queue's FIFO trimming. Idempotent retries and duplicate additions consume no
// additional capacity.
func checkEvictionCapacity(existing, additions []EvictionRecord) (int, error) {
	seen := make(map[string]bool, len(existing))
	for _, record := range existing {
		seen[record.ID] = true
	}
	required := len(existing)
	for _, record := range additions {
		if !seen[record.ID] {
			seen[record.ID] = true
			required++
		}
	}
	if required > evictionLimit {
		return required, fmt.Errorf("eviction capacity exceeded: required %d records, limit %d", required, evictionLimit)
	}
	return required, nil
}

func normalizeLegacyRow(row legacyMemory) (project, content string, err error) {
	project = strings.TrimSpace(row.Project)
	if project == "" {
		project = "global"
	}
	if strings.HasPrefix(project, "@") || len(strings.Fields(project)) != 1 {
		return "", "", errors.New("invalid legacy project")
	}
	content = normalizeContent(row.Content)
	if err := ValidateContent(content); err != nil && utf8.RuneCountInString(content) <= maxContentRunes {
		return "", "", err
	}
	if content == "" {
		return "", "", errors.New("legacy content must not be empty")
	}
	return project, content, nil
}

func normalizeContent(content string) string {
	return strings.Join(strings.Fields(content), " ")
}

func contentKey(project, content string) string {
	return project + "\x00" + content
}

func migrationMemoryID(legacyID, project string, piece int, content string) string {
	hash := sha256.Sum256([]byte(content))
	seed := strings.Join([]string{legacyID, project, fmt.Sprint(piece), hex.EncodeToString(hash[:])}, "\x00")
	digest := sha256.Sum256([]byte(seed))
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	out := make([]byte, 26)
	// Encode a 128-bit prefix so the first Crockford digit is always ULID-safe.
	value := new(big.Int).SetBytes(digest[:16])
	modulus := big.NewInt(32)
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = alphabet[value.Uint64()%32]
		value.Div(value, modulus)
	}
	return "mem_" + string(out)
}

func migrationEvictionID(legacyID, project, content string) string {
	hash := sha256.Sum256([]byte(contentKey(project, content)))
	return fmt.Sprintf("migration_%x", sha256.Sum256([]byte(legacyID+"\x00"+hex.EncodeToString(hash[:]))))
}

func samePath(a, b string) bool {
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return false
	}
	if aa == bb {
		return true
	}
	ai, errA := os.Stat(aa)
	bi, errB := os.Stat(bb)
	return errA == nil && errB == nil && os.SameFile(ai, bi)
}
