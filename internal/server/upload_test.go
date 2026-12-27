package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/store"
	"loom/internal/paths"
)

type upFile struct {
	name, ctype string
	body        []byte
}

var testPNG = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 100)...)

func multipartBody(t *testing.T, files ...upFile) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("note", "plain fields are ignored")
	for _, f := range files {
		h := textproto.MIMEHeader{}
		// written by hand so names Go's writer would escape reach the server as is
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, strings.ReplaceAll(f.name, `"`, `\"`)))
		if f.ctype != "" {
			h.Set("Content-Type", f.ctype)
		}
		w, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(f.body)
	}
	mw.Close()
	return &buf, mw.FormDataContentType()
}

func (e *env) upload(target string, files []upFile, opts ...reqOpt) *httptest.ResponseRecorder {
	e.t.Helper()
	body, ctype := multipartBody(e.t, files...)
	r := httptest.NewRequest(http.MethodPost, target, body)
	r.Host = e.host
	r.Header.Set("Content-Type", ctype)
	for _, o := range opts {
		o(r)
	}
	w := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(w, r)
	return w
}

func postRaw(e *env, target string, body []byte, opts ...reqOpt) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	r.Host = e.host
	r.Header.Set("Content-Type", "application/octet-stream")
	for _, o := range opts {
		o(r)
	}
	w := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(w, r)
	return w
}

// uploadEnv gives the test a private runtime directory and returns the
// uploads root (<state>/uploads).
func uploadEnv(t *testing.T) (*env, string) {
	e := newEnv(t)
	runtime := filepath.Join(e.home, "run")
	os.MkdirAll(runtime, 0700)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	root, err := paths.UploadsDir()
	if err != nil {
		t.Fatal(err)
	}
	return e, root
}

