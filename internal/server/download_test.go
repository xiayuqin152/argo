package server

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/artifact"
	"loom/internal/ptyd"
)

func downloadURL(ws, path, terminal string) string {
	return "/api/download?" + url.Values{"ws": {ws}, "path": {path}, "terminal": {terminal}}.Encode()
}

func TestPreviewThroughSymlinkParent(t *testing.T) {
	e, root, ws := newExplorerEnv(t)
	e.s.extras = []Registrar{&artifact.Service{Store: e.s.WS}}
	const name = "报告 + 结果.html"
	const image = "../图/示例.svg"
	const html = `<img src="` + image + `">`
	const svg = `<svg width="4" height="3"/>`
	dir := filepath.Join(root, "输出", "页面")
	write(t, filepath.Join(dir, name), html)
	write(t, filepath.Join(dir, image), svg)
	write(t, filepath.Join(root, "页面", name), "同名文件")
	if err := os.Symlink(filepath.Join(t.TempDir(), name), filepath.Join(dir, "outside.html")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "当前")
	if err := os.Symlink(filepath.Join(root, "输出", "图"), link); err != nil {
		t.Fatal(err)
	}
	base := link + "/../页面/"
	query := func(file string) string {
		return "?" + url.Values{"ws": {ws}, "path": {base + file}}.Encode()
	}
	var src textSnapshot
	e.api("GET", "/api/files/text"+query(name), nil, &src)
	if src.Text != html {
		t.Fatalf("source: %q", src.Text)
	}
	check := func(route, file string, status int, body string) {
		t.Helper()
		w := e.do("GET", route+query(file), nil, bearer)
		if w.Code != status || status == http.StatusOK && w.Body.String() != body {
			t.Errorf("%s %s: got %d %q, want %d %q", route, file, w.Code, w.Body, status, body)
		}
	}
	check("/api/image", image, http.StatusOK, svg)
	for _, route := range []string{"/api/artifact", "/api/download"} {
		check(route, name, http.StatusOK, src.Text)
		check(route, "missing.html", http.StatusNotFound, "")
		check(route, "outside.html", http.StatusForbidden, "")
		check(route, "missing/../"+name, http.StatusForbidden, "")
	}
	check("/api/files/text", "missing/../"+name, http.StatusForbidden, "")
}

func TestArtifactAndDownloadRanges(t *testing.T) {
	e, root, ws := newExplorerEnv(t)
	e.s.extras = []Registrar{&artifact.Service{Store: e.s.WS}}
	path := filepath.Join(root, "preview.html")
	query := "?" + url.Values{"ws": {ws}, "path": {path}}.Encode()
	for _, tc := range []struct {
		content, bounds string
		status          int
		span, body      string
	}{
		{"", "bytes=-4", 200, "", ""},
		{"", "bytes=0-1,-4,-1", 200, "", ""},
		{"abcdef", "bytes=-0", 416, "bytes */6", ""},
		{"abcdef", "bytes=0-0,-0", 206, "bytes 0-0/6", "a"},
		{"abcdef", "bytes=9-, -00, 4-9", 206, "bytes 4-5/6", "ef"},
		{"abcdef", "bytes=-4", 206, "bytes 2-5/6", "cdef"},
	} {
		write(t, path, tc.content)
		for _, route := range []string{"/api/artifact", "/api/download"} {
			w := e.do("GET", route+query, nil, bearer, func(r *http.Request) { r.Header.Set("Range", tc.bounds) })
			if w.Code != tc.status || w.Header().Get("Content-Range") != tc.span ||
				tc.status != 416 && (w.Body.String() != tc.body || w.Header().Get("Content-Length") != strconv.Itoa(len(tc.body))) {
				t.Errorf("%s %s on %d bytes: got %d %q, length %q, body %q", route, tc.bounds, len(tc.content),
					w.Code, w.Header().Get("Content-Range"), w.Header().Get("Content-Length"), w.Body)
			}
		}
	}
}

