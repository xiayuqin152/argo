package digest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"loom/internal/apierr"
)

// Register mounts the digest API on the daemon's authenticated mux.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/digest", s.handleReport)
	mux.HandleFunc("GET /api/digest/settings", s.handleSettings)
	mux.HandleFunc("PUT /api/digest/settings", s.handleSaveSettings)
	mux.HandleFunc("POST /api/digest/send", s.handleSend)
	mux.HandleFunc("PUT /api/digest/branch", s.handleBranch)
	if s.opts.TestHook {
		mux.HandleFunc("POST /api/digest/_test/tick", s.handleTestTick)
	}
}

type reportResponse struct {
	Report
	Markdown string `json:"markdown"`
}

func (s *Service) handleReport(w http.ResponseWriter, r *http.Request) {
	if s.opts.ObserveTZ != nil {
		s.opts.ObserveTZ(r.URL.Query().Get("tz"))
	}
	window, err := ParseWindow(r.URL.Query().Get("from"), r.URL.Query().Get("to"), s.loc(), s.opts.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	report, err := s.Report(window, r.URL.Query().Get("ws"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, reportResponse{Report: report, Markdown: report.Markdown()})
}

func (s *Service) handleSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Settings())
}

func (s *Service) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled         bool     `json:"enabled"`
		Time            string   `json:"time"`
		Targets         []string `json:"targets"`
		OnlyWhenContent bool     `json:"onlyWhenContent"`
		Days            string   `json:"days"`
	}
	if err := strictDecode(r, &body); err != nil {
		writeErr(w, err)
		return
	}
	settings, err := s.Save(Config{Enabled: body.Enabled, Time: body.Time, Targets: body.Targets, OnlyWhenContent: body.OnlyWhenContent, Days: body.Days})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (s *Service) handleBranch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
	}
	if err := strictDecode(r, &body); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.SetBranch(body.Repo, body.Branch); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo": body.Repo, "branch": body.Branch})
}

func (s *Service) handleSend(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Targets []string `json:"targets"`
		From    string   `json:"from"`
		To      string   `json:"to"`
		WS      string   `json:"ws"`
	}
	if err := strictDecode(r, &body); err != nil {
		writeErr(w, err)
		return
	}
	window, err := ParseWindow(body.From, body.To, s.loc(), s.opts.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.SendNow(body.Targets, window, body.WS)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Service) handleTestTick(w http.ResponseWriter, r *http.Request) {
	var body struct {
		At string `json:"at"`
	}
	if err := strictDecode(r, &body); err != nil {
		writeErr(w, err)
		return
	}
	at, err := time.Parse(time.RFC3339, body.At)
	if err != nil {
		writeErr(w, bad("at 需要 RFC3339"))
		return
	}
	s.Tick(at)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "settings": s.Settings()})
}

func strictDecode(r *http.Request, target any) error {
	body := io.LimitReader(r.Body, 1<<20)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return bad("JSON 格式错误：" + err.Error())
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return bad("请求只能包含一个 JSON 对象")
	}
	return nil
}

func bad(message string) error { return &badError{message} }

type badError struct{ msg string }

func (e *badError) Error() string { return e.msg }

func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, ErrInvalid) {
		status = http.StatusBadRequest
	}
	var b *badError
	if errors.As(err, &b) {
		status = http.StatusBadRequest
	}
	if status == http.StatusInternalServerError {
		log.Printf("digest: %v", err)
		err = fmt.Errorf("生成每日回顾失败：%w", err)
	}
	apierr.Write(w, status, err)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("digest: 写响应失败：%v", err)
	}
}
