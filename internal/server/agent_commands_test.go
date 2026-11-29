package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// FT40-01: GET /api/agents/{run}/commands lists the lead's instance commands
// with credentials masked before they leave loomd, drops the oldest outputs
// over the response cap, and says when the engine's transcript is not read.
func TestAgentCommandsEndpoint(t *testing.T) {
	if isolate(t) {
		return
	}
	providers.ClearCLIRules()
	providers.RegisterCLIRules(providers.CLIRuleSet{
		InstanceCommands: []providers.InstanceCmdRule{{
			QuickTokens: []string{"extcli", "execute"},
			MatchRegex:  `\bextcli\b.*\bexecute\b`,
			JobFlag:     "job-id",
			CommandFlag: "command",
		}},
	})
	t.Cleanup(providers.ClearCLIRules)
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	now := time.Now().UTC()
	record := func(o map[string]any) string { b, _ := json.Marshal(o); return string(b) }
	call := func(id, command string) string {
		return record(map[string]any{"type": "assistant", "timestamp": now, "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash",
			"input": map[string]any{"command": "extcli --json gpcp sdp command execute --job-id 7 --command " + command}}}}})
	}
	result := func(id, output string) string {
		body, _ := json.Marshal(map[string]any{"status": "success", "data": map[string]any{"output": output, "durationMs": 5}})
		return record(map[string]any{"type": "user", "timestamp": now, "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": string(body)}}}})
	}
	transcript := filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(a), m.RootSessionID+".jsonl")
	write(t, transcript, strings.Join([]string{
		call("c1", `"curl -H 'Authorization: Bearer abcdef123456' 'http://x/?token=zzz9'"`), result("c1", "token=secretvalue\nplain line"),
		call("c2", `"tail -n 1 app.log"`), result("c2", strings.Repeat("新", 100)),
	}, "\n")+"\n")
	var v commandsView
	deadline := time.Now().Add(10 * time.Second)
	for len(v.Commands) < 2 && time.Now().Before(deadline) {
		e.api(http.MethodGet, "/api/agents/"+m.ID+"/commands", nil, &v)
		time.Sleep(20 * time.Millisecond)
	}
	if !v.Supported || len(v.Commands) != 2 || v.Masked != 1 || v.Omitted != 0 {
		t.Fatalf("view: supported=%v commands=%d masked=%d omitted=%d", v.Supported, len(v.Commands), v.Masked, v.Omitted)
	}
	c := v.Commands[0]
	for _, s := range []string{c.Bash, c.Command, c.Output, c.Raw} {
		if strings.Contains(s, "abcdef123456") || strings.Contains(s, "zzz9") || strings.Contains(s, "secretvalue") {
			t.Fatalf("a credential left argo: %q", s)
		}
	}
	// The redact rule masks only the header credential (BG434-01): the quote and the URL after it stay.
	if !strings.Contains(c.Output, "plain line") || !strings.Contains(c.Command, "Authorization: Bearer ***' ") {
		t.Fatalf("masking took more than the credential: %q / %q", c.Command, c.Output)
	}
	defer func(n int) { maxCommandsOutput = n }(maxCommandsOutput)
	maxCommandsOutput = 700 // the newest call fits, the older one is left out
	e.api(http.MethodGet, "/api/agents/"+m.ID+"/commands", nil, &v)
	if v.Omitted != 1 || v.Commands[0].Output != "" || !v.Commands[0].Omitted || v.Commands[1].Output == "" || v.Commands[1].Omitted {
		t.Fatalf("cap: omitted=%d first=%q", v.Omitted, v.Commands[0].Output)
	}
	if w := e.do(http.MethodGet, "/api/agents/missing-run/commands", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown run: %d", w.Code)
	}
}

func TestAgentCommandsOtherEngines(t *testing.T) {
	e := newEnv(t)
	m, _ := e.nativeRun(t, "codex-run", nativeRecord("a1", "回答"))
	m.Profile.Engine = "codex"
	if err := store.Write(m.ID, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	v, err := e.s.agents.commands(m.ID)
	if err != nil || v.Supported || len(v.Commands) != 0 {
		t.Fatalf("codex: %+v %v", v, err)
	}
}
