package rules

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// Deduper persists project-scoped event hashes across Hook processes. It stores
// no event payload and retains only the latest maxDuplicateEvents hashes.
type Deduper struct {
	path string
}

// NewDeduper opens a lazy persistent deduper. The parent directory and lock
// file are created on the first call to Filter.
func NewDeduper(path string) *Deduper {
	return &Deduper{path: path}
}

// Filter runs the stateless classifiers before checking persistent history.
// Only events kept by those classifiers are recorded, so a later rule change
// cannot make a previously dropped event look like a duplicate.
func (d *Deduper) Filter(rules []Rule, project string, event Event) (Decision, error) {
	if decision := Filter(rules, project, event); decision.Drop {
		return decision, nil
	}
	unlock, err := lockDocument(d.path)
	if err != nil {
		return Decision{}, err
	}
	defer unlock()
	hashes, err := readHashes(d.path)
	if err != nil {
		return Decision{}, err
	}
	hash := eventHash(project, event.Text)
	for _, existing := range hashes {
		if existing == hash {
			return Decision{Drop: true, Reason: "duplicate"}, nil
		}
	}
	hashes = append(hashes, hash)
	if len(hashes) > maxDuplicateEvents {
		hashes = append([]string(nil), hashes[len(hashes)-maxDuplicateEvents:]...)
	}
	data, err := json.Marshal(hashes)
	if err != nil {
		return Decision{}, err
	}
	if err := writeAtomicLocked(d.path, data); err != nil {
		return Decision{}, err
	}
	return Decision{}, nil
}

func eventHash(project, text string) string {
	normalized := strings.ToLower(strings.Join(strings.Fields(text), " "))
	sum := sha256.Sum256([]byte(project + "\x00" + normalized))
	return hex.EncodeToString(sum[:])
}

func readHashes(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var hashes []string
	if err := json.Unmarshal(data, &hashes); err != nil {
		return nil, fmt.Errorf("invalid deduper history: %w", err)
	}
	if len(hashes) > maxDuplicateEvents {
		return nil, fmt.Errorf("deduper history exceeds %d hashes", maxDuplicateEvents)
	}
	for _, hash := range hashes {
		decoded, err := hex.DecodeString(hash)
		if err != nil || len(decoded) != sha256.Size {
			return nil, errors.New("deduper history contains an invalid hash")
		}
	}
	return hashes, nil
}
