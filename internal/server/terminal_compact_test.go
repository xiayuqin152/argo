package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/ptyd"
)

// The "high context" of 「现在压缩」 is the product's own usage() line, not a
// number of this feature: the table feeds real native accounting through it.
func TestCompactHold(t *testing.T) {
	view := func(u model.Usage) *usageView { v := usage(u); return &v }
	// Codex: the 12000-token TUI baseline comes off both sides, so over 80%
	// starts at 209121 of a 258400 window. Claude without a window (a
	// hand-started one has no statusLine): the existing 200k line.
	codex := func(context int) *usageView {
		return view(model.Usage{Source: "codex", Context: context, Window: 258400})
	}
	claude := func(context int) *usageView { return view(model.Usage{Context: context}) }
	ready := func() *terminalUnmanaged {
		return &terminalUnmanaged{Engine: "codex", State: string(state.Done), Usage: codex(230000)}
	}
	for name, tc := range map[string]struct {
		edit func(*terminalUnmanaged)
		want string // "" writes
	}{
		"codex finished and high":     {func(u *terminalUnmanaged) {}, ""},
		"codex just over 80%":         {func(u *terminalUnmanaged) { u.Usage = codex(209121) }, ""},
		"codex exactly 80%":           {func(u *terminalUnmanaged) { u.Usage = codex(209120) }, "没到提醒线"},
		"codex calm":                  {func(u *terminalUnmanaged) { u.Usage = codex(20000) }, "没到提醒线"},
		"claude window unknown, high": {func(u *terminalUnmanaged) { u.Engine = "claude"; u.Usage = claude(250000) }, ""},
		"claude window unknown, calm": {func(u *terminalUnmanaged) { u.Engine = "claude"; u.Usage = claude(90000) }, "没到提醒线"},
		"other CLI":                   {func(u *terminalUnmanaged) { u.Engine = "gemini" }, "没有核实过"},
		"working":                     {func(u *terminalUnmanaged) { u.State = string(state.Working) }, "正在运行"},
		"waiting":                     {func(u *terminalUnmanaged) { u.State = string(state.Waiting) }, "等你回答"},
		"open question":               {func(u *terminalUnmanaged) { u.Ask = &unmanagedAsk{Kind: "question"} }, "等你回答"},
		"error":                       {func(u *terminalUnmanaged) { u.State = string(state.Error) }, "错误中断"},
		"no state signal":             {func(u *terminalUnmanaged) { u.State = "" }, "还没有读到"},
		"no usage":                    {func(u *terminalUnmanaged) { u.Usage = nil }, "没有读到这个会话的上下文占用"},
		"model-only usage":            {func(u *terminalUnmanaged) { u.Usage = &usageView{Model: "gpt-6-astra", Percent: -1} }, "没有读到这个会话的上下文占用"},
	} {
		t.Run(name, func(t *testing.T) {
			u := ready()
			tc.edit(u)
			why := compactHold(u)
			if (tc.want == "") != (why == "") || !strings.Contains(why, tc.want) {
				t.Fatalf("hold = %q, want %q", why, tc.want)
			}
		})
	}
}

func TestCompactPendingWindow(t *testing.T) {
	now := time.Now()
	origin := terminalAgentIdentity{Engine: "codex", PID: 42, Start: "start", Started: now, Session: "session"}
	u := &terminalUnmanaged{identity: origin, State: string(state.Done), StateAt: now, Usage: &usageView{Context: 230000, Level: 1}}
	p := &compactPending{origin: origin, at: now, context: u.Usage.Context}
	if !p.pending(u, now) {
		t.Fatal("unchanged identity and evidence must stay pending")
	}
	for name, tc := range map[string]struct {
		at   time.Time
		edit func(*terminalUnmanaged)
	}{
		"state confirmed":     {now, func(u *terminalUnmanaged) { u.StateAt = now.Add(time.Second) }},
		"context confirmed":   {now, func(u *terminalUnmanaged) { u.Usage.Context = 20000 }},
		"identity changed":    {now, func(u *terminalUnmanaged) { u.identity.Session = "next" }},
		"bounded uncertainty": {now.Add(queueSettle), func(u *terminalUnmanaged) {}},
	} {
		t.Run(name, func(t *testing.T) {
			current := *u
			usage := *u.Usage
			current.Usage = &usage
			tc.edit(&current)
			if p.pending(&current, tc.at) {
				t.Fatal("confirmation, replacement or the bounded wait must release the receipt")
			}
		})
	}
	u.Usage = &usageView{Model: "gpt-6-astra", Percent: -1}
	if !p.pending(u, now) {
		t.Fatal("model-only unknown context is not confirmation of a completed compaction")
	}
	u.Usage = nil
	if !p.pending(u, now) {
		t.Fatal("missing usage is not confirmation of a completed compaction")
	}
	p.pasted = true
	if why := p.why(); !strings.Contains(why, "已填进输入框") || !strings.Contains(why, "回车没有按") {
		t.Fatalf("partial write retry explanation: %q", why)
	}
}

