// Session library API (docs/api.md v1.22 item 7): list native Claude/Codex
// conversations, then resume or fork one in the context its cwd belongs to.
// A fork onto another CLI (or mode handoff) starts that CLI with a handoff
// text made from the session's transcript (FT34-01).
package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"loom/internal/agent/handoff"
	"loom/internal/agent/ledger"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/hostres"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/sessions"
	"loom/internal/workspace"
	"loom/internal/worktreesetup"
)

// WarmSessions brings the history index up to date in the background, so
// the first open of the library does not wait for the initial read of every
// native record (seconds to minutes on a machine with gigabytes of them).
func (s *Server) WarmSessions() {
	s.goBG(func() {
		s.addProfileHomes()
		if err := s.sessions.Warm(s.ctx); err != nil && s.ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "argo: session index: %v\n", err)
		}
	})
}

// A profile can be imported or edited after the history library warms up.
// Only an override without an engine needs the cached CLI catalog. Neither
// read starts discovery, even when a launch has not run yet.
func sessionHomeProfiles() []model.Profile {
	profiles, err := providers.ConfiguredProfiles()
	if err != nil {
		// An unreadable config cannot authorize an old profile's home.
		return nil
	}
	if slices.ContainsFunc(profiles, func(p model.Profile) bool { return p.NativeHome != "" && p.Engine == "" }) {
		if resolved, err := providers.SnapshotProfiles(); err == nil {
			profiles = resolved
		}
	}
	return profiles
}

func (s *Server) addProfileHomes() sessions.HomeSet {
	return s.sessions.SetProfileHomes(sessionHomeProfiles(), s.loginEnvSnapshot())
}

type sessionView struct {
	sessions.Session
	Source  string `json:"source"`
	Context string `json:"context"`
	// Profile is the CLI the session belongs to (originProfile); "" means
	// the user has to pick one before resuming or forking.
	Profile string `json:"profile,omitempty"`
	// ProfileMissing names the recorded CLI when it is no longer configured.
	ProfileMissing string `json:"profileMissing,omitempty"`
	// WS is the workspace the session belongs to; with all=1 (WF-20) it may
	// be another one than the one asked for, named by WSName.
	WS     string `json:"ws"`
	WSName string `json:"wsName,omitempty"`
	// The newest Loom run of this session, when it has ended (UD-02): its
	// end reason (empty when none was recorded; ptyd_lost while it runs under
	// another ptyd) and exit code.
	Run       string              `json:"run,omitempty"`
	EndReason string              `json:"endReason,omitempty"`
	ExitCode  *int                `json:"exitCode,omitempty"`
	EndMemory *hostres.MemoryView `json:"endMemory,omitempty"` // FT47-04
	Ended     time.Time           `json:"ended,omitzero"`
	// Worker is the name of the Argo background task that ran this session
	// (FT90-01): the row reads 「worker · <name>」.
	Worker string `json:"worker,omitempty"`
}

// sessionWorker is the newest background task on a native session: its name
// and, for a task started with --worktree, that checkout.
type sessionWorker struct{ name, worktree string }

// sessionWorkers maps native session identity to its sessionWorker. A
// damaged task record only loses its own label (lenient read).
func sessionWorkers() map[string]sessionWorker {
	refs, _ := providers.ListSessionTaskRefsReadOnly()
	return sessionWorkersFromRefs(refs, &canonicalHomes{})
}

func sessionWorkersFromRefs(refs []providers.SessionTaskRef, homes *canonicalHomes) map[string]sessionWorker {
	out := map[string]sessionWorker{}
	type roundKey struct {
		created time.Time
		id      string
	}
	best := map[string]roundKey{}
	defaultHomes := map[string]string{}
	for _, r := range refs {
		if r.SessionID == "" {
			continue
		}
		home := r.NativeHome
		if home == "" {
			var ok bool
			if home, ok = defaultHomes[r.Engine]; !ok {
				home = providers.NativeHome(model.Manifest{Profile: model.Profile{Engine: r.Engine}})
				defaultHomes[r.Engine] = home
			}
		}
		// An unnamed task still participates in live-session matching.
		key := homes.key(r.Engine, r.SessionID, home)
		if r.Name == "" {
			continue
		}
		if prev, seen := best[key]; !seen || providers.CompareTaskRounds(r.Created, r.ID, prev.created, prev.id) > 0 {
			best[key] = roundKey{created: r.Created, id: r.ID}
			out[key] = sessionWorker{name: r.Name, worktree: r.WorktreePath}
		}
	}
	return out
}

// programTitlePrefix names the checkout a program's session ran in: the
// task's worktree, else the last segment of its cwd; "" when there is none.
func programTitlePrefix(cwd, worktree string) string {
	dir := worktree
	if dir == "" {
		dir = cwd
	}
	if name := filepath.Base(dir); dir != "" && name != "." && name != string(filepath.Separator) {
		return name
	}
	return ""
}

// sessionRuns is the newest Loom run of every native session and, for those
// that ended (or are lost), how (by run id).
type sessionRuns struct {
	newest map[string]model.Manifest
	ended  map[string]runEnd
	err    error
}

type runEnd struct {
	reason string
	at     time.Time
	code   *int
	memory *model.EndMemory
}

// readSessionRuns reads the run store and, when includeEnd is true, the newest
// runs' launch runtime and end-note records side by side.
func readSessionRuns(includeEnd bool) sessionRuns {
	newest, err := newestRunsBySession()
	if err != nil {
		return sessionRuns{err: err}
	}
	out := sessionRuns{newest: newest}
	if !includeEnd {
		return out
	}
	runs := make([]model.Manifest, 0, len(newest))
	for _, m := range newest {
		runs = append(runs, m)
	}
	records := store.ReadLaunchRuntimes(runs)
	out.ended = map[string]runEnd{}
	for i, rt := range records {
		var note model.EndNote
		if rt.EndTime().IsZero() && rt.LaunchID != "" {
			// Still running: only serve's note can say it is lost.
			var err error
			if note, err = store.ReadEndNote(runs[i]); err != nil {
				return sessionRuns{err: err}
			}
		}
		if reason, at := rt.End(note); !at.IsZero() {
			out.ended[runs[i].ID] = runEnd{reason, at, rt.ExitCode, rt.EndMemory}
		}
	}
	return out
}

// listSessions is GET /api/sessions?ws=&q=&all=. Sessions whose cwd is
// outside the workspace are not part of that workspace's history. all=1
// (WF-20 「全部工作区」) adds the sessions of every other workspace, each
// with the first workspace (in list order) that contains its cwd; sessions
// in no workspace stay out.
func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	rows, _, err := s.sessionViewRows(r.Context(), ws, []workspace.Workspace{ws}, q.Get("all") == "1", q.Get("q"), true)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if err := writeSessionViews(w, rows); err != nil {
		log.Printf("write response: %v", err)
	}
}

// The legacy list is unpaged. Encode one row at a time and batch writes so
// neither the projected rows nor the JSON buffer grow with the whole list.
func writeSessionViews(w io.Writer, rows iter.Seq[sessionView]) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	buf.WriteByte('[')
	first := true
	var row sessionView
	for row = range rows {
		if !first {
			buf.WriteByte(',')
		}
		first = false
		if err := enc.Encode(&row); err != nil {
			return err
		}
		buf.Truncate(buf.Len() - 1) // Keep the encoder's newline only after the array.
		if buf.Len() >= 32<<10 {
			if _, err := buf.WriteTo(w); err != nil {
				return err
			}
		}
	}
	buf.WriteString("]\n")
	_, err := buf.WriteTo(w)
	return err
}

// liveSessionSet indexes native sessions that are actively running right now
// (externally, in an Argo managed terminal/task, or in an unmanaged terminal).
// Entries are scoped by (engine, id, canonicalHome); an empty home acts as a
// wildcard only when the live process's home could not be resolved.
type liveSessionSet struct {
	byHome   map[string]struct{}
	anyHome  map[string]struct{}
	wildcard map[string]struct{}
	canon    canonicalHomes
}

func (l *liveSessionSet) add(engine, id, home string) {
	if engine == "" || id == "" {
		return
	}
	base := sessionTitleKey(engine, id)
	if home == "" {
		if l.wildcard == nil {
			l.wildcard = map[string]struct{}{}
		}
		l.wildcard[base] = struct{}{}
		return
	}
	if l.byHome == nil {
		l.byHome = map[string]struct{}{}
	}
	if l.anyHome == nil {
		l.anyHome = map[string]struct{}{}
	}
	l.byHome[base+"\x00"+l.canon.get(home)] = struct{}{}
	l.anyHome[base] = struct{}{}
}

