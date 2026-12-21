package server

import (
	"context"
	"encoding/json"
	"fmt"
	"loom/internal/agent/ledger"
	"loom/internal/ptyd"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/sessions"
	"loom/internal/statefile"
)

// FT67-03: the rename box's 「用最近一条指令」 is the automatic title of the
// newest turn that has one, by the same rule as the first prompt.
func TestLatestTitle(t *testing.T) {
	t.Parallel()
	const hdr = "先读 `/tmp/argo-feedback-20261101/hdr-a2-20261104.md`，规则全部适用（核心测试必须覆盖 6 条、测试精简、提交规范）。"
	m := model.Manifest{Title: "手动标题", Created: time.Date(2026, 11, 1, 10, 0, 0, 0, time.Local)}
	turns := func(texts ...string) model.Agent {
		var a model.Agent
		for _, text := range texts {
			a.UserTurns = append(a.UserTurns, model.Entry{Role: "user", Text: text})
		}
		return a
	}
	argoLast := func(a model.Agent) model.Agent {
		a.UserTurns[len(a.UserTurns)-1].Auto = &model.AutoInput{Text: "继续", Reason: model.AutoErrorResume}
		return a
	}
	cases := []struct {
		name string
		lead model.Agent
		want string
	}{
		{"no turns", turns(), ""},
		{"newest turn", turns("修复 | 登录页 500", "功能 | 导出账单"), "功能 | 导出账单"},
		{"injected turn skipped", turns("修复 | 登录页 500", "<command-name>/clear</command-name>"), "修复 | 登录页 500"},
		{"reference line skipped", turns("A", "先读 `/tmp/argo-feedback-20261101/hdr-a2-20261104.md`，规则全部适用。\n# term_nav：标签跳转"), "term_nav：标签跳转"},
		// LD reuses a session with the same opening each round; the round's own item is the title.
		{"repeated opening dropped", turns(hdr+"上一轮改动保留。\n本轮条目：FT61-01 读屏播报", hdr+"上一轮改动保留。\n本轮条目：BG100-01 按钮误跳"), "本轮条目：BG100-01…"},
		{"repeated nudge looks earlier", turns("修复 | 登录页 500", "继续完成任务书里的全部工作。", "功能 | 导出账单", "继续完成任务书里的全部工作。"), "功能 | 导出账单"},
		// FT50-01 × FT67-03: a 「继续」 Argo typed is not the user's instruction.
		{"argo continue skipped", argoLast(turns("功能 | 导出账单", "继续")), "功能 | 导出账单"},
	}
	for _, c := range cases {
		if got := latestTitle(m, model.Snapshot{}, c.lead, ""); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	if card := summarize(teamView{LatestTitle: "功能 | 导出账单"}); card.LatestTitle != "功能 | 导出账单" {
		t.Errorf("the sidebar card lost latestTitle: %+v", card)
	}
}

func TestAgentTitlePriority(t *testing.T) {
	t.Parallel()
	profile := model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"}
	m := model.Manifest{Title: "手动标题", CWD: "/work/repos/api", Created: time.Date(2026, 11, 1, 10, 0, 0, 0, time.Local), Profile: profile}
	snap := model.Snapshot{Title: "原生标题"}
	lead := model.Agent{Task: "这是第一条用户提示，用来作为标题"}
	if got := agentTitle(m, snap, lead, "api"); got != "手动标题" {
		t.Fatalf("manual: %q", got)
	}
	m.Title = ""
	if got := agentTitle(m, snap, lead, "api"); got != "原生标题" {
		t.Fatalf("native: %q", got)
	}
	// A later native title update (or a first prompt arriving) never
	// overwrites the user's manual title; clearing it returns to automatic.
	m.Title = "我的登录排查"
	snap.Title = "新的原生标题"
	if got := agentTitle(m, snap, lead, "api"); got != "我的登录排查" {
		t.Fatalf("manual survives native update: %q", got)
	}
	m.Title = ""
	snap.Title = ""
	got := agentTitle(m, snap, lead, "api")
	if got != "这是第一条用户提示，用来作…" {
		t.Fatalf("prompt: %q", got)
	}
	if n := utf8.RuneCountInString(got); n > 14 {
		t.Fatalf("prompt theme over 14 runes: %q (%d)", got, n)
	}
	lead.Task = strings.Repeat("很长的提示", 20)
	got = agentTitle(m, snap, lead, "api")
	if n := utf8.RuneCountInString(got); n > 14 || !strings.HasSuffix(got, "…") {
		t.Fatalf("prompt is clipped to the theme budget: %q (%d)", got, n)
	}
	// With no native title and no prompt, the automatic theme is 新会话, not
	// the working directory or the profile name.
	lead.Task = ""
	if got := agentTitle(m, snap, lead, "api"); got != "新会话 10:00" {
		t.Fatalf("empty theme: %q", got)
	}
	// A resumed run's manifest created time is the resume time; without a
	// native creation record the title is explicitly undated.
	m.Resume = true
	snap.Title = "原生标题"
	if got := agentTitle(m, snap, lead, ""); got != "原生标题" {
		t.Fatalf("resumed without native creation: %q", got)
	}
	// The native record's first instant wins for a resumed run.
	snap.Created = time.Date(2026, 10, 31, 10, 0, 0, 0, time.Local)
	if got := agentTitle(m, snap, lead, ""); got != "原生标题" {
		t.Fatalf("resumed with native creation: %q", got)
	}
	// Native names retain the CLI's complete string, including a project name.
	snap.Title = "api 登录失败"
	if got := agentTitle(m, snap, lead, "api"); got != snap.Title {
		t.Fatalf("project prefix: %q", got)
	}
	snap.Title = "apiary 登录失败"
	if got := agentTitle(m, snap, lead, "api"); got != "apiary 登录失败" {
		t.Fatalf("similar word must be kept: %q", got)
	}
}

func sessionRoot(t *testing.T, e *env, name string) string {
	t.Helper()
	root := filepath.Join(e.home, "work", name)
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestRenameAgentStoresManifest(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	m := model.Manifest{
		Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: root,
		Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"}, WorkspaceID: ws,
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	var res struct {
		Run   string `json:"run"`
		Title string `json:"title"`
	}
	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "  登录排查  "}, &res)
	if res.Run != m.ID || res.Title != "登录排查" {
		t.Fatalf("rename result: %+v", res)
	}
	got, err := store.Manifest(m.ID)
	if err != nil || got.Title != "登录排查" {
		t.Fatalf("manifest title: %+v %v", got, err)
	}
	// Empty clears the manual title (the native/first-prompt priority returns).
	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": ""}, &res)
	if got, _ := store.Manifest(m.ID); got.Title != "" {
		t.Fatalf("clear title: %+v", got)
	}
	if w := e.do(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "两\n行"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("control character title: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPut, "/api/agents/nope", map[string]any{"title": "x"}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown run: %d %s", w.Code, w.Body)
	}
}

func writeClaudeSession(t *testing.T, home, cwd, id, prompt, title string) string {
	t.Helper()
	path := filepath.Join(home, ".claude", "projects", providers.ClaudeProjectPath(cwd), id+".jsonl")
	write(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"`+cwd+`","timestamp":"2026-10-31T09:00:00Z","message":{"role":"user","content":"`+prompt+`"}}`+"\n"+
		`{"type":"assistant","sessionId":"`+id+`","cwd":"`+cwd+`","timestamp":"2026-10-31T09:00:01Z","message":{"role":"assistant","content":"ok"}}`+"\n"+
		`{"type":"ai-title","sessionId":"`+id+`","aiTitle":"`+title+`"}`+"\n")
	return path
}

func TestDefaultProfileCreateBindCloseResumeKeepsTeam(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			e := newEnv(t)
			fakeAgent(t, e)
			bin := filepath.Join(filepath.Dir(e.home), "bin")
			write(t, filepath.Join(bin, engine), "#!/bin/sh\nexec sleep 60\n")
			if err := os.Chmod(filepath.Join(bin, engine), 0755); err != nil {
				t.Fatal(err)
			}
			// Official command, default home: neither the profile nor the
			// launch environment declares a native-home override.
			write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Official","engine":"`+engine+`","command":"`+engine+`"}]}`)
			root := sessionRoot(t, e, "default-home")
			ws := e.workspace(root)
			var first terminalView
			e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Official", "leader": true}, &first)
			waitExec(t, e, first.ID)
			old, err := store.Manifest(first.Agent.Run)
			if err != nil || old.NativeHome != filepath.Join(e.home, "."+engine) || old.Profile.NativeHome != "" {
				t.Fatalf("default launch did not record resolved home: %+v %v", old, err)
			}
			session := old.RootSessionID
			path := ""
			if engine == "claude" {
				path = writeClaudeSession(t, e.home, root, session, "team task", "team")
			} else {
				session = store.UUID()
				path = filepath.Join(old.NativeHome, "sessions", "2026", "11", "13", "rollout-"+session+".jsonl")
				write(t, path, `{"type":"session_meta","timestamp":"2026-11-13T10:00:00Z","payload":{"id":"`+session+`","cwd":"`+root+`"}}`+"\n"+`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"team task"}]}}`+"\n"+codexComplete)
			}
			if err := store.Write(old.ID, "binding.json", providers.Binding{SessionID: session, Transcript: path}); err != nil {
				t.Fatal(err)
			}
			protocolTaskFixture(t, providers.TaskMeta{ID: "original-worker", TaskID: "original-worker", Run: old.ID, Name: "fix", ProtocolVersion: 1,
				CLI: engine, Engine: engine, Status: providers.TaskDone, Workdir: root, Created: time.Now()}, "")
			e.api(http.MethodDelete, "/api/terminals/"+first.ID, nil, nil)
			var resumed terminalView
			e.api(http.MethodPost, "/api/sessions/"+session+"/resume", map[string]any{"ws": ws, "engine": engine, "profile": "Official"}, &resumed)
			current, err := store.Manifest(resumed.Agent.Run)
			if err != nil || current.TeamID != old.ID {
				t.Fatalf("create → bind → close → resume lost team: %+v %v", current, err)
			}
			var board struct {
				Rows []providers.BoardRow `json:"rows"`
			}
			e.api(http.MethodGet, "/api/tasks/board?run="+current.ID, nil, &board)
			if len(board.Rows) != 1 || board.Rows[0].Family != "original-worker" || board.Rows[0].Run != old.ID {
				t.Fatalf("resumed board lost original ownership: %+v", board.Rows)
			}
			if view := buildTeam(current, "", providers.Load(current), time.Now(), ""); len(view.Members) != 1 || view.Members[0].ID != providers.TaskMemberID("original-worker") {
				t.Fatalf("resumed team lost original worker: %+v", view.Members)
			}
			e.api(http.MethodDelete, "/api/terminals/"+resumed.ID, nil, nil)
		})
	}
}

