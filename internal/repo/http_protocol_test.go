package repo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestHTTPPushCloneAndIncrementalPull(t *testing.T) {
	ctx := context.Background()
	serverRepo, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer serverRepo.Close()
	server := httptest.NewServer(serverRepo.HTTPHandler(ServerOptions{}))
	defer server.Close()

	source, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if err := source.AddRemote("origin", server.URL); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 6<<20)
	_, _ = rand.New(rand.NewSource(123)).Read(data)
	sourcePath := filepath.Join(source.Root, "asset.bin")
	writeFile(t, sourcePath, data)
	if _, err := source.Add(ctx, []string{source.Root}); err != nil {
		t.Fatal(err)
	}
	firstCommit, err := source.CommitIndex("first")
	if err != nil {
		t.Fatal(err)
	}
	firstPush, err := source.Push(ctx, "origin", "main", false)
	if err != nil {
		t.Fatal(err)
	}
	if firstPush.ObjectsTransferred < 2 || firstPush.Snapshots != 1 {
		t.Fatalf("unexpected first push: %+v", firstPush)
	}

	cloneDir := filepath.Join(t.TempDir(), "clone")
	clone, cloned, err := Clone(ctx, server.URL, cloneDir)
	if err != nil {
		t.Fatal(err)
	}
	defer clone.Close()
	if cloned.Commit != firstCommit.Manifest.ID {
		t.Fatalf("clone got %s, want %s", cloned.Commit, firstCommit.Manifest.ID)
	}
	got, err := os.ReadFile(filepath.Join(cloneDir, "asset.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("clone content differs")
	}

	changed := append([]byte(nil), data...)
	copy(changed[3<<20:(3<<20)+64], bytes.Repeat([]byte{0xff}, 64))
	writeFile(t, sourcePath, changed)
	if _, err := source.Add(ctx, []string{sourcePath}); err != nil {
		t.Fatal(err)
	}
	secondCommit, err := source.CommitIndex("second")
	if err != nil {
		t.Fatal(err)
	}
	secondPush, err := source.Push(ctx, "origin", "main", false)
	if err != nil {
		t.Fatal(err)
	}
	if secondPush.ObjectsTransferred == 0 || secondPush.ObjectsTransferred >= firstPush.ObjectsTransferred {
		t.Fatalf("push was not block-incremental: first=%+v second=%+v", firstPush, secondPush)
	}
	clonePath := filepath.Join(cloneDir, "asset.bin")
	writeFile(t, clonePath, []byte("dirty local content"))
	if _, err := clone.Pull(ctx, "origin", "main"); err == nil {
		t.Fatal("pull overwrote dirty local content")
	}
	writeFile(t, clonePath, data)
	pulled, err := clone.Pull(ctx, "origin", "main")
	if err != nil {
		t.Fatal(err)
	}
	if pulled.Commit != secondCommit.Manifest.ID ||
		pulled.ObjectsTransferred != secondPush.ObjectsTransferred {
		t.Fatalf("unexpected pull result: %+v", pulled)
	}
	got, err = os.ReadFile(clonePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, changed) {
		t.Fatal("pulled content differs")
	}
	if _, err := clone.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPAuthentication(t *testing.T) {
	r, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	server := httptest.NewServer(r.HTTPHandler(ServerOptions{Token: "secret"}))
	defer server.Close()

	response, err := http.Get(server.URL + "/mit/v1/info")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", response.StatusCode)
	}
	client := NewHTTPClient(server.URL)
	client.Token = "secret"
	if _, err := client.Info(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestGitLFSBatchUploadDownloadAndPack(t *testing.T) {
	r, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	server := httptest.NewServer(r.HTTPHandler(ServerOptions{}))
	defer server.Close()

	data := make([]byte, 4<<20)
	_, _ = rand.New(rand.NewSource(456)).Read(data)
	sum := sha256.Sum256(data)
	oid := hex.EncodeToString(sum[:])
	batch := lfsBatch(t, server.URL, "upload", oid, int64(len(data)))
	upload, ok := batch.Objects[0].Actions["upload"]
	if !ok {
		t.Fatal("upload action missing")
	}
	request, _ := http.NewRequest(http.MethodPut, upload.Href, bytes.NewReader(data))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("LFS upload status=%d", response.StatusCode)
	}

	batch = lfsBatch(t, server.URL, "upload", oid, int64(len(data)))
	if len(batch.Objects[0].Actions) != 0 {
		t.Fatal("existing LFS object requested another upload")
	}
	batch = lfsBatch(t, server.URL, "download", oid, int64(len(data)))
	download, ok := batch.Objects[0].Actions["download"]
	if !ok {
		t.Fatal("download action missing")
	}
	response, err = http.Get(download.Href)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("LFS download differs")
	}
	changed := append([]byte(nil), data...)
	copy(changed[2<<20:(2<<20)+64], bytes.Repeat([]byte{0xaa}, 64))
	changedSum := sha256.Sum256(changed)
	changedOID := hex.EncodeToString(changedSum[:])
	changedBatch := lfsBatch(t, server.URL, "upload", changedOID, int64(len(changed)))
	changedUpload := changedBatch.Objects[0].Actions["upload"]
	request, _ = http.NewRequest(http.MethodPut, changedUpload.Href, bytes.NewReader(changed))
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	firstRecord, err := r.loadLFSRecord(oid)
	if err != nil {
		t.Fatal(err)
	}
	secondRecord, err := r.loadLFSRecord(changedOID)
	if err != nil {
		t.Fatal(err)
	}
	firstChunks := make(map[string]bool)
	for _, chunk := range firstRecord.Chunks {
		firstChunks[chunk.ID] = true
	}
	common := 0
	for _, chunk := range secondRecord.Chunks {
		if firstChunks[chunk.ID] {
			common++
		}
	}
	if common < len(firstRecord.Chunks)/2 {
		t.Fatalf("LFS server did not reuse CDC chunks: %d/%d common", common, len(firstRecord.Chunks))
	}

	if _, err := r.Repack(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.GC(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	response, err = http.Get(download.Href)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(response.Body)
	response.Body.Close()
	if !bytes.Equal(got, data) {
		t.Fatal("LFS object did not survive repack and GC")
	}
	if _, err := r.Verify(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func lfsBatch(t *testing.T, serverURL, operation, oid string, size int64) lfsBatchResponse {
	t.Helper()
	raw, err := json.Marshal(lfsBatchRequest{
		Operation: operation,
		Transfers: []string{"basic"},
		HashAlgo:  "sha256",
		Ref:       &lfsRef{Name: "refs/heads/main"},
		Objects:   []lfsObject{{OID: oid, Size: size}},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodPost, serverURL+"/info/lfs/objects/batch", bytes.NewReader(raw))
	request.Header.Set("Content-Type", lfsMediaType)
	request.Header.Set("Accept", lfsMediaType)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("batch status=%d body=%s", response.StatusCode, body)
	}
	var batch lfsBatchResponse
	if err := json.NewDecoder(response.Body).Decode(&batch); err != nil {
		t.Fatal(err)
	}
	return batch
}
