package vscode

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"loom/internal/imageinfo"
)

// maxImageRequest bounds one image request: the data URI and its identity.
const maxImageRequest = 28<<20 + 16<<10

// Image URIs never point at the dev machine filesystem. Validate both payload
// size and magic/dimensions before passing them to the read-only VS Code FS.
func validateImageURI(uri string) error {
	if len(uri) > 28<<20 {
		return errors.New("图片超过桥接大小限制")
	}
	header, data, ok := strings.Cut(uri, ";base64,")
	if !ok || !strings.HasPrefix(header, "data:image/") {
		return errors.New("无效的图片 URI")
	}
	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil || len(b) > 20<<20 {
		return errors.New("无效的图片 base64")
	}
	kind, err := imageinfo.Header(b)
	if err != nil {
		return err
	}
	if kind == "" || kind == "image/svg+xml" || header != "data:"+kind {
		return errors.New("图片类型与内容不符")
	}
	return nil
}

// handleImage shows an Agent screenshot (a data URI, up to 28 MB) in the exact
// editor connection. It is its own HTTP request rather than a bridge message
// (BG139-02): a payload this size on the window socket would sit in the one
// read loop every feed's subscribe passes through.
func (m *Manager) handleImage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WS      string   `json:"ws"`
		Context string   `json:"context"`
		Window  string   `json:"window"`
		Folders []string `json:"folders"`
		Image   string   `json:"image"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxImageRequest)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "图片请求格式不对或超过大小限制")
		return
	}
	if err := validateImageURI(req.Image); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, status, err := m.workspaceRoots(req.WS); err != nil {
		writeError(w, status, err.Error())
		return
	}
	win, err := m.hub.exactWindow(req.WS, req.Context, req.Window, req.Folders)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	res, err := m.hub.call(win, extMsg{Type: "image", Image: req.Image})
	if err == nil && res.Error != "" {
		err = errors.New(res.Error)
	}
	if err == nil && !m.hub.sameConnection(req.WS, req.Context, req.Window, win) {
		err = errors.New("编辑器连接已变化，请重新选择")
	}
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
