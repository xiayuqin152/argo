package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"
	"unicode/utf8"

	"loom/internal/apierr"
	"loom/internal/workspace"
)

// Register adds /api/review/* (docs: see the package README in the
// integrator notes). The mux sits behind loomd's auth guard.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/review/files", s.httpFiles)
	mux.HandleFunc("GET /api/review/patch", s.httpPatch)
	mux.HandleFunc("GET /api/review/grep", s.httpGrep)
	mux.HandleFunc("GET /api/review/default-base", s.httpDefaultBase)
	mux.HandleFunc("GET /api/review/agent-repos", s.httpAgentRepos)
	mux.HandleFunc("GET /api/review/agent-loose", s.httpLoose)
	mux.HandleFunc("POST /api/review/agent-loose/delete", s.httpLooseDelete)
	mux.HandleFunc("GET /api/review/events", s.httpEvents)
	mux.HandleFunc("GET /api/review/viewed", s.httpViewed)
	mux.HandleFunc("POST /api/review/viewed", s.httpSetViewed)

	mux.HandleFunc("GET /api/review/notes", s.httpNotes)
	mux.HandleFunc("POST /api/review/notes", s.httpCreateNote)
	mux.HandleFunc("POST /api/review/notes/send", s.httpSend)
	mux.HandleFunc("POST /api/review/notes/send/confirm", s.httpConfirmSend)
	mux.HandleFunc("GET /api/review/sent", s.httpSent)
	mux.HandleFunc("GET /api/review/notes/{id}", s.httpNote)
	mux.HandleFunc("PUT /api/review/notes/{id}", s.httpUpdateNote)
	mux.HandleFunc("DELETE /api/review/notes/{id}", s.httpDeleteNote)
	mux.HandleFunc("POST /api/review/notes/{id}/reply", s.httpReply)
	mux.HandleFunc("POST /api/review/notes/{id}/send", s.httpSendOne)

	mux.HandleFunc("POST /api/review/mr/open", s.httpMROpen)
	mux.HandleFunc("GET /api/review/mr/get", s.mrRead("get"))
	mux.HandleFunc("GET /api/review/mr/files", s.mrRead("files"))
	mux.HandleFunc("GET /api/review/mr/comments", s.mrRead("comments"))
	mux.HandleFunc("GET /api/review/mr/file-review", s.mrRead("file-review"))
	mux.HandleFunc("POST /api/review/mr/file-review", s.httpMRFileReview)
	mux.HandleFunc("POST /api/review/mr/submit", s.httpMRSubmit)
	mux.HandleFunc("POST /api/review/mr/reply", s.httpMRReply)
	mux.HandleFunc("POST /api/review/mr/resolve", s.httpMRResolve)
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func scanJSONStr(b []byte, i int) (int, bool) {
	hasEscape := false
	i++ // skip opening '"'
	for i < len(b) {
		switch b[i] {
		case '\\':
			hasEscape = true
			i += 2
		case '"':
			return i + 1, hasEscape
		default:
			i++
		}
	}
	return len(b), hasEscape
}

func skipJSONVal(b []byte, i int) int {
	if i >= len(b) {
		return len(b)
	}
	switch b[i] {
	case '"':
		end, _ := scanJSONStr(b, i)
		return end
	case '{', '[':
		depth := 1
		i++
		for i < len(b) && depth > 0 {
			switch b[i] {
			case '"':
				i, _ = scanJSONStr(b, i)
			case '{', '[':
				depth++
				i++
			case '}', ']':
				depth--
				i++
			default:
				i++
			}
		}
		return i
	default:
		for i < len(b) {
			switch b[i] {
			case ' ', '\t', '\r', '\n', ',', '}', ']':
				return i
			}
			i++
		}
		return i
	}
}

// hasTopLevelJSONKey reports whether a valid trimmed JSON object obj has a
// depth-1 member named key, or any backslash-escaped depth-1 key (which
// conservatively triggers fallback unmarshaling so unicode escapes cannot
// bypass duplicate-key replacement).
func hasTopLevelJSONKey(obj []byte, key string) bool {
	i := skipJSONSpace(obj, 1) // skip opening '{'
	if i >= len(obj) || obj[i] == '}' {
		return false
	}
	for i < len(obj) {
		if obj[i] != '"' {
			return true
		}
		keyStart := i + 1
		end, hasEscape := scanJSONStr(obj, i)
		if end > len(obj) || end <= keyStart {
			return true
		}
		if hasEscape {
			return true
		}
		if len(key) == (end-1)-keyStart && string(obj[keyStart:end-1]) == key {
			return true
		}
		i = skipJSONSpace(obj, end)
		if i >= len(obj) || obj[i] != ':' {
			return true
		}
		i = skipJSONSpace(obj, i+1)
		i = skipJSONVal(obj, i)
		i = skipJSONSpace(obj, i)
		if i >= len(obj) || obj[i] == '}' {
			return false
		}
		if obj[i] != ',' {
			return true
		}
		i = skipJSONSpace(obj, i+1)
	}
	return false
}

