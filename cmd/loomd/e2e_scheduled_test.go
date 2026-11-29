package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/testisolate"
)

// v1.32 scheduled tasks through the real binary: a one-minute cron item is
// driven by an injected clock and the authenticated test hook, so the test
// never waits a wall-clock minute. The fake Claude CLI is the same fixture
// other task e2e tests use; no real model or gateway is called.
func TestE2EScheduledAgentAndShell(t *testing.T) {
	e := newE2E(t)
	bin, rec := filepath.Join(e.base, "bin"), filepath.Join(e.base, "rec")
	fakeScheduledAgent(t, bin, rec)
	t.Parallel()
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin)
	// The dispatch limits are at 100 % as in every e2e test that starts tasks
	// (e2eGatewayConfig): a round the machine's load held back would leave a
	// queue waker running, and the test never waits for the rounds after the
	// first agent one.
	cfg := `{"gateway":{"listen":"127.0.0.1:0"},"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"Sched","command":"schedcc","engine":"claude"}]}`
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	// A fixed clock plus the test-only tick endpoint: enabling stores this
	// cursor, and the tick at the next minute is the only scheduled round.
	base := time.Now().UTC().Truncate(time.Minute)
	e.env = append(e.env,
		"LOOM_SCHEDULE_TEST_NOW="+base.Format(time.RFC3339),
		"LOOM_SCHEDULE_TEST_HOOK=1")
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))

	proj := filepath.Join(e.base, "home", "proj")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("sched", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var workspaces []struct {
		ID        string `json:"id"`
		ProjectID string `json:"projectId"`
	}
	e.api(http.MethodGet, "/api/workspaces", nil, &workspaces)
	var projectID string
	for _, w := range workspaces {
		if w.ID == ws.ID {
			projectID = w.ProjectID
		}
	}
	if projectID == "" {
		t.Fatal("workspace has no project")
	}

	type item struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
	}
	create := func(body map[string]any) item {
		t.Helper()
		var it item
		if c := e.api(http.MethodPost, "/api/scheduled/tasks", body, &it); c != http.StatusOK {
			t.Fatalf("create scheduled task: %d", c)
		}
		if it.Enabled {
			t.Fatal("a new scheduled task must be disabled")
		}
		var enabled item
		if c := e.api(http.MethodPut, "/api/scheduled/tasks/"+it.ID, map[string]any{"enabled": true}, &enabled); c != http.StatusOK || !enabled.Enabled {
			t.Fatalf("enable: %d %+v", c, enabled)
		}
		return it
	}
	agent := create(map[string]any{
		"name": "CI 巡检", "cron": "* * * * *", "projectId": projectID, "workspaceId": ws.ID, "dir": proj,
		"mode": "agent", "cli": "Sched", "autonomy": "readonly", "prompt": "检查 CI 并汇总", "notify": "always",
	})
	shell := create(map[string]any{
		"name": "巡检脚本", "cron": "* * * * *", "projectId": projectID, "workspaceId": ws.ID, "dir": proj,
		"mode": "shell", "command": "printf ok > shell-ran", "notify": "always",
	})
	// A target outside the workspace is refused before anything is stored.
	var badItem map[string]any
	if c := e.api(http.MethodPost, "/api/scheduled/tasks", map[string]any{
		"name": "越界", "cron": "* * * * *", "projectId": projectID, "workspaceId": ws.ID, "dir": "/",
		"mode": "shell", "command": "true",
	}, &badItem); c != http.StatusUnprocessableEntity {
		t.Fatalf("outside target status = %d", c)
	}

	// Preview comes from the daemon's parser and uses the injected local clock.
	var preview struct {
		Next     []time.Time `json:"next"`
		Timezone string      `json:"timezone"`
	}
	if c := e.api(http.MethodPost, "/api/scheduled/preview", map[string]any{"cron": "*/5 * * * *"}, &preview); c != http.StatusOK || len(preview.Next) != 5 {
		t.Fatalf("preview: %d %+v", c, preview)
	}
	var bad map[string]any
	if c := e.api(http.MethodPost, "/api/scheduled/preview", map[string]any{"cron": "bad"}, &bad); c != http.StatusBadRequest {
		t.Fatalf("invalid cron status = %d", c)
	}

	at := base.Add(time.Minute)
	if c := e.api(http.MethodPost, "/api/scheduled/_test/tick", map[string]any{"at": at}, nil); c != http.StatusOK {
		t.Fatalf("tick: %d", c)
	}
	// Repeating the same plan must not dispatch a second round.
	if c := e.api(http.MethodPost, "/api/scheduled/_test/tick", map[string]any{"at": at}, nil); c != http.StatusOK {
		t.Fatalf("duplicate tick: %d", c)
	}

	type run struct {
		ID         string    `json:"id"`
		ItemID     string    `json:"itemId"`
		Plan       time.Time `json:"plan"`
		Status     string    `json:"status"`
		TaskID     string    `json:"taskId"`
		TerminalID string    `json:"terminalId"`
		Summary    string    `json:"summary"`
		Error      string    `json:"error"`
	}
	waitRun := func(itemID string, want string) run {
		t.Helper()
		var last []run
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			var body struct {
				Runs []run `json:"runs"`
			}
			if c := e.api(http.MethodGet, "/api/scheduled/tasks/"+itemID+"/runs", nil, &body); c != http.StatusOK {
				t.Fatalf("runs: %d", c)
			}
			last = body.Runs
			for _, r := range body.Runs {
				if r.Status == want {
					return r
				}
			}
		}
		log, _ := os.ReadFile(filepath.Join(e.base, "state", "loom", "loomd.log"))
		t.Fatalf("run for %s never reached %s; runs=%+v:\n%s", itemID, want, last, log)
		return run{}
	}
	agentRun := waitRun(agent.ID, "done")
	if agentRun.TaskID == "" || !agentRun.Plan.Equal(at) || agentRun.Summary != "CI 全绿" {
		t.Fatalf("agent run = %+v", agentRun)
	}
	shellRun := waitRun(shell.ID, "done")
	if shellRun.TerminalID == "" || shellRun.Summary != "退出码 0" {
		t.Fatalf("shell run = %+v", shellRun)
	}
	if b, err := os.ReadFile(filepath.Join(proj, "shell-ran")); err != nil || string(b) != "ok" {
		t.Fatalf("shell command did not run: %q %v", b, err)
	}
	// Exactly one agent round: the duplicate tick was rejected by the plan key.
	var tasks string
	tasks, _ = e.loomdIn(nil, "task", "list")
	if n := strings.Count(tasks, "定时 · CI 巡检"); n != 1 {
		t.Fatalf("agent rounds = %d:\n%s", n, tasks)
	}
	// The task launcher enforced readonly, not a prompt-only claim.
	args := argsContaining(t, rec, "--print")
	if strings.Contains(args, "bypassPermissions") {
		t.Fatalf("scheduled agent escaped readonly: %s", args)
	}
	if !strings.Contains(args, "dontAsk") {
		t.Fatalf("scheduled agent did not use the readonly permission mode: %s", args)
	}
	// No terminal was restarted for the shell: it is the task's own background
	// terminal, recorded by id.
	var term struct {
		ID       string `json:"id"`
		Alive    bool   `json:"alive"`
		ExitCode *int   `json:"exitCode"`
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+shellRun.TerminalID, nil, &term); c != http.StatusOK || term.Alive || term.ExitCode == nil || *term.ExitCode != 0 {
		t.Fatalf("shell terminal = %d %+v", c, term)
	}
	// Three shell rounds keep exactly one terminal: earlier exited terminals
	// are removed before the next round starts.
	doneRuns := func(itemID string, want int) []run {
		t.Helper()
		var last []run
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			var body struct {
				Runs []run `json:"runs"`
			}
			if c := e.api(http.MethodGet, "/api/scheduled/tasks/"+itemID+"/runs", nil, &body); c != http.StatusOK {
				t.Fatalf("runs: %d", c)
			}
			last = body.Runs
			done := 0
			for _, r := range body.Runs {
				if r.Status == "done" {
					done++
				}
			}
			if done >= want {
				return body.Runs
			}
		}
		t.Fatalf("shell done rounds never reached %d: %+v", want, last)
		return nil
	}
	for round := 2; round <= 3; round++ {
		at = at.Add(time.Minute)
		if c := e.api(http.MethodPost, "/api/scheduled/_test/tick", map[string]any{"at": at}, nil); c != http.StatusOK {
			t.Fatalf("tick %d: %d", round, c)
		}
		doneRuns(shell.ID, round)
	}
	runs := doneRuns(shell.ID, 3)
	ids := map[string]bool{}
	for _, r := range runs {
		if r.TerminalID != "" {
			ids[r.TerminalID] = true
		}
	}
	if len(ids) != 3 {
		t.Fatalf("shell rounds reused a terminal: %+v", runs)
	}
	var terms []struct {
		ID string `json:"id"`
	}
	if c := e.api(http.MethodGet, "/api/terminals?ws="+ws.ID, nil, &terms); c != http.StatusOK {
		t.Fatalf("terminals: %d", c)
	}
	if len(terms) != 1 || terms[0].ID != runs[0].TerminalID {
		t.Fatalf("shell terminals = %+v, latest run = %+v", terms, runs[0])
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+shellRun.TerminalID, nil, nil); c != http.StatusNotFound {
		t.Fatalf("old shell terminal still exists: %d", c)
	}

	// Completion notices are the persisted automation-style history.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	header := http.Header{"Origin": {fmt.Sprintf("http://127.0.0.1:%d", e.port())}, "Authorization": {"Bearer " + e.token}}
	conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/api/scheduled/events", e.port()), &websocket.DialOptions{HTTPClient: client, HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var history struct {
		Type    string `json:"type"`
		Notices []struct {
			Title      string `json:"title"`
			TaskID     string `json:"taskId"`
			TerminalID string `json:"terminalId"`
			WS         string `json:"ws"`
		} `json:"notices"`
	}
	if err := json.Unmarshal(data, &history); err != nil || history.Type != "history" {
		t.Fatalf("history: %v %s", err, data)
	}
	var sawTask, sawTerminal bool
	for _, n := range history.Notices {
		if n.WS != ws.ID {
			t.Fatalf("notice workspace = %q", n.WS)
		}
		if n.TaskID == agentRun.TaskID && strings.Contains(n.Title, "完成") {
			sawTask = true
		}
		if n.TerminalID == shellRun.TerminalID && strings.Contains(n.Title, "完成") {
			sawTerminal = true
		}
	}
	if !sawTask || !sawTerminal {
		t.Fatalf("missing notices: %+v", history.Notices)
	}
}

