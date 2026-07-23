package repo

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Restore checks out the tree of revision into dest.
func (r *Repository) Restore(ctx context.Context, revision, dest string, force bool) (Manifest, error) {
	m, err := r.resolveManifest(revision)
	if err != nil {
		return Manifest{}, err
	}
	dest, err = filepath.Abs(dest)
	if err != nil {
		return Manifest{}, err
	}
	if samePath(dest, r.Root) || strings.HasPrefix(r.MetaDir, dest+string(os.PathSeparator)) {
		return Manifest{}, errors.New("refusing to restore over the repository or its parent")
	}
	if entries, readErr := os.ReadDir(dest); readErr == nil && len(entries) > 0 && !force {
		return Manifest{}, fmt.Errorf("destination %s is not empty (use --force)", dest)
	} else if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		return Manifest{}, readErr
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return Manifest{}, err
	}
	files, err := r.manifestFiles(m)
	if err != nil {
		return Manifest{}, err
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return Manifest{}, err
		}
		target, err := safeJoin(dest, file.Path)
		if err != nil {
			return Manifest{}, err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return Manifest{}, err
		}
		tmp, err := os.CreateTemp(filepath.Dir(target), ".mit-restore-*")
		if err != nil {
			return Manifest{}, err
		}
		tmpName := tmp.Name()
		ok := false
		func() {
			defer func() {
				tmp.Close()
				if !ok {
					os.Remove(tmpName)
				}
			}()
			hash := r.newHasher()
			writer := io.MultiWriter(tmp, hash)
			var written int64
			for _, ref := range file.Chunks {
				data, getErr := r.getObject(ref.ID)
				if getErr != nil {
					err = getErr
					return
				}
				if len(data) != ref.Size {
					err = fmt.Errorf("chunk %s size mismatch in %s", ref.ID, file.Path)
					return
				}
				n, writeErr := writer.Write(data)
				written += int64(n)
				if writeErr != nil {
					err = writeErr
					return
				}
			}
			if written != file.Size || hex.EncodeToString(hash.Sum(nil)) != file.SHA256 {
				err = fmt.Errorf("restored file checksum mismatch: %s", file.Path)
				return
			}
			if closeErr := tmp.Close(); closeErr != nil {
				err = closeErr
				return
			}
			if chmodErr := os.Chmod(tmpName, fs.FileMode(file.Mode)); chmodErr != nil {
				err = chmodErr
				return
			}
			if renameErr := os.Rename(tmpName, target); renameErr != nil {
				err = renameErr
				return
			}
			ok = true
		}()
		if err != nil {
			return Manifest{}, err
		}
	}
	return m, nil
}
