package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// stubScreen replaces the terminal screen the automatic resume inspects.
func stubScreen(t *testing.T, screen ptyd.Screen, err error) {
	t.Helper()
	old := resumeScreen
	t.Cleanup(func() { resumeScreen = old })
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return screen, err }
}

var idleScreen = ptyd.Screen{Lines: []string{"", "❯ "}, CursorX: 2, CursorY: 1}

// advanceAutoResume moves the run's persisted automatic-claim clock into the
// past, so a test can exercise a cooldown expiry without sleeping 60 seconds.
func advanceAutoResume(t *testing.T, h *agentHub, run string, at time.Time) {
	t.Helper()
	e, err := h.entry(run)
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.marks.AutoResumeAt = at.UTC()
	err = e.saveMarks()
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
}

// agentInputLog waits until the fake CLI has logged want lines, then returns
// all of them without the bracketed-paste markers Deliver wraps them in. The
// fake CLI logs one line per 「续跑」 it reads from the PTY.
func agentInputLog(t *testing.T, path string, want int) []string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil {
			lines := strings.Split(strings.TrimSpace(strings.NewReplacer(pasteStart, "", pasteEnd, "").Replace(string(b))), "\n")
			if len(lines) == 1 && lines[0] == "" {
				lines = nil
			}
			if len(lines) >= want {
				return lines
			}
		}
		if time.Now().After(deadline) {
			got, _ := os.ReadFile(path)
			t.Fatalf("agent input: want %d lines, got %q", want, got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDecideResumeConsumesOnceAndCoolsAutomaticClaimsPerRun(t *testing.T) {
	t.Parallel()
	if autoResumeCooldown != time.Minute {
		t.Fatalf("automatic cooldown = %s, want the 60s contract", autoResumeCooldown)
	}
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	if d := decideResume(nil, true, false, time.Time{}, 0, time.Time{}, "e1", now, true); !d.send {
		t.Fatal("the first error was not claimed")
	}
	sent := &resumeMark{Error: "e1", Sent: true}
	if d := decideResume(sent, true, false, time.Time{}, 0, now, "e1", now.Add(time.Hour), true); d.send || d.reason != "duplicate" {
		t.Fatalf("the same error was claimed twice: %+v", d)
	}
	if d := decideResume(sent, true, false, time.Time{}, 0, now, "e1", now.Add(time.Hour), false); d.send || d.reason != "duplicate" {
		t.Fatalf("a manual click wrote the same error twice: %+v", d)
	}
	// The automatic cooldown is per run, not per error: a new StopFailure
	// identity within 60 seconds of the last automatic claim waits.
	if d := decideResume(sent, true, false, time.Time{}, 0, now, "e2", now.Add(time.Second), true); d.send || d.reason != "cooldown" || d.retryAfter != 59*time.Second {
		t.Fatalf("a new error bypassed the run cooldown: %+v", d)
	}
	if d := decideResume(sent, true, false, time.Time{}, 0, now, "e2", now.Add(autoResumeCooldown), true); !d.send {
		t.Fatal("a new error was not claimable after the cooldown")
	}
	if d := decideResume(sent, true, false, time.Time{}, 0, now, "e2", now.Add(time.Second), false); !d.send {
		t.Fatal("a manual click was blocked by the automatic cooldown")
	}
	// A failed write leaves the error unconsumed; the automatic retry waits
	// for the cooldown, while a manual click may retry at once.
	failed := &resumeMark{Error: "e1", Sent: false}
	if d := decideResume(failed, true, false, time.Time{}, 0, now, "e1", now.Add(time.Second), true); d.send || d.reason != "cooldown" {
		t.Fatalf("a failed automatic retry ignored the cooldown: %+v", d)
	}
	if d := decideResume(failed, true, false, time.Time{}, 0, now, "e1", now.Add(time.Second), false); !d.send {
		t.Fatal("a manual retry was blocked by the automatic cooldown")
	}
	if d := decideResume(failed, true, false, time.Time{}, 0, now, "e1", now.Add(autoResumeCooldown), true); !d.send {
		t.Fatal("a failed claim was not retryable after the cooldown")
	}
}

func TestDecideResumeSkipsUserActionErrorsQuotaAndTheConsecutiveLimit(t *testing.T) {
	t.Parallel()
	if autoResumeLimit != 3 {
		t.Fatalf("consecutive limit = %d, want 3", autoResumeLimit)
	}
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	// A plain error (authentication, billing, invalid request, …) needs the
	// user; only a manual click writes.
	if d := decideResume(nil, false, false, time.Time{}, 0, time.Time{}, "e1", now, true); d.send || d.reason != "not-upstream" {
		t.Fatalf("a user-action error was auto-resumed: %+v", d)
	}
	if d := decideResume(nil, false, false, time.Time{}, 0, time.Time{}, "e1", now, false); !d.send {
		t.Fatal("a manual click on a user-action error was blocked")
	}
	// An exhausted quota also reports upstream, but only a reset helps.
	if d := decideResume(nil, true, true, time.Time{}, 0, time.Time{}, "e1", now, true); d.send || d.reason != "quota" {
		t.Fatalf("an exhausted quota was auto-resumed: %+v", d)
	}
	if d := decideResume(nil, true, true, time.Time{}, 0, time.Time{}, "e1", now, false); !d.send {
		t.Fatal("a manual click during a quota error was blocked")
	}
	// A known reset (cli_gaps 缺口 4): nothing before it, with the wait to
	// it; after it the error is continued once like an upstream one — the
	// per-error mark, the cooldown and the consecutive limit still hold.
	reset := now.Add(90 * time.Minute)
	if d := decideResume(nil, true, true, reset, 0, time.Time{}, "e1", now, true); d.send || d.reason != "quota" || d.retryAfter != 90*time.Minute {
		t.Fatalf("a quota before its reset: %+v", d)
	}
	if d := decideResume(nil, true, true, reset, 0, time.Time{}, "e1", reset, true); !d.send {
		t.Fatalf("a quota at its reset was not continued: %+v", d)
	}
	if d := decideResume(&resumeMark{Error: "e1", Sent: true}, true, true, reset, 1, reset, "e1", reset.Add(time.Hour), true); d.send || d.reason != "duplicate" {
		t.Fatalf("a reset quota error was continued twice: %+v", d)
	}
	if d := decideResume(nil, true, true, reset, 1, reset, "e2", reset.Add(time.Second), true); d.send || d.reason != "cooldown" {
		t.Fatalf("a reset quota skipped the cooldown: %+v", d)
	}
	if d := decideResume(nil, true, true, reset, autoResumeLimit, time.Time{}, "e2", reset, true); d.send || d.reason != "limit" {
		t.Fatalf("a reset quota skipped the consecutive limit: %+v", d)
	}
	// Three consecutive automatic attempts without a settled turn stop it;
	// the fourth is refused regardless of the cooldown.
	for count := 0; count < autoResumeLimit; count++ {
		if d := decideResume(nil, true, false, time.Time{}, count, time.Time{}, "e1", now, true); !d.send {
			t.Fatalf("attempt %d was refused: %+v", count+1, d)
		}
	}
	if d := decideResume(nil, true, false, time.Time{}, autoResumeLimit, time.Time{}, "e1", now, true); d.send || d.reason != "limit" {
		t.Fatalf("the fourth consecutive attempt was not stopped: %+v", d)
	}
	if d := decideResume(nil, true, false, time.Time{}, autoResumeLimit, time.Time{}, "e1", now, false); !d.send {
		t.Fatal("the limit blocked a manual click")
	}
}

func TestSettledTurnClearsTheConsecutiveAutoResumeCount(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	run := store.NewID()
	m := model.Manifest{ID: run, RootSessionID: store.UUID(), Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	setCount := func(n int) {
		t.Helper()
		a, err := e.s.agents.entry(run)
		if err != nil {
			t.Fatal(err)
		}
		a.mu.Lock()
		a.marks.AutoResumeCount = n
		err = a.saveMarks()
		a.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	count := func() int {
		t.Helper()
		var marks agentMarks
		if err := store.Read(run, marksFile, &marks); err != nil {
			t.Fatal(err)
		}
		return marks.AutoResumeCount
	}
	setCount(2)
	// working and error are the same failing episode: keep counting.
	e.s.agents.settleAutoResume(run, state.Working)
	e.s.agents.settleAutoResume(run, state.Error)
	if got := count(); got != 2 {
		t.Fatalf("working/error reset the count to %d", got)
	}
	// A completed (or waiting) turn means the continuation worked: reset.
	e.s.agents.settleAutoResume(run, state.Done)
	if got := count(); got != 0 {
		t.Fatalf("a settled turn left the count at %d", got)
	}
	setCount(1)
	e.s.agents.settleAutoResume(run, state.Waiting)
	if got := count(); got != 0 {
		t.Fatalf("a turn that asked the user left the count at %d", got)
	}
}

// An overnight run that does hours of work between occasional upstream errors
// must not be stopped by the three-attempt limit: a continued turn that is
// working again and has run a tool or printed output since the 「继续」 has made
// progress and starts a new episode. One that fails at once still counts.
func TestAutoResumeCountResetsWhenTheContinuedTurnMakesProgress(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	e.s.setLoadEvery(time.Millisecond)
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	line := func(sec int, typ string, payload string) string {
		return fmt.Sprintf(`{"timestamp":"2026-11-01T10:00:%02dZ","type":%q,"payload":%s}`+"\n", sec, typ, payload)
	}
	rollout := codexMetaLine("01a08f44-4c96-7df0-9d4a-e4d99c22aea8") +
		line(1, "event_msg", `{"type":"task_started","turn_id":"t1"}`) +
		line(2, "event_msg", `{"type":"task_complete","last_agent_message":null,"error":{"message":"stream disconnected before completion: overloaded","codex_error_info":"other"}}`)
	if err := os.WriteFile(path, []byte(rollout), 0600); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{ID: store.NewID(), RootSessionID: "01a08f44-4c96-7df0-9d4a-e4d99c22aea8", Transcript: path, NativeHome: dir, Profile: model.Profile{Name: "Codex", Engine: "codex"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	h := e.s.agents
	en, err := h.entry(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Two automatic 「继续」 have been sent; the last one at 10:00:10.
	continuedAt := time.Date(2026, 11, 1, 10, 0, 10, 0, time.UTC)
	setMarks := func() {
		t.Helper()
		en.mu.Lock()
		en.marks.AutoResumeCount, en.marks.AutoResumeAt = 2, continuedAt
		err := en.saveMarks()
		en.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	count := func() int {
		t.Helper()
		var marks agentMarks
		if err := store.Read(m.ID, marksFile, &marks); err != nil {
			t.Fatal(err)
		}
		return marks.AutoResumeCount
	}
	appendRollout := func(lines ...string) state.State {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range lines {
			f.WriteString(l)
		}
		f.Close()
		time.Sleep(3 * time.Millisecond) // past LoadEvery
		v, err := h.team(m.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		return v.State
	}
	if v, err := h.team(m.ID, ""); err != nil || v.State != state.Error {
		t.Fatalf("the failed turn: %+v %v", v.View, err)
	}
	setMarks()

	// The 「继续」 is typed and the turn starts: working, but nothing done yet.
	st := appendRollout(
		line(11, "response_item", `{"type":"message","role":"user","content":[{"type":"input_text","text":"继续"}]}`),
		line(12, "event_msg", `{"type":"task_started","turn_id":"t2"}`))
	h.settleAutoResume(m.ID, st)
	if st != state.Working || count() != 2 {
		t.Fatalf("a turn that only started (state %s) must not count as progress: count %d", st, count())
	}
	// It ran a command: progress.
	st = appendRollout(line(20, "response_item", `{"type":"function_call","name":"exec_command","call_id":"c1","arguments":"{\"cmd\":\"go test ./...\"}"}`))
	h.settleAutoResume(m.ID, st)
	if st != state.Working || count() != 0 {
		t.Fatalf("a continued turn that ran a tool (state %s) left the count at %d", st, count())
	}

	// Printed output is progress too.
	setMarks()
	st = appendRollout(
		line(21, "response_item", `{"type":"function_call_output","call_id":"c1","output":"ok"}`),
		line(22, "response_item", `{"type":"message","role":"assistant","id":"m1","content":[{"type":"output_text","text":"tests pass, continuing"}]}`))
	en.mu.Lock()
	en.marks.AutoResumeAt = time.Date(2026, 11, 1, 10, 0, 21, 500_000_000, time.UTC)
	en.mu.Unlock()
	h.settleAutoResume(m.ID, st)
	// The reply at :22 is after the 「继续」 at :21.5.
	if st != state.Working || count() != 0 {
		t.Fatalf("a continued turn that printed output (state %s) left the count at %d", st, count())
	}

	// A continued turn that fails at once is not progress, and error keeps the count.
	setMarks()
	en.mu.Lock()
	en.marks.AutoResumeAt = time.Date(2026, 11, 1, 10, 0, 30, 0, time.UTC)
	en.mu.Unlock()
	st = appendRollout(
		line(31, "event_msg", `{"type":"task_started","turn_id":"t3"}`),
		line(32, "event_msg", `{"type":"task_complete","last_agent_message":null,"error":{"message":"stream disconnected before completion: overloaded","codex_error_info":"other"}}`))
	h.settleAutoResume(m.ID, st)
	if st != state.Error || count() != 2 {
		t.Fatalf("a continued turn that failed at once (state %s) left the count at %d, want 2", st, count())
	}
}

func TestMadeProgressSince(t *testing.T) {
	at := func(s int) time.Time { return time.Date(2026, 11, 1, 10, 0, s, 0, time.UTC) }
	lead := func(activity time.Time, entries ...model.Entry) model.Snapshot {
		return model.Snapshot{Agents: []model.Agent{{ActivityAt: activity, Entries: entries}}}
	}
	for _, tc := range []struct {
		name  string
		snap  model.Snapshot
		state state.State
		want  bool
	}{
		{"tool call after the continue", lead(at(20)), state.Working, true},
		{"tool call before the continue", lead(at(5)), state.Working, false},
		{"assistant output after the continue", lead(at(5), model.Entry{Time: at(15), Role: "assistant"}), state.Working, true},
		{"only the error and the user's message after it", lead(at(5), model.Entry{Time: at(11), Role: "user"}, model.Entry{Time: at(12), Role: "error"}), state.Working, false},
		{"old assistant output", lead(at(5), model.Entry{Time: at(8), Role: "assistant"}), state.Working, false},
		{"not working", lead(at(20)), state.Error, false},
		{"no agents", model.Snapshot{}, state.Working, false},
	} {
		if got := madeProgressSince(tc.snap, tc.state, at(10)); got != tc.want {
			t.Errorf("%s: madeProgressSince = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestResumeAccessControl(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	body := map[string]any{"auto": true}
	if w := e.do(http.MethodPost, "/api/agents/nope/resume", body); w.Code != http.StatusUnauthorized {
		t.Fatalf("resume without token: %d", w.Code)
	}
	if w := e.do(http.MethodPost, "/api/agents/nope/resume", body, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("resume unknown run: %d", w.Code)
	}
}

func TestResumeClaimWritesOnceAcrossConcurrentClients(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	// The fake CLI logs each line it reads from the PTY instead of starting a
	// real agent session.
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\nprintf 'ready\\n'\nwhile IFS= read -r line; do\n  printf '%s\\n' \"$line\" >> \"$HOME/agent-input.log\"\ndone\n")
	if err := os.Chmod(filepath.Join(bin, "fakecc"), 0755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(e.home, "agent-input.log")
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "startup"})
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })

	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": m.RootSessionID, "error": "rate_limit", "error_details": "429"})
	card := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	if card.ErrorAt.IsZero() {
		t.Fatal("the error card has no errorAt")
	}

	// Eight "clients" claim the same error at once. Exactly one may write;
	// every other gets duplicate (never another PTY write).
	const clients = 8
	results := make([]resumeResult, clients)
	codes := make([]int, clients)
	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body, _ := json.Marshal(map[string]any{"auto": true, "error": card.ErrorAt})
			req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/api/agents/"+run+"/resume", bytes.NewReader(body))
			if err != nil {
				codes[i] = -1
				results[i].Message = err.Error()
				return
			}
			req.Header.Set("Authorization", "Bearer "+testToken)
			req.Header.Set("Content-Type", "application/json")
			resp, err := e.srv.Client().Do(req)
			if err != nil {
				codes[i] = -1
				results[i].Message = err.Error()
				return
			}
			defer resp.Body.Close()
			codes[i] = resp.StatusCode
			_ = json.NewDecoder(resp.Body).Decode(&results[i])
		}(i)
	}
	wg.Wait()
	sent := 0
	for i, r := range results {
		if codes[i] != http.StatusOK {
			t.Fatalf("client %d: %d %+v", i, codes[i], r)
		}
		if r.Sent {
			sent++
			continue
		}
		if r.Reason != "duplicate" {
			t.Fatalf("client %d: %+v", i, r)
		}
	}
	if sent != 1 {
		t.Fatalf("%d clients wrote 「继续」, want 1: %+v", sent, results)
	}
	if lines := agentInputLog(t, logPath, 1); len(lines) != 1 || !strings.HasPrefix(strings.TrimSpace(lines[0]), "上一轮") {
		t.Fatalf("agent input = %q", lines)
	}
	// A refresh (a fresh claim with the same identity) does not write again.
	for i := 0; i < 3; i++ {
		var r resumeResult
		e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &r)
		if r.Sent || r.Reason != "duplicate" {
			t.Fatalf("refresh %d: %+v", i, r)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if lines := agentInputLog(t, logPath, 1); len(lines) != 1 {
		t.Fatalf("refresh wrote again: %q", lines)
	}
	// The automatic attempt time is persisted separately from the per-error
	// Sent mark, and a delivered automatic attempt is one consecutive try.
	var marks agentMarks
	if err := store.Read(run, marksFile, &marks); err != nil || marks.AutoResumeAt.IsZero() || marks.Resume == nil || !marks.Resume.Sent || marks.AutoResumeCount != 1 {
		t.Fatalf("automatic claim marks = %+v %v", marks, err)
	}

	// A new error within the per-run cooldown is NOT delivered automatically;
	// a manual click may still deliver it immediately.
	time.Sleep(10 * time.Millisecond)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	time.Sleep(10 * time.Millisecond)
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": m.RootSessionID, "error": "server_error"})
	card2 := waitCard(t, e, ws, run, func(c agentCard) bool {
		return c.State == state.Error && c.ErrorAt.After(card.ErrorAt)
	})
	var r resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card2.ErrorAt}, &r)
	if r.Sent || r.Reason != "cooldown" || r.RetryAfterMS <= 0 {
		t.Fatalf("a new error bypassed the run cooldown: %+v", r)
	}
	if lines := agentInputLog(t, logPath, 1); len(lines) != 1 {
		t.Fatalf("a cooled-down error wrote: %q", lines)
	}
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": false, "error": card2.ErrorAt}, &r)
	if !r.Sent {
		t.Fatalf("a manual click was blocked by the automatic cooldown: %+v", r)
	}
	if lines := agentInputLog(t, logPath, 2); len(lines) != 2 {
		t.Fatalf("agent input after the manual click = %q", lines)
	}
	// Only the automatic 「继续」 is Argo's; the click is the user's own.
	if list, err := store.ReadAutoInputs(run); err != nil || len(list) != 1 || list[0].Reason != model.AutoErrorResume {
		t.Fatalf("automatic records = %+v %v", list, err)
	}
	// The manual click did not move the automatic clock.
	if err := store.Read(run, marksFile, &marks); err != nil || marks.AutoResumeAt.IsZero() {
		t.Fatalf("automatic clock was lost: %+v %v", marks, err)
	}

	// A second failure can arrive before the UI observes the working state in
	// between. Its errorAt is still new, but the run cooldown still applies.
	time.Sleep(10 * time.Millisecond)
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": m.RootSessionID, "error": "server_error"})
	card3 := waitCard(t, e, ws, run, func(c agentCard) bool {
		return c.State == state.Error && c.ErrorAt.After(card2.ErrorAt)
	})
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card3.ErrorAt}, &r)
	if r.Sent || r.Reason != "cooldown" {
		t.Fatalf("a back-to-back error bypassed the run cooldown: %+v", r)
	}
	// A claim carrying the previous error's identity must not resume the new
	// one; only the current error may be claimed.
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card2.ErrorAt}, &r)
	if r.Sent || r.Reason != "stale" {
		t.Fatalf("stale error claimed: %+v", r)
	}
	if lines := agentInputLog(t, logPath, 2); len(lines) != 2 {
		t.Fatalf("cooldown/stale claims wrote: %q", lines)
	}

	// Once the run cooldown expires, the new identity is delivered once.
	advanceAutoResume(t, e.s.agents, run, time.Now().Add(-autoResumeCooldown-time.Second))
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card3.ErrorAt}, &r)
	if !r.Sent {
		t.Fatalf("a new error was not resumed after the cooldown: %+v", r)
	}
	if lines := agentInputLog(t, logPath, 3); len(lines) != 3 {
		t.Fatalf("agent input after the third error = %q", lines)
	}
	if err := store.Read(run, marksFile, &marks); err != nil || marks.Resume == nil || !marks.Resume.Sent || marks.Resume.Error != card3.ErrorAt.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("third claim marks = %+v %v", marks.Resume, err)
	}
}

