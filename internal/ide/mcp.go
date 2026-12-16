package ide

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"loom/internal/paths"
)

// Bridge waits for the workspace editor's receipt for each tool call.
type Bridge interface {
	// Line and column are 1-based; zero means unspecified.
	IDEOpen(ctx context.Context, ws, context, path string, preview, preserveFocus bool, line, column int) error
	// IDEDiff shows oldContent against newContent; both are snapshots, so
	// the preview stays meaningful after Claude writes the file.
	IDEDiff(ctx context.Context, ws, context, path, oldContent, newContent, title string, preview, preserveFocus bool) error
}

// toolTimeout bounds one editor request.
const toolTimeout = 15 * time.Second

// MaxDiffContent bounds each decoded text snapshot in bytes.
const MaxDiffContent = 1 << 20

// MCP protocol versions accepted by Claude Code 2.1.289.
var mcpVersions = map[string]bool{
	"2024-10-07": true, "2024-11-05": true, "2025-03-26": true, "2025-06-18": true, "2025-11-25": true,
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErrorBody   `json:"error,omitempty"`
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []content `json:"content"`
	IsError bool      `json:"isError,omitempty"`
}

// serve handles the WebSocket upgrade for one agent.
func (s *Session) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.authOK(r) {
		http.Error(w, "invalid IDE authorization token", http.StatusUnauthorized)
		return
	}
	// Bound to 127.0.0.1 and authenticated with the per-session token from
	// the lock file. Claude Code sends no Origin; a browser always does, so
	// no page reaches this endpoint (SEC-L5).
	if r.Header.Get("Origin") != "" {
		http.Error(w, "browser requests are refused", http.StatusForbidden)
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{"mcp"}, // Claude Code offers "mcp"
	})
	if err != nil {
		return
	}
	// The proposed text can occupy six JSON bytes per byte (\u0000),
	// in addition to the paths, title and RPC envelope.
	c.SetReadLimit(6*MaxDiffContent + (64 << 10))
	ctx, cancel := context.WithCancel(context.Background())
	cl := &client{c: c, ctx: ctx, cancel: cancel}
	defer func() {
		cl.shutdown()
		s.mu.Lock()
		delete(s.conns, cl)
		if len(s.conns) == 0 {
			s.showLock()
		}
		s.mu.Unlock()
	}()
	s.mu.Lock()
	// The session can close after HTTP hijacks the socket but before this
	// connection joins the set that close shuts down.
	select {
	case <-s.done:
		s.mu.Unlock()
		return
	default:
	}
	s.conns[cl] = struct{}{}
	s.hideLock()
	s.mu.Unlock()
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(data, &req); err != nil {
			continue
		}
		if isNotification(req.ID) {
			s.notify(req, cl)
			continue
		}
		// Register before dispatch so the very next frame can cancel the call.
		callCtx, stop := context.WithTimeout(ctx, toolTimeout)
		id := requestKey(req.ID)
		if _, busy := cl.calls.LoadOrStore(id, stop); busy {
			stop()
			_ = cl.send(rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcErrorBody{Code: -32600, Message: "请求 ID 正在使用"}})
			continue
		}
		go func() {
			defer stop()
			resp := s.request(callCtx, req)
			cl.calls.Delete(id)
			if callCtx.Err() != context.Canceled {
				_ = cl.send(resp)
			}
		}()
	}
}

// Match string IDs by value across JSON spellings, keeping "7" distinct
// from 7 and preserving the original ID in the response.
func requestKey(id json.RawMessage) string {
	var text string
	if len(id) > 0 && id[0] == '"' && json.Unmarshal(id, &text) == nil {
		return strconv.Quote(text)
	}
	return string(id)
}

func isNotification(id json.RawMessage) bool {
	s := strings.TrimSpace(string(id))
	return s == "" || s == "null"
}

