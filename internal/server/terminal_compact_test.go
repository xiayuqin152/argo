package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
					saved := resumeScreen
					resumeScreen = func(*Server, string) (ptyd.Screen, error) { return sc, nil }
					defer func() { resumeScreen = saved }()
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
				saved := resumeScreen
				defer func() { resumeScreen = saved }()
				first := true
				resumeScreen = func(s *Server, id string) (ptyd.Screen, error) {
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
				}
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
	saved := resumeScreen
	defer func() { resumeScreen = saved }()
	first := 0
	// Both empty-composer checks pass, then a dialog opens immediately before
	// the paste (the screen the shared guard reads last).
	resumeScreen = func(s *Server, id string) (ptyd.Screen, error) {
		sc, err := s.PTY.Screen(id)
		first++
		if first <= 2 {
			return sc, err
		}
		sc.Lines = append(sc.Lines, "Do you want to proceed?")
		return sc, err
	}
	code, body := postCompact(e, term.ID)
	if code != http.StatusConflict || body["code"] != "dialog" || strings.Contains(body["error"], "常用命令") || !strings.Contains(body["error"], "没有发送压缩命令") {
		t.Fatalf("dialog at the paste: %d %v", code, body)
	}
	assertWakeAbsent(t, log, compactText)

	// Nothing was pasted, so the refusal leaves no pending receipt: after the
	// dialog goes away the user's explicit retry may proceed once.
	resumeScreen = saved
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
