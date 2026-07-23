package repo

import "time"

const formatVersion = 1

type Manifest struct {
	Version      int       `json:"version"`
	ID           string    `json:"id"`
	Parent       string    `json:"parent,omitempty"`
	MergeParents []string  `json:"merge_parents,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	Message      string    `json:"message,omitempty"`
	LogicalSize  int64     `json:"logical_size"`
	// Tree is the root tree object hash (version 2 manifests). Files is the
	// legacy inline file list (version 1 manifests). New commits always write
	// version 2; Files is kept populated in memory for convenience but is
	// omitted from stored version 2 snapshots.
	Tree  string `json:"tree,omitempty"`
	Files []File `json:"files,omitempty"`
}

type File struct {
	Path   string     `json:"path"`
	Mode   uint32     `json:"mode"`
	Size   int64      `json:"size"`
	SHA256 string     `json:"sha256"`
	Chunks []ChunkRef `json:"chunks,omitempty"`
}

type ChunkRef struct {
	ID   string `json:"id"`
	Size int    `json:"size"`
}

type CommitResult struct {
	Manifest       Manifest
	NewChunks      int
	NewStoredBytes int64
}

type Statistics struct {
	Snapshots    int
	Objects      int
	LogicalBytes int64
	StoredBytes  int64
}

func (s Statistics) DedupRatio() float64 {
	if s.StoredBytes == 0 {
		return 0
	}
	return float64(s.LogicalBytes) / float64(s.StoredBytes)
}

type VerifyResult struct {
	Snapshots int
	Objects   int
}