func replaceAtFixedTime(t *testing.T, path, text string) {
	t.Helper()
	tmp := path + ".next"
	write(t, tmp, text)
	when := time.Unix(1700000000, 500000000)
	if err := os.Chtimes(tmp, when, when); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewStampDetectsAtomicReplacement(t *testing.T) {
	e, root, ws := newExplorerEnv(t)
	path := filepath.Join(root, "same.html")
	read := func() string {
		t.Helper()
		w := e.do("HEAD", downloadURL(ws, path, ""), nil, bearer)
		stamp := w.Header().Get("X-Loom-File-Stamp")
		info := e.do("GET", "/api/stat?ws="+ws+"&path="+url.QueryEscape(path), nil, bearer)
		var out struct {
			Stamp string `json:"stamp"`
		}
		if err := json.Unmarshal(info.Body.Bytes(), &out); err != nil || stamp == "" || stamp != out.Stamp {
			t.Fatalf("stat %s, download %v, error %v", info.Body, w.Header(), err)
		}
		return stamp
	}
	replaceAtFixedTime(t, path, "old")
	before := read()
	if read() != before {
		t.Fatal("unchanged file got a different stamp")
	}
	replaceAtFixedTime(t, path, "new")
	if read() == before {
		t.Fatal("new file retained the old preview stamp")
	}
}

func TestDownloadReplacedInSameSecond(t *testing.T) {
	e, root, ws := newExplorerEnv(t)
	path := filepath.Join(root, "报告 + 结果.html")
	const current = "<p>new</p>"
	write(t, path, current)
	stamp := time.Unix(1700000000, 500000000).UTC()
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	// A previous version from the same second had this HTTP date.
	for _, header := range []string{"If-Modified-Since", "If-Range"} {
		w := e.do("GET", downloadURL(ws, path, ""), nil, bearer, func(r *http.Request) {
			r.Header.Set(header, stamp.Format(http.TimeFormat))
			if header == "If-Range" {
				r.Header.Set("Range", "bytes=4-")
			}
		})
		if w.Code != http.StatusOK || w.Body.String() != current {
			t.Errorf("%s: got %d %q, want the full replacement", header, w.Code, w.Body)
		}
	}
}

func TestDownloadRangeAfterAppendAndTruncate(t *testing.T) {
	e, root, ws := newExplorerEnv(t)
	path := filepath.Join(root, "output.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("old\n"); err != nil {
		t.Fatal(err)
	}
	u := downloadURL(ws, path, "")
	head := e.do("HEAD", u, nil, bearer)
	cursor := head.Header().Get("Content-Length")
	stamp := head.Header().Get("X-Loom-File-Stamp")
	if head.Code != 200 || cursor != "4" || stamp == "" {
		t.Fatalf("HEAD: %d %v", head.Code, head.Header())
	}
	fromCursor := func(r *http.Request) { r.Header.Set("Range", "bytes="+cursor+"-") }
	if _, err := f.WriteString("new\n"); err != nil {
		t.Fatal(err)
	}
	w := e.do("GET", u, nil, bearer, fromCursor)
	if next := w.Header().Get("X-Loom-File-Stamp"); w.Code != 206 || w.Body.String() != "new\n" ||
		w.Header().Get("Content-Range") != "bytes 4-7/8" || next == "" || next == stamp {
		t.Fatalf("after append: %d %v %q", w.Code, w.Header(), w.Body)
	}
	if err := f.Truncate(1); err != nil {
		t.Fatal(err)
	}
	w = e.do("GET", u, nil, bearer, fromCursor)
	if w.Code != 416 || w.Header().Get("Content-Range") != "bytes */1" {
		t.Fatalf("after truncate: %d %v", w.Code, w.Header())
	}
}

func TestDownloadBinaryAttachmentsAndHTTPBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := filepath.Join(e.home, "workspace")
	path := filepath.Join(root, "报告 final.html")
	content := "<script>alert(1)</script>\x00\xff"
	write(t, path, content)
	ws := e.workspace(root)
	u := downloadURL(ws, path, "")
	w := e.do("GET", u, nil, bearer)
	if w.Code != 200 || w.Body.String() != content {
		t.Fatalf("download: %d %q", w.Code, w.Body)
	}
	for k, want := range map[string]string{"Content-Type": "application/octet-stream", "X-Content-Type-Options": "nosniff", "Cache-Control": "private, no-store", "Content-Security-Policy": "sandbox; default-src 'none'"} {
		if got := w.Header().Get(k); got != want {
			t.Errorf("%s: %q", k, got)
		}
	}
	kind, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
	if err != nil || kind != "attachment" || params["filename"] != filepath.Base(path) {
		t.Fatalf("disposition: %s", w.Header().Get("Content-Disposition"))
	}
	w = e.do("HEAD", u, nil, bearer)
	if w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") != strconv.Itoa(len(content)) {
		t.Fatalf("HEAD: %d %v %q", w.Code, w.Header(), w.Body)
	}
	w = e.do("GET", u, nil, bearer, func(r *http.Request) { r.Header.Set("Range", "bytes=2-5") })
	if w.Code != http.StatusPartialContent || w.Body.String() != content[2:6] {
		t.Fatalf("range: %d %q", w.Code, w.Body)
	}
	for _, tc := range []struct {
		opts   []reqOpt
		status int
	}{
		{nil, 401}, {[]reqOpt{bearer, host("evil.example")}, 403}, {[]reqOpt{bearer, origin("https://evil.example")}, 403},
		{[]reqOpt{e.pageCookie(), origin("http://" + e.host)}, 200},
	} {
		if w := e.do("GET", u, nil, tc.opts...); w.Code != tc.status {
			t.Errorf("auth: %d, want %d", w.Code, tc.status)
		}
	}
}