func TestSessionLibraryListsAndSearches(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-1111-4000-8000-000000000001"
	path := writeClaudeSession(t, e.home, root+"/src", id, "排查登录失败", "登录失败排查")

	var list []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &list)
	if len(list) != 1 {
		t.Fatalf("sessions: %+v", list)
	}
	s := list[0]
	wantTitle := model.FormatAutoTitle("登录失败排查", time.Date(2026, 10, 31, 9, 0, 0, 0, time.UTC), "test", time.Local)
	if s.Engine != "claude" || s.ID != id || s.Title != wantTitle || s.FirstPrompt != "排查登录失败" {
		t.Fatalf("session: %+v (want title %q)", s, wantTitle)
	}
	if s.Created.IsZero() || s.NativeTitle != "登录失败排查" {
		t.Fatalf("creation/native title: %+v", s)
	}
	if s.Context != "root:"+root {
		t.Fatalf("context: %q", s.Context)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}

	// A session whose cwd is outside every root of the workspace is not
	// part of its history, even when its directory exists.
	outside := sessionRoot(t, e, "elsewhere")
	writeClaudeSession(t, e.home, outside, "5f0c6a7e-1111-4000-8000-000000000009", "外面的会话", "外面")
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &list)
	if len(list) != 1 || list[0].ID != id {
		t.Fatalf("workspace scope: %+v", list)
	}

	e.api(http.MethodGet, "/api/sessions?ws="+ws+"&q="+url.QueryEscape("登录"), nil, &list)
	if len(list) != 1 {
		t.Fatalf("search hit: %+v", list)
	}
	e.api(http.MethodGet, "/api/sessions?ws="+ws+"&q="+url.QueryEscape("不存在"), nil, &list)
	if len(list) != 0 {
		t.Fatalf("search miss: %+v", list)
	}
	if w := e.do(http.MethodGet, "/api/sessions", nil, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("missing ws: %d", w.Code)
	}
}

func TestSessionTitlesUseProjectNameAndKeepDistinctIDs(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "api")
	var created struct {
		Project struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"project"`
		Workspace wsView `json:"workspace"`
	}
	e.api(http.MethodPost, "/api/projects", map[string]any{"name": "api", "path": root}, &created)
	if created.Project.Name != "api" || created.Workspace.ProjectID != created.Project.ID {
		t.Fatalf("project/workspace: %+v", created)
	}
	// Two different native sessions with the same automatic title keep their
	// own IDs; only the display title is formatted, not the identity.
	first := "5f0c6a7e-3333-4000-8000-000000000001"
	second := "5f0c6a7e-3333-4000-8000-000000000002"
	writeClaudeSession(t, e.home, root, first, "排查登录失败", "api 登录失败")
	writeClaudeSession(t, e.home, root, second, "再次排查登录失败", "api 登录失败")

	var list []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+created.Workspace.ID, nil, &list)
	if len(list) != 2 {
		t.Fatalf("sessions: %+v", list)
	}
	ids := map[string]bool{}
	wantTitle := "api 登录失败"
	for _, s := range list {
		ids[s.ID] = true
		if s.Title != wantTitle {
			t.Fatalf("project name/title: %+v (want %q)", s, wantTitle)
		}
	}
	if !ids[first] || !ids[second] {
		t.Fatalf("session ids were not preserved: %+v", ids)
	}
}

func TestManualTitleSurvivesNativeUpdateAndResume(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-5555-4000-8000-000000000001"
	transcript := writeClaudeSession(t, e.home, root, id, "排查登录失败", "原生标题")

	var first terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, &first)
	run1 := first.Agent.Run
	e.api(http.MethodPut, "/api/agents/"+run1, map[string]any{"title": "我的登录排查"}, nil)

	// The native CLI writes a newer automatic title; it must not override the
	// user's manual name.
	f, err := os.OpenFile(transcript, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"ai-title","sessionId":"` + id + `","aiTitle":"新的原生标题"}` + "\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // let the native file reload

	var team teamView
	e.api(http.MethodGet, "/api/agents/"+run1, nil, &team)
	if team.Title != "我的登录排查" {
		t.Fatalf("manual title after native update: %q", team.Title)
	}
	var history []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &history)
	if len(history) != 1 || history[0].Title != "我的登录排查" {
		t.Fatalf("history manual title: %+v", history)
	}
	e.api(http.MethodGet, "/api/sessions?ws="+ws+"&q="+url.QueryEscape("我的"), nil, &history)
	if len(history) != 1 || history[0].Title != "我的登录排查" {
		t.Fatalf("history search must match the manual title: %+v", history)
	}

	// Stop the terminal, then resume the same native session. The new run
	// inherits the manual title from the previous manifest.
	e.api(http.MethodDelete, "/api/terminals/"+first.ID, nil, nil)
	var second terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, &second)
	m2, err := store.Manifest(second.Agent.Run)
	if err != nil || m2.Title != "我的登录排查" {
		t.Fatalf("resumed manifest title: %+v %v", m2, err)
	}
	e.api(http.MethodGet, "/api/agents/"+second.Agent.Run, nil, &team)
	if team.Title != "我的登录排查" {
		t.Fatalf("resumed live manual title: %q", team.Title)
	}

	// An explicit clear on the newest run returns to the normalized automatic
	// title, including the newer native title, and must not resurrect the old
	// manual name from history.
	e.api(http.MethodPut, "/api/agents/"+second.Agent.Run, map[string]any{"title": ""}, nil)
	e.api(http.MethodGet, "/api/agents/"+second.Agent.Run, nil, &team)
	want := model.FormatAutoTitle("新的原生标题", time.Date(2026, 10, 31, 9, 0, 0, 0, time.UTC), "test", time.Local)
	if team.Title != want {
		t.Fatalf("cleared live title: %q want %q", team.Title, want)
	}
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &history)
	if len(history) != 1 || history[0].Title != want {
		t.Fatalf("cleared history title: %+v want %q", history, want)
	}
}

func TestNativeTitleUpdatesReachCachedViewCardEventsAndHistory(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
			root := sessionRoot(t, e, "title-sync")
			ws := e.workspace(root)
			id := "0199aaaa-0000-7000-8000-000000000011"
			home := filepath.Join(e.home, "."+engine)
			path := filepath.Join(home, "projects", providers.ClaudeProjectPath(root), id+".jsonl")
			if engine == "codex" {
				path = filepath.Join(home, "sessions", "2026", "11", "13", "rollout-"+id+".jsonl")
				b, _ := json.Marshal(map[string]any{"type": "session_meta", "timestamp": "2026-11-13T00:00:00Z", "payload": map[string]any{"id": id, "cwd": root}})
				write(t, path, string(b)+"\n")
			} else {
				writeClaudeSession(t, e.home, root, id, "最初的用户指令", "初始原生标题")
			}
			setNative := func(title string) {
				t.Helper()
				if engine == "codex" {
					b, _ := json.Marshal(map[string]any{"id": id, "thread_name": title})
					write(t, filepath.Join(home, "session_index.jsonl"), string(b)+"\n")
					return
				}
				f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := json.NewEncoder(f).Encode(map[string]any{"type": "ai-title", "sessionId": id, "aiTitle": title}); err != nil {
					t.Fatal(err)
				}
			}
			setNative("初始原生标题")
			m := model.Manifest{Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root, Resume: true,
				Created: time.Now(), RootSessionID: id, Transcript: path, NativeHome: home,
				Profile: model.Profile{Name: engine, Engine: engine, Command: engine}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: engine, Engine: engine})
			if _, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "sleep 60"}, Agent: meta}); err != nil {
				t.Fatal(err)
			}
			sub, cancel := e.s.agents.subscribe()
			defer cancel()
			check := func(want, wantCustom string) teamView {
				t.Helper()
				var v teamView
				e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &v)
				if v.Title != want || summarize(v).Title != want || newAgentEvent(m.ID, ws, v).Title != want {
					t.Fatalf("view/card/event title: %q / %q / %q, want %q", v.Title, summarize(v).Title, newAgentEvent(m.ID, ws, v).Title, want)
				}
				var history []sessionView
				e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &history)
				if len(history) != 1 || history[0].Title != want || history[0].CustomTitle != wantCustom {
					t.Fatalf("native history/provenance: %+v, want title=%q custom=%q", history, want, wantCustom)
				}
				// The existing shared feed must publish while the native CLI
				// stays quiet, well before the view's 30-second age expires.
				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				for {
					select {
					case ev := <-sub.C:
						if ev.Run == m.ID && ev.Title == want {
							return v
						}
					case <-timer.C:
						t.Fatalf("no shared-feed event for title %q", want)
					}
				}
			}
			before := check("初始原生标题", "")
			longTitle := "test 修复主标签侧栏历史的原生标题自动同步与中文边界 👩‍💻"
			setNative(longTitle)
			after := check(longTitle, "")
			if after.Revision == before.Revision {
				t.Fatal("native rename did not invalidate the cached revision")
			}
			var renamed struct{ Title string }
			e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "argo"}, &renamed)
			wantCustom := ""
			if engine == "claude" {
				wantCustom = "argo"
			}
			manual := check("argo", wantCustom)
			if newAgentEvent(m.ID, ws, manual).sameAs(newAgentEvent(m.ID, ws, after)) {
				t.Fatal("manual rename must publish a distinct agent event")
			}
			sameRev := after
			sameRev.Title = "argo"
			if newAgentEvent(m.ID, ws, sameRev).sameAs(newAgentEvent(m.ID, ws, after)) {
				t.Fatal("manual rename must publish even with an unchanged transcript revision")
			}
			setNative("后续原生标题继续更新并且不得覆盖用户主动设置的 argo")
			check("argo", wantCustom)
			e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": ""}, &renamed)
			check("后续原生标题继续更新并且不得覆盖用户主动设置的 argo", "")
			if saved, err := store.Manifest(m.ID); err != nil || saved.Title != "" {
				t.Fatalf("native title was copied into the manual override: %+v %v", saved, err)
			}
		})
	}
}

