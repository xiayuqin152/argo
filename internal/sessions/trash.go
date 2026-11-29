package sessions

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"loom/internal/paths"
	"loom/internal/statefile"
)

const DefaultTrashTTL = 7 * 24 * time.Hour

const (
	TrashPageDefault = 100
	TrashPageMax     = 200
)

// ErrTrashDestinationExists prevents a restore from replacing a newer record.
var ErrTrashDestinationExists = errors.New("原会话日志路径已存在，未覆盖")

// TrashEntry is the durable receipt needed to undo one native-record delete.
// The record itself lives beside this manifest as record.jsonl.
type TrashEntry struct {
	Version      int       `json:"version"`
	Token        string    `json:"token"`
	Engine       string    `json:"engine"`
	ID           string    `json:"id"`
	OriginalPath string    `json:"originalPath"`
	Home         string    `json:"home"`
	DeletedAt    time.Time `json:"deletedAt"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

// TrashListEntry is the public receipt; Home stays internal to restore.
type TrashListEntry struct {
	Token        string    `json:"token"`
	Engine       string    `json:"engine"`
	ID           string    `json:"id"`
	OriginalPath string    `json:"originalPath"`
	DeletedAt    time.Time `json:"deletedAt"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

type TrashPage struct {
	Entries    []TrashListEntry `json:"entries"`
	Total      int              `json:"total"`
	Offset     int              `json:"offset"`
	NextOffset int              `json:"nextOffset"`
	Warnings   []string         `json:"warnings,omitempty"`
}

var trashManifest = statefile.Register(statefile.Kind{
	Text: statefile.NoText, Name: "session-trash", Class: "sessions", Label: "历史会话回收站",
	Root: statefile.StateRoot, Glob: "session-trash/*/manifest.json", Current: 1, InPlace: true,
})

func (ix *Index) trashRoot() (string, error) {
	if ix.opts.TrashDir != "" {
		if !filepath.IsAbs(ix.opts.TrashDir) {
			return "", errors.New("session trash directory must be absolute")
		}
		return ix.opts.TrashDir, paths.PrivateDir(ix.opts.TrashDir)
	}
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "session-trash")
	return dir, paths.PrivateDir(dir)
}

func (ix *Index) trashNow() time.Time {
	if ix.opts.Now != nil {
		return ix.opts.Now()
	}
	return time.Now()
}

func (ix *Index) trashTTL() time.Duration {
	if ix.opts.TrashTTL > 0 {
		return ix.opts.TrashTTL
	}
	return DefaultTrashTTL
}

func validTrashToken(token string) bool {
	b, err := hex.DecodeString(token)
	return err == nil && len(b) == 12
}

func (ix *Index) readTrash(token string) (TrashEntry, string, error) {
	r, err := ix.openTrash(token)
	if err != nil {
		return TrashEntry{}, "", err
	}
	defer r.close()
	return r.entry, r.dir(), nil
}

// ListTrash reads manifests only. Expired records stay in place for the
// existing purge, and one broken record becomes a warning instead of hiding
// every other restorable session.
func (ix *Index) ListTrash(offset, limit int) (TrashPage, error) {
	if offset < 0 || limit <= 0 || limit > TrashPageMax {
		return TrashPage{}, fmt.Errorf("回收站分页参数无效：offset=%d limit=%d", offset, limit)
	}
	ix.trashMu.Lock()
	defer ix.trashMu.Unlock()
	root, err := ix.trashRoot()
	if err != nil {
		return TrashPage{}, err
	}
	items, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return TrashPage{Entries: []TrashListEntry{}}, nil
	}
	if err != nil {
		return TrashPage{}, err
	}
	now := ix.trashNow()
	entries := make([]TrashListEntry, 0, len(items))
	warnings := []string{}
	for _, item := range items {
		token := item.Name()
		if !validTrashToken(token) {
			continue
		}
		if item.Type()&os.ModeSymlink != 0 || !item.IsDir() {
			warnings = append(warnings, fmt.Sprintf("回收站记录 %s 不是有效目录，已跳过", token))
			continue
		}
		entry, _, err := ix.readTrash(token)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("回收站记录 %s 无法读取：%v", token, err))
			continue
		}
		if !now.Before(entry.ExpiresAt) {
			continue
		}
		entries = append(entries, TrashListEntry{Token: entry.Token, Engine: entry.Engine, ID: entry.ID, OriginalPath: entry.OriginalPath, DeletedAt: entry.DeletedAt, ExpiresAt: entry.ExpiresAt})
	}
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].DeletedAt.Equal(entries[j].DeletedAt) {
			return entries[i].DeletedAt.After(entries[j].DeletedAt)
		}
		return entries[i].Token < entries[j].Token
	})
	start := min(offset, len(entries))
	end := start + min(limit, len(entries)-start)
	page := TrashPage{Entries: entries[start:end], Total: len(entries), Offset: offset, Warnings: warnings}
	if end < len(entries) {
		page.NextOffset = end
	}
	return page, nil
}

