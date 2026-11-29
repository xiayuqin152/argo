package ptyd

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/peercred"
	"loom/internal/testisolate"
)

func TestTaskPeerRequiresTheSameLiveProcess(t *testing.T) {
	if testisolate.Run(t) {
		return
	}
	for _, peer := range []peercred.Process{
		{},
		{PID: os.Getpid()},
		{Start: providers.ProcessStart(os.Getpid())},
		{PID: os.Getpid(), Start: providers.ProcessStart(os.Getpid()) + "-reused"},
	} {
		if err := taskPeer(peer); err == nil {
			t.Fatalf("missing/reused identity admitted: %+v", peer)
		}
	}
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Process.Kill(); child.Wait() })
	peer := peercred.Process{PID: child.Process.Pid, Start: providers.ProcessStart(child.Process.Pid)}
	if err := taskPeer(peer); err != nil {
		t.Fatalf("live ordinary peer: %v", err)
	}
	child.Process.Kill()
	child.Wait()
	if err := taskPeer(peer); err == nil {
		t.Fatal("exited peer inherited an unrestricted identity")
	}
}

// A workspace-shell worker can connect to a Unix socket directly, without
// control.sock or a claimed LOOM_TASK_ID. The kernel peer must fence every
// ptyd operation, including both input paths, before the hello succeeds.
func TestRestrictedTaskCannotConnectToPTYD(t *testing.T) {
	if testisolate.Run(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("LOOM_TASK_ID", "")
	c, _ := startDaemon(t)
	term, err := c.Create(CreateSpec{WS: "w", CWD: home, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(dir, "worker")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell, providers.AutonomyFull} {
		m := providers.TaskMeta{ID: "worker", ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude", Autonomy: level, Status: providers.TaskRunning, PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Created: time.Now()}
		b, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0600); err != nil {
			t.Fatal(err)
		}
		for name, call := range map[string]func() error{
			"input": func() error { return c.Input(term.ID, []byte("1\r")) },
			"attach": func() error {
				a, _, err := c.Attach(term.ID)
				if err == nil {
					a.Close()
				}
				return err
			},
		} {
			err := call()
			if level == providers.AutonomyFull {
				if err != nil {
					t.Fatalf("full %s: %v", name, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "后台任务 worker") {
				t.Fatalf("%s %s: %v", level, name, err)
			}
		}
	}
}
