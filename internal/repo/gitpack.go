package repo

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
)

// Git packfile v2 generation and parsing (Documentation/technical/pack-format.txt).
// Upload-pack writes packs; receive-pack reads them. Written packs never use
// deltas; read packs resolve OBJ_OFS_DELTA and OBJ_REF_DELTA (the server
// advertises no-thin, so every base object is inside the same pack).

// gitPackObject describes one object streamed into a generated pack.
type gitPackObject struct {
	SHA  string
	Type int
	Size int64
	Open func() (io.ReadCloser, error)
}

// writeGitPack streams a self-contained (non-thin, delta-free) pack.
func writeGitPack(w io.Writer, objects []gitPackObject) error {
	h := sha1.New()
	ww := io.MultiWriter(w, h)
	var header [12]byte
	copy(header[:4], "PACK")
	binary.BigEndian.PutUint32(header[4:8], 2)
	binary.BigEndian.PutUint32(header[8:12], uint32(len(objects)))
	if _, err := ww.Write(header[:]); err != nil {
		return err
	}
	for i, object := range objects {
		if object.Size < 0 {
			return fmt.Errorf("pack object %d has negative size", i)
		}
		if err := writePackEntryHeader(ww, object.Type, object.Size); err != nil {
			return err
		}
		content, err := object.Open()
		if err != nil {
			return fmt.Errorf("pack object %s: %w", shortGitSHA(object.SHA), err)
		}
		zw := zlib.NewWriter(ww)
		written, copyErr := io.Copy(zw, content)
		closeErr := content.Close()
		if copyErr != nil {
			return fmt.Errorf("pack object %s: %w", shortGitSHA(object.SHA), copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("pack object %s: %w", shortGitSHA(object.SHA), closeErr)
		}
		if err := zw.Close(); err != nil {
			return err
		}
		if written != object.Size {
			return fmt.Errorf("pack object %s: size mismatch: header %d, content %d",
				shortGitSHA(object.SHA), object.Size, written)
		}
	}
	_, err := w.Write(h.Sum(nil))
	return err
}

func writePackEntryHeader(w io.Writer, typ int, size int64) error {
	var buf [16]byte
	buf[0] = byte(typ<<4) | byte(size&0x0f)
	size >>= 4
	n := 1
	for size > 0 {
		buf[n-1] |= 0x80
		buf[n] = byte(size & 0x7f)
		size >>= 7
		n++
	}
	_, err := w.Write(buf[:n])
	return err
}

func shortGitSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

// --- pack reading ---

// gitPackEntry is one resolved object from a received pack.
type gitPackEntry struct {
	SHA   string
	Type  int
	Size  int64
	spool *gitSpool
}

// Open streams the entry content.
func (e *gitPackEntry) Open() (io.ReadCloser, error) { return e.spool.open() }

// gitSpool keeps object content in memory up to a limit, then on disk.
type gitSpool struct {
	mem  []byte
	path string
	size int64
}

const (
	gitSpoolMemLimit = 8 << 20
	gitMaxDeltaBytes = 256 << 20
)

func (s *gitSpool) open() (io.ReadCloser, error) {
	if s.mem != nil {
		return io.NopCloser(bytes.NewReader(s.mem)), nil
	}
	return os.Open(s.path)
}

// readerAt returns random access to the spooled content.
func (s *gitSpool) readerAt() (io.ReaderAt, error) {
	if s.mem != nil {
		return bytes.NewReader(s.mem), nil
	}
	return os.Open(s.path)
}

func (s *gitSpool) readAll() ([]byte, error) {
	if s.mem != nil {
		return s.mem, nil
	}
	return os.ReadFile(s.path)
}

// gitSpoolWriter writes inflated content, spilling to disk past the limit.
type gitSpoolWriter struct {
	spool *gitSpool
	file  *os.File
	tmp   string
}

func (s *gitSpool) writer(tmpDir string) *gitSpoolWriter {
	return &gitSpoolWriter{spool: s, tmp: tmpDir}
}

func (w *gitSpoolWriter) Write(p []byte) (int, error) {
	if w.file == nil && w.spool.size+int64(len(p)) > gitSpoolMemLimit {
		file, err := os.CreateTemp(w.tmp, "pack-obj-*")
		if err != nil {
			return 0, err
		}
		if _, err := file.Write(w.spool.mem); err != nil {
			file.Close()
			os.Remove(file.Name())
			return 0, err
		}
		w.spool.mem = nil
		w.spool.path = file.Name()
		w.file = file
	}
	if w.file != nil {
		n, err := w.file.Write(p)
		w.spool.size += int64(n)
		return n, err
	}
	w.spool.mem = append(w.spool.mem, p...)
	w.spool.size = int64(len(w.spool.mem))
	return len(p), nil
}

func (w *gitSpoolWriter) close() error {
	if w.file != nil {
		return w.file.Close()
	}
	return nil
}

// trackedReader counts bytes consumed; it implements io.ByteReader so zlib
// never over-reads and the count stays exact.
type trackedReader struct {
	r *bufio.Reader
	n int64
}

func (t *trackedReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	t.n += int64(n)
	return n, err
}

func (t *trackedReader) ReadByte() (byte, error) {
	b, err := t.r.ReadByte()
	if err == nil {
		t.n++
	}
	return b, err
}

type rawPackEntry struct {
	typ       int
	size      int64
	offset    int64 // byte offset of the entry header inside the pack
	ofsBase   int64 // for ofs_delta: absolute offset of the base entry
	refBase   string
	spool     *gitSpool
	resolved  bool
	sha       string
	finalType int
	finalSize int64
}

// gitReadPack spools a pack from r to tmpDir, verifies the trailer checksum,
// inflates every entry, and resolves deltas. Entries come back in pack order.
func gitReadPack(r io.Reader, tmpDir string) ([]*gitPackEntry, error) {
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, err
	}
	packFile, err := os.CreateTemp(tmpDir, "pack-*.pack")
	if err != nil {
		return nil, err
	}
	packPath := packFile.Name()
	defer os.Remove(packPath)
	size, err := io.Copy(packFile, r)
	if err != nil {
		packFile.Close()
		return nil, fmt.Errorf("receive pack: %w", err)
	}
	if err := packFile.Close(); err != nil {
		return nil, err
	}
	if size < 12+20 {
		return nil, errors.New("pack is too short")
	}
	if err := verifyPackTrailer(packPath, size); err != nil {
		return nil, err
	}

	file, err := os.Open(packPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	tracked := &trackedReader{r: bufio.NewReader(file)}
	var header [12]byte
	if _, err := io.ReadFull(tracked, header[:]); err != nil {
		return nil, err
	}
	if string(header[:4]) != "PACK" {
		return nil, errors.New("invalid pack signature")
	}
	if version := binary.BigEndian.Uint32(header[4:8]); version != 2 && version != 3 {
		return nil, fmt.Errorf("unsupported pack version %d", version)
	}
	count := binary.BigEndian.Uint32(header[8:12])
	if count > 1<<24 {
		return nil, fmt.Errorf("pack declares an implausible object count %d", count)
	}

	raw := make([]*rawPackEntry, 0, count)
	byOffset := make(map[int64]*rawPackEntry, count)
	for i := uint32(0); i < count; i++ {
		entry, err := readRawPackEntry(tracked, tmpDir)
		if err != nil {
			return nil, fmt.Errorf("pack entry %d: %w", i, err)
		}
		raw = append(raw, entry)
		byOffset[entry.offset] = entry
	}
	if err := resolvePackDeltas(raw, byOffset, tmpDir); err != nil {
		return nil, err
	}

	entries := make([]*gitPackEntry, len(raw))
	for i, entry := range raw {
		entries[i] = &gitPackEntry{
			SHA: entry.sha, Type: entry.finalType, Size: entry.finalSize, spool: entry.spool,
		}
	}
	return entries, nil
}

func verifyPackTrailer(path string, size int64) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	h := sha1.New()
	if _, err := io.CopyN(h, file, size-20); err != nil {
		return fmt.Errorf("hash pack: %w", err)
	}
	var trailer [20]byte
	if _, err := io.ReadFull(file, trailer[:]); err != nil {
		return fmt.Errorf("read pack trailer: %w", err)
	}
	if !bytes.Equal(h.Sum(nil), trailer[:]) {
		return errors.New("pack trailer checksum mismatch")
	}
	return nil
}

