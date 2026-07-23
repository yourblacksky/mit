package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// StashEntry is one saved worktree state. Stash states are ordinary commit
// objects whose parent is the commit they were taken from; a small JSON stack
// plus the refs/stash reference make them discoverable.
type StashEntry struct {
	ID        string    `json:"id"`
	Message   string    `json:"message"`
	Branch    string    `json:"branch"`
	CreatedAt time.Time `json:"created_at"`
}

type stashStack struct {
	Version int          `json:"version"`
	Entries []StashEntry `json:"entries"`
}

func (r *Repository) stashPath() string {
	return filepath.Join(r.MetaDir, "stash.json")
}

func (r *Repository) loadStash() (stashStack, error) {
	stack := stashStack{Version: 1}
	raw, err := os.ReadFile(r.stashPath())
	if errors.Is(err, fs.ErrNotExist) {
		return stack, nil
	}
	if err != nil {
		return stack, err
	}
	if err := json.Unmarshal(raw, &stack); err != nil {
		return stack, fmt.Errorf("decode stash: %w", err)
	}
	return stack, nil
}

func (r *Repository) saveStash(stack stashStack) error {
	stack.Version = 1
	raw, err := json.MarshalIndent(stack, "", "  ")
	if err != nil {
		return err
	}
	return atomicReplace(r.stashPath(), append(raw, '\n'), 0o644)
}

