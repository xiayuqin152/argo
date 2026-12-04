package vscode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Review messages of loom-bridge (api.md v1.9, v1.11, v1.12; the HTTP
// contract is internal/review's /api/review/*):
//
//	extension → loomd  {id, type:"review", method, path:"/api/review/…[?query]", body?}
//	                   → {id, result} (the handler's JSON) or {id, error}
//	                   ws is filled in from the window's binding when absent and
//	                   must be one of the window's workspaces.
//	extension → page   {type:"pickAgent", requestId, purpose?, repo?, target?}
//	                   {type:"agentText", requestId, target, text}
//	page → extension   {type:"pickedAgent", context, requestId, target|null}
//	                   {type:"agentTextResult", context, requestId, ok, error?}
//	                   {type:"review", context, repo?, kind?, mode?, base?, head?,
//	                    run?, mr?, committed?, title?, filter?, note?} (open the
//	                    分支对比 view; filter and note: FT71-03)
//
// pickAgent reaching no page is answered at once with
// {type:"pickedAgent", requestId, error}.

// reviewNoteID is the shape of a note id the page may name (as
// review-format.js reviewMessage checks it).
var reviewNoteID = regexp.MustCompile(`^[\w.:-]{1,128}$`)

const (
	reviewTimeout = 60 * time.Second
	maxReviewBody = 4 << 20
	maxAgentText  = 512 << 10
	maxRequestID  = 64
)

// BridgeBinding is one (workspace, context) a VS Code window is opened for.
type BridgeBinding struct {
	WS      string
	Context string
}

// BridgeCaller describes the VS Code window a bridged review request came from.
type BridgeCaller struct {
	Bindings []BridgeBinding // most recently used first
	Roots    []string        // window folders that are workspace roots
}

type callerKey struct{}

// CallerFrom returns the window of a request forwarded by the bridge; ok
// is false for ordinary HTTP requests.
func CallerFrom(ctx context.Context) (BridgeCaller, bool) {
	c, ok := ctx.Value(callerKey{}).(BridgeCaller)
	return c, ok
}

// reviewPath validates the path of a review request.
func reviewPath(p string) (*url.URL, error) {
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Fragment != "" {
		return nil, errors.New("审阅请求路径不合法")
	}
	// /api/files/writer (FT85-01) is the one read-only route outside review.
	if !strings.HasPrefix(u.Path, "/api/review/") && u.Path != "/api/files/writer" || path.Clean(u.Path) != u.Path || strings.Contains(u.RawPath, "%2") {
		return nil, errors.New("审阅请求只能访问 /api/review/")
	}
	return u, nil
}

func (h *hub) callerOf(w *extWindow) BridgeCaller {
	h.mu.Lock()
	key := w.key
	h.mu.Unlock()
	var c BridgeCaller
	if key != "" {
		bs := h.m.reg.lookup(key)
		sort.SliceStable(bs, func(i, j int) bool { return bs[i].Used.After(bs[j].Used) })
		for _, b := range bs {
			c.Bindings = append(c.Bindings, BridgeBinding{WS: b.WS, Context: b.Context})
		}
	}
	c.Roots = h.allowedRoots(w)
	return c
}

// boundWS checks a requested workspace against the window's bindings; ""
// picks the most recently used one.
func (c BridgeCaller) boundWS(ws string) (string, error) {
	if ws == "" {
		return c.Bindings[0].WS, nil
	}
	for _, b := range c.Bindings {
		if b.WS == ws {
			return ws, nil
		}
	}
	return "", errors.New("该窗口不属于这个工作区")
}

// reviewRequest forwards one extension request to Options.Review.
func (h *hub) reviewRequest(w *extWindow, msg extMsg) (json.RawMessage, error) {
	if h.m.opts.Review == nil {
		return nil, errors.New("审阅服务不可用")
	}
	method := strings.ToUpper(msg.Method)
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
	default:
		return nil, errors.New("审阅请求方法不支持")
	}
	u, err := reviewPath(msg.Path)
	if err != nil {
		return nil, err
	}
	caller := h.callerOf(w)
	if len(caller.Roots) == 0 || len(caller.Bindings) == 0 {
		return nil, errors.New("该窗口不属于 Argo 工作区")
	}
	var body []byte
	hasBody := len(msg.Body) > 0 && string(msg.Body) != "null"
	switch method {
	case http.MethodGet, http.MethodDelete:
		if hasBody {
			return nil, fmt.Errorf("%s 请求不能带 body", method)
		}
		q := u.Query()
		ws, err := caller.boundWS(q.Get("ws"))
		if err != nil {
			return nil, err
		}
		q.Set("ws", ws)
		u.RawQuery = q.Encode()
	default:
		obj := map[string]json.RawMessage{}
		if hasBody {
			if err := json.Unmarshal(msg.Body, &obj); err != nil || obj == nil {
				return nil, errors.New("审阅请求 body 必须是 JSON 对象")
			}
		}
		var ws string
		if raw, ok := obj["ws"]; ok && json.Unmarshal(raw, &ws) != nil {
			return nil, errors.New("ws 必须是字符串")
		}
		if ws, err = caller.boundWS(ws); err != nil {
			return nil, err
		}
		obj["ws"], _ = json.Marshal(ws)
		if body, err = json.Marshal(obj); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), callerKey{}, caller), reviewTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u.RequestURI(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Host = "loom-bridge"
	req.RemoteAddr = "bridge"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.m.opts.Review.ServeHTTP(rec, req)
	out := rec.Body.Bytes()
	if len(out) > maxReviewBody {
		return nil, errors.New("审阅响应过大")
	}
	if rec.Code >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(out, &e) == nil && e.Error != "" {
			return nil, errors.New(e.Error)
		}
		return nil, fmt.Errorf("审阅请求失败：HTTP %d", rec.Code)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return json.RawMessage("null"), nil
	}
	if !json.Valid(out) {
		return nil, errors.New("审阅响应不是 JSON")
	}
	return out, nil
}

