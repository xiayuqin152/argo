package server

import (
	"context"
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
	"loom/internal/agent/state"
	"loom/internal/ptyd"
)

// cli_more 缺口 3: a hand-started claude whose transcript is bound is read by
// the managed parser. Its permission prompt (a BEL while a tool call of the
// running turn waits) is 「等你回答」, not the generic 「已完成」; its
// AskUserQuestion shows the question and the options.
func TestTerminalUnmanagedClaudeNativeState(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	sid := "21111111-2222-3333-4444-555555555555"
	dir := filepath.Join(e.home, ".claude", "projects", providersProjectPath(a))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	record := func(body string) string {
		return `printf '%s\n' "{\"sessionId\":\"` + sid + `\",\"cwd\":\"` + a + `\",\"timestamp\":\"$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)\",` + body + `}" >> "$f"` + "\n"
	}
	esc := func(s string) string { return strings.ReplaceAll(s, `"`, `\"`) }
	script := "#!/bin/sh\nf=" + filepath.Join(dir, sid+".jsonl") + "\n" +
		record(esc(`"type":"user","uuid":"u1","message":{"role":"user","content":"跑一下测试"}`)) +
		record(esc(`"type":"assistant","uuid":"a1","message":{"role":"assistant","model":"kimi-k3","stop_reason":"tool_use","content":[{"type":"tool_use","id":"bash-1","name":"Bash","input":{"command":"go test ./..."}}],"usage":{"input_tokens":10,"output_tokens":2}}`)) +
		"sleep 1\nprintf '\\a'\n" +
		"while [ ! -e \"$HOME/next\" ]; do sleep 0.1; done\n" +
		record(esc(`"type":"user","uuid":"u2","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"bash-1","content":"ok"}]}`)) +
		record(esc(`"type":"assistant","uuid":"a2","message":{"role":"assistant","model":"kimi-k3","stop_reason":"tool_use","content":[{"type":"tool_use","id":"ask-1","name":"AskUserQuestion","input":{"questions":[{"question":"用哪个方案？","options":[{"label":"甲"},{"label":"乙"}]}]}}],"usage":{"input_tokens":12,"output_tokens":2}}`)) +
		"while :; do sleep 1; done\n"
	writeExec(t, filepath.Join(bin, "claude"), script)

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": filepath.Join(bin, "claude") + " --session-id " + sid + "\n",
	}, nil)
	got := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
		return u.Session != nil && u.State == "waiting"
	})
	if got.StateText != "等你回答" || got.Attention != 5 || got.Ask != nil {
		t.Fatalf("permission prompt: %+v", got)
	}
	if got.Usage == nil || got.Usage.Model != "kimi-k3" {
		t.Fatalf("usage = %+v", got.Usage)
	}
	write(t, filepath.Join(e.home, "next"), "")
	got = waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Ask != nil })
	if got.State != "waiting" || got.Ask.Kind != "question" || got.Ask.Text != "用哪个方案？" || strings.Join(got.Ask.Options, ",") != "甲,乙" {
		t.Fatalf("question: %+v %+v", got, got.Ask)
	}
	var attention struct {
		Agents  []attentionAgent    `json:"agents"`
		Waiting []attentionQuestion `json:"waiting"`
		Working int                 `json:"working"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &attention)
	if len(attention.Agents) != 1 || attention.Agents[0].State != state.Waiting || attention.Working != 0 || len(attention.Waiting) != 1 {
		t.Fatalf("native attention state: %+v", attention)
	}
	q := attention.Waiting[0]
	if q.TerminalOnly == "" || q.Question != got.Ask.Text || strings.Join(q.Options, ",") != "甲,乙" {
		t.Fatalf("native manual question must open its terminal: %+v", q)
	}
	// One native call can contain several questions. The terminal's current
	// item, shared by Web and Mac, must rearm after item 1 was viewed.
	screen := "claude-q1.txt"
	oldScreen := askScreen
	askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
		b, err := os.ReadFile(filepath.Join("..", "agent", "providers", "testdata", "dialogs", screen))
		return ptyd.Screen{Lines: strings.Split(string(b), "\n")}, err
	}
	t.Cleanup(func() { askScreen = oldScreen })
	questions := []any{}
	for _, text := range []string{"Which module should change?", "Add a feature flag?", "Where do the tests go?"} {
		questions = append(questions, map[string]any{"question": text, "options": []any{map[string]any{"label": "yes"}, map[string]any{"label": "no"}}})
	}
	f, err := os.OpenFile(filepath.Join(dir, sid+".jsonl"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = json.NewEncoder(f).Encode(map[string]any{"type": "assistant", "uuid": "manual-multi", "sessionId": sid, "cwd": a, "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "manual-multi-call", "name": "AskUserQuestion", "input": map[string]any{"questions": questions}}}}})
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	first := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Ask != nil && u.Ask.Text == "Which module should change?" })
	if !first.Unread {
		t.Fatalf("manual item 1 did not remind: %+v", first)
	}
	var seen terminalView
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/seen", map[string]any{"waitingIDs": first.WaitingIDs}, &seen)
	e.api(http.MethodGet, "/api/attention", nil, &attention)
	if seen.Unmanaged.Unread || attention.Waiting[0].Unread || attention.Waiting[0].QuestionID != first.Ask.QuestionID || attention.Waiting[0].Question != first.Ask.Text {
		t.Fatalf("Web/Mac did not acknowledge the same manual item: %+v %+v", seen.Unmanaged, attention)
	}
	screen = "claude-q2.txt"
	second := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Ask != nil && u.Ask.Text == "Add a feature flag?" })
	e.api(http.MethodGet, "/api/attention", nil, &attention)
	if !second.Unread || second.Ask.QuestionID == first.Ask.QuestionID || !attention.Waiting[0].Unread || attention.Waiting[0].QuestionID != second.Ask.QuestionID || attention.Waiting[0].Question != second.Ask.Text {
		t.Fatalf("next manual item did not rearm consistently: first=%+v second=%+v native=%+v", first, second, attention)
	}
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/seen", map[string]any{"waitingIDs": first.WaitingIDs}, &seen)
	if !seen.Unmanaged.Unread {
		t.Fatalf("late item 1 seen consumed item 2: %+v", seen.Unmanaged)
	}
}

// The rules of manualTerminalState, one by one.
func TestManualTerminalStateRules(t *testing.T) {
	now := time.Now()
	at := func(d time.Duration) time.Time { return now.Add(d) }
	running := model.Snapshot{Agents: []model.Agent{{ID: "s", Status: model.Active, StatusAt: at(-10 * time.Second), Seen: at(-10 * time.Second)}}}
	done := model.Snapshot{Agents: []model.Agent{{ID: "s", Status: model.Complete, StatusAt: at(-10 * time.Second)}}}
	generic := func(info ptyd.Info) terminalState { return genericTerminalState(info, termSignals{}, now) }
	check := func(name string, snap model.Snapshot, info ptyd.Info, want state.State, text string) {
		t.Helper()
		got, _ := manualTerminalState(snap, providers.ManualSession{}, info, termSignals{}, generic(info), now)
		if got.State != want || got.StateText != text {
			t.Errorf("%s: %+v, want %s %s", name, got, want, text)
		}
	}
	bell := ptyd.Info{InputAt: at(-time.Minute), OutputAt: at(-5 * time.Second), BellAt: at(-5 * time.Second)}
	check("bell during a running turn", running, bell, state.Waiting, "等你回答")
	check("notify during a running turn", running, ptyd.Info{InputAt: at(-time.Minute), NotifyAt: at(-5 * time.Second)}, state.Waiting, "等你回答")
	check("bell before the latest record", running, ptyd.Info{InputAt: at(-time.Minute), BellAt: at(-20 * time.Second)}, state.Working, "运行中")
	check("bell answered by the user", running, ptyd.Info{InputAt: at(-time.Second), BellAt: at(-5 * time.Second)}, state.Working, "运行中")
	check("bell after the turn ended", done, bell, state.Done, "已完成")
	check("output after the turn ended", done, ptyd.Info{OutputAt: at(-time.Second)}, state.Done, "已完成")
	question := done
	question.Agents = []model.Agent{done.Agents[0].Clone()}
	question.Agents[0].Entries = []model.Entry{{Role: "assistant", Text: "是否同意终止？", Time: at(-10 * time.Second)}}
	gotPlain, plainAsk := manualTerminalState(question, providers.ManualSession{}, bell, termSignals{}, generic(bell), now)
	if gotPlain.State != state.Waiting || gotPlain.StateText != "等你回答" || plainAsk == nil || plainAsk.Text != "是否同意终止？" || !plainAsk.PlainText {
		t.Fatalf("unanswered final question: %+v %+v", gotPlain, plainAsk)
	}
	question.Agents[0].Interrupted = true
	check("interrupted final question", question, bell, state.Done, "已中断")
	check("no turn yet", model.Snapshot{Agents: []model.Agent{{ID: "s", Status: model.Unknown}}}, bell, state.Done, "已完成")
	asked := model.Snapshot{Agents: []model.Agent{{ID: "s", Status: model.Active, StatusAt: at(-time.Second), Ask: &model.Ask{Kind: "question", Text: "继续吗？", Options: []string{"是", "否"}, At: at(-time.Second)}}}}
	got, ask := manualTerminalState(asked, providers.ManualSession{}, ptyd.Info{}, termSignals{}, terminalState{}, now)
	if got.State != state.Waiting || ask == nil || ask.Text != "继续吗？" || len(ask.Options) != 2 || ask.PlainText {
		t.Fatalf("ask: %+v %+v", got, ask)
	}
	failed := model.Snapshot{Agents: []model.Agent{{ID: "s", Status: model.Failed, Upstream: true, StatusAt: at(-time.Second)}}}
	if got, _ := manualTerminalState(failed, providers.ManualSession{}, bell, termSignals{}, generic(bell), now); got.State != state.Error || got.StateText != "上游出错" {
		t.Fatalf("error: %+v", got)
	}
}

func TestManualInputState(t *testing.T) {
	if isolate(t) {
		return
	}
	now := time.Now()
	old := now.Add(-time.Minute)
	waiting := terminalState{State: state.Waiting, StateText: "等你回答", StateAt: old, Attention: 5}
	done := terminalState{State: state.Done, StateText: "已完成", StateAt: old}
	working := terminalState{State: state.Working, StateText: "运行中", StateAt: old, Attention: 1}
	question := &unmanagedAsk{Kind: "question", Text: "是否同意终止？"}
	permission := &unmanagedAsk{Kind: "permission", Text: "批准 Bash？"}
	busy := ptyd.Screen{Lines: []string{"• Working (13s • esc to interrupt)", "› "}, CursorX: 2, CursorY: 1}
	dialog := ptyd.Screen{Lines: []string{"Do you want to proceed?", "› 1. Yes, proceed", "  2. No", "Esc to cancel"}, CursorX: 4, CursorY: 1}
	idle := ptyd.Screen{Lines: []string{"• 是否同意终止？", "› "}, CursorX: 2, CursorY: 1}
	draft := ptyd.Screen{Lines: []string{"• 是否同意终止？", "› 不用吧"}, CursorX: 8, CursorY: 1}
	for _, tc := range []struct {
		name, engine string
		current      terminalState
		ask          *unmanagedAsk
		screen       ptyd.Screen
		input        time.Time
		err          error
		want         state.State
		keepAsk      bool
	}{
		{"reply before transcript flush", "codex", waiting, question, busy, now, nil, state.Working, false},
		{"done transcript before next user record", "codex", done, nil, busy, now, nil, state.Working, false},
		{"stale blocked OSC", "codex", waiting, nil, busy, now, nil, state.Working, false},
		{"replayed blocked dated by new output", "codex", terminalState{State: state.Waiting, StateAt: now}, nil, busy, old, nil, state.Working, false},
		{"stale done OSC", "codex", done, nil, busy, now, nil, state.Working, false},
		{"permission menu navigation", "codex", waiting, permission, dialog, now, nil, state.Waiting, true},
		{"permission paste", "codex", waiting, nil, dialog, now, nil, state.Waiting, false},
		{"notification answered but dialog remains", "codex", working, nil, dialog, now, nil, state.Waiting, false},
		{"unanswered question", "codex", waiting, question, idle, old, nil, state.Waiting, true},
		{"unanswered question before spinner redraw", "codex", waiting, question, busy, old, nil, state.Waiting, true},
		{"draft not submitted", "codex", waiting, question, draft, now, nil, state.Waiting, true},
		{"empty draft not submitted", "codex", waiting, question, idle, now, nil, state.Waiting, true},
		{"unanswered notification", "codex", waiting, nil, idle, old, nil, state.Waiting, false},
		{"notification without records finishes", "codex", waiting, nil, idle, now, nil, state.Done, false},
		{"screen unavailable", "codex", waiting, question, busy, now, errors.New("screen unavailable"), state.Waiting, true},
		{"completion after reply", "codex", terminalState{State: state.Done, StateAt: now}, nil, busy, old, nil, state.Done, false},
		{"unknown CLI", "other", waiting, nil, busy, now, nil, state.Waiting, false},
		{"claude reply", "claude", waiting, question, ptyd.Screen{Lines: []string{"✻ Thinking… (esc to interrupt)", "❯ "}, CursorX: 2, CursorY: 1}, now, nil, state.Working, false},
		{"claude permission navigation", "claude", waiting, permission, ptyd.Screen{Lines: []string{"Do you want to proceed?", "❯ 1. Yes", "  2. No", "Esc to cancel"}, CursorY: 1}, now, nil, state.Waiting, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer swapResumeScreen(func(*Server, string) (ptyd.Screen, error) { return tc.screen, tc.err })()
			got, ask := new(Server).manualInputState(context.Background(), tc.engine, ptyd.Info{InputAt: tc.input, OutputAt: now}, tc.current, tc.ask, true)
			if got.State != tc.want || (ask != nil) != tc.keepAsk {
				t.Fatalf("state = %+v ask = %+v, want %s keepAsk=%v", got, ask, tc.want, tc.keepAsk)
			}
			if got.State == state.Working && (got.Attention != 1 || got.StateText != "运行中" || !got.StateAt.Equal(tc.input)) {
				t.Fatalf("reply state = %+v", got)
			}
		})
	}
	t.Run("quiet notification-only CLI is still running", func(t *testing.T) {
		defer swapResumeScreen(func(*Server, string) (ptyd.Screen, error) { return busy, nil })()
		info := ptyd.Info{InputAt: old, OutputAt: old.Add(time.Second)}
		gs := genericTerminalState(info, termSignals{}, now)
		got, _ := new(Server).manualInputState(context.Background(), "codex", info, gs, nil, false)
		if got.State != state.Working {
			t.Fatalf("quiet CLI with a live Working indicator: %+v", got)
		}
	})
}
