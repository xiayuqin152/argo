package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

const asyncComposer = "• Queued follow-up inputs\n  ? 1 question\n    shift+← to answer\n──────────────────────────────────\n› Ask Codex to do anything\n──────────────────────────────────\n  gpt-5.4 · /tmp/work"
const asyncPanel = "• Queued follow-up inputs\n  选哪个？\n  › 1. A\n    2. B\n    3. Other\n  enter submit   ^] skip   shift+→ main prompt"

func asyncAskFixture(t *testing.T) (*codexAgent, attentionQuestion) {
	t.Helper()
	c := startCodexAgent(t, true)
	c.working()
	c.record("response_item", map[string]any{
		"type": "function_call", "name": "request_user_input_async", "call_id": "ask-1", "arguments": `{"questions":[{"title":"选哪个？","options":["A","B"]}]}`,
	})
	card := waitCard(t, c.e, c.ws, c.run, func(card agentCard) bool { return card.Ask != nil })
	if info, ok := c.e.s.AgentNotice(c.run); !card.Ask.Async || !ok || !info.Async || card.Ask.TerminalOnly != "" {
		t.Fatalf("async card %+v", card.Ask)
	}
	q := waitingQuestion(t, c.e, c.run)
	if q.TerminalOnly != "" || strings.Join(q.Options, "/") != "A/B" {
		t.Fatalf("question %+v", q)
	}
	return c, q
}

func TestCodexAsyncQuestionNativePanel(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, text, want string
		open             bool
	}{
		{"choice", "B", "\x1b[1;2D2", false},
		{"focused", "A", "1", true},
		{"custom", "自选", "\x1b[1;2D\x1b[200~自选\x1b[201~\r", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, q := asyncAskFixture(t)
			old := askScreen
			t.Cleanup(func() { askScreen = old })
			askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
				got := c.ptyInput()
				panel := asyncComposer
				if tc.open || strings.HasPrefix(got, "\x1b[1;2D") {
					panel = asyncPanel
				}
				if strings.Contains(got, "自选") {
					panel = strings.NewReplacer("› 1.", "  1.", "  3. Other", "› 3. 自选").Replace(panel)
				}
				return ptyd.Screen{Lines: strings.Split(panel, "\n")}, nil
			}
			path := "/api/agents/" + c.run + "/reply"
			w := c.e.do(http.MethodPost, path, replyBody(q, tc.text), bearer)
			if w.Code != 200 {
				t.Fatalf("%d %s; input %q", w.Code, w.Body, c.ptyInput())
			}
			if w = c.e.do(http.MethodPost, path, replyBody(q, "B"), bearer); w.Code != 409 {
				t.Fatalf("duplicate accepted: %d", w.Code)
			}
			deadline := time.Now().Add(time.Second)
			for c.ptyInput() != tc.want && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if got := c.ptyInput(); got != tc.want || len(c.nativeCalls()) != 0 {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCodexAsyncQuestionStaleAndFinished(t *testing.T) {
	if isolate(t) {
		return
	}
	c, q := asyncAskFixture(t)
	old := askScreen
	t.Cleanup(func() { askScreen = old })
	askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: strings.Split(strings.Replace(asyncPanel, "选哪个？", "另一题", 1), "\n")}, nil
	}
	path := "/api/agents/" + c.run + "/reply"
	refuse := func() {
		t.Helper()
		if w := c.e.do(http.MethodPost, path, replyBody(q, "A"), bearer); w.Code != 409 {
			t.Fatalf("unsafe reply accepted: %d %s", w.Code, w.Body)
		}
		if c.ptyInput() != "" || len(c.nativeCalls()) != 0 {
			t.Fatal("unverified reply produced input")
		}
		var claims map[string]string
		if err := store.Read(c.run, "question-replies.json", &claims); err == nil && len(claims) > 0 {
			t.Fatalf("stale claim %v", claims)
		}
	}
	refuse()
	c.done()
	card := waitCard(t, c.e, c.ws, c.run, func(card agentCard) bool { return card.Ask != nil && !card.Ask.Async })
	if !card.Ask.FollowUp || card.Ask.QuestionID != q.QuestionID {
		t.Fatalf("follow-up not refreshed: %+v", card.Ask)
	}
	refuse()
	fresh := waitingQuestion(t, c.e, c.run)
	if !fresh.FollowUp {
		t.Fatal("attention snapshot missing follow-up mode")
	}
	body := replyBody(fresh, "B")
	body["followUp"] = true
	c.e.api(http.MethodPost, path, body, nil)
	c.waitNative("> 选哪个？\n\nB")
	if c.ptyInput() != "" {
		t.Fatal("sent keys after task_complete")
	}
	c.record("event_msg", map[string]any{"type": "task_started", "turn_id": "t2"})
	c.record("response_item", map[string]any{
		"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "> 选哪个？\n\nB"}},
	})
	waitCard(t, c.e, c.ws, c.run, func(card agentCard) bool { return card.State == state.Working && card.Ask == nil })
}

func TestCodexRejectedAsyncAskDoesNotStayWaiting(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, false)
	c.working()
	c.record("response_item", map[string]any{
		"type":      "function_call",
		"name":      "request_user_input_async",
		"call_id":   "ask-rejected-1",
		"arguments": `{"questions":[{"title":"Pick an option","options":["A","B"]}]}`,
	})
	waitCard(t, c.e, c.ws, c.run, func(card agentCard) bool { return card.Ask != nil && card.Ask.Async })

	c.record("response_item", map[string]any{
		"type":    "function_call_output",
		"call_id": "ask-rejected-1",
		"output":  `{"accepted":false,"error":"closed"}`,
	})
	c.done()

	card := waitCard(t, c.e, c.ws, c.run, func(card agentCard) bool { return card.State == state.Done && card.Ask == nil })
	if card.State != state.Done || card.Ask != nil {
		t.Fatalf("rejected async ask card = state:%v ask:%+v, want done/nil", card.State, card.Ask)
	}
	if info, ok := c.e.s.AgentNotice(c.run); ok && (info.Question != "" || info.Async) {
		t.Fatalf("rejected async ask still has question notice: %+v", info)
	}
	var snapshot struct {
		Waiting []attentionQuestion `json:"waiting"`
	}
	c.e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	if len(snapshot.Waiting) != 0 {
		t.Fatalf("/api/attention still reports waiting questions: %+v", snapshot.Waiting)
	}
}
