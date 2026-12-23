package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/rgdist/rgtest"
	"loom/internal/sessions"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func TestVaultOwner(t *testing.T) {
	root := t.TempDir()
	parent := workspace.Workspace{ID: "parent", Roots: []workspace.Root{{Path: root}}}
	child := workspace.Workspace{ID: "child", Roots: []workspace.Root{{Path: root + "/worktree"}}}
	for _, scopes := range [][]workspace.Workspace{{parent, child}, {child, parent}} {
		got, ctx := vaultOwner(root+"/worktree/src", vaultScopes(scopes))
		if got.ID != "child" || ctx != "root:"+root+"/worktree" {
			t.Fatalf("deepest owner: %+v %q", got, ctx)
		}
		got, _ = vaultOwner(root+"-neighbor", vaultScopes(scopes))
		if got.ID != "" {
			t.Fatal("prefix sibling incorrectly attributed")
		}
	}
	link := root + "-link"
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(link)
	got, ctx := vaultOwner(root+"/src", vaultScopes([]workspace.Workspace{{ID: "link", Roots: []workspace.Root{{Path: link}}}}))
	if got.ID != "link" || ctx != "root:"+link {
		t.Fatalf("canonical alias: %+v %s", got, ctx)
	}
}

func TestSessionVault(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root := sessionRoot(t, e, "vault")
	ws := e.workspace(root)
	for i := 0; i < 120; i++ {
		writeClaudeSession(t, e.home, root, fmt.Sprintf("vault-%03d", i), "indexed prompt needle", "Vault receipt")
	}
	outside := sessionRoot(t, e, "unassigned")
	orphan := writeClaudeSession(t, e.home, outside, "orphan", "other prompt", "Other receipt")
	empty := filepath.Join(e.home, ".claude", "projects", "-empty", "empty.jsonl")
	write(t, empty, `{"type":"system","sessionId":"empty","cwd":"`+root+`"}`+"\n")
	codex := filepath.Join(e.home, ".codex", "sessions", "2026", "11", "10", "rollout-vault-codex.jsonl")
	write(t, codex, `{"type":"session_meta","payload":{"id":"vault-codex","cwd":"`+root+`","source":"cli"}}`+"\n"+`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Codex needle"}]}}`+"\n")
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	type response struct {
		Sessions          []vaultRow
		Total, NextOffset int
		Scan              sessions.ScanStatus
	}
	var first, second response
	e.api("GET", "/api/sessions/vault?limit=100", nil, &first)
	if first.Total != 122 || len(first.Sessions) != 100 || first.NextOffset != 100 {
		t.Fatalf("first page: total=%d rows=%d next=%d", first.Total, len(first.Sessions), first.NextOffset)
	}
	e.api("GET", "/api/sessions/vault?offset=100&limit=100", nil, &second)
	if len(second.Sessions) != 22 || second.NextOffset != 0 {
		t.Fatalf("second: %+v", second)
	}
	seen := map[string]bool{}
	for _, row := range append(first.Sessions, second.Sessions...) {
		if seen[row.ID] {
			t.Fatal("duplicate page", row.ID)
		}
		seen[row.ID] = true
	}
	var filtered response
	e.api("GET", "/api/sessions/vault?engine=codex&ws="+ws, nil, &filtered)
	if len(filtered.Sessions) != 1 || filtered.Sessions[0].ID != "vault-codex" {
		t.Fatal("engine/workspace", filtered)
	}
	e.api("GET", "/api/sessions/vault?project=other", nil, &filtered)
	if len(filtered.Sessions) != 1 || filtered.Sessions[0].ID != "orphan" {
		t.Fatal("Other bucket", filtered)
	}
	e.api("GET", "/api/sessions/vault?hideEmpty=0&q=empty", nil, &filtered)
	if len(filtered.Sessions) != 1 || !filtered.Sessions[0].Empty {
		t.Fatal("empty toggle", filtered)
	}
	e.api("GET", "/api/sessions/vault?q=indexed&limit=20", nil, &filtered)
	if filtered.Total != 120 || len(filtered.Sessions) != 20 {
		t.Fatal("metadata search", filtered.Total)
	}
	for _, query := range []string{"limit=201", "offset=-1", "engine=gemini", "q=" + strings.Repeat("a", 2049)} {
		if got := e.do("GET", "/api/sessions/vault?"+query, nil, bearer); got.Code != 400 {
			t.Errorf("%s: %d", query, got.Code)
		}
	}
	var detail vaultDetails
	e.api("GET", "/api/sessions/vault-000/details?engine=claude", nil, &detail)
	if detail.ID != "vault-000" || detail.WS != ws || detail.FirstPrompt != "indexed prompt needle" || detail.RecentPrompt != detail.FirstPrompt || len(detail.LatestTurns) != 2 || !strings.Contains(detail.ResumeCommand, "--resume") || detail.LogPath == "" {
		t.Fatalf("details: %+v", detail)
	}
	log := e.do("GET", "/api/sessions/vault-000/log?engine=claude", nil, bearer, func(r *http.Request) { r.Header.Set("Range", "bytes=0-99") })
	if log.Code != 206 || log.Body.Len() != 100 || log.Header().Get("Content-Range") == "" {
		t.Fatalf("bounded log: %d %d", log.Code, log.Body.Len())
	}
	// A supplied path never overrides the indexed record identity.
	log = e.do("GET", "/api/sessions/vault-000/log?engine=claude&path="+url.QueryEscape(orphan), nil, bearer)
	if !strings.Contains(log.Body.String(), "vault-000") || strings.Contains(log.Body.String(), "other prompt") {
		t.Fatal("caller path changed transcript")
	}
	denied := e.do("DELETE", "/api/sessions/orphan", map[string]any{"engine": "claude"}, bearer)
	if denied.Code != 400 {
		t.Fatal("delete without confirmation", denied.Code)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatal(err)
	}
	var orphanDetail vaultDetails
	e.api("GET", "/api/sessions/orphan/details?engine=claude", nil, &orphanDetail)
	e.api("DELETE", "/api/sessions/orphan", map[string]any{"engine": "claude", "source": orphanDetail.Source, "confirm": true}, nil)
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("confirmed deletion", err)
	}
	var location struct {
		Path  string
		Items []struct {
			Name     string
			Selected bool
		}
	}
	e.api("GET", "/api/sessions/vault-000/location?engine=claude&kind=log", nil, &location)
	if len(location.Items) == 0 || !location.Items[0].Selected || location.Items[0].Name != "vault-000.jsonl" {
		t.Fatalf("reveal indexed log: %+v", location)
	}
	e.api("GET", "/api/sessions/vault-000/location?engine=claude&kind=cwd", nil, &location)
	if location.Path != root {
		t.Fatalf("working directory: %+v", location)
	}
	e.s.RG = func() string { return rgtest.Require(t) }
	var body response
	e.api("GET", "/api/sessions/vault?body=1&q=indexed%20needle&engine=claude&limit=25&offset=25", nil, &body)
	if len(body.Sessions) != 25 || body.Total != 120 || body.NextOffset != 50 {
		t.Fatalf("body pagination: total=%d next=%d rows=%d", body.Total, body.NextOffset, len(body.Sessions))
	}
	if len(body.Sessions[0].Matches) == 0 {
		t.Fatal("body snippets missing")
	}
	raw, _ := json.Marshal(first)
	if strings.Contains(string(raw), "logPath") || strings.Contains(string(raw), "transcript") {
		t.Fatal("list retains transcript bodies/paths")
	}
}