func TestResumeFailedWriteIsNotConsumedAndCanBeRetried(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\nprintf 'ready\\n'\nwhile IFS= read -r line; do\n  printf '%s\\n' \"$line\" >> \"$HOME/agent-input.log\"\ndone\n")
	if err := os.Chmod(filepath.Join(bin, "fakecc"), 0755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(e.home, "agent-input.log")
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, _ := store.Manifest(run)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": m.RootSessionID, "error": "rate_limit"})
	card := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })

	oldDeliver := resumeDeliver
	t.Cleanup(func() { resumeDeliver = oldDeliver })
	fail := true
	resumeDeliver = func(s *Server, run, text string, auto bool) (DeliverResult, error) {
		if fail {
			fail = false
			return DeliverResult{}, errors.New("pty write failed")
		}
		return oldDeliver(s, run, text, auto)
	}

	var r resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &r)
	if r.Sent || r.Reason != "failed" {
		t.Fatalf("a failed write was consumed: %+v", r)
	}
	if list, err := store.ReadAutoInputs(run); err != nil || len(list) != 0 {
		t.Fatalf("a failed write left an automatic record: %+v %v", list, err)
	}
	var marks agentMarks
	if err := store.Read(run, marksFile, &marks); err != nil || marks.Resume == nil || marks.Resume.Sent || marks.Resume.Error == "" || marks.AutoResumeAt.IsZero() {
		t.Fatalf("failed claim mark = %+v %v", marks, err)
	}
	// Automatic retry waits for the per-run cooldown.
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &r)
	if r.Sent || r.Reason != "cooldown" {
		t.Fatalf("automatic retry ignored the cooldown: %+v", r)
	}
	// Once the cooldown expires the unconsumed error is retryable
	// automatically.
	advanceAutoResume(t, e.s.agents, run, time.Now().Add(-autoResumeCooldown-time.Second))
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &r)
	if !r.Sent {
		t.Fatalf("an automatic retry after the cooldown failed: %+v", r)
	}
	if lines := agentInputLog(t, logPath, 1); len(lines) != 1 {
		t.Fatalf("agent input = %q", lines)
	}
	if err := store.Read(run, marksFile, &marks); err != nil || marks.Resume == nil || !marks.Resume.Sent {
		t.Fatalf("successful claim mark = %+v %v", marks.Resume, err)
	}
	// The delivered 续跑 is recorded (its sentence, FT100-04) with the error
	// it continued past, and the drawer reads the record from the team view.
	var team teamView
	for deadline := time.Now().Add(3 * time.Second); len(team.AutoInputs) == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		e.api(http.MethodGet, "/api/agents/"+run, nil, &team)
	}
	if len(team.AutoInputs) != 1 || team.AutoInputs[0].Reason != model.AutoErrorResume || !strings.HasPrefix(team.AutoInputs[0].Text, "上一轮在 ") || team.AutoInputs[0].Error == "" {
		t.Fatalf("automatic records = %+v", team.AutoInputs)
	}
}

