package server

import (
	"loom/internal/agent/state"
	"loom/internal/browser"
)

// browserAskText is the waiting run's state line for a pending browser
// ask-user (B-01). The reminder before the deadline says how long is left.
func browserAskText(a browser.AgentAsk) string {
	if a.Reminder {
		return "还剩约 1 分钟，等你在浏览器里操作：" + a.Message
	}
	return "等你在浏览器里操作：" + a.Message
}

// withBrowserAsks shows a run that waits in ask-user as waiting for the user,
// with each request as a question of kind "browser" that names its tab. The
// CLI itself is blocked in that tool call, so its native state (working,
// possibly 「疑似卡住」) says nothing the user can act on. Every consumer of
// team() — cards, the event stream, /api/attention for the Mac shell and the
// message queue's hold — sees the same state. Replies go through the native
// question records only, so a browser question can never be answered by
// typing into the terminal.
func withBrowserAsks(v teamView, run string, asks []browser.AgentAsk) teamView {
	if len(asks) == 0 {
		return v
	}
	first := asks[0]
	v.View = state.View{State: state.Waiting, Text: browserAskText(first), StateStartedAt: first.Started,
		Unread: v.Unread, Attention: state.Attention(state.Waiting, v.Unread, first.Started, first.Started)}
	v.Stuck = nil
	out := make([]askView, 0, len(asks)+len(v.Asks))
	for _, a := range asks {
		out = append(out, askView{QuestionID: a.ID, Run: run, Kind: "browser", Text: browserAskText(a),
			Options: []string{}, At: a.Started, Tab: a.Tab})
	}
	v.Asks = append(out, v.Asks...)
	return v
}

// WakeAgents asks the Agent poll for an immediate pass, so a state that does
// not come from a native record (a browser ask-user) reaches the event
// stream at once.
func (s *Server) WakeAgents() {
	select {
	case s.agents.wake <- struct{}{}:
	default:
	}
}
