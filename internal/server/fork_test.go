package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/handoff"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestCodexForkAcrossClearEnter(t *testing.T) {
	refused := errors.New("Enter refused")
	for _, tc := range []struct {
		name, command string
		enterErr      error
		switchOnEnter bool
		wantSource    string
	}{
		{"instant", "/new", nil, true, "replacement"},
		{"delayed", "/clear", nil, false, ""},
		{"refused", "/clear", refused, false, "before-enter"},
		{"lost-ack", "/new", errAgentInputUnknown, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, terms, _ := queueScopeFixture(t)
			dst, err := s.queue.targetOf(m.ID, terms)
			if err != nil {
				t.Fatal(err)
			}
			// The cached target predates the conversation in the composer.
			rebindQueueScope(t, s, m, "before-enter")
			var writes []string
			queueWriteAgentInput = func(_ *Server, _ context.Context, _ ptyd.Info, data []byte, _ bool, check func() error) error {
				if err := check(); err != nil {
					return markNotSent(err)
				}
				writes = append(writes, string(data))
				if string(data) == "\r" {
					var doc queueDoc
					if err := store.Read(m.ID, queueFileName, &doc); err != nil || doc.CodexClear == nil || doc.CodexClear.Session != "before-enter" || doc.CodexClear.Launch != m.LaunchID {
						t.Errorf("clear at Enter = %+v, err=%v", doc.CodexClear, err)
					}
					if tc.switchOnEnter {
						rebindQueueScope(t, s, m, "replacement")
					}
					return tc.enterErr
				}
				return nil
			}
			q, err := s.queue.get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			err = s.queue.write(q, dst, queueItem{ID: "command", Text: tc.command, Submit: true})
			q.mu.Unlock()
			s.queue.release(m.ID, q)
			if !errors.Is(err, tc.enterErr) || !slices.Equal(writes, []string{string(bracketedPaste(tc.command)), "\r"}) {
				t.Fatalf("writes = %q, err=%v", writes, err)
			}
			s.queue.untext()
			s.queue = newQueueHub(s)
			t.Cleanup(s.queue.untext)
			f, err := s.nativeForkManifest(m)
			if tc.wantSource == "" {
				if err == nil || !strings.Contains(err.Error(), "正在切换会话") {
					t.Fatalf("fork of cleared thread = %q, err=%v", f.ForkSourceID, err)
				}
				rebindQueueScope(t, s, m, "replacement")
				f, err = s.nativeForkManifest(m)
				tc.wantSource = "replacement"
			}
			if err != nil || f.ForkSourceID != tc.wantSource || f.NativeHome != m.NativeHome {
				t.Fatalf("fork = %q in %q, err=%v", f.ForkSourceID, f.NativeHome, err)
			}
		})
	}
}

func TestCodexForkAfterPathOnlyClear(t *testing.T) {
	s, m, _, writes := queueScopeFixture(t)
	rebindQueueScope(t, s, m, "current")
	b := providers.BindExplicit(m)
	b.SessionID = ""
	if err := store.Write(m.ID, "binding.json", b); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Deliver(m.ID, "/clear", DeliverOptions{When: "now", Submit: true, User: true}); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 2 || <-writes != string(bracketedPaste("/clear")) || <-writes != "\r" {
		t.Fatal("clear command did not reach Enter")
	}
	var doc queueDoc
	if err := store.Read(m.ID, queueFileName, &doc); err != nil || doc.CodexClear == nil || doc.CodexClear.Session != "current" {
		t.Errorf("path-only clear recorded %+v, err=%v", doc.CodexClear, err)
	}
	if f, err := s.nativeForkManifest(m); err == nil || !strings.Contains(err.Error(), "正在切换会话") {
		t.Fatalf("path-only clear allowed fork of %q, err=%v", f.ForkSourceID, err)
	}
}

func TestCodexForkRefusesUnreadableClearState(t *testing.T) {
	s, m, _ := openingQueueFixture(t)
	if err := store.WriteFile(m.ID, queueFileName, []byte("{")); err != nil {
		t.Fatal(err)
	}
	if f, err := s.nativeForkManifest(m); err == nil || f.ForkSourceID != "" {
		t.Fatalf("unreadable clear state allowed a fork of %q", f.ForkSourceID)
	}
}

