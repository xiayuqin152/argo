package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

type vaultRow struct {
	sessions.Session
	Source         string `json:"source"`
	Favorite       bool   `json:"favorite"`
	WS             string `json:"ws"`
	WSName         string `json:"wsName"`
	Project        string `json:"project"`
	ProjectName    string `json:"projectName"`
	Context        string `json:"context"`
	Profile        string `json:"profile,omitempty"`
	ProfileMissing string `json:"profileMissing,omitempty"`
	// ResumeProfiles names the engine's CLIs a native resume/fork of this
	// session would find (providers.CheckNativeHome): the page marks the
	// others 「会话目录不同」 instead of offering a launch that cannot find
	// the conversation. Always present; an empty list means none matches.
	ResumeProfiles []string               `json:"resumeProfiles"`
	Matches        []sessions.SearchMatch `json:"matches,omitempty"`
	Run            string                 `json:"run,omitempty"`
	EndReason      string                 `json:"endReason,omitempty"`
	ExitCode       *int                   `json:"exitCode,omitempty"`
	Ended          time.Time              `json:"ended,omitzero"`
}

// Only end-filtered queries read launch runtime metadata. Missing current
// launch records are unknown; damaged/unreadable records fail the query.
func vaultReadEnd(row *vaultRow, run model.Manifest) error {
	rt, err := store.ReadLaunchRuntime(run)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var note model.EndNote
	if rt.EndTime().IsZero() && rt.LaunchID != "" {
		note, err = store.ReadEndNote(run)
		if err != nil {
			return err
		}
	}
	if reason, at := rt.End(note); !at.IsZero() {
		row.Run, row.EndReason, row.ExitCode, row.Ended = run.ID, reason, rt.ExitCode, at
	}
	return nil
}

// vaultMatchesEnd populates row's end metadata and reports whether it matches
// endFilter ("any" or "exit"), excluding live sessions and EndPTYDLost runs.
func (s *Server) vaultMatchesEnd(row *vaultRow, endFilter string, runs map[string]model.Manifest, homes *canonicalHomes, live **liveSessionSet) (bool, error) {
	if endFilter == "" {
		return true, nil
	}
	if run, ok := row.lookupRun(runs, homes); ok {
		if err := vaultReadEnd(row, run); err != nil {
			return false, err
		}
	}
	if row.Ended.IsZero() || row.EndReason == model.EndPTYDLost || endFilter == "exit" && (row.EndReason != model.EndExit || row.ExitCode == nil || *row.ExitCode != 0) {
		return false, nil
	}
	if *live == nil {
		*live = s.liveSessionSet()
	}
	if (*live).has(row.Session) {
		return false, nil
	}
	return true, nil
}

func vaultEndedLess(a, b vaultRow) bool {
	if !a.Ended.Equal(b.Ended) {
		return a.Ended.After(b.Ended)
	}
	if a.Engine != b.Engine {
		return a.Engine < b.Engine
	}
	if a.ID != b.ID {
		return a.ID < b.ID
	}
	return a.Source < b.Source
}

type vaultOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type vaultScope struct {
	ws    workspace.Workspace
	roots []scopeRoot
}

func vaultScopes(list []workspace.Workspace) []vaultScope {
	out := make([]vaultScope, 0, len(list))
	for _, ws := range list {
		out = append(out, vaultScope{ws, newSessionScope(ws).roots})
	}
	return out
}

// vaultOwner chooses the deepest matching root across all workspaces. An
// ancestor project can never steal a session from a nested worktree.
func vaultOwner(cwd string, scopes []vaultScope) (workspace.Workspace, string) {
	cwd = providers.SessionDir(cwd)
	if cwd == "" {
		return workspace.Workspace{}, ""
	}
	var owner workspace.Workspace
	context, depth := "", 0
	for _, scope := range scopes {
		ws := scope.ws
		for _, root := range scope.roots {
			if workspace.Within(cwd, root.spelling) && len(root.spelling) > depth {
				owner, context, depth = ws, "root:"+root.path, len(root.spelling)
			}
		}
	}
	return owner, context
}

func (idx *vaultIndex) row(sess sessions.Session, ownerOf func(string) (workspace.Workspace, string)) vaultRow {
	owner, context := ownerOf(sess.CWD)
	names := idx.names[owner.ID]
	project, name := vaultProject(owner, names.project)
	return vaultRow{
		Session: sess, WS: owner.ID, WSName: names.workspace,
		Project: project, ProjectName: name, Context: context,
	}
}