// withIdentity adds the server-verified account scope to an MR read object so
// the extension can discard a previous account's display. extcli answers are
// JSON objects; an unexpected shape is returned unchanged rather than guessed.
func withIdentity(raw json.RawMessage, identity string) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' || !json.Valid(trimmed) {
		return raw
	}
	quoted, err := json.Marshal(identity)
	if err != nil {
		return raw
	}
	inner := bytes.TrimSpace(trimmed[1 : len(trimmed)-1])
	if len(inner) == 0 {
		out := make([]byte, 0, len(`{"identity":}`)+len(quoted))
		out = append(out, `{"identity":`...)
		out = append(out, quoted...)
		out = append(out, '}')
		return out
	}
	if !hasTopLevelJSONKey(trimmed, "identity") {
		body := bytes.TrimRight(trimmed[:len(trimmed)-1], " \t\r\n")
		out := make([]byte, 0, len(body)+len(`,"identity":}`)+len(quoted))
		out = append(out, body...)
		out = append(out, `,"identity":`...)
		out = append(out, quoted...)
		out = append(out, '}')
		return out
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) != nil || obj == nil {
		return raw
	}
	obj["identity"] = quoted
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("review: write response: %v", err)
	}
}

func writeRawJSON(w http.ResponseWriter, status int, raw json.RawMessage) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		if _, err := w.Write([]byte("null\n")); err != nil {
			log.Printf("review: write response: %v", err)
		}
		return
	}
	if !json.Valid(trimmed) {
		writeJSON(w, status, raw)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if _, err := w.Write(trimmed); err != nil {
		log.Printf("review: write response: %v", err)
		return
	}
	if _, err := w.Write([]byte("\n")); err != nil {
		log.Printf("review: write response: %v", err)
	}
}

// fail maps an error to its status with a Chinese message.
func fail(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	extra := map[string]any{}
	switch {
	case errors.Is(err, ErrSendTarget):
		status = http.StatusForbidden
	case errors.Is(err, workspace.ErrForbidden):
		status, err = http.StatusForbidden, apierr.Wrap(err, "forbidden", "拒绝访问：路径不在工作区内")
	case errors.Is(err, workspace.ErrNotFound), errors.Is(err, ErrNoNote):
		status = http.StatusNotFound
	case errors.Is(err, os.ErrNotExist):
		status = http.StatusNotFound
	case errors.Is(err, errInvalid), errors.Is(err, workspace.ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, errMRMoved), errors.Is(err, errMRConflict), errors.Is(err, ErrIdentityChanged), errors.Is(err, errNotListed), errors.Is(err, errSelectionChanged):
		status = http.StatusConflict
		if errors.Is(err, ErrIdentityChanged) {
			extra["identity"] = "1"
		}
	case errors.Is(err, ErrNoMR):
		status = http.StatusNotFound
	case errors.Is(err, ErrBackendUnavailable):
		status = http.StatusServiceUnavailable
	case errors.Is(err, ErrBackendFailed):
		status = http.StatusBadGateway
	}
	if status == http.StatusInternalServerError {
		log.Printf("review: %v", err)
	}
	apierr.WriteBody(w, status, apierr.BodyOf(err), extra)
}

func decode(r *http.Request, limit int64, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return invalid("读取请求失败")
	}
	if int64(len(b)) > limit {
		return invalid("请求体过大")
	}
	if err := json.Unmarshal(b, v); err != nil {
		return invalid("JSON 格式错误：%v", err)
	}
	return nil
}

func (s *Service) ws(id string) (workspace.Workspace, error) {
	if id == "" {
		return workspace.Workspace{}, invalid("缺少 ws 参数")
	}
	return s.WS.Get(id)
}

