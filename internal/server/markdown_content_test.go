package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
	"loom/internal/workspace"
)

func TestMarkdownContentRevisionAndScope(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "markdown")
	ws := e.workspace(root)
	p := filepath.Join(root, "guide.md")
	original := "\ufeff# Title\r\n\r\n+ [X] Task\r\n\r\n~~~~js\r\nx\r\n~~~~\r\n"
	write(t, p, original)
	if err := os.Chmod(p, 0640); err != nil {
		t.Fatal(err)
	}
	target := func(path string) string { return "/api/files/content?ws=" + ws + "&path=" + url.QueryEscape(path) }
	match := func(revision string) reqOpt { return func(r *http.Request) { r.Header.Set("If-Match", revision) } }
	var first markdownSnapshot
	e.api("GET", target(p), nil, &first)
	if first.Text != original || first.Revision != markdownRevision([]byte(original)) {
		t.Fatalf("non-exact read: %+v", first)
	}
	for _, revision := range []string{"", "*"} {
		w := e.do("PUT", target(p), map[string]string{"text": "overwrite"}, bearer, match(revision))
		if w.Code != http.StatusPreconditionRequired {
			t.Fatalf("missing/bypass version %q: %d %s", revision, w.Code, w.Body)
		}
	}
	// An Agent writes after the page's GET. Its bytes survive a stale save.
	remote := original + "\r\nAgent changed\r\n"
	write(t, p, remote)
	w := e.do("PUT", target(p), map[string]string{"text": "local draft"}, bearer, match(first.Revision))
	var conflict struct{ Current markdownSnapshot }
	if w.Code != 409 || json.Unmarshal(w.Body.Bytes(), &conflict) != nil || conflict.Current.Text != remote {
		t.Fatalf("conflict: %d %s", w.Code, w.Body)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != remote {
		t.Fatalf("stale save overwrote disk: %q %v", b, err)
	}
	next := strings.Replace(remote, "Title", "Edited", 1)
	w = e.do("PUT", target(p), map[string]string{"text": next}, bearer, match(conflict.Current.Revision))
	if w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	var saved markdownSnapshot
	if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil || saved.Text != next || saved.Revision == first.Revision {
		t.Fatalf("save receipt: %s %v", w.Body, err)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != next {
		t.Fatalf("save bytes: %q %v", b, err)
	}
	if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0640 {
		t.Fatalf("mode not retained: %v %v", st, err)
	}
	// Saving unchanged content leaves the existing inode alone.
	before, _ := os.Stat(p)
	w = e.do("PUT", target(p), map[string]string{"text": next}, bearer, match(saved.Revision))
	after, _ := os.Stat(p)
	if w.Code != 200 || !os.SameFile(before, after) {
		t.Fatal("unchanged save replaced the file")
	}
	for _, entry := range []struct{ name, text string }{{"large.md", strings.Repeat("x", markdownMaxBytes+1)}, {"invalid.md", "a\xff"}, {"binary.md", "a\x00b"}, {"script.js", "x"}} {
		path := filepath.Join(root, entry.name)
		write(t, path, entry.text)
		if w := e.do("GET", target(path), nil, bearer); w.Code != 400 {
			t.Fatalf("invalid read %s: %d %s", entry.name, w.Code, w.Body)
		}
	}
	for _, body := range []any{map[string]string{"text": strings.Repeat("x", markdownMaxBytes+1)}, map[string]string{"text": "\x00"}, map[string]string{"other": "x"}, map[string]any{"text": nil}} {
		if w := e.do("PUT", target(p), body, bearer, match(saved.Revision)); w.Code != 400 {
			t.Fatalf("invalid save: %d %s", w.Code, w.Body)
		}
	}
	if err := os.Chmod(p, 0444); err != nil {
		t.Fatal(err)
	}
	if w := e.do("PUT", target(p), map[string]string{"text": "must not replace a read-only file"}, bearer, match(saved.Revision)); w.Code != 403 {
		t.Fatalf("read-only save: %d %s", w.Code, w.Body)
	}
	if err := os.Chmod(p, 0640); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	write(t, outside, "outside secret")
	link := filepath.Join(root, "escape.md")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{outside, link} {
		for _, method := range []string{"GET", "PUT"} {
			if w := e.do(method, target(path), map[string]string{"text": "evil"}, bearer, match(saved.Revision)); w.Code != 403 {
				t.Fatalf("scope %s %s: %d %s", method, path, w.Code, w.Body)
			}
		}
	}
	if w := e.do("PUT", target(p), map[string]string{"text": "evil"}, match(saved.Revision)); w.Code != 401 {
		t.Fatalf("unauthenticated write: %d", w.Code)
	}
	if paths, err := filepath.Glob(filepath.Join(root, ".argo-markdown-*")); err != nil || len(paths) != 0 {
		t.Fatalf("staging files leaked: %v %v", paths, err)
	}
}

func TestMarkdownConcurrentSaves(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "markdown-concurrent")
	ws := e.workspace(root)
	p := filepath.Join(root, "a.md")
	alias := filepath.Join(root, "alias.md")
	write(t, p, "base\n")
	if err := os.Link(p, alias); err != nil {
		t.Fatal(err)
	}
	target := func(p string) string { return "/api/files/content?ws=" + ws + "&path=" + url.QueryEscape(p) }
	var first markdownSnapshot
	e.api("GET", target(p), nil, &first)
	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for i, text := range []string{"one\n", "two\n"} {
		wg.Add(1)
		go func(path, text string) {
			defer wg.Done()
			w := e.do("PUT", target(path), map[string]string{"text": text}, bearer, func(r *http.Request) { r.Header.Set("If-Match", first.Revision) })
			codes <- w.Code
		}([]string{p, alias}[i], text)
	}
	wg.Wait()
	a, b := <-codes, <-codes
	if !(a == 200 && b == 409 || a == 409 && b == 200) {
		t.Fatalf("concurrent saves: %d, %d", a, b)
	}
	if data, err := os.ReadFile(p); err != nil || string(data) != "one\n" && string(data) != "two\n" {
		t.Fatalf("disk: %q %v", data, err)
	}
	aInfo, _ := os.Stat(p)
	bInfo, _ := os.Stat(alias)
	if !os.SameFile(aInfo, bInfo) {
		t.Fatal("concurrent saves split the linked inode")
	}
}

