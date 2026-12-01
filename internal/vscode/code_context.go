package vscode

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// pathInWindow checks the bridge window's authorized folders, including
// symlink boundaries. The window cannot report a file from a different repo.
func (h *hub) pathInWindow(w *extWindow, path string) bool {
	var roots []Root
	for _, p := range h.allowedRoots(w) {
		roots = append(roots, Root{Path: p})
	}
	return insideRoots(path, roots)
}

func (h *hub) codeContext(w *extWindow, msg extMsg) {
	if msg.Path == "" {
		h.toPagesOf(w, pageEvent{Type: "code_context"})
		return
	}
	ev := pageEvent{Type: "code_context", Path: filepath.Clean(msg.Path),
		Version: msg.Version, Dirty: msg.Dirty, Language: msg.Language, HasSelection: msg.HasSelection,
		StartLine: msg.StartLine, EndLine: msg.EndLine, SelEndLine: msg.SelEndLine,
		StartChar: msg.StartChar, EndChar: msg.EndChar}
	if _, inWindow, _ := h.deliverWindowEvent(w, ev, true); !inWindow {
		h.toPagesOf(w, pageEvent{Type: "code_context"})
	}
}

type contextRequest struct {
	WS      string   `json:"ws"`
	Context string   `json:"context"`
	Window  string   `json:"window"`
	Folders []string `json:"folders"`
	extMsg
}

type contextSnapshot struct {
	Path             string `json:"path"`
	Mode             string `json:"mode"`
	Version          int    `json:"version"`
	Dirty            bool   `json:"dirty"`
	Language         string `json:"language"`
	Text             string `json:"text"`
	StartLine        int    `json:"startLine,omitempty"`
	EndLine          int    `json:"endLine,omitempty"`
	SelectionEndLine int    `json:"selectionEndLine,omitempty"`
	StartCharacter   int    `json:"startCharacter,omitempty"`
	EndCharacter     int    `json:"endCharacter,omitempty"`
}

// AuthorizeContext verifies an explicit editor source independently of the
// Agent's terminal context. It grants no IDE tool access to the Agent.
func (m *Manager) AuthorizeContext(ws, context, window string, folders []string, path string) error {
	roots, _, err := m.workspaceRoots(ws)
	if err != nil {
		return err
	}
	win, err := m.hub.exactWindow(ws, context, window, folders)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(path) || !insideRoots(path, roots) || !m.hub.pathInWindow(win, path) {
		return errors.New("代码来源路径不在工作区及编辑器授权目录内")
	}
	return nil
}

// EditorFile is one file tab in the read-only editor_status answer.
type EditorFile struct {
	Path   string `json:"path"`
	Label  string `json:"label"`
	Active bool   `json:"active"`
	Dirty  bool   `json:"dirty"`
}

type editorWindowResult struct {
	Appearance  string       `json:"appearance,omitempty"`
	Dirty       *int         `json:"dirty"`
	DirtyFiles  []EditorFile `json:"dirtyFiles,omitempty"`
	RecentFiles []EditorFile `json:"recentFiles,omitempty"`
	Closed      bool         `json:"closed"`
}

func validEditorFiles(list []EditorFile) bool {
	if len(list) > 200 {
		return false
	}
	for _, f := range list {
		if !filepath.IsAbs(f.Path) || len(f.Label) > 300 || strings.ContainsRune(f.Path, '\x00') || strings.ContainsRune(f.Label, '\x00') {
			return false
		}
	}
	return true
}

func (h *hub) editorFilesInWindow(w *extWindow, lists ...[]EditorFile) bool {
	for _, list := range lists {
		for _, f := range list {
			if !h.pathInWindow(w, f.Path) {
				return false
			}
		}
	}
	return true
}