// fakeScheduledAgent installs one fake Claude CLI whose argo-task result is a
// successful done report, so the scheduler records a real task summary rather
// than the shared fixture's partial result.
func fakeScheduledAgent(t *testing.T, bin, rec string) {
	t.Helper()
	os.MkdirAll(bin, 0700)
	os.MkdirAll(rec, 0700)
	report := e2eTaskFrame("result", map[string]any{"report": map[string]any{
		"status": "done", "summary": "CI 全绿", "changed": []string{}, "commits": []string{},
		"verified": []map[string]any{{"cmd": "fixture check", "ok": true}}, "assumptions": []string{}, "blockers": []string{},
	}})
	events := teamLines(t,
		map[string]any{"type": "system", "subtype": "init", "session_id": "__SID__", "model": "fake"},
		map[string]any{"type": "assistant", "session_id": "__SID__", "message": map[string]any{"content": []any{
			map[string]any{"type": "text", "text": "巡检完成。"},
			map[string]any{"type": "text", "text": report},
		}}},
		map[string]any{"type": "result", "session_id": "__SID__", "is_error": false, "result": report})
	script := "#!/bin/sh\n" +
		"REC=" + rec + "\n" +
		`case " $* " in *" --print "*) ;; *) exec cat >/dev/null;; esac
printf '%s\n' "$@" > "$REC/args-1"
cat > "$REC/stdin"
sid=""; prev=""
for a in "$@"; do case "$prev" in --session-id|--resume) sid="$a";; esac; prev="$a"; done
sed "s/__SID__/$sid/g" <<'EOF'
` + events + `EOF
`
	if err := os.WriteFile(filepath.Join(bin, "schedcc"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}

// argsContaining returns the first recorded fake-CLI invocation whose
// arguments contain marker.
func argsContaining(t *testing.T, rec, marker string) string {
	t.Helper()
	entries, _ := os.ReadDir(rec)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "args-") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(rec, entry.Name()))
		if err == nil && strings.Contains(string(b), marker) {
			return string(b)
		}
	}
	t.Fatalf("no fake CLI invocation with %q in %s", marker, rec)
	return ""
}

