package sessions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/providers"
)

// ScanStatus is independent of the index lock: even a cold, multi-GB scan
// leaves the history page responsive. The durable offsets remain in Index.
type ScanStatus struct {
	Scanning     bool              `json:"scanning"`
	Scanned      int               `json:"scanned"`
	Total        int               `json:"total"`
	Generation   uint64            `json:"generation"`
	Updated      time.Time         `json:"updated,omitzero"`
	Error        string            `json:"error,omitempty"`
	SourceErrors []SourceReadError `json:"sourceErrors,omitempty"`
}

type scanCompletion struct {
	done  chan struct{}
	err   error // read after done closes
	dirty bool  // pending changes this scan set out to publish
}

func (scan *scanCompletion) finish(err error) {
	scan.err = err
	close(scan.done)
}

// InvalidateVault expires the history cache on the next read. Live agents
// never start scans themselves, even when many turns arrive during a scan.
func (ix *Index) InvalidateVault() {
	ix.vaultMu.Lock()
	ix.vaultDirty = true
	ix.vaultMu.Unlock()
}

// Refresh coalesces background scans. Reopening a page within 30 seconds
// reuses the published index; an explicit refresh checks for appended files.
// When a scan is in progress, its channel closes after the last pass.
// A fresh snapshot needs no work and returns nil.
func (ix *Index) Refresh(ctx context.Context, force bool) <-chan struct{} {
	if scan, _ := ix.refresh(ctx, force); scan != nil {
		return scan.done
	}
	return nil
}

// Warm starts or joins the initial refresh and waits for it to finish.
func (ix *Index) Warm(ctx context.Context) error {
	if scan, _ := ix.refresh(ctx, false); scan != nil {
		<-scan.done
		return scan.err
	}
	return nil
}

