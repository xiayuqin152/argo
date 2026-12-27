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
	"loom/internal/sessions"
	"loom/internal/workspace"
)

// Compare physical directories on both sides. The context keeps the saved
// spelling so a linked root can still be selected by the client.
type sessionScope struct {
	roots []scopeRoot
}

type scopeRoot struct{ path, spelling string }

func newSessionScope(ws workspace.Workspace) sessionScope {
	var sc sessionScope
	for _, root := range ws.Roots {
		sc.roots = append(sc.roots, scopeRoot{path: root.Path, spelling: providers.SessionDir(root.Path)})
	}
	return sc
}

// context is "root:<saved root>" for the deepest root containing cwd, or "".
func (sc sessionScope) context(cwd string) string {
	key, _ := sc.resolve(cwd)
	return key
}

// Pass the same physical directory on to workspace validation. Cleaning
// the recorded spelling first can change the target of a link followed by ..
func (sc sessionScope) resolve(cwd string) (key, dir string) {
	dir = providers.SessionDir(cwd)
	if dir == "" {
		return "", ""
	}
	best := scopeRoot{}
	for _, r := range sc.roots {
		if workspace.Within(dir, r.spelling) && len(r.spelling) > len(best.spelling) {
			best = r
		}
	}
	if best.path == "" {
		return "", ""
	}
	return "root:" + best.path, dir
}

func sessionWithin(cwd, path string) bool {
	cwd, path = providers.SessionDir(cwd), providers.SessionDir(path)
	return cwd != "" && path != "" && workspace.Within(cwd, path)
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
	id, profile, source := r.PathValue("id"), q.Get("profile"), q.Get("source")
	external := q.Get("external") == "1"
	var sess sessions.Session
	var ok bool
	if external {
		sess, _, ok, err = s.lookupExternalSessionReadOnly(engine, id, profile, source)
	} else {
		sess, ok, err = s.lookupSessionReadOnly(r.Context(), engine, id, profile, source)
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
	if context == "" && !external {
		writeError(w, http.StatusNotFound, errors.New("这个会话的工作目录不在当前工作区"))
		return
	}
	var page sessions.Page
	switch {
	case hasAfter:
		page, err = sess.ReadPageAfter(r.Context(), after, sessions.PageMessages)
	case hasAround:
		page, err = sess.ReadPageAround(r.Context(), around)
	default:
		page, err = sess.ReadPage(r.Context(), before, sessions.PageMessages)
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