func (r *Repository) updateStashRef(stack stashStack) error {
	path := filepath.Join(r.MetaDir, "refs", "stash")
	if len(stack.Entries) == 0 {
		err := os.Remove(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return atomicReplace(path, []byte(stack.Entries[0].ID+"\n"), 0o644)
}

// StashPush saves the current tracked worktree state (staged and unstaged
// changes; untracked files are not included) as a stash commit and restores
// the worktree to HEAD. It returns false when there is nothing to save.
func (r *Repository) StashPush(ctx context.Context, message string) (StashEntry, bool, error) {
	var entry StashEntry
	head, err := r.Head()
	if err != nil {
		return entry, false, err
	}
	if head.ID == "" {
		return entry, false, errors.New("cannot stash without a commit")
	}
	headManifest, err := r.loadManifest(head.ID)
	if err != nil {
		return entry, false, err
	}
	index, err := r.loadIndex()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return entry, false, err
	}

	// Capture the tracked worktree state: every indexed path as it currently
	// exists on disk (missing paths are deletions).
	var files []File
	for _, tracked := range index.Files {
		if err := ctx.Err(); err != nil {
			return entry, false, err
		}
		abs, err := safeJoin(r.Root, tracked.Path)
		if err != nil {
			return entry, false, err
		}
		info, err := os.Lstat(abs)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return entry, false, err
		}
		file, _, _, err := r.ingestPath(abs, tracked.Path, info)
		if err != nil {
			return entry, false, err
		}
		files = append(files, file)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	tree, err := r.buildTree(files, true)
	if err != nil {
		return entry, false, err
	}
	headTree, err := r.manifestTreeID(headManifest)
	if err != nil {
		return entry, false, err
	}
	if tree == headTree {
		return entry, false, nil
	}
	branch := head.Branch
	if branch == "" {
		branch = "(no branch)"
	}
	if message == "" {
		message = fmt.Sprintf("WIP on %s: %s %s", branch, shortHash(head.ID), headManifest.Message)
	} else {
		message = fmt.Sprintf("On %s: %s", branch, message)
	}
	manifest := Manifest{
		Version:   manifestVersionTree,
		Parent:    head.ID,
		CreatedAt: time.Now().UTC(),
		Message:   message,
		Tree:      tree,
		Files:     files,
	}
	for _, file := range files {
		manifest.LogicalSize += file.Size
	}
	manifest.ID = r.manifestID(manifest)
	if err := r.writeManifest(manifest); err != nil {
		return entry, false, err
	}
	stack, err := r.loadStash()
	if err != nil {
		return entry, false, err
	}
	entry = StashEntry{ID: manifest.ID, Message: message, Branch: head.Branch, CreatedAt: manifest.CreatedAt}
	stack.Entries = append([]StashEntry{entry}, stack.Entries...)
	if err := r.saveStash(stack); err != nil {
		return entry, false, err
	}
	if err := r.updateStashRef(stack); err != nil {
		return entry, false, err
	}
	if _, err := r.Reset(ctx, head.ID, ResetHard); err != nil {
		return entry, false, err
	}
	return entry, true, nil
}

// StashList returns the stash stack, newest entry first.
func (r *Repository) StashList() ([]StashEntry, error) {
	stack, err := r.loadStash()
	if err != nil {
		return nil, err
	}
	return stack.Entries, nil
}

// StashApply merges a stash entry into the current worktree without moving
// HEAD or the index, so stashed changes reappear as unstaged modifications.
// Text conflicts are applied with conflict markers and reported as a
// MergeConflictError; the entry stays on the stack in that case.
func (r *Repository) StashApply(ctx context.Context, position int) (StashEntry, error) {
	stack, err := r.loadStash()
	if err != nil {
		return StashEntry{}, err
	}
	if position < 0 || position >= len(stack.Entries) {
		return StashEntry{}, fmt.Errorf("stash@{%d} is not a valid reference", position)
	}
	entry := stack.Entries[position]
	status, err := r.WorktreeStatus(ctx)
	if err != nil {
		return StashEntry{}, err
	}
	if len(status.Staged) != 0 || len(status.Unstaged) != 0 {
		return StashEntry{}, errors.New("cannot apply a stash with staged or unstaged changes")
	}
	if status.Head == "" {
		return StashEntry{}, errors.New("cannot apply a stash without a current commit")
	}
	stash, err := r.loadManifest(entry.ID)
	if err != nil {
		return StashEntry{}, err
	}
	if stash.Parent == "" {
		return StashEntry{}, fmt.Errorf("stash entry %s has no base commit", shortHash(entry.ID))
	}
	base, err := r.loadManifest(stash.Parent)
	if err != nil {
		return StashEntry{}, err
	}
	headManifest, err := r.loadManifest(status.Head)
	if err != nil {
		return StashEntry{}, err
	}
	baseTree, err := r.manifestTreeID(base)
	if err != nil {
		return StashEntry{}, err
	}
	oursTree, err := r.manifestTreeID(headManifest)
	if err != nil {
		return StashEntry{}, err
	}
	theirsTree, err := r.manifestTreeID(stash)
	if err != nil {
		return StashEntry{}, err
	}
	mergedTree, outcome, err := r.mergeTreeIDs(baseTree, oursTree, theirsTree,
		mergeLabels{ours: "Updated upstream", theirs: "Stashed changes"})
	if err != nil {
		return StashEntry{}, err
	}
	if len(outcome.binaryConflicts) != 0 {
		return StashEntry{}, &MergeConflictError{Paths: outcome.binaryConflicts}
	}
	merged, err := r.flattenTree(mergedTree)
	if err != nil {
		return StashEntry{}, err
	}
	var logicalSize int64
	for _, file := range merged {
		logicalSize += file.Size
	}
	// Apply the merged tree to the worktree only; the index stays at HEAD so
	// the stashed changes show up as unstaged modifications.
	if err := r.checkoutFiles(ctx, stash.ID, "", merged, logicalSize, false, headKeep, false, ""); err != nil {
		return StashEntry{}, err
	}
	if len(outcome.textConflicts) != 0 {
		return entry, &MergeConflictError{Paths: outcome.textConflicts, Text: true}
	}
	return entry, nil
}

// StashDrop removes an entry from the stash stack.
func (r *Repository) StashDrop(position int) (StashEntry, error) {
	stack, err := r.loadStash()
	if err != nil {
		return StashEntry{}, err
	}
	if position < 0 || position >= len(stack.Entries) {
		return StashEntry{}, fmt.Errorf("stash@{%d} is not a valid reference", position)
	}
	entry := stack.Entries[position]
	stack.Entries = append(stack.Entries[:position], stack.Entries[position+1:]...)
	if err := r.saveStash(stack); err != nil {
		return StashEntry{}, err
	}
	if err := r.updateStashRef(stack); err != nil {
		return StashEntry{}, err
	}
	return entry, nil
}

// StashPop applies an entry and drops it when the apply is clean. Conflicted
// entries stay on the stack, matching Git's behavior.
func (r *Repository) StashPop(ctx context.Context, position int) (StashEntry, error) {
	entry, err := r.StashApply(ctx, position)
	if err != nil {
		return entry, err
	}
	return r.StashDrop(position)
}
