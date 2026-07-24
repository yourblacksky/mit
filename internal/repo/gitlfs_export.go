package repo

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const lfsPointerVersion = "https://git-lfs.github.com/spec/v1"
const lfsPointerMaxBytes = 1024

// gitAttributeRule is the subset of Git attributes needed to decide whether a
// path uses the LFS filter. Rules retain their source directory because
// patterns in nested .gitattributes files are relative to that directory.
type gitAttributeRule struct {
	base    string
	pattern string
	lfs     bool
}

type gitLFSMatcher struct {
	rules []gitAttributeRule
}

// lfsFor reports the final filter=lfs state after applying matching rules in
// Git precedence order (parent attributes first, nested attributes later).
func (m gitLFSMatcher) lfsFor(filePath string) bool {
	matched := false
	lfs := false
	for _, rule := range m.rules {
		relative, ok := attributeRelativePath(rule.base, filePath)
		if !ok || !matchGitAttributePattern(rule.pattern, relative) {
			continue
		}
		matched = true
		lfs = rule.lfs
	}
	return matched && lfs
}

func attributeRelativePath(base, filePath string) (string, bool) {
	if base == "" {
		return filePath, true
	}
	prefix := strings.TrimSuffix(base, "/") + "/"
	if !strings.HasPrefix(filePath, prefix) {
		return "", false
	}
	return strings.TrimPrefix(filePath, prefix), true
}

func matchGitAttributePattern(pattern, relative string) bool {
	pattern = strings.TrimPrefix(pattern, "/")
	if pattern == "" || strings.HasSuffix(pattern, "/") {
		return false
	}
	if !strings.Contains(pattern, "/") {
		matched, err := path.Match(pattern, path.Base(relative))
		return err == nil && matched
	}
	if !strings.Contains(pattern, "**") {
		matched, err := path.Match(pattern, relative)
		return err == nil && matched
	}
	expression := gitDoubleStarRegexp(pattern)
	matched, err := regexp.MatchString(expression, relative)
	return err == nil && matched
}

// gitDoubleStarRegexp translates the Git attributes ** path wildcard while
// keeping ordinary * and ? confined to one path component.
func gitDoubleStarRegexp(pattern string) string {
	var out strings.Builder
	out.WriteByte('^')
	for i := 0; i < len(pattern); {
		switch pattern[i] {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				i += 2
				if i < len(pattern) && pattern[i] == '/' {
					out.WriteString("(?:.*/)?")
					i++
				} else {
					out.WriteString(".*")
				}
			} else {
				out.WriteString("[^/]*")
				i++
			}
		case '?':
			out.WriteString("[^/]")
			i++
		default:
			out.WriteString(regexp.QuoteMeta(string(pattern[i])))
			i++
		}
	}
	out.WriteByte('$')
	return out.String()
}

func parseGitAttributes(base string, raw []byte) []gitAttributeRule {
	var rules []gitAttributeRule
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[attr]") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || strings.HasPrefix(fields[0], "!") {
			continue
		}
		filterSeen := false
		lfs := false
		for _, attribute := range fields[1:] {
			switch {
			case attribute == "filter=lfs":
				filterSeen = true
				lfs = true
			case attribute == "filter", attribute == "-filter", attribute == "!filter",
				strings.HasPrefix(attribute, "filter="):
				filterSeen = true
				lfs = false
			}
		}
		if filterSeen {
			rules = append(rules, gitAttributeRule{
				base: base, pattern: fields[0], lfs: lfs,
			})
		}
	}
	return rules
}

// lfsMatcherForManifest reads every versioned .gitattributes file from the
// snapshot itself. This deliberately ignores server-global attributes so the
// synthesized Git object ids are deterministic on every host.
func (r *Repository) lfsMatcherForManifest(manifest Manifest) (gitLFSMatcher, error) {
	files, err := r.manifestFiles(manifest)
	if err != nil {
		return gitLFSMatcher{}, err
	}
	var attributes []File
	for _, file := range files {
		if path.Base(file.Path) == ".gitattributes" {
			attributes = append(attributes, file)
		}
	}
	sort.Slice(attributes, func(i, j int) bool {
		leftDepth := strings.Count(attributes[i].Path, "/")
		rightDepth := strings.Count(attributes[j].Path, "/")
		if leftDepth != rightDepth {
			return leftDepth < rightDepth
		}
		return attributes[i].Path < attributes[j].Path
	})
	var matcher gitLFSMatcher
	for _, file := range attributes {
		raw, err := r.assembleBlob(blobFromFile(file))
		if err != nil {
			return gitLFSMatcher{}, fmt.Errorf("read %s: %w", file.Path, err)
		}
		base := path.Dir(file.Path)
		if base == "." {
			base = ""
		}
		matcher.rules = append(matcher.rules, parseGitAttributes(base, raw)...)
	}
	return matcher, nil
}

