package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/store"
	"loom/internal/browser"
	"loom/internal/logrotate"
	"loom/internal/paths"
	"loom/internal/review"
	"loom/internal/statefile"
	"loom/internal/usagestats"
)

// GET /api/storage (FT14-02, Settings › 数据与隐私): what Argo keeps on this
// host, where, under which retention rule, and how big it is now. Sizes come
// from lstat only: no file is opened or read, and symlinks are never
// followed below an item's root (a symlinked root itself, such as macOS
// /tmp, is resolved first). Every byte under the state and data roots lands
// in exactly one item; what no named item claims is "other"/"otherData".
//
// POST /api/storage/{id}/clean runs the owning module's existing expiry
// sweep (uploads, Agent downloads) and answers the item measured again. No
// other item is cleaned here: checkpoints and worktrees have their own
// confirmed flows on the page.

// storageKeep is an item's retention rule; zero means kept until the user
// removes it.
type storageKeep struct {
	Days     int    `json:"days,omitempty"`     // removed this many days after the last write
	Newest   int    `json:"newest,omitempty"`   // only the newest N are kept, older ones removed
	Limit    int    `json:"limit,omitempty"`    // at most N; new ones are refused, nothing is removed
	MaxBytes int64  `json:"maxBytes,omitempty"` // size cap (oldest removed, or new writes refused)
	Files    int    `json:"files,omitempty"`    // rotated files per log, current one included
	Per      string `json:"per,omitempty"`      // the cap's scope: workspace | repo | kind | log | version
}

type storageItem struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	// Also are further roots measured into this item (the pre-BG7-01
	// runtime upload root).
	Also  []string    `json:"also,omitempty"`
	Bytes int64       `json:"bytes"`
	Files int         `json:"files"` // regular files
	Keep  storageKeep `json:"keep"`
	// Clean names the cleanup POST /api/storage/{id}/clean runs ("expired").
	Clean string `json:"clean,omitempty"`
	// Unmeasured items are listed without walking them (user code).
	Unmeasured bool   `json:"unmeasured,omitempty"`
	Error      string `json:"error,omitempty"`
}

type storageView struct {
	Host  string        `json:"host"`
	At    time.Time     `json:"at"`
	Bytes int64         `json:"bytes"` // sum of the measured items
	Items []storageItem `json:"items"`
}

// storageSpec is one item before measuring. A spec with match counts only
// the matching regular files directly in path (the logs in the state root).
type storageSpec struct {
	storageItem
	match func(name string) bool
}

var logName = regexp.MustCompile(`\.log(\.[0-9]+)?$`)

func (s *Server) storageSpecs() ([]storageSpec, error) {
	state, err := paths.StateDir()
	if err != nil {
		return nil, err
	}
	data, err := paths.DataDir()
	if err != nil {
		return nil, err
	}
	uploads, err := paths.UploadsDir()
	if err != nil {
		return nil, err
	}
	downloads, err := paths.BrowserDownloadsRoot()
	if err != nil {
		return nil, err
	}
	sessions, err := store.Root()
	if err != nil {
		return nil, err
	}
	in := func(dir, name string) string { return filepath.Join(dir, name) }
	ckKeep := 0
	if s.CheckpointKeep != nil {
		ckKeep = s.CheckpointKeep()
	}
	item := func(id, path string, keep storageKeep) storageSpec {
		return storageSpec{storageItem: storageItem{ID: id, Path: path, Keep: keep}}
	}
	specs := []storageSpec{
		{storageItem: storageItem{ID: "uploads", Path: uploads, Also: nonEmpty(legacyUploads()), Clean: "expired",
			Keep: storageKeep{Days: int(uploadKeep.Hours() / 24), MaxBytes: uploadCap}}},
		{storageItem: storageItem{ID: "downloads", Path: downloads, Clean: "expired",
			Keep: storageKeep{Days: int(browser.DownloadKeep.Hours() / 24), MaxBytes: browser.MaxDownloadTotalBytes, Per: "workspace"}}},
		item("notes", in(state, "notes"), storageKeep{Limit: review.MaxNotes, Per: "repo"}),
		item("checkpoints", in(state, "checkpoints"), storageKeep{Newest: ckKeep, Per: "kind"}),
		item("sessions", sessions, storageKeep{}),
		item("tasks", in(state, "tasks"), storageKeep{}),
		item("ledger", in(state, "ledger"), storageKeep{}),
		item("usage", in(state, "usage-stats.json"), storageKeep{Days: usagestats.HistoryDays}),
		{storageItem: storageItem{ID: "logs", Path: state,
			Keep: storageKeep{MaxBytes: logrotate.DefaultMaxSize, Files: logrotate.DefaultFiles, Per: "log"}},
			match: logName.MatchString},
		item("diag", in(state, "diag"), storageKeep{Newest: perfDiagKeep}),
		item("purge", in(state, "purge"), storageKeep{}),
		// FT28-03: the newest snapshot of each Mac, at most layoutMaxDevices.
		item("layouts", in(state, "layouts"), storageKeep{Newest: layoutMaxDevices, Per: "workspace"}),
		item("backups", in(state, "backups"), storageKeep{Newest: statefile.Keep, Per: "reason"}),
		item("other", state, storageKeep{}),
		// install.Layout keeps the running version and the one before it.
		item("programs", in(data, "bin"), storageKeep{Newest: 2, Per: "version"}),
		item("editor", in(data, "vscode"), storageKeep{}),
		item("editorData", in(data, "vscode-data"), storageKeep{}),
		// Chromium and its profile (cookies included) from the versions that
		// hosted the Agent browser on this machine; nothing reads them now.
		item("legacyBrowser", in(data, "browser"), storageKeep{}),
		{storageItem: storageItem{ID: "worktrees", Path: in(data, "worktrees"), Unmeasured: true}},
		item("otherData", data, storageKeep{}),
	}
	return specs, nil
}