func TestMarkdownInstallDetectsLastMomentExternalWrite(t *testing.T) {
	// Simulate an external change after the handler's final pre-save read.
	// No timer, process race, or production test hook is required: the install
	// operation receives the expected revision and the actual displaced file.
	root := t.TempDir()
	write(t, filepath.Join(root, "guide.md"), "external changed at the boundary\n")
	write(t, filepath.Join(root, "candidate"), "local draft\n")
	parent, err := openCanonicalPath(root)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	metadata, err := os.Stat(filepath.Join(root, "guide.md"))
	if err != nil {
		t.Fatal(err)
	}
	keep, err := installMarkdown(parent, "guide.md", "candidate", markdownRevision([]byte("old base\n")), markdownRevision([]byte("local draft\n")), metadata)
	var conflict *markdownChanged
	if keep || !errors.As(err, &conflict) || conflict.current.Text != "external changed at the boundary\n" {
		t.Fatalf("boundary conflict: keep=%v err=%v", keep, err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "guide.md")); err != nil || string(b) != "external changed at the boundary\n" {
		t.Fatalf("external update lost: %q %v", b, err)
	}
	keep, err = installMarkdown(parent, "guide.md", "candidate", conflict.current.Revision, markdownRevision([]byte("local draft\n")), metadata)
	if keep || err != nil {
		t.Fatalf("current version install: %v %v", keep, err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "guide.md")); err != nil || string(b) != "local draft\n" {
		t.Fatalf("candidate not installed: %q %v", b, err)
	}
}