// wsRepo reads ws= and repo= and checks the repository.
func (s *Service) wsRepo(r *http.Request) (workspace.Workspace, string, error) {
	q := r.URL.Query()
	ws, err := s.ws(q.Get("ws"))
	if err != nil {
		return ws, "", err
	}
	top, err := repoInContext(r.Context(), ws, q.Get("repo"))
	return ws, top, err
}

func specOf(r *http.Request) Spec {
	q := r.URL.Query()
	return Spec{Kind: q.Get("kind"), Base: q.Get("base"), Head: q.Get("head"), Mode: q.Get("mode"), Committed: q.Get("committed") == "1" || q.Get("committed") == "true", Run: q.Get("run")}
}

type filesResponse struct {
	Compare   Compare  `json:"compare"`
	Files     []File   `json:"files"`
	Totals    Totals   `json:"totals"`
	Unchanged []string `json:"unchanged,omitempty"`
}

func (s *Service) requestCompare(r *http.Request, idxCache *worktreeIndexCache) (Compare, error) {
	_, top, err := s.wsRepo(r)
	if err != nil {
		return Compare{}, err
	}
	return s.resolveWithCache(r.Context(), top, specOf(r), idxCache)
}

// JSON replaces invalid bytes with U+FFFD, which can name a different file.
func checkUTF8Paths(paths ...string) error {
	for _, p := range paths {
		if !utf8.ValidString(p) {
			return invalid("文件路径 %q 不是有效的 UTF-8", p)
		}
	}
	return nil
}

