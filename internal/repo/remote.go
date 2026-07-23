package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Remote is a named HTTP remote.
type Remote struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type remoteConfig struct {
	Remotes map[string]string `json:"remotes"`
}

// TransferResult summarizes a push, pull, or clone transfer.
type TransferResult struct {
	Branch             string
	Commit             string
	ObjectsTransferred int
	ObjectBytes        int64
	Snapshots          int
	MetaObjects        int
}

// AddRemote registers a named HTTP remote.
func (r *Repository) AddRemote(name, rawURL string) error {
	if err := validateRefName(name); err != nil || strings.Contains(name, "/") {
		return fmt.Errorf("invalid remote name %q", name)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("invalid HTTP remote URL %q", rawURL)
	}
	lock, err := r.lock("remote add")
	if err != nil {
		return err
	}
	defer lock.Release()
	config, err := r.loadRemotes()
	if err != nil {
		return err
	}
	if _, exists := config.Remotes[name]; exists {
		return fmt.Errorf("remote %s already exists", name)
	}
	config.Remotes[name] = strings.TrimRight(rawURL, "/")
	return r.saveRemotes(config)
}

// RemoveRemote deletes a named remote.
func (r *Repository) RemoveRemote(name string) error {
	lock, err := r.lock("remote remove")
	if err != nil {
		return err
	}
	defer lock.Release()
	config, err := r.loadRemotes()
	if err != nil {
		return err
	}
	if _, exists := config.Remotes[name]; !exists {
		return fmt.Errorf("no such remote: %s", name)
	}
	delete(config.Remotes, name)
	return r.saveRemotes(config)
}

