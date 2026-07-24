package repo

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hj/mit/internal/chunker"
)

// Git smart HTTP protocol v0 (Documentation/technical/http-protocol.txt).
// Standard git clients can clone, fetch, and push directly against mit serve:
//
//	GET  <any>/info/refs?service=git-upload-pack   ref advertisement
//	POST <any>/git-upload-pack                     want/have negotiation + pack
//	GET  <any>/info/refs?service=git-receive-pack  ref advertisement
//	POST <any>/git-receive-pack                    commands + pack
//
// Git object ids (SHA-1) are bridged to mit snapshots/trees/blobs through the
// deterministic synthesis and the persisted mapping in gitmap.go. Chunk ids
// keep using the repository hash (BLAKE3 or SHA-256); the LFS layer keeps its
// SHA-256 oids; the git wire layer never exposes either directly.
const (
	gitServiceUpload  = "git-upload-pack"
	gitServiceReceive = "git-receive-pack"
)

// handleGitWire dispatches the git smart HTTP endpoints. It is registered as
// the catch-all so repositories can be cloned from any path prefix
// (http://host:port/repo works for any mount point).
func (r *Repository) handleGitWire(w http.ResponseWriter, request *http.Request) {
	path := request.URL.Path
	switch {
	case strings.HasSuffix(path, "/info/lfs/objects/batch"):
		r.handleLFSBatch(w, request)
	case strings.Contains(path, "/info/lfs/objects/"):
		r.handleLFSObject(w, request)
	case strings.HasSuffix(path, "/info/refs") && request.Method == http.MethodGet:
		r.handleGitInfoRefs(w, request)
	case strings.HasSuffix(path, "/git-upload-pack") && request.Method == http.MethodPost:
		r.handleGitUploadPack(w, request)
	case strings.HasSuffix(path, "/git-receive-pack") && request.Method == http.MethodPost:
		r.handleGitReceivePack(w, request)
	case strings.HasSuffix(path, "/info/refs"),
		strings.HasSuffix(path, "/git-upload-pack"),
		strings.HasSuffix(path, "/git-receive-pack"):
		writeHTTPError(w, http.StatusMethodNotAllowed, "method not allowed")
	default:
		writeHTTPError(w, http.StatusNotFound, "not found")
	}
}

// --- ref advertisement ---

type gitRefLine struct {
	name string
	sha  string
}

// gitAdvertisedRefs lists HEAD, branches, and tags as git commit ids,
// synthesizing (and caching) mappings on the fly.
func (r *Repository) gitAdvertisedRefs() ([]gitRefLine, string, error) {
	maps := r.gitmaps()
	var refs []gitRefLine
	var symref string
	head, err := r.Head()
	if err != nil {
		return nil, "", err
	}
	if head.ID != "" {
		sha, err := maps.commitForSnapshot(head.ID)
		if err != nil {
			return nil, "", err
		}
		refs = append(refs, gitRefLine{name: "HEAD", sha: sha})
		if head.Branch != "" {
			symref = "refs/heads/" + head.Branch
		}
	}
	for _, kind := range []struct {
		dir    string
		prefix string
	}{
		{"heads", "refs/heads/"},
		{"tags", "refs/tags/"},
	} {
		names, err := r.listRefs(kind.dir)
		if err != nil {
			return nil, "", err
		}
		for _, name := range names {
			id, err := r.readRef(kind.dir, name)
			if err != nil {
				return nil, "", err
			}
			sha, err := maps.commitForSnapshot(id)
			if err != nil {
				return nil, "", err
			}
			refs = append(refs, gitRefLine{name: kind.prefix + name, sha: sha})
		}
	}
	return refs, symref, nil
}

func gitWireCapabilities(service, symref string) string {
	var caps []string
	switch service {
	case gitServiceUpload:
		caps = []string{"side-band", "side-band-64k", "ofs-delta", "object-format=sha1", "agent=mit/2"}
	case gitServiceReceive:
		caps = []string{"report-status", "delete-refs", "side-band-64k", "ofs-delta", "no-thin", "object-format=sha1", "agent=mit/2"}
	}
	if symref != "" {
		caps = append(caps, "symref=HEAD:"+symref)
	}
	return strings.Join(caps, " ")
}

