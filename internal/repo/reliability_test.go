package repo

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestRepositoryLockBlocksMutations(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, filepath.Join(root, "file.bin"), []byte("data"))

	lock, err := r.lock("test-holder")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Add(context.Background(), []string{root}); err == nil {
		t.Fatal("add succeeded while repository lock was held")
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Add(context.Background(), []string{root}); err != nil {
		t.Fatalf("add failed after lock release: %v", err)
	}
}

func TestIgnoreRulesApplyToUntrackedButNotTrackedFiles(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, filepath.Join(root, "tracked.tmp"), []byte("v1"))
	if _, err := r.Add(context.Background(), []string{root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("base"); err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(root, ".mitignore"), []byte("*.tmp\nbuild/\n!important.tmp\n"))
	writeFile(t, filepath.Join(root, "tracked.tmp"), []byte("v2"))
	writeFile(t, filepath.Join(root, "ignored.tmp"), []byte("ignored"))
	writeFile(t, filepath.Join(root, "important.tmp"), []byte("important"))
	writeFile(t, filepath.Join(root, "build", "cache.bin"), []byte("cache"))
	if _, err := r.Add(context.Background(), []string{root}); err != nil {
		t.Fatal(err)
	}
	index, err := r.loadIndex()
	if err != nil {
		t.Fatal(err)
	}
	files := fileMap(index.Files)
	for _, expected := range []string{"tracked.tmp", "important.tmp", ".mitignore"} {
		if _, ok := files[expected]; !ok {
			t.Fatalf("expected %s in index; files=%v", expected, files)
		}
	}
	for _, ignored := range []string{"ignored.tmp", "build/cache.bin"} {
		if _, ok := files[ignored]; ok {
			t.Fatalf("ignored path %s was added", ignored)
		}
	}
	status, err := r.WorktreeStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range status.Untracked {
		if path == "ignored.tmp" || path == "build/cache.bin" {
			t.Fatalf("ignored path shown as untracked: %s", path)
		}
	}
}

func TestGCRemovesOnlyUnreferencedObjects(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, filepath.Join(root, "kept.bin"), bytes.Repeat([]byte("kept"), 1000))
	if _, err := r.Add(context.Background(), []string{root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("kept"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "orphan.bin"), bytes.Repeat([]byte("orphan"), 1000))
	if _, err := r.Add(context.Background(), []string{filepath.Join(root, "orphan.bin")}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "orphan.bin"), bytes.Repeat([]byte("replacement"), 1000))
	if _, err := r.Add(context.Background(), []string{filepath.Join(root, "orphan.bin")}); err != nil {
		t.Fatal(err)
	}

	dry, err := r.GC(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if dry.RemovedObjects == 0 {
		t.Fatal("dry-run did not find the uncommitted object")
	}
	before, err := r.Stats()
	if err != nil {
		t.Fatal(err)
	}
	actual, err := r.GC(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if actual.RemovedObjects != dry.RemovedObjects {
		t.Fatalf("dry-run=%d actual=%d", dry.RemovedObjects, actual.RemovedObjects)
	}
	after, err := r.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if after.Objects >= before.Objects {
		t.Fatalf("GC did not reduce object count: before=%d after=%d", before.Objects, after.Objects)
	}
	if _, err := r.Verify(context.Background()); err != nil {
		t.Fatalf("GC removed a referenced object: %v", err)
	}
	if _, err := r.CommitIndex("staged content survives gc"); err != nil {
		t.Fatalf("GC removed an index object: %v", err)
	}
}

func TestInterruptedCheckoutRecovery(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	workPath := filepath.Join(root, "asset.bin")
	writeFile(t, workPath, []byte("original"))
	oldHead := []byte("ref: refs/heads/main\n")
	oldLegacy := []byte("old-legacy\n")
	oldIndex := []byte("{\"old\":true}\n")
	if err := atomicReplace(filepath.Join(r.MetaDir, "HEAD"), oldHead, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := atomicReplace(filepath.Join(r.MetaDir, "refs", "latest"), oldLegacy, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := atomicReplace(filepath.Join(r.MetaDir, "index.json"), oldIndex, 0o644); err != nil {
		t.Fatal(err)
	}

	txnDir := filepath.Join(r.MetaDir, "transactions", "checkout-interrupted")
	backupPath := filepath.Join(txnDir, "backup", "asset.bin")
	if err := os.MkdirAll(filepath.Dir(backupPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(workPath, backupPath); err != nil {
		t.Fatal(err)
	}
	writeFile(t, workPath, []byte("partially-installed"))
	journal := checkoutJournal{
		State:           "prepared",
		Affected:        []string{"asset.bin"},
		OriginallyThere: map[string]bool{"asset.bin": true},
		OldHead:         oldHead,
		OldHeadExists:   true,
		OldLegacy:       oldLegacy,
		OldLegacyExists: true,
		OldIndex:        oldIndex,
		OldIndexExists:  true,
	}
	if err := writeJournal(txnDir, journal); err != nil {
		t.Fatal(err)
	}
	lock, err := r.lock("recovery-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(workPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "original" {
		t.Fatalf("recovery left %q in worktree", got)
	}
	gotHead, _ := os.ReadFile(filepath.Join(r.MetaDir, "HEAD"))
	gotLegacy, _ := os.ReadFile(filepath.Join(r.MetaDir, "refs", "latest"))
	gotIndex, _ := os.ReadFile(filepath.Join(r.MetaDir, "index.json"))
	if !bytes.Equal(gotHead, oldHead) || !bytes.Equal(gotLegacy, oldLegacy) || !bytes.Equal(gotIndex, oldIndex) {
		t.Fatal("recovery did not restore HEAD and index")
	}
	if _, err := os.Stat(txnDir); !os.IsNotExist(err) {
		t.Fatal("recovered transaction directory was not removed")
	}
}
