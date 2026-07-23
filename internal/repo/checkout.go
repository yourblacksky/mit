package repo

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

const checkoutJournalName = "journal.json"

type checkoutJournal struct {
	State           string          `json:"state"`
	Affected        []string        `json:"affected"`
	OriginallyThere map[string]bool `json:"originally_there"`
	OldHead         []byte          `json:"old_head,omitempty"`
	OldHeadExists   bool            `json:"old_head_exists"`
	OldLegacy       []byte          `json:"old_legacy,omitempty"`
	OldLegacyExists bool            `json:"old_legacy_exists"`
	OldIndex        []byte          `json:"old_index,omitempty"`
	OldIndexExists  bool            `json:"old_index_exists"`
	OldBranchPath   string          `json:"old_branch_path,omitempty"`
	OldBranch       []byte          `json:"old_branch,omitempty"`
	OldBranchExists bool            `json:"old_branch_exists"`
}

// checkoutHeadMode controls how checkout updates HEAD and branch references.
type checkoutHeadMode int

const (
	headAttach checkoutHeadMode = iota // attach HEAD to the checked-out branch (or detach)
	headMove                           // move the current branch/HEAD (reset --hard)
	headKeep                           // leave HEAD and refs untouched (merge conflict state)
)

// Checkout replaces tracked working-tree files and updates HEAD and the index.
// Every target file is materialized before the working tree is touched. Existing
// files and metadata are backed up so an error or interrupted process can roll
// the operation back on the next mutating command.
func (r *Repository) Checkout(ctx context.Context, revision string, force bool) (Manifest, error) {
	return r.checkout(ctx, revision, force, headAttach)
}

func (r *Repository) checkout(ctx context.Context, revision string, force bool, headMode checkoutHeadMode) (Manifest, error) {
	target, err := r.resolveManifest(revision)
	if err != nil {
		return Manifest{}, err
	}
	targetFiles, err := r.manifestFiles(target)
	if err != nil {
		return Manifest{}, err
	}
	_, checkoutBranch, _, err := r.resolveNamedRef(revision)
	if err != nil {
		return Manifest{}, err
	}
	if headMode != headAttach {
		checkoutBranch = ""
	}
	targetTree, err := r.manifestTreeID(target)
	if err != nil {
		return Manifest{}, err
	}
	return target, r.checkoutFiles(ctx, target.ID, targetTree, targetFiles, target.LogicalSize, force, headMode, true, checkoutBranch)
}

