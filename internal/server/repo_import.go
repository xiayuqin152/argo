package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"loom/internal/workspace"
)

// streamRepository keeps discovery (GET) and cloning (POST, write-global)
// distinct. JSON is also available to argo-cli; the UI requests NDJSON.
func streamRepository(w http.ResponseWriter, r *http.Request) (func(any), bool, context.Context) {
	if !strings.Contains(r.Header.Get("Accept"), "application/x-ndjson") {
		return nil, false, r.Context()
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	ctx, cancel := context.WithCancel(r.Context())
	emit := func(value any) {
		if err := json.NewEncoder(w).Encode(value); err != nil {
			cancel()
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			cancel()
		}
	}
	// Start headers immediately, including when git has not produced output.
	emit(map[string]string{"type": "progress", "message": "准备中…"})
	return emit, true, ctx
}

func (s *Server) cloneRepository(w http.ResponseWriter, r *http.Request) {
	var body workspace.CloneOptions
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	emit, stream, ctx := streamRepository(w, r)
	var progress func(string)
	if stream {
		progress = func(message string) { emit(map[string]string{"type": "progress", "message": message}) }
	}
	path, err := workspace.CloneRepository(ctx, body, progress)
	if err != nil {
		if stream {
			emit(map[string]string{"type": "error", "message": err.Error()})
		} else {
			fail(w, err)
		}
		return
	}
	result := map[string]string{"type": "result", "path": path}
	if stream {
		emit(result)
	} else {
		writeJSON(w, http.StatusOK, result)
	}
}

func (s *Server) scanRepositories(w http.ResponseWriter, r *http.Request) {
	opts := workspace.RepoScanOptions{Path: r.URL.Query().Get("path")}
	for key, dst := range map[string]*int{"depth": &opts.Depth, "limit": &opts.Limit, "timeoutMs": &opts.TimeoutMS, "dirTimeoutMs": &opts.DirTimeoutMS} {
		if raw := r.URL.Query().Get(key); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 {
				fail(w, invalid("%s 需要正整数", key))
				return
			}
			*dst = n
		}
	}
	emit, stream, ctx := streamRepository(w, r)
	var found func(workspace.FoundRepository)
	if stream {
		found = func(repo workspace.FoundRepository) { emit(map[string]any{"type": "repository", "repository": repo}) }
	}
	result, err := workspace.ScanRepositories(ctx, opts, found)
	if err != nil {
		if stream {
			emit(map[string]string{"type": "error", "message": err.Error()})
		} else {
			fail(w, err)
		}
		return
	}
	if stream {
		emit(map[string]any{"type": "result", "result": result})
	} else {
		writeJSON(w, http.StatusOK, result)
	}
}

func (s *Server) importRepositories(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string   `json:"name"`
		Paths    []string `json:"paths"`
		Separate bool     `json:"separate"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	created, err := s.WS.CreateProjects(body.Name, body.Paths, body.Separate)
	if err != nil {
		fail(w, err)
		return
	}
	items := make([]any, 0, len(created))
	for _, item := range created {
		items = append(items, map[string]any{"project": item.Project, "workspace": view(item.Workspace)})
	}
	s.linked.Kick()
	writeJSON(w, http.StatusOK, map[string]any{"created": items})
}
