package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// borderedClaudeTUIScript returns a Python 3 script simulating a real bordered
// Claude Code TUI running in a PTY: it echoes bracketed paste into a bordered
// ╭───╮ / ❯ ... / ╰───╯ box, drops any \r arriving within dropWindowMs of
// \x1b[201~ (reproducing Claude Code's Ink useEffect / hSt=150ms race), and
// logs every accepted submission and spurious empty Enter.
func borderedClaudeTUIScript(readyPath, submitLog, enterLog string, dropWindowMs int) string {
	return "#!/usr/bin/env python3\n" +
		"import os, sys, tty, time\n" +
		"ready_path = " + strconv.Quote(readyPath) + "\n" +
		"submit_log = " + strconv.Quote(submitLog) + "\n" +
		"enter_log = " + strconv.Quote(enterLog) + "\n" +
		"drop_ms = " + strconv.Itoa(dropWindowMs) + "\n" +
		`drop_sec = drop_ms / 1000.0
fd = sys.stdin.fileno()
tty.setraw(fd)

PASTE_START = b"\x1b[200~"
PASTE_END = b"\x1b[201~"

def render(draft: str) -> None:
    rule_top = "╭" + ("─" * 38) + "╮"
    rule_bot = "╰" + ("─" * 38) + "╯"
    prompt = "❯ " + draft
    frame = f"\x1b[2J\x1b[H{rule_top}\r\n{prompt}\r\n{rule_bot}\r\n  ? for shortcuts\x1b[2;{len(prompt) + 1}H"
    os.write(1, frame.encode("utf-8"))

def append_line(path: str, line: str) -> None:
    with open(path, "a", encoding="utf-8") as f:
        f.write(line + "\n")
        f.flush()

draft = ""
buf = b""
in_paste = False
paste_buf = bytearray()
last_paste_end = 0.0

render(draft)
with open(ready_path, "w", encoding="utf-8") as f:
    f.write("ready\n")

while True:
    chunk = os.read(fd, 4096)
    if not chunk:
        break
    buf += chunk
    while buf:
        if in_paste:
            idx = buf.find(PASTE_END)
            if idx >= 0:
                paste_buf.extend(buf[:idx])
                buf = buf[idx + len(PASTE_END):]
                in_paste = False
                draft += paste_buf.decode("utf-8", errors="replace")
                paste_buf.clear()
                last_paste_end = time.monotonic()
                render(draft)
                continue
            # Keep possible partial PASTE_END suffix in buf.
            keep = len(PASTE_END) - 1
            if len(buf) > keep:
                paste_buf.extend(buf[:-keep])
                buf = buf[-keep:]
            break
        if buf.startswith(PASTE_START):
            buf = buf[len(PASTE_START):]
            in_paste = True
            continue
        if PASTE_START.startswith(buf):
            break
        b0 = buf[0]
        buf = buf[1:]
        if b0 == 0x0d:  # '\r'
            now = time.monotonic()
            if draft == "":
                append_line(enter_log, "EMPTY_ENTER")
            elif drop_sec > 0 and (now - last_paste_end) < drop_sec:
                append_line(enter_log, "DROPPED")
            else:
                append_line(enter_log, "ACCEPTED")
                append_line(submit_log, draft)
                draft = ""
                render(draft)
        elif b0 == 0x03:  # Ctrl+C
            sys.exit(0)
        elif 0x20 <= b0 < 0x7f:
            draft += chr(b0)
            render(draft)
`
}

