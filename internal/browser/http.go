package browser

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"loom/internal/control"
)

func body(r *http.Request, v any) error {
	b, e := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
	if e != nil {
		return e
	}
	if len(b) > 1<<20 {
		return usage("请求超过 1 MiB")
	}
	if e = decode(b, v); e != nil {
		return usage("无效 JSON：%v", e)
	}
	return nil
}

func jsonResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func faultBody(err error) map[string]any {
	code := "failed"
	var f *Fault
	if errors.As(err, &f) {
		code = f.Code
	} else if control.ExitCode(err) == 2 {
		code = "usage"
	}
	return map[string]any{"error": err.Error(), "code": code, "exitCode": exitCode(err)}
}

func writeFault(w http.ResponseWriter, err error) {
	status := 500
	var f *Fault
	if errors.As(err, &f) {
		status = f.Status
	} else if control.ExitCode(err) == 2 {
		status = 400
	}
	jsonResponse(w, status, faultBody(err))
}

func (h *Hub) requestScope(w http.ResponseWriter, r *http.Request) (string, bool) {
	ws := r.URL.Query().Get("ws")
	if err := h.scope(ws); err != nil {
		writeFault(w, err)
		return "", false
	}
	return ws, true
}

func (h *Hub) listTabs(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.requestScope(w, r)
	if !ok {
		return
	}
	h.mu.Lock()
	v := h.tabsStateLocked(ws)
	h.mu.Unlock()
	jsonResponse(w, 200, v)
}

// serveCommand keeps the HTTP surface metadata-only. Page operations and grants
// are reachable only through the Agent control method and the native bridge.
func (h *Hub) serveCommand(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.requestScope(w, r)
	if !ok {
		return
	}
	var p Params
	if err := body(r, &p); err != nil {
		writeFault(w, err)
		return
	}
	if err := noIdentity(p); err != nil {
		writeFault(w, err)
		return
	}
	if p.Op != "tabs" {
		writeFault(w, fault(403, "control_required", "HTTP 不能执行浏览器页面操作；需要本地 Argo 客户端和用户授权"))
		return
	}
	h.mu.Lock()
	v := h.tabsStateLocked(ws)
	h.mu.Unlock()
	jsonResponse(w, 200, v)
}

func noIdentity(p Params) error {
	if p.WS != "" {
		return usage("HTTP 身份和 workspace 由认证及 query 决定")
	}
	for _, s := range p.Commands {
		if err := noIdentity(s); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hub) Register(m *http.ServeMux) {
	m.HandleFunc("GET /api/browser/host", h.serveHost)
	m.HandleFunc("GET /api/browser/tabs", h.listTabs)
	m.HandleFunc("POST /api/browser/groups", h.createGroup)
	m.HandleFunc("PATCH /api/browser/groups/{id}", h.editGroup)
	m.HandleFunc("DELETE /api/browser/groups/{id}", h.editGroup)
	m.HandleFunc("POST /api/browser/grant", h.grantPage)
	m.HandleFunc("DELETE /api/browser/grant", h.revokePage)
	m.HandleFunc("POST /api/browser/evidence", h.serveEvidence)
	m.HandleFunc("POST /api/browser/command", h.serveCommand)
	m.HandleFunc("POST /api/browser/downloads", h.receiveDownload)
	m.HandleFunc("GET /api/browser/settings", h.getSettings)
	m.HandleFunc("PUT /api/browser/settings", h.putSettings)
	m.HandleFunc("GET /api/browser/demos", h.listDemos)
	m.HandleFunc("POST /api/browser/demos", h.saveDemo)
	m.HandleFunc("DELETE /api/browser/demos/{id}", h.deleteDemo)
}
