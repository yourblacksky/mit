package repo

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Manifest format versions.
const (
	manifestVersionFlat = 1 // full inline file list (legacy)
	manifestVersionTree = 2 // root tree hash; files live in tree/blob objects

	treeVersion = 1
	blobVersion = 1
)

// Blob is the content-addressed record of one file's metadata and chunk list.
// Unchanged files are shared across trees by hash, so commits that only touch
// one directory do not duplicate the metadata of every other file.
type Blob struct {
	Version int        `json:"version"`
	Mode    uint32     `json:"mode"`
	Size    int64      `json:"size"`
	SHA256  string     `json:"sha256"`
	Chunks  []ChunkRef `json:"chunks,omitempty"`
}

// TreeEntry names one child of a directory: either a blob (file) or a tree
// (subdirectory). Entries are stored sorted by name so the canonical encoding
// and therefore the tree ID are deterministic.
type TreeEntry struct {
	Name string `json:"name"`
	Type string `json:"type"` // "blob" or "tree"
	ID   string `json:"id"`
}

// Tree is a content-addressed directory object. A commit references the root
// tree; subtrees form a Merkle DAG down to blobs.
type Tree struct {
	Version int         `json:"version"`
	Entries []TreeEntry `json:"entries,omitempty"`
}

func blobFromFile(file File) Blob {
	return Blob{
		Version: blobVersion, Mode: file.Mode, Size: file.Size,
		SHA256: file.SHA256, Chunks: file.Chunks,
	}
}

func fileFromBlob(path string, blob Blob) File {
	return File{
		Path: path, Mode: blob.Mode, Size: blob.Size,
		SHA256: blob.SHA256, Chunks: blob.Chunks,
	}
}

func contentHash(value any) string {
	raw, _ := json.Marshal(value)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func blobID(blob Blob) string    { return contentHash(blob) }
func treeID(tree Tree) string    { return contentHash(tree) }
func emptyTreeID() string        { return treeID(Tree{Version: treeVersion}) }
func (t Tree) entryMap() map[string]TreeEntry {
	entries := make(map[string]TreeEntry, len(t.Entries))
	for _, entry := range t.Entries {
		entries[entry.Name] = entry
	}
	return entries
}

func (r *Repository) blobPath(id string) string {
	return filepath.Join(r.MetaDir, "blobs", id[:2], id[2:]+".json")
}

func (r *Repository) treePath(id string) string {
	return filepath.Join(r.MetaDir, "trees", id[:2], id[2:]+".json")
}

// writeBlob stores a blob object and returns its ID. Existing IDs are kept.
func (r *Repository) writeBlob(blob Blob) (string, error) {
	id := blobID(blob)
	raw, err := json.MarshalIndent(blob, "", "  ")
	if err != nil {
		return "", err
	}
	if err := r.storeMetaObject(r.blobPath(id), append(raw, '\n')); err != nil {
		return "", err
	}
	return id, nil
}

// writeTree stores a tree object and returns its ID. Children must already be
// stored (post-order construction).
func (r *Repository) writeTree(tree Tree) (string, error) {
	id := treeID(tree)
	raw, err := json.MarshalIndent(tree, "", "  ")
	if err != nil {
		return "", err
	}
	if err := r.storeMetaObject(r.treePath(id), append(raw, '\n')); err != nil {
		return "", err
	}
	return id, nil
}

func (r *Repository) storeMetaObject(path string, raw []byte) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := atomicWrite(path, raw, 0o444); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// loadBlob reads and checksum-verifies a blob object.
func (r *Repository) loadBlob(id string) (Blob, error) {
	var blob Blob
	if !validHash(id) {
		return blob, fmt.Errorf("invalid blob id %q", id)
	}
	raw, err := os.ReadFile(r.blobPath(id))
	if err != nil {
		return blob, fmt.Errorf("read blob %s: %w", id, err)
	}
	if err := json.Unmarshal(raw, &blob); err != nil {
		return blob, fmt.Errorf("decode blob %s: %w", id, err)
	}
	if blob.Version != blobVersion || blobID(blob) != id {
		return blob, fmt.Errorf("blob %s checksum or format is invalid", id)
	}
	return blob, nil
}

// loadTree reads and checksum-verifies a tree object.
func (r *Repository) loadTree(id string) (Tree, error) {
	var tree Tree
	if !validHash(id) {
		return tree, fmt.Errorf("invalid tree id %q", id)
	}
	raw, err := os.ReadFile(r.treePath(id))
	if err != nil {
		return tree, fmt.Errorf("read tree %s: %w", id, err)
	}
	if err := json.Unmarshal(raw, &tree); err != nil {
		return tree, fmt.Errorf("decode tree %s: %w", id, err)
	}
	if tree.Version != treeVersion || treeID(tree) != id {
		return tree, fmt.Errorf("tree %s checksum or format is invalid", id)
	}
	if err := validateTreeEntries(tree.Entries); err != nil {
		return tree, fmt.Errorf("tree %s: %w", id, err)
	}
	return tree, nil
}

func (r *Repository) hasTree(id string) bool {
	_, err := os.Stat(r.treePath(id))
	return err == nil
}

func (r *Repository) hasBlob(id string) bool {
	_, err := os.Stat(r.blobPath(id))
	return err == nil
}

func validateTreeEntries(entries []TreeEntry) error {
	for i, entry := range entries {
		if err := validateTreeEntryName(entry.Name); err != nil {
			return err
		}
		if entry.Type != "blob" && entry.Type != "tree" {
			return fmt.Errorf("invalid entry type %q for %q", entry.Type, entry.Name)
		}
		if !validHash(entry.ID) {
			return fmt.Errorf("invalid object id for %q", entry.Name)
		}
		if i > 0 && entries[i-1].Name >= entry.Name {
			return errors.New("entries are not sorted by name")
		}
	}
	return nil
}

func validateTreeEntryName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return fmt.Errorf("unsafe tree entry name %q", name)
	}
	return nil
}

