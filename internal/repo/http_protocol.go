package repo

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// ProtocolVersion is the version of the MIT transfer protocol served and
// expected by this implementation.
const ProtocolVersion = 1

// ServerOptions configures the repository HTTP handler. Token, when
// non-empty, is required as a Bearer credential on mutating endpoints.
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
