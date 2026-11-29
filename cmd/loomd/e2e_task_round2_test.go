package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/testisolate"
)

// task_admission round 2 through the real binary: `task wait --any` (UT-06),
// `--team` and `task list --team` (UT-01), `--auto-continue` validation and
// status text (UT-02), and the workspace-shell autonomy level (UT-05).
func TestE2ETaskRound2CLI(t *testing.T) {
	e := newE2E(t)
	bin := filepath.Join(e.base, "bin")
	afterFake(t, bin)
	t.Parallel()
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	escalate := filepath.Join(e.base, "escalate.out")
	e.env = append(e.env, "LOOM_CLI_PATH="+bin, "LOOMD_BIN="+e.bin, "ESCALATE_OUT="+escalate)
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"CC","command":"claude","engine":"claude"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	start := func(args ...string) string {
		t.Helper()
		out, code := e.loomdIn(nil, append([]string{"task", "start", "--cli", "CC", "--autonomy", "readonly", "-w", e.base}, args...)...)
		if code != 0 {
			t.Fatalf("start %v: %d %s", args, code, out)
		}
		return strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	}

	// --any: the fast task returns while the slow one keeps running.
	slow := start("--team", "夜间", "case:slow")
	fast := start("--team", "夜间", "--auto-continue", "2", "quick")
	other := start("unrelated")
	// The slow task never ends, so a wait for all of them runs into the 20 s
	// timeout; --any must come back with the fast one long before that.
	began := time.Now()
	out, code := e.loomdIn(nil, "task", "wait", slow, fast, "--any", "--timeout", "20", "--json")
	if took := time.Since(began); took > 15*time.Second {
		t.Fatalf("--any waited %v, as long as a full wait", took)
	}
	var any struct {
		Ready []struct {
			ID      string `json:"id"`
			Outcome string `json:"outcome"`
		} `json:"ready"`
		Pending []string `json:"pending"`
	}
	if err := json.Unmarshal([]byte(out), &any); err != nil {
		t.Fatalf("--any json: %v\n%s", err, out)
	}
	if code != 0 || len(any.Ready) != 1 || any.Ready[0].ID != fast || any.Ready[0].Outcome != "reported_done" || len(any.Pending) != 1 || any.Pending[0] != slow {
		t.Fatalf("--any: %d %s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "wait", slow, "--any", "--timeout", "1"); code != 124 || !strings.Contains(out, "pending: "+slow) {
		t.Fatalf("--any with nothing ready: %d %s", code, out)
	}

	// --team groups; list filters by it; status shows the auto budget.
	out, code = e.loomdIn(nil, "task", "list", "--team", "夜间", "--json")
	var listed []struct {
		ID           string `json:"id"`
		Team         string `json:"team"`
		AutoLimit    int    `json:"auto_limit"`
		AutoContinue int    `json:"auto_continue"`
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil || code != 0 || len(listed) != 2 {
		t.Fatalf("list --team: %d %v %s", code, err, out)
	}
	for _, l := range listed {
		if l.ID == other || l.Team != "夜间" {
			t.Fatalf("list --team: %+v", listed)
		}
		if l.ID == fast && (l.AutoLimit != 2 || l.AutoContinue != 2) {
			t.Fatalf("auto budget: %+v", l)
		}
	}
	if out, code := e.loomdIn(nil, "task", "stop", slow); code != 0 {
		t.Fatalf("stop: %s", out)
	}

	// Usage errors exit 2 and create nothing.
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--auto-continue", "6", "x"}, "--auto-continue 需要 0~5"},
		{[]string{"--auto-continue", "-1", "x"}, "0~5"},
		{[]string{"--team", "a/b", "x"}, "--team 名字"},
		{[]string{"--priority", "urgent", "x"}, "--priority: 优先级 \"urgent\" 不合法"},
	} {
		out, code := e.loomdIn(nil, append([]string{"task", "start", "--cli", "CC", "--autonomy", "readonly", "-w", e.base}, c.args...)...)
		if code != 2 || !strings.Contains(out, c.want) {
			t.Errorf("%v: %d %s", c.args, code, out)
		}
	}

	// --auto-continue: a prose-only round continues the session by itself;
	// wait follows it to the continuation's result.
	parent := start("--auto-continue", "1", "case:text")
	out, code = e.loomdIn(nil, "task", "wait", parent, "--timeout", "20", "--json")
	var waited []struct {
		ID         string `json:"id"`
		Prev       string `json:"prev"`
		Outcome    string `json:"outcome"`
		AutoRound  int    `json:"auto_round"`
		AutoReason string `json:"auto_reason"`
	}
	if err := json.Unmarshal([]byte(out), &waited); err != nil || code != 0 || len(waited) != 1 || waited[0].ID == parent || waited[0].Prev != parent || waited[0].Outcome != "reported_done" || waited[0].AutoRound != 1 || waited[0].AutoReason != "unreported" {
		t.Fatalf("auto-continue wait: %d %v %s", code, err, out)
	}
	if out, code := e.loomdIn(nil, "task", "status", parent); code != 0 || !strings.Contains(out, "auto-continued: "+waited[0].ID) || !strings.Contains(out, "outcome unreported") {
		t.Fatalf("parent status: %d %s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "status", waited[0].ID); code != 0 || !strings.Contains(out, "auto-continue: 第 1/1 次（unreported）") {
		t.Fatalf("continuation status: %d %s", code, out)
	}
	// Without the flag the same round stays unreported (exit 4).
	plain := start("case:text")
	if out, code := e.loomdIn(nil, "task", "wait", plain, "--timeout", "20"); code != 4 {
		t.Fatalf("no --auto-continue: %d %s", code, out)
	}

	// BG1-04: a workspace-shell worker cannot start a full task through
	// loomd, even after removing LOOM_TASK_ID (found by process ancestry),
	// nor a workspace one, which has sub-agents (BG78-01).
	worker := start("--autonomy", "workspace-shell", "case:escalate")
	if out, code := e.loomdIn(nil, "task", "wait", worker, "--timeout", "30"); code != 0 {
		t.Fatalf("escalating worker: %d %s", code, out)
	}
	b, _ := os.ReadFile(escalate)
	if got := string(b); strings.Count(got, "rc=1") != 3 || strings.Count(got, "（自主级别 workspace-shell），不能派出或续跑自主级别 full 的任务：它多出子 Agent、不受沙箱和工具限制") != 2 ||
		strings.Count(got, "不能派出或续跑自主级别 workspace 的任务：它多出子 Agent") != 1 {
		t.Fatalf("escalation from the worker's shell:\n%s", got)
	}

	// workspace-shell is accepted and recorded.
	repo := filepath.Join(e.base, "shellrepo")
	workloadRepo(t, repo)
	out, code = e.loomdIn(nil, "task", "start", "--cli", "CC", "--autonomy", "workspace-shell", "-w", repo, "quick")
	if code != 0 {
		t.Fatalf("workspace-shell start: %d %s", code, out)
	}
	id := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	if out, code := e.loomdIn(nil, "task", "wait", id, "--timeout", "20"); code != 0 {
		t.Fatalf("workspace-shell wait: %d %s", code, out)
	}
	if s := taskJSON(t, e, id); s["autonomy"] != "workspace-shell" || s["write_root"] != repo {
		t.Fatalf("workspace-shell task is a writer of its checkout: %+v", s)
	}
}