// appendCompactUsage writes one native accounting record (plus the turn end
// Claude Code writes after it) to the hand-started fixture CLI's transcript.
func appendCompactUsage(t *testing.T, e *env, engine string, tokens int) {
	t.Helper()
	at := time.Now().UTC()
	records := []any{map[string]any{"type": "event_msg", "timestamp": at, "payload": map[string]any{"type": "token_count", "info": map[string]any{
		"last_token_usage": map[string]any{"total_tokens": tokens}, "model_context_window": 258400}}}}
	if engine == "claude" {
		records = []any{
			map[string]any{"type": "assistant", "timestamp": at, "message": map[string]any{"role": "assistant", "model": "fixture-model", "content": []any{map[string]any{"type": "text", "text": "完成"}},
				"usage": map[string]any{"input_tokens": 1, "cache_creation_input_tokens": 1, "cache_read_input_tokens": tokens, "output_tokens": 1}}},
			map[string]any{"type": "system", "subtype": "turn_duration", "timestamp": at.Add(time.Millisecond)},
		}
	}
	f, err := os.OpenFile(filepath.Join(e.home, "transcripts", engine, "11111111-2222-4333-8444-555555555555.jsonl"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, r := range records {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
}

// compactFixture is a hand-started CLI that finished a turn with tokens of
// context. tokens 230000 is over the warning line for both engines (Codex:
// 89% of its 258400 window; Claude: the 200k line used while the window is
// unknown), 20000 is far under it.
func compactFixture(t *testing.T, engine string, tokens int) (*env, terminalView, string) {
	t.Helper()
	e := newEnvWith(t, Timing{QueueEvery: time.Hour, PollEvery: time.Hour, KnownEnterDelay: 5 * time.Millisecond})
	root, _ := e.repos()
	term, log := wakeTerminal(t, e, e.workspace(root), root, engine)
	if tokens > 0 {
		appendCompactUsage(t, e, engine, tokens)
		waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "done" && u.Usage != nil && u.Usage.Context > 0 })
	}
	return e, term, log
}

func postCompact(e *env, id string) (int, map[string]string) {
	e.t.Helper()
	w := e.do("POST", "/api/terminals/"+id+"/compact", nil, bearer)
	var body map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

func TestTerminalCompactNow(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		for _, mode := range []string{"deliver", "calm", "no-usage", "busy", "draft", "dialog", "stale-session", "closed"} {
			t.Run(engine+"/"+mode, func(t *testing.T) {
				tokens := 230000
				switch mode {
				case "calm":
					tokens = 20000
				case "no-usage":
					tokens = 0
				}
				e, term, log := compactFixture(t, engine, tokens)
				stale := wakeOrigin(t, e, term.ID)
				wantHeld := ""
				switch mode {
				case "calm":
					wantHeld = "没到提醒线"
				case "no-usage":
					wantHeld = "没有读到这个会话的上下文占用"
				case "busy":
					wakeCommand(t, e, term.ID, "work")
					waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "working" })
					wantHeld = "正在运行"
				case "draft":
					sc, err := e.s.PTY.Screen(term.ID)
					if err != nil {
						t.Fatal(err)
					}
					sc.Lines[sc.CursorY] += "用户草稿"
					sc.CursorX += 8
					defer swapResumeScreen(func(*Server, string) (ptyd.Screen, error) { return sc, nil })()
					wantHeld = compactDraftHeld
				case "dialog":
					wakeCommand(t, e, term.ID, "permission")
					waitScreen(t, e, term.ID, "Do you want to proceed?")
					waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "waiting" })
					wantHeld = "等你回答"
				case "stale-session":
					// The CLI the request saw is replaced before the write.
					wakeCommand(t, e, term.ID, "session-next")
					waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Session.ID != stale.Session })
					text := pasteStart + compactText + pasteEnd
					err := e.s.writeTerminalInput(term.ID, terminalInput{Data: &text, Submit: true, Guard: true, automatic: true, compact: true, origin: stale})
					if err != errWakeOrigin {
						t.Fatalf("old conversation's origin must not write into the new one: %v", err)
					}
					assertWakeAbsent(t, log, compactText)
					return
				case "closed":
					e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
					if code, _ := postCompact(e, term.ID); code != http.StatusNotFound {
						t.Fatalf("closed terminal: %d", code)
					}
					return
				}
				code, body := postCompact(e, term.ID)
				if mode == "deliver" {
					if code != http.StatusOK {
						t.Fatalf("deliver: %d %v", code, body)
					}
					waitWakeText(t, log, compactText)
					b, _ := os.ReadFile(log)
					if n := strings.Count(string(b), compactText); n != 1 {
						t.Fatalf("/compact typed %d times: %q", n, b)
					}
					return
				}
				if code != http.StatusConflict || !strings.Contains(body["error"], wantHeld) {
					t.Fatalf("%s: %d %v, want 409 containing %q", mode, code, body, wantHeld)
				}
				time.Sleep(200 * time.Millisecond)
				assertWakeAbsent(t, log, compactText)
			})
		}
	}
}

