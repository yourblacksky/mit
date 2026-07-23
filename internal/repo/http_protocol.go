package repo

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const ProtocolVersion = 1

type ServerOptions struct {
	Token string
}

type protocolInfo struct {
	Version       int    `json:"version"`
	DefaultBranch string `json:"default_branch"`
	Head          string `json:"head,omitempty"`
	// Hash is the content-addressing hash algorithm of the repository
	// ("blake3" or "sha256"). Clients must not mix algorithms.
	Hash string `json:"hash,omitempty"`
}

type objectBatchRequest struct {
	Objects []string `json:"objects"`
}

type objectBatchResponse struct {
	Missing []string `json:"missing"`
}

type refUpdateRequest struct {
	Old   string `json:"old,omitempty"`
	New   string `json:"new"`
	Force bool   `json:"force,omitempty"`
}

type refResponse struct {
	ID string `json:"id"`
}

// HTTPHandler serves both the native incremental protocol and the Git LFS
// compatibility API for one repository.
func (r *Repository) HTTPHandler(options ServerOptions) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/mit/v1/info", r.handleProtocolInfo)
	mux.HandleFunc("/mit/v1/objects/batch", r.handleObjectBatch)
	mux.HandleFunc("/mit/v1/objects/", r.handleProtocolObject)
	mux.HandleFunc("/mit/v1/snapshots/", r.handleProtocolSnapshot)
	mux.HandleFunc("/mit/v1/trees/", r.handleProtocolTree)
	mux.HandleFunc("/mit/v1/blobs/", r.handleProtocolBlob)
	mux.HandleFunc("/mit/v1/refs/heads/", r.handleProtocolRef)
	r.registerLFSHandlers(mux)
	mux.HandleFunc("/", r.handleGitWire)
	if options.Token == "" {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if !bearerOrBasicTokenOK(request.Header.Get("Authorization"), options.Token) {
			// Offer both schemes: native mit clients send Bearer; git
			// clients typically send Basic (token as the password) after a
			// Basic challenge, or an explicit Bearer extraHeader.
			w.Header().Add("WWW-Authenticate", `Bearer realm="mit"`)
			w.Header().Add("WWW-Authenticate", `Basic realm="mit"`)
			writeHTTPError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		mux.ServeHTTP(w, request)
	})
}

// bearerOrBasicTokenOK accepts "Bearer <token>" or HTTP Basic credentials
// whose password is the token (any username, e.g. http://mit:<token>@host).
func bearerOrBasicTokenOK(auth, token string) bool {
	if strings.HasPrefix(auth, "Bearer ") {
		return subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(auth, "Bearer ")), []byte(token)) == 1
	}
	if strings.HasPrefix(auth, "Basic ") {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(auth, "Basic "))
		if err != nil {
			return false
		}
		_, password, found := strings.Cut(string(decoded), ":")
		return found && subtle.ConstantTimeCompare([]byte(password), []byte(token)) == 1
	}
	return false
}

func (r *Repository) handleProtocolInfo(w http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	head, _ := r.Head()
	branch := head.Branch
	if branch == "" {
		branch = "main"
	}
	writeJSON(w, http.StatusOK, protocolInfo{
		Version: ProtocolVersion, DefaultBranch: branch, Head: head.ID, Hash: r.hashAlgo,
	})
}

