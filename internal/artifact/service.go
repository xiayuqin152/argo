package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/apierr"
	"loom/internal/control"
	"loom/internal/imageinfo"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

type Service struct {
	Store *workspace.Store
	PTY   func() *ptyd.Client
	// ResolveTerminal resolves adopted external terminals' workspace (matching
	// preferredWS on equal-depth root ties). Nil leaves info unchanged.
	ResolveTerminal func(info ptyd.Info, preferredWS string) ptyd.Info
	// TerminalWorkspaces returns all candidate workspace IDs for an adopted
	// external terminal (or []string{info.WS} for bound terminals).
	TerminalWorkspaces func(info ptyd.Info) []string
	// Target resolves a caller without a terminal (uibus.Bus.Target): the
	// run's workspace, else the workspaces containing the path.
	Target  func(req control.Request, path string) (ws string, candidates []string, err error)
	Preview func(ctx context.Context, req control.Request, ws string, candidates []string, path string) (any, error)
	mu      sync.Mutex
	items   []Item
}

type Item struct {
	WS       string    `json:"ws"`
	Run      string    `json:"run,omitempty"`
	Terminal string    `json:"terminal,omitempty"`
	Path     string    `json:"path"`
	Name     string    `json:"name"`
	Type     string    `json:"type"`
	At       time.Time `json:"at"`
}

func (s *Service) Register(m *http.ServeMux) {
	m.HandleFunc("GET /api/image", func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, true) })
	m.HandleFunc("GET /api/artifact", func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, false) })
	m.HandleFunc("GET /api/artifacts", s.list)
}

func (s *Service) RegisterControl(c *control.Server) { c.Handle("ui.preview", s.preview) }

func (s *Service) scope(ws, terminal string) (Scope, error) {
	w, err := s.Store.Get(ws)
	if err != nil {
		return Scope{}, err
	}
	if terminal == "" {
		return NewScope(w, nil, nil)
	}
	if s.PTY == nil {
		return Scope{}, ErrForbidden
	}
	pty := s.PTY()
	if pty == nil {
		return Scope{}, ErrForbidden
	}
	t, err := pty.Get(terminal)
	if err != nil {
		return Scope{}, err
	}
	if s.ResolveTerminal != nil {
		t = s.ResolveTerminal(t, ws)
	} else if t.External && t.WS == "" && s.TerminalWorkspaces != nil {
		if slices.Contains(s.TerminalWorkspaces(t), ws) {
			t.WS = ws
		}
	}
	// Use the same output grant as /api/download and browser upload: the
	// resolved path must literally appear in the terminal's recent output.
	return NewScope(w, &t, func(path string) (bool, error) { return pty.FileInRecentOutput(terminal, path) })
}

// NewScope is the one definition of what a request for workspace w (and,
// optionally, one of its terminals t) may read, shared by /api/image,
// /api/artifact and /api/download: the workspace roots and the workspace's
// Agent browser downloads (paths.BrowserDownloads, v1.42); for an Agent
// terminal also the cwd it was CREATED with (never its live cwd, which any
// `cd` changes); and temp files named by recent output (recent decides).
func NewScope(w workspace.Workspace, t *ptyd.Info, recent func(path string) (bool, error)) (Scope, error) {
	scope := Scope{Roots: w.Paths()}
	if dir, err := paths.BrowserDownloads(w.ID); err == nil {
		scope.Roots = append(scope.Roots, dir)
	}
	if dir, err := paths.SessionExports(w.ID); err == nil {
		scope.Roots = append(scope.Roots, dir)
	}
	if t == nil {
		return scope, nil
	}
	if t.WS != w.ID {
		return Scope{}, ErrForbidden
	}
	if len(t.Agent) > 0 {
		scope.CWD = t.CWD
	}
	scope.Recent = recent
	return scope, nil
}

// RespondError writes an artifact error with its HTTP status code
// (400, 403, 404, 413, 415, or 500) and X-Content-Type-Options: nosniff.
func RespondError(w http.ResponseWriter, err error) {
	respondError(w, err)
}

