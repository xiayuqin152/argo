package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/testisolate"
)

// v1.23 team orchestration through the real binary: role table API, the
// lead prompt's role table, loomd task start --role / send / --again / wait
// --timeout / status / read, task cards in the team view, the transcript
// endpoint and the CLI connectivity check. claude and codex on PATH are
// fakes recording their arguments; no real agent CLI runs.

const teamReport = "```argo-task\n" + `{"v":1,"kind":"result","report":{"status":"done","summary":"已实现 /export","changed":["be/export.go"],"commits":["3f2a9c1"],"verified":[{"cmd":"go test ./...","ok":true},{"cmd":"npm test","ok":false}],"assumptions":[],"blockers":[]}}` + "\n```"

func teamLines(t *testing.T, events ...map[string]any) string {
	t.Helper()
	var b strings.Builder
	for _, e := range events {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// fakeAgents installs fake claude and codex in bin. rec/mode picks the
// behaviour of the next headless run: ok (a stream ending in the report),
// slow (never ends), 401 (gateway error).
func fakeAgents(t *testing.T, bin, rec string) {
	t.Helper()
	os.MkdirAll(rec, 0700)
	claudeOK := teamLines(t,
		map[string]any{"type": "system", "subtype": "init", "session_id": "__SID__", "model": "fake"},
		map[string]any{"type": "assistant", "session_id": "__SID__", "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "name": "Bash", "input": map[string]any{"command": "go test ./..."}}}}},
		map[string]any{"type": "assistant", "session_id": "__SID__", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "已实现导出。"}, map[string]any{"type": "text", "text": teamReport}}}},
		map[string]any{"type": "result", "session_id": "__SID__", "is_error": false, "result": teamReport, "duration_ms": 2000.0})
	codexOK := teamLines(t,
		map[string]any{"type": "thread.started", "thread_id": "th-review"},
		map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "text": teamReport}},
		map[string]any{"type": "turn.completed"})
	claude401 := teamLines(t, map[string]any{"type": "result", "is_error": true, "result": "API Error: 401 Unauthorized"})
	common := `REC=` + rec + `
mode=$(cat "$REC/mode" 2>/dev/null || echo ok)
n=$(ls "$REC" | grep -c '^args-')
`
	// Publish each record by rename: the test reads them while the fake CLI
	// is still running, and a plain redirect exposes the file between the
	// per-argument writes (readers then see a truncated argv under load).
	record := `printf '%s\n' "$@" > "$REC/.args-$n.tmp" && mv "$REC/.args-$n.tmp" "$REC/args-$n"
cat > "$REC/.stdin-$n.tmp" && mv "$REC/.stdin-$n.tmp" "$REC/stdin-$n"
`
	claude := "#!/bin/sh\n" + common + `case " $* " in *" --print "*) ;; *) printf '%s\n' "$@" > "$REC/.lead-args.tmp" && mv "$REC/.lead-args.tmp" "$REC/lead-args"; exec cat >/dev/null;; esac
` + record + `case " $* " in *" --no-session-persistence "*)
  if [ "$mode" = 401 ]; then echo '{"type":"result","is_error":true,"result":"API Error: 401 Unauthorized"}'; exit 1; fi
  echo '{"type":"result","is_error":false,"result":"pong"}'; exit 0;;
esac
sid=""; prev=""
for a in "$@"; do case "$prev" in --session-id|--resume) sid="$a";; esac; prev="$a"; done
case "$mode" in
slow) exec sleep 60;;
401) cat <<'EOF'
` + claude401 + `EOF
exit 1;;
esac
sed "s/__SID__/$sid/g" <<'EOF'
` + claudeOK + `EOF
`
	codex := "#!/bin/sh\n" + common + record + `out=""; prev=""
for a in "$@"; do case "$prev" in -o) out="$a";; esac; prev="$a"; done
cat > "$out" <<'EOF'
` + teamReport + `
EOF
cat <<'JSON'
` + codexOK + `JSON
`
	for name, body := range map[string]string{"claude": claude, "codex": codex} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
}