// The compact-only checks run again on the fresh evidence immediately before
// the paste. Direct terminal input is not covered by Argo's submit lock.
func TestTerminalCompactRechecksBeforePaste(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		for _, mode := range []string{"draft", "working"} {
			t.Run(engine+"/"+mode, func(t *testing.T) {
				e, term, log := compactFixture(t, engine, 230000)
				first := true
				defer swapResumeScreen(func(s *Server, id string) (ptyd.Screen, error) {
					sc, err := s.PTY.Screen(id)
					if first {
						first = false
						if mode == "working" {
							// The first check still sees the old empty screen. The new turn
							// is running before the final paste guard reads fresh evidence.
							wakeCommand(t, e, id, "work-silent")
							waitScreen(t, e, id, "esc to interrupt")
						}
						return sc, err
					}
					if mode == "draft" {
						sc.Lines[sc.CursorY] += "用户草稿"
						sc.CursorX += 8
					}
					return sc, err
				})()
				code, body := postCompact(e, term.ID)
				want := compactDraftHeld
				if mode == "working" {
					want = "正在运行"
				}
				if code != http.StatusConflict || !strings.Contains(body["error"], want) {
					t.Fatalf("%s after first check: %d %v, want 409 containing %q", mode, code, body, want)
				}
				assertWakeAbsent(t, log, compactText)
			})
		}
	}
}

// Independent clients do not share an attempt id. A submitted compaction holds
// the terminal until the existing unmanaged observation sees its outcome.
func TestTerminalCompactPendingAcrossRequests(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			e, term, log := compactFixture(t, engine, 230000)
			if code, body := postCompact(e, term.ID); code != http.StatusOK {
				t.Fatalf("first request: %d %v", code, body)
			}
			if code, body := postCompact(e, term.ID); code != http.StatusConflict || !strings.Contains(body["error"], "已经提交") || !strings.Contains(body["error"], "不要重复") {
				t.Fatalf("independent request while pending: %d %v", code, body)
			}
			waitWakeText(t, log, compactText)
			b, _ := os.ReadFile(log)
			if n := strings.Count(string(b), compactText); n != 1 {
				t.Fatalf("pending requests typed /compact %d times: %q", n, b)
			}

			// The observed context drop confirms the first compaction. A later
			// high-context turn is a new decision, not stuck behind the old receipt.
			context := func(tokens int) int {
				if engine == "claude" {
					return tokens + 2 // the fixture's input and cache-creation tokens; output is excluded
				}
				return tokens
			}
			appendCompactUsage(t, e, engine, 20000)
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Usage != nil && u.Usage.Context == context(20000) })
			appendCompactUsage(t, e, engine, 230000)
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Usage != nil && u.Usage.Context == context(230000) })
			if code, body := postCompact(e, term.ID); code != http.StatusOK {
				t.Fatalf("new turn after confirmation: %d %v", code, body)
			}
			waitWakeText(t, log, compactText+"\n"+compactText)
			b, _ = os.ReadFile(log)
			if n := strings.Count(string(b), compactText); n != 2 {
				t.Fatalf("confirmed later request typed /compact %d times, want 2: %q", n, b)
			}
		})
	}
}

