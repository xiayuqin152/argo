package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/rgdist/rgtest"
	"loom/internal/sessions"
)

func newSearchTestServer(t *testing.T) *Server {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	ix := sessions.New(sessions.Options{CacheDir: filepath.Join(base, "cache")})
	return &Server{sessions: ix, sessionSearchSlots: make(chan struct{}, 2), RG: func() string { return "/bin/true" }}
}

func searchRequest(t *testing.T, s *Server, target string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.searchSessions(rec, httptest.NewRequest(http.MethodGet, target, nil))
	var body map[string]any
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
	}
	return rec, body
}

func TestSessionSearchRejectsShortQueriesAndBadParameters(t *testing.T) {
	if isolate(t) {
		return
	}
	s := newSearchTestServer(t)
	for _, target := range []string{
		"/api/sessions/search?q=a",
		"/api/sessions/search?q=%20a%20",
		"/api/sessions/search?q=ab&limit=0",
		"/api/sessions/search?q=ab&limit=201",
		"/api/sessions/search?q=ab&engine=other",
		"/api/sessions/search?q=%28&regex=1",
	} {
		rec, body := searchRequest(t, s, target)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d %s", target, rec.Code, rec.Body.String())
		}
		if body["error"] == "" {
			t.Fatalf("%s: no Chinese error: %s", target, rec.Body.String())
		}
	}
}

func TestSessionSearchWithoutRipgrepIs503(t *testing.T) {
	if isolate(t) {
		return
	}
	s := newSearchTestServer(t)
	s.RG = func() string { return "" }
	rec, body := searchRequest(t, s, "/api/sessions/search?q=ab")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	if body["error"] == "" {
		t.Fatal("503 has no message")
	}
}

func TestSessionSearchConcurrencyLimitIs429(t *testing.T) {
	if isolate(t) {
		return
	}
	s := newSearchTestServer(t)
	s.sessionSearchSlots <- struct{}{}
	s.sessionSearchSlots <- struct{}{}
	rec, body := searchRequest(t, s, "/api/sessions/search?q=ab")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" || body["error"] == "" {
		t.Fatalf("429 without Retry-After/error: %v %s", rec.Header(), rec.Body.String())
	}
}

