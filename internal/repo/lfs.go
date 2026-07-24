package repo

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const lfsMediaType = "application/vnd.git-lfs+json"

type lfsBatchRequest struct {
	Operation string      `json:"operation"`
	Transfers []string    `json:"transfers,omitempty"`
	HashAlgo  string      `json:"hash_algo,omitempty"`
	Ref       *lfsRef     `json:"ref,omitempty"`
	Objects   []lfsObject `json:"objects"`
}

type lfsRef struct {
	Name string `json:"name"`
}

type lfsBatchResponse struct {
	Transfer string      `json:"transfer"`
	Objects  []lfsObject `json:"objects"`
}

type lfsObject struct {
	OID     string               `json:"oid"`
	Size    int64                `json:"size"`
	Actions map[string]lfsAction `json:"actions,omitempty"`
	Error   *lfsObjectError      `json:"error,omitempty"`
}

type lfsAction struct {
	Href   string            `json:"href"`
	Header map[string]string `json:"header,omitempty"`
}

type lfsObjectError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type lfsRecord struct {
	Version int        `json:"version"`
	OID     string     `json:"oid"`
	Size    int64      `json:"size"`
	Chunks  []ChunkRef `json:"chunks"`
}

func (r *Repository) registerLFSHandlers(mux *http.ServeMux) {
	mux.HandleFunc("/info/lfs/objects/batch", r.handleLFSBatch)
	mux.HandleFunc("/info/lfs/objects/", r.handleLFSObject)
}

func (r *Repository) handleLFSBatch(w http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	var input lfsBatchRequest
	if err := decodeJSONBody(w, request, &input, 16<<20); err != nil {
		return
	}
	if input.Operation != "upload" && input.Operation != "download" {
		writeLFSError(w, http.StatusUnprocessableEntity, "operation must be upload or download")
		return
	}
	if len(input.Objects) > 10000 {
		writeLFSError(w, http.StatusUnprocessableEntity, "too many LFS objects")
		return
	}
	base := lfsEndpointBase(requestSchemeHost(request), request.URL.Path)
	actionHeader := map[string]string{}
	if authorization := request.Header.Get("Authorization"); authorization != "" {
		actionHeader["Authorization"] = authorization
	}
	response := lfsBatchResponse{Transfer: "basic", Objects: make([]lfsObject, 0, len(input.Objects))}
	for _, object := range input.Objects {
		item := lfsObject{OID: object.OID, Size: object.Size}
		if !validHash(object.OID) || object.Size < 0 {
			item.Error = &lfsObjectError{Code: 422, Message: "invalid oid or size"}
			response.Objects = append(response.Objects, item)
			continue
		}
		record, err := r.loadLFSRecord(object.OID)
		exists := err == nil && record.Size == object.Size
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			item.Error = &lfsObjectError{Code: 500, Message: err.Error()}
		} else if input.Operation == "download" {
			if !exists {
				item.Error = &lfsObjectError{Code: 404, Message: "LFS object not found"}
			} else {
				item.Actions = map[string]lfsAction{
					"download": {Href: base + "/objects/" + object.OID, Header: actionHeader},
				}
			}
		} else if !exists {
			item.Actions = map[string]lfsAction{
				"upload": {Href: base + "/objects/" + object.OID, Header: actionHeader},
				"verify": {Href: base + "/objects/" + object.OID + "/verify", Header: actionHeader},
			}
		}
		response.Objects = append(response.Objects, item)
	}
	w.Header().Set("Content-Type", lfsMediaType)
	writeJSON(w, http.StatusOK, response)
}

func (r *Repository) handleLFSObject(w http.ResponseWriter, request *http.Request) {
	marker := "/info/lfs/objects/"
	index := strings.LastIndex(request.URL.Path, marker)
	if index < 0 {
		writeLFSError(w, http.StatusNotFound, "LFS object endpoint not found")
		return
	}
	suffix := request.URL.Path[index+len(marker):]
	verify := strings.HasSuffix(suffix, "/verify")
	oid := strings.TrimSuffix(suffix, "/verify")
	if !validHash(oid) {
		writeLFSError(w, http.StatusUnprocessableEntity, "invalid LFS oid")
		return
	}
	if verify {
		r.handleLFSVerify(w, request, oid)
		return
	}
	switch request.Method {
	case http.MethodPut:
		r.handleLFSUpload(w, request, oid)
	case http.MethodGet:
		r.handleLFSDownload(w, request, oid)
	default:
		methodNotAllowed(w, http.MethodGet+", "+http.MethodPut)
	}
}