// If the conversation changes after the paste, the response must not claim a
// zero write: the paste is present, only Enter was withheld.
func TestTerminalCompactIdentityBeforeEnter(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			e := newEnvWith(t, Timing{QueueEvery: time.Hour, PollEvery: time.Hour, KnownEnterDelay: 500 * time.Millisecond})
			root, _ := e.repos()
			term, log := wakeTerminal(t, e, e.workspace(root), root, engine)
			appendCompactUsage(t, e, engine, 230000)
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "done" && u.Usage != nil && u.Usage.Level > 0 })
			origin := wakeOrigin(t, e, term.ID)
			wakeCommand(t, e, term.ID, "record-paste")
			waitFile(t, log+".raw")
			type response struct {
				code int
				body map[string]string
			}
			done := make(chan response, 1)
			go func() {
				code, body := postCompact(e, term.ID)
				done <- response{code: code, body: body}
			}()
			paste := pasteStart + compactText + pasteEnd
			waitWakeText(t, log+".raw", paste)
			var record any = map[string]any{"type": "session_meta", "payload": map[string]any{"id": "new-native-session", "cwd": root}}
			if engine == "claude" {
				record = map[string]any{"type": "ai-title", "sessionId": "new-native-session", "cwd": root, "aiTitle": "replacement"}
			}
			b, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(e.home, "transcripts", engine, origin.Session+".jsonl")
			write(t, path, string(b)+"\n")
			var res response
			select {
			case res = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("compact did not finish after native session changed")
			}
			if res.code != http.StatusConflict || !strings.Contains(res.body["error"], "已填进输入框") || !strings.Contains(res.body["error"], "回车没有按") || strings.Contains(res.body["error"], "没有发送压缩命令") {
				t.Fatalf("post-paste identity refusal: %d %v", res.code, res.body)
			}
			b, err = os.ReadFile(log + ".raw")
			if err != nil || string(b) != paste {
				t.Fatalf("raw input = %q, want only the paste: %v", b, err)
			}
		})
	}
}

// A refusal of the shared dialog/screen guard is shown in this write's words:
// 「常用命令」 is another feature.
func TestTerminalCompactGuardWording(t *testing.T) {
	if isolate(t) {
		return
	}
	e, term, log := compactFixture(t, "codex", 230000)
	first := 0
	// Both empty-composer checks pass, then a dialog opens immediately before
	// the paste (the screen the shared guard reads last).
	restore := swapResumeScreen(func(s *Server, id string) (ptyd.Screen, error) {
		sc, err := s.PTY.Screen(id)
		first++
		if first <= 2 {
			return sc, err
		}
		sc.Lines = append(sc.Lines, "Do you want to proceed?")
		return sc, err
	})
	defer restore()
	code, body := postCompact(e, term.ID)
	if code != http.StatusConflict || body["code"] != "dialog" || strings.Contains(body["error"], "常用命令") || !strings.Contains(body["error"], "没有发送压缩命令") {
		t.Fatalf("dialog at the paste: %d %v", code, body)
	}
	assertWakeAbsent(t, log, compactText)

	// Nothing was pasted, so the refusal leaves no pending receipt: after the
	// dialog goes away the user's explicit retry may proceed once.
	restore()
	if code, body := postCompact(e, term.ID); code != http.StatusOK {
		t.Fatalf("retry after pre-paste refusal: %d %v", code, body)
	}
	waitWakeText(t, log, compactText)
	b, _ := os.ReadFile(log)
	if n := strings.Count(string(b), compactText); n != 1 {
		t.Fatalf("retry typed /compact %d times: %q", n, b)
	}
}

func TestTerminalCompactManagedWording(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	root, _ := e.repos()
	term, _ := notificationAgent(t, e, e.workspace(root), root)
	code, body := postCompact(e, term.ID)
	if code != http.StatusConflict || !strings.Contains(body["error"], "现在压缩") || strings.Contains(body["error"], "/api/") || strings.Contains(body["error"], "POST ") {
		t.Fatalf("managed wording: %d %v", code, body)
	}
}

