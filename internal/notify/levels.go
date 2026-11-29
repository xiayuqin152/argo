package notify

import "loom/internal/agent/model"

// Notification levels (FT18-01) decide per Agent what a channel sends. The
// Mac shell keeps its own copy of Personal next to the D54/D57/D58 timing
// rules (LoomKit AgentNotificationSettings.applying); the shared fixture
// mac/Tests/LoomKitTests/Fixtures/notify-levels.json pins both.

// Personal resolves the two switches of a channel that reaches the user
// personally: the Mac shell, and the Feishu private chat of U170. That
// channel calls it with the run's effective level (AgentInfo.Notify) and the
// user's two global switches. 「做完也通知我」 turns both on; 「只在需要我时通知」
// keeps the needs-you class (questions, errors, a stopped continuation) and
// drops done: blocking events are never muted per Agent.
func Personal(level string, needsYou, done bool) (bool, bool) {
	switch level {
	case model.NotifyAll:
		return true, true
	case model.NotifyNeeds:
		return true, false
	}
	return needsYou, done
}

// SharedAllows reports whether a shared target (a group bot, a generic
// webhook: the v1.39 targets) may send event for an Agent at level. Such a
// target has its own event list; a per-Agent level only ever narrows it, so
// 「做完也通知我」 on one Agent never starts sending to a team chat.
func SharedAllows(level, event string) bool {
	return !(level == model.NotifyNeeds && (event == EventTaskDone || event == EventAgentDone))
}