// SnapshotAfterRefresh joins the current scan or starts a due refresh. A
// cold reader waits for the first complete snapshot. Once one exists, the
// reader waits at most wait. Cancelling ctx leaves scanCtx in charge of the
// background work.
func (ix *Index) SnapshotAfterRefresh(ctx, scanCtx context.Context, wait time.Duration) ([]Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var scanErr error
	if scan, cold := ix.refresh(scanCtx, false); scan != nil {
		var timeout <-chan time.Time
		if !cold {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			timeout = timer.C
		}
		select {
		case <-scan.done:
			if cold {
				scanErr = scan.err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout:
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if scanErr != nil {
		return nil, scanErr
	}
	list, _ := ix.Snapshot()
	return list, nil
}

func (ix *Index) refresh(ctx context.Context, force bool) (*scanCompletion, bool) {
	ix.vaultMu.Lock()
	defer ix.vaultMu.Unlock()
	purged := ix.purgePending()
	cold := ix.vaultStatus.Updated.IsZero() || purged
	if scan := ix.vaultRefresh; scan != nil {
		ix.vaultRescan = ix.vaultRescan || force || purged
		return scan, cold
	}
	if !force && !purged {
		if !cold && !ix.vaultDirty && time.Since(ix.vaultStatus.Updated) < 30*time.Second {
			return nil, false
		}
		if scan := ix.vaultScan; scan != nil {
			return scan, cold
		}
	}
	scan := &scanCompletion{done: make(chan struct{})}
	ix.vaultRefresh = scan
	ix.vaultStatus.Scanning = true
	go func() {
		for {
			err := ix.Scan(ctx)
			ix.vaultMu.Lock()
			// Title invalidation or a concurrent purge may arrive after this pass
			// read that session. Coalesce it into one further pass instead of
			// caching a stale publish for 30 seconds. Ordinary reads never queue
			// another pass.
			again := (ix.vaultRescan || ix.purgePending()) && err == nil && ctx.Err() == nil
			ix.vaultRescan = false
			if again {
				ix.vaultMu.Unlock()
				continue
			}
			ix.vaultRefresh = nil
			ix.vaultStatus.Scanning = ix.vaultScan != nil
			if err != nil {
				ix.vaultStatus.Error = err.Error()
			}
			scan.finish(err)
			ix.vaultMu.Unlock()
			return
		}
	}()
	return scan, cold
}

func (ix *Index) Snapshot() ([]Session, ScanStatus) {
	ix.vaultMu.Lock()
	defer ix.vaultMu.Unlock()
	status := ix.vaultStatus
	if ix.purgePending() {
		status.Updated = time.Time{}
		status.SourceErrors = nil
		return nil, status
	}
	status.SourceErrors = append([]SourceReadError(nil), status.SourceErrors...)
	return append([]Session{}, ix.vaultSnapshot...), status
}

// HasDuplicateSessionSource reports whether the published snapshot holds
// another record for (engine, id) with a SessionSource different from source,
// without cloning the entire snapshot slice.
func (ix *Index) HasDuplicateSessionSource(engine, id, source string) bool {
	ix.vaultMu.Lock()
	defer ix.vaultMu.Unlock()
	if ix.purgePending() {
		return false
	}
	for _, s := range ix.vaultSnapshot {
		if s.Engine == engine && s.ID == id && SessionSource(s) != source {
			return true
		}
	}
	return false
}

func (ix *Index) publishedFileSize(path string) int64 {
	ix.vaultMu.Lock()
	defer ix.vaultMu.Unlock()
	if st, ok := ix.lastPublishedStates[path]; ok {
		return st.size
	}
	return 0
}

func (ix *Index) clearVaultLocked(dirty bool) {
	ix.vaultMu.Lock()
	ix.vaultSnapshot = nil
	ix.lastPublishedStates = nil
	ix.vaultStatus.Updated = time.Time{}
	if dirty {
		ix.vaultDirty = true
	}
	ix.vaultGen++
	ix.vaultStatus.Generation = ix.vaultGen
	ix.vaultMu.Unlock()
}

func (ix *Index) resetVaultScanLocked() {
	ix.vaultMu.Lock()
	ix.vaultStatus.Scanned, ix.vaultStatus.Total, ix.vaultStatus.Error = 0, 0, ""
	ix.vaultStatus.SourceErrors = nil
	ix.vaultMu.Unlock()
}

// SnapshotGeneration is the stamp of the current published snapshot: it
// changes on every publishVault, including an unchanged-content rescan and
// the partial publishes of a cold scan. The history Vault keys its body-search
// cache on it, so an index republish always reruns a cached body search.
func (ix *Index) SnapshotGeneration() uint64 {
	ix.vaultMu.Lock()
	defer ix.vaultMu.Unlock()
	return ix.vaultGen
}

func (ix *Index) beginVaultScan() {
	ix.vaultMu.Lock()
	defer ix.vaultMu.Unlock()
	ix.vaultScan = &scanCompletion{done: make(chan struct{}), dirty: ix.vaultDirty}
	ix.vaultDirty = false
	ix.vaultStatus.Scanning, ix.vaultStatus.Scanned, ix.vaultStatus.Total, ix.vaultStatus.Error = true, 0, 0, ""
	ix.vaultStatus.SourceErrors = nil
}
func (ix *Index) endVaultScan(err error) {
	ix.vaultMu.Lock()
	defer ix.vaultMu.Unlock()
	// Refresh owns a queued pass until its goroutine releases it, including
	// the gap between an invalidated pass and its coalesced follow-up.
	ix.vaultStatus.Scanning = ix.vaultRefresh != nil
	if err != nil {
		// Retry unpublished turns on the next read. A failed manual scan
		// alone must not make every page read rescan a still-warm vault.
		ix.vaultDirty = ix.vaultDirty || ix.vaultScan.dirty
		ix.vaultStatus.Error = err.Error()
	} else {
		ix.vaultStatus.Updated = time.Now().UTC()
	}
	ix.vaultScan.finish(err)
	ix.vaultScan = nil
}
func (ix *Index) vaultTotal(n int) {
	ix.vaultMu.Lock()
	ix.vaultStatus.Total += n
	ix.vaultMu.Unlock()
}
func (ix *Index) vaultScanned(next map[string]*fileState) {
	ix.vaultScannedFrom(ix.states, next)
}

func (ix *Index) vaultScannedFrom(prevStates, next map[string]*fileState) {
	ix.vaultMu.Lock()
	ix.vaultStatus.Scanned++
	scanned := ix.vaultStatus.Scanned
	partial := ix.vaultStatus.Updated.IsZero() && scanned >= 32 && scanned&(scanned-1) == 0
	ix.vaultMu.Unlock()
	if partial && !ix.purgePending() {
		// Preserve cached rows while a cold process checks the remaining
		// files; progress must not briefly replace thousands of rows by 32.
		merged := make(map[string]*fileState, len(prevStates)+len(next))
		for path, st := range prevStates {
			merged[path] = st
		}
		for path, st := range next {
			merged[path] = st
		}
		ix.publishVault(merged)
	}
}

type publishedStateStamp struct {
	ptr         *fileState
	offset      int64
	size        int64
	modNano     int64
	messages    int
	root        bool
	interactive bool
	id          string
	customTitle string
	aiTitle     string
	summary     string
	firstPrompt string
}

func makePublishedStamp(st *fileState) publishedStateStamp {
	if st == nil {
		return publishedStateStamp{}
	}
	return publishedStateStamp{
		ptr:         st,
		offset:      st.Offset,
		size:        st.Size,
		modNano:     st.ModTime.UnixNano(),
		messages:    st.Messages,
		root:        st.Root,
		interactive: st.Interactive,
		id:          st.ID,
		customTitle: st.CustomTitle,
		aiTitle:     st.AITitle,
		summary:     st.Summary,
		firstPrompt: st.FirstPrompt,
	}
}

func samePublishedStates(states map[string]*fileState, prev map[string]publishedStateStamp) bool {
	if prev == nil || len(states) != len(prev) {
		return false
	}
	for k, st := range states {
		p, ok := prev[k]
		if !ok || p != makePublishedStamp(st) {
			return false
		}
	}
	return true
}

func (ix *Index) publishVault(states map[string]*fileState) {
	ix.vaultMu.Lock()
	if ix.vaultSnapshot != nil && samePublishedStates(states, ix.lastPublishedStates) {
		ix.vaultGen++
		ix.vaultStatus.Generation = ix.vaultGen
		ix.vaultMu.Unlock()
		return
	}
	ix.vaultMu.Unlock()

	list := make([]Session, 0, len(states))
	seen := make(map[sourceKey]int, len(states))
	for _, st := range states {
		if !safeID(st.ID) || !st.Root {
			continue
		}
		s := projectSession(st, nativeTitle(st))
		key := sessionSourceKey(s)
		if idx, exists := seen[key]; exists {
			list[idx] = s
			continue
		}
		seen[key] = len(list)
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].Updated.Equal(list[j].Updated) {
			return list[i].Updated.After(list[j].Updated)
		}
		if list[i].Engine != list[j].Engine {
			return list[i].Engine < list[j].Engine
		}
		if list[i].ID != list[j].ID {
			return list[i].ID < list[j].ID
		}
		return SessionSource(list[i]) < SessionSource(list[j])
	})
	publishedCopy := make(map[string]publishedStateStamp, len(states))
	for k, st := range states {
		publishedCopy[k] = makePublishedStamp(st)
	}
	ix.vaultMu.Lock()
	ix.vaultSnapshot = list
	ix.lastPublishedStates = publishedCopy
	ix.vaultGen++
	ix.vaultStatus.Generation = ix.vaultGen
	ix.vaultMu.Unlock()
}

var ErrUnownedRecord = errors.New("无法确认本地会话记录的归属，拒绝操作")

// LocalRecord only grants the indexed transcript under a declared native home.
// Symlinks within that home, special files and a replaced record are refused.
// HOME itself may have a canonical alias (/home -> /real/home).
func LocalRecord(s Session) (string, error) {
	if !recordOf(s.Engine, s.Home, s.Transcript) || !safeID(s.ID) {
		return "", ErrUnownedRecord
	}
	p, st, err := localRecordPath(s.Home, s.Transcript)
	if err != nil {
		return "", err
	}
	if stat, ok := st.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
		return "", ErrUnownedRecord
	}
	return p, nil
}

