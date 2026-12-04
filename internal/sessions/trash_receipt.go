//go:build linux || darwin

package sessions

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

type trashReceipt struct {
	root     *recordRoot
	manifest recordPath
	entry    TrashEntry
	raw      []byte
}

func (r *trashReceipt) close()      { r.manifest.close(); r.root.close() }
func (r *trashReceipt) dir() string { return filepath.Dir(r.manifest.path) }

func (p recordPath) sibling(name string) recordPath {
	p.rel = filepath.Join(filepath.Dir(p.rel), name)
	p.path = filepath.Join(filepath.Dir(p.path), name)
	return p
}

const maxTrashManifestBytes = 1 << 20

func (ix *Index) openTrash(token string) (*trashReceipt, error) {
	if !validTrashToken(token) {
		return nil, os.ErrNotExist
	}
	path, err := ix.trashRoot()
	if err != nil {
		return nil, err
	}
	root, err := openRecordRoot(path)
	if err != nil {
		return nil, err
	}
	manifest, err := openRecordPath(root, filepath.Join(root.path, token, "manifest.json"))
	if err != nil {
		root.close()
		return nil, err
	}
	r := &trashReceipt{root: root, manifest: manifest}
	f, err := manifest.open(unix.O_RDONLY, 0)
	if err != nil {
		r.close()
		return nil, err
	}
	r.raw, err = io.ReadAll(io.LimitReader(f, maxTrashManifestBytes+1))
	err = errors.Join(err, f.Close())
	if err == nil && len(r.raw) > maxTrashManifestBytes {
		err = fmt.Errorf("manifest 超过大小上限（%d 字节）", maxTrashManifestBytes)
	}
	if err == nil {
		err = json.Unmarshal(r.raw, &r.entry)
	}
	entry := r.entry
	// This InPlace v1 kind has no migrations. Read from the pinned parent;
	// neither a broken nor a newer manifest is rewritten during recovery.
	if err != nil || entry.Version != trashManifest.Current || entry.Token != token || !safeID(entry.ID) || entry.Engine != "claude" && entry.Engine != "codex" || !filepath.IsAbs(entry.OriginalPath) || !filepath.IsAbs(entry.Home) {
		r.close()
		return nil, fmt.Errorf("回收站记录 %s 无效：%w", token, errors.Join(ErrUnownedRecord, err))
	}
	return r, nil
}

func (r *trashReceipt) writeNew() error {
	data, err := json.MarshalIndent(r.entry, "", "  ")
	if err != nil {
		return err
	}
	r.raw = append(data, '\n')
	return createTrashManifest(r.manifest, r.raw)
}

func createTrashManifest(path recordPath, data []byte) error {
	f, err := path.open(unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = path.parent.Sync()
	}
	return err
}

// The existing token identifies both possible EXDEV claims. No manifest field
// or journal is needed: a failed transfer keeps this receipt and its claim.
func nativeTrashClaim(entry TrashEntry) string {
	return filepath.Join(filepath.Dir(entry.OriginalPath), ".argo-trash-"+entry.Token, "record.jsonl")
}

func (r *trashReceipt) source(home *recordRoot) (recordPath, bool, error) {
	var found []recordPath
	claimed := false
	for _, candidate := range []struct {
		root *recordRoot
		path string
	}{
		{r.root, filepath.Join(r.dir(), "record.jsonl")},
		{r.root, filepath.Join(r.dir(), ".moving", "record.jsonl")},
		{home, nativeTrashClaim(r.entry)},
	} {
		if candidate.root == nil {
			continue
		}
		p, err := openRecordPath(candidate.root, candidate.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			var exists bool
			exists, err = p.exists()
			if !exists || err != nil {
				p.close()
				if err == nil {
					continue
				}
			}
		}
		if err != nil {
			for _, old := range found {
				old.close()
			}
			return recordPath{}, false, err
		}
		found = append(found, p)
		claimed = candidate.path != filepath.Join(r.dir(), "record.jsonl")
	}
	if len(found) != 1 {
		for _, old := range found {
			old.close()
		}
		if len(found) == 0 {
			return recordPath{}, false, os.ErrNotExist
		}
		return recordPath{}, false, fmt.Errorf("%w：回收站有未完成的复制，请保留收据和暂存日志", ErrRecordChanged)
	}
	return found[0], claimed, nil
}

// Never RemoveAll a pathname after publishing a record. An external source
// replacement must survive, and cleanup must not traverse a swapped parent.
func (r *trashReceipt) finish(expired bool) error {
	if err := r.manifest.checkParent(); err != nil {
		return err
	}
	items, err := r.manifest.parent.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.Name() != "manifest.json" && !(expired && item.Name() == "record.jsonl") {
			return fmt.Errorf("%w：回收站仍有日志或未完成的移动，收据已保留", ErrRecordChanged)
		}
	}
	if expired {
		if err := r.manifest.sibling("record.jsonl").remove(); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := r.manifest.remove(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := r.manifest.removeParent(); err != nil {
		// Rmdir atomically refuses a late file. Restore this receipt without
		// replacing anything another writer may have put at its name.
		restoreErr := createTrashManifest(r.manifest, r.raw)
		if errors.Is(restoreErr, os.ErrExist) {
			restoreErr = nil
		}
		return errors.Join(err, restoreErr)
	}
	return nil
}

func (r *trashReceipt) purge() error {
	home, err := openRecordRoot(r.entry.Home)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if home != nil {
		defer home.close()
	}
	source, claimed, err := r.source(home)
	if err == nil {
		source.close()
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if claimed {
		return fmt.Errorf("%w：未完成移动的日志与收据已保留", ErrRecordChanged)
	}
	return r.finish(true)
}
