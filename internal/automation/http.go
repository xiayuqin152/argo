package automation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"loom/internal/apierr"
)

// Register mounts under the daemon's existing token/Host/Origin guard.
// There is deliberately no HTTP/control method for injecting lifecycle or
// failure events: trusted in-process feature adapters own those observations.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/automation/settings", func(w http.ResponseWriter, r *http.Request) { writeResponse(w, http.StatusOK, s.Status()) })
	mux.HandleFunc("PUT /api/automation/settings", s.httpSettings)
	mux.HandleFunc("GET /api/automation/events", s.httpEvents)
	mux.HandleFunc("GET /api/automation/handoff", s.httpHandoffGet)
	mux.HandleFunc("PUT /api/automation/handoff", s.httpHandoffPut)
	mux.HandleFunc("POST /api/automation/notices/{id}/handoff", s.httpHandOff)
}

// D80: the user hands one command block (seq) or a whole terminal (no seq)
// to the failure feedback, from the block menu.
func (s *Service) httpHandoffGet(w http.ResponseWriter, r *http.Request) {
	term := r.URL.Query().Get("terminal")
	if err := validHandoff(term, 0); err != nil {
		writeResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeResponse(w, http.StatusOK, s.Handoff(term))
}

func (s *Service) httpHandoffPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Terminal string `json:"terminal"`
		Seq      int64  `json:"seq"`
		On       *bool  `json:"on"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err = dec.Decode(&req); err == nil && dec.Decode(&struct{}{}) != io.EOF {
			err = errors.New("只允许一个 JSON 对象")
		}
	}
	if err == nil && req.On == nil {
		err = errors.New("需要 on 布尔值")
	}
	if err == nil {
		err = validHandoff(req.Terminal, req.Seq)
	}
	if err != nil {
		writeResponse(w, http.StatusBadRequest, map[string]string{"error": "需要 {terminal, seq?, on}（最多 1 KiB）：" + err.Error()})
		return
	}
	st, err := s.SetHandoff(req.Terminal, req.Seq, *req.On)
	if err != nil {
		writeResponse(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeResponse(w, http.StatusOK, st)
}

// httpHandOff is the notice's 「把意见交给 coder」 (FT126-03).
func (s *Service) httpHandOff(w http.ResponseWriter, r *http.Request) {
	n, err := s.HandOff(r.Context(), r.PathValue("id"))
	if err != nil {
		code := http.StatusInternalServerError // the queue refused the message
		switch {
		case errors.Is(err, ErrNotFound):
			code = http.StatusNotFound
		case errors.Is(err, ErrConflict), errors.Is(err, ErrUnavailable):
			code = http.StatusConflict
		}
		writeResponse(w, code, map[string]string{"error": err.Error()})
		return
	}
	writeResponse(w, http.StatusOK, n)
}

func writeResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("automation: response: %v", err)
	}
}

func (s *Service) httpSettings(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	var patch SettingsPatch
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		err = dec.Decode(&patch)
		if err == nil {
			var extra any
			if dec.Decode(&extra) != io.EOF {
				err = errors.New("只允许一个 JSON 对象")
			}
		}
	}
	if err != nil || (patch.CrossReview == nil && patch.FailureFeedback == nil && patch.ReviewHandoff == nil && patch.ToolMemoryLimit == nil) {
		writeResponse(w, http.StatusBadRequest, map[string]string{"error": "需要 crossReview、failureFeedback、reviewHandoff 布尔开关或 toolMemoryLimit（最多 4 KiB）"})
		return
	}
	status, err := s.UpdateSettings(patch)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, ErrUnavailable) {
			code = http.StatusConflict
		} else if errors.Is(err, ErrInvalid) {
			code = http.StatusBadRequest
		}
		apierr.Write(w, code, err)
		return
	}
	writeResponse(w, http.StatusOK, status)
}

func (s *Service) httpEvents(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{}) // Origin must match Host, like every other socket
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := conn.CloseRead(r.Context())
	ch := make(chan Notice, 64)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	history := publicNotices(s.doc.Notices)
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.subs, ch); s.mu.Unlock() }()
	write := func(v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return conn.Write(deadline, websocket.MessageText, data)
	}
	if write(map[string]any{"type": "history", "notices": history}) != nil {
		return
	}
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ctx.Done():
			return
		case n := <-ch:
			if write(map[string]any{"type": "notice", "notice": n}) != nil {
				return
			}
		}
	}
}