func TestMarkdownLinkedContent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "markdown-links")
	ws := e.workspace(root)
	p, alias, link := filepath.Join(root, "AGENTS.md"), filepath.Join(root, "CLAUDE.md"), filepath.Join(root, "link.md")
	write(t, p, "# shared rules\r\n")
	if err := os.Link(p, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("AGENTS.md", link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0640); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(p)
	target := func(p string) string { return "/api/files/content?ws=" + ws + "&path=" + url.QueryEscape(p) }
	match := func(revision string) reqOpt { return func(r *http.Request) { r.Header.Set("If-Match", revision) } }
	var snapshot markdownSnapshot
	e.api("GET", target(p), nil, &snapshot)
	for i, text := range []string{"\ufeff# longer\r\n\r\nextra rule\r\n", "# short\n", "", "restored\n"} {
		path := []string{p, alias, link, p}[i]
		w := e.do("PUT", target(path), map[string]string{"text": text}, bearer, match(snapshot.Revision))
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &snapshot) != nil || snapshot.Text != text || snapshot.Revision != markdownRevision([]byte(text)) {
			t.Fatalf("save through %s: %d %s", path, w.Code, w.Body)
		}
		for _, path := range []string{p, alias, link} {
			st, err := os.Stat(path)
			if err != nil || !sameMarkdownFile(before, st) {
				t.Fatalf("inode/ownership/mode/link count changed: %s %v %v", path, st, err)
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != text {
				t.Fatalf("alias content: %s %q %v", path, b, err)
			}
		}
	}
	if st, err := os.Lstat(link); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("save replaced symlink: %v %v", st, err)
	}
	write(t, alias, "external change through CLAUDE\n")
	w := e.do("PUT", target(p), map[string]string{"text": "stale local draft\n"}, bearer, match(snapshot.Revision))
	var conflict struct{ Current markdownSnapshot }
	if w.Code != 409 || json.Unmarshal(w.Body.Bytes(), &conflict) != nil || conflict.Current.Text != "external change through CLAUDE\n" {
		t.Fatalf("alias external conflict: %d %s", w.Code, w.Body)
	}
	locked, err := os.OpenFile(alias, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(locked.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	w = e.do("PUT", target(p), map[string]string{"text": "save while locked"}, bearer, match(conflict.Current.Revision))
	locked.Close()
	if w.Code != 409 || !strings.Contains(w.Body.String(), "无法锁定") {
		t.Fatalf("busy linked inode: %d %s", w.Code, w.Body)
	}
	for _, mode := range []os.FileMode{0444, 0400, 0460} {
		if mode == 0460 && os.Geteuid() == 0 {
			continue // root bypasses owner-write permissions.
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if w := e.do("PUT", target(link), map[string]string{"text": "must not save"}, bearer, match(conflict.Current.Revision)); w.Code != 403 {
			t.Fatalf("read-only mode %o: %d %s", mode, w.Code, w.Body)
		}
	}
	if b, err := os.ReadFile(alias); err != nil || string(b) != conflict.Current.Text {
		t.Fatalf("read-only/conflicting save changed alias: %q %v", b, err)
	}
	if paths, _ := filepath.Glob(filepath.Join(root, ".argo-markdown-*")); len(paths) != 0 {
		t.Fatalf("successful/rejected save leaked staging: %v", paths)
	}
}

func TestMarkdownContentMetadata(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "markdown-metadata")
	ws := e.workspace(root)
	for _, linked := range []bool{false, true} {
		for _, mode := range []os.FileMode{0640, 0755, os.ModeSetuid | os.ModeSetgid | os.ModeSticky | 0640} {
			name := fmt.Sprintf("linked-%t-mode-%o", linked, mode)
			t.Run(name, func(t *testing.T) {
				p := filepath.Join(root, name+".md")
				write(t, p, "before\n")
				groups, err := os.Getgroups()
				if err != nil {
					t.Fatal(err)
				}
				for _, group := range groups {
					if group != os.Getegid() {
						if err := os.Chown(p, -1, group); err != nil {
							t.Fatal(err)
						}
						break
					}
				}
				if err := os.Chmod(p, mode); err != nil {
					t.Fatal(err)
				}
				if linked {
					if err := os.Link(p, p+"-alias"); err != nil {
						t.Fatal(err)
					}
				}
				before, _ := os.Stat(p)
				link := p + ".link.md"
				if err := os.Symlink(filepath.Base(p), link); err != nil {
					t.Fatal(err)
				}
				target := "/api/files/content?ws=" + ws + "&path=" + url.QueryEscape(link)
				w := e.do("PUT", target, map[string]string{"text": "after\n"}, bearer, func(r *http.Request) { r.Header.Set("If-Match", markdownRevision([]byte("before\n"))) })
				if w.Code != 200 {
					t.Fatalf("save: %d %s", w.Code, w.Body)
				}
				after, err := os.Stat(p)
				if err != nil {
					t.Fatal(err)
				}
				a, b := before.Sys().(*syscall.Stat_t), after.Sys().(*syscall.Stat_t)
				if after.Mode() != before.Mode() || a.Uid != b.Uid || a.Gid != b.Gid || a.Nlink != b.Nlink {
					t.Fatalf("metadata changed: %v uid/gid=%d/%d -> %v uid/gid=%d/%d", before.Mode(), a.Uid, a.Gid, after.Mode(), b.Uid, b.Gid)
				}
				if st, err := os.Lstat(link); err != nil || st.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("metadata save replaced the symlink: %v %v", st, err)
				}
			})
		}
	}
}