func (row *vaultRow) lookupRun(runs map[string]model.Manifest, homes *canonicalHomes) (model.Manifest, bool) {
	if len(runs) == 0 {
		return model.Manifest{}, false
	}
	run, ok := runs[homes.key(row.Engine, row.ID, row.Home)]
	return run, ok
}

func (row *vaultRow) displayTitle(runs map[string]model.Manifest, homes *canonicalHomes) string {
	run, hasRun := row.lookupRun(runs, homes)
	return displaySessionTitle(row.Session, run, hasRun, sessionWorker{}, row.ProjectName)
}

// Cleanup needs every supplied row, including its display title.
func (s *Server) attributedVaultRows(idx *vaultIndex, list []sessions.Session, runs map[string]model.Manifest) []vaultRow {
	var homes canonicalHomes
	out := make([]vaultRow, len(list))
	ownerOf := cachedVaultOwner(idx.owner)
	for i, sess := range list {
		out[i] = idx.row(sess, ownerOf)
		out[i].Title = out[i].displayTitle(runs, &homes)
	}
	return out
}

// Resolve the launch directories before a slow body search. Only the
// returned page needs titles and profile lists, even for a very large vault.
func (s *Server) vaultPageDecorator(profiles []model.Profile, runs map[string]model.Manifest, homes *canonicalHomes) func([]vaultRow) {
	origin := newOriginProfileMatcher(profiles, homes)
	login := s.loginEnvSnapshot()
	type sessionHome struct{ engine, home string }
	resume := make(map[sessionHome][]string)
	for _, p := range profiles {
		home := homes.get(p.NativeHome)
		if p.NativeHome == "" {
			home, _ = providers.EffectiveHome(p, login)
		}
		if home != "" {
			key := sessionHome{p.Engine, home}
			resume[key] = append(resume[key], p.Name)
		}
	}
	return func(rows []vaultRow) {
		for i := range rows {
			row := &rows[i]
			row.ResumeProfiles = resume[sessionHome{row.Engine, homes.get(row.Home)}]
			if row.ResumeProfiles == nil {
				row.ResumeProfiles = []string{}
			}
			run, hasRun := row.lookupRun(runs, homes)
			row.Title = displaySessionTitle(row.Session, run, hasRun, sessionWorker{}, row.ProjectName)
			row.Profile, row.ProfileMissing = origin.match(row.Engine, row.Home, run, hasRun)
		}
	}
}

func vaultInt(q url.Values, key string, def, max int) (int, error) {
	raw := q.Get(key)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > max || key == "limit" && n == 0 {
		return 0, invalid("%s 超出范围", key)
	}
	return n, nil
}
func vaultCutoff(q url.Values, now time.Time) (time.Time, error) {
	older, err := vaultInt(q, "older", 0, 3650)
	if err != nil || older == 0 {
		return time.Time{}, err
	}
	return now.AddDate(0, 0, -older), nil
}

type vaultFilter struct {
	favorites       bool
	engine          string
	project         string
	ws              string
	hideEmpty       bool
	mine            bool
	cutoff          time.Time
	queryText       string
	queryHasNewline bool
}

func newVaultFilter(q url.Values, query bool, cutoff time.Time) vaultFilter {
	f := vaultFilter{
		favorites: q.Get("favorites") == "1",
		engine:    q.Get("engine"),
		project:   q.Get("project"),
		ws:        q.Get("ws"),
		hideEmpty: q.Get("hideEmpty") != "0",
		mine:      q.Get("who") == "mine",
		cutoff:    cutoff,
	}
	if query {
		f.queryText = strings.ToLower(strings.TrimSpace(q.Get("q")))
		f.queryHasNewline = strings.ContainsRune(f.queryText, '\n')
	}
	return f
}

func (f vaultFilter) selective() bool {
	return f.favorites || f.engine != "" || f.project != "" || f.ws != "" || f.mine || !f.cutoff.IsZero() || f.queryText != ""
}

func vaultFieldContains(field, lowerQuery string) bool {
	return field != "" && strings.Contains(strings.ToLower(field), lowerQuery)
}

func vaultMatches(v vaultRow, f vaultFilter) bool {
	return f.matches(v, func() string { return v.Title })
}

