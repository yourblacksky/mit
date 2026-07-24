package repo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Git <-> mit object mapping.
//
// Three identifier spaces meet at the git wire layer:
//   - git object ids: SHA-1 over "<type> <size>\0<content>" (40 hex chars)
//   - mit chunk ids: the repository hash (BLAKE3 for new repos, SHA-256 for
//     legacy ones) over raw chunk content (64 hex chars)
//   - mit snapshot/tree/blob ids: the repository hash over JSON encodings
//
// mit -> git is a deterministic synthesis: the same snapshot always yields
// the same git commit id, so clones stay stable without coordination. git ->
// mit cannot recompute original commit metadata (author, committer, exact
// tree entry order), so pushed commits/trees are stored raw and every mapping
// is persisted under .mit/git/ (all keys are content-addressed and immutable,
// so cached entries never need invalidation).
//
// The synthesized identity below is part of the addressing scheme: changing
// it forks the git-side object ids of all synthesized history.
const (
	gitSynthName  = "mit"
	gitSynthEmail = "mit@localhost"
	gitSynthTZ    = "+0000"
)

// gitMapStore owns the .git mapping directory inside .mit.
type gitMapStore struct {
	r   *Repository
	dir string
}

func (r *Repository) gitmaps() *gitMapStore {
	return &gitMapStore{r: r, dir: filepath.Join(r.MetaDir, "git")}
}

func (s *gitMapStore) path(kind, key string) string {
	return filepath.Join(s.dir, kind, key[:2], key[2:])
}