func (s *Service) httpFiles(w http.ResponseWriter, r *http.Request) {
	idxCache := &worktreeIndexCache{}
	defer idxCache.close()
	c, err := s.requestCompare(r, idxCache)
	if err != nil {
		fail(w, err)
		return
	}
	files, totals, err := Files(r.Context(), c)
	if err != nil {
		fail(w, err)
		return
	}
	resp := filesResponse{Compare: c, Files: files, Totals: totals}
	if q := r.URL.Query().Get("unchanged"); q == "1" || q == "true" {
		if resp.Unchanged, err = Unchanged(r.Context(), c, files); err != nil {
			fail(w, err)
			return
		}
	}
	for _, f := range files {
		if err := checkUTF8Paths(f.Path, f.OldPath); err != nil {
			fail(w, err)
			return
		}
	}
	for _, paths := range [][]string{c.Paths, c.Shell, resp.Unchanged} {
		if err := checkUTF8Paths(paths...); err != nil {
			fail(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Service) httpPatch(w http.ResponseWriter, r *http.Request) {
	idxCache := &worktreeIndexCache{}
	defer idxCache.close()
	c, err := s.requestCompare(r, idxCache)
	if err != nil {
		fail(w, err)
		return
	}
	q := r.URL.Query()
	res, err := filePatch(r.Context(), c, q.Get("path"), q.Get("status"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// httpDefaultBase is the base a branch comparison of repo uses when none is
// given, with its source (FT71-01): the compare dialog's placeholder.
func (s *Service) httpDefaultBase(w http.ResponseWriter, r *http.Request) {
	_, top, err := s.wsRepo(r)
	if err != nil {
		fail(w, err)
		return
	}
	b, err := DefaultBaseOf(r.Context(), top)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (s *Service) httpGrep(w http.ResponseWriter, r *http.Request) {
	_, top, err := s.wsRepo(r)
	if err != nil {
		fail(w, err)
		return
	}
	res, err := Grep(r.Context(), top, r.URL.Query().Get("ref"), r.URL.Query().Get("q"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// httpEvents streams Events as server-sent events (ws= filters).
func (s *Service) httpEvents(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	if ws != "" {
		if _, err := s.WS.Get(ws); err != nil {
			fail(w, err)
			return
		}
	}
	if _, ok := w.(http.Flusher); !ok {
		fail(w, errors.New("不支持事件流"))
		return
	}
	ch, cancel := s.hub.subscribe(ws)
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	writeFrame := func(format string, args ...any) error {
		deadline := time.Now().Add(sseWriteTimeout)
		_ = rc.SetWriteDeadline(deadline)
		if _, err := fmt.Fprintf(w, format, args...); err != nil {
			return err
		}
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
		return rc.Flush()
	}
	if err := writeFrame(": ok\n\n"); err != nil {
		return
	}
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if err := writeFrame(": ping\n\n"); err != nil {
				return
			}
		case ev := <-ch:
			b, _ := json.Marshal(ev)
			if err := writeFrame("data: %s\n\n", b); err != nil {
				return
			}
		}
	}
}

// SSE frame writes and flushes are bounded so a peer that stops reading
// cannot block the handler and its subscription forever.
const sseWriteTimeout = 30 * time.Second

// submitCleanupContext keeps draft adoption, rollback and publish outcome
// checks alive briefly after the main submit deadline has expired.
const submitCleanupTimeout = 30 * time.Second

func submitCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), submitCleanupTimeout)
}

func (s *Service) httpViewed(w http.ResponseWriter, r *http.Request) {
	ws, top, err := s.wsRepo(r)
	if err != nil {
		fail(w, err)
		return
	}
	ref := r.URL.Query().Get("ref")
	if ref != "" {
		if err := checkRef(ref); err != nil {
			fail(w, err)
			return
		}
	}
	list, err := s.viewedNow(r.Context(), ws, top, ref)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"paths": list})
}

func (s *Service) httpSetViewed(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WS     string `json:"ws"`
		Repo   string `json:"repo"`
		Ref    string `json:"ref"`
		Path   string `json:"path"`
		Viewed bool   `json:"viewed"`
	}
	if err := decode(r, 64<<10, &req); err != nil {
		fail(w, err)
		return
	}
	ws, err := s.ws(req.WS)
	if err != nil {
		fail(w, err)
		return
	}
	top, err := repoIn(ws, req.Repo)
	if err != nil {
		fail(w, err)
		return
	}
	if err := checkRelPath(req.Path); err != nil {
		fail(w, err)
		return
	}
	blob := ""
	if req.Viewed {
		if blob, err = blobOf(r.Context(), ws, top, req.Ref, req.Path); err != nil {
			fail(w, err)
			return
		}
	}
	if req.Viewed && req.Ref == "" {
		err = s.markViewed(r.Context(), top, req.Path, blob)
	} else {
		unlock := s.lockReviewPoint(top)
		err = s.Notes.SetViewed(top, req.Path, blob)
		unlock()
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": req.Path, "viewed": req.Viewed, "blob": blob})
}

func (s *Service) httpNotes(w http.ResponseWriter, r *http.Request) {
	ws, top, err := s.wsRepo(r)
	if err != nil {
		fail(w, err)
		return
	}
	path := r.URL.Query().Get("path")
	if path != "" {
		if err := checkRelPath(path); err != nil {
			fail(w, err)
			return
		}
	}
	open := r.URL.Query().Get("open") == "1" || r.URL.Query().Get("open") == "true"
	list, err := s.listNotes(r.Context(), ws, top, path, open)
	if err != nil {
		fail(w, err)
		return
	}
	if onto := r.URL.Query().Get("onto"); onto != "" {
		mapped, err := notesOnto(r.Context(), ws, top, onto, list)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, mapped)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Service) httpCreateNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WS   string `json:"ws"`
		Repo string `json:"repo"`
		NewNote
	}
	if err := decode(r, 256<<10, &req); err != nil {
		fail(w, err)
		return
	}
	ws, err := s.ws(req.WS)
	if err != nil {
		fail(w, err)
		return
	}
	top, err := repoIn(ws, req.Repo)
	if err != nil {
		fail(w, err)
		return
	}
	if req.MR != "" {
		_, ref, err := s.parseMR(req.MR)
		if err != nil {
			fail(w, err)
			return
		}
		req.MR = ref.URL
	}
	n, err := s.createNote(r.Context(), ws, top, req.NewNote, AuthorUser, "")
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, n)
}

// noteFor loads {id} and checks it against ws= (query or body).
func (s *Service) noteFor(r *http.Request, wsID string) (workspace.Workspace, Note, error) {
	ws, err := s.ws(wsID)
	if err != nil {
		return ws, Note{}, err
	}
	n, err := s.Notes.Get(r.PathValue("id"))
	if err != nil {
		return ws, n, err
	}
	return ws, n, noteInWS(ws, n)
}

func (s *Service) httpNote(w http.ResponseWriter, r *http.Request) {
	_, n, err := s.noteFor(r, r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (s *Service) httpUpdateNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WS string `json:"ws"`
		Patch
	}
	if err := decode(r, 256<<10, &req); err != nil {
		fail(w, err)
		return
	}
	ws, n, err := s.noteFor(r, req.WS)
	if err != nil {
		fail(w, err)
		return
	}
	var anchor *Anchor
	if l := req.Patch.Reanchor; l != nil {
		// RV-08: the user picked the lines of the current code this thread
		// is about; the anchor is taken from the file as it is now.
		lines, err := fileLines(r.Context(), ws, n.Repo, n.Ref, n.Path)
		if err != nil {
			fail(w, err)
			return
		}
		a, err := anchorOf(lines, l.StartLine, l.EndLine)
		if err != nil {
			fail(w, err)
			return
		}
		anchor = &a
	}
	n, err = s.Notes.applyPatch(n.ID, req.Patch, anchor)
	if err != nil {
		fail(w, err)
		return
	}
	s.notify(ws.ID, n.Repo, n.ID, "updated")
	writeJSON(w, http.StatusOK, n)
}