// Formatting an automatic title can dominate a page read. A single-line
// query that matches another field does not need it to establish membership.
func (f vaultFilter) matches(v vaultRow, title func() string) bool {
	if f.engine != "" && f.engine != v.Engine {
		return false
	}
	if f.project != "" && f.project != v.Project {
		return false
	}
	if f.ws != "" && f.ws != v.WS {
		return false
	}
	if !f.cutoff.IsZero() && (v.Updated.IsZero() || v.Updated.After(f.cutoff)) {
		return false
	}
	if f.hideEmpty && v.Empty {
		return false
	}
	if f.mine && v.Kind == sessions.KindHeadless {
		return false
	}
	if f.queryText != "" {
		if f.queryHasNewline {
			return strings.Contains(strings.ToLower(title()+"\n"+v.FirstPrompt+"\n"+v.RecentPrompt+"\n"+v.CWD+"\n"+v.ID), f.queryText)
		}
		return vaultFieldContains(v.FirstPrompt, f.queryText) ||
			v.RecentPrompt != v.FirstPrompt && vaultFieldContains(v.RecentPrompt, f.queryText) ||
			vaultFieldContains(v.CWD, f.queryText) ||
			vaultFieldContains(v.ID, f.queryText) ||
			vaultFieldContains(title(), f.queryText)
	}
	return true
}

func (s *Server) vaultTaskScope(q url.Values) (*sessionScope, error) {
	task := q.Get("task")
	if task == "" {
		return nil, nil
	}
	wsID := q.Get("ws")
	if wsID == "" {
		return nil, invalid("当前任务筛选需要工作区")
	}
	ws, err := s.workspaceOf(wsID)
	if err != nil {
		return nil, err
	}
	taskWS := workspace.Workspace{Roots: ws.TaskRoots(task)}
	scope := newSessionScope(taskWS)
	return &scope, nil
}

func validateVaultQuery(q url.Values) error {
	if end := q.Get("end"); end != "" && end != "any" && end != "exit" {
		return invalid("end 只能是 any 或 exit")
	}
	if f := q.Get("favorites"); f != "" && f != "0" && f != "1" {
		return invalid("favorites 只能是 0 或 1")
	}
	if len(q.Get("q")) > 2048 {
		return invalid("搜索词最多 2048 字节")
	}
	if e := q.Get("engine"); e != "" && e != "claude" && e != "codex" {
		return invalid("engine 只能是 claude 或 codex")
	}
	return nil
}

