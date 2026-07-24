package repo

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/klauspost/compress/zstd"
)

type batchObject struct {
	id     string
	offset int64
	length int64
}

// objectBatch writes all objects produced by one add operation into one pack.
// Workers hash and compress concurrently; appending to the temporary pack is
// serialized. Finalization performs two fsyncs regardless of object count:
// one for the pack and one for its compact index.
type objectBatch struct {
	repo *Repository

	mu      sync.Mutex
	pending map[string]struct{}
	objects []batchObject
	offset  int64
	err     error

	pack     *os.File
	packPath string
	writer   io.Writer
	digest   hash.Hash

	encoderPool sync.Pool
	encodersMu  sync.Mutex
	encoders    []*zstd.Encoder
	closeOnce   sync.Once
}

func newObjectBatch(r *Repository) (*objectBatch, error) {
	packsDir := filepath.Join(r.MetaDir, "packs")
	if err := os.MkdirAll(packsDir, 0o755); err != nil {
		return nil, err
	}
	pack, err := os.CreateTemp(packsDir, ".mit-add-*.pack")
	if err != nil {
		return nil, err
	}
	digest := sha256.New()
	batch := &objectBatch{
		repo: r, pending: make(map[string]struct{}),
		offset: packHeader, pack: pack, packPath: pack.Name(), digest: digest,
	}
	batch.writer = io.MultiWriter(pack, digest)
	header := make([]byte, packHeader)
	copy(header[:4], packMagic[:])
	binary.BigEndian.PutUint32(header[4:8], packVersion)
	if _, err := batch.writer.Write(header); err != nil {
		batch.abort()
		return nil, err
	}
	return batch, nil
}

func (b *objectBatch) putObject(data []byte, compress bool) (string, bool, int64, error) {
	id := b.repo.sum(data)
	if entry, packed := b.repo.packIndex[id]; packed {
		return id, false, entry.Length, nil
	}
	path := b.repo.objectPath(id)
	if info, err := os.Stat(path); err == nil {
		return id, false, info.Size(), nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false, 0, err
	}

	b.mu.Lock()
	if b.err != nil {
		err := b.err
		b.mu.Unlock()
		return "", false, 0, err
	}
	if _, exists := b.pending[id]; exists {
		b.mu.Unlock()
		return id, false, 0, nil
	}
	b.pending[id] = struct{}{}
	b.mu.Unlock()

	raw, err := b.encodeObject(data, compress)
	if err != nil {
		b.fail(err)
		return "", false, 0, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return "", false, 0, b.err
	}
	offset := b.offset
	if _, err := b.writer.Write(raw); err != nil {
		b.err = err
		return "", false, 0, err
	}
	b.objects = append(b.objects, batchObject{id: id, offset: offset, length: int64(len(raw))})
	b.offset += int64(len(raw))
	return id, true, int64(len(raw)), nil
}

func (b *objectBatch) encodeObject(data []byte, compress bool) ([]byte, error) {
	codec := codecRaw
	payload := data
	if compress && len(data) >= 256 {
		encoder, err := b.getEncoder()
		if err != nil {
			return nil, err
		}
		encoded := encoder.EncodeAll(data, nil)
		b.encoderPool.Put(encoder)
		if len(encoded) < len(data) {
			codec = codecZstd
			payload = encoded
		}
	}
	raw := make([]byte, headerLen+len(payload))
	copy(raw[:4], objectMagic[:])
	raw[4] = codec
	binary.BigEndian.PutUint64(raw[5:13], uint64(len(data)))
	copy(raw[headerLen:], payload)
	return raw, nil
}

func (b *objectBatch) getEncoder() (*zstd.Encoder, error) {
	if cached := b.encoderPool.Get(); cached != nil {
		return cached.(*zstd.Encoder), nil
	}
	encoder, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderConcurrency(1),
	)
	if err != nil {
		return nil, err
	}
	b.encodersMu.Lock()
	b.encoders = append(b.encoders, encoder)
	b.encodersMu.Unlock()
	return encoder, nil
}

func (b *objectBatch) fail(err error) {
	b.mu.Lock()
	if b.err == nil {
		b.err = err
	}
	b.mu.Unlock()
}

func (b *objectBatch) finalize() error {
	b.closeEncoders()
	b.mu.Lock()
	batchErr := b.err
	count := len(b.objects)
	b.mu.Unlock()
	if batchErr != nil {
		b.abort()
		return batchErr
	}
	if count == 0 {
		b.abort()
		return nil
	}
	if err := b.pack.Sync(); err != nil {
		b.abort()
		return err
	}
	if err := b.pack.Close(); err != nil {
		b.pack = nil
		_ = os.Remove(b.packPath)
		return err
	}
	b.pack = nil

	packID := hex.EncodeToString(b.digest.Sum(nil))
	packsDir := filepath.Join(b.repo.MetaDir, "packs")
	packFinal := filepath.Join(packsDir, "pack-"+packID+".pack")
	idxFinal := filepath.Join(packsDir, "pack-"+packID+".idx")
	if err := renameUnlessExists(b.packPath, packFinal); err != nil {
		_ = os.Remove(b.packPath)
		return err
	}
	b.packPath = ""

	idxTemp, err := os.CreateTemp(packsDir, ".mit-add-*.idx")
	if err != nil {
		return err
	}
	idxTempPath := idxTemp.Name()
	ok := false
	defer func() {
		_ = idxTemp.Close()
		if !ok {
			_ = os.Remove(idxTempPath)
		}
	}()
	buffer := bufio.NewWriterSize(idxTemp, 1<<20)
	header := make([]byte, indexHeader)
	copy(header[:4], indexMagic[:])
	binary.BigEndian.PutUint32(header[4:8], packVersion)
	binary.BigEndian.PutUint64(header[8:16], uint64(count))
	if _, err := buffer.Write(header); err != nil {
		return err
	}
	record := make([]byte, indexEntry)
	for _, object := range b.objects {
		hashBytes, _ := hex.DecodeString(object.id)
		copy(record[:32], hashBytes)
		binary.BigEndian.PutUint64(record[32:40], uint64(object.offset))
		binary.BigEndian.PutUint64(record[40:48], uint64(object.length))
		if _, err := buffer.Write(record); err != nil {
			return err
		}
	}
	if err := buffer.Flush(); err != nil {
		return err
	}
	if err := idxTemp.Sync(); err != nil {
		return err
	}
	if err := idxTemp.Close(); err != nil {
		return err
	}
	if err := renameUnlessExists(idxTempPath, idxFinal); err != nil {
		return err
	}
	ok = true
	if err := syncDirectory(packsDir); err != nil {
		return err
	}
	return b.repo.loadPackIndex(idxFinal, packFinal)
}

func (b *objectBatch) closeEncoders() {
	b.closeOnce.Do(func() {
		b.encodersMu.Lock()
		defer b.encodersMu.Unlock()
		for _, encoder := range b.encoders {
			encoder.Close()
		}
	})
}

func (b *objectBatch) abort() {
	b.closeEncoders()
	if b.pack != nil {
		_ = b.pack.Close()
		b.pack = nil
	}
	if b.packPath != "" {
		_ = os.Remove(b.packPath)
		b.packPath = ""
	}
}

func syncDirectory(path string) error {
	handle, err := os.Open(path)
	if err != nil {
		return err
	}
	err = handle.Sync()
	closeErr := handle.Close()
	if err != nil {
		return err
	}
	return closeErr
}
