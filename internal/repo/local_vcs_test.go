package repo

import (
	"bytes"
	"context"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

func TestBranchTagDiffAndReset(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	path := filepath.Join(root, "asset.bin")

	writeFile(t, path, []byte("version one"))
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	first, err := r.CommitIndex("first")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateBranch("feature/assets", ""); err != nil {
		t.Fatal(err)
	}

	writeFile(t, path, []byte("version two is larger"))
	if _, err := r.Add(ctx, []string{path}); err != nil {
		t.Fatal(err)
	}
	second, err := r.CommitIndex("second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateTag("v2", "HEAD"); err != nil {
		t.Fatal(err)
	}
	diffs, err := r.Diff(ctx, []string{first.Manifest.ID, "v2"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 1 || diffs[0].Code != "M" || diffs[0].OldSize == diffs[0].NewSize {
		t.Fatalf("unexpected commit diff: %+v", diffs)
	}

	if _, err := r.Checkout(ctx, "feature/assets", false); err != nil {
		t.Fatal(err)
	}
	head, err := r.Head()
	if err != nil {
		t.Fatal(err)
	}
	if head.Branch != "feature/assets" || head.ID != first.Manifest.ID {
		t.Fatalf("checkout did not attach HEAD to feature branch: %+v", head)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "version one" {
		t.Fatalf("branch checkout restored %q", got)
	}

	writeFile(t, path, []byte("feature version"))
	if _, err := r.Add(ctx, []string{path}); err != nil {
		t.Fatal(err)
	}
	featureCommit, err := r.CommitIndex("feature")
	if err != nil {
		t.Fatal(err)
	}
	if featureCommit.Manifest.Parent != first.Manifest.ID {
		t.Fatal("feature commit has the wrong parent")
	}
	mainHistory, err := r.History("main")
	if err != nil {
		t.Fatal(err)
	}
	if len(mainHistory) != 2 || mainHistory[0].ID != second.Manifest.ID {
		t.Fatalf("main history changed unexpectedly: %+v", mainHistory)
	}

	if _, err := r.Reset(ctx, first.Manifest.ID, ResetSoft); err != nil {
		t.Fatal(err)
	}
	status, err := r.WorktreeStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Staged) != 1 {
		t.Fatalf("soft reset should preserve the index: %+v", status)
	}
	if _, err := r.Reset(ctx, first.Manifest.ID, ResetMixed); err != nil {
		t.Fatal(err)
	}
	status, err = r.WorktreeStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Staged) != 0 || len(status.Unstaged) != 1 {
		t.Fatalf("mixed reset should reset index only: %+v", status)
	}
	if _, err := r.Reset(ctx, first.Manifest.ID, ResetHard); err != nil {
		t.Fatal(err)
	}
	status, err = r.WorktreeStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Staged)+len(status.Unstaged)+len(status.Untracked) != 0 {
		t.Fatalf("hard reset left changes: %+v", status)
	}
	head, _ = r.Head()
	if head.Branch != "feature/assets" || head.ID != first.Manifest.ID {
		t.Fatalf("hard reset detached or moved the wrong ref: %+v", head)
	}
}

func TestRepackAndReadPackedObjects(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	data := make([]byte, 5<<20)
	_, _ = rand.New(rand.NewSource(99)).Read(data)
	path := filepath.Join(root, "large.bin")
	writeFile(t, path, data)
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	first, err := r.CommitIndex("large")
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.Repack(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Objects == 0 || result.LooseRemoved == 0 || result.PackBytes == 0 || result.IndexBytes == 0 {
		t.Fatalf("unexpected repack result: %+v", result)
	}
	if loose := countLooseObjects(filepath.Join(r.MetaDir, "objects")); loose != 0 {
		t.Fatalf("repack left %d loose objects", loose)
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatalf("verify could not read packed objects: %v", err)
	}
	r.Close()

	r, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if len(r.packIndex) != result.Objects {
		t.Fatalf("loaded %d/%d packed objects", len(r.packIndex), result.Objects)
	}
	dest := filepath.Join(t.TempDir(), "restore")
	if _, err := r.Restore(ctx, first.Manifest.ID, dest, false); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(filepath.Join(dest, "large.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored, data) {
		t.Fatal("packed object restore differs")
	}

	changed := append([]byte(nil), data...)
	copy(changed[2<<20:(2<<20)+64], bytes.Repeat([]byte{0xff}, 64))
	writeFile(t, path, changed)
	if _, err := r.Add(ctx, []string{path}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("after pack"); err != nil {
		t.Fatal(err)
	}
	if countLooseObjects(filepath.Join(r.MetaDir, "objects")) == 0 {
		t.Fatal("new content after repack did not create a loose object")
	}
	if _, err := r.Repack(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}
