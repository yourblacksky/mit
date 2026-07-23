package repo

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"sort"
	"strconv"
	"strings"
)

// Git object model. The git wire layer identifies objects with SHA-1 over
// "<type> <size>\0<content>" — independent of the repository's own
// content-addressing hash (BLAKE3 or legacy SHA-256).
const (
	gitObjCommit   = 1
	gitObjTree     = 2
	gitObjBlob     = 3
	gitObjTag      = 4
	gitObjOfsDelta = 6
	gitObjRefDelta = 7
)

const gitNullSHA = "0000000000000000000000000000000000000000"

func gitTypeName(typ int) string {
	switch typ {
	case gitObjCommit:
		return "commit"
	case gitObjTree:
		return "tree"
	case gitObjBlob:
		return "blob"
	case gitObjTag:
		return "tag"
	}
	return ""
}

func gitTypeID(name string) int {
	switch name {
	case "commit":
		return gitObjCommit
	case "tree":
		return gitObjTree
	case "blob":
		return gitObjBlob
	case "tag":
		return gitObjTag
	}
	return 0
}

// validGitSHA reports whether id is a full lowercase hex SHA-1.
func validGitSHA(id string) bool {
	if len(id) != 40 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// gitObjectID computes the git object id of framed content.
func gitObjectID(typ int, content []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "%s %d\x00", gitTypeName(typ), len(content))
	_, _ = h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

// gitHeaderHash returns a hash primed with the object header; content is fed
// with subsequent Write calls (used for streaming blob hashing).
func gitHeaderHash(typ int, size int64) hash.Hash {
	h := sha1.New()
	fmt.Fprintf(h, "%s %d\x00", gitTypeName(typ), size)
	return h
}

// --- git commit objects ---

type gitIdentity struct {
	Name  string
	Email string
	When  int64
	TZ    string
}

type gitCommit struct {
	Tree      string
	Parents   []string
	Author    gitIdentity
	Committer gitIdentity
	Message   string
}

// formatGitCommit serializes a commit in the canonical byte layout; the same
// fields always produce the same bytes, and therefore the same SHA-1.
func formatGitCommit(c gitCommit) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "tree %s\n", c.Tree)
	for _, parent := range c.Parents {
		fmt.Fprintf(&b, "parent %s\n", parent)
	}
	fmt.Fprintf(&b, "author %s <%s> %d %s\n", c.Author.Name, c.Author.Email, c.Author.When, c.Author.TZ)
	fmt.Fprintf(&b, "committer %s <%s> %d %s\n", c.Committer.Name, c.Committer.Email, c.Committer.When, c.Committer.TZ)
	b.WriteString("\n")
	b.WriteString(c.Message)
	return b.Bytes()
}

func parseGitIdentity(raw string) (gitIdentity, error) {
	var id gitIdentity
	open := strings.IndexByte(raw, '<')
	close := strings.IndexByte(raw, '>')
	if open < 0 || close < open {
		return id, fmt.Errorf("malformed identity %q", raw)
	}
	id.Name = strings.TrimSuffix(raw[:open], " ")
	id.Email = raw[open+1 : close]
	rest := strings.Fields(strings.TrimSpace(raw[close+1:]))
	if len(rest) < 1 {
		return id, fmt.Errorf("identity %q has no timestamp", raw)
	}
	when, err := strconv.ParseInt(rest[0], 10, 64)
	if err != nil {
		return id, fmt.Errorf("identity %q has an invalid timestamp", raw)
	}
	id.When = when
	id.TZ = "+0000"
	if len(rest) > 1 {
		id.TZ = rest[1]
	}
	return id, nil
}

func parseGitCommit(content []byte) (gitCommit, error) {
	var c gitCommit
	header, message, found := bytes.Cut(content, []byte("\n\n"))
	if !found {
		return c, errors.New("commit has no header terminator")
	}
	c.Message = string(message)
	for _, line := range strings.Split(string(header), "\n") {
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "tree":
			if !validGitSHA(value) {
				return c, fmt.Errorf("commit has an invalid tree %q", value)
			}
			c.Tree = value
		case "parent":
			if !validGitSHA(value) {
				return c, fmt.Errorf("commit has an invalid parent %q", value)
			}
			c.Parents = append(c.Parents, value)
		case "author":
			id, err := parseGitIdentity(value)
			if err != nil {
				return c, err
			}
			c.Author = id
		case "committer":
			id, err := parseGitIdentity(value)
			if err != nil {
				return c, err
			}
			c.Committer = id
		default:
			// gpgsig, mergetag, encoding and friends are preserved on raw
			// storage but ignored by the mapping layer.
		}
	}
	if !validGitSHA(c.Tree) {
		return c, errors.New("commit is missing a tree")
	}
	return c, nil
}

// --- git tree objects ---

