package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/testisolate"
)

// TestE2ETaskStartTierOnly drives the real binary without a server. --tier
// alone must select the tier's profile and model; a missing role/CLI/tier
// remains a usage error (exit 2). The fake codex records its argv and returns
// a valid argo-task result so task wait can finish.
func TestE2ETaskStartTierOnly(t *testing.T) {
	e := newE2E(t)
	bin, home, repo := filepath.Join(e.base, "bin"), filepath.Join(e.base, "home"), filepath.Join(e.base, "repo")
	workloadRepo(t, repo)
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin)
	cfg := `{"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"Tier Codex","command":"codex","engine":"codex"}]}`
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	tiers := `{"version":1,"tiers":[{"id":"engineering","cli":"Tier Codex","model":"gpt-6.1-sol","rank":2,"quota":"unknown","speed":"medium","strengths":"","weaknesses":"","suitable":""}]}`
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "model-tiers.json"), []byte(tiers), 0600); err != nil {
		t.Fatal(err)
	}
	frame := e2eTaskFrame("result", map[string]any{"report": e2eTaskReport()})
	stream := teamLines(t,
		map[string]any{"type": "thread.started", "thread_id": "th-tier"},
		map[string]any{"type": "item.completed", "item": map[string]any{"id": "answer", "type": "agent_message", "text": frame}},
		map[string]any{"type": "turn.completed"})
	if err := os.WriteFile(filepath.Join(home, "tier-stream"), []byte(stream), 0600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$HOME/tier-args\"\ncat >/dev/null\ncat \"$HOME/tier-stream\"\n"
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	prompt := filepath.Join(e.base, "prompt.md")
	if err := os.WriteFile(prompt, []byte("tier-only fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Parallel()

	out, code := e.loomdIn(nil, "task", "start", "--tier", "engineering", "-w", repo, "-f", prompt)
	if code != 0 {
		t.Fatalf("tier-only task start: %d %s", code, out)
	}
	id := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	if id == "" {
		t.Fatalf("no execution id: %s", out)
	}
	t.Cleanup(func() { e.loomdIn(nil, "task", "stop", id) })
	if out, code := e.loomdIn(nil, "task", "wait", id, "--timeout", "30"); code != 0 {
		t.Fatalf("tier-only task wait: %d %s", code, out)
	}
	args, err := os.ReadFile(filepath.Join(home, "tier-args"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "-m\ngpt-6.1-sol\n") {
		t.Fatalf("tier model not passed to the CLI: %q", args)
	}
	metaBytes, err := os.ReadFile(filepath.Join(e.state, "loom", "tasks", id, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta providers.TaskMeta
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Model != "gpt-6.1-sol" || meta.Profile != "Tier Codex" || meta.CLI != "codex" {
		t.Fatalf("task meta lost tier selection: %+v", meta)
	}
	// No role, CLI or tier stays a usage error.
	if out, code := e.loomdIn(nil, "task", "start", "-w", repo, "-f", prompt); code != 2 || !strings.Contains(out, "--role, --cli or --tier is required") {
		t.Fatalf("missing selector: %d %s", code, out)
	}
}
