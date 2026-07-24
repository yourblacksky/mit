package repo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitLFSAttributeMatcher(t *testing.T) {
	matcher := gitLFSMatcher{rules: append(
		parseGitAttributes("", []byte(strings.Join([]string{
			"*.bin filter=lfs diff=lfs merge=lfs -text",
			"vendor/**/raw.dat filter=lfs",
			"excluded.bin -filter",
		}, "\n"))),
		parseGitAttributes("nested", []byte("*.bin -filter\nkeep.bin filter=lfs\n"))...,
	)}
	for path, want := range map[string]bool{
		"asset.bin":               true,
		"dir/asset.bin":           true,
		"excluded.bin":            false,
		"vendor/raw.dat":          true,
		"vendor/a/b/raw.dat":      true,
		"vendor/a/b/not-raw.dat":  false,
		"nested/asset.bin":        false,
		"nested/deeper/asset.bin": false,
		"nested/keep.bin":         true,
		"other/nested/keep.bin":   true,
		"nested/deeper/keep.bin":  true,
		"nested/deeper/plain.txt": false,
	} {
		if got := matcher.lfsFor(path); got != want {
			t.Errorf("lfsFor(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestNativeMITExportsLFSPointerAndEntity(t *testing.T) {
	gitBinary(t)
	ctx := context.Background()
	r, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	entity := bytes.Repeat([]byte("native-lfs-entity-"), 40<<10)
	writeFile(t, filepath.Join(r.Root, ".gitattributes"),
		[]byte("*.bin filter=lfs diff=lfs merge=lfs -text\n"))
	writeFile(t, filepath.Join(r.Root, "asset.bin"), entity)
	writeFile(t, filepath.Join(r.Root, "README.md"), []byte("native import\n"))
	if _, err := r.Add(ctx, []string{r.Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("native LFS import"); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(r.HTTPHandler(ServerOptions{}))
	defer server.Close()
	workDir := t.TempDir()
	cloneDir := filepath.Join(workDir, "clone")
	runGit(t, workDir, "clone", server.URL+"/repo", cloneDir)

	// A stock Git client without the LFS filter sees the canonical pointer in
	// both the Git tree and its worktree, never the expanded entity blob.
	pointer, err := os.ReadFile(filepath.Join(cloneDir, "asset.bin"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(entity)
	oid := hex.EncodeToString(sum[:])
	wantPointer := formatLFSPointer(oid, int64(len(entity)))
	if !bytes.Equal(pointer, wantPointer) {
		t.Fatalf("Git clone asset = %q, want pointer %q", pointer, wantPointer)
	}
	if got := runGit(t, cloneDir, "show", "HEAD:asset.bin"); got != string(wantPointer) {
		t.Fatalf("Git tree asset = %q, want pointer %q", got, wantPointer)
	}

	// The repository-scoped default endpoint used by Git LFS must advertise
	// and download the original entity from the existing MIT chunks.
	batch := lfsBatch(t, server.URL+"/repo", "download", oid, int64(len(entity)))
	action, ok := batch.Objects[0].Actions["download"]
	if !ok {
		t.Fatalf("download action missing: %+v", batch.Objects[0])
	}
	if !strings.Contains(action.Href, "/repo/info/lfs/objects/") {
		t.Fatalf("repository prefix missing from LFS action: %s", action.Href)
	}
	response, err := http.Get(action.Href)
	if err != nil {
		t.Fatal(err)
	}
	downloaded, readErr := io.ReadAll(response.Body)
	response.Body.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(downloaded, entity) {
		t.Fatal("LFS download differs from native entity")
	}

	// A later Git text-only push reuses the pointer blob without sending it
	// again. The receive path must resolve that pointer back to the LFS entity
	// so native MIT history continues to contain the expanded file.
	writeFile(t, filepath.Join(cloneDir, "README.md"), []byte("pushed from Git\n"))
	runGit(t, cloneDir, "add", "README.md")
	runGit(t, cloneDir, "commit", "-m", "Git text update")
	runGit(t, cloneDir, "push", "origin", "main")
	head, err := r.Head()
	if err != nil {
		t.Fatal(err)
	}
	restoreDir := filepath.Join(workDir, "restore")
	if _, err := r.Restore(ctx, head.ID, restoreDir, false); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(filepath.Join(restoreDir, "asset.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored, entity) {
		t.Fatal("native restore contains an LFS pointer instead of the entity")
	}
	if _, err := r.loadLFSRecord(oid); err != nil {
		t.Fatalf("native LFS record missing: %v", err)
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatalf("fsck after LFS round trip: %v", err)
	}
}

func TestGitPushRejectsMissingLFSObject(t *testing.T) {
	r, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	raw := formatLFSPointer(strings.Repeat("a", 64), 123)
	blob, pointer, err := r.blobForLFSPointer(raw, 0o644)
	if !pointer {
		t.Fatal("valid LFS pointer was not recognized")
	}
	if err == nil || !strings.Contains(err.Error(), "is missing") {
		t.Fatalf("missing LFS object error = %v, blob = %+v", err, blob)
	}
}

func TestLegacySyntheticCommitRemainsReadableAfterLFSExportUpgrade(t *testing.T) {
	ctx := context.Background()
	r, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, filepath.Join(r.Root, ".gitattributes"), []byte("*.bin filter=lfs\n"))
	writeFile(t, filepath.Join(r.Root, "asset.bin"), bytes.Repeat([]byte("entity"), 1000))
	if _, err := r.Add(ctx, []string{r.Root}); err != nil {
		t.Fatal(err)
	}
	commit, err := r.CommitIndex("legacy cache migration")
	if err != nil {
		t.Fatal(err)
	}

	maps := r.gitmaps()
	legacyRaw, legacySHA, err := maps.legacySynthCommit(commit.Manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := maps.write(gitMapCommit, commit.Manifest.ID, legacySHA); err != nil {
		t.Fatal(err)
	}
	if err := maps.write(gitMapSnap, legacySHA, commit.Manifest.ID); err != nil {
		t.Fatal(err)
	}
	currentSHA, err := maps.commitForSnapshot(commit.Manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	if currentSHA == legacySHA {
		t.Fatal("LFS-aware synthesis did not change the legacy commit id")
	}
	gotLegacy, err := maps.commitBytes(legacySHA)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotLegacy, legacyRaw) {
		t.Fatal("legacy synthetic commit bytes changed")
	}
	if _, err := r.gitClosure([]string{legacySHA}, nil); err != nil {
		t.Fatalf("legacy closure is unreadable: %v", err)
	}
	if _, err := r.gitClosure([]string{currentSHA}, nil); err != nil {
		t.Fatalf("current LFS closure is unreadable: %v", err)
	}
}
