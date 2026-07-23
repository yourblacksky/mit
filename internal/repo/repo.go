package repo

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hj/mit/internal/chunker"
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

func (r *Repository) ingestFile(path, rel string, info fs.FileInfo) (File, int, int64, error) {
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
		id, created, objectBytes, err := r.putObject(chunk, compress)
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

func (r *Repository) List() ([]Manifest, error) {
	entries, err := os.ReadDir(filepath.Join(r.MetaDir, "snapshots"))
	if err != nil {
		return nil, err
	}
	manifests := make([]Manifest, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		m, err := r.loadManifest(strings.TrimSuffix(entry.Name(), ".json"))
		if err != nil {
			return nil, err
		}
		manifests = append(manifests, m)
	}
	sort.Slice(manifests, func(i, j int) bool {
		return manifests[i].CreatedAt.After(manifests[j].CreatedAt)
	})
	return manifests, nil
}

// History returns the first-parent history reachable from revision.
func (r *Repository) History(revision string) ([]Manifest, error) {
	current, err := r.resolveManifest(revision)
	if err != nil {
		return nil, err
	}
	var history []Manifest
	seen := make(map[string]bool)
	for {
		if seen[current.ID] {
			return nil, fmt.Errorf("commit parent cycle detected at %s", current.ID)
		}
		seen[current.ID] = true
		history = append(history, current)
		if current.Parent == "" {
			return history, nil
		}
		current, err = r.loadManifest(current.Parent)
		if err != nil {
			return nil, err
		}
	}
}

func (r *Repository) Restore(ctx context.Context, revision, dest string, force bool) (Manifest, error) {
	m, err := r.resolveManifest(revision)
	if err != nil {
		return Manifest{}, err
	}
	dest, err = filepath.Abs(dest)
	if err != nil {
		return Manifest{}, err
	}
	if samePath(dest, r.Root) || strings.HasPrefix(r.MetaDir, dest+string(os.PathSeparator)) {
		return Manifest{}, errors.New("refusing to restore over the repository or its parent")
	}
	if entries, readErr := os.ReadDir(dest); readErr == nil && len(entries) > 0 && !force {
		return Manifest{}, fmt.Errorf("destination %s is not empty (use --force)", dest)
	} else if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		return Manifest{}, readErr
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return Manifest{}, err
	}
	files, err := r.manifestFiles(m)
	if err != nil {
		return Manifest{}, err
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return Manifest{}, err
		}
		target, err := safeJoin(dest, file.Path)
		if err != nil {
			return Manifest{}, err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return Manifest{}, err
		}
		tmp, err := os.CreateTemp(filepath.Dir(target), ".mit-restore-*")
		if err != nil {
			return Manifest{}, err
		}
		tmpName := tmp.Name()
		ok := false
		func() {
			defer func() {
				tmp.Close()
				if !ok {
					os.Remove(tmpName)
				}
			}()
			hash := r.newHasher()
			writer := io.MultiWriter(tmp, hash)
			var written int64
			for _, ref := range file.Chunks {
				data, getErr := r.getObject(ref.ID)
				if getErr != nil {
					err = getErr
					return
				}
				if len(data) != ref.Size {
					err = fmt.Errorf("chunk %s size mismatch in %s", ref.ID, file.Path)
					return
				}
				n, writeErr := writer.Write(data)
				written += int64(n)
				if writeErr != nil {
					err = writeErr
					return
				}
			}
			if written != file.Size || hex.EncodeToString(hash.Sum(nil)) != file.SHA256 {
				err = fmt.Errorf("restored file checksum mismatch: %s", file.Path)
				return
			}
			if closeErr := tmp.Close(); closeErr != nil {
				err = closeErr
				return
			}
			if chmodErr := os.Chmod(tmpName, fs.FileMode(file.Mode)); chmodErr != nil {
				err = chmodErr
				return
			}
			if renameErr := os.Rename(tmpName, target); renameErr != nil {
				err = renameErr
				return
			}
			ok = true
		}()
		if err != nil {
			return Manifest{}, err
		}
	}
	return m, nil
}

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