func TestMarkdownContentConditionalETag(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "md-etag")
	ws := e.workspace(root)
	p := filepath.Join(root, "notes.md")
	write(t, p, "# Title\nhello\n")
	target := "/api/files/content?ws=" + ws + "&path=" + url.QueryEscape(p)

	first := e.do("GET", target, nil, bearer)
	if first.Code != http.StatusOK {
		t.Fatalf("first GET: %d %s", first.Code, first.Body)
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag header on GET /api/files/content")
	}
	second := e.do("GET", target, nil, bearer, func(r *http.Request) {
		r.Header.Set("If-None-Match", etag)
	})
	if second.Code != http.StatusNotModified || second.Body.Len() != 0 {
		t.Fatalf("conditional GET unchanged: code=%d body=%d", second.Code, second.Body.Len())
	}
	write(t, p, "# Title\nupdated\n")
	third := e.do("GET", target, nil, bearer, func(r *http.Request) {
		r.Header.Set("If-None-Match", etag)
	})
	if third.Code != http.StatusOK || third.Header().Get("ETag") == etag {
		t.Fatalf("conditional GET after change: code=%d etag=%q old=%q", third.Code, third.Header().Get("ETag"), etag)
	}
}

type markdownLinkedIO struct {
	*os.File
	readAt   func([]byte, int64) (int, error)
	writeAt  func([]byte, int64) (int, error)
	truncate func(int64) error
	syncFile func() error
}

func (f markdownLinkedIO) ReadAt(b []byte, off int64) (int, error) {
	if f.readAt != nil {
		return f.readAt(b, off)
	}
	return f.File.ReadAt(b, off)
}
func (f markdownLinkedIO) WriteAt(b []byte, off int64) (int, error) {
	if f.writeAt != nil {
		return f.writeAt(b, off)
	}
	return f.File.WriteAt(b, off)
}
func (f markdownLinkedIO) Truncate(size int64) error {
	if f.truncate != nil {
		return f.truncate(size)
	}
	return f.File.Truncate(size)
}
func (f markdownLinkedIO) Sync() error {
	if f.syncFile != nil {
		return f.syncFile()
	}
	return f.File.Sync()
}