func (s *gitMapStore) read(kind, key string) (string, error) {
	raw, err := os.ReadFile(s.path(kind, key))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func (s *gitMapStore) write(kind, key, value string) error {
	path := s.path(kind, key)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := atomicWrite(path, []byte(value+"\n"), 0o444); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

func (s *gitMapStore) readRaw(kind, key string) ([]byte, error) {
	return os.ReadFile(s.path(kind, key))
}

func (s *gitMapStore) writeRaw(kind, key string, raw []byte) error {
	path := s.path(kind, key)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := atomicWrite(path, raw, 0o444); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// Mapping kinds:
//
//	snapmap:   git commit sha -> mit snapshot id (pushed and synthesized)
//	commitmap: mit snapshot id -> git commit sha
//	treemap:   git tree sha -> mit tree id
//	treesyn:   mit tree id -> git tree sha (synthesis cache)
//	blobmap:   git blob sha -> JSON {modes: {git mode -> mit blob id}}
//	blobsyn:   mit blob id -> git blob sha (synthesis cache)
//	commitsyn2: mit snapshot id -> current synthesized git commit sha
//	lfstreesyn: mit snapshot id -> LFS-aware synthesized root git tree sha
//	lfsblob:    mit entity blob id -> whole-file LFS SHA-256 oid
//	raw/commits, raw/trees: original pushed git objects
const (
	gitMapSnap       = "snapmap"
	gitMapCommit     = "commitmap"
	gitMapCommitSyn  = "commitsyn2"
	gitMapTree       = "treemap"
	gitMapTreeSyn    = "treesyn"
	gitMapLFSTreeSyn = "lfstreesyn"
	gitMapBlob       = "blobmap"
	gitMapBlobSyn    = "blobsyn"
	gitMapLFSBlob    = "lfsblob"
	gitRawCommit     = "raw/commits"
	gitRawTree       = "raw/trees"
	gitRawBlob       = "raw/blobs"
	gitTmp           = "tmp"
)

// snapshotForCommit resolves a git commit id to a mit snapshot.
func (s *gitMapStore) snapshotForCommit(sha string) (string, error) {
	return s.read(gitMapSnap, sha)
}

// commitForSnapshot resolves a mit snapshot to its git commit id,
// synthesizing (and caching) it when needed.
func (s *gitMapStore) commitForSnapshot(snapshotID string) (string, error) {
	if sha, err := s.read(gitMapCommit, snapshotID); err == nil && validGitSHA(sha) {
		if _, rawErr := s.readRaw(gitRawCommit, sha); rawErr == nil {
			return sha, nil // Preserve the exact identity of a pushed commit.
		}
	}
	if sha, err := s.read(gitMapCommitSyn, snapshotID); err == nil && validGitSHA(sha) {
		return sha, nil
	}
	_, sha, err := s.synthCommit(snapshotID)
	return sha, err
}

// blobModes is the blobmap record: git blob -> per-mode mit blob ids.
type blobModes struct {
	Modes map[string]string `json:"modes"`
}

func (s *gitMapStore) readBlobModes(sha string) (blobModes, error) {
	var modes blobModes
	raw, err := s.readRaw(gitMapBlob, sha)
	if err != nil {
		return modes, err
	}
	if err := json.Unmarshal(raw, &modes); err != nil {
		return modes, err
	}
	return modes, nil
}

func (s *gitMapStore) writeBlobModes(sha string, modes blobModes) error {
	raw, err := json.Marshal(modes)
	if err != nil {
		return err
	}
	existing, err := s.readBlobModes(sha)
	if err == nil {
		for mode, id := range modes.Modes {
			if existing.Modes[mode] != id {
				existing.Modes[mode] = id
			}
		}
		if merged, err := json.Marshal(existing); err == nil {
			raw = merged
		}
	}
	return s.writeRaw(gitMapBlob, sha, append(raw, '\n'))
}

// mitBlobForGit returns one mit blob for a git blob id. Any recorded mode
// works for content (chunks are identical across modes; only the mode field
// differs). requestedMode selects the exact entry when present.
func (s *gitMapStore) mitBlobForGit(sha, requestedMode string) (string, error) {
	modes, err := s.readBlobModes(sha)
	if err != nil {
		return "", fmt.Errorf("unknown git blob %s: %w", shortGitSHA(sha), err)
	}
	if id, ok := modes.Modes[requestedMode]; ok {
		return id, nil
	}
	for _, id := range modes.Modes {
		return id, nil
	}
	return "", fmt.Errorf("git blob %s has no mapped content", shortGitSHA(sha))
}

// --- deterministic synthesis (mit -> git) ---

func (s *gitMapStore) synthIdentity(when time.Time) gitIdentity {
	return gitIdentity{Name: gitSynthName, Email: gitSynthEmail, When: when.Unix(), TZ: gitSynthTZ}
}

// synthCommit builds the deterministic git commit for a snapshot and caches
// both directions of the commit mapping.
func (s *gitMapStore) synthCommit(snapshotID string) ([]byte, string, error) {
	manifest, err := s.r.loadManifest(snapshotID)
	if err != nil {
		return nil, "", err
	}
	treeSHA, err := s.snapshotTreeSHA(snapshotID, manifest)
	if err != nil {
		return nil, "", fmt.Errorf("snapshot %s: %w", shortHash(snapshotID), err)
	}
	parents := manifestParents(manifest)
	commit := gitCommit{
		Tree:      treeSHA,
		Author:    s.synthIdentity(manifest.CreatedAt),
		Committer: s.synthIdentity(manifest.CreatedAt),
		Message:   manifest.Message,
	}
	for _, parent := range parents {
		parentSHA, err := s.commitForSnapshot(parent)
		if err != nil {
			return nil, "", err
		}
		commit.Parents = append(commit.Parents, parentSHA)
	}
	raw := formatGitCommit(commit)
	sha := gitObjectID(gitObjCommit, raw)
	if err := s.write(gitMapSnap, sha, snapshotID); err != nil {
		return nil, "", err
	}
	if err := s.write(gitMapCommit, snapshotID, sha); err != nil {
		return nil, "", err
	}
	if err := s.write(gitMapCommitSyn, snapshotID, sha); err != nil {
		return nil, "", err
	}
	return raw, sha, nil
}

// legacySynthCommit reconstructs the pre-LFS-export synthetic commit. Existing
// Git commits may name one of these commits as a parent, so changing the
// preferred synthesis must not make the old object id unreadable.
func (s *gitMapStore) legacySynthCommit(snapshotID string) ([]byte, string, error) {
	manifest, err := s.r.loadManifest(snapshotID)
	if err != nil {
		return nil, "", err
	}
	rootTree, err := s.r.manifestTreeID(manifest)
	if err != nil {
		return nil, "", err
	}
	treeSHA, err := s.cachedOrSynthTreeSHA(rootTree)
	if err != nil {
		return nil, "", err
	}
	commit := gitCommit{
		Tree:      treeSHA,
		Author:    s.synthIdentity(manifest.CreatedAt),
		Committer: s.synthIdentity(manifest.CreatedAt),
		Message:   manifest.Message,
	}
	for _, parent := range manifestParents(manifest) {
		parentSHA, err := s.legacyCommitForSnapshot(parent)
		if err != nil {
			return nil, "", err
		}
		commit.Parents = append(commit.Parents, parentSHA)
	}
	raw := formatGitCommit(commit)
	sha := gitObjectID(gitObjCommit, raw)
	if err := s.write(gitMapSnap, sha, snapshotID); err != nil {
		return nil, "", err
	}
	return raw, sha, nil
}

func (s *gitMapStore) legacyCommitForSnapshot(snapshotID string) (string, error) {
	if sha, err := s.read(gitMapCommit, snapshotID); err == nil && validGitSHA(sha) {
		return sha, nil
	}
	_, sha, err := s.legacySynthCommit(snapshotID)
	return sha, err
}

// synthTree builds the deterministic git tree for a mit tree and caches the
// tree mapping. Blob ids are resolved through the blobsyn cache (or hashed
// from content on first use).
func (s *gitMapStore) synthTree(mitTreeID string) ([]byte, string, error) {
	tree, err := s.r.loadTree(mitTreeID)
	if err != nil {
		return nil, "", err
	}
	entries := make([]gitTreeEntry, 0, len(tree.Entries))
	seenNames := make(map[string]string, len(tree.Entries))
	for _, entry := range tree.Entries {
		if previous, clash := seenNames[entry.Name]; clash {
			return nil, "", fmt.Errorf(
				"mit tree %s holds %q as both %s and %s; git trees cannot represent that",
				shortHash(mitTreeID), entry.Name, previous, entry.Type)
		}
		seenNames[entry.Name] = entry.Type
		if entry.Type == "tree" {
			_, childSHA, err := s.synthTree(entry.ID)
			if err != nil {
				return nil, "", err
			}
			entries = append(entries, gitTreeEntry{Mode: "40000", Name: entry.Name, SHA: childSHA})
			continue
		}
		blob, err := s.r.loadBlob(entry.ID)
		if err != nil {
			return nil, "", err
		}
		blobSHA, err := s.synthBlobSHA(entry.ID, blob)
		if err != nil {
			return nil, "", err
		}
		entries = append(entries, gitTreeEntry{Mode: gitModeForPerm(blob.Mode), Name: entry.Name, SHA: blobSHA})
	}
	raw, err := formatGitTree(entries)
	if err != nil {
		return nil, "", fmt.Errorf("mit tree %s: %w", shortHash(mitTreeID), err)
	}
	sha := gitObjectID(gitObjTree, raw)
	if err := s.write(gitMapTree, sha, mitTreeID); err != nil {
		return nil, "", err
	}
	if err := s.write(gitMapTreeSyn, mitTreeID, sha); err != nil {
		return nil, "", err
	}
	return raw, sha, nil
}

// gitModeForPerm maps a mit permission mask to the git tree mode.
func gitModeForPerm(mode uint32) string {
	if mode&0o111 != 0 {
		return "100755"
	}
	return "100644"
}

// permForGitMode maps a git tree entry mode to the mit permission mask.
// Symlinks and gitlinks are rejected by the caller before this is used.
func permForGitMode(mode string) (uint32, error) {
	switch mode {
	case "100644", "100664":
		return 0o644, nil
	case "100755":
		return 0o755, nil
	}
	return 0, fmt.Errorf("unsupported git entry mode %s", mode)
}

// synthBlobSHA returns the git blob id for a mit blob, hashing (and caching)
// the assembled content on first use.
func (s *gitMapStore) synthBlobSHA(mitBlobID string, blob Blob) (string, error) {
	if sha, err := s.read(gitMapBlobSyn, mitBlobID); err == nil && validGitSHA(sha) {
		return sha, nil
	}
	h := gitHeaderHash(gitObjBlob, blob.Size)
	if err := s.r.streamBlobChunks(blob, h); err != nil {
		return "", err
	}
	sha := fmt.Sprintf("%x", h.Sum(nil))
	if err := s.write(gitMapBlobSyn, mitBlobID, sha); err != nil {
		return "", err
	}
	if err := s.writeBlobModes(sha, blobModes{Modes: map[string]string{gitModeForPerm(blob.Mode): mitBlobID}}); err != nil {
		return "", err
	}
	return sha, nil
}

// gitTreeSource returns the wire bytes of a tree (raw when pushed,
// synthesized otherwise).
func (s *gitMapStore) treeBytes(sha string) ([]byte, error) {
	if raw, err := s.readRaw(gitRawTree, sha); err == nil {
		return raw, nil
	}
	mitTreeID, err := s.read(gitMapTree, sha)
	if err != nil {
		return nil, fmt.Errorf("unknown git tree %s", shortGitSHA(sha))
	}
	raw, synthSHA, err := s.synthTree(mitTreeID)
	if err != nil {
		return nil, err
	}
	if synthSHA != sha {
		return nil, fmt.Errorf("git tree mapping inconsistency: %s synthesized to %s", shortGitSHA(sha), shortGitSHA(synthSHA))
	}
	return raw, nil
}

// commitParentsAndTree extracts parents and root tree from a commit id
// without materializing anything else.
func (s *gitMapStore) commitParentsAndTree(sha string) (parents []string, tree string, err error) {
	if raw, readErr := s.readRaw(gitRawCommit, sha); readErr == nil {
		commit, parseErr := parseGitCommit(raw)
		if parseErr != nil {
			return nil, "", parseErr
		}
		return commit.Parents, commit.Tree, nil
	}
	snapshotID, err := s.snapshotForCommit(sha)
	if err != nil {
		return nil, "", fmt.Errorf("unknown git commit %s", shortGitSHA(sha))
	}
	manifest, err := s.r.loadManifest(snapshotID)
	if err != nil {
		return nil, "", err
	}
	currentSHA, _ := s.read(gitMapCommitSyn, snapshotID)
	if legacySHA, readErr := s.read(gitMapCommit, snapshotID); readErr == nil &&
		legacySHA == sha && currentSHA != sha {
		rootTree, treeErr := s.r.manifestTreeID(manifest)
		if treeErr != nil {
			return nil, "", treeErr
		}
		treeSHA, treeErr := s.cachedOrSynthTreeSHA(rootTree)
		if treeErr != nil {
			return nil, "", treeErr
		}
		for _, parent := range manifestParents(manifest) {
			parentSHA, parentErr := s.legacyCommitForSnapshot(parent)
			if parentErr != nil {
				return nil, "", parentErr
			}
			parents = append(parents, parentSHA)
		}
		return parents, treeSHA, nil
	}
	treeSHA, err := s.snapshotTreeSHA(snapshotID, manifest)
	if err != nil {
		return nil, "", err
	}
	for _, parent := range manifestParents(manifest) {
		parentSHA, err := s.commitForSnapshot(parent)
		if err != nil {
			return nil, "", err
		}
		parents = append(parents, parentSHA)
	}
	return parents, treeSHA, nil
}

// cachedOrSynthTreeSHA returns the git id of a mit tree without building the
// tree bytes when the cache is warm.
func (s *gitMapStore) cachedOrSynthTreeSHA(mitTreeID string) (string, error) {
	if sha, err := s.read(gitMapTreeSyn, mitTreeID); err == nil && validGitSHA(sha) {
		return sha, nil
	}
	_, sha, err := s.synthTree(mitTreeID)
	return sha, err
}

// treeChildSHAs lists the direct children of a git tree: subtree ids and
// (blob id, mode) pairs, used by closure walks.
func (s *gitMapStore) treeChildSHAs(sha string) (trees []string, blobs []gitTreeEntry, err error) {
	if raw, readErr := s.readRaw(gitRawTree, sha); readErr == nil {
		entries, parseErr := parseGitTree(raw)
		if parseErr != nil {
			return nil, nil, parseErr
		}
		for _, entry := range entries {
			if entry.isTree() {
				trees = append(trees, entry.SHA)
			} else {
				blobs = append(blobs, entry)
			}
		}
		return trees, blobs, nil
	}
	mitTreeID, err := s.read(gitMapTree, sha)
	if err != nil {
		return nil, nil, fmt.Errorf("unknown git tree %s", shortGitSHA(sha))
	}
	tree, err := s.r.loadTree(mitTreeID)
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range tree.Entries {
		if entry.Type == "tree" {
			childSHA, err := s.cachedOrSynthTreeSHA(entry.ID)
			if err != nil {
				return nil, nil, err
			}
			trees = append(trees, childSHA)
			continue
		}
		blob, err := s.r.loadBlob(entry.ID)
		if err != nil {
			return nil, nil, err
		}
		blobSHA, err := s.synthBlobSHA(entry.ID, blob)
		if err != nil {
			return nil, nil, err
		}
		blobs = append(blobs, gitTreeEntry{Mode: gitModeForPerm(blob.Mode), Name: entry.Name, SHA: blobSHA})
	}
	return trees, blobs, nil
}

// blobForGitSHA loads the mit blob backing a git blob id.
func (s *gitMapStore) blobForGitSHA(sha string) (Blob, error) {
	mitID, err := s.mitBlobForGit(sha, "")
	if err != nil {
		return Blob{}, err
	}
	return s.r.loadBlob(mitID)
}
