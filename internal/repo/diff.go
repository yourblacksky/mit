package repo

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"sort"
)

// DiffEntry describes one path that differs between the compared trees,
// with the sizes of the old and new versions.
type DiffEntry struct {
	Code    string
	Path    string
	OldSize int64
	NewSize int64
}

// Diff compares Git's familiar pairs:
//   - no revisions: index vs working tree
//   - cached: HEAD vs index
//   - one revision: revision vs working tree
//   - two revisions: revision vs revision
func (r *Repository) Diff(ctx context.Context, revisions []string, cached bool) ([]DiffEntry, error) {
	if cached && len(revisions) > 1 {
		return nil, errors.New("--cached accepts at most one revision")
	}
	var oldFiles, newFiles []File
	index, err := r.loadIndex()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	switch {
	case cached:
		revision := "HEAD"
		if len(revisions) == 1 {
			revision = revisions[0]
		}
		if manifest, err := r.resolveManifest(revision); err == nil {
			oldFiles, err = r.manifestFiles(manifest)
			if err != nil {
				return nil, err
			}
		} else if revision != "HEAD" {
			return nil, err
		}
		newFiles = index.Files
	case len(revisions) == 0:
		oldFiles = index.Files
		newFiles, err = r.workingFiles(ctx, index.Files)
	case len(revisions) == 1:
		manifest, resolveErr := r.resolveManifest(revisions[0])
		if resolveErr != nil {
			return nil, resolveErr
		}
		oldFiles, err = r.manifestFiles(manifest)
		if err != nil {
			return nil, err
		}
		newFiles, err = r.workingFiles(ctx, unionFiles(oldFiles, index.Files))
	case len(revisions) == 2:
		oldManifest, resolveErr := r.resolveManifest(revisions[0])
		if resolveErr != nil {
			return nil, resolveErr
		}
		newManifest, resolveErr := r.resolveManifest(revisions[1])
		if resolveErr != nil {
			return nil, resolveErr
		}
		// Tree manifests are compared subtree by subtree; equal subtree
		// hashes short-circuit entire unchanged directories.
		if oldManifest.Version >= manifestVersionTree && newManifest.Version >= manifestVersionTree {
			return r.diffTreeIDs(oldManifest.Tree, newManifest.Tree)
		}
		oldFiles, err = r.manifestFiles(oldManifest)
		if err != nil {
			return nil, err
		}
		newFiles, err = r.manifestFiles(newManifest)
		if err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("diff accepts at most two revisions")
	}
	if err != nil {
		return nil, err
	}
	return diffTrees(oldFiles, newFiles), nil
}

func (r *Repository) workingFiles(ctx context.Context, tracked []File) ([]File, error) {
	var result []File
	for _, file := range tracked {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path, err := safeJoin(r.Root, file.Path)
		if err != nil {
			return nil, err
		}
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		sum, err := r.hashFile(path)
		if err != nil {
			return nil, err
		}
		result = append(result, File{
			Path: file.Path, Mode: uint32(info.Mode().Perm()), Size: info.Size(), SHA256: sum,
		})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result, nil
}

func diffTrees(oldFiles, newFiles []File) []DiffEntry {
	oldMap, newMap := fileMap(oldFiles), fileMap(newFiles)
	var result []DiffEntry
	for path, current := range newMap {
		previous, exists := oldMap[path]
		if !exists {
			result = append(result, DiffEntry{Code: "A", Path: path, NewSize: current.Size})
			continue
		}
		if previous.SHA256 != current.SHA256 || previous.Mode != current.Mode {
			result = append(result, DiffEntry{
				Code: "M", Path: path, OldSize: previous.Size, NewSize: current.Size,
			})
		}
	}
	for path, previous := range oldMap {
		if _, exists := newMap[path]; !exists {
			result = append(result, DiffEntry{Code: "D", Path: path, OldSize: previous.Size})
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result
}

func unionFiles(sets ...[]File) []File {
	files := make(map[string]File)
	for _, set := range sets {
		for _, file := range set {
			files[file.Path] = file
		}
	}
	result := make([]File, 0, len(files))
	for _, file := range files {
		result = append(result, file)
	}
	return result
}