func TestInstallLinkedMarkdown(t *testing.T) {
	for _, scenario := range []string{"success", "external-before", "external-after-backup", "replacement-before", "symlink-before", "readonly-before", "locked", "backup-collision", "partial-write", "truncate-error", "sync-error", "external-after-write", "replacement-after-write"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			p, alias := filepath.Join(root, "guide.md"), filepath.Join(root, "alias.md")
			const original, draft, external = "original content to preserve\n", "draft\n", "external change\n"
			write(t, p, original)
			if err := os.Link(p, alias); err != nil {
				t.Fatal(err)
			}
			parent, err := openCanonicalPath(root)
			if err != nil {
				t.Fatal(err)
			}
			defer parent.Close()
			f, err := os.OpenFile(p, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			base, metadata, err := readMarkdown(f)
			if err != nil {
				t.Fatal(err)
			}
			const temp = ".argo-markdown-draft"
			if err := stageMarkdown(parent, temp, draft, nil); err != nil {
				t.Fatal(err)
			}
			candidate, backup := filepath.Join(root, temp), filepath.Join(root, temp+"-original")
			assertRecovery := func() {
				t.Helper()
				for path, want := range map[string]string{candidate: draft, backup: original} {
					if b, err := os.ReadFile(path); err != nil || string(b) != want {
						t.Fatalf("missing exact recovery: %s %q %v", path, b, err)
					}
					if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
						t.Fatalf("recovery must be private: %s %v %v", path, st, err)
					}
				}
			}
			replace := func() {
				write(t, p+".new", external)
				if err := os.Rename(p+".new", p); err != nil {
					t.Fatal(err)
				}
			}
			file := markdownLinkedIO{File: f}
			switch scenario {
			case "external-before":
				write(t, alias, external)
			case "external-after-backup":
				file.readAt = func(b []byte, off int64) (int, error) {
					if _, err := os.Stat(backup); err == nil {
						write(t, alias, external)
					}
					return f.ReadAt(b, off)
				}
			case "replacement-before":
				replace()
			case "symlink-before":
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				write(t, p+".outside", external)
				if err := os.Symlink(p+".outside", p); err != nil {
					t.Fatal(err)
				}
			case "readonly-before":
				if err := os.Chmod(p, 0444); err != nil {
					t.Fatal(err)
				}
			case "locked":
				other, err := os.OpenFile(alias, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				if err := unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
					t.Fatal(err)
				}
			case "backup-collision":
				write(t, backup, "another recovery\n")
			case "partial-write":
				file.writeAt = func(b []byte, off int64) (int, error) {
					assertRecovery() // Persist both versions before the first mutation.
					n, err := f.WriteAt(b[:2], off)
					if err != nil {
						t.Fatal(err)
					}
					return n, unix.ENOSPC
				}
			case "truncate-error":
				file.truncate = func(int64) error { return unix.EIO }
			case "sync-error":
				file.syncFile = func() error { return unix.EIO }
			case "external-after-write":
				file.syncFile = func() error { write(t, alias, external); return f.Sync() }
			case "replacement-after-write":
				file.syncFile = func() error { replace(); return f.Sync() }
			}
			keep, err := installLinkedMarkdown(parent, "guide.md", temp, file, base, metadata, draft)
			var conflict *markdownChanged
			switch scenario {
			case "success":
				if keep || err != nil {
					t.Fatalf("save: keep=%v %v", keep, err)
				}
				for _, path := range []string{p, alias} {
					if b, err := os.ReadFile(path); err != nil || string(b) != draft {
						t.Fatalf("linked bytes: %s %q %v", path, b, err)
					}
					if st, err := os.Stat(path); err != nil || !sameMarkdownFile(metadata, st) {
						t.Fatalf("linked inode changed: %v %v", st, err)
					}
				}
			case "partial-write", "truncate-error", "sync-error", "external-after-write", "replacement-after-write":
				if !keep || err == nil || !strings.Contains(err.Error(), candidate) || !strings.Contains(err.Error(), backup) {
					t.Fatalf("failure must keep both recoveries: keep=%v %v", keep, err)
				}
				assertRecovery()
				st, statErr := os.Stat(alias)
				if statErr != nil || !os.SameFile(metadata, st) || st.Mode() != metadata.Mode() {
					t.Fatalf("failed save split the alias or changed metadata: %v %v", st, statErr)
				}
				wantLinks := uint64(2)
				if scenario == "replacement-after-write" {
					wantLinks = 1 // the external rename removed the public alias.
				}
				if got := uint64(st.Sys().(*syscall.Stat_t).Nlink); got != wantLinks {
					t.Fatalf("failed save link count: got %d want %d", got, wantLinks)
				}
				if strings.HasSuffix(scenario, "after-write") {
					if !errors.As(err, &conflict) || conflict.current.Text != external || conflict.recovery != candidate {
						t.Fatalf("post-write conflict: %v", err)
					}
					if b, err := os.ReadFile(p); err != nil || string(b) != external {
						t.Fatalf("rollback overwrote external content: %q %v", b, err)
					}
				}
			default:
				if keep || err == nil {
					t.Fatalf("pre-write refusal: keep=%v %v", keep, err)
				}
				want := original
				if strings.HasPrefix(scenario, "external-") {
					want = external
				}
				if b, err := os.ReadFile(alias); err != nil || string(b) != want {
					t.Fatalf("pre-write refusal changed linked bytes: %q %v", b, err)
				}
				if scenario == "symlink-before" && !errors.Is(err, workspace.ErrForbidden) {
					t.Fatalf("symlink not rejected: %v", err)
				}
				if scenario == "backup-collision" {
					if b, err := os.ReadFile(backup); err != nil || string(b) != "another recovery\n" {
						t.Fatalf("clobbered earlier recovery: %q %v", b, err)
					}
					return
				}
			}
			if !keep {
				if _, err := os.Stat(backup); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unused original recovery leaked: %v", err)
				}
			}
		})
	}
}

