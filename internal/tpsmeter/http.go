package tpsmeter

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// Register mounts GET /api/tps/history and the calibration setting.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tps/history", s.handleHistory)
	mux.HandleFunc("GET /api/tps/settings", s.handleSettings)
	mux.HandleFunc("PUT /api/tps/settings", s.handlePutSettings)
}

func (s *Service) handleSettings(w http.ResponseWriter, r *http.Request) {
	var cur GatewaySettings
	if s.opts.Gateway != nil {
		cur = s.opts.Gateway.Settings()
	}
	writeJSON(w, http.StatusOK, cur)
}

func (s *Service) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	if s.opts.Gateway == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "网关校准不可用"})
		return
	}
	var next GatewaySettings
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&next); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "设置必须是 JSON 对象"})
		return
	}
	next.MetricsURL = strings.TrimSpace(next.MetricsURL)
	if err := next.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := SaveGatewaySettings(next); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存设置失败：" + err.Error()})
		return
	}
	s.opts.Gateway.SetSettings(next)
	writeJSON(w, http.StatusOK, next)
}

func (s *Service) handleHistory(w http.ResponseWriter, r *http.Request) {
	q, msg := parseHistory(r)
	if msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	writeJSON(w, http.StatusOK, s.History(r.Context(), q))
}

func parseHistory(r *http.Request) (HistoryQuery, string) {
	v := r.URL.Query()
	q := HistoryQuery{Range: 15 * time.Minute}
	switch v.Get("models") {
	case "":
	case "1":
		q.Models = true
	default:
		return q, "models 只能是 1（包含按模型用量）或留空"
	}
	switch v.Get("range") {
	case "", "15m":
	case "1h":
		q.Range = time.Hour
	default:
		return q, "range 只能是 15m 或 1h"
	}
	switch v.Get("step") {
	case "":
		q.Step = time.Second
		if q.Range > 15*time.Minute {
			q.Step = 10 * time.Second
		}
	case "1s":
		q.Step = time.Second
	case "10s":
		q.Step = 10 * time.Second
	case "60s":
		q.Step = time.Minute
	default:
		return q, "step 只能是 1s、10s 或 60s"
	}
	switch d := Dimension(v.Get("dim")); d {
	case DimNone, DimCLI, DimModel, DimAgent:
		q.Dim = d
	default:
		return q, "dim 只能是 cli、model 或 agent"
	}
	if raw := v.Get("since"); raw != "" {
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return q, "since 必须是 RFC3339 时间"
		}
		q.Since = t
	}
	return q, ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