// Remotes lists the configured remotes.
func (r *Repository) Remotes() ([]Remote, error) {
	config, err := r.loadRemotes()
	if err != nil {
		return nil, err
	}
	result := make([]Remote, 0, len(config.Remotes))
	for name, remoteURL := range config.Remotes {
		result = append(result, Remote{Name: name, URL: remoteURL})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

// RemoteURL returns the URL of a named remote.
func (r *Repository) RemoteURL(name string) (string, error) {
	config, err := r.loadRemotes()
	if err != nil {
		return "", err
	}
	remoteURL, exists := config.Remotes[name]
	if !exists {
		return "", fmt.Errorf("no such remote: %s", name)
	}
	return remoteURL, nil
}

func (r *Repository) loadRemotes() (remoteConfig, error) {
	config := remoteConfig{Remotes: make(map[string]string)}
	raw, err := os.ReadFile(filepath.Join(r.MetaDir, "remotes.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return config, nil
	}
	if err != nil {
		return config, err
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return config, err
	}
	if config.Remotes == nil {
		config.Remotes = make(map[string]string)
	}
	return config, nil
}

func (r *Repository) saveRemotes(config remoteConfig) error {
	raw, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	return atomicReplace(filepath.Join(r.MetaDir, "remotes.json"), append(raw, '\n'), 0o644)
}

// Push uploads the objects and snapshots the remote is missing and updates
// the remote branch ref, rejecting non-fast-forward updates unless force is
// set.
func (r *Repository) Push(ctx context.Context, remoteName, branch string, force bool) (TransferResult, error) {
	var result TransferResult
	remoteURL, err := r.RemoteURL(remoteName)
	if err != nil {
		return result, err
	}
	head, err := r.Head()
	if err != nil {
		return result, err
	}
	if branch == "" {
		if head.Branch == "" {
			return result, errors.New("cannot infer branch from detached HEAD")
		}
		branch = head.Branch
	}
	localID, err := r.readRef("heads", branch)
	if err != nil {
		return result, fmt.Errorf("local branch %s not found", branch)
	}
	result.Branch, result.Commit = branch, localID
	client := NewHTTPClient(remoteURL)
	client.HashAlgo = r.hashAlgo
	if _, err := client.Info(ctx); err != nil {
		return result, err
	}
	remoteID, exists, err := client.GetRef(ctx, branch)
	if err != nil {
		return result, err
	}
	if exists && !force {
		fastForward, err := r.isAncestor(remoteID, localID)
		if err != nil {
			return result, fmt.Errorf("cannot prove fast-forward; pull first: %w", err)
		}
		if !fastForward {
			return result, errors.New("non-fast-forward push rejected (use --force to override)")
		}
	}

	manifests, err := r.manifestsForPush(localID, remoteID)
	if err != nil {
		return result, err
	}
	objectSet := make(map[string]struct{})
	metaSet := make(map[string]string) // id -> "tree" | "blob"
	for _, manifest := range manifests {
		if manifest.Version >= manifestVersionTree {
			if err := r.collectTreeObjects(manifest.Tree, objectSet, metaSet); err != nil {
				return result, err
			}
			continue
		}
		for _, file := range manifest.Files {
			for _, chunk := range file.Chunks {
				objectSet[chunk.ID] = struct{}{}
			}
		}
	}
	ids := sortedKeys(objectSet)
	missing, err := client.MissingObjects(ctx, ids)
	if err != nil {
		return result, err
	}
	var bytesSent int64
	if err := parallelIDs(ctx, missing, 4, func(ctx context.Context, id string) error {
		raw, err := r.rawObject(id)
		if err != nil {
			return err
		}
		if err := client.PutObject(ctx, id, raw); err != nil {
			return err
		}
		addInt64(&bytesSent, int64(len(raw)))
		return nil
	}); err != nil {
		return result, err
	}
	result.ObjectsTransferred = len(missing)
	result.ObjectBytes = bytesSent
	// Upload blob/tree metadata; children were constructed post-order, but the
	// server only validates the full closure at the reference update, so any
	// order is acceptable.
	metaIDs := make([]string, 0, len(metaSet))
	for id := range metaSet {
		metaIDs = append(metaIDs, id)
	}
	sort.Strings(metaIDs)
	for _, id := range metaIDs {
		var raw []byte
		var readErr error
		if metaSet[id] == "tree" {
			raw, readErr = os.ReadFile(r.treePath(id))
		} else {
			raw, readErr = os.ReadFile(r.blobPath(id))
		}
		if readErr != nil {
			return result, readErr
		}
		if metaSet[id] == "tree" {
			err = client.PutTree(ctx, id, raw)
		} else {
			err = client.PutBlob(ctx, id, raw)
		}
		if err != nil {
			return result, err
		}
		result.MetaObjects++
	}
	for _, manifest := range manifests {
		raw, err := os.ReadFile(r.snapshotPath(manifest.ID))
		if err != nil {
			return result, err
		}
		if err := client.PutSnapshot(ctx, manifest.ID, raw); err != nil {
			return result, err
		}
		result.Snapshots++
	}
	if err := client.UpdateRef(ctx, branch, remoteID, localID, force); err != nil {
		return result, err
	}
	return result, nil
}

// PullStrategy selects how pull integrates the fetched remote head.
type PullStrategy int

const (
	PullMerge  PullStrategy = iota // default: fast-forward or create a merge commit
	PullRebase                     // replay local commits onto the remote head
	PullFFOnly                     // fail unless the pull is a fast-forward
)

// Pull fetches and integrates with the default merge strategy.
func (r *Repository) Pull(ctx context.Context, remoteName, branch string) (TransferResult, error) {
	return r.PullWithStrategy(ctx, remoteName, branch, PullMerge)
}

// PullWithStrategy fetches the remote branch and integrates it into the
// current branch using the requested strategy.
func (r *Repository) PullWithStrategy(ctx context.Context, remoteName, branch string, strategy PullStrategy) (TransferResult, error) {
	var result TransferResult
	initialStatus, err := r.WorktreeStatus(ctx)
	if err != nil {
		return result, err
	}
	if len(initialStatus.Staged) != 0 || len(initialStatus.Unstaged) != 0 {
		return result, errors.New("cannot pull with staged or unstaged changes")
	}
	if _, pending, err := r.loadMergeState(); err != nil {
		return result, err
	} else if pending {
		return result, errors.New("cannot pull while a merge is in progress (MERGE_STATE exists)")
	}
	remoteID, fetchResult, err := r.fetch(ctx, remoteName, branch)
	if err != nil {
		return result, err
	}
	result = fetchResult

	head, headErr := r.Head()
	if headErr == nil && head.ID != "" {
		fastForward, err := r.isAncestor(head.ID, remoteID)
		if err != nil {
			return result, err
		}
		if !fastForward {
			upToDate, err := r.isAncestor(remoteID, head.ID)
			if err != nil {
				return result, err
			}
			if upToDate {
				return result, nil // already up to date
			}
			switch strategy {
			case PullFFOnly:
				return result, errors.New("pull is not a fast-forward (--ff-only)")
			case PullRebase:
				_, err := r.Rebase(ctx, remoteID)
				return result, err
			default:
				_, err := r.Merge(ctx, remoteID, "")
				return result, err
			}
		}
	}
	target, err := r.loadManifest(remoteID)
	if err != nil {
		return result, err
	}
	targetFiles := fileMap(mustFiles(r, target))
	for _, path := range initialStatus.Untracked {
		if _, conflict := targetFiles[path]; conflict {
			return result, fmt.Errorf("untracked file would be overwritten by pull: %s", path)
		}
	}
	if _, err := r.Reset(ctx, remoteID, ResetHard); err != nil {
		return result, err
	}
	return result, nil
}

// fetch downloads the remote branch history (snapshots, tree/blob metadata,
// and missing chunk objects) and updates refs/remotes/<remote>/<branch>.
func (r *Repository) fetch(ctx context.Context, remoteName, branch string) (string, TransferResult, error) {
	var result TransferResult
	remoteURL, err := r.RemoteURL(remoteName)
	if err != nil {
		return "", result, err
	}
	client := NewHTTPClient(remoteURL)
	client.HashAlgo = r.hashAlgo
	if _, err := client.Info(ctx); err != nil {
		return "", result, err
	}
	if branch == "" {
		head, err := r.Head()
		if err == nil && head.Branch != "" {
			branch = head.Branch
		} else {
			info, infoErr := client.Info(ctx)
			if infoErr != nil {
				return "", result, infoErr
			}
			branch = info.DefaultBranch
		}
	}
	remoteID, exists, err := client.GetRef(ctx, branch)
	if err != nil {
		return "", result, err
	}
	if !exists {
		return "", result, fmt.Errorf("remote branch %s not found", branch)
	}
	result.Branch, result.Commit = branch, remoteID

	lock, err := r.lock("pull transfer")
	if err != nil {
		return "", result, err
	}
	unlock := true
	defer func() {
		if unlock {
			_ = lock.Release()
		}
	}()
	var fetched []Manifest
	queue := []string{remoteID}
	seenSnapshots := make(map[string]bool)
	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]
		if current == "" || seenSnapshots[current] {
			continue
		}
		seenSnapshots[current] = true
		if _, err := os.Stat(r.snapshotPath(current)); errors.Is(err, fs.ErrNotExist) {
			raw, err := client.GetSnapshot(ctx, current)
			if err != nil {
				return "", result, err
			}
			created, err := r.storeSnapshot(current, raw)
			if err != nil {
				return "", result, err
			}
			if created {
				result.Snapshots++
			}
		} else if err != nil {
			return "", result, err
		}
		manifest, err := r.loadManifest(current)
		if err != nil {
			return "", result, err
		}
		if manifest.Version >= manifestVersionTree {
			meta, err := r.fetchMetaClosure(ctx, client, manifest.Tree)
			if err != nil {
				return "", result, err
			}
			result.MetaObjects += meta
		}
		fetched = append(fetched, manifest)
		queue = append(queue, manifestParents(manifest)...)
	}
	objectSet := make(map[string]struct{})
	for _, manifest := range fetched {
		if manifest.Version >= manifestVersionTree {
			chunks := make(map[string]struct{})
			if err := r.walkTreeChunks(manifest.Tree, chunks); err != nil {
				return "", result, err
			}
			for id := range chunks {
				if !r.hasObject(id) {
					objectSet[id] = struct{}{}
				}
			}
			continue
		}
		for _, file := range manifest.Files {
			for _, chunk := range file.Chunks {
				if !r.hasObject(chunk.ID) {
					objectSet[chunk.ID] = struct{}{}
				}
			}
		}
	}
	missing := sortedKeys(objectSet)
	var bytesReceived int64
	if err := parallelIDs(ctx, missing, 4, func(ctx context.Context, id string) error {
		raw, err := client.GetObject(ctx, id)
		if err != nil {
			return err
		}
		if _, err := r.storeRawObject(id, raw); err != nil {
			return err
		}
		addInt64(&bytesReceived, int64(len(raw)))
		return nil
	}); err != nil {
		return "", result, err
	}
	result.ObjectsTransferred = len(missing)
	result.ObjectBytes = bytesReceived
	trackingPath := filepath.Join(r.MetaDir, "refs", "remotes", remoteName, filepath.FromSlash(branch))
	if err := os.MkdirAll(filepath.Dir(trackingPath), 0o755); err != nil {
		return "", result, err
	}
	if err := atomicReplace(trackingPath, []byte(remoteID+"\n"), 0o644); err != nil {
		return "", result, err
	}
	if err := lock.Release(); err != nil {
		return "", result, err
	}
	unlock = false

	return remoteID, result, nil
}

// collectTreeObjects walks a tree closure and records every referenced chunk
// ID in chunks and every tree/blob object ID in meta (id -> kind).
func (r *Repository) collectTreeObjects(rootID string, chunks map[string]struct{}, meta map[string]string) error {
	if rootID == "" {
		return nil
	}
	state := make(map[string]uint8)
	var walk func(id string) error
	walk = func(id string) error {
		if state[id] == 1 {
			return errors.New("tree cycle detected")
		}
		if state[id] == 2 {
			return nil
		}
		state[id] = 1
		tree, err := r.loadTree(id)
		if err != nil {
			return err
		}
		meta[id] = "tree"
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
			meta[entry.ID] = "blob"
			for _, chunk := range blob.Chunks {
				chunks[chunk.ID] = struct{}{}
			}
		}
		state[id] = 2
		return nil
	}
	return walk(rootID)
}

