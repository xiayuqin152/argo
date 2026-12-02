// History full-text search API (docs/api.md v1.38): find a past conversation
// by what was said in it, then resume it through the existing history flow.
package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/paths"
	"loom/internal/sessions"
)

const (
	sessionSearchTimeout = 3 * time.Second
	sessionSearchLimit   = 50
	sessionSearchMax     = 200
)

// searchSessions is GET /api/sessions/search?q=&ws=&limit=&engine=&regex=&case=&running=.
// With ws only that workspace's transcripts are read (S3), and limit counts
// its sessions only; without it every indexed transcript is searched.
// running=1 (FT10-02, 「Agent 对话（更早）」) reads only the sessions live
// Agent terminals run, of workspace ws when it is given. Either way a
// session a live Agent runs names that run, its terminal and workspace.
// The hard total timeout returns the matches found so far with
// truncated:true; a cancelled request only kills its ripgrep child.
func (s *Server) searchSessions(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if utf8.RuneCountInString(query) < 2 {
		writeError(w, http.StatusBadRequest, errors.New("搜索词至少需要 2 个字符"))
		return
	}
	limit := sessionSearchLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > sessionSearchMax {
			writeError(w, http.StatusBadRequest, errors.New("limit 必须是 1–200 的整数"))
			return
		}
		limit = n
	}
	engine := r.URL.Query().Get("engine")
	if engine != "" && engine != "claude" && engine != "codex" {
		writeError(w, http.StatusBadRequest, errors.New("engine 只能是 claude 或 codex"))
		return
	}
	running := r.URL.Query().Get("running") == "1"
	wsID := r.URL.Query().Get("ws")
	var inScope func(sessions.Session) bool
	if wsID != "" {
		ws, err := s.workspaceOf(wsID)
		if err != nil {
			fail(w, err)
			return
		}
		scope := newSessionScope(ws)
		inScope = func(sess sessions.Session) bool { return scope.context(sess.CWD) != "" }
	}
	// BG298-01: without ptyd (down, restarting) no session counts as live;
	// the history search goes on, only the live-only search has no answer.
	live, err := s.liveSessions()
	if err != nil {
		if running {
			fail(w, err)
			return
		}
		log.Printf("session search: live sessions: %v", err)
		live = nil
	}
	// No live Agent terminal in scope: nothing to read, and no reason to ask
	// for ripgrep (the terminal search asks on every query).
	if running && !slices.ContainsFunc(live, func(r liveRun) bool { return wsID == "" || r.ws == wsID }) {
		writeJSON(w, http.StatusOK, sessions.SearchResult{Sessions: []sessions.SearchSession{}})
		return
	}
	rg := ""
	if s.RG != nil {
		rg = s.RG()
	}
	if rg == "" {
		s.dependencyUnavailable(w, "rg")
		return
	}

	// At most two ripgrep children run at a time. A queued request is rejected
	// rather than left to expire behind the 3 s limit.
	select {
	case s.sessionSearchSlots <- struct{}{}:
		defer func() { <-s.sessionSearchSlots }()
	default:
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, errors.New("正在进行的会话全文搜索过多，请稍后再试"))
		return
	}

	// owners: the live run of each listed session, found while the index
	// is filtered (the session's home is known only there).
	owners := map[string]liveOwner{}
	liveIdx := live.index()
	include := func(sess sessions.Session) bool {
		if !running && inScope != nil && !inScope(sess) {
			return false
		}
		o, ok := liveIdx.owner(sess)
		if running {
			if !ok || wsID != "" && o.ws != wsID {
				return false
			}
		}
		if ok {
			owners[sessions.SessionSource(sess)] = o
		}
		return true
	}

	s.addProfileHomes()
	ctx, cancel := context.WithTimeout(r.Context(), sessionSearchTimeout)
	defer cancel()
	result, err := s.sessions.Search(ctx, sessions.SearchOptions{
		Query: query, Limit: limit, Engine: engine, Regex: r.URL.Query().Get("regex") == "1",
		CaseSensitive: r.URL.Query().Get("case") == "1", RG: rg, Include: include,
	})
	if err != nil {
		switch {
		case errors.Is(err, sessions.ErrBadPattern):
			writeError(w, http.StatusBadRequest, err)
		case errors.Is(err, sessions.ErrSearchUnavailable):
			writeError(w, http.StatusServiceUnavailable, apierr.Wrap(err, "rg_unavailable", "全文搜索启动失败：ripgrep（rg）不可用"))
		case r.Context().Err() != nil:
			// The page replaced the query and aborted the request; there is no
			// one to answer and no server error to report.
		default:
			fail(w, err)
		}
		return
	}
	markAutoMatches(&result)
	s.markLiveMatches(&result, owners)
	writeJSON(w, http.StatusOK, result)
}