// legacyUploads is where versions before BG7-01 kept uploads,
// $XDG_RUNTIME_DIR/loom/uploads, when it is still a real directory; else "".
// The upload code no longer reads or sweeps it (BG62-02, U082). Like
// legacyBrowser it is still data Argo left on this host, so the inventory
// shows it and 「清理过期」 expires it, only when the user asks (BG67-03).
func legacyUploads() string {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" || !filepath.IsAbs(base) {
		return ""
	}
	loom := filepath.Join(base, "loom")
	root := filepath.Join(loom, "uploads")
	for _, d := range []string{loom, root} {
		if info, err := os.Lstat(d); err != nil || !info.IsDir() {
			return ""
		}
	}
	return root
}

func nonEmpty(p string) []string {
	if p == "" {
		return nil
	}
	return []string{p}
}

// measureStorage measures specs in order. A directory walked for one item is
// skipped by every later one, so the "other" items listed last get exactly
// what nothing else claimed; a file-matching item excludes its files the
// same way.
func measureStorage(ctx context.Context, specs []storageSpec) ([]storageItem, error) {
	claimed := map[string]bool{} // resolved paths already counted or excluded
	resolve := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	for _, sp := range specs {
		if sp.Unmeasured {
			claimed[resolve(sp.Path)] = true
		}
	}
	out := make([]storageItem, 0, len(specs))
	for _, sp := range specs {
		it := sp.storageItem
		if it.Unmeasured {
			out = append(out, it)
			continue
		}
		root := resolve(it.Path)
		var err error
		if sp.match != nil {
			err = sizeMatching(root, sp.match, claimed, &it)
		} else {
			err = sizeTree(ctx, root, claimed, &it)
			claimed[root] = true
			for _, p := range it.Also {
				r := resolve(p)
				err = errors.Join(err, sizeTree(ctx, r, claimed, &it))
				claimed[r] = true
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			it.Error = err.Error()
		}
		out = append(out, it)
	}
	return out, nil
}

// sizeMatching counts the regular files directly in dir whose names match,
// and claims them.
func sizeMatching(dir string, match func(string) bool, claimed map[string]bool, it *storageItem) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !match(e.Name()) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if claimed[p] {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue // removed meanwhile
		}
		claimed[p] = true
		it.Bytes += info.Size()
		it.Files++
	}
	return nil
}

type cachedStorageSubtree struct {
	dirStamp    fileStamp
	markerStamp fileStamp
	cachedAt    time.Time
	bytes       int64
	files       int
}

const storageSubtreeCacheTTL = 60 * time.Second

var storageSubtreeCache = struct {
	mu      sync.Mutex
	entries map[string]cachedStorageSubtree
}{}

const maxStorageSubtreeCacheEntries = 16384

