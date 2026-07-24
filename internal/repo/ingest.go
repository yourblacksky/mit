package repo

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/hj/mit/internal/chunker"
)

func (r *Repository) ingestFile(path, rel string, info fs.FileInfo) (File, int, int64, error) {
	return r.ingestFileWithPutter(path, rel, info, r.putObject)
}

type objectPutter func(data []byte, compress bool) (id string, created bool, stored int64, err error)

func (r *Repository) ingestFileWithPutter(path, rel string, info fs.FileInfo, put objectPutter) (File, int, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return File{}, 0, 0, err
	}
	defer f.Close()
	splitter, err := chunker.New(f, chunker.Config{})
	if err != nil {
		return File{}, 0, 0, err
	}
	file := File{Path: rel, Mode: uint32(info.Mode().Perm()), Size: info.Size()}
	fileHash := r.newHasher()
	compress := !alreadyCompressed[strings.ToLower(filepath.Ext(rel))]
	var newChunks int
	var stored int64
	for {
		chunk, err := splitter.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return File{}, 0, 0, fmt.Errorf("chunk %s: %w", rel, err)
		}
		_, _ = fileHash.Write(chunk)
		id, created, objectBytes, err := put(chunk, compress)
		if err != nil {
			return File{}, 0, 0, fmt.Errorf("store %s: %w", rel, err)
		}
		file.Chunks = append(file.Chunks, ChunkRef{ID: id, Size: len(chunk)})
		if created {
			newChunks++
			stored += objectBytes
		}
	}
	file.SHA256 = hex.EncodeToString(fileHash.Sum(nil))
	return file, newChunks, stored, nil
}

// assembleBlob reconstructs a blob's full content from its chunks.
func (r *Repository) assembleBlob(blob Blob) ([]byte, error) {
	var content bytes.Buffer
	content.Grow(int(blob.Size))
	for _, ref := range blob.Chunks {
		data, err := r.getObject(ref.ID)
		if err != nil {
			return nil, err
		}
		if len(data) != ref.Size {
			return nil, fmt.Errorf("chunk %s size mismatch", ref.ID)
		}
		content.Write(data)
	}
	if int64(content.Len()) != blob.Size {
		return nil, fmt.Errorf("blob size mismatch: want %d, got %d", blob.Size, content.Len())
	}
	return content.Bytes(), nil
}

// ingestBytes chunks and stores in-memory content as if it were a file at rel
// (used for merge results), returning the assembled blob.
func (r *Repository) ingestBytes(data []byte, rel string, mode uint32) (Blob, error) {
	splitter, err := chunker.New(bytes.NewReader(data), chunker.Config{})
	if err != nil {
		return Blob{}, err
	}
	blob := Blob{Version: blobVersion, Mode: mode, Size: int64(len(data))}
	fileHash := r.newHasher()
	compress := !alreadyCompressed[strings.ToLower(filepath.Ext(rel))]
	for {
		chunk, err := splitter.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Blob{}, err
		}
		_, _ = fileHash.Write(chunk)
		id, _, _, err := r.putObject(chunk, compress)
		if err != nil {
			return Blob{}, err
		}
		blob.Chunks = append(blob.Chunks, ChunkRef{ID: id, Size: len(chunk)})
	}
	blob.SHA256 = hex.EncodeToString(fileHash.Sum(nil))
	return blob, nil
}

// streamBlobChunks writes a blob's chunk contents to w in order.
func (r *Repository) streamBlobChunks(blob Blob, w io.Writer) error {
	var written int64
	for _, ref := range blob.Chunks {
		data, err := r.getObject(ref.ID)
		if err != nil {
			return err
		}
		if len(data) != ref.Size {
			return fmt.Errorf("chunk %s size mismatch", ref.ID)
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		written += int64(len(data))
	}
	if written != blob.Size {
		return fmt.Errorf("blob size mismatch: want %d, got %d", blob.Size, written)
	}
	return nil
}

// blobReader streams a mit blob as one ReadCloser (used for pack generation).
type blobReader struct {
	r      *Repository
	blob   Blob
	index  int
	chunk  []byte
	offset int
}

func (r *Repository) openBlobStream(blob Blob) io.ReadCloser {
	return &blobReader{r: r, blob: blob}
}
func (b *blobReader) Read(p []byte) (int, error) {
	for b.offset >= len(b.chunk) {
		if b.index >= len(b.blob.Chunks) {
			return 0, io.EOF
		}
		data, err := b.r.getObject(b.blob.Chunks[b.index].ID)
		if err != nil {
			return 0, err
		}
		if len(data) != b.blob.Chunks[b.index].Size {
			return 0, fmt.Errorf("chunk %s size mismatch", b.blob.Chunks[b.index].ID)
		}
		b.chunk = data
		b.offset = 0
		b.index++
	}
	n := copy(p, b.chunk[b.offset:])
	b.offset += n
	return n, nil
}
func (b *blobReader) Close() error { return nil }

// --- git object access for the wire handlers ---

// gitCommitSource returns the wire bytes of a commit: the original pushed
// object when stored, otherwise the deterministic synthesis.
func (s *gitMapStore) commitBytes(sha string) ([]byte, error) {
	if raw, err := s.readRaw(gitRawCommit, sha); err == nil {
		return raw, nil
	}
	snapshotID, err := s.snapshotForCommit(sha)
	if err != nil {
		return nil, fmt.Errorf("unknown git commit %s", shortGitSHA(sha))
	}
	raw, synthSHA, err := s.synthCommit(snapshotID)
	if err != nil {
		return nil, err
	}
	if synthSHA == sha {
		return raw, nil
	}
	legacyRaw, legacySHA, err := s.legacySynthCommit(snapshotID)
	if err != nil {
		return nil, err
	}
	if legacySHA == sha {
		return legacyRaw, nil
	}
	return nil, fmt.Errorf(
		"git commit mapping inconsistency: %s synthesized to %s (current) or %s (legacy)",
		shortGitSHA(sha), shortGitSHA(synthSHA), shortGitSHA(legacySHA),
	)
}
