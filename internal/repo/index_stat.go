package repo

import (
	"io/fs"
	"os"
	"reflect"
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
}

func statFromFileInfo(info fs.FileInfo) indexStat {
	stat := indexStat{
		Size:    info.Size(),
		MtimeNS: info.ModTime().UnixNano(),
		Mode:    uint32(info.Mode()),
	}
	value := reflect.ValueOf(info.Sys())
	for value.IsValid() && value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return stat
		}
		value = value.Elem()
	}
	if !value.IsValid() || value.Kind() != reflect.Struct {
		return stat
	}
	if inode := value.FieldByName("Ino"); inode.IsValid() && inode.CanUint() {
		stat.Inode = inode.Uint()
	}
	for _, name := range []string{"Ctimespec", "Ctim"} {
		timespec := value.FieldByName(name)
		if !timespec.IsValid() {
			continue
		}
		for timespec.Kind() == reflect.Pointer {
			if timespec.IsNil() {
				break
			}
			timespec = timespec.Elem()
		}
		if timespec.Kind() != reflect.Struct {
			continue
		}
		sec, nsec := timespec.FieldByName("Sec"), timespec.FieldByName("Nsec")
		if sec.IsValid() && sec.CanInt() && nsec.IsValid() && nsec.CanInt() {
			stat.CtimeNS = sec.Int()*1_000_000_000 + nsec.Int()
			break
		}
	}
	return stat
}

func (s indexStat) matches(other indexStat) bool {
	return s == other
}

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
		stats[file.Path] = statFromFileInfo(info)
	}
	return stats, nil
}
