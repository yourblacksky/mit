package repo

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// AddResult summarizes a staging operation.
type AddResult struct {
	Files          int
	NewChunks      int
	NewStoredBytes int64
}

// Change is a single path with its status code (A, M, or D).
type Change struct {
	Code string
	Path string
}

// Status is the worktree and index state relative to HEAD.
type Status struct {
	Head      string
	Branch    string
	Staged    []Change
	Unstaged  []Change
	Untracked []string
}

type indexFile struct {
	Version     int                  `json:"version"`
	LogicalSize int64                `json:"logical_size"`
	Tree        string               `json:"tree,omitempty"`
	Files       []File               `json:"files"`
	Stats       map[string]indexStat `json:"stat,omitempty"`
}

// Add updates the index using Git-like pathspecs. "." stages the entire tree.
func (r *Repository) Add(ctx context.Context, pathspecs []string) (AddResult, error) {
	var result AddResult
	if len(pathspecs) == 0 {
		return result, errors.New("nothing specified, nothing added; use 'mit add .'")
	}
	lock, err := r.lock("add")
	if err != nil {
		return result, err
	}
	defer lock.Release()

	index, err := r.loadIndex()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return result, err
	}
	ignored, err := loadIgnore(r.Root)
	if err != nil {
		return result, err
	}
	oldFiles := fileMap(index.Files)
	oldStats := index.Stats
	if oldStats == nil {
		oldStats = make(map[string]indexStat)
	}

	all := false
	for _, spec := range pathspecs {
		if spec == "-A" || spec == "--all" {
			all = true
			break
		}
	}
	if all {
		pathspecs = []string{r.Root}
	}

	files := make(map[string]File, len(index.Files))
	stats := make(map[string]indexStat, len(index.Stats))
	if !all {
		for _, file := range index.Files {
			files[file.Path] = file
		}
		for path, stat := range index.Stats {
			stats[path] = stat
		}
	}
	jobs := make(map[string]addJob)
	for _, spec := range pathspecs {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		abs, rel, err := r.resolvePathspec(spec)
		if err != nil {
			return result, err
		}
		removeIndexScope(files, rel)
		removeStatScope(stats, rel)
		removeJobScope(jobs, rel)
		info, err := os.Lstat(abs)
		if errors.Is(err, fs.ErrNotExist) {
			continue // A missing tracked path stages its deletion.
		}
		if err != nil {
			return result, err
		}
		if !info.IsDir() {
			if ignored.Ignored(rel, false) {
				if _, tracked := oldFiles[rel]; !tracked {
					continue
				}
			}
			stageAddCandidate(files, stats, jobs, oldFiles, oldStats, abs, rel, info)
			continue
		}
		err = filepath.WalkDir(abs, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if samePath(path, r.MetaDir) {
				return filepath.SkipDir
			}
			if entry.IsDir() {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			childRel, err := filepath.Rel(r.Root, path)
			if err != nil {
				return err
			}
			childRel = filepath.ToSlash(childRel)
			if ignored.Ignored(childRel, false) {
				if _, tracked := oldFiles[childRel]; !tracked {
					return nil
				}
			}
			stageAddCandidate(files, stats, jobs, oldFiles, oldStats, path, childRel, info)
			return nil
		})
		if err != nil {
			return result, err
		}
	}
	jobResults, chunks, stored, err := r.ingestAddJobs(ctx, jobs)
	if err != nil {
		return result, err
	}
	for _, item := range jobResults {
		files[item.file.Path] = item.file
		stats[item.file.Path] = item.stat
	}
	result.NewChunks += chunks
	result.NewStoredBytes += stored

	index.Files = index.Files[:0]
	index.LogicalSize = 0
	for _, file := range files {
		index.Files = append(index.Files, file)
		index.LogicalSize += file.Size
	}
	index.Stats = stats
	sort.Slice(index.Files, func(i, j int) bool { return index.Files[i].Path < index.Files[j].Path })
	changed := changedFiles(oldFiles, files)
	if index.Tree != "" && r.hasTree(index.Tree) {
		index.Tree, err = r.updateTree(index.Tree, changed)
	} else {
		index.Tree, err = r.buildTree(index.Files, true)
	}
	if err != nil {
		return result, err
	}
	if err := r.saveIndex(index); err != nil {
		return result, err
	}
	result.Files = len(index.Files)
	return result, nil
}

