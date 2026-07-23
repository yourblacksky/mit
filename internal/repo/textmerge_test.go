package repo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsBinaryData(t *testing.T) {
	if isBinaryData([]byte("plain text\nwith lines\n")) {
		t.Fatal("text detected as binary")
	}
	if !isBinaryData([]byte{'a', 'b', 0x00, 'c'}) {
		t.Fatal("NUL content not detected as binary")
	}
	if isBinaryData(nil) {
		t.Fatal("empty content detected as binary")
	}
}

func TestDiffMatches(t *testing.T) {
	matches := diffMatches(
		[]string{"a\n", "b\n", "c\n", "d\n"},
		[]string{"a\n", "x\n", "c\n", "d\n", "e\n"})
	want := []int{0, -1, 2, 3}
	if len(matches) != len(want) {
		t.Fatalf("got %v", matches)
	}
	for i := range want {
		if matches[i] != want[i] {
			t.Fatalf("got %v, want %v", matches, want)
		}
	}
	// Identical inputs match every line.
	all := diffMatches([]string{"1", "2", "3"}, []string{"1", "2", "3"})
	for i, m := range all {
		if m != i {
			t.Fatalf("identity diff broken: %v", all)
		}
	}
	// Disjoint inputs match nothing.
	none := diffMatches([]string{"a"}, []string{"b"})
	if none[0] != -1 {
		t.Fatalf("disjoint diff: %v", none)
	}
}

func TestMergeTextCleanRegions(t *testing.T) {
	base := []string{"1\n", "2\n", "3\n", "4\n", "5\n", "6\n", "7\n", "8\n", "9\n", "10\n"}
	ours := []string{"1\n", "2 ours\n", "3\n", "4\n", "5\n", "6\n", "7\n", "8\n", "9\n", "10\n"}
	theirs := []string{"1\n", "2\n", "3\n", "4\n", "5\n", "6\n", "7\n", "8\n", "9 theirs\n", "10\n"}
	merged, clean := mergeText(base, ours, theirs, "HEAD", "side")
	if !clean {
		t.Fatalf("expected clean merge: %v", merged)
	}
	if merged[1] != "2 ours\n" || merged[8] != "9 theirs\n" || len(merged) != 10 {
		t.Fatalf("merged content wrong: %v", merged)
	}
}

func TestMergeTextSameChangeCollapses(t *testing.T) {
	base := []string{"a\n", "b\n", "c\n"}
	both := []string{"a\n", "changed\n", "c\n"}
	merged, clean := mergeText(base, both, both, "HEAD", "side")
	if !clean || strings.Join(merged, "") != "a\nchanged\nc\n" {
		t.Fatalf("same-change merge: clean=%v %v", clean, merged)
	}
}

func TestMergeTextConflictMarkers(t *testing.T) {
	base := []string{"a\n", "b\n", "c\n"}
	ours := []string{"a\n", "ours\n", "c\n"}
	theirs := []string{"a\n", "theirs\n", "c\n"}
	merged, clean := mergeText(base, ours, theirs, "HEAD", "feature")
	if clean {
		t.Fatal("expected conflict")
	}
	joined := strings.Join(merged, "")
	for _, marker := range []string{"<<<<<<< HEAD\n", "=======\n", ">>>>>>> feature\n", "ours\n", "theirs\n"} {
		if !strings.Contains(joined, marker) {
			t.Fatalf("missing %q in %q", marker, joined)
		}
	}
	if !strings.HasPrefix(joined, "a\n") || !strings.HasSuffix(joined, "c\n") {
		t.Fatalf("stable lines damaged: %q", joined)
	}
}

