package vscode

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// fakeReview records the requests the bridge forwards.
type fakeReview struct {
	mu   sync.Mutex
	reqs []recordedReview
}

type recordedReview struct {
	method, uri, body string
	caller            BridgeCaller
	hasCaller         bool
}

func (f *fakeReview) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	c, ok := CallerFrom(r.Context())
	f.mu.Lock()
	f.reqs = append(f.reqs, recordedReview{r.Method, r.URL.RequestURI(), string(b), c, ok})
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/review/fail":
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(`{"error":"extcli: 需要登录"}`))
	case "/api/review/empty":
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Write([]byte(`{"ok":true,"path":"` + r.URL.Path + `"}`))
	}
}

func (f *fakeReview) last() recordedReview {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1]
}

func (f *fakeReview) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func newReviewFixture(t *testing.T) (*bridgeFixture, *fakeReview) {
	t.Helper()
	rv := &fakeReview{}
	f := &bridgeFixture{l: testEnv(t), idx: &recordingIndex{}}
	dirs := mkdirs(t, t.TempDir(), "a", "b", "other")
	f.a, f.b, f.other = dirs[0], dirs[1], dirs[2]
	ws := map[string][]Root{
		"w1": {{Path: f.a, Name: "a"}, {Path: f.b, Name: "b"}},
		"w2": {{Path: f.other, Name: "other"}},
	}
	f.ts = newTestServer(t, Options{Roots: rootsOf(ws), Index: f.idx, Review: rv})
	f.ctxA = "root:" + f.a
	f.scopeA = openScope(t, f.ts, "w1", f.ctxA, f.a)
	return f, rv
}

func TestBridgeReviewForwarding(t *testing.T) {
	f, rv := newReviewFixture(t)
	ext := dialExt(t, f.l, f.scopeA, f.a)
	ext.send(map[string]any{"id": 1, "type": "review", "method": "POST", "path": "/api/review/notes?x=1", "body": map[string]any{"repo": f.a, "body": "这是啥"}})
	res := ext.read()
	if res["id"] != float64(1) || res["error"] != nil || res["result"].(map[string]any)["path"] != "/api/review/notes" {
		t.Fatalf("reply %v", res)
	}
	got := rv.last()
	if got.method != "POST" || got.uri != "/api/review/notes?x=1" || !got.hasCaller {
		t.Fatalf("forwarded %+v", got)
	}
	var body map[string]any
	json.Unmarshal([]byte(got.body), &body)
	if body["body"] != "这是啥" || body["ws"] != "w1" {
		t.Fatalf("body %q: ws is filled in from the binding", got.body)
	}
	if len(got.caller.Roots) != 1 || got.caller.Roots[0] != f.a || len(got.caller.Bindings) != 1 ||
		got.caller.Bindings[0] != (BridgeBinding{WS: "w1", Context: f.ctxA}) {
		t.Fatalf("caller %+v", got.caller)
	}
	// GET gets ws= in the query; PUT keeps an explicit, bound ws.
	ext.send(map[string]any{"id": 2, "type": "review", "method": "GET", "path": "/api/review/files?repo=" + url.QueryEscape(f.a) + "&kind=worktree"})
	if res := ext.read(); res["error"] != nil {
		t.Fatalf("get %v", res)
	}
	if u, _ := url.Parse(rv.last().uri); u.Query().Get("ws") != "w1" || u.Query().Get("repo") != f.a || u.Query().Get("kind") != "worktree" {
		t.Fatalf("get forwarded as %s", rv.last().uri)
	}
	ext.send(map[string]any{"id": 3, "type": "review", "method": "PUT", "path": "/api/review/notes/n1", "body": map[string]any{"ws": "w1", "resolved": true}})
	if res := ext.read(); res["error"] != nil || rv.last().method != "PUT" {
		t.Fatalf("put %v %+v", res, rv.last())
	}

	// FT85-01: the one read-only route outside review.
	ext.send(map[string]any{"id": 6, "type": "review", "method": "GET", "path": "/api/files/writer?path=%2Ftmp%2Fr.md"})
	if res := ext.read(); res["error"] != nil || !strings.HasPrefix(rv.last().uri, "/api/files/writer?") {
		t.Fatalf("writer %v %+v", res, rv.last())
	}

	// Errors keep the handler's message; empty bodies become null.
	ext.send(map[string]any{"id": 4, "type": "review", "method": "GET", "path": "/api/review/fail"})
	if res := ext.read(); res["error"] != "extcli: 需要登录" {
		t.Fatalf("fail reply %v", res)
	}
	ext.send(map[string]any{"id": 5, "type": "review", "method": "DELETE", "path": "/api/review/empty"})
	if res := ext.read(); res["error"] != nil || res["result"] != nil {
		t.Fatalf("empty reply %v", res)
	}
}

