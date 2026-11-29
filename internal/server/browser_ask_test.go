package server

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/state"
	"loom/internal/browser"
)

// B-01: an Agent blocked in browser ask-user is waiting for the user. The
// card, the event identity and the Mac shell's /api/attention snapshot all
// say so, the question names its tab, and the reply endpoint (which types
// into the terminal) never accepts it.
func TestBrowserAskShowsTheRunWaitingWithItsTab(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	var mu sync.Mutex
	asks := map[string][]browser.AgentAsk{}
	// Set before the first subscriber starts the Agent poll.
	e.s.BrowserAsks = func(run string) []browser.AgentAsk {
		mu.Lock()
		defer mu.Unlock()
		return asks[run]
	}
	set := func(run string, list []browser.AgentAsk) {
		mu.Lock()
		asks[run] = list
		mu.Unlock()
		e.s.WakeAgents()
	}
	a, _ := e.repos()
	ws := e.workspace(a)
	term, m := notificationAgent(t, e, ws, a)
	before := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State != "" })
	if before.State == state.Waiting {
		t.Fatalf("fixture already waiting: %+v", before.View)
	}

	started := time.Now().UTC().Truncate(time.Millisecond)
	set(m.ID, []browser.AgentAsk{{ID: "browser-1", Tab: "t3", Message: "请完成登录", Started: started, Deadline: started.Add(10 * time.Minute)}})
	card := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Waiting })
	if card.Ask == nil || card.Ask.Kind != "browser" || card.Ask.Tab != "t3" || card.Ask.QuestionID != "browser-1" || card.Ask.Text != "等你在浏览器里操作：请完成登录" {
		t.Fatalf("card ask: %+v", card.Ask)
	}
	if card.Text != "等你在浏览器里操作：请完成登录" || card.Attention != 5 || card.Stuck != nil {
		t.Fatalf("card view: %+v stuck=%v", card.View, card.Stuck)
	}

	var snapshot struct {
		Waiting []attentionQuestion `json:"waiting"`
		Agents  []attentionAgent    `json:"agents"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	if len(snapshot.Waiting) != 1 || snapshot.Waiting[0].Kind != "browser" || snapshot.Waiting[0].Tab != "t3" ||
		snapshot.Waiting[0].QuestionID != "browser-1" || snapshot.Waiting[0].Terminal != term.ID || snapshot.Waiting[0].Question != "等你在浏览器里操作：请完成登录" {
		t.Fatalf("attention waiting: %+v", snapshot.Waiting)
	}
	if len(snapshot.Agents) != 1 || snapshot.Agents[0].State != state.Waiting || !snapshot.Agents[0].StateStartedAt.Equal(started) {
		t.Fatalf("attention agents: %+v", snapshot.Agents)
	}

	// FT132-01 ③: off-machine notices know it is a browser ask.
	if info, ok := e.s.AgentNotice(m.ID); !ok || !info.Browser || info.Question != "等你在浏览器里操作：请完成登录" {
		t.Fatalf("notice info: %+v %v", info, ok)
	}

	// A browser question cannot be answered by typing into the terminal.
	if w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/reply", map[string]any{"terminal": term.ID, "questionID": "browser-1", "text": "好了"}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("reply to a browser question: %d %s", w.Code, w.Body)
	}
	waitNotificationInput(t, e, m.ID, "")

	// The reminder keeps the state but changes the question identity, and so
	// the event the Mac shell refreshes on.
	v, err := e.s.agents.team(m.ID, term.ID)
	if err != nil {
		t.Fatal(err)
	}
	first := newAgentEvent(m.ID, ws, v)
	set(m.ID, []browser.AgentAsk{{ID: "browser-1.remind", Tab: "t3", Message: "请完成登录", Started: started, Deadline: started.Add(10 * time.Minute), Reminder: true}})
	card = waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.Ask != nil && c.Ask.QuestionID == "browser-1.remind" })
	if card.State != state.Waiting || card.Ask.Text != "还剩约 1 分钟，等你在浏览器里操作：请完成登录" {
		t.Fatalf("reminder card: %+v ask=%+v", card.View, card.Ask)
	}
	if v, err = e.s.agents.team(m.ID, term.ID); err != nil {
		t.Fatal(err)
	}
	if second := newAgentEvent(m.ID, ws, v); first.sameAs(second) || second.BrowserAsk != "browser-1.remind" {
		t.Fatalf("reminder event identity: %+v then %+v", first, second)
	}

	set(m.ID, nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == before.State && (c.Ask == nil || c.Ask.Kind != "browser") })
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	if len(snapshot.Waiting) != 0 {
		t.Fatalf("ended ask still waiting: %+v", snapshot.Waiting)
	}
}