// liveOwner is the live Agent terminal that runs a native session.
type liveOwner struct {
	run, ws, terminal string
	transcript        string // the session's file, to check the run reads it
}

// liveRuns are the runs of the live Agent terminals (FT10-02); source is
// the transcript the run reads now ("" before its first read).
type liveRuns []liveRun

type liveRun struct {
	m                    model.Manifest
	ws, terminal, source string
}

func (s *Server) liveSessions() (liveRuns, error) {
	if s.PTY == nil {
		return nil, nil
	}
	terms, err := s.agentTerminals()
	if err != nil {
		return nil, err
	}
	var out liveRuns
	for run, info := range terms {
		if !info.Alive {
			continue
		}
		e, err := s.agents.entry(run)
		if err != nil {
			continue // a run without a readable manifest has no session to share
		}
		e.mu.Lock()
		r := liveRun{m: e.manifest, ws: info.WS, terminal: info.ID}
		if len(e.snap.Agents) > 0 {
			r.source = e.snap.Agents[0].Source
		}
		e.mu.Unlock()
		out = append(out, r)
	}
	return out, nil
}

// matches shares the exact transcript binding with the resume exclusion rule.
func (r liveRun) matches(sess sessions.Session) (bool, error) {
	if r.m.Profile.Engine == sess.Engine && r.source != "" && filepath.Clean(r.source) == filepath.Clean(sess.Transcript) {
		return true, nil
	}
	return providers.MatchesNativeSession(r.m, sess.Engine, sess.Home, sess.ID)
}

type engineSessionKey struct {
	engine string
	id     string
}

type engineSourceKey struct {
	engine string
	source string
}

type liveRunEntry struct {
	run       liveRun
	canonHome string // empty when NativeHome/EffectiveHome is unresolved
}

// liveRunIndex is an immutable O(L) lookup table over liveRuns built once per
// search request so session filtering does not re-stat binding.json O(S*L) times.
type liveRunIndex struct {
	entries   []liveRunEntry
	bySource  map[engineSourceKey]int
	bySession map[engineSessionKey][]int
}

func (l liveRuns) index() *liveRunIndex {
	if len(l) == 0 {
		return &liveRunIndex{}
	}
	ix := &liveRunIndex{
		entries:   make([]liveRunEntry, len(l)),
		bySource:  make(map[engineSourceKey]int, len(l)),
		bySession: make(map[engineSessionKey][]int, len(l)),
	}
	canon := make(map[string]string, len(l))
	canonical := func(p string) string {
		if p == "" {
			return ""
		}
		if c, ok := canon[p]; ok {
			return c
		}
		c := paths.Canonical(p)
		canon[p] = c
		return c
	}
	for i, r := range l {
		ownerHome := r.m.NativeHome
		if ownerHome == "" {
			if h, src := providers.EffectiveHome(r.m.Profile); src != providers.HomeSourceUnknown {
				ownerHome = h
			}
		}
		ix.entries[i] = liveRunEntry{
			run:       r,
			canonHome: canonical(ownerHome),
		}
		if r.source != "" {
			sk := engineSourceKey{engine: r.m.Profile.Engine, source: filepath.Clean(r.source)}
			if _, exists := ix.bySource[sk]; !exists {
				ix.bySource[sk] = i
			}
		}
		rootID := r.m.RootSessionID
		k := engineSessionKey{engine: r.m.Profile.Engine, id: rootID}
		ix.bySession[k] = append(ix.bySession[k], i)
		if curID := providers.BindExplicit(r.m).SessionID; curID != rootID {
			ck := engineSessionKey{engine: r.m.Profile.Engine, id: curID}
			ix.bySession[ck] = append(ix.bySession[ck], i)
		}
	}
	return ix
}