func (ix *Index) moveToTrash(ctx context.Context, session Session, record string) (result TrashEntry, err error) {
	ix.trashMu.Lock()
	defer ix.trashMu.Unlock()
	path, err := ix.trashRoot()
	if err != nil {
		return TrashEntry{}, err
	}
	root, err := openRecordRoot(path)
	if err != nil {
		return TrashEntry{}, err
	}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		root.close()
		return TrashEntry{}, err
	}
	now := ix.trashNow().UTC()
	entry := TrashEntry{Version: 1, Token: hex.EncodeToString(random[:]), Engine: session.Engine, ID: session.ID, OriginalPath: record, Home: session.Home, DeletedAt: now, ExpiresAt: now.Add(ix.trashTTL())}
	if err := unix.Mkdirat(int(root.file.Fd()), entry.Token, 0700); err != nil {
		root.close()
		return TrashEntry{}, err
	}
	manifest, err := openRecordPath(root, filepath.Join(root.path, entry.Token, "manifest.json"))
	if err != nil {
		root.close()
		return TrashEntry{}, err
	}
	r := &trashReceipt{root: root, manifest: manifest, entry: entry}
	defer r.close()
	keep := false
	defer func() {
		if !keep {
			err = errors.Join(err, r.finish(true))
		}
	}()
	if err := r.writeNew(); err != nil {
		return TrashEntry{}, err
	}
	home, err := openRecordRoot(session.Home)
	if err != nil {
		return TrashEntry{}, err
	}
	defer home.close()
	source, err := openRecordPath(home, record)
	if err != nil {
		return TrashEntry{}, err
	}
	defer source.close()
	retained, err := moveRecord(ctx, source, manifest.sibling("record.jsonl"), ".argo-trash-"+entry.Token)
	keep = retained || err == nil
	if err != nil {
		return TrashEntry{}, err
	}
	return entry, nil
}

func restoreDestination(home *recordRoot, entry TrashEntry) (recordPath, error) {
	p, err := openRecordPath(home, entry.OriginalPath)
	if err != nil {
		return recordPath{}, err
	}
	exists, err := p.exists()
	if err != nil || exists {
		p.close()
		if exists {
			err = fmt.Errorf("%w：%s", ErrTrashDestinationExists, entry.OriginalPath)
		}
		return recordPath{}, err
	}
	return p, nil
}

// Restore puts an unexpired record back at its exact native path and rebuilds
// the derived index. An already occupied destination is never overwritten.
func (ix *Index) Restore(ctx context.Context, token string) (TrashEntry, error) {
	entry, err := ix.restoreTrash(ctx, token)
	if err != nil {
		return TrashEntry{}, err
	}
	// trashMu is deliberately not held while Scan takes ix.mu: Delete holds
	// ix.mu before moving a record into the same trash.
	if err := ix.Scan(ctx); err != nil {
		return TrashEntry{}, fmt.Errorf("会话已恢复，重建索引失败：%w", err)
	}
	return entry, nil
}

func (ix *Index) restoreTrash(ctx context.Context, token string) (TrashEntry, error) {
	ix.trashMu.Lock()
	defer ix.trashMu.Unlock()
	if err := ctx.Err(); err != nil {
		return TrashEntry{}, err
	}
	r, err := ix.openTrash(token)
	if err != nil {
		return TrashEntry{}, err
	}
	defer r.close()
	home, err := openRecordRoot(r.entry.Home)
	if err != nil {
		return TrashEntry{}, err
	}
	defer home.close()
	source, claimed, err := r.source(home)
	if err != nil {
		return TrashEntry{}, err
	}
	defer source.close()
	if !ix.trashNow().Before(r.entry.ExpiresAt) {
		if claimed {
			return TrashEntry{}, fmt.Errorf("%w：未完成移动的收据已保留", ErrRecordChanged)
		}
		if err := r.finish(true); err != nil {
			return TrashEntry{}, err
		}
		return TrashEntry{}, os.ErrNotExist
	}
	destination, err := restoreDestination(home, r.entry)
	if err != nil {
		return TrashEntry{}, err
	}
	defer destination.close()
	claimDir := ".moving"
	if claimed {
		claimDir = ""
	}
	if _, err := moveRecord(ctx, source, destination, claimDir); err != nil {
		return TrashEntry{}, err
	}
	if err := r.finish(false); err != nil {
		return TrashEntry{}, err
	}
	return r.entry, nil
}