type addJob struct {
	path string
	rel  string
	info fs.FileInfo
	stat indexStat
}

type addJobResult struct {
	file   File
	stat   indexStat
	chunks int
	stored int64
	err    error
}

func stageAddCandidate(files map[string]File, stats map[string]indexStat, jobs map[string]addJob, oldFiles map[string]File, oldStats map[string]indexStat, path, rel string, info fs.FileInfo) {
	current := statFromFileInfo(path, info)
	if previous, tracked := oldFiles[rel]; tracked {
		if cached, ok := oldStats[rel]; ok && cached.matches(current) {
			files[rel] = previous
			stats[rel] = current
			return
		}
	}
	jobs[rel] = addJob{path: path, rel: rel, info: info, stat: current}
}

func (r *Repository) ingestAddJobs(ctx context.Context, jobs map[string]addJob) ([]addJobResult, int, int64, error) {
	if len(jobs) == 0 {
		return nil, 0, 0, nil
	}
	batch, err := newObjectBatch(r)
	if err != nil {
		return nil, 0, 0, err
	}
	succeeded := false
	defer func() {
		if !succeeded {
			batch.abort()
		}
	}()

	jobList := make([]addJob, 0, len(jobs))
	for _, job := range jobs {
		jobList = append(jobList, job)
	}
	sort.Slice(jobList, func(i, j int) bool { return jobList[i].rel < jobList[j].rel })
	workerCount := runtime.GOMAXPROCS(0)
	if workerCount > len(jobList) {
		workerCount = len(jobList)
	}
	work := make(chan addJob, len(jobList))
	results := make(chan addJobResult, len(jobList))
	for _, job := range jobList {
		work <- job
	}
	close(work)

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var workers sync.WaitGroup
	workers.Add(workerCount)
	for i := 0; i < workerCount; i++ {
		go func() {
			defer workers.Done()
			for job := range work {
				if err := workerCtx.Err(); err != nil {
					results <- addJobResult{err: err}
					continue
				}
				file, chunks, stored, err := r.ingestPathWithPutter(job.path, job.rel, job.info, batch.putObject)
				if err == nil {
					after, statErr := os.Lstat(job.path)
					if statErr != nil {
						err = statErr
					} else if current := statFromFileInfo(job.path, after); !job.stat.matches(current) {
						err = fmt.Errorf("file changed while adding: %s", job.rel)
					}
				}
				if err != nil {
					cancel()
					results <- addJobResult{err: err}
					continue
				}
				results <- addJobResult{file: file, stat: job.stat, chunks: chunks, stored: stored}
			}
		}()
	}
	workers.Wait()
	close(results)

	collected := make([]addJobResult, 0, len(jobList))
	var newChunks int
	var storedBytes int64
	for item := range results {
		if item.err != nil {
			if err == nil {
				err = item.err
			}
			continue
		}
		collected = append(collected, item)
		newChunks += item.chunks
		storedBytes += item.stored
	}
	if err != nil {
		return nil, 0, 0, err
	}
	if err := batch.finalize(); err != nil {
		return nil, 0, 0, err
	}
	succeeded = true
	sort.Slice(collected, func(i, j int) bool { return collected[i].file.Path < collected[j].file.Path })
	return collected, newChunks, storedBytes, nil
}

func changedFiles(oldFiles, newFiles map[string]File) map[string]*File {
	changed := make(map[string]*File)
	for path, oldFile := range oldFiles {
		newFile, ok := newFiles[path]
		if !ok {
			changed[path] = nil
		} else if !reflect.DeepEqual(oldFile, newFile) {
			file := newFile
			changed[path] = &file
		}
	}
	for path, newFile := range newFiles {
		if _, ok := oldFiles[path]; !ok {
			file := newFile
			changed[path] = &file
		}
	}
	return changed
}

