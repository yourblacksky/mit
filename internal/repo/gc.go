package repo

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// GCResult summarizes a garbage-collection run.
type GCResult struct {
	ReachableObjects int
	RemovedObjects   int
	ReclaimedBytes   int64
	DryRun           bool
}

// GC keeps all objects referenced by a snapshot or by the index, and rewrites
// the remainder into one pack. Because every snapshot is retained, commits that
// are temporarily unreachable from a branch are still safe.
func (r *Repository) GC(ctx context.Context, dryRun bool) (GCResult, error) {
	result := GCResult{DryRun: dryRun}
	lock, err := r.lock("gc")
	if err != nil {
		return result, err
	}
	defer lock.Release()

	reachable, err := r.reachableObjects()
	if err != nil {
		return result, err
	}
	result.ReachableObjects = len(reachable)
	inventory, err := r.objectInventory()
	if err != nil {
		return result, err
	}
	for id, size := range inventory {
		if _, keep := reachable[id]; !keep {
			result.RemovedObjects++
			result.ReclaimedBytes += size
		}
	}
	if dryRun {
		return result, nil
	}
	repacked, err := r.repackLocked(ctx, reachable)
	if err != nil {
		return result, err
	}
	if repacked.ReclaimedDisk > result.ReclaimedBytes {
		result.ReclaimedBytes = repacked.ReclaimedDisk
	}
	return result, nil
}

func (r *Repository) reachableObjects() (map[string]struct{}, error) {
	reachable := make(map[string]struct{})
	manifests, err := r.List()
	if err != nil {
		return nil, err
	}
	for _, manifest := range manifests {
		if manifest.Version >= manifestVersionTree {
			if err := r.walkTreeChunks(manifest.Tree, reachable); err != nil {
				return nil, err
			}
			continue
		}
		for _, file := range manifest.Files {
			for _, chunk := range file.Chunks {
				reachable[chunk.ID] = struct{}{}
			}
		}
	}
	index, err := r.loadIndex()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, file := range index.Files {
		for _, chunk := range file.Chunks {
			reachable[chunk.ID] = struct{}{}
		}
	}
	records, err := r.lfsRecords()
	if err != nil {
		return nil, err
	}
	for _, record := range records {
		for _, chunk := range record.Chunks {
			reachable[chunk.ID] = struct{}{}
		}
	}
	return reachable, nil
}

func (r *Repository) objectInventory() (map[string]int64, error) {
	objects := make(map[string]int64, len(r.packIndex))
	for id, entry := range r.packIndex {
		objects[id] = entry.Length
	}
	root := filepath.Join(r.MetaDir, "objects")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		id := strings.ReplaceAll(filepath.ToSlash(rel), "/", "")
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		objects[id] = info.Size()
		return nil
	})
	return objects, err
}
