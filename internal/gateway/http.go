package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
)

// RegisterHTTP mounts the settings page's view of refused connections on
// loomd's API mux, behind its auth guard (token, Host, Origin):
//
//	GET  /api/gateway/refusals → {"enabled":false} without a gateway, else
//	     {"enabled":true, …RefusalReport}
//	GET  /api/gateway/disconnects → {"enabled":false} without a gateway, else
//	     {"enabled":true,"disconnects":[Disconnect…]} most recent first, plus
//	     "unreadable" (why the log on disk could not be read) and "notSaved"
//	     (new drops stay in memory) when it could not
//	POST /api/gateway/unban {"address"} → {"unbanned":address}; 404 when the
//	     address is not banned
//
// current returns the running gateway, nil before it starts or in local mode.
func RegisterHTTP(mux *http.ServeMux, current func() *Gateway) {
	mux.HandleFunc("GET /api/gateway/refusals", func(w http.ResponseWriter, r *http.Request) {
		g := current()
		if g == nil {
			writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Enabled bool `json:"enabled"`
			RefusalReport
		}{true, g.Refusals()})
	})
	mux.HandleFunc("GET /api/gateway/disconnects", func(w http.ResponseWriter, r *http.Request) {
		g := current()
		if g == nil {
			writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Enabled bool `json:"enabled"`
			DisconnectReport
		}{true, g.Disconnects()})
	})
	mux.HandleFunc("POST /api/gateway/unban", func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Address string `json:"address"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&p); err != nil || p.Address == "" {
			http.Error(w, "需要 address", http.StatusBadRequest)
			return
		}
		g := current()
		if g == nil {
			http.Error(w, "网关没有运行", http.StatusServiceUnavailable)
			return
		}
		if err := g.Unban(p.Address); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, ErrNotBanned) {
				status = http.StatusNotFound
			}
			http.Error(w, err.Error(), status)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"unbanned": ipKey(p.Address)})
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "响应无法编码", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	w.Write(b)
}