func TestResumeRefusesAnExitedTerminal(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakeexit"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(bin, "fakeexit"), 0755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake CC","engine":"claude","command":"fakecc"},{"name":"Fake Exit","engine":"claude","command":"fakeexit"}]}`)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake Exit"}, &term)
	run := term.Agent.Run
	m, _ := store.Manifest(run)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": m.RootSessionID, "error": "rate_limit"})
	card := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	deadline := time.Now().Add(3 * time.Second)
	for {
		info, err := e.s.PTY.Get(term.ID)
		if err == nil && !info.Alive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal did not exit: %+v %v", info, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	var r resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &r)
	if r.Sent || r.Reason != "exited" {
		t.Fatalf("exited terminal: %+v", r)
	}
	var marks agentMarks
	_ = store.Read(run, marksFile, &marks)
	if marks.Resume != nil && marks.Resume.Sent {
		t.Fatal("an exited terminal consumed the claim")
	}
	if !marks.AutoResumeAt.IsZero() {
		t.Fatalf("an exited terminal moved the automatic clock: %s", marks.AutoResumeAt)
	}
}

// An automatic error resume must not run when attention.json cannot be read:
// the run cooldown and the per-error mark would start from zero, which is
// exactly the prompt loop the cooldown exists to prevent. The API says why.
func TestAutoErrorResumePausesOnCorruptAttention(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, marksFile), []byte(`{"seen_at":`), 0600); err != nil {
		t.Fatal(err)
	}
	e.s.agents.forget(map[string]bool{}) // force the next read from the corrupt file
	deadline := time.Now().Add(10 * time.Second)
	for {
		info, err := e.s.agentTerminal(run)
		if err == nil && info.Alive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the agent terminal never became alive: %+v %v", info, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var r resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true}, &r)
	if r.Sent || r.Reason != "failed" || !strings.Contains(r.Message, marksFile) || !strings.Contains(r.Message, "argo state restore runs") {
		t.Fatalf("automatic resume on corrupt marks = %+v", r)
	}
}

func TestAutoResumeNeedsAnEmptyIdlePrompt(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\nprintf 'ready\\n'\nwhile IFS= read -r line; do\n  printf '%s\\n' \"$line\" >> \"$HOME/agent-input.log\"\ndone\n")
	if err := os.Chmod(filepath.Join(bin, "fakecc"), 0755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(e.home, "agent-input.log")
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, _ := store.Manifest(run)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": m.RootSessionID, "error": "rate_limit"})
	card := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	auto := map[string]any{"auto": true, "error": card.ErrorAt}

	for name, tc := range map[string]struct {
		screen ptyd.Screen
		err    error
		page   bool
	}{
		"page draft":        {idleScreen, nil, true},
		"draft typed":       {ptyd.Screen{Lines: []string{"❯ 帮我把这个函数改一下"}, CursorX: 12, CursorY: 0}, nil, false},
		"turn running":      {ptyd.Screen{Lines: []string{"✻ Working… (esc to interrupt)", "❯ "}, CursorX: 2, CursorY: 1}, nil, false},
		"screen unreadable": {ptyd.Screen{}, errors.New("unknown op"), false},
	} {
		clear := func() {}
		if tc.page {
			clear = pageDraft(t, e.s, term.ID)
		}
		stubScreen(t, tc.screen, tc.err)
		var r resumeResult
		e.api(http.MethodPost, "/api/agents/"+run+"/resume", auto, &r)
		clear()
		if r.Sent || r.Reason != "needs-you" || r.Message != managedAutomaticInputUnavailable {
			t.Fatalf("%s: %+v", name, r)
		}
	}
	var marks agentMarks
	if err := store.Read(run, marksFile, &marks); err == nil && (marks.Resume != nil || !marks.AutoResumeAt.IsZero()) {
		t.Fatalf("a refused automatic claim was recorded: %+v", marks)
	}
	if _, err := os.Stat(logPath); err == nil {
		t.Fatalf("something was written to the agent: %q", agentInputLog(t, logPath, 0))
	}
	// A button press is the user's own act, but never an answer to a dialog
	// on screen (D69, BG196-01); with the screen unreadable it still sends.
	stubScreen(t, ptyd.Screen{Lines: []string{"❯ ", " Do you want to proceed?", " ❯ 1. Yes", "   2. No"}, CursorY: 2}, nil)
	var refused resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"error": card.ErrorAt}, &refused)
	if refused.Sent || refused.Reason != "needs-you" {
		t.Fatalf("manual resume at a dialog: %+v", refused)
	}
	if _, err := os.Stat(logPath); err == nil {
		t.Fatalf("something was written at the dialog: %q", agentInputLog(t, logPath, 0))
	}
	stubScreen(t, ptyd.Screen{}, errors.New("unknown op"))
	pageDraft(t, e.s, term.ID)
	var r resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"error": card.ErrorAt}, &r)
	if !r.Sent {
		t.Fatalf("manual resume: %+v", r)
	}
}

func TestSilentAgentWithARunningChildIsNotStuck(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\nsleep 30 &\nwait\n")
	if err := os.Chmod(filepath.Join(bin, "fakecc"), 0755); err != nil {
		t.Fatal(err)
	}
	a, _ := e.repos()
	ws := e.workspace(a)
	started := time.Now().Add(-time.Minute)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	deadline := time.Now().Add(10 * time.Second)
	for !e.s.workingChild(term.ID, started) {
		if time.Now().After(deadline) {
			t.Fatal("the agent's running command was not seen")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if e.s.workingChild(term.ID, time.Now().Add(time.Minute)) {
		t.Fatal("a command that predates the last record counted")
	}
	if e.s.workingChild("", started) || e.s.workingChild("no-such-terminal", started) {
		t.Fatal("no terminal has no work")
	}
}

func TestTeamViewDropsSilentStuckWhileACommandRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Hour})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\nsleep 30 &\nwait\n")
	if err := os.Chmod(filepath.Join(bin, "fakecc"), 0755); err != nil {
		t.Fatal(err)
	}
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, _ := store.Manifest(run)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	// The lead has been silent for 20 minutes with no open call.
	silent := func(since time.Time) {
		en, err := e.s.agents.load(run)
		if err != nil {
			t.Fatal(err)
		}
		defer en.mu.Unlock()
		en.snap = en.loader.Load(en.manifest)
		a := &en.snap.Agents[0]
		a.Open, a.Seen, a.ActivityAt, a.HookAt, a.StatusAt = nil, since, since, since, since
		en.snap.Revision += "x"
		en.loadedAt = time.Now()
	}
	deadline := time.Now().Add(10 * time.Second)
	for !e.s.workingChild(term.ID, time.Now().Add(-time.Minute)) {
		if time.Now().After(deadline) {
			t.Fatal("the agent's command never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	silent(time.Now().Add(-20 * time.Minute))
	// The command started after the last record: not stuck.
	v, err := e.s.agents.team(run, term.ID)
	if err != nil || v.Stuck != nil {
		t.Fatalf("a running command was reported stuck: %+v %v", v.Stuck, err)
	}
	// Without a terminal to look at, the silence stands.
	silent(time.Now().Add(-20 * time.Minute))
	v, err = e.s.agents.team(run, "")
	if err != nil || v.Stuck == nil || !v.Stuck.Suspected || v.Stuck.Reason != "silent" {
		t.Fatalf("silent run without a terminal: %+v %v", v.Stuck, err)
	}
}

// Audit M2: an interactive Claude session writes turn_duration right after
// the API error record. The run stays 「上游出错」 and 续跑 still claims it.
func TestAutoResumeClaimsATranscriptApiErrorFollowedByTurnDuration(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\nprintf 'ready\\n'\nwhile IFS= read -r line; do\n  printf '%s\\n' \"$line\" >> \"$HOME/agent-input.log\"\ndone\n")
	if err := os.Chmod(filepath.Join(bin, "fakecc"), 0755); err != nil {
		t.Fatal(err)
	}
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	transcript := filepath.Join(e.home, ".claude", "projects", "p", m.RootSessionID+".jsonl")
	at := time.Now().UTC()
	stamp := func(d time.Duration) string { return at.Add(d).Format(time.RFC3339Nano) }
	write(t, transcript, strings.Join([]string{
		`{"type":"user","timestamp":"` + stamp(0) + `","uuid":"u1","message":{"role":"user","content":"do it"}}`,
		`{"type":"assistant","timestamp":"` + stamp(time.Second) + `","uuid":"a1","isApiErrorMessage":true,"message":{"role":"assistant","content":[{"type":"text","text":"API Error: 503 no eligible upstream account"}]}}`,
		`{"type":"system","subtype":"turn_duration","timestamp":"` + stamp(time.Second+10*time.Millisecond) + `","uuid":"s1"}`,
	}, "\n")+"\n")
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "startup", "transcript_path": transcript})
	card := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
	var r resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"auto": true, "error": card.ErrorAt}, &r)
	if !r.Sent {
		t.Fatalf("automatic 续跑 of a transcript API error: %+v", r)
	}
	// FT100-04: what is typed says when and why, and the card offers the
	// self-heal 「续跑」 the same sentence.
	want := "上一轮在 " + e.s.userClock(at.Add(time.Second), time.Now()) + " 因「API Error: 503 no eligible upstream account」中断（不是我让你停的），请从中断处接着做；中断前最后一步若是命令或改文件，先确认它是否已完成"
	if lines := agentInputLog(t, filepath.Join(e.home, "agent-input.log"), 1); len(lines) != 1 || strings.TrimSpace(lines[0]) != want || card.ResumeText != want {
		t.Fatalf("agent input = %q, card %q, want %q", lines, card.ResumeText, want)
	}
}

// FT154-01: 「出错后自动续跑」 is loomd's, like plan continuation: with the
// switch on and no page open, an upstream error is claimed on loomd's own
// state event and the resume sentence goes through Deliver. A dialog on the
// screen writes nothing and says so on the card; once it is gone the next
// evaluation writes. The switch off writes nothing.
func TestLoomdResumesAnUpstreamErrorWithNoPageOpen(t *testing.T) {
	if isolate(t) {
		return
	}
	dialog := ptyd.Screen{Lines: []string{"❯ ", " Do you want to proceed?", " ❯ 1. Yes", "   2. No"}, CursorY: 2}
	var screen atomic.Pointer[ptyd.Screen]
	screen.Store(&dialog)
	oldScreen := resumeScreen
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return *screen.Load(), nil }
	t.Cleanup(func() { resumeScreen = oldScreen })
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\nprintf 'ready\\n'\nwhile IFS= read -r line; do\n  printf '%s\\n' \"$line\" >> \"$HOME/agent-input.log\"\ndone\n")
	if err := os.Chmod(filepath.Join(bin, "fakecc"), 0755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(e.home, "agent-input.log")
	var set continueSettings
	e.api(http.MethodPut, "/api/agents/continue/settings", map[string]any{"errors": true}, &set)
	if !set.Errors {
		t.Fatalf("settings %+v", set)
	}
	e.s.continues.Start()
	t.Cleanup(e.s.continues.Close)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, _ := store.Manifest(run)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": m.RootSessionID, "error": "rate_limit", "last_assistant_message": "API Error: Request rejected (429) · all eligible upstream accounts are rate limited"})
	card := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error && c.Continue.Error.Status == "needs-you" })
	if !strings.Contains(card.Continue.Error.Reason, "没有自动续跑") {
		t.Fatalf("needs-you reason: %+v", card.Continue.Error)
	}
	if b, _ := os.ReadFile(logPath); len(b) != 0 {
		t.Fatalf("typed into a dialog: %q", b)
	}
	screen.Store(&idleScreen)
	e.s.continues.evaluateRun(run)
	lines := agentInputLog(t, logPath, 1)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "上一轮在 ") || !strings.Contains(lines[0], "因「API Error: Request rejected (429)") {
		t.Fatalf("agent input = %q", lines)
	}
	v, err := e.s.continues.view(run)
	if err != nil || !v.Error.Enabled || v.Error.Status != "sent" || v.Error.Error != card.ErrorAt.Format(time.RFC3339Nano) {
		t.Fatalf("view %+v %v (error at %v)", v.Error, err, card.ErrorAt)
	}
	// BG222-02/BG234-02: the self-heal card's 「续跑」 claims the same error
	// through /resume afterwards; loomd's own write already used it, so it
	// is a duplicate and nothing more is typed.
	var dup resumeResult
	e.api(http.MethodPost, "/api/agents/"+run+"/resume", map[string]any{"error": card.ErrorAt}, &dup)
	if dup.Sent || dup.Reason != "duplicate" || len(agentInputLog(t, logPath, 1)) != 1 {
		t.Fatalf("a second claim of the error: %+v, input %q", dup, agentInputLog(t, logPath, 1))
	}
	// An exhausted quota that names its reset waits for it: nothing typed,
	// one timer armed for the reset (cli_gaps), still with no page open.
	advanceAutoResume(t, e.s.agents, run, time.Now().Add(-autoResumeCooldown-time.Second))
	back := time.Now().UTC().Add(2 * time.Hour)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": m.RootSessionID, "error": "rate_limit",
		"last_assistant_message": fmt.Sprintf("API Error: Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at %02d:%02d UTC", back.Hour(), back.Minute())})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error && c.View.Quota })
	e.s.continues.evaluateRun(run)
	e.s.continues.mu.Lock()
	armed := e.s.continues.retries[run] != nil
	e.s.continues.mu.Unlock()
	if lines := agentInputLog(t, logPath, 1); len(lines) != 1 || !armed {
		t.Fatalf("quota until %v: typed %q, retry armed %v", back, lines, armed)
	}
	// The switch off: the same kind of error is left alone.
	e.api(http.MethodPut, "/api/agents/continue/settings", map[string]any{"errors": false}, &set)
	advanceAutoResume(t, e.s.agents, run, time.Now().Add(-autoResumeCooldown-time.Second))
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": m.RootSessionID, "error": "server_error"})
	waitCard(t, e, ws, run, func(c agentCard) bool {
		return c.State == state.Error && !c.ErrorAt.Equal(card.ErrorAt) && !c.Continue.Error.Enabled
	})
	e.s.continues.evaluateRun(run)
	if lines := agentInputLog(t, logPath, 1); len(lines) != 1 {
		t.Fatalf("resumed with the switch off: %q", lines)
	}
}

// An evaluation may be delayed reading the CLI after it saw the switch on.
// Turning the switch off before that read finishes must prevent both the
// resume sentence and the error-only release of the user's queued messages.
func TestLoomdErrorResumeRechecksSettings(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, queued := range []bool{false, true} {
		name := "resume sentence"
		if queued {
			name = "queued message"
		}
		t.Run(name, func(t *testing.T) {
			stubScreen(t, idleScreen, nil)
			e := newEnvWith(t, fastTiming())
			fakeAgent(t, e)
			a, _ := e.repos()
			ws := e.workspace(a)
			run, launch, session, log := queueAgent(t, e, ws, a)
			t.Setenv("LOOM_RUN_ID", run)
			t.Setenv("LOOM_LAUNCH_ID", launch)
			sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
			sendHook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": session, "error": "server_error"})
			waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error })
			if queued {
				var res DeliverResult
				e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "my next step", "submit": true, "when": "queue"}, &res)
				if res.Delivered || res.Item == nil {
					t.Fatalf("message did not wait for the error: %+v", res)
				}
			}
			if _, err := e.s.continues.updateSettings(nil, nil, boolPtr(true)); err != nil {
				t.Fatal(err)
			}

			reading, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var readOnce, releaseOnce sync.Once
			resumeScreen = func(*Server, string) (ptyd.Screen, error) {
				readOnce.Do(func() {
					close(reading)
					<-release
				})
				return idleScreen, nil
			}
			go func() {
				defer close(done)
				e.s.continues.handleError(ws, run)
			}()
			defer func() {
				releaseOnce.Do(func() { close(release) })
				<-done
			}()
			select {
			case <-reading:
			case <-time.After(10 * time.Second):
				t.Fatal("automatic evaluation never reached the screen read")
			}
			var settings continueSettings
			e.api(http.MethodPut, "/api/agents/continue/settings", map[string]any{"errors": false}, &settings)
			if settings.Errors {
				t.Fatal("the switch stayed on")
			}
			releaseOnce.Do(func() { close(release) })
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("automatic evaluation did not finish")
			}
			if b, err := os.ReadFile(log); err != nil || len(b) != 0 {
				t.Fatalf("typed after disabling automatic resume: %q (%v)", b, err)
			}
			if inputs, err := store.ReadAutoInputs(run); err != nil || len(inputs) != 0 {
				t.Fatalf("disabled resume recorded automatic input: %+v (%v)", inputs, err)
			}
			var marks agentMarks
			if err := store.Read(run, marksFile, &marks); err != nil && !errors.Is(err, os.ErrNotExist) || marks.Resume != nil || !marks.AutoResumeAt.IsZero() {
				t.Fatalf("disabled resume consumed the error: %+v (%v)", marks, err)
			}
			if queued {
				if v := getQueue(t, e, run); len(v.Items) != 1 || v.Items[0].Text != "my next step" {
					t.Fatalf("disabled resume changed the queue: %+v", v)
				}
			}
			// The cancelled evaluation did not consume this error: enabling
			// the switch again can still deliver it, through either path.
			if _, err := e.s.continues.updateSettings(nil, nil, boolPtr(true)); err != nil {
				t.Fatal(err)
			}
			e.s.continues.handleError(ws, run)
			text := "my next step"
			if !queued {
				// Updating settings also schedules evaluateAll. It can own the
				// claim while the explicit handleError above returns duplicate.
				deadline := time.Now().Add(5 * time.Second)
				for {
					inputs, err := store.ReadAutoInputs(run)
					if err == nil && len(inputs) == 1 && inputs[0].Reason == model.AutoErrorResume {
						text = inputs[0].Text
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("re-enabled resume: %+v (%v)", inputs, err)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			waitLog(t, log, ps+text+pe+"\r")
		})
	}
}

// waitAutoInputs polls until run has recorded an automatic input. Turning a
// switch on through the API evaluates every run in a background goroutine
// (evaluateAll), which may claim the error before the call a test makes next;
// that call then reports a duplicate, and the input is written by the other.
func waitAutoInputs(t *testing.T, run string) []model.AutoInput {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		inputs, err := store.ReadAutoInputs(run)
		if err != nil {
			t.Fatal(err)
		}
		if len(inputs) > 0 || time.Now().After(deadline) {
			return inputs
		}
	}
}

// FT100-05 on a real PTY: 「换成 X 并续跑」 types `/model X`, and the resume
// sentence only after the CLI recorded the command's output (the fake writes
// the records 2.1.289 writes, after a delay that stands for its model
// check). Output that is not 「Set model to」 sends nothing more; Codex has
// no `/model <id>`.
func TestModelSwitchWaitsForTheCommandBeforeResuming(t *testing.T) {
	if isolate(t) {
		return
	}
	stubScreen(t, idleScreen, nil)
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), `#!/bin/sh
printf 'ready\n'
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$HOME/agent-input.log"
  case "$line" in *"/model "*)
    sleep 0.3
    out='Set model to `+"`Sonnet 5.5`"+` and saved as your default for new sessions'
    case "$line" in *bogus*) out='Model bogus not found';; esac
    now=$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)
    printf '{"type":"user","message":{"role":"user","content":"<local-command-stdout>%s</local-command-stdout>"},"timestamp":"%s"}\n' "$out" "$now" >> "$(cat "$HOME/transcript-path")";;
  esac