func TestTerminalCompactRouteScope(t *testing.T) {
	if isolate(t) {
		return
	}
	e, term, log := compactFixture(t, "codex", 230000)
	path := "/api/terminals/" + term.ID + "/compact"
	// Another workspace's Agent may not type into this terminal.
	other := e.workspace(filepath.Join(e.home, "repos", "b"))
	if res := agentCLI(t, e, cliCaller{Workspace: other, Terminal: "elsewhere", Agent: true}, "POST", path, nil); res.Status != http.StatusForbidden {
		t.Fatalf("foreign workspace: %d %s", res.Status, res.Body)
	}
	assertWakeAbsent(t, log, compactText)
	// An Agent of the same workspace may (write-own-ws), with every guard.
	if res := agentCLI(t, e, cliCaller{Workspace: term.WS, Terminal: "sibling", Agent: true}, "POST", path, nil); res.Status != http.StatusOK {
		t.Fatalf("own workspace: %d %s", res.Status, res.Body)
	}
	waitWakeText(t, log, compactText)
}

func TestTerminalCompactNotACLI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	var term terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": e.workspace(root), "cwd": root}, &term)
	if code, body := postCompact(e, term.ID); code != http.StatusConflict || !strings.Contains(body["error"], "没有识别到") {
		t.Fatalf("plain shell: %d %v", code, body)
	}
}

var compactIdleScreen = ptyd.Screen{
	Lines: []string{
		"All done.",
		"────────────────────",
		"❯ ",
		"────────────────────",
	},
	CursorX: 2,
	CursorY: 2,
}

func compactTestUnmanaged(session string, stateAt time.Time) *terminalUnmanaged {
	origin := terminalAgentIdentity{
		Engine:  "claude",
		PID:     42,
		Start:   "start-42",
		Started: stateAt,
		Session: session,
	}
	return &terminalUnmanaged{
		Engine:   "claude",
		Name:     "Claude Code",
		State:    string(state.Done),
		StateAt:  stateAt,
		Usage:    &usageView{Context: 230000, Level: 1},
		identity: origin,
	}
}

// fakePTYRawForCompactTest is like fakePTYWithHello, but lets handle return nil
// to drop the connection after reading the request (producing ptyd.ErrNoAnswer
// after bytes have already hit the socket).
func fakePTYRawForCompactTest(t *testing.T, hello func() *ptyd.Response, handle func(ptyd.Request) *ptyd.Response) *ptyd.Client {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "compact-pty-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "p.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		ln.Close()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				if _, _, err := ptyd.ReadFrame(c); err != nil {
					return
				}
				reply := hello()
				if reply == nil || ptyd.WriteJSON(c, reply) != nil || !reply.OK {
					return
				}
				_, data, err := ptyd.ReadFrame(c)
				if err != nil {
					return
				}
				var req ptyd.Request
				if json.Unmarshal(data, &req) != nil {
					return
				}
				resp := handle(req)
				if resp == nil {
					return
				}
				_ = ptyd.WriteJSON(c, resp)
			}(conn)
		}
	}()
	return &ptyd.Client{Socket: sock}
}

