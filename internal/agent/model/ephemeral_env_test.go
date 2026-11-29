package model

import (
	"testing"
	"time"
)

func TestNoteEphemeralEnvMergesAndOrders(t *testing.T) {
	t0 := time.Date(2026, 10, 14, 6, 0, 0, 0, time.UTC)
	var a Agent
	a.NoteEphemeralEnv(EphemeralEnv{ID: "1001", Deployed: true, Seen: t0})
	a.NoteEphemeralEnv(EphemeralEnv{ID: "1001", ExpiresAt: t0.Add(2 * time.Hour), QueriedAt: t0.Add(time.Minute), Seen: t0.Add(time.Minute)})
	a.NoteEphemeralEnv(EphemeralEnv{ID: "1002", Seen: t0.Add(2 * time.Minute)})
	got := RunEphemeralEnvs([]Agent{a})
	if len(got) != 2 || got[0].ID != "1002" || got[1].ID != "1001" || !got[1].Deployed || got[1].ExpiresAt.IsZero() {
		t.Fatalf("unexpected envs: %+v", got)
	}
}
