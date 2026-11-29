package server

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/state"
	"loom/internal/phone"
)

// A phone hand-back wait rides the existing waiting snapshot. Countdown text
// can advance without changing its identity and posting another notification.
func TestPhoneWaitUsesWaitingAttentionWithoutRepeatIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	var mu sync.Mutex
	waits := map[string][]phone.AgentWait{}
	e.s.PhoneWaits = func(run string) []phone.AgentWait {
		mu.Lock()
		defer mu.Unlock()
		return waits[run]
	}
	set := func(run string, list []phone.AgentWait) {
		mu.Lock()
		waits[run] = list
		mu.Unlock()
		e.s.WakeAgents()
	}
	a, _ := e.repos()
	ws := e.workspace(a)
	term, m := notificationAgent(t, e, ws, a)
	before := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State != "" })
	started := time.Now().UTC().Truncate(time.Millisecond)
	message := "你在手动操作手机；最近一次输入距今 42 秒，预计 258 秒后自动交还。打开手机窗格点「交还」可立即交还。"
	set(m.ID, []phone.AgentWait{{ID: "phone-wait-1", Run: m.ID, Message: message, Started: started}})
	card := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Waiting })
	if card.Ask == nil || card.Ask.Kind != "phone" || card.Ask.QuestionID != "phone-wait-1" || card.Ask.TerminalOnly == "" || card.Text != message {
		t.Fatalf("phone wait card: %+v", card)
	}
	var snapshot struct {
		Waiting []attentionQuestion `json:"waiting"`
		Agents  []attentionAgent    `json:"agents"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	if len(snapshot.Waiting) != 1 || snapshot.Waiting[0].Kind != "phone" || snapshot.Waiting[0].QuestionID != "phone-wait-1" ||
		snapshot.Waiting[0].Terminal != term.ID || snapshot.Waiting[0].Question != message || snapshot.Waiting[0].TerminalOnly == "" {
		t.Fatalf("phone attention: %+v", snapshot.Waiting)
	}
	if len(snapshot.Agents) != 1 || snapshot.Agents[0].State != state.Waiting || !snapshot.Agents[0].StateStartedAt.Equal(started) {
		t.Fatalf("phone attention agents: %+v", snapshot.Agents)
	}
	if info, ok := e.s.AgentNotice(m.ID); !ok || info.Question != message {
		t.Fatalf("phone notice: %+v %v", info, ok)
	}
	v, err := e.s.agents.team(m.ID, term.ID)
	if err != nil {
		t.Fatal(err)
	}
	first := newAgentEvent(m.ID, ws, v)
	if first.PhoneWait != "phone-wait-1" {
		t.Fatalf("phone wait event identity: %+v", first)
	}
	set(m.ID, []phone.AgentWait{{ID: "phone-wait-1", Run: m.ID, Message: "你在手动操作手机；预计 197 秒后自动交还。", Started: started}})
	v, err = e.s.agents.team(m.ID, term.ID)
	if err != nil {
		t.Fatal(err)
	}
	if second := newAgentEvent(m.ID, ws, v); !first.sameAs(second) {
		t.Fatalf("countdown created another notification identity: %+v then %+v", first, second)
	}
	set(m.ID, nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == before.State && (c.Ask == nil || c.Ask.Kind != "phone") })
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	if len(snapshot.Waiting) != 0 {
		t.Fatalf("handed-back phone still waiting: %+v", snapshot.Waiting)
	}
}
