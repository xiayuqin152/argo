package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/statefile"
)

func TestPrivateRunAndPathIsolation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{ID: "own-run", Version: 1}
	if err := Create(m); err != nil {
		t.Fatal(err)
	}
	dir, _ := Dir(m.ID)
	for _, path := range []string{dir, filepath.Join(dir, "manifest.json")} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0077 != 0 {
			t.Fatal("run state is accessible to other users")
		}
	}
	if _, err := Dir("../foreign"); err == nil {
		t.Fatal("run traversal accepted")
	}
	if err := Write(m.ID, "../foreign.json", m); err == nil {
		t.Fatal("state file traversal accepted")
	}
}

// 审计（测试稳定性）：Create 先建目录后写 manifest，并发的 List（历史、恢复、
// 会话占用检查）看到没有 manifest 的目录时不能整体失败——那是正在创建的 run。
func TestListSkipsARunThatIsStillBeingCreated(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := Create(model.Manifest{ID: "done-run", Version: 1}); err != nil {
		t.Fatal(err)
	}
	creating, _ := Dir("creating-run")
	if err := os.Mkdir(creating, 0700); err != nil { // Create between Mkdir and the manifest write
		t.Fatal(err)
	}
	runs, err := List()
	if err != nil || len(runs) != 1 || runs[0].ID != "done-run" {
		t.Fatalf("List = %+v, %v", runs, err)
	}
}

// D68: a manifest that exists but cannot be read is skipped and reported,
// never an error for the whole listing and never rewritten; it reads again
// once repaired. The state root is reached through a symlink (macOS /tmp).
func TestListIsolatesAnUnreadableManifest(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", link)
	if err := Create(model.Manifest{ID: "good-run", Version: 1}); err != nil {
		t.Fatal(err)
	}
	if got := Unreadable(); len(got) != 0 { // first call lists the store
		t.Fatalf("healthy store reported %+v", got)
	}
	for _, tc := range []struct {
		name  string
		write func(path string) error
	}{
		{"truncated JSON", func(p string) error { return os.WriteFile(p, []byte(`{"version":1,"id":"bad-run","cr`), 0600) }},
		{"cut inside a multibyte char", func(p string) error {
			b := []byte(`{"version":1,"id":"bad-run","title":"修`)
			return os.WriteFile(p, b[:len(b)-1], 0600)
		}},
		{"id of another run", func(p string) error { return os.WriteFile(p, []byte(`{"version":1,"id":"good-run"}`), 0600) }},
		{"not a regular file", func(p string) error { return os.Mkdir(p, 0700) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _ := Dir("bad-run")
			os.RemoveAll(dir)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "manifest.json")
			if err := tc.write(path); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(path)
			runs, broken, err := ListChecked()
			if err != nil || len(runs) != 1 || runs[0].ID != "good-run" {
				t.Fatalf("ListChecked = %+v, %v", runs, err)
			}
			if len(broken) != 1 || broken[0].Run != "bad-run" || broken[0].Path != path {
				t.Fatalf("broken = %+v", broken)
			}
			if msg := broken[0].Error(); !strings.Contains(msg, path) || strings.Contains(msg, "删除") {
				t.Fatalf("message %q must name the file and not ask to delete it", msg)
			}
			if got := Unreadable(); len(got) != 1 || got[0].Run != "bad-run" {
				t.Fatalf("health view %+v", got)
			}
			if after, _ := os.ReadFile(path); string(after) != string(before) {
				t.Fatal("unreadable manifest was rewritten")
			}
			os.RemoveAll(path)
			if err := Write("bad-run", "manifest.json", model.Manifest{Version: 1, ID: "bad-run"}); err != nil {
				t.Fatal(err)
			}
			if got := Unreadable(); len(got) != 0 { // repaired: gone without a full listing
				t.Fatalf("repaired run still reported: %+v", got)
			}
			if runs, _ := List(); len(runs) != 2 {
				t.Fatalf("repaired run not listed: %+v", runs)
			}
		})
	}
}

