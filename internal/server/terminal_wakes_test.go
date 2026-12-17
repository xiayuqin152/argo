package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/userscope"
)

func TestAgentQueueOwnershipAndLimit(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	root, _ := e.repos()
	ws := e.workspace(root)
	for _, id := range []string{"wake-own", "wake-other"} {
		if err := store.Create(model.Manifest{ID: id, WorkspaceID: ws, CWD: root, Profile: model.Profile{Engine: "claude"}}); err != nil {
			t.Fatal(err)
		}
	}
	caller := cliCaller{Run: "wake-own", Workspace: ws, Agent: true}
	for _, tc := range []struct {
		method, suffix string
		body           any
	}{
		{"GET", "", nil}, {"POST", "", map[string]any{"text": "x", "notBefore": time.Now().Add(time.Hour)}},
		{"PUT", "", map[string]any{"order": []string{}}}, {"DELETE", "", map[string]any{"ids": []string{}}},
		{"PUT", "/pending", map[string]any{"text": "x"}}, {"DELETE", "/pending", nil},
		{"POST", "/pending/send", nil}, {"POST", "/flush", nil},
	} {
		for _, who := range []cliCaller{caller, {Terminal: "unmanaged", Workspace: ws, Agent: true}, {Workspace: ws, Agent: true}} {
			r := agentCLI(t, e, who, tc.method, "/api/agents/wake-other/queue"+tc.suffix, tc.body)
			if r.Status != http.StatusForbidden {
				t.Fatalf("cross-owner %s %s: %d %s", tc.method, tc.suffix, r.Status, r.Body)
			}
		}
	}
	// Concurrent additions all check the combined queue + schedule under the
	// same run lock. At most three may be accepted even on an ended run.
	var wg sync.WaitGroup
	responses := make(chan argocli.Response, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			responses <- agentCLI(t, e, caller, "POST", "/api/agents/wake-own/queue", map[string]any{"text": "复查", "submit": true, "notBefore": time.Now().Add(time.Hour)})
		}()
	}
	wg.Wait()
	close(responses)
	ok := 0
	for r := range responses {
		if r.Status == http.StatusOK {
			ok++
		} else if r.Status != http.StatusBadRequest || !strings.Contains(string(r.Body), "3 条") {
			t.Fatalf("limit: %d %s", r.Status, r.Body)
		}
	}
	if ok != 3 {
		t.Fatalf("accepted %d, want 3", ok)
	}
	r := agentCLI(t, e, caller, "GET", "/api/agents/wake-own/queue", nil)
	var v queueView
	decodeAgentResponse(t, r, &v)
	if !v.Ended || len(v.Later) != 3 {
		t.Fatalf("own queue: %+v", v)
	}
	r = agentCLI(t, e, caller, "DELETE", "/api/agents/wake-own/queue/"+v.Later[0].ID, nil)
	decodeAgentResponse(t, r, &v)
	if r.Status != http.StatusOK || len(v.Later) != 2 {
		t.Fatalf("withdraw: %d %+v", r.Status, v)
	}
}

func wakeTerminal(t *testing.T, e *env, ws, root, engine string) (terminalView, string) {
	t.Helper()
	var term terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	log := startWakeCLI(t, e, term.ID, root, engine, "11111111-2222-4333-8444-555555555555")
	return term, log
}

func wakeTranscript(t *testing.T, e *env, root, engine, session string) string {
	t.Helper()
	path := filepath.Join(e.home, "transcripts", engine, session+".jsonl")
	var record any = map[string]any{"type": "session_meta", "payload": map[string]any{"id": session, "cwd": root}}
	if engine == "claude" {
		record = map[string]any{"type": "ai-title", "sessionId": session, "cwd": root, "aiTitle": "fixture"}
	}
	b, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(b)+"\n")
	return path
}

func startWakeCLI(t *testing.T, e *env, id, root, engine, session string) string {
	t.Helper()
	return startWakeCLIWithConfig(t, e, id, root, engine, session, "")
}