func hasClaimedUnder(dir string, claimed map[string]bool) bool {
	if len(claimed) == 0 {
		return false
	}
	prefix := dir + string(filepath.Separator)
	for c := range claimed {
		if c == dir || strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// sizeSettledChildren accelerates sizeTree on state/backups/<id> snapshot
// directories (60k+ write-once files) while walking fresh (<5s) or modified
// snapshots live.
func sizeSettledChildren(ctx context.Context, root, markerName string, claimed map[string]bool, it *storageItem) error {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	now := time.Now()
	var first error
	for _, e := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p := filepath.Join(root, e.Name())
		if claimed[p] {
			continue
		}
		if !e.IsDir() {
			if e.Type().IsRegular() {
				if info, ierr := e.Info(); ierr == nil {
					it.Bytes += info.Size()
					it.Files++
				}
			}
			continue
		}
		markerPath := filepath.Join(p, markerName)
		dirStamp := lstatAnyStamp(p)
		markerStamp := lstatAnyStamp(markerPath)
		settled := dirStamp.ok && markerStamp.ok &&
			now.Sub(time.Unix(0, dirStamp.mod)) >= 5*time.Second &&
			(dirStamp.ctimeSec == 0 || now.Sub(time.Unix(dirStamp.ctimeSec, dirStamp.ctimeNsec)) >= 5*time.Second) &&
			now.Sub(time.Unix(0, markerStamp.mod)) >= 5*time.Second &&
			(markerStamp.ctimeSec == 0 || now.Sub(time.Unix(markerStamp.ctimeSec, markerStamp.ctimeNsec)) >= 5*time.Second) &&
			!hasClaimedUnder(p, claimed)
		if settled {
			storageSubtreeCache.mu.Lock()
			cached, ok := storageSubtreeCache.entries[p]
			storageSubtreeCache.mu.Unlock()
			if ok && cached.dirStamp == dirStamp && cached.markerStamp == markerStamp && now.Sub(cached.cachedAt) < storageSubtreeCacheTTL {
				it.Bytes += cached.bytes
				it.Files += cached.files
				continue
			}
		}
		var sub storageItem
		subErr := sizeTreeRaw(ctx, p, claimed, &sub)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		it.Bytes += sub.Bytes
		it.Files += sub.Files
		if subErr != nil {
			if first == nil {
				first = subErr
			}
			continue
		}
		if settled && lstatAnyStamp(p) == dirStamp && lstatAnyStamp(markerPath) == markerStamp {
			storageSubtreeCache.mu.Lock()
			if storageSubtreeCache.entries == nil || len(storageSubtreeCache.entries) >= maxStorageSubtreeCacheEntries {
				storageSubtreeCache.entries = make(map[string]cachedStorageSubtree, 256)
			}
			storageSubtreeCache.entries[p] = cachedStorageSubtree{
				dirStamp:    dirStamp,
				markerStamp: markerStamp,
				cachedAt:    now,
				bytes:       sub.Bytes,
				files:       sub.Files,
			}
			storageSubtreeCache.mu.Unlock()
		}
	}
	return first
}

// sizeTree adds the regular files under root (a file root counts itself),
// skipping claimed paths. Unreadable subtrees are skipped and reported once.
func sizeTree(ctx context.Context, root string, claimed map[string]bool, it *storageItem) error {
	if claimed[root] {
		return nil
	}
	if it.ID == "backups" {
		return sizeSettledChildren(ctx, root, "manifest.json", claimed, it)
	}
	return sizeTreeRaw(ctx, root, claimed, it)
}

func sizeTreeRaw(ctx context.Context, root string, claimed map[string]bool, it *storageItem) error {
	if claimed[root] {
		return nil
	}
	var first error
	n := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if n++; n%1024 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if first == nil {
				first = err
			}
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if p != root && claimed[p] {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil // removed meanwhile
		}
		it.Bytes += info.Size()
		it.Files++
		return nil
	})
	if err != nil {
		return err
	}
	return first
}

func (s *Server) storageSummary(ctx context.Context) (storageView, error) {
	specs, err := s.storageSpecs()
	if err != nil {
		return storageView{}, err
	}
	items, err := measureStorage(ctx, specs)
	if err != nil {
		return storageView{}, err
	}
	host, _ := os.Hostname()
	v := storageView{Host: host, At: time.Now(), Items: items}
	for _, it := range items {
		v.Bytes += it.Bytes
	}
	return v, nil
}

func (s *Server) storage(w http.ResponseWriter, r *http.Request) {
	v, err := s.storageSummary(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) cleanStorage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	switch id {
	case "uploads":
		root, err := paths.UploadsDir()
		if err == nil {
			now := time.Now()
			err = cleanUploads(root, now)
			if legacy := legacyUploads(); legacy != "" {
				err = errors.Join(err, cleanUploads(legacy, now))
			}
		}
		if err != nil {
			fail(w, fmt.Errorf("部分过期上传没有删掉：%w", err))
			return
		}
	case "downloads":
		if s.SweepDownloads == nil {
			fail(w, invalid("Agent 浏览器未启用"))
			return
		}
		if err := s.SweepDownloads(); err != nil {
			fail(w, err)
			return
		}
	default:
		fail(w, invalid("「%s」没有可在这里执行的清理", id))
		return
	}
	v, err := s.storageSummary(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	for _, it := range v.Items {
		if it.ID == id {
			writeJSON(w, http.StatusOK, it)
			return
		}
	}
	fail(w, os.ErrNotExist)
}