// snapshotTreeSHA returns the Git tree for a snapshot. Snapshots without LFS
// rules retain the original direct MIT-tree synthesis. LFS-aware snapshots use
// a snapshot-scoped cache because the same MIT subtree can be interpreted
// differently under different .gitattributes files or path prefixes.
func (s *gitMapStore) snapshotTreeSHA(snapshotID string, manifest Manifest) (string, error) {
	matcher, err := s.r.lfsMatcherForManifest(manifest)
	if err != nil {
		return "", err
	}
	if len(matcher.rules) == 0 {
		rootTree, err := s.r.manifestTreeID(manifest)
		if err != nil {
			return "", err
		}
		return s.cachedOrSynthTreeSHA(rootTree)
	}
	if sha, err := s.read(gitMapLFSTreeSyn, snapshotID); err == nil && validGitSHA(sha) {
		if _, rawErr := s.readRaw(gitRawTree, sha); rawErr == nil {
			return sha, nil
		}
	}
	rootTree, err := s.r.manifestTreeID(manifest)
	if err != nil {
		return "", err
	}
	sha, err := s.synthTreeWithLFS(rootTree, "", matcher)
	if err != nil {
		return "", err
	}
	if err := s.write(gitMapLFSTreeSyn, snapshotID, sha); err != nil {
		return "", err
	}
	return sha, nil
}

func (s *gitMapStore) synthTreeWithLFS(mitTreeID, prefix string, matcher gitLFSMatcher) (string, error) {
	tree, err := s.r.loadTree(mitTreeID)
	if err != nil {
		return "", err
	}
	entries := make([]gitTreeEntry, 0, len(tree.Entries))
	for _, entry := range tree.Entries {
		filePath := prefix + entry.Name
		if entry.Type == "tree" {
			childSHA, err := s.synthTreeWithLFS(entry.ID, filePath+"/", matcher)
			if err != nil {
				return "", err
			}
			entries = append(entries, gitTreeEntry{Mode: "40000", Name: entry.Name, SHA: childSHA})
			continue
		}
		blob, err := s.r.loadBlob(entry.ID)
		if err != nil {
			return "", err
		}
		var blobSHA string
		if matcher.lfsFor(filePath) && path.Base(filePath) != ".gitattributes" {
			blobSHA, err = s.synthLFSPointerBlob(entry.ID, blob)
		} else {
			blobSHA, err = s.synthBlobSHA(entry.ID, blob)
		}
		if err != nil {
			return "", fmt.Errorf("%s: %w", filePath, err)
		}
		entries = append(entries, gitTreeEntry{
			Mode: gitModeForPerm(blob.Mode), Name: entry.Name, SHA: blobSHA,
		})
	}
	raw, err := formatGitTree(entries)
	if err != nil {
		return "", err
	}
	sha := gitObjectID(gitObjTree, raw)
	if err := s.writeRaw(gitRawTree, sha, raw); err != nil {
		return "", err
	}
	return sha, nil
}

func formatLFSPointer(oid string, size int64) []byte {
	return []byte(fmt.Sprintf(
		"version %s\noid sha256:%s\nsize %d\n",
		lfsPointerVersion, oid, size,
	))
}

func parseLFSPointer(raw []byte) (oid string, size int64, ok bool) {
	if len(raw) == 0 || len(raw) > lfsPointerMaxBytes {
		return "", 0, false
	}
	var versionSeen, oidSeen, sizeSeen bool
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		switch {
		case strings.HasPrefix(line, "version "):
			versionSeen = strings.TrimSpace(strings.TrimPrefix(line, "version ")) == lfsPointerVersion
		case strings.HasPrefix(line, "oid sha256:"):
			oid = strings.TrimSpace(strings.TrimPrefix(line, "oid sha256:"))
			oidSeen = validHash(oid)
		case strings.HasPrefix(line, "size "):
			parsed, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "size ")), 10, 64)
			if err == nil && parsed >= 0 {
				size = parsed
				sizeSeen = true
			}
		}
	}
	return oid, size, versionSeen && oidSeen && sizeSeen
}

