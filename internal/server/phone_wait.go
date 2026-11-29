package server

import (
	"loom/internal/agent/state"
	"loom/internal/phone"
)

// withPhoneWaits projects a refused phone input into the same waiting category
// as a native question or browser ask-user. The Mac notifier deduplicates the
// stable question ID; no phone-specific notification channel is needed.
func withPhoneWaits(v teamView, run string, waits []phone.AgentWait) teamView {
	if len(waits) == 0 {
		return v
	}
	first := waits[0]
	v.View = state.View{State: state.Waiting, Text: first.Message, StateStartedAt: first.Started,
		Unread: v.Unread, Attention: state.Attention(state.Waiting, v.Unread, first.Started, first.Started)}
	v.Stuck = nil
	out := make([]askView, 0, len(waits)+len(v.Asks))
	for _, w := range waits {
		out = append(out, askView{QuestionID: w.ID, Run: run, Kind: "phone", Text: w.Message,
			Options: []string{}, At: w.Started, TerminalOnly: "请在手机窗格点「交还」，或等自动交还"})
	}
	v.Asks = append(out, v.Asks...)
	return v
}