// treeBuilder accumulates files into a nested directory structure.
type treeBuilder struct {
	files []File
	dirs  map[string]*treeBuilder
}

func (b *treeBuilder) insert(file File) {
	parts := strings.Split(file.Path, "/")
	node := b
	for _, part := range parts[:len(parts)-1] {
		if node.dirs == nil {
			node.dirs = make(map[string]*treeBuilder)
		}
		child, ok := node.dirs[part]
		if !ok {
			child = &treeBuilder{}
			node.dirs[part] = child
		}
		node = child
	}
	node.files = append(node.files, file)
}

// buildNode serializes one directory level. When store is true the blob and
// tree objects are written; otherwise only IDs are computed.
func (r *Repository) buildNode(node *treeBuilder, store bool) (string, error) {
	names := make([]string, 0, len(node.dirs)+len(node.files))
	for name := range node.dirs {
		names = append(names, name)
	}
	entries := make([]TreeEntry, 0, len(node.dirs)+len(node.files))
	sort.Strings(names)
	for _, name := range names {
		id, err := r.buildNode(node.dirs[name], store)
		if err != nil {
			return "", err
		}
		entries = append(entries, TreeEntry{Name: name, Type: "tree", ID: id})
	}
	fileEntries := make([]TreeEntry, 0, len(node.files))
	for _, file := range node.files {
		blob := blobFromFile(file)
		id := blobID(blob)
		if store {
			if _, err := r.writeBlob(blob); err != nil {
				return "", err
			}
		}
		fileEntries = append(fileEntries, TreeEntry{Name: filepath.Base(file.Path), Type: "blob", ID: id})
	}
	sort.Slice(fileEntries, func(i, j int) bool { return fileEntries[i].Name < fileEntries[j].Name })
	entries = mergeSortedEntries(entries, fileEntries)
	tree := Tree{Version: treeVersion, Entries: entries}
	if store {
		return r.writeTree(tree)
	}
	return treeID(tree), nil
}

// mergeSortedEntries merges two name-sorted entry slices, keeping the Git
// convention that subtree "d" and blob "d" cannot coexist in a valid tree; we
// simply order everything by name.
func mergeSortedEntries(a, b []TreeEntry) []TreeEntry {
	result := make([]TreeEntry, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i].Name <= b[j].Name {
			result = append(result, a[i])
			i++
		} else {
			result = append(result, b[j])
			j++
		}
	}
	return append(append(result, a[i:]...), b[j:]...)
}