func TestTerminalCompactAttemptUncertainWrite(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failStage  string // "paste-remote", "paste-no-answer", "enter-remote"
		wantWrites int32
	}{
		{name: "paste-unconfirmed-remote-error", failStage: "paste-remote", wantWrites: 1},
		{name: "paste-no-answer", failStage: "paste-no-answer", wantWrites: 1},
		{name: "enter-unconfirmed-remote-error", failStage: "enter-remote", wantWrites: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			var mu sync.Mutex
			cur := compactTestUnmanaged("session-1", now)

			origUnmanaged := terminalInputUnmanaged
			t.Cleanup(func() { terminalInputUnmanaged = origUnmanaged })
			terminalInputUnmanaged = func(_ *Server, _ context.Context, _ ptyd.Info) (*terminalUnmanaged, *unmanagedNative) {
				mu.Lock()
				defer mu.Unlock()
				cp := *cur
				return &cp, nil
			}

			term := ptyd.Info{ID: "term-compact", Alive: true, PID: 42}
			var writes atomic.Int32
			s := &Server{
				ctx:      t.Context(),
				attempts: newAttemptCache(),
				timing:   Timing{KnownEnterDelay: 5 * time.Millisecond},
			}
			s.PTY = fakePTYRawForCompactTest(t, func() *ptyd.Response {
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) *ptyd.Response {
				switch req.Op {
				case "get":
					return &ptyd.Response{OK: true, Terminal: &term}
				case "screen":
					sc := compactIdleScreen
					return &ptyd.Response{OK: true, Screen: &sc}
				case "input":
					n := writes.Add(1)
					if n == 1 && tc.failStage == "paste-remote" {
						return &ptyd.Response{Error: "fixture: partial paste write"}
					}
					if n == 1 && tc.failStage == "paste-no-answer" {
						return nil // drop connection after paste hit socket -> ptyd.ErrNoAnswer
					}
					if n == 2 && tc.failStage == "enter-remote" {
						return &ptyd.Response{Error: "fixture: partial enter write"}
					}
					return &ptyd.Response{OK: true}
				default:
					return &ptyd.Response{OK: true}
				}
			})

			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			attempt := "compact-uncertain-1"
			first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/compact", nil, attempt)
			if first.Code != http.StatusConflict || !strings.Contains(first.Body.String(), `"code":"guard"`) ||
				!strings.Contains(first.Body.String(), "终端写入结果未确认") {
				t.Fatalf("first = %d %s, want 409 guard uncertain", first.Code, first.Body)
			}
			assertNotSent(t, first, false)
			if writes.Load() != tc.wantWrites {
				t.Fatalf("writes after first = %d, want %d", writes.Load(), tc.wantWrites)
			}

			// Clear l.compact via StateAt advancing so only attemptCache prevents a duplicate write.
			mu.Lock()
			cur.StateAt = time.Now().UTC().Add(time.Minute)
			mu.Unlock()

			again := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/compact", nil, attempt)
			if again.Code != first.Code || again.Body.String() != first.Body.String() ||
				again.Header().Get("X-Loom-Duplicate") != "1" || writes.Load() != tc.wantWrites {
				t.Fatalf("replay = %d %s dup=%q writes=%d, want %d dup=1 writes=%d",
					again.Code, again.Body, again.Header().Get("X-Loom-Duplicate"), writes.Load(), first.Code, tc.wantWrites)
			}
			assertNotSent(t, again, false)
		})
	}
}

