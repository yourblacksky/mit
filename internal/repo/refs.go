package repo

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// HeadState describes where HEAD points: a branch or a detached commit.
type HeadState struct {
	ID       string
	Branch   string
	Detached bool
}

// Head returns the current HEAD state.
func (r *Repository) Head() (HeadState, error) {
	raw, err := os.ReadFile(filepath.Join(r.MetaDir, "HEAD"))
	if errors.Is(err, fs.ErrNotExist) {
		id, legacyErr := r.legacyLatestID()
		if legacyErr != nil {
			return HeadState{}, legacyErr
		}
		return HeadState{ID: id, Detached: true}, nil
	}
	if err != nil {
		return HeadState{}, err
	}
	value := strings.TrimSpace(string(raw))
	if strings.HasPrefix(value, "ref: ") {
		ref := strings.TrimPrefix(value, "ref: ")
		const heads = "refs/heads/"
		if !strings.HasPrefix(ref, heads) {
			return HeadState{}, fmt.Errorf("HEAD points to unsupported ref %q", ref)
		}
		name := strings.TrimPrefix(ref, heads)
		if err := validateRefName(name); err != nil {
			return HeadState{}, fmt.Errorf("invalid HEAD: %w", err)
		}
		idRaw, err := os.ReadFile(filepath.Join(r.MetaDir, filepath.FromSlash(ref)))
		if errors.Is(err, fs.ErrNotExist) {
			return HeadState{Branch: name}, nil // unborn branch
		}
		if err != nil {
			return HeadState{}, err
		}
		id := strings.TrimSpace(string(idRaw))
		if !validHash(id) {
			return HeadState{}, fmt.Errorf("branch %s contains an invalid commit id", name)
		}
		return HeadState{ID: id, Branch: name}, nil
	}
	if !validHash(value) {
		return HeadState{}, errors.New("HEAD contains an invalid commit id")
	}
	return HeadState{ID: value, Detached: true}, nil
}

// Branches lists the branch names and the current branch.
func (r *Repository) Branches() ([]string, string, error) {
	head, err := r.Head()
	if err != nil && !strings.Contains(err.Error(), "no snapshots") {
		return nil, "", err
	}
	names, err := r.listRefs("heads")
	if err != nil {
		return nil, "", err
	}
	return names, head.Branch, nil
}

// CreateBranch creates a branch at start (default HEAD) and returns the
// commit it points to.
func (r *Repository) CreateBranch(name, start string) (string, error) {
	if err := validateRefName(name); err != nil {
		return "", err
	}
	lock, err := r.lock("branch")
	if err != nil {
		return "", err
	}
	defer lock.Release()
	path := filepath.Join(r.MetaDir, "refs", "heads", filepath.FromSlash(name))
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("a branch named %q already exists", name)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	var id string
	if start == "" {
		head, err := r.Head()
		if err != nil {
			return "", err
		}
		id = head.ID
	} else {
		manifest, err := r.resolveManifest(start)
		if err != nil {
			return "", err
		}
		id = manifest.ID
	}
	if id == "" {
		return "", errors.New("not a valid object name: HEAD")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := atomicWrite(path, []byte(id+"\n"), 0o644); err != nil {
		return "", err
	}
	return id, nil
}

// DeleteBranch removes a branch.
func (r *Repository) DeleteBranch(name string) error {
	if err := validateRefName(name); err != nil {
		return err
	}
	lock, err := r.lock("branch -d")
	if err != nil {
		return err
	}
	defer lock.Release()
	head, err := r.Head()
	if err == nil && head.Branch == name {
		return fmt.Errorf("cannot delete branch %q checked out at %s", name, r.Root)
	}
	path := filepath.Join(r.MetaDir, "refs", "heads", filepath.FromSlash(name))
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("branch %q not found", name)
		}
		return err
	}
	removeEmptyParents(filepath.Dir(path), filepath.Join(r.MetaDir, "refs", "heads"))
	return nil
}

// Tags lists the tag names.
func (r *Repository) Tags() ([]string, error) {
	return r.listRefs("tags")
}