func TestVaultResumeNewTab(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	original := sessionRoot(t, e, "original")
	current := sessionRoot(t, e, "current")
	originalWS, currentWS := e.workspace(original), e.workspace(current)
	writeClaudeSession(t, e.home, original, "vault-resume", "continue this session", "original")
	e.api("POST", "/api/sessions/vault-resume/resume", map[string]any{"ws": currentWS, "engine": "claude", "newTab": true, "profile": "Fake CC"}, nil)
	var terms []terminalView
	e.api("GET", "/api/terminals", nil, &terms)
	if len(terms) != 1 || terms[0].WS != currentWS || terms[0].CWD != current || !strings.Contains(strings.Join(terms[0].Command, " "), "--resume vault-resume") {
		t.Fatalf("current-workspace resume: %+v", terms)
	}
	if terms[0].WS == originalWS {
		t.Fatal("new tab opened in source workspace")
	}
	var detail vaultDetails
	e.api("GET", "/api/sessions/vault-resume/details?engine=claude", nil, &detail)
	if detail.Terminal == "" || detail.TerminalWS != currentWS || detail.Deletable {
		t.Fatalf("live original pane / delete guard: %+v", detail)
	}
	denied := e.do("DELETE", "/api/sessions/vault-resume", map[string]any{"engine": "claude", "source": detail.Source, "confirm": true}, bearer)
	if denied.Code != 409 {
		t.Fatalf("active transcript deletion: %d %s", denied.Code, denied.Body.String())
	}
}

