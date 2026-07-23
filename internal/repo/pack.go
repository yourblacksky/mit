package repo

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var (
	packMagic  = [4]byte{'M', 'I', 'T', 'P'}
	indexMagic = [4]byte{'M', 'I', 'T', 'I'}
)

const (
	packVersion  = uint32(1)
	packHeader   = 8
	indexHeader  = 16
	indexEntry   = 48
	maxPackEntry = 1 << 31
)

type packEntry struct {
	Pack   string
	Offset int64
	Length int64
}

// RepackResult summarizes a repack run.
type RepackResult struct {
	Objects       int
	LooseRemoved  int
	OldPacks      int
	PackBytes     int64
	IndexBytes    int64
	ReclaimedDisk int64
}

func (r *Repository) loadPackIndexes() error {
	for _, file := range r.packFiles {
		_ = file.Close()
	}
	r.packIndex = make(map[string]packEntry)
	r.packFiles = make(map[string]*os.File)
	root := filepath.Join(r.MetaDir, "packs")
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".idx" {
			continue
		}
		idxPath := filepath.Join(root, entry.Name())
		packPath := strings.TrimSuffix(idxPath, ".idx") + ".pack"
		if err := r.loadPackIndex(idxPath, packPath); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repository) loadPackIndex(idxPath, packPath string) error {
	idx, err := os.Open(idxPath)
	if err != nil {
		return err
	}
	defer idx.Close()
	header := make([]byte, indexHeader)
	if _, err := io.ReadFull(idx, header); err != nil {
		return fmt.Errorf("read pack index %s: %w", idxPath, err)
	}
	if string(header[:4]) != string(indexMagic[:]) || binary.BigEndian.Uint32(header[4:8]) != packVersion {
		return fmt.Errorf("unsupported pack index %s", idxPath)
	}
	count := binary.BigEndian.Uint64(header[8:16])
	if count > uint64(maxPackEntry) {
		return fmt.Errorf("pack index %s contains too many entries", idxPath)
	}
	pack, err := os.Open(packPath)
	if err != nil {
		return fmt.Errorf("open pack for %s: %w", idxPath, err)
	}
	packHeaderBytes := make([]byte, packHeader)
	if _, err := io.ReadFull(pack, packHeaderBytes); err != nil ||
		string(packHeaderBytes[:4]) != string(packMagic[:]) ||
		binary.BigEndian.Uint32(packHeaderBytes[4:8]) != packVersion {
		pack.Close()
		return fmt.Errorf("invalid pack %s", packPath)
	}
	info, err := pack.Stat()
	if err != nil {
		pack.Close()
		return err
	}
	record := make([]byte, indexEntry)
	for i := uint64(0); i < count; i++ {
		if _, err := io.ReadFull(idx, record); err != nil {
			pack.Close()
			return fmt.Errorf("read pack index entry %d: %w", i, err)
		}
		id := hex.EncodeToString(record[:32])
		offset := int64(binary.BigEndian.Uint64(record[32:40]))
		length := int64(binary.BigEndian.Uint64(record[40:48]))
		if offset < packHeader || length < headerLen || offset > info.Size()-length {
			pack.Close()
			return fmt.Errorf("invalid bounds for object %s in %s", id, idxPath)
		}
		r.packIndex[id] = packEntry{Pack: packPath, Offset: offset, Length: length}
	}
	if extra := make([]byte, 1); true {
		if n, _ := idx.Read(extra); n != 0 {
			pack.Close()
			return fmt.Errorf("trailing data in pack index %s", idxPath)
		}
	}
	r.packFiles[packPath] = pack
	return nil
}

func (r *Repository) readPackedObject(id string) ([]byte, error) {
	entry, ok := r.packIndex[id]
	if !ok {
		return nil, fs.ErrNotExist
	}
	file := r.packFiles[entry.Pack]
	if file == nil {
		return nil, fmt.Errorf("pack file is not open for object %s", id)
	}
	raw := make([]byte, entry.Length)
	if _, err := file.ReadAt(raw, entry.Offset); err != nil {
		return nil, fmt.Errorf("read packed object %s: %w", id, err)
	}
	return raw, nil
}