// A close is a native operation: VS Code owns Save / Don't Save / Cancel.
// A timeout or a disconnected/replaced connection never authorizes eviction.
func (m *Manager) handleEditorWindow(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Appearance string   `json:"appearance"`
		WS         string   `json:"ws"`
		Context    string   `json:"context"`
		Window     string   `json:"window"`
		Folders    []string `json:"folders"`
		Action     string   `json:"action"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || (req.Action != "status" && req.Action != "close") {
		writeError(w, http.StatusBadRequest, "需要精确编辑器身份及 status/close 操作")
		return
	}
	if req.Appearance != "" && (req.Action != "status" || req.Appearance != "dark" && req.Appearance != "light") {
		writeError(w, http.StatusBadRequest, "只有 status 可以等待 dark/light 配色")
		return
	}
	roots, status, err := m.workspaceRoots(req.WS)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	win, err := m.hub.exactWindow(req.WS, req.Context, req.Window, req.Folders)
	if err == nil {
		for _, folder := range req.Folders {
			if !insideRoots(folder, roots) {
				err = errors.New("编辑器目录不在工作区授权范围内")
				break
			}
		}
	}
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	timeout := extReplyTimeout
	if req.Action == "close" {
		timeout = 5 * time.Minute
	}
	res, err := m.hub.callTimeoutContext(r.Context(), win, extMsg{Type: "editor_" + req.Action, Appearance: req.Appearance}, timeout)
	if err == nil && res.Error != "" {
		err = errors.New(res.Error)
	}
	if err == nil && (!m.hub.sameConnection(req.WS, req.Context, req.Window, win) || !sameFolderSet(m.hub.windowFolders(win), req.Folders)) {
		err = errors.New("编辑器连接已变化，窗口保留")
	}
	var result editorWindowResult
	if err == nil {
		err = json.Unmarshal(res.Result, &result)
	}
	if err == nil && (result.Dirty == nil || *result.Dirty < 0 || result.Closed && *result.Dirty != 0 || !validEditorFiles(result.DirtyFiles) || !validEditorFiles(result.RecentFiles) || !m.hub.editorFilesInWindow(win, result.DirtyFiles, result.RecentFiles)) {
		err = errors.New("编辑器状态无效，窗口保留")
	}
	if err == nil && req.Appearance != "" && result.Appearance != req.Appearance {
		err = errors.New("VS Code 配色尚未就绪，请重试")
	}
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleCodeContext reads the current editor snapshot only when the user
// references it. No whole-file buffer is broadcast, persisted, or truncated.
func (m *Manager) handleCodeContext(w http.ResponseWriter, r *http.Request) {
	var req contextRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil ||
		(req.Mode != "file" && req.Mode != "selection") || req.Context == "" || req.Window == "" || len(req.Folders) == 0 || !filepath.IsAbs(req.Path) {
		writeError(w, http.StatusBadRequest, "需要代码上下文、绝对路径、连接和目录")
		return
	}
	roots, status, err := m.workspaceRoots(req.WS)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	win, err := m.hub.exactWindow(req.WS, req.Context, req.Window, req.Folders)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if !insideRoots(req.Path, roots) || !m.hub.pathInWindow(win, req.Path) {
		writeError(w, http.StatusForbidden, "路径不在工作区根目录内")
		return
	}
	msg := req.extMsg
	msg.Type, msg.Path = "context_snapshot", filepath.Clean(req.Path)
	res, err := m.hub.call(win, msg)
	if err == nil && res.Error != "" {
		err = errors.New(res.Error)
	}
	if err == nil && (!m.hub.sameConnection(req.WS, req.Context, req.Window, win) || !sameFolderSet(m.hub.windowFolders(win), req.Folders)) {
		err = errors.New("编辑器连接已变化，请重新选择")
	}
	var snapshot contextSnapshot
	if err == nil {
		err = json.Unmarshal(res.Result, &snapshot)
	}
	if err == nil && (snapshot.Path != msg.Path || snapshot.Mode != req.Mode || len(snapshot.Text) > maxSelectionText ||
		!utf8.ValidString(snapshot.Text) || strings.ContainsRune(snapshot.Text, '\x00')) {
		err = errors.New("编辑器返回的代码上下文无效")
	}
	if err == nil && req.Mode == "selection" && (snapshot.Text == "" || snapshot.StartLine != req.StartLine || snapshot.EndLine != req.EndLine ||
		snapshot.SelectionEndLine != req.SelEndLine || snapshot.StartCharacter != req.StartChar || snapshot.EndCharacter != req.EndChar) {
		err = errors.New("选区已变化，请重新选择")
	}
	if err == nil && (req.Version > 0 && snapshot.Version != req.Version || !insideRoots(req.Path, roots) || !m.hub.pathInWindow(win, req.Path)) {
		err = errors.New("代码上下文已变化，请重新选择")
	}
	if err == nil && req.Mode == "file" && !snapshot.Dirty {
		err = readableCodeFile(msg.Path)
	}
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

// contextWindow returns the exact live connection id bound to (ws, context),
// or nil. No latest-active fallback is allowed for page operations.
func (h *hub) contextWindow(ws, context, id string) *extWindow {
	h.mu.Lock()
	defer h.mu.Unlock()
	for win := range h.windows {
		if win.id != id || !win.hello {
			continue
		}
		for _, binding := range h.m.reg.lookup(win.key) {
			if binding.WS == ws && binding.Context == context {
				return win
			}
		}
	}
	return nil
}

func (h *hub) windowFolders(w *extWindow) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), w.folders...)
}

func sameFolderSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	aa, bb := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(aa)
	sort.Strings(bb)
	for i := range aa {
		if aa[i] != bb[i] {
			return false
		}
	}
	return true
}

// exactWindow enforces the page's server-issued connection id and its
// expected native folders. Missing folders are not a legacy wildcard: every
// outbound operation must name the actual connection's folder set.
func (h *hub) exactWindow(ws, context, id string, folders []string) (*extWindow, error) {
	if id == "" || len(folders) == 0 {
		return nil, errors.New(errNoWindow)
	}
	win := h.contextWindow(ws, context, id)
	if win == nil {
		return nil, errors.New(errNoWindow)
	}
	if !sameFolderSet(h.windowFolders(win), folders) {
		return nil, errors.New("编辑器连接已变化，请重新选择")
	}
	return win, nil
}

func (h *hub) sameConnection(ws, context, id string, win *extWindow) bool {
	return win != nil && h.contextWindow(ws, context, id) == win
}

func readableCodeFile(path string) error {
	// Nonblocking open lets fstat reject a FIFO without waiting for a writer.
	// The regular-file check and the bounded read use this same descriptor.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errors.New("文件已删除或无法读取，请重新选择")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("只能引用普通代码文件")
	}
	b, err := io.ReadAll(io.LimitReader(f, 8192))
	if err != nil {
		return err
	}
	// A bounded UTF-8 prefix can end inside its final rune; only an
	// incomplete trailing rune is allowed, never an invalid byte sequence.
	if len(b) == 8192 && !utf8.Valid(b) {
		for n := 1; n < utf8.UTFMax; n++ {
			if utf8.Valid(b[:len(b)-n]) && !utf8.FullRune(b[len(b)-n:]) {
				b = b[:len(b)-n]
				break
			}
		}
	}
	if strings.ContainsRune(string(b), '\x00') || !utf8.Valid(b) {
		return errors.New("二进制文件不能作为代码上下文")
	}
	return nil
}