func (s *Server) listSessionVault(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if err := validateVaultQuery(q); err != nil {
		fail(w, err)
		return
	}
	endFilter := q.Get("end")
	limit, err := vaultInt(q, "limit", 100, 200)
	if err != nil {
		fail(w, err)
		return
	}
	offset, err := vaultInt(q, "offset", 0, 1000000)
	if err != nil {
		fail(w, err)
		return
	}
	cutoff, err := vaultCutoff(q, time.Now())
	if err != nil {
		fail(w, err)
		return
	}
	homeSet := s.addProfileHomes()
	s.sessions.Refresh(s.ctx, q.Get("refresh") == "1")
	list, status := s.sessions.Snapshot()
	if homeSet.Changed {
		list = homeSet.Filter(list)
	}
	gen := status.Generation
	attribution, err := s.vaultDecorator().index()
	if err != nil {
		fail(w, err)
		return
	}
	var runs map[string]model.Manifest
	if q.Get("refresh") == "1" {
		runs, err = newestRunsBySession()
	} else {
		runs, err = newestRunsBySessionCached()
	}
	if err != nil {
		fail(w, err)
		return
	}
	favorites, err := s.sessions.Favorites()
	if err != nil {
		fail(w, err)
		return
	}
	// The existing current-task filter applies before both paging and rg.
	taskScope, err := s.vaultTaskScope(q)
	if err != nil {
		fail(w, err)
		return
	}
	body := q.Get("body") == "1" && strings.TrimSpace(q.Get("q")) != ""
	filter := newVaultFilter(q, !body, cutoff)
	// Snapshot order is already the list order. Only body search and
	// end-time sorting need candidates outside the requested window.
	pageInOrder := !body && endFilter == ""
	capHint := len(list)
	switch {
	case pageInOrder:
		capHint = min(max(len(list)-offset, 0), limit)
	case filter.selective() || taskScope != nil || endFilter != "":
		capHint = min(len(list), 64)
	}
	projects := append([]vaultOption(nil), attribution.projects...)
	workspaces := append([]vaultOption(nil), attribution.workspaces...)
	seen := make(map[string]bool, len(projects))
	for _, p := range projects {
		seen[p.ID] = true
	}
	var homes canonicalHomes
	var live *liveSessionSet
	total := 0
	filtered := make([]vaultRow, 0, capHint)
	ownerOf := cachedVaultOwner(attribution.owner)
	for _, sess := range list {
		row := attribution.row(sess, ownerOf)
		// Standalone workspaces and 「其他」 follow the real projects, in
		// first-seen order across the whole snapshot, even on empty pages.
		if !seen[row.Project] {
			projects = append(projects, vaultOption{ID: row.Project, Name: row.ProjectName})
			seen[row.Project] = true
		}
		if !filter.matches(row, func() string { return row.displayTitle(runs, &homes) }) || (taskScope != nil && taskScope.context(row.CWD) == "") {
			continue
		}
		if filter.favorites {
			row.Source = sessions.SessionSource(row.Session)
			row.Favorite = favorites.ContainsSource(row.Source)
			if !row.Favorite {
				continue
			}
		}
		if endFilter != "" {
			ok, err := s.vaultMatchesEnd(&row, endFilter, runs, &homes, &live)
			if err != nil {
				fail(w, err)
				return
			}
			if !ok {
				continue
			}
		}
		total++
		if pageInOrder && (total <= offset || total > offset+limit) {
			continue
		}
		// A body search may outlive a native home directory switch.
		if body {
			homes.get(row.Home)
		}
		filtered = append(filtered, row)
	}
	if body {
		if s.RG == nil || s.RG() == "" {
			s.rgUnavailable(w)
			return
		}
		select {
		case s.sessionSearchSlots <- struct{}{}:
			defer func() { <-s.sessionSearchSlots }()
		default:
			writeError(w, http.StatusTooManyRequests, errors.New("正在进行的会话搜索过多"))
			return
		}
	}
	profiles, err := providers.Profiles()
	if err != nil {
		fail(w, err)
		return
	}
	if !filter.favorites {
		decorateVaultFavorites(filtered, favorites)
	}
	decorate := s.vaultPageDecorator(profiles, runs, &homes)
	writePage := func(page []vaultRow, total int, truncated bool) {
		decorate(page)
		payload := map[string]any{
			"sessions": page, "total": total, "offset": offset, "nextOffset": nextOffset(total, offset, limit),
			"scan": status, "truncated": truncated, "projects": projects, "workspaces": workspaces,
		}
		if truncated || r.Context().Err() != nil {
			writeJSON(w, http.StatusOK, payload)
			return
		}
		writeConditionalJSON(w, r, payload)
	}
	if body {
		key := vaultBodyKey{
			favorites: q.Get("favorites"), favoritesRevision: favorites.Revision,
			query: q.Get("q"), engine: q.Get("engine"), project: q.Get("project"), ws: q.Get("ws"),
			who: q.Get("who"), task: q.Get("task"), hideEmpty: q.Get("hideEmpty"), older: q.Get("older"),
		}
		// The cache belongs to the attribution that produced filtered. A
		// concurrent workspace edit must not stamp old scope with its revision.
		rev := attribution.revision
		// Reuse body results only from a stable, successful scan. While a scan
		// is pending or failed, a late search can replace the cache with old
		// snippets under the same generation. A publish changes the generation
		// and invalidates those entries; an explicit refresh always searches.
		force := q.Get("refresh") == "1"
		// Run-end records change independently of the transcript index. Only
		// the default query may read or write its existing body-result cache.
		if endFilter == "" {
			if cached := s.vaultDecorator().bodyCache(gen, attribution, key, offset, limit); !force && !status.Scanning && status.Error == "" && cached != nil {
				writePage(s.serveBodyHits(filtered, cached, offset, limit), cached.total, cached.truncated)
				return
			}
		}
		byID := make(map[string]int, len(filtered))
		for i := range filtered {
			byID[filtered[i].Source] = i
		}
		ctx, cancel := context.WithTimeout(r.Context(), sessionSearchTimeout)
		defer cancel()
		var less func(sessions.SearchSession, sessions.SearchSession) bool
		if endFilter != "" {
			less = func(a, b sessions.SearchSession) bool {
				var ra, rb vaultRow
				if idx, ok := byID[a.Source]; ok {
					ra = filtered[idx]
				}
				if idx, ok := byID[b.Source]; ok {
					rb = filtered[idx]
				}
				return vaultEndedLess(ra, rb)
			}
		}
		searchLimit := limit
		if endFilter == "" {
			searchLimit = 200
		}
		result, err := s.sessions.Search(ctx, sessions.SearchOptions{Query: q.Get("q"), Limit: searchLimit, Offset: offset, Cached: true, RG: s.RG(), Include: func(sess sessions.Session) bool { _, ok := byID[sessions.SessionSource(sess)]; return ok }, Less: less})
		if err != nil {
			fail(w, err)
			return
		}
		markAutoMatches(&result, &homes)
		entry := &vaultBodyEntry{gen: gen, rev: rev, attribution: attribution, key: key, start: offset, total: result.Total, truncated: result.Truncated}
		for _, hit := range result.Sessions {
			entry.hits = append(entry.hits, vaultBodyHit{source: hit.Source, matches: hit.Matches})
		}
		if endFilter == "" {
			s.vaultDecorator().storeBodyCache(entry)
		}
		writePage(serveBodyHitsWithIndex(filtered, byID, entry, offset, limit), result.Total, result.Truncated)
		return
	}
	if endFilter != "" {
		sort.Slice(filtered, func(i, j int) bool { return vaultEndedLess(filtered[i], filtered[j]) })
		filtered = filtered[min(offset, total):min(offset+limit, total)]
	}
	writePage(filtered, total, false)
}

