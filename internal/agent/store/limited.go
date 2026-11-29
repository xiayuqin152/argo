package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"loom/internal/agent/model"
	"loom/internal/paths"
)

// ManifestLimited keeps Manifest's version and identity checks without
// writing an upgrade back during an interactive metadata query.
func ManifestLimited(id string, limit int64) (model.Manifest, int64, error) {
	return manifestLimited(id, limit, false)
}

// ManifestReadOnlyLimited keeps bounded observations out of migrations,
// quarantine and global health state as well as the manifest cache.
func ManifestReadOnlyLimited(id string, limit int64) (model.Manifest, int64, error) {
	return manifestLimited(id, limit, true)
}

func manifestLimited(id string, limit int64, readOnly bool) (model.Manifest, int64, error) {
	dir, err := Dir(id)
	if err != nil {
		return model.Manifest{}, 0, err
	}
	manifestReads.Add(1)
	kind := *manifestKind
	kind.Lazy = true
	load := kind.LoadLimit
	if readOnly {
		load = kind.LoadReadOnlyLimit
	}
	doc, n, err := load(filepath.Join(dir, "manifest.json"), limit)
	m, err := decodeManifest(id, dir, doc, err, readOnly)
	return m, n, err
}

// ReadLimited is Read with a bounded regular-file read. In particular a
// binding FIFO cannot pin a scope query while waiting for its writer.
func ReadLimited(id, name string, value any, limit int64) (int64, error) {
	dir, err := Dir(id)
	if err != nil {
		return 0, err
	}
	if filepath.Base(name) != name || limit <= 0 {
		return 0, errors.New("invalid bounded state read")
	}
	f, err := paths.OpenRegular(filepath.Join(dir, name), os.O_RDONLY, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("记录超过读取上限（%d 字节）", limit)
	}
	if err == nil {
		err = json.Unmarshal(b, value)
	}
	if err != nil {
		return int64(len(b)), corruptError(dir, name, err)
	}
	return int64(len(b)), nil
}