func (s *Session) request(ctx context.Context, req rpcRequest) rpcResponse {
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	fail := func(code int, msg string) rpcResponse {
		resp.Error = &rpcErrorBody{Code: code, Message: msg}
		return resp
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		v := p.ProtocolVersion
		if !mcpVersions[v] {
			v = "2025-03-26"
		}
		resp.Result = map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "Argo", "version": s.m.opts.Version},
		}
		return resp
	case "ping":
		resp.Result = map[string]any{}
		return resp
	case "tools/list":
		resp.Result = map[string]any{"tools": tools()}
		return resp
	case "resources/list":
		resp.Result = map[string]any{"resources": []any{}}
		return resp
	case "prompts/list":
		resp.Result = map[string]any{"prompts": []any{}}
		return resp
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			return fail(-32602, "tools/call 参数无效")
		}
		res, err := s.callTool(ctx, p.Name, p.Arguments)
		if err != nil {
			return fail(-32603, err.Error())
		}
		resp.Result = res
		return resp
	}
	return fail(-32601, "未知方法 "+req.Method)
}

func (s *Session) notify(req rpcRequest, cl *client) {
	if req.Method == "notifications/cancelled" {
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(req.Params, &p) == nil {
			if stop, ok := cl.calls.Load(requestKey(p.RequestID)); ok {
				stop.(context.CancelFunc)()
			}
		}
		return
	}
	if req.Method != "ide_connected" && req.Method != "notifications/initialized" {
		return
	}
	s.selMu.Lock()
	manual, path := s.manualContext, s.record.ContextPath
	s.selMu.Unlock()
	// A native CLI can retain IDE context through a daemon/connection restart.
	// Its first initialized notification clears that context for manual sessions.
	// ContextPath was explicitly authorized when adopted. Clearing a retained
	// selection sends no code and does not expand the session's tool roots.
	if manual && path != "" {
		_ = cl.send(selectionMessage(Selection{Path: path, StartLine: 1, EndLine: 1}))
	}
}