func readRawPackEntry(tracked *trackedReader, tmpDir string) (*rawPackEntry, error) {
	entry := &rawPackEntry{offset: tracked.n}
	b, err := tracked.ReadByte()
	if err != nil {
		return nil, err
	}
	entry.typ = int(b>>4) & 0x7
	entry.size = int64(b & 0x0f)
	shift := uint(4)
	for b&0x80 != 0 {
		if b, err = tracked.ReadByte(); err != nil {
			return nil, err
		}
		entry.size |= int64(b&0x7f) << shift
		shift += 7
		if shift > 63 {
			return nil, errors.New("entry size overflow")
		}
	}
	switch entry.typ {
	case gitObjCommit, gitObjTree, gitObjBlob, gitObjTag:
	case gitObjOfsDelta:
		if b, err = tracked.ReadByte(); err != nil {
			return nil, err
		}
		ofs := int64(b & 0x7f)
		for b&0x80 != 0 {
			if b, err = tracked.ReadByte(); err != nil {
				return nil, err
			}
			ofs = ((ofs + 1) << 7) | int64(b&0x7f)
		}
		entry.ofsBase = entry.offset - ofs
		if entry.ofsBase < 0 {
			return nil, errors.New("ofs-delta base offset is negative")
		}
	case gitObjRefDelta:
		var base [20]byte
		if _, err := io.ReadFull(tracked, base[:]); err != nil {
			return nil, err
		}
		entry.refBase = hex.EncodeToString(base[:])
	default:
		return nil, fmt.Errorf("unknown pack object type %d", entry.typ)
	}
	spool := &gitSpool{}
	writer := spool.writer(tmpDir)
	zr, err := zlib.NewReader(tracked)
	if err != nil {
		return nil, fmt.Errorf("open zlib stream: %w", err)
	}
	written, err := io.Copy(writer, zr)
	if err != nil {
		return nil, fmt.Errorf("inflate entry: %w", err)
	}
	if err := zr.Close(); err != nil {
		return nil, err
	}
	if err := writer.close(); err != nil {
		return nil, err
	}
	if written != entry.size {
		return nil, fmt.Errorf("inflated size mismatch: header %d, content %d", entry.size, written)
	}
	entry.spool = spool
	return entry, nil
}