func TestHandoffPreviewMatchesFirstMessage(t *testing.T) {
	const secret = "SyntheticAa1234567890Zz0987654321"
	src := handoff.Source{Task: "password=" + secret,
		Messages: []handoff.Message{{Role: "user", Text: "password=" + secret}, {Role: "assistant", Text: "Authorization: Bearer " + secret}},
		Terminal: "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("a", 64) + "\n-----END PRIVATE KEY-----",
	}
	for _, opts := range []handoff.Options{{}, {Omit: []string{handoff.KeyTerminal}}} {
		preview := previewOf(src, opts)
		message, submit := handoff.Compose(handoff.BuildWith(src, opts), "password="+secret, true)
		if !submit || !strings.HasPrefix(message, preview.Text+"\n---\n") {
			t.Fatal("first message must carry the exact masked preview")
		}
		data, err := json.Marshal(preview)
		if err != nil || strings.Contains(string(data), secret) || strings.Contains(message, secret) {
			t.Fatal("handoff preview, turn labels and first message must be masked")
		}
		if preview.Chars != utf8.RuneCountInString(preview.Text) {
			t.Fatal("preview length must describe the masked text")
		}
	}
}

// A CLI of another engine (traex, gemini) starts as a plain agent terminal:
// its own arguments only, no lead prompt or observer hooks, and it is still a
// fork of its source.
func TestLaunchOtherEngineHasNoHooks(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: a, Profile: model.Profile{Name: "traex", Engine: "other", Command: "traex", Args: []string{"--yolo"}}, ForkRunID: "20261031-000000-0000aaaa", LaunchID: store.UUID()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	info, err := e.s.LaunchAgent(m, "/bin/echo", ws, a, "root:"+a, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/bin/false", "_agent", m.ID, "--", "/bin/echo", "--yolo"}; !reflect.DeepEqual(info.Command, want) {
		t.Fatalf("command %q, want %q", info.Command, want)
	}
	var meta agentMeta
	if json.Unmarshal(info.Agent, &meta) != nil || meta.Run != m.ID || meta.Engine != "other" || meta.Fork != m.ForkRunID {
		t.Fatalf("agent meta %s", info.Agent)
	}
	if v := e.s.terminalView(info); v.Agent == nil || v.Agent.Fork != m.ForkRunID {
		t.Fatalf("terminal view %+v", v.Agent)
	}
}

func TestForkRequestChecks(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	if w := e.do("POST", "/api/agents/20261031-000000-0000aaaa/fork", map[string]any{}, bearer); w.Code != 404 {
		t.Fatalf("unknown run: %d %s", w.Code, w.Body)
	}
	if _, err := e.s.fork("x", forkRequest{Placement: "left"}); err == nil {
		t.Fatal("bad placement accepted")
	}
	if _, err := e.s.fork("x", forkRequest{Prompt: string(make([]byte, maxForkPrompt+1))}); err == nil {
		t.Fatal("oversized prompt accepted")
	}
}

func TestInjectedRecordsAreNoConversation(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"<environment_context>\n<cwd>/x</cwd>", "  # AGENTS.md instructions for /x", "<command-name>/clear</command-name>", "<local-command-stdout></local-command-stdout>", "<system-reminder>x"} {
		if !injected(s) {
			t.Errorf("%q should be skipped", s)
		}
	}
	if slices.ContainsFunc([]string{"修复登录超时", "看下 <environment_context> 是什么"}, injected) {
		t.Error("user text skipped")
	}
}

func TestHandoffUsesNativePromptsAndSavedTranscript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "original.jsonl")
	write(t, path, "saved native transcript\n")
	lead := model.Agent{ID: "native-session", Source: path,
		Entries: []model.Entry{
			{Role: "user", NativeID: "u1", Text: "第一部分"},
			{Role: "user", NativeID: "u1", Text: "第二部分"},
			{Role: "assistant", Text: "最新进展"},
			{Role: "user", NativeID: "injected", Text: "This session is being continued from a previous conversation. OLD-COMPACTION"},
		},
		UserTurns: []model.Entry{{NativeID: "u1", Text: "第一部分\n第二部分"}},
	}
	var src handoff.Source
	handoffConversation(&src, lead)
	if src.SessionID != lead.ID || src.Transcript != path || len(src.Messages) != 2 || src.Messages[0].Text != "第一部分\n第二部分" || strings.Contains(handoff.Build(src), "OLD-COMPACTION") {
		t.Fatalf("handoff source: %+v", src)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var missing handoff.Source
	handoffConversation(&missing, lead)
	if missing.Transcript != "" {
		t.Fatalf("missing transcript was offered: %+v", missing)
	}
}