func TestManualTitleReadErrorsAreReported(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-6666-4000-8000-000000000001"
	writeClaudeSession(t, e.home, root, id, "排查登录失败", "原生标题")

	// A run store that cannot be listed fails history and resume instead of
	// silently falling back to an automatic title. (One unreadable run is
	// skipped instead: TestUnreadableRunIsIsolatedAndReported.)
	runsRoot, err := store.Root()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(runsRoot), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runsRoot, nil, 0600); err != nil { // not a directory
		t.Fatal(err)
	}
	if w := e.do(http.MethodGet, "/api/sessions?ws="+ws, nil, bearer); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "sessions") {
		t.Fatalf("history must report the store read error: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, bearer); w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "sessions") {
		t.Fatalf("resume must report the store read error: %d %s", w.Code, w.Body)
	}
	if info, err := os.Stat(runsRoot); err != nil || info.IsDir() {
		t.Fatalf("failed resume created a run: %v %v", info, err)
	}
}

// While a run whose manifest cannot be read still has a live wrapper it may
// own any session: resume refuses instead of guessing, and creates nothing.
func TestResumeRefusedNextToALiveUnreadableRun(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-6666-4000-8000-000000000001"
	writeClaudeSession(t, e.home, root, id, "排查登录失败", "原生标题")
	corrupt, err := store.Dir("corrupt-manifest")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(corrupt, "manifest.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("corrupt-manifest", "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	runsRoot, err := store.Root()
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadDir(runsRoot)
	if err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "corrupt-manifest") {
		t.Fatalf("resume next to a live unreadable run: %d %s", w.Code, w.Body)
	}
	if after, _ := os.ReadDir(runsRoot); len(after) != len(before) {
		t.Fatalf("failed resume created a run: before=%d after=%d", len(before), len(after))
	}
}