func (s *Service) httpDeleteNote(w http.ResponseWriter, r *http.Request) {
	ws, n, err := s.noteFor(r, r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	if err := s.Notes.Delete(n.ID); err != nil {
		fail(w, err)
		return
	}
	s.notify(ws.ID, n.Repo, n.ID, "deleted")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) httpReply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WS   string `json:"ws"`
		Body string `json:"body"`
	}
	if err := decode(r, 256<<10, &req); err != nil {
		fail(w, err)
		return
	}
	ws, n, err := s.noteFor(r, req.WS)
	if err != nil {
		fail(w, err)
		return
	}
	n, err = s.Notes.Reply(n.ID, AuthorUser, "", req.Body)
	if err != nil {
		fail(w, err)
		return
	}
	s.notify(ws.ID, n.Repo, n.ID, "replied")
	writeJSON(w, http.StatusOK, n)
}

func (s *Service) httpSend(w http.ResponseWriter, r *http.Request) {
	var req SendRequest
	if err := decode(r, 64<<10, &req); err != nil {
		fail(w, err)
		return
	}
	s.doSend(w, r, req)
}

func (s *Service) httpSendOne(w http.ResponseWriter, r *http.Request) {
	var req SendRequest
	if err := decode(r, 64<<10, &req); err != nil {
		fail(w, err)
		return
	}
	req.IDs = []string{r.PathValue("id")}
	s.doSend(w, r, req)
}

func (s *Service) doSend(w http.ResponseWriter, r *http.Request, req SendRequest) {
	ws, err := s.ws(req.WS)
	if err != nil {
		fail(w, err)
		return
	}
	res, err := s.send(r.Context(), ws, req)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Service) httpConfirmSend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WS        string `json:"ws"`
		RequestID string `json:"requestId"`
	}
	if err := decode(r, 4<<10, &req); err != nil {
		fail(w, err)
		return
	}
	ws, err := s.ws(req.WS)
	if err != nil {
		fail(w, err)
		return
	}
	if err := s.confirmSend(ws, req.RequestID); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"confirmed": true})
}

// MR routes.

func (s *Service) httpMROpen(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WS    string `json:"ws"`
		MR    string `json:"mr"`
		Repo  string `json:"repo"`
		Fetch bool   `json:"fetch"`
	}
	if err := decode(r, 16<<10, &req); err != nil {
		fail(w, err)
		return
	}
	ws, err := s.ws(req.WS)
	if err != nil {
		fail(w, err)
		return
	}
	_, ref, err := s.parseMR(req.MR)
	if err != nil {
		fail(w, err)
		return
	}
	out, err := s.openMR(r.Context(), ws, ref, req.Repo, req.Fetch)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Service) mrRead(what string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, ref, err := s.parseMR(r.URL.Query().Get("mr"))
		if err != nil {
			fail(w, err)
			return
		}
		refresh := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
		res, err := readMR(r.Context(), b, ref, MRReadKind(what), refresh)
		if err != nil {
			fail(w, err)
			return
		}
		writeRawJSON(w, http.StatusOK, withIdentity(res.Raw, res.Identity))
	}
}

func (s *Service) httpMRFileReview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MR     string   `json:"mr"`
		Files  []string `json:"files"`
		Viewed bool     `json:"viewed"`
	}
	if err := decode(r, 256<<10, &req); err != nil {
		fail(w, err)
		return
	}
	b, ref, err := s.parseMR(req.MR)
	if err != nil {
		fail(w, err)
		return
	}
	raw, err := b.SetFileReview(r.Context(), ref, req.Files, req.Viewed)
	if err != nil {
		fail(w, err)
		return
	}
	writeRawJSON(w, http.StatusOK, raw)
}

