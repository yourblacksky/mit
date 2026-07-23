package repo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// storeTreeRaw validates and stores an uploaded tree object.
func (r *Repository) storeTreeRaw(id string, raw []byte) (bool, error) {
	var tree Tree
	if err := json.Unmarshal(raw, &tree); err != nil {
		return false, err
	}
	if tree.Version != treeVersion || r.treeID(tree) != id {
		return false, errors.New("tree checksum or format is invalid")
	}
	if err := validateTreeEntries(tree.Entries); err != nil {
		return false, err
	}
	_, statErr := os.Stat(r.treePath(id))
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return false, statErr
	}
	batch, err := r.newMetaBatch()
	if err != nil {
		return false, err
	}
	if _, err := batch.addTree(tree); err != nil {
		return false, err
	}
	if err := batch.flush(); err != nil {
		return false, err
	}
	return errors.Is(statErr, fs.ErrNotExist), nil
}

// storeBlobRaw validates and stores an uploaded blob object.
func (r *Repository) storeBlobRaw(id string, raw []byte) (bool, error) {
	var blob Blob
	if err := json.Unmarshal(raw, &blob); err != nil {
		return false, err
	}
	if blob.Version != blobVersion || r.blobID(blob) != id {
		return false, errors.New("blob checksum or format is invalid")
	}
	if blob.Size < 0 || !validHash(blob.SHA256) {
		return false, errors.New("blob size or checksum is invalid")
	}
	var size int64
	for _, chunk := range blob.Chunks {
		if !validHash(chunk.ID) || chunk.Size < 0 {
			return false, errors.New("invalid chunk in blob")
		}
		size += int64(chunk.Size)
	}
	if size != blob.Size {
		return false, errors.New("blob size mismatch")
	}
	_, statErr := os.Stat(r.blobPath(id))
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return false, statErr
	}
	batch, err := r.newMetaBatch()
	if err != nil {
		return false, err
	}
	if _, err := batch.addBlob(blob); err != nil {
		return false, err
	}
	if err := batch.flush(); err != nil {
		return false, err
	}
	return errors.Is(statErr, fs.ErrNotExist), nil
}
func (r *Repository) hasObject(id string) bool {
	if _, ok := r.packIndex[id]; ok {
		return true
	}
	_, err := os.Stat(r.objectPath(id))
	return err == nil
}
func (r *Repository) storeRawObject(id string, raw []byte) (bool, error) {
	if !validHash(id) {
		return false, errors.New("invalid object id")
	}
	r.codecMu.Lock()
	_, err := decodeObject(id, raw, r.decoder, r.hashAlgo)
	r.codecMu.Unlock()
	if err != nil {
		return false, err
	}
	if r.hasObject(id) {
		return false, nil
	}
	path := r.objectPath(id)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if err := atomicWrite(path, raw, 0o444); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
func (r *Repository) storeSnapshot(id string, raw []byte) (bool, error) {
	var manifest Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return false, err
	}
	validVersion := manifest.Version == manifestVersionFlat || manifest.Version == manifestVersionTree
	if !validVersion || manifest.ID != id || r.manifestID(manifest) != id {
		return false, errors.New("snapshot checksum or format is invalid")
	}
	if manifest.Version >= manifestVersionTree {
		// The tree/blob closure is fully validated when a branch reference is
		// updated; here we only require a well-formed root reference.
		if !validHash(manifest.Tree) {
			return false, errors.New("snapshot root tree is invalid")
		}
	}
	for _, file := range manifest.Files {
		if _, err := safeJoin(r.Root, file.Path); err != nil {
			return false, err
		}
		var size int64
		for _, chunk := range file.Chunks {
			if !validHash(chunk.ID) || chunk.Size < 0 {
				return false, fmt.Errorf("invalid chunk in %s", file.Path)
			}
			size += int64(chunk.Size)
		}
		if size != file.Size {
			return false, fmt.Errorf("file size mismatch in %s", file.Path)
		}
	}
	path := r.snapshotPath(id)
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err := atomicWrite(path, append([]byte(nil), raw...), 0o444); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
func (r *Repository) updateRemoteRef(name string, update refUpdateRequest) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	lock, err := r.lock("http ref update")
	if err != nil {
		return err
	}
	defer lock.Release()
	if _, err := r.loadManifest(update.New); err != nil {
		return fmt.Errorf("new commit is unavailable: %w", err)
	}
	current, err := r.readRef("heads", name)
	if errors.Is(err, fs.ErrNotExist) {
		current = ""
	} else if err != nil {
		return err
	}
	if !update.Force && current != update.Old {
		return fmt.Errorf("reference changed: expected %s, found %s", shortHash(update.Old), shortHash(current))
	}
	if !update.Force && current != "" {
		ancestor, err := r.isAncestor(current, update.New)
		if err != nil {
			return err
		}
		if !ancestor {
			return errors.New("non-fast-forward update rejected")
		}
	}
	validationStop := current
	if update.Force {
		validationStop = ""
	}
	if err := r.validateCommitClosure(update.New, validationStop); err != nil {
		return err
	}
	path := filepath.Join(r.MetaDir, "refs", "heads", filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicReplace(path, []byte(update.New+"\n"), 0o644)
}
func (r *Repository) validateCommitClosure(commit, stop string) error {
	state := make(map[string]uint8)
	reachedStop := stop == ""
	var visit func(string) error
	visit = func(commit string) error {
		if commit == "" {
			return nil
		}
		if commit == stop {
			reachedStop = true
			return nil
		}
		if state[commit] == 1 {
			return errors.New("snapshot parent cycle")
		}
		if state[commit] == 2 {
			return nil
		}
		state[commit] = 1
		manifest, err := r.loadManifest(commit)
		if err != nil {
			return fmt.Errorf("missing snapshot %s: %w", commit, err)
		}
		if manifest.Version >= manifestVersionTree {
			if err := r.validateTreeClosure(manifest.Tree); err != nil {
				return fmt.Errorf("snapshot %s: %w", commit, err)
			}
		} else {
			for _, file := range manifest.Files {
				if _, err := safeJoin(r.Root, file.Path); err != nil {
					return err
				}
				var size int64
				for _, chunk := range file.Chunks {
					if !validHash(chunk.ID) || chunk.Size < 0 {
						return fmt.Errorf("invalid chunk in %s", file.Path)
					}
					size += int64(chunk.Size)
					if !r.hasObject(chunk.ID) {
						return fmt.Errorf("object %s referenced by %s is missing", chunk.ID, file.Path)
					}
				}
				if size != file.Size {
					return fmt.Errorf("file size mismatch in %s", file.Path)
				}
			}
		}
		for _, parent := range manifestParents(manifest) {
			if err := visit(parent); err != nil {
				return err
			}
		}
		state[commit] = 2
		return nil
	}
	if err := visit(commit); err != nil {
		return err
	}
	if !reachedStop {
		return fmt.Errorf("new history does not contain expected commit %s", shortHash(stop))
	}
	return nil
}

// validateTreeClosure recursively validates that a tree closure is complete on
// the server: every tree/blob exists, paths are safe, chunk references are
// well-formed, sizes add up, and every referenced chunk object is present.
func (r *Repository) validateTreeClosure(rootID string) error {
	if rootID == "" {
		return errors.New("snapshot has no root tree")
	}
	state := make(map[string]uint8)
	var walk func(id, prefix string) error
	walk = func(id, prefix string) error {
		if state[id] == 1 {
			return errors.New("tree cycle detected")
		}
		if state[id] == 2 {
			return nil
		}
		state[id] = 1
		tree, err := r.loadTree(id)
		if err != nil {
			return fmt.Errorf("missing or invalid tree %s", id)
		}
		for _, entry := range tree.Entries {
			path := prefix + entry.Name
			if _, err := safeJoin(r.Root, path); err != nil {
				return err
			}
			if entry.Type == "tree" {
				if err := walk(entry.ID, path+"/"); err != nil {
					return err
				}
				continue
			}
			blob, err := r.loadBlob(entry.ID)
			if err != nil {
				return fmt.Errorf("missing or invalid blob %s", entry.ID)
			}
			var size int64
			for _, chunk := range blob.Chunks {
				if !validHash(chunk.ID) || chunk.Size < 0 {
					return fmt.Errorf("invalid chunk in %s", path)
				}
				size += int64(chunk.Size)
				if !r.hasObject(chunk.ID) {
					return fmt.Errorf("object %s referenced by %s is missing", chunk.ID, path)
				}
			}
			if size != blob.Size {
				return fmt.Errorf("file size mismatch in %s", path)
			}
		}
		state[id] = 2
		return nil
	}
	return walk(rootID, "")
}
func (r *Repository) isAncestor(ancestor, descendant string) (bool, error) {
	queue := []string{descendant}
	seen := make(map[string]bool)
	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]
		if current == "" {
			continue
		}
		if current == ancestor {
			return true, nil
		}
		if seen[current] {
			continue
		}
		seen[current] = true
		manifest, err := r.loadManifest(current)
		if err != nil {
			return false, err
		}
		queue = append(queue, manifestParents(manifest)...)
	}
	return false, nil
}