func TestResumeAndForkNativeSessions(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	write(t, filepath.Join(bin, "claude"), "#!/bin/sh\nexec sleep 60\n")
	if err := os.Chmod(filepath.Join(bin, "claude"), 0755); err != nil {
		t.Fatal(err)
	}
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-2222-4000-8000-000000000002"
	transcript := writeClaudeSession(t, e.home, root, id, "继续这个任务", "原生标题")

	// No Loom run owns the record; Fake CC is the only claude CLI, so it is
	// the session's CLI (TestHistoryResumeKeepsTheOriginalCLI covers more).
	var resumed terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, &resumed)
	if resumed.Agent == nil || resumed.Agent.Profile != "Fake CC" {
		t.Fatalf("resume CLI: %+v", resumed.Agent)
	}
	if resumed.Agent == nil || resumed.Agent.Engine != "claude" || resumed.Context != "root:"+root {
		t.Fatalf("resume terminal: %+v", resumed)
	}
	// The terminal view names the current native conversation, so the web UI's
	// recently-closed list can reopen exactly this session (v1.41).
	if resumed.Agent.Session != id {
		t.Fatalf("resume terminal session: %q, want %q", resumed.Agent.Session, id)
	}
	m, err := store.Manifest(resumed.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Resume || m.RootSessionID != id || m.Transcript != transcript || m.ForkSourceID != "" || m.CWD != root {
		t.Fatalf("resume manifest: %+v", m)
	}
	if m.Leader || resumed.Agent.Leader {
		t.Fatalf("resume upgraded an ordinary session to Leader: manifest=%v terminal=%v", m.Leader, resumed.Agent.Leader)
	}
	joined := strings.Join(resumed.Command, " ")
	if !strings.Contains(joined, "--resume "+id) || strings.Contains(joined, "--session-id") {
		t.Fatalf("resume argv: %v", resumed.Command)
	}
	if strings.Contains(joined, "主 Agent") || strings.Contains(joined, "team-start") || !strings.Contains(joined, "当前会话运行在 Argo") {
		t.Fatalf("ordinary resume got the team prompt: %v", resumed.Command)
	}
	// The history library and the resumed live agent must show the same
	// normalized title, anchored to the native record's creation day rather
	// than the resume day.
	var history []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &history)
	var listed string
	for _, s := range history {
		if s.ID == id {
			listed = s.Title
		}
	}
	var team teamView
	e.api(http.MethodGet, "/api/agents/"+resumed.Agent.Run, nil, &team)
	wantTitle := model.FormatAutoTitle("原生标题", time.Date(2026, 10, 31, 9, 0, 0, 0, time.UTC), "test", time.Local)
	if listed != wantTitle || team.Title != listed {
		t.Fatalf("history/resume titles differ: history=%q live=%q want=%q", listed, team.Title, wantTitle)
	}

	// The same native session must not get a second CLI writing to it; the
	// conflict names the terminal it already runs in.
	if w := e.do(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), resumed.ID) {
		t.Fatalf("second resume: %d %s", w.Code, w.Body)
	}
	// A context the UI supplies must exist and contain the session's cwd.
	for _, key := range []string{"root:/etc", "root:" + filepath.Dir(root), "task:nope", "bogus"} {
		if w := e.do(http.MethodPost, "/api/sessions/"+id+"/fork", map[string]any{"ws": ws, "context": key}, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("context %q: %d %s", key, w.Code, w.Body)
		}
	}

	var forked terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/fork", map[string]any{"ws": ws}, &forked)
	fm, err := store.Manifest(forked.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	if fm.Resume || fm.ForkSourceID != id || fm.RootSessionID == "" || fm.RootSessionID == id {
		t.Fatalf("fork manifest: %+v", fm)
	}
	if fm.Leader || forked.Agent.Leader {
		t.Fatalf("ordinary session fork became Leader: manifest=%v terminal=%v", fm.Leader, forked.Agent.Leader)
	}
	if joined := strings.Join(forked.Command, " "); !strings.Contains(joined, "--resume "+id+" --fork-session") {
		t.Fatalf("fork argv: %v", forked.Command)
	}

	// BG39-01: 「只带交接摘要」 on the same CLI is a new session, not a resume
	// of the source: no --resume, no source id, no source transcript.
	var slim terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/fork", map[string]any{"ws": ws, "mode": "handoff"}, &slim)
	sm, err := store.Manifest(slim.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	if sm.Resume || sm.Transcript != "" || sm.ForkSourceID != "" || sm.RootSessionID == id || strings.Contains(strings.Join(slim.Command, " "), id) {
		t.Fatalf("handoff fork resumed the source: manifest %+v argv %v", sm, slim.Command)
	}

	var leaderFork terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/fork", map[string]any{"ws": ws, "leader": true}, &leaderFork)
	lm, err := store.Manifest(leaderFork.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	if !lm.Leader || !leaderFork.Agent.Leader {
		t.Fatalf("explicit Leader fork did not persist the mode: manifest=%v terminal=%v", lm.Leader, leaderFork.Agent.Leader)
	}
	if joined := strings.Join(leaderFork.Command, " "); !strings.Contains(joined, "--append-system-prompt") || !strings.Contains(joined, "--fork-session") {
		t.Fatalf("Leader fork argv: %v", leaderFork.Command)
	}

	// A session outside the workspace is not resumable through it.
	other := sessionRoot(t, e, "other")
	otherWS := e.workspace(other)
	if w := e.do(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": otherWS}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("cwd outside ws: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/sessions/nope/resume", map[string]any{"ws": ws}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown session: %d %s", w.Code, w.Body)
	}
}

func TestCLIRenameIsShownAsTyped(t *testing.T) {
	t.Parallel()
	m := model.Manifest{CWD: "/work/repos/api", Created: time.Date(2026, 11, 1, 10, 0, 0, 0, time.Local), Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"}}
	snap := model.Snapshot{Title: "登录失败排查：先看网关日志再看鉴权服务的重试", TitleManual: true}
	if got := agentTitle(m, snap, model.Agent{}, "api"); got != snap.Title {
		t.Fatalf("/rename title was rewritten: %q", got)
	}
	// Argo's own rename still wins. Generated native names also stay whole;
	// they do not acquire manual provenance just to avoid prompt truncation.
	m.Title = "Argo 里改的名"
	if got := agentTitle(m, snap, model.Agent{}, "api"); got != "Argo 里改的名" {
		t.Fatalf("manual: %q", got)
	}
	m.Title = ""
	snap.TitleManual = false
	if got := agentTitle(m, snap, model.Agent{}, "api"); got != snap.Title {
		t.Fatalf("generated title: %q", got)
	}
}

func TestSessionLibraryShowsCLIRenameAsTyped(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-4444-4000-8000-000000000001"
	path := writeClaudeSession(t, e.home, root, id, "排查登录失败", "生成的标题")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	const typed = "登录失败排查：先看网关日志再看鉴权服务的重试"
	if _, err := f.WriteString(`{"type":"custom-title","sessionId":"` + id + `","customTitle":"` + typed + `"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	var list []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &list)
	if len(list) != 1 || list[0].Title != typed {
		t.Fatalf("library title: %+v", list)
	}
}

// C2: a session that a CLI outside Argo runs right now (an Orca pane, a plain
// terminal) is not resumed into a second writer; a fork is allowed, and once
// that CLI exits the resume goes ahead.
func TestResumeRefusesASessionRunningOutsideArgo(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	write(t, filepath.Join(bin, "claude"), "#!/bin/sh\nexec sleep 60\n")
	if err := os.Chmod(filepath.Join(bin, "claude"), 0755); err != nil {
		t.Fatal(err)
	}
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-3333-4000-8000-000000000003"
	writeClaudeSession(t, e.home, root, id, "继续这个任务", "外面在跑")

	// The outside CLI, as Claude Code registers itself (pid, session, start).
	outside := exec.Command("sleep", "60")
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "LOOM_TERMINAL_ID=") || strings.HasPrefix(kv, "LOOM_RUN_ID=") || strings.HasPrefix(kv, "TERM_PROGRAM=") {
			continue
		}
		outside.Env = append(outside.Env, kv)
	}
	if err := outside.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { outside.Process.Kill(); outside.Wait() })
	pid := outside.Process.Pid
	start := ""
	for deadline := time.Now().Add(5 * time.Second); start == "" && time.Now().Before(deadline); {
		start = providers.ProcessStart(pid)
	}
	write(t, filepath.Join(e.home, ".claude", "sessions", fmt.Sprintf("%d.json", pid)),
		fmt.Sprintf(`{"pid":%d,"sessionId":%q,"cwd":%q,"procStart":%q,"kind":"interactive","entrypoint":"cli","status":"busy"}`, pid, id, root, start))

	runs, _ := store.List()
	w := e.do(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, bearer)
	if w.Code != http.StatusConflict || (!strings.Contains(w.Body.String(), "正在别的程序里运行") && !strings.Contains(w.Body.String(), "已在 Argo 的某个终端里打开")) ||
		!strings.Contains(w.Body.String(), "改用分叉") || !strings.Contains(w.Body.String(), fmt.Sprint(pid)) {
		t.Fatalf("resume of an outside-held session: %d %s", w.Code, w.Body)
	}
	if after, _ := store.List(); len(after) != len(runs) {
		t.Fatalf("refused resume created a run: %d → %d", len(runs), len(after))
	}

	var forked terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/fork", map[string]any{"ws": ws}, &forked)
	if fm, err := store.Manifest(forked.Agent.Run); err != nil || fm.ForkSourceID != id {
		t.Fatalf("fork of an outside-held session: %+v %v", fm, err)
	}

	// The outside CLI exits; its registry file stays (a crash leaves it).
	outside.Process.Kill()
	outside.Wait()
	var resumed terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, &resumed)
	if m, err := store.Manifest(resumed.Agent.Run); err != nil || !m.Resume || m.RootSessionID != id {
		t.Fatalf("resume after the outside CLI exited: %+v %v", m, err)
	}
}

// BG44-01: a session whose CLI runs in one of Argo's own terminals (typed
// there by hand) is not "outside Argo": the 409 says so and names that
// terminal, and the page jumps to it.
func TestResumePointsToTheArgoTerminalHoldingTheSession(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	write(t, filepath.Join(bin, "claude"), "#!/bin/sh\nexec sleep 60\n")
	if err := os.Chmod(filepath.Join(bin, "claude"), 0755); err != nil {
		t.Fatal(err)
	}
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-5555-4000-8000-000000000005"
	writeClaudeSession(t, e.home, root, id, "在终端里手动恢复", "终端里")
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "sleep 60"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })
	old := providers.RegisterExternalSessionOwner(func(engine, home, session string, _ func(int) bool) (providers.ExternalSessionError, bool) {
		return providers.ExternalSessionError{PID: 4244, Where: providers.OwnerArgoTerminal, Shell: term.PID, Evidence: "argv-session"}, session == id
	})
	t.Cleanup(func() { providers.RegisterExternalSessionOwner(old) })
	w := e.do(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, bearer)
	var body struct{ Error, Terminal string }
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusConflict || body.Terminal != term.ID || !strings.HasPrefix(body.Error, "这个会话已在 Argo 的某个终端里打开") {
		t.Fatalf("resume of a session open in an Argo terminal: %d %s", w.Code, w.Body)
	}
}

// WF-21: resuming a Lead's session from the history library continues it as
// the Lead with its requirement ledger (statuses and numbering) and its
// conclusions (FT93-01), even though the history row sends no leader flag; a
// fork stays what the caller asked.
func TestResumeKeepsTheLeadRoleAndLedger(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	write(t, filepath.Join(bin, "claude"), "#!/bin/sh\nexec sleep 60\n")
	if err := os.Chmod(filepath.Join(bin, "claude"), 0755); err != nil {
		t.Fatal(err)
	}
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-7777-4000-8000-000000000007"
	writeClaudeSession(t, e.home, root, id, "带团队做需求", "原生标题")

	var first terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws, "leader": true}, &first)
	run1 := first.Agent.Run
	if _, err := ledger.Sync(run1, []model.Entry{{NativeID: "u1", Text: "做 A"}, {NativeID: "u2", Text: "做 B"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Update(run1, "1", ledger.Change{Status: ledger.StatusDone, Evidence: "已合入"}); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodPost, "/api/agents/"+run1+"/conclusions", map[string]any{"turn": 1, "prompt": "u1", "question": "做 A", "text": "A 已合入"}, nil)
	// FT150-02: the resumed Lead keeps the prompt version its session
	// started with (an older one here), not the current one.
	m1, _ := store.Manifest(run1)
	m1.LeadPromptHash = "0123456789abcdef"
	if err := store.Write(run1, "manifest.json", m1); err != nil {
		t.Fatal(err)
	}
	parent, level := "", 1
	for _, id := range []string{"historical-worker", "recorded-worker"} {
		meta := providers.TaskMeta{ID: id, TaskID: id, Run: run1, ProtocolVersion: providers.TaskProtocolVersion,
			CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyReadonly, Workdir: root, Status: providers.TaskDone, Created: time.Now()}
		if id == "recorded-worker" {
			meta.ParentTaskID, meta.Level = &parent, &level
		}
		protocolTaskFixture(t, meta, "")
	}
	e.api(http.MethodDelete, "/api/terminals/"+first.ID, nil, nil)

	var second terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, &second)
	m2, err := store.Manifest(second.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	if second.Agent.Run == run1 || !m2.Leader || !second.Agent.Leader || m2.LeadPromptHash != m1.LeadPromptHash {
		t.Fatalf("resumed Lead: run %s (first %s) manifest leader=%v terminal leader=%v hash=%q", second.Agent.Run, run1, m2.Leader, second.Agent.Leader, m2.LeadPromptHash)
	}
	if m1.TeamID != run1 || m2.TeamID != run1 {
		t.Fatalf("resume did not retain stable team: first=%q second=%q", m1.TeamID, m2.TeamID)
	}
	assertMembers := func(m model.Manifest) {
		t.Helper()
		// loomd's views share one team reading among the runs (agentHub).
		hub, err := e.s.agents.team(m.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range []teamView{buildTeam(m, "", providers.Load(m), time.Now(), ""), hub} {
			if len(v.Members) != 2 {
				t.Fatalf("resume lost original workers: %+v", v.Members)
			}
			for _, member := range v.Members {
				if member.ID == providers.TaskMemberID("historical-worker") {
					if member.ParentID != nil || member.Depth != nil {
						t.Fatalf("historical worker got guessed ancestry: %+v", member)
					}
				} else if member.ParentID == nil || *member.ParentID != v.ID || member.Depth == nil || *member.Depth != 1 {
					t.Fatalf("top-level parent does not reference team.id: %+v; team=%s", member, v.ID)
				}
			}
		}
	}
	assertMembers(m2)
	if joined := strings.Join(second.Command, " "); !strings.Contains(joined, "--append-system-prompt") || !strings.Contains(joined, "--resume "+id) {
		t.Fatalf("resumed Lead argv: %v", second.Command)
	}
	l, err := ledger.Load(second.Agent.Run)
	if err != nil || len(l.Items) != 2 || l.Items[0].Status != ledger.StatusDone || l.Items[0].Evidence != "已合入" || l.Items[1].Status != ledger.StatusOpen || l.Next != 3 {
		t.Fatalf("carried ledger: %+v %v", l, err)
	}
	// The native turns replayed into the new run are not added twice.
	if l, err = ledger.Sync(second.Agent.Run, []model.Entry{{NativeID: "u1", Text: "做 A"}, {NativeID: "u3", Text: "做 C"}}); err != nil || len(l.Items) != 3 || l.Items[2].ID != "3" {
		t.Fatalf("sync after carry: %+v %v", l, err)
	}
	if old, _ := ledger.Load(run1); len(old.Items) != 2 {
		t.Fatalf("the earlier run's ledger changed: %+v", old)
	}
	// FT93-01: what was marked 「记为结论」 is found again by the session id.
	if c, _, err := loadConclusions(second.Agent.Run); err != nil || len(c.Items) != 1 || c.Items[0].Text != "A 已合入" || c.Next != 2 {
		t.Fatalf("carried conclusions: %+v %v", c, err)
	}
	e.api(http.MethodDelete, "/api/terminals/"+second.ID, nil, nil)
	var third terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, &third)
	m3, err := store.Manifest(third.Agent.Run)
	if err != nil || m3.TeamID != run1 {
		t.Fatalf("second resume changed team: %+v %v", m3, err)
	}
	assertMembers(m3)
	e.api(http.MethodDelete, "/api/terminals/"+third.ID, nil, nil)

	var forked terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/fork", map[string]any{"ws": ws}, &forked)
	fm, err := store.Manifest(forked.Agent.Run)
	if err != nil || fm.Leader || fm.TeamID != "" {
		t.Fatalf("fork of a Lead's session became Lead without asking: %+v %v", fm, err)
	}
	if v := buildTeam(fm, "", providers.Load(fm), time.Now(), ""); len(v.Members) != 0 {
		t.Fatalf("fork inherited the original team: %+v", v.Members)
	}
	if v, err := e.s.agents.team(fm.ID, ""); err != nil || len(v.Members) != 0 {
		t.Fatalf("fork inherited the original team in loomd's view: %+v %v", v.Members, err)
	}
	if fl, _ := ledger.Load(forked.Agent.Run); len(fl.Items) != 0 {
		t.Fatalf("fork got the ledger: %+v", fl)
	}
	if fc, _, _ := loadConclusions(forked.Agent.Run); len(fc.Items) != 0 {
		t.Fatalf("fork got the conclusions: %+v", fc)
	}
}

// WF-20: all=1 adds the sessions of the other workspaces, each naming the
// workspace that contains its cwd; resuming still needs that workspace.
func TestSessionLibraryAcrossWorkspaces(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a := sessionRoot(t, e, "api")
	b := sessionRoot(t, e, "web")
	wsA, wsB := e.workspace(a), e.workspace(b)
	idA, idB := "5f0c6a7e-8888-4000-8000-00000000000a", "5f0c6a7e-8888-4000-8000-00000000000b"
	writeClaudeSession(t, e.home, a, idA, "改 api", "api 标题")
	writeClaudeSession(t, e.home, b, idB, "改 web", "web 标题")
	writeClaudeSession(t, e.home, sessionRoot(t, e, "nowhere"), "5f0c6a7e-8888-4000-8000-00000000000c", "外面", "外面")

	var list []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+wsA, nil, &list)
	if len(list) != 1 || list[0].ID != idA || list[0].WS != wsA || list[0].WSName != "" {
		t.Fatalf("own workspace: %+v", list)
	}
	e.api(http.MethodGet, "/api/sessions?ws="+wsA+"&all=1", nil, &list)
	got := map[string]sessionView{}
	for _, s := range list {
		got[s.ID] = s
	}
	if len(list) != 2 || got[idA].WS != wsA || got[idB].WS != wsB || got[idB].Context != "root:"+b || got[idB].WSName == "" {
		t.Fatalf("all workspaces: %+v", list)
	}
	if w := e.do(http.MethodPost, "/api/sessions/"+idB+"/resume", map[string]any{"ws": wsA}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("resume through the wrong workspace: %d %s", w.Code, w.Body)
	}
}

// FT90-01: a session a program started is marked headless and titled by
// the directory it ran in before the prompt; the background task that ran
// it only adds its name (BG120-01: a person who resumed it and typed makes
// it theirs). BG120-02: the prefix is the session's own worktree (the task's
// when it has one), not the workspace root every worker shares.
func TestSessionLibraryMarksProgramSessions(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "ws")
	ws := e.workspace(root)
	session := func(id, cwd string, lines ...string) {
		var b strings.Builder
		for i := 0; i < len(lines); i += 2 {
			b.WriteString(`{"type":"user","entrypoint":"` + lines[i] + `","sessionId":"` + id + `","cwd":"` + cwd + `","timestamp":"2026-11-05T09:00:0` + fmt.Sprint(i) + `Z","message":{"role":"user","content":"` + lines[i+1] + `"}}` + "\n")
		}
		write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(cwd), id+".jsonl"), b.String())
	}
	wt := func(name string) string { return filepath.Join(root, "repos", "loom", "worktrees", name) }
	mine, progA, progB, worker, resumed := "5f0c6a7e-9090-4000-8000-000000000001", "5f0c6a7e-9090-4000-8000-000000000002",
		"5f0c6a7e-9090-4000-8000-000000000003", "5f0c6a7e-9090-4000-8000-000000000004", "5f0c6a7e-9090-4000-8000-000000000005"
	session(mine, root, "cli", "昨晚的方案讨论")
	session(progA, wt("fix-[perf]*?"), "sdk-cli", "你在为 Argo 开发一个功能分支")
	session(progB, wt("fix-b"), "sdk-cli", "你在为 Argo 开发一个功能分支")
	session(worker, filepath.Join(root, "web"), "sdk-cli", "你在为 Argo 开发另一个分支")
	session(resumed, root, "sdk-cli", "派出去的活", "cli", "我接着聊")
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	for _, task := range []providers.TaskMeta{
		{ID: "t-old", Name: "旧名字", SessionID: worker, Created: created},
		{ID: "t-new", Name: "session_origin", SessionID: worker, Created: created.Add(time.Hour), Worktree: &providers.TaskWorktree{Path: wt("task-wt")}},
		{ID: "t-res", Name: "接手的任务", SessionID: resumed, Created: created},
	} {
		task.Engine = "claude"
		b, _ := json.Marshal(task)
		write(t, filepath.Join(dir, task.ID, "meta.json"), string(b))
	}

	var list []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &list)
	got := map[string]sessionView{}
	for _, s := range list {
		got[s.ID] = s
	}
	auto := func(prompt string) string { return model.FormatAutoTitle(prompt, created, "test", time.Local) }
	for _, c := range []struct{ id, kind, title, worker string }{
		{mine, "interactive", auto("昨晚的方案讨论"), ""},
		{progA, "headless", "fix-[perf]*? · " + auto("你在为 Argo 开发一个功能分支"), ""},
		{progB, "headless", "fix-b · " + auto("你在为 Argo 开发一个功能分支"), ""},
		{worker, "headless", "task-wt · " + auto("你在为 Argo 开发另一个分支"), "session_origin"},
		{resumed, "interactive", auto("派出去的活"), "接手的任务"},
	} {
		if s := got[c.id]; s.Kind != c.kind || s.Title != c.title || s.Worker != c.worker {
			t.Errorf("%s: kind %q title %q worker %q, want %q %q %q", c.id, s.Kind, s.Title, s.Worker, c.kind, c.title, c.worker)
		}
	}
	// FT89-02: a pasted resume command names the session as the library does.
	fakeAgent(t, e)
	var fresh terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC"}, &fresh)
	var check resumeCheck
	e.api(http.MethodGet, "/api/sessions/"+worker+"/resume-check?ws="+ws+"&run="+fresh.Agent.Run+"&engine=claude", nil, &check)
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &list) // the CLIs fakeAgent added
	row := sessionView{}
	for _, s := range list {
		if s.ID == worker {
			row = s
		}
	}
	if check.Session == nil || check.Session.Title != row.Title || check.Session.Worker != "session_origin" || row.Profile == "" ||
		check.Session.Profile != row.Profile || check.Session.ProfileMissing != row.ProfileMissing {
		t.Errorf("resume-check names the worker session differently: %+v", check.Session)
	}
}

func TestProgramTitlePrefix(t *testing.T) {
	for _, c := range []struct{ cwd, worktree, want string }{
		{"/w/repos/loom/worktrees/fix-a", "", "fix-a"},
		{"/w/web", "/w/repos/loom/worktrees/task-wt", "task-wt"},
		{"", "", ""},
		{"/", "", ""},
		{".", "", ""},
	} {
		if got := programTitlePrefix(c.cwd, c.worktree); got != c.want {
			t.Errorf("programTitlePrefix(%q, %q) = %q, want %q", c.cwd, c.worktree, got, c.want)
		}
	}
}

func TestSessionTitleNeedsWorker(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		sess   sessions.Session
		run    model.Manifest
		hasRun bool
		want   bool
	}{
		{"headless fallback", sessions.Session{Kind: sessions.KindHeadless}, model.Manifest{}, false, true},
		{"headless with empty run title", sessions.Session{Kind: sessions.KindHeadless}, model.Manifest{Title: "   "}, true, true},
		{"headless with manual run title", sessions.Session{Kind: sessions.KindHeadless}, model.Manifest{Title: "custom"}, true, false},
		{"headless with custom title", sessions.Session{Kind: sessions.KindHeadless, CustomTitle: "renamed"}, model.Manifest{}, false, false},
		{"headless with native title", sessions.Session{Kind: sessions.KindHeadless, NativeTitle: "native"}, model.Manifest{}, false, false},
		{"interactive fallback", sessions.Session{Kind: sessions.KindInteractive}, model.Manifest{}, false, false},
	}
	for _, tc := range cases {
		if got := sessionTitleNeedsWorker(tc.sess, tc.run, tc.hasRun); got != tc.want {
			t.Errorf("%s: sessionTitleNeedsWorker = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSessionReadOnlyCachesFreshnessIsolationAndRace(t *testing.T) {
	stateRoot := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateRoot)
	home := filepath.Join(t.TempDir(), ".codex")
	transcript1 := filepath.Join(home, "sessions", "2026", "12", "01", "rollout-s1.jsonl")
	transcript2 := filepath.Join(home, "sessions", "2026", "12", "01", "rollout-s2.jsonl")
	write(t, transcript1, "{}\n")
	write(t, transcript2, "{}\n")

	winTokens := int64(200000)
	compactTokens := int64(150000)
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	origin := model.Manifest{
		Version: 2, ID: "run-origin", Created: base, CWD: stateRoot, WorkspaceID: "ws-1",
		Profile: model.Profile{
			Name: "codex", Engine: "codex", Command: "codex",
			Args: []string{"--a"}, Models: []string{"m1"}, FallbackModels: []string{"fb1"},
			NativeHome: home,
		},
		NativeHome: home, RootSessionID: "sess-1", Transcript: transcript1,
		Leader:       true,
		LeadPrompt:   &model.LeadPromptSnapshot{Text: "lead prompt", Source: providers.LeadCustom},
		HandedTo:     &model.HandOff{Run: "fork-1", Name: "Fork", At: base},
		Budget:       &model.Budget{Minutes: 30, Notified: map[string]float64{"minutes": 1800}, Notice: &model.BudgetNotice{Kind: "minutes", At: base, Value: 1800, Limit: 1800}},
		CodexContext: &model.CodexContext{WindowTokens: &winTokens, AutoCompactTokens: &compactTokens},
		Title:        "initial title",
	}
	resumed := model.Manifest{
		Version: 2, ID: "run-resumed", Created: base.Add(time.Minute), CWD: stateRoot, WorkspaceID: "ws-1",
		Profile:       model.Profile{Name: "codex", Engine: "codex", Command: "codex", NativeHome: home},
		NativeHome:    home,
		RootSessionID: "sess-1",
		Transcript:    transcript1,
		Resume:        true,
		TeamID:        "run-origin",
	}
	if err := store.Create(origin); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(resumed); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(origin.ID, "binding.json", providers.Binding{SessionID: "sess-1", Transcript: transcript1}); err != nil {
		t.Fatal(err)
	}

	warningsBefore := statefile.Warnings()

	// 1. Deep-clone safety: mutating returned Manifest slices/pointers must not corrupt readOnlyListed.
	m1, err := store.ManifestReadOnly(origin.ID)
	if err != nil {
		t.Fatal(err)
	}
	m1.Profile.Args[0] = "MUTATED"
	m1.Profile.Models[0] = "MUTATED"
	m1.Profile.FallbackModels[0] = "MUTATED"
	m1.LeadPrompt.Text = "MUTATED"
	m1.HandedTo.Name = "MUTATED"
	m1.Budget.Notified["minutes"] = 999
	m1.Budget.Notice.Kind = "MUTATED"
	*m1.CodexContext.WindowTokens = 1
	*m1.CodexContext.AutoCompactTokens = 2

	m2, err := store.ManifestReadOnly(origin.ID)
	if err != nil {
		t.Fatal(err)
	}
	if m2.Profile.Args[0] != "--a" || m2.Profile.Models[0] != "m1" || m2.Profile.FallbackModels[0] != "fb1" ||
		m2.LeadPrompt.Text != "lead prompt" || m2.HandedTo.Name != "Fork" ||
		m2.Budget.Notified["minutes"] != 1800 || m2.Budget.Notice.Kind != "minutes" ||
		*m2.CodexContext.WindowTokens != 200000 || *m2.CodexContext.AutoCompactTokens != 150000 {
		t.Fatalf("readOnlyListed leaked caller mutation: %+v", m2)
	}

	// 2. ReadOnlyTeams resolves team runs and manifests consistently.
	teams, err := providers.LoadReadOnlyTeams(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	runs, unreadable, ok := teams.RunsFor(resumed)
	if !ok || unreadable || !runs[origin.ID] || !runs[resumed.ID] {
		t.Fatalf("LoadReadOnlyTeams.RunsFor(resumed) = (%v, %v, %v), want both runs readable", runs, unreadable, ok)
	}
	if gotM, found := teams.Manifest(origin.ID); !found || gotM.Title != "initial title" {
		t.Fatalf("LoadReadOnlyTeams.Manifest(origin) = (%+v, %v)", gotM, found)
	}
	if _, _, ok := teams.RunsFor(model.Manifest{ID: "unknown-run", WorkspaceID: "ws-1", Profile: model.Profile{Engine: "codex"}}); ok {
		t.Fatal("RunsFor unexpectedly matched unknown run")
	}

	// 3. Binding cache freshness: update, corrupt, repair, delete reflect immediately.
	if b := providers.BindExplicit(origin); b.SessionID != "sess-1" {
		t.Fatalf("initial BindExplicit = %+v", b)
	}
	if err := store.Write(origin.ID, "binding.json", providers.Binding{SessionID: "sess-2", Transcript: transcript2}); err != nil {
		t.Fatal(err)
	}
	if b := providers.BindExplicit(origin); b.SessionID != "sess-2" || b.Transcript != transcript2 {
		t.Fatalf("updated BindExplicit = %+v, want sess-2", b)
	}
	originDir, err := store.Dir(origin.ID)
	if err != nil {
		t.Fatal(err)
	}
	bindingPath := filepath.Join(originDir, "binding.json")
	if err := os.WriteFile(bindingPath, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if b := providers.BindExplicit(origin); b.SessionID != "sess-1" {
		t.Fatalf("corrupt binding should fall back to manifest root session, got %+v", b)
	}
	teamsCorrupt, err := providers.LoadReadOnlyTeams(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, unreadable, ok := teamsCorrupt.RunsFor(resumed); !ok || !unreadable {
		t.Fatalf("corrupt origin binding should mark resumed unreadable: ok=%v unreadable=%v", ok, unreadable)
	}
	// Repair binding and verify immediate recovery (no cached error).
	if err := store.Write(origin.ID, "binding.json", providers.Binding{SessionID: "sess-1", Transcript: transcript1}); err != nil {
		t.Fatal(err)
	}
	teamsRepaired, err := providers.LoadReadOnlyTeams(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if runs, unreadable, ok := teamsRepaired.RunsFor(resumed); !ok || unreadable || !runs[origin.ID] {
		t.Fatalf("repaired binding did not recover: runs=%v unreadable=%v ok=%v", runs, unreadable, ok)
	}

	// 4. Manifest cache freshness: corrupt, repair, and removal reflect immediately without publishing warnings.
	manifestPath := filepath.Join(originDir, "manifest.json")
	rawBackup, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, []byte("{bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ManifestReadOnly(origin.ID); err == nil {
		t.Fatal("ManifestReadOnly returned stale cache after corruption")
	}
	if _, broken, err := store.ListReadOnly(); err != nil || len(broken) != 1 || broken[0].Run != origin.ID {
		t.Fatalf("ListReadOnly after corruption: broken=%+v err=%v", broken, err)
	}
	if err := os.WriteFile(manifestPath, rawBackup, 0600); err != nil {
		t.Fatal(err)
	}
	if m, err := store.ManifestReadOnly(origin.ID); err != nil || m.ID != origin.ID {
		t.Fatalf("ManifestReadOnly after repair: %+v %v", m, err)
	}
	if !reflect.DeepEqual(warningsBefore, statefile.Warnings()) {
		t.Fatalf("read-only caches published warnings: before=%v after=%v", warningsBefore, statefile.Warnings())
	}

	// 5. Concurrency under -race across read-only manifest/binding/team/session helpers.
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if _, err := store.ManifestReadOnly(origin.ID); err != nil {
					t.Errorf("concurrent ManifestReadOnly: %v", err)
					return
				}
				if _, err := newestRunsBySession(); err != nil {
					t.Errorf("concurrent newestRunsBySession: %v", err)
					return
				}
				_ = sessionWorkers()
				rt, err := providers.LoadReadOnlyTeams(context.Background())
				if err != nil {
					t.Errorf("concurrent LoadReadOnlyTeams: %v", err)
					return
				}
				if runs, unreadable, ok := rt.RunsFor(resumed); !ok || unreadable || !runs[origin.ID] {
					t.Errorf("concurrent RunsFor: %v %v %v", runs, unreadable, ok)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestUnmanagedFingerprintTracksUnreadWaitingIDsAndAskQuestionID(t *testing.T) {
	t.Parallel()
	base := &terminalUnmanaged{
		Engine:     "claude",
		State:      "waiting",
		Unread:     true,
		WaitingIDs: []string{"q1"},
		Ask:        &unmanagedAsk{QuestionID: "q1", Kind: "question", Text: "Continue?"},
	}
	fp0 := fingerprintUnmanaged("ws1", base)

	t.Run("unread flip", func(t *testing.T) {
		u := *base
		u.Unread = false
		if fingerprintUnmanaged("ws1", &u) == fp0 {
			t.Fatal("fingerprintUnmanaged ignored Unread change")
		}
	})
	t.Run("waitingIDs change", func(t *testing.T) {
		u := *base
		u.WaitingIDs = []string{"q1", "q2"}
		if fingerprintUnmanaged("ws1", &u) == fp0 {
			t.Fatal("fingerprintUnmanaged ignored WaitingIDs change")
		}
	})
	t.Run("askQuestionID change", func(t *testing.T) {
		u := *base
		u.Ask = &unmanagedAsk{QuestionID: "q2", Kind: "question", Text: "Continue?"}
		if fingerprintUnmanaged("ws1", &u) == fp0 {
			t.Fatal("fingerprintUnmanaged ignored Ask.QuestionID change")
		}
	})
	t.Run("askPlainText flip", func(t *testing.T) {
		u := *base
		u.Ask = &unmanagedAsk{QuestionID: "q1", Kind: "question", Text: "Continue?", PlainText: true}
		if fingerprintUnmanaged("ws1", &u) == fp0 {
			t.Fatal("fingerprintUnmanaged ignored Ask.PlainText change")
		}
	})
}

func TestTerminalSeenPublishesAgentEvents(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	repo, _ := e.repos()
	ws := e.workspace(repo)
	bin := filepath.Join(e.home, "bin", "claude")
	writeExec(t, bin, fakeStatusCLI)

	// 1. Workspace terminal: terminalSeen publishes {WS, Terminal, TerminalState: true}.
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": repo}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": bin + " blocked\n"}, nil)
	waitScreen(t, e, term.ID, "PSREADY")
	u := waitUnmanaged(t, e, term.ID, stateIs("waiting", "等你回答"))

	sub, cancel := e.s.agents.subscribe()
	defer cancel()
	drainEvents := func() {
		for {
			select {
			case <-sub.C:
			default:
				return
			}
		}
	}
	drainEvents()

	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/seen", map[string]any{"waitingIDs": u.WaitingIDs}, &term)
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-sub.C:
			if ev.WS == ws && ev.Terminal == term.ID && ev.TerminalState {
				goto externalCase
			}
		case <-deadline:
			t.Fatalf("workspace terminalSeen did not publish TerminalState event for ws=%s terminal=%s", ws, term.ID)
		}
	}

externalCase:
	// 2. Unscoped terminal (WS == ""): terminalSeen publishes {External: true}.
	extDir := t.TempDir()
	extInfo, err := e.s.PTY.Create(ptyd.CreateSpec{CWD: extDir, Command: []string{"/bin/sh", "-c", bin + " blocked"}})
	if err != nil {
		t.Fatal(err)
	}
	waitScreen(t, e, extInfo.ID, "PSREADY")
	extU := waitUnmanaged(t, e, extInfo.ID, stateIs("waiting", "等你回答"))
	drainEvents()

	var extView terminalView
	e.api(http.MethodPost, "/api/terminals/"+extInfo.ID+"/seen", map[string]any{"waitingIDs": extU.WaitingIDs}, &extView)
	deadline = time.After(2 * time.Second)
	for {
		select {
		case ev := <-sub.C:
			if ev.External {
				return
			}
		case <-deadline:
			t.Fatalf("external terminalSeen (ws=%q) did not publish External event", extInfo.WS)
		}
	}
}

// Regression test for Bug #10, R02, and cross-workspace newTab approval:
// 1. Agents attempting cross-workspace newTab:true resume get 403 immediately
//    on foreign target workspace, 202 Pending Approval (with no launch) via
//    cliRequest for their own workspace, and 403 on unapproved dispatchCLIRequest;
//    approving executes while preserving FT8-03 readonly Autonomy and refusing Leader.
// 2. R02: Agents sharing a root with another workspace are refused with 403 on
//    both POST /api/sessions/{id}/resume (newTab:false) and POST /api/sessions/{id}/fork.
// 3. Human cross-workspace newTab:true resumes preserve FT8-03 restricted Autonomy
//    (never widening back to full or Leader), including after /clear moved binding.json
//    and in read-only resume previews.
func TestSessionResumeNewTabWorkspaceIsolationAndAutonomyPreservation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	e.s.Handler()
	fakeAgent(t, e)

	rootA := sessionRoot(t, e, "ws-a")
	rootB := sessionRoot(t, e, "ws-b")
	wsA := e.workspace(rootA)
	wsB := e.workspace(rootB)
	wsShared := e.workspace(rootB)

	claudeHome := filepath.Join(e.home, ".claude")
	sid := store.UUID()
	trPath := writeClaudeSession(t, e.home, rootB, sid, "restricted review", "review")

	restrictedRun := model.Manifest{
		Version: 1, ID: "run-ws-b-readonly", Created: time.Now().UTC(),
		CWD: rootB, WorkspaceID: wsB, NativeHome: claudeHome,
		RootSessionID: sid, Transcript: trPath,
		Title: "wsB private title", Autonomy: providers.AutonomyReadonly,
		Profile: model.Profile{Name: "Fake CC", Engine: "claude", Command: "fakecc", NativeHome: claudeHome},
	}
	if err := store.Create(restrictedRun); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(restrictedRun.ID, "binding.json", providers.Binding{SessionID: sid, Transcript: trPath}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.s.LoginEnvPeek = func() ([]string, bool) { return []string{"PATH=" + os.Getenv("PATH")}, true }

	// 1a. Foreign target workspace (--workspace wsB from wsA) fails immediately
	// with 403 "不属于调用方工作区" and creates NO approval.
	agentA := cliCaller{Run: "agent-in-ws-a", Workspace: wsA, Agent: true}
	foreignWSBody, _ := json.Marshal(map[string]any{
		"ws": wsB, "engine": "claude", "newTab": true, "profile": "Fake CC",
	})
	respForeignWS, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{
		Method: http.MethodPost, Path: "/api/sessions/" + sid + "/resume", Body: foreignWSBody,
	}, agentA)
	if err != nil {
		t.Fatalf("cliRequest foreign target workspace: %v", err)
	}
	if respForeignWS.Status != http.StatusForbidden || !strings.Contains(string(respForeignWS.Body), "不属于调用方工作区") {
		t.Fatalf("foreign target ws status=%d body=%s, want 403 不属于调用方工作区", respForeignWS.Status, respForeignWS.Body)
	}
	if len(e.s.approvals.pending()) != 0 {
		t.Fatalf("foreign target ws unexpectedly created approval: %+v", e.s.approvals.pending())
	}

	// 1b. Unapproved Agent in wsA attempting cross-workspace newTab:true resume
	// of wsB's session gets 202 Pending Approval with NO terminal/agent launched,
	// and direct dispatchCLIRequest without Approved:true still fails closed with 403.
	reqBody, _ := json.Marshal(map[string]any{
		"ws": wsA, "engine": "claude", "newTab": true, "profile": "Fake CC",
	})
	reqCross := argocli.Request{
		Method: http.MethodPost, Path: "/api/sessions/" + sid + "/resume", Body: reqBody,
	}
	resp, err := e.s.cliRequest(context.Background(), e.s.apiMux, reqCross, agentA)
	if err != nil {
		t.Fatalf("cliRequest cross-workspace newTab resume: %v", err)
	}
	if resp.Status != http.StatusAccepted {
		t.Fatalf("Agent cross-workspace newTab resume status = %d, want 202 Accepted (%s)", resp.Status, resp.Body)
	}
	var pendingA struct {
		Pending bool   `json:"pending"`
		ID      string `json:"id"`
	}
	if err := json.Unmarshal(resp.Body, &pendingA); err != nil || !pendingA.Pending || pendingA.ID == "" {
		t.Fatalf("cross-workspace newTab pending receipt: %s (%v)", resp.Body, err)
	}
	if terms, err := e.s.PTY.List(); err != nil || len(terms) != 0 {
		t.Fatalf("unapproved cross-workspace newTab launched terminal: %+v %v", terms, err)
	}
	if item, err := e.s.approvals.get(pendingA.ID); err != nil || !strings.Contains(item.Summary, "跨工作区恢复会话到新标签") {
		t.Fatalf("cross-workspace approval summary = %+v, err=%v", item, err)
	}
	rDirect, hDirect, routeDirect, err := e.s.prepareCLIRequest(context.Background(), e.s.apiMux, reqCross)
	if err != nil {
		t.Fatalf("prepareCLIRequest: %v", err)
	}
	directResp, err := e.s.dispatchCLIRequest(rDirect, reqCross, hDirect, routeDirect, agentA)
	if err != nil || directResp.Status != http.StatusForbidden {
		t.Fatalf("unapproved dispatchCLIRequest status=%d err=%v body=%s, want 403 Forbidden", directResp.Status, err, directResp.Body)
	}

	// 1c. Agent in wsShared (sharing rootB with wsB):
	// - newTab:true routes to 202 Pending Approval (no launch), and direct unapproved dispatch gets 403.
	// - R02: newTab:false and /fork are both refused with 403 Forbidden (even if Approved were true).
	agentShared := cliCaller{Run: "agent-in-ws-shared", Workspace: wsShared, Agent: true}
	sharedBody, _ := json.Marshal(map[string]any{
		"ws": wsShared, "engine": "claude", "newTab": true, "profile": "Fake CC",
	})
	reqShared := argocli.Request{
		Method: http.MethodPost, Path: "/api/sessions/" + sid + "/resume", Body: sharedBody,
	}
	respShared, err := e.s.cliRequest(context.Background(), e.s.apiMux, reqShared, agentShared)
	if err != nil {
		t.Fatalf("cliRequest shared-root newTab resume: %v", err)
	}
	if respShared.Status != http.StatusAccepted {
		t.Fatalf("Agent shared-root foreign-run newTab resume status = %d, want 202 Accepted (%s)", respShared.Status, respShared.Body)
	}
	if terms, err := e.s.PTY.List(); err != nil || len(terms) != 0 {
		t.Fatalf("unapproved shared-root newTab launched terminal: %+v %v", terms, err)
	}
	rSh, hSh, routeSh, err := e.s.prepareCLIRequest(context.Background(), e.s.apiMux, reqShared)
	if err != nil {
		t.Fatalf("prepareCLIRequest shared: %v", err)
	}
	if directSh, err := e.s.dispatchCLIRequest(rSh, reqShared, hSh, routeSh, agentShared); err != nil || directSh.Status != http.StatusForbidden {
		t.Fatalf("unapproved shared-root dispatch status=%d err=%v body=%s, want 403 Forbidden", directSh.Status, err, directSh.Body)
	}

	// R02 regression: newTab:false and /fork from agentShared must be refused with 403.
	pendingBeforeR02 := len(e.s.approvals.pending())
	for _, tc := range []struct {
		name string
		path string
		body map[string]any
	}{
		{"resume newTab=false", "/api/sessions/" + sid + "/resume", map[string]any{"ws": wsShared, "engine": "claude", "newTab": false, "profile": "Fake CC"}},
		{"fork", "/api/sessions/" + sid + "/fork", map[string]any{"ws": wsShared, "engine": "claude", "profile": "Fake CC"}},
	} {
		raw, _ := json.Marshal(tc.body)
		req := argocli.Request{Method: http.MethodPost, Path: tc.path, Body: raw}
		got, err := e.s.cliRequest(context.Background(), e.s.apiMux, req, agentShared)
		if err != nil {
			t.Fatalf("R02 %s cliRequest: %v", tc.name, err)
		}
		if got.Status != http.StatusForbidden {
			t.Fatalf("R02 %s status = %d, want 403 Forbidden (%s)", tc.name, got.Status, got.Body)
		}
		// Even Approved:true must not bypass R02 on newTab:false or /fork.
		r2, h2, route2, err := e.s.prepareCLIRequest(context.Background(), e.s.apiMux, req)
		if err != nil {
			t.Fatalf("R02 %s prepareCLIRequest: %v", tc.name, err)
		}
		approvedShared := agentShared
		approvedShared.Approved = true
		if got2, err := e.s.dispatchCLIRequest(r2, req, h2, route2, approvedShared); err != nil || got2.Status != http.StatusForbidden {
			t.Fatalf("R02 %s approved dispatch status=%d err=%v body=%s, want 403 Forbidden", tc.name, got2.Status, err, got2.Body)
		}
	}
	if len(e.s.approvals.pending()) != pendingBeforeR02 {
		t.Fatalf("R02 refused paths unexpectedly created approval")
	}

	// 2a. Human cross-workspace newTab:true resume is allowed, keeps wsB's
	// restricted Autonomy (never widens to full), and does not inherit wsB's
	// team/title/trustedRunID.
	plan, refused := e.s.prepareSession(context.Background(), sessionAction{
		WS: wsA, Engine: "claude", NewTab: true, Profile: "Fake CC",
	}, sid, false)
	if refused != nil {
		t.Fatalf("human cross-workspace newTab resume refused: %+v", refused)
	}
	if plan.m.Autonomy != providers.AutonomyReadonly {
		t.Fatalf("cross-workspace newTab resume dropped Autonomy: got %q, want %q", plan.m.Autonomy, providers.AutonomyReadonly)
	}
	if plan.trustedRunID != "" || plan.m.Title != "" || !plan.crossWorkspace {
		t.Fatalf("cross-workspace plan leaked foreign trust or missed flag: trusted=%q title=%q crossWS=%v", plan.trustedRunID, plan.m.Title, plan.crossWorkspace)
	}

	// 2b. Human cross-workspace newTab:true requesting Leader mode on a
	// previously restricted session must be refused.
	if _, refusedLeader := e.s.prepareSession(context.Background(), sessionAction{
		WS: wsA, Engine: "claude", NewTab: true, Profile: "Fake CC", Leader: true,
	}, sid, false); refusedLeader == nil || refusedLeader.err == nil || !strings.Contains(refusedLeader.err.Error(), "团队 Leader") {
		t.Fatalf("cross-workspace newTab resume allowed Leader on restricted session: %+v", refusedLeader)
	}

	// 2c. Read-only resume preview also reports readonly across workspaces.
	previewPlan, previewRefused := e.s.prepareSessionPreview(context.Background(), sessionAction{
		WS: wsA, Engine: "claude", NewTab: true, Profile: "Fake CC",
	}, sid)
	if previewRefused != nil {
		t.Fatalf("cross-workspace preview refused: %+v", previewRefused)
	}
	if got := previewPlan.resumePreview().Autonomy; got != providers.AutonomyReadonly {
		t.Fatalf("cross-workspace preview Autonomy = %q, want %q", got, providers.AutonomyReadonly)
	}

	// 1d. Approving agentA's pending cross-workspace newTab:true request executes
	// cleanly, preserves FT8-03 readonly Autonomy on the launched Agent, and
	// still refuses Leader mode after approval.
	approvedW := e.do(http.MethodPost, "/api/agent-approvals/"+pendingA.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
	if approvedW.Code != http.StatusOK {
		t.Fatalf("approve cross-workspace newTab: %d %s", approvedW.Code, approvedW.Body)
	}
	var approvedView agentApprovalView
	if err := json.Unmarshal(approvedW.Body.Bytes(), &approvedView); err != nil || approvedView.Status != approvalExecuted || approvedView.HTTPStatus != http.StatusOK {
		t.Fatalf("approved cross-workspace view: %+v (%v)", approvedView, err)
	}
	var launchedTerm terminalView
	if err := json.Unmarshal(approvedView.Result, &launchedTerm); err != nil || launchedTerm.ID == "" || launchedTerm.WS != wsA || launchedTerm.Agent == nil {
		t.Fatalf("approved cross-workspace launched terminal: %s (%v)", approvedView.Result, err)
	}
	launchedManifest, err := store.Manifest(launchedTerm.Agent.Run)
	if err != nil {
		t.Fatalf("store.Manifest(%s): %v", launchedTerm.Agent.Run, err)
	}
	if launchedManifest.Autonomy != providers.AutonomyReadonly {
		t.Fatalf("approved cross-workspace Agent dropped FT8-03 Autonomy: got %q, want %q", launchedManifest.Autonomy, providers.AutonomyReadonly)
	}
	e.api(http.MethodDelete, "/api/terminals/"+launchedTerm.ID, nil, nil)
	if dir, err := store.Dir(launchedTerm.Agent.Run); err == nil {
		_ = os.RemoveAll(dir)
	}

	leaderBody, _ := json.Marshal(map[string]any{
		"ws": wsA, "engine": "claude", "newTab": true, "profile": "Fake CC", "leader": true,
	})
	respLeader, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{
		Method: http.MethodPost, Path: "/api/sessions/" + sid + "/resume", Body: leaderBody,
	}, agentA)
	if err != nil || respLeader.Status != http.StatusAccepted {
		t.Fatalf("cross-workspace leader pending status=%d err=%v body=%s", respLeader.Status, err, respLeader.Body)
	}
	var pendingLeader struct{ ID string }
	if err := json.Unmarshal(respLeader.Body, &pendingLeader); err != nil || pendingLeader.ID == "" {
		t.Fatalf("leader pending id: %s (%v)", respLeader.Body, err)
	}
	leaderApproveW := e.do(http.MethodPost, "/api/agent-approvals/"+pendingLeader.ID+"/approve", nil, e.pageCookie(), origin("http://"+e.host))
	var leaderView agentApprovalView
	if leaderApproveW.Code != http.StatusOK || json.Unmarshal(leaderApproveW.Body.Bytes(), &leaderView) != nil || leaderView.Status != approvalFailed || !strings.Contains(string(leaderView.Result), "团队 Leader") {
		t.Fatalf("approved cross-workspace leader must be refused: code=%d view=%+v result=%s", leaderApproveW.Code, leaderView, leaderView.Result)
	}

	// 2d. Even after /clear moves binding.json to another session, the original
	// launch alias still enforces readonly autonomy across workspaces.
	otherTr := filepath.Join(filepath.Dir(trPath), store.UUID()+".jsonl")
	if err := store.Write(restrictedRun.ID, "binding.json", providers.Binding{SessionID: "after-clear", Transcript: otherTr}); err != nil {
		t.Fatal(err)
	}
	planAfterClear, refusedAfterClear := e.s.prepareSession(context.Background(), sessionAction{
		WS: wsA, Engine: "claude", NewTab: true, Profile: "Fake CC",
	}, sid, false)
	if refusedAfterClear != nil {
		t.Fatalf("resume after /clear refused: %+v", refusedAfterClear)
	}
	if planAfterClear.m.Autonomy != providers.AutonomyReadonly {
		t.Fatalf("autonomy dropped after /clear moved binding: got %q, want %q", planAfterClear.m.Autonomy, providers.AutonomyReadonly)
	}

	// 2e. Corrupt binding.json on a restricted run in the same native home fails closed.
	if err := store.WriteFile(restrictedRun.ID, "binding.json", []byte("{broken")); err != nil {
		t.Fatal(err)
	}
	if _, refusedCorrupt := e.s.prepareSession(context.Background(), sessionAction{
		WS: wsA, Engine: "claude", NewTab: true, Profile: "Fake CC",
	}, sid, false); refusedCorrupt == nil {
		t.Fatal("corrupt binding.json on restricted run must fail closed")
	}
}