func (r *Repository) Verify(ctx context.Context) (VerifyResult, error) {
	var result VerifyResult
	manifests, err := r.List()
	if err != nil {
		return result, err
	}
	referenced := make(map[string]struct{})
	manifestByID := make(map[string]Manifest, len(manifests))
	for _, m := range manifests {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if r.manifestID(m) != m.ID {
			return result, fmt.Errorf("snapshot %s checksum mismatch", m.ID)
		}
		manifestByID[m.ID] = m
		result.Snapshots++
		if m.Version >= manifestVersionTree {
			if err := r.verifyTree(m.Tree, m.ID, referenced); err != nil {
				return result, err
			}
			continue
		}
		for _, file := range m.Files {
			var total int64
			for _, ref := range file.Chunks {
				total += int64(ref.Size)
				referenced[ref.ID] = struct{}{}
			}
			if total != file.Size {
				return result, fmt.Errorf("file size mismatch in snapshot %s: %s", m.ID, file.Path)
			}
		}
	}
	state := make(map[string]uint8, len(manifestByID))
	var visitManifest func(string) error
	visitManifest = func(id string) error {
		if id == "" {
			return nil
		}
		if state[id] == 1 {
			return fmt.Errorf("snapshot parent cycle at %s", id)
		}
		if state[id] == 2 {
			return nil
		}
		manifest, ok := manifestByID[id]
		if !ok {
			return fmt.Errorf("snapshot parent %s is missing", id)
		}
		state[id] = 1
		for _, parent := range manifestParents(manifest) {
			if err := visitManifest(parent); err != nil {
				return err
			}
		}
		state[id] = 2
		return nil
	}
	for id := range manifestByID {
		if err := visitManifest(id); err != nil {
			return result, err
		}
	}
	index, err := r.loadIndex()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return result, err
	}
	for _, file := range index.Files {
		var total int64
		for _, ref := range file.Chunks {
			total += int64(ref.Size)
			referenced[ref.ID] = struct{}{}
		}
		if total != file.Size {
			return result, fmt.Errorf("file size mismatch in index: %s", file.Path)
		}
	}
	records, err := r.lfsRecords()
	if err != nil {
		return result, err
	}
	for _, record := range records {
		for _, chunk := range record.Chunks {
			referenced[chunk.ID] = struct{}{}
		}
	}
	inventory, err := r.objectInventory()
	if err != nil {
		return result, err
	}
	for id := range referenced {
		if _, ok := inventory[id]; !ok {
			return result, fmt.Errorf("referenced object %s is missing", id)
		}
	}
	ids := make([]string, 0, len(inventory))
	for id := range inventory {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if _, err := r.getObject(id); err != nil {
			return result, err
		}
		result.Objects++
	}
	return result, nil
}

func (r *Repository) resolveManifest(prefix string) (Manifest, error) {
	if pos := strings.LastIndexAny(prefix, "~^"); pos > 0 {
		base := prefix[:pos]
		operator := prefix[pos]
		countText := prefix[pos+1:]
		count := 1
		if countText != "" {
			parsed, err := strconv.Atoi(countText)
			if err != nil || parsed < 0 {
				return Manifest{}, fmt.Errorf("invalid ancestor expression %q", prefix)
			}
			count = parsed
		}
		current, err := r.resolveManifest(base)
		if err != nil {
			return Manifest{}, err
		}
		if operator == '^' {
			if count == 0 {
				return current, nil
			}
			parents := manifestParents(current)
			if count > len(parents) {
				return Manifest{}, fmt.Errorf("revision %q has no parent %d", base, count)
			}
			return r.loadManifest(parents[count-1])
		}
		for i := 0; i < count; i++ {
			if current.Parent == "" {
				return Manifest{}, fmt.Errorf("revision %q has no first parent at depth %d", base, i+1)
			}
			current, err = r.loadManifest(current.Parent)
			if err != nil {
				return Manifest{}, err
			}
		}
		return current, nil
	}
	if id, _, found, err := r.resolveNamedRef(prefix); err != nil {
		return Manifest{}, err
	} else if found {
		return r.loadManifest(id)
	}
	if len(prefix) == 64 && validHash(prefix) {
		return r.loadManifest(prefix)
	}
	entries, err := os.ReadDir(filepath.Join(r.MetaDir, "snapshots"))
	if err != nil {
		return Manifest{}, err
	}
	var match string
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".json")
		if strings.HasPrefix(id, prefix) {
			if match != "" {
				return Manifest{}, fmt.Errorf("ambiguous snapshot prefix %q", prefix)
			}
			match = id
		}
	}
	if match == "" {
		return Manifest{}, fmt.Errorf("snapshot %q not found", prefix)
	}
	return r.loadManifest(match)
}

