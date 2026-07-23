package repo

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPktLineRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	pkt := newPktWriter(&buf)
	for _, payload := range []string{"hello\n", "# service=git-upload-pack\n", ""} {
		if err := pkt.writeString(payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := pkt.writeFlush(); err != nil {
		t.Fatal(err)
	}
	if err := pkt.writeString("after flush"); err != nil {
		t.Fatal(err)
	}

	reader := newPktReader(&buf)
	for _, want := range []string{"hello\n", "# service=git-upload-pack\n", ""} {
		got, err := reader.readPacket()
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("packet = %q, want %q", got, want)
		}
	}
	if _, err := reader.readPacket(); !errors.Is(err, pktFlush) {
		t.Fatalf("expected pktFlush, got %v", err)
	}
	got, err := reader.readPacket()
	if err != nil || string(got) != "after flush" {
		t.Fatalf("post-flush packet = %q, %v", got, err)
	}
	if _, err := reader.readPacket(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after stream end, got %v", err)
	}
}

func TestPktLineRejectsGarbage(t *testing.T) {
	reader := newPktReader(strings.NewReader("zzzzjunk"))
	if _, err := reader.readPacket(); !errors.Is(err, errNotPktLine) {
		t.Fatalf("expected errNotPktLine, got %v", err)
	}
}

func TestSidebandFraming(t *testing.T) {
	var buf bytes.Buffer
	band := newSidebandWriter(&buf, true)
	big := bytes.Repeat([]byte("x"), pktMaxPayload*2+100)
	if err := band.writeBand(sidebandData, big); err != nil {
		t.Fatal(err)
	}
	if err := band.writeBand(sidebandProgress, []byte("working\n")); err != nil {
		t.Fatal(err)
	}

	reader := newPktReader(&buf)
	var data bytes.Buffer
	var progress bytes.Buffer
	for {
		payload, err := reader.readPacket()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch payload[0] {
		case sidebandData:
			data.Write(payload[1:])
		case sidebandProgress:
			progress.Write(payload[1:])
		default:
			t.Fatalf("unexpected channel %d", payload[0])
		}
	}
	if !bytes.Equal(data.Bytes(), big) {
		t.Fatalf("side-band data corrupted: got %d bytes, want %d", data.Len(), len(big))
	}
	if progress.String() != "working\n" {
		t.Fatalf("progress = %q", progress.String())
	}
}

func TestGitCommitFormatParseRoundTrip(t *testing.T) {
	commit := gitCommit{
		Tree:      "1111111111111111111111111111111111111111",
		Parents:   []string{"2222222222222222222222222222222222222222", "3333333333333333333333333333333333333333"},
		Author:    gitIdentity{Name: "A U Thor", Email: "a@example.com", When: 1700000000, TZ: "+0800"},
		Committer: gitIdentity{Name: "C O Mitter", Email: "c@example.com", When: 1700000100, TZ: "-0500"},
		Message:   "subject line\n\nbody text\n",
	}
	raw := formatGitCommit(commit)
	parsed, err := parseGitCommit(raw)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Tree != commit.Tree || len(parsed.Parents) != 2 || parsed.Parents[1] != commit.Parents[1] {
		t.Fatalf("parsed commit mismatch: %+v", parsed)
	}
	if parsed.Author.Name != "A U Thor" || parsed.Author.When != 1700000000 || parsed.Author.TZ != "+0800" {
		t.Fatalf("author mismatch: %+v", parsed.Author)
	}
	if parsed.Committer.Email != "c@example.com" || parsed.Committer.TZ != "-0500" {
		t.Fatalf("committer mismatch: %+v", parsed.Committer)
	}
	if parsed.Message != commit.Message {
		t.Fatalf("message = %q", parsed.Message)
	}
	if got := gitObjectID(gitObjCommit, raw); !validGitSHA(got) {
		t.Fatalf("commit id %q is not a sha1", got)
	}
}

