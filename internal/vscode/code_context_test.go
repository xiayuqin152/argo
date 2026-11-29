package vscode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCodeContextSnapshotAndAuthorization(t *testing.T) {
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	file := filepath.Join(f.a, "中文 file.go")
	if err := os.WriteFile(file, []byte("disk content\n"), 0600); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"ws": "w1", "context": f.ctxA, "path": file, "mode": "selection", "version": 7,
		"active": true, "startLine": 2, "endLine": 3, "selectionEndLine": 4, "startCharacter": 2, "endCharacter": 0}
	ext.send(map[string]any{"type": "code_context", "path": file})
	event := readPage(t, page, "code_context")
	request["window"], request["folders"] = event.Window, event.Folders
	type response struct {
		status int
		body   []byte
	}
	post := func(body map[string]any) response {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", f.ts.srv.URL+"/api/vscode/context", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+testToken)
		r, err := f.ts.client.Do(req)
		if err != nil {
			t.Error(err)
			return response{}
		}
		defer r.Body.Close()
		data, _ := io.ReadAll(r.Body)
		return response{r.StatusCode, data}
	}
	readSnapshot := func(result any, failure string) response {
		ch := make(chan response, 1)
		go func() { ch <- post(request) }()
		req := ext.read()
		if req["type"] != "context_snapshot" || req["path"] != file {
			t.Fatalf("wrong snapshot request: %v", req)
		}
		if failure != "" {
			ext.send(map[string]any{"id": req["id"], "error": failure})
		} else {
			ext.send(map[string]any{"id": req["id"], "result": result})
		}
		return <-ch
	}
	snapshot := map[string]any{"path": file, "mode": "selection", "version": 7, "dirty": true, "text": "unsaved α\nβ\n",
		"startLine": 2, "endLine": 3, "selectionEndLine": 4, "startCharacter": 2, "endCharacter": 0}
	if r := readSnapshot(snapshot, ""); r.status != 200 || !bytes.Contains(r.body, []byte("unsaved α")) {
		t.Fatalf("snapshot %d %s", r.status, r.body)
	}
	if r := readSnapshot(nil, "选区已变化，请重新选择"); r.status != 409 || !bytes.Contains(r.body, []byte("选区已变化")) {
		t.Fatalf("stale %d %s", r.status, r.body)
	}
	snapshot["text"] = strings.Repeat("x", maxSelectionText+1)
	if r := readSnapshot(snapshot, ""); r.status != 409 {
		t.Fatalf("oversized snapshot accepted: %d", r.status)
	}
	request["mode"] = "file"
	if r := readSnapshot(map[string]any{"path": file, "mode": "file", "version": 7, "dirty": false}, ""); r.status != 200 {
		t.Fatalf("clean file: %d %s", r.status, r.body)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if r := readSnapshot(map[string]any{"path": file, "mode": "file", "version": 7, "dirty": false}, ""); r.status != 409 {
		t.Fatalf("deleted file accepted: %d", r.status)
	}
	// A dirty editor is authoritative even when its new file has not yet
	// been saved. Its complete buffer crosses the bounded snapshot path.
	if r := readSnapshot(map[string]any{"path": file, "mode": "file", "version": 7, "dirty": true, "text": "new unsaved file"}, ""); r.status != 200 {
		t.Fatalf("unsaved file: %d %s", r.status, r.body)
	}
	empty := readSnapshot(map[string]any{"path": file, "mode": "file", "version": 7, "dirty": true, "text": ""}, "")
	var emptyWire map[string]any
	if err := json.Unmarshal(empty.body, &emptyWire); err != nil || empty.status != 200 {
		t.Fatalf("empty dirty file: %d %s %v", empty.status, empty.body, err)
	}
	if text, present := emptyWire["text"]; !present || text != "" {
		t.Fatalf("empty buffer lost its string value over the HTTP wire: %s", empty.body)
	}
	for _, path := range []string{filepath.Join(f.b, "other.go"), filepath.Join(f.other, "outside.go")} {
		request["path"] = path
		if r := post(request); r.status != 403 {
			t.Fatalf("foreign path accepted: %s %d %s", path, r.status, r.body)
		}
	}
	outside := filepath.Join(f.other, "private.go")
	if err := os.WriteFile(outside, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(f.a, "escape.go")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	request["path"] = link
	if r := post(request); r.status != 403 {
		t.Fatalf("symlink escaped: %d %s", r.status, r.body)
	}
	request["path"], request["window"] = file, "page-invented-window"
	if r := post(request); r.status != 409 {
		t.Fatalf("fabricated source connection accepted: %d", r.status)
	}
	request["window"] = event.Window
	// A second live window of the same folder must not receive an old chip's
	// snapshot; disconnecting that chip's exact source is a visible failure.
	other := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	responseCh := make(chan response, 1)
	go func() { responseCh <- post(request) }()
	if got := ext.read(); got["type"] != "context_snapshot" {
		t.Fatalf("snapshot did not use its original connection: %v", got)
	}
	ext.conn.Close()
	if r := <-responseCh; r.status != 409 {
		t.Fatalf("disconnected source accepted: %d %s", r.status, r.body)
	}
	other.conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	var unexpected map[string]any
	if err := other.dec.Decode(&unexpected); err == nil {
		t.Fatalf("snapshot fell back to another window: %v", unexpected)
	}
}

func TestAuthorizeContext(t *testing.T) {
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	window, folders := f.ts.route("w1", f.ctxA, f.scopeA)
	file := filepath.Join(f.a, "source.go")
	if err := os.WriteFile(file, []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.ts.m.AuthorizeContext("w1", f.ctxA, window, folders, file); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, ws, context, window, path string
		folders                         []string
	}{
		{"other workspace", "w2", f.ctxA, window, file, folders},
		{"other context", "w1", f.ctxAB, window, file, folders},
		{"old connection", "w1", f.ctxA, "old-window", file, folders},
		{"wrong folders", "w1", f.ctxA, window, file, []string{f.b}},
		{"outside source window", "w1", f.ctxA, window, filepath.Join(f.b, "source.go"), folders},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := f.ts.m.AuthorizeContext(tc.ws, tc.context, tc.window, tc.folders, tc.path); err == nil {
				t.Fatal("foreign source authorized")
			}
		})
	}
	link := filepath.Join(f.a, "escape")
	if err := os.Symlink(f.b, link); err != nil {
		t.Fatal(err)
	}
	if err := f.ts.m.AuthorizeContext("w1", f.ctxA, window, folders, filepath.Join(link, "x.go")); err == nil {
		t.Fatal("source symlink escaped its native folders")
	}
}