func (l *liveSessionSet) has(sess sessions.Session) bool {
	if l == nil || sess.Engine == "" || sess.ID == "" {
		return false
	}
	base := sessionTitleKey(sess.Engine, sess.ID)
	if _, ok := l.wildcard[base]; ok {
		return true
	}
	if sess.Home == "" {
		_, ok := l.anyHome[base]
		return ok
	}
	if len(l.byHome) == 0 {
		return false
	}
	_, ok := l.byHome[base+"\x00"+l.canon.get(sess.Home)]
	return ok
}

// liveSessionSet gathers all live native sessions from process evidence, active
// or queued background tasks, and read-only ptyd terminals (managed manifests
// and cached unmanaged terminal observations). It never spawns ptyd or mutates
// persisted state.
func (s *Server) liveSessionSet() *liveSessionSet {
	refs, _ := providers.ListSessionTaskRefsReadOnly()
	return s.liveSessionSetWithRefs(refs, canonicalHomes{})
}

func (s *Server) liveSessionSetWithRefs(refs []providers.SessionTaskRef, homes canonicalHomes) *liveSessionSet {
	set := &liveSessionSet{canon: homes}

	// 1. Live CLI processes (Claude registries + /proc agent trees).
	if s.sessions != nil {
		for _, ls := range s.sessions.LiveSessions() {
			set.add(ls.Engine, ls.ID, ls.Home)
		}
	}

	// 2. Active or queued Argo background tasks (read-only).
	defaultHomes := map[string]string{}
	defaultHome := func(engine string) string {
		if h, ok := defaultHomes[engine]; ok {
			return h
		}
		h := providers.NativeHome(model.Manifest{Profile: model.Profile{Engine: engine}})
		defaultHomes[engine] = h
		return h
	}
	for _, r := range refs {
		if r.Ended || r.SessionID == "" || r.Engine == "" {
			continue
		}
		home := r.NativeHome
		if home == "" {
			home = defaultHome(r.Engine)
		}
		set.add(r.Engine, r.SessionID, home)
	}

	// 3. Alive ptyd terminals (read-only, never spawning ptyd): managed
	// manifests and cached unmanaged terminal observations.
	if s.PTY != nil && s.PTY.Socket != "" {
		list, err := (&ptyd.Client{Socket: s.PTY.Socket}).List()
		if err == nil {
			for _, info := range list {
				if !info.Alive {
					continue
				}
				if meta := agentOf(info); meta != nil && meta.Run != "" {
					var m model.Manifest
					var found bool
					if s.agents != nil {
						s.agents.mu.Lock()
						e := s.agents.runs[meta.Run]
						s.agents.mu.Unlock()
						if e != nil {
							e.mu.Lock()
							m = e.manifest
							e.mu.Unlock()
							found = true
						}
					}
					if !found {
						if loaded, _, err := store.ManifestReadOnlyLimited(meta.Run, 1<<20); err == nil {
							m = loaded
							found = true
						}
					}
					if found && m.Profile.Engine != "" {
						for _, b := range providers.RunSessionBindings(m) {
							set.add(m.Profile.Engine, b.SessionID, providers.RunSessionHomeFor(m, b))
						}
					}
					continue
				}
				s.terminalObservations.mu.Lock()
				o := s.terminalObservations.terms[info.ID]
				s.terminalObservations.mu.Unlock()
				if o == nil {
					continue
				}
				o.mu.Lock()
				ok := o.sessionOK && o.sessionPID == info.PID
				ms := o.session
				o.mu.Unlock()
				if !ok || ms.Engine == "" || ms.ID == "" {
					continue
				}
				if ms.ProcessStart != "" && ms.PID > 0 && providers.ProcessStart(ms.PID) != ms.ProcessStart {
					continue
				}
				set.add(ms.Engine, ms.ID, providers.TranscriptHome(ms.Engine, ms.Transcript))
			}
		}
	}

	return set
}

// sessionViews are the history rows of the native sessions whose cwd is in
// one of scopes (ws first), matching q in the displayed title or the first
// prompt; used by the composer's @ sessions (FT177-01) without end metadata.
func (s *Server) sessionViews(ctx context.Context, ws workspace.Workspace, scopes []workspace.Workspace, q string) ([]sessionView, error) {
	out, _, err := s.sessionViewsWithList(ctx, ws, scopes, false, q, false)
	return out, err
}

func (s *Server) sessionViewsWithList(ctx context.Context, ws workspace.Workspace, scopes []workspace.Workspace, allWorkspaces bool, q string, includeEnd bool) ([]sessionView, []sessions.Session, error) {
	rows, list, err := s.sessionViewRows(ctx, ws, scopes, allWorkspaces, q, includeEnd)
	if err != nil {
		return nil, nil, err
	}
	return slices.AppendSeq([]sessionView{}, rows), list, nil
}