// A regular file can be read through a hard link. Only LocalRecord needs
// exclusive ownership of its inode.
func localRecordPath(nativeHome, transcript string) (string, os.FileInfo, error) {
	home, err := filepath.EvalSymlinks(nativeHome)
	if err != nil {
		return "", nil, err
	}
	rel, err := filepath.Rel(nativeHome, transcript)
	if err != nil {
		return "", nil, err
	}
	p := home
	var st os.FileInfo
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		p = filepath.Join(p, part)
		st, err = os.Lstat(p)
		if err != nil {
			return "", nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return "", nil, ErrUnownedRecord
		}
	}
	if !st.Mode().IsRegular() {
		return "", nil, ErrUnownedRecord
	}
	return p, st, nil
}

// RecordFingerprint binds a cleanup plan to one exact file version.
type RecordFingerprint struct {
	Path    string
	Size    int64
	ModTime time.Time
	Head    string
}

var ErrRecordChanged = errors.New("会话日志在清理计划生成后已变化，未移入回收站")

var ErrDeleteSourceChanged = errors.New("会话来源已变化，请刷新后重新确认删除")

// InspectRecord validates ownership and captures the current file fingerprint.
// An unchanged indexed head is reused; a changed file hashes only its head.
func InspectRecord(s Session) (RecordFingerprint, error) {
	p, err := LocalRecord(s)
	if err != nil {
		return RecordFingerprint{}, err
	}
	st, err := os.Stat(p)
	if err != nil {
		return RecordFingerprint{}, err
	}
	fp := RecordFingerprint{Path: p, Size: st.Size(), ModTime: st.ModTime(), Head: s.record.head}
	if providers.StampTranscript(st) != s.record.stamp || fp.Head == "" {
		fp.Head, err = headHash(p)
		if err != nil {
			return RecordFingerprint{}, err
		}
	}
	return fp, nil
}