// blobForLFSPointer resolves a Git LFS pointer back to the entity chunks
// already held by the LFS store. The returned blob uses the repository's
// native content hash, so native MIT checkout continues to materialize the
// entity rather than the pointer file.
func (r *Repository) blobForLFSPointer(raw []byte, mode uint32) (Blob, bool, error) {
	oid, size, ok := parseLFSPointer(raw)
	if !ok {
		return Blob{}, false, nil
	}
	record, err := r.loadLFSRecord(oid)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Blob{}, true, fmt.Errorf("LFS object %s is missing", oid)
		}
		return Blob{}, true, err
	}
	if record.Size != size {
		return Blob{}, true, fmt.Errorf(
			"LFS pointer size %d does not match stored object size %d", size, record.Size,
		)
	}
	blob := Blob{
		Version: blobVersion,
		Mode:    mode,
		Size:    record.Size,
		Chunks:  append([]ChunkRef(nil), record.Chunks...),
	}
	hash := r.newHasher()
	if err := r.streamBlobChunks(blob, hash); err != nil {
		return Blob{}, true, err
	}
	blob.SHA256 = hex.EncodeToString(hash.Sum(nil))
	return blob, true, nil
}

func (s *gitMapStore) synthLFSPointerBlob(mitBlobID string, blob Blob) (string, error) {
	record, err := s.ensureNativeLFSRecord(mitBlobID, blob)
	if err != nil {
		return "", err
	}
	raw := formatLFSPointer(record.OID, record.Size)
	sha := gitObjectID(gitObjBlob, raw)
	if err := s.writeRaw(gitRawBlob, sha, raw); err != nil {
		return "", err
	}
	return sha, nil
}

// ensureNativeLFSRecord makes an LFS object record point at the exact chunks
// already owned by a native MIT blob. No file content is duplicated.
func (s *gitMapStore) ensureNativeLFSRecord(mitBlobID string, blob Blob) (lfsRecord, error) {
	if oid, err := s.read(gitMapLFSBlob, mitBlobID); err == nil && validHash(oid) {
		if record, loadErr := s.r.loadLFSRecord(oid); loadErr == nil &&
			record.Size == blob.Size {
			return record, nil
		}
	}
	hash := sha256.New()
	if err := s.r.streamBlobChunks(blob, hash); err != nil {
		return lfsRecord{}, err
	}
	oid := hex.EncodeToString(hash.Sum(nil))
	record := lfsRecord{
		Version: 1,
		OID:     oid,
		Size:    blob.Size,
		Chunks:  append([]ChunkRef(nil), blob.Chunks...),
	}
	if existing, err := s.r.loadLFSRecord(oid); err == nil {
		if existing.Size != record.Size {
			return lfsRecord{}, errors.New("existing LFS object has a different size")
		}
		record = existing
	} else if !errors.Is(err, fs.ErrNotExist) {
		return lfsRecord{}, err
	} else if err := s.r.writeLFSRecord(record); err != nil {
		return lfsRecord{}, err
	}
	if err := s.write(gitMapLFSBlob, mitBlobID, oid); err != nil {
		return lfsRecord{}, err
	}
	return record, nil
}

// lfsEndpointBase returns the repository-scoped LFS base URL. For example,
// /repo/info/lfs/objects/batch becomes https://host/repo/info/lfs.
func lfsEndpointBase(requestSchemeHost, requestPath string) string {
	index := strings.LastIndex(requestPath, "/info/lfs/")
	if index < 0 {
		if strings.HasSuffix(requestPath, "/info/lfs") {
			prefix := strings.TrimSuffix(requestPath, "/info/lfs")
			return requestSchemeHost + prefix + "/info/lfs"
		}
		return requestSchemeHost + "/info/lfs"
	}
	return requestSchemeHost + requestPath[:index] + "/info/lfs"
}
