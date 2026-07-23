package repo

import (
	"bytes"
	"context"
	"math/rand"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Larger end-to-end coverage: blobs that exceed the in-memory spool limit,
// branch creation/deletion, and lightweight tags over the git wire.
func TestGitEndToEndBranchesTagsAndLargeBlobs(t *testing.T) {
	gitBinary(t)
	ctx := context.Background()
	serverRepo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer serverRepo.Close()

	// One commit with a large (> gitSpoolMemLimit) binary, served first.
	large := make([]byte, 20<<20)
	_, _ = rand.New(rand.NewSource(7)).Read(large)
	writeFile(t, filepath.Join(serverRepo.Root, "video.mp4"), large)
	if _, err := serverRepo.Add(ctx, []string{serverRepo.Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := serverRepo.CommitIndex("large asset"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(serverRepo.HTTPHandler(ServerOptions{}))
	defer server.Close()

	workDir := t.TempDir()
	cloneDir := filepath.Join(workDir, "clone")
	runGit(t, workDir, "clone", server.URL+"/repo", cloneDir)
	got, err := os.ReadFile(filepath.Join(cloneDir, "video.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, large) {
		t.Fatal("large binary corrupted by clone")
	}

	// Push a new branch containing a large new blob (exercises the disk
	// spool in the pack reader on receive).
	large2 := make([]byte, 14<<20)
	_, _ = rand.New(rand.NewSource(8)).Read(large2)
	writeFile(t, filepath.Join(cloneDir, "textures.ktx2"), large2)
	runGit(t, cloneDir, "add", "-A")
	runGit(t, cloneDir, "commit", "-m", "textures")
	runGit(t, cloneDir, "push", "origin", "HEAD:refs/heads/feature-assets")

	branchID, err := serverRepo.readRef("heads", "feature-assets")
	if err != nil {
		t.Fatalf("feature-assets branch not created: %v", err)
	}
	restoreDir := filepath.Join(workDir, "branch-restore")
	if _, err := serverRepo.Restore(ctx, branchID, restoreDir, false); err != nil {
		t.Fatal(err)
	}
	got2, err := os.ReadFile(filepath.Join(restoreDir, "textures.ktx2"))
	if err != nil || !bytes.Equal(got2, large2) {
		t.Fatalf("pushed large blob differs, err=%v", err)
	}

	// Push a lightweight tag; it must become a mit tag and be advertised.
	runGit(t, cloneDir, "tag", "v1.0")
	runGit(t, cloneDir, "push", "origin", "v1.0")
	tagID, err := serverRepo.readRef("tags", "v1.0")
	if err != nil {
		t.Fatalf("tag not created: %v", err)
	}
	if tagID != branchID {
		t.Fatalf("tag points at %s, want the pushed commit %s", tagID, branchID)
	}
	fetchTags := runGit(t, cloneDir, "fetch", "--tags", "--force")
	_ = fetchTags
	tags := runGit(t, cloneDir, "tag", "-l")
	if !strings.Contains(tags, "v1.0") {
		t.Fatalf("tag -l after fetch:\n%s", tags)
	}

	// Delete the branch over the wire.
	runGit(t, cloneDir, "push", "origin", ":refs/heads/feature-assets")
	if _, err := serverRepo.readRef("heads", "feature-assets"); err == nil {
		t.Fatal("feature-assets branch still exists after deletion push")
	}

	// fsck over everything that accumulated.
	if _, err := serverRepo.Verify(ctx); err != nil {
		t.Fatalf("fsck: %v", err)
	}
}

// A mit repository served over the git wire must round-trip executable bits,
// deep paths, and unicode file names exactly.
func TestGitEndToEndTreeShapeRoundTrip(t *testing.T) {
	gitBinary(t)
	ctx := context.Background()
	serverRepo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer serverRepo.Close()

	files := map[string]string{
		"a/b/c/deep.txt": "deep\n",
		"a/b.txt":        "sibling\n",
		"空间/数据 文件.bin":   "unicode\n",
		"x.sh":           "#!/bin/sh\n",
		"zzz.md":         "last\n",
	}
	for path, content := range files {
		writeFile(t, filepath.Join(serverRepo.Root, filepath.FromSlash(path)), []byte(content))
	}
	if err := os.Chmod(filepath.Join(serverRepo.Root, "x.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := serverRepo.Add(ctx, []string{serverRepo.Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := serverRepo.CommitIndex("tree shapes"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(serverRepo.HTTPHandler(ServerOptions{}))
	defer server.Close()

	workDir := t.TempDir()
	cloneDir := filepath.Join(workDir, "clone")
	runGit(t, workDir, "clone", "-c", "core.quotepath=false", server.URL+"/repo", cloneDir)
	for path, content := range files {
		got, err := os.ReadFile(filepath.Join(cloneDir, filepath.FromSlash(path)))
		if err != nil {
			t.Fatalf("missing %s: %v", path, err)
		}
		if string(got) != content {
			t.Fatalf("%s = %q, want %q", path, got, content)
		}
	}

	// Push the same tree shape back under a new commit; the round trip
	// through git tree encoding must not corrupt entry order or names.
	writeFile(t, filepath.Join(cloneDir, "a", "b", "new.txt"), []byte("new\n"))
	runGit(t, cloneDir, "add", "-A")
	runGit(t, cloneDir, "commit", "-m", "extend")
	runGit(t, cloneDir, "push", "origin", "main")
	head, err := serverRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	restoreDir := filepath.Join(workDir, "restored")
	if _, err := serverRepo.Restore(ctx, head.ID, restoreDir, false); err != nil {
		t.Fatal(err)
	}
	for path, content := range files {
		got, err := os.ReadFile(filepath.Join(restoreDir, filepath.FromSlash(path)))
		if err != nil || string(got) != content {
			t.Fatalf("restored %s = %q, %v", path, got, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(restoreDir, "a", "b", "new.txt")); err != nil || string(got) != "new\n" {
		t.Fatalf("restored a/b/new.txt = %q, %v", got, err)
	}
	info, err := os.Stat(filepath.Join(restoreDir, "x.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatal("x.sh lost its executable bit through the round trip")
	}
}