func TestTerminalCompactAttemptPostPasteRetained(t *testing.T) {
	permScreen := ptyd.Screen{
		Lines: []string{
			" git status",
			"╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌",
			" Do you want to proceed?",
			" ❯ 1. Yes",
			"   2. No",
			" Esc to cancel",
		},
		CursorX: 1,
		CursorY: 3,
	}

	for _, tc := range []struct {
		name      string
		mode      string // "dialog", "session-changed", "canceled", "enter-hello-drop"
		wantCode  string
		wantError string
	}{
		{name: "post-paste-dialog", mode: "dialog", wantCode: "dialog_enter", wantError: "已填进输入框，回车没有按"},
		{name: "post-paste-session-changed", mode: "session-changed", wantCode: "guard", wantError: "已填进输入框，回车没有按"},
		{name: "post-paste-canceled-in-enter-delay", mode: "canceled", wantCode: "guard", wantError: "请求已取消，请勿重复粘贴"},
		{name: "post-paste-enter-hello-disconnect", mode: "enter-hello-drop", wantCode: "", wantError: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			var mu sync.Mutex
			cur := compactTestUnmanaged("session-1", now)
			showDialog := false
			dropHello := false

			origUnmanaged := terminalInputUnmanaged
			t.Cleanup(func() { terminalInputUnmanaged = origUnmanaged })
			terminalInputUnmanaged = func(_ *Server, _ context.Context, _ ptyd.Info) (*terminalUnmanaged, *unmanagedNative) {
				mu.Lock()
				defer mu.Unlock()
				cp := *cur
				return &cp, nil
			}

			term := ptyd.Info{ID: "term-compact", Alive: true, PID: 42}
			var writes atomic.Int32
			reqCtx, cancel := context.WithCancel(t.Context())
			defer cancel()

			enterDelay := 5 * time.Millisecond
			if tc.mode == "canceled" {
				enterDelay = time.Second
			}
			s := &Server{
				ctx:      t.Context(),
				attempts: newAttemptCache(),
				timing:   Timing{KnownEnterDelay: enterDelay},
			}
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				mu.Lock()
				drop := dropHello
				mu.Unlock()
				if drop {
					return nil
				}
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "get":
					return ptyd.Response{OK: true, Terminal: &term}
				case "screen":
					mu.Lock()
					sc := compactIdleScreen
					if showDialog {
						sc = permScreen
					}
					mu.Unlock()
					return ptyd.Response{OK: true, Screen: &sc}
				case "input":
					if writes.Add(1) == 1 {
						mu.Lock()
						switch tc.mode {
						case "dialog":
							showDialog = true
						case "session-changed":
							cur.identity.Session = "session-2"
						case "canceled":
							cancel()
						case "enter-hello-drop":
							dropHello = true
						}
						mu.Unlock()
					}
					return ptyd.Response{OK: true}
				default:
					return ptyd.Response{OK: true}
				}
			})

			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			attempt := "compact-post-paste-1"
			first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/compact", nil, attempt, withSourceContext(reqCtx))
			if first.Code != http.StatusConflict {
				t.Fatalf("first = %d %s, want 409", first.Code, first.Body)
			}
			var body map[string]any
			if err := json.Unmarshal(first.Body.Bytes(), &body); err != nil {
				t.Fatalf("unmarshal %q: %v", first.Body.String(), err)
			}
			if tc.wantCode != "" && body["code"] != tc.wantCode {
				t.Fatalf("code = %v, want %q in %s", body["code"], tc.wantCode, first.Body)
			}
			if tc.wantError != "" && !strings.Contains(first.Body.String(), tc.wantError) {
				t.Fatalf("error = %s, want substring %q", first.Body, tc.wantError)
			}
			assertNotSent(t, first, false)
			if writes.Load() != 1 {
				t.Fatalf("writes after first = %d, want 1", writes.Load())
			}

			// Restore healthy conditions and advance StateAt so l.compact would no longer block a retry.
			mu.Lock()
			showDialog = false
			dropHello = false
			cur.StateAt = time.Now().UTC().Add(time.Minute)
			mu.Unlock()

			again := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/compact", nil, attempt)
			if again.Code != first.Code || again.Body.String() != first.Body.String() ||
				again.Header().Get("X-Loom-Duplicate") != "1" || writes.Load() != 1 {
				t.Fatalf("replay = %d %s dup=%q writes=%d, want %d dup=1 writes=1",
					again.Code, again.Body, again.Header().Get("X-Loom-Duplicate"), writes.Load(), first.Code)
			}
			assertNotSent(t, again, false)
		})
	}
}