// A history drop on another context's tab strip opens the tab in that context
// and starts the CLI in that context's own directory: a task starts in its
// worktree, another root in that root. The client-supplied key still has to
// exist in this workspace and its root still resolves through the workspace.
func TestVaultResumeNewTabStartsInTheDroppedContext(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	container := t.TempDir()
	main := filepath.Join(container, "repos", "a", "main")
	write(t, filepath.Join(main, "a.txt"), "a\n")
	git(t, main, "init", "-q", "-b", "main")
	git(t, main, "add", "-A")
	git(t, main, "commit", "-qm", "init")
	taskRoot := filepath.Join(container, "repos", "a", "worktrees", "task")
	git(t, main, "worktree", "add", "-q", "-b", "task", taskRoot)
	otherRoot := filepath.Join(container, "other")
	if err := os.MkdirAll(otherRoot, 0755); err != nil {
		t.Fatal(err)
	}
	ws, err := workspacetest.Create(e.s.WS, "contexts", []workspace.Root{
		{Path: main}, {Path: taskRoot}, {Path: otherRoot},
	})
	if err != nil {
		t.Fatal(err)
	}
	idTask := "5f0c6a7e-2222-4000-8000-000000000001"
	idRoot := "5f0c6a7e-2222-4000-8000-000000000002"
	writeClaudeSession(t, e.home, main, idTask, "续接到任务上下文", "任务上下文续接")
	writeClaudeSession(t, e.home, main, idRoot, "续接到另一个 root", "其他 root 续接")

	resume := func(id, context string) (terminalView, int) {
		var term terminalView
		w := e.do("POST", "/api/sessions/"+id+"/resume", map[string]any{
			"ws": ws.ID, "engine": "claude", "newTab": true, "profile": "Fake CC", "context": context,
		}, bearer)
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &term); err != nil {
				t.Fatal(err)
			}
		}
		return term, w.Code
	}

	term, code := resume(idTask, "task:task")
	if code != http.StatusOK || term.Context != "task:task" || term.CWD != taskRoot {
		t.Fatalf("task context: code=%d %+v", code, term)
	}
	term, code = resume(idRoot, "root:"+otherRoot)
	if code != http.StatusOK || term.Context != "root:"+otherRoot || term.CWD != otherRoot {
		t.Fatalf("other root: code=%d %+v", code, term)
	}
	if _, code = resume(idTask, "task:nope"); code != http.StatusBadRequest {
		t.Fatalf("unknown task context accepted: %d", code)
	}
	if _, code = resume(idRoot, "root:"+container); code != http.StatusBadRequest {
		t.Fatalf("context outside the workspace accepted: %d", code)
	}
}

