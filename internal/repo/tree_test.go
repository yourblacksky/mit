package repo

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMerkleTreeObjectsAndSubtreeReuse verifies that commits write version 2
// manifests whose root tree recursively references subtrees and blobs, and
// that an edit inside one directory leaves every other subtree bit-identical.
func TestMerkleTreeObjectsAndSubtreeReuse(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()

	writeFile(t, filepath.Join(root, "models", "a.bin"), []byte("model a v1"))
	writeFile(t, filepath.Join(root, "models", "b.bin"), []byte("model b v1"))
	writeFile(t, filepath.Join(root, "textures", "t.png"), []byte("texture v1"))
	writeFile(t, filepath.Join(root, "readme.txt"), []byte("hello"))
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	staged, err := r.loadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if staged.Tree == "" || !r.hasTree(staged.Tree) {
		t.Fatal("add did not persist the staged root tree")
	}
	objectsBeforeCommit := countTreeObjects(t, r)
	first, err := r.CommitIndex("first")
	if err != nil {
		t.Fatal(err)
	}
	if first.Manifest.Tree != staged.Tree {
		t.Fatalf("commit rebuilt staged tree: got %s want %s", first.Manifest.Tree, staged.Tree)
	}
	if objectsAfterCommit := countTreeObjects(t, r); objectsAfterCommit != objectsBeforeCommit {
		t.Fatalf("commit wrote tree/blob objects: before=%d after=%d", objectsBeforeCommit, objectsAfterCommit)
	}
	if first.Manifest.Version != manifestVersionTree || first.Manifest.Tree == "" {
		t.Fatalf("expected a tree manifest, got %+v", first.Manifest)
	}

	// The stored snapshot must not carry the inline file list.
	raw, err := os.ReadFile(r.snapshotPath(first.Manifest.ID))
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if _, hasFiles := stored["files"]; hasFiles {
		t.Fatal("version 2 snapshot stored the inline file list")
	}
	if _, hasTree := stored["tree"]; !hasTree {
		t.Fatal("version 2 snapshot has no root tree")
	}
	if _, err := os.Stat(r.treePath(first.Manifest.Tree)); err != nil {
		t.Fatalf("root tree object missing: %v", err)
	}

	// Edit one file in one directory; other subtrees must keep their hashes.
	objectsBeforeAdd := countTreeObjects(t, r)
	writeFile(t, filepath.Join(root, "models", "a.bin"), []byte("model a v2 changed"))
	if _, err := r.Add(ctx, []string{filepath.Join(root, "models", "a.bin")}); err != nil {
		t.Fatal(err)
	}
	if added := countTreeObjects(t, r) - objectsBeforeAdd; added != 3 {
		t.Fatalf("single nested edit wrote %d objects, want blob + changed subtree + root (3)", added)
	}
	staged, err = r.loadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if staged.Tree == first.Manifest.Tree {
		t.Fatal("changed add kept the old root tree")
	}
	objectsBeforeCommit = countTreeObjects(t, r)
	second, err := r.CommitIndex("second")
	if err != nil {
		t.Fatal(err)
	}
	if second.Manifest.Tree != staged.Tree || countTreeObjects(t, r) != objectsBeforeCommit {
		t.Fatal("second commit did not reuse the tree stored by add")
	}
	firstRoot, err := r.loadTree(first.Manifest.Tree)
	if err != nil {
		t.Fatal(err)
	}
	secondRoot, err := r.loadTree(second.Manifest.Tree)
	if err != nil {
		t.Fatal(err)
	}
	firstEntries, secondEntries := firstRoot.entryMap(), secondRoot.entryMap()
	if firstEntries["textures"] != secondEntries["textures"] {
		t.Fatal("unchanged directory got a new subtree hash")
	}
	if firstEntries["models"] == secondEntries["models"] {
		t.Fatal("changed directory kept its subtree hash")
	}

	// Diff between the two commits only reports the changed path.
	diffs, err := r.Diff(ctx, []string{first.Manifest.ID, second.Manifest.ID}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 1 || diffs[0].Path != "models/a.bin" || diffs[0].Code != "M" {
		t.Fatalf("unexpected tree diff: %+v", diffs)
	}

	// Identical trees diff to nothing.
	diffs, err = r.diffTreeIDs(first.Manifest.Tree, first.Manifest.Tree)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 0 {
		t.Fatalf("self diff not empty: %+v", diffs)
	}

	// Flattening reproduces the classic file list.
	files, err := r.manifestFiles(first.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 || files[0].Path != "models/a.bin" || files[3].Path != "textures/t.png" {
		t.Fatalf("unexpected flattened files: %+v", files)
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCommitBuildsLegacyIndexTreeOnce(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	writeFile(t, filepath.Join(root, "legacy.txt"), []byte("legacy index"))
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	index, err := r.loadIndex()
	if err != nil {
		t.Fatal(err)
	}
	index.Tree = ""
	if err := r.saveIndex(index); err != nil {
		t.Fatal(err)
	}
	commit, err := r.CommitIndex("legacy index")
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := r.loadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Tree == "" || reloaded.Tree != commit.Manifest.Tree {
		t.Fatalf("legacy index was not upgraded: index=%q commit=%q", reloaded.Tree, commit.Manifest.Tree)
	}
}

func countTreeObjects(t *testing.T, r *Repository) int {
	t.Helper()
	count := 0
	for _, kind := range []string{"blobs", "trees"} {
		err := filepath.WalkDir(filepath.Join(r.MetaDir, kind), func(_ string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() && filepath.Ext(entry.Name()) == ".json" {
				count++
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return count
}

// TestLegacyFlatManifestCompatibility writes a version 1 (flat) snapshot by
// hand and checks that read paths, diffs against tree snapshots, merges, and
// fsck keep working.
func TestLegacyFlatManifestCompatibility(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()

	path := filepath.Join(root, "asset.bin")
	writeFile(t, path, []byte("legacy content"))
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	index, err := r.loadIndex()
	if err != nil {
		t.Fatal(err)
	}
	legacy := Manifest{
		Version: manifestVersionFlat, CreatedAt: time.Now().UTC(),
		Message: "legacy", Files: append([]File(nil), index.Files...),
	}
	legacy.ID = r.manifestID(legacy)
	raw, _ := json.MarshalIndent(legacy, "", "  ")
	if err := atomicWrite(r.snapshotPath(legacy.ID), append(raw, '\n'), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := r.setHead(legacy.ID); err != nil {
		t.Fatal(err)
	}

	loaded, err := r.resolveManifest("HEAD")
	if err != nil {
		t.Fatal(err)
	}
	files, err := r.manifestFiles(loaded)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "asset.bin" {
		t.Fatalf("legacy manifest files: %+v", files)
	}

	dest := filepath.Join(t.TempDir(), "restore")
	if _, err := r.Restore(ctx, legacy.ID, dest, false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dest, "asset.bin"))
	if string(got) != "legacy content" {
		t.Fatalf("legacy restore got %q", got)
	}

	// A new commit on top of a legacy parent writes a version 2 manifest and
	// the mixed DAG diffs correctly.
	writeFile(t, path, []byte("legacy content v2"))
	if _, err := r.Add(ctx, []string{path}); err != nil {
		t.Fatal(err)
	}
	second, err := r.CommitIndex("second")
	if err != nil {
		t.Fatal(err)
	}
	if second.Manifest.Parent != legacy.ID || second.Manifest.Version != manifestVersionTree {
		t.Fatalf("unexpected child of legacy commit: %+v", second.Manifest)
	}
	diffs, err := r.Diff(ctx, []string{legacy.ID, second.Manifest.ID}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 1 || diffs[0].Code != "M" {
		t.Fatalf("mixed-format diff: %+v", diffs)
	}
	if _, err := r.GC(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestTreeMergeReusesUnchangedSubtrees checks that a three-way merge produces
// a root tree that shares untouched subtrees with both parents.
func TestTreeMergeReusesUnchangedSubtrees(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()

	writeFile(t, filepath.Join(root, "left", "a.txt"), []byte("a"))
	writeFile(t, filepath.Join(root, "right", "b.txt"), []byte("b"))
	writeFile(t, filepath.Join(root, "shared", "c.txt"), []byte("c"))
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("base"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateBranch("feature", ""); err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(root, "left", "a.txt"), []byte("a on main"))
	if _, err := r.Add(ctx, []string{filepath.Join(root, "left", "a.txt")}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("main change"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Checkout(ctx, "feature", false); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "right", "b.txt"), []byte("b on feature"))
	if _, err := r.Add(ctx, []string{filepath.Join(root, "right", "b.txt")}); err != nil {
		t.Fatal(err)
	}
	featureCommit, err := r.CommitIndex("feature change")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Checkout(ctx, "main", false); err != nil {
		t.Fatal(err)
	}
	merged, err := r.Merge(ctx, "feature", "")
	if err != nil {
		t.Fatal(err)
	}
	if merged.Manifest.Tree == "" {
		t.Fatal("merge commit has no root tree")
	}
	mergedRoot, err := r.loadTree(merged.Manifest.Tree)
	if err != nil {
		t.Fatal(err)
	}
	featureRoot, err := r.loadTree(featureCommit.Manifest.Tree)
	if err != nil {
		t.Fatal(err)
	}
	if mergedRoot.entryMap()["shared"] != featureRoot.entryMap()["shared"] {
		t.Fatal("untouched shared subtree was rewritten by the merge")
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestTreeRejectsMalformedObjects makes sure corrupted or malicious tree
// objects are detected on load.
func TestTreeRejectsMalformedObjects(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	bad := Tree{Version: treeVersion, Entries: []TreeEntry{
		{Name: "..", Type: "blob", ID: strings.Repeat("0", 64)},
	}}
	id := r.treeID(bad)
	raw, _ := json.Marshal(bad)
	if err := os.MkdirAll(filepath.Dir(r.treePath(id)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.treePath(id), raw, 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := r.loadTree(id); err == nil {
		t.Fatal("accepted tree with unsafe entry name")
	}
}
