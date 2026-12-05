// Package index maintains the rebuildable SQLite FTS index for memory.md.
// The Markdown document remains the only source of truth; this package never
// writes it.
package index

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/v2camp/v2mem/internal/memory"
	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS memory_meta (
  id         TEXT PRIMARY KEY,
  content    TEXT NOT NULL,
  content_idx TEXT NOT NULL,
  project    TEXT NOT NULL,
  date       TEXT NOT NULL
);

CREATE VIRTUAL TABLE IF NOT EXISTS fts_memory USING fts5(
  content_idx,
  content = 'memory_meta',
  content_rowid = 'rowid'
);

CREATE TRIGGER IF NOT EXISTS memory_meta_ai AFTER INSERT ON memory_meta BEGIN
  INSERT INTO fts_memory(rowid, content_idx) VALUES (new.rowid, new.content_idx);
END;

CREATE TRIGGER IF NOT EXISTS memory_meta_ad AFTER DELETE ON memory_meta BEGIN
  INSERT INTO fts_memory(fts_memory, rowid, content_idx)
    VALUES ('delete', old.rowid, old.content_idx);
END;

CREATE TRIGGER IF NOT EXISTS memory_meta_au AFTER UPDATE ON memory_meta BEGIN
  INSERT INTO fts_memory(fts_memory, rowid, content_idx)
    VALUES ('delete', old.rowid, old.content_idx);
  INSERT INTO fts_memory(rowid, content_idx) VALUES (new.rowid, new.content_idx);
END;

CREATE TABLE IF NOT EXISTS usage (
  id          TEXT PRIMARY KEY REFERENCES memory_meta(id) ON DELETE CASCADE,
  hits        INTEGER NOT NULL DEFAULT 0,
  last_used_at INTEGER NOT NULL DEFAULT 0
);
`

// Index is an open handle to the derived SQLite index.
type Index struct {
	db     *sql.DB
	closed atomic.Bool
}

// Open opens or creates the derived index and ensures its minimal schema.
func Open(path string) (*Index, error) {
	if path == "" {
		return nil, errors.New("index path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create index directory: %w", err)
	}
	db, err := openDatabase(path, true)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create index schema: %w", err)
	}
	return &Index{db: db}, nil
}

func openDatabase(path string, wal bool) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open index: %w", err)
	}
	db.SetMaxOpenConns(1)
	journal := "DELETE"
	if wal {
		journal = "WAL"
	}
	pragmas := []string{
		"PRAGMA journal_mode=" + journal,
		"PRAGMA busy_timeout=5000",
		"PRAGMA foreign_keys=ON",
	}
	if wal {
		pragmas = append(pragmas, "PRAGMA synchronous=NORMAL")
	} else {
		pragmas = append(pragmas, "PRAGMA synchronous=FULL")
	}
	for _, pragma := range pragmas {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("configure index: %w", err)
		}
	}
	return db, nil
}

// Rebuild parses memoryPath, builds a fresh temporary database, and replaces
// indexPath only after the complete new index has been committed and synced.
func Rebuild(memoryPath, indexPath string) error {
	if indexPath == "" {
		return errors.New("index path is empty")
	}
	if sameFile(memoryPath, indexPath) {
		return errors.New("index path must differ from memory path")
	}
	doc, err := memory.Parse(memoryPath)
	if err != nil {
		return fmt.Errorf("parse memory document: %w", err)
	}
	dir := filepath.Dir(indexPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create index directory: %w", err)
	}
	temp, err := os.CreateTemp(dir, "."+filepath.Base(indexPath)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary index: %w", err)
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temporary index: %w", err)
	}

	db, err := openDatabase(tempPath, false)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("create temporary index schema: %w", err)
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin index rebuild: %w", err)
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO memory_meta(id, content, content_idx, project, date) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare index rebuild: %w", err)
	}
	defer stmt.Close()
	for _, entry := range doc.Entries {
		if entry.Status == "withdrawn" {
			continue
		}
		if _, err := stmt.Exec(entry.ID, entry.Content, indexText(entry.Content), entry.Project, entry.Date); err != nil {
			return fmt.Errorf("index memory %s: %w", entry.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit index rebuild: %w", err)
	}
	if err := db.Close(); err != nil {
		return fmt.Errorf("close rebuilt index: %w", err)
	}
	if err := syncFile(tempPath); err != nil {
		return fmt.Errorf("sync rebuilt index: %w", err)
	}
	if err := os.Rename(tempPath, indexPath); err != nil {
		return fmt.Errorf("replace index: %w", err)
	}
	if err := removeIndexSidecars(indexPath); err != nil {
		return fmt.Errorf("remove stale index sidecars: %w", err)
	}
	if runtime.GOOS != "windows" {
		if err := syncDirectory(dir); err != nil {
			return fmt.Errorf("sync index directory: %w", err)
		}
	}
	return nil
}

// Upsert inserts or replaces one active entry in the derived index. A withdrawn
// entry removes any existing index row. memory.md is never modified.
func (idx *Index) Upsert(entry memory.Entry) error {
	if _, err := memory.Render(memory.Document{Entries: []memory.Entry{entry}}); err != nil {
		return fmt.Errorf("invalid memory entry: %w", err)
	}
	if entry.Status == "withdrawn" {
		return idx.Withdraw(entry.ID)
	}
	_, err := idx.db.Exec(`
		INSERT INTO memory_meta(id, content, content_idx, project, date)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
		  content = excluded.content,
		  content_idx = excluded.content_idx,
		  project = excluded.project,
		  date = excluded.date`,
		entry.ID, entry.Content, indexText(entry.Content), entry.Project, entry.Date)
	if err != nil {
		return fmt.Errorf("upsert memory %s: %w", entry.ID, err)
	}
	return nil
}

// Withdraw removes an entry from the derived index. It is idempotent.
func (idx *Index) Withdraw(id string) error {
	if _, err := idx.db.Exec(`DELETE FROM memory_meta WHERE id = ?`, id); err != nil {
		return fmt.Errorf("withdraw memory %s: %w", id, err)
	}
	return nil
}

// Touch records one effective use of an indexed memory.
func (idx *Index) Touch(id string) error {
	res, err := idx.db.Exec(`
		INSERT INTO usage(id, hits, last_used_at)
		SELECT id, 1, ? FROM memory_meta WHERE id = ?
		ON CONFLICT(id) DO UPDATE SET
		  hits = usage.hits + 1,
		  last_used_at = excluded.last_used_at`, time.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("touch memory %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("touch memory %s: %w", id, err)
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// Close closes the underlying database handle.
func (idx *Index) Close() error {
	if idx.closed.Swap(true) {
		return errors.New("index is already closed")
	}
	return idx.db.Close()
}

func sameFile(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA == nil {
		a = absA
	}
	if errB == nil {
		b = absB
	}
	if a == b {
		return true
	}
	infoA, err := os.Stat(a)
	if err != nil {
		return false
	}
	infoB, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(infoA, infoB)
}

func removeIndexSidecars(path string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func syncFile(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