func waitLines(t *testing.T, path string, want []string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil {
			var got []string
			for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
				if line != "" {
					got = append(got, line)
				}
			}
			if slices.Equal(got, want) {
				return
			}
		}
		if time.Now().After(deadline) {
			b, _ := os.ReadFile(path)
			t.Fatalf("log %s = %q, want lines %q", path, string(b), want)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// Regression test for chat-paste-enter-swallowed-leaves-draft-in-terminal:
// simulates a real bordered Claude Code TUI in a PTY that drops any \r arriving
// within 120ms of \x1b[201~, proving BOTH unmanaged Chat (/api/terminals/{id}/input)
// and managed Agent (/api/agents/{run}/queue) retry Enter cleanly once, leave
// the input box empty so the next message succeeds immediately, and never
// double-submit when the first \r succeeds.
func TestChatPasteEnterSwallowedRetriesOnceAndNeverDoubleSubmits(t *testing.T) {
	if isolate(t) {
		return
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for bordered PTY TUI fixture")
	}

	t.Run("unmanaged chat drops early enter and retries cleanly", func(t *testing.T) {
		e := newEnvWith(t, DefaultTiming())
		root, _ := e.repos()
		ws := e.workspace(root)
		sid := "82111111-2222-4333-8444-555555555501"
		ready := filepath.Join(e.home, "tui-ready")
		submitLog := filepath.Join(e.home, "submits.log")
		enterLog := filepath.Join(e.home, "enters.log")
		cli := filepath.Join(e.home, "bin", "claude")
		writeExec(t, cli, borderedClaudeTUIScript(ready, submitLog, enterLog, 120))
		write(t, providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), root, sid),
			`{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","message":{"content":"seed"}}`+"\n")

		var term terminalView
		e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
		e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + " --session-id " + sid + "\n"}, nil)
		waitFile(t, ready)
		waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Engine == "claude" })

		var page struct {
			Identity terminalAgentIdentity `json:"identity"`
		}
		e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat", nil, &page)
		if !page.Identity.Valid() {
			t.Fatalf("unmanaged chat identity missing: %+v", page)
		}

		// Send Message #1: first \r arrives < 120ms and is dropped by the TUI;
		// guarded post-Enter verification must retry once and clear the box.
		w1 := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
			"data": ps + "first message" + pe, "submit": true, "guard": true, "target": page.Identity,
		}, bearer)
		if w1.Code != http.StatusOK {
			t.Fatalf("message #1 failed: %d %s", w1.Code, w1.Body)
		}
		waitLines(t, submitLog, []string{"first message"})

		// Send Message #2 immediately: box must already be empty (no draft refusal).
		w2 := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
			"data": ps + "second message" + pe, "submit": true, "guard": true, "target": page.Identity,
		}, bearer)
		if w2.Code != http.StatusOK {
			t.Fatalf("message #2 failed (draft left behind?): %d %s", w2.Code, w2.Body)
		}
		waitLines(t, submitLog, []string{"first message", "second message"})

		// Verify the TUI saw DROPPED -> ACCEPTED for each message and ZERO empty enters.
		time.Sleep(80 * time.Millisecond)
		enters, _ := os.ReadFile(enterLog)
		if strings.Contains(string(enters), "EMPTY_ENTER") {
			t.Fatalf("spurious double-submit Enter observed: %q", string(enters))
		}
		if !strings.Contains(string(enters), "DROPPED") {
			t.Fatalf("expected early Enter to be dropped before retry, enter log = %q", string(enters))
		}
	})

	t.Run("unmanaged chat fast TUI never double-submits", func(t *testing.T) {
		e := newEnvWith(t, DefaultTiming())
		root, _ := e.repos()
		ws := e.workspace(root)
		sid := "82111111-2222-4333-8444-555555555502"
		ready := filepath.Join(e.home, "tui-ready-fast")
		submitLog := filepath.Join(e.home, "submits-fast.log")
		enterLog := filepath.Join(e.home, "enters-fast.log")
		cli := filepath.Join(e.home, "bin", "claude")
		writeExec(t, cli, borderedClaudeTUIScript(ready, submitLog, enterLog, 0))
		write(t, providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), root, sid),
			`{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","message":{"content":"seed"}}`+"\n")

		var term terminalView
		e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
		e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + " --session-id " + sid + "\n"}, nil)
		waitFile(t, ready)
		waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Engine == "claude" })

		var page struct {
			Identity terminalAgentIdentity `json:"identity"`
		}
		e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat", nil, &page)

		w := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
			"data": ps + "once only" + pe, "submit": true, "guard": true, "target": page.Identity,
		}, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("fast submit failed: %d %s", w.Code, w.Body)
		}
		waitLines(t, submitLog, []string{"once only"})
		time.Sleep(220 * time.Millisecond)
		enters, _ := os.ReadFile(enterLog)
		if strings.TrimSpace(string(enters)) != "ACCEPTED" {
			t.Fatalf("expected exactly one Enter on fast TUI, got %q", string(enters))
		}
	})

	t.Run("managed agent queue drops early enter and retries cleanly without double-submit", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			dropMs      int
			wantEnters  string
			wantDropped bool
		}{
			{"drops-120ms", 120, "ACCEPTED", true},
			{"fast-0ms", 0, "ACCEPTED", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				timing := fastTiming()
				timing.KnownEnterDelay = DefaultTiming().KnownEnterDelay
				e := newEnvWith(t, timing)
				fakeAgent(t, e)
				root, _ := e.repos()
				ws := e.workspace(root)

				ready := filepath.Join(e.home, "managed-ready-"+tc.name)
				submitLog := filepath.Join(e.home, "managed-submits-"+tc.name+".log")
				enterLog := filepath.Join(e.home, "managed-enters-"+tc.name+".log")
				bin := filepath.Dir(e.s.Exe)
				writeExec(t, filepath.Join(bin, "faketui"), borderedClaudeTUIScript(ready, submitLog, enterLog, tc.dropMs))
				write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"),
					`{"profiles":[{"name":"Fake TUI","engine":"claude","command":"faketui","native_home":"`+filepath.Join(e.home, ".claude")+`"}]}`)

				var term terminalView
				e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake TUI"}, &term)
				waitFile(t, ready)
				run := term.Agent.Run
				m, err := store.Manifest(run)
				if err != nil {
					t.Fatal(err)
				}

				var res1 DeliverResult
				e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
					"text": "managed first", "submit": true, "source": "chat",
				}, &res1)
				if !res1.Delivered || len(res1.Queue.Items) != 0 {
					t.Fatalf("managed message #1 not delivered: %+v", res1)
				}
				waitLines(t, submitLog, []string{"managed first"})

				// Advance the managed run through turn completion so the queue
				// clears its "上一条刚发出" fence before Message #2.
				notificationHook(t, m, "UserPromptSubmit", nil)
				waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == "working" })
				notificationHook(t, m, "Stop", nil)
				waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == "done" })

				var res2 DeliverResult
				e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
					"text": "managed second", "submit": true, "source": "chat",
				}, &res2)
				if !res2.Delivered || len(res2.Queue.Items) != 0 {
					t.Fatalf("managed message #2 not delivered (draft stuck?): %+v", res2)
				}
				waitLines(t, submitLog, []string{"managed first", "managed second"})

				time.Sleep(220 * time.Millisecond)
				enters, _ := os.ReadFile(enterLog)
				if strings.Contains(string(enters), "EMPTY_ENTER") {
					t.Fatalf("%s: spurious double-submit Enter: %q", tc.name, string(enters))
				}
				if tc.wantDropped {
					if !strings.Contains(string(enters), "DROPPED") {
						t.Fatalf("%s: expected DROPPED before retry, got %q", tc.name, string(enters))
					}
				} else if got := strings.TrimSpace(string(enters)); got != "ACCEPTED\nACCEPTED" {
					t.Fatalf("%s: expected exactly 2 Enters for 2 messages, got %q", tc.name, got)
				}
			})
		}
	})
}

