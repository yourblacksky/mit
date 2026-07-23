package repo

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"

	"github.com/zeebo/blake3"
)

// Content-addressing hash algorithms. New repositories use BLAKE3; legacy
// repositories (config without a "hash" field) keep SHA-256 so their existing
// object stores, manifests, and snapshots remain valid.
const (
	hashAlgoSHA256 = "sha256"
	hashAlgoBLAKE3 = "blake3"
)

func newHasherWithAlgo(algo string) hash.Hash {
	if algo == hashAlgoBLAKE3 {
		return blake3.New()
	}
	return sha256.New()
}

func sumWithAlgo(algo string, data []byte) string {
	h := newHasherWithAlgo(algo)
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// sum hashes data with the repository's content-addressing algorithm.
func (r *Repository) sum(data []byte) string {
	return sumWithAlgo(r.hashAlgo, data)
}

// newHasher returns an incremental hasher for the repository's algorithm.
func (r *Repository) newHasher() hash.Hash {
	return newHasherWithAlgo(r.hashAlgo)
}

// repoConfig is the persisted .mit/config.json.
type repoConfig struct {
	Version     int    `json:"version"`
	Chunker     string `json:"chunker"`
	Compression string `json:"compression"`
	Hash        string `json:"hash,omitempty"`
}
