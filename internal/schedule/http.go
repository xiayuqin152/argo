package schedule

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/coder/websocket"

	"loom/internal/apierr"
)

// Register mounts the scheduled-task API under the daemon's existing
// token/Host/Origin guard.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/scheduled/tasks", func(w http.ResponseWriter, r *http.Request) {
		writeResponse(w, http.StatusOK, s.Snapshot())
	})
	mux.HandleFunc("POST /api/scheduled/tasks", s.httpCreate)
	mux.HandleFunc("PUT /api/scheduled/tasks/{id}", s.httpUpdate)
	mux.HandleFunc("DELETE /api/scheduled/tasks/{id}", s.httpDelete)
	mux.HandleFunc("POST /api/scheduled/tasks/{id}/restore", s.httpRestore)
	mux.HandleFunc("POST /api/scheduled/tasks/{id}/run", s.httpRunNow)
	mux.HandleFunc("POST /api/scheduled/tasks/{id}/precheck", s.httpPrecheckItem)
	mux.HandleFunc("POST /api/scheduled/precheck", s.httpPrecheckDraft)
	mux.HandleFunc("GET /api/scheduled/tasks/{id}/runs", s.httpRuns)
	mux.HandleFunc("GET /api/scheduled/runs/{id}", s.httpRun)
	mux.HandleFunc("POST /api/scheduled/preview", s.httpPreview)
	mux.HandleFunc("GET /api/scheduled/events", s.httpEvents)
	// Deterministic acceptance hook: only present when the daemon was started
	// by a test that injected a clock. It has no effect in production.
	if os.Getenv("LOOM_SCHEDULE_TEST_HOOK") == "1" {
		mux.HandleFunc("POST /api/scheduled/_test/tick", s.httpTestTick)
	}
}

func (s *Service) httpTestTick(w http.ResponseWriter, r *http.Request) {
	var body struct {
		At time.Time `json:"at"`
	}
	if err := decodeJSON(w, r, &body, 8<<10); err != nil || body.At.IsZero() {
		writeResponse(w, http.StatusBadRequest, map[string]string{"error": "需要 at 时间"})
		return
	}
	s.Tick(body.At.In(s.opts.Now().Location()))
	writeResponse(w, http.StatusOK, map[string]any{"ok": true, "now": body.At})
}

func writeResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("schedule: response: %v", err)
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, out any, limit int64) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return errors.New("只允许一个 JSON 对象")
	}
	return nil
}

func httpError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrPrecheck):
		code = http.StatusUnprocessableEntity
	case errors.Is(err, ErrInvalid):
		code = http.StatusBadRequest
	case errors.Is(err, ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, ErrBusy), errors.Is(err, ErrChanged):
		code = http.StatusConflict
	}
	var check *PrecheckError
	if errors.As(err, &check) {
		apierr.WriteBody(w, code, apierr.BodyOf(err), map[string]any{"precheck": check.Result})
		return
	}
	apierr.Write(w, code, err)
}

func (s *Service) httpCreate(w http.ResponseWriter, r *http.Request) {
	var item Item
	if err := decodeJSON(w, r, &item, 64<<10); err != nil {
		writeResponse(w, http.StatusBadRequest, map[string]string{"error": "参数无效：" + err.Error()})
		return
	}
	if item.Enabled {
		writeResponse(w, http.StatusBadRequest, map[string]string{"error": "新建的定时任务默认停用，保存后再点「启用」"})
		return
	}
	created, err := s.Create(item)
	if err != nil {
		httpError(w, err)
		return
	}
	writeResponse(w, http.StatusOK, created)
}

func (s *Service) httpUpdate(w http.ResponseWriter, r *http.Request) {
	var p Patch
	if err := decodeJSON(w, r, &p, 64<<10); err != nil {
		writeResponse(w, http.StatusBadRequest, map[string]string{"error": "参数无效：" + err.Error()})
		return
	}
	item, err := s.Update(r.PathValue("id"), p)
	if err != nil {
		httpError(w, err)
		return
	}
	writeResponse(w, http.StatusOK, item)
}

func (s *Service) httpDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Delete(r.PathValue("id")); err != nil {
		httpError(w, err)
		return
	}
	writeResponse(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Service) httpRestore(w http.ResponseWriter, r *http.Request) {
	item, err := s.Restore(r.PathValue("id"))
	if err != nil {
		httpError(w, err)
		return
	}
	writeResponse(w, http.StatusOK, item)
}

func (s *Service) httpRunNow(w http.ResponseWriter, r *http.Request) {
	run, err := s.RunNow(r.PathValue("id"))
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrBusy) || errors.Is(err, ErrChanged) || errors.Is(err, ErrPrecheck) {
			httpError(w, err)
			return
		}
		// The failed round is already in the ledger; return it with the real
		// start error so the page can show both.
		apierr.WriteBody(w, http.StatusBadGateway, apierr.BodyOf(err), map[string]any{"run": run})
		return
	}
	writeResponse(w, http.StatusOK, run)
}

func (s *Service) httpRuns(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	runs, err := s.Runs(r.PathValue("id"), limit)
	if err != nil {
		httpError(w, err)
		return
	}
	writeResponse(w, http.StatusOK, map[string]any{"runs": runs})
}

func (s *Service) httpRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.Run(r.PathValue("id"))
	if err != nil {
		httpError(w, err)
		return
	}
	writeResponse(w, http.StatusOK, run)
}

func (s *Service) httpPreview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Cron  string     `json:"cron"`
		After *time.Time `json:"after,omitempty"`
	}
	if err := decodeJSON(w, r, &body, 8<<10); err != nil {
		writeResponse(w, http.StatusBadRequest, map[string]string{"error": "参数无效：" + err.Error()})
		return
	}
	after := time.Time{}
	if body.After != nil {
		after = *body.After
	}
	next, err := s.Preview(body.Cron, after)
	if err != nil {
		httpError(w, err)
		return
	}
	writeResponse(w, http.StatusOK, map[string]any{"next": next, "timezone": s.opts.Now().Location().String()})
}

func (s *Service) httpEvents(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{}) // Origin must match Host
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := conn.CloseRead(r.Context())
	ch, unsubscribe := s.Subscribe(ctx)
	defer unsubscribe()
	write := func(v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return conn.Write(deadline, websocket.MessageText, data)
	}
	if write(map[string]any{"type": "history", "notices": s.Notices()}) != nil {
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