// Verify retry Enter aborts immediately if external keyboard input arrives or
// a permission dialog appears after the first Enter.
func TestSubmitEnterRetryAbortsOnKeyboardChangeOrDialog(t *testing.T) {
	rule := strings.Repeat("─", 40)
	emptyBox := func(seq uint64) ptyd.Screen {
		return ptyd.Screen{Lines: []string{rule, "❯ ", rule}, CursorX: 2, CursorY: 1, Keyboard: ptyd.KeyboardState{ID: "k1", Seq: seq}}
	}
	draftBox := func(seq uint64) ptyd.Screen {
		return ptyd.Screen{Lines: []string{rule, "❯ hello", rule}, CursorX: 7, CursorY: 1, Keyboard: ptyd.KeyboardState{ID: "k1", Seq: seq}}
	}
	for _, tc := range []struct {
		name       string
		afterEnter func() ptyd.Screen
	}{
		{"keyboard-changed", func() ptyd.Screen { return draftBox(1) }},
		{"permission-dialog", func() ptyd.Screen {
			sc := permissionScreen
			sc.Keyboard = ptyd.KeyboardState{ID: "k1", Seq: 0}
			return sc
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, term := managedInputFixture(t)
			notificationHook(t, m, "UserPromptSubmit", nil)
			notificationHook(t, m, "Stop", nil)
			stubQueueTerminals(t, map[string]ptyd.Info{m.ID: term})

			cur := emptyBox(0)
			oldScreen := resumeScreen
			t.Cleanup(func() { resumeScreen = oldScreen })
			resumeScreen = func(*Server, string) (ptyd.Screen, error) { return cur, nil }

			oldWrite := queueWriteAgentInput
			t.Cleanup(func() { queueWriteAgentInput = oldWrite })
			var writes []string
			queueWriteAgentInput = func(_ *Server, _ context.Context, _ ptyd.Info, data []byte, _ bool, check func() error) error {
				if err := check(); err != nil {
					return markNotSent(err)
				}
				writes = append(writes, string(data))
				if string(data) == "\r" {
					cur = tc.afterEnter()
				} else {
					cur = draftBox(0)
				}
				return nil
			}

			res, err := s.Deliver(m.ID, "hello", DeliverOptions{When: "now", User: true, Submit: true})
			if err != nil || !res.Delivered {
				t.Fatalf("Deliver = %+v, err=%v", res, err)
			}
			want := []string{string(bracketedPaste("hello")), "\r"}
			if !slices.Equal(writes, want) {
				t.Fatalf("writes = %q, want %q (must abort retry on %s)", writes, want, tc.name)
			}
		})
	}
}

