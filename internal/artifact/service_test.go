package artifact

import (
	"context"
	"encoding/json"
	"loom/internal/workspace/workspacetest"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/auth"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/ptyd/ptydtest"
	"loom/internal/workspace"
)

func errorStatus(err error) int { w := httptest.NewRecorder(); respondError(w, err); return w.Code }

func TestArtifactRoutes(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "loom-image-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR"} {
		d := filepath.Join(base, key)
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, d)
	}
	root := filepath.Join(base, "root")
	image := put(t, filepath.Join(root, "图 image.png"), pngBytes(1, 1))
	svg := put(t, filepath.Join(root, "image.svg"), []byte(`<svg width="4" height="3"><script>alert(1)</script></svg>`))
	html := put(t, filepath.Join(root, "demo.html"), []byte(`<!doctype html><html><script>alert(1)</script><p>demo</p></html>`))
	pdf := put(t, filepath.Join(root, "demo.pdf"), []byte("%PDF-1.7\n%%EOF"))
	md := put(t, filepath.Join(root, "demo.md"), []byte("# Hello"))
	mdx := put(t, filepath.Join(root, "demo.mdx"), []byte("# Hello MDX\n\n<Callout />"))
	office := put(t, filepath.Join(root, "demo.docx"), []byte("PK\x03\x04office"))
	outside := put(t, filepath.Join(base, "temp.png"), pngBytes(1, 1))
	store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	w, err := workspacetest.Create(store, "images", []workspace.Root{{Path: root, Name: "root", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := workspacetest.Create(store, "other", []workspace.Root{{Path: root, Name: "root", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(base, "pty", "pty.sock")
	client := ptydtest.Start(t, socket)
	term, err := client.Create(ptyd.CreateSpec{WS: w.ID, CWD: root, Agent: json.RawMessage(`{"run":"run-1"}`), Command: []string{"/bin/sh", "-c", `printf '%s\n' "$1"`, "fake-agent", outside}})
	if err != nil {
		t.Fatal(err)
	}
	for until := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if ok, _ := client.FileInRecentOutput(term.ID, outside); ok {
			break
		}
		if time.Now().After(until) {
			t.Fatal("output grant not recorded")
		}
	}
	other, err := client.Create(ptyd.CreateSpec{WS: w.ID, CWD: root, Command: []string{"/bin/true"}})
	if err != nil {
		t.Fatal(err)
	}
	called := false
	s := &Service{Store: store, PTY: func() *ptyd.Client { return client }, Preview: func(_ context.Context, req control.Request, ws string, _ []string, path string) (any, error) {
		called = true
		return map[string]string{"op": "preview", "path": path}, nil
	}}
	mux := http.NewServeMux()
	s.Register(mux)
	h := auth.New("image-test-token", auth.MemorySessions("image-test-token")).Wrap(mux)
	request := func(route, path, terminal string, authorized bool, etag string) *httptest.ResponseRecorder {
		t.Helper()
		q := url.Values{"ws": {w.ID}, "path": {path}}
		if terminal != "" {
			q.Set("terminal", terminal)
		}
		r := httptest.NewRequest("GET", route+"?"+q.Encode(), nil)
		if authorized {
			r.Header.Set("Authorization", "Bearer image-test-token")
		}
		if etag != "" {
			r.Header.Set("If-None-Match", etag)
		}
		r.Host = "127.0.0.1:12345"
		out := httptest.NewRecorder()
		h.ServeHTTP(out, r)
		return out
	}
	if r := request("/api/image", image, "", false, ""); r.Code != 401 {
		t.Fatalf("auth %d", r.Code)
	}
	r := request("/api/image", image, "", true, "")
	if r.Code != 200 {
		t.Fatalf("image %d %s", r.Code, r.Body)
	}
	for key, want := range map[string]string{"Content-Type": "image/png", "X-Content-Type-Options": "nosniff"} {
		if r.Header().Get(key) != want {
			t.Fatalf("%s=%s", key, r.Header().Get(key))
		}
	}
	if !strings.HasPrefix(r.Header().Get("Content-Disposition"), "inline;") || !strings.Contains(r.Header().Get("Cache-Control"), "private") || r.Header().Get("ETag") == "" {
		t.Fatal("missing image safety/cache headers")
	}
	etag := r.Header().Get("ETag")
	// The feature carries its own nosniff even when mounted without auth's
	// matching default; this also verifies the feature's response contract.
	bare := httptest.NewRecorder()
	s.serve(bare, httptest.NewRequest("GET", "/api/image?"+url.Values{"ws": {w.ID}, "path": {image}}.Encode(), nil), true)
	if bare.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("image handler omitted nosniff")
	}
	if r := request("/api/image", image, "", true, etag); r.Code != 304 {
		t.Fatalf("ETag %d", r.Code)
	}
	put(t, image, pngBytes(2, 1))
	if r := request("/api/image", image, "", true, etag); r.Code != 200 || r.Header().Get("ETag") == etag {
		t.Fatal("ETag did not change")
	}
	for _, p := range []string{svg, html} {
		r := request("/api/artifact", p, "", true, "")
		if r.Code != 200 || r.Header().Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
			t.Fatalf("sandbox %s: %d %v", p, r.Code, r.Header())
		}
	}
	for _, p := range []string{pdf, md, mdx, office} {
		if r := request("/api/artifact", p, "", true, ""); r.Code != 200 {
			t.Fatalf("document %s: %d %s", p, r.Code, r.Body)
		}
	}
	// Verify GET and HEAD for .mdx return text/markdown with identical workspace scope checks.
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, "/api/artifact?"+url.Values{"ws": {w.ID}, "path": {mdx}}.Encode(), nil)
		req.Header.Set("Authorization", "Bearer image-test-token")
		req.Host = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "text/markdown; charset=utf-8" {
			t.Fatalf("%s .mdx: %d type=%q body=%s", method, rec.Code, rec.Header().Get("Content-Type"), rec.Body)
		}
	}
	for _, terminal := range []string{"", other.ID} {
		if r := request("/api/image", outside, terminal, true, ""); r.Code != 403 {
			t.Fatalf("unmentioned terminal: %d %s", r.Code, r.Body)
		}
	}
	// Only an Agent's cwd widens the scope; a plain shell's cwd does not.
	shellCWD := put(t, filepath.Join(base, "shell-cwd", "plot.png"), pngBytes(1, 1))
	shell, err := client.Create(ptyd.CreateSpec{WS: w.ID, CWD: filepath.Dir(shellCWD), Command: []string{"/bin/true"}})
	if err != nil {
		t.Fatal(err)
	}
	if r := request("/api/image", shellCWD, shell.ID, true, ""); r.Code != 403 {
		t.Fatalf("shell cwd widened scope: %d %s", r.Code, r.Body)
	}
	if r := request("/api/image", outside, term.ID, true, ""); r.Code != 200 {
		t.Fatalf("mentioned temp: %d %s", r.Code, r.Body)
	}
	// The recent-output grant is one definition shared with /api/download and
	// /api/upload: the resolved path printed by the terminal. The old
	// artifact-only token heuristic required a dot, so a printed temp file
	// without an extension was denied although download accepted it.
	noExt := put(t, filepath.Join(base, "temp-image"), pngBytes(1, 1))
	noExtTerm, err := client.Create(ptyd.CreateSpec{WS: w.ID, CWD: root, Agent: json.RawMessage(`{"run":"run-2"}`), Command: []string{"/bin/sh", "-c", `printf '%s\n' "$1"`, "fake-agent", noExt}})
	if err != nil {
		t.Fatal(err)
	}
	for until := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if ok, _ := client.FileInRecentOutput(noExtTerm.ID, noExt); ok {
			break
		}
		if time.Now().After(until) {
			t.Fatal("output grant not recorded")
		}
	}
	if r := request("/api/image", noExt, noExtTerm.ID, true, ""); r.Code != 200 {
		t.Fatalf("printed temp without a dot: %d %s", r.Code, r.Body)
	}
	// The grant belongs to the terminal AND workspace; cached bytes cannot
	// be fetched by another terminal or a forged workspace query.
	r = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/image?"+url.Values{"ws": {w2.ID}, "path": {outside}, "terminal": {term.ID}}.Encode(), nil)
	s.serve(r, req, true)
	if r.Code != 403 {
		t.Fatalf("foreign workspace %d", r.Code)
	}
	params, _ := json.Marshal(map[string]string{"path": outside})
	if _, err := s.preview(context.Background(), control.Request{Terminal: term.ID, Run: "run-1", Params: params}); err != nil || !called {
		t.Fatalf("preview %v", err)
	}
	if _, err := s.preview(context.Background(), control.Request{Terminal: term.ID, Run: "wrong-run", Params: params}); err == nil {
		t.Fatal("forged run accepted")
	}
	r = request("/api/artifacts", "", "", true, "")
	var items []Item
	if json.Unmarshal(r.Body.Bytes(), &items) != nil || len(items) != 1 || items[0].Path != outside {
		t.Fatalf("artifact list %s", r.Body)
	}
}