func TestSessionSearchReturnsAggregatedSessions(t *testing.T) {
	if isolate(t) {
		return
	}
	rg := rgtest.Require(t) // before newSearchTestServer moves HOME
	s := newSearchTestServer(t)
	home, _ := os.UserHomeDir()
	path := filepath.Join(home, ".claude", "projects", "-work-proj", "5f0c6a7e-0000-4000-8000-000000000201.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	records := `{"type":"user","sessionId":"5f0c6a7e-0000-4000-8000-000000000201","cwd":"/work/proj","timestamp":"2026-11-01T10:00:00Z","uuid":"u1","message":{"content":"搜索全文 NEEDLE"}}` + "\n" +
		`{"type":"assistant","sessionId":"5f0c6a7e-0000-4000-8000-000000000201","cwd":"/work/proj","timestamp":"2026-11-01T10:00:01Z","uuid":"a1","message":{"content":[{"type":"text","text":"答案 NEEDLE 在这里"}]}}` + "\n" +
		`{"type":"ai-title","sessionId":"5f0c6a7e-0000-4000-8000-000000000201","aiTitle":"全文搜索"}` + "\n"
	if err := os.WriteFile(path, []byte(records), 0600); err != nil {
		t.Fatal(err)
	}
	s.RG = func() string { return rg }
	rec, body := searchRequest(t, s, "/api/sessions/search?q=NEEDLE&limit=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	list, _ := body["sessions"].([]any)
	if len(list) != 1 {
		t.Fatalf("sessions: %s", rec.Body.String())
	}
	session := list[0].(map[string]any)
	if session["engine"] != "claude" || session["id"] != "5f0c6a7e-0000-4000-8000-000000000201" || session["title"] != "全文搜索" {
		t.Fatalf("session: %v", session)
	}
	matches, _ := session["matches"].([]any)
	if len(matches) != 2 {
		t.Fatalf("matches: %v", session["matches"])
	}
	for _, raw := range matches {
		m := raw.(map[string]any)
		ranges, _ := m["ranges"].([]any)
		if len(ranges) == 0 || m["snippet"] == "" {
			t.Fatalf("match without snippet/ranges: %v", m)
		}
	}
}

// FT50-01: a history snippet of a 续跑 Argo typed into a run on that session
// (its sentence, FT100-04) is labelled; the same text the user typed outside
// the window, a plain 「继续」 and other sessions are not.
func TestSessionSearchMarksArgoContinue(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	if err := store.Create(model.Manifest{ID: "r1", RootSessionID: "s1", NativeHome: home, Profile: model.Profile{Engine: "claude"}}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	const sentence = "上一轮在 10:00 因「API Error: 503」中断（不是我让你停的），请从中断处接着做；中断前最后一步若是命令或改文件，先确认它是否已完成"
	if err := store.AppendAutoInput("r1", model.AutoInput{At: t0, Text: sentence, Reason: model.AutoErrorResume, Error: "503"}); err != nil {
		t.Fatal(err)
	}
	match := func(at time.Time) sessions.SearchMatch {
		return sessions.SearchMatch{Role: "user", At: at, Snippet: sentence}
	}
	result := sessions.SearchResult{Sessions: []sessions.SearchSession{
		{Engine: "claude", ID: "s1", Home: home, Matches: []sessions.SearchMatch{match(t0.Add(time.Second)), match(t0.Add(time.Minute)), {Role: "user", At: t0.Add(time.Second), Snippet: "继续"}}},
		{Engine: "claude", ID: "s2", Home: home, Matches: []sessions.SearchMatch{match(t0.Add(time.Second))}},
		{Engine: "codex", ID: "s1", Home: home, Matches: []sessions.SearchMatch{match(t0.Add(time.Second))}},
		{Engine: "claude", ID: "s1", Home: t.TempDir(), Matches: []sessions.SearchMatch{match(t0.Add(time.Second))}},
	}}
	markAutoMatches(&result, new(canonicalHomes))
	got := []string{result.Sessions[0].Matches[0].By, result.Sessions[0].Matches[1].By, result.Sessions[1].Matches[0].By, result.Sessions[2].Matches[0].By, result.Sessions[0].Matches[2].By}
	if got[0] != "argo" || got[1] != "" || got[2] != "" || got[3] != "" || got[4] != "" || result.Sessions[3].Matches[0].By != "" {
		t.Fatalf("by = %q", got)
	}
	if m := result.Sessions[0].Matches[0]; m.Reason != model.AutoErrorResume || m.Error != "503" {
		t.Fatalf("label fields = %+v", m)
	}
	// Whatever the text Argo typed (an older 「继续」, a later wording), its
	// record decides (BG373-01): no list of sentence shapes.
	var other sessions.SearchResult
	for i, text := range []string{"继续", "接着做完剩下的"} {
		run, sid := fmt.Sprintf("w%d", i), fmt.Sprintf("ws%d", i)
		if err := store.Create(model.Manifest{ID: run, RootSessionID: sid, NativeHome: home, Profile: model.Profile{Engine: "claude"}}); err != nil {
			t.Fatal(err)
		}
		if err := store.AppendAutoInput(run, model.AutoInput{At: t0, Text: text, Reason: model.AutoErrorResume}); err != nil {
			t.Fatal(err)
		}
		other.Sessions = append(other.Sessions, sessions.SearchSession{Engine: "claude", ID: sid, Home: home, Matches: []sessions.SearchMatch{{Role: "user", At: t0.Add(time.Second), Snippet: text}}})
	}
	markAutoMatches(&other, new(canonicalHomes))
	if a, b := other.Sessions[0].Matches[0].By, other.Sessions[1].Matches[0].By; a != "argo" || b != "argo" {
		t.Fatalf("records of other wordings: %q %q", a, b)
	}
}

// BG373-01: a session's records are read once and reused while the run
// files are unchanged; a new record, or a file that becomes readable again,
// is picked up by the next search. An unreadable record labels nothing.
func TestSessionSearchCachesAutoInputsPerSession(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	if err := store.Create(model.Manifest{ID: "r1", RootSessionID: "s1", NativeHome: home, Profile: model.Profile{Engine: "claude"}}); err != nil {
		t.Fatal(err)
	}
	reads := 0
	old := readAutoInputs
	t.Cleanup(func() { readAutoInputs = old })
	readAutoInputs = func(run string) ([]model.AutoInput, error) { reads++; return old(run) }
	t0 := time.Date(2026, 11, 7, 2, 0, 0, 0, time.UTC)
	search := func(text string, at time.Time) string {
		r := sessions.SearchResult{Sessions: []sessions.SearchSession{{Engine: "claude", ID: "s1", Home: home, Matches: []sessions.SearchMatch{{Role: "user", At: at, Snippet: text}}}}}
		markAutoMatches(&r, new(canonicalHomes))
		return r.Sessions[0].Matches[0].By
	}
	if err := store.AppendAutoInput("r1", model.AutoInput{At: t0, Text: "一", Reason: model.AutoErrorResume}); err != nil {
		t.Fatal(err)
	}
	if search("一", t0.Add(time.Second)) != "argo" || search("一", t0.Add(time.Second)) != "argo" || reads != 1 {
		t.Fatalf("two searches read the records %d times", reads)
	}
	// A record written since (another 续跑) is seen.
	if err := store.AppendAutoInput("r1", model.AutoInput{At: t0.Add(time.Hour), Text: "二", Reason: model.AutoErrorResume}); err != nil {
		t.Fatal(err)
	}
	if search("二", t0.Add(time.Hour+time.Second)) != "argo" || reads != 2 {
		t.Fatalf("after a new record: reads %d", reads)
	}
	// Unreadable (size and mtime unchanged): nothing labelled and nothing
	// cached, so readable again it is labelled.
	if os.Getuid() == 0 {
		t.Skip("root reads a 0000 file")
	}
	dir, _ := store.Dir("r1")
	path := filepath.Join(dir, store.AutoInputsFile)
	clear(autoInputCache.m)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if by := search("二", t0.Add(time.Hour+time.Second)); by != "" {
		t.Fatalf("unreadable records labelled %q", by)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if by := search("二", t0.Add(time.Hour+time.Second)); by != "argo" {
		t.Fatalf("records readable again: %q", by)
	}
}

// FT10-02: running=1 reads only the sessions live Agent terminals run (of
// ws when given); every search names the live run of a session and, per
// match, the user turn that holds it.
func TestSessionSearchNamesLiveRunsAndTheirTurns(t *testing.T) {
	if isolate(t) {
		return
	}
	rg := rgtest.Require(t)
	e := newEnv(t)
	fakeAgent(t, e)
	e.s.RG = func() string { return rg }
	root := sessionRoot(t, e, "live")
	ws := e.workspace(root)
	other := e.workspace(sessionRoot(t, e, "elsewhere"))
	liveID := "5f0c6a7e-6666-4000-8000-000000000001"
	rec := func(typ, uuid, at, content string) string {
		return `{"type":"` + typ + `","sessionId":"` + liveID + `","cwd":"` + root + `","timestamp":"2026-11-06T09:00:` + at + `Z","uuid":"` + uuid + `","message":{"role":"` + typ + `","content":` + content + `}}` + "\n"
	}
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), liveID+".jsonl"),
		rec("user", "u1", "00.100", `"第一问"`)+
			rec("assistant", "a1", "01.200", `[{"type":"text","text":"结论 LIVENEEDLE 在这里"}]`)+
			rec("user", "u2", "02.300", `"再看 LIVENEEDLE"`)+
			rec("assistant", "a2", "03.400", `[{"type":"text","text":"好"}]`))
	writeClaudeSession(t, e.home, root, "5f0c6a7e-6666-4000-8000-000000000002", "旧的 LIVENEEDLE", "旧会话")
	if w := e.do(http.MethodPost, "/api/sessions/"+liveID+"/resume", map[string]any{"ws": ws}, bearer); w.Code != http.StatusOK {
		t.Fatalf("resume: %d %s", w.Code, w.Body)
	}
	var res sessions.SearchResult
	e.api(http.MethodGet, "/api/sessions/search?q=LIVENEEDLE&running=1&ws="+ws, nil, &res)
	if len(res.Sessions) != 1 || res.Sessions[0].ID != liveID {
		t.Fatalf("running=1 lists only the live session: %+v", res.Sessions)
	}
	s := res.Sessions[0]
	if s.Run == "" || s.Terminal == "" || s.RunWS != ws {
		t.Fatalf("live run not named: %+v", s)
	}
	prompts := map[string]string{}
	for _, m := range s.Matches {
		prompts[m.Role] = m.Prompt
	}
	if prompts["assistant"] != "u1" || prompts["user"] != "u2" {
		t.Fatalf("turn of each match: %+v", s.Matches)
	}
	e.s.RG = func() string { return "" } // no live Agent there: answered without ripgrep
	e.api(http.MethodGet, "/api/sessions/search?q=LIVENEEDLE&running=1&ws="+other, nil, &res)
	if len(res.Sessions) != 0 {
		t.Fatalf("another workspace's live Agents only: %+v", res.Sessions)
	}
	if w := e.do(http.MethodGet, "/api/sessions/search?q=LIVENEEDLE&running=1&ws="+ws, nil, bearer); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("a live Agent here still needs ripgrep: %d %s", w.Code, w.Body)
	}
	e.s.RG = func() string { return rg }
	e.api(http.MethodGet, "/api/sessions/search?q=LIVENEEDLE&ws="+ws, nil, &res)
	named := map[string]string{}
	for _, s := range res.Sessions {
		named[s.ID] = s.Terminal
	}
	if len(named) != 2 || named[liveID] == "" || named["5f0c6a7e-6666-4000-8000-000000000002"] != "" {
		t.Fatalf("history search names the live run only: %+v", res.Sessions)
	}
}

