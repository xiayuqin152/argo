package server

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeSized(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x", n)), 0600); err != nil {
		t.Fatal(err)
	}
}

// Every regular byte under the roots lands in exactly one item, by lstat
// only: an unreadable file is still sized, symlinks are not followed below a
// root, a symlinked root (the state root, an item's own directory) is resolved, names with glob characters and
// multi-byte names are ordinary, the legacy upload root joins uploads,
// worktrees are not walked, and an unreadable
// subtree only marks its own item.
func TestStoragePartitionsTheRootsByStat(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	base := filepath.Dir(e.home)
	realState := filepath.Join(base, "state")
	link := filepath.Join(base, "state-link")
	if err := os.Symlink(realState, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", link)
	data := filepath.Join(base, "da[t]a*")
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "run"))
	state := filepath.Join(realState, "loom")
	// What the server already wrote (ptyd socket, token…) is "other".
	pre := e.storage(t)

	writeSized(t, filepath.Join(state, "notes", "a.json"), 3)
	locked := filepath.Join(state, "notes", "locked.json")
	writeSized(t, locked, 4)
	os.Chmod(locked, 0)
	outside := filepath.Join(base, "outside.bin")
	writeSized(t, outside, 1000)
	os.Symlink(outside, filepath.Join(state, "notes", "link"))
	// An item root that is itself a symlink (a moved sessions directory) is
	// resolved, and its target is not counted again anywhere else.
	writeSized(t, filepath.Join(base, "sessions-real", "r1", "manifest.json"), 5)
	os.Symlink(filepath.Join(base, "sessions-real"), filepath.Join(state, "sessions"))
	writeSized(t, filepath.Join(state, "loomd.log"), 6)
	writeSized(t, filepath.Join(state, "loomd.log.1"), 7)
	writeSized(t, filepath.Join(state, "a[b]*?.log"), 8)
	writeSized(t, filepath.Join(state, "日志.log"), 9)
	writeSized(t, filepath.Join(state, "loomd.log.bak"), 10) // not a rotated log
	writeSized(t, filepath.Join(state, "browser", "downloads", "w1", "t1", "f.pdf"), 11)
	writeSized(t, filepath.Join(state, "browser", "tabs.json"), 12)
	// Uploads live in <state>/uploads (BG7-01); the pre-BG7-01 runtime root
	// still holds older ones and counts in the same item (BG67-03).
	writeSized(t, filepath.Join(state, "uploads", "2026-11-06", "0123456789abcdef", "shot.png"), 13)
	legacy := filepath.Join(base, "run", "loom", "uploads")
	writeSized(t, filepath.Join(legacy, "2026-11-01", "fedcba9876543210", "old.png"), 20)
	writeSized(t, filepath.Join(data, "loom", "bin", "v1", "argo"), 14)
	writeSized(t, filepath.Join(data, "loom", "worktrees", "repo", "big"), 1500)
	writeSized(t, filepath.Join(data, "loom", "browser", "profile", "Cookies"), 15)
	writeSized(t, filepath.Join(data, "loom", "stray"), 16)
	sealed := filepath.Join(state, "ledger", "sealed")
	writeSized(t, filepath.Join(sealed, "x"), 17)
	os.Chmod(sealed, 0)
	t.Cleanup(func() { os.Chmod(sealed, 0700) })

	got := e.storage(t)
	want := map[string][2]int64{ // bytes, files
		"notes": {7, 2}, "sessions": {5, 1}, "logs": {6 + 7 + 8 + 9, 4}, "downloads": {11, 1},
		"uploads": {13 + 20, 2}, "programs": {14, 1}, "legacyBrowser": {15, 1}, "otherData": {16, 1},
		"worktrees": {0, 0}, "ledger": {0, 0},
		"other": {pre["other"].Bytes + 10 + 12, int64(pre["other"].Files) + 2},
	}
	for id, w := range want {
		it := got[id]
		if it.Bytes != w[0] || int64(it.Files) != w[1] {
			t.Errorf("%s: %d bytes / %d files, want %d / %d", id, it.Bytes, it.Files, w[0], w[1])
		}
	}
	if up := got["uploads"]; up.Path != filepath.Join(link, "loom", "uploads") || len(up.Also) != 1 || up.Also[0] != legacy {
		t.Errorf("uploads roots: %q also %q", up.Path, up.Also)
	}
	if got["notes"].Path != filepath.Join(link, "loom", "notes") || got["uploads"].Clean != "expired" || !got["worktrees"].Unmeasured {
		t.Errorf("notes %+v uploads %+v worktrees %+v", got["notes"], got["uploads"], got["worktrees"])
	}
	if got["ledger"].Error == "" || got["notes"].Error != "" {
		t.Errorf("errors: ledger %q notes %q", got["ledger"].Error, got["notes"].Error)
	}
	if k := got["downloads"].Keep; k.Days != 7 || k.Per != "workspace" {
		t.Errorf("downloads keep %+v", k)
	}
}