func TestTerminalCompactAttemptPrePasteRetryable(t *testing.T) {
	permScreen := ptyd.Screen{
		Lines: []string{
			" git status",
			"╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌",
			" Do you want to proceed?",
			" ❯ 1. Yes",
			"   2. No",
			" Esc to cancel",
		},
		CursorX: 1,
		CursorY: 3,
	}

	for _, tc := range []struct {
		name           string
		mode           string // "dialog", "cancel-in-get", "cancel-in-unmanaged", "hello-drop"
		wantFirstCode  int
		wantEmptyFirst bool
		wantDialogCode bool
	}{
		{name: "pre-paste-dialog", mode: "dialog", wantFirstCode: http.StatusConflict, wantDialogCode: true},
		{name: "pre-paste-canceled-in-get", mode: "cancel-in-get", wantEmptyFirst: true},
		{name: "pre-paste-canceled-in-unmanaged", mode: "cancel-in-unmanaged", wantEmptyFirst: true},
		{name: "pre-paste-hello-disconnect", mode: "hello-drop", wantFirstCode: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			var mu sync.Mutex
			cur := compactTestUnmanaged("session-1", now)
			var screenCalls atomic.Int32
			blockDialog := tc.mode == "dialog"
			dropPasteHello := tc.mode == "hello-drop"
			dropNextHello := false
			cancelUnmanaged := tc.mode == "cancel-in-unmanaged"

			reqCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.mode == "cancel-in-get" {
				cancel()
			}

			origUnmanaged := terminalInputUnmanaged
			t.Cleanup(func() { terminalInputUnmanaged = origUnmanaged })
			terminalInputUnmanaged = func(_ *Server, ctx context.Context, _ ptyd.Info) (*terminalUnmanaged, *unmanagedNative) {
				mu.Lock()
				doCancel := cancelUnmanaged
				cp := *cur
				mu.Unlock()
				if doCancel {
					cancel()
					return nil, nil
				}
				if ctx.Err() != nil {
					return nil, nil
				}
				return &cp, nil
			}

			term := ptyd.Info{ID: "term-compact", Alive: true, PID: 42}
			var writes atomic.Int32
			s := &Server{
				ctx:      t.Context(),
				attempts: newAttemptCache(),
				timing:   Timing{KnownEnterDelay: 5 * time.Millisecond},
			}
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				mu.Lock()
				drop := dropNextHello
				if drop {
					dropNextHello = false
				}
				mu.Unlock()
				if drop {
					return nil
				}
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "get":
					return ptyd.Response{OK: true, Terminal: &term}
				case "screen":
					n := screenCalls.Add(1)
					mu.Lock()
					show := blockDialog
					if dropPasteHello && n == 2 {
						// Drop the very next dial: InputSubmitContext for the paste.
						dropNextHello = true
					}
					mu.Unlock()
					sc := compactIdleScreen
					// Let both composerIdle checks pass, then show dialog on the final paste guard.
					if show && n >= 3 {
						sc = permScreen
					}
					return ptyd.Response{OK: true, Screen: &sc}
				case "input":
					writes.Add(1)
					return ptyd.Response{OK: true}
				default:
					return ptyd.Response{OK: true}
				}
			})

			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			attempt := "compact-pre-paste-1"
			first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/compact", nil, attempt, withSourceContext(reqCtx))
			if writes.Load() != 0 {
				t.Fatalf("writes after pre-paste failure = %d, want 0", writes.Load())
			}
			if tc.wantEmptyFirst {
				if first.Body.Len() != 0 {
					t.Fatalf("canceled pre-paste wrote body: %d %s", first.Code, first.Body)
				}
				s.attempts.mu.Lock()
				n := len(s.attempts.m)
				s.attempts.mu.Unlock()
				if n != 0 {
					t.Fatalf("canceled pre-paste retained %d attempt entries", n)
				}
			} else {
				if first.Code != tc.wantFirstCode {
					t.Fatalf("first = %d %s, want %d", first.Code, first.Body, tc.wantFirstCode)
				}
				assertNotSent(t, first, true)
				if tc.wantDialogCode {
					var body map[string]any
					if err := json.Unmarshal(first.Body.Bytes(), &body); err != nil {
						t.Fatalf("unmarshal: %v", err)
					}
					if body["code"] != "dialog" || strings.Contains(first.Body.String(), "常用命令") || !strings.Contains(first.Body.String(), "没有发送压缩命令") {
						t.Fatalf("pre-paste dialog = %s", first.Body)
					}
				}
			}

			// Clear the pre-paste blocker and retry with the exact same X-Loom-Attempt.
			mu.Lock()
			blockDialog = false
			dropPasteHello = false
			cancelUnmanaged = false
			mu.Unlock()

			retry := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/compact", nil, attempt)
			if retry.Code != http.StatusOK || retry.Header().Get("X-Loom-Duplicate") != "" || writes.Load() != 2 {
				t.Fatalf("retry = %d %s dup=%q writes=%d, want 200 dup=\"\" writes=2",
					retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"), writes.Load())
			}
		})
	}
}

func TestCompactHoldUnknownWindowNamesItsEstimate(t *testing.T) {
	t.Parallel()
	v := usage(model.Usage{Context: 90000, Window: 0})
	u := &terminalUnmanaged{Engine: "claude", State: string(state.Done), Usage: &v}
	why := compactHold(u)
	for _, want := range []string{"没到提醒线", "窗口未知，按上下文大小估算", "20万", "50万"} {
		if !strings.Contains(why, want) {
			t.Fatalf("unknown-window hold = %q, want %q", why, want)
		}
	}
	known := usage(model.Usage{Context: 20000, Window: 200000})
	u.Usage = &known
	if why := compactHold(u); why != "上下文占用还没到提醒线，暂时不需要压缩" {
		t.Fatalf("known-window hold = %q", why)
	}
}