func TestSessionVaultPrompts(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root := sessionRoot(t, e, "prompt")
	e.workspace(root)
	first := "first line\n" + strings.Repeat("提示正文\n", 300)
	recent := "recent line\nkeep this line too"
	file := filepath.Join(e.home, ".claude", "projects", "-prompt", "full-prompts.jsonl")
	var content strings.Builder
	for _, text := range []string{first, recent} {
		line, err := json.Marshal(map[string]any{"type": "user", "sessionId": "full-prompts", "cwd": root, "message": map[string]any{"role": "user", "content": text}})
		if err != nil {
			t.Fatal(err)
		}
		content.Write(line)
		content.WriteByte('\n')
	}
	write(t, file, content.String())
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	var detail vaultDetails
	e.api("GET", "/api/sessions/full-prompts/details?engine=claude", nil, &detail)
	if detail.FirstPrompt != first || detail.RecentPrompt != recent || detail.FirstPromptTruncated || detail.RecentPromptTruncated {
		t.Fatalf("prompt copy lost source content: first=%q recent=%q", detail.FirstPrompt, detail.RecentPrompt)
	}
	list, _ := e.s.sessions.Snapshot()
	if len(list) != 1 || len([]rune(list[0].FirstPrompt)) > 501 || strings.Contains(list[0].FirstPrompt, "\n") {
		t.Fatal("full prompt leaked into compact list index")
	}
}

func TestVaultLegacyAttribution(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "owner")
	child := filepath.Join(root, "nested")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	parentWS := e.workspace(root)
	childWS := e.workspace(child)
	writeClaudeSession(t, e.home, child, "deep-owner", "nested prompt", "nested")
	var list []sessionView
	e.api("GET", "/api/sessions?all=1&ws="+parentWS, nil, &list)
	if len(list) != 1 || list[0].WS != childWS || list[0].Context != "root:"+child {
		t.Fatalf("legacy caller diverges from Vault owner: %+v", list)
	}
}

// The tab redesign retains the existing multi-repository current-task scope.
// Filter before pagination and rg, even when a parent folder owns all roots.
func TestVaultCurrentTask(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	ws := e.projectFixture(c, "task-history")
	roots := []string{filepath.Join(c, "repos/a/worktrees/feat"), filepath.Join(c, "repos/b/worktrees/feat"), filepath.Join(c, "repos/a/main"), filepath.Join(c, "repos/flat/svc")}
	for i, root := range roots {
		writeClaudeSession(t, e.home, root, fmt.Sprintf("task-%d", i), "TASKNEEDLE shared query", "answer")
	}
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.s.RG = func() string { return rgtest.Require(t) }
	type response struct {
		Sessions          []vaultRow
		Total, NextOffset int
	}
	for _, body := range []string{"", "&body=1&q=TASKNEEDLE"} {
		var first, second response
		query := "/api/sessions/vault?ws=" + ws.ID + "&task=feat&limit=1" + body
		e.api("GET", query, nil, &first)
		e.api("GET", query+"&offset=1", nil, &second)
		if first.Total != 2 || len(first.Sessions) != 1 || first.NextOffset != 1 || second.Total != 2 || len(second.Sessions) != 1 || second.NextOffset != 0 {
			t.Fatalf("task paging %s: %+v / %+v", body, first, second)
		}
		seen := map[string]bool{}
		for _, row := range append(first.Sessions, second.Sessions...) {
			seen[row.ID] = true
		}
		if !seen["task-0"] || !seen["task-1"] || len(seen) != 2 {
			t.Fatalf("task leaks other roots: %+v", seen)
		}
	}
	if got := e.do("GET", "/api/sessions/vault?task=feat", nil, bearer); got.Code != 400 {
		t.Fatalf("unscoped task query: %d", got.Code)
	}
	var absent response
	e.api("GET", "/api/sessions/vault?ws="+ws.ID+"&task=missing", nil, &absent)
	if absent.Total != 0 {
		t.Fatalf("unknown task leaks sessions: %+v", absent)
	}
}