func (r *Repository) writeRefAdvertisement(w io.Writer, service string) error {
	refs, symref, err := r.gitAdvertisedRefs()
	if err != nil {
		return err
	}
	caps := gitWireCapabilities(service, symref)
	pkt := newPktWriter(w)
	if len(refs) == 0 {
		if err := pkt.writeString(gitNullSHA + " capabilities^{}\x00" + caps + "\n"); err != nil {
			return err
		}
		return pkt.writeFlush()
	}
	for i, ref := range refs {
		line := ref.sha + " " + ref.name
		if i == 0 {
			line += "\x00" + caps
		}
		if err := pkt.writeString(line + "\n"); err != nil {
			return err
		}
	}
	return pkt.writeFlush()
}

func (r *Repository) handleGitInfoRefs(w http.ResponseWriter, request *http.Request) {
	service := request.URL.Query().Get("service")
	if service != gitServiceUpload && service != gitServiceReceive {
		writeHTTPError(w, http.StatusBadRequest, "the git dumb protocol is not supported; use smart HTTP")
		return
	}
	w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
	w.Header().Set("Cache-Control", "no-cache")
	pkt := newPktWriter(w)
	if err := pkt.writeString("# service=" + service + "\n"); err != nil {
		return
	}
	if err := pkt.writeFlush(); err != nil {
		return
	}
	_ = r.writeRefAdvertisement(w, service)
}

// --- upload-pack (clone/fetch) ---

type gitWantSet struct {
	wants []string
	haves map[string]bool
	caps  map[string]bool
}

func parseUploadPackRequest(body io.Reader) (gitWantSet, error) {
	var set gitWantSet
	set.haves = make(map[string]bool)
	set.caps = make(map[string]bool)
	pkt := newPktReader(io.LimitReader(body, 64<<20))
	for {
		line, err := pkt.readPacket()
		if errors.Is(err, pktFlush) {
			break
		}
		if err != nil {
			return set, fmt.Errorf("read wants: %w", err)
		}
		text := strings.TrimSuffix(string(line), "\n")
		switch {
		case strings.HasPrefix(text, "want "):
			rest := strings.TrimPrefix(text, "want ")
			sha, capText, _ := strings.Cut(rest, " ")
			if !validGitSHA(sha) {
				return set, fmt.Errorf("invalid want line %q", text)
			}
			set.wants = append(set.wants, sha)
			for _, cap := range strings.Fields(capText) {
				set.caps[strings.ToLower(cap)] = true
			}
		case strings.HasPrefix(text, "deepen"), strings.HasPrefix(text, "filter"),
			strings.HasPrefix(text, "shallow "), strings.HasPrefix(text, "deepen-"):
			return set, errors.New("shallow and partial clones are not supported")
		default:
			return set, fmt.Errorf("unexpected upload-pack line %q", text)
		}
	}
	for {
		line, err := pkt.readPacket()
		if errors.Is(err, pktFlush) {
			continue
		}
		if err != nil {
			return set, fmt.Errorf("read haves: %w", err)
		}
		text := strings.TrimSuffix(string(line), "\n")
		if text == "done" {
			return set, nil
		}
		if strings.HasPrefix(text, "have ") && validGitSHA(strings.TrimPrefix(text, "have ")) {
			set.haves[strings.TrimPrefix(text, "have ")] = true
			continue
		}
		return set, fmt.Errorf("unexpected negotiation line %q", text)
	}
}

