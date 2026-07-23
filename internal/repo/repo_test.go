package repo

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/zeebo/blake3"
)

func TestCommitDedupRestoreVerify(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	data := make([]byte, 5<<20)
	_, _ = rand.New(rand.NewSource(42)).Read(data)
	writeFile(t, filepath.Join(root, "assets", "model.bin"), data)
	writeFile(t, filepath.Join(root, "readme.txt"), bytes.Repeat([]byte("compress me\n"), 10000))

	first, err := r.Commit(context.Background(), "first")
	if err != nil {
		t.Fatal(err)
	}
	if first.NewChunks == 0 {
		t.Fatal("first commit stored no chunks")
	}

	changed := append([]byte(nil), data...)
	copy(changed[2<<20:(2<<20)+32], bytes.Repeat([]byte{0xff}, 32))
	writeFile(t, filepath.Join(root, "assets", "model.bin"), changed)
	second, err := r.Commit(context.Background(), "second")
	if err != nil {
		t.Fatal(err)
	}
	if second.NewChunks == 0 || second.NewChunks >= first.NewChunks {
		t.Fatalf("expected partial reuse; first=%d new, second=%d new", first.NewChunks, second.NewChunks)
	}
	if second.Manifest.Parent != first.Manifest.ID {
		t.Fatal("snapshot parent is not linked")
	}

	dest := filepath.Join(t.TempDir(), "restored")
	if _, err := r.Restore(context.Background(), first.Manifest.ID[:12], dest, false); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "assets", "model.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("restored data differs")
	}
	verify, err := r.Verify(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if verify.Snapshots != 2 || verify.Objects == 0 {
		t.Fatalf("unexpected verify result: %+v", verify)
	}
}

func TestCorruptObjectIsDetected(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, filepath.Join(root, "file"), bytes.Repeat([]byte("abc"), 1000))
	result, err := r.Commit(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	id := result.Manifest.Files[0].Chunks[0].ID
	raw, err := os.ReadFile(r.objectPath(id))
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 0xff
	if err := os.Chmod(r.objectPath(id), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.objectPath(id), raw, 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Verify(context.Background()); err == nil {
		t.Fatal("verify accepted corrupt object")
	}
}

func TestEmptyFileHash(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, filepath.Join(root, "empty"), nil)
	result, err := r.Commit(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	// New repositories address content with BLAKE3.
	sum := blake3.Sum256(nil)
	if result.Manifest.Files[0].SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("wrong empty file hash")
	}
}

func TestGitStyleAddCommitStatusCheckout(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	original := bytes.Repeat([]byte("v1-data\n"), 1000)
	changed := bytes.Repeat([]byte("v2-data\n"), 1000)
	path := filepath.Join(root, "asset.bin")
	writeFile(t, path, original)

	if _, err := r.Add(context.Background(), []string{root}); err != nil {
		t.Fatal(err)
	}
	status, err := r.WorktreeStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Staged) != 1 || status.Staged[0].Code != "A" {
		t.Fatalf("expected staged addition, got %+v", status)
	}
	first, err := r.CommitIndex("first")
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, path, changed)
	status, err = r.WorktreeStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Unstaged) != 1 || status.Unstaged[0].Code != "M" {
		t.Fatalf("expected unstaged modification, got %+v", status)
	}
	if _, err := r.Checkout(context.Background(), first.Manifest.ID, false); err == nil {
		t.Fatal("checkout should refuse to overwrite an unstaged modification")
	}
	if _, err := r.Add(context.Background(), []string{path}); err != nil {
		t.Fatal(err)
	}
	second, err := r.CommitIndex("second")
	if err != nil {
		t.Fatal(err)
	}
	if second.Manifest.Parent != first.Manifest.ID {
		t.Fatal("commit did not use HEAD as parent")
	}
	if _, err := r.Checkout(context.Background(), first.Manifest.ID[:12], false); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Fatal("checkout did not restore the first commit")
	}
	status, err = r.WorktreeStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Staged)+len(status.Unstaged)+len(status.Untracked) != 0 {
		t.Fatalf("checkout left a dirty worktree: %+v", status)
	}
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