// A wrapper with no declared native home is nevertheless the actual reader
// of its indexed transcript. Detail navigation and resume exclusion agree.
func TestVaultLiveTranscriptOwner(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root := sessionRoot(t, e, "wrapper-owner")
	ws := e.workspace(root)
	file := writeClaudeSession(t, e.home, root, "wrapper-owned", "wrapper question", "wrapper answer")
	var terminal terminalView
	e.api("POST", "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC"}, &terminal)
	entry, err := e.s.agents.entry(terminal.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	// The edit below must be the last write to the snapshot: the first read
	// finishes by replacing it, and a later refresh (LoadEvery, one second)
	// rebuilds it from the real transcript, either of which a loaded machine
	// reaches before the request. Wait for the read, then keep the view cached.
	for deadline := time.Now().Add(10 * time.Second); !e.s.agents.ensureLoadedBy(terminal.Agent.Run, time.Now().Add(firstLoadWait)); {
		if time.Now().After(deadline) {
			t.Fatal("the run's first read never finished")
		}
	}
	e.s.setLoadEvery(time.Hour)
	entry.mu.Lock()
	entry.manifest.NativeHome = ""
	entry.manifest.RootSessionID = ""
	entry.manifest.Profile.Command = "wrapper-with-no-native-home"
	entry.snap.Agents = []model.Agent{{ID: "root", Source: file}}
	entry.mu.Unlock()
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	var detail vaultDetails
	eventually(t, "live wrapper terminal ownership", func() bool {
		e.api("GET", "/api/sessions/wrapper-owned/details?engine=claude", nil, &detail)
		return detail.Terminal == terminal.ID && detail.TerminalWS == ws && !detail.Deletable
	})
	refused := e.do("POST", "/api/sessions/wrapper-owned/resume", map[string]any{"ws": ws, "engine": "claude", "profile": "Fake CC"}, bearer)
	if refused.Code != 409 {
		t.Fatalf("wrapper second writer: %d %s", refused.Code, refused.Body)
	}
}

func TestSessionVaultQueryMultilineAndFields(t *testing.T) {
	t.Parallel()
	row := vaultRow{
		Session: sessions.Session{
			Engine:       "claude",
			ID:           "Sess-ID-42",
			Title:        "Alpha Title",
			FirstPrompt:  "Beta First",
			RecentPrompt: "Gamma Recent",
			CWD:          "/work/DeltaDir",
			Updated:      time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC),
		},
	}
	cases := []struct {
		name  string
		query string
		want  bool
	}{
		{"title", "alpha", true},
		{"firstPrompt", "beta first", true},
		{"recentPrompt", "GAMMA", true},
		{"cwd", "deltadir", true},
		{"id", "sess-id-42", true},
		{"miss", "epsilon", false},
		{"multiline_title_first", "title\nbeta", true},
		{"multiline_first_recent", "first\ngamma", true},
		{"multiline_cwd_id", "deltadir\nsess-id", true},
		{"multiline_miss", "alpha\ngamma", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := url.Values{"q": {tc.query}}
			f := newVaultFilter(q, true, time.Time{})
			if got := vaultMatches(row, f); got != tc.want {
				t.Fatalf("vaultMatches(%q) = %v, want %v (hasNewline=%v)", tc.query, got, tc.want, f.queryHasNewline)
			}
		})
	}
}

func TestSessionVaultFavoritesAndEndFilterIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "fav-end-iso")
	writeClaudeSession(t, home, root, "fav-ok", "FAVENDNEEDLE", "favorited ended")
	writeClaudeSession(t, home, root, "nonfav-corrupt", "FAVENDNEEDLE", "non-favorited corrupt")
	zero := 0
	vaultEndRun(t, "fav-ok", vaultEndAt, vaultEndedRuntime(model.EndExit, &zero, vaultEndAt))
	badRun := vaultEndRun(t, "nonfav-corrupt", vaultEndAt, model.Runtime{})
	if err := store.WriteFile(badRun.ID, "runtime.json", []byte("{broken")); err != nil {
		t.Fatal(err)
	}
	vaultEndScan(t, s)
	list, _ := s.sessions.Snapshot()
	favSource := ""
	for _, sess := range list {
		if sess.ID == "fav-ok" {
			favSource = sessions.SessionSource(sess)
			break
		}
	}
	if favSource == "" {
		t.Fatal("missing fav-ok session in snapshot")
	}
	if err := s.sessions.SetFavorite(context.Background(), "claude", "fav-ok", favSource, true); err != nil {
		t.Fatal(err)
	}
	// With favorites=1, non-favorite rows must be rejected BEFORE vaultReadEnd,
	// so the excluded row's corrupt runtime.json never fails the query.
	got := decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?favorites=1&end=any"))
	if got.Total != 1 || len(got.Sessions) != 1 || got.Sessions[0].ID != "fav-ok" || !got.Sessions[0].Favorite || got.Sessions[0].Source != favSource {
		t.Fatalf("favorites=1&end=any: %+v", got)
	}
	// Without favorites=1, the corrupt runtime.json must still fail the query.
	if w := vaultBodyRequest(s, "/api/sessions/vault?end=any"); w.Code != http.StatusInternalServerError {
		t.Fatalf("unfiltered end=any hid corrupt runtime: %d %s", w.Code, w.Body.String())
	}
}