// serveBodyHits re-resolves a cached body search's hits against the current
// filtered rows. The generations match, so every hit still has a row.
func (s *Server) serveBodyHits(filtered []vaultRow, cached *vaultBodyEntry, offset, limit int) []vaultRow {
	if len(cached.hits) == 0 {
		return []vaultRow{}
	}
	start := min(max(offset-cached.start, 0), len(cached.hits))
	end := min(start+limit, len(cached.hits))
	if start == end {
		return []vaultRow{}
	}
	byID := make(map[string]int, len(filtered))
	for i := range filtered {
		byID[filtered[i].Source] = i
	}
	return serveBodyHitsWithIndex(filtered, byID, cached, offset, limit)
}

func serveBodyHitsWithIndex(filtered []vaultRow, byID map[string]int, cached *vaultBodyEntry, offset, limit int) []vaultRow {
	if len(cached.hits) == 0 {
		return []vaultRow{}
	}
	start := min(max(offset-cached.start, 0), len(cached.hits))
	end := min(start+limit, len(cached.hits))
	out := make([]vaultRow, 0, end-start)
	for _, hit := range cached.hits[start:end] {
		var row vaultRow
		if idx, ok := byID[hit.source]; ok {
			row = filtered[idx]
		}
		row.Matches = hit.matches
		out = append(out, row)
	}
	return out
}

// nextOffset returns zero when this page reaches or passes the end.
func nextOffset(total, offset, limit int) int {
	end := min(total, offset+limit)
	if end < total {
		return end
	}
	return 0
}

// vaultDecorator lazily creates the history Vault's attribution and body
// caches. Test servers built as struct literals share the same lazy path.
func (s *Server) vaultDecorator() *vaultDecorator {
	s.vaultOnce.Do(func() {
		if s.vault == nil {
			s.vault = &vaultDecorator{s: s}
		}
	})
	return s.vault
}

func (s *Server) vaultSession(r *http.Request) (sessions.Session, error) {
	q := r.URL.Query()
	found, ok, err := s.lookupSessionReadOnly(r.Context(), q.Get("engine"), r.PathValue("id"), q.Get("profile"), q.Get("source"))
	if err != nil {
		return sessions.Session{}, err
	}
	if !ok {
		return sessions.Session{}, os.ErrNotExist
	}
	return found, nil
}

type vaultDetails struct {
	FirstPromptTruncated  bool   `json:"firstPromptTruncated,omitempty"`
	RecentPromptTruncated bool   `json:"recentPromptTruncated,omitempty"`
	TerminalWS            string `json:"terminalWS,omitempty"`
	vaultRow
	LatestTurns         []vaultTurn `json:"latestTurns"`
	LogPath             string      `json:"logPath"`
	LogBytes            int64       `json:"logBytes"`
	Terminal            string      `json:"terminal"`
	Deletable           bool        `json:"deletable"`
	DeleteBlockedReason string      `json:"deleteBlockedReason"`
	ResumeCommand       string      `json:"resumeCommand"`
	ResumeError         string      `json:"resumeError"`
	PreviewTruncated    bool        `json:"previewTruncated"`
}
type vaultTurn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