func TestDownloadConfinesPathsAndRejectsSpecialFiles(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := filepath.Join(e.home, "workspace")
	good := filepath.Join(root, "ok.bin")
	outside := filepath.Join(e.home, "private.txt")
	write(t, good, "hello")
	write(t, outside, "private")
	ws := e.workspace(root)
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(good, filepath.Join(root, "internal")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path   string
		status int
	}{
		{good, 200}, {filepath.Join(root, "internal"), 200}, {outside, 403}, {filepath.Join(root, "escape"), 403},
		{root, 403}, {filepath.Join(root, "fifo"), 403}, {filepath.Join(root, "missing"), 404}, {filepath.Join(e.home, "missing"), 403},
		{filepath.Join(root, "..", "private.txt"), 403}, {"relative.txt", 403},
	} {
		if w := e.do("GET", downloadURL(ws, tc.path, ""), nil, bearer); w.Code != tc.status {
			t.Errorf("%s: %d, want %d", tc.path, w.Code, tc.status)
		}
	}
	if err := os.Link(outside, filepath.Join(root, "hardlink")); err != nil {
		t.Fatal(err)
	}
	// 审计 #14：工作区内的硬链接文件可下载；临时目录里经输出授权的文件不行。
	if w := e.do("GET", downloadURL(ws, filepath.Join(root, "hardlink"), ""), nil, bearer); w.Code != 200 {
		t.Fatalf("hardlink inside the workspace: %d", w.Code)
	}
	// openDownload receives the canonical name; replacing an ancestor with
	// a symlink between authorization and open is still rejected.
	if err := os.Symlink(e.home, filepath.Join(root, "swapped")); err != nil {
		t.Fatal(err)
	}
	if f, err := openDownload(filepath.Join(root, "swapped", "private.txt"), false); err == nil {
		f.Close()
		t.Fatal("ancestor symlink followed")
	}
	if f, err := openDownload("/", false); err == nil {
		f.Close()
		t.Fatal("filesystem root accepted as a regular file")
	}
}