func (r *Repository) rawObject(id string) ([]byte, error) {
	raw, err := os.ReadFile(r.objectPath(id))
	if err == nil {
		return raw, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return r.readPackedObject(id)
}

// Repack packs all loose objects into a single pack file with an index and
// removes the loose copies.
func (r *Repository) Repack(ctx context.Context) (RepackResult, error) {
	lock, err := r.lock("repack")
	if err != nil {
		return RepackResult{}, err
	}
	defer lock.Release()
	reachable, err := r.reachableObjects()
	if err != nil {
		return RepackResult{}, err
	}
	return r.repackLocked(ctx, reachable)
}

func (r *Repository) repackLocked(ctx context.Context, reachable map[string]struct{}) (RepackResult, error) {
	var result RepackResult
	ids := make([]string, 0, len(reachable))
	for id := range reachable {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	result.Objects = len(ids)
	before, _ := directorySize(filepath.Join(r.MetaDir, "objects"))
	packsBefore, _ := directorySize(filepath.Join(r.MetaDir, "packs"))
	result.LooseRemoved = countLooseObjects(filepath.Join(r.MetaDir, "objects"))
	result.OldPacks = len(r.packFiles)

	packsDir := filepath.Join(r.MetaDir, "packs")
	if err := os.MkdirAll(packsDir, 0o755); err != nil {
		return result, err
	}
	if len(ids) == 0 {
		if err := r.closeAndClearObjectStorage("", ""); err != nil {
			return result, err
		}
		result.ReclaimedDisk = before + packsBefore
		return result, nil
	}

	packTemp, err := os.CreateTemp(packsDir, ".mit-pack-*.pack")
	if err != nil {
		return result, err
	}
	packTempName := packTemp.Name()
	defer os.Remove(packTempName)
	hash := sha256.New()
	writer := io.MultiWriter(packTemp, hash)
	header := make([]byte, packHeader)
	copy(header[:4], packMagic[:])
	binary.BigEndian.PutUint32(header[4:8], packVersion)
	if _, err := writer.Write(header); err != nil {
		packTemp.Close()
		return result, err
	}
	type indexedObject struct {
		id     string
		offset int64
		length int64
	}
	indexed := make([]indexedObject, 0, len(ids))
	offset := int64(packHeader)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			packTemp.Close()
			return result, err
		}
		raw, err := r.rawObject(id)
		if err != nil {
			packTemp.Close()
			return result, fmt.Errorf("read reachable object %s: %w", id, err)
		}
		r.codecMu.Lock()
		_, decodeErr := decodeObject(id, raw, r.decoder, r.hashAlgo)
		r.codecMu.Unlock()
		if decodeErr != nil {
			packTemp.Close()
			return result, decodeErr
		}
		if _, err := writer.Write(raw); err != nil {
			packTemp.Close()
			return result, err
		}
		indexed = append(indexed, indexedObject{id: id, offset: offset, length: int64(len(raw))})
		offset += int64(len(raw))
	}
	if err := packTemp.Sync(); err != nil {
		packTemp.Close()
		return result, err
	}
	if err := packTemp.Close(); err != nil {
		return result, err
	}
	packID := hex.EncodeToString(hash.Sum(nil))
	packFinal := filepath.Join(packsDir, "pack-"+packID+".pack")
	idxFinal := filepath.Join(packsDir, "pack-"+packID+".idx")
	if err := renameUnlessExists(packTempName, packFinal); err != nil {
		return result, err
	}
	info, err := os.Stat(packFinal)
	if err != nil {
		return result, err
	}
	result.PackBytes = info.Size()

	idxTemp, err := os.CreateTemp(packsDir, ".mit-pack-*.idx")
	if err != nil {
		return result, err
	}
	idxTempName := idxTemp.Name()
	defer os.Remove(idxTempName)
	buffer := bufio.NewWriterSize(idxTemp, 1<<20)
	idxHeader := make([]byte, indexHeader)
	copy(idxHeader[:4], indexMagic[:])
	binary.BigEndian.PutUint32(idxHeader[4:8], packVersion)
	binary.BigEndian.PutUint64(idxHeader[8:16], uint64(len(indexed)))
	if _, err := buffer.Write(idxHeader); err != nil {
		idxTemp.Close()
		return result, err
	}
	record := make([]byte, indexEntry)
	for _, object := range indexed {
		hashBytes, _ := hex.DecodeString(object.id)
		copy(record[:32], hashBytes)
		binary.BigEndian.PutUint64(record[32:40], uint64(object.offset))
		binary.BigEndian.PutUint64(record[40:48], uint64(object.length))
		if _, err := buffer.Write(record); err != nil {
			idxTemp.Close()
			return result, err
		}
	}
	if err := buffer.Flush(); err != nil {
		idxTemp.Close()
		return result, err
	}
	if err := idxTemp.Sync(); err != nil {
		idxTemp.Close()
		return result, err
	}
	if err := idxTemp.Close(); err != nil {
		return result, err
	}
	if err := renameUnlessExists(idxTempName, idxFinal); err != nil {
		return result, err
	}
	idxInfo, err := os.Stat(idxFinal)
	if err != nil {
		return result, err
	}
	result.IndexBytes = idxInfo.Size()

	if err := r.closeAndClearObjectStorage(packFinal, idxFinal); err != nil {
		return result, err
	}
	if err := r.loadPackIndexes(); err != nil {
		return result, err
	}
	after := result.PackBytes + result.IndexBytes
	if before+packsBefore > after {
		result.ReclaimedDisk = before + packsBefore - after
	}
	return result, nil
}

func (r *Repository) closeAndClearObjectStorage(keepPack, keepIndex string) error {
	for path, file := range r.packFiles {
		_ = file.Close()
		delete(r.packFiles, path)
	}
	objectsRoot := filepath.Join(r.MetaDir, "objects")
	if err := os.RemoveAll(objectsRoot); err != nil {
		return err
	}
	if err := os.MkdirAll(objectsRoot, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Join(r.MetaDir, "packs"))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(r.MetaDir, "packs", entry.Name())
		if samePath(path, keepPack) || samePath(path, keepIndex) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	r.packIndex = make(map[string]packEntry)
	return nil
}

func renameUnlessExists(source, target string) error {
	if _, err := os.Stat(target); err == nil {
		return os.Remove(source)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(source, target)
}

func directorySize(root string) (int64, error) {
	var size int64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		size += info.Size()
		return nil
	})
	return size, err
}

func countLooseObjects(root string) int {
	count := 0
	_ = filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			count++
		}
		return nil
	})
	return count
}
