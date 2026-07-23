package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
)

// HTTPClient speaks the MIT transfer protocol to a remote server.
type HTTPClient struct {
	BaseURL string
	Token   string
	Client  *http.Client
	// HashAlgo is the local repository's content hash. When set, Info and the
	// transfer entry points reject servers using a different algorithm.
	HashAlgo string
}

// NewHTTPClient creates a client for baseURL, taking the Bearer token from
// the MIT_TOKEN environment variable when set.
func NewHTTPClient(baseURL string) *HTTPClient {
	return &HTTPClient{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   os.Getenv("MIT_TOKEN"),
		Client:  http.DefaultClient,
	}
}

// Info fetches the server protocol metadata.
func (c *HTTPClient) Info(ctx context.Context) (protocolInfo, error) {
	var info protocolInfo
	err := c.doJSON(ctx, http.MethodGet, "/mit/v1/info", nil, &info, http.StatusOK)
	if err == nil && info.Version != ProtocolVersion {
		err = fmt.Errorf("unsupported remote protocol version %d", info.Version)
	}
	if err == nil && c.HashAlgo != "" && info.Hash != "" && info.Hash != c.HashAlgo {
		err = fmt.Errorf("remote uses %s content addressing but this repository uses %s; cannot mix hash algorithms",
			info.Hash, c.HashAlgo)
	}
	return info, err
}

// GetRef resolves a branch on the server.
func (c *HTTPClient) GetRef(ctx context.Context, branch string) (string, bool, error) {
	var response refResponse
	status, err := c.do(ctx, http.MethodGet, "/mit/v1/refs/heads/"+url.PathEscape(branch), nil, &response)
	if status == http.StatusNotFound {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return response.ID, true, nil
}

// UpdateRef moves a branch ref on the server, optionally forcing a
// non-fast-forward update.
func (c *HTTPClient) UpdateRef(ctx context.Context, branch, oldID, newID string, force bool) error {
	return c.doJSON(ctx, http.MethodPut, "/mit/v1/refs/heads/"+url.PathEscape(branch),
		refUpdateRequest{Old: oldID, New: newID, Force: force}, &refResponse{}, http.StatusOK)
}

// MissingObjects reports which of the given object ids the server lacks.
func (c *HTTPClient) MissingObjects(ctx context.Context, ids []string) ([]string, error) {
	var missing []string
	const batchSize = 50000
	for start := 0; start < len(ids); start += batchSize {
		end := start + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		var response objectBatchResponse
		if err := c.doJSON(ctx, http.MethodPost, "/mit/v1/objects/batch",
			objectBatchRequest{Objects: ids[start:end]}, &response, http.StatusOK); err != nil {
			return nil, err
		}
		missing = append(missing, response.Missing...)
	}
	return missing, nil
}

// PutObject uploads a chunk object.
func (c *HTTPClient) PutObject(ctx context.Context, id string, raw []byte) error {
	request, err := c.request(ctx, http.MethodPut, "/mit/v1/objects/"+id, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/vnd.mit.object")
	response, err := c.Client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated && response.StatusCode != http.StatusNoContent {
		return responseError(response)
	}
	return nil
}

// GetObject downloads a chunk object.
func (c *HTTPClient) GetObject(ctx context.Context, id string) ([]byte, error) {
	return c.getBytes(ctx, "/mit/v1/objects/"+id, 4<<20)
}

// PutSnapshot uploads a snapshot manifest.
func (c *HTTPClient) PutSnapshot(ctx context.Context, id string, raw []byte) error {
	request, err := c.request(ctx, http.MethodPut, "/mit/v1/snapshots/"+id, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/vnd.mit.snapshot+json")
	response, err := c.Client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated && response.StatusCode != http.StatusNoContent {
		return responseError(response)
	}
	return nil
}

// GetSnapshot downloads a snapshot manifest.
func (c *HTTPClient) GetSnapshot(ctx context.Context, id string) ([]byte, error) {
	return c.getBytes(ctx, "/mit/v1/snapshots/"+id, 64<<20)
}

// PutTree uploads a tree object.
func (c *HTTPClient) PutTree(ctx context.Context, id string, raw []byte) error {
	return c.putMeta(ctx, "/mit/v1/trees/"+id, "application/vnd.mit.tree+json", raw)
}

// GetTree downloads a tree object.
func (c *HTTPClient) GetTree(ctx context.Context, id string) ([]byte, error) {
	return c.getBytes(ctx, "/mit/v1/trees/"+id, 64<<20)
}

// PutBlob uploads a blob object.
func (c *HTTPClient) PutBlob(ctx context.Context, id string, raw []byte) error {
	return c.putMeta(ctx, "/mit/v1/blobs/"+id, "application/vnd.mit.blob+json", raw)
}

// GetBlob downloads a blob object.
func (c *HTTPClient) GetBlob(ctx context.Context, id string) ([]byte, error) {
	return c.getBytes(ctx, "/mit/v1/blobs/"+id, 64<<20)
}
func (c *HTTPClient) putMeta(ctx context.Context, path, contentType string, raw []byte) error {
	request, err := c.request(ctx, http.MethodPut, path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", contentType)
	response, err := c.Client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated && response.StatusCode != http.StatusNoContent {
		return responseError(response)
	}
	return nil
}
func (c *HTTPClient) getBytes(ctx context.Context, path string, limit int64) ([]byte, error) {
	request, err := c.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	response, err := c.Client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, responseError(response)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("remote response exceeds size limit")
	}
	return raw, nil
}
func (c *HTTPClient) doJSON(ctx context.Context, method, path string, input, output any, expected int) error {
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	request, err := c.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.Client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != expected {
		return responseError(response)
	}
	if output != nil {
		return json.NewDecoder(response.Body).Decode(output)
	}
	return nil
}
func (c *HTTPClient) do(ctx context.Context, method, path string, input, output any) (int, error) {
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	request, err := c.request(ctx, method, path, body)
	if err != nil {
		return 0, err
	}
	response, err := c.Client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return response.StatusCode, responseError(response)
	}
	if output != nil {
		if err := json.NewDecoder(response.Body).Decode(output); err != nil {
			return response.StatusCode, err
		}
	}
	return response.StatusCode, nil
}
func (c *HTTPClient) request(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		request.Header.Set("Authorization", "Bearer "+c.Token)
	}
	request.Header.Set("User-Agent", "mit/"+fmt.Sprint(ProtocolVersion))
	return request, nil
}
func responseError(response *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	var body struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &body)
	if body.Message == "" {
		body.Message = strings.TrimSpace(string(raw))
	}
	return fmt.Errorf("remote returned %s: %s", response.Status, body.Message)
}
func parallelIDs(ctx context.Context, ids []string, workers int, action func(context.Context, string) error) error {
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan string)
	var wait sync.WaitGroup
	var firstErr error
	var errorMu sync.Mutex
	for i := 0; i < workers; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for id := range jobs {
				if err := action(ctx, id); err != nil {
					errorMu.Lock()
					if firstErr == nil {
						firstErr = err
						cancel()
					}
					errorMu.Unlock()
					return
				}
			}
		}()
	}
sendLoop:
	for _, id := range ids {
		select {
		case jobs <- id:
		case <-ctx.Done():
			break sendLoop
		}
	}
	close(jobs)
	wait.Wait()
	return firstErr
}
func sortedKeys(values map[string]struct{}) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}
