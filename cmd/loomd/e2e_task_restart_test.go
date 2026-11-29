package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/testisolate"
)

// UT-12: background task runners outlive serve. One task is started by the
// CLI (runner parented by that short-lived CLI) and two by serve itself (a
// race over HTTP: runners are serve's children). While all three CLIs are
// running, serve goes through the supervisor's upgrade path and then a full
// `loomd stop` + start. Every runner and CLI must stay alive and every task
// must still finish as reported_done.
func TestE2ETaskRunnersSurviveUpgradeAndRestart(t *testing.T) {
	e := newE2E(t, "-overlay", upgradeTriggerOverlay(t))
	bin := filepath.Join(e.base, "bin")
	release := filepath.Join(e.base, "release")
	frame := e2eTaskFrame("result", map[string]any{"report": e2eTaskReport()})
	claude := teamLines(t, map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": frame}}}}, map[string]any{"type": "result", "is_error": false, "result": frame})
	codex := teamLines(t, map[string]any{"type": "thread.started", "thread_id": "native-codex"}, map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "id": "answer", "text": frame}}, map[string]any{"type": "turn.completed"})
	wait := "cat >/dev/null\nwhile [ ! -f " + release + " ]; do sleep 0.05; done\n"
	for name, out := range map[string]string{"slowcc": claude, "slowcx": codex} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+wait+"cat <<'EOF'\n"+out+"EOF\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	// The upgrade target is a copy of the same build under another path, so
	// the supervisor really execs a different file.
	next := filepath.Join(e.base, "next", "argo")
	if err := os.MkdirAll(filepath.Dir(next), 0700); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(e.bin); err != nil || os.WriteFile(next, b, 0755) != nil {
		t.Fatalf("copy argo: %v", err)
	}
	trigger := filepath.Join(e.base, "trigger-upgrade")
	e.env = append(e.env, "LOOM_CLI_PATH="+bin, "LOOM_TEST_UPGRADE_EXE="+next, "LOOM_TEST_UPGRADE_TRIGGER="+trigger,
		"GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@invalid")
	cfg := `{"gateway":{"listen":"127.0.0.1:0"},"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"SlowCC","command":"slowcc","engine":"claude"},{"name":"SlowCX","command":"slowcx","engine":"codex"}]}`
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0600) })
	repo := filepath.Join(e.base, "repo")
	workloadRepo(t, repo)
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))

	out, code := e.loomdIn(nil, "task", "start", "--cli", "SlowCC", "--autonomy", "readonly", "-w", e.base, "cli task")
	if code != 0 {
		t.Fatalf("start: %d %s", code, out)
	}
	ids := []string{strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])}
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("restart", []string{repo}, &ws); c != http.StatusOK {
		t.Fatalf("project: %d", c)
	}
	var race raceDoc
	if c := e.api(http.MethodPost, "/api/tasks/race", map[string]any{"workspace": ws.ID, "repo": repo, "name": "survive", "prompt": "跑一会儿", "clis": []string{"SlowCC", "SlowCX"}, "base": "main", "autonomy": "readonly"}, &race); c != http.StatusOK || len(race.Members) != 2 {
		t.Fatalf("race: %d %+v", c, race)
	}
	for _, m := range race.Members {
		ids = append(ids, m.Task)
	}

	type proc struct{ runner, cli int }
	running := func() map[string]proc {
		t.Helper()
		got := map[string]proc{}
		deadline := time.Now().Add(20 * time.Second)
		for _, id := range ids {
			for {
				s := taskJSON(t, e, id)
				if s["status"] == "running" {
					got[id] = proc{int(s["runner_pid"].(float64)), int(s["pid"].(float64))}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s not running: %+v", id, s)
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
		return got
	}
	alive := func(stage string, want map[string]proc) {
		t.Helper()
		for id, p := range want {
			for _, pid := range []int{p.runner, p.cli} {
				if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
					t.Fatalf("%s: task %s lost pid %d", stage, id, pid)
				}
			}
			if s := taskJSON(t, e, id); s["status"] != "running" {
				t.Fatalf("%s: task %s is %v", stage, id, s["status"])
			}
		}
	}
	before := running()

	// Supervisor upgrade: serve exits with the upgrade code and the
	// supervisor execs the new binary.
	oldServe := e.servePID()
	if err := os.WriteFile(trigger, []byte("go\n"), 0600); err != nil {
		t.Fatal(err)
	}
	e.waitServe(30*time.Second, func(pid int) bool { return pid > 0 && pid != oldServe })
	if exe, err := os.Readlink("/proc/" + strconv.Itoa(e.servePID()) + "/exe"); err != nil || exe != next {
		t.Fatalf("serve after upgrade runs %q %v, want %q", exe, err, next)
	}
	alive("after upgrade", before)

	// Full stop and start of the daemon.
	if out, err := e.loomd("stop"); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	alive("while stopped", before)
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))
	alive("after restart", before)

	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"task", "wait"}, ids...)
	if out, code := e.loomdIn(nil, append(args, "--timeout", "30")...); code != 0 {
		t.Fatalf("wait: %d %s", code, out)
	}
	for _, id := range ids {
		if s := taskJSON(t, e, id); s["status"] != "done" || s["outcome"] != "reported_done" {
			t.Fatalf("%s final: %+v", id, s)
		}
	}
}

func taskJSON(t *testing.T, e *e2e, id string) map[string]any {
	t.Helper()
	out, code := e.loomdIn(nil, "task", "status", id, "--json")
	if code != 0 {
		t.Fatalf("status %s: %d %s", id, code, out)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return v
}
