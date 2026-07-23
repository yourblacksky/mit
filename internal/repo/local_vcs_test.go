package repo

import (
	"bytes"
	"context"
	"errors"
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

func TestThreeWayMergeAndBinaryConflict(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	leftPath := filepath.Join(root, "left.bin")
	rightPath := filepath.Join(root, "right.bin")
	writeFile(t, leftPath, []byte("left base"))
	writeFile(t, rightPath, []byte("right base"))
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("base"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateBranch("feature", ""); err != nil {
		t.Fatal(err)
	}

	writeFile(t, leftPath, []byte("left on main"))
	if _, err := r.Add(ctx, []string{leftPath}); err != nil {
		t.Fatal(err)
	}
	mainCommit, err := r.CommitIndex("main change")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Checkout(ctx, "feature", false); err != nil {
		t.Fatal(err)
	}
	writeFile(t, rightPath, []byte("right on feature"))
	if _, err := r.Add(ctx, []string{rightPath}); err != nil {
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
	if merged.FastForward || merged.AlreadyMerged ||
		merged.Manifest.Parent != mainCommit.Manifest.ID ||
		len(merged.Manifest.MergeParents) != 1 ||
		merged.Manifest.MergeParents[0] != featureCommit.Manifest.ID {
		t.Fatalf("unexpected merge result: %+v", merged)
	}
	left, _ := os.ReadFile(leftPath)
	right, _ := os.ReadFile(rightPath)
	if string(left) != "left on main" || string(right) != "right on feature" {
		t.Fatalf("merge content left=%q right=%q", left, right)
	}

	if _, err := r.CreateBranch("conflict-side", ""); err != nil {
		t.Fatal(err)
	}
	mainBinary := append([]byte("main conflict value"), 0x00, 0x01, 0x02)
	sideBinary := append([]byte("side conflict value"), 0x00, 0x03, 0x04)
	writeFile(t, leftPath, mainBinary)
	if _, err := r.Add(ctx, []string{leftPath}); err != nil {
		t.Fatal(err)
	}
	mainConflict, err := r.CommitIndex("main conflict")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Checkout(ctx, "conflict-side", false); err != nil {
		t.Fatal(err)
	}
	writeFile(t, leftPath, sideBinary)
	if _, err := r.Add(ctx, []string{leftPath}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("side conflict"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Checkout(ctx, "main", false); err != nil {
		t.Fatal(err)
	}
	_, err = r.Merge(ctx, "conflict-side", "")
	var conflict *MergeConflictError
	if !errors.As(err, &conflict) || conflict.Text || len(conflict.Paths) != 1 || conflict.Paths[0] != "left.bin" {
		t.Fatalf("expected binary left.bin conflict, got %v", err)
	}
	head, _ := r.Head()
	unchanged, _ := os.ReadFile(leftPath)
	if head.ID != mainConflict.Manifest.ID || !bytes.Equal(unchanged, mainBinary) {
		t.Fatal("conflicted merge modified HEAD or working tree")
	}
}
