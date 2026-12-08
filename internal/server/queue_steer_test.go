package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// FT75-01: 「插话」 (when "steer") pastes and submits into a working Claude
// Code, whose own input queue hands the text to the model after the running
// tool (measured, composer report r6). Anything else — a question waiting on
// the user, an error, the previous message not picked up yet — queues it as
// usual and types nothing. Once the transcript shows the queued command
// reached the model, the queue view marks it seen.
func TestSteerTypesOnlyIntoAWorkingClaude(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook := func(name string, extra map[string]any) {
		m := map[string]any{"hook_event_name": name, "session_id": session}
		for k, v := range extra {
			m[k] = v
		}
		sendHook(t, m)
	}
	steer := func(text string) DeliverResult {
		t.Helper()
		var res DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": text, "submit": true, "source": "composer", "when": "steer"}, &res)
		return res
	}
	refused := func(name, text, want string) {
		t.Helper()
		typed, _ := os.ReadFile(log)
		res := steer(text)
		if res.Delivered || res.Steered || res.Item == nil || !strings.Contains(res.Note, want) {
			t.Fatalf("%s: %+v", name, res)
		}
		stayLog(t, log, string(typed), 100*time.Millisecond)
		e.api(http.MethodDelete, "/api/agents/"+run+"/queue", map[string]any{"ids": queueIDs(t, e, run)}, nil)
	}

	hook("SessionStart", map[string]any{"source": "startup"})
	hook("UserPromptSubmit", nil)
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	res := steer("别动 proto，只改 handler")
	if !res.Delivered || !res.Steered || res.Item == nil || len(res.Queue.Items) != 0 {
		t.Fatalf("steer while working: %+v", res)
	}
	waitLog(t, log, ps+"别动 proto，只改 handler"+pe+"\r")
	if v := getQueue(t, e, run); len(v.Steers) != 1 || v.Steers[0].ID != res.Item.ID || v.Steers[0].Seen {
		t.Fatalf("steer mark: %+v", v.Steers)
	}
	// Consecutive steers while working succeed without the 60s justSubmitted
	// false block when the composer draft is clear.
	res2 := steer("再补一句")
	if !res2.Delivered || !res2.Steered || res2.Item == nil || len(res2.Queue.Items) != 0 {
		t.Fatalf("consecutive steer while working: %+v", res2)
	}
	waitLog(t, log, ps+"别动 proto，只改 handler"+pe+"\r"+ps+"再补一句"+pe+"\r")
	if v := getQueue(t, e, run); len(v.Steers) != 2 || v.Steers[1].ID != res2.Item.ID || v.Steers[1].Seen {
		t.Fatalf("consecutive steer marks: %+v", v.Steers)
	}
	// When ComposerDraft remains non-empty past steerDraftWait, steer falls
	// back cleanly to the Argo queue instead of submitting the user's draft.
	origWait := steerDraftWait
	steerDraftWait = 60 * time.Millisecond
	origScreen := resumeScreen
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{"", "❯ user draft"}, CursorX: 12, CursorY: 1}, nil
	}
	refused("composer draft", "草稿还在", "还没发出")
	resumeScreen = origScreen
	steerDraftWait = origWait

	// The CLI hands it to the model mid-turn (the real attachment shape).
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("../agent/providers/testdata/claude-steer-queued.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	line := strings.ReplaceAll(string(fixture), "STEER-7f3a do not touch proto, only the handler", "别动 proto，只改 handler")
	path := providers.ClaudeRunTranscript(m)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(line)
	f.Close()
	waitQueue(t, e, run, func(v queueView) bool { return len(v.Steers) == 2 && v.Steers[0].Seen && !v.Steers[1].Seen })

	hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "make proto"}})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting })
	refused("waiting", "别动 proto", "等你回答")
	hook("StopFailure", map[string]any{"error": "server_error"})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	refused("error", "别动 proto", "出错")
}

// FT94-01: 插话 into a working Codex is a paste and Enter (measured on
// 0.163: it joins the running turn; `codex queue` waits for its end), not
// the native queue; the rollout's user message marks it seen. A Codex that
// shows approval dialogs (they never reach loomd, and swallow a paste) gets
// the message queued instead.
func TestSteerTypesIntoAWorkingCodex(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name  string
		args  []string
		steer bool
	}{
		{"full permission (loom's launch)", nil, true},
		{"approval dialogs", []string{"--sandbox", "read-only"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startCodexAgentArgs(t, true, tc.args)
			c.working()
			c.waitState("working")
			res := c.post(map[string]any{"text": "测试加到原来的函数里", "submit": true, "source": "composer", "when": "steer"})
			if !tc.steer {
				if res.Steered || !strings.Contains(res.Note, "审批") {
					t.Fatalf("steer into a Codex with approvals: %+v", res)
				}
				return
			}
			if !res.Delivered || !res.Steered {
				t.Fatalf("steer into a working Codex: %+v", res)
			}
			waitLog(t, c.ptyLog, ps+"测试加到原来的函数里"+pe+"\r")
			if n := len(c.nativeCalls()); n != 0 {
				t.Fatalf("steer went through codex queue (%d calls)", n)
			}
			c.record("response_item", map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "测试加到原来的函数里"}}})
			waitQueue(t, c.e, c.run, func(v queueView) bool { return len(v.Steers) == 1 && v.Steers[0].Seen })
		})
	}
}

// Other CLIs have no measured way to take a message mid-turn: 插话 is for
// Claude Code and Codex only.
func TestSteerIsClaudeAndCodexOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	if err := store.Create(model.Manifest{ID: "runx", WorkspaceID: "ws1", Profile: model.Profile{Name: "Fake Gemini", Engine: "gemini"}}); err != nil {
		t.Fatal(err)
	}
	w := e.do(http.MethodPost, "/api/agents/runx/queue", map[string]any{"text": "x", "submit": true, "when": "steer"}, bearer)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Codex") {
		t.Fatalf("steer into Gemini: %d %s", w.Code, w.Body)
	}
}

func TestSteerLazyTranscriptResolutionAndSwitch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, _ := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": session, "source": "startup"})
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })

	q, err := e.s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.queue.release(run, q)
	q.mu.Lock()
	q.doc.Steers = []steerMark{
		{ID: "steer-empty-path", Text: "follow up steer", At: time.Now().UTC(), Engine: "claude", Path: "", Offset: 500},
	}
	if !q.steerPending(time.Now()) {
		q.mu.Unlock()
		t.Fatal("steerPending ignored mark with empty Path")
	}
	q.mu.Unlock()

	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	path := providers.ClaudeRunTranscript(m)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"type":"user","message":{"role":"user","content":"follow up steer"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	terms, err := e.s.agentTerminals()
	if err != nil {
		t.Fatal(err)
	}
	e.s.queue.seeSteers(run, terms)
	v := getQueue(t, e, run)
	if len(v.Steers) != 1 || !v.Steers[0].Seen {
		t.Fatalf("seeSteers did not lazily resolve empty Path and mark seen: %+v", v.Steers)
	}
}
