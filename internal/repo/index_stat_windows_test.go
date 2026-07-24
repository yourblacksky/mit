//go:build windows

package repo

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWindowsStatUsesChangeTimeAndFileID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "asset.bin")
	if err := os.WriteFile(path, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	first := statFromFileInfo(path, info)
	if first.CtimeNS == 0 || first.FileID == "" || first.Inode == 0 {
		t.Fatalf("native Windows identity is incomplete: %+v", first)
	}

	mtime := info.ModTime()
	time.Sleep(20 * time.Millisecond)
	if err := os.WriteFile(path, []byte("modified"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	second := statFromFileInfo(path, info)
	if first.matches(second) {
		t.Fatalf("same-size rewrite with restored mtime was not detected: first=%+v second=%+v", first, second)
	}
	if first.FileID != second.FileID {
		t.Fatalf("rewriting a file changed its stable ID: %q -> %q", first.FileID, second.FileID)
	}
}