func (r *Repository) handleLFSUpload(w http.ResponseWriter, request *http.Request, oid string) {
	tempDir := filepath.Join(r.MetaDir, "lfs", "tmp")
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		writeLFSError(w, http.StatusInternalServerError, err.Error())
		return
	}
	temp, err := os.CreateTemp(tempDir, "upload-*")
	if err != nil {
		writeLFSError(w, http.StatusInternalServerError, err.Error())
		return
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	hash := sha256.New()
	limit := int64(1 << 40) // 1 TiB safety ceiling; streaming keeps memory bounded.
	written, err := io.Copy(io.MultiWriter(temp, hash), http.MaxBytesReader(w, request.Body, limit))
	if err != nil {
		temp.Close()
		writeLFSError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := temp.Close(); err != nil {
		writeLFSError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if hex.EncodeToString(hash.Sum(nil)) != oid {
		writeLFSError(w, http.StatusUnprocessableEntity, "uploaded content does not match oid")
		return
	}

	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	lock, err := r.lock("lfs upload")
	if err != nil {
		writeLFSError(w, http.StatusConflict, err.Error())
		return
	}
	defer lock.Release()
	if record, err := r.loadLFSRecord(oid); err == nil {
		if record.Size != written {
			writeLFSError(w, http.StatusConflict, "existing LFS object has a different size")
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	info, err := os.Stat(tempName)
	if err != nil {
		writeLFSError(w, http.StatusInternalServerError, err.Error())
		return
	}
	file, _, _, err := r.ingestFile(tempName, "lfs/"+oid, info)
	if err != nil {
		writeLFSError(w, http.StatusInternalServerError, err.Error())
		return
	}
	record := lfsRecord{Version: 1, OID: oid, Size: written, Chunks: file.Chunks}
	if err := r.writeLFSRecord(record); err != nil {
		writeLFSError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (r *Repository) writeLFSRecord(record lfsRecord) error {
	raw, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	path := r.lfsRecordPath(record.OID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := atomicWrite(path, append(raw, '\n'), 0o444); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

func (r *Repository) handleLFSDownload(w http.ResponseWriter, request *http.Request, oid string) {
	record, err := r.loadLFSRecord(oid)
	if errors.Is(err, fs.ErrNotExist) {
		writeLFSError(w, http.StatusNotFound, "LFS object not found")
		return
	}
	if err != nil {
		writeLFSError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(record.Size, 10))
	w.Header().Set("ETag", `"`+oid+`"`)
	hash := sha256.New()
	writer := io.MultiWriter(w, hash)
	var written int64
	for _, chunk := range record.Chunks {
		data, err := r.getObject(chunk.ID)
		if err != nil {
			return
		}
		n, err := writer.Write(data)
		written += int64(n)
		if err != nil {
			return
		}
	}
	if written != record.Size || hex.EncodeToString(hash.Sum(nil)) != oid {
		// Headers may already be sent; closing the response early signals failure.
		return
	}
}

func (r *Repository) handleLFSVerify(w http.ResponseWriter, request *http.Request, oid string) {
	if request.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	var object lfsObject
	if err := decodeJSONBody(w, request, &object, 1<<20); err != nil {
		return
	}
	record, err := r.loadLFSRecord(oid)
	if err != nil || object.OID != oid || object.Size != record.Size {
		writeLFSError(w, http.StatusNotFound, "LFS object verification failed")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (r *Repository) loadLFSRecord(oid string) (lfsRecord, error) {
	var record lfsRecord
	raw, err := os.ReadFile(r.lfsRecordPath(oid))
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		return record, err
	}
	if record.Version != 1 || record.OID != oid || !validHash(record.OID) || record.Size < 0 {
		return record, errors.New("invalid LFS record")
	}
	var size int64
	for _, chunk := range record.Chunks {
		if !validHash(chunk.ID) || chunk.Size < 0 {
			return record, errors.New("invalid chunk in LFS record")
		}
		size += int64(chunk.Size)
	}
	if size != record.Size {
		return record, errors.New("LFS record size mismatch")
	}
	return record, nil
}

func (r *Repository) lfsRecords() ([]lfsRecord, error) {
	root := filepath.Join(r.MetaDir, "lfs", "objects")
	var records []lfsRecord
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			return nil
		}
		name := strings.TrimSuffix(entry.Name(), ".json")
		rel, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		oid := strings.ReplaceAll(filepath.ToSlash(rel), "/", "") + name
		record, err := r.loadLFSRecord(oid)
		if err != nil {
			return err
		}
		records = append(records, record)
		return nil
	})
	return records, err
}

func (r *Repository) lfsRecordPath(oid string) string {
	return filepath.Join(r.MetaDir, "lfs", "objects", oid[:2], oid[2:]+".json")
}

func requestSchemeHost(request *http.Request) string {
	scheme := request.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		scheme = "http"
		if request.TLS != nil {
			scheme = "https"
		}
	}
	return scheme + "://" + request.Host
}

func writeLFSError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", lfsMediaType)
	writeJSON(w, status, map[string]any{"message": message})
}
