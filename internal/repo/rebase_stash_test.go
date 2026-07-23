package repo

import (
	"context"
	"errors"
	"math/rand"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRebaseReplaysFirstParentChain(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()

	writeFile(t, filepath.Join(root, "shared.txt"), []byte("line1\nline2\nline3\n"))
	writeFile(t, filepath.Join(root, "feature.txt"), []byte("feature base\n"))
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	base, err := r.CommitIndex("base")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateBranch("feature", ""); err != nil {
		t.Fatal(err)
	}

	// Two commits on feature.
	if _, err := r.Checkout(ctx, "feature", false); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "feature.txt"), []byte("feature base\nstep one\n"))
	if _, err := r.Add(ctx, []string{filepath.Join(root, "feature.txt")}); err != nil {
		t.Fatal(err)
	}
	first, err := r.CommitIndex("feature step one")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "feature.txt"), []byte("feature base\nstep one\nstep two\n"))
	if _, err := r.Add(ctx, []string{filepath.Join(root, "feature.txt")}); err != nil {
		t.Fatal(err)
	}
	second, err := r.CommitIndex("feature step two")
	if err != nil {
		t.Fatal(err)
	}

	// One commit on main.
	if _, err := r.Checkout(ctx, "main", false); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "shared.txt"), []byte("line1\nline2 main\nline3\n"))
	if _, err := r.Add(ctx, []string{filepath.Join(root, "shared.txt")}); err != nil {
		t.Fatal(err)
	}
	mainCommit, err := r.CommitIndex("main work")
	if err != nil {
		t.Fatal(err)
	}

	// Rebase feature onto main.
	if _, err := r.Checkout(ctx, "feature", false); err != nil {
		t.Fatal(err)
	}
	result, err := r.Rebase(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if result.FastForward || result.UpToDate || result.Rewritten != 2 {
		t.Fatalf("unexpected rebase result: %+v", result)
	}
	head, _ := r.Head()
	if head.Branch != "feature" || head.ID == first.Manifest.ID || head.ID == second.Manifest.ID {
		t.Fatalf("feature branch not rewritten: %+v", head)
	}
	history, err := r.History("feature")
	if err != nil {
		t.Fatal(err)
	}
	// replayed two, replayed one, main work, base
	if len(history) != 4 || history[2].ID != mainCommit.Manifest.ID || history[3].ID != base.Manifest.ID {
		t.Fatalf("rebased history wrong: %v", history)
	}
	if history[0].Message != "feature step two" || history[1].Message != "feature step one" {
		t.Fatalf("messages not preserved: %q %q", history[0].Message, history[1].Message)
	}
	got, _ := os.ReadFile(filepath.Join(root, "feature.txt"))
	if string(got) != "feature base\nstep one\nstep two\n" {
		t.Fatalf("rebased content %q", got)
	}
	got, _ = os.ReadFile(filepath.Join(root, "shared.txt"))
	if string(got) != "line1\nline2 main\nline3\n" {
		t.Fatalf("main content lost: %q", got)
	}
	// Rebasing again is a no-op.
	again, err := r.Rebase(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !again.UpToDate {
		t.Fatalf("second rebase not up to date: %+v", again)
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRebaseFastForwardAndConflict(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	path := filepath.Join(root, "file.txt")

	writeFile(t, path, []byte("v1\n"))
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	base, err := r.CommitIndex("base")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateBranch("side", ""); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, []byte("v1\nmain\n"))
	if _, err := r.Add(ctx, []string{path}); err != nil {
		t.Fatal(err)
	}
	mainCommit, err := r.CommitIndex("main")
	if err != nil {
		t.Fatal(err)
	}

	// side is strictly behind: rebase fast-forwards.
	if _, err := r.Checkout(ctx, "side", false); err != nil {
		t.Fatal(err)
	}
	ff, err := r.Rebase(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !ff.FastForward || ff.Manifest.ID != mainCommit.Manifest.ID {
		t.Fatalf("expected fast-forward: %+v", ff)
	}

	// Diverge with conflicting text edits.
	if _, err := r.Checkout(ctx, base.Manifest.ID[:12], false); err != nil {
		t.Fatal(err)
	}
	// Re-attach to a new branch at the base to diverge.
	if _, err := r.CreateBranch("diverge", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Checkout(ctx, "diverge", false); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, []byte("v1\ndiverge\n"))
	if _, err := r.Add(ctx, []string{path}); err != nil {
		t.Fatal(err)
	}
	divergeCommit, err := r.CommitIndex("diverge edit")
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Rebase(ctx, "main")
	var conflict *MergeConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected rebase conflict, got %v", err)
	}
	head, _ := r.Head()
	if head.ID != divergeCommit.Manifest.ID {
		t.Fatal("conflicted rebase moved HEAD")
	}
	status, err := r.WorktreeStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Staged)+len(status.Unstaged) != 0 {
		t.Fatalf("conflicted rebase left a dirty tree: %+v", status)
	}
}

func TestStashRoundTrip(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	path := filepath.Join(root, "work.txt")

	writeFile(t, path, []byte("committed\n"))
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("base"); err != nil {
		t.Fatal(err)
	}

	// Nothing to stash on a clean tree.
	if _, saved, err := r.StashPush(ctx, ""); err != nil || saved {
		t.Fatalf("clean stash push: saved=%v err=%v", saved, err)
	}

	writeFile(t, path, []byte("committed\nwork in progress\n"))
	entry, saved, err := r.StashPush(ctx, "half done")
	if err != nil || !saved {
		t.Fatalf("stash push: saved=%v err=%v", saved, err)
	}
	if !strings.Contains(entry.Message, "On main: half done") {
		t.Fatalf("unexpected stash message %q", entry.Message)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "committed\n" {
		t.Fatalf("stash push did not restore HEAD content: %q", got)
	}
	status, err := r.WorktreeStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Staged)+len(status.Unstaged) != 0 {
		t.Fatalf("stash push left a dirty tree: %+v", status)
	}
	entries, err := r.StashList()
	if err != nil || len(entries) != 1 {
		t.Fatalf("stash list: %+v %v", entries, err)
	}
	// refs/stash points at the top entry.
	raw, err := os.ReadFile(filepath.Join(r.MetaDir, "refs", "stash"))
	if err != nil || strings.TrimSpace(string(raw)) != entry.ID {
		t.Fatalf("refs/stash = %q, want %s", raw, entry.ID)
	}

	// Apply: the change reappears unstaged, the entry stays.
	applied, err := r.StashApply(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if applied.ID != entry.ID {
		t.Fatal("apply returned the wrong entry")
	}
	got, _ = os.ReadFile(path)
	if string(got) != "committed\nwork in progress\n" {
		t.Fatalf("apply restored %q", got)
	}
	status, err = r.WorktreeStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Unstaged) != 1 || len(status.Staged) != 0 {
		t.Fatalf("stash apply should leave unstaged changes: %+v", status)
	}
	if entries, _ := r.StashList(); len(entries) != 1 {
		t.Fatal("apply consumed the stash entry")
	}

	// Applying over a dirty tree is refused.
	if _, err := r.StashApply(ctx, 0); err == nil {
		t.Fatal("apply over dirty tree succeeded")
	}

	// Pop with a clean tree applies and drops.
	if _, err := r.Reset(ctx, "HEAD", ResetHard); err != nil {
		t.Fatal(err)
	}
	popped, err := r.StashPop(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if popped.ID != entry.ID {
		t.Fatal("pop returned the wrong entry")
	}
	got, _ = os.ReadFile(path)
	if string(got) != "committed\nwork in progress\n" {
		t.Fatalf("pop restored %q", got)
	}
	if entries, _ := r.StashList(); len(entries) != 0 {
		t.Fatal("pop kept the stash entry")
	}
	if _, err := r.StashDrop(0); err == nil {
		t.Fatal("drop on empty stash succeeded")
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestPullStrategies(t *testing.T) {
	ctx := context.Background()
	serverRepo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer serverRepo.Close()
	server := httptest.NewServer(serverRepo.HTTPHandler(ServerOptions{}))
	defer server.Close()

	// Source repository pushes the initial history.
	source, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if err := source.AddRemote("origin", server.URL); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 1<<20)
	_, _ = rand.New(rand.NewSource(7)).Read(data)
	writeFile(t, filepath.Join(source.Root, "data.bin"), data)
	writeFile(t, filepath.Join(source.Root, "notes.txt"), []byte("one\ntwo\nthree\n"))
	if _, err := source.Add(ctx, []string{source.Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.CommitIndex("first"); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Push(ctx, "origin", "main", false); err != nil {
		t.Fatal(err)
	}

	cloneDir := filepath.Join(t.TempDir(), "clone")
	clone, _, err := Clone(ctx, server.URL, cloneDir)
	if err != nil {
		t.Fatal(err)
	}
	defer clone.Close()

	// Diverge: local commit in the clone, another pushed commit from source.
	writeFile(t, filepath.Join(cloneDir, "local.txt"), []byte("local work\n"))
	if _, err := clone.Add(ctx, []string{filepath.Join(cloneDir, "local.txt")}); err != nil {
		t.Fatal(err)
	}
	localCommit, err := clone.CommitIndex("local work")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(source.Root, "notes.txt"), []byte("one\ntwo\nthree\nfour\n"))
	if _, err := source.Add(ctx, []string{filepath.Join(source.Root, "notes.txt")}); err != nil {
		t.Fatal(err)
	}
	remoteCommit, err := source.CommitIndex("remote work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Push(ctx, "origin", "main", false); err != nil {
		t.Fatal(err)
	}

	// --ff-only must reject the non-fast-forward pull.
	if _, err := clone.PullWithStrategy(ctx, "origin", "main", PullFFOnly); err == nil {
		t.Fatal("ff-only pull succeeded on a diverged branch")
	}
	head, _ := clone.Head()
	if head.ID != localCommit.Manifest.ID {
		t.Fatal("ff-only failure moved HEAD")
	}

	// --rebase replays the local commit on top of the remote head.
	if _, err := clone.PullWithStrategy(ctx, "origin", "main", PullRebase); err != nil {
		t.Fatal(err)
	}
	head, _ = clone.Head()
	if head.ID == localCommit.Manifest.ID {
		t.Fatal("rebase pull kept the old commit id")
	}
	history, err := clone.History("main")
	if err != nil {
		t.Fatal(err)
	}
	if len(history) < 2 || history[1].ID != remoteCommit.Manifest.ID {
		t.Fatalf("rebased pull history wrong: %v", history)
	}
	if got, _ := os.ReadFile(filepath.Join(cloneDir, "local.txt")); string(got) != "local work\n" {
		t.Fatal("local change lost during rebase pull")
	}
	if got, _ := os.ReadFile(filepath.Join(cloneDir, "notes.txt")); string(got) != "one\ntwo\nthree\nfour\n" {
		t.Fatal("remote change missing after rebase pull")
	}

	// Diverge again and use the default merge strategy.
	writeFile(t, filepath.Join(cloneDir, "local2.txt"), []byte("more local\n"))
	if _, err := clone.Add(ctx, []string{filepath.Join(cloneDir, "local2.txt")}); err != nil {
		t.Fatal(err)
	}
	if _, err := clone.CommitIndex("local work 2"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(source.Root, "remote2.txt"), []byte("more remote\n"))
	if _, err := source.Add(ctx, []string{filepath.Join(source.Root, "remote2.txt")}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.CommitIndex("remote work 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Push(ctx, "origin", "main", false); err != nil {
		t.Fatal(err)
	}
	if _, err := clone.PullWithStrategy(ctx, "origin", "main", PullMerge); err != nil {
		t.Fatal(err)
	}
	head, _ = clone.Head()
	merged, err := clone.loadManifest(head.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.MergeParents) != 1 {
		t.Fatalf("merge pull did not create a merge commit: %+v", merged)
	}
	for _, name := range []string{"local2.txt", "remote2.txt"} {
		if _, err := os.Stat(filepath.Join(cloneDir, name)); err != nil {
			t.Fatalf("%s missing after merge pull: %v", name, err)
		}
	}
	if _, err := clone.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}
