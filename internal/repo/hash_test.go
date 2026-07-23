package repo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeebo/blake3"
)

// TestNewRepositoriesUseBlake3 verifies that a fresh repository addresses
// chunks and snapshots with BLAKE3.
func TestNewRepositoriesUseBlake3(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.hashAlgo != hashAlgoBLAKE3 {
		t.Fatalf("new repo hash algo = %q", r.hashAlgo)
	}
	content := []byte("blake3 addressed content")
	writeFile(t, filepath.Join(root, "file.bin"), content)
	if _, err := r.Add(context.Background(), []string{root}); err != nil {
		t.Fatal(err)
	}
	result, err := r.CommitIndex("first")
	if err != nil {
		t.Fatal(err)
	}
	chunkID := result.Manifest.Files[0].Chunks[0].ID
	sum := blake3.Sum256(content)
	if chunkID != hex.EncodeToString(sum[:]) {
		t.Fatalf("chunk id %s is not the BLAKE3 of the content", chunkID)
	}
	r.Close()
	r, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.hashAlgo != hashAlgoBLAKE3 {
		t.Fatal("hash algorithm not persisted across reopen")
	}
	if _, err := r.Verify(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// makeLegacyRepo rewrites config.json without the hash field, simulating a
// repository created before BLAKE3 addressing existed.
func makeLegacyRepo(t *testing.T, r *Repository) {
	t.Helper()
	configPath := filepath.Join(r.MetaDir, "config.json")
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var config repoConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	config.Hash = ""
	legacy, _ := json.MarshalIndent(config, "", "  ")
	if err := os.WriteFile(configPath, append(legacy, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestLegacySHA256RepositoriesKeepWorking ensures a repository without the
// hash config field continues to use SHA-256 addressing everywhere.
func TestLegacySHA256RepositoriesKeepWorking(t *testing.T) {
	root := t.TempDir()
	r, err := Init(root)
	if err != nil {
		t.Fatal(err)
	}
	makeLegacyRepo(t, r)
	r.Close()

	r, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.hashAlgo != hashAlgoSHA256 {
		t.Fatalf("legacy repo hash algo = %q", r.hashAlgo)
	}
	ctx := context.Background()
	content := []byte("legacy sha256 content")
	writeFile(t, filepath.Join(root, "file.bin"), content)
	if _, err := r.Add(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	result, err := r.CommitIndex("legacy commit")
	if err != nil {
		t.Fatal(err)
	}
	chunkID := result.Manifest.Files[0].Chunks[0].ID
	sum := sha256.Sum256(content)
	if chunkID != hex.EncodeToString(sum[:]) {
		t.Fatalf("legacy chunk id %s is not the SHA-256 of the content", chunkID)
	}
	dest := filepath.Join(t.TempDir(), "restore")
	if _, err := r.Restore(ctx, result.Manifest.ID, dest, false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dest, "file.bin"))
	if string(got) != string(content) {
		t.Fatal("legacy repo restore differs")
	}
	if _, err := r.GC(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestCrossHashTransfersRejected checks that push/pull refuse to mix content
// hash algorithms.
func TestCrossHashTransfersRejected(t *testing.T) {
	ctx := context.Background()
	serverRepo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	makeLegacyRepo(t, serverRepo)
	serverRepo.Close()
	serverRepo, err = Open(serverRepo.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer serverRepo.Close()
	server := httptest.NewServer(serverRepo.HTTPHandler(ServerOptions{}))
	defer server.Close()

	client, err := Init(t.TempDir()) // BLAKE3
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.AddRemote("origin", server.URL); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(client.Root, "file.bin"), []byte("data"))
	if _, err := client.Add(ctx, []string{client.Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CommitIndex("commit"); err != nil {
		t.Fatal(err)
	}
	_, err = client.Push(ctx, "origin", "main", false)
	if err == nil || !strings.Contains(err.Error(), "hash") {
		t.Fatalf("cross-hash push should fail with a hash error, got %v", err)
	}
	if _, err := client.PullWithStrategy(ctx, "origin", "main", PullMerge); err == nil || !strings.Contains(err.Error(), "hash") {
		t.Fatalf("cross-hash pull should fail with a hash error, got %v", err)
	}
}

// TestCloneAdoptsServerHash clones from a legacy SHA-256 server and checks
// the clone switches to SHA-256 addressing.
func TestCloneAdoptsServerHash(t *testing.T) {
	ctx := context.Background()
	serverRepo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	makeLegacyRepo(t, serverRepo)
	serverRepo.Close()
	serverRepo, err = Open(serverRepo.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer serverRepo.Close()
	writeFile(t, filepath.Join(serverRepo.Root, "file.bin"), []byte("legacy server data"))
	if _, err := serverRepo.Add(ctx, []string{serverRepo.Root}); err != nil {
		t.Fatal(err)
	}
	commit, err := serverRepo.CommitIndex("legacy commit")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(serverRepo.HTTPHandler(ServerOptions{}))
	defer server.Close()

	cloneDir := filepath.Join(t.TempDir(), "clone")
	clone, result, err := Clone(ctx, server.URL, cloneDir)
	if err != nil {
		t.Fatal(err)
	}
	defer clone.Close()
	if clone.hashAlgo != hashAlgoSHA256 {
		t.Fatalf("clone hash algo = %q, want sha256", clone.hashAlgo)
	}
	if result.Commit != commit.Manifest.ID {
		t.Fatalf("clone got %s, want %s", result.Commit, commit.Manifest.ID)
	}
	got, _ := os.ReadFile(filepath.Join(cloneDir, "file.bin"))
	if string(got) != "legacy server data" {
		t.Fatal("clone content differs")
	}
	if _, err := clone.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}
