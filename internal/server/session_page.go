// Read-only session page (sessions_ux S1/S9/S2): one native conversation
// rendered as messages and folded tool steps, read from the end of its
// transcript in pages. Nothing is launched and no native file is written.
package server

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

// sessionScope maps a native cwd to the workspace root it belongs to. The
// CLIs record the resolved cwd (getcwd) while a root may be saved through a
// symlink (/home/u → /real/home/u, the same issue as usage_fix US-02), so
// each root matches in both spellings and the context keeps the saved one.
type sessionScope struct {
	roots []scopeRoot
}

type scopeRoot struct{ path, spelling string }

func newSessionScope(ws workspace.Workspace) sessionScope {
	var sc sessionScope
	for _, root := range ws.Roots {
		for _, spelling := range paths.Spellings(root.Path) {
			sc.roots = append(sc.roots, scopeRoot{path: root.Path, spelling: spelling})
		}
	}
	return sc
}

// context is "root:<saved root>" for the deepest root containing cwd, or "".
func (sc sessionScope) context(cwd string) string {
	if cwd == "" {
		return ""
	}
	best := scopeRoot{}
	for _, r := range sc.roots {
		if workspace.Within(cwd, r.spelling) && len(r.spelling) > len(best.spelling) {
			best = r
		}
	}
	if best.path == "" {
		return ""
	}
	return "root:" + best.path
}

// sessionWithin reports that a native cwd is below path in either spelling
// of path.
func sessionWithin(cwd, path string) bool {
	for _, spelling := range paths.Spellings(path) {
		if workspace.Within(cwd, spelling) {
			return true
		}
	}
	return false
}

type sessionPageView struct {
	Source  string    `json:"source"`
	Engine  string    `json:"engine"`
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	CWD     string    `json:"cwd,omitempty"`
	Context string    `json:"context"`
	Kind    string    `json:"kind"`
	Updated time.Time `json:"updated"`
	// Profile / ProfileMissing are the library row's 「用…」 choice
	// (originProfile): the page's 「恢复」 starts the same CLI.
	Profile        string        `json:"profile,omitempty"`
	ProfileMissing string        `json:"profileMissing,omitempty"`
	Items          []processItem `json:"items"`
	// [Start, End) is the byte window shown; Older/Newer say more exists.
	Start   int64 `json:"start"`
	End     int64 `json:"end"`
	Older   bool  `json:"older"`
	Newer   bool  `json:"newer"`
	Skipped int   `json:"skipped"`
}

// sessionPage is GET /api/sessions/{id}/transcript?ws=&engine=&before=|after=|around=.
// Without a cursor it is the last page; before pages back (scroll up),
// after pages forward, around opens at a full-text hit's record offset.
func (s *Server) sessionPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, err := s.sessionWorkspaceReadOnly(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	engine := q.Get("engine")
	if engine != "" && engine != "claude" && engine != "codex" {
		writeError(w, http.StatusBadRequest, errors.New("engine 只能是 claude 或 codex"))
		return
	}
	cursor := func(name string) (int64, bool, error) {
		raw := q.Get(name)
		if raw == "" {
			return 0, false, nil
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			return 0, false, invalid("%s 必须是非负整数", name)
		}
		return n, true, nil
	}
	before, hasBefore, err := cursor("before")
	if err != nil {
		fail(w, err)
		return
	}
	after, hasAfter, err := cursor("after")
	if err != nil {
		fail(w, err)
		return
	}
	around, hasAround, err := cursor("around")
	if err != nil {
		fail(w, err)
		return
	}
	if btoi(hasBefore)+btoi(hasAfter)+btoi(hasAround) > 1 {
		fail(w, invalid("before、after、around 只能用一个"))
		return
	}
	sess, ok, err := s.lookupSessionReadOnly(r.Context(), engine, r.PathValue("id"), q.Get("profile"), q.Get("source"))
	if err == nil && !ok && q.Get("external") == "1" {
		sess, ok, err = s.lookupExternalSessionReadOnly(engine, r.PathValue("id"), q.Get("profile"), q.Get("source"))
	}
	if err != nil {
		fail(w, err)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("没有这个会话"))
		return
	}
	context := newSessionScope(ws).context(sess.CWD)
	if context == "" && q.Get("external") != "1" {
		writeError(w, http.StatusNotFound, errors.New("这个会话的工作目录不在当前工作区"))
		return
	}
	var page sessions.Page
	switch {
	case hasAfter:
		page, err = sessions.ReadPageAfter(r.Context(), sess.Engine, sess.Transcript, after, sessions.PageMessages)
	case hasAround:
		page, err = sessions.ReadPageAround(r.Context(), sess.Engine, sess.Transcript, around)
	default:
		page, err = sessions.ReadPage(r.Context(), sess.Engine, sess.Transcript, before, sessions.PageMessages)
	}
	if errors.Is(err, sessions.ErrBadCursor) {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	entries, steps := page.Entries()
	newest, err := newestRunsBySession()
	if err != nil {
		fail(w, err)
		return
	}
	key := sessionHomeKey(sess.Engine, sess.ID, sess.Home)
	run, hasRun := newest[key]
	profiles, err := providers.SnapshotProfiles()
	if err != nil {
		fail(w, err)
		return
	}
	var worker sessionWorker
	if sessionTitleNeedsWorker(sess, run, hasRun) {
		worker = sessionWorkers()[key]
	}
	view := sessionPageView{
		Source: sessions.SessionSource(sess),
		Engine: sess.Engine, ID: sess.ID, Title: displaySessionTitle(sess, run, hasRun, worker, s.projectNameForWorkspace(ws)), CWD: sess.CWD, Context: context,
		Kind: sess.Kind, Updated: sess.Updated,
		Items: process(model.Agent{Entries: entries, Steps: steps}, ""),
		Start: page.Start, End: page.End, Older: page.Start > 0, Newer: page.End < page.Size, Skipped: page.Skipped,
	}
	view.Profile, view.ProfileMissing = originProfile(profiles, sess.Engine, sess.Home, run, hasRun)
	writeJSON(w, http.StatusOK, view)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