// FT10-02: a live run owns a session when it reads that transcript (a
// wrapper CLI declares no native home) or when the resume rule binds it.
func TestLiveRunOwnsSessionByTranscriptOrResumeRule(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	wrapper := model.Profile{Name: "w", Engine: "claude", Command: "wrapcc"}
	l := liveRuns{
		{m: model.Manifest{ID: "by-file", Profile: wrapper}, source: "/h/.claude/projects/p/s1.jsonl", terminal: "t1"},
		{m: model.Manifest{ID: "by-id", RootSessionID: "s2", NativeHome: home, Profile: wrapper}, terminal: "t2"},
	}
	for _, c := range []struct {
		name string
		sess sessions.Session
		want string
	}{
		{"reads the transcript, no home declared", sessions.Session{Engine: "claude", ID: "s1", Transcript: "/h/.claude/projects/p/s1.jsonl"}, "by-file"},
		{"same file, other engine", sessions.Session{Engine: "codex", ID: "s1", Transcript: "/h/.claude/projects/p/s1.jsonl"}, ""},
		{"resume rule: id and home", sessions.Session{Engine: "claude", ID: "s2", Home: home, Transcript: "/x/s2.jsonl"}, "by-id"},
		{"same id, other home", sessions.Session{Engine: "claude", ID: "s2", Home: t.TempDir(), Transcript: "/y/s2.jsonl"}, ""},
	} {
		o, ok := l.owner(c.sess)
		if got := map[bool]string{true: o.run}[ok]; got != c.want {
			t.Fatalf("%s: owner %q, want %q", c.name, got, c.want)
		}
	}
}