func TestStageMarkdownPreservesOwnership(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can chown the staging file to another owner")
	}
	// A real foreign UID makes chown fail without privileges. The system file
	// supplies metadata only; all writes stay inside the test directory.
	foreign, err := os.Stat("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	if foreign.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid()) {
		t.Skip("/bin/sh is owned by the test user")
	}
	root := t.TempDir()
	parent, err := openCanonicalPath(root)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	if err := stageMarkdown(parent, "candidate", "draft\n", foreign); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("unpreservable ownership must fail: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "candidate")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed staging leaked a different owner: %v", err)
	}
}

func TestMarkdownInstallRechecksIdentity(t *testing.T) {
	for _, change := range []string{"link", "mode", "replacement"} {
		t.Run(change, func(t *testing.T) {
			root := t.TempDir()
			p := filepath.Join(root, "guide.md")
			write(t, p, "base\n")
			before, _ := os.Stat(p)
			write(t, filepath.Join(root, "candidate"), "draft\n")
			parent, err := openCanonicalPath(root)
			if err != nil {
				t.Fatal(err)
			}
			defer parent.Close()
			switch change {
			case "link":
				if err := os.Link(p, p+"-alias"); err != nil {
					t.Fatal(err)
				}
			case "mode":
				if err := os.Chmod(p, 0444); err != nil {
					t.Fatal(err)
				}
			case "replacement":
				write(t, p+".new", "base\n")
				if err := os.Rename(p+".new", p); err != nil {
					t.Fatal(err)
				}
			}
			actual, _ := os.Stat(p)
			keep, err := installMarkdown(parent, "guide.md", "candidate", markdownRevision([]byte("base\n")), markdownRevision([]byte("draft\n")), before)
			var conflict *markdownChanged
			if keep || !errors.As(err, &conflict) || conflict.current.Text != "base\n" {
				t.Fatalf("boundary metadata change: keep=%v %v", keep, err)
			}
			after, _ := os.Stat(p)
			if !sameMarkdownFile(actual, after) {
				t.Fatal("rollback did not preserve the actual file")
			}
		})
	}
}
