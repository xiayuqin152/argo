// Package statefile preserves invalid optional state before its owner resets it.
package statefile

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Warning is retained for the lifetime of the service that recovered the file.
type Warning struct {
	Component string `json:"component"`
	Reason    string `json:"reason"`
	Backup    string `json:"backup"`
	Message   string `json:"message"`
}

// Quarantine renames a regular state file without changing its bytes. A unique
// reserved name prevents an earlier backup from being overwritten. I/O errors
// are returned: callers must not reset data that could not be preserved.
func Quarantine(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("状态文件不是普通文件：%s", path)
	}
	if err := os.Chmod(path, 0600); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".invalid-"+time.Now().UTC().Format("20060102T150405.000000000Z")+"-*")
	if err != nil {
		return "", err
	}
	backup := f.Name()
	if err := f.Close(); err != nil {
		os.Remove(backup)
		return "", err
	}
	if err := os.Rename(path, backup); err != nil {
		os.Remove(backup)
		return "", err
	}
	return backup, nil
}