func (s *Server) sessionDetails(w http.ResponseWriter, r *http.Request) {
	sess, err := s.vaultSession(r)
	if err != nil {
		fail(w, err)
		return
	}
	row, err := s.vaultRowForSession(sess)
	if err != nil {
		fail(w, err)
		return
	}
	path, err := sessions.LocalRecord(sess)
	if err != nil {
		fail(w, err)
		return
	}
	sess.Transcript = path
	page, err := sess.ReadPage(r.Context(), 0, 6)
	if err != nil {
		fail(w, err)
		return
	}
	entries, _ := page.Entries()
	// The index keeps a compact one-line preview. Detail/copy preserve the
	// actual prompt's newlines without reading the whole transcript. The
	// index also skips oversized records, so it cannot identify a missing edge.
	const promptRunes = 16384
	// A relay acknowledgement can precede the first prompt. When the
	// preview covers the entire transcript, the prompt is already in it.
	var firstEntries []model.Entry
	var firstTruncated bool
	if page.Start == 0 && page.Skipped == 0 {
		firstEntries = entries
	} else {
		head, err := sess.ReadPageAfter(r.Context(), 0, 1)
		if err != nil {
			fail(w, err)
			return
		}
		firstTruncated = head.Skipped > 0 || head.End < head.Size
		if head.Skipped == 0 {
			firstEntries, _ = head.Entries()
		}
	}
	row.FirstPrompt, row.RecentPrompt = "", ""
	for _, e := range firstEntries {
		if e.Role == "user" && e.Origin != model.EntryPersonaStop {
			row.FirstPrompt = model.Clip(e.Text, promptRunes)
			firstTruncated = e.Truncated || utf8.RuneCountInString(e.Text) > promptRunes
			break
		}
	}
	recentTruncated := page.Skipped > 0 || page.Start > 0
recentPrompt:
	for i := len(page.Records) - 1; i >= 0; i-- {
		rec := page.Records[i]
		if rec.Offset < page.SkippedEnd {
			// A skipped record follows every remaining candidate. Do not
			// rename an older readable prompt as the physical latest one.
			break
		}
		for j := len(rec.Entries) - 1; j >= 0; j-- {
			e := rec.Entries[j]
			if e.Role == "user" && e.Origin != model.EntryPersonaStop {
				row.RecentPrompt = model.Clip(e.Text, promptRunes)
				recentTruncated = e.Truncated || utf8.RuneCountInString(e.Text) > promptRunes
				break recentPrompt
			}
		}
	}
	turns := []vaultTurn{}
	previewTruncated := page.Start > 0 || page.Skipped > 0
	for _, e := range entries {
		if e.Role == "user" || e.Role == "assistant" {
			previewTruncated = previewTruncated || e.Truncated || utf8.RuneCountInString(e.Text) > 2000
			turns = append(turns, vaultTurn{e.Role, model.Clip(e.Text, 2000)})
		}
	}
	if len(turns) > 6 {
		turns = turns[len(turns)-6:]
		previewTruncated = true
	}
	terminal, holderErr := s.sessionHolderReadOnly(r.Context(), sess)
	deletable := holderErr == nil
	reason := ""
	if holderErr != nil {
		reason = providers.SessionBusyMessage(holderErr)
	}
	if s.sessions.HasDuplicateSessionSource(sess.Engine, sess.ID, sessions.SessionSource(sess)) {
		deletable, reason = false, "会话 ID 有多个物理来源，只允许删除唯一来源的会话"
	}
	command, pErr := s.nativeResumeCommand(sess, r.URL.Query().Get("profile"))
	writeJSON(w, http.StatusOK, vaultDetails{vaultRow: row, FirstPromptTruncated: firstTruncated, RecentPromptTruncated: recentTruncated, LatestTurns: turns, LogPath: sess.Transcript, LogBytes: page.Size, Terminal: terminal.ID, TerminalWS: terminal.WS, Deletable: deletable, DeleteBlockedReason: reason, ResumeCommand: command, ResumeError: errorString(pErr), PreviewTruncated: previewTruncated})
}

