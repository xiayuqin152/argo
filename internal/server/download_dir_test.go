package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"syscall"
	"testing"
	"time"

	"loom/internal/ptyd"
)

func dirURL(route, ws, path, terminal string, limits ...int64) string {
	q := url.Values{"ws": {ws}, "path": {path}, "terminal": {terminal}}
	if len(limits) == 2 {
		q.Set("files", strconv.FormatInt(limits[0], 10))
		q.Set("bytes", strconv.FormatInt(limits[1], 10))
	}
	return route + "?" + q.Encode()
}

func dirPlanOf(t *testing.T, w *httptest.ResponseRecorder) dirPlan {
	t.Helper()
	var p dirPlan
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil {
		t.Fatalf("plan: %d %s", w.Code, w.Body)
	}
	return p
}

// zipNames reads a zip body: entry name → content.
func zipNames(t *testing.T, body []byte) map[string]string {
	t.Helper()
	r, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("not a zip: %v", err)
	}
	out := map[string]string{}
	for _, f := range r.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		out[f.Name] = string(data)
	}
	return out
}

func waitPrinted(t *testing.T, e *env, id, path string) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if ok, _ := e.s.PTY.FileInRecentOutput(id, path); ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("PTY did not print " + path)
		}
	}
}

// FT131-03: what is zipped is decided per file inside the directory; links
// that leave it, non-regular files and link-to-directory entries are skipped
// and counted, the same count in the plan and on the zip response.
func TestDownloadDirZipsInsideFilesAndCountsSkips(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := filepath.Join(e.home, "workspace")
	dir := filepath.Join(root, "perf 1106")
	outside := filepath.Join(e.home, "secret.txt")
	write(t, outside, "secret")
	files := map[string]string{
		"summary.md":     "# 结果",
		"flame[1]*?.svg": "<svg/>",
		"子目录/火焰图-2.svg":  "二",
		"deep/a/b/c.txt": "c",
		"exec.sh":        "#!/bin/sh\n",
	}
	for name, body := range files {
		write(t, filepath.Join(dir, name), body)
	}
	os.Chmod(filepath.Join(dir, "exec.sh"), 0755)
	for link, target := range map[string]string{
		"inside-link.md": filepath.Join(dir, "summary.md"), // inside: zipped under the link's name
		"escape.txt":     outside,                          // outside the directory
		"up.txt":         filepath.Join(root, "x"),         // in the workspace but not in the directory
		"loop":           dir,                              // a directory
		"dangling":       filepath.Join(dir, "missing"),
	} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, "x"), "workspace")
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(root)

	p := dirPlanOf(t, e.do("GET", dirURL("/api/download/dir/plan", ws, dir, ""), nil, bearer))
	var size int64
	for _, b := range files {
		size += int64(len(b))
	}
	size += int64(len(files["summary.md"]))
	if p.Name != "perf 1106.zip" || p.Files != len(files)+1 || p.Bytes != size || p.Skipped != 5 || p.Confirm {
		t.Fatalf("plan: %+v (want %d files, %d bytes, 5 skipped)", p, len(files)+1, size)
	}
	w := e.do("GET", dirURL("/api/download/dir", ws, dir, ""), nil, bearer)
	if w.Code != 200 || w.Header().Get("X-Loom-Skipped") != "5" || w.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("zip: %d %v %s", w.Code, w.Header(), w.Body)
	}
	// The Mac checks that the zip ends with its end record (zipComplete).
	if body := w.Body.Bytes(); !bytes.Equal(body[len(body)-22:len(body)-18], []byte("PK\x05\x06")) || body[len(body)-2] != 0 || body[len(body)-1] != 0 {
		t.Fatalf("zip does not end with a comment-less end record: % x", body[len(body)-22:])
	}
	got := zipNames(t, w.Body.Bytes())
	want := map[string]string{"perf 1106/inside-link.md": files["summary.md"]}
	for name, body := range files {
		want["perf 1106/"+name] = body
	}
	if len(got) != len(want) {
		keys := []string{}
		for k := range got {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("entries: %q", keys)
	}
	for name, body := range want {
		if got[name] != body {
			t.Errorf("%s: %q, want %q", name, got[name], body)
		}
	}
	r, _ := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	for _, f := range r.File {
		if f.Name == "perf 1106/exec.sh" && f.Mode().Perm() != 0755 {
			t.Errorf("exec.sh mode %v", f.Mode())
		}
	}

	for _, tc := range []struct {
		path   string
		status int
	}{
		{filepath.Join(dir, "summary.md"), 400}, // a file is not a directory
		{e.home, 403}, {filepath.Join(root, "missing"), 404}, {"relative", 403},
		{filepath.Join(dir, "escape.txt"), 403},
	} {
		for _, route := range []string{"/api/download/dir/plan", "/api/download/dir"} {
			if w := e.do("GET", dirURL(route, ws, tc.path, ""), nil, bearer); w.Code != tc.status {
				t.Errorf("%s %s: %d, want %d", route, tc.path, w.Code, tc.status)
			}
		}
	}
	if w := e.do("GET", dirURL("/api/download/dir", ws, dir, ""), nil); w.Code != 401 {
		t.Errorf("no auth: %d", w.Code)
	}
}

