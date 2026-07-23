package repo

import (
	"sort"
)

// diffTreeIDs compares two trees, descending only into subtrees whose hashes
// differ, so the cost is proportional to the changed directories.
func (r *Repository) diffTreeIDs(oldID, newID string) ([]DiffEntry, error) {
	var result []DiffEntry
	if err := r.diffTreesRecursive(oldID, newID, "", &result); err != nil {
		return nil, err
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result, nil
}
func (r *Repository) diffTreesRecursive(oldID, newID, prefix string, out *[]DiffEntry) error {
	if oldID == newID {
		return nil
	}
	oldTree, err := r.loadTreeOrEmpty(oldID)
	if err != nil {
		return err
	}
	newTree, err := r.loadTreeOrEmpty(newID)
	if err != nil {
		return err
	}
	oldEntries, newEntries := oldTree.entryMap(), newTree.entryMap()
	names := make([]string, 0, len(oldEntries)+len(newEntries))
	for name := range oldEntries {
		names = append(names, name)
	}
	for name := range newEntries {
		if _, ok := oldEntries[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		oldEntry, oldOK := oldEntries[name]
		newEntry, newOK := newEntries[name]
		if oldOK && newOK && oldEntry == newEntry {
			continue
		}
		path := prefix + name
		oldIsTree := oldOK && oldEntry.Type == "tree"
		newIsTree := newOK && newEntry.Type == "tree"
		switch {
		case oldIsTree || newIsTree:
			oldChild, newChild := "", ""
			if oldIsTree {
				oldChild = oldEntry.ID
			}
			if newIsTree {
				newChild = newEntry.ID
			}
			// A tree replacing a blob (or the reverse) reports the directory
			// side recursively and the file side as a delete/add pair.
			if oldOK && !oldIsTree {
				if err := r.appendBlobDiff(oldEntry.ID, "", path, out); err != nil {
					return err
				}
			}
			if err := r.diffTreesRecursive(oldChild, newChild, path+"/", out); err != nil {
				return err
			}
			if newOK && !newIsTree {
				if err := r.appendBlobDiff("", newEntry.ID, path, out); err != nil {
					return err
				}
			}
		default:
			oldBlob, newBlob := "", ""
			if oldOK {
				oldBlob = oldEntry.ID
			}
			if newOK {
				newBlob = newEntry.ID
			}
			if err := r.appendBlobDiff(oldBlob, newBlob, path, out); err != nil {
				return err
			}
		}
	}
	return nil
}
func (r *Repository) appendBlobDiff(oldBlobID, newBlobID, path string, out *[]DiffEntry) error {
	var oldSize, newSize int64
	if oldBlobID != "" {
		blob, err := r.loadBlob(oldBlobID)
		if err != nil {
			return err
		}
		oldSize = blob.Size
	}
	if newBlobID != "" {
		blob, err := r.loadBlob(newBlobID)
		if err != nil {
			return err
		}
		newSize = blob.Size
	}
	switch {
	case oldBlobID == "":
		*out = append(*out, DiffEntry{Code: "A", Path: path, NewSize: newSize})
	case newBlobID == "":
		*out = append(*out, DiffEntry{Code: "D", Path: path, OldSize: oldSize})
	default:
		*out = append(*out, DiffEntry{Code: "M", Path: path, OldSize: oldSize, NewSize: newSize})
	}
	return nil
}