// sessionHolderReadOnly observes ownership for details/show. agentTerminals
// reconciles exited PTYs, and entry initializes run state; neither belongs in
// a detail read. Reuse a cached manifest/source pair, or read only the manifest
// when the hub has not seen the run. Poll and execution keep their normal paths.
func (s *Server) sessionHolderReadOnly(ctx context.Context, sess sessions.Session) (ptyd.Info, error) {
	var list []ptyd.Info
	if s.PTY != nil {
		// No Spawn or subsequent Get: use one observation even if the daemon
		// disappears after it answers. History must not start a missing daemon.
		observer := &ptyd.Client{Socket: s.PTY.Socket}
		var err error
		list, err = observer.List()
		if err != nil {
			return ptyd.Info{}, err
		}
	}
	for _, info := range list {
		meta := agentOf(info)
		if !info.Alive || meta == nil {
			continue
		}
		run := liveRun{ws: info.WS, terminal: info.ID}
		var e *agentRun
		if s.agents != nil {
			s.agents.mu.Lock()
			e = s.agents.runs[meta.Run]
			s.agents.mu.Unlock()
		}
		if e != nil {
			e.mu.Lock()
			run.m = e.manifest
			if len(e.snap.Agents) > 0 {
				run.source, run.sourceID = e.snap.Agents[0].Source, e.snap.Agents[0].ID
			}
			e.mu.Unlock()
		} else {
			var err error
			run.m, _, err = store.ManifestReadOnlyLimited(meta.Run, 1<<20)
			if err != nil {
				return ptyd.Info{}, err
			}
		}
		matches, err := run.matches(sess)
		if err != nil {
			return ptyd.Info{}, err
		}
		if matches {
			return info, providers.ErrTaskSessionBusy
		}
	}
	err := providers.SessionBusyReadOnly(ctx, sess.Engine, sess.Home, sess.ID)
	var held providers.ExternalSessionError
	if errors.As(err, &held) && held.Where == providers.OwnerArgoTerminal {
		id := ptyd.TerminalOfShell(list, held.Shell)
		for _, info := range list {
			if info.ID == id {
				return info, err
			}
		}
	}
	return ptyd.Info{}, err
}