// Delete moves one uniquely identified local transcript into Argo's recycle
// bin, never a directory, sidecar or caller-supplied path. The server also
// checks for live writers. source must identify the native record the user
// confirmed. The returned receipt restores it until ExpiresAt.
//
// guard runs after this call has waited for a running scan (honoring ctx) and
// before the record is checked and moved; the scan gate stays held, so no
// scan can change the state under it. A returned release runs after the move.
// The server takes the cross-process task launch lock there: a cold scan can
// take minutes, and that lock must not wait with it while other launches need
// it (session_vault.go deleteSession).
func (ix *Index) Delete(ctx context.Context, engine, id, source string, guard func() (release func(), err error)) (TrashEntry, error) {
	return ix.delete(ctx, engine, id, source, nil, guard)
}

// DeletePlanned additionally requires the record to be the exact version that
// the user reviewed in a cleanup plan.
func (ix *Index) DeletePlanned(ctx context.Context, engine, id string, expected RecordFingerprint, guard func() (release func(), err error)) (TrashEntry, error) {
	return ix.delete(ctx, engine, id, "", &expected, guard)
}

func (ix *Index) delete(ctx context.Context, engine, id, source string, expected *RecordFingerprint, guard func() (release func(), err error)) (TrashEntry, error) {
	gate := ix.scanSlot()
	select {
	case <-gate:
	case <-ctx.Done():
		return TrashEntry{}, ctx.Err()
	}
	defer func() { gate <- struct{}{} }()
	if guard != nil {
		release, err := guard()
		if err != nil {
			return TrashEntry{}, err
		}
		if release != nil {
			defer release()
		}
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	var target *fileState
	for _, st := range ix.states {
		if st.ID == id && st.Engine == engine && st.Root {
			if target != nil {
				return TrashEntry{}, ErrUnownedRecord
			}
			target = st
		}
	}
	if target == nil {
		return TrashEntry{}, os.ErrNotExist
	}
	s := projectSession(target, nativeTitle(target))
	// Compare with the record we will move, not the published snapshot: a
	// canceled cold scan may have published records not yet in ix.states.
	if expected == nil && source != SessionSource(s) {
		return TrashEntry{}, ErrDeleteSourceChanged
	}
	p, err := LocalRecord(s)
	if err != nil {
		return TrashEntry{}, err
	}
	st, err := os.Stat(p)
	if err != nil {
		return TrashEntry{}, err
	}
	head, err := headHash(p)
	if err != nil {
		return TrashEntry{}, err
	}
	if expected != nil {
		if p != expected.Path || st.Size() != expected.Size || !st.ModTime().Equal(expected.ModTime) || head != expected.Head {
			return TrashEntry{}, ErrRecordChanged
		}
	} else if st.Size() != target.Size || !st.ModTime().Equal(target.ModTime) || target.Size > 0 && head != target.Head {
		return TrashEntry{}, ErrUnownedRecord
	}
	if engine == "claude" && filepath.Base(p) != id+".jsonl" {
		return TrashEntry{}, ErrUnownedRecord
	}
	if engine == "codex" && codexMetaID(p) != id {
		return TrashEntry{}, ErrUnownedRecord
	}
	entry, err := ix.moveToTrash(ctx, s, p)
	if err != nil {
		return TrashEntry{}, err
	}
	if ix.purgePending() {
		ix.dropPurgedDeleteLocked()
		return entry, nil
	}
	startPurges := ix.purged.Load()
	delete(ix.states, target.Path)
	ix.unsaved = true
	ix.publishVault(ix.states)
	if err := saveCache(ix.cachePath, ix.states); err != nil {
		if purges.Load() != startPurges {
			ix.dropPurgedDeleteLocked()
			return entry, nil
		}
		// Use the same pinned, no-replace recovery chain even if the delete
		// request was canceled while saving the derived index.
		_, moveErr := ix.restoreTrash(context.Background(), entry.Token)
		if moveErr == nil {
			ix.states[target.Path] = target
			ix.publishVault(ix.states)
		}
		return TrashEntry{}, errors.Join(fmt.Errorf("保存索引失败：%w", err), moveErr)
	}
	if purges.Load() != startPurges {
		ix.dropPurgedDeleteLocked()
		return entry, nil
	}
	ix.unsaved = false
	return entry, nil
}

// dropPurgedDeleteLocked discards pre-purge in-memory state and any cache file
// written during a delete that raced with a purge, without rolling back the
// already-completed transcript move to trash. ix.mu is held.
func (ix *Index) dropPurgedDeleteLocked() {
	dropCacheFile(ix.cachePath)
	ix.states = nil
	ix.loaded = false
	ix.unsaved = false
	ix.clearVaultLocked(true)
}