// mrPost is the body of the MR write routes. An inline comment only comes
// from checked notes (submit); there is no path that publishes a body at
// given line numbers (RP-1).
type mrPost struct {
	WS       string   `json:"ws"`
	MR       string   `json:"mr"`
	Head     string   `json:"head"` // MR head the user reviewed; must still be current
	Notes    []string `json:"notes"`
	Body     string   `json:"body"` // submit: review text; reply: the reply
	Thread   string   `json:"thread"`
	Resolved bool     `json:"resolved"`
}

func (s *Service) mrBody(w http.ResponseWriter, r *http.Request) (mrPost, MRBackend, MRRef, bool) {
	var req mrPost
	b, err := s.mr()
	if err != nil {
		fail(w, err)
		return req, nil, MRRef{}, false
	}
	if err := decode(r, 256<<10, &req); err != nil {
		fail(w, err)
		return req, nil, MRRef{}, false
	}
	ref, err := b.ParseMR(req.MR)
	if err != nil {
		fail(w, err)
		return req, nil, ref, false
	}
	return req, b, ref, true
}

// errMRConflict is an MR state that refuses the write (409).
var errMRConflict = errors.New("MR 状态冲突")

func conflict(format string, args ...any) error {
	return fmt.Errorf("%w：%s", errMRConflict, fmt.Sprintf(format, args...))
}

