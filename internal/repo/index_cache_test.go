package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIndexStatCacheDoesNotAffectVersionedObjects(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	path := filepath.Join(root, "asset.txt")
	writeFile(t, path, bytes.Repeat([]byte("cache me\n"), 10_000))

	first, err := r.Add(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if first.NewChunks == 0 {
		t.Fatal("initial add stored no chunks")
	}
	index, err := r.loadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Stats["asset.txt"]; !ok {
		t.Fatal("add did not populate the stat cache")
	}
	treeBefore := index.Tree

	second, err := r.Add(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if second.NewChunks != 0 || second.NewStoredBytes != 0 {
		t.Fatalf("unchanged add stored objects: %+v", second)
	}
	index, err = r.loadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if index.Tree != treeBefore {
		t.Fatalf("stat cache changed the tree ID: %s -> %s", treeBefore, index.Tree)
	}
	blobID := r.blobID(blobFromFile(index.Files[0]))
	raw, err := os.ReadFile(r.blobPath(blobID))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "mtime_ns") || strings.Contains(string(raw), "ctime_ns") || strings.Contains(string(raw), "inode") {
		t.Fatalf("worktree stat metadata leaked into versioned blob: %s", raw)
	}
}

func TestStatCacheDetectsSameSizeRewriteWithRestoredMtime(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	path := filepath.Join(root, "same-size.bin")
	writeFile(t, path, []byte("original"))
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("base"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	mtime := info.ModTime()
	// Ensure ctime advances even on filesystems with a coarse timestamp.
	time.Sleep(10 * time.Millisecond)
	writeFile(t, path, []byte("modified"))
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	status, err := r.WorktreeStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Unstaged) != 1 || status.Unstaged[0].Path != "same-size.bin" {
		t.Fatalf("same-size rewrite with restored mtime was missed: %+v", status)
	}
}

func TestLegacyIndexWithoutStatCacheIsUpgradedByAdd(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, filepath.Join(root, "legacy.txt"), []byte("legacy"))
	if _, err := r.Add(context.Background(), []string{root}); err != nil {
		t.Fatal(err)
	}

	indexPath := filepath.Join(r.MetaDir, "index.json")
	raw, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	var legacy map[string]json.RawMessage
	if err := json.Unmarshal(raw, &legacy); err != nil {
		t.Fatal(err)
	}
	delete(legacy, "stat")
	raw, err = json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicReplace(indexPath, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Add(context.Background(), []string{root}); err != nil {
		t.Fatal(err)
	}
	index, err := r.loadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Stats["legacy.txt"]; !ok {
		t.Fatal("legacy index was not upgraded with stat metadata")
	}
}

func TestAddWritesNewObjectsAsOneBatchPack(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for i := 0; i < 32; i++ {
		name := filepath.Join(root, "files", strings.Repeat("x", i%5)+string(rune('a'+i)))
		writeFile(t, name, bytes.Repeat([]byte{byte(i)}, 128<<10))
	}
	result, err := r.Add(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if result.NewChunks < 32 {
		t.Fatalf("expected at least one object per file, got %+v", result)
	}
	packs, err := filepath.Glob(filepath.Join(r.MetaDir, "packs", "pack-*.pack"))
	if err != nil {
		t.Fatal(err)
	}
	if len(packs) != 1 {
		t.Fatalf("one add created %d packs, want 1", len(packs))
	}
	if loose := countLooseObjects(filepath.Join(r.MetaDir, "objects")); loose != 0 {
		t.Fatalf("batch add created %d loose objects", loose)
	}
	if _, err := r.Verify(context.Background()); err != nil {
		t.Fatalf("batch-packed objects failed verification: %v", err)
	}
	reopened, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(reopened.packIndex) != result.NewChunks {
		t.Fatalf("reopened repository loaded %d/%d batch-packed objects", len(reopened.packIndex), result.NewChunks)
	}
	if _, err := reopened.Verify(context.Background()); err != nil {
		t.Fatalf("reopened repository could not verify batch pack: %v", err)
	}
}
