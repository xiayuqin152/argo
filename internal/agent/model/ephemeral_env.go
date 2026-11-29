package model

import (
	"sort"
	"time"
)

// EphemeralEnv is an ephemeral test environment an agent's CLI calls named.
// Everything comes from those calls and their output: Argo never queries,
// renews or releases an environment itself.
type EphemeralEnv struct {
	ID string `json:"id"`
	// ExpiresAt is the expiry the agent last read; QueriedAt is when it read
	// it. Both are zero until the agent reads one.
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
	QueriedAt time.Time `json:"queriedAt,omitzero"`
	// Deployed: a deploy call of this agent reported the id. Renewed: it
	// renewed the environment. Released: its release call returned without an
	// error. Expired: a lifetime reading said expired.
	Deployed bool `json:"deployed,omitempty"`
	Renewed  bool `json:"renewed,omitempty"`
	Released bool `json:"released,omitempty"`
	Expired  bool `json:"expired,omitempty"`
	// PressUntil is when the agent's latest load test on the environment ends.
	PressUntil time.Time `json:"pressUntil,omitzero"`
	Seen       time.Time `json:"seen"` // latest call naming it
}

// maxEphemeralEnvs bounds the environments kept per agent; least recently named go.
const maxEphemeralEnvs = 16

// NoteEphemeralEnv merges what one call said about an environment into the agent.
func (a *Agent) NoteEphemeralEnv(e EphemeralEnv) {
	if e.ID == "" {
		return
	}
	for i := range a.EphemeralEnvs {
		if a.EphemeralEnvs[i].ID == e.ID {
			a.EphemeralEnvs[i] = mergeEphemeralEnv(a.EphemeralEnvs[i], e)
			return
		}
	}
	a.EphemeralEnvs = append(a.EphemeralEnvs, e)
	if len(a.EphemeralEnvs) > maxEphemeralEnvs {
		sort.SliceStable(a.EphemeralEnvs, func(i, j int) bool { return a.EphemeralEnvs[i].Seen.After(a.EphemeralEnvs[j].Seen) })
		a.EphemeralEnvs = a.EphemeralEnvs[:maxEphemeralEnvs]
	}
}

func mergeEphemeralEnv(a, b EphemeralEnv) EphemeralEnv {
	if b.QueriedAt.After(a.QueriedAt) {
		a.ExpiresAt, a.QueriedAt = b.ExpiresAt, b.QueriedAt
		a.Expired = b.Expired
	} else if b.QueriedAt.Equal(a.QueriedAt) {
		a.Expired = a.Expired || b.Expired
	}
	if b.PressUntil.After(a.PressUntil) {
		a.PressUntil = b.PressUntil
	}
	if b.Seen.After(a.Seen) {
		a.Seen = b.Seen
	}
	a.Deployed = a.Deployed || b.Deployed
	a.Renewed = a.Renewed || b.Renewed
	a.Released = a.Released || b.Released
	return a
}

// RunEphemeralEnvs returns the ephemeral environments of all of a run's agents,
// merged by id and ordered by when they were last named, latest first.
func RunEphemeralEnvs(agents []Agent) []EphemeralEnv {
	var all Agent
	for _, a := range agents {
		for _, e := range a.EphemeralEnvs {
			all.NoteEphemeralEnv(e)
		}
	}
	sort.SliceStable(all.EphemeralEnvs, func(i, j int) bool { return all.EphemeralEnvs[i].Seen.After(all.EphemeralEnvs[j].Seen) })
	return all.EphemeralEnvs
}