func setMode(t *testing.T, rec, mode string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(rec, "mode"), []byte(mode), 0600); err != nil {
		t.Fatal(err)
	}
}

func recArgs(t *testing.T, rec string, n int) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(rec, "args-"+strconv.Itoa(n)))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

// loomdIn runs loomd with extra environment and returns output and exit code.
func (e *e2e) loomdIn(env []string, args ...string) (string, int) {
	cmd := exec.Command(e.bin, args...)
	cmd.Env = append(append([]string(nil), e.env...), env...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(out), exit.ExitCode()
	}
	if err != nil {
		e.t.Fatalf("argo %v: %v", args, err)
	}
	return string(out), 0
}

type teamCard struct {
	ID          string `json:"id"`
	State       string `json:"state"`
	Outcome     string `json:"outcome"`
	Role        string `json:"role"`
	Autonomy    string `json:"autonomy"`
	Gateway     bool   `json:"gateway"`
	ReportError string `json:"reportError"`
	Prev        string `json:"prev"`
	Again       string `json:"again"`
	Next        []string
	Retries     []string
	Report      *struct {
		Status   string   `json:"status"`
		Changed  []string `json:"changed"`
		Verified []struct {
			Cmd string `json:"cmd"`
			OK  bool   `json:"ok"`
		} `json:"verified"`
	} `json:"report"`
}