// TestTextFileMergeCleanEndToEnd runs a full repository merge where both
// sides edit different lines of one text file.
func TestTextFileMergeCleanEndToEnd(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	path := filepath.Join(root, "notes.txt")

	base := "alpha\nbeta\ngamma\ndelta\nepsilon\nzeta\neta\ntheta\n"
	writeFile(t, path, []byte(base))
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("base"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateBranch("feature", ""); err != nil {
		t.Fatal(err)
	}

	writeFile(t, path, []byte("alpha\nBETA on main\ngamma\ndelta\nepsilon\nzeta\neta\ntheta\n"))
	if _, err := r.Add(ctx, []string{path}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("main edit"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Checkout(ctx, "feature", false); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, []byte("alpha\nbeta\ngamma\ndelta\nepsilon\nzeta\nETA on feature\ntheta\n"))
	if _, err := r.Add(ctx, []string{path}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("feature edit"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Checkout(ctx, "main", false); err != nil {
		t.Fatal(err)
	}
	result, err := r.Merge(ctx, "feature", "")
	if err != nil {
		t.Fatal(err)
	}
	if result.FastForward || result.AlreadyMerged {
		t.Fatalf("unexpected merge result: %+v", result)
	}
	got, _ := os.ReadFile(path)
	want := "alpha\nBETA on main\ngamma\ndelta\nepsilon\nzeta\nETA on feature\ntheta\n"
	if string(got) != want {
		t.Fatalf("merged content %q, want %q", got, want)
	}
	head, _ := r.Head()
	if head.ID != result.Manifest.ID {
		t.Fatal("clean text merge did not move HEAD to the merge commit")
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestTextFileMergeConflictLifecycle covers the conflict-marker flow: merge
// stops with markers, HEAD does not move, committing is refused while markers
// remain, and resolving + add + commit concludes the merge with two parents.
func TestTextFileMergeConflictLifecycle(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	path := filepath.Join(root, "code.go")

	writeFile(t, path, []byte("package main\n\nfunc main() {\n\tprintln(\"base\")\n}\n"))
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("base"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateBranch("feature", ""); err != nil {
		t.Fatal(err)
	}

	writeFile(t, path, []byte("package main\n\nfunc main() {\n\tprintln(\"main version\")\n}\n"))
	if _, err := r.Add(ctx, []string{path}); err != nil {
		t.Fatal(err)
	}
	mainCommit, err := r.CommitIndex("main edit")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Checkout(ctx, "feature", false); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, []byte("package main\n\nfunc main() {\n\tprintln(\"feature version\")\n}\n"))
	if _, err := r.Add(ctx, []string{path}); err != nil {
		t.Fatal(err)
	}
	featureCommit, err := r.CommitIndex("feature edit")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Checkout(ctx, "main", false); err != nil {
		t.Fatal(err)
	}

	_, err = r.Merge(ctx, "feature", "")
	var conflict *MergeConflictError
	if !errors.As(err, &conflict) || !conflict.Text || len(conflict.Paths) != 1 || conflict.Paths[0] != "code.go" {
		t.Fatalf("expected text conflict in code.go, got %v", err)
	}
	head, _ := r.Head()
	if head.ID != mainCommit.Manifest.ID {
		t.Fatal("conflicted text merge moved HEAD")
	}
	got, _ := os.ReadFile(path)
	content := string(got)
	if !strings.Contains(content, "<<<<<<< HEAD") || !strings.Contains(content, ">>>>>>> feature") ||
		!strings.Contains(content, "main version") || !strings.Contains(content, "feature version") {
		t.Fatalf("conflict markers missing:\n%s", content)
	}
	if _, pending, err := r.loadMergeState(); err != nil || !pending {
		t.Fatalf("MERGE_STATE not recorded: %v", err)
	}

	// Committing while the markers are untouched must be refused.
	if _, err := r.Add(ctx, []string{path}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("premature"); err == nil {
		t.Fatal("commit succeeded with unresolved conflict markers")
	}

	// Resolve, stage, and commit: the commit gets both parents.
	writeFile(t, path, []byte("package main\n\nfunc main() {\n\tprintln(\"resolved version\")\n}\n"))
	if _, err := r.Add(ctx, []string{path}); err != nil {
		t.Fatal(err)
	}
	mergeCommit, err := r.CommitIndex("")
	if err != nil {
		t.Fatal(err)
	}
	if mergeCommit.Manifest.Parent != mainCommit.Manifest.ID ||
		len(mergeCommit.Manifest.MergeParents) != 1 ||
		mergeCommit.Manifest.MergeParents[0] != featureCommit.Manifest.ID {
		t.Fatalf("merge commit parents wrong: %+v", mergeCommit.Manifest)
	}
	if !strings.Contains(mergeCommit.Manifest.Message, "Merge feature into main") {
		t.Fatalf("default merge message lost: %q", mergeCommit.Manifest.Message)
	}
	if _, pending, err := r.loadMergeState(); err != nil || pending {
		t.Fatal("MERGE_STATE not cleared after merge commit")
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}
