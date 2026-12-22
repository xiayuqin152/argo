package server

import (
	"net/http"
	"strings"
	"testing"

	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

// FT104-03 ②, measured on the real Codex 0.163 TUI: an async question opens
// no dialog. A number key from /reply would be typed into the composer, so
// the reply is refused before any claim or PTY write; the card says whether
// the Agent is still working (async) or has ended its turn.
func TestCodexAsyncQuestionIsNotAnsweredWithDialogKeys(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, false)
	c.working()
	c.record("response_item", map[string]any{
		"type": "function_call", "name": "request_user_input_async", "call_id": "ask-1",
		"arguments": `{"questions":[{"title":"选哪个？","options":["A","B"]}]}`,
	})
	card := waitCard(t, c.e, c.ws, c.run, func(card agentCard) bool { return card.Ask != nil })
	if info, ok := c.e.s.AgentNotice(c.run); !card.Ask.Async || !ok || !info.Async {
		t.Fatalf("a running Agent's async question is not marked: %+v %+v", card.Ask, info)
	}
	var snapshot struct {
		Waiting []attentionQuestion `json:"waiting"`
	}
	c.e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	// BG1-21: no entry offers the reply /reply would refuse.
	if len(snapshot.Waiting) != 1 || !strings.Contains(snapshot.Waiting[0].TerminalOnly, "发消息") {
		t.Fatalf("waiting: %+v", snapshot.Waiting)
	}
	before := c.ptyInput()
	for _, text := range []string{"A", "我自己的回答"} {
		w := c.e.do(http.MethodPost, "/api/agents/"+c.run+"/reply", replyBody(snapshot.Waiting[0], text), bearer)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "发消息") {
			t.Fatalf("%q was not refused: %d %s", text, w.Code, w.Body)
		}
	}
	if got := c.ptyInput(); got != before {
		t.Fatalf("a refused reply reached the terminal: %q", strings.TrimPrefix(got, before))
	}
	var claims map[string]string
	if err := store.Read(c.run, "question-replies.json", &claims); err == nil && len(claims) != 0 {
		t.Fatalf("a refused reply claimed the question: %v", claims)
	}
	c.done()
	card = waitCard(t, c.e, c.ws, c.run, func(card agentCard) bool { return card.Ask != nil && !card.Ask.Async })
	if !strings.Contains(card.Ask.TerminalOnly, "发消息") {
		t.Fatalf("after the turn the card offers a reply /reply refuses: %+v", card.Ask)
	}
	if info, _ := c.e.s.AgentNotice(c.run); info.Async {
		t.Fatal("a question left open after the turn ended still reads as asked while working")
	}
	// The turn ended between reading the question and answering it: the
	// TUI's ⇧← entry is gone, so keys are still the wrong answer.
	if w := c.e.do(http.MethodPost, "/api/agents/"+c.run+"/reply", replyBody(snapshot.Waiting[0], "A"), bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "发消息") {
		t.Fatalf("a reply after the turn ended was not refused: %d %s", w.Code, w.Body)
	}
	if got := c.ptyInput(); got != before {
		t.Fatalf("a reply after the turn ended reached the terminal: %q", strings.TrimPrefix(got, before))
	}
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
