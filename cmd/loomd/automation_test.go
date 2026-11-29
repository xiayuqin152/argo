package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/automation"
	"loom/internal/server"
)

func TestE2EAutomationSettingsAreOffAndFullyWired(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))
	var state automation.Status
	if code := e.api("GET", "/api/automation/settings", nil, &state); code != 200 {
		t.Fatal(code)
	}
	if state.CrossReview || state.FailureFeedback {
		t.Fatal("automation must start disabled")
	}
	if state.Unavailable.CrossReview != "" || state.Unavailable.FailureFeedback != "" {
		t.Fatalf("integration gaps: %+v", state)
	}
	if code := e.api("PUT", "/api/automation/settings", map[string]bool{"failureFeedback": true}, &state); code != 200 || !state.FailureFeedback {
		t.Fatal(code)
	}
	if code := e.api("PUT", "/api/automation/settings", map[string]bool{"crossReview": true}, &state); code != 200 || !state.CrossReview {
		t.Fatal(code, state)
	}
	if code := e.api("PUT", "/api/automation/settings", map[string]bool{"failureFeedback": false}, &state); code != 200 {
		t.Fatal(code)
	}
	path := filepath.Join(e.base, "config", "loom", "automation.json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("settings not saved privately: %v %v", info, err)
	}
}

func mustLoomd(t *testing.T, e *e2e, args ...string) string {
	t.Helper()
	out, err := e.loomd(args...)
	if err != nil {
		t.Fatalf("argo %v: %v %s", args, err, out)
	}
	return out
}

func TestAutomationBranchOwnerRequiresUniqueExactCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "runtime"))
	repo := filepath.Join(base, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "-q", "-b", "feature", repo)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	branch := automation.Branch{WS: "ws", Repo: repo, Name: "feature"}
	view := func(id, cwd string) server.AgentSnapshot {
		return server.AgentSnapshot{Manifest: model.Manifest{ID: id, WorkspaceID: "ws", CWD: cwd}, Snapshot: model.Snapshot{Agents: []model.Agent{{Status: model.Active}}}}
	}
	views := []server.AgentSnapshot{view("outside-nongit-agent", base), view("owner", repo)}
	if owner, err := ownerInSnapshots(context.Background(), repo, branch, views); err != nil || owner != "owner" {
		t.Fatalf("owner: %q %v", owner, err)
	}
	views = append(views, view("another", repo))
	if _, err := ownerInSnapshots(context.Background(), repo, branch, views); err == nil || !strings.Contains(err.Error(), "多个") {
		t.Fatal(err)
	}
	branch.Name = "wrong-branch"
	if _, err := ownerInSnapshots(context.Background(), repo, branch, views[:2]); err == nil {
		t.Fatal("wrong-branch owner selected")
	}
	branch.Name = "feature"
	views[1].Snapshot.Agents[0].Interrupted = true
	if _, err := ownerInSnapshots(context.Background(), repo, branch, views[:2]); err == nil {
		t.Fatal("interrupted owner selected")
	}
}