func TestSessionVaultEndedDuplicateIDSourceTieBreak(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "end-dup-source")
	const id = "dup-end-source"
	for i := range 4 {
		p := writeClaudeSession(t, home, filepath.Join(root, fmt.Sprintf("dir-%d", i)), id, "DUPNEEDLE", "dup")
		if err := os.Chtimes(p, vaultEndAt, vaultEndAt); err != nil {
			t.Fatal(err)
		}
	}
	zero := 0
	vaultEndRun(t, id, vaultEndAt, vaultEndedRuntime(model.EndExit, &zero, vaultEndAt))
	vaultEndScan(t, s)
	got := decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?end=any"))
	if got.Total != 4 || len(got.Sessions) != 4 {
		t.Fatalf("end=any duplicate IDs: total=%d rows=%d", got.Total, len(got.Sessions))
	}
	sources := make([]string, 0, len(got.Sessions))
	for _, row := range got.Sessions {
		if row.Source == "" {
			t.Fatalf("missing Source on row %+v", row)
		}
		sources = append(sources, row.Source)
	}
	if !sort.StringsAreSorted(sources) {
		t.Fatalf("duplicate-ID ended rows not sorted by Source: %v", sources)
	}
	for i := 1; i < len(sources); i++ {
		if sources[i] == sources[i-1] {
			t.Fatalf("expected distinct Sources: %v", sources)
		}
	}
	// Verify serveBodyHits returns non-nil empty slice on empty hits and ignores missing keys safely.
	empty := s.serveBodyHits(got.Sessions, &vaultBodyEntry{}, 0, 10)
	if empty == nil || len(empty) != 0 {
		t.Fatalf("serveBodyHits empty = %#v", empty)
	}
	missing := s.serveBodyHits(got.Sessions, &vaultBodyEntry{hits: []vaultBodyHit{{source: "nonexistent"}}}, 0, 10)
	if len(missing) != 1 || missing[0].ID != "" {
		t.Fatalf("serveBodyHits missing key indexed filtered[0]: %+v", missing)
	}
}

func TestNewHistoryTurn(t *testing.T) {
	snap := func(path, id string) model.Snapshot {
		return model.Snapshot{Observed: true, Agents: []model.Agent{{
			Source: path, UserTurns: []model.Entry{{NativeID: id}},
		}}}
	}
	var initial model.Snapshot
	current := snap("/a", "one")
	if newHistoryTurn(initial, initial) || newHistoryTurn(initial, snap("", "one")) {
		t.Fatal("empty or waiting snapshots should reuse history")
	}
	if !newHistoryTurn(initial, current) || !newHistoryTurn(current, snap("/b", "one")) || !newHistoryTurn(current, snap("/a", "two")) {
		t.Fatal("initial load, session change and a new prompt at the retention limit must refresh history")
	}
	tool := snap("/a", "one")
	tool.Agents[0].Seen = time.Now()
	tool.Agents[0].Activity = "tool output"
	if newHistoryTurn(current, tool) {
		t.Fatal("tool activity discarded the warm history snapshot")
	}
}

