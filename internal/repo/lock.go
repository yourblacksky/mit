package repo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

type repositoryLock struct {
	path string
}

type lockInfo struct {
	PID       int       `json:"pid"`
	Hostname  string    `json:"hostname,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Command   string    `json:"command"`
}

func (r *Repository) lock(command string) (*repositoryLock, error) {
	path := filepath.Join(r.MetaDir, "LOCK")
	hostname, _ := os.Hostname()
	info := lockInfo{
		PID: os.Getpid(), Hostname: hostname, CreatedAt: time.Now().UTC(), Command: command,
	}
	raw, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			existing, _ := os.ReadFile(path)
			return nil, fmt.Errorf("repository is locked by another process (%s); if it crashed, remove %s",
				stringWithoutNewline(existing), path)
		}
		return nil, err
	}
	ok := false
	defer func() {
		file.Close()
		if !ok {
			os.Remove(path)
		}
	}()
	if _, err := file.Write(raw); err != nil {
		return nil, err
	}
	if err := file.Sync(); err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	lock := &repositoryLock{path: path}
	if err := r.recoverTransactions(); err != nil {
		_ = lock.Release()
		return nil, fmt.Errorf("recover interrupted transaction: %w", err)
	}
	ok = true
	return lock, nil
}

func (l *repositoryLock) Release() error {
	if l == nil || l.path == "" {
		return nil
	}
	err := os.Remove(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	l.path = ""
	return err
}

func stringWithoutNewline(data []byte) string {
	if len(data) == 0 {
		return "unknown owner"
	}
	for len(data) > 0 && (data[len(data)-1] == '\n' || data[len(data)-1] == '\r') {
		data = data[:len(data)-1]
	}
	return string(data)
}
