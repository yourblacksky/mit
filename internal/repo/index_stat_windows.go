//go:build windows

package repo

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	fileBasicInfoClass = 0
	fileIDInfoClass    = 0x12

	// Windows FILETIME counts 100 ns ticks since 1601-01-01. Subtract the
	// Unix epoch before multiplying so the result fits in int64.
	windowsToUnixEpochTicks = int64(116_444_736_000_000_000)
)

var getFileInformationByHandleEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GetFileInformationByHandleEx")

type windowsFileBasicInfo struct {
	CreationTime   int64
	LastAccessTime int64
	LastWriteTime  int64
	ChangeTime     int64
	FileAttributes uint32
	_              uint32
}

type windowsFileIDInfo struct {
	VolumeSerialNumber uint64
	FileID             [16]byte
}

func statFromFileInfo(path string, info fs.FileInfo) indexStat {
	stat := indexStat{
		Size:    info.Size(),
		MtimeNS: info.ModTime().UnixNano(),
		Mode:    uint32(info.Mode()),
	}
	file, err := os.Open(path)
	if err != nil {
		return stat
	}
	defer file.Close()
	raw, err := file.SyscallConn()
	if err != nil {
		return stat
	}
	var basic windowsFileBasicInfo
	var id windowsFileIDInfo
	var queryErr error
	if err := raw.Control(func(handle uintptr) {
		if queryErr = queryWindowsFileInfo(handle, fileBasicInfoClass, unsafe.Pointer(&basic), unsafe.Sizeof(basic)); queryErr != nil {
			return
		}
		if queryErr = queryWindowsFileInfo(handle, fileIDInfoClass, unsafe.Pointer(&id), unsafe.Sizeof(id)); queryErr != nil {
			var legacy syscall.ByHandleFileInformation
			if queryErr = syscall.GetFileInformationByHandle(syscall.Handle(handle), &legacy); queryErr == nil {
				id.VolumeSerialNumber = uint64(legacy.VolumeSerialNumber)
				binary.LittleEndian.PutUint64(id.FileID[:8], uint64(legacy.FileIndexHigh)<<32|uint64(legacy.FileIndexLow))
			}
		}
	}); err != nil || queryErr != nil {
		return stat
	}
	runtime.KeepAlive(file)
	stat.CtimeNS = windowsFiletimeToUnixNS(basic.ChangeTime)
	stat.Inode = binary.LittleEndian.Uint64(id.FileID[:8])
	stat.FileID = fmt.Sprintf("%016x:%s", id.VolumeSerialNumber, hex.EncodeToString(id.FileID[:]))
	return stat
}

func queryWindowsFileInfo(handle uintptr, class uint32, output unsafe.Pointer, size uintptr) error {
	ok, _, callErr := getFileInformationByHandleEx.Call(handle, uintptr(class), uintptr(output), size)
	if ok != 0 {
		return nil
	}
	if callErr == syscall.Errno(0) {
		return syscall.EINVAL
	}
	return callErr
}

func windowsFiletimeToUnixNS(ticks int64) int64 {
	if ticks <= windowsToUnixEpochTicks {
		return 0
	}
	return (ticks - windowsToUnixEpochTicks) * 100
}

func statIdentityValid(stat indexStat) bool {
	return stat.CtimeNS != 0 && stat.FileID != ""
}