// BG298-01: with ptyd down (its socket gone, as during a restart) the
// history search still searches, as if no session were live; only the
// live-only search (running=1) reports that it could not look.
func TestSessionSearchWithoutPtydStillSearchesHistory(t *testing.T) {
	if isolate(t) {
		return
	}
	rg := rgtest.Require(t)
	e := newEnv(t)
	e.s.RG = func() string { return rg }
	root := sessionRoot(t, e, "noptyd")
	ws := e.workspace(root)
	id := "5f0c6a7e-8888-4000-8000-000000000001"
	writeClaudeSession(t, e.home, root, id, "排查 PTYDOWN", "ptyd 重启时")
	e.s.PTY = &ptyd.Client{Socket: filepath.Join(t.TempDir(), "gone.sock")}
	var res sessions.SearchResult
	e.api(http.MethodGet, "/api/sessions/search?q=PTYDOWN&ws="+ws, nil, &res)
	if len(res.Sessions) != 1 || res.Sessions[0].ID != id || res.Sessions[0].Run != "" {
		t.Fatalf("history search without ptyd: %+v", res.Sessions)
	}
	w := e.do(http.MethodGet, "/api/sessions/search?q=PTYDOWN&running=1&ws="+ws, nil, bearer)
	var body struct{ Error string }
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusServiceUnavailable || body.Error == "" {
		t.Fatalf("running=1 without ptyd: %d %s", w.Code, w.Body)
	}
}