func (r *Repository) loadManifest(id string) (Manifest, error) {
	var m Manifest
	raw, err := os.ReadFile(r.snapshotPath(id))
	if err != nil {
		return m, fmt.Errorf("read snapshot %s: %w", id, err)
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, fmt.Errorf("decode snapshot %s: %w", id, err)
	}
	if (m.Version != manifestVersionFlat && m.Version != manifestVersionTree) || m.ID != id {
		return m, fmt.Errorf("invalid snapshot %s", id)
	}
	if m.Version >= manifestVersionTree && !validHash(m.Tree) {
		return m, fmt.Errorf("snapshot %s has an invalid root tree", id)
	}
	return m, nil
}

// writeManifest stores a snapshot. Version 2 snapshots omit the inline file
// list; the file data lives in content-addressed tree/blob objects.
func (r *Repository) writeManifest(manifest Manifest) error {
	stored := manifest
	if stored.Version >= manifestVersionTree {
		stored.Files = nil
	}
	raw, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWrite(r.snapshotPath(manifest.ID), append(raw, '\n'), 0o444); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

func (r *Repository) latestID() (string, error) {
	head, err := r.Head()
	if err != nil {
		return "", err
	}
	if head.ID == "" {
		return "", errors.New("repository has no snapshots")
	}
	return head.ID, nil
}

func (r *Repository) objectPath(id string) string {
	return filepath.Join(r.MetaDir, "objects", id[:2], id[2:])
}

func (r *Repository) snapshotPath(id string) string {
	return filepath.Join(r.MetaDir, "snapshots", id+".json")
}

func (r *Repository) manifestID(m Manifest) string {
	copy := m
	copy.ID = ""
	if copy.Version >= manifestVersionTree {
		// Version 2 snapshots are content-addressed without the inline file
		// list; files are implied by the root tree hash.
		copy.Files = nil
	}
	raw, _ := json.Marshal(copy)
	return r.sum(raw)
}

func validHash(id string) bool {
	if len(id) != 64 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func safeJoin(root, slashPath string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(slashPath))
	if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("unsafe path in snapshot: %q", slashPath)
	}
	return filepath.Join(root, clean), nil
}

func samePath(a, b string) bool {
	aa, _ := filepath.Abs(a)
	bb, _ := filepath.Abs(b)
	return aa == bb
}

func atomicWrite(path string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	name := f.Name()
	ok := false
	defer func() {
		f.Close()
		if !ok {
			os.Remove(name)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func atomicReplace(path string, data []byte, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".mit-ref-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func FormatBytes(n int64) string {
	if n < 1024 {
		return strconv.FormatInt(n, 10) + " B"
	}
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	value := float64(n)
	for _, unit := range units {
		value /= 1024
		if value < 1024 || unit == units[len(units)-1] {
			return fmt.Sprintf("%.2f %s", value, unit)
		}
	}
	return strconv.FormatInt(n, 10) + " B"
}