// ListChecked keeps the readable runs and names the unreadable one.
func TestListCheckedNamesUnreadableRuns(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := Create(model.Manifest{ID: "good-run", Version: 1}); err != nil {
		t.Fatal(err)
	}
	bad, _ := Dir("bad-run")
	if err := os.MkdirAll(bad, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "manifest.json"), []byte(`{"id":`), 0600); err != nil {
		t.Fatal(err)
	}
	runs, broken, err := ListChecked()
	if err != nil || len(runs) != 1 || runs[0].ID != "good-run" || len(broken) != 1 || broken[0].Run != "bad-run" {
		t.Fatalf("ListChecked = %+v, %+v, %v", runs, broken, err)
	}
}

// Durable state (a manifest, the attention marks) is forced to disk; a cache
// that is rewritten on every status line refresh and rebuilt from its source is
// not, so the process that writes it never waits for the disk.
func TestWriteCacheDoesNotSyncButWriteDoes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{ID: "cache-run", Version: 1}
	if err := Create(m); err != nil {
		t.Fatal(err)
	}
	before := Syncs()
	if err := Write(m.ID, "state.json", map[string]int{"n": 1}); err != nil {
		t.Fatal(err)
	}
	if got := Syncs() - before; got != 1 {
		t.Fatalf("Write synced %d times, want 1", got)
	}
	before = Syncs()
	if err := WriteCache(m.ID, "cache.json", map[string]int{"n": 2}); err != nil {
		t.Fatal(err)
	}
	if got := Syncs() - before; got != 0 {
		t.Fatalf("WriteCache synced %d times, want 0", got)
	}
	var read map[string]int
	if err := Read(m.ID, "cache.json", &read); err != nil || read["n"] != 2 {
		t.Fatalf("cache file after WriteCache: %v %v", read, err)
	}
	dir, _ := Dir(m.ID)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".write-") {
			t.Fatalf("a temporary file was left behind: %s", e.Name())
		}
	}
	if err := WriteCache(m.ID, "../x.json", 1); err == nil {
		t.Fatal("WriteCache accepted a path outside the run directory")
	}
}

// FT15-04: a listing reads only the manifests that changed since the last
// one; the others come from memory, and no caller can change them there.
// Each edit below defeats all checks but one: replaced by rename with the
// same size and time (file identity), edited in place with the same size
// (time), edited in place with the old time restored (size).
func TestListRereadsOnlyChangedManifests(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ids := []string{"run-a", "run-b", "run-c", "run-e", "run-f"}
	for _, id := range ids {
		if err := Create(model.Manifest{Version: 1, ID: id, Title: "x", Profile: model.Profile{Args: []string{"--x"}}}); err != nil {
			t.Fatal(err)
		}
	}
	path := func(id string) string { dir, _ := Dir(id); return filepath.Join(dir, "manifest.json") }
	list := func(wantReads int64) (map[string]model.Manifest, []*CorruptError) {
		t.Helper()
		before := manifestReads.Load()
		runs, broken, err := ListChecked()
		if err != nil {
			t.Fatal(err)
		}
		if got := manifestReads.Load() - before; got != wantReads {
			t.Fatalf("List read %d manifests, want %d", got, wantReads)
		}
		out := map[string]model.Manifest{}
		for _, m := range runs {
			out[m.ID] = m
		}
		return out, broken
	}
	list(5)
	runs, _ := list(0)
	runs["run-a"].Profile.Args[0] = "changed by a caller"
	if runs, _ = list(0); runs["run-a"].Profile.Args[0] != "--x" {
		t.Fatalf("a caller's change reached the cache: %+v", runs["run-a"].Profile)
	}

	edit := func(id, from, to string, keepTime bool) {
		t.Helper()
		info, _ := os.Stat(path(id))
		b, _ := os.ReadFile(path(id))
		if err := os.WriteFile(path(id), []byte(strings.Replace(string(b), from, to, 1)), 0600); err != nil {
			t.Fatal(err)
		}
		if keepTime {
			os.Chtimes(path(id), info.ModTime(), info.ModTime())
		}
	}
	info, _ := os.Stat(path("run-a"))
	b, _ := os.ReadFile(path("run-a"))
	tmp := path("run-a") + ".new"
	os.WriteFile(tmp, []byte(strings.Replace(string(b), `"x"`, `"a"`, 1)), 0600)
	os.Chtimes(tmp, info.ModTime(), info.ModTime())
	if err := os.Rename(tmp, path("run-a")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond) // past the coarse file-time tick
	edit("run-b", `"x"`, `"b"`, false)
	edit("run-e", `"x"`, `"e2"`, true)
	edit("run-f", `"version"`, `"vers`, false) // cached, then broken in place
	gone, _ := Dir("run-c")
	os.RemoveAll(gone)
	if err := Create(model.Manifest{Version: 1, ID: "run-d"}); err != nil {
		t.Fatal(err)
	}
	runs, broken := list(5) // a, b, e, f, d
	if len(runs) != 4 || runs["run-a"].Title != "a" || runs["run-b"].Title != "b" || runs["run-e"].Title != "e2" || runs["run-d"].ID == "" {
		t.Fatalf("listing after changes: %+v", runs)
	}
	if len(broken) != 1 || broken[0].Run != "run-f" {
		t.Fatalf("a cached run broken in place must be reported: %+v", broken)
	}
	list(1) // only the broken one is read again
	listed.Lock()
	kept := len(listed.runs)
	listed.Unlock()
	if kept != 4 {
		t.Fatalf("cache holds %d runs, want the 4 readable ones", kept)
	}
}