func TestSessionSearchLiveRunIndexParityAndTieBreak(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	realHome := t.TempDir()
	linkHome := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatal(err)
	}
	// Run whose binding.json moved it from root-a to cur-b.
	boundManifest := model.Manifest{
		ID:            "run-bound",
		RootSessionID: "root-a",
		NativeHome:    linkHome,
		Profile:       model.Profile{Name: "c", Engine: "claude"},
	}
	if err := store.Create(boundManifest); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(boundManifest.ID, "binding.json", providers.Binding{
		SessionID:  "cur-b",
		Transcript: filepath.Join(realHome, "projects", "p", "cur-b.jsonl"),
	}); err != nil {
		t.Fatal(err)
	}

	otherProfile := model.Profile{Name: "custom", Engine: "other"}
	claudeProfile := model.Profile{Name: "c", Engine: "claude"}

	runs := liveRuns{
		// idx 0: unresolved home for engine "other", matches ID "tie-other" (triggers error path)
		{m: model.Manifest{ID: "unresolved-0", RootSessionID: "tie-other", Profile: otherProfile}, terminal: "t0", ws: "w0"},
		// idx 1: matches "tie-other" by transcript source
		{m: model.Manifest{ID: "source-1", Profile: otherProfile}, source: "/x/tie-other.jsonl", terminal: "t1", ws: "w1"},
		// idx 2: matches "tie-1" by session ID (earlier than idx 3 source)
		{m: model.Manifest{ID: "id-first-2", RootSessionID: "tie-1", NativeHome: linkHome, Profile: claudeProfile}, terminal: "t2", ws: "w2"},
		// idx 3: matches "tie-1" by transcript source (later than idx 2)
		{m: model.Manifest{ID: "source-later-3", Profile: claudeProfile}, source: "/x/tie-1.jsonl", terminal: "t3", ws: "w3"},
		// idx 4: matches "tie-2" by transcript source (earlier than idx 5 ID)
		{m: model.Manifest{ID: "source-first-4", Profile: claudeProfile}, source: "/x/tie-2.jsonl", terminal: "t4", ws: "w4"},
		// idx 5: matches "tie-2" by session ID (later than idx 4)
		{m: model.Manifest{ID: "id-later-5", RootSessionID: "tie-2", NativeHome: realHome, Profile: claudeProfile}, terminal: "t5", ws: "w5"},
		// idx 6: duplicate source of idx 4 (idx 4 must win)
		{m: model.Manifest{ID: "source-dup-6", Profile: claudeProfile}, source: "/x/./tie-2.jsonl", terminal: "t6", ws: "w6"},
		// idx 7: run with binding.json moved from root-a to cur-b and symlinked NativeHome
		{m: boundManifest, terminal: "t7", ws: "w7"},
	}

	ix := runs.index()
	cases := []struct {
		name string
		sess sessions.Session
		want string
	}{
		{"unresolved idx 0 falls through to source idx 1", sessions.Session{Engine: "other", ID: "tie-other", Home: realHome, Transcript: "/x/tie-other.jsonl"}, "source-1"},
		{"unresolved idx 0 with no source match returns empty", sessions.Session{Engine: "other", ID: "tie-other", Home: realHome, Transcript: "/x/other.jsonl"}, ""},
		{"empty sess.Home fails MatchesNativeSession", sessions.Session{Engine: "claude", ID: "tie-1", Home: "", Transcript: "/x/other.jsonl"}, ""},
		{"earlier ID beats later source", sessions.Session{Engine: "claude", ID: "tie-1", Home: realHome, Transcript: "/x/tie-1.jsonl"}, "id-first-2"},
		{"earlier source beats later ID and duplicate source", sessions.Session{Engine: "claude", ID: "tie-2", Home: realHome, Transcript: "/x/tie-2.jsonl"}, "source-first-4"},
		{"binding root session via symlink home", sessions.Session{Engine: "claude", ID: "root-a", Home: realHome, Transcript: "/x/root-a.jsonl"}, "run-bound"},
		{"binding current session via symlink home", sessions.Session{Engine: "claude", ID: "cur-b", Home: realHome, Transcript: "/x/cur-b.jsonl"}, "run-bound"},
		{"binding current session wrong home", sessions.Session{Engine: "claude", ID: "cur-b", Home: t.TempDir(), Transcript: "/x/cur-b.jsonl"}, ""},
	}
	for _, tc := range cases {
		wantOwner, wantOK := runs.owner(tc.sess)
		gotOwner, gotOK := ix.owner(tc.sess)
		if gotOK != wantOK || gotOwner != wantOwner {
			t.Fatalf("%s: index.owner = (%+v, %v), liveRuns.owner = (%+v, %v)", tc.name, gotOwner, gotOK, wantOwner, wantOK)
		}
		gotID := ""
		if gotOK {
			gotID = gotOwner.run
		}
		if gotID != tc.want {
			t.Fatalf("%s: owner = %q, want %q", tc.name, gotID, tc.want)
		}
	}
}