func startWakeCLIWithConfig(t *testing.T, e *env, id, root, engine, session, config string) string {
	t.Helper()
	log := filepath.Join(e.home, "wake-input.log")
	bin := filepath.Join(e.home, "bin", engine)
	script := strings.Replace(fakeStatusCLI, `  case "$line" in`, `  printf '%s\n' "$line" >> "$HAND_LOG"
  case "$line" in`, 1)
	script = strings.Replace(script, "#!/bin/sh\n", "#!/bin/sh\nstty -echo\n", 1)
	script = strings.Replace(script, "done) st done;", "done) draw '处理完成。'; st done;", 1)
	script = strings.Replace(script, `    quit)`, `    session-next) exec 3>&-; exec 3>>"$HAND_NEXT_TRANSCRIPT"; draw '处理完成。'; st done ;;
    session-close) exec 3>&-; draw '处理完成。'; st done ;;
    record-paste) stty raw -echo; : > "$HAND_LOG.raw"; cat >> "$HAND_LOG.raw" ;;
    quit)`, 1)
	writeExec(t, bin, script)
	transcript := ""
	if session != "" {
		transcript = wakeTranscript(t, e, root, engine, session)
	}
	next := wakeTranscript(t, e, root, engine, "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
	command := "HAND_ENGINE=" + engine + " HAND_LOG=" + log + " HAND_TRANSCRIPT=" + transcript + " HAND_NEXT_TRANSCRIPT=" + next + " " + bin
	if config != "" {
		command = "CLAUDE_CONFIG_DIR=" + shellQuote([]string{config}) + " " + command
	}
	wakeCommand(t, e, id, command)
	waitUnmanaged(t, e, id, func(u *terminalUnmanaged) bool {
		return u.Engine == engine && (session == "" || u.Session != nil && u.Session.ID == session)
	})
	wakeCommand(t, e, id, "done")
	waitUnmanaged(t, e, id, func(u *terminalUnmanaged) bool { return u.State == "done" })
	return log
}

// A real hand-started PTY CLI with neither a session argument nor a transcript
// fd. Only Claude's process registry can bind this fixture to a conversation.
func wakeProcessRecordCLI(t *testing.T, e *env, ws, root string) (terminalView, string, func(string, string), int) {
	t.Helper()
	var term terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	config := filepath.Join(e.home, "private-claude")
	log := startWakeCLIWithConfig(t, e, term.ID, root, "claude", "", config)
	info, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	var cli providers.ForegroundProcess
	for _, p := range providers.ForegroundProcesses(info.PID) {
		if engine, _ := providers.UnmanagedProcessEngine([]providers.ForegroundProcess{p}); engine == "claude" {
			cli = p
			break
		}
	}
	if cli.Start == "" {
		t.Fatal("fake CLI has no kernel identity")
	}
	for _, fd := range procid.FDs(cli.PID) {
		if strings.HasSuffix(fd, ".jsonl") {
			t.Fatalf("fixture must have no transcript descriptor: %s", fd)
		}
	}
	for _, arg := range cli.Argv {
		if strings.Contains(arg, "--session-id") || strings.Contains(arg, "--resume") {
			t.Fatalf("fixture must have no native session argv: %v", cli.Argv)
		}
	}
	start := cli.Start
	if runtime.GOOS == "darwin" {
		cmd := exec.Command("/bin/ps", "-o", "lstart=", "-p", fmt.Sprint(cli.PID))
		cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
		b, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		start = strings.TrimSpace(string(b))
	}
	save := func(session, overrideStart string) {
		t.Helper()
		procStart := start
		if overrideStart != "" {
			procStart = overrideStart
		}
		data, err := json.Marshal(map[string]any{"pid": cli.PID, "procStart": procStart, "cwd": root, "sessionId": session})
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(config, "sessions", fmt.Sprint(cli.PID)+".json"), string(data))
	}
	return term, log, save, cli.PID
}

