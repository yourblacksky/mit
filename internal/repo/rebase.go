package repo

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// RebaseResult reports the outcome of a rebase.
type RebaseResult struct {
	Manifest    Manifest // new head after the rebase
	Rewritten   int      // number of replayed commits
	FastForward bool
	UpToDate    bool
}

// Rebase replays the first-parent commits of the current branch that are not
// reachable from onto on top of onto, then moves the branch. Merge commits on
// the first-parent chain are replayed as regular commits (their tree change
// relative to their first parent), matching Git's default flattening.
//
// If a replayed commit conflicts, Rebase returns a MergeConflictError without
// moving HEAD or touching the working tree; intermediate snapshots that were
// already written stay in the object store and are harmless.
func (r *Repository) Rebase(ctx context.Context, onto string) (RebaseResult, error) {
	var result RebaseResult
	status, err := r.WorktreeStatus(ctx)
	if err != nil {
		return result, err
	}
	if status.Head == "" {
		return result, errors.New("cannot rebase without a current commit")
	}
	if status.Branch == "" {
		return result, errors.New("cannot rebase a detached HEAD")
	}
	if len(status.Staged) != 0 || len(status.Unstaged) != 0 {
		return result, errors.New("cannot rebase with staged or unstaged changes")
	}
	if _, pending, err := r.loadMergeState(); err != nil {
		return result, err
	} else if pending {
		return result, errors.New("cannot rebase while a merge is in progress (MERGE_STATE exists)")
	}
	head, err := r.loadManifest(status.Head)
	if err != nil {
		return result, err
	}
	ontoManifest, err := r.resolveManifest(onto)
	if err != nil {
		return result, err
	}
	if head.ID == ontoManifest.ID {
		result.Manifest, result.UpToDate = head, true
		return result, nil
	}
	if ancestor, err := r.isAncestor(ontoManifest.ID, head.ID); err != nil {
		return result, err
	} else if ancestor {
		result.Manifest, result.UpToDate = head, true
		return result, nil
	}
	if ancestor, err := r.isAncestor(head.ID, ontoManifest.ID); err != nil {
		return result, err
	} else if ancestor {
		manifest, err := r.Reset(ctx, ontoManifest.ID, ResetHard)
		result.Manifest, result.FastForward = manifest, err == nil
		return result, err
	}
	base, err := r.mergeBase(head.ID, ontoManifest.ID)
	if err != nil {
		return result, err
	}
	// First-parent chain from head back to (excluding) the merge base,
	// oldest first.
	var chain []Manifest
	for current := head; current.ID != base.ID; {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		chain = append(chain, current)
		if current.Parent == "" {
			return result, errors.New("rebase chain reached the root without hitting the merge base")
		}
		if current, err = r.loadManifest(current.Parent); err != nil {
			return result, err
		}
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}

	newHeadID := ontoManifest.ID
	newHeadTree, err := r.manifestTreeID(ontoManifest)
	if err != nil {
		return result, err
	}
	for _, commit := range chain {
		parent, err := r.loadManifest(commit.Parent)
		if err != nil {
			return result, err
		}
		parentTree, err := r.manifestTreeID(parent)
		if err != nil {
			return result, err
		}
		commitTree, err := r.manifestTreeID(commit)
		if err != nil {
			return result, err
		}
		mergedTree, outcome, err := r.mergeTreeIDs(parentTree, newHeadTree, commitTree,
			mergeLabels{ours: "HEAD", theirs: shortHash(commit.ID)})
		if err != nil {
			return result, err
		}
		if conflicts := outcome.conflicts(); len(conflicts) != 0 {
			return result, &MergeConflictError{
				Paths: conflicts,
				Text:  len(outcome.binaryConflicts) == 0,
			}
		}
		if mergedTree == newHeadTree {
			continue // the change is already contained upstream; drop the empty commit
		}
		files, err := r.flattenTree(mergedTree)
		if err != nil {
			return result, err
		}
		replayed := Manifest{
			Version:   manifestVersionTree,
			Parent:    newHeadID,
			CreatedAt: time.Now().UTC(),
			Message:   commit.Message,
			Tree:      mergedTree,
			Files:     files,
		}
		for _, file := range files {
			replayed.LogicalSize += file.Size
		}
		replayed.ID = r.manifestID(replayed)
		if err := r.writeManifest(replayed); err != nil {
			return result, err
		}
		newHeadID, newHeadTree = replayed.ID, mergedTree
		result.Rewritten++
	}
	manifest, err := r.Reset(ctx, newHeadID, ResetHard)
	if err != nil {
		return result, fmt.Errorf("rebase replayed %d commits but could not move the branch: %w", result.Rewritten, err)
	}
	result.Manifest = manifest
	return result, nil
}
