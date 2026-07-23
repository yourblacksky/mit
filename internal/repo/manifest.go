package repo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// List returns all snapshots, newest first.
func (r *Repository) List() ([]Manifest, error) {
	entries, err := os.ReadDir(filepath.Join(r.MetaDir, "snapshots"))
	if err != nil {
		return nil, err
	}
	manifests := make([]Manifest, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		m, err := r.loadManifest(strings.TrimSuffix(entry.Name(), ".json"))
		if err != nil {
			return nil, err
		}
		manifests = append(manifests, m)
	}
	sort.Slice(manifests, func(i, j int) bool {
		return manifests[i].CreatedAt.After(manifests[j].CreatedAt)
	})
	return manifests, nil
}

// History returns the first-parent history reachable from revision.
func (r *Repository) History(revision string) ([]Manifest, error) {
	current, err := r.resolveManifest(revision)
	if err != nil {
		return nil, err
	}
	var history []Manifest
	seen := make(map[string]bool)
	for {
		if seen[current.ID] {
			return nil, fmt.Errorf("commit parent cycle detected at %s", current.ID)
		}
		seen[current.ID] = true
		history = append(history, current)
		if current.Parent == "" {
			return history, nil
		}
		current, err = r.loadManifest(current.Parent)
		if err != nil {
			return nil, err
		}
	}
}
func (r *Repository) resolveManifest(prefix string) (Manifest, error) {
	if pos := strings.LastIndexAny(prefix, "~^"); pos > 0 {
		base := prefix[:pos]
		operator := prefix[pos]
		countText := prefix[pos+1:]
		count := 1
		if countText != "" {
			parsed, err := strconv.Atoi(countText)
			if err != nil || parsed < 0 {
				return Manifest{}, fmt.Errorf("invalid ancestor expression %q", prefix)
			}
			count = parsed
		}
		current, err := r.resolveManifest(base)
		if err != nil {
			return Manifest{}, err
		}
		if operator == '^' {
			if count == 0 {
				return current, nil
			}
			parents := manifestParents(current)
			if count > len(parents) {
				return Manifest{}, fmt.Errorf("revision %q has no parent %d", base, count)
			}
			return r.loadManifest(parents[count-1])
		}
		for i := 0; i < count; i++ {
			if current.Parent == "" {
				return Manifest{}, fmt.Errorf("revision %q has no first parent at depth %d", base, i+1)
			}
			current, err = r.loadManifest(current.Parent)
			if err != nil {
				return Manifest{}, err
			}
		}
		return current, nil
	}
	if id, _, found, err := r.resolveNamedRef(prefix); err != nil {
		return Manifest{}, err
	} else if found {
		return r.loadManifest(id)
	}
	if len(prefix) == 64 && validHash(prefix) {
		return r.loadManifest(prefix)
	}
	entries, err := os.ReadDir(filepath.Join(r.MetaDir, "snapshots"))
	if err != nil {
		return Manifest{}, err
	}
	var match string
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".json")
		if strings.HasPrefix(id, prefix) {
			if match != "" {
				return Manifest{}, fmt.Errorf("ambiguous snapshot prefix %q", prefix)
			}
			match = id
		}
	}
	if match == "" {
		return Manifest{}, fmt.Errorf("snapshot %q not found", prefix)
	}
	return r.loadManifest(match)
}
func (r *Repository) loadManifest(id string) (Manifest, error) {
	var m Manifest
	raw, err := os.ReadFile(r.snapshotPath(id))
	if err != nil {
		return m, fmt.Errorf("read snapshot %s: %w", id, err)
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, fmt.Errorf("decode snapshot %s: %w", id, err)
	}
	if (m.Version != manifestVersionFlat && m.Version != manifestVersionTree) || m.ID != id {
		return m, fmt.Errorf("invalid snapshot %s", id)
	}
	if m.Version >= manifestVersionTree && !validHash(m.Tree) {
		return m, fmt.Errorf("snapshot %s has an invalid root tree", id)
	}
	return m, nil
}

// writeManifest stores a snapshot. Version 2 snapshots omit the inline file
// list; the file data lives in content-addressed tree/blob objects.
func (r *Repository) writeManifest(manifest Manifest) error {
	stored := manifest
	if stored.Version >= manifestVersionTree {
		stored.Files = nil
	}
	raw, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWrite(r.snapshotPath(manifest.ID), append(raw, '\n'), 0o444); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}
func (r *Repository) latestID() (string, error) {
	head, err := r.Head()
	if err != nil {
		return "", err
	}
	if head.ID == "" {
		return "", errors.New("repository has no snapshots")
	}
	return head.ID, nil
}
func (r *Repository) manifestID(m Manifest) string {
	copy := m
	copy.ID = ""
	if copy.Version >= manifestVersionTree {
		// Version 2 snapshots are content-addressed without the inline file
		// list; files are implied by the root tree hash.
		copy.Files = nil
	}
	raw, _ := json.Marshal(copy)
	return r.sum(raw)
}
func manifestParents(manifest Manifest) []string {
	parents := make([]string, 0, 1+len(manifest.MergeParents))
	if manifest.Parent != "" {
		parents = append(parents, manifest.Parent)
	}
	parents = append(parents, manifest.MergeParents...)
	return parents
}