func TestTerminalWakeClaudeProcessRecord(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, log, save, pid := wakeProcessRecordCLI(t, e, ws, root)
	const a, b = "11111111-2222-4333-8444-555555555555", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	caller := cliCaller{Terminal: term.ID, Workspace: ws, Agent: true, Peer: pid}
	at := time.Now().Add(time.Hour)
	post := func(text string) argocli.Response {
		return agentCLI(t, e, caller, "POST", "/api/terminals/"+term.ID+"/wakes", map[string]any{"text": text, "notBefore": at})
	}
	save(a, "old-process-start")
	if r := post("bad pid incarnation"); r.Status != http.StatusBadRequest || !strings.Contains(string(r.Body), "没识别出 CLI 的会话身份") {
		t.Fatalf("stale pid record must explain missing identity: %d %s", r.Status, r.Body)
	}
	save(a, "")
	u := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Session.ID == a })
	if u.Session.Binding != "process-session-file" {
		t.Fatalf("fixture bound through other evidence: %+v", u.Session)
	}
	if r := post("original session"); r.Status != http.StatusOK {
		t.Fatalf("process-file-only CLI cannot self-wake: %d %s", r.Status, r.Body)
	}
	// The persisted native identity survives a daemon store reopen.
	e.s.wakes.reload()
	e.s.wakes.deliverDue(at)
	waitWakeText(t, log, "[Argo 定时] original session")
	if v := e.s.wakes.list(term.ID); len(v) != 1 || v[0].Status != "delivered" {
		t.Fatalf("original process-file session did not receive wake: %+v", v)
	}
	if r := post("old session only"); r.Status != http.StatusOK {
		t.Fatalf("second wake creation: %d %s", r.Status, r.Body)
	}
	save(b, "")
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Session.ID == b })
	e.s.wakes.reload()
	e.s.wakes.deliverDue(at)
	if v := e.s.wakes.list(term.ID); len(v) != 2 || v[1].Status != "discarded" || !strings.Contains(v[1].Reason, "身份已变化") {
		t.Fatalf("session file update must discard the old wake: %+v", v)
	}
	assertWakeAbsent(t, log, "[Argo 定时] old session only")
}

func TestTerminalWakeSessionBinding(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, change := range []string{"same-engine", "cross-engine", "native-session", "native-unbound", "submit-lock"} {
		t.Run(change, func(t *testing.T) {
			e := newEnvWith(t, Timing{QueueEvery: time.Hour, EnterDelay: time.Millisecond})
			root, _ := e.repos()
			ws := e.workspace(root)
			term, log := wakeTerminal(t, e, ws, root, "codex")
			at := time.Now().Add(time.Hour)
			r := agentCLI(t, e, cliCaller{Terminal: term.ID, Workspace: ws, Agent: true}, "POST", "/api/terminals/"+term.ID+"/wakes", map[string]any{"text": "only for A", "notBefore": at})
			if r.Status != http.StatusOK {
				t.Fatalf("schedule: %d %s", r.Status, r.Body)
			}
			reopened, err := openTerminalWakes(e.s)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.untext()
			var unlock func()
			done := make(chan struct{})
			if change == "submit-lock" {
				unlock = e.s.lockSubmit(term.ID)
				defer func() {
					if unlock != nil {
						unlock()
					}
				}()
				go func() { reopened.deliverDue(at); close(done) }()
			}
			if change == "native-session" {
				wakeCommand(t, e, term.ID, "session-next")
				waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
					return u.Session != nil && u.Session.ID == "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" && u.State == "done"
				})
			} else if change == "native-unbound" {
				wakeCommand(t, e, term.ID, "session-close")
				waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session == nil && u.State == "done" })
			} else {
				wakeCommand(t, e, term.ID, "quit")
				waitNotUnmanaged(t, e, term.ID)
				engine := "codex"
				if change == "cross-engine" {
					engine = "claude"
				}
				// Reusing the same native ID must still reject a replacement CLI.
				startWakeCLI(t, e, term.ID, root, engine, "11111111-2222-4333-8444-555555555555")
			}
			if change == "submit-lock" {
				unlock()
				unlock = nil
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("delivery did not finish after releasing submit lock")
				}
			} else {
				reopened.deliverDue(at)
			}
			v := reopened.list(term.ID)
			if len(v) != 1 || v[0].Status != "discarded" || v[0].Reason == "" {
				t.Fatalf("replaced origin must be discarded: %+v", v)
			}
			assertWakeAbsent(t, log, "only for A")
			reopened.reload()
			reopened.deliverDue(at.Add(time.Minute))
			assertWakeAbsent(t, log, "only for A")
		})
	}
}

