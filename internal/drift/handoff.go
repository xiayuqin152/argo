package drift

import "time"

// Handoff report states. The board reports the last lossless ptyd handoff
// on this host, compared by real terminal IDs and Agent runs before and
// after; unknown, partial and canceled outcomes are never shown as success
// or as "all terminals ended".
const (
	HandoffQueued    = "queued"
	HandoffRunning   = "running"
	HandoffPreserved = "preserved"
	HandoffPartial   = "partial"
	HandoffUnknown   = "unknown"
	HandoffCanceled  = "canceled"
	HandoffFailed    = "failed"
)

// HandoffReport is the last lossless ptyd handoff observed by this serve.
// BeforeTerminals/BeforeAgents count the live terminals and Agent runs on
// this host when the handoff started; KeptTerminals/KeptAgents count those
// still present on the same host afterwards.
type HandoffReport struct {
	Status          string    `json:"status"`
	At              time.Time `json:"at"`
	BeforeTerminals int       `json:"beforeTerminals"`
	KeptTerminals   int       `json:"keptTerminals"`
	BeforeAgents    int       `json:"beforeAgents"`
	KeptAgents      int       `json:"keptAgents"`
	Reason          string    `json:"reason,omitempty"`
}

// SetHandoff replaces the last handoff report. The board keeps a copy.
func (b *Board) SetHandoff(r *HandoffReport) {
	if b == nil {
		return
	}
	var cp *HandoffReport
	if r != nil {
		c := *r
		c.At = time.Now().UTC()
		cp = &c
	}
	b.mu.Lock()
	b.handoff = cp
	b.mu.Unlock()
}

// Handoff returns a copy of the last handoff report, nil before any.
func (b *Board) Handoff() *HandoffReport {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.handoff == nil {
		return nil
	}
	c := *b.handoff
	return &c
}