type gitTreeEntry struct {
	Mode string // as written in the tree: "40000", "100644", "100755", ...
	Name string
	SHA  string
}

func (e gitTreeEntry) isTree() bool { return e.Mode == "40000" || e.Mode == "040000" }

// formatGitTree serializes entries; they are sorted with the git rule that
// subtree names compare as if they had a trailing slash.
func formatGitTree(entries []gitTreeEntry) ([]byte, error) {
	sorted := append([]gitTreeEntry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool {
		a, b := sorted[i].Name, sorted[j].Name
		if sorted[i].isTree() {
			a += "/"
		}
		if sorted[j].isTree() {
			b += "/"
		}
		return a < b
	})
	var b bytes.Buffer
	for _, entry := range sorted {
		if err := validateTreeEntryName(entry.Name); err != nil {
			return nil, err
		}
		mode := entry.Mode
		if entry.isTree() {
			mode = "40000"
		}
		if _, err := strconv.ParseUint(mode, 8, 32); err != nil {
			return nil, fmt.Errorf("invalid mode %q for %q", entry.Mode, entry.Name)
		}
		sha, err := hex.DecodeString(entry.SHA)
		if err != nil || len(sha) != 20 {
			return nil, fmt.Errorf("invalid object id for %q", entry.Name)
		}
		fmt.Fprintf(&b, "%s %s\x00", mode, entry.Name)
		b.Write(sha)
	}
	return b.Bytes(), nil
}

func parseGitTree(content []byte) ([]gitTreeEntry, error) {
	var entries []gitTreeEntry
	rest := content
	for len(rest) > 0 {
		space := bytes.IndexByte(rest, ' ')
		if space < 0 {
			return nil, errors.New("malformed tree entry: missing mode separator")
		}
		mode := string(rest[:space])
		nul := bytes.IndexByte(rest[space+1:], 0)
		if nul < 0 {
			return nil, errors.New("malformed tree entry: missing name terminator")
		}
		name := string(rest[space+1 : space+1+nul])
		rest = rest[space+1+nul+1:]
		if len(rest) < 20 {
			return nil, errors.New("malformed tree entry: truncated object id")
		}
		entries = append(entries, gitTreeEntry{
			Mode: mode, Name: name, SHA: hex.EncodeToString(rest[:20]),
		})
		rest = rest[20:]
	}
	return entries, nil
}

// --- git delta encoding (pack-format.txt) ---

// parseDeltaSize reads a little-endian 7-bit varint.
func parseDeltaSize(r *bufio.Reader) (int64, error) {
	var size int64
	var shift uint
	for {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		size |= int64(b&0x7f) << shift
		shift += 7
		if b&0x80 == 0 {
			return size, nil
		}
		if shift > 63 {
			return 0, errors.New("delta size varint overflow")
		}
	}
}

// applyGitDelta applies delta instructions to base and returns the result.
// Delta format: source size, target size (varints), then a stream of
// copy-from-base (high bit set) and insert-literal commands.
func applyGitDelta(base, delta []byte) ([]byte, error) {
	r := bufio.NewReader(bytes.NewReader(delta))
	srcSize, err := parseDeltaSize(r)
	if err != nil {
		return nil, fmt.Errorf("delta source size: %w", err)
	}
	if srcSize != int64(len(base)) {
		return nil, fmt.Errorf("delta source size mismatch: want %d, got %d", len(base), srcSize)
	}
	targetSize, err := parseDeltaSize(r)
	if err != nil {
		return nil, fmt.Errorf("delta target size: %w", err)
	}
	var out bytes.Buffer
	out.Grow(int(targetSize))
	for {
		cmd, err := r.ReadByte()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if cmd&0x80 != 0 {
			var offset, size int64
			for i := 0; i < 4; i++ {
				if cmd&(1<<i) != 0 {
					b, err := r.ReadByte()
					if err != nil {
						return nil, err
					}
					offset |= int64(b) << (8 * i)
				}
			}
			for i := 0; i < 3; i++ {
				if cmd&(0x10<<i) != 0 {
					b, err := r.ReadByte()
					if err != nil {
						return nil, err
					}
					size |= int64(b) << (8 * i)
				}
			}
			if size == 0 {
				size = 0x10000
			}
			if offset < 0 || offset+size > int64(len(base)) {
				return nil, fmt.Errorf("delta copy out of range: offset %d size %d (base %d)", offset, size, len(base))
			}
			out.Write(base[offset : offset+size])
			continue
		}
		if cmd == 0 {
			return nil, errors.New("delta command 0 is reserved")
		}
		if _, err := io.CopyN(&out, r, int64(cmd)); err != nil {
			return nil, err
		}
	}
	if int64(out.Len()) != targetSize {
		return nil, fmt.Errorf("delta target size mismatch: want %d, got %d", targetSize, out.Len())
	}
	return out.Bytes(), nil
}
