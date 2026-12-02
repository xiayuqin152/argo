package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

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