func TestBridgeReviewRefusals(t *testing.T) {
	f, rv := newReviewFixture(t)
	ext := dialExt(t, f.l, f.scopeA, f.a)
	for i, bad := range []map[string]any{
		{"method": "GET", "path": "/api/vscode/url"},
		{"method": "GET", "path": "/api/files/read"},
		{"method": "GET", "path": "/api/files/writer/../read"},
		{"method": "GET", "path": "/api/review/../vscode/url"},
		{"method": "GET", "path": "/api/review/%2e%2e/x"},
		{"method": "GET", "path": "http://evil/api/review/x"},
		{"method": "PATCH", "path": "/api/review/x"},
		{"method": "GET", "path": "/api/review/x", "body": map[string]any{"a": 1}},
		{"method": "GET", "path": "/api/review/x?ws=w2"}, // not this window's workspace
		{"method": "POST", "path": "/api/review/notes", "body": map[string]any{"ws": "w2"}},
		{"method": "POST", "path": "/api/review/notes", "body": []int{1}},
	} {
		bad["id"] = 100 + i
		bad["type"] = "review"
		ext.send(bad)
		if res := ext.read(); res["error"] == nil {
			t.Fatalf("%v accepted: %v", bad, res)
		}
	}
	// A window Loom did not open (no workspace roots) is refused.
	stray := dialExt(t, f.l, "", f.other)
	stray.send(map[string]any{"id": 9, "type": "review", "method": "GET", "path": "/api/review/notes"})
	if res := stray.read(); res["error"] == nil {
		t.Fatalf("unbound window got %v", res)
	}
	if n := rv.count(); n != 0 {
		t.Fatalf("%d refused requests reached the handler", n)
	}
}