func TestEditorWindowLifecycleAndIdentity(t *testing.T) {
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	window, folders := f.ts.route("w1", f.ctxA, f.scopeA)
	identity := map[string]any{"ws": "w1", "context": f.ctxA, "window": window, "folders": folders}
	type response struct {
		status int
		body   []byte
	}
	post := func(body map[string]any) response {
		data, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", f.ts.srv.URL+"/api/vscode/editor", bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+testToken)
		res, err := f.ts.client.Do(req)
		if err != nil {
			t.Error(err)
			return response{}
		}
		defer res.Body.Close()
		result, _ := io.ReadAll(res.Body)
		return response{res.StatusCode, result}
	}
	call := func(action string, result any) response {
		identity["action"] = action
		ch := make(chan response, 1)
		go func() { ch <- post(identity) }()
		req := ext.read()
		if req["type"] != "editor_"+action {
			t.Fatalf("wrong native lifecycle call %v", req)
		}
		ext.send(map[string]any{"id": req["id"], "result": result})
		return <-ch
	}
	for _, tc := range []struct {
		action string
		result map[string]any
	}{
		{"status", map[string]any{"dirty": 2}},
		{"close", map[string]any{"dirty": 2, "closed": false}},
		{"close", map[string]any{"dirty": 0, "closed": true}},
	} {
		res := call(tc.action, tc.result)
		if res.status != 200 {
			t.Fatalf("native decision %s: %d %s", tc.action, res.status, res.body)
		}
		var result map[string]any
		if err := json.Unmarshal(res.body, &result); err != nil {
			t.Fatal(err)
		}
		if result["dirty"] != float64(tc.result["dirty"].(int)) || tc.action == "close" && result["closed"] != tc.result["closed"] {
			t.Fatalf("native decision changed: %v", result)
		}
	}
	if res := call("status", map[string]any{"dirty": 1, "dirtyFiles": []any{map[string]any{"path": "/outside/secret.go", "label": "secret.go"}}}); res.status != 409 {
		t.Fatalf("editor path outside the window accepted: %d %s", res.status, res.body)
	}
	if res := call("status", map[string]any{"dirty": 1, "dirtyFiles": []any{map[string]any{"path": f.a + "/a.go", "label": "a.go", "active": true, "dirty": true}}}); res.status != 200 {
		t.Fatalf("editor file inside the window refused: %d %s", res.status, res.body)
	}
	if res := call("close", map[string]any{"dirty": 1, "closed": true}); res.status != 409 {
		t.Fatalf("dirty close accepted: %d %s", res.status, res.body)
	}
	identity["window"] = "stale-window"
	if res := post(identity); res.status != 409 {
		t.Fatalf("stale source accepted: %d", res.status)
	}
	identity["window"], identity["ws"] = window, "w2"
	if res := post(identity); res.status != 409 {
		t.Fatalf("foreign workspace accepted: %d", res.status)
	}
}