// Verify Chat refusals (body.Target != nil) say "消息没有发送" while quick
// commands (body.Target == nil) preserve "常用命令没有发送".
func TestChatInputRefusalUsesMessageWordingNotQuickCommand(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, fastTiming())
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	target := managedOrigin(m)

	rule := strings.Repeat("─", 40)
	draftScreen := ptyd.Screen{Lines: []string{rule, "❯ unsent draft", rule}, CursorX: 14, CursorY: 1}
	showScreen(t, draftScreen)

	// Chat send (target != nil) refused due to unsent draft -> "消息没有发送", NOT "常用命令".
	wChat := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": ps + "next msg" + pe, "submit": true, "guard": true, "target": target,
	}, bearer)
	if wChat.Code != http.StatusConflict {
		t.Fatalf("chat draft refusal = %d %s, want 409", wChat.Code, wChat.Body)
	}
	var chatResp map[string]any
	if err := json.Unmarshal(wChat.Body.Bytes(), &chatResp); err != nil {
		t.Fatal(err)
	}
	msg, _ := chatResp["error"].(string)
	if !strings.Contains(msg, "，消息没有发送；") || strings.Contains(msg, "常用命令") {
		t.Fatalf("chat refusal wording = %q, want 消息没有发送 without 常用命令", msg)
	}

	// Permission dialog on Chat send -> also "消息没有发送", NOT "常用命令".
	showScreen(t, permissionScreen)
	wDialogChat := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": ps + "blocked" + pe, "submit": true, "guard": true, "target": target,
	}, bearer)
	if wDialogChat.Code != http.StatusConflict {
		t.Fatalf("chat dialog refusal = %d %s, want 409", wDialogChat.Code, wDialogChat.Body)
	}
	if strings.Contains(wDialogChat.Body.String(), "常用命令") || !strings.Contains(wDialogChat.Body.String(), "消息没有发送") {
		t.Fatalf("chat dialog wording = %s, want 消息没有发送 without 常用命令", wDialogChat.Body)
	}

	// Quick command (target == nil) on permission dialog -> keeps "常用命令没有发送".
	wQuick := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": ps + "make test" + pe, "submit": true, "guard": true,
	}, bearer)
	if wQuick.Code != http.StatusConflict {
		t.Fatalf("quick command dialog refusal = %d %s, want 409", wQuick.Code, wQuick.Body)
	}
	if !strings.Contains(wQuick.Body.String(), "常用命令没有发送") {
		t.Fatalf("quick command dialog wording = %s, want 常用命令没有发送", wQuick.Body)
	}
}