// gitClosure computes the object list for a pack: everything reachable from
// wants that is not reachable from haves.
func (r *Repository) gitClosure(wants []string, haves map[string]bool) ([]gitPackObject, error) {
	maps := r.gitmaps()
	type commitInfo struct {
		parents []string
		tree    string
	}
	infoCache := make(map[string]commitInfo)
	infoOf := func(sha string) (commitInfo, error) {
		if info, ok := infoCache[sha]; ok {
			return info, nil
		}
		parents, tree, err := maps.commitParentsAndTree(sha)
		if err != nil {
			return commitInfo{}, err
		}
		info := commitInfo{parents: parents, tree: tree}
		infoCache[sha] = info
		return info, nil
	}

	// Commit closure from the wants.
	var commitOrder []string
	commitSet := make(map[string]bool)
	stack := append([]string(nil), wants...)
	for len(stack) > 0 {
		sha := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if commitSet[sha] || haves[sha] {
			continue
		}
		info, err := infoOf(sha)
		if err != nil {
			return nil, fmt.Errorf("want %s: %w", shortGitSHA(sha), err)
		}
		commitSet[sha] = true
		commitOrder = append(commitOrder, sha)
		stack = append(stack, info.parents...)
	}

	// Objects the client already has (via its haves) are excluded from the
	// pack; unknown haves are ignored, which just means a larger pack.
	excludeTrees := make(map[string]bool)
	excludeBlobs := make(map[string]bool)
	haveCommits := make(map[string]bool)
	haveStack := make([]string, 0, len(haves))
	for sha := range haves {
		haveStack = append(haveStack, sha)
	}
	for len(haveStack) > 0 {
		sha := haveStack[len(haveStack)-1]
		haveStack = haveStack[:len(haveStack)-1]
		if haveCommits[sha] || commitSet[sha] {
			continue
		}
		info, err := infoOf(sha)
		if err != nil {
			continue // unknown have; the client may hold objects we never served
		}
		haveCommits[sha] = true
		haveStack = append(haveStack, info.parents...)
	}
	var walkExclude func(treeSHA string) error
	walkExclude = func(treeSHA string) error {
		if excludeTrees[treeSHA] {
			return nil
		}
		excludeTrees[treeSHA] = true
		trees, blobs, err := maps.treeChildSHAs(treeSHA)
		if err != nil {
			return err
		}
		for _, blob := range blobs {
			excludeBlobs[blob.SHA] = true
		}
		for _, child := range trees {
			if err := walkExclude(child); err != nil {
				return err
			}
		}
		return nil
	}
	for sha := range haveCommits {
		info, err := infoOf(sha)
		if err != nil {
			continue
		}
		if err := walkExclude(info.tree); err != nil {
			return nil, err
		}
	}

	// Trees and blobs reachable from the wanted commits.
	var treeOrder, blobOrder []string
	treeSet := make(map[string]bool)
	blobSet := make(map[string]bool)
	var walkTree func(treeSHA string) error
	walkTree = func(treeSHA string) error {
		if treeSet[treeSHA] || excludeTrees[treeSHA] {
			return nil
		}
		treeSet[treeSHA] = true
		treeOrder = append(treeOrder, treeSHA)
		trees, blobs, err := maps.treeChildSHAs(treeSHA)
		if err != nil {
			return err
		}
		for _, blob := range blobs {
			if !blobSet[blob.SHA] && !excludeBlobs[blob.SHA] {
				blobSet[blob.SHA] = true
				blobOrder = append(blobOrder, blob.SHA)
			}
		}
		for _, child := range trees {
			if err := walkTree(child); err != nil {
				return err
			}
		}
		return nil
	}
	for _, sha := range commitOrder {
		info := infoCache[sha]
		if err := walkTree(info.tree); err != nil {
			return nil, err
		}
	}

	objects := make([]gitPackObject, 0, len(commitOrder)+len(treeOrder)+len(blobOrder))
	for _, sha := range commitOrder {
		raw, err := maps.commitBytes(sha)
		if err != nil {
			return nil, err
		}
		objects = append(objects, gitPackObject{
			SHA: sha, Type: gitObjCommit, Size: int64(len(raw)),
			Open: memOpener(raw),
		})
	}
	for _, sha := range treeOrder {
		raw, err := maps.treeBytes(sha)
		if err != nil {
			return nil, err
		}
		objects = append(objects, gitPackObject{
			SHA: sha, Type: gitObjTree, Size: int64(len(raw)),
			Open: memOpener(raw),
		})
	}
	for _, sha := range blobOrder {
		if raw, err := maps.readRaw(gitRawBlob, sha); err == nil {
			objects = append(objects, gitPackObject{
				SHA: sha, Type: gitObjBlob, Size: int64(len(raw)),
				Open: memOpener(raw),
			})
			continue
		}
		blob, err := maps.blobForGitSHA(sha)
		if err != nil {
			return nil, fmt.Errorf("blob %s: %w", shortGitSHA(sha), err)
		}
		objects = append(objects, gitPackObject{
			SHA: sha, Type: gitObjBlob, Size: blob.Size,
			Open: func() (io.ReadCloser, error) { return r.openBlobStream(blob), nil },
		})
	}
	return objects, nil
}