// A temp directory is granted like a temp file: its own path (also with the
// trailing slash Agents print) in the terminal's recent output. A temp root
// itself is never zipped, and a hard-linked file inside is skipped.
func TestDownloadDirTempGrant(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _ := uploadEnv(t)
	root := filepath.Join(e.home, "workspace")
	write(t, filepath.Join(root, "x"), "workspace")
	ws := e.workspace(root)
	run := os.Getenv("XDG_RUNTIME_DIR")
	dir := filepath.Join(run, "perf-1106")
	write(t, filepath.Join(dir, "a.svg"), "a")
	write(t, filepath.Join(run, "secret.log"), "secret")
	if err := os.Link(filepath.Join(run, "secret.log"), filepath.Join(dir, "linked.log")); err != nil {
		t.Fatal(err)
	}
	printed := func(text, path string) string {
		info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "printf '%s\\n' \"$1\"; sleep 30", "sh", text}})
		if err != nil {
			t.Fatal(err)
		}
		waitPrinted(t, e, info.ID, path)
		return info.ID
	}
	slash := printed("结果在 `"+dir+"/` 里", dir+"/")
	child := printed(filepath.Join(dir, "a.svg"), filepath.Join(dir, "a.svg"))
	tempRoot := printed(run, run)
	if w := e.do("GET", dirURL("/api/download/dir/plan", ws, dir, ""), nil, bearer); w.Code != 403 {
		t.Fatalf("no terminal: %d", w.Code)
	}
	if w := e.do("GET", dirURL("/api/download/dir/plan", ws, dir, child), nil, bearer); w.Code != 403 {
		t.Fatalf("a printed child granted its directory: %d", w.Code)
	}
	if w := e.do("GET", dirURL("/api/download/dir/plan", ws, run, tempRoot), nil, bearer); w.Code != 403 {
		t.Fatalf("temp root: %d %s", w.Code, w.Body)
	}
	if p := dirPlanOf(t, e.do("GET", dirURL("/api/download/dir/plan", ws, dir, slash), nil, bearer)); p.Files != 1 || p.Skipped != 1 {
		t.Fatalf("temp plan: %+v", p)
	}
	w := e.do("GET", dirURL("/api/download/dir", ws, dir, slash), nil, bearer)
	if got := zipNames(t, w.Body.Bytes()); len(got) != 1 || got["perf-1106/a.svg"] != "a" {
		t.Fatalf("temp zip: %q", got)
	}
	// The single-file download keeps its exact rule: a slash does not widen it.
	if w := e.do("GET", downloadURL(ws, filepath.Join(dir, "a.svg"), slash), nil, bearer); w.Code != 403 {
		t.Fatalf("file under a printed directory: %d", w.Code)
	}
}

