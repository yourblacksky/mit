package repo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sort"
)

// Verify checks the integrity of all snapshots and objects.
func (r *Repository) Verify(ctx context.Context) (VerifyResult, error) {
	var result VerifyResult
	manifests, err := r.List()
	if err != nil {
		return result, err
	}
	referenced := make(map[string]struct{})
	manifestByID := make(map[string]Manifest, len(manifests))
	for _, m := range manifests {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if r.manifestID(m) != m.ID {
			return result, fmt.Errorf("snapshot %s checksum mismatch", m.ID)
		}
		manifestByID[m.ID] = m
		result.Snapshots++
		if m.Version >= manifestVersionTree {
			if err := r.verifyTree(m.Tree, m.ID, referenced); err != nil {
				return result, err
			}
			continue
		}
		for _, file := range m.Files {
			var total int64
			for _, ref := range file.Chunks {
				total += int64(ref.Size)
				referenced[ref.ID] = struct{}{}
			}
			if total != file.Size {
				return result, fmt.Errorf("file size mismatch in snapshot %s: %s", m.ID, file.Path)
			}
		}
	}
	state := make(map[string]uint8, len(manifestByID))
	var visitManifest func(string) error
	visitManifest = func(id string) error {
		if id == "" {
			return nil
		}
		if state[id] == 1 {
			return fmt.Errorf("snapshot parent cycle at %s", id)
		}
		if state[id] == 2 {
			return nil
		}
		manifest, ok := manifestByID[id]
		if !ok {
			return fmt.Errorf("snapshot parent %s is missing", id)
		}
		state[id] = 1
		for _, parent := range manifestParents(manifest) {
			if err := visitManifest(parent); err != nil {
				return err
			}
		}
		state[id] = 2
		return nil
	}
	for id := range manifestByID {
		if err := visitManifest(id); err != nil {
			return result, err
		}
	}
	index, err := r.loadIndex()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return result, err
	}
	for _, file := range index.Files {
		var total int64
		for _, ref := range file.Chunks {
			total += int64(ref.Size)
			referenced[ref.ID] = struct{}{}
		}
		if total != file.Size {
			return result, fmt.Errorf("file size mismatch in index: %s", file.Path)
		}
	}
	records, err := r.lfsRecords()
	if err != nil {
		return result, err
	}
	for _, record := range records {
		for _, chunk := range record.Chunks {
			referenced[chunk.ID] = struct{}{}
		}
	}
	inventory, err := r.objectInventory()
	if err != nil {
		return result, err
	}
	for id := range referenced {
		if _, ok := inventory[id]; !ok {
			return result, fmt.Errorf("referenced object %s is missing", id)
		}
	}
	ids := make([]string, 0, len(inventory))
	for id := range inventory {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if _, err := r.getObject(id); err != nil {
			return result, err
		}
		result.Objects++
	}
	return result, nil
}