done
`)
	if err := os.Chmod(filepath.Join(bin, "fakecc"), 0755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(e.home, "agent-input.log")
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, _ := store.Manifest(run)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	transcript := filepath.Join(e.home, ".claude", "projects", "p", m.RootSessionID+".jsonl")
	write(t, filepath.Join(e.home, "transcript-path"), transcript)
	at := time.Now().UTC().Add(-time.Minute)
	write(t, transcript, `{"type":"user","timestamp":"`+at.Format(time.RFC3339Nano)+`","uuid":"u1","message":{"role":"user","content":"do it"}}`+"\n"+
		`{"type":"assistant","timestamp":"`+at.Add(time.Second).Format(time.RFC3339Nano)+`","uuid":"a1","isApiErrorMessage":true,"error":"model_not_found","message":{"role":"assistant","content":[{"type":"text","text":"There's an issue with the selected model (gemini-4-argon-high). It may not exist or you may not have access to it."}]}}`+"\n")
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "startup", "transcript_path": transcript})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Error && c.View.FailKind == "model" })

	var r modelSwitch
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{"model": "bogus"}, bearer); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.Switched || r.Message != "Model bogus not found" {
		t.Fatalf("a rejected model: %d %s", w.Code, w.Body)
	}
	if lines := agentInputLog(t, logPath, 1); len(lines) != 1 || lines[0] != "/model bogus" {
		t.Fatalf("after a rejected model: %q", lines)
	}
	r = modelSwitch{}
	e.api(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{"model": "claude-sonnet-5-5"}, &r)
	lines := agentInputLog(t, logPath, 3)
	if !r.Switched || r.Resume == nil || !r.Resume.Sent || lines[1] != "/model claude-sonnet-5-5" || !strings.HasPrefix(lines[2], "上一轮在 ") || !strings.Contains(lines[2], "因「There's an issue with the selected model") {
		t.Fatalf("switch %+v, input %q", r, lines)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/model", map[string]any{"model": "a b"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("a model name with a space: %d", w.Code)
	}
}

func TestClaimResumeRefreshesMetadataAndReleasesLockOnRebuild(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Hour, PollEvery: time.Hour})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\nsleep 30\n")
	if err := os.Chmod(filepath.Join(bin, "fakecc"), 0755); err != nil {
		t.Fatal(err)
	}
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	transcript := filepath.Join(e.home, ".claude", "projects", "p", m.RootSessionID+".jsonl")
	at := time.Now().UTC().Add(-time.Minute)
	longContent := strings.Repeat("x", 8192)
	write(t, transcript,
		`{"type":"user","timestamp":"`+at.Format(time.RFC3339Nano)+`","uuid":"u1","message":{"role":"user","content":"`+longContent+`"}}`+"\n"+
			`{"type":"assistant","timestamp":"`+at.Add(time.Second).Format(time.RFC3339Nano)+`","uuid":"a1","isApiErrorMessage":true,"message":{"role":"assistant","content":[{"type":"text","text":"API Error: 503 upstream failure"}]}}`+"\n")
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "startup", "transcript_path": transcript})

	// Prime the entry via load() so e.loaded() == true and e.metadata is initially empty.
	en, err := e.s.agents.load(run)
	if err != nil {
		t.Fatal(err)
	}
	en.mu.Unlock()

	writeTaskMeta := func(id, name, status string) {
		t.Helper()
		tasksDir, err := providers.TasksDir()
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(tasksDir, id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		parent, level := "", 1
		meta := providers.TaskMeta{
			ID: id, TaskID: "family-" + id, ProtocolVersion: providers.TaskProtocolVersion,
			Profile: "Fake CC", WriteRoot: a, Name: name, CLI: "claude", Engine: "claude",
			Role: "scout", Autonomy: providers.AutonomyReadonly, Run: run,
			ParentTaskID: &parent, Level: &level, Workdir: a,
			Status: status, Created: at,
		}
		b, err := json.Marshal(struct {
			Version int `json:"version"`
			providers.TaskMeta
		}{Version: 2, TaskMeta: meta})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "meta.json")
		if err := os.WriteFile(path+".tmp", b, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}

	// 1) Incremental Refresh path: add a task after initial load and invoke claimResume.
	// Using a mismatched error identity exercises the refresh without typing into the PTY.
	writeTaskMeta("resume-w1", "initial-name", providers.TaskRunning)
	res, err := e.s.claimResume(run, resumeClaim{Error: at.Add(-time.Hour).Format(time.RFC3339Nano)})
	if err != nil || res.Reason != "stale" {
		t.Fatalf("refresh claimResume = (%+v, %v), want reason=stale", res, err)
	}
	en.mu.Lock()
	gotMeta, ok := en.metadata["resume-w1"]
	en.mu.Unlock()
	if !ok || gotMeta.Name != "initial-name" || gotMeta.Status != providers.TaskRunning {
		t.Fatalf("claimResume Refresh left e.metadata desynchronized: ok=%v meta=%+v", ok, gotMeta)
	}

	// 2) Fallback full rebuild path: truncate/replace transcript so Loader.Refresh
	// returns ok=false, update task metadata, and pause wholeLoad to prove e.mu is
	// NOT held across full transcript parsing.
	write(t, transcript,
		`{"type":"user","timestamp":"`+at.Add(2*time.Second).Format(time.RFC3339Nano)+`","uuid":"u2","message":{"role":"user","content":"short"}}`+"\n"+
			`{"type":"assistant","timestamp":"`+at.Add(3*time.Second).Format(time.RFC3339Nano)+`","uuid":"a2","isApiErrorMessage":true,"message":{"role":"assistant","content":[{"type":"text","text":"API Error: 503 second failure"}]}}`+"\n")
	writeTaskMeta("resume-w1", "rebuilt-name", providers.TaskDone)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	oldWhole := wholeLoad.Load()
	stub := func(l *providers.Loader, man model.Manifest) model.Snapshot {
		enteredOnce.Do(func() { close(entered) })
		<-release
		return (*oldWhole)(l, man)
	}
	wholeLoad.Store(&stub)
	t.Cleanup(func() { wholeLoad.Store(oldWhole) })

	type claimOut struct {
		res resumeResult
		err error
	}
	outCh := make(chan claimOut, 1)
	go func() {
		r, err := e.s.claimResume(run, resumeClaim{Error: at.Add(-time.Hour).Format(time.RFC3339Nano)})
		outCh <- claimOut{r, err}
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("claimResume did not enter fallback wholeLoad on truncated transcript")
	}

	// e.mu MUST be unlocked while wholeLoad is running.
	lockDone := make(chan struct{})
	go func() {
		en.mu.Lock()
		en.mu.Unlock()
		close(lockDone)
	}()
	select {
	case <-lockDone:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("claimResume held e.mu across fallback wholeLoad")
	}

	close(release)
	out := <-outCh
	if out.err != nil || out.res.Reason != "stale" {
		t.Fatalf("rebuild claimResume = (%+v, %v), want reason=stale", out.res, out.err)
	}
	en.mu.Lock()
	gotMeta, ok = en.metadata["resume-w1"]
	en.mu.Unlock()
	if !ok || gotMeta.Name != "rebuilt-name" || gotMeta.Status != providers.TaskDone {
		t.Fatalf("claimResume rebuild left e.metadata desynchronized: ok=%v meta=%+v", ok, gotMeta)
	}
}
