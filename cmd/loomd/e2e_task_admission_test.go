package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/testisolate"
)

// shortRecheckOverlay builds loomd with a 100 ms queue-waker recheck (Go
// -overlay over providers/tasktiming.go), so the waker does not outlive the
// test by 30 s. The product has no switch for it (TA-3).
func shortRecheckOverlay(t *testing.T) string {
	t.Helper()
	original, err := filepath.Abs("../../internal/agent/providers/tasktiming.go")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	short := filepath.Join(dir, "tasktiming.go")
	if err := os.WriteFile(short, []byte("package providers\n\nimport \"time\"\n\nvar taskLoadRecheck = 100 * time.Millisecond\n"), 0600); err != nil {
		t.Fatal(err)
	}
	overlay, _ := json.Marshal(map[string]map[string]string{"Replace": {original: short}})
	path := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(path, overlay, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func lockFree(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return true
}

// UD-01 step 4 through the real binary: tasks.maxLoad queues a new task with
// the reason on the start output, status and list, and the task starts once
// the load allows it; --add-dir is checked as a usage error and recorded.
func TestE2ETaskAdmission(t *testing.T) {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		t.Skip("no /proc/loadavg")
	}
	if one, err := strconv.ParseFloat(strings.Fields(string(b))[0], 64); err != nil || one == 0 {
		t.Skip("load average is 0; a tiny maxLoad cannot hold a task")
	}
	e := newE2E(t, "-overlay", shortRecheckOverlay(t))
	bin := filepath.Join(e.base, "bin")
	afterFake(t, bin)
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin)
	config := filepath.Join(e.base, "config", "loom", "config.json")
	profiles := `"profiles":[{"name":"CC","command":"claude","engine":"claude"},{"name":"CX","command":"codex","engine":"codex"}]`
	writeConfig := func(tasks string) {
		t.Helper()
		if err := os.WriteFile(config, []byte(`{`+profiles+`,"tasks":`+tasks+`}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	type status struct {
		Status       string   `json:"status"`
		Outcome      string   `json:"outcome"`
		QueueReason  string   `json:"queue_reason"`
		QueueMessage string   `json:"queue_message"`
		AddDirs      []string `json:"add_dirs"`
	}
	statusOf := func(id string) status {
		t.Helper()
		out, code := e.loomdIn(nil, "task", "status", id, "--json")
		if code != 0 {
			t.Fatalf("status: %d %s", code, out)
		}
		var s status
		if err := json.Unmarshal([]byte(out), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	// Any real load is above a threshold this small. The CPU/memory dispatch
	// limits (FT20-02) are off the way for this test by being at 100 %.
	writeConfig(`{"maxLoad":0.000001,"maxCPU":1,"maxMem":1}`)
	extra := t.TempDir()
	out, code := e.loomdIn(nil, "task", "start", "--cli", "CC", "--autonomy", "readonly", "-w", e.base, "--add-dir", extra, "first")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) < 2 || !strings.HasPrefix(lines[1], "已排队：负载 ") || !strings.Contains(lines[1], "超过阈值 0.00") {
		t.Fatalf("start under load: %d %s", code, out)
	}
	id := strings.TrimSpace(lines[0])
	s := statusOf(id)
	if s.Status != "queued" || s.QueueReason != "load" || !strings.HasPrefix(s.QueueMessage, "负载 ") || len(s.AddDirs) != 1 || s.AddDirs[0] != extra {
		t.Fatalf("queued status: %+v", s)
	}
	if out, code := e.loomdIn(nil, "task", "status", id); code != 0 || !strings.Contains(out, "queued: 负载 ") || !strings.Contains(out, "（load）") || !strings.Contains(out, "add-dir: "+extra) {
		t.Fatalf("status text: %d %s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "list"); code != 0 || !strings.Contains(out, id) || !strings.Contains(out, "· 负载 ") {
		t.Fatalf("list: %d %s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "wait", id, "--timeout", "1"); code != 124 {
		t.Fatalf("a load-held task is continuing (124): %d %s", code, out)
	}

	// maxLoad off: the next drain (here `task wait`) starts it.
	writeConfig(`{"maxLoad":0,"maxCPU":1,"maxMem":1}`)
	if out, code := e.loomdIn(nil, "task", "wait", id, "--timeout", "20"); code != 0 {
		t.Fatalf("dequeued task: %d %s", code, out)
	}
	if s := statusOf(id); s.Status != "done" || s.Outcome != "reported_done" || s.QueueReason != "" || s.QueueMessage != "" {
		t.Fatalf("after dequeue: %+v", s)
	}
	// The queue waker exits once no task waits for the load: its lock frees.
	lock := filepath.Join(e.state, "loom", "tasks", ".drain.lock")
	deadline := time.Now().Add(10 * time.Second)
	for !lockFree(t, lock) {
		if time.Now().After(deadline) {
			t.Fatal("the queue waker outlived the load-held queue")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// --add-dir mistakes are usage errors (exit 2) and create no task.
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--cli", "CX", "--add-dir", extra}, "只支持 Claude"},
		{[]string{"--cli", "CC", "--add-dir", "relative/dir"}, "需要绝对路径"},
		{[]string{"--cli", "CC", "--add-dir", filepath.Join(extra, "missing")}, "目录不可用"},
	} {
		args := append([]string{"task", "start", "--autonomy", "readonly", "-w", e.base}, c.args...)
		out, code := e.loomdIn(nil, append(args, "x")...)
		if code != 2 || !strings.Contains(out, c.want) {
			t.Errorf("%v: %d %s", c.args, code, out)
		}
	}
	if out, code := e.loomdIn(nil, "task", "list", "--json"); code != 0 || strings.Count(out, `"task_id":`) != 1 {
		t.Fatalf("a rejected --add-dir created a task: %s", out)
	}
}