// CommitIndex creates a snapshot from the staged index.
func (r *Repository) CommitIndex(message string) (CommitResult, error) {
	var result CommitResult
	lock, err := r.lock("commit")
	if err != nil {
		return result, err
	}
	defer lock.Release()

	index, err := r.loadIndex()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return result, errors.New("nothing to commit (create the index with 'mit add .')")
		}
		return result, err
	}
	parent, parentErr := r.latestID()
	if parentErr != nil && !strings.Contains(parentErr.Error(), "no snapshots") {
		return result, parentErr
	}
	pendingMerge, merging, err := r.loadMergeState()
	if err != nil {
		return result, err
	}
	rootTree := index.Tree
	if rootTree == "" || !r.hasTree(rootTree) {
		rootTree, err = r.buildTree(index.Files, true)
		if err != nil {
			return result, err
		}
		index.Tree = rootTree
		if err := r.saveIndex(index); err != nil {
			return result, err
		}
	}
	if merging {
		// Refuse to conclude while a conflicted path still holds the
		// auto-generated conflict-marker content.
		indexByPath := fileMap(index.Files)
		var unresolved []string
		for _, conflict := range pendingMerge.Conflicts {
			file, ok := indexByPath[conflict.Path]
			if !ok {
				continue
			}
			if r.blobID(blobFromFile(file)) == conflict.Blob {
				unresolved = append(unresolved, conflict.Path)
			}
		}
		if len(unresolved) != 0 {
			return result, fmt.Errorf("unresolved merge conflicts (resolve and 'mit add' them): %v", unresolved)
		}
		if message == "" {
			message = pendingMerge.Message
		}
	}
	if parent != "" && !merging {
		head, err := r.loadManifest(parent)
		if err != nil {
			return result, err
		}
		headTree, err := r.manifestTreeID(head)
		if err != nil {
			return result, err
		}
		if headTree == rootTree {
			return result, errors.New("nothing to commit, working tree clean")
		}
	}
	manifest := Manifest{
		Version:     manifestVersionTree,
		Parent:      parent,
		CreatedAt:   time.Now().UTC(),
		Message:     message,
		LogicalSize: index.LogicalSize,
		Tree:        rootTree,
		Files:       append([]File(nil), index.Files...),
	}
	if merging {
		manifest.MergeParents = []string{pendingMerge.Theirs}
	}
	manifest.ID = r.manifestID(manifest)
	if err := r.writeManifest(manifest); err != nil {
		return result, err
	}
	if err := r.setHead(manifest.ID); err != nil {
		return result, err
	}
	if merging {
		if err := r.clearMergeState(); err != nil {
			return result, err
		}
	}
	result.Manifest = manifest
	return result, nil
}

