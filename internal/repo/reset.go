package repo

import (
	"context"
	"errors"
)

// ResetMode selects which of HEAD, the index, and the working tree Reset
// updates.
type ResetMode string

const (
	ResetSoft  ResetMode = "soft"
	ResetMixed ResetMode = "mixed"
	ResetHard  ResetMode = "hard"
)

// Reset moves HEAD to revision and updates the index and, in hard mode,
// the working tree according to mode.
func (r *Repository) Reset(ctx context.Context, revision string, mode ResetMode) (Manifest, error) {
	if revision == "" {
		revision = "HEAD"
	}
	if mode == ResetHard {
		manifest, err := r.checkout(ctx, revision, true, headMove)
		if err != nil {
			return manifest, err
		}
		// Like git reset, concluding a reset abandons any pending merge.
		if err := r.clearMergeState(); err != nil {
			return manifest, err
		}
		return manifest, nil
	}
	if mode != ResetSoft && mode != ResetMixed {
		return Manifest{}, errors.New("reset mode must be soft, mixed, or hard")
	}
	lock, err := r.lock("reset")
	if err != nil {
		return Manifest{}, err
	}
	defer lock.Release()
	target, err := r.resolveManifest(revision)
	if err != nil {
		return Manifest{}, err
	}
	if mode == ResetMixed {
		files, err := r.manifestFiles(target)
		if err != nil {
			return Manifest{}, err
		}
		tree, err := r.manifestTreeID(target)
		if err != nil {
			return Manifest{}, err
		}
		index := indexFile{
			Version: formatVersion, LogicalSize: target.LogicalSize, Tree: tree, Files: files,
		}
		if err := r.saveIndex(index); err != nil {
			return Manifest{}, err
		}
	}
	if err := r.setHead(target.ID); err != nil {
		return Manifest{}, err
	}
	return target, nil
}