// Above the ask limits the page confirms the plan's numbers; the zip is
// refused when the directory grew past them after the confirmation, and
// nothing above the hard limits is zipped at all.
func TestDownloadDirConfirmedLimitsAndHardCap(t *testing.T) {
	if isolate(t) {
		return
	}
	defer func(f, mf int, b, mb int64) { dirAskFiles, dirMaxFiles, dirAskBytes, dirMaxBytes = f, mf, b, mb }(dirAskFiles, dirMaxFiles, dirAskBytes, dirMaxBytes)
	dirAskFiles, dirAskBytes, dirMaxFiles, dirMaxBytes = 2, 100, 4, 1000
	e := newEnv(t)
	root := filepath.Join(e.home, "workspace")
	dir := filepath.Join(root, "out")
	write(t, filepath.Join(dir, "1"), "a")
	write(t, filepath.Join(dir, "2"), "b")
	ws := e.workspace(root)
	plan := func() dirPlan {
		return dirPlanOf(t, e.do("GET", dirURL("/api/download/dir/plan", ws, dir, ""), nil, bearer))
	}
	get := func(limits ...int64) *httptest.ResponseRecorder {
		return e.do("GET", dirURL("/api/download/dir", ws, dir, "", limits...), nil, bearer)
	}
	if p := plan(); p.Confirm || get().Code != 200 {
		t.Fatalf("at the ask limit: %+v", p)
	}
	write(t, filepath.Join(dir, "3"), "c")
	p := plan()
	if !p.Confirm || p.Files != 3 {
		t.Fatalf("above the ask limit: %+v", p)
	}
	if w := get(); w.Code != 409 {
		t.Fatalf("unconfirmed: %d %s", w.Code, w.Body)
	}
	// Changed between the confirmation and the download.
	write(t, filepath.Join(dir, "4"), "d")
	if w := get(int64(p.Files), p.Bytes); w.Code != 409 || !bytes.Contains(w.Body.Bytes(), []byte("4 个文件")) {
		t.Fatalf("grew after confirm: %d %s", w.Code, w.Body)
	}
	p = plan()
	if w := get(int64(p.Files), p.Bytes); w.Code != 200 || len(zipNames(t, w.Body.Bytes())) != 4 {
		t.Fatalf("reconfirmed: %d", w.Code)
	}
	write(t, filepath.Join(dir, "5"), "e")
	for _, route := range []string{"/api/download/dir/plan", "/api/download/dir"} {
		if w := e.do("GET", dirURL(route, ws, dir, "", 99, 99999), nil, bearer); w.Code != 413 {
			t.Errorf("%s over the hard cap: %d %s", route, w.Code, w.Body)
		}
	}
	os.Remove(filepath.Join(dir, "5"))
	write(t, filepath.Join(dir, "4"), string(make([]byte, 1001)))
	if w := e.do("GET", dirURL("/api/download/dir/plan", ws, dir, ""), nil, bearer); w.Code != 413 {
		t.Errorf("bytes over the hard cap: %d", w.Code)
	}
}

// A file that changes while the zip streams aborts the response: the client
// sees a broken transfer, never a zip that ends cleanly with wrong content.
// The next download works.
func TestDownloadDirAbortsWhenAFileChangesMidStream(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := filepath.Join(e.home, "workspace")
	dir := filepath.Join(root, "out")
	write(t, filepath.Join(dir, "a.bin"), string(bytes.Repeat([]byte("a"), 64<<10)))
	write(t, filepath.Join(dir, "b.bin"), "bbbbbbbb")
	ws := e.workspace(root)
	srv := httptest.NewServer(e.s.Handler())
	defer srv.Close()
	fetch := func() ([]byte, error) {
		r, _ := http.NewRequest("GET", srv.URL+dirURL("/api/download/dir", ws, dir, ""), nil)
		r.Host = e.host
		bearer(r)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
		return io.ReadAll(resp.Body)
	}
	hook := func(name string) {
		if filepath.Base(name) == "b.bin" {
			os.Truncate(filepath.Join(dir, "b.bin"), 2)
		}
	}
	dirZipBeforeFile.Store(&hook)
	defer dirZipBeforeFile.Store(nil)
	if body, err := fetch(); err == nil {
		if _, zerr := zip.NewReader(bytes.NewReader(body), int64(len(body))); zerr == nil {
			t.Fatal("a shrunk file still produced a complete zip")
		}
		t.Fatal("the response ended cleanly")
	}
	dirZipBeforeFile.Store(nil)
	body, err := fetch()
	if err != nil {
		t.Fatal(err)
	}
	if got := zipNames(t, body); got["out/b.bin"] != "bb" || len(got["out/a.bin"]) != 64<<10 {
		t.Fatalf("retry: %d entries", len(got))
	}
}