func TestTerminalWakeIdentityBeforeEnter(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour, KnownEnterDelay: 500 * time.Millisecond})
	root, _ := e.repos()
	term, log := wakeTerminal(t, e, e.workspace(root), root, "codex")
	origin := wakeOrigin(t, e, term.ID)
	if _, err := e.s.wakes.add(term.ID, origin, "only A may submit", "wake", time.Now()); err != nil {
		t.Fatal(err)
	}
	wakeCommand(t, e, term.ID, "record-paste")
	waitFile(t, log+".raw")
	done := make(chan struct{})
	go func() { e.s.wakes.deliverDue(time.Now()); close(done) }()
	paste := pasteStart + "only A may submit" + pasteEnd
	waitWakeText(t, log+".raw", paste)
	// The CLI holds the same descriptor and process, but its native
	// conversation changes after the paste and before the delayed Enter.
	path := filepath.Join(e.home, "transcripts", "codex", origin.Session+".jsonl")
	b, err := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": "new-native-session", "cwd": root}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(b)+"\n")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("delivery did not finish after native session changed")
	}
	v := e.s.wakes.list(term.ID)
	if len(v) != 1 || v[0].Status != "discarded" || v[0].Reason != errWakeOrigin.Error() {
		t.Fatalf("session changed after paste: %+v", v)
	}
	b, err = os.ReadFile(log + ".raw")
	if err != nil || string(b) != paste {
		t.Fatalf("new session received Enter: %q %v", b, err)
	}
}

func TestCaptureTerminalOrigin(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, missing := range []string{"native-session", "caller-ancestry"} {
		t.Run(missing, func(t *testing.T) {
			e := newEnvWith(t, Timing{QueueEvery: time.Hour})
			root, _ := e.repos()
			ws := e.workspace(root)
			var term terminalView
			e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
			session := "11111111-2222-4333-8444-555555555555"
			if missing == "native-session" {
				session = ""
			}
			startWakeCLI(t, e, term.ID, root, "codex", session)
			caller := cliCaller{Terminal: term.ID, Workspace: ws, Agent: true}
			if missing == "caller-ancestry" {
				caller.Peer = os.Getpid() // this test process is outside the CLI
			}
			r := agentCLI(t, e, caller, "POST", "/api/terminals/"+term.ID+"/wakes", map[string]any{"text": "unsafe", "notBefore": time.Now().Add(time.Hour)})
			if r.Status != http.StatusBadRequest || len(e.s.wakes.list(term.ID)) != 0 {
				t.Fatalf("unbound wake accepted: %d %s", r.Status, r.Body)
			}
			response, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: "PUT", Path: "/api/agents/lead-prompt", Body: json.RawMessage(`{"text":"pending user decision"}`)}, caller)
			if err != nil || response.Status != http.StatusAccepted || len(e.s.approvals.pending()) != 1 {
				t.Fatalf("approval must be independent of feedback binding: %+v %v", response, err)
			}
			var receipt struct{ ID, Message, FeedbackError string }
			decodeAgentResponse(t, response, &receipt)
			if receipt.FeedbackError == "" || !strings.Contains(receipt.Message, "不自动回传") || !strings.Contains(receipt.Message, "argo-cli api GET") {
				t.Fatalf("missing no-feedback/query guidance: %+v", receipt)
			}
			item, err := e.s.approvals.decide(receipt.ID, false)
			if err != nil || item.FeedbackError == "" || item.Origin.Valid() || len(e.s.wakes.list(term.ID)) != 0 {
				t.Fatalf("unbound feedback must stay disabled: %+v %v", item, err)
			}
		})
	}
}

