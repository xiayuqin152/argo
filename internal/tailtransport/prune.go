package tailtransport

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

const staleTempMaxAge = 10 * time.Minute

func isTailcatBinaryName(name string) bool {
	if !strings.HasPrefix(name, "tailcat-") {
		return false
	}
	hexPart := strings.TrimPrefix(name, "tailcat-")
	if len(hexPart) != 24 {
		return false
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// pruneHelpers removes obsolete extracted tailcat-<24hex> binaries and stale
// .tailcat-* temp files in dir while preserving keepPath, any concurrently
// executing helper binary, symlinks, directories, and configuration files.
func pruneHelpers(dir, keepPath string) {
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	keepClean := filepath.Clean(keepPath)
	keepInfo, _ := os.Lstat(keepClean)
	now := time.Now()
	for _, e := range entries {
		name := e.Name()
		isBin := isTailcatBinaryName(name)
		isTmp := strings.HasPrefix(name, ".tailcat-")
		if !isBin && !isTmp {
			continue
		}
		full := filepath.Join(dir, name)
		if full == keepClean {
			continue
		}
		info, lerr := os.Lstat(full)
		if lerr != nil || !info.Mode().IsRegular() {
			continue
		}
		if keepInfo != nil && os.SameFile(info, keepInfo) {
			continue
		}
		if isTmp && now.Sub(info.ModTime()) < staleTempMaxAge {
			continue
		}
		removeIfUnusedExecutable(full)
	}
}
