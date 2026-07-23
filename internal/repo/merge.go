package repo

import (
	"context"
	"errors"
	"fmt"
	"time"
)

type MergeResult struct {
	Manifest      Manifest
	FastForward   bool
	AlreadyMerged bool
}

type MergeConflictError struct {
	Paths []string
}

func (e *MergeConflictError) Error() string {
	return fmt.Sprintf("merge conflict in %d path(s): %v", len(e.Paths), e.Paths)
}

// Merge performs a three-way tree merge. Because MIT primarily manages binary
// assets, paths changed differently on both sides are reported without
// modifying the index or working tree.
func (r *Repository) Merge(ctx context.Context, revision, message string) (MergeResult, error) {
	var result MergeResult
	status, err := r.WorktreeStatus(ctx)
	if err != nil {
		return result, err
	}
	if status.Head == "" {
		return result, errors.New("cannot merge without a current commit")
	}
	if status.Branch == "" {
		return result, errors.New("cannot merge into detached HEAD")
	}
	if len(status.Staged) != 0 || len(status.Unstaged) != 0 {
		return result, errors.New("cannot merge with staged or unstaged changes")
	}
	ours, err := r.loadManifest(status.Head)
	if err != nil {
		return result, err
	}
	theirs, err := r.resolveManifest(revision)
	if err != nil {
		return result, err
	}
	if ours.ID == theirs.ID {
		result.Manifest, result.AlreadyMerged = ours, true
		return result, nil
	}
	if ancestor, err := r.isAncestor(ours.ID, theirs.ID); err != nil {
		return result, err
	} else if ancestor {
		targetFiles := fileMap(mustFiles(r, theirs))
		for _, path := range status.Untracked {
			if _, conflict := targetFiles[path]; conflict {
				return result, fmt.Errorf("untracked file would be overwritten by merge: %s", path)
			}
		}
		manifest, err := r.Reset(ctx, theirs.ID, ResetHard)
		result.Manifest, result.FastForward = manifest, err == nil
		return result, err
	}
	if ancestor, err := r.isAncestor(theirs.ID, ours.ID); err != nil {
		return result, err
	} else if ancestor {
		result.Manifest, result.AlreadyMerged = ours, true
		return result, nil
	}
	base, err := r.mergeBase(ours.ID, theirs.ID)
	if err != nil {
		return result, err
	}
	baseTree, err := r.manifestTreeID(base)
	if err != nil {
		return result, err
	}
	oursTree, err := r.manifestTreeID(ours)
	if err != nil {
		return result, err
	}
	theirsTree, err := r.manifestTreeID(theirs)
	if err != nil {
		return result, err
	}
	mergedTree, conflicts, err := r.mergeTreeIDs(baseTree, oursTree, theirsTree)
	if err != nil {
		return result, err
	}
	if len(conflicts) != 0 {
		return result, &MergeConflictError{Paths: conflicts}
	}
	merged, err := r.flattenTree(mergedTree)
	if err != nil {
		return result, err
	}
	mergedMap := fileMap(merged)
	oursMap := fileMap(mustFiles(r, ours))
	for _, path := range status.Untracked {
		if _, inMerged := mergedMap[path]; inMerged {
			if _, alreadyTracked := oursMap[path]; !alreadyTracked {
				return result, fmt.Errorf("untracked file would be overwritten by merge: %s", path)
			}
		}
	}
	if message == "" {
		message = fmt.Sprintf("Merge %s into %s", revision, status.Branch)
	}
	manifest := Manifest{
		Version:      manifestVersionTree,
		Parent:       ours.ID,
		MergeParents: []string{theirs.ID},
		CreatedAt:    time.Now().UTC(),
		Message:      message,
		Tree:         mergedTree,
		Files:        merged,
	}
	for _, file := range merged {
		manifest.LogicalSize += file.Size
	}
	manifest.ID = manifestID(manifest)
	lock, err := r.lock("merge")
	if err != nil {
		return result, err
	}
	writeErr := r.writeManifest(manifest)
	_ = lock.Release()
	if writeErr != nil {
		return result, writeErr
	}
	checkedOut, err := r.Reset(ctx, manifest.ID, ResetHard)
	if err != nil {
		return result, err
	}
	checkedOut.Files = merged
	result.Manifest = checkedOut
	return result, nil
}

func mustFiles(r *Repository, m Manifest) []File {
	if m.Version < manifestVersionTree {
		return m.Files
	}
	files, _ := r.manifestFiles(m)
	return files
}

func (r *Repository) mergeBase(left, right string) (Manifest, error) {
	leftDistances, err := r.ancestorDistances(left)
	if err != nil {
		return Manifest{}, err
	}
	rightDistances, err := r.ancestorDistances(right)
	if err != nil {
		return Manifest{}, err
	}
	bestID, bestDistance := "", int(^uint(0)>>1)
	for id, leftDistance := range leftDistances {
		if rightDistance, ok := rightDistances[id]; ok && leftDistance+rightDistance < bestDistance {
			bestID, bestDistance = id, leftDistance+rightDistance
		}
	}
	if bestID == "" {
		return Manifest{}, errors.New("refusing to merge unrelated histories")
	}
	return r.loadManifest(bestID)
}

func (r *Repository) ancestorDistances(start string) (map[string]int, error) {
	distances := make(map[string]int)
	type item struct {
		id       string
		distance int
	}
	queue := []item{{id: start}}
	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]
		if old, seen := distances[current.id]; seen && old <= current.distance {
			continue
		}
		distances[current.id] = current.distance
		manifest, err := r.loadManifest(current.id)
		if err != nil {
			return nil, err
		}
		for _, parent := range manifestParents(manifest) {
			queue = append(queue, item{id: parent, distance: current.distance + 1})
		}
	}
	return distances, nil
}

func manifestParents(manifest Manifest) []string {
	parents := make([]string, 0, 1+len(manifest.MergeParents))
	if manifest.Parent != "" {
		parents = append(parents, manifest.Parent)
	}
	parents = append(parents, manifest.MergeParents...)
	return parents
}