// httpMRSubmit publishes the chosen notes in one review: 「提交评审」 and
// a single 「发布到 MR」 (the page lists them and asks first). Publish makes
// every draft of the account on the MR public, so:
//   - one submit per MR at a time; another one meanwhile gets 409 (BG1-01);
//   - before any write, the MR head and each note's version are checked
//     and no draft outside this review may be on the MR (RV-14, RP-3);
//   - every draft is pinned to the checked head and merge base (RP-2);
//   - after the drafts, the head and the draft set are checked again;
//   - a failure removes this review's drafts, so a retry sends each
//     comment once. When the outcome can not be read back the note keeps
//     its draft id and the next submit settles it from what the MR shows.
//
// Once started it runs to the end even if the caller gives up (the bridge's
// timeout): a cut-short review would leave its drafts behind (BG1-06).
func (s *Service) httpMRSubmit(w http.ResponseWriter, r *http.Request) {
	req, b, ref, ok := s.mrBody(w, r)
	if !ok {
		return
	}
	if len(req.Notes) == 0 || len(req.Notes) > 100 {
		fail(w, invalid("需要 1 到 100 条评论"))
		return
	}
	if !s.lockMR(ref.URL) {
		fail(w, conflict("这个 MR 正在提交评审，请等它结束后刷新"))
		return
	}
	defer s.unlockMR(ref.URL)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancel()
	res, err := s.submit(ctx, b, ref, req)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// submitResult names the notes published now and those an earlier review
// had already published.
type submitResult struct {
	Published []string `json:"published"`
	Already   []string `json:"already"`
}

func (s *Service) lockMR(url string) bool {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	if s.submitting == nil {
		s.submitting = map[string]bool{}
	}
	if s.submitting[url] {
		return false
	}
	s.submitting[url] = true
	return true
}

func (s *Service) unlockMR(url string) {
	s.submitMu.Lock()
	delete(s.submitting, url)
	s.submitMu.Unlock()
}

// posted reports whether the MR shows n as a published comment: same text
// at the same lines.
func posted(b MRBackend, l MRListing, n Note) bool {
	body := b.SentBody(n.Messages[0].Body)
	for _, c := range l.Posted {
		if c.Body == body && c.Path == n.Path && c.Side == n.Side && c.StartLine == n.StartLine && c.EndLine == n.EndLine {
			return true
		}
	}
	return false
}

func (s *Service) submit(ctx context.Context, b MRBackend, ref MRRef, req mrPost) (submitResult, error) {
	res := submitResult{Published: []string{}, Already: []string{}}
	ws, err := s.ws(req.WS)
	if err != nil {
		return res, err
	}
	seen := map[string]bool{}
	checkedRepos := map[string]bool{}
	notes := make([]Note, 0, len(req.Notes))
	for _, id := range req.Notes {
		if seen[id] {
			return res, invalid("评论 %s 在列表里重复", id)
		}
		seen[id] = true
		n, err := s.Notes.Get(id)
		if err != nil {
			return res, err
		}
		if !checkedRepos[n.Repo] {
			if err := noteInWS(ws, n); err != nil {
				return res, err
			}
			checkedRepos[n.Repo] = true
		}
		notes = append(notes, n)
	}
	info, err := s.checkMRHead(ctx, ref, req.Head)
	if err != nil {
		return res, err
	}
	// Every note is checked before the first write: one note off the MR's
	// versions, outdated or already published refuses the whole review.
	allPos := make([]Position, len(notes))
	var checkCache mrCheckCache
	for i, n := range notes {
		if n.MR != nil && n.MR.Published {
			return res, invalid("评论 %s 已发布到 MR，不能重复发布", noteWhere(n))
		}
		if n.Outdated {
			return res, invalid("评论 %s 已过时（代码已改动），不能发布到 MR", noteWhere(n))
		}
		if allPos[i], err = checkNoteOnMRCached(ctx, n, ref, info, &checkCache); err != nil {
			return res, err
		}
	}
	list, err := b.List(ctx, ref)
	if err != nil {
		return res, err
	}
	onMR := map[string]bool{}
	for _, d := range list.Drafts {
		onMR[d.ID] = true
	}
	known := map[string]bool{}
	for _, n := range notes {
		if n.MR != nil && n.MR.DraftID != "" {
			known[n.MR.DraftID] = true
		}
	}
	foreign := 0
	for id := range onMR {
		if !known[id] {
			foreign++
		}
	}
	if foreign > 0 {
		return res, conflict("MR 上有 %d 条不在这次列表里的草稿（例如在 Codebase 网页上写的），提交会把它们一起公开；请先在 Codebase 上发布或删除它们", foreign)
	}
	// Settle drafts an earlier review left with an unknown outcome (BG1-07):
	// still on the MR: removed and drafted again below; shown as a posted
	// comment: it was published; neither: it is gone, so it is sent again.
	var batch []Note
	var batchPos []Position
	for i, n := range notes {
		if n.MR != nil && n.MR.DraftID != "" {
			id := n.MR.DraftID
			switch {
			case onMR[id]:
				if err := b.DeleteDraft(ctx, ref, id); err != nil {
					return res, err
				}
				delete(onMR, id)
			case posted(b, list, n):
				if _, err := s.Notes.SetMR(n.ID, func(m *MRLink) { m.Published, m.Draft, m.DraftID = true, false, "" }); err != nil {
					return res, err
				}
				res.Already = append(res.Already, n.ID)
				continue
			}
			if _, err := s.Notes.SetMR(n.ID, func(m *MRLink) { m.Draft, m.DraftID = false, "" }); err != nil {
				return res, err
			}
			n.MR.Draft, n.MR.DraftID = false, ""
		}
		batch = append(batch, n)
		batchPos = append(batchPos, allPos[i])
	}
	if len(batch) == 0 {
		return res, nil
	}
	drafted := map[string]string{} // note id → draft id
	keep := func(note, draft string) error {
		drafted[note] = draft
		_, err := s.Notes.SetMR(note, func(m *MRLink) { m.URL, m.Head, m.Draft, m.DraftID = ref.URL, info.HeadCommit, true, draft })
		return err
	}
	// rollback removes this review's drafts; a draft the host did not
	// confirm removing keeps its id on the note for the next submit.
	rollback := func() {
		for note, id := range drafted {
			cctx, cancel := submitCleanupContext(ctx)
			err := b.DeleteDraft(cctx, ref, id)
			cancel()
			if err == nil {
				if _, err := s.Notes.SetMR(note, func(m *MRLink) { m.Draft, m.DraftID = false, "" }); err != nil {
					log.Printf("review: clear draft %s for %s: %v", id, note, err)
				}
			}
		}
	}
	for i, n := range batch {
		id, err := b.Draft(ctx, ref, n.Messages[0].Body, batchPos[i])
		if err != nil {
			// The draft may exist although the call failed: adopt it by its
			// text so the rollback removes it too.
			cctx, cancel := submitCleanupContext(ctx)
			l, lerr := b.List(cctx, ref)
			cancel()
			if lerr == nil {
				body := b.SentBody(n.Messages[0].Body)
				draftIDs := make(map[string]bool, len(drafted))
				for _, did := range drafted {
					draftIDs[did] = true
				}
				for _, d := range l.Drafts {
					if d.Body == body && !draftIDs[d.ID] {
						if kerr := keep(n.ID, d.ID); kerr != nil {
							log.Printf("review: save adopted draft %s for %s: %v", d.ID, n.ID, kerr)
						}
						break
					}
				}
			}
			rollback()
			return res, err
		}
		if err := keep(n.ID, id); err != nil {
			rollback()
			return res, err
		}
	}
	if err := s.checkDrafts(ctx, b, ref, info.HeadCommit, drafted); err != nil {
		rollback()
		return res, err
	}
	if pubErr := b.Publish(ctx, ref, req.Body); pubErr != nil {
		return res, s.afterPublishError(ctx, b, ref, batch, drafted, pubErr, &res)
	}
	var saveErr error
	for _, n := range batch {
		if _, err := s.Notes.SetMR(n.ID, func(m *MRLink) { m.Published, m.Draft, m.DraftID = true, false, "" }); err != nil {
			log.Printf("review: mark published %s: %v", n.ID, err)
			if saveErr == nil {
				saveErr = err
			}
			continue
		}
		res.Published = append(res.Published, n.ID)
	}
	if saveErr != nil {
		return res, fmt.Errorf("评论已发布到 MR，但保存本地发布状态失败：%w", saveErr)
	}
	return res, nil
}

// afterPublishError reads back what a failed publish did, note by note: a
// draft still on the MR was not published and is removed; a comment the MR
// shows was; anything else keeps its draft id for the next submit.
func (s *Service) afterPublishError(ctx context.Context, b MRBackend, ref MRRef, batch []Note, drafted map[string]string, pubErr error, res *submitResult) error {
	cctx, cancel := submitCleanupContext(ctx)
	l, err := b.List(cctx, ref)
	cancel()
	if err != nil {
		return fmt.Errorf("%w（无法确认评论是否已发布；再次提交会先核对，不会重复发布）", pubErr)
	}
	still := map[string]bool{}
	for _, d := range l.Drafts {
		still[d.ID] = true
	}
	unknown := 0
	for _, n := range batch {
		id := drafted[n.ID]
		switch {
		case still[id]:
			cctx, cancel := submitCleanupContext(ctx)
			derr := b.DeleteDraft(cctx, ref, id)
			cancel()
			if derr == nil {
				if _, err := s.Notes.SetMR(n.ID, func(m *MRLink) { m.Draft, m.DraftID = false, "" }); err != nil {
					log.Printf("review: clear draft %s for %s: %v", id, n.ID, err)
				}
			}
		case posted(b, l, n):
			if _, err := s.Notes.SetMR(n.ID, func(m *MRLink) { m.Published, m.Draft, m.DraftID = true, false, "" }); err != nil {
				log.Printf("review: mark published %s: %v", n.ID, err)
				unknown++
				continue
			}
			res.Published = append(res.Published, n.ID)
		default:
			unknown++
		}
	}
	if len(res.Published) == len(batch) {
		return nil
	}
	if unknown > 0 {
		return fmt.Errorf("%w（%d 条评论无法确认是否已发布；再次提交会先核对，不会重复发布）", pubErr, unknown)
	}
	return pubErr
}

// checkDrafts is the check between drafting and publishing: the MR head is
// still the checked one and the account's drafts on the MR are exactly
// this review's, so publish makes nothing else public.
func (s *Service) checkDrafts(ctx context.Context, b MRBackend, ref MRRef, head string, drafted map[string]string) error {
	if _, err := s.checkMRHead(ctx, ref, head); err != nil {
		return err
	}
	l, err := b.List(ctx, ref)
	if err != nil {
		return err
	}
	ours := map[string]bool{}
	for _, id := range drafted {
		ours[id] = true
	}
	for _, d := range l.Drafts {
		if !ours[d.ID] {
			return conflict("提交过程中 MR 上出现了不在这次列表里的草稿，已撤回本次草稿，请刷新后再提交")
		}
	}
	if len(l.Drafts) != len(ours) {
		return conflict("MR 上找不到本次创建的全部草稿，已撤回本次草稿，请刷新后再提交")
	}
	return nil
}

func (s *Service) httpMRReply(w http.ResponseWriter, r *http.Request) {
	req, b, ref, ok := s.mrBody(w, r)
	if !ok {
		return
	}
	raw, err := b.Reply(r.Context(), ref, req.Thread, req.Body)
	if err != nil {
		fail(w, err)
		return
	}
	writeRawJSON(w, http.StatusOK, raw)
}

func (s *Service) httpMRResolve(w http.ResponseWriter, r *http.Request) {
	req, b, ref, ok := s.mrBody(w, r)
	if !ok {
		return
	}
	raw, err := b.Resolve(r.Context(), ref, req.Thread, req.Resolved)
	if err != nil {
		fail(w, err)
		return
	}
	writeRawJSON(w, http.StatusOK, raw)
}
