package server

import (
	"net/http"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	agentusage "loom/internal/agent/usage"
)

// FT129-03: the shell's 「等你回答」 panel shows and sorts by the same
// prompt-cache expiry as the pane head, so /api/attention carries it per run;
// a run without one (Codex, an old statusLine) has no field.
func TestAttentionCarriesCacheExpiry(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, cached := notificationAgent(t, e, ws, a)
	_, plain := notificationAgent(t, e, ws, a)
	for _, m := range []model.Manifest{cached, plain} {
		notificationHook(t, m, "PermissionRequest", map[string]any{"tool_name": "Read"})
		waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Waiting })
	}
	expires := time.Now().Add(3 * time.Minute).UTC().Truncate(time.Second)
	if err := store.Write(cached.ID, agentusage.StatusFile, agentusage.Status{Received: time.Now(), Cache: &agentusage.Cache{Warm: true, ExpiresAt: expires}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var snap struct {
			Agents []map[string]any `json:"agents"`
		}
		e.api(http.MethodGet, "/api/attention", nil, &snap)
		got := map[string]any{}
		for _, ag := range snap.Agents {
			got[ag["run"].(string)] = ag["cacheExpiresAt"]
		}
		if got[cached.ID] == expires.Format(time.RFC3339) {
			if v, ok := got[plain.ID]; ok && v != nil {
				t.Fatalf("run without a cache expiry: cacheExpiresAt = %v", v)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("cacheExpiresAt = %v, want %s", got, expires.Format(time.RFC3339))
		}
		time.Sleep(50 * time.Millisecond)
	}
}
