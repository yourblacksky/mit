package repo

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/hj/mit/internal/chunker"
)

// maxTextMergeSize caps the inputs of a line-level merge; larger files fall
// back to the safe whole-file conflict behavior.
const maxTextMergeSize = 64 << 20

// isBinaryData reports whether data looks binary, using the same heuristic as
// Git and GNU diff: a NUL byte within the first 8000 bytes.
func isBinaryData(data []byte) bool {
	probe := data
	if len(probe) > 8000 {
		probe = probe[:8000]
	}
	return bytes.IndexByte(probe, 0) >= 0
}

// splitLines splits content into lines that keep their trailing newline. The
// final line may have no newline; an empty input yields no lines.
func splitLines(content []byte) []string {
	if len(content) == 0 {
		return nil
	}
	lines := strings.SplitAfter(string(content), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// diffMatches computes for every line of a the index of the matching line in
// b (or -1), using a Myers longest-common-subsequence alignment. Matched
// indices are strictly increasing.
func diffMatches(a, b []string) []int {
	matches := make([]int, len(a))
	for i := range matches {
		matches[i] = -1
	}
	n, m := len(a), len(b)
	if n == 0 || m == 0 {
		return matches
	}
	max := n + m
	offset := max
	v := make([]int, 2*max+2)
	trace := make([][]int, 0, max+1)
	dFinal := -1
	for d := 0; d <= max; d++ {
		trace = append(trace, append([]int(nil), v...))
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				dFinal = d
				break
			}
		}
		if dFinal >= 0 {
			break
		}
	}
	// Backtrack from (n, m), recording snake matches.
	x, y := n, m
	for d := dFinal; d > 0; d-- {
		vPrev := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && vPrev[offset+k-1] < vPrev[offset+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := vPrev[offset+prevK]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			matches[x-1] = y - 1
			x--
			y--
		}
		x, y = prevX, prevY
	}
	for x > 0 && y > 0 {
		matches[x-1] = y - 1
		x--
		y--
	}
	return matches
}

func linesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// mergeText performs a diff3-style three-way merge of line-oriented content.
// Regions changed on only one side take that side; regions changed on both
// sides in the same way collapse; otherwise a standard conflict hunk with
// marker lines is emitted and clean is false.
func mergeText(base, ours, theirs []string, oursLabel, theirsLabel string) (out []string, clean bool) {
	matchOurs := diffMatches(base, ours)
	matchTheirs := diffMatches(base, theirs)
	out = make([]string, 0, len(base))
	clean = true

	i := 0
	prevOurs, prevTheirs := 0, 0
	for i < len(base) {
		stable := matchOurs[i] >= 0 && matchTheirs[i] >= 0
		if stable && i > 0 {
			// A matched line only continues a stable run when both sides stay
			// aligned; reorderings open a new hunk instead.
			stable = matchOurs[i] == prevOurs && matchTheirs[i] == prevTheirs
		}
		if stable {
			out = append(out, base[i])
			prevOurs, prevTheirs = matchOurs[i]+1, matchTheirs[i]+1
			i++
			continue
		}
		// Find the end of the changed region: the next base line matched on
		// both sides with consistent alignment.
		j := i + 1
		for j < len(base) {
			mo, mt := matchOurs[j], matchTheirs[j]
			if mo >= 0 && mt >= 0 {
				break
			}
			j++
		}
		oursEnd, theirsEnd := len(ours), len(theirs)
		if j < len(base) {
			oursEnd, theirsEnd = matchOurs[j], matchTheirs[j]
		}
		baseSlice := base[i:j]
		oursSlice := ours[prevOurs:oursEnd]
		theirsSlice := theirs[prevTheirs:theirsEnd]
		switch {
		case linesEqual(oursSlice, theirsSlice):
			out = append(out, oursSlice...)
		case linesEqual(baseSlice, oursSlice):
			out = append(out, theirsSlice...)
		case linesEqual(baseSlice, theirsSlice):
			out = append(out, oursSlice...)
		default:
			clean = false
			out = append(out, "<<<<<<< "+oursLabel+"\n")
			out = append(out, oursSlice...)
			out = append(out, "=======\n")
			out = append(out, theirsSlice...)
			out = append(out, ">>>>>>> "+theirsLabel+"\n")
		}
		if j < len(base) {
			prevOurs, prevTheirs = matchOurs[j], matchTheirs[j]
		}
		i = j
	}
	// Tail content after the last stable base line on either side.
	oursTail, theirsTail := ours[prevOurs:], theirs[prevTheirs:]
	switch {
	case linesEqual(oursTail, theirsTail):
		out = append(out, oursTail...)
	case len(oursTail) == 0:
		out = append(out, theirsTail...)
	case len(theirsTail) == 0:
		out = append(out, oursTail...)
	default:
		clean = false
		out = append(out, "<<<<<<< "+oursLabel+"\n")
		out = append(out, oursTail...)
		out = append(out, "=======\n")
		out = append(out, theirsTail...)
		out = append(out, ">>>>>>> "+theirsLabel+"\n")
	}
	return out, clean
}

// hasConflictMarkers reports whether content still contains merge conflict
// marker lines.
func hasConflictMarkers(content []byte) bool {
	for _, line := range splitLines(content) {
		if strings.HasPrefix(line, "<<<<<<< ") || strings.HasPrefix(line, ">>>>>>> ") ||
			strings.HasPrefix(line, "=======\n") {
			return true
		}
	}
	return false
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
	fileHash := sha256.New()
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