func wakeCommand(t *testing.T, e *env, id, text string) {
	t.Helper()
	e.api("POST", "/api/terminals/"+id+"/input", map[string]any{"data": text + "\n"}, nil)
}

func wakeOrigin(t *testing.T, e *env, id string) terminalAgentIdentity {
	t.Helper()
	origin, err := e.s.captureTerminalOrigin(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	return origin
}

func TestTerminalWakeLifecycle(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			e := newEnvWith(t, Timing{QueueEvery: time.Hour, EnterDelay: 5 * time.Millisecond})
			root, _ := e.repos()
			ws := e.workspace(root)
			term, log := wakeTerminal(t, e, ws, root, engine)
			caller := cliCaller{Terminal: term.ID, Workspace: ws, Agent: true, Peer: wakeOrigin(t, e, term.ID).PID}
			at := time.Now().Add(time.Hour)
			r := agentCLI(t, e, caller, "POST", "/api/terminals/"+term.ID+"/wakes", map[string]any{"text": "复查 Hive 分区", "notBefore": at})
			var it terminalWake
			decodeAgentResponse(t, r, &it)
			if r.Status != 200 || it.Status != "pending" || it.Text != "[Argo 定时] 复查 Hive 分区" {
				t.Fatalf("scheduled: %d %+v", r.Status, it)
			}
			e.s.wakes.deliverDue(at.Add(-time.Nanosecond))
			assertWakeAbsent(t, log, "[Argo 定时]")
			// The process is working, with its cursor still on an empty input
			// box: the state guard must stop it even though a paste is possible.
			wakeCommand(t, e, term.ID, "work")
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "working" })
			e.s.wakes.deliverDue(at)
			assertWakeAbsent(t, log, "[Argo 定时]")
			wakeCommand(t, e, term.ID, "ask")
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "waiting" })
			e.s.wakes.deliverDue(at)
			assertWakeAbsent(t, log, "[Argo 定时]")
			// Reopen the daemon's real state store while the PTY keeps running;
			// no schedule is reconstructed from memory or a page subscription.
			reopened, err := openTerminalWakes(e.s)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.untext()
			if v := reopened.list(term.ID); len(v) != 1 || v[0].ID != it.ID || v[0].Status != "pending" {
				t.Fatalf("restart: %+v", v)
			}
			wakeCommand(t, e, term.ID, "done")
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "done" })
			// A visible user draft keeps the exact persisted origin pending.
			oldScreen := resumeScreen
			resumeScreen = func(*Server, string) (ptyd.Screen, error) {
				mark := "› "
				if engine == "claude" {
					mark = "❯ "
				}
				return ptyd.Screen{Lines: []string{"处理完成。", mark + "user draft"}, CursorX: 12, CursorY: 1}, nil
			}
			reopened.deliverDue(at)
			resumeScreen = oldScreen
			if v := reopened.list(term.ID); v[0].Status != "pending" || v[0].Reason == "" {
				t.Fatalf("draft must hold delivery: %+v", v)
			}
			assertWakeAbsent(t, log, "[Argo 定时]")
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "done" })
			reopened.deliverDue(at)
			t.Logf("delivery receipt: %+v", reopened.list(term.ID))
			waitWakeText(t, log, "[Argo 定时] 复查 Hive 分区")
			if v := reopened.list(term.ID); v[0].Status != "delivered" {
				t.Fatalf("receipt: %+v", v)
			}
			reopened.deliverDue(at.Add(time.Minute))
			b, _ := os.ReadFile(log)
			if strings.Count(string(b), "[Argo 定时]") != 1 {
				t.Fatalf("duplicate: %q", b)
			}
			// A closed terminal is not another delivery target. Its record stays
			// on disk as discarded and remains so after a subsequent reopen.
			closed, err := reopened.add(term.ID, wakeOrigin(t, e, term.ID), "[Argo 定时] closed", "wake", at)
			if err != nil {
				t.Fatal(err)
			}
			e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
			reopened.deliverDue(at)
			reopened.reload()
			v := reopened.list(term.ID)
			if len(v) != 2 || v[1].ID != closed.ID || v[1].Status != "discarded" || v[1].Reason == "" {
				t.Fatalf("closed: %+v", v)
			}
			assertWakeAbsent(t, log, "[Argo 定时] closed")
		})
	}
}

