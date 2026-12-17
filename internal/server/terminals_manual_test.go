package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/procid"
	"loom/internal/ptyd"
)

func TestTerminalLearnsOnlyForegroundLeader(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := t.TempDir()
	for _, key := range []string{"HOME", "PATH", "LOOM_CLI_PATH", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, dir)
	}
	t.Setenv("SHELL", "/bin/false")
	leader, child := filepath.Join(dir, "launcher"), filepath.Join(dir, "persona")
	writeExec(t, leader, "#!/bin/sh\nexit 1\n")
	writeExec(t, child, "#!/bin/sh\nexit 1\n")
	procs := []providers.ForegroundProcess{
		{PID: 100, Name: "sh", CWD: dir, Argv: []string{"/bin/sh", leader}},
		{PID: 101, Name: "codex", CWD: dir, Argv: []string{"/bin/sh", child}},
	}
	old := unmanagedBindManualSession
	t.Cleanup(func() { unmanagedBindManualSession = old })
	unmanagedBindManualSession = func(*Server, context.Context, string, []providers.ForegroundProcess, string) (providers.ManualSession, bool, bool) {
		return providers.ManualSession{}, false, false
	}
	ready := make(chan struct{})
	close(ready)
	s := &Server{ctx: t.Context(), signalWatch: map[string]*signalWatch{"term": {ready: ready}}}
	var titles manualRunTitles
	for _, tc := range []struct {
		word string
		poll bool
		want int
	}{{"launcher", true, 0}, {"persona", false, 0}, {"launcher", false, 1}} {
		info := ptyd.Info{ID: "term", Alive: true, CwdNow: dir, LastCommand: tc.word}
		u, _ := s.unmanagedReadWithCache(t.Context(), info, procs, unmanagedReadOpts{pollOnly: tc.poll}, &titles)
		if u == nil || u.Engine != "codex" || u.ownerPID != procs[1].PID {
			t.Fatalf("lost CLI ownership behind the wrapper: %+v", u)
		}
		list, err := providers.CachedCatalog()
		if err != nil || len(list) != tc.want || tc.want == 1 && (list[0].Command != "launcher" || list[0].Engine != "codex") {
			t.Fatalf("learned from %q (poll=%v): %+v, %v", tc.word, tc.poll, list, err)
		}
	}
}

// writeExec writes an executable fixture script.
func writeExec(t *testing.T, path, content string) {
	t.Helper()
	write(t, path, content)
	if err := os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
}

// waitUnmanaged polls one terminal until want accepts its unmanaged view.
func waitUnmanaged(t *testing.T, e *env, id string, want func(*terminalUnmanaged) bool) terminalUnmanaged {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var v terminalView
		e.api(http.MethodGet, "/api/terminals/"+id, nil, &v)
		if v.Unmanaged != nil && want(v.Unmanaged) {
			return *v.Unmanaged
		}
		if time.Now().After(deadline) {
			if infos, err := e.s.PTY.List(); err == nil {
				for _, i := range infos {
					t.Logf("terminal pid=%d cmd=%v input=%s output=%s notify=%s foreground=%+v", i.PID, i.Command, i.InputAt, i.OutputAt, i.NotifyAt, providers.ForegroundProcesses(i.PID))
				}
			}
			t.Fatalf("terminal %s unmanaged: %+v", id, v.Unmanaged)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func waitNotUnmanaged(t *testing.T, e *env, id string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var v terminalView
		e.api(http.MethodGet, "/api/terminals/"+id, nil, &v)
		if v.Unmanaged == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal %s still unmanaged: %+v", id, v.Unmanaged)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The user chain shell -> node wrapper -> codex-native must be recognised by
// the deeper process even though the job leader is node/codex-real. The open
// rollout descriptor proves the native session, title and usage.
func TestTerminalUnmanagedCodexWrapperObservation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	sid := "01a191b3-fd10-7ea1-8ee9-e6ed6176714c"
	rollout := filepath.Join(e.home, ".codex", "sessions", "2026", "11", "01", "rollout-"+sid+".jsonl")
	write(t, rollout, strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"` + sid + `","cwd":"` + a + `"}}`,
		`{"type":"event_msg","timestamp":"2026-11-01T00:00:01Z","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":40200},"model_context_window":200000}}}`,
	}, "\n")+"\n")
	write(t, filepath.Join(e.home, ".codex", "session_index.jsonl"), `{"id":"`+sid+`","thread_name":"手动 Codex"}`+"\n")
	writeExec(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexec 3>>\"$HOME/.codex/sessions/2026/11/01/rollout-$1.jsonl\"\nwhile :; do sleep 1; done\n")
	writeExec(t, filepath.Join(bin, "node"), "#!/bin/sh\n\"$HOME/bin/codex\" \"$2\"\n")
	// The wrapper's argv[1] is codex-real and must not become the identity;
	// the native child is the CLI.
	writeExec(t, filepath.Join(bin, "codex-real"), "#!/bin/sh\nexit 1\n")

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": filepath.Join(bin, "node") + " " + filepath.Join(bin, "codex-real") + " " + sid + "\n",
	}, nil)
	got := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "codex" && u.Session != nil && u.Usage != nil && u.Title != ""
	})
	if got.Process != "codex" || got.CWD != a {
		t.Fatalf("process/cwd = %+v", got)
	}
	if got.Session == nil || got.Session.ID != sid || got.Session.Engine != "codex" || got.Session.Binding != "process-fd" {
		t.Fatalf("session = %+v", got.Session)
	}
	if got.Title != "手动 Codex" {
		t.Fatalf("title = %q", got.Title)
	}
	// 40,200/200,000 with the Codex 12k baseline is 28,200/188,000 = 15%;
	// the whole-file scan also proves a known zero compaction count.
	if got.Usage == nil || got.Usage.Context != 40200 || got.Usage.Window != 200000 || got.Usage.Percent != 15 || got.Usage.Compactions != 0 {
		t.Fatalf("usage = %+v", got.Usage)
	}
	var attention struct {
		Agents             []attentionAgent `json:"agents"`
		ObservingTerminals bool             `json:"observingTerminals"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &attention)
	if !attention.ObservingTerminals || len(attention.Agents) != 1 || attention.Agents[0].Run != "unmanaged:"+term.ID || attention.Agents[0].Title != got.Title {
		t.Fatalf("native manual Agent inventory: %+v", attention)
	}

	// Ctrl+C ends the CLI (without Enter); the observation must clear.
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "\x03"}, nil)
	waitNotUnmanaged(t, e, term.ID)
	e.api(http.MethodGet, "/api/attention", nil, &attention)
	if len(attention.Agents) != 0 {
		t.Fatalf("native inventory kept exited CLI: %+v", attention.Agents)
	}
}