// CreateTag creates a tag at revision (default HEAD) and returns the commit
// it points to.
func (r *Repository) CreateTag(name, revision string) (string, error) {
	if err := validateRefName(name); err != nil {
		return "", err
	}
	lock, err := r.lock("tag")
	if err != nil {
		return "", err
	}
	defer lock.Release()
	if revision == "" {
		revision = "HEAD"
	}
	manifest, err := r.resolveManifest(revision)
	if err != nil {
		return "", err
	}
	path := filepath.Join(r.MetaDir, "refs", "tags", filepath.FromSlash(name))
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("tag %q already exists", name)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := atomicWrite(path, []byte(manifest.ID+"\n"), 0o644); err != nil {
		return "", err
	}
	return manifest.ID, nil
}

// DeleteTag removes a tag.
func (r *Repository) DeleteTag(name string) error {
	if err := validateRefName(name); err != nil {
		return err
	}
	lock, err := r.lock("tag -d")
	if err != nil {
		return err
	}
	defer lock.Release()
	path := filepath.Join(r.MetaDir, "refs", "tags", filepath.FromSlash(name))
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("tag %q not found", name)
		}
		return err
	}
	removeEmptyParents(filepath.Dir(path), filepath.Join(r.MetaDir, "refs", "tags"))
	return nil
}

func (r *Repository) listRefs(kind string) ([]string, error) {
	root := filepath.Join(r.MetaDir, "refs", kind)
	var names []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		names = append(names, filepath.ToSlash(rel))
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	sort.Strings(names)
	return names, err
}

func (r *Repository) readRef(kind, name string) (string, error) {
	if err := validateRefName(name); err != nil {
		return "", err
	}
	raw, err := os.ReadFile(filepath.Join(r.MetaDir, "refs", kind, filepath.FromSlash(name)))
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(raw))
	if !validHash(id) {
		return "", fmt.Errorf("%s %q contains an invalid commit id", kind, name)
	}
	return id, nil
}

func (r *Repository) resolveNamedRef(revision string) (id, branch string, found bool, err error) {
	if revision == "HEAD" || revision == "latest" {
		head, err := r.Head()
		return head.ID, head.Branch, err == nil, err
	}
	if id, err := r.readRef("heads", revision); err == nil {
		return id, revision, true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", "", false, err
	}
	if id, err := r.readRef("tags", revision); err == nil {
		return id, "", true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", "", false, err
	}
	return "", "", false, nil
}

func (r *Repository) setHead(id string) error {
	head, err := r.Head()
	if err != nil && !strings.Contains(err.Error(), "no snapshots") {
		return err
	}
	if head.Branch != "" {
		path := filepath.Join(r.MetaDir, "refs", "heads", filepath.FromSlash(head.Branch))
		if err := atomicReplace(path, []byte(id+"\n"), 0o644); err != nil {
			return err
		}
	} else {
		if err := atomicReplace(filepath.Join(r.MetaDir, "HEAD"), []byte(id+"\n"), 0o644); err != nil {
			return err
		}
	}
	return atomicReplace(filepath.Join(r.MetaDir, "refs", "latest"), []byte(id+"\n"), 0o644)
}

func (r *Repository) setCheckoutHead(branch, id string) error {
	value := id + "\n"
	if branch != "" {
		value = "ref: refs/heads/" + branch + "\n"
	}
	if err := atomicReplace(filepath.Join(r.MetaDir, "HEAD"), []byte(value), 0o644); err != nil {
		return err
	}
	return atomicReplace(filepath.Join(r.MetaDir, "refs", "latest"), []byte(id+"\n"), 0o644)
}

func (r *Repository) legacyLatestID() (string, error) {
	raw, err := os.ReadFile(filepath.Join(r.MetaDir, "refs", "latest"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", errors.New("repository has no snapshots")
		}
		return "", err
	}
	id := strings.TrimSpace(string(raw))
	if !validHash(id) {
		return "", errors.New("latest ref is invalid")
	}
	return id, nil
}

func validateRefName(name string) error {
	if name == "" || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") ||
		strings.Contains(name, "..") || strings.Contains(name, "//") ||
		strings.ContainsAny(name, " ~^:?*[\\") || strings.HasSuffix(name, ".") ||
		strings.HasSuffix(name, ".lock") || strings.Contains(name, "@{") {
		return fmt.Errorf("invalid ref name %q", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") {
			return fmt.Errorf("invalid ref name %q", name)
		}
	}
	return nil
}
