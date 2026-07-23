package repo

import (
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

func (r *Repository) blobID(blob Blob) string {
	raw, _ := json.Marshal(blob)
	return r.sum(raw)
}

func (r *Repository) treeID(tree Tree) string {
	raw, _ := json.Marshal(tree)
	return r.sum(raw)
}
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

type metaObject struct {
	id   string
	path string
	raw  []byte
	kind string
}

type metaBatch struct {
	repo    *Repository
	objects map[string]metaObject
}

type metaIndexFile struct {
	Version int      `json:"version"`
	Blobs   []string `json:"blobs"`
	Trees   []string `json:"trees"`
}

func (r *Repository) newMetaBatch() (*metaBatch, error) {
	if err := r.loadMetaIndex(); err != nil {
		return nil, err
	}
	return &metaBatch{repo: r, objects: make(map[string]metaObject)}, nil
}

func (r *Repository) loadMetaIndex() error {
	r.metaMu.Lock()
	defer r.metaMu.Unlock()
	if r.metaLoaded {
		return nil
	}
	r.blobIDs = make(map[string]struct{})
	r.treeIDs = make(map[string]struct{})
	indexPath := filepath.Join(r.MetaDir, "meta-index.json")
	raw, err := os.ReadFile(indexPath)
	if err == nil {
		var index metaIndexFile
		if json.Unmarshal(raw, &index) == nil && index.Version == 1 {
			for _, id := range index.Blobs {
				if validHash(id) {
					r.blobIDs[id] = struct{}{}
				}
			}
			for _, id := range index.Trees {
				if validHash(id) {
					r.treeIDs[id] = struct{}{}
				}
			}
			r.metaLoaded = true
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for kind, ids := range map[string]map[string]struct{}{
		"blobs": r.blobIDs,
		"trees": r.treeIDs,
	} {
		root := filepath.Join(r.MetaDir, kind)
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			parts := strings.Split(filepath.ToSlash(rel), "/")
			if len(parts) != 2 {
				return nil
			}
			id := parts[0] + strings.TrimSuffix(parts[1], ".json")
			if validHash(id) {
				ids[id] = struct{}{}
			}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	r.metaLoaded = true
	return nil
}

func (r *Repository) metaExists(kind, id string) bool {
	if err := r.loadMetaIndex(); err != nil {
		return false
	}
	r.metaMu.Lock()
	defer r.metaMu.Unlock()
	if kind == "blob" {
		_, ok := r.blobIDs[id]
		return ok
	}
	_, ok := r.treeIDs[id]
	return ok
}

func (b *metaBatch) addBlob(blob Blob) (string, error) {
	id := b.repo.blobID(blob)
	if b.repo.metaExists("blob", id) {
		return id, nil
	}
	raw, err := json.MarshalIndent(blob, "", "  ")
	if err != nil {
		return "", err
	}
	b.objects["blob:"+id] = metaObject{id: id, path: b.repo.blobPath(id), raw: append(raw, '\n'), kind: "blob"}
	return id, nil
}

func (b *metaBatch) addTree(tree Tree) (string, error) {
	id := b.repo.treeID(tree)
	if b.repo.metaExists("tree", id) {
		return id, nil
	}
	raw, err := json.MarshalIndent(tree, "", "  ")
	if err != nil {
		return "", err
	}
	b.objects["tree:"+id] = metaObject{id: id, path: b.repo.treePath(id), raw: append(raw, '\n'), kind: "tree"}
	return id, nil
}

func (b *metaBatch) flush() error {
	if len(b.objects) == 0 {
		return nil
	}
	b.repo.metaWriteMu.Lock()
	defer b.repo.metaWriteMu.Unlock()
	keys := make([]string, 0, len(b.objects))
	for key := range b.objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	touched := make(map[string]struct{})
	written := make([]metaObject, 0, len(keys))
	for _, key := range keys {
		object := b.objects[key]
		dir := filepath.Dir(object.path)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		temp, err := os.CreateTemp(dir, ".mit-object-*")
		if err != nil {
			return err
		}
		tempPath := temp.Name()
		ok := false
		if _, err = temp.Write(object.raw); err == nil {
			err = temp.Chmod(0o444)
		}
		if closeErr := temp.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			err = os.Link(tempPath, object.path)
			if errors.Is(err, fs.ErrExist) {
				err = nil
			} else if err == nil {
				ok = true
			}
		}
		_ = os.Remove(tempPath)
		if err != nil {
			return err
		}
		if ok {
			touched[dir] = struct{}{}
			touched[filepath.Dir(dir)] = struct{}{}
		}
		written = append(written, object)
	}
	for dir := range touched {
		handle, err := os.Open(dir)
		if err != nil {
			return err
		}
		err = handle.Sync()
		closeErr := handle.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	b.repo.metaMu.Lock()
	for _, object := range written {
		if object.kind == "blob" {
			b.repo.blobIDs[object.id] = struct{}{}
		} else {
			b.repo.treeIDs[object.id] = struct{}{}
		}
	}
	index := metaIndexFile{Version: 1}
	for id := range b.repo.blobIDs {
		index.Blobs = append(index.Blobs, id)
	}
	for id := range b.repo.treeIDs {
		index.Trees = append(index.Trees, id)
	}
	sort.Strings(index.Blobs)
	sort.Strings(index.Trees)
	b.repo.metaMu.Unlock()
	raw, err := json.Marshal(index)
	if err != nil {
		return err
	}
	return atomicReplace(filepath.Join(b.repo.MetaDir, "meta-index.json"), append(raw, '\n'), 0o644)
}

// writeBlob stores a blob object and returns its ID. Existing IDs are kept.
func (r *Repository) writeBlob(blob Blob) (string, error) {
	batch, err := r.newMetaBatch()
	if err != nil {
		return "", err
	}
	id, err := batch.addBlob(blob)
	if err != nil {
		return "", err
	}
	if err := batch.flush(); err != nil {
		return "", err
	}
	return id, nil
}

// writeTree stores a tree object and returns its ID. Children must already be
// stored (post-order construction).
func (r *Repository) writeTree(tree Tree) (string, error) {
	batch, err := r.newMetaBatch()
	if err != nil {
		return "", err
	}
	id, err := batch.addTree(tree)
	if err != nil {
		return "", err
	}
	if err := batch.flush(); err != nil {
		return "", err
	}
	return id, nil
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
	if blob.Version != blobVersion || r.blobID(blob) != id {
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
	if tree.Version != treeVersion || r.treeID(tree) != id {
		return tree, fmt.Errorf("tree %s checksum or format is invalid", id)
	}
	if err := validateTreeEntries(tree.Entries); err != nil {
		return tree, fmt.Errorf("tree %s: %w", id, err)
	}
	return tree, nil
}

func (r *Repository) hasTree(id string) bool {
	return validHash(id) && r.metaExists("tree", id)
}

func (r *Repository) hasBlob(id string) bool {
	return validHash(id) && r.metaExists("blob", id)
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
func (r *Repository) buildNode(node *treeBuilder, batch *metaBatch) (string, error) {
	names := make([]string, 0, len(node.dirs)+len(node.files))
	for name := range node.dirs {
		names = append(names, name)
	}
	entries := make([]TreeEntry, 0, len(node.dirs)+len(node.files))
	sort.Strings(names)
	for _, name := range names {
		id, err := r.buildNode(node.dirs[name], batch)
		if err != nil {
			return "", err
		}
		entries = append(entries, TreeEntry{Name: name, Type: "tree", ID: id})
	}
	fileEntries := make([]TreeEntry, 0, len(node.files))
	for _, file := range node.files {
		blob := blobFromFile(file)
		id := r.blobID(blob)
		if batch != nil {
			if _, err := batch.addBlob(blob); err != nil {
				return "", err
			}
		}
		fileEntries = append(fileEntries, TreeEntry{Name: filepath.Base(file.Path), Type: "blob", ID: id})
	}
	sort.Slice(fileEntries, func(i, j int) bool { return fileEntries[i].Name < fileEntries[j].Name })
	entries = mergeSortedEntries(entries, fileEntries)
	tree := Tree{Version: treeVersion, Entries: entries}
	if batch != nil {
		return batch.addTree(tree)
	}
	return r.treeID(tree), nil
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
	if !store {
		return r.buildNode(root, nil)
	}
	batch, err := r.newMetaBatch()
	if err != nil {
		return "", err
	}
	id, err := r.buildNode(root, batch)
	if err != nil {
		return "", err
	}
	if err := batch.flush(); err != nil {
		return "", err
	}
	return id, nil
}

type treeChanges struct {
	files map[string]*File
	dirs  map[string]*treeChanges
}

func (n *treeChanges) insert(path string, file *File) {
	parts := strings.Split(path, "/")
	for _, part := range parts[:len(parts)-1] {
		if n.dirs == nil {
			n.dirs = make(map[string]*treeChanges)
		}
		child := n.dirs[part]
		if child == nil {
			child = &treeChanges{}
			n.dirs[part] = child
		}
		n = child
	}
	if n.files == nil {
		n.files = make(map[string]*File)
	}
	n.files[parts[len(parts)-1]] = file
}

// updateTree rewrites only blobs on changed paths and the trees above them.
// Unaffected subtrees are retained by ID without being loaded or serialized.
func (r *Repository) updateTree(rootID string, changed map[string]*File) (string, error) {
	if len(changed) == 0 {
		return rootID, nil
	}
	root := &treeChanges{}
	for path, file := range changed {
		root.insert(path, file)
	}
	batch, err := r.newMetaBatch()
	if err != nil {
		return "", err
	}
	id, _, err := r.updateTreeNode(rootID, root, batch)
	if err != nil {
		return "", err
	}
	if err := batch.flush(); err != nil {
		return "", err
	}
	return id, nil
}

func (r *Repository) updateTreeNode(oldID string, changes *treeChanges, batch *metaBatch) (string, bool, error) {
	entries := make(map[string]TreeEntry)
	if oldID != "" {
		tree, err := r.loadTree(oldID)
		if err != nil {
			return "", false, err
		}
		entries = tree.entryMap()
	}

	// A direct deletion must happen before child changes: this supports a blob
	// being replaced by a directory with the same name.
	for name, file := range changes.files {
		if file == nil {
			delete(entries, name)
		}
	}
	for name, childChanges := range changes.dirs {
		childID := ""
		if old, ok := entries[name]; ok && old.Type == "tree" {
			childID = old.ID
		}
		newID, empty, err := r.updateTreeNode(childID, childChanges, batch)
		if err != nil {
			return "", false, err
		}
		if empty {
			delete(entries, name)
		} else {
			entries[name] = TreeEntry{Name: name, Type: "tree", ID: newID}
		}
	}
	// A direct addition happens last: this supports a directory being replaced
	// by a blob with the same name.
	for name, file := range changes.files {
		if file == nil {
			continue
		}
		id, err := batch.addBlob(blobFromFile(*file))
		if err != nil {
			return "", false, err
		}
		entries[name] = TreeEntry{Name: name, Type: "blob", ID: id}
	}

	sorted := make([]TreeEntry, 0, len(entries))
	for _, entry := range entries {
		sorted = append(sorted, entry)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	tree := Tree{Version: treeVersion, Entries: sorted}
	id, err := batch.addTree(tree)
	return id, len(sorted) == 0, err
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

func (r *Repository) loadTreeOrEmpty(id string) (Tree, error) {
	if id == "" {
		return Tree{Version: treeVersion}, nil
	}
	return r.loadTree(id)
}
