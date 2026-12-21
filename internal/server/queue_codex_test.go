package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/codexqueue"
	"loom/internal/ptyd"
	"loom/internal/testisolate"
)

// codexAgentScript is the fake Codex CLI: the Agent process (no `queue`
// argument) records everything the PTY receives; `queue --help` reports
// support for the native queue; `queue ...` records one native delivery.
const codexAgentScript = `#!/bin/sh
if [ "$1" = queue ] && [ "$2" = --help ]; then
  if [ "$QUEUE_SUPPORTED" = 0 ]; then
    echo "error: unrecognized subcommand 'queue'" >&2
    exit 2
  fi
  echo "Usage: codex queue [OPTIONS] --thread <THREAD> --message <TEXT>"
  exit 0
fi
if [ "$1" = queue ]; then
  if [ -e "$QUEUE_LOG.fail" ]; then echo "error: queue unavailable" >&2; exit 1; fi
  # clap: a separate value starting with "-" is rejected as an option.
  prev=
  for a in "$@"; do
    case "$prev$a" in --thread-?*|--message-?*) echo "error: unexpected argument '$a' found" >&2; exit 2;; esac
    prev=$a
  done
  for a in "$@"; do printf '%s\036' "$a" >> "$QUEUE_LOG"; done
  printf '\035' >> "$QUEUE_LOG"
  if [ -n "$QUEUE_FAIL" ]; then echo "$QUEUE_FAIL" >&2; exit 1; fi
  exit 0
fi
stty raw -echo 2>/dev/null
exec cat > "$PTY_LOG"
`

type codexAgent struct {
	e          *env
	ws, run    string
	thread     string
	transcript string
	queueLog   string
	ptyLog     string
	step       int
}

// startCodexAgent launches a fake Codex Agent through the test loomd wrapper
// and binds a native thread (rollout transcript). native says whether the fake
// CLI supports `codex queue`.
func startCodexAgent(t *testing.T, native bool, adjust ...func(*Timing)) *codexAgent {
	t.Helper()
	return startCodexAgentArgs(t, native, nil, adjust...)
}

// startCodexAgentArgs is startCodexAgent with profile args (e.g. a sandbox
// choice that keeps Codex's own approval dialogs).
func startCodexAgentArgs(t *testing.T, native bool, args []string, adjust ...func(*Timing)) *codexAgent {
	t.Helper()
	timing := fastTiming()
	for _, f := range adjust {
		f(&timing)
	}
	// The logs' directories exist before the server: cleanups run in
	// reverse, so the server (and its queue loop, which may still start a
	// fake codex that appends to queue.log) stops before they are removed.
	queueLog := filepath.Join(t.TempDir(), "queue.log")
	ptyLog := filepath.Join(t.TempDir(), "pty.log")
	e := newEnvWith(t, timing)
	// The native probe and delivery are bounded child processes; a loaded
	// machine (the whole suite runs in parallel) needs more headroom than
	// the production bounds. Product defaults are unchanged.
	e.s.Native = &CodexDeliverer{Queue: codexqueue.NewWith(codexqueue.Options{
		ProbeTimeout: 30 * time.Second, DeliverTimeout: 30 * time.Second,
	})}
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	t.Setenv("QUEUE_LOG", queueLog)
	if native {
		t.Setenv("QUEUE_SUPPORTED", "1")
	} else {
		t.Setenv("QUEUE_SUPPORTED", "0")
	}
	// ptyd captured its base environment before the test; add the log through
	// the server's per-terminal hook.
	e.s.TerminalEnv = func() []string { return []string{"PTY_LOG=" + ptyLog} }
	write(t, filepath.Join(bin, "fakecodex"), codexAgentScript)
	if err := os.Chmod(filepath.Join(bin, "fakecodex"), 0755); err != nil {
		t.Fatal(err)
	}
	// Keep CLI detection away from the machine's real codex: only the test
	// bin and the system directories are searched.
	t.Setenv("PATH", testisolate.Path(bin))
	profile, _ := json.Marshal(map[string]any{"profiles": []map[string]any{{"name": "Fake Codex", "engine": "codex", "command": "fakecodex", "args": args}}})
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(profile))
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake Codex"}, &term)
	run := term.Agent.Run
	waitFile(t, ptyLog)
	thread := "thread-" + store.UUID()
	transcript := filepath.Join(t.TempDir(), "rollout-"+thread+".jsonl")
	c := &codexAgent{e: e, ws: ws, run: run, thread: thread, transcript: transcript, queueLog: queueLog, ptyLog: ptyLog}
	c.record("session_meta", map[string]any{"id": thread, "cwd": a})
	if err := store.Write(run, "binding.json", providers.Binding{SessionID: thread, Transcript: transcript}); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *codexAgent) record(typ string, payload map[string]any) {
	c.e.t.Helper()
	c.step++
	at := time.Now().Add(time.Duration(c.step) * time.Millisecond).UTC().Format(time.RFC3339Nano)
	line, err := json.Marshal(map[string]any{"timestamp": at, "type": typ, "payload": payload})
	if err != nil {
		c.e.t.Fatal(err)
	}
	f, err := os.OpenFile(c.transcript, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		c.e.t.Fatal(err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		c.e.t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		c.e.t.Fatal(err)
	}
}

func (c *codexAgent) working() {
	c.record("event_msg", map[string]any{"type": "task_started", "turn_id": "t1"})
}

// An unrelated start/end pair does not prove that a queued prompt ran.
func (c *codexAgent) startPrompt(text string) {
	c.working()
	appendQueueTranscript(c.e.t, c.transcript, queuePromptRecords(text, "t1", time.Now()))
}

func (c *codexAgent) done() {
	c.record("event_msg", map[string]any{"type": "task_complete"})
}

func (c *codexAgent) ask() {
	c.record("response_item", map[string]any{
		"type": "function_call", "name": "request_user_input_async", "call_id": "ask-1",
		"arguments": `{"questions":[{"title":"要继续吗？"}]}`,
	})
}

func (c *codexAgent) askSync() {
	c.record("response_item", map[string]any{
		"type": "function_call", "name": "request_user_input", "call_id": "ask-sync-1",
		"arguments": `{"questions":[{"title":"请选择后继续"}]}`,
	})
}

func (c *codexAgent) waitState(want string) {
	c.e.t.Helper()
	waitCard(c.e.t, c.e, c.ws, c.run, func(card agentCard) bool { return string(card.State) == want })
}

func (c *codexAgent) post(body map[string]any) DeliverResult {
	c.e.t.Helper()
	var res DeliverResult
	c.e.api(http.MethodPost, "/api/agents/"+c.run+"/queue", body, &res)
	return res
}

func (c *codexAgent) queue() queueView {
	c.e.t.Helper()
	var v queueView
	c.e.api(http.MethodGet, "/api/agents/"+c.run+"/queue", nil, &v)
	return v
}

// nativeCalls lists the `queue` invocations the fake CLI recorded, one string
// per argument group.
func (c *codexAgent) nativeCalls() []string {
	c.e.t.Helper()
	b, err := os.ReadFile(c.queueLog)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		c.e.t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(b), "\x1d") {
		if line != "" {
			out = append(out, strings.ReplaceAll(line, "\x1e", "\x00"))
		}
	}
	return out
}

