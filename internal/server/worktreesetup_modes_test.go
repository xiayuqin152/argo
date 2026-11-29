package server

import (
	"net/http"
	"testing"

	"loom/internal/worktreesetup"
)

func TestWorktreeSetupSharedConfigRequiresExplicitConfirmation(t *testing.T) {
	if isolate(t) {
		return
	}
	e, _, repo := setupTestEnv(t)
	body := map[string]any{
		"repo": repo, "copy": []string{"node_modules"},
		"copyModes": map[string]string{"node_modules": string(worktreesetup.CopyModeShared)},
	}
	w := e.do(http.MethodPut, "/api/worktree-setup", body, bearer)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed shared config: %d %s", w.Code, w.Body)
	}
	body["sharedConfirmed"] = []string{"node_modules"}
	var saved struct {
		Config worktreesetup.Config `json:"config"`
	}
	e.api(http.MethodPut, "/api/worktree-setup", body, &saved)
	if saved.Config.CopyModes["node_modules"] != worktreesetup.CopyModeShared || len(saved.Config.SharedConfirmed) != 1 {
		t.Fatalf("saved shared config: %+v", saved.Config)
	}
}