func TestDownloadAgentCWDAndTerminalOutputGrant(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _ := uploadEnv(t)
	root := filepath.Join(e.home, "workspace")
	write(t, filepath.Join(root, "x"), "workspace")
	ws := e.workspace(root)
	other := e.workspace(root)
	temp := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "report final.log")
	write(t, temp, "output")
	create := func(ws, cwd, printed string, agent bool) ptyd.Info {
		t.Helper()
		spec := ptyd.CreateSpec{WS: ws, CWD: cwd, Command: []string{"/bin/sh", "-c", "printf '%s\\n' \"$1\"; sleep 30", "sh", printed}}
		if agent {
			spec.Agent = json.RawMessage(`{"run":"fake-run","engine":"other"}`)
		}
		info, err := e.s.PTY.Create(spec)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	term := create(ws, root, temp, false)
	deadline := time.Now().Add(3 * time.Second)
	for {
		ok, err := e.s.PTY.FileInRecentOutput(term.ID, temp)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("PTY did not print the path")
		}
		time.Sleep(10 * time.Millisecond)
	}
	unrelated := create(ws, root, "unrelated", false)
	for _, tc := range []struct {
		ws, path, terminal string
		status             int
	}{
		{ws, temp, "", 403}, {ws, temp, term.ID, 200}, {other, temp, term.ID, 403}, {ws, temp, unrelated.ID, 403},
		{ws, temp + "-other", term.ID, 403}, {ws, temp, "missing", 404},
	} {
		if w := e.do("GET", downloadURL(tc.ws, tc.path, tc.terminal), nil, bearer); w.Code != tc.status {
			t.Errorf("%+v: %d %s", tc, w.Code, w.Body)
		}
	}
	// cwd is taken from ptyd and scoped to this workspace, never a query arg.
	agentCWD := filepath.Join(e.home, "agent-cwd")
	artifact := filepath.Join(agentCWD, "artifact.zip")
	write(t, artifact, "zip")
	agent := create(ws, agentCWD, "no paths", true)
	shell := create(ws, agentCWD, "no paths", false)
	if w := e.do("GET", downloadURL(ws, artifact, agent.ID), nil, bearer); w.Code != 200 {
		t.Fatalf("agent cwd: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", downloadURL(ws, artifact, shell.ID), nil, bearer); w.Code != 403 {
		t.Fatalf("shell cwd widened access: %d", w.Code)
	}
	// A printed temporary symlink does not authorize its non-temp target.
	link := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "escape")
	if err := os.Symlink("/etc/passwd", link); err != nil {
		t.Fatal(err)
	}
	if w := e.do("GET", downloadURL(ws, link, term.ID), nil, bearer); w.Code != 403 {
		t.Fatalf("temp escape: %d", w.Code)
	}
}