func decodeUploads(t *testing.T, w *httptest.ResponseRecorder) []uploaded {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	var out []uploaded
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// storedDirs lists the <date>/<random> directories under root.
func storedDirs(root string) []string {
	m, _ := filepath.Glob(filepath.Join(root, "*", "*"))
	return m
}

var randDirRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}/[0-9a-f]{16}$`)

func TestUploadStoresPrivateFiles(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	text := []byte("hello\n")
	out := decodeUploads(t, e.upload("/api/upload", []upFile{{"notes.txt", "text/plain", text}, {"shot.png", "image/png", testPNG}}, bearer))
	if len(out) != 2 || out[0].Name != "notes.txt" || out[0].Size != int64(len(text)) || out[1].Name != "shot.png" || out[1].Size != int64(len(testPNG)) {
		t.Fatalf("result %+v", out)
	}
	for i, f := range out {
		rel, err := filepath.Rel(root, filepath.Dir(f.Path))
		if err != nil || !randDirRE.MatchString(rel) || filepath.Base(f.Path) != f.Name {
			t.Fatalf("%s is not <uploads>/<date>/<random>/<name> (%s)", f.Path, rel)
		}
		if !strings.HasPrefix(rel, time.Now().Format("2006-01-02")) {
			t.Fatalf("date dir %s", rel)
		}
		want := [][]byte{text, testPNG}[i]
		if b, _ := os.ReadFile(f.Path); !bytes.Equal(b, want) {
			t.Fatalf("content of %s", f.Path)
		}
	}
	if filepath.Dir(out[0].Path) == filepath.Dir(out[1].Path) {
		t.Fatal("files share a directory")
	}
	perms := map[string]os.FileMode{
		out[0].Path: 0600, out[1].Path: 0600,
		filepath.Dir(out[0].Path): 0700, filepath.Dir(filepath.Dir(out[0].Path)): 0700,
		root: 0700, filepath.Dir(root): 0700,
	}
	for p, perm := range perms {
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != perm {
			t.Fatalf("%s: %v %v, want %o", p, st.Mode().Perm(), err, perm)
		}
	}
}

func TestUploadSizeAndCountLimits(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	exact := make([]byte, uploadMaxFile)
	if out := decodeUploads(t, e.upload("/api/upload", []upFile{{"big.bin", "", exact}}, bearer)); out[0].Size != uploadMaxFile {
		t.Fatalf("%+v", out)
	}
	before := len(storedDirs(root))
	// One byte over, after a good file: 413 and the good file is gone too.
	w := e.upload("/api/upload", []upFile{{"ok.txt", "", []byte("x")}, {"big.bin", "", make([]byte, uploadMaxFile+1)}}, bearer)
	if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "50 MiB") {
		t.Fatalf("over size: %d %s", w.Code, w.Body)
	}
	if n := len(storedDirs(root)); n != before {
		t.Fatalf("a failed request left %d directories", n-before)
	}
	many := make([]upFile, uploadMaxFiles)
	for i := range many {
		many[i] = upFile{fmt.Sprintf("f%d.txt", i), "text/plain", []byte("x")}
	}
	if out := decodeUploads(t, e.upload("/api/upload", many, bearer)); len(out) != uploadMaxFiles {
		t.Fatalf("%d files stored", len(out))
	}
	before = len(storedDirs(root))
	w = e.upload("/api/upload", append(many, upFile{"one-more.txt", "", []byte("x")}), bearer)
	if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "20") {
		t.Fatalf("21 files: %d %s", w.Code, w.Body)
	}
	if n := len(storedDirs(root)); n != before {
		t.Fatalf("a refused request left %d directories", n-before)
	}
	if w := e.upload("/api/upload", nil, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("no files: %d", w.Code)
	}
	if w := postRaw(e, "/api/upload", []byte("x"), bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("not multipart: %d", w.Code)
	}
}

// Hostile names over HTTP stay inside their own random directory.
func TestUploadHostileNamesStayInside(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	// (control characters cannot pass a multipart header; TestCleanUploadName covers them)
	names := []string{"../../../escape.txt", `..\..\escape2.txt`, "..", "./.", "\u202eexe.txt", "shot*?[1].txt"}
	files := make([]upFile, len(names))
	for i, n := range names {
		files[i] = upFile{n, "text/plain", []byte("x")}
	}
	out := decodeUploads(t, e.upload("/api/upload", files, bearer))
	for _, f := range out {
		rel, err := filepath.Rel(root, filepath.Dir(f.Path))
		if err != nil || !randDirRE.MatchString(rel) || strings.ContainsAny(f.Name, "/\\\u202e") || f.Name == ".." {
			t.Fatalf("%q stored as %s", f.Name, f.Path)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "escape.txt")); err == nil {
		t.Fatal("escaped the uploads directory")
	}
}

func TestUploadImagesAreChecked(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _ := uploadEnv(t)
	jpeg := append([]byte("\xff\xd8\xff\xe0"), make([]byte, 50)...)
	gif := append([]byte("GIF89a"), make([]byte, 20)...)
	webp := append([]byte("RIFF\x10\x00\x00\x00WEBPVP8 "), make([]byte, 20)...)
	out := decodeUploads(t, e.upload("/api/upload", []upFile{
		{"a.jpg", "image/jpeg", jpeg},
		{"b.gif", "", gif},
		{"c.webp", "image/webp", webp},
		{"shot.jpg", "image/jpeg", testPNG}, // really a PNG: the extension follows the bytes
		{"clipboard", "application/octet-stream", testPNG},
		{"icon.svg", "image/svg+xml", []byte("<svg/>")}, // not a raster image: a plain file
	}, bearer))
	want := []string{"a.jpg", "b.gif", "c.webp", "shot.png", "clipboard.png", "icon.svg"}
	for i, f := range out {
		if f.Name != want[i] || filepath.Base(f.Path) != want[i] {
			t.Fatalf("%d: %+v, want %s", i, f, want[i])
		}
	}
	for name, f := range map[string]upFile{
		"text named png":  {"fake.png", "", []byte("#!/bin/sh\nrm -rf ~\n")},
		"text typed png":  {"fake", "image/png", []byte("#!/bin/sh\n")},
		"jpeg ext, empty": {"empty.jpeg", "", nil},
		"html as gif":     {"x.GIF", "", []byte("<html>")},
	} {
		if w := e.upload("/api/upload", []upFile{f}, bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "图片") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}

func TestUploadAuth(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	files := []upFile{{"a.txt", "", []byte("x")}}
	for name, c := range map[string]struct {
		opts []reqOpt
		want int
	}{
		"no token":           {nil, http.StatusUnauthorized},
		"query token":        {[]reqOpt{func(r *http.Request) { r.URL.RawQuery = "t=" + testToken }}, http.StatusUnauthorized},
		"cookie, no Origin":  {[]reqOpt{e.pageCookie()}, http.StatusForbidden},
		"cookie, cross-site": {[]reqOpt{e.pageCookie(), origin("http://evil.example")}, http.StatusForbidden},
		"other local port":   {[]reqOpt{e.pageCookie(), origin("http://127.0.0.1:1")}, http.StatusForbidden},
		"bearer, cross-site": {[]reqOpt{bearer, origin("http://evil.example")}, http.StatusForbidden},
		"wrong token":        {[]reqOpt{func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+strings.Repeat("0", 64)) }}, http.StatusUnauthorized},
	} {
		for _, target := range []string{"/api/upload", "/api/paste-image"} {
			if w := e.upload(target, files, c.opts...); w.Code != c.want {
				t.Errorf("%s %s: %d %s, want %d", target, name, w.Code, w.Body, c.want)
			}
		}
	}
	if n := len(storedDirs(root)); n != 0 {
		t.Fatalf("refused requests stored %d files", n)
	}
	if out := decodeUploads(t, e.upload("/api/upload", files, e.pageCookie(), origin("http://"+e.host))); len(out) != 1 {
		t.Fatal("page session refused")
	}
}

// /api/paste-image is an alias: multipart behaves like /api/upload, a raw
// body is one pasted image.
func TestPasteImageAlias(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	w := postRaw(e, "/api/paste-image", testPNG, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("raw png: %d %s", w.Code, w.Body)
	}
	var res struct {
		Path, Name, Type string
		Size             int
	}
	json.Unmarshal(w.Body.Bytes(), &res)
	rel, _ := filepath.Rel(root, filepath.Dir(res.Path))
	if !randDirRE.MatchString(rel) || !strings.HasPrefix(res.Name, "paste-") || !strings.HasSuffix(res.Path, ".png") || res.Size != len(testPNG) || res.Type != "image/png" {
		t.Fatalf("raw result %+v (%s)", res, rel)
	}
	if st, _ := os.Stat(res.Path); st.Mode().Perm() != 0600 {
		t.Fatalf("mode %v", st.Mode())
	}
	// FT22-02: the page pastes GIF and WebP raw too (web/js/clip-model.js
	// PASTE_IMAGE_TYPES); the sniffed type names the file.
	for _, c := range []struct{ body, ext, kind string }{
		{"GIF89a\x01\x00\x01\x00", ".gif", "image/gif"},
		{"RIFF\x10\x00\x00\x00WEBPVP8 ", ".webp", "image/webp"},
	} {
		w := postRaw(e, "/api/paste-image", []byte(c.body), bearer)
		var got struct{ Path, Type string }
		json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != http.StatusOK || !strings.HasSuffix(got.Path, c.ext) || got.Type != c.kind {
			t.Errorf("raw %s: %d %s", c.kind, w.Code, w.Body)
		}
	}
	for name, body := range map[string][]byte{"script": []byte("#!/bin/sh\nrm -rf ~\n"), "empty": nil} {
		if w := postRaw(e, "/api/paste-image", body, bearer); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if w := postRaw(e, "/api/paste-image", append(testPNG, make([]byte, uploadMaxFile)...), bearer); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("too large: %d %s", w.Code, w.Body)
	}
	out := decodeUploads(t, e.upload("/api/paste-image", []upFile{{"a.txt", "", []byte("x")}, {"b.png", "", testPNG}}, bearer))
	if len(out) != 2 || out[1].Name != "b.png" {
		t.Fatalf("multipart alias %+v", out)
	}
}

func TestCleanUploadsAfterSevenDays(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	first := decodeUploads(t, e.upload("/api/upload", []upFile{{"keep-me.txt", "", []byte("x")}}, bearer))[0]
	now := time.Now()
	oldDay := filepath.Join(root, "2020-01-01")
	oldDir := filepath.Join(oldDay, "0123456789abcdef")
	almost := filepath.Join(root, now.Add(-6*24*time.Hour).Format("2006-01-02"), "fedcba9876543210")
	for _, d := range []string{oldDir, almost} {
		os.MkdirAll(d, 0700)
		os.WriteFile(filepath.Join(d, "f.txt"), []byte("x"), 0600)
	}
	ago := func(p string, d time.Duration) { at := now.Add(-d); os.Chtimes(p, at, at) }
	ago(oldDir, 8*24*time.Hour)
	ago(almost, 6*24*time.Hour)
	// Not ours: a stray file, a non-random directory and a symlink to elsewhere.
	elsewhere := filepath.Join(e.home, "elsewhere")
	os.MkdirAll(filepath.Join(elsewhere, "0000000000000000"), 0700)
	ago(filepath.Join(elsewhere, "0000000000000000"), 30*24*time.Hour)
	os.WriteFile(filepath.Join(root, "notes.txt"), []byte("x"), 0600)
	os.MkdirAll(filepath.Join(oldDay, "not-random"), 0700)
	ago(filepath.Join(oldDay, "not-random"), 30*24*time.Hour)
	os.Symlink(elsewhere, filepath.Join(root, "2020-01-02"))
	ago(filepath.Dir(first.Path), 8*24*time.Hour)

	decodeUploads(t, e.upload("/api/upload", []upFile{{"new.txt", "", []byte("x")}}, bearer))
	for p, want := range map[string]bool{
		oldDir: false, filepath.Dir(first.Path): false,
		almost: true, filepath.Join(root, "notes.txt"): true, filepath.Join(oldDay, "not-random"): true,
		filepath.Join(elsewhere, "0000000000000000"): true,
	} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s exists=%v, want %v", p, err == nil, want)
		}
	}
	// An emptied date directory goes too.
	os.RemoveAll(filepath.Join(oldDay, "not-random"))
	cleanUploads(root, now)
	if _, err := os.Stat(oldDay); err == nil {
		t.Error("empty date directory kept")
	}
}

// An uploads directory reached through a symlink (someone else's directory)
// is refused.
func TestUploadRootMustBePrivate(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", base)
	other := filepath.Join(base, "elsewhere")
	os.MkdirAll(other, 0700)
	os.Symlink(other, filepath.Join(base, "loom"))
	if _, err := uploadRoot(); err == nil {
		t.Fatal("symlinked directory accepted")
	}
	os.Remove(filepath.Join(base, "loom"))
	os.MkdirAll(filepath.Join(base, "loom"), 0755)
	if _, err := uploadRoot(); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(filepath.Join(base, "loom")); st.Mode().Perm() != 0700 {
		t.Fatalf("loom dir %v", st.Mode())
	}
}

// 审计 #16：上传目录有总量上限（超出时删最旧的），同时进行的上传请求有上限。
func TestUploadTotalCapDeletesOldestAndRefusesOversize(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	uploadCap = 1000 << 10
	t.Cleanup(func() { uploadCap = 2 << 30 })
	body := func(n int) []upFile { return []upFile{{name: "f.bin", body: bytes.Repeat([]byte{'x'}, n)}} }
	var first string
	for i := 0; i < 3; i++ {
		w := e.upload("/api/upload", body(400<<10), bearer)
		if w.Code != 200 {
			t.Fatalf("upload %d: %d %s", i, w.Code, w.Body)
		}
		got := decodeUploads(t, w)
		if i == 0 {
			first = filepath.Dir(got[0].Path)
		}
		// Age the earlier uploads so "oldest" is unambiguous.
		past := time.Now().Add(time.Duration(i-10) * time.Hour)
		os.Chtimes(filepath.Dir(got[0].Path), past, past)
	}
	if _, err := os.Stat(first); err == nil {
		t.Fatal("the oldest upload was kept past the cap")
	}
	if n := len(storedDirs(root)); n != 2 {
		t.Fatalf("%d uploads kept, want 2 (cap holds two 400 KiB files)", n)
	}
	// One request bigger than the whole cap cannot fit even after deleting
	// everything else: refused and undone, earlier uploads untouched.
	if w := e.upload("/api/upload", body(1100<<10), bearer); w.Code != http.StatusInsufficientStorage {
		t.Fatalf("oversize: %d %s", w.Code, w.Body)
	}
	if n := len(storedDirs(root)); n != 2 {
		t.Fatalf("after refused upload %d dirs, want 2", n)
	}
}

func TestUploadConcurrencyIsLimited(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _ := uploadEnv(t)
	for i := 0; i < uploadSlotsMax; i++ {
		uploadSlots <- struct{}{}
	}
	held := uploadSlotsMax
	t.Cleanup(func() {
		for ; held > 0; held-- {
			<-uploadSlots
		}
	})
	files := []upFile{{name: "a.txt", body: []byte("a")}}
	if w := e.upload("/api/upload", files, bearer); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("full: %d %v", w.Code, w.Header())
	}
	if w := postRaw(e, "/api/paste-image", testPNG, bearer); w.Code != http.StatusTooManyRequests {
		t.Fatalf("raw paste while full: %d", w.Code)
	}
	<-uploadSlots
	held--
	if w := e.upload("/api/upload", files, bearer); w.Code != 200 {
		t.Fatalf("one slot free: %d %s", w.Code, w.Body)
	}
	if len(uploadSlots) != held {
		t.Fatalf("a finished upload leaked its slot: %d held, want %d", len(uploadSlots), held)
	}
}

// A request trimming to the cap must not delete a directory another request is
// still writing: that would report a successful upload that no longer exists.
func TestTrimUploadsKeepsInFlightDirs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	day := filepath.Join(root, "2026-11-02")
	if err := os.MkdirAll(day, 0700); err != nil {
		t.Fatal(err)
	}
	mk := func(name string, size int, mod time.Time) string {
		t.Helper()
		dir := filepath.Join(day, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f.bin"), bytes.Repeat([]byte{'x'}, size), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, mod, mod); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	mk("0123456789abcdef", 60, time.Now().Add(-2*time.Hour))
	live := mk("fedcba9876543210", 150, time.Now())
	liveUploadDirs.Lock()
	liveUploadDirs.dirs[live] = true
	liveUploadDirs.Unlock()
	t.Cleanup(func() {
		liveUploadDirs.Lock()
		delete(liveUploadDirs.dirs, live)
		liveUploadDirs.Unlock()
	})
	trimUploads(root, 100, nil)
	if _, err := os.Stat(live); err != nil {
		t.Fatal("an in-flight upload directory was trimmed away")
	}
}

func TestCleanUploadsRemovesCrashedIncompleteDirs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	day := filepath.Join(root, "2026-11-02")
	if err := os.MkdirAll(day, 0700); err != nil {
		t.Fatal(err)
	}
	mk := func(name string, marker bool, age time.Duration) string {
		t.Helper()
		dir := filepath.Join(day, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f.bin"), []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
		if marker {
			if err := os.WriteFile(filepath.Join(dir, ".uploading"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		past := time.Now().Add(-age)
		if err := os.Chtimes(dir, past, past); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	crashed := mk("0123456789abcdef", true, 2*time.Hour)
	active := mk("fedcba9876543210", true, time.Minute)
	complete := mk("0011223344556677", false, 2*time.Hour)
	cleanUploads(root, time.Now())
	if _, err := os.Stat(crashed); !os.IsNotExist(err) {
		t.Fatalf("crashed partial upload survived: %v", err)
	}
	if _, err := os.Stat(active); err != nil {
		t.Fatalf("active upload was removed: %v", err)
	}
	if _, err := os.Stat(complete); err != nil {
		t.Fatalf("completed upload was removed: %v", err)
	}
}

// BG7-01: without linger logind deletes $XDG_RUNTIME_DIR when the last
// session ends and the parent (/run/user) is root-owned, so it cannot be
// recreated. No upload entry may depend on it.
func TestUploadSurvivesRuntimeDirRemoval(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	parent := filepath.Join(e.home, "run-user")
	runtime := filepath.Join(parent, "1001")
	os.MkdirAll(runtime, 0700)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	os.RemoveAll(runtime)
	os.Chmod(parent, 0500)
	t.Cleanup(func() { os.Chmod(parent, 0700) })
	for target, post := range map[string]func() *httptest.ResponseRecorder{
		"/api/upload": func() *httptest.ResponseRecorder {
			return e.upload("/api/upload", []upFile{{"shot.png", "image/png", testPNG}}, bearer)
		},
		"/api/upload?transfer=1": func() *httptest.ResponseRecorder {
			return e.upload("/api/upload?transfer=1", []upFile{{"shot.png", "image/png", testPNG}}, bearer)
		},
		"/api/paste-image (raw)": func() *httptest.ResponseRecorder { return postRaw(e, "/api/paste-image", testPNG, bearer) },
	} {
		w := post()
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", target, w.Code, w.Body)
		}
		var out struct{ Path string }
		body := bytes.TrimSuffix(bytes.TrimPrefix(bytes.TrimSpace(w.Body.Bytes()), []byte("[")), []byte("]"))
		if err := json.Unmarshal(body, &out); err != nil || !strings.HasPrefix(out.Path, root+"/") {
			t.Fatalf("%s: stored at %q (%v), want under %s", target, out.Path, err, root)
		}
		if b, _ := os.ReadFile(out.Path); !bytes.Equal(b, testPNG) {
			t.Fatalf("%s: content", target)
		}
	}
}

// When the uploads directory itself cannot be created the answer says so in
// Chinese, nothing is left behind, and the next upload succeeds once the
// directory is usable again.
func TestUploadRootFailureIsExplainedAndRetries(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	state := filepath.Dir(root) // <state>, already made by the server
	os.Chmod(state, 0500)
	t.Cleanup(func() { os.Chmod(state, 0700) })
	w := e.upload("/api/upload", []upFile{{"a.txt", "", []byte("x")}}, bearer)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "远程上传目录不可用") {
		t.Fatalf("unwritable state: %d %s", w.Code, w.Body)
	}
	if _, err := os.Lstat(root); err == nil {
		t.Fatal("left a directory behind")
	}
	os.Chmod(state, 0700)
	if out := decodeUploads(t, e.upload("/api/upload", []upFile{{"a.txt", "", []byte("x")}}, bearer)); !strings.HasPrefix(out[0].Path, root+"/") {
		t.Fatalf("retry stored at %s", out[0].Path)
	}
}

// BG62-02 (U082): uploads never read or clean $XDG_RUNTIME_DIR. An old
// tree left there by versions before BG7-01, expired or not, stays as is.
func TestUploadIgnoresRuntimeDir(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _ := uploadEnv(t)
	old := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "loom", "uploads", "2020-01-01", "0123456789abcdef")
	os.MkdirAll(old, 0700)
	os.Chtimes(old, time.Now().Add(-30*24*time.Hour), time.Now().Add(-30*24*time.Hour))
	decodeUploads(t, e.upload("/api/upload", []upFile{{"new.txt", "", []byte("x")}}, bearer))
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("old runtime upload touched: %v", err)
	}
}

// A slow request is still live after the crash-marker grace period. Neither
// the hourly sweep nor another upload may remove its directory under it.
func TestCleanUploadsKeepsLiveIncompleteDir(t *testing.T) {
	root := t.TempDir()
	day := filepath.Join(root, "2026-11-14")
	if err := os.MkdirAll(day, 0700); err != nil {
		t.Fatal(err)
	}
	dir, release, err := newUploadDir(day, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := os.WriteFile(filepath.Join(dir, "slow.bin"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := cleanUploads(root, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "slow.bin")); err != nil {
		t.Fatalf("live upload was removed by the incomplete-upload sweep: %v", err)
	}
	release()
	if err := cleanUploads(root, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("released incomplete upload survived: %v", err)
	}
}

// A rollback that cannot remove a partial file says so and keeps the original
// upload status. Fixing the filesystem lets the caller retry the cleanup.
func TestUploadFailureReportsUndoError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		text   string
	}{
		{"invalid", &uploadError{http.StatusBadRequest, "注入的上传失败"}, http.StatusBadRequest, "注入的上传失败"},
		{"file-limit", &uploadError{http.StatusRequestEntityTooLarge, "文件过大"}, http.StatusRequestEntityTooLarge, "文件过大"},
		{"storage-limit", &uploadError{http.StatusInsufficientStorage, "上传目录已满"}, http.StatusInsufficientStorage, "上传目录已满"},
		{"body-limit", &http.MaxBytesError{Limit: 64}, http.StatusRequestEntityTooLarge, "请求过大"},
		{"read-error", errors.New("注入的读取失败"), http.StatusInternalServerError, "注入的读取失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			day := filepath.Join(root, "2026-11-14")
			dir := filepath.Join(day, "0123456789abcdef")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "partial.txt")
			if err := os.WriteFile(path, []byte("partial"), 0600); err != nil {
				t.Fatal(err)
			}
			k := &uploadSink{root: root, dateDir: day, made: []string{dir}, maxFile: 64}
			if err := os.Chmod(dir, 0500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
			w := httptest.NewRecorder()
			failUpload(w, k, tc.err)
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("fixture did not preserve the failed rollback: %v", err)
			}
			body := w.Body.String()
			if w.Code != tc.status || !strings.Contains(body, tc.text) || !strings.Contains(body, "部分临时上传没有删掉") || !strings.Contains(body, dir) {
				t.Fatalf("rollback failure was not explicit: status=%d body=%s", w.Code, body)
			}
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			// A sibling upload keeps the date directory nonempty; undo must
			// still succeed and must not change the original error response.
			sibling := filepath.Join(day, "fedcba9876543210")
			if err := os.Mkdir(sibling, 0700); err != nil {
				t.Fatal(err)
			}
			if err := k.undo(); err != nil {
				t.Fatalf("retry cleanup: %v", err)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("retry did not remove the partial upload: %v", err)
			}
			if _, err := os.Stat(sibling); err != nil {
				t.Fatalf("sibling upload removed: %v", err)
			}
			got, want := httptest.NewRecorder(), httptest.NewRecorder()
			failUpload(got, k, tc.err)
			failUpload(want, &uploadSink{dateDir: day, maxFile: k.maxFile}, tc.err)
			if got.Code != tc.status || got.Code != want.Code || got.Body.String() != want.Body.String() {
				t.Fatalf("successful cleanup changed the response: got %d %s, want %d %s", got.Code, got.Body, want.Code, want.Body)
			}
		})
	}
}

// A sink can select an empty date directory just before another request sweeps
// it. The first claim recreates the parent under the registry lock.
func TestUploadFirstClaimAfterEmptyDateSweep(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.Local)
	k, err := newUploadSink(now)
	if err != nil {
		t.Fatal(err)
	}
	defer k.release()
	if err := cleanUploads(k.root, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(k.dateDir); !os.IsNotExist(err) {
		t.Fatalf("fixture did not remove the empty date parent: %v", err)
	}
	f, err := k.put("first.txt", "text/plain", strings.NewReader("first"))
	if err != nil {
		w := httptest.NewRecorder()
		failUpload(w, k, err)
		t.Fatalf("first claim after empty-date sweep: status=%d body=%s error=%v", w.Code, w.Body.String(), err)
	}
	b, err := os.ReadFile(f.Path)
	if err != nil || string(b) != "first" {
		t.Fatalf("uploaded content = %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.Path), uploadInProgress)); !os.IsNotExist(err) {
		t.Fatalf("completed upload retained its marker: %v", err)
	}
}

// Real directory creation/registration races with both deletion paths. Every
// claimed directory is observed by a sweep and a zero-cap trim before release.
func TestCleanUploadsAndTrimKeepConcurrentLiveClaims(t *testing.T) {
	root := t.TempDir()
	day := filepath.Join(root, "2026-11-14")
	if err := os.Mkdir(day, 0700); err != nil {
		t.Fatal(err)
	}
	// Keep the parent available while workers create their next upload.
	if err := os.WriteFile(filepath.Join(day, "keep-date"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	type claim struct {
		path string
		done chan struct{}
	}
	claims := make(chan claim)
	stop := make(chan struct{})
	errs := make(chan error, 4)
	var workers sync.WaitGroup
	t.Cleanup(func() { close(stop); workers.Wait() })
	for worker := 0; worker < 4; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := 0; i < 16; i++ {
				dir, release, err := newUploadDir(day, fmt.Sprintf("%016x", worker*16+i))
				if err != nil {
					errs <- err
					return
				}
				path := filepath.Join(dir, "partial.txt")
				if err := os.WriteFile(path, []byte("partial"), 0600); err != nil {
					release()
					errs <- err
					return
				}
				done := make(chan struct{})
				select {
				case claims <- claim{path, done}:
				case <-stop:
					release()
					return
				}
				select {
				case <-done:
				case <-stop:
					release()
					return
				}
				release() // the remaining marker is now eligible crash residue
			}
		}()
	}
	go func() { workers.Wait(); close(claims) }()
	now := time.Now().Add(uploadKeep + time.Hour)
	seen := 0
	for c := range claims {
		if err := cleanUploads(root, now); err != nil {
			t.Fatal(err)
		}
		trimUploads(root, 0, nil)
		if b, err := os.ReadFile(c.path); err != nil || string(b) != "partial" {
			t.Fatalf("live claim removed: %s: %q, %v", c.path, b, err)
		}
		close(c.done)
		seen++
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if seen != 64 {
		t.Fatalf("checked %d claims, want 64", seen)
	}
	if err := cleanUploads(root, now); err != nil {
		t.Fatal(err)
	}
	if dirs := storedDirs(root); len(dirs) != 1 || filepath.Base(dirs[0]) != "keep-date" {
		t.Fatalf("released crash residue survived: %v", dirs)
	}
}

func TestUploadLazyQueueScanAndSizeCache(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	// Plant a corrupt queue.json so any unnecessary queuedUploadDirs call fails.
	runsRoot, err := store.Root()
	if err != nil {
		t.Fatal(err)
	}
	badRunDir := filepath.Join(runsRoot, "corrupt-run")
	if err := os.MkdirAll(badRunDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badRunDir, queueFileName), []byte("{not-json"), 0600); err != nil {
		t.Fatal(err)
	}

	// Non-expired, under-cap upload succeeds without invoking queuedUploadDirs.
	w := e.upload("/api/upload", []upFile{{"one.png", "image/png", testPNG}}, bearer)
	first := decodeUploads(t, w)
	if err := cleanUploads(root, time.Now()); err != nil {
		t.Fatalf("cleanUploads with no expired dirs failed on corrupt queue: %v", err)
	}
	if rem := trimUploads(root, uploadCap, nil); rem != int64(len(testPNG)) {
		t.Fatalf("trimUploads under cap = %d, want %d", rem, len(testPNG))
	}

	// Verify uploadSizeCache is warm and increments on a second under-cap upload.
	uploadSizeCache.Lock()
	entry := uploadSizeCache.byRoot[root]
	warm1 := entry != nil && entry.valid && entry.size == int64(len(testPNG))
	uploadSizeCache.Unlock()
	if !warm1 {
		t.Fatalf("uploadSizeCache not warmed after first upload")
	}

	decodeUploads(t, e.upload("/api/upload", []upFile{{"two.png", "image/png", testPNG}}, bearer))
	uploadSizeCache.Lock()
	entry = uploadSizeCache.byRoot[root]
	warm2 := entry != nil && entry.valid && entry.size == int64(2*len(testPNG))
	uploadSizeCache.Unlock()
	if !warm2 {
		t.Fatalf("uploadSizeCache did not accumulate second upload")
	}

	// Failed upload calls undo() which invalidates the cache.
	bad := e.upload("/api/upload", []upFile{{"bad.png", "image/png", []byte("not-a-png")}}, bearer)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid image status = %d, want 400", bad.Code)
	}
	uploadSizeCache.Lock()
	entry = uploadSizeCache.byRoot[root]
	invalidAfterUndo := entry != nil && !entry.valid
	uploadSizeCache.Unlock()
	if !invalidAfterUndo {
		t.Fatalf("uploadSizeCache was not invalidated by undo()")
	}

	// Removing an expired completed dir DOES invoke queuedUploadDirs and surfaces the corrupt queue error.
	expiredDir := filepath.Dir(first[0].Path)
	old := time.Now().Add(-(uploadKeep + time.Hour))
	if err := os.Chtimes(expiredDir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := cleanUploads(root, time.Now()); err == nil {
		t.Fatal("cleanUploads with an expired completed dir should fail when queue file is unreadable")
	}
	// Fix queue file, clean the expired dir, and verify cache is invalidated.
	if err := os.Remove(filepath.Join(badRunDir, queueFileName)); err != nil {
		t.Fatal(err)
	}
	uploadSizeCache.Lock()
	entry = uploadSizeEntryLocked(root)
	entry.valid = true
	entry.size = 999
	entry.at = time.Now()
	uploadSizeCache.Unlock()
	if err := cleanUploads(root, time.Now()); err != nil {
		t.Fatalf("cleanUploads after fixing queue: %v", err)
	}
	uploadSizeCache.Lock()
	invalidAfterClean := !uploadSizeEntryLocked(root).valid
	uploadSizeCache.Unlock()
	if !invalidAfterClean {
		t.Fatal("uploadSizeCache was not invalidated when cleanUploads removed a directory")
	}
}

// A multipart upload keeps all of its earlier parts registered in liveUploadDirs
// until the entire request finishes, so a concurrent upload triggering trimUploads
// cannot evict Part 1 while Part 2 is still streaming.
func TestUploadMultipartKeepsPartsLiveUntilRequestFinishes(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	uploadCap = 1000
	t.Cleanup(func() { uploadCap = 2 << 30 })

	part1 := bytes.Repeat([]byte{'a'}, 400)
	part2 := bytes.Repeat([]byte{'b'}, 400)
	partB := bytes.Repeat([]byte{'c'}, 700)

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	contentType := mw.FormDataContentType()

	part2Started := make(chan struct{})
	releasePart2 := make(chan struct{})
	var releaseOnce sync.Once
	unblockPart2 := func() { releaseOnce.Do(func() { close(releasePart2) }) }
	writeErr := make(chan error, 1)

	go func() {
		defer pw.Close()
		writePart := func(name string) (io.Writer, error) {
			h := textproto.MIMEHeader{}
			h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, name))
			h.Set("Content-Type", "application/octet-stream")
			return mw.CreatePart(h)
		}
		w1, err := writePart("part1.bin")
		if err != nil {
			writeErr <- err
			return
		}
		if _, err := w1.Write(part1); err != nil {
			writeErr <- err
			return
		}
		w2, err := writePart("part2.bin")
		if err != nil {
			writeErr <- err
			return
		}
		// Write enough bytes of part 2 to pass bufio.Peek(16) inside put(),
		// which can only happen after put() for part 1 has completely returned.
		if _, err := w2.Write(part2[:32]); err != nil {
			writeErr <- err
			return
		}
		close(part2Started)
		<-releasePart2
		if _, err := w2.Write(part2[32:]); err != nil {
			writeErr <- err
			return
		}
		if err := mw.Close(); err != nil {
			writeErr <- err
			return
		}
		writeErr <- nil
	}()

	reqA := httptest.NewRequest(http.MethodPost, "/api/upload", pr)
	reqA.Host = e.host
	reqA.Header.Set("Content-Type", contentType)
	bearer(reqA)
	recA := httptest.NewRecorder()
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		e.s.Handler().ServeHTTP(recA, reqA)
	}()
	t.Cleanup(func() {
		unblockPart2()
		_ = pr.Close()
		<-doneA
	})

	<-part2Started
	// Wait until Part 1's directory has finished (.uploading removed) and Part 2's
	// directory has been created (.uploading present), confirming Part 1's put()
	// has returned while Request A is blocked mid-Part-2.
	var part1Dir string
	deadline := time.Now().Add(5 * time.Second)
	for {
		dirs := storedDirs(root)
		var completed, inProgress string
		for _, d := range dirs {
			if _, err := os.Stat(filepath.Join(d, uploadInProgress)); os.IsNotExist(err) {
				completed = d
			} else if err == nil {
				inProgress = d
			}
		}
		if completed != "" && inProgress != "" {
			part1Dir = completed
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for Part 1 completed and Part 2 in-progress; dirs=%v", dirs)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Concurrent Request B exceeds uploadCap (400 + 32 + 700 > 1000) and invokes
	// trimUploads. Because Part 1 stays registered in liveUploadDirs for the
	// entire Request A, Part 1 must not be evicted mid-request.
	recB := e.upload("/api/upload", []upFile{{name: "other.bin", ctype: "application/octet-stream", body: partB}}, bearer)
	if recB.Code != http.StatusInsufficientStorage {
		t.Fatalf("concurrent Request B status = %d, want 507 (%s)", recB.Code, recB.Body.String())
	}
	if _, err := os.Stat(filepath.Join(part1Dir, "part1.bin")); err != nil {
		t.Fatalf("Part 1 was evicted mid-request by concurrent trimUploads: %v", err)
	}

	// Unblock Part 2 and wait for Request A to finish with 200 OK.
	unblockPart2()
	if err := <-writeErr; err != nil {
		t.Fatalf("multipart writer: %v", err)
	}
	<-doneA

	outA := decodeUploads(t, recA)
	if len(outA) != 2 || outA[0].Name != "part1.bin" || outA[1].Name != "part2.bin" {
		t.Fatalf("Request A uploads = %+v, want [part1.bin, part2.bin]", outA)
	}
	for i, want := range [][]byte{part1, part2} {
		got, err := os.ReadFile(outA[i].Path)
		if err != nil {
			t.Fatalf("Request A file %d (%s) missing after 200 OK: %v", i, outA[i].Path, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("Request A file %d content mismatch: got %d bytes, want %d", i, len(got), len(want))
		}
	}

	// Once Request A has finished, both directories must be released from liveUploadDirs
	// so subsequent uploads can trim them normally.
	liveUploadDirs.Lock()
	for _, f := range outA {
		dir := filepath.Dir(f.Path)
		if liveUploadDirs.dirs[dir] {
			liveUploadDirs.Unlock()
			t.Fatalf("directory %s leaked in liveUploadDirs after Request A finished", dir)
		}
	}
	liveUploadDirs.Unlock()

	recC := e.upload("/api/upload", []upFile{{name: "later.bin", ctype: "application/octet-stream", body: partB}}, bearer)
	if recC.Code != http.StatusOK {
		t.Fatalf("post-release Request C status = %d, want 200 (%s)", recC.Code, recC.Body.String())
	}
}
