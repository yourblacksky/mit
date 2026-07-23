package repo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// mergeState records a merge stopped by text conflicts (Git's MERGE_HEAD).
type mergeState struct {
	Theirs    string               `json:"theirs"`
	Message   string               `json:"message"`
	Conflicts []mergeStateConflict `json:"conflicts"`
}
type mergeStateConflict struct {
	Path string `json:"path"`
	Blob string `json:"blob"` // blob ID of the auto-generated marker content
}

func (r *Repository) mergeStatePath() string {
	return filepath.Join(r.MetaDir, "MERGE_STATE.json")
}
func (r *Repository) loadMergeState() (mergeState, bool, error) {
	var state mergeState
	raw, err := os.ReadFile(r.mergeStatePath())
	if errors.Is(err, fs.ErrNotExist) {
		return state, false, nil
	}
	if err != nil {
		return state, false, err
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return state, false, fmt.Errorf("decode MERGE_STATE: %w", err)
	}
	return state, true, nil
}
func (r *Repository) saveMergeState(state mergeState) error {
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return atomicReplace(r.mergeStatePath(), append(raw, '\n'), 0o644)
}
func (r *Repository) clearMergeState() error {
	err := os.Remove(r.mergeStatePath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