func TestForkRefusesAnotherNativeHome(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	other := t.TempDir()
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake CC","engine":"claude","command":"fakecc"},{"name":"Wrapper","engine":"claude","command":"fakecc","native_home":"`+other+`"}]}`)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	_, err := e.s.fork(term.Agent.Run, forkRequest{CLI: "Wrapper"})
	if err == nil || !errors.Is(err, errInvalid) || !strings.Contains(err.Error(), "会话目录") {
		t.Fatalf("fork into another native home: %v", err)
	}
}

// cli_more 缺口 6: an Agent of another engine started from ＋ has a run, so it
// can be a fork source: the handoff carries its terminal tail.
func TestForkFromAnotherEngine(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakegem"), "#!/bin/sh\necho 'gemini-said: 修好了重试逻辑'\nexec sleep 60\n")
	os.Chmod(filepath.Join(bin, "fakegem"), 0755)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake CC","engine":"claude","command":"fakecc"},{"name":"Fake Gem","engine":"other","command":"fakegem"}]}`)
	a, _ := e.repos()
	ws := e.workspace(a)
	var src terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake Gem"}, &src)
	if src.Agent == nil {
		t.Fatalf("source is not an Agent: %+v", src)
	}
	conn, _, err := e.dial("/api/terminals/"+src.ID+"/io", nil)
	if err != nil {
		t.Fatal(err)
	}
	readScreen(t, conn, "gemini-said:")
	conn.CloseNow()
	info, err := e.s.agentTerminal(src.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	if tail := e.s.handoffSource(src.Agent.Run, info, a).Terminal; !strings.Contains(tail, "gemini-said: 修好了重试逻辑") {
		t.Fatalf("handoff terminal tail: %q", tail)
	}
	before, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.fork(src.Agent.Run, forkRequest{CLI: "Fake CC", Handoff: handoff.Options{Context: "full"}}); !errors.Is(err, errInvalid) || !strings.Contains(err.Error(), "没有保存记录") {
		t.Fatalf("full handoff without a transcript: %v", err)
	}
	after, err := store.List()
	if err != nil || len(before) != len(after) {
		t.Fatalf("refused full handoff created a run: before=%d after=%d err=%v", len(before), len(after), err)
	}
	if w := e.do(http.MethodGet, "/api/agents/"+src.Agent.Run+"/handoff?context=full", nil, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("full preview without a transcript: %d %s", w.Code, w.Body)
	}
	v, err := e.s.fork(src.Agent.Run, forkRequest{CLI: "Fake CC"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Fork.Mode != "handoff" || v.Fork.Source != src.Agent.Run || v.Agent == nil {
		t.Fatalf("fork: %+v %+v", v.Fork, v.Agent)
	}
	if m, err := store.Manifest(v.Agent.Run); err != nil || m.ForkRunID != src.Agent.Run || m.Profile.Engine != "claude" {
		t.Fatalf("fork manifest: %+v %v", m, err)
	}
}

// RV-07: launching a managed Agent asks for the review's start snapshot of
// its directory. Since cli_more 缺口 6 another engine started on its own is a
// managed Agent too, so it reports its start as well.
func TestLaunchAgentReportsTheStart(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	got := make(chan [2]string, 2)
	e.s.OnAgentLaunch = func(run, cwd string) { got <- [2]string{run, cwd} }
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: a, Profile: model.Profile{Name: "traex", Engine: "other", Command: "traex"}, ForkRunID: "20261031-000000-0000aaaa", LaunchID: store.UUID()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.LaunchAgent(m, "/bin/echo", ws, a, "root:"+a, 80, 24); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-got:
		if v[0] != m.ID || v[1] != a {
			t.Fatalf("OnAgentLaunch(%q, %q)", v[0], v[1])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OnAgentLaunch not called")
	}
	other := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: a, Profile: model.Profile{Name: "gemini", Engine: "other", Command: "gemini"}, LaunchID: store.UUID()}
	if err := store.Create(other); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.LaunchAgent(other, "/bin/echo", ws, a, "root:"+a, 80, 24); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-got:
		if v[0] != other.ID || v[1] != a {
			t.Fatalf("OnAgentLaunch(%q, %q) for another engine", v[0], v[1])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("another engine's launch did not report its start")
	}
}

// FT34-04: a handed run's finished turn leaves 「做完待看」; a question or an
// error still asks for the user.
func TestHandedViewLeavesDoneUnseen(t *testing.T) {
	to := &model.HandOff{Run: "20261106-000000-0000bbbb", Name: "Codex"}
	for _, c := range []struct {
		v    state.View
		to   *model.HandOff
		want state.View
	}{
		{state.View{State: state.Done, Unread: true, Attention: 2}, to, state.View{State: state.Done}},
		{state.View{State: state.Done, Unread: true, Attention: 2}, nil, state.View{State: state.Done, Unread: true, Attention: 2}},
		{state.View{State: state.Waiting, Unread: true, Attention: 5}, to, state.View{State: state.Waiting, Unread: true, Attention: 5}},
	} {
		if got := handedView(c.v, c.to); got != c.want {
			t.Errorf("handedView(%+v, %v) = %+v, want %+v", c.v, c.to != nil, got, c.want)
		}
	}
}

// FT130-04: a fork names its source the way the sidebar does: the user's
// manual name wins over the first task, and a rename shows at once.
func TestForkNamesItsSourceByItsTitle(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	var src terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &src)
	run := src.Agent.Run
	e.api(http.MethodPut, "/api/agents/"+run, map[string]any{"title": "BG155 返工"}, nil)
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: a, Profile: model.Profile{Name: "traex", Engine: "other", Command: "traex"}, WorkspaceID: ws, ForkRunID: run, LaunchID: store.UUID()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.LaunchAgent(m, "/bin/cat", ws, a, "root:"+a, 80, 24); err != nil {
		t.Fatal(err)
	}
	source := func() string {
		var v teamView
		e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &v)
		if v.Fork == nil {
			t.Fatalf("fork view without its source: %+v", v)
		}
		return v.Fork.Title
	}
	if got := source(); got != "BG155 返工" {
		t.Fatalf("source title %q, want the manual name", got)
	}
	e.api(http.MethodPut, "/api/agents/"+run, map[string]any{"title": "BG155 换个修法"}, nil)
	if got := source(); got != "BG155 换个修法" {
		t.Fatalf("after a rename the source title is %q", got)
	}
	gone := &forkRef{Run: "20260101-000000-0000dead"}
	if e.s.agents.forkTitle(gone); gone.Title != "已结束的 Agent" {
		t.Fatalf("unreadable source: %q", gone.Title)
	}
}