// checkoutFiles is the checkout engine: it materializes targetFiles into the
// working tree transactionally, optionally updates the index, and updates HEAD
// according to headMode. Callers that apply a synthetic tree (stash apply) can
// skip the index update so changes appear unstaged.
func (r *Repository) checkoutFiles(ctx context.Context, targetID, targetTree string, targetFiles []File, logicalSize int64, force bool, headMode checkoutHeadMode, updateIndex bool, checkoutBranch string) error {
	lock, err := r.lock("checkout")
	if err != nil {
		return err
	}
	defer lock.Release()

	status, err := r.WorktreeStatus(ctx)
	if err != nil {
		return err
	}
	if !force && (len(status.Staged) > 0 || len(status.Unstaged) > 0) {
		return errors.New("local changes would be overwritten by checkout; commit them or use --force")
	}
	targetMap := fileMap(targetFiles)
	if !force {
		for _, path := range status.Untracked {
			if _, overwritten := targetMap[path]; overwritten {
				return fmt.Errorf("untracked file would be overwritten by checkout: %s", path)
			}
		}
	}

	var currentFiles []File
	if status.Head != "" {
		current, err := r.loadManifest(status.Head)
		if err != nil {
			return err
		}
		currentFiles, err = r.manifestFiles(current)
		if err != nil {
			return err
		}
	}
	affectedSet := make(map[string]bool)
	for _, file := range currentFiles {
		affectedSet[file.Path] = true
	}
	for _, file := range targetFiles {
		affectedSet[file.Path] = true
	}
	affected := make([]string, 0, len(affectedSet))
	for path := range affectedSet {
		affected = append(affected, path)
	}
	sort.Strings(affected)

	txnDir := filepath.Join(r.MetaDir, "transactions",
		"checkout-"+strconv.Itoa(os.Getpid())+"-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	newDir := filepath.Join(txnDir, "new")
	backupDir := filepath.Join(txnDir, "backup")
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		return err
	}
	defer func() {
		// A committed transaction can always be removed. An uncommitted one is
		// deliberately left for recoverTransactions if rollback itself fails.
	}()

	for _, file := range targetFiles {
		if err := ctx.Err(); err != nil {
			_ = os.RemoveAll(txnDir)
			return err
		}
		staged, err := safeJoin(newDir, file.Path)
		if err != nil {
			_ = os.RemoveAll(txnDir)
			return err
		}
		if err := r.materializeFile(staged, file); err != nil {
			_ = os.RemoveAll(txnDir)
			return err
		}
	}

	journal := checkoutJournal{
		State: "prepared", Affected: affected, OriginallyThere: make(map[string]bool),
	}
	for _, path := range affected {
		workPath, err := safeJoin(r.Root, path)
		if err != nil {
			_ = os.RemoveAll(txnDir)
			return err
		}
		info, statErr := os.Lstat(workPath)
		if statErr == nil {
			if info.IsDir() {
				_ = os.RemoveAll(txnDir)
				return fmt.Errorf("cannot overwrite directory with tracked file: %s", path)
			}
			journal.OriginallyThere[path] = true
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			_ = os.RemoveAll(txnDir)
			return statErr
		}
	}
	journal.OldHead, journal.OldHeadExists, err = readOptional(filepath.Join(r.MetaDir, "HEAD"))
	if err != nil {
		_ = os.RemoveAll(txnDir)
		return err
	}
	journal.OldLegacy, journal.OldLegacyExists, err = readOptional(filepath.Join(r.MetaDir, "refs", "latest"))
	if err != nil {
		_ = os.RemoveAll(txnDir)
		return err
	}
	journal.OldIndex, journal.OldIndexExists, err = readOptional(filepath.Join(r.MetaDir, "index.json"))
	if err != nil {
		_ = os.RemoveAll(txnDir)
		return err
	}
	if headMode == headMove {
		head, headErr := r.Head()
		if headErr != nil {
			_ = os.RemoveAll(txnDir)
			return headErr
		}
		if head.Branch != "" {
			journal.OldBranchPath = filepath.ToSlash(filepath.Join("refs", "heads", head.Branch))
			branchPath := filepath.Join(r.MetaDir, filepath.FromSlash(journal.OldBranchPath))
			journal.OldBranch, journal.OldBranchExists, err = readOptional(branchPath)
			if err != nil {
				_ = os.RemoveAll(txnDir)
				return err
			}
		}
	}
	if err := writeJournal(txnDir, journal); err != nil {
		_ = os.RemoveAll(txnDir)
		return err
	}

	rollback := func(cause error) error {
		if rollbackErr := r.rollbackCheckout(txnDir, journal); rollbackErr != nil {
			return fmt.Errorf("%v; rollback also failed: %w", cause, rollbackErr)
		}
		return cause
	}
	for _, path := range affected {
		if !journal.OriginallyThere[path] {
			continue
		}
		workPath, _ := safeJoin(r.Root, path)
		backupPath, _ := safeJoin(backupDir, path)
		if err := os.MkdirAll(filepath.Dir(backupPath), 0o755); err != nil {
			return rollback(err)
		}
		if err := os.Rename(workPath, backupPath); err != nil {
			return rollback(err)
		}
	}
	for _, file := range targetFiles {
		workPath, _ := safeJoin(r.Root, file.Path)
		stagedPath, _ := safeJoin(newDir, file.Path)
		if err := os.MkdirAll(filepath.Dir(workPath), 0o755); err != nil {
			return rollback(err)
		}
		if err := os.Rename(stagedPath, workPath); err != nil {
			return rollback(err)
		}
	}
	for _, file := range currentFiles {
		if _, keep := targetMap[file.Path]; !keep {
			path, _ := safeJoin(r.Root, file.Path)
			removeEmptyParents(filepath.Dir(path), r.Root)
		}
	}

	if updateIndex {
		index := indexFile{Version: formatVersion, LogicalSize: logicalSize, Tree: targetTree, Files: append([]File(nil), targetFiles...)}
		if err := r.saveIndex(index); err != nil {
			return rollback(err)
		}
	}
	switch headMode {
	case headMove:
		err = r.setHead(targetID)
	case headAttach:
		err = r.setCheckoutHead(checkoutBranch, targetID)
	case headKeep:
		// HEAD and branch refs stay untouched; the caller (e.g. a conflicted
		// merge) records its own state separately.
	}
	if err != nil {
		return rollback(err)
	}
	journal.State = "committed"
	if err := writeJournal(txnDir, journal); err != nil {
		return rollback(err)
	}
	if err := os.RemoveAll(txnDir); err != nil {
		return fmt.Errorf("checkout completed but transaction cleanup failed: %w", err)
	}
	return nil
}