func tools() []map[string]any {
	obj := func(props map[string]any, required ...string) map[string]any {
		s := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	return []map[string]any{
		{
			"name":        "openFile",
			"description": "Open a file in the editor at an optional 1-based line and column.",
			"inputSchema": obj(map[string]any{
				"filePath":      map[string]any{"type": "string"},
				"line":          map[string]any{"type": "integer", "minimum": 1},
				"column":        map[string]any{"type": "integer", "minimum": 1},
				"preview":       map[string]any{"type": "boolean"},
				"makeFrontmost": map[string]any{"type": "boolean"},
			}, "filePath"),
		},
		{
			"name":        "openDiff",
			"description": "Show proposed file contents as a diff.",
			"inputSchema": obj(map[string]any{
				"old_file_path":     map[string]any{"type": "string"},
				"new_file_path":     map[string]any{"type": "string"},
				"new_file_contents": map[string]any{"type": "string"},
				"tab_name":          map[string]any{"type": "string"},
			}, "old_file_path", "new_file_path", "new_file_contents", "tab_name"),
		},
	}
}

func (s *Session) callTool(ctx context.Context, name string, raw json.RawMessage) (toolResult, error) {
	if err := ctx.Err(); err != nil {
		return toolResult{}, err
	}
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	switch name {
	case "openFile":
		var p struct {
			FilePath      string `json:"filePath"`
			Line          int    `json:"line"`
			Column        int    `json:"column"`
			Preview       bool   `json:"preview"`
			MakeFrontmost *bool  `json:"makeFrontmost"`
		}
		if err := json.Unmarshal(raw, &p); err != nil || p.FilePath == "" {
			return toolResult{}, errors.New("openFile 需要 filePath")
		}
		path := filepath.Clean(p.FilePath)
		if _, err := s.checkPath(path); err != nil {
			return toolResult{}, err
		}
		front := p.MakeFrontmost == nil || *p.MakeFrontmost
		if err := s.m.opts.Bridge.IDEOpen(ctx, s.WS, s.Context, path, p.Preview, !front, p.Line, p.Column); err != nil {
			return toolResult{}, err
		}
		return toolResult{Content: []content{{Type: "text", Text: "Opened file: " + path}}}, nil
	case "openDiff":
		var p struct {
			OldPath  string  `json:"old_file_path"`
			NewPath  string  `json:"new_file_path"`
			Contents *string `json:"new_file_contents"`
		}
		if err := json.Unmarshal(raw, &p); err != nil || p.Contents == nil {
			return toolResult{}, errors.New("openDiff 参数无效")
		}
		if len(*p.Contents) > MaxDiffContent {
			return toolResult{}, errors.New("openDiff 内容过大")
		}
		if p.OldPath == "" {
			p.OldPath = p.NewPath
		}
		if p.NewPath == "" {
			p.NewPath = p.OldPath
		}
		oldPath := filepath.Clean(p.OldPath)
		real, err := s.checkPath(oldPath)
		if err != nil {
			return toolResult{}, err
		}
		if _, err := s.checkPath(p.NewPath); err != nil {
			return toolResult{}, err
		}
		// BG169-01: Claude Code 只在它自己的权限模式要问这次改动时才调用
		// openDiff，同时在终端里弹权限提示（2.1.289 实测：default 会调用；
		// bypassPermissions、acceptEdits、auto 不调用）。回 FILE_SAVED 就是替用户
		// 点了「接受」，所以这里从不接受：返回错误，由终端里的提示决定。
		if s.m.opts.Followed != nil && s.m.opts.Followed(s.Run) {
			// Both snapshots belong to this request. A page receipt only
			// confirms that the read-only preview was displayed.
			old, err := snapshot(real)
			if err != nil {
				return toolResult{}, err
			}
			title := "Argo：" + filepath.Base(oldPath) + "（Agent 改动）"
			if err := s.m.opts.Bridge.IDEDiff(ctx, s.WS, s.Context, oldPath, old, *p.Contents, title, true, true); err != nil {
				return toolResult{}, err
			}
		}
		return toolResult{}, errors.New("Argo 不在编辑器里替你确认改动，请在 Agent 的终端里回答 Claude 的权限提示")
	}
	return toolResult{}, errors.New("未知工具 " + name)
}

// snapshot reads the file before the edit; a file that does not exist yet
// is empty.
func snapshot(path string) (string, error) {
	f, err := paths.OpenRegular(path, os.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxDiffContent+1))
	if err != nil {
		return "", err
	}
	if len(b) > MaxDiffContent {
		return "", errors.New("文件过大，不显示预览")
	}
	return string(b), nil
}

// checkPath returns the resolved path for reads. The editor keeps the
// requested path so that links inside the session retain their names.
func (s *Session) checkPath(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", errors.New("需要绝对路径")
	}
	real, err := resolveExisting(p)
	if err != nil || !s.containsResolved(real, nil) {
		return "", errors.New("路径不在工作区根目录内")
	}
	return real, nil
}

// notifySelection pushes selection_changed to every connected Claude client
// of this agent. Positions are 0-based. Claude Code counts a
// selection ending at character 0 as not including that line.
func selectionMessage(sel Selection) map[string]any {
	line := func(v int) int {
		if v > 0 {
			return v - 1
		}
		return 0
	}
	char := func(v int) int {
		if v > 0 {
			return v
		}
		return 0
	}
	end := map[string]any{"line": line(sel.EndLine), "character": char(sel.EndChar)}
	return map[string]any{
		"jsonrpc": "2.0",
		"method":  "selection_changed",
		"params": map[string]any{
			"selection": map[string]any{
				"start":   map[string]any{"line": line(sel.StartLine), "character": char(sel.StartChar)},
				"end":     end,
				"isEmpty": sel.Text == "",
			},
			"text":     sel.Text,
			"filePath": sel.Path,
			"fileUrl":  (&url.URL{Scheme: "file", Path: sel.Path}).String(),
		},
	}
}

func (s *Session) notifySelection(sel Selection) error {
	msg := selectionMessage(sel)
	s.mu.Lock()
	conns := make([]*client, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	var first error
	for _, c := range conns {
		if err := c.send(msg); err != nil && first == nil {
			first = err
		}
	}
	return first
}