// FT150-02: a handoff fork (agent or history) is a new session started with
// today's lead prompt, so a Leader records the current hash; a native fork
// keeps the source's (providers.ForkManifest).
func TestHandoffManifestRecordsTheCurrentLeadPrompt(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	cur, err := providers.LeadPromptHash()
	if err != nil || cur == "" {
		t.Fatalf("hash %q %v", cur, err)
	}
	for _, c := range []struct {
		engine string
		leader bool
		want   string
	}{{"claude", true, cur}, {"codex", true, cur}, {"claude", false, ""}, {"codex", false, ""}, {"other", true, ""}} {
		for _, declared := range []string{"", filepath.Join(e.home, "declared")} {
			m, err := handoffManifest(model.Profile{Engine: c.engine, Command: "x", NativeHome: declared}, t.TempDir(), "ws", c.leader)
			if err != nil {
				t.Fatal(err)
			}
			if m.LeadPromptHash != c.want || m.Leader != (c.want != "") {
				t.Errorf("%s leader=%v: hash %q, leader=%v, want hash %q", c.engine, c.leader, m.LeadPromptHash, m.Leader, c.want)
			}
			wantHome := declared
			if wantHome == "" && c.engine != "other" {
				wantHome = filepath.Join(e.home, "."+c.engine)
			}
			if m.NativeHome != wantHome {
				t.Errorf("%s declared=%q: home %q, want %q", c.engine, declared, m.NativeHome, wantHome)
			}
			if (m.RootSessionID != "") != (c.engine == "claude") {
				t.Errorf("%s root session ID: %q", c.engine, m.RootSessionID)
			}
		}
	}
	loop := filepath.Join(e.home, "home-loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			key := "CLAUDE_CONFIG_DIR"
			if engine == "codex" {
				key = "CODEX_HOME"
			}
			environment := filepath.Join(e.home, "environment-home")
			t.Setenv(key, environment)
			for _, declared := range []string{"", filepath.Join(e.home, "declared")} {
				m, err := handoffManifest(model.Profile{Engine: engine, NativeHome: declared}, e.home, "ws", false)
				want := environment
				if declared != "" {
					want = declared
				}
				if err != nil || m.NativeHome != want {
					t.Fatalf("declared=%q: home %q, err=%v, want %q", declared, m.NativeHome, err, want)
				}
			}
			for _, home := range []string{"relative/home", loop} {
				target := model.Profile{Engine: engine, NativeHome: home}
				m, err := handoffManifest(target, e.home, "ws", true)
				want := providers.EffectiveHomeError(target)
				if err == nil || err.Error() != want.Error() || m.ID != "" {
					t.Fatalf("home=%q: manifest=%+v err=%v, want %v", home, m, err, want)
				}
			}
		})
	}
}

