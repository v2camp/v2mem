package pipeline

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/v2camp/v2mem/internal/memory"
)

const (
	// windowHalveFloorChars and windowHalveFloorCandidates stop the timeout
	// backoff from shrinking a window into uselessness: a run below the floor
	// would starve the batch forever.
	windowHalveFloorChars      = 20_000
	windowHalveFloorCandidates = 1
	// TimeoutBackoff is how long a timed-out run waits before retrying. The
	// host hook fires every turn, so this is what keeps a slow model from
	// burning the whole budget again immediately.
	TimeoutBackoff = 10 * time.Minute
)

// State is the window size and timeout backoff carried between hook runs.
// Zero value is not meaningful; use LoadState, which fills defaults.
type State struct {
	WindowChars      int    `json:"window_chars"`
	WindowCandidates int    `json:"window_candidates"`
	TimeoutStreak    int    `json:"timeout_streak"`
	NextAttemptAt    string `json:"next_attempt_at,omitempty"`
}

// defaultState is the first-run window: the full pending budget, no backoff.
func defaultState() State {
	return State{
		WindowChars:      memory.MaxPendingChars,
		WindowCandidates: memory.MaxPendingCandidates,
	}
}

// LoadState reads the persisted window state. A missing file is not an error:
// the first run simply uses the defaults. A malformed file returns the defaults
// together with the parse error so the caller can log it.
func LoadState(path string) (State, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return defaultState(), nil
	}
	if err != nil {
		return defaultState(), err
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return defaultState(), fmt.Errorf("parse pipeline state: %w", err)
	}
	if st.WindowChars <= 0 || st.WindowCandidates <= 0 {
		// Hand-edited or truncated state should not disable the window.
		st.WindowChars, st.WindowCandidates = memory.MaxPendingChars, memory.MaxPendingCandidates
	}
	if st.TimeoutStreak < 0 {
		st.TimeoutStreak = 0
	}
	return st, nil
}

// SaveState writes st atomically: temp file in the same directory, then rename.
// The file holds nothing secret, but 0600 matches the other hook-owned state.
func SaveState(path string, st State) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(append(data, '\n')); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempName, path)
}

// Halve shrinks the window after a lost attempt, but never below the floor.
func (s State) Halve() State {
	if s.WindowChars/2 > windowHalveFloorChars {
		s.WindowChars /= 2
	} else {
		s.WindowChars = windowHalveFloorChars
	}
	if s.WindowCandidates/2 > windowHalveFloorCandidates {
		s.WindowCandidates /= 2
	} else {
		s.WindowCandidates = windowHalveFloorCandidates
	}
	return s
}

// Reset returns to the full window and clears the backoff after a good run.
func (s State) Reset() State {
	s.WindowChars = memory.MaxPendingChars
	s.WindowCandidates = memory.MaxPendingCandidates
	s.TimeoutStreak = 0
	s.NextAttemptAt = ""
	return s
}

// NextState folds one run's report into the carried state. A run that never
// triggered leaves the state untouched, so a suppressed turn cannot erase a
// pending backoff. A timeout halves the window and pushes the next attempt out,
// keeping the narrowed window for the retry. A model failure is an auth or
// availability problem, not a sign the batch was too big, so it also leaves the
// window alone. Only a completed, non-timeout run proves the model is healthy
// and resets to the full window.
func NextState(st State, report Report, now time.Time) State {
	if !report.Triggered {
		return st
	}
	if report.TimedOut {
		st = st.Halve()
		st.TimeoutStreak++
		st.NextAttemptAt = now.Add(TimeoutBackoff).UTC().Format(time.RFC3339)
		return st
	}
	if report.ModelFailed {
		return st
	}
	return st.Reset()
}
