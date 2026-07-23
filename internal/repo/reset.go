package repo

import (
	"context"
	"errors"
)

type ResetMode string

const (
	ResetSoft  ResetMode = "soft"
	ResetMixed ResetMode = "mixed"
	ResetHard  ResetMode = "hard"
)

func (r *Repository) Reset(ctx context.Context, revision string, mode ResetMode) (Manifest, error) {
	if revision == "" {
		revision = "HEAD"
	}
	if mode == ResetHard {
		return r.checkout(ctx, revision, true, true)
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
		index := indexFile{
			Version: formatVersion, LogicalSize: target.LogicalSize, Files: files,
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