// buildTree constructs (and stores, when store is true) the blob/tree objects
// for a sorted file list and returns the root tree ID.
func (r *Repository) buildTree(files []File, store bool) (string, error) {
	root := &treeBuilder{}
	for _, file := range files {
		root.insert(file)
	}
	return r.buildNode(root, store)
}

// manifestTreeID returns the root tree ID of a manifest, building and storing
// tree objects on the fly for legacy flat (v1) manifests.
func (r *Repository) manifestTreeID(m Manifest) (string, error) {
	if m.Version >= manifestVersionTree {
		if m.Tree == "" {
			return "", fmt.Errorf("snapshot %s has no root tree", m.ID)
		}
		return m.Tree, nil
	}
	return r.buildTree(m.Files, true)
}

// manifestFiles flattens a manifest into the classic sorted file list. Legacy
// manifests return their inline list; tree manifests are walked recursively.
func (r *Repository) manifestFiles(m Manifest) ([]File, error) {
	if m.Version < manifestVersionTree {
		return m.Files, nil
	}
	return r.flattenTree(m.Tree)
}

// flattenTree walks a tree recursively into a sorted file list.
func (r *Repository) flattenTree(rootID string) ([]File, error) {
	var files []File
	if rootID == "" {
		return files, nil
	}
	var walk func(id, prefix string) error
	walk = func(id, prefix string) error {
		tree, err := r.loadTree(id)
		if err != nil {
			return err
		}
		for _, entry := range tree.Entries {
			path := prefix + entry.Name
			switch entry.Type {
			case "tree":
				if err := walk(entry.ID, path+"/"); err != nil {
					return err
				}
			case "blob":
				blob, err := r.loadBlob(entry.ID)
				if err != nil {
					return err
				}
				files = append(files, fileFromBlob(path, blob))
			}
		}
		return nil
	}
	if err := walk(rootID, ""); err != nil {
		return nil, err
	}
	return files, nil
}

// walkTreeChunks collects the chunk IDs referenced by a tree without building
// the flat file list.
func (r *Repository) walkTreeChunks(rootID string, into map[string]struct{}) error {
	if rootID == "" {
		return nil
	}
	state := make(map[string]uint8)
	var walk func(id string) error
	walk = func(id string) error {
		if state[id] == 1 {
			return fmt.Errorf("tree cycle detected at %s", id)
		}
		if state[id] == 2 {
			return nil
		}
		state[id] = 1
		tree, err := r.loadTree(id)
		if err != nil {
			return err
		}
		for _, entry := range tree.Entries {
			if entry.Type == "tree" {
				if err := walk(entry.ID); err != nil {
					return err
				}
				continue
			}
			blob, err := r.loadBlob(entry.ID)
			if err != nil {
				return err
			}
			for _, chunk := range blob.Chunks {
				into[chunk.ID] = struct{}{}
			}
		}
		state[id] = 2
		return nil
	}
	return walk(rootID)
}

// verifyTree validates a tree closure (checksums via loadTree/loadBlob, chunk
// sizes, and safe paths) and collects referenced chunk IDs.
func (r *Repository) verifyTree(rootID, snapshotID string, referenced map[string]struct{}) error {
	if rootID == "" {
		return nil
	}
	state := make(map[string]uint8)
	var walk func(id, prefix string) error
	walk = func(id, prefix string) error {
		if state[id] == 1 {
			return fmt.Errorf("tree cycle detected at %s", id)
		}
		if state[id] == 2 {
			return nil
		}
		state[id] = 1
		tree, err := r.loadTree(id)
		if err != nil {
			return err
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
				return err
			}
			var total int64
			for _, chunk := range blob.Chunks {
				if !validHash(chunk.ID) || chunk.Size < 0 {
					return fmt.Errorf("invalid chunk in %s", path)
				}
				total += int64(chunk.Size)
				referenced[chunk.ID] = struct{}{}
			}
			if total != blob.Size {
				return fmt.Errorf("file size mismatch in snapshot %s: %s", snapshotID, path)
			}
		}
		state[id] = 2
		return nil
	}
	return walk(rootID, "")
}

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

func (r *Repository) loadTreeOrEmpty(id string) (Tree, error) {
	if id == "" {
		return Tree{Version: treeVersion}, nil
	}
	return r.loadTree(id)
}

// mergeLabels names the two sides inside conflict markers.
type mergeLabels struct {
	ours   string
	theirs string
}