// repoAliases are the other names of repo under the window's roots (RP-N):
// git reports a repository by its real path, while a workspace root, and the
// cwd of an Agent started in it, may name it through a symlink.
func repoAliases(repo string, roots []string) []string {
	real, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{repo: true}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	add(real)
	for _, r := range roots {
		rr, err := filepath.EvalSymlinks(r)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(rr, real); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			add(filepath.Join(r, rel))
		}
	}
	return out
}

func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestID {
		return false
	}
	for _, c := range id {
		if !(c == '-' || c == '_' || c == '.' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

// fromWindowReview relays pickAgent and agentText to the window's pages.
func (h *hub) fromWindowReview(w *extWindow, msg extMsg) {
	if !validRequestID(msg.RequestID) {
		return
	}
	switch msg.Type {
	case "pickAgent":
		h.mu.Lock()
		window, folders := w.id, append([]string(nil), w.folders...)
		h.mu.Unlock()
		ev := pageEvent{Type: "pickAgent", RequestID: msg.RequestID, Purpose: msg.Purpose, Window: window, Folders: folders}
		if msg.Repo != "" && filepath.IsAbs(msg.Repo) {
			ev.Repo = filepath.Clean(msg.Repo)
			ev.RepoAliases = repoAliases(ev.Repo, h.allowedRoots(w))
		}
		// target is the thread's previous target (RV-04): the page preselects
		// it, and answers a follow-up with it at once while it is alive.
		if len(msg.Target) > 0 && len(msg.Target) <= 1024 && json.Valid(msg.Target) {
			ev.Target = msg.Target
		}
		if h.toPagesOf(w, ev) == 0 {
			w.send(map[string]any{"type": "pickedAgent", "requestId": msg.RequestID, "error": "Argo 页面未连接，无法选择 Agent"})
		}
	case "agentText":
		sendErr := func(reason string) {
			w.send(map[string]any{"type": "agentTextResult", "requestId": msg.RequestID, "ok": false, "error": reason})
		}
		switch {
		case msg.Text == "":
			sendErr("投递内容不能为空")
			return
		case len(msg.Text) > maxAgentText:
			sendErr("投递内容超过 512 KiB 上限，请拆分后分批发送")
			return
		case len(msg.Target) == 0 || !json.Valid(msg.Target):
			sendErr("投递目标不合法")
			return
		}
		if h.toPagesOf(w, pageEvent{Type: "agentText", RequestID: msg.RequestID, Target: msg.Target, Text: msg.Text}) == 0 {
			sendErr("Argo 页面未连接，无法投递")
		}
	}
}

// fromPageReview delivers the page's review messages to the context's
// window: "review" opens the 分支对比 view and waits for the window's
// answer; "pickedAgent" and "agentTextResult" answer their requestId.
func (h *hub) fromPageReview(p *pageConn, msg pageMsg, fail func(string)) {
	win, err := h.exactWindow(p.ws, msg.Context, msg.Window, msg.Folders)
	if err != nil {
		fail(err.Error())
		return
	}
	if msg.Type == "agentTextResult" {
		if !validRequestID(msg.RequestID) || len(msg.Error) > 4096 {
			fail("agentTextResult 消息不合法")
			return
		}
		win.send(map[string]any{"type": "agentTextResult", "requestId": msg.RequestID, "ok": msg.OK, "error": msg.Error})
		return
	}
	if msg.Type == "pickedAgent" {
		if !validRequestID(msg.RequestID) || (len(msg.Target) > 0 && !json.Valid(msg.Target)) {
			fail("pickedAgent 消息不合法")
			return
		}
		target := msg.Target
		if len(target) == 0 {
			target = json.RawMessage("null")
		}
		win.send(map[string]any{"type": "pickedAgent", "requestId": msg.RequestID, "target": target})
		return
	}
	req := extMsg{Type: "review", Kind: msg.Kind, Mode: msg.Mode, Base: msg.Base, Head: msg.Head, Run: msg.Run,
		MR: msg.MR, Committed: msg.Committed, Title: msg.Title, Filter: msg.Filter, Note: msg.Note}
	for _, s := range []string{msg.Kind, msg.Mode, msg.Base, msg.Head, msg.Run, msg.MR, msg.Title, msg.Filter, msg.Note} {
		if len(s) > 512 {
			fail("审阅参数过长")
			return
		}
	}
	if msg.Note != "" && !reviewNoteID.MatchString(msg.Note) {
		fail("审阅参数不合法")
		return
	}
	if msg.Repo != "" {
		roots, _, err := h.m.workspaceRoots(p.ws)
		if err != nil {
			fail(err.Error())
			return
		}
		if !insideRoots(msg.Repo, roots) {
			fail("路径不在工作区根目录内")
			return
		}
		req.Repo = filepath.Clean(msg.Repo)
	}
	res, err := h.call(win, req)
	if err == nil && !h.sameConnection(p.ws, msg.Context, msg.Window, win) {
		err = errors.New("编辑器连接已变化，请重新选择")
	}
	if err != nil {
		fail(err.Error())
		return
	}
	if res.Error != "" {
		fail(res.Error)
	}
}