// vaultRowForSession decorates one session through the same revision-pinned
// attribution index and profile rules as the history list.
func (s *Server) vaultRowForSession(sess sessions.Session) (vaultRow, error) {
	attribution, err := s.vaultDecorator().index()
	if err != nil {
		return vaultRow{}, err
	}
	runs, err := newestRunsBySessionCached()
	if err != nil {
		return vaultRow{}, err
	}
	rows := []vaultRow{attribution.row(sess, attribution.owner)}
	favorites, err := s.sessions.FavoritesReadOnly()
	if err != nil {
		return vaultRow{}, err
	}
	decorateVaultFavorites(rows, favorites)
	profiles, err := providers.SnapshotProfiles()
	if err != nil {
		return vaultRow{}, err
	}
	var homes canonicalHomes
	s.vaultPageDecorator(profiles, runs, &homes)(rows)
	return rows[0], nil
}
func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (s *Server) sessionLog(w http.ResponseWriter, r *http.Request) {
	sess, err := s.vaultSession(r)
	if err != nil {
		fail(w, err)
		return
	}
	path, err := sessions.LocalRecord(sess)
	if err != nil {
		fail(w, err)
		return
	}
	f, err := openDownload(path, false)
	if err != nil {
		fail(w, err)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fail(w, err)
		return
	}
	if err := sess.CheckRecord(f, st); err != nil {
		fail(w, err)
		return
	}
	// The file tab always asks for a bounded byte range, including 50+ MB logs.
	if r.Header.Get("Range") == "" && st.Size() > 1<<20 {
		writeError(w, http.StatusRequestEntityTooLarge, errors.New("大日志请使用字节范围读取"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, filepath.Base(path), st.ModTime(), io.NewSectionReader(f, 0, st.Size()))
}

func (s *Server) sessionDeleteGuard(sess sessions.Session) func() (func(), error) {
	return func() (func(), error) {
		release, err := providers.LockTaskLaunch()
		if err != nil {
			return nil, err
		}
		if _, err := s.sessionHolder(sess); err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Engine  string `json:"engine"`
		Source  string `json:"source"`
		Confirm bool   `json:"confirm"`
	}
	if err := decode(r, 4096, &body); err != nil {
		fail(w, err)
		return
	}
	if !body.Confirm || body.Source == "" || body.Engine != "claude" && body.Engine != "codex" {
		fail(w, invalid("删除本地会话需要明确 engine、source 和 confirm:true"))
		return
	}
	q := r.URL.Query()
	q.Set("engine", body.Engine)
	q.Set("source", body.Source)
	r.URL.RawQuery = q.Encode()
	sess, err := s.vaultSession(r)
	if err != nil {
		fail(w, err)
		return
	}
	if body.Source != sessions.SessionSource(sess) {
		writeError(w, http.StatusConflict, sessions.ErrDeleteSourceChanged)
		return
	}
	// Wait for a running scan before taking the cross-process launch lock:
	// a cold scan can take minutes, and blocking `task start` and resume
	// launches on it is unnecessary. The scan gate stays held through the
	// check and the removal, so no scan can rewrite the record states.
	entry, err := s.sessions.Delete(r.Context(), sess.Engine, sess.ID, body.Source, s.sessionDeleteGuard(sess))
	if err != nil {
		if errors.Is(err, sessions.ErrDeleteSourceChanged) {
			writeError(w, http.StatusConflict, err)
		} else if errors.Is(err, providers.ErrTaskSessionBusy) {
			writeSessionBusy(w, err, "")
		} else {
			fail(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "trash": entry.Token, "expiresAt": entry.ExpiresAt})
}

func (s *Server) listSessionTrash(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := vaultInt(q, "limit", sessions.TrashPageDefault, sessions.TrashPageMax)
	if err != nil {
		fail(w, err)
		return
	}
	offset, err := vaultInt(q, "offset", 0, 1000000)
	if err != nil {
		fail(w, err)
		return
	}
	page, err := s.sessions.ListTrash(offset, limit)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) restoreSessionTrash(w http.ResponseWriter, r *http.Request) {
	entry, err := s.sessions.Restore(r.Context(), r.PathValue("token"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = fmt.Errorf("回收站记录不存在或已过期：%w", err)
		}
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"restored": true, "id": entry.ID, "engine": entry.Engine})
}

// sessionLocation reveals only the log's own directory or the recorded cwd.
// It never accepts a caller path and never follows directory entry symlinks.
func (s *Server) sessionLocation(w http.ResponseWriter, r *http.Request) {
	sess, err := s.vaultSession(r)
	if err != nil {
		fail(w, err)
		return
	}
	log, err := sessions.LocalRecord(sess)
	if err != nil {
		fail(w, err)
		return
	}
	dir := filepath.Dir(log)
	switch r.URL.Query().Get("kind") {
	case "", "log":
	case "cwd":
		if !filepath.IsAbs(sess.CWD) {
			fail(w, invalid("会话没有工作目录"))
			return
		}
		dir, err = filepath.EvalSymlinks(sess.CWD)
		if err != nil {
			fail(w, err)
			return
		}
	default:
		fail(w, invalid("kind 只能是 log 或 cwd"))
		return
	}
	f, err := os.Open(dir)
	if err != nil {
		fail(w, err)
		return
	}
	defer f.Close()
	entries, err := f.ReadDir(201)
	if err != nil && !errors.Is(err, io.EOF) {
		fail(w, err)
		return
	}
	truncated := len(entries) > 200
	if truncated {
		entries = entries[:200]
	}
	type item struct {
		Name     string `json:"name"`
		Dir      bool   `json:"dir"`
		Selected bool   `json:"selected"`
	}
	items := make([]item, 0, min(200, len(entries)+1))
	if r.URL.Query().Get("kind") != "cwd" {
		items = append(items, item{filepath.Base(log), false, true})
	}
	for _, e := range entries {
		if filepath.Join(dir, e.Name()) == log && len(items) > 0 && items[0].Selected {
			continue
		}
		if len(items) == 200 {
			truncated = true
			break
		}
		items = append(items, item{e.Name(), e.IsDir(), filepath.Join(dir, e.Name()) == log})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Selected != items[j].Selected {
			return items[i].Selected
		}
		if items[i].Dir != items[j].Dir {
			return items[i].Dir
		}
		return items[i].Name < items[j].Name
	})
	writeJSON(w, http.StatusOK, map[string]any{"path": dir, "items": items, "truncated": truncated, "logPath": sess.Transcript})
}
