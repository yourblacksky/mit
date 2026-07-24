package repo

import (
	"os"
)

// indexStat is worktree-only metadata used to avoid re-reading files whose
// identity has not changed since they were staged. It deliberately lives in
// index.json rather than File/Blob so snapshots and object IDs stay portable
// and deterministic.
type indexStat struct {
	Size    int64  `json:"size"`
	MtimeNS int64  `json:"mtime_ns"`
	CtimeNS int64  `json:"ctime_ns"`
	Mode    uint32 `json:"mode"`
	Inode   uint64 `json:"inode"`
	FileID  string `json:"file_id,omitempty"`
}

func (s indexStat) matches(other indexStat) bool {
	return statIdentityValid(s) && statIdentityValid(other) && s == other
}

// statFromFileInfo is implemented in platform-specific files (index_stat_unix.go, index_stat_windows.go).

func worktreeStats(root string, files []File) (map[string]indexStat, error) {
	stats := make(map[string]indexStat, len(files))
	for _, file := range files {
		path, err := safeJoin(root, file.Path)
		if err != nil {
			return nil, err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		stats[file.Path] = statFromFileInfo(path, info)
	}
	return stats, nil
}