func TestTeamOrchestration(t *testing.T) {
	e := newE2E(t)
	bin := filepath.Join(e.base, "bin")
	rec := filepath.Join(e.base, "rec")
	fakeAgents(t, bin, rec)
	// Only the fakes and system tools: no user agent CLI is reachable.
	t.Parallel()
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	// api.md v1.21: the profiles are the CLIs detected here (the fakes).
	e.env = append(e.env, "LOOM_CLI_PATH="+bin)
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	// Detection runs in the background; wait until it found both fakes.
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		var ps []struct {
			Name string `json:"name"`
		}
		e.api(http.MethodGet, "/api/agents/profiles", nil, &ps)
		names := map[string]bool{}
		for _, p := range ps {
			names[p.Name] = true
		}
		if names["Claude Code"] && names["Codex"] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("detected profiles: %+v", ps)
		}
	}

	type rolesResp struct {
		Custom bool `json:"custom"`
		Roles  []struct {
			Name      string `json:"name"`
			CLI       string `json:"cli"`
			Autonomy  string `json:"autonomy"`
			Engine    string `json:"engine"`
			Available bool   `json:"available"`
		} `json:"roles"`
	}
	var roles rolesResp
	if c := e.api(http.MethodGet, "/api/roles", nil, &roles); c != http.StatusOK || roles.Custom || len(roles.Roles) != 5 || roles.Roles[2].Name != "reviewer" || roles.Roles[4].Name != "sub-leader" {
		t.Fatalf("default roles: %d %+v", c, roles)
	}
	table := []map[string]string{
		{"name": "coder", "cli": "Claude Code", "autonomy": "full", "desc": "实现明确边界内的改动"},
		{"name": "reviewer", "cli": "Codex", "autonomy": "readonly", "desc": "只读审查 diff"},
	}
	if c := e.api(http.MethodPut, "/api/roles", map[string]any{"roles": table}, &roles); c != http.StatusOK || !roles.Custom || roles.Roles[0].Engine != "claude" || !roles.Roles[0].Available || roles.Roles[1].Engine != "codex" {
		t.Fatalf("put roles: %d %+v", c, roles)
	}
	for _, bad := range []any{
		map[string]any{"roles": []map[string]string{{"name": "x", "cli": "No Such CC", "autonomy": "full"}}},
		map[string]any{"roles": []map[string]string{{"name": "x y", "cli": "Codex", "autonomy": "full"}}},
		map[string]any{"roles": []map[string]string{{"name": "x", "cli": "Codex", "autonomy": "root"}}},
		map[string]any{},
	} {
		if c := e.api(http.MethodPut, "/api/roles", bad, nil); c != http.StatusBadRequest {
			t.Fatalf("invalid roles %v: %d", bad, c)
		}
	}
	if b, err := os.ReadFile(filepath.Join(e.base, "config", "loom", "roles.json")); err != nil || !strings.Contains(string(b), `"reviewer"`) {
		t.Fatalf("roles.json: %s %v", b, err)
	}

	// A lead gets the role table in its prompt. Leader mode is explicit:
	// ordinary agents are the default and must be created with leader:true.
	proj := filepath.Join(e.base, "home", "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	e.project("team", []string{proj}, &ws)
	var lead term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "Claude Code", "leader": true}, &lead); c != http.StatusOK || lead.Agent == nil {
		t.Fatalf("lead: %d %+v", c, lead)
	}
	run := lead.Agent.Run
	var leadArgs []byte
	for i := 0; i < 100 && len(leadArgs) == 0; i++ {
		time.Sleep(50 * time.Millisecond)
		leadArgs, _ = os.ReadFile(filepath.Join(rec, "lead-args"))
	}
	if !strings.Contains(string(leadArgs), "coder → Claude Code（claude），自主级别 full：实现明确边界内的改动") || !strings.Contains(string(leadArgs), "reviewer → Codex，自主级别 readonly") || !strings.Contains(string(leadArgs), "task wait <id…> --timeout 540") {
		t.Fatalf("lead prompt lacks the role table: %s", leadArgs)
	}

	env := []string{"LOOM_RUN_ID=" + run}
	firstID := func(out string) string { return strings.TrimSpace(strings.SplitN(out, "\n", 2)[0]) }

	// start --role → wait → status.
	out, code := e.loomdIn(env, "task", "start", "--role", "coder", "--name", "导出", "-w", proj, "实现订单导出 CSV")
	if code != 0 || !strings.Contains(out, "coder · claude · full") {
		t.Fatalf("start: %d %s", code, out)
	}
	coder := firstID(out)
	if out, code = e.loomdIn(nil, "task", "wait", coder, "--timeout", "30"); code != 4 || !strings.Contains(out, "已实现导出") {
		t.Fatalf("wait: %d %s", code, out)
	}
	if args := recArgs(t, rec, 0); !slices.Contains(args, "bypassPermissions") || !slices.Contains(args, "stream-json") {
		t.Fatalf("coder args: %q", args)
	}
	if b, _ := os.ReadFile(filepath.Join(rec, "stdin-0")); !strings.Contains(string(b), "你的角色：coder") || !strings.Contains(string(b), "实现订单导出 CSV") || !strings.Contains(string(b), "argo-task v1") {
		t.Fatalf("coder stdin: %s", b)
	}
	if out, _ = e.loomdIn(nil, "task", "status", coder); !strings.Contains(out, "report: done — 已实现 /export") || !strings.Contains(out, "✓ go test ./...") || !strings.Contains(out, "✗ npm test") || !strings.Contains(out, "changed: be/export.go") {
		t.Fatalf("status: %s", out)
	}
	if out, _ = e.loomdIn(nil, "task", "read", coder); !strings.Contains(out, "→ Bash go test ./...") || !strings.Contains(out, "■ 结束") {
		t.Fatalf("read: %s", out)
	}

	// send continues the same session; --again hands the task to the reviewer.
	out, code = e.loomdIn(nil, "task", "send", coder, "-t", "npm test 没过，修一下")
	sent := firstID(out)
	if code != 0 || sent == coder || !strings.Contains(out, "同一会话") {
		t.Fatalf("send: %d %s", code, out)
	}
	// One fake run at a time: the fakes number their records.
	if out, code := e.loomdIn(nil, "task", "wait", sent, "--timeout", "30"); code != 4 {
		t.Fatalf("wait sent: %d %s", code, out)
	}
	out, code = e.loomdIn(nil, "task", "start", "--again", coder, "--role", "reviewer")
	again := firstID(out)
	if code != 0 || !strings.Contains(out, "reviewer · codex · readonly") {
		t.Fatalf("again: %d %s", code, out)
	}
	// Strict multiwait returns immediately for sent's partial outcome. Wait
	// explicitly for the second process before inspecting its fake CLI args.
	if out, code := e.loomdIn(nil, "task", "wait", again, "--process-only", "--timeout", "30"); code != 0 {
		t.Fatalf("reviewer process: %d %s", code, out)
	}
	if out, code = e.loomdIn(nil, "task", "wait", sent, again, "--timeout", "30"); code != 4 || strings.Count(out, "=== ") != 2 {
		t.Fatalf("wait two: %d %s", code, out)
	}
	sendArgs, againArgs := recArgs(t, rec, 1), recArgs(t, rec, 2)
	if i := slices.Index(sendArgs, "--resume"); i < 0 || slices.Contains(sendArgs, "--session-id") {
		t.Fatalf("send args: %q", sendArgs)
	}
	if !slices.Contains(againArgs, "read-only") || slices.Contains(againArgs, "--dangerously-bypass-approvals-and-sandbox") {
		t.Fatalf("reviewer args: %q", againArgs)
	}

	// Task cards in the team view, chained.
	var team struct {
		Members []struct {
			ID   string    `json:"id"`
			Task *teamCard `json:"task"`
		} `json:"members"`
	}
	cards := map[string]*teamCard{}
	for i := 0; i < 40; i++ {
		time.Sleep(100 * time.Millisecond)
		if c := e.api(http.MethodGet, "/api/agents/"+run, nil, &team); c != http.StatusOK {
			t.Fatalf("team: %d", c)
		}
		for _, m := range team.Members {
			if m.Task != nil {
				cards[m.Task.ID] = m.Task
			}
		}
		if c := cards[coder]; c != nil && len(c.Next) == 1 && len(c.Retries) == 1 && cards[again] != nil && cards[again].State == "done" {
			break
		}
	}
	c := cards[coder]
	if c == nil || c.State != "done" || c.Outcome != "partial" || c.Role != "coder" || c.Report == nil || c.Report.Status != "done" || len(c.Report.Verified) != 2 || c.Report.Verified[1].OK || c.Next[0] != sent || c.Retries[0] != again {
		t.Fatalf("coder card: %+v", c)
	}
	if s := cards[sent]; s == nil || s.Prev != coder {
		t.Fatalf("sent card: %+v", s)
	}
	if a := cards[again]; a == nil || a.Again != coder || a.Autonomy != "readonly" || a.Report == nil {
		t.Fatalf("again card: %+v", a)
	}
	var detail struct {
		Task *teamCard `json:"task"`
	}
	if c := e.api(http.MethodGet, "/api/agents/"+run+"/members/task:"+coder, nil, &detail); c != http.StatusOK || detail.Task == nil || len(detail.Task.Next) != 1 {
		t.Fatalf("member detail card: %d %+v", c, detail.Task)
	}

	// The transcript endpoint reads on from an offset.
	var tr struct {
		Text  string `json:"text"`
		Next  int64  `json:"next"`
		Ended bool   `json:"ended"`
	}
	if c := e.api(http.MethodGet, "/api/tasks/"+coder+"/transcript", nil, &tr); c != http.StatusOK || !tr.Ended || !strings.Contains(tr.Text, "→ Bash go test ./...") || tr.Next == 0 {
		t.Fatalf("transcript: %d %+v", c, tr)
	}
	next := tr.Next
	if c := e.api(http.MethodGet, "/api/tasks/"+coder+"/transcript?since="+strconv.FormatInt(next, 10), nil, &tr); c != http.StatusOK || tr.Text != "" || tr.Next != next {
		t.Fatalf("transcript from the end: %d %+v", c, tr)
	}
	if c := e.api(http.MethodGet, "/api/tasks/..%2Fx/transcript", nil, nil); c != http.StatusBadRequest && c != http.StatusNotFound {
		t.Fatalf("escaping task id: %d", c)
	}
	if c := e.api(http.MethodGet, "/api/tasks/t-none/transcript", nil, nil); c != http.StatusNotFound {
		t.Fatalf("missing task: %d", c)
	}

	// wait --timeout exits 124 while a task runs.
	setMode(t, rec, "slow")
	out, _ = e.loomdIn(env, "task", "start", "--cli", "claude", "-w", proj, "慢任务")
	slow := firstID(out)
	start := time.Now()
	if out, code = e.loomdIn(nil, "task", "wait", slow, "--timeout", "1"); code != 124 || !strings.Contains(out, "exit 124") || time.Since(start) > 5*time.Second {
		t.Fatalf("wait timeout: %d %s after %v", code, out, time.Since(start))
	}
	if out, code = e.loomdIn(nil, "task", "events", slow, "--wait", "--timeout", "1", "--json"); code != 124 {
		t.Fatalf("events --wait timeout: %d %s", code, out)
	}
	if out, code = e.loomdIn(nil, "task", "wait", "no-such-task", "--timeout", "1"); code != 2 || !strings.Contains(out, "任务不存在：no-such-task") {
		t.Fatalf("missing task: %d %s", code, out)
	}
	e.loomdIn(nil, "task", "stop", slow)
	if out, code = e.loomdIn(nil, "task", "wait", slow, "--timeout", "30"); code != 1 || !strings.Contains(out, "cancelled") {
		t.Fatalf("stopped: %d %s", code, out)
	}

	// A gateway failure is marked as such.
	setMode(t, rec, "401")
	out, _ = e.loomdIn(env, "task", "start", "--role", "coder", "-w", proj, "会失败")
	bad := firstID(out)
	if out, code = e.loomdIn(nil, "task", "wait", bad, "--timeout", "30"); code != 1 || !strings.Contains(out, "网关问题，先检查已执行的操作再决定续跑") || !strings.Contains(out, "401") {
		t.Fatalf("gateway failure: %d %s", code, out)
	}

	// CLI connectivity check (fakes answer pong / 401).
	var ping struct {
		OK     bool   `json:"ok"`
		Kind   string `json:"kind"`
		Status int    `json:"status"`
		Reply  string `json:"reply"`
		Error  string `json:"error"`
	}
	if c := e.api(http.MethodPost, "/api/agents/ping", map[string]any{"cli": "Claude Code"}, &ping); c != http.StatusOK || ping.OK || ping.Kind != "auth" || ping.Status != 401 {
		t.Fatalf("ping 401: %d %+v", c, ping)
	}
	setMode(t, rec, "ok")
	ping.Status = 0
	if c := e.api(http.MethodPost, "/api/agents/ping", map[string]any{"cli": "Claude Code"}, &ping); c != http.StatusOK || !ping.OK || ping.Kind != "ok" || ping.Status != 0 || ping.Reply != "pong" {
		t.Fatalf("ping: %d %+v", c, ping)
	}
	if c := e.api(http.MethodPost, "/api/agents/ping", map[string]any{"cli": "nope"}, nil); c != http.StatusBadRequest {
		t.Fatalf("ping unknown: %d", c)
	}

	if c := e.api(http.MethodDelete, "/api/roles", nil, &roles); c != http.StatusOK || roles.Custom || len(roles.Roles) != 5 {
		t.Fatalf("reset roles: %d %+v", c, roles)
	}
	e.api(http.MethodDelete, "/api/terminals/"+lead.ID, nil, nil)
}
