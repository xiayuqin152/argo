package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// FT40-03: GET /api/agents/job-commands merges one job's calls from the
// workspace's live runs and the runs that ended within 24 hours, by time,
// each named after its Agent; older runs, other workspaces and other jobs
// stay out, other engines are counted, and over the run cap only the newest
// runs are read.
func TestJobCommandsAcrossRuns(t *testing.T) {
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
	_, lead := notificationAgent(t, e, ws, a)
	now := time.Now().UTC()
	record := func(o map[string]any) string { b, _ := json.Marshal(o); return string(b) }
	call := func(id, job string, at time.Time, command string) string {
		return record(map[string]any{"type": "assistant", "timestamp": at, "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash",
			"input": map[string]any{"command": "extcli --json gpcp sdp command execute --job-id " + job + " --command " + command}}}}})
	}
	result := func(id string, at time.Time) string {
		return record(map[string]any{"type": "user", "timestamp": at, "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id,
			"content": `{"status":"success","data":{"output":"ok","durationMs":5}}`}}}})
	}
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(a), lead.RootSessionID+".jsonl"), strings.Join([]string{
		call("live-7", "7", now.Add(-time.Minute), `"tail -n 1 a.log"`), result("live-7", now),
		call("live-8", "8", now.Add(-time.Minute), `"ls"`),
	}, "\n")+"\n")
	// Ended runs: a transcript directory with glob characters (read as a
	// literal path), a run past the window, one of another workspace, and a
	// Codex run.
	ended := func(name, wsID, engine string, end time.Time, records ...string) {
		dir := filepath.Join(e.home, "ended", name+"[1]*?")
		transcript := filepath.Join(dir, "s.jsonl")
		write(t, transcript, strings.Join(records, "\n")+"\n")
		m := model.Manifest{Version: 1, ID: store.NewID(), Created: end.Add(-time.Hour), CWD: dir, WorkspaceID: wsID, LaunchID: "L-" + name,
			RootSessionID: "s-" + name, Transcript: transcript, Profile: model.Profile{Engine: engine, Name: "CC"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Exited: &end}); err != nil {
			t.Fatal(err)
		}
	}
	two := now.Add(-2 * time.Hour)
	ended("recent", ws, "claude", two.Add(time.Minute),
		call("old-7", "7", two, `"curl -H 'Authorization: Bearer abcdef123456' x"`), result("old-7", two),
		record(map[string]any{"type": "custom-title", "customTitle": "查 pack"}))
	ended("stale", ws, "claude", now.Add(-25*time.Hour), call("stale-7", "7", now.Add(-26*time.Hour), `"ls"`))
	ended("elsewhere", "other-ws", "claude", two, call("other-7", "7", two, `"ls"`))
	ended("codex", ws, "codex", two)

	get := func() jobCommandsView {
		var v jobCommandsView
		e.api(http.MethodGet, "/api/agents/job-commands?ws="+ws+"&job=7", nil, &v)
		return v
	}
	var v jobCommandsView
	for deadline := time.Now().Add(10 * time.Second); len(v.Commands) < 2 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		v = get()
	}
	got := []string{}
	for _, c := range v.Commands {
		got = append(got, c.ID+"@"+c.Agent)
	}
	want := []string{"old-7@查 pack", "live-7@" + e.s.agents.titleOf(lead.ID)}
	if strings.Join(got, ",") != strings.Join(want, ",") || v.Runs != 2 || v.Cut != 0 || v.Unsupported != 1 {
		t.Fatalf("job 7: %v runs=%d cut=%d unsupported=%d, want %v", got, v.Runs, v.Cut, v.Unsupported, want)
	}
	if !v.Commands[1].Live || v.Commands[0].Live || v.Commands[1].Run != lead.ID {
		t.Fatalf("live marks: %+v", v.Commands)
	}
	if v.Masked != 1 || !v.Commands[0].Masked || strings.Contains(v.Commands[0].Bash, "abcdef123456") {
		t.Fatalf("masking: masked=%d %q", v.Masked, v.Commands[0].Bash)
	}

	defer func(n int) { maxJobRuns = n }(maxJobRuns)
	maxJobRuns = 1 // the live run is the newest
	if v = get(); v.Runs != 1 || v.Cut != 1 || len(v.Commands) != 1 || v.Commands[0].ID != "live-7" {
		t.Fatalf("cap: runs=%d cut=%d %+v", v.Runs, v.Cut, v.Commands)
	}
	for _, q := range []string{"ws=" + ws + "&job=7%3Brm", "ws=" + ws, "job=7"} {
		if w := e.do(http.MethodGet, "/api/agents/job-commands?"+q, nil, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", q, w.Code)
		}
	}
}
