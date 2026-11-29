package vscode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestImageURIBoundary(t *testing.T) {
	// A 1x1 GIF is a valid raster; MIME is checked against its magic.
	gif := "R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"
	if err := validateImageURI("data:image/gif;base64," + gif); err != nil {
		t.Fatal(err)
	}
	for _, uri := range []string{"data:image/png;base64," + gif, "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte("<svg/>")), "https://example.com/a.png", "data:image/png;base64,!!"} {
		if validateImageURI(uri) == nil {
			t.Fatalf("accepted %s", uri)
		}
	}
}

// A terminal-scoped image outside the roots opens only when the artifact
// check accepts this workspace, terminal and path, and VS Code receives the
// canonical path it returned (v1.25).
func TestBridgeOpensGrantedImageOutsideRoots(t *testing.T) {
	f := &bridgeFixture{l: testEnv(t), idx: &recordingIndex{}}
	dirs := mkdirs(t, t.TempDir(), "a", "tmp")
	f.a = dirs[0]
	granted := filepath.Join(dirs[1], "shot.png")
	link := filepath.Join(dirs[1], "link.png")
	var asked [][3]string
	check := func(ws, terminal, path string) (string, error) {
		asked = append(asked, [3]string{ws, terminal, path})
		if ws == "w1" && terminal == "t1" && (path == granted || path == link) {
			return granted, nil
		}
		return "", errors.New("denied")
	}
	f.ts = newTestServer(t, Options{Roots: rootsOf(map[string][]Root{"w1": {{Path: f.a, Name: "a"}}}), Index: f.idx, ImagePath: check})
	f.ctxA = "root:" + f.a
	scope := openScope(t, f.ts, "w1", f.ctxA, f.a)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, f.l, scope, f.a)
	readPage(t, page, "windows")
	for _, m := range []map[string]any{
		{"type": "open", "context": f.ctxA, "path": granted},                   // no terminal
		{"type": "open", "context": f.ctxA, "path": granted, "terminal": "t2"}, // other terminal
		{"type": "open", "context": f.ctxA, "path": "/etc/passwd", "terminal": "t1"},
		{"type": "diff", "context": f.ctxA, "path": granted, "terminal": "t1"},   // only open
		{"type": "reveal", "context": f.ctxA, "path": granted, "terminal": "t1"}, // only open
	} {
		writePageTarget(t, f.ts, page, "w1", f.ctxA, scope, m)
		if ev := readPage(t, page, "error"); !strings.Contains(ev.Error, "工作区") {
			t.Fatalf("%v: %+v", m, ev)
		}
	}
	writePageTarget(t, f.ts, page, "w1", f.ctxA, scope, map[string]any{"type": "open", "path": link, "terminal": "t1", "preview": true})
	if req := ext.read(); req["type"] != "open" || req["path"] != granted {
		t.Fatalf("extension got %v, want the canonical %s", req, granted)
	}
	if len(asked) != 4 {
		t.Fatalf("checks %v", asked)
	}
}

// BG139-02: an Agent screenshot (up to 28 MB) goes to VS Code over its own
// HTTP request, so it never sits in the window socket's one read loop in front
// of the other feeds' subscribes; the bridge feed itself takes only small
// operations.
func TestBridgeImageGoesOverHTTPAndTheFeedTakesNoBigMessages(t *testing.T) {
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	window, folders := f.ts.route("w1", f.ctxA, f.scopeA)
	gif := "data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"
	post := func(body map[string]any) (int, string) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", f.ts.srv.URL+"/api/vscode/image", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+testToken)
		r, err := f.ts.client.Do(req)
		if err != nil {
			t.Error(err)
			return 0, ""
		}
		defer r.Body.Close()
		data, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(data)
	}
	good := map[string]any{"ws": "w1", "context": f.ctxA, "window": window, "folders": folders, "image": gif}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for kk, vv := range good {
			m[kk] = vv
		}
		m[k] = v
		return m
	}
	answer := func(reply map[string]any) (int, string) {
		type res struct {
			code int
			body string
		}
		ch := make(chan res, 1)
		go func() { c, b := post(good); ch <- res{c, b} }()
		req := ext.read()
		if req["type"] != "image" || req["image"] != gif {
			t.Fatalf("extension got %v", req)
		}
		reply["id"] = req["id"]
		ext.send(reply)
		r := <-ch
		return r.code, r.body
	}
	if code, body := answer(map[string]any{"result": map[string]any{}}); code != http.StatusOK {
		t.Fatalf("image: %d %s", code, body)
	}
	if code, body := answer(map[string]any{"error": "打不开"}); code != http.StatusConflict || !strings.Contains(body, "打不开") {
		t.Fatalf("extension failure: %d %s", code, body)
	}
	for _, c := range []struct {
		name string
		body map[string]any
		code int
	}{
		{"not an image", with("image", "data:image/png;base64,!!"), http.StatusBadRequest},
		{"another connection", with("window", "window-999"), http.StatusConflict},
		{"unknown workspace", with("ws", "w9"), http.StatusNotFound},
	} {
		if code, body := post(c.body); code != c.code {
			t.Fatalf("%s: %d %s", c.name, code, body)
		}
	}
	// The window socket's bridge feed takes operations, not payloads.
	writePageTarget(t, f.ts, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "open", "path": filepath.Join(f.a, strings.Repeat("x", 66<<10))})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := page.Read(ctx); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("a 66 KB bridge message: %v", err)
	}
}