func TestClosedForkSourceCachesTitleWithoutEvictionReparseAndSelfForkSafe(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)

	closedID := store.NewID()
	closedMan := model.Manifest{
		Version:     1,
		ID:          closedID,
		Created:     time.Now().UTC(),
		CWD:         a,
		WorkspaceID: ws,
		Profile:     model.Profile{Name: "Claude", Engine: "claude", Command: "claude"},
		LaunchID:    store.UUID(),
	}
	if err := store.Create(closedMan); err != nil {
		t.Fatal(err)
	}

	loads := 0
	prev := wholeLoad.Load()
	custom := func(l *providers.Loader, m model.Manifest) model.Snapshot {
		if m.ID == closedID {
			loads++
			return model.Snapshot{Title: "缓存父会话标题", Agents: []model.Agent{{ID: "lead", Task: "缓存父会话标题"}}}
		}
		return (*prev)(l, m)
	}
	wholeLoad.Store(&custom)
	t.Cleanup(func() { wholeLoad.Store(prev) })

	for i := 0; i < 4; i++ {
		ref := &forkRef{Run: closedID}
		e.s.agents.forkTitleFor(ref, "child-run")
		if ref.Title != "缓存父会话标题" {
			t.Fatalf("iter %d: got title %q", i, ref.Title)
		}
		e.s.agents.forget(map[string]bool{})
	}
	if loads != 1 {
		t.Fatalf("closed fork source loaded %d times across forget cycles, want 1", loads)
	}

	// Self-referential ForkRunID must never deadlock.
	selfRef := &forkRef{Run: closedID}
	e.s.agents.forkTitleFor(selfRef, closedID)
	if selfRef.Title != "缓存父会话标题" {
		t.Fatalf("self fork title = %q", selfRef.Title)
	}
}

func TestHandOffAndSetNotifyPreserveConcurrentManifestUpdates(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	var src terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &src)
	run := src.Agent.Run

	// Ensure the hub caches an older manifest copy in memory, then update LaunchID on disk.
	if _, err := e.s.agents.entry(run); err != nil {
		t.Fatal(err)
	}
	updatedLaunch := store.UUID()
	cur, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	cur.LaunchID = updatedLaunch
	if err := store.Write(run, "manifest.json", cur); err != nil {
		t.Fatal(err)
	}

	if err := e.s.agents.handOff(run, &model.HandOff{Run: "child-run", At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.agents.setNotify(run, "all"); err != nil {
		t.Fatal(err)
	}
	got, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	if got.LaunchID != updatedLaunch {
		t.Fatalf("handOff/setNotify clobbered disk LaunchID: got %q, want %q", got.LaunchID, updatedLaunch)
	}
	if got.HandedTo == nil || got.HandedTo.Run != "child-run" || got.Notify != "all" {
		t.Fatalf("handOff/setNotify fields missing: %+v", got)
	}
}
