package checkpoints

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"time"

	"loom/internal/apierr"
	"loom/internal/imageinfo"
	"loom/internal/workspace"
)

// Register adds /api/checkpoints/* to loomd's mux (docs/api.md v1.31). The
// mux sits behind the daemon's normal auth guard.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/checkpoints", s.httpList)
	mux.HandleFunc("POST /api/checkpoints", s.httpCreate)
	mux.HandleFunc("GET /api/checkpoints/settings", s.httpSettings)
	mux.HandleFunc("PUT /api/checkpoints/settings", s.httpUpdateSettings)
	mux.HandleFunc("GET /api/checkpoints/usage", s.httpUsage)
	mux.HandleFunc("POST /api/checkpoints/prune", s.httpPrune)
	mux.HandleFunc("POST /api/checkpoints/remove-path", s.httpRemovePath)
	mux.HandleFunc("POST /api/checkpoints/gc", s.httpGC)
	mux.HandleFunc("GET /api/checkpoints/{id}", s.httpGet)
	mux.HandleFunc("PUT /api/checkpoints/{id}/note", s.httpUpdateNote)
	mux.HandleFunc("PUT /api/checkpoints/{id}/pin", s.httpPin)
	mux.HandleFunc("POST /api/checkpoints/{id}/diff", s.httpDiff)
	mux.HandleFunc("GET /api/checkpoints/{id}/image", s.httpImage)
	mux.HandleFunc("POST /api/checkpoints/{id}/plan", s.httpPlan)
	mux.HandleFunc("POST /api/checkpoints/{id}/restore", s.httpRestore)
	mux.HandleFunc("POST /api/checkpoints/{id}/compare", s.httpCompare)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("checkpoints: write response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, err error) {
	apierr.Write(w, status, err)
}

func fail(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	var ie *imageinfo.Error
	switch {
	case errors.As(err, &ie):
		status = ie.Status
	case errors.Is(err, ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, ErrNoRepos):
		status = http.StatusBadRequest
	case errors.Is(err, ErrNotFound), errors.Is(err, workspace.ErrNotFound), errors.Is(err, os.ErrNotExist):
		status = http.StatusNotFound
	case errors.Is(err, ErrBusy), errors.Is(err, ErrAllFailed), errors.Is(err, ErrUnsafe):
		status = http.StatusConflict
	case errors.Is(err, ErrPlanChanged):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "plan_changed"})
		return
	}
	if status == http.StatusInternalServerError && !errors.Is(err, context.Canceled) {
		log.Printf("checkpoints: %v", err)
	}
	writeError(w, status, err)
}

func decode(r *http.Request, v any) error { return decodeMax(r, v, 1<<20) }

// maxRestoreBody bounds a restore request: it carries the confirmed file
// list, which for a large plan is far more than 1 MB.
const maxRestoreBody = 32 << 20

// decodeMax reads at most max bytes; a larger body is refused, never cut.
func decodeMax(r *http.Request, v any, max int64) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return errors.New("读取请求失败")
	}
	if int64(len(b)) > max {
		return fmt.Errorf("请求超过 %d MB", max>>20)
	}
	if len(b) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, v); err != nil {
		return errors.New("JSON 格式错误：" + err.Error())
	}
	return nil
}

func (s *Service) httpList(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		fail(w, workspace.ErrNotFound)
		return
	}
	list, err := s.List(ws)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Service) httpGet(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		fail(w, workspace.ErrNotFound)
		return
	}
	cp, err := s.Get(ws, r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

func (s *Service) httpCreate(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		fail(w, workspace.ErrNotFound)
		return
	}
	var body struct {
		Trigger string `json:"trigger"`
		Note    string `json:"note"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, fmtInvalid(err))
		return
	}
	if body.Trigger != "" && body.Trigger != TriggerManual {
		fail(w, fmtInvalid(errors.New("只能手动创建检查点")))
		return
	}
	res, err := s.Create(ws, TriggerManual, body.Note, "")
	if err != nil {
		fail(w, err)
		return
	}
	status := http.StatusOK
	if res.Unchanged {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (s *Service) httpUpdateNote(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		fail(w, workspace.ErrNotFound)
		return
	}
	var body struct {
		Note *string `json:"note"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, fmtInvalid(err))
		return
	}
	if body.Note == nil {
		fail(w, fmtInvalid(errors.New("请提供备注")))
		return
	}
	cp, err := s.UpdateNote(ws, r.PathValue("id"), *body.Note)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