func TestGitTreeFormatParseRoundTrip(t *testing.T) {
	entries := []gitTreeEntry{
		{Mode: "100644", Name: "z.txt", SHA: strings.Repeat("11", 20)},
		{Mode: "40000", Name: "d", SHA: strings.Repeat("22", 20)},
		{Mode: "100755", Name: "run.sh", SHA: strings.Repeat("33", 20)},
		{Mode: "100644", Name: "d.txt", SHA: strings.Repeat("44", 20)},
	}
	raw, err := formatGitTree(entries)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseGitTree(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != len(entries) {
		t.Fatalf("parsed %d entries, want %d", len(parsed), len(entries))
	}
	// Git sort rule: "d.txt" (blob) sorts before "d/" (tree), which sorts
	// before "run.sh" and "z.txt".
	var order []string
	for _, entry := range parsed {
		order = append(order, entry.Name)
	}
	want := []string{"d.txt", "d", "run.sh", "z.txt"}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("tree order = %v, want %v", order, want)
		}
	}
	for i, entry := range parsed {
		if entry.SHA != []string{strings.Repeat("44", 20), strings.Repeat("22", 20), strings.Repeat("33", 20), strings.Repeat("11", 20)}[i] {
			t.Fatalf("entry %d sha mismatch", i)
		}
	}
	if entry := parsed[1]; !entry.isTree() || entry.Mode != "40000" {
		t.Fatalf("subtree entry malformed: %+v", entry)
	}
}