func TestDownload200MiBLimitAndTransferUpload(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	workspaceRoot := filepath.Join(e.home, "workspace")
	file := filepath.Join(workspaceRoot, "large.bin")
	write(t, file, "")
	ws := e.workspace(workspaceRoot)
	if err := os.Truncate(file, downloadMaxFile); err != nil {
		t.Fatal(err)
	}
	if w := e.do("HEAD", downloadURL(ws, file, ""), nil, bearer); w.Code != 200 {
		t.Fatalf("exact limit: %d", w.Code)
	}
	if err := os.Truncate(file, downloadMaxFile+1); err != nil {
		t.Fatal(err)
	}
	if w := e.do("GET", downloadURL(ws, file, ""), nil, bearer); w.Code != 413 {
		t.Fatalf("over limit: %d", w.Code)
	}
	// Stream the multipart body instead of allocating a 200 MiB byte slice.
	streamUpload := func(size int64) *httptest.ResponseRecorder {
		body := io.MultiReader(strings.NewReader("--test-boundary\r\nContent-Disposition: form-data; name=\"file\"; filename=\"large.bin\"\r\n\r\n"), io.LimitReader(zeroReader{}, size), strings.NewReader("\r\n--test-boundary--\r\n"))
		r := httptest.NewRequest("POST", "/api/upload?transfer=1", body)
		r.Host = e.host
		r.Header.Set("Content-Type", "multipart/form-data; boundary=test-boundary")
		bearer(r)
		w := httptest.NewRecorder()
		e.s.Handler().ServeHTTP(w, r)
		return w
	}
	out := decodeUploads(t, streamUpload(downloadMaxFile))
	if len(out) != 1 || out[0].Size != downloadMaxFile {
		t.Fatalf("transfer upload: %+v", out)
	}
	before := len(storedDirs(root))
	if w := streamUpload(downloadMaxFile + 1); w.Code != 413 || !strings.Contains(w.Body.String(), "200 MiB") {
		t.Fatalf("large upload: %d %s", w.Code, w.Body)
	}
	if len(storedDirs(root)) != before {
		t.Fatal("failed upload was not removed")
	}
	// Uploaded bytes survive the relay unchanged (small binary round trip).
	data := []byte("log\x00\xff\n")
	up := decodeUploads(t, e.upload("/api/upload?transfer=1", []upFile{{"report.bin", "application/octet-stream", data}}, bearer))[0]
	if got, _ := os.ReadFile(up.Path); !bytes.Equal(got, data) {
		t.Fatalf("bytes changed: %q", got)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// 审计 #9：Agent 放宽的范围是创建时的 cwd，不是随 cd 变化的当前目录；
// 打印的符号链接不授权未打印的目标（与 /api/artifact 同一口径）。
func TestDownloadScopeIsCreationCWDAndPrintedRealPath(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _ := uploadEnv(t)
	root := filepath.Join(e.home, "workspace")
	write(t, filepath.Join(root, "x"), "workspace")
	ws := e.workspace(root)
	created := filepath.Join(e.home, "created-cwd")
	moved := filepath.Join(e.home, "moved-cwd")
	write(t, filepath.Join(created, "a.txt"), "a")
	write(t, filepath.Join(moved, "b.txt"), "b")
	agent, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: created, Command: []string{"/bin/sh", "-c", "cd " + moved + " && sleep 30"}, Agent: json.RawMessage(`{"run":"fake-run","engine":"other"}`)})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		info, err := e.s.PTY.Get(agent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if info.CwdNow == moved {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("live cwd never became %s (is %s)", moved, info.CwdNow)
		}
	}
	if w := e.do("GET", downloadURL(ws, filepath.Join(created, "a.txt"), agent.ID), nil, bearer); w.Code != 200 {
		t.Fatalf("creation cwd: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", downloadURL(ws, filepath.Join(moved, "b.txt"), agent.ID), nil, bearer); w.Code != 403 {
		t.Fatalf("live cwd widened the scope: %d", w.Code)
	}

	run := os.Getenv("XDG_RUNTIME_DIR")
	target, link := filepath.Join(run, "real-report.log"), filepath.Join(run, "alias-report.log")
	write(t, target, "report")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	printed := func(path string) string {
		info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "printf '%s\\n' \"$1\"; sleep 30", "sh", path}})
		if err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if ok, _ := e.s.PTY.FileInRecentOutput(info.ID, path); ok {
				return info.ID
			}
			if time.Now().After(deadline) {
				t.Fatal("PTY did not print " + path)
			}
		}
	}
	if w := e.do("GET", downloadURL(ws, link, printed(link)), nil, bearer); w.Code != 403 {
		t.Fatalf("a printed symlink authorized its unprinted target: %d", w.Code)
	}
	if w := e.do("GET", downloadURL(ws, link, printed(target)), nil, bearer); w.Code != 200 {
		t.Fatalf("the printed resolved path must authorize: %d %s", w.Code, w.Body)
	}
}

func TestDownloadRefusesHardLinkedTempFile(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _ := uploadEnv(t)
	root := filepath.Join(e.home, "workspace")
	write(t, filepath.Join(root, "x"), "workspace")
	ws := e.workspace(root)
	run := os.Getenv("XDG_RUNTIME_DIR")
	secret, shared := filepath.Join(run, "secret.log"), filepath.Join(run, "shared.log")
	write(t, secret, "secret")
	if err := os.Link(secret, shared); err != nil {
		t.Fatal(err)
	}
	info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "printf '%s\\n' \"$1\"; sleep 30", "sh", shared}})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if ok, _ := e.s.PTY.FileInRecentOutput(info.ID, shared); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("PTY did not print the path")
		}
	}
	if w := e.do("GET", downloadURL(ws, shared, info.ID), nil, bearer); w.Code != 403 {
		t.Fatalf("hard-linked temp file: %d %s", w.Code, w.Body)
	}
}