// errPathField refuses the single "path" of v1.31 rounds 1–2: ignoring it
// would turn a one-file restore into a whole-checkpoint one.
const errPathField = "path 已改为 paths（文件或目录的数组）"

func (s *Service) httpPin(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		fail(w, workspace.ErrNotFound)
		return
	}
	var body struct {
		Pinned *bool `json:"pinned"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, fmtInvalid(err))
		return
	}
	if body.Pinned == nil {
		fail(w, fmtInvalid(errors.New("请提供 pinned")))
		return
	}
	cp, err := s.SetPinned(ws, r.PathValue("id"), *body.Pinned)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

func (s *Service) httpDiff(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		fail(w, workspace.ErrNotFound)
		return
	}
	var body struct {
		Repo string `json:"repo"`
		Path string `json:"path"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, fmtInvalid(err))
		return
	}
	if body.Path == "" {
		fail(w, fmtInvalid(errors.New("请提供 path")))
		return
	}
	d, err := s.DiffFileContext(r.Context(), ws, r.PathValue("id"), body.Repo, body.Path)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// httpImage serves one side of an image diff (GET, read-only). Headers and
// bounds follow /api/image; an SVG is sandboxed because the page may load it
// as an image and a browser must never execute it as a document.
func (s *Service) httpImage(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		fail(w, workspace.ErrNotFound)
		return
	}
	q := r.URL.Query()
	f, err := s.ImageFileBytesContext(r.Context(), ws, r.PathValue("id"), q.Get("repo"), q.Get("path"), q.Get("side"))
	if err != nil {
		fail(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", f.Mime)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": f.Name}))
	h.Set("Cache-Control", "private, no-cache")
	h.Set("ETag", f.ETag)
	if f.Mime == "image/svg+xml" {
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	}
	http.ServeContent(w, r, f.Name, time.Time{}, bytes.NewReader(f.Data))
}

// httpRemovePath is 「从全部检查点中移除此文件」: {repo, path, preview?}.
func (s *Service) httpRemovePath(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo    string `json:"repo"`
		Path    string `json:"path"`
		Preview bool   `json:"preview"`
		Confirm bool   `json:"confirm"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, fmtInvalid(err))
		return
	}
	if body.Preview {
		p, err := s.PlanRemovePath(body.Repo, body.Path)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, p)
		return
	}
	if !body.Confirm {
		fail(w, fmtInvalid(errors.New("需要先确认移除")))
		return
	}
	res, err := s.RemovePath(body.Repo, body.Path)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// httpGC runs `git gc --prune=now` after the page's explicit confirmation.
func (s *Service) httpGC(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo    string `json:"repo"`
		Confirm bool   `json:"confirm"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, fmtInvalid(err))
		return
	}
	if !body.Confirm {
		fail(w, fmtInvalid(errors.New("需要先确认清理")))
		return
	}
	if err := s.GCPrune(body.Repo); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Service) httpSettings(w http.ResponseWriter, r *http.Request) {
	st := s.Settings()
	if ws := r.URL.Query().Get("ws"); ws != "" {
		writeJSON(w, http.StatusOK, s.settingsView(st, st.AutoErrors[ws]))
		return
	}
	writeJSON(w, http.StatusOK, s.settingsView(st, AutoError{}))
}

type settingsView struct {
	Settings
	AutoError AutoError `json:"autoError,omitzero"`
	// Defaults are the values a host where the user never set them uses
	// (the settings page marks changed rows by them, FT154-03).
	Defaults settingsDefaults `json:"defaults"`
}

type settingsDefaults struct {
	Auto bool `json:"auto"`
	Keep int  `json:"keep"`
}

func (s *Service) settingsView(st Settings, autoErr AutoError) settingsView {
	return settingsView{Settings: st, AutoError: autoErr, Defaults: settingsDefaults{Keep: s.keep}}
}