// Resolve the index, runs and profiles before sending a successful response.
// Completion callers also need the unscoped list for source disambiguation.
func (s *Server) sessionViewRows(ctx context.Context, ws workspace.Workspace, scopes []workspace.Workspace, allWorkspaces bool, q string, includeEnd bool) (iter.Seq[sessionView], []sessions.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var vaultIdx *vaultIndex
	var wsSharedRoots map[string]string
	if allWorkspaces {
		var err error
		vaultIdx, err = s.vaultDecorator().index()
		if err != nil {
			return nil, nil, err
		}
		// all=1 puts the current workspace ws ahead of Store.List order so a
		// root shared with an earlier workspace attributes to ws. Only record
		// spellings where idx.roots chose a different workspace.
		for _, root := range ws.Roots {
			for _, spelling := range paths.Spellings(filepath.Clean(root.Path)) {
				key := filepath.Clean(spelling)
				if entry, ok := vaultIdx.roots[key]; ok && entry.ws.ID != ws.ID {
					if wsSharedRoots == nil {
						wsSharedRoots = map[string]string{}
					}
					if _, exists := wsSharedRoots[key]; !exists {
						wsSharedRoots[key] = "root:" + root.Path
					}
				}
			}
		}
	}
	localNames := map[string]vaultNames{}
	namesFor := func(w workspace.Workspace) vaultNames {
		if vaultIdx != nil {
			if names, ok := vaultIdx.names[w.ID]; ok {
				return names
			}
		}
		if names, ok := localNames[w.ID]; ok {
			return names
		}
		names := s.vaultNames(w)
		localNames[w.ID] = names
		return names
	}
	homeSet := s.addProfileHomes()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	// The Loom runs (manual titles, and how each session last ended when
	// includeEnd is set) are read while the native index answers, so they add
	// no time to the listing.
	type workersResult struct {
		workers map[string]sessionWorker
		refs    []providers.SessionTaskRef
		homes   canonicalHomes
	}
	runsDone := make(chan sessionRuns, 1)
	go func() { runsDone <- readSessionRuns(includeEnd) }()
	workersDone := make(chan workersResult, 1)
	go func() {
		refs, _ := providers.ListSessionTaskRefsReadOnly()
		result := workersResult{refs: refs}
		result.workers = sessionWorkersFromRefs(refs, &result.homes)
		workersDone <- result
	}()
	var list []sessions.Session
	var err error
	if includeEnd {
		list, err = s.sessions.List(ctx, "")
	} else {
		list, err = s.sessions.SnapshotAfterRefresh(ctx, s.ctx, firstLoadWait)
		if homeSet.Changed {
			list = homeSet.Filter(list)
		}
		list = slices.DeleteFunc(list, func(v sessions.Session) bool {
			return v.Empty && v.NativeTitle == ""
		})
	}
	if err != nil {
		return nil, nil, err
	}
	var runs sessionRuns
	select {
	case runs = <-runsDone:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	if runs.err != nil {
		return nil, nil, runs.err
	}
	var wt workersResult
	select {
	case wt = <-workersDone:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	workers := wt.workers
	q = strings.ToLower(strings.TrimSpace(q))
	newest := runs.newest
	profiles, err := providers.Profiles()
	if err != nil {
		return nil, nil, err
	}
	homes := wt.homes
	originMatcher := newOriginProfileMatcher(profiles, &homes)
	var spelled []vaultScope
	if vaultIdx == nil {
		spelled = vaultScopes(scopes)
	}
	ownerOf := cachedVaultOwner(func(cwd string) (workspace.Workspace, string) {
		if vaultIdx == nil {
			return vaultOwner(cwd, spelled)
		}
		owner, context, matchedDir := vaultIdx.ownerMatchedDir(cwd)
		if wsCtx, shared := wsSharedRoots[matchedDir]; shared {
			return ws, wsCtx
		}
		return owner, context
	})
	// A slow reader may outlive a change of home or cwd symlink. Pin
	// both before the first write without materializing the response.
	if includeEnd {
		for i := range list {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			homes.get(list[i].Home)
			ownerOf(list[i].CWD)
		}
	}
	return func(yield func(sessionView) bool) {
		var live *liveSessionSet
		for _, sess := range list {
			owner, context := ownerOf(sess.CWD)
			if context == "" {
				continue
			}
			// A background task on the session only names it: whether a person
			// typed into it is the transcript's to say (BG120-01).
			var run model.Manifest
			var hasRun bool
			var worker sessionWorker
			if len(newest) != 0 || len(workers) != 0 {
				homeKey := homes.key(sess.Engine, sess.ID, sess.Home)
				run, hasRun = newest[homeKey]
				worker = workers[homeKey]
			}
			names := namesFor(owner)
			sess.Title = displaySessionTitle(sess, run, hasRun, worker, names.project)
			// Search the displayed title (including a manual name) and the first
			// prompt, not only the native source title.
			if q != "" && !strings.Contains(strings.ToLower(sess.Title), q) && !strings.Contains(strings.ToLower(sess.FirstPrompt), q) {
				continue
			}
			v := sessionView{Session: sess, Source: sessions.SessionSource(sess), Context: context, WS: owner.ID, Worker: worker.name}
			if owner.ID != ws.ID {
				v.WSName = names.workspace
			}
			if includeEnd {
				if end, ok := runs.ended[run.ID]; hasRun && ok {
					suppress := false
					if end.reason != model.EndPTYDLost {
						if live == nil {
							live = s.liveSessionSetWithRefs(wt.refs, homes)
						}
						suppress = live.has(sess)
					}
					if !suppress {
						v.Run, v.EndReason, v.ExitCode, v.EndMemory, v.Ended = run.ID, end.reason, end.code, hostres.View(end.memory), end.at
					}
				}
			}
			v.Profile, v.ProfileMissing = originMatcher.match(sess.Engine, sess.Home, run, hasRun)
			if !yield(v) {
				return
			}
		}
	}, list, nil
}

// sessionTitleNeedsWorker reports whether displaySessionTitle consults worker
// metadata (only headless sessions falling back to an automatic title).
func sessionTitleNeedsWorker(sess sessions.Session, run model.Manifest, hasRun bool) bool {
	if hasRun && strings.TrimSpace(run.Title) != "" {
		return false
	}
	if sess.CustomTitle != "" || sess.NativeTitle != "" {
		return false
	}
	return sess.Kind == sessions.KindHeadless
}

// displaySessionTitle is a history row's title (also the read-only page's).
// A user's manual rename belongs to the native session, not to one launch:
// the row keeps it after the run stops or is resumed. Only sessions without
// a native name or manual override use the first-prompt automatic form.
func displaySessionTitle(sess sessions.Session, run model.Manifest, hasRun bool, worker sessionWorker, project string) string {
	if title := strings.TrimSpace(run.Title); hasRun && title != "" {
		return title
	}
	if sess.CustomTitle != "" {
		// A /rename typed in the CLI is the user's own name.
		return sess.CustomTitle
	}
	if sess.NativeTitle != "" {
		return sess.NativeTitle
	}
	// A first-prompt fallback uses the same automatic form as a live Agent;
	// the date is the record's creation day, not the resume day. A
	// task's name is the row's 「worker · 名字」 mark, not its title (FT90-01).
	title := model.FormatAutoTitle(sess.Title, sess.Created, project, time.Local)
	if prefix := programTitlePrefix(sess.CWD, worker.worktree); sess.Kind == sessions.KindHeadless && sess.NativeTitle == "" && prefix != "" {
		// Dispatched prompts open alike (FT90-01): the worktree tells two
		// programs' sessions apart before the prompt does.
		title = prefix + " · " + title
	}
	return title
}

// previousRunOfSession finds the newest currently bound run for history
// metadata and profile selection. Resume inheritance uses providers.ResolveResume,
// whose scoped identity preserves a trusted launch session after its binding moves.
func previousRunOfSession(sess sessions.Session) (model.Manifest, bool, error) {
	newest, err := newestRunsBySession()
	if err != nil {
		return model.Manifest{}, false, err
	}
	m, found := newest[sessionHomeKey(sess.Engine, sess.ID, sess.Home)]
	return m, found, nil
}

// canonicalHomeFn resolves native home symlinks; replaceable in tests to assert
// O(distinct homes) memoization across large session listings.
var canonicalHomeFn = providers.SessionDir

// canonicalHomes memoizes the physical directory for the lifetime of a single
// HTTP request so O(N) session loops run EvalSymlinks once per distinct home.
type canonicalHomes struct {
	m map[string]string
}

func (c *canonicalHomes) get(home string) string {
	if home == "" {
		return ""
	}
	if c.m == nil {
		c.m = map[string]string{}
	}
	if v, ok := c.m[home]; ok {
		return v
	}
	v := canonicalHomeFn(home)
	c.m[home] = v
	return v
}

func (c *canonicalHomes) key(engine, sessionID, home string) string {
	return sessionTitleKey(engine, sessionID) + "\x00" + c.get(home)
}

type profileHomeEntry struct {
	name      string
	canonHome string
}

// originProfileMatcher pre-canonicalizes each profile's NativeHome once per
// request so originProfile matching over thousands of rows runs zero repeated
// EvalSymlinks calls.
type originProfileMatcher struct {
	homes    *canonicalHomes
	byEngine map[string][]profileHomeEntry
}

func newOriginProfileMatcher(profiles []model.Profile, homes *canonicalHomes) originProfileMatcher {
	if homes == nil {
		homes = &canonicalHomes{}
	}
	byEngine := make(map[string][]profileHomeEntry, 2)
	for _, p := range profiles {
		canon := ""
		if p.NativeHome != "" {
			canon = homes.get(p.NativeHome)
		}
		byEngine[p.Engine] = append(byEngine[p.Engine], profileHomeEntry{name: p.Name, canonHome: canon})
	}
	return originProfileMatcher{homes: homes, byEngine: byEngine}
}

func (m originProfileMatcher) match(engine, home string, run model.Manifest, hasRun bool) (name, missing string) {
	entries := m.byEngine[engine]
	if hasRun && run.Profile.Engine == engine {
		for _, p := range entries {
			if p.name == run.Profile.Name {
				return p.name, ""
			}
		}
		return "", run.Profile.Name
	}
	if len(entries) == 1 {
		return entries[0].name, ""
	}
	ch := m.homes.get(home)
	matches := 0
	for _, p := range entries {
		if ch != "" && p.canonHome == ch {
			name = p.name
			matches++
		}
	}
	if matches == 1 {
		return name, ""
	}
	return "", ""
}

func sessionTitleKey(engine, sessionID string) string {
	return engine + "\x00" + sessionID
}

func sessionHomeKey(engine, sessionID, home string) string {
	return sessionTitleKey(engine, sessionID) + "\x00" + canonicalHomeFn(home)
}

// newestRunsBySession maps native session identity to the newest Loom run
// on it: its manual title wins in the history (an explicit clear included,
// so an older manual name is not resurrected), and its record says how the
// session last ended. No native transcript is written. A run whose record
// cannot be read is left out (D68); observation does not migrate manifests or
// publish health state. Only the store itself failing fails history and resume.
var newestRunsCache = struct {
	mu       sync.Mutex
	root     string
	modNano  int64
	writeGen uint64
	at       time.Time
	runs     map[string]model.Manifest
}{}

func invalidateNewestRunsCache() {
	newestRunsCache.mu.Lock()
	newestRunsCache.runs = nil
	newestRunsCache.mu.Unlock()
}

func newestRunsBySessionCached() (map[string]model.Manifest, error) {
	root, rerr := store.Root()
	if rerr == nil {
		if info, serr := os.Stat(root); serr == nil {
			modNano := info.ModTime().UnixNano()
			writeGen := store.WriteGeneration()
			now := time.Now()
			newestRunsCache.mu.Lock()
			if newestRunsCache.runs != nil && newestRunsCache.root == root && newestRunsCache.modNano == modNano && newestRunsCache.writeGen == writeGen && now.Sub(newestRunsCache.at) < time.Second {
				cached := newestRunsCache.runs
				newestRunsCache.mu.Unlock()
				return cached, nil
			}
			newestRunsCache.mu.Unlock()
			built, err := newestRunsBySession()
			if err != nil {
				return nil, err
			}
			newestRunsCache.mu.Lock()
			newestRunsCache.root = root
			newestRunsCache.modNano = modNano
			newestRunsCache.writeGen = writeGen
			newestRunsCache.at = time.Now()
			newestRunsCache.runs = built
			newestRunsCache.mu.Unlock()
			return built, nil
		}
	}
	return newestRunsBySession()
}

func newestRunsBySession() (map[string]model.Manifest, error) {
	runs, _, err := store.ListReadOnly()
	if err != nil {
		return nil, err
	}
	return newestRunsBySessionFrom(runs), nil
}

func newestRunsBySessionFrom(runs []model.Manifest) map[string]model.Manifest {
	out := map[string]model.Manifest{}
	var homes canonicalHomes
	for _, m := range runs { // newest first
		if m.Profile.Engine == "" {
			continue
		}
		// The run's current session: it follows /clear and /resume, and Codex
		// discovers its native id through the run's binding file.
		b := providers.BindExplicit(m)
		if b.SessionID == "" {
			continue
		}
		key := homes.key(m.Profile.Engine, b.SessionID, providers.RunSessionHomeFor(m, b))
		if _, seen := out[key]; seen {
			continue
		}
		out[key] = m
	}
	return out
}

// originProfile is the CLI a native session belongs to, so a resume or fork
// from the history library starts the same wrapper CLI instead of the
// official claude/codex. The evidence, in order: the profile
// recorded by the newest Loom run of the session; the one profile of the
// engine that declares the session's native home; the only profile of the
// engine. name is "" when none of these decides it — the caller asks the
// user instead of guessing. missing names a recorded profile that is no
// longer configured.
func originProfile(profiles []model.Profile, engine, home string, run model.Manifest, hasRun bool) (name, missing string) {
	return newOriginProfileMatcher(profiles, nil).match(engine, home, run, hasRun)
}

// workspaceLabel names a workspace the way the sidebar does: project /
// workspace, or just one of them when the other is empty or the same.
func workspaceLabel(project, name string) string {
	switch {
	case project == "" || project == name:
		return name
	case name == "":
		return project
	}
	return project + " / " + name
}

// projectNameForWorkspace resolves the explicit project name for title
// cleanup. A workspace without a project yields "".
func (s *Server) projectNameForWorkspace(ws workspace.Workspace) string {
	if s.WS == nil || ws.ProjectID == "" {
		return ""
	}
	p, err := s.WS.GetProjectReadOnly(ws.ProjectID)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(p.Name)
}

type sessionAction struct {
	AwaitViewer bool   `json:"awaitViewer,omitempty"`
	WS          string `json:"ws"`
	Engine      string `json:"engine"`
	Source      string `json:"source,omitempty"`
	Profile     string `json:"profile"`
	// AutoProfile is a history caller's candidate, not an explicit override.
	// A scoped saved launch takes priority; only an untrusted/default resume
	// without one may use this candidate from the current configuration.
	AutoProfile string `json:"autoProfile,omitempty"`
	Context     string `json:"context"`
	Cols        int    `json:"cols"`
	Rows        int    `json:"rows"`
	NewTab      bool   `json:"newTab"`
	// Resume only: nil inherits the trusted source title; an explicit empty
	// title clears that manual override, as renameAgent does.
	Title *string `json:"title,omitempty"`
	// Leader starts the resumed/forked session in team-orchestration mode.
	// Omitted stays an ordinary agent: a native session is not upgraded just
	// because it is resumed.
	Leader       bool                     `json:"leader"`
	CodexContext model.CodexContextUpdate `json:"codexContext,omitzero"`
	// Fork only: native (same engine, the default) or handoff (also the
	// mode of a profile of another engine), the first instruction, and the
	// preview's choices (FT34-03).
	Mode     string          `json:"mode"`
	Prompt   string          `json:"prompt"`
	Readonly bool            `json:"readonly"`
	Handoff  handoff.Options `json:"handoff"`
}

// resumeSession is POST /api/sessions/{id}/resume: start the same native
// session again in its context, with Loom's observer attached (Claude) and
// the native records still the source of its state.
func (s *Server) resumeSession(w http.ResponseWriter, r *http.Request) {
	s.launchSession(w, r, false)
}

// forkSession is POST /api/sessions/{id}/fork: start a distinct native
// session that inherits the source conversation (v1.20's native fork).
func (s *Server) forkSession(w http.ResponseWriter, r *http.Request) {
	s.launchSession(w, r, true)
}

// resumeCheck answers GET /api/sessions/{id}/resume-check (FT89-02): the
// composer of a fresh Agent recognised a pasted `claude --resume <id>` or
// `codex resume <id>`. Fresh: the Agent has no user message yet and no turn
// running (only then does the page offer anything, and close it unasked).
// Found: this host has the session. Refusal
// is what POST /api/sessions/{id}/resume would answer now (another
// workspace, another writer), with the Argo terminal holding it, if any.
type resumeCheck struct {
	Fresh    bool         `json:"fresh"`
	Found    bool         `json:"found"`
	Session  *sessionView `json:"session,omitempty"`
	Refusal  string       `json:"refusal,omitempty"`
	Terminal string       `json:"terminal,omitempty"`
}

func (s *Server) checkSessionResume(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("run") == "" {
		if q.Get("engine") != "claude" && q.Get("engine") != "codex" {
			fail(w, invalid("需要 engine=codex|claude，不支持的会话引擎 %q", q.Get("engine")))
			return
		}
		// History has no fresh Agent. Resolve its saved LD options through the
		// same trusted session/home/profile checks as the eventual resume.
		plan, refused := s.prepareSessionPreview(r.Context(), sessionAction{
			WS: q.Get("ws"), Engine: q.Get("engine"), Profile: q.Get("profile"), Source: q.Get("source"),
			AutoProfile: q.Get("autoProfile"),
			Context:     q.Get("context"), NewTab: q.Get("newTab") == "1",
		}, r.PathValue("id"))
		if refused != nil {
			refused.write(w)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Leader       bool                 `json:"leader"`
			CodexContext *model.CodexContext  `json:"codexContext"`
			Summary      sessionResumePreview `json:"summary"`
		}{plan.m.Leader, plan.m.CodexContext, plan.resumePreview()})
		return
	}
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	engine := q.Get("engine")
	if engine != "claude" && engine != "codex" {
		fail(w, invalid("不支持的会话引擎 %q", engine))
		return
	}
	terms, err := s.agentTerminals()
	if err != nil {
		fail(w, err)
		return
	}
	info, ok := terms[q.Get("run")]
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("没有这个 Agent"))
		return
	}
	v, err := s.agents.team(q.Get("run"), info.ID)
	if err != nil {
		fail(w, err)
		return
	}
	// A prompt the CLI took is a running turn (UserPromptSubmit) before the
	// transcript records it; either way the Agent is no longer empty. Only
	// claude/codex states come from hooks: an engine=other state follows
	// terminal output, which a CLI's start-up banner already makes "working".
	working := v.State == state.Working && v.Engine != "other"
	out := resumeCheck{Fresh: len(v.UserTurns) == 0 && !working}
	if !out.Fresh {
		writeJSON(w, http.StatusOK, out)
		return
	}
	sess, ok, err := s.lookupSession(r.Context(), engine, r.PathValue("id"), q.Get("profile"), q.Get("source"))
	if err != nil {
		fail(w, err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Found = true
	prev, hasRun, err := previousRunOfSession(sess)
	if err != nil {
		fail(w, err)
		return
	}
	worker := sessionWorkers()[sessionHomeKey(sess.Engine, sess.ID, sess.Home)]
	sess.Title = displaySessionTitle(sess, prev, hasRun, worker, s.projectNameForWorkspace(ws))
	// The same scope rule as POST …/resume (sessionIn): a root saved under
	// another spelling of its path (/home ↔ /real/home) still holds the session.
	context := newSessionScope(ws).context(sess.CWD)
	out.Session = &sessionView{Session: sess, Source: sessions.SessionSource(sess), Context: context, WS: ws.ID, Worker: worker.name}
	// The CLI the session belongs to, as the library row says (cli_gaps): a
	// resume without one is refused when it cannot be told.
	profiles, err := providers.Profiles()
	if err != nil {
		fail(w, err)
		return
	}
	out.Session.Profile, out.Session.ProfileMissing = originProfile(profiles, sess.Engine, sess.Home, prev, hasRun)
	if context == "" {
		out.Refusal = sessionOutsideWorkspace
		writeJSON(w, http.StatusOK, out)
		return
	}
	if out.Terminal, err = s.sessionHolder(sess); err != nil {
		if !errors.Is(err, providers.ErrTaskSessionBusy) {
			fail(w, err)
			return
		}
		out.Refusal = providers.SessionBusyMessage(err)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) launchSession(w http.ResponseWriter, r *http.Request, fork bool) {
	var body sessionAction
	if err := decode(r, maxForkPrompt+4096, &body); err != nil {
		fail(w, err)
		return
	}
	info, refused := s.startSession(r.Context(), body, r.PathValue("id"), fork)
	if refused != nil {
		refused.write(w)
		return
	}
	writeJSON(w, http.StatusOK, s.terminalView(info))
}

// sessionRefusal is why startSession did not launch: an HTTP status with its
// JSON body, or an error for fail.
type sessionRefusal struct {
	status int
	body   any
	err    error
	// busy: err is a session another holder runs (writeSessionBusy), with
	// the Argo terminal running it.
	busy         bool
	busyTerminal string
}

func (r *sessionRefusal) write(w http.ResponseWriter) {
	if r.busy {
		writeSessionBusy(w, r.err, r.busyTerminal)
		return
	}
	if r.err != nil {
		fail(w, r.err)
		return
	}
	writeJSON(w, r.status, r.body)
}

func refuseSession(status int, msg string) *sessionRefusal {
	return &sessionRefusal{status: status, body: map[string]string{"error": msg}}
}

// startSession resumes (or forks) native session id as a managed Agent: the
// one path of the session library's 「恢复」/「分叉」 and of FT81-01's
// hand-started CLI taken over in place.
func (s *Server) startSession(ctx context.Context, body sessionAction, id string, fork bool) (ptyd.Info, *sessionRefusal) {
	plan, refused := s.prepareSession(ctx, body, id, fork)
	if refused != nil {
		return ptyd.Info{}, refused
	}
	return s.launchPlan(plan)
}

// sessionPlan is a resume or fork checked as far as it can be without
// changing anything: the session, its workspace and context, the profile
// and its CLI, the earlier run it continues.
type sessionPlan struct {
	awaitViewer bool
	env         []string
	envNote     string
	sess        sessions.Session
	m           model.Manifest
	cli         string
	context     string
	carryLedger string // the earlier run whose ledger and conclusions the resumed run continues
	fork        bool
	cols, rows  int
	opening     queueItem      // a fork's handoff text and/or instruction
	adoptRecord takeoverRecord // original CLI's record, only for a takeover

	profileOrigin  string
	trustedRunID   string
	explicitSource bool
	crossWorkspace bool
	prevTitle      string
	titleExplicit  bool
}

// prepareSession checks a resume (or fork) of native session id: every
// refusal it can give comes before anything is created or typed (BG133-01:
// a takeover sends the CLI its exit command only after this passed).
func (s *Server) prepareSession(ctx context.Context, body sessionAction, id string, fork bool) (*sessionPlan, *sessionRefusal) {
	inputs, err := s.sessionLaunchInputs(ctx)
	if err != nil {
		return nil, &sessionRefusal{err: err}
	}
	return s.prepareSessionWith(ctx, body, id, fork, inputs)
}

func (s *Server) sessionLaunchInputs(ctx context.Context) (sessionPreparation, error) {
	if err := s.waitForLoginPath(ctx); err != nil {
		return sessionPreparation{}, err
	}
	env, note := s.agentBaseEnv()
	if err := ctx.Err(); err != nil {
		return sessionPreparation{}, err
	}
	profiles := sync.OnceValues(func() ([]model.Profile, error) { return providers.LaunchProfiles(ctx) })
	return sessionPreparation{
		env: env, envNote: note, profiles: profiles,
		lookup: func(ctx context.Context, engine, id, profile, source string) (sessions.Session, bool, error) {
			// An exact source can resume with its recorded command without
			// waiting for shell discovery or parsing a new global profile.
			if source != "" && profile == "" {
				s.sessions.SetProfileHomes(sessionHomeProfiles(), env)
				sess, ok, err := s.lookupSessionWithEnv(ctx, engine, id, "", source, env, findSnapshotProfile)
				if ok || err != nil && !errors.Is(err, sessions.ErrSourceChanged) {
					return sess, ok, err
				}
			}
			// Discovery may just have supplied a hidden alias's engine. Use
			// the same catalog for indexing, disambiguation and launch.
			list, err := profiles()
			if err != nil {
				return sessions.Session{}, false, err
			}
			s.sessions.SetProfileHomes(list, env)
			return s.lookupSessionWithEnv(ctx, engine, id, profile, source, env, func(name string) (model.Profile, error) {
				return findProfileIn(list, name)
			})
		},
		autonomy: func(p model.Profile, cwd, level string) (string, error) {
			return providers.LaunchAutonomy(p, cwd, level, env)
		},
		checkSource: s.checkNativeSessionSource,
		workspace:   s.workspaceOf, resume: providers.ResolveResume, runs: newestRunsBySession,
	}, nil
}

type sessionLookup func(context.Context, string, string, string, string) (sessions.Session, bool, error)
type sessionProfiles func() ([]model.Profile, error)

// Preview supplies readers of existing snapshots; launches retain their live
// readers. Source, trust, profile and permission decisions remain shared.
type sessionPreparation struct {
	envNote     string
	env         []string
	lookup      sessionLookup
	profiles    sessionProfiles
	autonomy    func(model.Profile, string, string) (string, error)
	checkSource func(sessions.Session) error
	workspace   func(string) (workspace.Workspace, error)
	resume      func(model.Manifest) (string, model.Manifest, error)
	runs        func() (map[string]model.Manifest, error)
}

func (s *Server) prepareSessionWith(ctx context.Context, body sessionAction, id string, fork bool, inputs sessionPreparation) (*sessionPlan, *sessionRefusal) {
	var title string
	if body.Title != nil {
		if fork {
			return nil, &sessionRefusal{err: invalid("分叉不支持 title")}
		}
		title = strings.TrimSpace(*body.Title)
		// Plain-terminal pins allow repeated spaces. Preserve that user text
		// when promoting it to an Agent title; controls and >200 runes refuse.
		if strings.IndexFunc(title, unicode.IsControl) >= 0 || len([]rune(title)) > 200 {
			return nil, &sessionRefusal{err: invalid("标题不能包含换行或控制字符，且不超过 200 字")}
		}
	}
	if len(body.Prompt) > maxForkPrompt {
		return nil, &sessionRefusal{err: invalid("指令太长（≤%d 字节）", maxForkPrompt)}
	}
	if err := body.Handoff.Check(); err != nil {
		return nil, &sessionRefusal{err: invalid("%s", err.Error())}
	}
	profile := body.Profile
	if fork && body.Mode == "handoff" {
		profile = ""
	}
	var at sessionPlace
	var refused *sessionRefusal
	if body.NewTab && !fork {
		var err error
		at.ws, err = inputs.workspace(body.WS)
		if err != nil {
			return nil, &sessionRefusal{err: err}
		}
		var ok bool
		at.sess, ok, err = inputs.lookup(ctx, body.Engine, id, profile, body.Source)
		if err != nil {
			return nil, &sessionRefusal{err: err}
		}
		if !ok {
			return nil, refuseSession(http.StatusNotFound, "没有这个会话")
		}
		if caller := cliCallerFrom(ctx); caller.Agent && !caller.Approved {
			if newSessionScope(at.ws).context(at.sess.CWD) == "" {
				return nil, refuseSession(http.StatusForbidden, "Agent 不能跨工作区恢复其他工作区的会话")
			}
		}
		if body.Context == "" {
			at.cwd, err = workspaceCWD(at.ws, "")
		} else {
			at.cwd, err = sessionContextCWD(at.ws, body.Context, at.ws.Path)
		}
		if err != nil {
			return nil, &sessionRefusal{err: err}
		}
		at.context = newSessionScope(at.ws).context(at.cwd)
	} else {
		at, refused = s.sessionIn(ctx, body.WS, body.Engine, id, profile, body.Source, inputs)
	}
	if refused != nil {
		return nil, refused
	}
	ws, sess, context, cwd := at.ws, at.sess, at.context, at.cwd
	if body.Context != "" {
		if err := validSessionContext(ws, body.Context, cwd); err != nil {
			return nil, &sessionRefusal{err: err}
		}
		context = body.Context
	}
	// Inspect recorded runs across workspaces (read-only) to preserve FT8-03
	// autonomy restrictions across workspace boundaries and prevent Agents from
	// hijacking another workspace's session even when roots overlap.
	hist, err := inspectSessionHistory(ctx, sess, body.WS)
	if err != nil {
		return nil, &sessionRefusal{err: err}
	}
	if caller := cliCallerFrom(ctx); caller.Agent && !(caller.Approved && body.NewTab && !fork) && hist.newestWorkspace != "" && hist.newestWorkspace != body.WS {
		msg := "Agent 不能跨工作区恢复其他工作区的会话"
		if fork {
			msg = "Agent 不能跨工作区分叉其他工作区的会话"
		}
		return nil, refuseSession(http.StatusForbidden, msg)
	}
	// Resolve the saved launch before choosing a profile. Only this scoped,
	// trusted predecessor can supply resume defaults; a matching native ID
	// alone must not restore another workspace or home's configuration.
	source := model.Manifest{
		ID: store.NewID(), Created: time.Now().UTC(), CWD: cwd,
		Profile: model.Profile{Engine: sess.Engine}, WorkspaceID: body.WS, NativeHome: sess.Home,
		RootSessionID: sess.ID, Transcript: sess.Transcript, Resume: true,
	}
	team, prev, err := inputs.resume(source)
	if err != nil {
		return nil, &sessionRefusal{err: err}
	}
	target, handoffFork, err := s.sessionTarget(body, sess, fork, prev, inputs)
	if err != nil {
		return nil, &sessionRefusal{err: err}
	}
	if !handoffFork {
		env := inputs.env
		if !fork && body.Profile == "" && prev.ID != "" && providers.IsNativeCommand(target) && target.NativeHome == "" {
			// A trusted saved native command can use its original home even
			// after a login environment change. Wrappers still inherit it.
			source.Profile = target
			env = providers.AgentHomeEnvironment(env, source)
		}
		if err := checkSessionHome(sess, target, env); err != nil {
			return nil, &sessionRefusal{err: err}
		}
		if err := inputs.checkSource(sess); err != nil {
			return nil, &sessionRefusal{err: err}
		}
	}
	cli, err := profileExecutable(target)
	if err != nil {
		return nil, &sessionRefusal{err: invalid("%s 未安装或不在 PATH 中", target.Command)}
	}
	awaitViewer, err := s.viewerIntent(target.Engine, body.AwaitViewer)
	if err != nil {
		return nil, &sessionRefusal{err: err}
	}
	p := &sessionPlan{env: inputs.env, envNote: inputs.envNote, awaitViewer: awaitViewer, sess: sess, cli: cli, context: context, fork: fork, cols: body.Cols, rows: body.Rows, crossWorkspace: hist.hasForeignWS}
	if !fork {
		p.explicitSource = body.Source != ""
		p.trustedRunID = prev.ID
		p.profileOrigin = "current-profile"
		if body.Profile != "" {
			p.profileOrigin = "explicit-current-profile"
		} else if prev.ID != "" {
			p.profileOrigin = "saved-launch"
		}
	}
	p.m = model.Manifest{
		Version: 1, ID: source.ID, Created: source.Created, CWD: cwd,
		Profile: target, WorkspaceID: body.WS, NativeHome: sess.Home, LaunchID: store.UUID(),
		Leader: body.Leader,
	}
	var text string
	if handoffFork {
		// FT34-01: another CLI (or mode handoff) starts a new session of its
		// own with a handoff text made from the source transcript.
		if p.m, err = handoffManifest(target, cwd, body.WS, body.Leader, inputs.env); err != nil {
			return nil, &sessionRefusal{err: err}
		}
		p.m.LaunchID = store.UUID()
		source, err := s.sessionHandoff(ctx, sess, cwd, ws)
		if err != nil {
			return nil, &sessionRefusal{err: err}
		}
		if err := body.Handoff.CheckSource(source); err != nil {
			return nil, &sessionRefusal{err: invalid("%s", err.Error())}
		}
		text = handoff.BuildWith(source, body.Handoff)
	}
	// All inheritance uses the same trusted source as the profile and team,
	// including the original launch identity after /clear or /new.
	ok := prev.ID != ""
	if ok {
		p.m.Notify = prev.Notify
		if !fork {
			p.prevTitle = strings.TrimSpace(prev.Title)
			p.m.Title = p.prevTitle
			// WF-21: a Lead's session resumes as the Lead, with its ledger.
			p.m.Leader = p.m.Leader || prev.Leader
			p.m.CodexContext = prev.CodexContext
			p.m.LeadPromptHash = prev.LeadPromptHash
			p.m.LeadPrompt = prev.LeadPrompt
			p.carryLedger = prev.ID
		}
		// History forks still require an explicit LD choice. A native fork
		// keeps its trusted template; a handoff starts with today's template.
		if fork && !handoffFork && p.m.Leader && prev.Leader {
			p.m.LeadPromptHash, p.m.LeadPrompt = prev.LeadPromptHash, prev.LeadPrompt
		}
	}
	// Apply the explicit rename after inheritance, before launchPlan persists
	// the manifest or starts a CLI. Omission keeps every existing resume caller.
	if body.Title != nil {
		p.m.Title = title
		p.titleExplicit = true
	}
	if err := body.CodexContext.Apply(&p.m); err != nil {
		return nil, &sessionRefusal{err: invalid("%s", err)}
	}
	// FT8-03: the session continues at the strictest permission level its runs
	// had (including across workspace boundaries on newTab:true); a resume or
	// fork from history never widens a restricted session back to full or Leader.
	autonomy := ""
	if ok && prev.Autonomy != "" {
		autonomy = prev.Autonomy
	}
	if hist.strictestAutonomy != "" && hist.strictestAutonomy != providers.AutonomyFull {
		if autonomy == "" {
			autonomy = hist.strictestAutonomy
		} else {
			autonomy = providers.StricterAutonomy(autonomy, hist.strictestAutonomy)
		}
	}
	if autonomy != "" {
		if p.m.Leader {
			return nil, &sessionRefusal{err: invalid("团队 Leader 只能以「完全自主」启动")}
		}
		if p.m.Autonomy, err = inputs.autonomy(target, cwd, autonomy); err != nil {
			return nil, &sessionRefusal{err: invalid("%s", err.Error())}
		}
	}
	if err := providers.CheckResumePermission(prev, p.m, inputs.env); err != nil {
		return nil, &sessionRefusal{err: invalid("%s", err)}
	}
	// A handoff fork is a new session of its own (handoffManifest): it
	// neither forks nor resumes the source (BG39-01).
	if fork && !handoffFork {
		p.m.ForkSourceID = sess.ID
		if target.Engine == "claude" {
			p.m.RootSessionID = store.UUID()
		}
	} else if !fork {
		p.m.RootSessionID = sess.ID
		p.m.Transcript = sess.Transcript
		p.m.Resume = true
		p.m.TeamID = team
	}
	if fork {
		p.opening, err = forkOpening(text, body.Prompt, body.Readonly)
		if err != nil {
			return nil, &sessionRefusal{err: err}
		}
	}
	return p, nil
}

// sessionPlace is a native session found in a workspace: the session, the
// context its cwd belongs to and that cwd checked against the workspace.
type sessionPlace struct {
	ws      workspace.Workspace
	sess    sessions.Session
	context string
	cwd     string
}

// sessionIn looks native session id up in workspace wsID (prepareSession and
// the handoff preview).
func (s *Server) sessionIn(ctx context.Context, wsID, engine, id, profile, source string, inputs sessionPreparation) (sessionPlace, *sessionRefusal) {
	var at sessionPlace
	var err error
	if at.ws, err = inputs.workspace(wsID); err != nil {
		return at, &sessionRefusal{err: err}
	}
	var ok bool
	if at.sess, ok, err = inputs.lookup(ctx, engine, id, profile, source); err != nil {
		return at, &sessionRefusal{err: err}
	}
	if !ok {
		return at, refuseSession(http.StatusNotFound, "没有这个会话")
	}
	at.context, at.cwd = newSessionScope(at.ws).resolve(at.sess.CWD)
	if at.context == "" {
		return at, refuseSession(http.StatusNotFound, sessionOutsideWorkspace)
	}
	if at.cwd, err = workspaceCWD(at.ws, at.cwd); err != nil {
		return at, &sessionRefusal{err: err}
	}
	return at, nil
}

// sessionHandoffPreview is GET /api/sessions/{id}/handoff?ws=&engine=
// (FT34-03): the handoff text a fork onto another CLI would send now;
// &prompt= adds the composed first message (FT89-02, handoffPreview.Message).
func (s *Server) sessionHandoffPreview(w http.ResponseWriter, r *http.Request) {
	o, err := previewOptions(r)
	if err != nil {
		fail(w, err)
		return
	}
	q := r.URL.Query()
	at, refused := s.sessionIn(r.Context(), q.Get("ws"), q.Get("engine"), r.PathValue("id"), q.Get("profile"), q.Get("source"), sessionPreparation{lookup: s.lookupSessionReadOnly, workspace: s.sessionWorkspaceReadOnly})
	if refused != nil {
		refused.write(w)
		return
	}
	source, err := s.sessionHandoff(r.Context(), at.sess, at.cwd, at.ws)
	if err != nil {
		fail(w, err)
		return
	}
	if err := o.CheckSource(source); err != nil {
		fail(w, invalid("%s", err.Error()))
		return
	}
	v := previewOf(source, o)
	v.Source = sessions.SessionSource(at.sess)
	if q.Has("prompt") {
		v.Message, _ = handoff.Compose(v.Text, q.Get("prompt"), false)
	}
	writeJSON(w, http.StatusOK, v)
}

// sessionTarget is the CLI a session is resumed or forked with, and whether
// the fork is a handoff: mode handoff, or a CLI of another engine.
func (s *Server) sessionTarget(body sessionAction, sess sessions.Session, fork bool, previous model.Manifest, inputs sessionPreparation) (model.Profile, bool, error) {
	if !fork {
		if body.Profile == "" && previous.ID != "" {
			// The same session keeps its recorded model and launch arguments,
			// even if the global profile has since changed. An explicit profile
			// selection below uses the current configuration instead.
			saved := previous.Profile
			if saved.Alias {
				// The saved arguments are only valid for the original engine.
				// Shell aliases are expanded again at each launch.
				list, err := inputs.profiles()
				if err != nil {
					return model.Profile{}, false, err
				}
				for _, p := range list {
					if p.Alias && p.Command == saved.Command && p.Engine != saved.Engine {
						return model.Profile{}, false, invalid("别名 %s 已从 %s 改为 %s，请重新选择 CLI", saved.Command, saved.Engine, p.Engine)
					}
				}
			}
			return saved, false, nil
		}
		name := body.Profile
		if name == "" {
			name = body.AutoProfile
		}
		p, err := s.sessionProfile(name, sess, inputs)
		return p, false, err
	}
	if err := checkForkMode(body.Mode); err != nil {
		return model.Profile{}, false, err
	}
	if body.Mode == "native" || body.Profile == "" {
		p, err := s.sessionProfile(body.Profile, sess, inputs)
		return p, body.Mode == "handoff", err
	}
	list, err := inputs.profiles()
	if err != nil {
		return model.Profile{}, false, err
	}
	p, err := findProfileIn(list, body.Profile)
	if err != nil {
		return model.Profile{}, false, err
	}
	return p, body.Mode == "handoff" || p.Engine != sess.Engine, nil
}

// checkSessionHome refuses a same-engine native resume or fork into a CLI
// whose records live elsewhere than the session's. The copied resume command
// sets the session's own CLAUDE_CONFIG_DIR/CODEX_HOME, so it runs exactly the
// CLI the check accepts; the online Agent fork uses CheckForkHome.
func checkSessionHome(sess sessions.Session, p model.Profile, env []string) error {
	if err := providers.CheckNativeHome(sess.Home, p, env); err != nil {
		return invalid("%s", err.Error())
	}
	return nil
}

// sessionHandoff gathers the handoff text of a history session from its
// native transcript, read the way a run's is (nothing is written: the
// manifest has no Argo run or team). It has no terminal.
func (s *Server) sessionHandoff(ctx context.Context, sess sessions.Session, cwd string, ws workspace.Workspace) (handoff.Source, error) {
	m := model.Manifest{Version: 1, CWD: sess.CWD, Profile: model.Profile{Name: sess.Engine, Engine: sess.Engine},
		NativeHome: sess.Home, RootSessionID: sess.ID, Transcript: sess.Transcript, Resume: true}
	snap, info := providers.LoadTranscript(ctx, m)
	if err := ctx.Err(); err != nil {
		return handoff.Source{}, err
	}
	if info == nil {
		return handoff.Source{}, sessions.ErrSourceChanged
	}
	if err := sess.CheckRecord(nil, info); err != nil {
		return handoff.Source{}, err
	}
	out := handoff.Source{CWD: cwd, Closed: true, Workspace: handoffWorkspace(cwd)}
	// This transcript has no Argo task roster. Even task-shaped native IDs
	// must not cause buildTeam's unpaired metadata fallback to read a task.
	handoffTeam(&out, buildTeamWithMetadata(m, "", snap, time.Now(), s.projectNameForWorkspace(ws), map[string]providers.TaskMeta{}))
	if len(snap.Agents) > 0 {
		handoffConversation(&out, snap.Agents[0])
	}
	return out, nil
}

// heldByArgo reports a session that another Argo Agent or task runner
// already runs: its terminal ("" for a task runner) and ErrTaskSessionBusy.
func (s *Server) heldByArgo(sess sessions.Session) (string, error) {
	running, err := s.runningSession(sess)
	if err != nil {
		return "", err
	}
	if running != "" {
		return running, providers.ErrTaskSessionBusy
	}
	return "", providers.CheckTaskSessionBusy(sess.Engine, sess.Home, sess.ID)
}

// launchPlan creates and starts the run of a prepared plan. It takes no
// request context: once a takeover made the CLI exit, a client gone away
// must not leave the session unattached (BG133-01).
func (s *Server) launchPlan(p *sessionPlan) (ptyd.Info, *sessionRefusal) {
	var info ptyd.Info
	var running string
	launch := func() error {
		if !p.fork {
			// A fork only reads the source transcript and is allowed.
			var err error
			if running, err = s.sessionHolder(p.sess); err != nil {
				return err
			}
			// The CLI exit and the holder lookup can both take time. Check
			// the original record under the launch lock before persisting.
			if p.adoptRecord.path != "" && takeoverRecordAt(p.m.Transcript) != p.adoptRecord {
				return sessions.ErrSourceChanged
			}
		}
		p.m.Created = time.Now().UTC()
		if err := store.Create(p.m); err != nil {
			return err
		}
		if p.carryLedger != "" {
			if err := ledger.Carry(p.carryLedger, p.m.ID); err != nil {
				return fmt.Errorf("续用上次的需求台账失败：%w", err)
			}
			if err := carryConclusions(p.carryLedger, p.m.ID); err != nil {
				return fmt.Errorf("续用上次记下的结论失败：%w", err)
			}
		}
		var err error
		env := append(p.env, worktreesetup.EnvForDir(p.m.CWD)...)
		info, err = s.launchAgent(p.m, p.cli, p.m.WorkspaceID, p.m.CWD, p.context, p.cols, p.rows, p.opening, env, p.envNote, p.awaitViewer, nil)
		return err
	}
	var err error
	if p.fork {
		err = launch()
	} else {
		err = providers.WithTaskLaunchLock(launch)
	}
	if err != nil {
		if errors.Is(err, providers.ErrTaskSessionBusy) {
			log.Printf("session resume: %v", err)
			return ptyd.Info{}, &sessionRefusal{err: err, busyTerminal: running, busy: true}
		}
		return ptyd.Info{}, &sessionRefusal{err: err}
	}
	if !p.fork {
		if p.titleExplicit {
			s.syncManagedNativeTitle(p.m, p.prevTitle, p.m.Title, 0)
		}
		// Recheck queue ownership at transfer time, including the workspace.
		s.adoptQueues(p.m, info.ID, p.sess.Home, p.sess.ID)
	}
	return info, nil
}

type sessionHistoryMeta struct {
	strictestAutonomy string
	newestWorkspace   string
	hasForeignWS      bool
}

// inspectSessionHistory scans recorded runs read-only across all workspaces
// matching (Engine, canonical NativeHome, SessionID, canonical Transcript) via
// both current bindings and original launch aliases. It never migrates state or
// publishes warnings, so prepareSessionPreview stays strictly read-only.
func inspectSessionHistory(ctx context.Context, sess sessions.Session, targetWS string) (sessionHistoryMeta, error) {
	if sess.Engine == "" || sess.ID == "" || !filepath.IsAbs(sess.Home) {
		return sessionHistoryMeta{}, nil
	}
	if paths.ValidatePath(sess.Home) != nil {
		return sessionHistoryMeta{}, nil
	}
	canonCache := map[string]string{}
	canonical := func(p string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if p == "" {
			return "", nil
		}
		if got, ok := canonCache[p]; ok {
			return got, nil
		}
		clean, err := paths.CleanParentPath(ctx, p)
		if err != nil {
			return "", err
		}
		got, err := paths.CanonicalContext(ctx, clean)
		if err != nil {
			return "", err
		}
		canonCache[p] = got
		return got, nil
	}
	wantHome, err := canonical(sess.Home)
	if err != nil {
		if ctx.Err() != nil {
			return sessionHistoryMeta{}, err
		}
		return sessionHistoryMeta{}, nil
	}
	wantTranscript := ""
	if filepath.IsAbs(sess.Transcript) && paths.ValidatePath(sess.Transcript) == nil {
		wantTranscript, err = canonical(sess.Transcript)
		if err != nil {
			return sessionHistoryMeta{}, err
		}
	}
	runs, _, err := store.ListReadOnly()
	if err != nil {
		return sessionHistoryMeta{}, err
	}
	transcriptMatches := func(cand string) bool {
		if wantTranscript == "" || cand == "" {
			return true
		}
		if !filepath.IsAbs(cand) || paths.ValidatePath(cand) != nil {
			return false
		}
		tr, err := canonical(cand)
		return err == nil && tr == wantTranscript
	}
	var out sessionHistoryMeta
	for _, m := range runs { // newest first
		if err := ctx.Err(); err != nil {
			return sessionHistoryMeta{}, err
		}
		if m.Profile.Engine != sess.Engine {
			continue
		}
		// A wrapper can bind another home's copy of the very same ID. Read
		// that evidence before filtering by the original launch directory.
		observed, bindErr := providers.ReadBinding(m.ID)
		restricted := m.Autonomy != "" && m.Autonomy != providers.AutonomyFull
		unreadable := restricted && bindErr != nil && !errors.Is(bindErr, os.ErrNotExist)
		current := bindErr == nil && observed.SessionID == sess.ID
		if !current && m.RootSessionID != sess.ID && !unreadable {
			continue
		}
		invalidPath := false
		for _, p := range []string{m.NativeHome, m.Profile.NativeHome, m.Transcript, m.CWD} {
			if p != "" && paths.ValidatePath(p) != nil {
				invalidPath = true
				break
			}
		}
		if invalidPath {
			continue
		}
		var recordedHome string
		if raw := cmp.Or(m.NativeHome, m.Profile.NativeHome); filepath.IsAbs(raw) {
			recordedHome, err = canonical(raw)
			if err != nil {
				continue
			}
		}
		launchHome := providers.RecordedTranscriptHome(ctx, sess.Engine, m.Transcript, canonical)
		if unreadable && (recordedHome == wantHome || launchHome == wantHome) {
			return sessionHistoryMeta{}, invalid("无法确认会话权限：已有受限 run %s 的绑定记录不可读", m.ID)
		}
		var boundHome string
		if bindErr == nil {
			boundHome = providers.RecordedTranscriptHome(ctx, sess.Engine, observed.Transcript, canonical)
		}
		// A Claude worktree hook can name a missing project path. Resolve
		// the same record that a reopen would use within this home.
		if current && sess.Engine == "claude" && boundHome == wantHome {
			observed.Transcript = providers.RunTranscriptFor(m, observed)
		}
		// Each transcript identifies its own home. Older runs may record
		// only one directory, including just the binding after /clear.
		matched := current && cmp.Or(boundHome, recordedHome, launchHome) == wantHome && transcriptMatches(observed.Transcript)
		if !matched && m.RootSessionID == sess.ID && cmp.Or(launchHome, recordedHome, boundHome) == wantHome {
			if m.Transcript == "" && sess.Engine == "claude" && filepath.IsAbs(m.CWD) {
				matched = slices.ContainsFunc(providers.ClaudeLaunchTranscripts(ctx, wantHome, m.CWD, sess.ID), transcriptMatches)
			} else {
				matched = transcriptMatches(m.Transcript)
			}
		}
		if !matched {
			continue
		}
		if out.newestWorkspace == "" && m.WorkspaceID != "" {
			out.newestWorkspace = m.WorkspaceID
		}
		if targetWS != "" && m.WorkspaceID != "" && m.WorkspaceID != targetWS {
			out.hasForeignWS = true
		}
		if restricted {
			if out.strictestAutonomy == "" {
				out.strictestAutonomy = m.Autonomy
			} else {
				out.strictestAutonomy = providers.StricterAutonomy(out.strictestAutonomy, m.Autonomy)
			}
		}
	}
	return out, ctx.Err()
}

const sessionOutsideWorkspace = "这个会话的工作目录不在当前工作区"

// sessionHolder checks that nothing writes the native session now: another
// Argo Agent or task runner (heldByArgo), then every other writer, checked
// now and not from a cached listing (providers.SessionBusy): a live Agent
// wrapper (a closed terminal's CLI may still be exiting: ptyd answers the
// kill first), a run whose record cannot be read, and a CLI outside Argo (an
// Orca pane, a plain terminal). A refusal wraps providers.ErrTaskSessionBusy;
// when one of Argo's own terminals holds it, that terminal is returned for
// the page to jump to. POST …/resume and GET …/resume-check share it.
func (s *Server) sessionHolder(sess sessions.Session) (string, error) {
	if running, err := s.heldByArgo(sess); err != nil {
		return running, err
	}
	if err := providers.SessionBusy(sess.Engine, sess.Home, sess.ID); err != nil {
		return s.terminalOfHolder(err), err
	}
	return "", nil
}

// terminalOfHolder is the Argo terminal whose shell runs the CLI that holds a
// session (providers.OwnerArgoTerminal), or "".
func (s *Server) terminalOfHolder(err error) string {
	var held providers.ExternalSessionError
	if !errors.As(err, &held) || held.Where != providers.OwnerArgoTerminal {
		return ""
	}
	list, lerr := s.PTY.List()
	if lerr != nil {
		return ""
	}
	matcher := s.newExternalWorkspaceMatcher()
	filtered := make([]ptyd.Info, 0, len(list))
	for _, info := range list {
		info = matcher.resolve(info, "")
		if info.WS != "" {
			filtered = append(filtered, info)
		}
	}
	return ptyd.TerminalOfShell(filtered, held.Shell)
}

// runningSession returns the live Loom terminal whose agent is bound to the
// native session, or "".
func (s *Server) runningSession(sess sessions.Session) (string, error) {
	live, err := s.liveSessions()
	if err != nil {
		return "", err
	}
	for _, run := range live {
		matches, err := run.matches(sess)
		if err != nil {
			return "", err
		}
		if matches {
			return run.terminal, nil
		}
	}
	return "", nil
}

// sessionProfile returns the requested CLI (same engine as the records) or,
// when none is named, the CLI the session belongs to (originProfile). It
// never falls back to another CLI of the engine: an undecided or removed
// original is an error the page answers by letting the user pick.
func (s *Server) sessionProfile(name string, sess sessions.Session, inputs sessionPreparation) (model.Profile, error) {
	engine := sess.Engine
	if engine != "claude" && engine != "codex" {
		return model.Profile{}, invalid("不支持的会话引擎 %q", engine)
	}
	profiles, err := inputs.profiles()
	if err != nil {
		return model.Profile{}, err
	}
	if name == "" {
		runs, err := inputs.runs()
		if err != nil {
			return model.Profile{}, err
		}
		run, hasRun := runs[sessionHomeKey(engine, sess.ID, sess.Home)]
		origin, missing := originProfile(profiles, engine, sess.Home, run, hasRun)
		switch {
		case missing != "":
			return model.Profile{}, invalid("这个会话原来用 %s 启动，现在没有这个 CLI；请选择用哪个 CLI 恢复", missing)
		case origin == "":
			return model.Profile{}, invalid("无法确定这个会话原来用哪个 CLI 启动；请选择用哪个 CLI 恢复")
		}
		name = origin
	}
	p, err := findProfileIn(profiles, name)
	if err != nil {
		return model.Profile{}, err
	}
	if p.Engine != engine {
		return model.Profile{}, invalid("%s 不能恢复 %s 会话", p.Name, engine)
	}
	return p, nil
}

// validSessionContext accepts the context key the UI supplies (root:path or
// task:name) only when it exists and contains the session's cwd.
func validSessionContext(ws workspace.Workspace, key, cwd string) error {
	switch {
	case strings.HasPrefix(key, "root:"):
		path := strings.TrimPrefix(key, "root:")
		for _, root := range ws.Roots {
			if root.Path == path && sessionWithin(cwd, path) {
				return nil
			}
		}
	case strings.HasPrefix(key, "task:"):
		name := strings.TrimPrefix(key, "task:")
		for _, task := range ws.Tasks() {
			if task.Name != name {
				continue
			}
			for _, path := range task.Roots {
				if sessionWithin(cwd, path) {
					return nil
				}
			}
		}
	}
	return invalid("上下文 %q 不属于这个工作区", key)
}

// Retain an explicit directory within the selected context. An implicit
// task root may be offline while another repository of the same task is live.
func sessionContextCWD(ws workspace.Workspace, key, cwd string) (string, error) {
	if cwd != "" && validSessionContext(ws, key, cwd) == nil {
		return workspaceCWD(ws, cwd)
	}
	if path, ok := strings.CutPrefix(key, "root:"); ok {
		for _, root := range ws.Roots {
			if root.Path == path {
				return workspaceCWD(ws, path)
			}
		}
	}
	if name, ok := strings.CutPrefix(key, "task:"); ok {
		for _, task := range ws.Tasks() {
			if task.Name != name {
				continue
			}
			for _, path := range task.Roots {
				if resolved, err := workspaceCWD(ws, path); err == nil {
					return resolved, nil
				}
			}
			return "", invalid("任务 %q 的工作目录都不可用", name)
		}
	}
	return "", invalid("上下文 %q 不属于这个工作区", key)
}

// writeSessionBusy is the 409 of a resume whose native session another task
// or Agent holds: the Chinese next step, the ownership error as detail, and
// the terminal already running it (if any) for the page to switch to.
func writeSessionBusy(w http.ResponseWriter, err error, running string) {
	extra := map[string]any{"terminal": running}
	// The run whose live wrapper still writes it: a restart waits for
	// exactly the run it just closed (BG99-01).
	var owner providers.RunSessionError
	if errors.As(err, &owner) {
		extra["run"] = owner.Run
	}
	apierr.WriteBody(w, http.StatusConflict, apierr.BodyOf(apierr.Wrap(err, "session_busy", providers.SessionBusyMessage(err))), extra)
}