func TestManifestCacheModeCtimeAndTextRewritten(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := Create(model.Manifest{Version: 1, ID: "run-mode", Title: "abc"}); err != nil {
		t.Fatal(err)
	}
	dir, _ := Dir("run-mode")
	mf := filepath.Join(dir, "manifest.json")

	// Populate both caches.
	if _, _, err := ListChecked(); err != nil {
		t.Fatal(err)
	}
	if _, err := ManifestReadOnly("run-mode"); err != nil {
		t.Fatal(err)
	}

	// Same-inode, same-size, same-mtime edit must be detected via ctime.
	info, err := os.Stat(mf)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(mf)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(mf, []byte(strings.Replace(string(raw), `"abc"`, `"xyz"`, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(mf, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	got, err := ManifestReadOnly("run-mode")
	if err != nil || got.Title != "xyz" {
		t.Fatalf("ManifestReadOnly after same-size/mtime edit: %+v, %v", got, err)
	}
	if runs, broken, err := ListChecked(); err != nil || len(broken) != 0 || len(runs) != 1 || runs[0].Title != "xyz" {
		t.Fatalf("ListChecked after same-size/mtime edit: runs=%+v broken=%v err=%v", runs, broken, err)
	}
	if runs, broken, err := ListReadOnly(); err != nil || len(broken) != 0 || len(runs) != 1 || runs[0].Title != "xyz" {
		t.Fatalf("ListReadOnly after same-size/mtime edit: runs=%+v broken=%v err=%v", runs, broken, err)
	}

	// chmod 0000 must invalidate cached hits when running as non-root.
	if os.Geteuid() != 0 {
		if err := os.Chmod(mf, 0000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(mf, 0600)
		if _, err := ManifestReadOnly("run-mode"); err == nil {
			t.Fatal("ManifestReadOnly served cached manifest after chmod 0000")
		}
		if _, broken, err := ListChecked(); err != nil || len(broken) != 1 {
			t.Fatalf("ListChecked after chmod 0000: broken=%v err=%v", broken, err)
		}
		if _, broken, err := ListReadOnly(); err != nil || len(broken) != 1 {
			t.Fatalf("ListReadOnly after chmod 0000: broken=%v err=%v", broken, err)
		}
		if err := os.Chmod(mf, 0600); err != nil {
			t.Fatal(err)
		}
	}

	// Repopulate and verify statefile.TextRewritten clears both caches.
	if _, _, err := ListChecked(); err != nil {
		t.Fatal(err)
	}
	if _, err := ManifestReadOnly("run-mode"); err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()
	listed.Lock()
	nListed := len(listed.runs)
	listed.Unlock()
	readOnlyListed.Lock()
	nRO := len(readOnlyListed.runs)
	readOnlyListed.Unlock()
	if nListed != 0 || nRO != 0 {
		t.Fatalf("TextRewritten left cached entries: listed=%d readOnly=%d", nListed, nRO)
	}
}
