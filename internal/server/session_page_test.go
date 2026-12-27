package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/rgdist/rgtest"
	"loom/internal/sessions"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// writeLongClaudeSession writes n turns, each a question, an answer, a tool
// call and its output, and returns the transcript path.
func writeLongClaudeSession(t *testing.T, home, cwd, id string, n int) string {
	t.Helper()
	var b strings.Builder
	line := func(v map[string]any) {
		v["sessionId"], v["cwd"] = id, cwd
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	for i := 0; i < n; i++ {
		// Native records of one turn are milliseconds apart; process()
		// orders steps between messages by time.
		at := func(ms int) string { return fmt.Sprintf("2026-11-01T10:%02d:%02d.%03dZ", i/60, i%60, ms) }
		line(map[string]any{"type": "user", "timestamp": at(0), "uuid": fmt.Sprintf("u%d", i), "message": map[string]any{"role": "user", "content": fmt.Sprintf("问题 %d", i)}})
		line(map[string]any{"type": "assistant", "timestamp": at(1), "uuid": fmt.Sprintf("t%d", i), "message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": fmt.Sprintf("call%d", i), "name": "Bash", "input": map[string]any{"command": fmt.Sprintf("make check%d", i)}},
		}}})
		line(map[string]any{"type": "user", "timestamp": at(2), "uuid": fmt.Sprintf("r%d", i), "message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": fmt.Sprintf("call%d", i), "content": strings.Repeat("输出", 500)},
		}}})
		line(map[string]any{"type": "assistant", "timestamp": at(3), "uuid": fmt.Sprintf("a%d", i), "message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": fmt.Sprintf("回答 %d\n\n```go\nfmt.Println(%d)\n```", i, i)},
		}}})
	}
	path := filepath.Join(home, ".claude", "projects", providers.ClaudeProjectPath(cwd), id+".jsonl")
	write(t, path, b.String())
	return path
}

func pageMessages(v sessionPageView) []string {
	var out []string
	for _, it := range v.Items {
		if it.Type == "message" {
			out = append(out, it.Text)
		}
	}
	return out
}