func TestCodeContextEventsAndBinaryFiles(t *testing.T) {
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	file := filepath.Join(f.a, "same.go")
	ext.send(map[string]any{"type": "code_context", "path": file, "version": 3, "hasSelection": true, "startLine": 2, "endLine": 3, "selectionEndLine": 4, "endCharacter": 0})
	ev := readPage(t, page, "code_context")
	if ev.Path != file || !ev.HasSelection || ev.SelEndLine != 4 || ev.EndChar != 0 || ev.Version != 3 || ev.Window == "" || len(ev.Folders) != 1 || ev.Folders[0] != f.a {
		t.Fatalf("lost editor metadata: %+v", ev)
	}
	ext.send(map[string]any{"type": "code_context"})
	if ev := readPage(t, page, "code_context"); ev.Path != "" {
		t.Fatalf("editor close was not cleared: %+v", ev)
	}
	if err := os.WriteFile(file, []byte("binary\x00payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := readableCodeFile(file); err == nil {
		t.Fatal("binary file accepted")
	}
	if err := os.WriteFile(file, []byte(strings.Repeat("x", 8191)+"中文"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := readableCodeFile(file); err != nil {
		t.Fatalf("UTF-8 prefix boundary rejected: %v", err)
	}
}

func TestCodeContextRejectsFIFOWithoutWriter(t *testing.T) {
	if path := os.Getenv("LOOM_CONTEXT_FIFO_FIXTURE"); path != "" {
		if err := readableCodeFile(path); err == nil || !strings.Contains(err.Error(), "普通代码文件") {
			t.Fatalf("FIFO was not rejected as non-regular: %v", err)
		}
		return
	}
	fifo := filepath.Join(t.TempDir(), "context.fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	// A blocked open must fail this test within a bound, without leaving a
	// stuck test goroutine or requiring a writer to release the FIFO.
	// The test alarm stops when m.Run returns, so TestMain can finish its
	// isolated resource cleanup without spending the FIFO rejection budget.
	cmd := exec.Command(os.Args[0], "-test.run=^TestCodeContextRejectsFIFOWithoutWriter$", "-test.timeout=2s")
	cmd.Env = append(os.Environ(), "LOOM_CONTEXT_FIFO_FIXTURE="+fifo)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bounded FIFO rejection failed: %v %s", err, out)
	}
}

// Direct handler/native-pipe tests: no HTTP listener, bridge service or host.
func TestEditorAppearanceStatus(t *testing.T) {
	for _, scenario := range []string{"match", "ordinary", "mismatch", "missing", "stale", "folders", "cancel", "disconnect"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			server, native := net.Pipe()
			defer server.Close()
			defer native.Close()
			native.SetDeadline(time.Now().Add(5 * time.Second))
			m := &Manager{opts: Options{Roots: func(string) ([]Root, error) { return []Root{{Path: root}}, nil }}, reg: &registry{bindings: []binding{{Key: "file:private", WS: "w", Context: "ctx"}}}}
			win := &extWindow{id: "window-1", hello: true, key: "file:private", folders: []string{root}, conn: server, pending: map[int]chan extMsg{}}
			m.hub = &hub{m: m, windows: map[*extWindow]struct{}{win: {}}}
			appearance := "light"
			if scenario == "ordinary" {
				appearance = ""
			}
			body, _ := json.Marshal(map[string]any{"ws": "w", "context": "ctx", "window": win.id, "folders": win.folders, "action": "status", "appearance": appearance})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequest("POST", "/api/vscode/editor", bytes.NewReader(body)).WithContext(ctx)
			out := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { m.handleEditorWindow(out, req); close(done) }()
			decoder := json.NewDecoder(native)
			var request extMsg
			if err := decoder.Decode(&request); err != nil {
				t.Fatal(err)
			}
			if request.Type != "editor_status" || request.Appearance != appearance || request.Cancel {
				t.Fatalf("wrong native request: %+v", request)
			}
			if scenario == "cancel" {
				cancel()
				var cancelled extMsg
				if err := decoder.Decode(&cancelled); err != nil || !cancelled.Cancel || cancelled.Type != "editor_status" || string(cancelled.ID) != string(request.ID) {
					t.Fatalf("cancel did not reach the exact request: %+v %v", cancelled, err)
				}
			} else if scenario == "disconnect" {
				m.hub.removeWindow(win)
			} else {
				if scenario == "stale" {
					m.hub.mu.Lock()
					win.id = "window-replaced"
					m.hub.mu.Unlock()
				}
				if scenario == "folders" {
					m.hub.mu.Lock()
					win.folders = []string{filepath.Join(root, "other")}
					m.hub.mu.Unlock()
				}
				result := map[string]any{"dirty": 0, "appearance": "light"}
				if scenario == "ordinary" {
					delete(result, "appearance")
				}
				if scenario == "mismatch" {
					result["appearance"] = "dark"
				}
				if scenario == "missing" {
					delete(result, "appearance")
				}
				data, _ := json.Marshal(result)
				m.hub.reply(win, extMsg{ID: request.ID, Result: data})
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("handler did not finish")
			}
			want := http.StatusConflict
			if scenario == "match" || scenario == "ordinary" {
				want = http.StatusOK
			}
			if out.Code != want {
				t.Fatalf("status=%d body=%s", out.Code, out.Body)
			}
			m.hub.mu.Lock()
			pending := len(win.pending)
			m.hub.mu.Unlock()
			if pending != 0 {
				t.Fatalf("leaked pending requests: %d", pending)
			}
		})
	}
}

func TestEditorAppearanceTimeoutCancelsNativeWait(t *testing.T) {
	server, native := net.Pipe()
	defer server.Close()
	defer native.Close()
	native.SetDeadline(time.Now().Add(5 * time.Second))
	h := &hub{}
	win := &extWindow{conn: server, pending: map[int]chan extMsg{}}
	done := make(chan error, 1)
	go func() {
		_, err := h.callTimeoutContext(context.Background(), win, extMsg{Type: "editor_status", Appearance: "light"}, time.Millisecond)
		done <- err
	}()
	decoder := json.NewDecoder(native)
	var request, cancelled extMsg
	if err := decoder.Decode(&request); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&cancelled); err != nil {
		t.Fatal(err)
	}
	if !cancelled.Cancel || string(cancelled.ID) != string(request.ID) {
		t.Fatalf("wrong cancellation: %+v", cancelled)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "没有响应") {
		t.Fatalf("timeout error: %v", err)
	}
	if len(win.pending) != 0 {
		t.Fatal("timeout left a pending request")
	}
}

func TestEditorAppearanceRejectsInvalidMode(t *testing.T) {
	for _, body := range []string{`{"action":"status","appearance":"system"}`, `{"action":"close","appearance":"light"}`} {
		out := httptest.NewRecorder()
		(&Manager{}).handleEditorWindow(out, httptest.NewRequest("POST", "/api/vscode/editor", strings.NewReader(body)))
		if out.Code != http.StatusBadRequest {
			t.Fatalf("invalid appearance accepted: %d", out.Code)
		}
	}
}