// PurgeExpiredTrash permanently removes only entries whose durable TTL passed.
// Invalid manifests are reported and retained for inspection, never guessed at.
func (ix *Index) PurgeExpiredTrash() error {
	ix.trashMu.Lock()
	defer ix.trashMu.Unlock()
	root, err := ix.trashRoot()
	if err != nil {
		return err
	}
	items, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var failures []error
	for _, item := range items {
		if !item.IsDir() || !validTrashToken(item.Name()) {
			continue
		}
		r, err := ix.openTrash(item.Name())
		if err == nil {
			if !ix.trashNow().Before(r.entry.ExpiresAt) {
				err = r.purge()
			}
			r.close()
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// A cross-filesystem move first claims the mutable source by a same-filesystem
// atomic rename into a private directory. Only that private name is unlinked.
// claimDir is empty when resuming a claim identified by the durable receipt.
// retained tells Delete to keep its manifest if compensation could not finish.
func moveRecord(ctx context.Context, source, destination recordPath, claimDir string) (retained bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := trashRenameRecord(source, destination); err == nil {
		if claimDir == "" {
			return false, source.removeParent()
		}
		return false, nil
	} else if !errors.Is(err, syscall.EXDEV) {
		return false, err
	}
	captured := source
	if claimDir != "" {
		captured, err = source.claim(claimDir)
		if err != nil {
			return false, err
		}
		defer captured.close()
		if err := ctx.Err(); err != nil {
			return false, errors.Join(err, captured.removeParent())
		}
		if err := trashRenameRecord(source, captured); err != nil {
			return false, errors.Join(err, captured.removeParent())
		}
	}
	published := false
	defer func() {
		if err == nil || published || claimDir == "" {
			return
		}
		// Compensation ignores cancellation and refuses a new source pathname.
		if restoreErr := trashRenameRecord(captured, source); restoreErr != nil {
			retained = true
			err = errors.Join(err, fmt.Errorf("暂存日志及回收站收据已保留（%s）：%w", captured.path, restoreErr))
		} else {
			retained = false
			err = errors.Join(err, captured.removeParent())
		}
	}()
	// Preserve the logical source name for read instrumentation. The fd is
	// opened at the private claim, never at a mutable source pathname.
	readPath := captured
	readPath.path = source.path
	in, err := readPath.open(unix.O_RDONLY, 0)
	if err != nil {
		return true, err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return true, err
	}
	if !st.Mode().IsRegular() {
		return true, errors.New("会话日志不是普通文件")
	}
	// The destination copy is private too. A synchronizer may use the public
	// native path's .copying name; it must never become our cleanup target.
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return true, err
	}
	tmp, err := destination.claim(".argo-copy-" + hex.EncodeToString(random[:]))
	if err != nil {
		return true, err
	}
	defer tmp.close()
	pending := false
	defer func() {
		if pending {
			err = errors.Join(err, tmp.remove())
		}
		err = errors.Join(err, tmp.removeParent())
		if published && err != nil {
			retained = true
		}
	}()
	out, err := tmp.open(unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return true, err
	}
	pending = true // cleanup only a file this move created successfully
	defer out.Close()
	if _, err := io.Copy(out, trashCopyReader{ctx, recordReader(in)}); err != nil {
		return true, err
	}
	if err := out.Sync(); err != nil {
		return true, err
	}
	stamp := []unix.Timespec{unix.NsecToTimespec(st.ModTime().UnixNano()), unix.NsecToTimespec(st.ModTime().UnixNano())}
	if err := unix.UtimesNanoAt(int(tmp.parent.Fd()), tmp.base(), stamp, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return true, err
	}
	if err := out.Close(); err != nil {
		return true, err
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if err := trashRenameRecord(tmp, destination); err != nil {
		return true, err
	}
	pending = false // rename consumed this name; a later file is somebody else's
	published = true
	if err := captured.remove(); err != nil {
		return true, err
	}
	if err := captured.removeParent(); err != nil {
		return true, err
	}
	return false, nil
}

type trashCopyReader struct {
	context.Context
	io.Reader
}

func (r trashCopyReader) Read(p []byte) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
