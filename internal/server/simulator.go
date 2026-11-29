package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"loom/internal/control"
	"loom/internal/simulator"
)

func (s *Server) simulatorRoutes(mux *http.ServeMux) {
	for _, op := range []string{"devices", "status", "screenshot", "connect", "disconnect", "input", "install", "launch"} {
		method := "POST"
		if op == "devices" || op == "status" || op == "screenshot" {
			method = "GET"
		}
		mux.HandleFunc(method+" /api/workspaces/{id}/simulator/"+op, func(w http.ResponseWriter, r *http.Request) { s.simulatorCall(w, r, op) })
	}
}

func (s *Server) simulatorCall(w http.ResponseWriter, r *http.Request, op string) {
	w.Header().Set("Cache-Control", "no-store")
	ws := r.PathValue("id")
	// A pane closed while its workspace was removed can still release its
	// exact lease. Every other operation requires a live workspace.
	if _, err := s.WS.Get(ws); err != nil && op != "disconnect" {
		writeError(w, 404, err)
		return
	}
	caller := cliCallerFrom(r.Context())
	// Frames and existing leases are private to the caller's workspace too.
	if caller.Agent && (caller.Workspace == "" || caller.Workspace != ws) {
		writeError(w, 403, errors.New("Agent 只能访问自己工作区绑定的模拟器"))
		return
	}
	args := map[string]any{}
	if r.Method == "GET" {
		for k, values := range r.URL.Query() {
			if k != "session" || op != "screenshot" || len(values) != 1 {
				writeError(w, 400, errors.New("模拟器查询参数无效"))
				return
			}
			args[k] = values[0]
		}
	} else {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		if err := dec.Decode(&args); err != nil {
			writeError(w, 400, err)
			return
		}
	}
	if err := simulator.Validate(op, ws, args); err != nil {
		writeError(w, 400, err)
		return
	}
	ctx := control.WithCaller(r.Context(), control.Caller{Run: caller.Run, Terminal: caller.Terminal})
	raw, err := s.Simulator.Call(ctx, op, ws, args)
	if err != nil {
		writeError(w, 502, err)
		return
	}
	writeJSON(w, 200, raw)
}