// fetchMetaClosure downloads any missing tree/blob objects referenced by a
// root tree and returns how many were transferred.
func (r *Repository) fetchMetaClosure(ctx context.Context, client *HTTPClient, rootID string) (int, error) {
	transferred := 0
	queue := []string{rootID}
	seen := make(map[string]bool)
	for len(queue) != 0 {
		id := queue[0]
		queue = queue[1:]
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if !r.hasTree(id) {
			raw, err := client.GetTree(ctx, id)
			if err != nil {
				return transferred, err
			}
			if _, err := r.storeTreeRaw(id, raw); err != nil {
				return transferred, err
			}
			transferred++
		}
		tree, err := r.loadTree(id)
		if err != nil {
			return transferred, err
		}
		for _, entry := range tree.Entries {
			if entry.Type == "tree" {
				queue = append(queue, entry.ID)
				continue
			}
			if r.hasBlob(entry.ID) {
				continue
			}
			raw, err := client.GetBlob(ctx, entry.ID)
			if err != nil {
				return transferred, err
			}
			if _, err := r.storeBlobRaw(entry.ID, raw); err != nil {
				return transferred, err
			}
			transferred++
		}
	}
	return transferred, nil
}

func (r *Repository) manifestsForPush(localID, stopID string) ([]Manifest, error) {
	var ordered []Manifest
	state := make(map[string]uint8)
	var visit func(string) error
	visit = func(id string) error {
		if id == "" || id == stopID {
			return nil
		}
		if state[id] == 1 {
			return errors.New("snapshot parent cycle")
		}
		if state[id] == 2 {
			return nil
		}
		state[id] = 1
		manifest, err := r.loadManifest(id)
		if err != nil {
			return err
		}
		for _, parent := range manifestParents(manifest) {
			if err := visit(parent); err != nil {
				return err
			}
		}
		state[id] = 2
		ordered = append(ordered, manifest)
		return nil
	}
	if err := visit(localID); err != nil {
		return nil, err
	}
	return ordered, nil
}