func assertWakeAbsent(t *testing.T, log, text string) {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), text) {
		t.Fatalf("unexpected automatic input: %q", b)
	}
}
func waitWakeText(t *testing.T, log, text string) {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for {
		b, _ := os.ReadFile(log)
		if strings.Contains(string(b), text) {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("missing %q: %q", text, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTerminalWakeOwnershipAndCancel(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, _ := wakeTerminal(t, e, ws, root, "codex")
	caller := cliCaller{Terminal: term.ID, Workspace: ws, Agent: true}
	for _, method := range []string{"GET", "POST", "DELETE"} {
		p := "/api/terminals/" + term.ID + "/wakes"
		if method == "DELETE" {
			p += "/pending"
		}
		for _, foreign := range []cliCaller{{Terminal: "other", Workspace: ws, Agent: true}, {Run: "other", Terminal: term.ID, Workspace: ws, Agent: true}, {Workspace: ws, Agent: true}} {
			r := agentCLI(t, e, foreign, method, p, map[string]any{"text": "no", "notBefore": time.Now().Add(time.Hour)})
			if r.Status != 403 {
				t.Fatalf("foreign %s: %d %s", method, r.Status, r.Body)
			}
		}
	}
	for _, at := range []time.Time{time.Now().Add(-time.Second), time.Now().Add(8 * 24 * time.Hour)} {
		r := agentCLI(t, e, caller, "POST", "/api/terminals/"+term.ID+"/wakes", map[string]any{"text": "no", "notBefore": at})
		if r.Status != 400 {
			t.Fatalf("time bound: %d %s", r.Status, r.Body)
		}
	}
	var first terminalWake
	for i := 0; i < 4; i++ {
		r := agentCLI(t, e, caller, "POST", "/api/terminals/"+term.ID+"/wakes", map[string]any{"text": "later", "notBefore": time.Now().Add(time.Hour)})
		if i < 3 {
			if r.Status != 200 {
				t.Fatalf("add: %d %s", r.Status, r.Body)
			}
			if i == 0 {
				decodeAgentResponse(t, r, &first)
			}
		} else if r.Status != 400 {
			t.Fatalf("fourth: %d %s", r.Status, r.Body)
		}
	}
	r := agentCLI(t, e, caller, "DELETE", "/api/terminals/"+term.ID+"/wakes/"+first.ID, nil)
	if r.Status != 200 {
		t.Fatalf("cancel: %d %s", r.Status, r.Body)
	}
	var v struct{ Items []terminalWake }
	if err := json.Unmarshal(r.Body, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Items) != 3 || v.Items[0].Status != "cancelled" || e.s.wakes.summary(term.ID).Count != 2 {
		t.Fatalf("cancelled record: %+v", v)
	}
	for id, status := range map[string]int{first.ID: http.StatusConflict, "missing": http.StatusNotFound} {
		r := agentCLI(t, e, caller, "DELETE", "/api/terminals/"+term.ID+"/wakes/"+id, nil)
		if r.Status != status {
			t.Fatalf("cancel %s: %d %s, want %d", id, r.Status, r.Body, status)
		}
	}
}

func TestTerminalWakeWaitsForPreviousDelivery(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	term, log := wakeTerminal(t, e, e.workspace(root), root, "codex")
	now := time.Now()
	origin := wakeOrigin(t, e, term.ID)
	_, err := e.s.wakes.add(term.ID, origin, "[Argo 定时] second", "wake", now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.s.wakes.add(term.ID, origin, "[Argo 定时] first", "wake", now.Add(-2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	e.s.wakes.deliverDue(now)
	waitWakeText(t, log, "[Argo 定时] first")
	v := e.s.wakes.list(term.ID)
	if v[0].Status != "pending" || v[1].Status != "delivered" {
		t.Fatalf("overdue messages must follow time order and await the first turn: %+v", v)
	}
	// Newer cancellations must not evict the receipt supplying the restart
	// cooldown for this real idle-looking CLI, even under history pressure.
	history := append([]terminalWake(nil), v...)
	for i := 0; i < 1005; i++ {
		history = append(history, terminalWake{ID: fmt.Sprintf("newer-cancel-%d", i), Terminal: "other", Source: "approval", Status: "cancelled", FinishedAt: now.Add(time.Millisecond)})
	}
	installWakeHistory(t, e.s.wakes, history)
	e.s.wakes.reload()
	e.s.wakes.deliverDue(now.Add(time.Millisecond))
	e.s.wakes.reload()
	e.s.wakes.deliverDue(now.Add(2 * time.Millisecond))
	assertWakeAbsent(t, log, "[Argo 定时] second")
	if got := readWakeFile(t, e.s.wakes.path); len(got) != 1001 || got[0].Status != "pending" || got[1].ID != v[1].ID || got[1].Status != "delivered" {
		t.Fatalf("history pruning lost the live cooldown receipt: %d items", len(got))
	}
	wakeCommand(t, e, term.ID, "done")
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "done" && u.StateAt.After(now) })
	e.s.wakes.deliverDue(time.Now())
	waitWakeText(t, log, "[Argo 定时] second")
}

func TestUnmanagedCLIControlIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	root, _ := e.repos()
	term, _ := wakeTerminal(t, e, e.workspace(root), root, "codex")
	info, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	before := scopeMembers
	t.Cleanup(func() { scopeMembers = before })
	for _, scoped := range []bool{false, true} {
		scopeMembers = func(pid int) (string, []int, error) {
			if scoped {
				return userscope.TerminalUnit(term.ID), []int{pid}, nil
			}
			return "", nil, errors.New("no cgroup")
		}
		for _, method := range []string{"cli.context", "cli.request"} {
			// No LOOM_* identity claim: only the kernel peer ancestry / scope.
			req := control.Request{Method: method}
			if err := e.s.ControlGate(info.PID, &req); err != nil || !req.Agent || req.Terminal != term.ID || req.Run != "" {
				t.Fatalf("unmanaged identity scoped=%v %s: %+v, %v", scoped, method, req, err)
			}
		}
	}
}

func TestTerminalWakesChangedResolvesExternalTerminalWorkspace(t *testing.T) {
	f := newChatFeedFixture(t)
	repo1 := filepath.Join(f.base, "repo-wake-1")
	repo2 := filepath.Join(f.base, "repo-wake-2")
	outside := filepath.Join(f.base, "outside-wake")
	for _, d := range []string{repo1, repo2, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_, ws1, err := f.s.WS.CreateProject("wake-ws1", repo1)
	if err != nil {
		t.Fatal(err)
	}
	_, ws2, err := f.s.WS.CreateProject("wake-ws2", repo2)
	if err != nil {
		t.Fatal(err)
	}

	const extWS1 = "hc-wake-ws1"
	const extOutside = "hc-wake-outside"
	f.addRawTerminal(ptyd.Info{
		ID:       extWS1,
		External: true,
		WS:       "",
		CWD:      repo1,
		CwdNow:   repo1,
		Alive:    true,
	})
	f.addRawTerminal(ptyd.Info{
		ID:       extOutside,
		External: true,
		WS:       "",
		CWD:      outside,
		CwdNow:   outside,
		Alive:    true,
	})

	dialAgentEvents := func(query string) (*websocket.Conn, <-chan map[string]any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		header := http.Header{
			"Origin":        {"http://" + f.host},
			"Authorization": {"Bearer " + testToken},
		}
		conn, _, err := websocket.Dial(ctx, "ws://"+f.host+"/api/agents/events"+query, &websocket.DialOptions{
			HTTPHeader: header,
			HTTPClient: &http.Client{Transport: &http.Transport{Proxy: nil}},
		})
		if err != nil {
			t.Fatalf("dial /api/agents/events%s: %v", query, err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		msgs := make(chan map[string]any, 16)
		go func() {
			for {
				_, data, err := conn.Read(context.Background())
				if err != nil {
					return
				}
				var m map[string]any
				if json.Unmarshal(data, &m) == nil {
					msgs <- m
				}
			}
		}()
		return conn, msgs
	}

	_, ws1Msgs := dialAgentEvents("?ws=" + ws1.ID + "&t=" + testToken)
	_, ws2Msgs := dialAgentEvents("?ws=" + ws2.ID + "&t=" + testToken)
	_, unscopedMsgs := dialAgentEvents("?t=" + testToken)

	page := f.window()
	pageSub := page.Subscribe("agents", "", nil)
	eventually(t, "all agent event subscribers registered", func() bool {
		f.s.agents.subMu.Lock()
		defer f.s.agents.subMu.Unlock()
		return len(f.s.agents.subs) >= 4
	})

	// 1. External terminal inside ws1 publishes {ws: ws1.ID, terminal: extWS1, wakes: true}.
	f.s.wakes.changed(extWS1)

	waitWakeMsg := func(label string, ch <-chan map[string]any, match func(map[string]any) bool) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case m := <-ch:
				if match(m) {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", label)
			}
		}
	}
	waitWakeMsg("ws1 scoped wakes event", ws1Msgs, func(m map[string]any) bool {
		return m["ws"] == ws1.ID && m["terminal"] == extWS1 && m["wakes"] == true
	})

	// The browser window's "agents" feed also receives the resolved workspace wakes event.
	deadline := time.Now().Add(3 * time.Second)
	gotPageWake := false
	for !gotPageWake {
		fr, err := page.TryNext(time.Until(deadline))
		if err != nil {
			t.Fatalf("window agents feed missed external terminal wakes event: %v", err)
		}
		if fr.Sub != pageSub || fr.Src != "agents" {
			continue
		}
		var m map[string]any
		if json.Unmarshal(fr.Data, &m) == nil && m["ws"] == ws1.ID && m["terminal"] == extWS1 && m["wakes"] == true {
			gotPageWake = true
		}
	}

	// ws2 scoped stream must not receive ws1's external terminal wake event.
	select {
	case m := <-ws2Msgs:
		if m["terminal"] == extWS1 || m["wakes"] == true {
			t.Fatalf("ws2 received cross-workspace wakes event: %+v", m)
		}
	case <-time.After(120 * time.Millisecond):
	}

	// 2. External terminal outside all workspaces falls back to {"external": true}.
	f.s.wakes.changed(extOutside)
	waitWakeMsg("unscoped external signal", unscopedMsgs, func(m map[string]any) bool {
		return m["external"] == true
	})
	for name, ch := range map[string]<-chan map[string]any{"ws1": ws1Msgs, "ws2": ws2Msgs} {
		select {
		case m := <-ch:
			if m["external"] == true || m["terminal"] == extOutside || m["wakes"] == true {
				t.Fatalf("%s scoped stream received out-of-workspace wake event: %+v", name, m)
			}
		case <-time.After(120 * time.Millisecond):
		}
	}
}