// The binding may identify a different home from the one the launcher
// recorded. The live filter, resume exclusion and queued inputs must agree.
func TestLiveRunOwnsOnlyBoundHome(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, home := newVaultBodyCacheServer(t)
			a, b := filepath.Join(home, "a"), filepath.Join(home, "b")
			id := store.UUID()
			session := func(home, id string) sessions.Session {
				path := filepath.Join(home, "projects", "p", id+".jsonl")
				if engine == "codex" {
					path = filepath.Join(home, "sessions", "rollout-"+id+".jsonl")
				}
				write(t, path, "")
				return sessions.Session{Engine: engine, ID: id, Home: home, Transcript: path}
			}
			copyA, copyB := session(a, id), session(b, id)
			m := model.Manifest{ID: store.NewID(), NativeHome: a, RootSessionID: id, Profile: model.Profile{Engine: engine}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: id, Transcript: copyB.Transcript}); err != nil {
				t.Fatal(err)
			}
			live := liveRuns{{m: m, source: copyB.Transcript, terminal: "term"}}
			index := live.index()
			for _, record := range []sessions.Session{copyA, copyB} {
				want := record.Home == b
				if _, ok := index.owner(record); ok != want {
					t.Errorf("search owner for %s = %v, want %v", record.Home, ok, want)
				}
				if _, ok := live.owner(record); ok != want {
					t.Errorf("resume owner for %s = %v, want %v", record.Home, ok, want)
				}
				runs, err := runsOfSession(model.Manifest{Profile: m.Profile}, record.Home, id)
				if err != nil || (len(runs) == 1) != want {
					t.Errorf("queue owners for %s = %v, %v", record.Home, runs, err)
				}
			}
			got := s.liveSearchCandidates(index, "", "", []sessions.Session{copyA, copyB}, map[string]liveOwner{})
			if len(got) != 1 || got[0].Transcript != copyB.Transcript {
				t.Errorf("running search mixed sources: %+v", got)
			}

			// A hook has already moved the binding, but the last loaded
			// snapshot still shows A. Cold and indexed reads must agree.
			alias := filepath.Join(home, "alias")
			if err := os.Symlink(b, alias); err != nil {
				t.Fatal(err)
			}
			bound := providers.Binding{SessionID: id, Transcript: alias + strings.TrimPrefix(copyB.Transcript, b)}
			if err := store.Write(m.ID, "binding.json", bound); err != nil {
				t.Fatal(err)
			}
			live[0].source = copyA.Transcript
			index = live.index()
			if _, ok := live.owner(copyA); ok {
				t.Error("old snapshot still blocked resume of A")
			}
			for _, snap := range [][]sessions.Session{nil, {copyA, copyB}} {
				got = s.liveSearchCandidates(index, "", "", snap, map[string]liveOwner{})
				if len(got) != 1 || sessions.SessionSource(got[0]) != sessions.SessionSource(copyB) {
					t.Errorf("stale snapshot mixed search sources (indexed=%d): %+v", len(snap), got)
				}
			}
		})
	}
}

