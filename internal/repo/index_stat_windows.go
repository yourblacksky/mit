//go:build windows

package repo

import (
	"io/fs"
	"syscall"
)

func statFromFileInfo(info fs.FileInfo) indexStat {
	stat := indexStat{
		Size:    info.Size(),
		MtimeNS: info.ModTime().UnixNano(),
		Mode:    uint32(info.Mode()),
	}
	if d, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		stat.CtimeNS = d.CreationTime.Nanoseconds()
	}
	return stat
}
