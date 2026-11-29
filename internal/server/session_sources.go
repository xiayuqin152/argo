// Where the history library looked (FT32-02): an empty library says which
// directories were read and how many sessions each holds, so "nothing here"
// and "looked in the wrong place" (a wrapper CLI with its own config
// directory and no native_home) can be told apart.
package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/agent/providers"
	"loom/internal/paths"
)

type sourceDir struct {
	Engine   string `json:"engine"`
	Path     string `json:"path"` // ~ for the home directory
	Sessions int    `json:"sessions"`
	Error    string `json:"error,omitempty"`
}

type undeclaredCLI struct {
	Profile string `json:"profile"`
	Engine  string `json:"engine"`
}

type sessionSourcesView struct {
	Dirs []sourceDir `json:"dirs"`
	// Here, Elsewhere and Unassigned split the indexed sessions: this
	// workspace, another workspace, no workspace at all.
	Here       int `json:"here"`
	Elsewhere  int `json:"elsewhere"`
	Unassigned int `json:"unassigned"`
	// Undeclared are claude/codex wrappers without native_home. They use the
	// engine default; one that rewrites its native environment must declare the
	// actual directory before the library can read it.
	Undeclared []undeclaredCLI `json:"undeclared"`
}

// sessionSources is GET /api/sessions/sources?ws=.
func (s *Server) sessionSources(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	s.addProfileHomes()
	list, scan, err := s.sessions.ListWithStatus(r.Context(), "")
	if err != nil {
		fail(w, err)
		return
	}
	all, err := s.WS.List()
	if err != nil {
		fail(w, err)
		return
	}
	profiles, err := providers.Profiles()
	if err != nil {
		fail(w, err)
		return
	}
	here := newSessionScope(ws)
	var others []sessionScope
	for _, o := range all {
		if o.ID != ws.ID {
			others = append(others, newSessionScope(o))
		}
	}
	view := sessionSourcesView{Dirs: []sourceDir{}, Undeclared: []undeclaredCLI{}}
	perHome := map[string]int{}
	for _, sess := range list {
		perHome[sess.Engine+"\x00"+sess.Home]++
		switch {
		case here.context(sess.CWD) != "":
			view.Here++
		case anyScope(others, sess.CWD):
			view.Elsewhere++
		default:
			view.Unassigned++
		}
	}
	claude, codex := s.sessions.Homes()
	home, _ := os.UserHomeDir()
	for _, d := range []struct {
		engine, sub string
		homes       []string
	}{{"claude", "projects", claude}, {"codex", "sessions", codex}} {
		for _, h := range d.homes {
			dir := sourceDir{Engine: d.engine, Path: tildePath(filepath.Join(h, d.sub), home), Sessions: perHome[d.engine+"\x00"+h]}
			for _, failure := range scan.SourceErrors {
				if failure.Engine == d.engine && failure.Home == h {
					if dir.Error != "" {
						dir.Error += "; "
					}
					dir.Error += failure.Error
				}
			}
			view.Dirs = append(view.Dirs, dir)
		}
	}
	for _, p := range profiles {
		if p.Hidden || p.NativeHome != "" || (p.Engine != "claude" && p.Engine != "codex") {
			continue
		}
		if filepath.Base(strings.TrimSpace(p.Command)) == p.Engine {
			continue // the CLI itself writes to the homes listed above
		}
		view.Undeclared = append(view.Undeclared, undeclaredCLI{Profile: p.Name, Engine: p.Engine})
	}
	writeJSON(w, http.StatusOK, view)
}

func anyScope(scopes []sessionScope, cwd string) bool {
	for _, sc := range scopes {
		if sc.context(cwd) != "" {
			return true
		}
	}
	return false
}

// tildePath shows a path below home as ~/…; the page never needs the user's
// absolute home directory.
func tildePath(path, home string) string {
	if home == "" {
		return path
	}
	for _, h := range paths.Spellings(home) { // ~ may be a symlink (/home → /real/home)
		if rel, err := filepath.Rel(h, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.Join("~", rel)
		}
	}
	return path
}
