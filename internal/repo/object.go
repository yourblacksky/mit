package repo

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"
)

var objectMagic = [4]byte{'M', 'I', 'T', 'O'}

const (
	codecRaw  byte = 0
	codecZstd byte = 1
	headerLen      = 13
)

func (r *Repository) putObject(data []byte, compress bool) (id string, created bool, stored int64, err error) {
	sum := sha256.Sum256(data)
	id = hex.EncodeToString(sum[:])
	if entry, packed := r.packIndex[id]; packed {
		return id, false, entry.Length, nil
	}
	path := r.objectPath(id)
	if info, statErr := os.Stat(path); statErr == nil {
		return id, false, info.Size(), nil
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return "", false, 0, statErr
	}

	codec := codecRaw
	payload := data
	if compress && len(data) >= 256 {
		r.codecMu.Lock()
		encoded := r.encoder.EncodeAll(data, nil)
		r.codecMu.Unlock()
		if len(encoded)+headerLen < len(data)+headerLen {
			codec = codecZstd
			payload = encoded
		}
	}

	raw := make([]byte, headerLen+len(payload))
	copy(raw[:4], objectMagic[:])
	raw[4] = codec
	binary.BigEndian.PutUint64(raw[5:13], uint64(len(data)))
	copy(raw[headerLen:], payload)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", false, 0, err
	}
	if err := atomicWrite(path, raw, 0o444); err != nil {
		if errors.Is(err, fs.ErrExist) {
			info, statErr := os.Stat(path)
			if statErr != nil {
				return "", false, 0, statErr
			}
			return id, false, info.Size(), nil
		}
		return "", false, 0, err
	}
	return id, true, int64(len(raw)), nil
}

func (r *Repository) getObject(id string) ([]byte, error) {
	if !validHash(id) {
		return nil, fmt.Errorf("invalid object id %q", id)
	}
	raw, err := r.rawObject(id)
	if err != nil {
		return nil, fmt.Errorf("read object %s: %w", id, err)
	}
	r.codecMu.Lock()
	data, err := decodeObject(id, raw, r.decoder)
	r.codecMu.Unlock()
	return data, err
}

func decodeObject(id string, raw []byte, decoder *zstd.Decoder) ([]byte, error) {
	if len(raw) < headerLen || !bytes.Equal(raw[:4], objectMagic[:]) {
		return nil, fmt.Errorf("object %s has an invalid header", id)
	}
	size := binary.BigEndian.Uint64(raw[5:13])
	var data []byte
	var err error
	switch raw[4] {
	case codecRaw:
		data = append([]byte(nil), raw[headerLen:]...)
	case codecZstd:
		data, err = decoder.DecodeAll(raw[headerLen:], nil)
		if err != nil {
			return nil, fmt.Errorf("decompress object %s: %w", id, err)
		}
	default:
		return nil, fmt.Errorf("object %s uses unknown codec %d", id, raw[4])
	}
	if uint64(len(data)) != size {
		return nil, fmt.Errorf("object %s size mismatch: want %d, got %d", id, size, len(data))
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != id {
		return nil, fmt.Errorf("object %s checksum mismatch", id)
	}
	return data, nil
}

func newCodecs() (*zstd.Encoder, *zstd.Decoder, error) {
	encoder, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderConcurrency(1),
	)
	if err != nil {
		return nil, nil, err
	}
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		encoder.Close()
		return nil, nil, err
	}
	return encoder, decoder, nil
}