// Clone copies a remote repository into directory and checks out its
// default branch.
func Clone(ctx context.Context, remoteURL, directory string) (*Repository, TransferResult, error) {
	client := NewHTTPClient(remoteURL)
	info, err := client.Info(ctx)
	if err != nil {
		return nil, TransferResult{}, err
	}
	if directory == "" {
		parsed, _ := url.Parse(remoteURL)
		directory = strings.TrimSuffix(filepath.Base(parsed.Path), ".git")
		if directory == "" || directory == "." || directory == "/" {
			directory = "mit-clone"
		}
	}
	if entries, err := os.ReadDir(directory); err == nil && len(entries) != 0 {
		return nil, TransferResult{}, fmt.Errorf("destination path %q already exists and is not empty", directory)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, TransferResult{}, err
	}
	r, err := Init(directory)
	if err != nil {
		return nil, TransferResult{}, err
	}
	if err := r.AddRemote("origin", remoteURL); err != nil {
		r.Close()
		return nil, TransferResult{}, err
	}
	// A clone adopts the server's content hash so the transferred objects
	// remain valid locally.
	if info.Hash != "" && info.Hash != r.hashAlgo {
		configRaw, readErr := os.ReadFile(filepath.Join(r.MetaDir, "config.json"))
		if readErr != nil {
			r.Close()
			return nil, TransferResult{}, readErr
		}
		var config repoConfig
		if err := json.Unmarshal(configRaw, &config); err != nil {
			r.Close()
			return nil, TransferResult{}, err
		}
		config.Hash = info.Hash
		updated, _ := json.MarshalIndent(config, "", "  ")
		if err := atomicReplace(filepath.Join(r.MetaDir, "config.json"), append(updated, '\n'), 0o644); err != nil {
			r.Close()
			return nil, TransferResult{}, err
		}
		r.Close()
		r, err = Open(directory)
		if err != nil {
			return nil, TransferResult{}, err
		}
	}
	if info.DefaultBranch != "main" {
		if err := atomicReplace(filepath.Join(r.MetaDir, "HEAD"),
			[]byte("ref: refs/heads/"+info.DefaultBranch+"\n"), 0o644); err != nil {
			r.Close()
			return nil, TransferResult{}, err
		}
	}
	result, err := r.Pull(ctx, "origin", info.DefaultBranch)
	if err != nil {
		r.Close()
		return nil, result, err
	}
	return r, result, nil
}

var integerMu sync.Mutex

func addInt64(target *int64, value int64) {
	integerMu.Lock()
	*target += value
	integerMu.Unlock()
}