func (e *env) storage(t *testing.T) map[string]storageItem {
	t.Helper()
	var v storageView
	e.api(http.MethodGet, "/api/storage", nil, &v)
	out := map[string]storageItem{}
	var sum int64
	for _, it := range v.Items {
		if _, dup := out[it.ID]; dup {
			t.Fatalf("duplicate item %s", it.ID)
		}
		out[it.ID] = it
		sum += it.Bytes
	}
	if sum != v.Bytes {
		t.Fatalf("total %d, items sum %d", v.Bytes, sum)
	}
	return out
}

// Clean runs only the owning module's expiry: in both upload roots an
// expired upload goes and a fresh one stays (BG67-03); a removal that fails
// is reported, not answered as done, and the retry finishes it (BG67-04); a
// failing Agent-downloads sweep reports its error and the next attempt
// succeeds; other items have no cleanup here.
func TestStorageCleanRunsTheModuleSweep(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	run := filepath.Join(filepath.Dir(e.home), "run")
	t.Setenv("XDG_RUNTIME_DIR", run)
	past := time.Now().Add(-uploadKeep - time.Hour)
	var expired []string
	for i, root := range []string{filepath.Join(filepath.Dir(e.home), "state", "loom", "uploads"), filepath.Join(run, "loom", "uploads")} {
		day := filepath.Join(root, "2026-10-01")
		old := filepath.Join(day, "00000000000000aa")
		writeSized(t, filepath.Join(old, "old.png"), 5)
		os.Chtimes(old, past, past)
		writeSized(t, filepath.Join(day, "00000000000000bb", "new.png"), 7+i)
		expired = append(expired, old)
	}

	// The legacy day directory cannot lose entries: the sweep fails there.
	sealed := filepath.Dir(expired[1])
	os.Chmod(sealed, 0500)
	t.Cleanup(func() { os.Chmod(sealed, 0700) })
	if w := e.do(http.MethodPost, "/api/storage/uploads/clean", nil, bearer); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "00000000000000aa") {
		t.Fatalf("failing upload sweep: %d %s", w.Code, w.Body)
	}
	os.Chmod(sealed, 0700)
	var it storageItem
	e.api(http.MethodPost, "/api/storage/uploads/clean", nil, &it)
	if it.ID != "uploads" || it.Bytes != 7+8 || it.Files != 2 {
		t.Fatalf("uploads after clean: %+v", it)
	}
	for _, old := range expired {
		if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expired upload kept: %v", err)
		}
	}

	calls := 0
	e.s.SweepDownloads = func() error {
		if calls++; calls == 1 {
			return errors.New("磁盘只读")
		}
		return nil
	}
	if w := e.do(http.MethodPost, "/api/storage/downloads/clean", nil, bearer); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "磁盘只读") {
		t.Fatalf("failing sweep: %d %s", w.Code, w.Body)
	}
	e.api(http.MethodPost, "/api/storage/downloads/clean", nil, &it)
	if calls != 2 || it.ID != "downloads" {
		t.Fatalf("retry: calls %d item %+v", calls, it)
	}
	for _, id := range []string{"checkpoints", "notes", "nope"} {
		if w := e.do(http.MethodPost, "/api/storage/"+id+"/clean", nil, bearer); w.Code != http.StatusBadRequest {
			t.Errorf("clean %s: %d", id, w.Code)
		}
	}
}