func (c *codexAgent) ptyInput() string {
	c.e.t.Helper()
	b, err := os.ReadFile(c.ptyLog)
	if err != nil && !os.IsNotExist(err) {
		c.e.t.Fatal(err)
	}
	return string(b)
}

func (c *codexAgent) waitNative(want string) {
	c.e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, call := range c.nativeCalls() {
			if strings.Contains(call, want) {
				return
			}
		}
		if time.Now().After(deadline) {
			c.e.t.Fatalf("native queue never received %q: %q", want, c.nativeCalls())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A submitted message for Codex goes to the Agent's own queue while it works:
// exactly one native call, and nothing reaches the PTY.
func TestQueueDeliversCodexNativelyWhileWorking(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.working()
	c.waitState("working")

	// A message starting with "-" (BG484-01) must not be taken for a flag.
	const text = "- native please\n- then commit"
	res := c.post(map[string]any{"text": text, "submit": true})
	if res.Delivered || res.Item == nil || !res.Item.nativeAccepted() || res.Item.Text != text || res.Queue.Pending != 0 || res.Queue.NativeHistory != 1 {
		t.Fatalf("working native handoff must retain its body and exact status: %+v", res)
	}
	c.waitNative(text)
	// Several delivery-loop ticks must not repeat the hand-off.
	time.Sleep(150 * time.Millisecond)
	if n := len(c.nativeCalls()); n != 1 {
		t.Fatalf("native calls = %d (%q), want exactly one", n, c.nativeCalls())
	}
	if got := c.ptyInput(); got != "" {
		t.Fatalf("PTY received %q, want nothing", got)
	}
	if v := c.queue(); len(v.Items) != 1 || !v.Items[0].nativeAccepted() || v.Items[0].Text != text || v.Hold != "" {
		t.Fatalf("native handoff disappeared or still looks pending: %+v", v)
	}
	terminal, identity, _ := mobileChatIdentity(t, c)
	var page struct{ Items []providers.ChatItem }
	c.e.api(http.MethodGet, "/api/terminals/"+terminal+"/chat", nil, &page)
	for _, item := range page.Items {
		if item.Role == "user" && item.Text == text {
			t.Fatal("accepted handoff was projected as a fake native chat row")
		}
	}
	if identity.Session != c.thread {
		t.Fatal("status record changed the native chat identity")
	}

	// The native call carries the bound thread and the exact text.
	call := c.nativeCalls()[0]
	for _, want := range []string{"queue\x00--thread=" + c.thread + "\x00--message=" + text} {
		if !strings.Contains(call, want) {
			t.Fatalf("native call %q does not contain %q", call, want)
		}
	}

	// Idle (direct) submission takes the same path.
	c.done()
	c.waitState("done")
	if res := c.post(map[string]any{"text": "idle native", "submit": true}); res.Delivered || res.Item == nil || !res.Item.nativeAccepted() || res.Item.Text != "idle native" || res.Queue.NativeHistory != 2 {
		t.Fatalf("idle submit: %+v", res)
	}
	c.waitNative("idle native")
	if got := c.ptyInput(); got != "" {
		t.Fatalf("PTY received %q, want nothing", got)
	}
}

// An older Codex (no `queue` subcommand) keeps the v1.22 PTY rules: the
// message waits while the Agent works and is pasted once it is done.
func TestQueueFallsBackToPTYForOldCodex(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, false)
	c.working()
	c.waitState("working")

	res := c.post(map[string]any{"text": "legacy please", "submit": true})
	if res.Delivered || res.Item == nil || !strings.Contains(res.Queue.Hold, "工作") {
		t.Fatalf("working with an old Codex: %+v", res)
	}
	time.Sleep(100 * time.Millisecond)
	if calls := c.nativeCalls(); len(calls) != 0 {
		t.Fatalf("native queue called although unsupported: %q", calls)
	}
	if got := c.ptyInput(); got != "" {
		t.Fatalf("PTY written while working: %q", got)
	}

	c.done()
	c.waitState("done")
	want := pasteStart + "legacy please" + pasteEnd + "\r"
	deadline := time.Now().Add(10 * time.Second)
	for c.ptyInput() != want {
		if time.Now().After(deadline) {
			t.Fatalf("PTY input %q, want %q", c.ptyInput(), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if v := c.queue(); len(v.Items) != 0 {
		t.Fatalf("queue not empty after fallback: %+v", v)
	}
}

// A non-Chat source keeps the original rule: while Codex waits even on an
// async question, neither the native queue nor the PTY may receive it.
func TestQueueDoesNotAnswerWaitingCodex(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.working()
	c.ask()
	c.waitState("waiting")

	res := c.post(map[string]any{"text": "while waiting", "submit": true})
	if res.Delivered || res.Item == nil || !strings.Contains(res.Queue.Hold, "等你回答") {
		t.Fatalf("auto while waiting: %+v", res)
	}
	time.Sleep(150 * time.Millisecond)
	if calls := c.nativeCalls(); len(calls) != 0 {
		t.Fatalf("native queue received a message while waiting: %q", calls)
	}
	if got := c.ptyInput(); got != "" {
		t.Fatalf("PTY received %q while waiting", got)
	}
	if v := c.queue(); len(v.Items) != 1 {
		t.Fatalf("queued message lost: %+v", v)
	}
}

// A synchronous question also holds user Chat. Its tool result is the user's
// answer: the same turn works again and releases the queue head natively.
func TestQueueReleasesAfterSynchronousCodexAnswer(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.working()
	c.askSync()
	c.waitState("waiting")

	res := c.post(map[string]any{"text": "while waiting", "submit": true, "source": "chat"})
	if res.Delivered || res.Item == nil || !strings.Contains(res.Queue.Hold, "等你回答") {
		t.Fatalf("auto while waiting: %+v", res)
	}
	time.Sleep(150 * time.Millisecond)
	if calls := c.nativeCalls(); len(calls) != 0 {
		t.Fatalf("native queue received a message while waiting: %q", calls)
	}
	if got := c.ptyInput(); got != "" {
		t.Fatalf("PTY received %q while waiting", got)
	}
	if v := c.queue(); len(v.Items) != 1 {
		t.Fatalf("queued message lost: %+v", v)
	}

	c.record("response_item", map[string]any{
		"type": "function_call_output", "call_id": "ask-sync-1", "output": `{"answer":"继续"}`,
	})
	c.waitState("working")
	c.waitNative("while waiting")
	if got := c.ptyInput(); got != "" {
		t.Fatalf("PTY received %q after the answer", got)
	}
	if v := c.queue(); v.Pending != 0 || v.NativeHistory != 1 {
		t.Fatalf("answered question did not release the queue: %+v", v)
	}
}

// request_user_input_async opens no modal dialog (FT104-03), so an ordinary
// Chat message must not be held behind it as though it were a synchronous
// choice. Codex's own queue accepts the exact text, nothing reaches the PTY,
// and accepted handoffs do not block the next message or the next turn.
func TestQueueDeliversOrdinaryChatDuringCodexAsyncQuestion(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.working()
	c.ask()
	c.waitState("waiting")
	stubScreen(t, ptyd.Screen{}, errors.New("synthetic unrecognised composer"))

	for _, text := range []string{"先别改测试", "再补充一条普通消息"} {
		res := c.post(map[string]any{"text": text, "submit": true, "source": "chat", "when": "auto"})
		if res.Delivered || res.Item == nil || !res.Item.nativeAccepted() || res.Item.Text != text || res.Queue.Pending != 0 {
			t.Fatalf("async question held ordinary chat %q: %+v", text, res)
		}
		c.waitNative(text)
	}
	if got := c.ptyInput(); got != "" {
		t.Fatalf("ordinary chat became terminal input during an async question: %q", got)
	}

	// A native question-panel answer clears the ask while this turn continues.
	c.record("response_item", map[string]any{"type": "message", "role": "user", "content": []any{
		map[string]any{"type": "input_text", "text": "<send_user_message_question_reply>synthetic answer</send_user_message_question_reply>"},
	}})
	c.waitState("working")
	c.done()
	c.waitState("done")
	res := c.post(map[string]any{"text": "下一回合", "submit": true, "source": "chat"})
	if res.Item == nil || !res.Item.nativeAccepted() || res.Queue.Pending != 0 {
		t.Fatalf("next turn after the async answer: %+v", res)
	}
	c.waitNative("下一回合")
	if calls := c.nativeCalls(); len(calls) != 3 {
		t.Fatalf("native calls = %q, want exactly three", calls)
	}
	if got := c.ptyInput(); got != "" {
		t.Fatalf("PTY received %q", got)
	}
}

// Even a recognised empty Codex composer does not switch ordinary Chat auto
// to steer. The CLI owns delivery timing; explicit queue remains in Argo.
func TestQueueUsesNativeForChatDuringRunningCodexAsyncQuestion(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.working()
	c.ask()
	c.waitState("waiting")
	stubScreen(t, ptyd.Screen{
		Lines:   []string{"• Working (esc to interrupt)", "› ", "  ? for shortcuts"},
		CursorX: 2, CursorY: 1,
	}, nil)

	res := c.post(map[string]any{"text": "先补充约束", "submit": true, "source": "chat", "when": "auto"})
	if res.Delivered || res.Steered || res.Item == nil || !res.Item.nativeAccepted() || res.Queue.Pending != 0 {
		t.Fatalf("async chat must use native queue: %+v", res)
	}
	c.waitNative("先补充约束")
	if got := c.ptyInput(); got != "" {
		t.Fatalf("ordinary async chat wrote PTY: %q", got)
	}

	queued := c.post(map[string]any{"text": "显式排队", "submit": true, "source": "chat", "when": "queue"})
	if queued.Delivered || queued.Steered || queued.Item == nil || queued.Queue.Pending != 1 {
		t.Fatalf("explicit queue during async question: %+v", queued)
	}
	time.Sleep(150 * time.Millisecond)
	if got := c.ptyInput(); got != "" {
		t.Fatalf("explicit queue wrote PTY: %q", got)
	}
	if calls := c.nativeCalls(); len(calls) != 1 {
		t.Fatalf("explicit queue was handed off: %q", calls)
	}
}

// Seeing only the first of two native user records must not release a later
// message to the PTY. If that record settles the old question, a fresh async
// question re-establishes the exact waiting state before the third send.
func TestQueueAsyncChatKeepsNativeOrderAfterFirstUserTurn(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.working()
	c.ask()
	c.waitState("waiting")
	post := func(text string) DeliverResult {
		return c.post(map[string]any{"text": text, "submit": true, "source": "chat", "when": "auto"})
	}

	stubScreen(t, ptyd.Screen{}, errors.New("unknown"))
	one := post("one")
	if one.Item == nil || !one.Item.nativeAccepted() {
		t.Fatalf("first native handoff: %+v", one)
	}
	stubScreen(t, ptyd.Screen{Lines: []string{"• Working (esc to interrupt)", "› ", "  ? for shortcuts"}, CursorX: 2, CursorY: 1}, nil)
	two := post("two")
	if two.Steered || two.Item == nil || !two.Item.nativeAccepted() || len(c.nativeCalls()) != 2 || c.ptyInput() != "" {
		t.Fatalf("second message overtook first: steered=%v, PTY=%q, native=%v", two.Steered, c.ptyInput(), c.nativeCalls())
	}

	// Only the first queued text has a native user record. Complete that turn,
	// then open a fresh async question to prove the third send in Waiting.
	c.record("response_item", map[string]any{"type": "message", "id": "user-one", "role": "user", "content": []any{
		map[string]any{"type": "input_text", "text": "one"},
	}})
	c.done()
	c.working()
	c.ask()
	c.waitState("waiting")
	three := post("three")
	if three.Delivered || three.Steered || three.Item == nil || !three.Item.nativeAccepted() {
		t.Fatalf("third message left native queue: %+v", three)
	}
	c.waitNative("three")
	calls := c.nativeCalls()
	if len(calls) != 3 {
		t.Fatalf("native calls = %q, want one/two/three", calls)
	}
	for i, want := range []string{"one", "two", "three"} {
		if !strings.Contains(calls[i], "--message="+want) {
			t.Fatalf("native order = %q, want %q at %d", calls, want, i)
		}
	}
	if got := c.ptyInput(); got != "" {
		t.Fatalf("native order regression wrote PTY: %q", got)
	}
}

// The private native async marker survives task_complete even though the
// public ask.Async becomes false. An ordinary Chat can still be handed to
// Codex's native queue, without a PTY write or an invented question answer.
func TestQueueChatAfterUnansweredCodexAsyncTurnEnded(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.working()
	c.ask()
	c.waitState("waiting")
	c.done()
	card := waitCard(t, c.e, c.ws, c.run, func(card agentCard) bool { return card.Ask != nil && !card.Ask.Async })
	if card.State != "waiting" {
		t.Fatalf("unanswered async question after turn: %+v", card)
	}
	res := c.post(map[string]any{"text": "结束后再补充", "submit": true, "source": "chat", "when": "auto"})
	if res.Delivered || res.Steered || res.Item == nil || !res.Item.nativeAccepted() || res.Queue.Pending != 0 {
		t.Fatalf("ended async chat handoff: %+v", res)
	}
	c.waitNative("结束后再补充")
	if got := c.ptyInput(); got != "" {
		t.Fatalf("ended async question received PTY input: %q", got)
	}
}

// Ordinary async Chat never depends on composer recognition or approval-mode
// steer safety. Native support accepts it; otherwise Argo holds it without PTY.
func TestQueueAsyncChatNativeFallbackNeverWritesPTY(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name     string
		args     []string
		native   bool
		screen   ptyd.Screen
		err      error
		accepted bool
	}{
		{name: "approval mode", args: []string{"--sandbox", "read-only"}, native: true,
			screen: ptyd.Screen{Lines: []string{"• Working (esc to interrupt)", "› ", "  ? for shortcuts"}, CursorX: 2, CursorY: 1}, accepted: true},
		{name: "unrecognised with native", native: true, err: errors.New("synthetic unreadable screen"), accepted: true},
		{name: "unrecognised without native", native: false, err: errors.New("synthetic unreadable screen")},
		{name: "clear composer without native", native: false,
			screen: ptyd.Screen{Lines: []string{"• Working (esc to interrupt)", "› ", "  ? for shortcuts"}, CursorX: 2, CursorY: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startCodexAgentArgs(t, tc.native, tc.args)
			c.working()
			c.ask()
			c.waitState("waiting")
			stubScreen(t, tc.screen, tc.err)
			res := c.post(map[string]any{"text": "不能冒险写终端", "submit": true, "source": "chat", "when": "auto"})
			if res.Delivered || res.Steered || res.Item == nil {
				t.Fatalf("async native-only result: %+v", res)
			}
			if tc.accepted && (!res.Item.nativeAccepted() || res.Queue.Pending != 0) {
				t.Fatalf("native handoff: %+v", res)
			}
			if !tc.accepted && (res.Item.Native != nil || res.Queue.Pending != 1) {
				t.Fatalf("unavailable native fallback: %+v", res)
			}
			time.Sleep(100 * time.Millisecond)
			if got := c.ptyInput(); got != "" {
				t.Fatalf("native-only fallback wrote PTY: %q", got)
			}
			if calls := c.nativeCalls(); tc.accepted && len(calls) != 1 || !tc.accepted && len(calls) != 0 {
				t.Fatalf("native calls = %q, accepted=%v", calls, tc.accepted)
			}
		})
	}
}

// User=false is not ChatUI even when its source string is chat. It stays at
// the queue head, and a later real Chat may not jump it to the native queue.
// Slash input likewise retains the original waiting and native-command rules.
func TestQueueAsyncChatExceptionExcludesAutomaticAndSlash(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("automatic and queue order", func(t *testing.T) {
		c := startCodexAgent(t, true)
		c.working()
		c.ask()
		c.waitState("waiting")
		stubScreen(t, ptyd.Screen{Lines: []string{"• Working (esc to interrupt)", "› ", "  ? for shortcuts"}, CursorX: 2, CursorY: 1}, nil)
		automatic, err := c.e.s.Deliver(c.run, "automatic chat source", DeliverOptions{Submit: true, Source: "chat", When: "auto", User: false})
		if err != nil || automatic.Item == nil || automatic.Queue.Pending != 1 {
			t.Fatalf("automatic source: %+v %v", automatic, err)
		}
		chat := c.post(map[string]any{"text": "real user chat", "submit": true, "source": "chat", "when": "auto"})
		if chat.Delivered || chat.Steered || chat.Item == nil || chat.Queue.Pending != 2 {
			t.Fatalf("chat jumped existing queue: %+v", chat)
		}
		if got := c.ptyInput(); got != "" || len(c.nativeCalls()) != 0 {
			t.Fatalf("blocked sources were sent: PTY=%q native=%q", got, c.nativeCalls())
		}
	})
	t.Run("slash", func(t *testing.T) {
		c := startCodexAgent(t, true)
		c.working()
		c.ask()
		c.waitState("waiting")
		stubScreen(t, ptyd.Screen{Lines: []string{"• Working (esc to interrupt)", "› ", "  ? for shortcuts"}, CursorX: 2, CursorY: 1}, nil)
		res := c.post(map[string]any{"text": "/compact", "submit": true, "source": "chat", "when": "auto"})
		if res.Delivered || res.Steered || res.Item == nil || res.Item.Native != nil || res.Queue.Pending != 1 {
			t.Fatalf("slash during async question: %+v", res)
		}
		if got := c.ptyInput(); got != "" || len(c.nativeCalls()) != 0 {
			t.Fatalf("slash was sent: PTY=%q native=%q", got, c.nativeCalls())
		}
	})
}

// Submit=false means "leave it in the composer": it is never sent natively;
// it is pasted without Enter right away, even while the Agent works (AG-11).
func TestQueueKeepsCodexPasteEditable(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.working()
	c.waitState("working")

	// AG-11: a paste without Enter goes into the CLI's input box at once,
	// also while it works — never to Codex's own queue, which would send it.
	res := c.post(map[string]any{"text": "@src/main.go ", "source": "reference"})
	if !res.Delivered {
		t.Fatalf("paste while working: %+v", res)
	}
	want := pasteStart + "@src/main.go " + pasteEnd
	deadline := time.Now().Add(10 * time.Second)
	for c.ptyInput() != want {
		if time.Now().After(deadline) {
			t.Fatalf("PTY input %q, want %q", c.ptyInput(), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if calls := c.nativeCalls(); len(calls) != 0 {
		t.Fatalf("a paste without Enter reached the native queue: %q", calls)
	}
}

// 「立即发送」/flush and when=now use the native queue too, in order, without
// touching the PTY. The queue starts on an older fake to stay queued, then the
// executable is made to support `queue` before the explicit sends.
func TestQueueExplicitSendUsesCodexNative(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, false, func(tm *Timing) { tm.QueueEvery = time.Hour }) // explicit sends only; no loop interference
	c.working()
	c.waitState("working")

	r1 := c.post(map[string]any{"text": "one", "submit": true, "when": "queue"})
	r2 := c.post(map[string]any{"text": "two", "submit": true, "when": "queue"})
	if r1.Item == nil || r2.Item == nil || r1.Delivered || r2.Delivered {
		t.Fatalf("queueing on the old fake: %+v %+v", r1, r2)
	}

	// Make the same executable support `queue`: the fake reads the toggle at
	// probe time, and a new mtime invalidates the cached unsupported probe.
	t.Setenv("QUEUE_SUPPORTED", "1")
	if err := os.Chtimes(filepath.Join(filepath.Dir(c.e.s.Exe), "fakecodex"), time.Now(), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	var res DeliverResult
	c.e.api(http.MethodPost, "/api/agents/"+c.run+"/queue/"+r1.Item.ID+"/send", nil, &res)
	if res.Delivered || len(res.Queue.Items) != 2 || !res.Queue.Items[0].nativeAccepted() || res.Queue.Items[1].ID != r2.Item.ID || res.Queue.Pending != 1 {
		t.Fatalf("send one: %+v", res)
	}
	c.waitNative("one")
	c.e.api(http.MethodPost, "/api/agents/"+c.run+"/queue/flush", nil, &res)
	if res.Delivered || len(res.Queue.Items) != 2 || res.Queue.Pending != 0 || res.Queue.NativeHistory != 2 {
		t.Fatalf("flush: %+v", res)
	}
	c.waitNative("two")
	calls := c.nativeCalls()
	if len(calls) != 2 || !strings.Contains(calls[0], "one") || !strings.Contains(calls[1], "two") {
		t.Fatalf("native calls: %q", calls)
	}
	if res := c.post(map[string]any{"text": "right now", "submit": true, "when": "now"}); res.Delivered || res.Item == nil || !res.Item.nativeAccepted() {
		t.Fatalf("when=now: %+v", res)
	}
	c.waitNative("right now")
	if got := c.ptyInput(); got != "" {
		t.Fatalf("PTY received %q, want nothing", got)
	}
}

// A failed resume acknowledgement remains unknown, consumes no new attempt,
// and cannot be retried by the automatic continuation loop.
func TestResumeWhoseNativeCallFailsRetainsUnknown(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
	stubScreen(t, ptyd.Screen{Lines: []string{"", "› "}, CursorX: 2, CursorY: 1}, nil)
	c.working()
	c.done()
	c.waitState("done")
	t.Setenv("QUEUE_FAIL", "synthetic lost acknowledgement")
	const sentence = "synthetic automatic continuation"
	for i := 0; i < 2; i++ {
		advanceAutoResume(t, c.e.s.agents, c.run, time.Now().Add(-autoResumeCooldown-time.Second))
		r := c.e.s.continues.sendContinue(c.run, teamView{}, sentence)
		if r.Sent || i == 0 && r.Reason != "failed" || i == 1 && r.Reason != "queued" {
			t.Fatalf("attempt %d: %+v", i, r)
		}
	}
	if q := c.queue(); len(q.Items) != 1 || q.Items[0].Native == nil || q.Items[0].Native.State != nativeUnknown {
		t.Fatalf("unknown resume was discarded: %+v", q)
	}
	t.Setenv("QUEUE_FAIL", "")
	advanceAutoResume(t, c.e.s.agents, c.run, time.Now().Add(-autoResumeCooldown-time.Second))
	if r := c.e.s.continues.sendContinue(c.run, teamView{}, sentence); r.Sent || r.Reason != "queued" {
		t.Fatalf("unknown resume was retried: %+v", r)
	}
	if calls := c.nativeCalls(); len(calls) != 1 || c.ptyInput() != "" {
		t.Fatalf("native calls: %q", calls)
	}
}

// A failed acknowledgement can follow acceptance: retain the unknown result
// without submitting it again, including through the explicit PTY route.
func TestCodexNativeFailureHoldsUnknownAndShowsTheError(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	t.Setenv("QUEUE_FAIL", "thread not loaded")
	c.working()
	c.waitState("working")
	first := c.post(map[string]any{"text": "第一条", "submit": true})
	if first.Delivered || first.Item == nil {
		t.Fatalf("failed hand-off: %+v", first)
	}
	c.post(map[string]any{"text": "先停一下", "submit": true})
	// Cross the previous retry deadline.
	time.Sleep(1600 * time.Millisecond)
	if n := len(c.nativeCalls()); n != 1 {
		t.Fatalf("native attempts in 1.6 s = %d, want exactly one", n)
	}
	v := c.queue()
	if len(v.Items) != 2 || v.Items[0].Text != "第一条" || !strings.Contains(v.Hold, "投递结果未知") || !strings.Contains(v.Hold, "thread not loaded") {
		t.Fatalf("queue after failures: %+v", v)
	}
	// A released daemon ignores deliveryUnknown. Keep even an originally
	// unconstrained unknown item out of its ordinary queue through downgrade.
	dir, err := store.Dir(c.run)
	if err != nil {
		t.Fatal(err)
	}
	var legacy queueDoc
	raw, err := os.ReadFile(filepath.Join(dir, queueFileName))
	if err != nil || json.Unmarshal(raw, &legacy) != nil {
		t.Fatalf("ordinary queue: %q %v", raw, err)
	}
	if indexOf(legacy.Items, first.Item.ID) >= 0 {
		t.Fatal("old daemon could replay the uncertain instruction")
	}
	q, err := c.e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.loaded = false
	q.mu.Unlock()
	c.e.s.queue.release(c.run, q)
	v = c.queue()
	if len(v.Items) != 2 || v.Items[0].DeliveryUnknown == "" || v.Items[0].Target == nil || v.Items[0].Native == nil || v.Items[0].Native.State != nativeUnknown {
		t.Fatalf("reload lost the original identity or unknown outcome: %+v", v)
	}
	if w := c.e.do(http.MethodPost, "/api/agents/"+c.run+"/queue/"+first.Item.ID+"/send", nil, bearer); w.Code != http.StatusConflict {
		t.Fatalf("send now after an unknown native result: %d %s", w.Code, w.Body)
	}
	if input := c.ptyInput(); input != "" {
		t.Fatalf("unknown native input was pasted again: %q", input)
	}
}

// BG4-01: a message too long for one `--message` argument goes to the PTY
// instead of failing E2BIG at the head of the queue.
func TestCodexLongMessageGoesToThePTY(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.done()
	c.waitState("done")
	long := strings.Repeat("审阅意见 ", 150<<10/13)
	if res := c.post(map[string]any{"text": long, "submit": true}); !res.Delivered {
		t.Fatalf("long message: %+v", res)
	}
	waitLog(t, c.ptyLog, ps+long+pe+"\r")
	if n := len(c.nativeCalls()); n != 0 {
		t.Fatalf("codex queue ran %d times for a 150 KB message", n)
	}
}

// BG29-01, measured on Codex 0.163 (composer report r4): with approvals on, a
// paste lands on Codex's approval dialog and is lost — the dialog swallows it
// and the input box stays empty — while loom never sees that dialog. So a
// paste without Enter is not written while such a Codex works; it waits in the
// queue (and says so) and goes in once the turn is done.
func TestCodexWithApprovalsQueuesPastesWhileWorking(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgentArgs(t, true, []string{"--sandbox", "read-only"})
	c.working()
	c.waitState("working")
	res := c.post(map[string]any{"text": "@src/main.go ", "source": "reference"})
	if res.Delivered || res.Item == nil || res.Queue.Hold == "" {
		t.Fatalf("paste while an approval may be open: %+v", res)
	}
	time.Sleep(150 * time.Millisecond)
	if got := c.ptyInput(); got != "" {
		t.Fatalf("PTY received %q while working", got)
	}
	c.done()
	c.waitState("done")
	waitLog(t, c.ptyLog, pasteStart+"@src/main.go "+pasteEnd)
}

// dialogsVisible per CLI and launch: only runs whose dialogs reach loom as a
// waiting state take a paste while they work.
func TestDialogsVisible(t *testing.T) {
	if isolate(t) {
		return
	}
	newEnv(t)
	for _, tc := range []struct {
		engine string
		args   []string
		want   bool
	}{
		{"claude", nil, true},
		{"claude", []string{"--permission-mode", "default"}, true}, // its prompts come through hooks
		{"codex", nil, true}, // loom's full-permission launch
		{"codex", []string{"--dangerously-bypass-approvals-and-sandbox"}, true},
		{"codex", []string{"--sandbox", "read-only"}, false},
		{"codex", []string{"-a", "on-request"}, false},
		{"codex", []string{"-c", "approval_policy=on-request"}, false},
		{"gemini", nil, false},
	} {
		id := store.NewID()
		if err := store.Create(model.Manifest{ID: id, CWD: t.TempDir(), Profile: model.Profile{Engine: tc.engine, Args: tc.args}}); err != nil {
			t.Fatal(err)
		}
		if got := dialogsVisible(id); got != tc.want {
			t.Errorf("%s %v: %v", tc.engine, tc.args, got)
		}
	}
	if dialogsVisible("no-such-run") {
		t.Error("an unreadable run takes pastes")
	}
}

// FT118-02: a Codex built-in command never goes through `codex queue`, which
// hands it to the model as text (measured, composer report r10). While the
// Agent works it waits in the queue; idle, it is pasted and submitted.
func TestCodexSlashCommandGoesToTheTUI(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.working()
	c.waitState("working")
	if res := c.post(map[string]any{"text": "/compact", "submit": true}); res.Delivered || res.Item == nil {
		t.Fatalf("/compact while working: %+v", res)
	}
	c.done()
	c.waitState("done")
	waitLog(t, c.ptyLog, ps+"/compact"+pe+"\r")
	if n := len(c.nativeCalls()); n != 0 {
		t.Fatalf("codex queue ran %d times for /compact: %q", n, c.nativeCalls())
	}
}

// FT7-02 / BG282-01: 「现在压缩」 posts /compact to an idle Codex whose native
// queue is on (a plain message goes through it): Deliver's direct path
// pastes it into the TUI at once and never runs `codex queue`.
func TestCodexCompactWhileIdleGoesToTheTUI(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.waitState("done")
	if res := c.post(map[string]any{"text": "fix the test", "submit": true}); res.Delivered || res.Item == nil || !res.Item.nativeAccepted() {
		t.Fatalf("plain message: %+v", res)
	}
	c.waitNative("fix the test")
	c.startPrompt("fix the test")
	c.waitState("working")
	c.record("event_msg", map[string]any{"type": "task_complete", "turn_id": "t1"})
	c.waitState("done")
	res := c.post(map[string]any{"text": "/compact", "submit": true, "source": "compact"})
	if !res.Delivered || res.Item != nil {
		t.Fatalf("/compact while idle: %+v", res)
	}
	waitLog(t, c.ptyLog, ps+"/compact"+pe+"\r")
	if calls := c.nativeCalls(); len(calls) != 1 {
		t.Fatalf("codex queue calls %q, want only the plain message", calls)
	}
}

// BG244-01: the rename's "/rename <title>" to a Codex with the native queue
// goes to the TUI, never through `codex queue` (which would hand the model
// the text, measured r10): queued while it works, pasted once it is done.
func TestCodexRenameGoesToTheTUI(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.working()
	c.waitState("working")
	var res map[string]any
	c.e.api(http.MethodPut, "/api/agents/"+c.run, map[string]any{"title": "登录超时修复", "native": true}, &res)
	if res["native"] != "已排队，Agent 空闲后发给 CLI" {
		t.Fatalf("rename while working: %v", res)
	}
	c.done()
	c.waitState("done")
	waitLog(t, c.ptyLog, ps+"/rename 登录超时修复"+pe+"\r")
	if n := len(c.nativeCalls()); n != 0 {
		t.Fatalf("codex queue ran %d times for /rename: %q", n, c.nativeCalls())
	}
}

func TestQueueCodexApprovalModePasteAttachmentUsesScreenEvidence(t *testing.T) {
	if isolate(t) {
		return
	}
	// Start Codex with default approval mode (!dialogsVisible).
	c := startCodexAgentArgs(t, true, []string{"--sandbox", "read-only"})
	c.working()
	c.waitState("working")

	// When screen shows Codex input box with cursor inside, paste-image delivers directly.
	stubScreen(t, ptyd.Screen{
		Lines:   []string{"• Working (esc to interrupt)", "› draft", "gpt-5.4 high · 95% left · ~/repo"},
		CursorX: 7, CursorY: 1,
	}, nil)
	const img1 = "/tmp/uploads/codex-open-box.png "
	res := c.post(map[string]any{"text": img1, "submit": false, "source": "paste-image", "when": "auto"})
	if !res.Delivered {
		t.Fatalf("paste-image with open Codex input box should deliver directly: %+v", res)
	}
	waitLog(t, c.ptyLog, ps+img1+pe)

	// When screen is unreadable or shows an approval dialog, paste-image must fail closed and queue.
	stubScreen(t, ptyd.Screen{}, errors.New("screen unavailable"))
	const img2 = "/tmp/uploads/codex-unreadable.png "
	res = c.post(map[string]any{"text": img2, "submit": false, "source": "paste-image", "when": "auto"})
	if res.Delivered || res.Item == nil {
		t.Fatalf("paste-image with unreadable Codex screen should queue: %+v", res)
	}
}

// Boundary A: during an unanswered Codex request_user_input_async question, a
// message scheduled far in the future must not block an immediate ordinary Chat
// Enter from handing off to Codex's native queue; an already-due scheduled item
// must still promote ahead of the new Chat message to preserve strict FIFO order.
func TestQueueAsyncChatFutureAndDueScheduled(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("future scheduled does not block immediate chat", func(t *testing.T) {
		c := startCodexAgent(t, true)
		c.working()
		c.ask()
		c.waitState("waiting")

		futureAt := time.Now().Add(24 * time.Hour).UTC()
		sched := c.post(map[string]any{
			"text":      "synthetic future task",
			"submit":    true,
			"source":    "chat",
			"notBefore": futureAt.Format(time.RFC3339Nano),
		})
		if sched.Delivered || sched.Item == nil || len(sched.Queue.Later) != 1 || len(sched.Queue.Items) != 0 {
			t.Fatalf("schedule 24h ahead: %+v", sched)
		}

		chat := c.post(map[string]any{
			"text":   "synthetic immediate chat",
			"submit": true,
			"source": "chat",
			"when":   "auto",
		})
		if chat.Delivered || chat.Steered || chat.Item == nil || !chat.Item.nativeAccepted() || pendingCount(chat.Queue.Items) != 0 || len(chat.Queue.Later) != 1 {
			t.Fatalf("future scheduled message blocked immediate async chat: %+v", chat)
		}
		c.waitNative("synthetic immediate chat")
		time.Sleep(100 * time.Millisecond)
		if calls := c.nativeCalls(); len(calls) != 1 {
			t.Fatalf("native calls = %q, want only immediate chat", calls)
		}
		if got := c.ptyInput(); got != "" {
			t.Fatalf("PTY received %q, want nothing", got)
		}
	})

	t.Run("already due scheduled prevents jumping ahead", func(t *testing.T) {
		c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
		c.working()
		c.ask()
		c.waitState("waiting")

		dueItem := queueItem{
			ID:        "due-sched-fifo",
			Text:      "synthetic already due task",
			Submit:    true,
			Source:    "composer",
			Created:   time.Now().Add(-2 * time.Minute).UTC(),
			NotBefore: time.Now().Add(-time.Minute).UTC(),
		}
		q, err := c.e.s.queue.get(c.run)
		if err != nil {
			t.Fatal(err)
		}
		q.mu.Lock()
		q.later = []queueItem{dueItem}
		if err := q.saveLater(c.run); err != nil {
			q.mu.Unlock()
			t.Fatal(err)
		}
		q.mu.Unlock()
		c.e.s.queue.release(c.run, q)

		chat := c.post(map[string]any{
			"text":   "synthetic chat after due",
			"submit": true,
			"source": "chat",
			"when":   "auto",
		})
		if chat.Delivered || chat.Steered || chat.Item == nil || chat.Item.Native != nil {
			t.Fatalf("chat jumped ahead of already-due scheduled item: %+v", chat)
		}
		if len(chat.Queue.Later) != 0 || len(chat.Queue.Items) != 2 || chat.Queue.Items[0].ID != dueItem.ID || chat.Queue.Items[1].ID != chat.Item.ID {
			t.Fatalf("FIFO order violated: items=%+v later=%+v", chat.Queue.Items, chat.Queue.Later)
		}
		if calls := c.nativeCalls(); len(calls) != 0 || c.ptyInput() != "" {
			t.Fatalf("delivered while waiting behind due item: native=%q pty=%q", calls, c.ptyInput())
		}

		// Once the async question is answered, both deliver natively in exact FIFO order.
		c.record("response_item", map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "<send_user_message_question_reply>synthetic answer</send_user_message_question_reply>"},
		}})
		c.waitState("working")
		c.e.s.queue.deliverAll()
		c.waitNative("synthetic chat after due")
		calls := c.nativeCalls()
		if len(calls) != 2 || !strings.Contains(calls[0], dueItem.Text) || !strings.Contains(calls[1], "synthetic chat after due") {
			t.Fatalf("native delivery order = %q, want due item before chat", calls)
		}
		if got := c.ptyInput(); got != "" {
			t.Fatalf("PTY received %q, want nothing", got)
		}
	})
}