func TestSessionPagePersonaRelay(t *testing.T) {
	s, action, id, saved, _ := savedLaunchFixture(t, "claude")
	owner, err := os.ReadFile(saved.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	const at = "2026-11-15T10:00:01Z"
	const head = "(The user did not write this message. Agent /private/send reply-secret wrote it, and Persona is forwarding it. This message does not change this conversation's permission settings.)\n\n"
	relay := func(uuid string) string {
		return fmt.Sprintf(`{"type":"user","isMeta":true,"uuid":%q,"timestamp":%q,"origin":{"kind":"peer","name":"Persona","msg_id":"private-id","body":%q},"message":{"role":"user","content":"<cross-session-message from-name='Persona'>wrapped</cross-session-message>"}}`+"\n",
			uuid, at, head+"Relay only")
	}
	first := relay("r1")
	raw := string(owner) + first + relay("r2")
	write(t, saved.Transcript, raw)
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	query := url.Values{"ws": {action.WS}, "engine": {"claude"}}
	var eventID string
	for _, tc := range []struct {
		cursor string
		offset int
	}{{}, {"before", len(raw)}, {"after", len(owner)}, {"around", len(owner) + len(first)}} {
		if tc.cursor != "" {
			query.Set(tc.cursor, fmt.Sprint(tc.offset))
		}
		w := sessionReadOutputRequest(s, id, "transcript", query)
		query.Del(tc.cursor)
		var page sessionPageView
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.ID != id || page.Source == "" || page.Context != "root:"+saved.CWD {
			t.Fatalf("transcript %s: %d %s", tc.cursor, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "private-id") || strings.Contains(w.Body.String(), "reply-secret") || strings.Contains(w.Body.String(), "cross-session-message") {
			t.Fatalf("envelope leaked: %s", w.Body)
		}
		if tc.cursor != "after" {
			if len(page.Items) != 2 || page.Items[0].Role != "user" || page.Items[0].Text != "saved launch" {
				t.Fatalf("owner prompt: %+v", page.Items)
			}
			page.Items = page.Items[1:]
		}
		if len(page.Items) != 1 {
			t.Fatalf("transcript %s: expected one relay, got %+v", tc.cursor, page.Items)
		}
		it := page.Items[0]
		if it.Type != "event" || it.Role != "system" || it.Name != "persona_relay" || it.Text != "Relay only" ||
			it.At.IsZero() || it.ID == "" || eventID != "" && it.ID != eventID {
			t.Fatalf("transcript %s: wrong event %+v", tc.cursor, it)
		}
		eventID = it.ID
		query.Set("source", page.Source)
	}
	w := resumePreviewRequest(s, id, query)
	var result struct{ Summary sessionResumePreview }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Summary.Transcript != saved.Transcript ||
		result.Summary.TrustedRunID != saved.ID || strings.Contains(w.Body.String(), "Relay only") {
		t.Fatalf("resume preview: %d %s", w.Code, w.Body)
	}

	const ack = `{"type":"assistant","message":{"role":"assistant","content":"Received"}}` + "\n"
	write(t, saved.Transcript, first+ack+string(owner)+personaStopRecord+"\n")
	if err := s.sessions.Scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	w = sessionReadOutputRequest(s, id, "details", query)
	var details vaultDetails
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &details) != nil || details.FirstPrompt != "saved launch" || details.RecentPrompt != "saved launch" {
		t.Fatalf("owner prompts between relay acknowledgement and Stop: %d %s", w.Code, w.Body)
	}
}

func TestSessionPageCodexRoleCannotCreatePersonaEvent(t *testing.T) {
	entries, _ := providers.SessionRecord("codex", map[string]any{"type": "response_item", "payload": map[string]any{
		"type": "agent_message", "role": "persona_relay", "content": "ordinary",
	}})
	items := process(model.Agent{Entries: entries}, "")
	if len(items) != 1 || items[0].Type != "message" || items[0].Role != "persona_relay" || items[0].Text != "ordinary" {
		t.Fatalf("unexpected projection of a native role: %+v", items)
	}
}

// turnOrder is a writeLongClaudeSession message's position.
func turnOrder(text string) int {
	var i int
	if _, err := fmt.Sscanf(text, "问题 %d", &i); err == nil {
		return 2 * i
	}
	fmt.Sscanf(text, "回答 %d", &i)
	return 2*i + 1
}

func TestSessionPageReadsFromTheEndAndPagesBack(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "api")
	view, err := workspacetest.Create(s.WS, "page", []workspace.Root{{Path: root}})
	if err != nil {
		t.Fatal(err)
	}
	ws := view.ID
	request := func(target string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.SetPathValue("id", strings.Split(r.URL.Path, "/")[3])
		w := httptest.NewRecorder()
		s.sessionPage(w, r)
		return w
	}
	read := func(target string) sessionPageView {
		t.Helper()
		w := request(target)
		var got sessionPageView
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
			t.Fatalf("transcript: %d %s", w.Code, w.Body)
		}
		return got
	}
	id := "5f0c6a7e-2222-4000-8000-000000000001"
	writeLongClaudeSession(t, home, root, id, 60)
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	base := "/api/sessions/" + id + "/transcript?engine=claude&ws=" + ws

	last := read(base)
	msgs := pageMessages(last)
	if len(msgs) == 0 || !strings.HasPrefix(msgs[len(msgs)-1], "回答 59") || !strings.Contains(msgs[len(msgs)-1], "```go") {
		t.Fatalf("last page ends with the last answer, Markdown kept: %q", msgs)
	}
	if !last.Older || last.Newer || last.Start == 0 || last.Context != "root:"+root || last.Title == "" {
		t.Fatalf("last page: older=%v newer=%v start=%d context=%q title=%q", last.Older, last.Newer, last.Start, last.Context, last.Title)
	}
	// Tool calls fold into a steps block between the messages.
	steps := 0
	for i, it := range last.Items {
		if it.Type == "steps" {
			steps++
			if i == 0 || last.Items[i-1].Type != "message" || last.Items[i-1].Role != "user" || !strings.Contains(it.Steps[0].Text, "make check") {
				t.Fatalf("steps block %d: %+v", i, it)
			}
		}
	}
	if steps == 0 {
		t.Fatalf("no steps block: %+v", last.Items)
	}

	older := read(base + fmt.Sprintf("&before=%d", last.Start))
	om := pageMessages(older)
	if len(om) == 0 || older.End != last.Start || !older.Newer {
		t.Fatalf("older page: %q end %d (want %d)", om, older.End, last.Start)
	}
	if turnOrder(om[len(om)-1])+1 != turnOrder(msgs[0]) {
		t.Fatalf("pages do not join: older ends %q, last starts %q", om[len(om)-1], msgs[0])
	}
	newer := read(base + fmt.Sprintf("&after=%d", older.End))
	if got := pageMessages(newer); len(got) == 0 || got[0] != msgs[0] {
		t.Fatalf("after joins the older page to the last one: %q vs %q", got, msgs[0])
	}

	for target, want := range map[string]int{
		base + "&before=7":         http.StatusBadRequest,
		base + "&before=-1":        http.StatusBadRequest,
		base + "&before=0&after=0": http.StatusBadRequest,
		"/api/sessions/" + id + "/transcript?engine=other&ws=" + ws: http.StatusBadRequest,
		"/api/sessions/" + id + "/transcript":                       http.StatusBadRequest, // no ws
		"/api/sessions/nope/transcript?ws=" + ws:                    http.StatusNotFound,
		"/api/sessions/" + id + "/transcript?ws=nosuch":             http.StatusNotFound,
	} {
		if w := request(target); w.Code != want {
			t.Fatalf("%s: %d %s, want %d", target, w.Code, w.Body, want)
		}
	}

	// A session of another workspace is not readable through this one.
	other := sessionRoot(t, &env{home: home}, "elsewhere")
	outsideID := "5f0c6a7e-2222-4000-8000-000000000002"
	writeLongClaudeSession(t, home, other, outsideID, 1)
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := request("/api/sessions/" + outsideID + "/transcript?ws=" + ws); w.Code != http.StatusNotFound {
		t.Fatalf("outside session: %d %s", w.Code, w.Body)
	}
}

