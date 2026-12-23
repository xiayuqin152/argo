package model

import "time"

// TerminalAgentIdentity binds deferred input and native reads to one
// CLI incarnation and conversation. Managed Agents use their authoritative
// run in place of the foreground process evidence.
// Started is absolute: Linux's Start token is relative to the current boot.
type TerminalAgentIdentity struct {
	Run     string    `json:"run,omitempty"`
	Engine  string    `json:"engine"`
	PID     int       `json:"pid"`
	Start   string    `json:"start"`
	Started time.Time `json:"started"`
	Session string    `json:"session"`
}

func (i TerminalAgentIdentity) Valid() bool {
	return i.Engine != "" && i.Session != "" && (i.Run != "" || i.PID > 0 && i.Start != "" && !i.Started.IsZero())
}

// Matches rejects absent identities as well as process or session changes.
// Readers and automatic writers use the same complete comparison.
func (i TerminalAgentIdentity) Matches(current TerminalAgentIdentity) bool {
	return i.Valid() &&
		i.Run == current.Run &&
		i.Engine == current.Engine &&
		i.PID == current.PID &&
		i.Start == current.Start &&
		i.Session == current.Session &&
		i.Started.Equal(current.Started)
}