func respondError(w http.ResponseWriter, err error) {
	status := 500
	var fe *fileError
	var ie *imageinfo.Error
	switch {
	case errors.As(err, &fe):
		status = fe.status
	case errors.As(err, &ie):
		status = ie.Status
	case errors.Is(err, ErrForbidden), errors.Is(err, os.ErrPermission):
		status = 403
	case errors.Is(err, os.ErrNotExist), errors.Is(err, workspace.ErrNotFound), ptyd.NotFound(err):
		status = 404
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	apierr.Write(w, status, err)
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request, imageOnly bool) {
	q := r.URL.Query()
	if q.Get("ws") == "" {
		respondError(w, bad(400, "缺少 ws"))
		return
	}
	scope, err := s.scope(q.Get("ws"), q.Get("terminal"))
	if err != nil {
		respondError(w, err)
		return
	}
	f, err := Read(q.Get("path"), scope, imageOnly)
	if err != nil {
		respondError(w, err)
		return
	}
	w.Header().Set("Content-Type", f.Type)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": f.Name}))
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", f.ETag)
	if f.Type == "image/svg+xml" || f.Type == "text/html; charset=utf-8" {
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	}
	// Every conditional request is authorized and validated above; caches
	// cannot extend a temporary file's ten-minute permission.
	ServeContent(w, r, f.Name, bytes.NewReader(f.Data), int64(len(f.Data)))
}

var zeroSuffix = regexp.MustCompile(`^[ \t]*-[ \t]*\+?0+[ \t]*$`)

// ServeContent serves a fixed-size preview or download. Go 1.24 can emit
// an inverted Content-Range when a suffix selects no bytes.
func ServeContent(w http.ResponseWriter, r *http.Request, name string, src io.ReaderAt, size int64) {
	if h := r.Header.Get("Range"); h != "" && size == 0 {
		r = r.Clone(r.Context())
		r.Header.Del("Range")
	} else if list, ok := strings.CutPrefix(h, "bytes="); ok {
		// Treat -0 as starting at EOF so ServeContent skips it in a list
		// or returns 416 if nothing overlaps, after checking preconditions.
		parts := strings.Split(list, ",")
		changed := false
		for i, part := range parts {
			if zeroSuffix.MatchString(part) {
				parts[i] = strconv.FormatInt(size, 10) + "-"
				changed = true
			}
		}
		if changed {
			r = r.Clone(r.Context())
			r.Header.Set("Range", "bytes="+strings.Join(parts, ","))
		}
	}
	http.ServeContent(w, r, name, time.Time{}, io.NewSectionReader(src, 0, size))
}

func (s *Service) list(w http.ResponseWriter, r *http.Request) {
	ws, run := r.URL.Query().Get("ws"), r.URL.Query().Get("run")
	if _, err := s.Store.Get(ws); err != nil {
		respondError(w, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Item{}
	for _, i := range s.items {
		if i.WS == ws && (run == "" || i.Run == run) {
			out = append(out, i)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func (s *Service) preview(ctx context.Context, req control.Request) (any, error) {
	var p struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(req.Params, &p) != nil || !filepath.IsAbs(p.Path) {
		return nil, &control.Error{Msg: "preview 需要绝对文件路径", Code: control.CodeUsage}
	}
	// The terminal binds the call (and its output grant); without one the
	// caller's run does, as for every ui command.
	var ws string
	var cands []string
	if req.Terminal != "" {
		if s.PTY == nil {
			return nil, ErrForbidden
		}
		pty := s.PTY()
		if pty == nil {
			return nil, ErrForbidden
		}
		t, err := pty.Get(req.Terminal)
		if err != nil {
			return nil, err
		}
		if req.Run != "" {
			var a struct {
				Run string `json:"run"`
			}
			json.Unmarshal(t.Agent, &a)
			if a.Run != req.Run {
				return nil, ErrForbidden
			}
		}
		if ws = t.WS; ws == "" {
			ws, cands, err = s.resolveExternalPreviewWorkspaces(t, p.Path)
			if err != nil {
				return nil, err
			}
		}
	} else {
		var err error
		if ws, cands, err = s.Target(req, p.Path); err != nil {
			return nil, err
		}
	}
	where := cands
	if ws != "" {
		where = []string{ws}
	}
	var f *File
	for _, w := range where {
		scope, err := s.scope(w, req.Terminal)
		if err != nil {
			return nil, err
		}
		if f == nil {
			if f, err = Read(p.Path, scope, false); err != nil {
				return nil, err
			}
			continue
		}
		// Share the validated file only when every workspace authorizes
		// the same target. A link may move between checks.
		real, err := scope.Check(p.Path)
		if err != nil {
			return nil, err
		}
		if real != f.Path {
			return nil, ErrForbidden
		}
	}
	at := time.Now().UTC()
	s.mu.Lock()
	for _, w := range where {
		for n := len(s.items) - 1; n >= 0; n-- {
			if s.items[n].WS == w && s.items[n].Run == req.Run && s.items[n].Path == f.Path {
				s.items = append(s.items[:n], s.items[n+1:]...)
			}
		}
		s.items = append(s.items, Item{WS: w, Run: req.Run, Terminal: req.Terminal, Path: f.Path, Name: f.Name, Type: f.Type, At: at})
	}
	if len(s.items) > 500 {
		s.items = s.items[len(s.items)-500:]
	}
	s.mu.Unlock()
	return s.Preview(ctx, req, ws, cands, f.Path)
}

func (s *Service) resolveExternalPreviewWorkspaces(t ptyd.Info, path string) (string, []string, error) {
	if !t.External {
		return "", nil, ErrForbidden
	}
	var raw []string
	if s.TerminalWorkspaces != nil {
		raw = s.TerminalWorkspaces(t)
	} else if s.ResolveTerminal != nil {
		if resolved := s.ResolveTerminal(t, ""); resolved.WS != "" {
			raw = []string{resolved.WS}
		}
	}
	var termWS []string
	for _, id := range raw {
		if id != "" && !slices.Contains(termWS, id) {
			termWS = append(termWS, id)
		}
	}
	switch len(termWS) {
	case 0:
		return "", nil, ErrForbidden
	case 1:
		return termWS[0], nil, nil
	}
	var matched []string
	for _, id := range termWS {
		w, err := s.Store.Get(id)
		if err != nil {
			continue
		}
		base, err := NewScope(w, nil, nil)
		if err != nil {
			continue
		}
		if _, err := base.Check(path); err == nil {
			matched = append(matched, id)
		}
	}
	if len(matched) == 1 {
		return matched[0], nil, nil
	}
	if len(matched) > 1 {
		return "", matched, nil
	}
	return "", termWS, nil
}