// owner finds the earliest live run matching sess with the same tie-breaking
// and error-logging semantics as liveRuns.owner.
func (ix *liveRunIndex) owner(sess sessions.Session) (liveOwner, bool) {
	if ix == nil || len(ix.entries) == 0 {
		return liveOwner{}, false
	}
	best := -1
	if idx, ok := ix.bySource[engineSourceKey{engine: sess.Engine, source: filepath.Clean(sess.Transcript)}]; ok {
		best = idx
	}
	if candidates := ix.bySession[engineSessionKey{engine: sess.Engine, id: sess.ID}]; len(candidates) > 0 {
		var sessCanon string
		var sessCanonDone bool
		for _, i := range candidates {
			if best >= 0 && i >= best {
				break
			}
			entry := ix.entries[i]
			if entry.canonHome == "" || sess.Home == "" {
				ok, err := providers.MatchesNativeSession(entry.run.m, sess.Engine, sess.Home, sess.ID)
				if err != nil {
					log.Printf("session search live owner %s: %v", entry.run.m.ID, err)
					continue
				}
				if ok {
					best = i
					break
				}
				continue
			}
			if !sessCanonDone {
				sessCanon = paths.Canonical(sess.Home)
				sessCanonDone = true
			}
			if entry.canonHome == sessCanon {
				best = i
				break
			}
		}
	}
	if best < 0 {
		return liveOwner{}, false
	}
	r := ix.entries[best].run
	return liveOwner{run: r.m.ID, ws: r.ws, terminal: r.terminal, transcript: sess.Transcript}, true
}

// owner is the live run bound to sess: the one reading its transcript, or
// the one the resume rule (runningSession) binds to it. A wrapper CLI that
// declares no native home is found by its transcript only.
func (l liveRuns) owner(sess sessions.Session) (liveOwner, bool) {
	for _, r := range l {
		ok, err := r.matches(sess)
		if err != nil {
			log.Printf("session search live owner %s: %v", r.m.ID, err)
			continue
		}
		if ok {
			return liveOwner{run: r.m.ID, ws: r.ws, terminal: r.terminal, transcript: sess.Transcript}, true
		}
	}
	return liveOwner{}, false
}

// markLiveMatches names the live run of each session and, when the run
// reads that very transcript, the user turn each match belongs to: the
// latest prompt not after the message. A match older than the run's turn
// list (100 turns) keeps no prompt; the page opens the session page there.
func (s *Server) markLiveMatches(result *sessions.SearchResult, owners map[string]liveOwner) {
	for i := range result.Sessions {
		ss := &result.Sessions[i]
		o, ok := owners[ss.Source]
		if !ok {
			continue
		}
		ss.Run, ss.Terminal, ss.RunWS = o.run, o.terminal, o.ws
		e, err := s.agents.load(o.run)
		if err != nil {
			continue
		}
		var turns []model.Entry
		if len(e.snap.Agents) > 0 && sameFile(e.snap.Agents[0].Source, o.transcript) {
			turns = slices.Clone(e.snap.Agents[0].UserTurns)
		}
		e.mu.Unlock()
		for j := range ss.Matches {
			m := &ss.Matches[j]
			if m.At.IsZero() {
				continue
			}
			for k := len(turns) - 1; k >= 0; k-- {
				if !turns[k].Time.After(m.At) {
					m.Prompt = turns[k].NativeID
					break
				}
			}
		}
	}
}