func TestGitDeltaApply(t *testing.T) {
	base := []byte("the quick brown fox jumps over the lazy dog")
	// Delta: copy "the quick brown fox", insert "red ", copy the rest.
	var delta bytes.Buffer
	delta.WriteByte(byte(len(base))) // source size varint (fits in one byte)
	target := len("the quick brown fox") + 4 + len(" jumps over the lazy dog")
	delta.WriteByte(byte(target))
	// copy offset 0 size 19: cmd = 0x80 | offset-byte0 | size-byte0
	delta.WriteByte(0x80 | 0x01 | 0x10)
	delta.WriteByte(0)  // offset = 0
	delta.WriteByte(19) // size = 19
	// insert "red "
	delta.WriteByte(4)
	delta.WriteString("red ")
	// copy offset 19 size 24 (rest)
	delta.WriteByte(0x80 | 0x01 | 0x10)
	delta.WriteByte(19)
	delta.WriteByte(24)

	result, err := applyGitDelta(base, delta.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	want := "the quick brown foxred  jumps over the lazy dog"
	// Note: insert happens between the two copies.
	want = "the quick brown fox" + "red " + " jumps over the lazy dog"
	if string(result) != want {
		t.Fatalf("delta result = %q, want %q", result, want)
	}
}

func TestGitPackRoundTrip(t *testing.T) {
	commitRaw := formatGitCommit(gitCommit{
		Tree:      strings.Repeat("aa", 20),
		Author:    gitIdentity{Name: "t", Email: "t@t", When: 1, TZ: "+0000"},
		Committer: gitIdentity{Name: "t", Email: "t@t", When: 1, TZ: "+0000"},
		Message:   "msg\n",
	})
	blobContent := bytes.Repeat([]byte("blobby "), 300000) // ~2.1MB, stays in memory
	treeRaw, err := formatGitTree([]gitTreeEntry{
		{Mode: "100644", Name: "f", SHA: gitObjectID(gitObjBlob, blobContent)},
	})
	if err != nil {
		t.Fatal(err)
	}
	objects := []gitPackObject{
		{SHA: gitObjectID(gitObjCommit, commitRaw), Type: gitObjCommit, Size: int64(len(commitRaw)), Open: memOpener(commitRaw)},
		{SHA: gitObjectID(gitObjTree, treeRaw), Type: gitObjTree, Size: int64(len(treeRaw)), Open: memOpener(treeRaw)},
		{SHA: gitObjectID(gitObjBlob, blobContent), Type: gitObjBlob, Size: int64(len(blobContent)), Open: memOpener(blobContent)},
	}
	var pack bytes.Buffer
	if err := writeGitPack(&pack, objects); err != nil {
		t.Fatal(err)
	}
	entries, err := gitReadPack(bytes.NewReader(pack.Bytes()), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("read %d entries, want 3", len(entries))
	}
	for i, entry := range entries {
		if entry.SHA != objects[i].SHA || entry.Type != objects[i].Type || entry.Size != objects[i].Size {
			t.Fatalf("entry %d = %+v, want %+v", i, entry, objects[i])
		}
		content, err := entry.spool.readAll()
		if err != nil {
			t.Fatal(err)
		}
		var want []byte
		switch i {
		case 0:
			want = commitRaw
		case 1:
			want = treeRaw
		case 2:
			want = blobContent
		}
		if !bytes.Equal(content, want) {
			t.Fatalf("entry %d content mismatch", i)
		}
	}
}

func writeDeltaVarint(w *bytes.Buffer, n int64) {
	for {
		b := byte(n & 0x7f)
		n >>= 7
		if n > 0 {
			b |= 0x80
		}
		w.WriteByte(b)
		if n == 0 {
			return
		}
	}
}

func writeZlib(t *testing.T, w io.Writer, data []byte) {
	t.Helper()
	zw := zlib.NewWriter(w)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestGitPackDeltaResolution(t *testing.T) {
	// Build a pack by hand containing a REF_DELTA against a full blob.
	base := bytes.Repeat([]byte("abcdefghij"), 1000) // 10KB
	var delta bytes.Buffer
	writeDeltaVarint(&delta, int64(len(base)))
	writeDeltaVarint(&delta, int64(len(base)+5))
	// copy the whole base: offset 0, size len(base) (needs 2 size bytes)
	delta.WriteByte(0x80 | 0x01 | 0x10 | 0x20)
	delta.WriteByte(0)
	delta.WriteByte(byte(len(base) & 0xff))
	delta.WriteByte(byte(len(base) >> 8))
	delta.WriteByte(5)
	delta.WriteString("+tail")

	baseSHA := gitObjectID(gitObjBlob, base)
	var pack bytes.Buffer
	hw := sha1.New()
	w := io.MultiWriter(&pack, hw)
	header := []byte("PACK\x00\x00\x00\x02\x00\x00\x00\x02")
	if _, err := w.Write(header); err != nil {
		t.Fatal(err)
	}
	// entry 1: full blob
	if err := writePackEntryHeader(w, gitObjBlob, int64(len(base))); err != nil {
		t.Fatal(err)
	}
	writeZlib(t, w, base)
	// entry 2: ref-delta against it
	if err := writePackEntryHeader(w, gitObjRefDelta, int64(delta.Len())); err != nil {
		t.Fatal(err)
	}
	shaBytes, err := hex.DecodeString(baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(shaBytes); err != nil {
		t.Fatal(err)
	}
	writeZlib(t, w, delta.Bytes())
	if _, err := pack.Write(hw.Sum(nil)); err != nil {
		t.Fatal(err)
	}

	entries, err := gitReadPack(bytes.NewReader(pack.Bytes()), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("read %d entries, want 2", len(entries))
	}
	deltaEntry := entries[1]
	content, err := deltaEntry.spool.readAll()
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]byte(nil), base...), []byte("+tail")...)
	if !bytes.Equal(content, want) {
		t.Fatalf("delta result mismatch: got %d bytes", len(content))
	}
	if deltaEntry.SHA != gitObjectID(gitObjBlob, want) {
		t.Fatalf("delta sha = %s, want %s", deltaEntry.SHA, gitObjectID(gitObjBlob, want))
	}
	if deltaEntry.Type != gitObjBlob {
		t.Fatalf("delta type = %d, want blob", deltaEntry.Type)
	}
}