// TestBridgeReviewPageMessages: the page opens the review view, answers
// pickAgent, and receives agentText.
func TestBridgeReviewPageMessages(t *testing.T) {
	f, _ := newReviewFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	// pickAgent with no page of the window's workspace is answered at once.
	lonely := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	lonely.conn.Close()
	readPage(t, page, "windows")

	writePage(t, page, map[string]any{"type": "review", "context": f.ctxA, "window": "window-0", "folders": []string{f.a}, "repo": f.a, "kind": "branch", "base": "main"})
	if ev := readPage(t, page, "error"); ev.Error != errNoWindow {
		t.Fatalf("no window: %+v", ev)
	}
	ext := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	f.write(t, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "review", "repo": f.a, "kind": "refs", "mode": "direct", "base": "main", "head": "feature", "title": "看看"})
	req := ext.read()
	if req["type"] != "review" || req["repo"] != f.a || req["kind"] != "refs" || req["mode"] != "direct" || req["base"] != "main" || req["head"] != "feature" || req["title"] != "看看" || req["id"] == nil {
		t.Fatalf("review forwarded as %v", req)
	}
	ext.send(map[string]any{"id": req["id"], "result": true})
	// FT71-03: the session pane's 「未改」 opens the review filtered, on one comment.
	f.write(t, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "review", "repo": f.a, "mode": "agent", "run": "run-7", "filter": "is:untouched", "note": "0123456789abcdef-01234567"})
	if req = ext.read(); req["run"] != "run-7" || req["filter"] != "is:untouched" || req["note"] != "0123456789abcdef-01234567" {
		t.Fatalf("filtered review forwarded as %v", req)
	}
	ext.send(map[string]any{"id": req["id"], "result": true})
	f.write(t, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "review", "repo": f.a, "note": "../x"})
	if ev := readPage(t, page, "error"); ev.Error != "审阅参数不合法" {
		t.Fatalf("bad note id: %+v", ev)
	}
	f.write(t, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "review", "repo": f.other})
	if ev := readPage(t, page, "error"); ev.Error != "路径不在工作区根目录内" {
		t.Fatalf("outside repo: %+v", ev)
	}

	ext.send(map[string]any{"type": "pickAgent", "requestId": "r1", "purpose": "ask", "repo": f.a})
	ev := readPage(t, page, "pickAgent")
	if ev.Context != f.ctxA || ev.RequestID != "r1" || ev.Purpose != "ask" || ev.Repo != f.a {
		t.Fatalf("pickAgent %+v", ev)
	}
	// RV-04: the thread's previous target travels with the request.
	ext.send(map[string]any{"type": "pickAgent", "requestId": "r1b", "purpose": "followup", "repo": f.a, "target": map[string]any{"run": "run-7", "name": "Claude"}})
	if ev := readPage(t, page, "pickAgent"); ev.RequestID != "r1b" || ev.Purpose != "followup" || !strings.Contains(string(ev.Target), `"run-7"`) {
		t.Fatalf("pickAgent with a previous target %+v", ev)
	}
	writePage(t, page, map[string]any{"type": "pickedAgent", "context": f.ctxA, "window": ev.Window, "folders": ev.Folders, "requestId": "r1", "target": map[string]any{"kind": "terminal", "terminal": "t7"}})
	got := ext.read()
	if got["type"] != "pickedAgent" || got["requestId"] != "r1" || got["target"].(map[string]any)["terminal"] != "t7" {
		t.Fatalf("pickedAgent %v", got)
	}
	writePage(t, page, map[string]any{"type": "pickedAgent", "context": f.ctxA, "window": ev.Window, "folders": ev.Folders, "requestId": "r2"})
	if got := ext.read(); got["requestId"] != "r2" || got["target"] != nil {
		t.Fatalf("cancelled pick %v", got)
	}
	ext.send(map[string]any{"type": "agentText", "requestId": "r1", "target": map[string]any{"kind": "terminal", "terminal": "t7"}, "text": "File: a.go"})
	window, folders := f.ts.route("w1", f.ctxA, f.scopeA)
	if ev := readPage(t, page, "agentText"); ev.Context != f.ctxA || ev.Window != window || !sameFolderSet(ev.Folders, folders) ||
		ev.Text != "File: a.go" || !strings.Contains(string(ev.Target), "t7") {
		t.Fatalf("agentText %+v; want window %s folders %v", ev, window, folders)
	}
	f.write(t, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "agentTextResult", "requestId": "r1", "ok": true})
	if got := ext.read(); got["type"] != "agentTextResult" || got["requestId"] != "r1" || got["ok"] != true {
		t.Fatalf("agentTextResult %v", got)
	}

	// The window of another workspace's only page: nobody listens.
	other := dialExt(t, f.l, "", f.other)
	other.send(map[string]any{"type": "pickAgent", "requestId": "r3"})
	if got := other.read(); got["type"] != "pickedAgent" || got["requestId"] != "r3" || got["error"] == nil {
		t.Fatalf("pickAgent without a page: %v", got)
	}
	other.send(map[string]any{"type": "agentText", "requestId": "r4", "target": map[string]any{"terminal": "t7"}, "text": "File: a.go"})
	if got := other.read(); got["type"] != "agentTextResult" || got["requestId"] != "r4" || got["ok"] != false || got["error"] == nil {
		t.Fatalf("agentText without a page: %v", got)
	}

	// Invalid or oversized agentText with a valid requestId must always answer
	// with agentTextResult {ok:false, error:...} instead of dropping silently.
	for _, tc := range []struct {
		name string
		msg  map[string]any
		want string
	}{
		{"empty text", map[string]any{"type": "agentText", "requestId": "bad-empty", "target": map[string]any{"terminal": "t7"}, "text": ""}, "不能为空"},
		{"oversized text", map[string]any{"type": "agentText", "requestId": "bad-big", "target": map[string]any{"terminal": "t7"}, "text": strings.Repeat("a", maxAgentText+1)}, "512 KiB"},
		{"missing target", map[string]any{"type": "agentText", "requestId": "bad-target", "text": "File: a.go"}, "目标不合法"},
	} {
		ext.send(tc.msg)
		got := ext.read()
		if got["type"] != "agentTextResult" || got["requestId"] != tc.msg["requestId"] || got["ok"] != false || !strings.Contains(got["error"].(string), tc.want) {
			t.Fatalf("%s: got %v, want agentTextResult error containing %q", tc.name, got, tc.want)
		}
	}
}