func TestSessionSearchMarkAutoMatchesSymlinkBindingAndEmptyHome(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	clear(autoInputCache.m)

	realHome := t.TempDir()
	linkHome := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 8, 3, 0, 0, 0, time.UTC)

	// Run 1 moved to s-cur in another home. Both IDs exist in both homes.
	currentHome := t.TempDir()
	if err := store.Create(model.Manifest{
		ID:            "r-bound",
		RootSessionID: "s-root",
		NativeHome:    linkHome,
		Profile:       model.Profile{Engine: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("r-bound", "binding.json", providers.Binding{
		SessionID:  "s-cur",
		Transcript: filepath.Join(currentHome, "projects", "p", "s-cur.jsonl"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendAutoInput("r-bound", model.AutoInput{At: t0, Text: "继续执行", Reason: model.AutoErrorResume}); err != nil {
		t.Fatal(err)
	}

	// Run 2: binding has same session_id == RootSessionID (must not duplicate run ID).
	if err := store.Create(model.Manifest{
		ID:            "r-same",
		RootSessionID: "s-same",
		NativeHome:    realHome,
		Profile:       model.Profile{Engine: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("r-same", "binding.json", map[string]string{
		"session_id": "s-same",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendAutoInput("r-same", model.AutoInput{At: t0, Text: "同会话续跑", Reason: model.AutoErrorResume}); err != nil {
		t.Fatal(err)
	}

	// Run 3: empty NativeHome (must never match empty ss.Home).
	if err := store.Create(model.Manifest{
		ID:            "r-empty",
		RootSessionID: "s-empty",
		Profile:       model.Profile{Engine: "other"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendAutoInput("r-empty", model.AutoInput{At: t0, Text: "空目录", Reason: model.AutoErrorResume}); err != nil {
		t.Fatal(err)
	}

	readsByRun := map[string]int{}
	old := readAutoInputs
	t.Cleanup(func() { readAutoInputs = old })
	readAutoInputs = func(run string) ([]model.AutoInput, error) {
		readsByRun[run]++
		return old(run)
	}

	res := sessions.SearchResult{Sessions: []sessions.SearchSession{
		{Engine: "claude", ID: "s-root", Home: realHome, Matches: []sessions.SearchMatch{{Role: "user", At: t0.Add(time.Second), Snippet: "继续执行"}}},
		{Engine: "claude", ID: "s-cur", Home: currentHome, Matches: []sessions.SearchMatch{{Role: "user", At: t0.Add(time.Second), Snippet: "继续执行"}}},
		{Engine: "claude", ID: "s-same", Home: linkHome, Matches: []sessions.SearchMatch{{Role: "user", At: t0.Add(time.Second), Snippet: "同会话续跑"}}},
		{Engine: "other", ID: "s-empty", Home: "", Matches: []sessions.SearchMatch{{Role: "user", At: t0.Add(time.Second), Snippet: "空目录"}}},
		{Engine: "claude", ID: "s-root", Home: currentHome, Matches: []sessions.SearchMatch{{Role: "user", At: t0.Add(time.Second), Snippet: "继续执行"}}},
		{Engine: "claude", ID: "s-cur", Home: realHome, Matches: []sessions.SearchMatch{{Role: "user", At: t0.Add(time.Second), Snippet: "继续执行"}}},
	}}
	markAutoMatches(&res, new(canonicalHomes))
	if res.Sessions[0].Matches[0].By != "argo" {
		t.Fatalf("root session not marked via symlink home: %+v", res.Sessions[0].Matches[0])
	}
	if res.Sessions[1].Matches[0].By != "argo" {
		t.Fatalf("current session not marked in its bound home: %+v", res.Sessions[1].Matches[0])
	}
	if res.Sessions[2].Matches[0].By != "argo" {
		t.Fatalf("same-id session not marked via symlink home: %+v", res.Sessions[2].Matches[0])
	}
	if res.Sessions[3].Matches[0].By != "" {
		t.Fatalf("empty home must never match: %+v", res.Sessions[3].Matches[0])
	}
	for _, copy := range res.Sessions[4:] {
		if copy.Matches[0].By != "" {
			t.Errorf("marked an unrelated copy as automatic: %+v", copy)
		}
	}
	if readsByRun["r-same"] != 1 {
		t.Fatalf("r-same read %d times (duplicate run ID suspected)", readsByRun["r-same"])
	}
	if readsByRun["r-empty"] != 0 {
		t.Fatalf("r-empty should not have been read: %d", readsByRun["r-empty"])
	}
}

func TestSessionSearchRunningSkipsDiskScanAndResolvesEmptySource(t *testing.T) {
	if isolate(t) {
		return
	}
	rg := rgtest.Require(t)
	e := newEnv(t)
	fakeAgent(t, e)
	e.s.RG = func() string { return rg }
	root := sessionRoot(t, e, "direct-live")
	ws := e.workspace(root)
	liveID := "5f0c6a7e-9999-4000-8000-000000000001"
	histID := "5f0c6a7e-9999-4000-8000-000000000002"
	rec := func(typ, uuid, at, content string) string {
		return `{"type":"` + typ + `","sessionId":"` + liveID + `","cwd":"` + root + `","timestamp":"2026-11-06T09:00:` + at + `Z","uuid":"` + uuid + `","message":{"role":"` + typ + `","content":` + content + `}}` + "\n"
	}
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), liveID+".jsonl"),
		rec("user", "u1", "00.100", `"第一问"`)+
			rec("assistant", "a1", "01.200", `[{"type":"text","text":"直接搜索 DIRECTNEEDLE 命中"}]`))
	writeClaudeSession(t, e.home, root, histID, "历史 DIRECTNEEDLE 不应触发全盘扫描", "历史会话")
	if w := e.do(http.MethodPost, "/api/sessions/"+liveID+"/resume", map[string]any{"ws": ws}, bearer); w.Code != http.StatusOK {
		t.Fatalf("resume: %d %s", w.Code, w.Body)
	}
	// Reset to a completely cold sessions.Index and drop the cached agentRun
	// entry so liveSessions sees r.source == "" and Snapshot() is empty.
	e.s.sessions = sessions.New(sessions.Options{CacheDir: filepath.Join(t.TempDir(), "cache")})
	e.s.agents.mu.Lock()
	clear(e.s.agents.runs)
	e.s.agents.mu.Unlock()

	var res sessions.SearchResult
	e.api(http.MethodGet, "/api/sessions/search?q=DIRECTNEEDLE&running=1&ws="+ws, nil, &res)
	if len(res.Sessions) != 1 || res.Sessions[0].ID != liveID || res.Sessions[0].Run == "" || res.Sessions[0].Terminal == "" {
		t.Fatalf("running=1 direct candidate search = %+v", res.Sessions)
	}
	if len(res.Sessions[0].Matches) != 1 || res.Sessions[0].Matches[0].Prompt != "u1" {
		t.Fatalf("running=1 matches/prompts = %+v", res.Sessions[0].Matches)
	}
	if gen := e.s.sessions.SnapshotGeneration(); gen != 0 {
		t.Fatalf("running=1 triggered full index scan: generation=%d", gen)
	}
}

func TestSessionSearchWarmUsesCachedSnapshot(t *testing.T) {
	if isolate(t) {
		return
	}
	rg := rgtest.Require(t)
	e := newEnv(t)
	e.s.RG = func() string { return rg }
	root := sessionRoot(t, e, "warm-search")
	ws := e.workspace(root)
	id := "5f0c6a7e-9999-4000-8000-000000000003"
	writeClaudeSession(t, e.home, root, id, "缓存索引 WARMNEEDLE 测试", "缓存搜索")
	if err := e.s.sessions.Scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	gen := e.s.sessions.SnapshotGeneration()
	if gen == 0 {
		t.Fatal("expected warm index generation > 0")
	}
	var res sessions.SearchResult
	e.api(http.MethodGet, "/api/sessions/search?q=WARMNEEDLE&ws="+ws, nil, &res)
	if len(res.Sessions) != 1 || res.Sessions[0].ID != id {
		t.Fatalf("warm search result = %+v", res.Sessions)
	}
	if after := e.s.sessions.SnapshotGeneration(); after != gen {
		t.Fatalf("warm /api/sessions/search synchronously rescanned index: gen %d -> %d", gen, after)
	}
}