func (r *Repository) materializeFile(target string, file File) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fs.FileMode(file.Mode))
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		out.Close()
		if !ok {
			os.Remove(target)
		}
	}()
	hash := r.newHasher()
	var written int64
	for _, ref := range file.Chunks {
		data, err := r.getObject(ref.ID)
		if err != nil {
			return err
		}
		if len(data) != ref.Size {
			return fmt.Errorf("chunk %s size mismatch in %s", ref.ID, file.Path)
		}
		n, err := out.Write(data)
		if err != nil {
			return err
		}
		_, _ = hash.Write(data)
		written += int64(n)
	}
	if written != file.Size || hex.EncodeToString(hash.Sum(nil)) != file.SHA256 {
		return fmt.Errorf("materialized file checksum mismatch: %s", file.Path)
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func (r *Repository) recoverTransactions() error {
	root := filepath.Join(r.MetaDir, "transactions")
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		txnDir := filepath.Join(root, entry.Name())
		raw, err := os.ReadFile(filepath.Join(txnDir, checkoutJournalName))
		if errors.Is(err, fs.ErrNotExist) {
			if err := os.RemoveAll(txnDir); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		var journal checkoutJournal
		if err := json.Unmarshal(raw, &journal); err != nil {
			return fmt.Errorf("decode %s: %w", filepath.Join(txnDir, checkoutJournalName), err)
		}
		if journal.State == "committed" {
			if err := os.RemoveAll(txnDir); err != nil {
				return err
			}
			continue
		}
		if err := r.rollbackCheckout(txnDir, journal); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repository) rollbackCheckout(txnDir string, journal checkoutJournal) error {
	backupDir := filepath.Join(txnDir, "backup")
	for _, path := range journal.Affected {
		workPath, err := safeJoin(r.Root, path)
		if err != nil {
			return err
		}
		backupPath, err := safeJoin(backupDir, path)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(backupPath); err == nil {
			if info, statErr := os.Lstat(workPath); statErr == nil {
				if info.IsDir() {
					return fmt.Errorf("cannot roll back over directory: %s", path)
				}
				if err := os.Remove(workPath); err != nil {
					return err
				}
			} else if !errors.Is(statErr, fs.ErrNotExist) {
				return statErr
			}
			if err := os.MkdirAll(filepath.Dir(workPath), 0o755); err != nil {
				return err
			}
			if err := os.Rename(backupPath, workPath); err != nil {
				return err
			}
		} else if errors.Is(err, fs.ErrNotExist) && !journal.OriginallyThere[path] {
			if info, statErr := os.Lstat(workPath); statErr == nil && !info.IsDir() {
				if err := os.Remove(workPath); err != nil {
					return err
				}
				removeEmptyParents(filepath.Dir(workPath), r.Root)
			} else if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
				return statErr
			}
		} else if err != nil {
			return err
		}
	}
	if err := restoreOptional(filepath.Join(r.MetaDir, "HEAD"), journal.OldHead, journal.OldHeadExists); err != nil {
		return err
	}
	if err := restoreOptional(filepath.Join(r.MetaDir, "refs", "latest"), journal.OldLegacy, journal.OldLegacyExists); err != nil {
		return err
	}
	if err := restoreOptional(filepath.Join(r.MetaDir, "index.json"), journal.OldIndex, journal.OldIndexExists); err != nil {
		return err
	}
	if journal.OldBranchPath != "" {
		branchPath := filepath.Join(r.MetaDir, filepath.FromSlash(journal.OldBranchPath))
		if err := restoreOptional(branchPath, journal.OldBranch, journal.OldBranchExists); err != nil {
			return err
		}
	}
	return os.RemoveAll(txnDir)
}

func writeJournal(txnDir string, journal checkoutJournal) error {
	raw, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		return err
	}
	return atomicReplace(filepath.Join(txnDir, checkoutJournalName), append(raw, '\n'), 0o644)
}

func readOptional(path string) ([]byte, bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return raw, err == nil, err
}

func restoreOptional(path string, data []byte, exists bool) error {
	if !exists {
		err := os.Remove(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return atomicReplace(path, data, 0o644)
}

func removeEmptyParents(dir, stop string) {
	for !samePath(dir, stop) {
		err := os.Remove(dir)
		if err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}