func memOpener(raw []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}
}

// bandChannelWriter adapts a side-band channel to io.Writer.
type bandChannelWriter struct {
	band    *sidebandWriter
	channel byte
}

func (b bandChannelWriter) Write(p []byte) (int, error) {
	if err := b.band.writeBand(b.channel, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (r *Repository) handleGitUploadPack(w http.ResponseWriter, request *http.Request) {
	set, err := parseUploadPackRequest(request.Body)
	if err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(set.wants) == 0 {
		writeHTTPError(w, http.StatusBadRequest, "upload-pack request has no wants")
		return
	}
	if len(set.wants) > 1024 {
		writeHTTPError(w, http.StatusBadRequest, "too many wants")
		return
	}
	objects, err := r.gitClosure(set.wants, set.haves)
	if err != nil {
		writeHTTPError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	sideband := set.caps["side-band-64k"] || set.caps["side-band"]
	w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	w.Header().Set("Cache-Control", "no-cache")
	pkt := newPktWriter(w)
	if err := pkt.writeString("NAK\n"); err != nil {
		return
	}
	band := newSidebandWriter(w, sideband)
	_ = band.progress("Counting objects: %d, done.", len(objects))
	packOut := io.Writer(w)
	if sideband {
		packOut = bufio.NewWriterSize(bandChannelWriter{band: band, channel: sidebandData}, 32<<10)
	}
	if err := writeGitPack(packOut, objects); err != nil {
		// The response headers are already committed; report on the error
		// band (or drop the connection) so the client aborts the pack.
		_ = band.writeBand(sidebandError, []byte("pack generation failed: "+err.Error()+"\n"))
		return
	}
	if buffered, ok := packOut.(*bufio.Writer); ok {
		if err := buffered.Flush(); err != nil {
			return
		}
	}
	if sideband {
		_ = pkt.writeFlush()
	}
}

// --- receive-pack (push) ---

type gitRefCommand struct {
	old string
	new string
	ref string
}

func parseReceivePackCommands(pkt *pktReader) ([]gitRefCommand, map[string]bool, error) {
	var commands []gitRefCommand
	caps := make(map[string]bool)
	for {
		line, err := pkt.readPacket()
		if errors.Is(err, pktFlush) {
			return commands, caps, nil
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read commands: %w", err)
		}
		text := string(line)
		if len(commands) == 0 {
			if head, capText, found := strings.Cut(text, "\x00"); found {
				text = head
				for _, cap := range strings.Fields(capText) {
					caps[strings.ToLower(cap)] = true
				}
			}
		}
		fields := strings.Split(strings.TrimSuffix(text, "\n"), " ")
		if len(fields) != 3 {
			return nil, nil, fmt.Errorf("malformed ref command %q", text)
		}
		command := gitRefCommand{old: fields[0], new: fields[1], ref: fields[2]}
		if !validGitSHA(command.old) || !validGitSHA(command.new) {
			return nil, nil, fmt.Errorf("invalid object id in ref command %q", command.ref)
		}
		if command.old == command.new {
			return nil, nil, fmt.Errorf("ref command %q has identical old and new values", command.ref)
		}
		commands = append(commands, command)
	}
}

// gitReceiveSession carries the per-push state: resolved pack objects plus
// the blob/tree/commit mappings built while importing.
type gitReceiveSession struct {
	r    *Repository
	maps *gitMapStore
	pack map[string]*gitPackEntry

	blobByKey map[string]string // git blob sha + mode -> mit blob id
	treeBySHA map[string]string // git tree sha -> mit tree id
	sizeBySHA map[string]int64
	snapBySHA map[string]string // git commit sha -> mit snapshot id
}

func newGitReceiveSession(r *Repository, pack []*gitPackEntry) *gitReceiveSession {
	session := &gitReceiveSession{
		r:         r,
		maps:      r.gitmaps(),
		pack:      make(map[string]*gitPackEntry, len(pack)),
		blobByKey: make(map[string]string),
		treeBySHA: make(map[string]string),
		sizeBySHA: make(map[string]int64),
		snapBySHA: make(map[string]string),
	}
	for _, entry := range pack {
		if _, clash := session.pack[entry.SHA]; clash {
			continue // duplicate object ids in one pack; first wins
		}
		session.pack[entry.SHA] = entry
	}
	return session
}

// ensureBlob returns the mit blob id for a git blob, importing (chunking and
// storing) the content when it is new.
func (s *gitReceiveSession) ensureBlob(sha, mode, path string) (string, error) {
	key := sha + " " + mode
	if id, ok := s.blobByKey[key]; ok {
		return id, nil
	}
	modes, err := s.maps.readBlobModes(sha)
	if err == nil {
		if id, ok := modes.Modes[mode]; ok {
			s.blobByKey[key] = id
			return id, nil
		}
		for _, id := range modes.Modes {
			// The content is already chunked under another mode; clone the
			// chunk list with the requested mode instead of re-chunking.
			blob, loadErr := s.r.loadBlob(id)
			if loadErr != nil {
				return "", loadErr
			}
			perm, permErr := permForGitMode(mode)
			if permErr != nil {
				return "", permErr
			}
			blob.Mode = perm
			newID, writeErr := s.r.writeBlob(blob)
			if writeErr != nil {
				return "", writeErr
			}
			if err := s.maps.writeBlobModes(sha, blobModes{Modes: map[string]string{mode: newID}}); err != nil {
				return "", err
			}
			if err := s.maps.write(gitMapBlobSyn, newID, sha); err != nil {
				return "", err
			}
			s.blobByKey[key] = newID
			return newID, nil
		}
	}
	entry, ok := s.pack[sha]
	if !ok {
		if raw, rawErr := s.maps.readRaw(gitRawBlob, sha); rawErr == nil {
			entry = &gitPackEntry{
				SHA: sha, Type: gitObjBlob, Size: int64(len(raw)),
				spool: &gitSpool{mem: raw, size: int64(len(raw))},
			}
			ok = true
		}
	}
	if !ok || entry.Type != gitObjBlob {
		return "", fmt.Errorf("git blob %s (%s) is missing from the pack", shortGitSHA(sha), path)
	}
	perm, err := permForGitMode(mode)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	var blob Blob
	if entry.Size <= lfsPointerMaxBytes {
		raw, readErr := entry.spool.readAll()
		if readErr != nil {
			return "", fmt.Errorf("%s: %w", path, readErr)
		}
		var pointer bool
		blob, pointer, err = s.r.blobForLFSPointer(raw, perm)
		if err != nil {
			return "", fmt.Errorf("%s: %w", path, err)
		}
		if pointer {
			if err := s.maps.writeRaw(gitRawBlob, sha, raw); err != nil {
				return "", err
			}
		} else {
			blob, err = s.ingestBlob(entry, path, perm)
		}
	} else {
		blob, err = s.ingestBlob(entry, path, perm)
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	id, err := s.r.writeBlob(blob)
	if err != nil {
		return "", err
	}
	if err := s.maps.writeBlobModes(sha, blobModes{Modes: map[string]string{mode: id}}); err != nil {
		return "", err
	}
	if err := s.maps.write(gitMapBlobSyn, id, sha); err != nil {
		return "", err
	}
	s.blobByKey[key] = id
	return id, nil
}

// ingestBlob chunks pack blob content into the CDC object store.
func (s *gitReceiveSession) ingestBlob(entry *gitPackEntry, path string, perm uint32) (Blob, error) {
	content, err := entry.Open()
	if err != nil {
		return Blob{}, err
	}
	defer content.Close()
	splitter, err := chunker.New(content, chunker.Config{})
	if err != nil {
		return Blob{}, err
	}
	blob := Blob{Version: blobVersion, Mode: perm, Size: entry.Size}
	fileHash := s.r.newHasher()
	compress := !alreadyCompressed[strings.ToLower(filepath.Ext(path))]
	for {
		chunk, err := splitter.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Blob{}, err
		}
		_, _ = fileHash.Write(chunk)
		id, _, _, err := s.r.putObject(chunk, compress)
		if err != nil {
			return Blob{}, err
		}
		blob.Chunks = append(blob.Chunks, ChunkRef{ID: id, Size: len(chunk)})
	}
	blob.SHA256 = fmt.Sprintf("%x", fileHash.Sum(nil))
	return blob, nil
}

// buildTree returns the mit tree id (and logical size) for a git tree,
// constructing mit trees from pushed raw trees or resolving known mappings.
func (s *gitReceiveSession) buildTree(sha, prefix string) (string, int64, error) {
	if id, ok := s.treeBySHA[sha]; ok {
		return id, s.sizeBySHA[sha], nil
	}
	if mitID, err := s.maps.read(gitMapTree, sha); err == nil && validHash(mitID) {
		size, err := s.r.mitTreeLogicalSize(mitID)
		if err != nil {
			return "", 0, err
		}
		s.treeBySHA[sha] = mitID
		s.sizeBySHA[sha] = size
		return mitID, size, nil
	}
	var raw []byte
	if entry, ok := s.pack[sha]; ok {
		if entry.Type != gitObjTree {
			return "", 0, fmt.Errorf("git object %s is not a tree", shortGitSHA(sha))
		}
		content, err := entry.spool.readAll()
		if err != nil {
			return "", 0, err
		}
		raw = content
	} else if stored, err := s.maps.readRaw(gitRawTree, sha); err == nil {
		raw = stored
	} else {
		return "", 0, fmt.Errorf("git tree %s is missing from the pack", shortGitSHA(sha))
	}
	entries, err := parseGitTree(raw)
	if err != nil {
		return "", 0, fmt.Errorf("git tree %s: %w", shortGitSHA(sha), err)
	}
	mitEntries := make([]TreeEntry, 0, len(entries))
	var size int64
	for _, entry := range entries {
		if err := validateTreeEntryName(entry.Name); err != nil {
			return "", 0, err
		}
		path := prefix + entry.Name
		if entry.isTree() {
			childID, childSize, err := s.buildTree(entry.SHA, path+"/")
			if err != nil {
				return "", 0, err
			}
			mitEntries = append(mitEntries, TreeEntry{Name: entry.Name, Type: "tree", ID: childID})
			size += childSize
			continue
		}
		switch entry.Mode {
		case "120000":
			return "", 0, fmt.Errorf("symbolic links are not supported: %s", path)
		case "160000":
			return "", 0, fmt.Errorf("git submodules are not supported: %s", path)
		}
		blobID, err := s.ensureBlob(entry.SHA, entry.Mode, path)
		if err != nil {
			return "", 0, err
		}
		blob, err := s.r.loadBlob(blobID)
		if err != nil {
			return "", 0, err
		}
		mitEntries = append(mitEntries, TreeEntry{Name: entry.Name, Type: "blob", ID: blobID})
		size += blob.Size
	}
	// Git tree entry order follows its own sort rule; mit trees are strictly
	// name-sorted, which validateTreeEntries enforces.
	sortTreeEntries(mitEntries)
	mitID, err := s.r.writeTree(Tree{Version: treeVersion, Entries: mitEntries})
	if err != nil {
		return "", 0, err
	}
	if err := s.maps.write(gitMapTree, sha, mitID); err != nil {
		return "", 0, err
	}
	if err := s.maps.writeRaw(gitRawTree, sha, raw); err != nil {
		return "", 0, err
	}
	s.treeBySHA[sha] = mitID
	s.sizeBySHA[sha] = size
	return mitID, size, nil
}

func sortTreeEntries(entries []TreeEntry) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0 && entries[j-1].Name > entries[j].Name; j-- {
			entries[j-1], entries[j] = entries[j], entries[j-1]
		}
	}
}

// commitSnapshot returns the mit snapshot id for a git commit, importing the
// commit (and, recursively, its parents) when it is new.
func (s *gitReceiveSession) commitSnapshot(sha string) (string, error) {
	if id, ok := s.snapBySHA[sha]; ok {
		return id, nil
	}
	if snapshotID, err := s.maps.snapshotForCommit(sha); err == nil && validHash(snapshotID) {
		if _, err := s.r.loadManifest(snapshotID); err == nil {
			s.snapBySHA[sha] = snapshotID
			return snapshotID, nil
		}
	}
	entry, ok := s.pack[sha]
	if !ok || entry.Type != gitObjCommit {
		return "", fmt.Errorf("git commit %s is missing from the pack", shortGitSHA(sha))
	}
	raw, err := entry.spool.readAll()
	if err != nil {
		return "", err
	}
	commit, err := parseGitCommit(raw)
	if err != nil {
		return "", fmt.Errorf("git commit %s: %w", shortGitSHA(sha), err)
	}
	rootTree, logicalSize, err := s.buildTree(commit.Tree, "")
	if err != nil {
		return "", fmt.Errorf("git commit %s: %w", shortGitSHA(sha), err)
	}
	manifest := Manifest{
		Version:     manifestVersionTree,
		Tree:        rootTree,
		CreatedAt:   time.Unix(commit.Committer.When, 0).UTC(),
		Message:     strings.TrimSuffix(commit.Message, "\n"),
		LogicalSize: logicalSize,
	}
	for i, parent := range commit.Parents {
		parentSnap, err := s.commitSnapshot(parent)
		if err != nil {
			return "", fmt.Errorf("git commit %s: %w", shortGitSHA(sha), err)
		}
		if i == 0 {
			manifest.Parent = parentSnap
		} else {
			manifest.MergeParents = append(manifest.MergeParents, parentSnap)
		}
	}
	manifest.ID = s.r.manifestID(manifest)
	if err := s.r.writeManifest(manifest); err != nil {
		return "", err
	}
	if err := s.maps.write(gitMapSnap, sha, manifest.ID); err != nil {
		return "", err
	}
	if err := s.maps.write(gitMapCommit, manifest.ID, sha); err != nil {
		return "", err
	}
	if err := s.maps.writeRaw(gitRawCommit, sha, raw); err != nil {
		return "", err
	}
	s.snapBySHA[sha] = manifest.ID
	return manifest.ID, nil
}

// mitTreeLogicalSize sums blob sizes under a mit tree.
func (r *Repository) mitTreeLogicalSize(rootID string) (int64, error) {
	var total int64
	seen := make(map[string]bool)
	var walk func(id string) error
	walk = func(id string) error {
		if seen[id] {
			return nil
		}
		seen[id] = true
		tree, err := r.loadTree(id)
		if err != nil {
			return err
		}
		for _, entry := range tree.Entries {
			if entry.Type == "tree" {
				if err := walk(entry.ID); err != nil {
					return err
				}
				continue
			}
			blob, err := r.loadBlob(entry.ID)
			if err != nil {
				return err
			}
			total += blob.Size
		}
		return nil
	}
	if err := walk(rootID); err != nil {
		return 0, err
	}
	return total, nil
}

// applyRefCommand validates and applies one ref update; it returns the error
// to report on the "ng" line, or nil for "ok".
func (r *Repository) applyRefCommand(session *gitReceiveSession, command gitRefCommand) error {
	var kind, name string
	switch {
	case strings.HasPrefix(command.ref, "refs/heads/"):
		kind, name = "heads", strings.TrimPrefix(command.ref, "refs/heads/")
	case strings.HasPrefix(command.ref, "refs/tags/"):
		kind, name = "tags", strings.TrimPrefix(command.ref, "refs/tags/")
	default:
		return fmt.Errorf("ref %q is not under refs/heads or refs/tags", command.ref)
	}
	if err := validateRefName(name); err != nil {
		return err
	}
	current, err := r.readRef(kind, name)
	if errors.Is(err, fs.ErrNotExist) {
		current = ""
	} else if err != nil {
		return err
	}
	currentGitSHA := gitNullSHA
	if current != "" {
		currentGitSHA, err = session.maps.commitForSnapshot(current)
		if err != nil {
			return err
		}
	}
	if command.old != currentGitSHA {
		return fmt.Errorf("stale info: expected %s, found %s", shortGitSHA(command.old), shortGitSHA(currentGitSHA))
	}
	path := filepath.Join(r.MetaDir, "refs", kind, filepath.FromSlash(name))
	if command.new == gitNullSHA {
		head, headErr := r.Head()
		if headErr == nil && kind == "heads" && head.Branch == name {
			return errors.New("deletion of the current branch is denied")
		}
		if err := os.Remove(path); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return errors.New("reference does not exist")
			}
			return err
		}
		removeEmptyParents(filepath.Dir(path), filepath.Join(r.MetaDir, "refs", kind))
		return nil
	}
	snapshotID, err := session.commitSnapshot(command.new)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicReplace(path, []byte(snapshotID+"\n"), 0o644)
}