// resolvePackDeltas materializes every entry. OFS deltas always point
// backwards; REF deltas may point anywhere inside the pack (no-thin means
// external bases never occur), so resolution iterates until it converges.
func resolvePackDeltas(raw []*rawPackEntry, byOffset map[int64]*rawPackEntry, tmpDir string) error {
	bySHA := make(map[string]*rawPackEntry, len(raw))
	pending := make(map[*rawPackEntry]bool, len(raw))
	for _, entry := range raw {
		pending[entry] = true
	}
	for progress := true; progress && len(pending) > 0; {
		progress = false
		for entry := range pending {
			switch entry.typ {
			case gitObjOfsDelta:
				base := byOffset[entry.ofsBase]
				if base == nil {
					return fmt.Errorf("ofs-delta base at offset %d not found", entry.ofsBase)
				}
				if !base.resolved {
					continue
				}
				if err := applyDeltaEntry(entry, base, tmpDir); err != nil {
					return err
				}
			case gitObjRefDelta:
				base := bySHA[entry.refBase]
				if base == nil {
					continue
				}
				if err := applyDeltaEntry(entry, base, tmpDir); err != nil {
					return err
				}
			default:
				sha, err := hashSpooledObject(entry.typ, entry.spool)
				if err != nil {
					return err
				}
				entry.sha = sha
				entry.finalType, entry.finalSize = entry.typ, entry.size
				entry.resolved = true
			}
			if entry.resolved {
				bySHA[entry.sha] = entry
				delete(pending, entry)
				progress = true
			}
		}
	}
	for entry := range pending {
		return fmt.Errorf("ref-delta base %s is not in the pack", shortGitSHA(entry.refBase))
	}
	return nil
}