// mergeOutcome accumulates the result of a recursive tree merge.
type mergeOutcome struct {
	textConflicts   []string
	binaryConflicts []string
	markers         map[string]string // conflicted path -> blob ID with markers
}

func (o *mergeOutcome) conflicts() []string {
	if len(o.binaryConflicts) != 0 {
		return o.binaryConflicts
	}
	return o.textConflicts
}

// mergeTreeIDs performs a three-way merge of two trees against their common
// ancestor. Equal subtree hashes short-circuit whole directories. Text files
// modified on both sides are merged line by line; conflicts keep conflict
// markers in a synthesized blob recorded in the outcome.
func (r *Repository) mergeTreeIDs(baseID, oursID, theirsID string, labels mergeLabels) (string, *mergeOutcome, error) {
	outcome := &mergeOutcome{markers: make(map[string]string)}
	merged, err := r.mergeTreesRecursive(baseID, oursID, theirsID, "", labels, outcome)
	if err != nil {
		return "", nil, err
	}
	sort.Strings(outcome.textConflicts)
	sort.Strings(outcome.binaryConflicts)
	if len(outcome.binaryConflicts) != 0 {
		return "", outcome, nil
	}
	return merged, outcome, nil
}

func (r *Repository) mergeTreesRecursive(baseID, oursID, theirsID, prefix string, labels mergeLabels, outcome *mergeOutcome) (string, error) {
	switch {
	case oursID == theirsID:
		return oursID, nil
	case baseID == oursID:
		return theirsID, nil
	case baseID == theirsID:
		return oursID, nil
	}
	baseTree, err := r.loadTreeOrEmpty(baseID)
	if err != nil {
		return "", err
	}
	oursTree, err := r.loadTreeOrEmpty(oursID)
	if err != nil {
		return "", err
	}
	theirsTree, err := r.loadTreeOrEmpty(theirsID)
	if err != nil {
		return "", err
	}
	baseEntries, oursEntries, theirsEntries := baseTree.entryMap(), oursTree.entryMap(), theirsTree.entryMap()
	names := make(map[string]bool, len(baseEntries)+len(oursEntries)+len(theirsEntries))
	for name := range baseEntries {
		names[name] = true
	}
	for name := range oursEntries {
		names[name] = true
	}
	for name := range theirsEntries {
		names[name] = true
	}
	ordered := make([]string, 0, len(names))
	for name := range names {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)

	var mergedEntries []TreeEntry
	var conflicts []string
	for _, name := range ordered {
		baseEntry, baseOK := baseEntries[name]
		oursEntry, oursOK := oursEntries[name]
		theirsEntry, theirsOK := theirsEntries[name]
		path := prefix + name

		oursTreeEntry := oursOK && oursEntry.Type == "tree"
		theirsTreeEntry := theirsOK && theirsEntry.Type == "tree"
		if oursTreeEntry || theirsTreeEntry {
			// Type changes between file and directory cannot be reconciled.
			if (oursOK && !oursTreeEntry && theirsOK && theirsTreeEntry) ||
				(theirsOK && !theirsTreeEntry && oursOK && oursTreeEntry) ||
				(baseOK && baseEntry.Type == "tree" && ((oursOK && !oursTreeEntry) || (theirsOK && !theirsTreeEntry))) {
				if !optionalEntryEqual(oursEntry, oursOK, theirsEntry, theirsOK) {
					outcome.binaryConflicts = append(outcome.binaryConflicts, path)
					continue
				}
			}
			childBase := ""
			if baseOK && baseEntry.Type == "tree" {
				childBase = baseEntry.ID
			}
			childOurs, childTheirs := "", ""
			if oursTreeEntry {
				childOurs = oursEntry.ID
			}
			if theirsTreeEntry {
				childTheirs = theirsEntry.ID
			}
			mergedChild, err := r.mergeTreesRecursive(childBase, childOurs, childTheirs, path+"/", labels, outcome)
			if err != nil {
				return "", err
			}
			if mergedChild != "" {
				mergedEntries = append(mergedEntries, TreeEntry{Name: name, Type: "tree", ID: mergedChild})
			}
			continue
		}

		merged, keep, err := r.mergeBlobEntries(baseEntry, baseOK, oursEntry, oursOK, theirsEntry, theirsOK, path, labels, outcome)
		if err != nil {
			return "", err
		}
		if keep {
			mergedEntries = append(mergedEntries, TreeEntry{Name: name, Type: "blob", ID: merged})
		}
	}
	if len(outcome.binaryConflicts) != 0 || len(conflicts) != 0 {
		return "", nil
	}
	id, err := r.writeTree(Tree{Version: treeVersion, Entries: mergedEntries})
	if err != nil {
		return "", err
	}
	return id, nil
}