func sameFile(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// readAutoInputs reads one run's records; replaceable in tests.
var readAutoInputs = store.ReadAutoInputs

// markAutoMatches labels the user messages Argo typed itself (FT50-01) with
// the record of the runs on that session, by the same rule as the rail
// (model.MarkAutoTurns): the record decides, whatever the text was
// (BG373-01). A session's records are cached between searches
// (sessionAutoInputs), so a session with user matches costs a stat per run.
func markAutoMatches(result *sessions.SearchResult) {
	var hits []int
	for i, ss := range result.Sessions {
		for _, m := range ss.Matches {
			if m.Role == "user" {
				hits = append(hits, i)
				break
			}
		}
	}
	if len(hits) == 0 {
		return
	}
	canon := make(map[string]string, len(hits))
	canonical := func(home string) string {
		if home == "" {
			return ""
		}
		if c, ok := canon[home]; ok {
			return c
		}
		c := paths.Canonical(home)
		canon[home] = c
		return c
	}
	type hitTarget struct {
		pos       int
		canonHome string
	}
	hitHomes := make([]string, len(hits))
	hitEngines := make(map[string]struct{}, 2)
	targets := make(map[engineSessionKey][]hitTarget, len(hits))
	for pos, i := range hits {
		ss := &result.Sessions[i]
		ch := canonical(ss.Home)
		if ch == "" {
			continue
		}
		hitHomes[pos] = ch
		hitEngines[ss.Engine] = struct{}{}
		k := engineSessionKey{engine: ss.Engine, id: ss.ID}
		targets[k] = append(targets[k], hitTarget{pos: pos, canonHome: ch})
	}
	if len(targets) == 0 {
		return
	}
	runs, err := store.List()
	if err != nil {
		log.Printf("session search auto inputs: %v", err)
		return
	}
	idsByHit := make([][]string, len(hits))
	for _, m := range runs {
		if _, ok := hitEngines[m.Profile.Engine]; !ok {
			continue
		}
		b := providers.BindExplicit(m)
		rootHits := targets[engineSessionKey{engine: m.Profile.Engine, id: m.RootSessionID}]
		var curHits []hitTarget
		if b.SessionID != m.RootSessionID {
			curHits = targets[engineSessionKey{engine: m.Profile.Engine, id: b.SessionID}]
		}
		if len(rootHits) == 0 && len(curHits) == 0 {
			continue
		}
		runHome := canonical(providers.RunSessionHomeFor(m, b))
		if runHome == "" {
			continue
		}
		for _, ht := range rootHits {
			if ht.canonHome == runHome {
				idsByHit[ht.pos] = append(idsByHit[ht.pos], m.ID)
			}
		}
		for _, ht := range curHits {
			if ht.canonHome == runHome {
				idsByHit[ht.pos] = append(idsByHit[ht.pos], m.ID)
			}
		}
	}
	for pos, i := range hits {
		ids := idsByHit[pos]
		if len(ids) == 0 {
			continue
		}
		ss := &result.Sessions[i]
		key := sessionTitleKey(ss.Engine, ss.ID) + "\x00" + hitHomes[pos]
		inputs := sessionAutoInputs(key, ids)
		if len(inputs) == 0 {
			continue
		}
		turns := make([]model.Entry, len(ss.Matches))
		for j, m := range ss.Matches {
			if m.Role == "user" {
				turns[j] = model.Entry{Time: m.At, Text: m.Snippet}
			}
		}
		for j, t := range model.MarkAutoTurns(turns, inputs) {
			if t.Auto != nil {
				ss.Matches[j].By, ss.Matches[j].Reason, ss.Matches[j].Error = "argo", t.Auto.Reason, t.Auto.Error
			}
		}
	}
}

// autoInputCache holds each searched session's records with the stamp
// (size, mtime) of every run file they came from.
var autoInputCache = struct {
	sync.Mutex
	m map[string]autoInputEntry
}{m: map[string]autoInputEntry{}}

// autoInputCacheMax bounds the cache; past it the cache starts over.
const autoInputCacheMax = 512

type autoInputEntry struct {
	stamps []autoInputStamp
	inputs []model.AutoInput
}

type autoInputStamp struct {
	run  string
	size int64 // -1: no record file
	mod  time.Time
}

// sessionAutoInputs is the records of runs for the session key, read again
// only when a run or one of their files changed. A run whose records cannot
// be read is logged and left out, and the result is not cached, so the next
// search reads it again.
func sessionAutoInputs(key string, runs []string) []model.AutoInput {
	if len(runs) == 0 {
		return nil
	}
	stamps := make([]autoInputStamp, 0, len(runs))
	for _, run := range runs {
		st, ok := autoInputStampOf(run)
		if !ok {
			stamps = nil
			break
		}
		stamps = append(stamps, st)
	}
	autoInputCache.Lock()
	cached, hit := autoInputCache.m[key]
	autoInputCache.Unlock()
	if hit && stamps != nil && slices.Equal(cached.stamps, stamps) {
		return cached.inputs
	}
	var inputs []model.AutoInput
	complete := stamps != nil
	for _, run := range runs {
		list, err := readAutoInputs(run)
		if err != nil {
			log.Printf("session search auto inputs %s: %v", run, err)
			complete = false
			continue
		}
		inputs = append(inputs, list...)
	}
	autoInputCache.Lock()
	if complete {
		if len(autoInputCache.m) >= autoInputCacheMax {
			clear(autoInputCache.m)
		}
		autoInputCache.m[key] = autoInputEntry{stamps: stamps, inputs: inputs}
	} else {
		delete(autoInputCache.m, key)
	}
	autoInputCache.Unlock()
	return inputs
}

// autoInputStampOf stats run's record file; false when it cannot tell.
func autoInputStampOf(run string) (autoInputStamp, bool) {
	dir, err := store.Dir(run)
	if err != nil {
		return autoInputStamp{}, false
	}
	fi, err := os.Stat(filepath.Join(dir, store.AutoInputsFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return autoInputStamp{run: run, size: -1}, true
	case err != nil:
		return autoInputStamp{}, false
	}
	return autoInputStamp{run: run, size: fi.Size(), mod: fi.ModTime()}, true
}