func (r *Repository) handleGitReceivePack(w http.ResponseWriter, request *http.Request) {
	buffered := bufio.NewReader(request.Body)
	pkt := &pktReader{r: buffered}
	commands, caps, err := parseReceivePackCommands(pkt)
	if err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(commands) == 0 {
		// A flush-only request is a client probe (git sends one before
		// large pushes); the command list carries no capabilities, so
		// there is no report to send — git's own server exits silently.
		w.WriteHeader(http.StatusOK)
		return
	}
	reportStatus := caps["report-status"]
	sideband := caps["side-band-64k"]

	respond := func(unpackErr error, results []error) {
		if !reportStatus {
			return
		}
		w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		w.Header().Set("Cache-Control", "no-cache")
		// The report itself is pkt-line framed (the client parses it with a
		// packet reader after demultiplexing), matching git's report() in
		// builtin/receive-pack.c. With side-band-64k the framed report is
		// wrapped inside band-1 packets, followed by an outer flush packet
		// that terminates the client's demultiplexer.
		var report bytes.Buffer
		pkt := newPktWriter(&report)
		if unpackErr != nil {
			_ = pkt.writeString("unpack " + unpackErr.Error() + "\n")
		} else {
			_ = pkt.writeString("unpack ok\n")
			for i, result := range results {
				if result == nil {
					_ = pkt.writeString("ok " + commands[i].ref + "\n")
				} else {
					_ = pkt.writeString("ng " + commands[i].ref + " " + result.Error() + "\n")
				}
			}
		}
		_ = pkt.writeFlush()
		if sideband {
			band := newSidebandWriter(w, true)
			_ = band.writeBand(sidebandData, report.Bytes())
		} else {
			_, _ = w.Write(report.Bytes())
		}
		_ = newPktWriter(w).writeFlush()
	}

	// The pack (if any) starts right after the flush packet.
	var pack []*gitPackEntry
	peek, err := buffered.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		writeHTTPError(w, http.StatusBadRequest, "read pack: "+err.Error())
		return
	}
	needsPack := false
	for _, command := range commands {
		if command.new != gitNullSHA {
			needsPack = true
		}
	}
	if err == nil && string(peek) == "PACK" {
		lock, lockErr := r.lock("git receive-pack")
		if lockErr != nil {
			writeHTTPError(w, http.StatusConflict, lockErr.Error())
			return
		}
		pack, err = gitReadPack(buffered, filepath.Join(r.MetaDir, "git", gitTmp))
		lock.Release()
		if err != nil {
			respond(err, nil)
			return
		}
	} else if needsPack {
		// A push creating or updating refs usually carries a pack, but it is
		// legal to omit it when the server already has every object.
		pack = nil
	}
	for _, entry := range pack {
		if entry.Type == gitObjTag {
			respond(errors.New("annotated tags are not supported; push lightweight tags"), nil)
			return
		}
	}

	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	lock, err := r.lock("git receive-pack refs")
	if err != nil {
		writeHTTPError(w, http.StatusConflict, err.Error())
		return
	}
	defer lock.Release()

	session := newGitReceiveSession(r, pack)
	// Import every pushed commit before touching refs, so a malformed push
	// fails as "unpack" instead of leaving half-updated references.
	for _, entry := range pack {
		if entry.Type != gitObjCommit {
			continue
		}
		if _, err := session.commitSnapshot(entry.SHA); err != nil {
			respond(err, nil)
			return
		}
	}
	results := make([]error, len(commands))
	for i, command := range commands {
		results[i] = r.applyRefCommand(session, command)
	}
	respond(nil, results)
}
