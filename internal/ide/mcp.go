package ide

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Bridge executes IDE tool calls in the loom-bridge VS Code extension.
type Bridge interface {
	IDEOpen(ctx context.Context, ws, context, path string, preview, preserveFocus bool, line, column int) error
	// IDEDiff shows oldContent against newContent; both are snapshots, so
	// the preview stays meaningful after Claude writes the file.
	IDEDiff(ctx context.Context, ws, context, path, oldContent, newContent, title string, preview, preserveFocus bool) error
	IDEDiagnostics(ctx context.Context, ws, context, path string) ([]byte, error)
	IDECloseTab(ctx context.Context, ws, context, name string) error
}

// toolTimeout bounds one tool call to the extension.
const toolTimeout = 15 * time.Second

// maxDiffContent bounds new_file_contents.
const maxDiffContent = 16 << 20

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
		go func(req rpcRequest) {
			resp := s.request(req)
			_ = cl.send(resp)
		}(req)
	}
}

func isNotification(id json.RawMessage) bool {
	s := strings.TrimSpace(string(id))
	return s == "" || s == "null"
}

func (s *Session) request(req rpcRequest) rpcResponse {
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
		res, err := s.callTool(p.Name, p.Arguments)
		if err != nil {
			return fail(-32603, err.Error())
		}
		resp.Result = res
		return resp
	}
	return fail(-32601, "未知方法 "+req.Method)
}

func (s *Session) notify(req rpcRequest, cl *client) {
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
			"description": "Open a file in the editor, optionally selecting a range.",
			"inputSchema": obj(map[string]any{
				"filePath":          map[string]any{"type": "string"},
				"preview":           map[string]any{"type": "boolean"},
				"startText":         map[string]any{"type": "string"},
				"endText":           map[string]any{"type": "string"},
				"selectToEndOfLine": map[string]any{"type": "boolean"},
				"makeFrontmost":     map[string]any{"type": "boolean"},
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
		{
			"name":        "getDiagnostics",
			"description": "Get language diagnostics from VS Code.",
			"inputSchema": obj(map[string]any{
				"uri": map[string]any{"type": "string"},
			}),
		},
		{
			"name":        "close_tab",
			"description": "Close a diff tab by name.",
			"inputSchema": obj(map[string]any{
				"tab_name": map[string]any{"type": "string"},
			}, "tab_name"),
		},
	}
}

func (s *Session) callTool(name string, raw json.RawMessage) (toolResult, error) {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	switch name {
	case "openFile":
		var p struct {
			FilePath      string `json:"filePath"`
			Preview       bool   `json:"preview"`
			MakeFrontmost *bool  `json:"makeFrontmost"`
		}
		if err := json.Unmarshal(raw, &p); err != nil || p.FilePath == "" {
			return toolResult{}, errors.New("openFile 需要 filePath")
		}
		path, err := s.checkPath(p.FilePath)
		if err != nil {
			return toolResult{}, err
		}
		front := p.MakeFrontmost == nil || *p.MakeFrontmost
		ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
		defer cancel()
		if err := s.m.opts.Bridge.IDEOpen(ctx, s.WS, s.Context, path, p.Preview, !front, 0, 0); err != nil {
			return toolResult{}, err
		}
		return toolResult{Content: []content{{Type: "text", Text: "Opened file: " + path}}}, nil
	case "openDiff":
		var p struct {
			OldPath  string `json:"old_file_path"`
			NewPath  string `json:"new_file_path"`
			Contents string `json:"new_file_contents"`
			TabName  string `json:"tab_name"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return toolResult{}, errors.New("openDiff 参数无效")
		}
		if len(p.Contents) > maxDiffContent {
			return toolResult{}, errors.New("openDiff 内容过大")
		}
		if p.OldPath == "" {
			p.OldPath = p.NewPath
		}
		if p.NewPath == "" {
			p.NewPath = p.OldPath
		}
		oldPath, err := s.checkPath(p.OldPath)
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
			// 只被动展示：预览标签、不抢焦点，失败不影响 Claude 的提示。旧内容
			// 现在读好（用户在终端里接受后 Claude 才写文件）；标题不用
			// tab_name，否则 Claude 随后的 close_tab 会把预览立刻关掉。
			old, err := snapshot(oldPath)
			if err != nil {
				log.Printf("ide: %s 的改动预览：%v", s.Run, err)
			} else {
				title := "Argo：" + filepath.Base(oldPath) + "（Agent 改动）"
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
					defer cancel()
					if err := s.m.opts.Bridge.IDEDiff(ctx, s.WS, s.Context, oldPath, old, p.Contents, title, true, true); err != nil {
						log.Printf("ide: %s 的改动预览：%v", s.Run, err)
					}
				}()
			}
		}
		return toolResult{}, errors.New("Argo 不在编辑器里替你确认改动，请在 Agent 的终端里回答 Claude 的权限提示")
	case "getDiagnostics":
		var p struct {
			URI string `json:"uri"`
		}
		_ = json.Unmarshal(raw, &p)
		path := ""
		if p.URI != "" {
			converted, err := uriPath(p.URI)
			if err != nil {
				return toolResult{}, err
			}
			if path, err = s.checkPath(converted); err != nil {
				return toolResult{}, err
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
		defer cancel()
		b, err := s.m.opts.Bridge.IDEDiagnostics(ctx, s.WS, s.Context, path)
		if err != nil {
			return toolResult{}, err
		}
		if len(b) == 0 {
			b = []byte("[]")
		}
		return toolResult{Content: []content{{Type: "text", Text: string(b)}}}, nil
	case "close_tab":
		var p struct {
			TabName string `json:"tab_name"`
		}
		_ = json.Unmarshal(raw, &p)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.m.opts.Bridge.IDECloseTab(ctx, s.WS, s.Context, p.TabName)
		}()
		return toolResult{Content: []content{{Type: "text", Text: "TAB_CLOSED"}}}, nil
	}
	return toolResult{}, errors.New("未知工具 " + name)
}

// snapshot reads the file before the edit; a file that does not exist yet
// is empty.
func snapshot(path string) (string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxDiffContent+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxDiffContent {
		return "", errors.New("文件过大，不显示预览")
	}
	return string(b), nil
}

// checkPath rejects paths outside the agent's workspace roots.
func (s *Session) checkPath(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", errors.New("需要绝对路径")
	}
	p = filepath.Clean(p)
	if !s.contains(p) {
		return "", errors.New("路径不在工作区根目录内")
	}
	return p, nil
}

// uriPath turns a file:// URI into a path; absolute paths pass through.
func uriPath(s string) (string, error) {
	if filepath.IsAbs(s) {
		return s, nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "file" {
		return "", errors.New("只支持 file:// URI 或绝对路径")
	}
	p := u.Path
	if u.Host != "" && u.Host != "localhost" {
		p = "//" + u.Host + p
	}
	if p == "" {
		return "", errors.New("URI 没有路径")
	}
	return filepath.Clean(p), nil
}

// notifySelection pushes selection_changed to every connected Claude client
// of this agent. Positions are 0-based like VS Code's; Claude Code counts a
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
