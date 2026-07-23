package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

const metaName = ".mit"

var alreadyCompressed = map[string]bool{
	".7z": true, ".avif": true, ".br": true, ".bz2": true, ".draco": true,
	".exr": true, ".flac": true, ".gif": true, ".glb": true, ".gz": true,
	".jpeg": true, ".jpg": true, ".ktx2": true, ".lz4": true, ".mp3": true,
	".mp4": true, ".ogg": true, ".opus": true, ".png": true, ".rar": true,
	".webm": true, ".webp": true, ".xz": true, ".zip": true, ".zst": true,
}

// Repository is a mit repository: a content-addressed object store under
// .mit with snapshots, refs, and an index.
type Repository struct {
	Root        string
	MetaDir     string
	hashAlgo    string
	encoder     *zstd.Encoder
	decoder     *zstd.Decoder
	codecMu     sync.Mutex
	writeMu     sync.Mutex
	metaMu      sync.Mutex
	metaWriteMu sync.Mutex
	metaLoaded  bool
	blobIDs     map[string]struct{}
	treeIDs     map[string]struct{}
	packIndex   map[string]packEntry
	packFiles   map[string]*os.File
}

// Init creates a new repository in dir and returns it open.
func Init(dir string) (*Repository, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	meta := filepath.Join(root, metaName)
	for _, p := range []string{
		filepath.Join(meta, "objects"),
		filepath.Join(meta, "snapshots"),
		filepath.Join(meta, "blobs"),
		filepath.Join(meta, "trees"),
		filepath.Join(meta, "refs"),
		filepath.Join(meta, "refs", "heads"),
		filepath.Join(meta, "refs", "tags"),
		filepath.Join(meta, "packs"),
		filepath.Join(meta, "transactions"),
	} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			return nil, err
		}
	}
	config := []byte("{\n  \"version\": 1,\n  \"chunker\": \"fastcdc-64k-256k-1m\",\n  \"compression\": \"zstd\",\n  \"hash\": \"blake3\"\n}\n")
	configPath := filepath.Join(meta, "config.json")
	if _, err := os.Stat(configPath); errors.Is(err, fs.ErrNotExist) {
		if err := atomicWrite(configPath, config, 0o644); err != nil {
			return nil, err
		}
	}
	headPath := filepath.Join(meta, "HEAD")
	if _, err := os.Stat(headPath); errors.Is(err, fs.ErrNotExist) {
		if err := atomicWrite(headPath, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			return nil, err
		}
	}
	return openAt(root)
}

// Open finds the repository containing start (walking up parent
// directories) and opens it.
func Open(start string) (*Repository, error) {
	current, err := filepath.Abs(start)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(current); err == nil && !info.IsDir() {
		current = filepath.Dir(current)
	}
	for {
		if info, err := os.Stat(filepath.Join(current, metaName)); err == nil && info.IsDir() {
			return openAt(current)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil, errors.New("not a mit repository (run 'mit init')")
		}
		current = parent
	}
}

func openAt(root string) (*Repository, error) {
	encoder, decoder, err := newCodecs()
	if err != nil {
		return nil, err
	}
	r := &Repository{
		Root: root, MetaDir: filepath.Join(root, metaName),
		encoder: encoder, decoder: decoder,
		packIndex: make(map[string]packEntry), packFiles: make(map[string]*os.File),
	}
	if err := r.loadConfig(); err != nil {
		r.Close()
		return nil, err
	}
	if err := r.loadPackIndexes(); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// loadConfig reads .mit/config.json. Repositories created before the hash
// field existed keep SHA-256 addressing so their object stores stay valid.
func (r *Repository) loadConfig() error {
	r.hashAlgo = hashAlgoSHA256
	raw, err := os.ReadFile(filepath.Join(r.MetaDir, "config.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var config repoConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		return fmt.Errorf("decode config.json: %w", err)
	}
	switch config.Hash {
	case "", hashAlgoSHA256:
		r.hashAlgo = hashAlgoSHA256
	case hashAlgoBLAKE3:
		r.hashAlgo = hashAlgoBLAKE3
	default:
		return fmt.Errorf("unsupported hash algorithm %q in config.json", config.Hash)
	}
	return nil
}

// Close releases resources held by the repository.
func (r *Repository) Close() {
	if r.encoder != nil {
		r.encoder.Close()
	}
	if r.decoder != nil {
		r.decoder.Close()
	}
	for _, file := range r.packFiles {
		_ = file.Close()
	}
}

// Commit stages the working tree and creates a snapshot.
func (r *Repository) Commit(ctx context.Context, message string) (CommitResult, error) {
	var result CommitResult
	lock, err := r.lock("commit")
	if err != nil {
		return result, err
	}
	defer lock.Release()

	parent, _ := r.latestID()
	manifest := Manifest{
		Version: manifestVersionTree, Parent: parent, CreatedAt: time.Now().UTC(), Message: message,
	}

	err = filepath.WalkDir(r.Root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == r.MetaDir {
			return filepath.SkipDir
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symbolic links are not supported yet: %s", path)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("special files are not supported: %s", path)
		}
		rel, err := filepath.Rel(r.Root, path)
		if err != nil {
			return err
		}
		file, newChunks, stored, err := r.ingestFile(path, filepath.ToSlash(rel), info)
		if err != nil {
			return err
		}
		manifest.Files = append(manifest.Files, file)
		manifest.LogicalSize += file.Size
		result.NewChunks += newChunks
		result.NewStoredBytes += stored
		return nil
	})
	if err != nil {
		return result, err
	}
	sort.Slice(manifest.Files, func(i, j int) bool { return manifest.Files[i].Path < manifest.Files[j].Path })
	rootTree, err := r.buildTree(manifest.Files, true)
	if err != nil {
		return result, err
	}
	manifest.Tree = rootTree
	manifest.ID = r.manifestID(manifest)
	if err := r.writeManifest(manifest); err != nil {
		return result, err
	}
	if err := r.setHead(manifest.ID); err != nil {
		return result, err
	}
	result.Manifest = manifest
	return result, nil
}

// Stats returns object-store statistics.
func (r *Repository) Stats() (Statistics, error) {
	var stats Statistics
	manifests, err := r.List()
	if err != nil {
		return stats, err
	}
	stats.Snapshots = len(manifests)
	for _, m := range manifests {
		stats.LogicalBytes += m.LogicalSize
	}
	inventory, err := r.objectInventory()
	if err != nil {
		return stats, err
	}
	stats.Objects = len(inventory)
	looseBytes, err := directorySize(filepath.Join(r.MetaDir, "objects"))
	if err != nil {
		return stats, err
	}
	packBytes, err := directorySize(filepath.Join(r.MetaDir, "packs"))
	if err != nil {
		return stats, err
	}
	stats.StoredBytes = looseBytes + packBytes
	return stats, nil
}

func (r *Repository) objectPath(id string) string {
	return filepath.Join(r.MetaDir, "objects", id[:2], id[2:])
}

func (r *Repository) snapshotPath(id string) string {
	return filepath.Join(r.MetaDir, "snapshots", id+".json")
}
