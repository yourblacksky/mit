//go:build unix

package repo

import (
	"io/fs"
	"reflect"
)

func statFromFileInfo(_ string, info fs.FileInfo) indexStat {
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

func statIdentityValid(stat indexStat) bool {
	return stat.Inode != 0 && stat.CtimeNS != 0
}