func (r *Repository) handleObjectBatch(w http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	var input objectBatchRequest
	if err := decodeJSONBody(w, request, &input, 8<<20); err != nil {
		return
	}
	if len(input.Objects) > 100000 {
		writeHTTPError(w, http.StatusBadRequest, "too many objects in one batch")
		return
	}
	response := objectBatchResponse{}
	for _, id := range input.Objects {
		if !validHash(id) {
			writeHTTPError(w, http.StatusBadRequest, "invalid object id")
			return
		}
		if !r.hasObject(id) {
			response.Missing = append(response.Missing, id)
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (r *Repository) handleProtocolObject(w http.ResponseWriter, request *http.Request) {
	id := strings.TrimPrefix(request.URL.Path, "/mit/v1/objects/")
	if !validHash(id) {
		writeHTTPError(w, http.StatusBadRequest, "invalid object id")
		return
	}
	switch request.Method {
	case http.MethodGet:
		raw, err := r.rawObject(id)
		if errors.Is(err, fs.ErrNotExist) {
			writeHTTPError(w, http.StatusNotFound, "object not found")
			return
		}
		if err != nil {
			writeHTTPError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/vnd.mit.object")
		w.Header().Set("ETag", `"`+id+`"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	case http.MethodPut:
		raw, err := io.ReadAll(http.MaxBytesReader(w, request.Body, 4<<20))
		if err != nil {
			writeHTTPError(w, http.StatusRequestEntityTooLarge, "object is too large")
			return
		}
		r.writeMu.Lock()
		defer r.writeMu.Unlock()
		lock, err := r.lock("http object upload")
		if err != nil {
			writeHTTPError(w, http.StatusConflict, err.Error())
			return
		}
		defer lock.Release()
		created, err := r.storeRawObject(id, raw)
		if err != nil {
			writeHTTPError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if created {
			w.WriteHeader(http.StatusCreated)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		methodNotAllowed(w, http.MethodGet+", "+http.MethodPut)
	}
}

func (r *Repository) handleProtocolSnapshot(w http.ResponseWriter, request *http.Request) {
	id := strings.TrimPrefix(request.URL.Path, "/mit/v1/snapshots/")
	if !validHash(id) {
		writeHTTPError(w, http.StatusBadRequest, "invalid snapshot id")
		return
	}
	switch request.Method {
	case http.MethodGet:
		raw, err := os.ReadFile(r.snapshotPath(id))
		if errors.Is(err, fs.ErrNotExist) {
			writeHTTPError(w, http.StatusNotFound, "snapshot not found")
			return
		}
		if err != nil {
			writeHTTPError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/vnd.mit.snapshot+json")
		_, _ = w.Write(raw)
	case http.MethodPut:
		raw, err := io.ReadAll(http.MaxBytesReader(w, request.Body, 64<<20))
		if err != nil {
			writeHTTPError(w, http.StatusRequestEntityTooLarge, "snapshot is too large")
			return
		}
		r.writeMu.Lock()
		defer r.writeMu.Unlock()
		lock, err := r.lock("http snapshot upload")
		if err != nil {
			writeHTTPError(w, http.StatusConflict, err.Error())
			return
		}
		defer lock.Release()
		created, err := r.storeSnapshot(id, raw)
		if err != nil {
			writeHTTPError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if created {
			w.WriteHeader(http.StatusCreated)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		methodNotAllowed(w, http.MethodGet+", "+http.MethodPut)
	}
}

func (r *Repository) handleProtocolTree(w http.ResponseWriter, request *http.Request) {
	r.handleProtocolMeta(w, request, "/mit/v1/trees/", "application/vnd.mit.tree+json", r.treePath, r.storeTreeRaw)
}

func (r *Repository) handleProtocolBlob(w http.ResponseWriter, request *http.Request) {
	r.handleProtocolMeta(w, request, "/mit/v1/blobs/", "application/vnd.mit.blob+json", r.blobPath, r.storeBlobRaw)
}

// handleProtocolMeta serves the content-addressed tree/blob metadata objects.
func (r *Repository) handleProtocolMeta(w http.ResponseWriter, request *http.Request, prefix, contentType string, pathOf func(string) string, store func(string, []byte) (bool, error)) {
	id := strings.TrimPrefix(request.URL.Path, prefix)
	if !validHash(id) {
		writeHTTPError(w, http.StatusBadRequest, "invalid object id")
		return
	}
	switch request.Method {
	case http.MethodGet:
		raw, err := os.ReadFile(pathOf(id))
		if errors.Is(err, fs.ErrNotExist) {
			writeHTTPError(w, http.StatusNotFound, "object not found")
			return
		}
		if err != nil {
			writeHTTPError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("ETag", `"`+id+`"`)
		_, _ = w.Write(raw)
	case http.MethodPut:
		raw, err := io.ReadAll(http.MaxBytesReader(w, request.Body, 64<<20))
		if err != nil {
			writeHTTPError(w, http.StatusRequestEntityTooLarge, "object is too large")
			return
		}
		r.writeMu.Lock()
		defer r.writeMu.Unlock()
		lock, err := r.lock("http metadata upload")
		if err != nil {
			writeHTTPError(w, http.StatusConflict, err.Error())
			return
		}
		defer lock.Release()
		created, err := store(id, raw)
		if err != nil {
			writeHTTPError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if created {
			w.WriteHeader(http.StatusCreated)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		methodNotAllowed(w, http.MethodGet+", "+http.MethodPut)
	}
}

// storeTreeRaw validates and stores an uploaded tree object.
func (r *Repository) storeTreeRaw(id string, raw []byte) (bool, error) {
	var tree Tree
	if err := json.Unmarshal(raw, &tree); err != nil {
		return false, err
	}
	if tree.Version != treeVersion || r.treeID(tree) != id {
		return false, errors.New("tree checksum or format is invalid")
	}
	if err := validateTreeEntries(tree.Entries); err != nil {
		return false, err
	}
	_, statErr := os.Stat(r.treePath(id))
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return false, statErr
	}
	batch, err := r.newMetaBatch()
	if err != nil {
		return false, err
	}
	if _, err := batch.addTree(tree); err != nil {
		return false, err
	}
	if err := batch.flush(); err != nil {
		return false, err
	}
	return errors.Is(statErr, fs.ErrNotExist), nil
}

// storeBlobRaw validates and stores an uploaded blob object.
func (r *Repository) storeBlobRaw(id string, raw []byte) (bool, error) {
	var blob Blob
	if err := json.Unmarshal(raw, &blob); err != nil {
		return false, err
	}
	if blob.Version != blobVersion || r.blobID(blob) != id {
		return false, errors.New("blob checksum or format is invalid")
	}
	if blob.Size < 0 || !validHash(blob.SHA256) {
		return false, errors.New("blob size or checksum is invalid")
	}
	var size int64
	for _, chunk := range blob.Chunks {
		if !validHash(chunk.ID) || chunk.Size < 0 {
			return false, errors.New("invalid chunk in blob")
		}
		size += int64(chunk.Size)
	}
	if size != blob.Size {
		return false, errors.New("blob size mismatch")
	}
	_, statErr := os.Stat(r.blobPath(id))
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return false, statErr
	}
	batch, err := r.newMetaBatch()
	if err != nil {
		return false, err
	}
	if _, err := batch.addBlob(blob); err != nil {
		return false, err
	}
	if err := batch.flush(); err != nil {
		return false, err
	}
	return errors.Is(statErr, fs.ErrNotExist), nil
}

func (r *Repository) handleProtocolRef(w http.ResponseWriter, request *http.Request) {
	name, err := url.PathUnescape(strings.TrimPrefix(request.URL.Path, "/mit/v1/refs/heads/"))
	if err != nil || validateRefName(name) != nil {
		writeHTTPError(w, http.StatusBadRequest, "invalid branch name")
		return
	}
	switch request.Method {
	case http.MethodGet:
		id, err := r.readRef("heads", name)
		if errors.Is(err, fs.ErrNotExist) {
			writeHTTPError(w, http.StatusNotFound, "branch not found")
			return
		}
		if err != nil {
			writeHTTPError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, refResponse{ID: id})
	case http.MethodPut:
		var update refUpdateRequest
		if err := decodeJSONBody(w, request, &update, 1<<20); err != nil {
			return
		}
		if !validHash(update.New) || (update.Old != "" && !validHash(update.Old)) {
			writeHTTPError(w, http.StatusBadRequest, "invalid commit id")
			return
		}
		if err := r.updateRemoteRef(name, update); err != nil {
			writeHTTPError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, refResponse{ID: update.New})
	default:
		methodNotAllowed(w, http.MethodGet+", "+http.MethodPut)
	}
}

func (r *Repository) hasObject(id string) bool {
	if _, ok := r.packIndex[id]; ok {
		return true
	}
	_, err := os.Stat(r.objectPath(id))
	return err == nil
}

func (r *Repository) storeRawObject(id string, raw []byte) (bool, error) {
	if !validHash(id) {
		return false, errors.New("invalid object id")
	}
	r.codecMu.Lock()
	_, err := decodeObject(id, raw, r.decoder, r.hashAlgo)
	r.codecMu.Unlock()
	if err != nil {
		return false, err
	}
	if r.hasObject(id) {
		return false, nil
	}
	path := r.objectPath(id)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if err := atomicWrite(path, raw, 0o444); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (r *Repository) storeSnapshot(id string, raw []byte) (bool, error) {
	var manifest Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return false, err
	}
	validVersion := manifest.Version == manifestVersionFlat || manifest.Version == manifestVersionTree
	if !validVersion || manifest.ID != id || r.manifestID(manifest) != id {
		return false, errors.New("snapshot checksum or format is invalid")
	}
	if manifest.Version >= manifestVersionTree {
		// The tree/blob closure is fully validated when a branch reference is
		// updated; here we only require a well-formed root reference.
		if !validHash(manifest.Tree) {
			return false, errors.New("snapshot root tree is invalid")
		}
	}
	for _, file := range manifest.Files {
		if _, err := safeJoin(r.Root, file.Path); err != nil {
			return false, err
		}
		var size int64
		for _, chunk := range file.Chunks {
			if !validHash(chunk.ID) || chunk.Size < 0 {
				return false, fmt.Errorf("invalid chunk in %s", file.Path)
			}
			size += int64(chunk.Size)
		}
		if size != file.Size {
			return false, fmt.Errorf("file size mismatch in %s", file.Path)
		}
	}
	path := r.snapshotPath(id)
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err := atomicWrite(path, append([]byte(nil), raw...), 0o444); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (r *Repository) updateRemoteRef(name string, update refUpdateRequest) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	lock, err := r.lock("http ref update")
	if err != nil {
		return err
	}
	defer lock.Release()
	if _, err := r.loadManifest(update.New); err != nil {
		return fmt.Errorf("new commit is unavailable: %w", err)
	}
	current, err := r.readRef("heads", name)
	if errors.Is(err, fs.ErrNotExist) {
		current = ""
	} else if err != nil {
		return err
	}
	if !update.Force && current != update.Old {
		return fmt.Errorf("reference changed: expected %s, found %s", shortHash(update.Old), shortHash(current))
	}
	if !update.Force && current != "" {
		ancestor, err := r.isAncestor(current, update.New)
		if err != nil {
			return err
		}
		if !ancestor {
			return errors.New("non-fast-forward update rejected")
		}
	}
	validationStop := current
	if update.Force {
		validationStop = ""
	}
	if err := r.validateCommitClosure(update.New, validationStop); err != nil {
		return err
	}
	path := filepath.Join(r.MetaDir, "refs", "heads", filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicReplace(path, []byte(update.New+"\n"), 0o644)
}

func (r *Repository) validateCommitClosure(commit, stop string) error {
	state := make(map[string]uint8)
	reachedStop := stop == ""
	var visit func(string) error
	visit = func(commit string) error {
		if commit == "" {
			return nil
		}
		if commit == stop {
			reachedStop = true
			return nil
		}
		if state[commit] == 1 {
			return errors.New("snapshot parent cycle")
		}
		if state[commit] == 2 {
			return nil
		}
		state[commit] = 1
		manifest, err := r.loadManifest(commit)
		if err != nil {
			return fmt.Errorf("missing snapshot %s: %w", commit, err)
		}
		if manifest.Version >= manifestVersionTree {
			if err := r.validateTreeClosure(manifest.Tree); err != nil {
				return fmt.Errorf("snapshot %s: %w", commit, err)
			}
		} else {
			for _, file := range manifest.Files {
				if _, err := safeJoin(r.Root, file.Path); err != nil {
					return err
				}
				var size int64
				for _, chunk := range file.Chunks {
					if !validHash(chunk.ID) || chunk.Size < 0 {
						return fmt.Errorf("invalid chunk in %s", file.Path)
					}
					size += int64(chunk.Size)
					if !r.hasObject(chunk.ID) {
						return fmt.Errorf("object %s referenced by %s is missing", chunk.ID, file.Path)
					}
				}
				if size != file.Size {
					return fmt.Errorf("file size mismatch in %s", file.Path)
				}
			}
		}
		for _, parent := range manifestParents(manifest) {
			if err := visit(parent); err != nil {
				return err
			}
		}
		state[commit] = 2
		return nil
	}
	if err := visit(commit); err != nil {
		return err
	}
	if !reachedStop {
		return fmt.Errorf("new history does not contain expected commit %s", shortHash(stop))
	}
	return nil
}

// validateTreeClosure recursively validates that a tree closure is complete on
// the server: every tree/blob exists, paths are safe, chunk references are
// well-formed, sizes add up, and every referenced chunk object is present.
func (r *Repository) validateTreeClosure(rootID string) error {
	if rootID == "" {
		return errors.New("snapshot has no root tree")
	}
	state := make(map[string]uint8)
	var walk func(id, prefix string) error
	walk = func(id, prefix string) error {
		if state[id] == 1 {
			return errors.New("tree cycle detected")
		}
		if state[id] == 2 {
			return nil
		}
		state[id] = 1
		tree, err := r.loadTree(id)
		if err != nil {
			return fmt.Errorf("missing or invalid tree %s", id)
		}
		for _, entry := range tree.Entries {
			path := prefix + entry.Name
			if _, err := safeJoin(r.Root, path); err != nil {
				return err
			}
			if entry.Type == "tree" {
				if err := walk(entry.ID, path+"/"); err != nil {
					return err
				}
				continue
			}
			blob, err := r.loadBlob(entry.ID)
			if err != nil {
				return fmt.Errorf("missing or invalid blob %s", entry.ID)
			}
			var size int64
			for _, chunk := range blob.Chunks {
				if !validHash(chunk.ID) || chunk.Size < 0 {
					return fmt.Errorf("invalid chunk in %s", path)
				}
				size += int64(chunk.Size)
				if !r.hasObject(chunk.ID) {
					return fmt.Errorf("object %s referenced by %s is missing", chunk.ID, path)
				}
			}
			if size != blob.Size {
				return fmt.Errorf("file size mismatch in %s", path)
			}
		}
		state[id] = 2
		return nil
	}
	return walk(rootID, "")
}

func (r *Repository) isAncestor(ancestor, descendant string) (bool, error) {
	queue := []string{descendant}
	seen := make(map[string]bool)
	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]
		if current == "" {
			continue
		}
		if current == ancestor {
			return true, nil
		}
		if seen[current] {
			continue
		}
		seen[current] = true
		manifest, err := r.loadManifest(current)
		if err != nil {
			return false, err
		}
		queue = append(queue, manifestParents(manifest)...)
	}
	return false, nil
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeHTTPError(w, http.StatusMethodNotAllowed, "method not allowed")
}

func decodeJSONBody(w http.ResponseWriter, request *http.Request, target any, limit int64) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, request.Body, limit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeHTTPError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeHTTPError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{
		"message": message, "status": status,
	})
}

func shortHash(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	if id == "" {
		return "(none)"
	}
	return id
}