func TestExternalSessionPageSameIDInTwoHomes(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "external-sources")
	ws, err := workspacetest.Create(s.WS, "page", []workspace.Root{{Path: root}})
	if err != nil {
		t.Fatal(err)
	}
	const id = "5f0c6a7e-3333-4000-8000-000000000001"
	const legacyID = "5f0c6a7e-3333-4000-8000-000000000002"
	otherHome := filepath.Join(home, "other")
	row := func(userHome, id, prompt string) sessions.External {
		path := providers.ClaudeTranscriptPath(filepath.Join(userHome, ".claude"), root, id)
		write(t, path, fmt.Sprintf(`{"type":"user","cwd":%q,"sessionId":%q,"timestamp":"2026-10-31T09:00:00Z","uuid":"user","message":{"role":"user","content":%q}}
{"type":"assistant","cwd":%q,"sessionId":%q,"timestamp":"2026-10-31T09:00:01Z","uuid":"answer","message":{"role":"assistant","stop_reason":"end_turn","content":%q}}
`, root, id, prompt, root, id, "reply to "+prompt))
		return sessions.External{Engine: "claude", ID: id, CWD: root, Home: filepath.Join(userHome, ".claude"), Transcript: path}
	}
	indexed, external := row(home, id, "indexed transcript"), row(otherHome, id, "external transcript")
	legacy := row(home, legacyID, "unique transcript")
	rep := sessions.ExternalReport{Observation: 1, Supported: true, Sessions: []sessions.External{indexed, external, legacy}}
	s.wakes = &terminalWakes{}
	s.external = &externalWatch{s: s, observe: func(context.Context) (sessions.ExternalReport, error) { return rep, nil }}
	answer := func(id, query string, code int, want string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/sessions/"+id+"/answer?ws="+ws.ID+"&engine=claude&external=1"+query, nil)
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		s.sessionAnswer(w, r)
		if w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("answer %q: %d %s", query, w.Code, w.Body)
		}
	}
	// The answer endpoint has always supported direct links on a cold index.
	answer(legacyID, "", http.StatusOK, "reply to unique transcript")
	list := httptest.NewRecorder()
	s.externalSessions(list, httptest.NewRequest(http.MethodGet, "/api/sessions/external?ws="+ws.ID, nil))
	if list.Code != http.StatusOK {
		t.Fatalf("external list: %d %s", list.Code, list.Body)
	}
	source := func(row sessions.External) string {
		return sessions.SessionSource(sessions.Session{Engine: row.Engine, ID: row.ID, Home: row.Home, Transcript: row.Transcript})
	}
	answer(id, "", http.StatusConflict, "session_ambiguous")
	answer(id, "&source="+source(external), http.StatusOK, "reply to external transcript")
	answer(id, "&source="+source(indexed), http.StatusOK, "reply to indexed transcript")
	answer(id, "&source=stale", http.StatusConflict, "session_source_changed")
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, fmt.Sprintf(`{"profiles":[{"name":"Other","engine":"claude","command":"claude","native_home":%q}]}`, external.Home))
	request := func(id, query string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/sessions/"+id+"/transcript?ws="+ws.ID+"&engine=claude"+query, nil)
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		s.sessionPage(w, r)
		return w
	}
	for _, tc := range []struct {
		name, id, query, body, source string
		status                        int
	}{
		{"ambiguous legacy external request", id, "&external=1", "session_ambiguous", "", http.StatusConflict},
		{"external token", id, "&external=1&source=" + source(external), "external transcript", source(external), http.StatusOK},
		{"index token", id, "&external=1&source=" + source(indexed), "indexed transcript", source(indexed), http.StatusOK},
		{"profile home", id, "&external=1&profile=Other", "external transcript", source(external), http.StatusOK},
		{"stale token", id, "&external=1&source=stale", "session_source_changed", "", http.StatusConflict},
		{"legacy library request", id, "", "indexed transcript", source(indexed), http.StatusOK},
		{"unique source in both snapshots", legacyID, "&external=1", "unique transcript", source(legacy), http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := request(tc.id, tc.query)
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.body) {
				t.Fatalf("transcript response: %d %s", w.Code, w.Body)
			}
			if tc.status == http.StatusOK {
				var page sessionPageView
				if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.Source != tc.source || !slices.Contains(pageMessages(page), tc.body) {
					t.Fatalf("transcript content: %+v, %v", page, err)
				}
			}
		})
	}
	for _, token := range []string{source(indexed), source(external)} {
		if !strings.Contains(list.Body.String(), `"source":"`+token+`"`) {
			t.Errorf("external list omitted source %s: %s", token, list.Body)
		}
	}
	for _, private := range []string{indexed.Home, external.Home, `"transcript"`, `"home"`} {
		if strings.Contains(list.Body.String(), private) {
			t.Errorf("external list exposed %q: %s", private, list.Body)
		}
	}
	// A registry row can be visible before the transcript is bound. Its
	// old source-less link still must not return the indexed copy.
	pending := external
	pending.Transcript = ""
	rep = sessions.ExternalReport{Observation: 2, Supported: true, Sessions: []sessions.External{pending}}
	s.externalSessions(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/sessions/external?ws="+ws.ID, nil))
	if w := request(id, "&external=1"); w.Code != http.StatusConflict || strings.Contains(w.Body.String(), "indexed transcript") {
		t.Fatalf("unbound source must stay ambiguous: %d %s", w.Code, w.Body)
	}
	if w := request(id, "&external=1&profile=Other"); w.Code != http.StatusNotFound {
		t.Fatalf("selected source has no transcript yet: %d %s", w.Code, w.Body)
	}
	// An earlier cold read can finish after the newer pending observation.
	external.MetadataVersion = 1
	rep = sessions.ExternalReport{Observation: 1, Supported: true, Sessions: []sessions.External{external}}
	s.externalSessions(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/sessions/external?ws="+ws.ID, nil))
	if w := request(id, "&external=1&source="+source(external)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "external transcript") {
		t.Fatalf("delayed transcript enrichment: %d %s", w.Code, w.Body)
	}
}

// A root saved through a symlink (/home/u → /srv/data/home/u) must own the
// sessions the CLIs record under the resolved path: in the library, in the
// workspace-scoped search and on the read-only page (S3, same as US-02).
func TestSessionLibraryMatchesASymlinkedRoot(t *testing.T) {
	if isolate(t) {
		return
	}
	rg := rgtest.Require(t)
	e := newEnv(t)
	real := sessionRoot(t, e, "srvdata-api")
	link := filepath.Join(e.home, "work", "api-link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(link)
	id := "5f0c6a7e-3333-4000-8000-000000000001"
	writeClaudeSession(t, e.home, real+"/src", id, "排查 SYMNEEDLE", "软链会话")
	outside := sessionRoot(t, e, "other")
	writeClaudeSession(t, e.home, outside, "5f0c6a7e-3333-4000-8000-000000000002", "别处 SYMNEEDLE", "别处")

	var list []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &list)
	if len(list) != 1 || list[0].ID != id || list[0].Context != "root:"+link {
		t.Fatalf("symlinked root lists the resolved cwd with the saved context: %+v", list)
	}

	e.s.RG = func() string { return rg }
	var res struct {
		Sessions []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"sessions"`
	}
	e.api(http.MethodGet, "/api/sessions/search?q=SYMNEEDLE&ws="+url.QueryEscape(ws), nil, &res)
	if len(res.Sessions) != 1 || res.Sessions[0].ID != id || res.Sessions[0].Kind != "interactive" {
		t.Fatalf("ws-scoped search: %+v", res.Sessions)
	}
	e.api(http.MethodGet, "/api/sessions/search?q=SYMNEEDLE", nil, &res)
	if len(res.Sessions) != 2 {
		t.Fatalf("search without ws covers every transcript: %+v", res.Sessions)
	}
	if w := e.do(http.MethodGet, "/api/sessions/search?q=SYMNEEDLE&ws=nosuch", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown ws: %d %s", w.Code, w.Body)
	}

	var page sessionPageView
	e.api(http.MethodGet, "/api/sessions/"+id+"/transcript?ws="+ws, nil, &page)
	if got := pageMessages(page); len(got) != 2 || got[0] != "排查 SYMNEEDLE" || page.Context != "root:"+link {
		t.Fatalf("page: %q context %q", got, page.Context)
	}
}

// FT32-02: the library says where it looked, how many sessions each place
// holds and how many belong elsewhere, and names a wrapper CLI that did not
// declare its session directory.
func TestSessionSourcesExplainAnEmptyLibrary(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[`+
		`{"name":"FakeWrap","engine":"claude","command":"fakewrap"},`+
		`{"name":"FakeDeclared","engine":"codex","command":"fakedeclared","native_home":"`+filepath.Join(e.home, "declared")+`"},`+
		`{"name":"FakeClaude","engine":"claude","command":"/opt/x/claude"}]}`)
	empty := sessionRoot(t, e, "empty")
	other := sessionRoot(t, e, "other")
	ws := e.workspace(empty)
	e.workspace(other)
	writeClaudeSession(t, e.home, other, "5f0c6a7e-5555-4000-8000-000000000001", "别处", "别处")
	writeClaudeSession(t, e.home, sessionRoot(t, e, "nowhere"), "5f0c6a7e-5555-4000-8000-000000000002", "无处", "无处")
	var v sessionSourcesView
	e.api(http.MethodGet, "/api/sessions/sources?ws="+ws, nil, &v)
	dirs := map[string]int{}
	for _, d := range v.Dirs {
		dirs[d.Engine+" "+d.Path] = d.Sessions
	}
	want := map[string]int{"claude ~/.claude/projects": 2, "codex ~/.codex/sessions": 0, "codex ~/declared/sessions": 0}
	for k, n := range want {
		if got, ok := dirs[k]; !ok || got != n {
			t.Fatalf("dirs %v, want %v", dirs, want)
		}
	}
	if v.Here != 0 || v.Elsewhere != 1 || v.Unassigned != 1 {
		t.Fatalf("split: here %d elsewhere %d unassigned %d", v.Here, v.Elsewhere, v.Unassigned)
	}
	var undeclared []string
	for _, u := range v.Undeclared {
		undeclared = append(undeclared, u.Profile)
	}
	if !slices.Contains(undeclared, "FakeWrap") || slices.Contains(undeclared, "FakeDeclared") || slices.Contains(undeclared, "FakeClaude") {
		t.Fatalf("undeclared wrappers: %v", undeclared)
	}
	if w := e.do(http.MethodGet, "/api/sessions/sources", nil, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("missing ws: %d", w.Code)
	}
}

// ~ is shown for a path under home in either spelling of a symlinked home.
func TestTildePath(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "srvdata", "u")
	if err := os.MkdirAll(real, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "u")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		filepath.Join(link, ".claude", "projects"): "~/.claude/projects",
		filepath.Join(real, ".codex", "sessions"):  "~/.codex/sessions",
		filepath.Join(base, "u2", ".claude"):       filepath.Join(base, "u2", ".claude"),
		"/opt/x":                                   "/opt/x",
	} {
		if got := tildePath(path, link); got != want {
			t.Errorf("tildePath(%q) = %q, want %q", path, got, want)
		}
	}
}