// A state file written by A may hold an enabled item whose cron never fires.
// The real binary must start anyway, leave the file byte-for-byte unchanged,
// list the item as invalid with the reason, and announce it once through the
// existing notice channel.
func TestE2EInvalidScheduledItemDoesNotBlockStartup(t *testing.T) {
	e := newE2E(t)
	stateDir := filepath.Join(e.state, "loom")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(stateDir, "scheduled_tasks.json")
	body := `{"version":2,"items":[{"id":"never","name":"二月三十一","cron":"0 0 31 2 *","projectId":"p","workspaceId":"w","dir":"/tmp","mode":"shell","command":"true","notify":"always","enabled":true,"created":"2026-11-01T00:00:00Z","updated":"2026-11-01T00:00:00Z"}],"runs":[],"cursors":{},"notices":[]}`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))

	var snap struct {
		Items []struct {
			ID            string `json:"id"`
			Enabled       bool   `json:"enabled"`
			Invalid       bool   `json:"invalid"`
			InvalidReason string `json:"invalidReason"`
			NextRun       any    `json:"nextRun"`
		} `json:"items"`
	}
	if c := e.api(http.MethodGet, "/api/scheduled/tasks", nil, &snap); c != http.StatusOK {
		t.Fatalf("scheduled tasks: %d", c)
	}
	if len(snap.Items) != 1 {
		t.Fatalf("items = %+v", snap.Items)
	}
	item := snap.Items[0]
	if !item.Invalid || !strings.Contains(item.InvalidReason, "5 年内不会触发") || item.NextRun != nil {
		t.Fatalf("invalid item = %+v", item)
	}
	if !item.Enabled {
		t.Fatalf("state-file enabled flag was rewritten: %+v", item)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != body {
		t.Fatalf("state file changed: %q %v", after, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	header := http.Header{"Origin": {fmt.Sprintf("http://127.0.0.1:%d", e.port())}, "Authorization": {"Bearer " + e.token}}
	conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/api/scheduled/events", e.port()), &websocket.DialOptions{HTTPClient: client, HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var history struct {
		Type    string `json:"type"`
		Notices []struct {
			Title string `json:"title"`
			Body  string `json:"body"`
		} `json:"notices"`
	}
	if err := json.Unmarshal(data, &history); err != nil || history.Type != "history" {
		t.Fatalf("history: %v %s", err, data)
	}
	if len(history.Notices) != 1 || !strings.Contains(history.Notices[0].Title, "无效") ||
		!strings.Contains(history.Notices[0].Body, "二月三十一") || !strings.Contains(history.Notices[0].Body, "5 年内不会触发") {
		t.Fatalf("startup notice = %+v", history.Notices)
	}
}