// WorktreeStatus computes the staged, unstaged, and untracked changes of
// the working tree relative to HEAD and the index.
func (r *Repository) WorktreeStatus(ctx context.Context) (Status, error) {
	var result Status
	ignored, err := loadIgnore(r.Root)
	if err != nil {
		return result, err
	}
	index, err := r.loadIndex()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return result, err
	}
	var headFiles []File
	var headTree string
	headState, stateErr := r.Head()
	if stateErr == nil {
		result.Head = headState.ID
		result.Branch = headState.Branch
	}
	if result.Head != "" {
		manifest, err := r.loadManifest(result.Head)
		if err != nil {
			return result, err
		}
		headTree, err = r.manifestTreeID(manifest)
		if err != nil {
			return result, err
		}
	}
	// Merkle fast path: identical root hashes mean nothing is staged.
	if headTree != "" {
		indexTree := index.Tree
		if indexTree == "" {
			indexTree, err = r.buildTree(index.Files, false)
			if err != nil {
				return result, err
			}
		}
		if indexTree != headTree {
			manifest, err := r.loadManifest(result.Head)
			if err != nil {
				return result, err
			}
			headFiles, err = r.manifestFiles(manifest)
			if err != nil {
				return result, err
			}
			result.Staged = compareTrees(headFiles, index.Files)
		}
	} else {
		result.Staged = compareTrees(nil, index.Files)
	}

	indexMap := fileMap(index.Files)
	seen := make(map[string]bool)
	err = filepath.WalkDir(r.Root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if samePath(path, r.MetaDir) {
			return filepath.SkipDir
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(r.Root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		seen[rel] = true
		indexed, ok := indexMap[rel]
		if !ok {
			if !ignored.Ignored(rel, false) {
				result.Untracked = append(result.Untracked, rel)
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() != indexed.Size || uint32(info.Mode().Perm()) != indexed.Mode {
			result.Unstaged = append(result.Unstaged, Change{Code: "M", Path: rel})
			return nil
		}
		if cached, ok := index.Stats[rel]; ok && cached.matches(statFromFileInfo(path, info)) {
			return nil
		}
		sum, err := r.hashFile(path)
		if err != nil {
			return err
		}
		if sum != indexed.SHA256 {
			result.Unstaged = append(result.Unstaged, Change{Code: "M", Path: rel})
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	for path := range indexMap {
		if !seen[path] {
			result.Unstaged = append(result.Unstaged, Change{Code: "D", Path: path})
		}
	}
	sort.Slice(result.Unstaged, func(i, j int) bool { return result.Unstaged[i].Path < result.Unstaged[j].Path })
	sort.Strings(result.Untracked)
	return result, nil
}

func (r *Repository) ingestPath(path, rel string, info fs.FileInfo) (File, int, int64, error) {
	return r.ingestPathWithPutter(path, rel, info, r.putObject)
}

func (r *Repository) ingestPathWithPutter(path, rel string, info fs.FileInfo, put objectPutter) (File, int, int64, error) {
	if info.Mode()&os.ModeSymlink != 0 {
		return File{}, 0, 0, fmt.Errorf("symbolic links are not supported yet: %s", path)
	}
	if !info.Mode().IsRegular() {
		return File{}, 0, 0, fmt.Errorf("special files are not supported: %s", path)
	}
	return r.ingestFileWithPutter(path, rel, info, put)
}

func (r *Repository) resolvePathspec(spec string) (string, string, error) {
	abs, err := filepath.Abs(spec)
	if err != nil {
		return "", "", err
	}
	rel, err := filepath.Rel(r.Root, abs)
	if err != nil {
		return "", "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", "", fmt.Errorf("pathspec %q is outside the repository", spec)
	}
	if rel == metaName || strings.HasPrefix(rel, metaName+string(os.PathSeparator)) {
		return "", "", errors.New("cannot add the .mit repository directory")
	}
	return abs, filepath.ToSlash(rel), nil
}

func removeIndexScope(files map[string]File, rel string) {
	if rel == "." {
		clear(files)
		return
	}
	prefix := strings.TrimSuffix(filepath.ToSlash(rel), "/") + "/"
	for path := range files {
		if path == rel || strings.HasPrefix(path, prefix) {
			delete(files, path)
		}
	}
}

func removeStatScope(stats map[string]indexStat, rel string) {
	if rel == "." {
		clear(stats)
		return
	}
	prefix := strings.TrimSuffix(filepath.ToSlash(rel), "/") + "/"
	for path := range stats {
		if path == rel || strings.HasPrefix(path, prefix) {
			delete(stats, path)
		}
	}
}

func removeJobScope(jobs map[string]addJob, rel string) {
	if rel == "." {
		clear(jobs)
		return
	}
	prefix := strings.TrimSuffix(filepath.ToSlash(rel), "/") + "/"
	for path := range jobs {
		if path == rel || strings.HasPrefix(path, prefix) {
			delete(jobs, path)
		}
	}
}

func compareTrees(oldFiles, newFiles []File) []Change {
	oldMap, newMap := fileMap(oldFiles), fileMap(newFiles)
	var changes []Change
	for path, current := range newMap {
		previous, ok := oldMap[path]
		code := "A"
		if ok {
			if reflect.DeepEqual(previous, current) {
				continue
			}
			code = "M"
		}
		changes = append(changes, Change{Code: code, Path: path})
	}
	for path := range oldMap {
		if _, ok := newMap[path]; !ok {
			changes = append(changes, Change{Code: "D", Path: path})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes
}

func fileMap(files []File) map[string]File {
	result := make(map[string]File, len(files))
	for _, file := range files {
		result[file.Path] = file
	}
	return result
}

func (r *Repository) hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := r.newHasher()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (r *Repository) loadIndex() (indexFile, error) {
	var index indexFile
	raw, err := os.ReadFile(filepath.Join(r.MetaDir, "index.json"))
	if err != nil {
		return index, err
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		return index, fmt.Errorf("decode index: %w", err)
	}
	if index.Version != formatVersion {
		return index, fmt.Errorf("unsupported index version %d", index.Version)
	}
	return index, nil
}

func (r *Repository) saveIndex(index indexFile) error {
	index.Version = formatVersion
	raw, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return err
	}
	return atomicReplace(filepath.Join(r.MetaDir, "index.json"), append(raw, '\n'), 0o644)
}
