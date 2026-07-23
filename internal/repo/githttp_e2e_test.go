package repo

import (
	"bytes"
	"context"
	"math/rand"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// End-to-end tests against a real git client. They are skipped when no git
// binary is available.

func gitBinary(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary not available")
	}
	return path
}

// runGit executes git with a hermetic environment (no user config, no
// credential prompts) and returns combined output.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Test Author",
		"GIT_AUTHOR_EMAIL=author@example.com",
		"GIT_COMMITTER_NAME=Test Committer",
		"GIT_COMMITTER_EMAIL=committer@example.com",
		"HOME="+t.TempDir(),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// runGitErr is runGit that expects failure and returns the output.
func runGitErr(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"HOME="+t.TempDir(),
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("git %s: expected failure, got success\n%s", strings.Join(args, " "), out)
	}
	return string(out)
}

func seedMitHistory(t *testing.T, r *Repository) (binaryData []byte) {
	t.Helper()
	ctx := context.Background()
	writeFile(t, filepath.Join(r.Root, "README.md"), []byte("# assets\n\nhello\n"))
	writeFile(t, filepath.Join(r.Root, "src", "main.txt"), []byte("line1\nline2\n"))
	writeFile(t, filepath.Join(r.Root, "run.sh"), []byte("#!/bin/sh\necho hi\n"))
	if err := os.Chmod(filepath.Join(r.Root, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	binaryData = make([]byte, 300<<10)
	_, _ = rand.New(rand.NewSource(42)).Read(binaryData)
	writeFile(t, filepath.Join(r.Root, "data", "blob.bin"), binaryData)
	if _, err := r.Add(ctx, []string{r.Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("initial import"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Root, "README.md"), []byte("# assets\n\nhello v2\n"))
	if _, err := r.Add(ctx, []string{r.Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("update readme"); err != nil {
		t.Fatal(err)
	}
	return binaryData
}

func TestGitEndToEndCloneFetchPush(t *testing.T) {
	gitBinary(t)
	ctx := context.Background()
	serverRepo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer serverRepo.Close()
	binaryData := seedMitHistory(t, serverRepo)
	server := httptest.NewServer(serverRepo.HTTPHandler(ServerOptions{}))
	defer server.Close()

	workDir := t.TempDir()
	cloneDir := filepath.Join(workDir, "clone")

	// 1. Clone mit history with the stock git client.
	runGit(t, workDir, "clone", server.URL+"/repo", cloneDir)
	for path, want := range map[string][]byte{
		"README.md":     []byte("# assets\n\nhello v2\n"),
		"src/main.txt":  []byte("line1\nline2\n"),
		"run.sh":        []byte("#!/bin/sh\necho hi\n"),
		"data/blob.bin": binaryData,
	} {
		got, err := os.ReadFile(filepath.Join(cloneDir, path))
		if err != nil {
			t.Fatalf("clone missing %s: %v", path, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("clone content of %s differs", path)
		}
	}
	info, err := os.Stat(filepath.Join(cloneDir, "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatal("run.sh lost its executable bit")
	}
	log := runGit(t, cloneDir, "log", "--format=%s")
	if strings.Count(strings.TrimSpace(log), "\n") != 1 {
		t.Fatalf("expected 2 commits in clone, log:\n%s", log)
	}
	if !strings.Contains(log, "update readme") || !strings.Contains(log, "initial import") {
		t.Fatalf("unexpected clone log:\n%s", log)
	}

	// 2. Commit in the git clone and push back into mit.
	writeFile(t, filepath.Join(cloneDir, "src", "new.txt"), []byte("from git\n"))
	writeFile(t, filepath.Join(cloneDir, "data", "blob.bin"), append(binaryData, []byte("appended-by-git")...))
	runGit(t, cloneDir, "add", "-A")
	runGit(t, cloneDir, "commit", "-m", "git-side commit")
	runGit(t, cloneDir, "push", "origin", "main")

	// mit side must see the push as a fast-forwarded snapshot.
	head, err := serverRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	history, err := serverRepo.History(head.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 3 {
		t.Fatalf("mit history has %d snapshots, want 3", len(history))
	}
	if history[0].Message != "git-side commit" {
		t.Fatalf("tip snapshot message = %q", history[0].Message)
	}
	verify, err := serverRepo.Verify(ctx)
	if err != nil {
		t.Fatalf("fsck after push: %v", err)
	}
	if verify.Snapshots != 3 {
		t.Fatalf("fsck snapshots = %d, want 3", verify.Snapshots)
	}

	// The pushed content must be restorable through the mit side.
	restoreDir := filepath.Join(workDir, "restored")
	if _, err := serverRepo.Restore(ctx, head.ID, restoreDir, false); err != nil {
		t.Fatal(err)
	}
	gotBin, err := os.ReadFile(filepath.Join(restoreDir, "data", "blob.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBin, append(binaryData, []byte("appended-by-git")...)) {
		t.Fatal("restored binary content differs after git push")
	}
	gotNew, err := os.ReadFile(filepath.Join(restoreDir, "src", "new.txt"))
	if err != nil || string(gotNew) != "from git\n" {
		t.Fatalf("restored src/new.txt = %q, %v", gotNew, err)
	}

	// 3. git pull right after the push must be a no-op: the advertised git
	// commit id for the pushed snapshot must equal what the client pushed.
	pull := runGit(t, cloneDir, "pull", "--ff-only")
	if !strings.Contains(pull, "up to date") && !strings.Contains(pull, "up-to-date") {
		t.Fatalf("pull after push was not a no-op:\n%s", pull)
	}

	// 4. A mit-side commit must be fetchable by the git client
	// (have/NAK negotiation with incremental object transfer).
	writeFile(t, filepath.Join(serverRepo.Root, "mit-side.txt"), []byte("born in mit\n"))
	if _, err := serverRepo.Add(ctx, []string{serverRepo.Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := serverRepo.CommitIndex("mit-side commit"); err != nil {
		t.Fatal(err)
	}
	runGit(t, cloneDir, "pull", "--ff-only")
	gotMitSide, err := os.ReadFile(filepath.Join(cloneDir, "mit-side.txt"))
	if err != nil || string(gotMitSide) != "born in mit\n" {
		t.Fatalf("mit-side.txt after pull = %q, %v", gotMitSide, err)
	}
	log = runGit(t, cloneDir, "log", "--format=%s")
	if !strings.Contains(log, "mit-side commit") {
		t.Fatalf("clone log missing mit-side commit:\n%s", log)
	}
}

func TestGitEndToEndEmptyRepoPush(t *testing.T) {
	gitBinary(t)
	serverRepo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer serverRepo.Close()
	server := httptest.NewServer(serverRepo.HTTPHandler(ServerOptions{}))
	defer server.Close()

	workDir := t.TempDir()
	cloneDir := filepath.Join(workDir, "clone")
	// Cloning an empty repository warns but succeeds.
	runGit(t, workDir, "clone", server.URL+"/repo", cloneDir)
	writeFile(t, filepath.Join(cloneDir, "first.txt"), []byte("first\n"))
	runGit(t, cloneDir, "add", "-A")
	runGit(t, cloneDir, "commit", "-m", "first commit")
	runGit(t, cloneDir, "push", "origin", "HEAD:main")

	head, err := serverRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	if head.ID == "" {
		t.Fatal("mit HEAD is still unborn after push")
	}
	files, err := serverRepo.manifestFiles(mustLoadManifest(t, serverRepo, head.ID))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "first.txt" {
		t.Fatalf("snapshot files = %+v", files)
	}
}

func mustLoadManifest(t *testing.T, r *Repository, id string) Manifest {
	t.Helper()
	m, err := r.loadManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestGitEndToEndAuth(t *testing.T) {
	gitBinary(t)
	serverRepo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer serverRepo.Close()
	seedMitHistory(t, serverRepo)
	server := httptest.NewServer(serverRepo.HTTPHandler(ServerOptions{Token: "s3cret"}))
	defer server.Close()

	workDir := t.TempDir()
	// No credentials: clone must fail with an auth error, not a hang. With
	// the Basic challenge git tries to prompt for a username first, which
	// is disabled here — that prompt failure is itself the auth failure.
	out := runGitErr(t, workDir, "clone", server.URL+"/repo", filepath.Join(workDir, "nope"))
	if !strings.Contains(out, "401") &&
		!strings.Contains(strings.ToLower(out), "authentication") &&
		!strings.Contains(out, "could not read Username") {
		t.Fatalf("expected an authentication failure, got:\n%s", out)
	}
	// Bearer token via extraHeader.
	runGit(t, workDir, "-c", "http.extraHeader=Authorization: Bearer s3cret",
		"clone", server.URL+"/repo", filepath.Join(workDir, "bearer"))
	// Basic auth with the token as the password (any username).
	basicURL := strings.Replace(server.URL, "http://", "http://mit:s3cret@", 1)
	runGit(t, workDir, "clone", basicURL+"/repo", filepath.Join(workDir, "basic"))
}

func TestGitEndToEndNonFastForwardRejected(t *testing.T) {
	gitBinary(t)
	serverRepo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer serverRepo.Close()
	seedMitHistory(t, serverRepo)
	server := httptest.NewServer(serverRepo.HTTPHandler(ServerOptions{}))
	defer server.Close()

	workDir := t.TempDir()
	cloneA := filepath.Join(workDir, "a")
	runGit(t, workDir, "clone", server.URL+"/repo", cloneA)
	// Two clones race: A pushes, then B (with a stale view) pushes.
	writeFile(t, filepath.Join(cloneA, "a.txt"), []byte("a\n"))
	runGit(t, cloneA, "add", "-A")
	runGit(t, cloneA, "commit", "-m", "from a")
	runGit(t, cloneA, "push", "origin", "main")

	cloneB := filepath.Join(workDir, "b")
	runGit(t, workDir, "clone", server.URL+"/repo", cloneB) // fresh: sees A's commit
	// Rewind B locally to create a divergent history.
	runGit(t, cloneB, "reset", "--hard", "HEAD~1")
	writeFile(t, filepath.Join(cloneB, "b.txt"), []byte("b\n"))
	runGit(t, cloneB, "add", "-A")
	runGit(t, cloneB, "commit", "-m", "from b")
	// Non-force push must be rejected (stale info / non-fast-forward).
	out := runGitErr(t, cloneB, "push", "origin", "main")
	if !strings.Contains(out, "rejected") {
		t.Fatalf("expected rejection, got:\n%s", out)
	}
	// Forced push is allowed, matching git server defaults.
	runGit(t, cloneB, "push", "--force", "origin", "main")
	head, err := serverRepo.Head()
	if err != nil {
		t.Fatal(err)
	}
	history, err := serverRepo.History(head.ID)
	if err != nil {
		t.Fatal(err)
	}
	if history[0].Message != "from b" {
		t.Fatalf("tip = %q, want %q", history[0].Message, "from b")
	}
}