// A bound Codex can name its current model before the first token_count.
// Accounting stays unknown, and a session without either still omits usage.
func TestTerminalUnmanagedCodexModelWithoutAccounting(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	sid := "01a191b3-fd10-7ea1-8ee9-e6ed6176714c"
	path := filepath.Join(e.home, ".codex", "sessions", "2026", "11", "01", "rollout-"+sid+".jsonl")
	write(t, path, strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"` + sid + `","cwd":"` + a + `"}}`,
		`{"type":"event_msg","timestamp":"2026-11-01T00:00:04Z","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-6-astra"}}}`,
	}, "\n")+"\n")
	writeExec(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexec 3>>\"$HOME/.codex/sessions/2026/11/01/rollout-$1.jsonl\"\nwhile :; do sleep 1; done\n")

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": filepath.Join(bin, "codex") + " " + sid + "\n"}, nil)
	got := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
		return u.Session != nil && u.Session.ID == sid && u.Usage != nil && u.Usage.Model == "gpt-6-astra"
	})
	if got.Session.Binding != "process-fd" {
		t.Fatalf("session = %+v", got.Session)
	}
	if got.Usage.Context != 0 || got.Usage.Window != 0 || got.Usage.Percent != -1 || got.Usage.Level != 0 || got.Usage.Source != "" || got.Usage.Telemetry != nil || got.Usage.Cache != nil {
		t.Fatalf("model-only usage invented accounting: %+v", got.Usage)
	}

	unknownSID := "01a191b3-fd10-7ea1-8ee9-e6ed6176714d"
	unknownPath := filepath.Join(e.home, ".codex", "sessions", "2026", "11", "01", "rollout-"+unknownSID+".jsonl")
	write(t, unknownPath, `{"type":"session_meta","payload":{"id":"`+unknownSID+`","cwd":"`+a+`"}}`+"\n")
	var unknownTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &unknownTerm)
	e.api(http.MethodPost, "/api/terminals/"+unknownTerm.ID+"/input", map[string]any{"data": filepath.Join(bin, "codex") + " " + unknownSID + "\n"}, nil)
	unknown := waitUnmanaged(t, e, unknownTerm.ID, func(u *terminalUnmanaged) bool {
		return u.Session != nil && u.Session.ID == unknownSID
	})
	if unknown.Usage != nil {
		t.Fatalf("unknown model/accounting produced usage: %+v", unknown.Usage)
	}
}

func TestManualClearExcludesOnlyManagedHome(t *testing.T) {
	s, _, launchID, m, _ := savedLaunchFixture(t, "claude")
	s.ctx = t.Context()
	s.agents = newAgentHub(s)
	t.Cleanup(s.agents.close)
	if _, err := s.agents.manifest(m.ID); err != nil {
		t.Fatal(err)
	}
	home, alias := t.TempDir(), filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	record := func(id string) string {
		path := providers.ClaudeTranscriptPath(home, m.CWD, id)
		write(t, path, fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"message":{"content":"manual"}}`+"\n", id, m.CWD))
		return path
	}
	old := store.UUID()
	record(old)
	cmd := exec.Command("sleep", "60")
	cmd.Dir, cmd.Env = m.CWD, []string{"CLAUDE_CONFIG_DIR=" + alias}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	fg := []providers.ForegroundProcess{{PID: pid, Start: procid.Start(pid), Name: "claude", Argv: []string{"claude", "--resume", old}}}
	original := chatForegroundProcesses
	t.Cleanup(func() { chatForegroundProcesses = original })
	chatForegroundProcesses = func(int) []providers.ForegroundProcess { return fg }
	// The wrapper's directory differs from that of the CLI it launched.
	info := ptyd.Info{ID: "hc-first", PID: pid, Alive: true, CwdNow: t.TempDir()}
	check := func(wantID, binding string) {
		t.Helper()
		_, _, _, got, ok := s.bindUnmanagedSession(info, false)
		if !ok || got.ID != wantID || got.Binding != binding {
			t.Errorf("got %s by %s, want %s by %s", got.ID, got.Binding, wantID, binding)
		}
	}
	check(old, "argv-session")
	time.Sleep(50 * time.Millisecond) // separate file birth from the process start tick
	// The managed launch ID exists in A. Its copy in B belongs to the manual CLI.
	path := record(launchID)
	check(launchID, "new-transcript")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.bindUnmanagedSessionContext(ctx, info, false)
	if _, ok := s.peekManualSession(t.Context(), info.ID, "claude", pid, fg[0].Start); !ok {
		t.Error("canceled lookup erased the cached session")
	}
	// For an unchanged ID the observed transcript determines the managed home.
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: launchID, Transcript: path}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.unmanagedChatSource(info, ""); got.Session != old {
		t.Errorf("cached guess survived managed binding: %s", got.Session)
	}
	check(old, "argv-session")
	// The managed run moves to another ID in B. Its transcript must be
	// excluded even though the CLI reaches B through a symlink.
	info.CwdNow = m.CWD
	observed := store.UUID()
	path = record(observed)
	newer := time.Now().Add(time.Second)
	if err := os.Chtimes(path, newer, newer); err != nil {
		t.Fatal(err)
	}
	check(observed, "new-transcript")
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: observed, Transcript: path}); err != nil {
		t.Fatal(err)
	}
	check(launchID, "new-transcript")

	// Another terminal can prove ownership after this guess was cached.
	peer := providers.ManualSession{Engine: "claude", ID: launchID, PID: os.Getpid(), ProcessStart: procid.Start(os.Getpid()), Binding: "process-fd", CWD: t.TempDir()}
	note := func(project string) {
		peer.Transcript = filepath.Join(alias, "projects", providers.ClaudeProjectPath(project), launchID+".jsonl")
		write(t, peer.Transcript, fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q}
{"type":"assistant","sessionId":%q,"cwd":%q}
`, launchID, project, launchID, peer.CWD))
		s.terminalObservations.noteManualSession(ptyd.Info{ID: "hc-peer"}, "claude", peer.PID, peer.ProcessStart, peer)
	}
	note(peer.CWD)
	if got, _, _ := s.unmanagedChatSource(info, ""); got.Session != launchID {
		t.Errorf("different project displaced the binding: %s", got.Session)
	}
	// A tool changed the peer's cwd after it opened this project's file.
	note(m.CWD)
	if _, ok := s.lastManualSession(info.ID); ok {
		t.Error("exit history retained a peer's transcript")
	}
	if _, ok := s.peekManualSession(t.Context(), info.ID, "claude", pid, fg[0].Start); ok {
		t.Error("degraded probe retained a peer's transcript")
	}
	if got, _, _ := s.unmanagedChatSource(info, ""); got.Session != old {
		t.Errorf("cached guess survived peer evidence: %s", got.Session)
	}
}

// DSCC passes --session-id on the command line. Only that id, verified against
// the transcript's own sessionId and cwd, binds title and usage.
func TestTerminalUnmanagedClaudeArgvSession(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	sid := "11111111-2222-3333-4444-555555555555"
	path := filepath.Join(e.home, ".claude", "projects", providersProjectPath(a), sid+".jsonl")
	write(t, path, strings.Join([]string{
		`{"type":"user","sessionId":"` + sid + `","cwd":"` + a + `","message":{"content":"hi"}}`,
		`{"type":"assistant","sessionId":"` + sid + `","cwd":"` + a + `","timestamp":"2026-11-01T00:00:01Z","message":{"usage":{"input_tokens":10,"cache_creation_input_tokens":20,"cache_read_input_tokens":30,"output_tokens":5},"content":[{"type":"text","text":"ok"}]}}`,
		`{"type":"ai-title","sessionId":"` + sid + `","aiTitle":"手动 Claude"}`,
	}, "\n")+"\n")
	writeExec(t, filepath.Join(bin, "claude"), "#!/bin/sh\nwhile :; do sleep 1; done\n")

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": filepath.Join(bin, "claude") + " --session-id " + sid + "\n",
	}, nil)
	got := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "claude" && u.Session != nil && u.Usage != nil && u.Title != ""
	})
	if got.Process != "claude" || got.Session.ID != sid || got.Session.Binding != "argv-session" {
		t.Fatalf("claude session = %+v", got)
	}
	if got.Title != "手动 Claude" {
		t.Fatalf("title = %q", got.Title)
	}
	// input 10 + cache write 20 + cache read 30; the call's 5 output tokens are
	// not context (Claude Code's used_percentage counts the input side only).
	if got.Usage == nil || got.Usage.Context != 60 {
		t.Fatalf("usage = %+v", got.Usage)
	}
}

// The same date-shaped text has different display semantics by native source:
// custom-title is the user's own name, while ai-title and summary are automatic.
func TestTerminalUnmanagedClaudeNativeTitleSource(t *testing.T) {
	if isolate(t) {
		return
	}
	raw := "1101 | 修复 | 同形标题"
	for _, tc := range []struct {
		name, kind, field, want string
	}{
		{name: "custom-title", kind: "custom-title", field: "customTitle", want: raw},
		{name: "ai-title", kind: "ai-title", field: "aiTitle", want: "修复 | 同形标题"},
		{name: "summary", kind: "summary", field: "summary", want: "修复 | 同形标题"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			a, _ := e.repos()
			id := e.workspace(a)
			bin := filepath.Join(e.home, "bin")
			sid := "11111111-2222-4333-8444-777777777777"
			path := filepath.Join(e.home, ".claude", "projects", providersProjectPath(a), sid+".jsonl")
			record := `{"type":"` + tc.kind + `","sessionId":"` + sid + `","` + tc.field + `":"` + raw + `"}` + "\n"
			write(t, path, `{"type":"user","sessionId":"`+sid+`","cwd":"`+a+`","message":{"content":"hi"}}`+"\n"+record)
			writeExec(t, filepath.Join(bin, "claude"), "#!/bin/sh\nwhile :; do sleep 1; done\n")

			var term terminalView
			e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
			e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
				"data": filepath.Join(bin, "claude") + " --session-id " + sid + "\n",
			}, nil)
			got := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
				return u.Engine == "claude" && u.Session != nil && u.Title != ""
			})
			if got.Session.ID != sid || got.Session.Binding != "argv-session" {
				t.Fatalf("claude session = %+v", got.Session)
			}
			if native := providers.ClaudeTailTitle(path); native != raw {
				t.Fatalf("native title = %q, want provider text %q", native, raw)
			}
			if got.Title != tc.want {
				t.Fatalf("%s terminal title = %q, want %q", tc.kind, got.Title, tc.want)
			}
		})
	}
}

// Without a native id or an open descriptor the CLI is still an unmanaged
// Agent; a recent transcript in the same cwd must not be bound to it.
func TestTerminalUnmanagedWithoutNativeEvidence(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	decoy := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	write(t, filepath.Join(e.home, ".claude", "projects", providersProjectPath(a), decoy+".jsonl"),
		`{"type":"user","sessionId":"`+decoy+`","cwd":"`+a+`","message":{"content":"hi"}}`+"\n")
	writeExec(t, filepath.Join(bin, "claude"), "#!/bin/sh\nwhile :; do sleep 1; done\n")

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": filepath.Join(bin, "claude") + "\n"}, nil)
	got := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Engine == "claude" })
	if got.Session != nil || got.Usage != nil || got.Title != "" {
		t.Fatalf("guessed native evidence: %+v", got)
	}
}

// Two CLIs in the same cwd are separate by terminal: each one's transcript
// descriptor binds only its own terminal.
func TestTerminalUnmanagedSameCwdIsolated(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	id := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	ids := []string{"01a191b3-fd10-7ea1-8ee9-e6ed61760001", "01a191b3-fd10-7ea1-8ee9-e6ed61760002"}
	for _, sid := range ids {
		write(t, filepath.Join(e.home, ".codex", "sessions", "2026", "11", "01", "rollout-"+sid+".jsonl"),
			`{"type":"session_meta","payload":{"id":"`+sid+`","cwd":"`+a+`"}}`+"\n")
	}
	writeExec(t, filepath.Join(bin, "codex"), "#!/bin/sh\nsleep 0.2\nexec 3>>\"$HOME/.codex/sessions/2026/11/01/rollout-$1.jsonl\"\nwhile :; do sleep 1; done\n")
	terms := make([]terminalView, 2)
	for i, sid := range ids {
		e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &terms[i])
		e.api(http.MethodPost, "/api/terminals/"+terms[i].ID+"/input", map[string]any{"data": filepath.Join(bin, "codex") + " " + sid + "\n"}, nil)
	}
	for i, sid := range ids {
		got := waitUnmanaged(t, e, terms[i].ID, func(u *terminalUnmanaged) bool { return u.Engine == "codex" && u.Session != nil })
		if got.Session == nil || got.Session.ID != sid {
			t.Fatalf("terminal %d bound %+v, want %s", i, got.Session, sid)
		}
	}
	// A different workspace's terminal list does not leak this workspace's
	// CLIs, while its own manual Agent is listed (the sidebar reads every
	// workspace through GET /api/terminals?ws=, not only visible panes).
	bws := e.workspace(b)
	bsid := "01a191b3-fd10-7ea1-8ee9-e6ed61760003"
	write(t, filepath.Join(e.home, ".codex", "sessions", "2026", "11", "01", "rollout-"+bsid+".jsonl"),
		`{"type":"session_meta","payload":{"id":"`+bsid+`","cwd":"`+b+`"}}`+"\n")
	var bterm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": bws, "cwd": b}, &bterm)
	e.api(http.MethodPost, "/api/terminals/"+bterm.ID+"/input", map[string]any{"data": filepath.Join(bin, "codex") + " " + bsid + "\n"}, nil)
	bum := waitUnmanaged(t, e, bterm.ID, func(u *terminalUnmanaged) bool { return u.Engine == "codex" && u.Session != nil })
	if bum.Session == nil || bum.Session.ID != bsid {
		t.Fatalf("workspace B session = %+v", bum.Session)
	}
	var list []terminalView
	e.api(http.MethodGet, "/api/terminals?ws="+bws, nil, &list)
	found := false
	for _, v := range list {
		if v.Unmanaged != nil {
			found = v.ID == bterm.ID && v.Unmanaged.Session != nil && v.Unmanaged.Session.ID == bsid
		}
	}
	if !found {
		t.Fatalf("workspace B list does not report its manual Agent: %+v", list)
	}
	list = nil
	e.api(http.MethodGet, "/api/terminals?ws="+id, nil, &list)
	for _, v := range list {
		if v.ID == bterm.ID {
			t.Fatalf("workspace A list leaked workspace B terminal")
		}
	}
}

// A managed agent's terminal carries ptyd Agent metadata; it must never also
// be reported as unmanaged (the same terminal counts once).
func TestManagedTerminalIsNotAlsoUnmanaged(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	a, _ := e.repos()
	id := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": id, "cwd": a, "profile": "Fake CC"}, &term)
	if term.Agent == nil {
		t.Fatalf("managed terminal: %+v", term)
	}
	if term.Unmanaged != nil {
		t.Fatalf("managed terminal reported unmanaged: %+v", term.Unmanaged)
	}
}

// A wrapper that sleeps before exec'ing the real CLI is recognised as soon as
// the foreground process becomes the CLI, then clears when it exits.
func TestTerminalUnmanagedSlowWrapper(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	sid := "01a191b3-fd10-7ea1-8ee9-e6ed6176aaaa"
	write(t, filepath.Join(e.home, ".codex", "sessions", "2026", "11", "01", "rollout-"+sid+".jsonl"),
		`{"type":"session_meta","payload":{"id":"`+sid+`","cwd":"`+a+`"}}`+"\n")
	writeExec(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexec 3>>\"$HOME/.codex/sessions/2026/11/01/rollout-$1.jsonl\"\nwhile :; do sleep 1; done\n")
	// The wrapper stays a plain shell script until the test opens the gate, so
	// "before exec" lasts exactly as long as the test needs, however slow the
	// machine is (a fixed sleep raced the test's own scheduling).
	gate, waiting := filepath.Join(e.home, "gate"), filepath.Join(e.home, "wrapper-waiting")
	writeExec(t, filepath.Join(bin, "codex-slow"), "#!/bin/sh\n: > \""+waiting+"\"\nwhile [ ! -e \""+gate+"\" ]; do sleep 0.05; done\nexec \"$HOME/bin/codex\" \"$@\"\n")

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": filepath.Join(bin, "codex-slow") + " " + sid + "\n",
	}, nil)
	// Before the wrapper execs, the foreground process is only codex-slow.
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(waiting); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the wrapper never started")
		}
	}
	for i := 0; i < 5; i++ {
		var early terminalView
		e.api(http.MethodGet, "/api/terminals/"+term.ID, nil, &early)
		if early.Unmanaged != nil {
			t.Fatalf("slow wrapper identified before exec: %+v", early.Unmanaged)
		}
		time.Sleep(100 * time.Millisecond)
	}
	write(t, gate, "")
	// Engine detection (argv) and native-session detection (the CLI's open
	// transcript) happen in separate probes; wait for both before asserting.
	got := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Engine == "codex" && u.Session != nil })
	if got.Session.ID != sid {
		t.Fatalf("slow wrapper session = %+v", got.Session)
	}
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "\x03"}, nil)
	waitNotUnmanaged(t, e, term.ID)
}

// A user rename is reported as pinned so the page can give it priority over a
// manually bound native title without guessing from the text.
func TestTerminalRenamePinsTitle(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	if term.Pinned {
		t.Fatalf("fresh terminal already pinned: %+v", term)
	}
	e.api(http.MethodPut, "/api/terminals/"+term.ID, map[string]any{"title": "我的终端"}, &term)
	if term.Title != "我的终端" || !term.Pinned {
		t.Fatalf("renamed terminal = %+v", term)
	}
	var got terminalView
	e.api(http.MethodGet, "/api/terminals/"+term.ID, nil, &got)
	if got.Title != "我的终端" || !got.Pinned {
		t.Fatalf("renamed terminal re-read = %+v", got)
	}
}

// TestRenameTerminalPushesTitleToOtherWindows covers the cross-window path: a
// hand-started CLI has no Agent run, so the workspace events socket must carry
// the resolved title and pin state to every other open window.
func TestRenameTerminalPushesTitleToOtherWindows(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	sub, cancel := e.s.agents.subscribe()
	defer cancel()
	e.api(http.MethodPut, "/api/terminals/"+term.ID, map[string]any{"title": "手动账单"}, &term)
	next := func() agentEvent {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev := <-sub.C:
				if ev.Terminal == term.ID {
					return ev
				}
			case <-deadline:
				t.Fatalf("terminal %s rename was not pushed", term.ID)
			}
		}
	}
	ev := next()
	if ev.WS != id || ev.Title != "手动账单" || ev.Pinned == nil || !*ev.Pinned || ev.Run != "" {
		t.Fatalf("rename event = %+v", ev)
	}
	// Clearing the name is pushed too, with the restored automatic title.
	e.api(http.MethodPut, "/api/terminals/"+term.ID, map[string]any{"title": ""}, &term)
	ev = next()
	if ev.Title != term.Title || ev.Pinned == nil || *ev.Pinned || ev.Title == "手动账单" {
		t.Fatalf("clear event = %+v (terminal title %q)", ev, term.Title)
	}
}

// providersProjectPath mirrors providers.ClaudeProjectPath for fixtures without
// importing the provider package from these tests.
func providersProjectPath(cwd string) string {
	var b strings.Builder
	for _, r := range cwd {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func TestTerminalsManualDisplayNameAndFingerprintInvalidation(t *testing.T) {
	if got := unmanagedDisplayName("claude"); got != "Claude Code" {
		t.Fatalf("unmanagedDisplayName(claude) = %q, want Claude Code", got)
	}
	if got := unmanagedDisplayName("mycc"); got != "mycc" {
		t.Fatalf("unmanagedDisplayName(mycc) = %q, want mycc", got)
	}
	if got := unmanagedDisplayName(" altcc "); got != "altcc" {
		t.Fatalf("unmanagedDisplayName(altcc) = %q, want altcc", got)
	}

	// unmanagedFingerprint must invalidate on sessionID, ownerPID, ownerStart, cwd, and title.
	base := &terminalUnmanaged{
		Engine: "claude", Process: "mycc", Name: "mycc", CWD: "/repo/a", Title: "标题一",
		ownerPID: 100, ownerStart: "start-1", State: "done",
		Session: &unmanagedSession{Engine: "claude", ID: "sess-1"},
	}
	fp0 := fingerprintUnmanaged("ws1", base)
	for name, mutate := range map[string]func(*terminalUnmanaged){
		"sessionID":  func(u *terminalUnmanaged) { u.Session = &unmanagedSession{Engine: "claude", ID: "sess-2"} },
		"ownerPID":   func(u *terminalUnmanaged) { u.ownerPID = 200 },
		"ownerStart": func(u *terminalUnmanaged) { u.ownerStart = "start-2" },
		"cwd":        func(u *terminalUnmanaged) { u.CWD = "/repo/b" },
		"title":      func(u *terminalUnmanaged) { u.Title = "标题二" },
	} {
		copyU := *base
		mutate(&copyU)
		if fp1 := fingerprintUnmanaged("ws1", &copyU); fp1 == fp0 {
			t.Fatalf("fingerprintUnmanaged ignored change in %s", name)
		}
	}
}

func TestTerminalUnmanagedSteadyPollCachingAndRefresh(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	bin := filepath.Join(e.home, "bin")

	// --- Part 1: Codex steady polls reuse cached binding, reflect appended usage/title,
	// skip wantUsage on /api/attention, and keep getTerminal / unmanagedOf live. ---
	codexSID := "01a191b3-fd10-7ea1-8ee9-e6ed61769901"
	rollout := filepath.Join(e.home, ".codex", "sessions", "2026", "12", "01", "rollout-"+codexSID+".jsonl")
	write(t, rollout, strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"` + codexSID + `","cwd":"` + a + `"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T00:00:01Z","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":40200},"model_context_window":200000}}}`,
	}, "\n")+"\n")
	codexIdx := filepath.Join(e.home, ".codex", "session_index.jsonl")
	write(t, codexIdx, `{"id":"`+codexSID+`","thread_name":"标题一"}`+"\n")
	writeExec(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexec 3>>\"$HOME/.codex/sessions/2026/12/01/rollout-$1.jsonl\"\nwhile :; do sleep 1; done\n")

	var codexTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &codexTerm)
	e.api(http.MethodPost, "/api/terminals/"+codexTerm.ID+"/input", map[string]any{
		"data": filepath.Join(bin, "codex") + " " + codexSID + "\n",
	}, nil)
	waitUnmanaged(t, e, codexTerm.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "codex" && u.Session != nil && u.Usage != nil && u.Title == "标题一"
	})

	origBind, origEnrich := unmanagedBindManualSession, unmanagedEnrichManualSession
	t.Cleanup(func() {
		unmanagedBindManualSession, unmanagedEnrichManualSession = origBind, origEnrich
	})
	var bindCalls, enrichUsageTrue, enrichUsageFalse atomic.Int32
	unmanagedBindManualSession = func(s *Server, ctx context.Context, engine string, procs []providers.ForegroundProcess, cwd string) (providers.ManualSession, bool, bool) {
		bindCalls.Add(1)
		return origBind(s, ctx, engine, procs, cwd)
	}
	unmanagedEnrichManualSession = func(s providers.ManualSession, wantUsage bool) providers.ManualSession {
		if wantUsage {
			enrichUsageTrue.Add(1)
		} else {
			enrichUsageFalse.Add(1)
		}
		return origEnrich(s, wantUsage)
	}

	// Steady GET /api/terminals and GET /api/attention must reuse cached binding (0 bindCalls).
	var list []terminalView
	e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, &list)
	var att struct {
		Agents []attentionAgent `json:"agents"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &att)
	if bindCalls.Load() != 0 {
		t.Fatalf("steady list/attention rebound %d times, want 0", bindCalls.Load())
	}
	if enrichUsageTrue.Load() != 1 || enrichUsageFalse.Load() != 1 {
		t.Fatalf("enrich calls usageTrue=%d usageFalse=%d, want 1/1", enrichUsageTrue.Load(), enrichUsageFalse.Load())
	}

	// Append new usage & title; steady polls must see updates immediately with 0 rebinds.
	f, err := os.OpenFile(rollout, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"type":"event_msg","timestamp":"2026-12-01T00:00:05Z","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":80000},"model_context_window":200000}}}` + "\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	write(t, codexIdx, `{"id":"`+codexSID+`","thread_name":"标题二"}`+"\n")

	list = nil
	e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, &list)
	var codexView *terminalView
	for i := range list {
		if list[i].ID == codexTerm.ID {
			codexView = &list[i]
		}
	}
	if codexView == nil || codexView.Unmanaged == nil || codexView.Unmanaged.Title != "标题二" || codexView.Unmanaged.Usage == nil || codexView.Unmanaged.Usage.Context != 80000 {
		t.Fatalf("cached list did not reflect appended usage/title: %+v", codexView)
	}
	att.Agents = nil
	e.api(http.MethodGet, "/api/attention", nil, &att)
	if len(att.Agents) != 1 || att.Agents[0].Title != "标题二" {
		t.Fatalf("cached attention did not reflect updated Codex title: %+v", att.Agents)
	}
	if bindCalls.Load() != 0 {
		t.Fatalf("appended usage/title poll triggered %d rebinds, want 0", bindCalls.Load())
	}

	// getTerminal and unmanagedOf stay live (bypass binding cache).
	var single terminalView
	e.api(http.MethodGet, "/api/terminals/"+codexTerm.ID, nil, &single)
	if bindCalls.Load() != 1 {
		t.Fatalf("getTerminal bindCalls = %d, want 1", bindCalls.Load())
	}
	info, err := e.s.PTY.Get(codexTerm.ID)
	if err != nil {
		t.Fatal(err)
	}
	if u := e.s.unmanagedOf(info); u == nil || u.Session == nil || u.Session.ID != codexSID {
		t.Fatalf("unmanagedOf = %+v", u)
	}
	if bindCalls.Load() != 2 {
		t.Fatalf("unmanagedOf bindCalls = %d, want 2", bindCalls.Load())
	}

	// Stop Codex terminal so Part 2 is isolated.
	e.api(http.MethodPost, "/api/terminals/"+codexTerm.ID+"/input", map[string]any{"data": "\x03"}, nil)
	waitNotUnmanaged(t, e, codexTerm.ID)

	// --- Part 2: Claude sessions/<pid>.json busy->idle, sessionId switch, and live /rename precedence ---
	sidA := "22222222-3333-4444-8555-666666666661"
	sidB := "22222222-3333-4444-8555-666666666662"
	pathA := filepath.Join(e.home, ".claude", "projects", providersProjectPath(a), sidA+".jsonl")
	pathB := filepath.Join(e.home, ".claude", "projects", providersProjectPath(a), sidB+".jsonl")
	t0 := time.Now().UTC().Add(-2 * time.Minute)
	write(t, pathA, strings.Join([]string{
		`{"type":"user","sessionId":"` + sidA + `","cwd":"` + a + `","timestamp":"` + t0.Format(time.RFC3339Nano) + `","message":{"role":"user","content":"first prompt"}}`,
		`{"type":"assistant","sessionId":"` + sidA + `","cwd":"` + a + `","timestamp":"` + t0.Add(time.Second).Format(time.RFC3339Nano) + `","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}`,
		`{"type":"ai-title","sessionId":"` + sidA + `","aiTitle":"自动标题"}`,
	}, "\n")+"\n")
	write(t, pathB, strings.Join([]string{
		`{"type":"user","sessionId":"` + sidB + `","cwd":"` + a + `","timestamp":"` + t0.Format(time.RFC3339Nano) + `","message":{"role":"user","content":"second session"}}`,
		`{"type":"assistant","sessionId":"` + sidB + `","cwd":"` + a + `","timestamp":"` + t0.Add(time.Second).Format(time.RFC3339Nano) + `","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}`,
	}, "\n")+"\n")
	// Prior Argo manifest title for sidA: should win over ai-title, but LOSE to live /rename (custom-title).
	if err := store.Create(model.Manifest{
		Version: 1, ID: "prior-argo-run", Created: t0, CWD: a, WorkspaceID: ws,
		Title: "旧 Argo 标题", RootSessionID: sidA,
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	invalidateNewestRunsCache()

	pidFile := filepath.Join(e.home, "claude.pid")
	writeExec(t, filepath.Join(bin, "claude"), "#!/bin/sh\necho $$ > \""+pidFile+"\"\nwhile :; do sleep 1; done\n")
	var claudeTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &claudeTerm)
	e.api(http.MethodPost, "/api/terminals/"+claudeTerm.ID+"/input", map[string]any{
		"data": filepath.Join(bin, "claude") + "\n",
	}, nil)

	var claudePID int
	eventually(t, "claude pid file", func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		_, err = fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &claudePID)
		return err == nil && claudePID > 0
	})
	start := providers.ProcessStart(claudePID)
	procStart := start
	if runtime.GOOS == "darwin" {
		st, ok := procid.Started(start)
		if !ok {
			t.Fatal("could not decode process start")
		}
		procStart = st.UTC().Format(time.ANSIC)
	}
	sessFile := filepath.Join(e.home, ".claude", "sessions", fmt.Sprint(claudePID)+".json")
	writeClaudeProc := func(sid, status string, at time.Time) {
		t.Helper()
		b, err := json.Marshal(map[string]any{
			"pid":             claudePID,
			"procStart":       procStart,
			"sessionId":       sid,
			"cwd":             a,
			"status":          status,
			"statusUpdatedAt": at.UnixMilli(),
		})
		if err != nil {
			t.Fatal(err)
		}
		write(t, sessFile, string(b))
	}
	busyAt := time.Now().UTC()
	writeClaudeProc(sidA, "busy", busyAt)

	waitUnmanaged(t, e, claudeTerm.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "claude" && u.Session != nil && u.Session.ID == sidA && u.State == "working" && u.Title == "旧 Argo 标题"
	})
	bindCalls.Store(0)
	enrichUsageTrue.Store(0)
	enrichUsageFalse.Store(0)

	// Flip busy -> idle in sessions/<pid>.json; cached list + attention must see idle immediately without rebinding.
	writeClaudeProc(sidA, "idle", time.Now().UTC().Add(time.Second))
	list = nil
	e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, &list)
	var cv *terminalView
	for i := range list {
		if list[i].ID == claudeTerm.ID {
			cv = &list[i]
		}
	}
	if cv == nil || cv.Unmanaged == nil || cv.Unmanaged.State != "done" {
		t.Fatalf("claude busy->idle not reflected on cached list: %+v", cv)
	}
	att.Agents = nil
	e.api(http.MethodGet, "/api/attention", nil, &att)
	if len(att.Agents) != 1 || att.Agents[0].State != "done" {
		t.Fatalf("claude busy->idle not reflected on cached attention: %+v", att.Agents)
	}
	if bindCalls.Load() != 0 {
		t.Fatalf("claude busy->idle triggered %d rebinds, want 0", bindCalls.Load())
	}
	if enrichUsageTrue.Load() != 1 || enrichUsageFalse.Load() != 1 {
		t.Fatalf("claude enrich calls usageTrue=%d usageFalse=%d, want 1/1", enrichUsageTrue.Load(), enrichUsageFalse.Load())
	}

	// Append live /rename (custom-title); BOTH list (wantUsage=true) and attention (wantUsage=false)
	// must prefer custom-title over the prior Argo manifest title without rebinding.
	cf, err := os.OpenFile(pathA, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cf.WriteString(`{"type":"custom-title","sessionId":"` + sidA + `","customTitle":"实时改名"}` + "\n")
	cf.Close()
	if err != nil {
		t.Fatal(err)
	}
	list = nil
	e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, &list)
	cv = nil
	for i := range list {
		if list[i].ID == claudeTerm.ID {
			cv = &list[i]
		}
	}
	if cv == nil || cv.Unmanaged == nil || cv.Unmanaged.Title != "实时改名" {
		t.Fatalf("list did not preserve live /rename precedence: %+v", cv)
	}
	att.Agents = nil
	e.api(http.MethodGet, "/api/attention", nil, &att)
	if len(att.Agents) != 1 || att.Agents[0].Title != "实时改名" {
		t.Fatalf("attention (wantUsage=false) did not preserve live /rename precedence: %+v", att.Agents)
	}
	if bindCalls.Load() != 0 {
		t.Fatalf("live /rename triggered %d rebinds, want 0", bindCalls.Load())
	}

	// Switch sessionId sidA -> sidB in sessions/<pid>.json; cached list must immediately invalidate and rebind.
	writeClaudeProc(sidB, "busy", time.Now().UTC().Add(2*time.Second))
	list = nil
	e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, &list)
	cv = nil
	for i := range list {
		if list[i].ID == claudeTerm.ID {
			cv = &list[i]
		}
	}
	if cv == nil || cv.Unmanaged == nil || cv.Unmanaged.Session == nil || cv.Unmanaged.Session.ID != sidB || cv.Unmanaged.State != "working" {
		t.Fatalf("sessionId switch not reflected immediately: %+v", cv)
	}
	if bindCalls.Load() != 1 {
		t.Fatalf("sessionId switch bindCalls = %d, want 1", bindCalls.Load())
	}
}