// hashSpooledObject computes the git object id of spooled content, streaming
// from disk when the content spilled out of memory.
func hashSpooledObject(typ int, spool *gitSpool) (string, error) {
	var h hash.Hash = gitHeaderHash(typ, spool.size)
	reader, err := spool.open()
	if err != nil {
		return "", err
	}
	defer reader.Close()
	if _, err := io.Copy(h, reader); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// applyDeltaEntry materializes a delta entry from its resolved base. The
// delta payload itself must fit in memory (it is small in practice); the base
// and the result stream through the spool, so multi-hundred-MiB blobs work.
func applyDeltaEntry(entry, base *rawPackEntry, tmpDir string) error {
	if entry.spool.size > gitMaxDeltaBytes {
		return fmt.Errorf("delta payload of %s is too large", FormatBytes(entry.spool.size))
	}
	delta, err := entry.spool.readAll()
	if err != nil {
		return err
	}
	baseReader, err := base.spool.readerAt()
	if err != nil {
		return err
	}
	result := &gitSpool{}
	writer := result.writer(tmpDir)
	if err := applyGitDeltaStreaming(baseReader, base.finalSize, delta, writer); err != nil {
		return fmt.Errorf("apply delta: %w", err)
	}
	if err := writer.close(); err != nil {
		return err
	}
	entry.spool = result
	sha, err := hashSpooledObject(base.finalType, result)
	if err != nil {
		return err
	}
	entry.sha = sha
	entry.finalType = base.finalType
	entry.finalSize = result.size
	entry.resolved = true
	return nil
}

// applyGitDeltaStreaming applies delta instructions against a random-access
// base, writing the result to out. Instruction format: source size, target
// size (little-endian 7-bit varints), then copy/insert commands.
func applyGitDeltaStreaming(base io.ReaderAt, baseSize int64, delta []byte, out io.Writer) error {
	r := bufio.NewReader(bytes.NewReader(delta))
	srcSize, err := parseDeltaSize(r)
	if err != nil {
		return fmt.Errorf("delta source size: %w", err)
	}
	if srcSize != baseSize {
		return fmt.Errorf("delta source size mismatch: want %d, got %d", baseSize, srcSize)
	}
	targetSize, err := parseDeltaSize(r)
	if err != nil {
		return fmt.Errorf("delta target size: %w", err)
	}
	var written int64
	var chunk [64 << 10]byte
	for {
		cmd, err := r.ReadByte()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if cmd&0x80 != 0 {
			var offset, size int64
			for i := 0; i < 4; i++ {
				if cmd&(1<<i) != 0 {
					b, err := r.ReadByte()
					if err != nil {
						return err
					}
					offset |= int64(b) << (8 * i)
				}
			}
			for i := 0; i < 3; i++ {
				if cmd&(0x10<<i) != 0 {
					b, err := r.ReadByte()
					if err != nil {
						return err
					}
					size |= int64(b) << (8 * i)
				}
			}
			if size == 0 {
				size = 0x10000
			}
			if offset < 0 || offset+size > baseSize {
				return fmt.Errorf("delta copy out of range: offset %d size %d (base %d)", offset, size, baseSize)
			}
			for size > 0 {
				n := int64(len(chunk))
				if size < n {
					n = size
				}
				if _, err := base.ReadAt(chunk[:n], offset); err != nil {
					return err
				}
				if _, err := out.Write(chunk[:n]); err != nil {
					return err
				}
				offset += n
				size -= n
				written += n
			}
			continue
		}
		if cmd == 0 {
			return errors.New("delta command 0 is reserved")
		}
		if _, err := io.CopyN(out, r, int64(cmd)); err != nil {
			return err
		}
		written += int64(cmd)
	}
	if written != targetSize {
		return fmt.Errorf("delta target size mismatch: want %d, got %d", targetSize, written)
	}
	return nil
}