func (s *Service) httpUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Auto *bool `json:"auto"`
		Keep *int  `json:"keep"`
		// HintAnswered records the one-time prompt's answer; it cannot be
		// cleared.
		HintAnswered bool `json:"hintAnswered"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, fmtInvalid(err))
		return
	}
	st, err := s.UpdateSettings(body.Auto, body.Keep, body.HintAnswered)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.settingsView(st, AutoError{}))
}

func (s *Service) httpUsage(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		fail(w, workspace.ErrNotFound)
		return
	}
	u, err := s.UsageContext(r.Context(), ws)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

func (s *Service) httpPrune(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		fail(w, workspace.ErrNotFound)
		return
	}
	var body struct {
		Keep *int `json:"keep"`
		// Preview returns the PrunePlan and changes nothing.
		Preview bool `json:"preview"`
		// IDs is the remove list the user confirmed; All is the second
		// confirmation keep 0 needs.
		IDs []string `json:"ids"`
		All bool     `json:"all"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, fmtInvalid(err))
		return
	}
	if body.Keep == nil {
		fail(w, fmtInvalid(errors.New("请提供 keep")))
		return
	}
	if body.Preview {
		plan, err := s.PlanPruneContext(r.Context(), ws, *body.Keep)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, plan)
		return
	}
	list, err := s.Prune(ws, *body.Keep, body.IDs, body.All)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Service) httpPlan(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		fail(w, workspace.ErrNotFound)
		return
	}
	var body struct {
		Repo  string   `json:"repo"`
		Paths []string `json:"paths"`
		Path  *string  `json:"path"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, fmtInvalid(err))
		return
	}
	if body.Path != nil {
		fail(w, fmtInvalid(errors.New(errPathField)))
		return
	}
	if body.Paths != nil && len(body.Paths) == 0 {
		// An empty selection must not mean "everything".
		fail(w, fmtInvalid(errors.New("没有选择任何文件")))
		return
	}
	plan, err := s.PlanRestoreContext(r.Context(), ws, r.PathValue("id"), body.Repo, body.Paths)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (s *Service) httpRestore(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		fail(w, workspace.ErrNotFound)
		return
	}
	var body struct {
		Repo string `json:"repo"`
		// Paths are files or directories (absolute, or relative to repo).
		Paths   []string `json:"paths"`
		Path    *string  `json:"path"`
		Confirm bool     `json:"confirm"`
		// ResetIndex also sets the plan's staged paths to the checkpoint's
		// staged content (index only; HEAD and the branch never move).
		ResetIndex bool `json:"resetIndex"`
		// Staged is the staged list the dialog showed; required with
		// resetIndex, compared before anything is written.
		Staged []StagedRef `json:"staged"`
		// Files is the rewrite/delete list the dialog showed (required).
		Files []FileRef `json:"files"`
	}
	if err := decodeMax(r, &body, maxRestoreBody); err != nil {
		fail(w, fmtInvalid(err))
		return
	}
	if body.Path != nil {
		fail(w, fmtInvalid(errors.New(errPathField)))
		return
	}
	if body.Paths != nil && len(body.Paths) == 0 {
		// An empty selection must not mean "everything".
		fail(w, fmtInvalid(errors.New("没有选择任何文件")))
		return
	}
	if !body.Confirm {
		fail(w, fmtInvalid(errors.New("需要先确认恢复计划")))
		return
	}
	res, err := s.Restore(ws, r.PathValue("id"), body.Repo, body.Paths, RestoreOptions{ResetIndex: body.ResetIndex, Staged: body.Staged, Files: body.Files})
	if err != nil {
		fail(w, err)
		return
	}
	status := http.StatusOK
	if res.Failures() {
		status = http.StatusMultiStatus
	}
	writeJSON(w, status, res)
}

func (s *Service) httpCompare(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws == "" {
		fail(w, workspace.ErrNotFound)
		return
	}
	var body struct {
		Repo   string  `json:"repo"`
		Target *string `json:"target"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, fmtInvalid(err))
		return
	}
	if body.Target != nil {
		cmp, err := s.CompareSnapshots(r.Context(), ws, r.PathValue("id"), *body.Target)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, cmp)
		return
	}
	cmp, err := s.CompareCheckpoint(ws, r.PathValue("id"), body.Repo)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cmp)
}

// fmtInvalid lets decode report a 400 without importing the server's helper.
func fmtInvalid(err error) error {
	return &invalidError{err}
}

type invalidError struct{ err error }

func (e *invalidError) Error() string { return e.err.Error() }
func (e *invalidError) Unwrap() error { return e.err }
func (e *invalidError) Is(target error) bool {
	return target == ErrInvalid
}