func TestGitSynthesisDeterministic(t *testing.T) {
	ctx := context.Background()
	r, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, filepath.Join(r.Root, "dir", "sub", "a.txt"), []byte("alpha\n"))
	writeFile(t, filepath.Join(r.Root, "b.bin"), bytes.Repeat([]byte{7}, 70000))
	if err := os.Chmod(filepath.Join(r.Root, "b.bin"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Add(ctx, []string{r.Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("first"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.Root, "dir", "c.txt"), []byte("gamma\n"))
	if _, err := r.Add(ctx, []string{r.Root}); err != nil {
		t.Fatal(err)
	}
	second, err := r.CommitIndex("second")
	if err != nil {
		t.Fatal(err)
	}

	maps := r.gitmaps()
	raw1, sha1a, err := maps.synthCommit(second.Manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A second synthesis (cache warm) must produce identical bytes and id.
	maps2 := r.gitmaps()
	raw2, sha1b, err := maps2.synthCommit(second.Manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sha1a != sha1b || !bytes.Equal(raw1, raw2) {
		t.Fatal("synthesis is not deterministic")
	}
	commit, err := parseGitCommit(raw1)
	if err != nil {
		t.Fatal(err)
	}
	if len(commit.Parents) != 1 {
		t.Fatalf("parents = %v", commit.Parents)
	}
	if commit.Message != "second" {
		t.Fatalf("message = %q", commit.Message)
	}
	// Parent chain resolves back through the first commit.
	parentRaw, err := maps.commitBytes(commit.Parents[0])
	if err != nil {
		t.Fatal(err)
	}
	parent, err := parseGitCommit(parentRaw)
	if err != nil {
		t.Fatal(err)
	}
	if len(parent.Parents) != 0 {
		t.Fatalf("root commit has parents: %v", parent.Parents)
	}
	// Tree round trip: synthesized tree lists both files with git modes.
	treeRaw, err := maps.treeBytes(commit.Tree)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := parseGitTree(treeRaw)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, entry := range entries {
		names[entry.Name] = entry.Mode
	}
	if names["dir"] != "40000" || names["b.bin"] != "100644" {
		t.Fatalf("root tree entries = %v", names)
	}
	// exec bit survives the mapping
	head, _ := r.Head()
	_ = head
	execPath := filepath.Join(r.Root, "run.sh")
	writeFile(t, execPath, []byte("#!/bin/sh\n"))
	if err := os.Chmod(execPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Add(ctx, []string{execPath}); err != nil {
		t.Fatal(err)
	}
	third, err := r.CommitIndex("third")
	if err != nil {
		t.Fatal(err)
	}
	_, thirdSHA, err := maps.synthCommit(third.Manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	thirdRaw, _ := maps.commitBytes(thirdSHA)
	thirdCommit, _ := parseGitCommit(thirdRaw)
	thirdTreeRaw, _ := maps.treeBytes(thirdCommit.Tree)
	thirdEntries, _ := parseGitTree(thirdTreeRaw)
	found := ""
	for _, entry := range thirdEntries {
		if entry.Name == "run.sh" {
			found = entry.Mode
		}
	}
	if found != "100755" {
		t.Fatalf("run.sh mode = %q, want 100755", found)
	}
}

func TestGitSynthesisBlobContentMatchesGitSHA1(t *testing.T) {
	ctx := context.Background()
	r, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	content := []byte("hello git world\n")
	writeFile(t, filepath.Join(r.Root, "f.txt"), content)
	if _, err := r.Add(ctx, []string{r.Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitIndex("c"); err != nil {
		t.Fatal(err)
	}
	head, err := r.Head()
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := r.loadManifest(head.ID)
	if err != nil {
		t.Fatal(err)
	}
	blobID := mustTreeBlobID(t, r, manifest.Tree, "f.txt")
	blob, err := r.loadBlob(blobID)
	if err != nil {
		t.Fatal(err)
	}
	maps := r.gitmaps()
	gotSHA, err := maps.synthBlobSHA(blobID, blob)
	if err != nil {
		t.Fatal(err)
	}
	if want := gitObjectID(gitObjBlob, content); gotSHA != want {
		t.Fatalf("git blob sha = %s, want %s", gotSHA, want)
	}
}

func mustTreeBlobID(t *testing.T, r *Repository, rootID, name string) string {
	t.Helper()
	tree, err := r.loadTree(rootID)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range tree.Entries {
		if entry.Name == name && entry.Type == "blob" {
			return entry.ID
		}
	}
	t.Fatalf("blob %q not found in tree %s", name, rootID)
	return ""
}