func optionalEntryEqual(a TreeEntry, aOK bool, b TreeEntry, bOK bool) bool {
	return aOK == bOK && (!aOK || a == b)
}

// mergeBlobEntries applies the file-level three-way rule. When both sides
// changed a text file relative to the base, it runs a line-level diff3 merge
// and stores the merged (or conflict-marked) content as a new blob.
func (r *Repository) mergeBlobEntries(baseEntry TreeEntry, baseOK bool, oursEntry TreeEntry, oursOK bool, theirsEntry TreeEntry, theirsOK bool, path string, labels mergeLabels, outcome *mergeOutcome) (string, bool, error) {
	switch {
	case optionalEntryEqual(oursEntry, oursOK, theirsEntry, theirsOK):
		return oursEntry.ID, oursOK, nil
	case optionalEntryEqual(oursEntry, oursOK, baseEntry, baseOK):
		return theirsEntry.ID, theirsOK, nil
	case optionalEntryEqual(theirsEntry, theirsOK, baseEntry, baseOK):
		return oursEntry.ID, oursOK, nil
	}
	// Both sides changed the path relative to the base. Only attempt content
	// merge when the file exists on both sides; modify/delete stays a
	// whole-file conflict.
	if !oursOK || !theirsOK {
		outcome.binaryConflicts = append(outcome.binaryConflicts, path)
		return "", false, nil
	}
	mergedID, clean, err := r.mergeBlobContents(baseEntry, baseOK, oursEntry, theirsEntry, path, labels)
	if err != nil {
		return "", false, err
	}
	if mergedID == "" {
		outcome.binaryConflicts = append(outcome.binaryConflicts, path)
		return "", false, nil
	}
	if !clean {
		outcome.textConflicts = append(outcome.textConflicts, path)
		outcome.markers[path] = mergedID
	}
	return mergedID, true, nil
}

// mergeBlobContents assembles base/ours/theirs file contents and attempts a
// line-level merge. It returns "" when content merge is not applicable
// (binary data or oversized inputs), leaving the whole-file conflict to the
// caller.
func (r *Repository) mergeBlobContents(baseEntry TreeEntry, baseOK bool, oursEntry, theirsEntry TreeEntry, path string, labels mergeLabels) (string, bool, error) {
	oursBlob, err := r.loadBlob(oursEntry.ID)
	if err != nil {
		return "", false, err
	}
	theirsBlob, err := r.loadBlob(theirsEntry.ID)
	if err != nil {
		return "", false, err
	}
	if oursBlob.Size > maxTextMergeSize || theirsBlob.Size > maxTextMergeSize {
		return "", false, nil
	}
	var baseContent []byte
	if baseOK {
		baseBlob, err := r.loadBlob(baseEntry.ID)
		if err != nil {
			return "", false, err
		}
		if baseBlob.Size > maxTextMergeSize {
			return "", false, nil
		}
		baseContent, err = r.assembleBlob(baseBlob)
		if err != nil {
			return "", false, err
		}
	}
	oursContent, err := r.assembleBlob(oursBlob)
	if err != nil {
		return "", false, err
	}
	theirsContent, err := r.assembleBlob(theirsBlob)
	if err != nil {
		return "", false, err
	}
	if isBinaryData(baseContent) || isBinaryData(oursContent) || isBinaryData(theirsContent) {
		return "", false, nil
	}
	mergedLines, clean := mergeText(
		splitLines(baseContent), splitLines(oursContent), splitLines(theirsContent),
		labels.ours, labels.theirs)
	var content strings.Builder
	for _, line := range mergedLines {
		content.WriteString(line)
	}
	mergedBlob, err := r.ingestBytes([]byte(content.String()), path, oursBlob.Mode)
	if err != nil {
		return "", false, err
	}
	id, err := r.writeBlob(mergedBlob)
	if err != nil {
		return "", false, err
	}
	return id, clean, nil
}