func TestSessionVaultAndCleanupPlanTaskScopeFollowsTaskGrouping(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	a, b := e.repos()
	wa := filepath.Join(e.home, "repos", "a", "worktrees", "sd-trace-a")
	wb := filepath.Join(e.home, "wts", "sd-trace-b")
	wc := filepath.Join(e.home, "wts", "old-task")
	git(t, a, "worktree", "add", "-q", "-b", "trace/sd", wa)
	git(t, b, "worktree", "add", "-q", "-b", "trace/sd", wb)
	git(t, a, "worktree", "add", "-q", "-b", "feat/old", wc)

	var v wsView
	e.createProject("task-vault", []string{a, b}, &v)
	e.s.StartLinkedWorktrees()

	hasTaskRoots := func(name string, want ...string) bool {
		sort.Strings(want)
		for _, task := range e.wsRoots(v.ID).Tasks {
			if task.Name != name {
				continue
			}
			got := append([]string(nil), task.Roots...)
			sort.Strings(got)
			if len(got) != len(want) {
				return false
			}
			for i := range want {
				if got[i] != want[i] {
					return false
				}
			}
			return true
		}
		return false
	}
	eventually(t, "linked worktree task groups", func() bool {
		return hasTaskRoots("sd", wa, wb) && hasTaskRoots("old-task", wc)
	})

	// Manually reassign wc from its directory task name ("old-task") to "reassigned-task".
	if _, err := e.s.WS.SetTaskOf(v.ID, wc, "reassigned-task"); err != nil {
		t.Fatalf("SetTaskOf: %v", err)
	}
	if !hasTaskRoots("reassigned-task", wc) {
		t.Fatalf("reassigned-task missing wc after SetTaskOf: %+v", e.wsRoots(v.ID).Tasks)
	}

	writeClaudeSession(t, e.home, wa, "sess-branch-a", "branch prompt a", "Branch A")
	writeClaudeSession(t, e.home, wb, "sess-branch-b", "branch prompt b", "Branch B")
	writeClaudeSession(t, e.home, wc, "sess-reassigned", "reassigned prompt", "Reassigned")
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}

	vaultIDs := func(task string) []string {
		t.Helper()
		var resp struct {
			Sessions []vaultRow `json:"sessions"`
			Total    int        `json:"total"`
		}
		e.api("GET", "/api/sessions/vault?ws="+url.QueryEscape(v.ID)+"&task="+url.QueryEscape(task), nil, &resp)
		ids := make([]string, 0, len(resp.Sessions))
		for _, row := range resp.Sessions {
			ids = append(ids, row.ID)
		}
		sort.Strings(ids)
		return ids
	}

	cleanupIDs := func(task string) []string {
		t.Helper()
		var plan sessionCleanupPlanView
		e.api("POST", "/api/sessions/cleanup-plans?ws="+url.QueryEscape(v.ID)+"&task="+url.QueryEscape(task)+"&hideEmpty=0", nil, &plan)
		ids := make([]string, 0, len(plan.Entries))
		for _, entry := range plan.Entries {
			ids = append(ids, entry.ID)
		}
		sort.Strings(ids)
		return ids
	}

	equalStrings := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range want {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	// Branch-linked cross-repo task group ("sd") includes both wa and wb.
	if got := vaultIDs("sd"); !equalStrings(got, []string{"sess-branch-a", "sess-branch-b"}) {
		t.Fatalf("vault task=sd = %v, want [sess-branch-a sess-branch-b]", got)
	}
	if got := cleanupIDs("sd"); !equalStrings(got, []string{"sess-branch-a", "sess-branch-b"}) {
		t.Fatalf("cleanup-plan task=sd = %v, want [sess-branch-a sess-branch-b]", got)
	}

	// Reassigned worktree appears under its new task and NOT under its old directory name.
	if got := vaultIDs("reassigned-task"); !equalStrings(got, []string{"sess-reassigned"}) {
		t.Fatalf("vault task=reassigned-task = %v, want [sess-reassigned]", got)
	}
	if got := cleanupIDs("reassigned-task"); !equalStrings(got, []string{"sess-reassigned"}) {
		t.Fatalf("cleanup-plan task=reassigned-task = %v, want [sess-reassigned]", got)
	}
	if got := vaultIDs("old-task"); len(got) != 0 {
		t.Fatalf("vault task=old-task = %v, want empty after reassignment", got)
	}
	if got := cleanupIDs("old-task"); len(got) != 0 {
		t.Fatalf("cleanup-plan task=old-task = %v, want empty after reassignment", got)
	}
}
