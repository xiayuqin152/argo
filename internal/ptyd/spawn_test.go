package ptyd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStripLoomCallerEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"LOOM_RUN_ID=outer-run",
		"LOOM_TERMINAL_ID=outer-term",
		"LOOM_TASK_ID=outer-task",
		"LOOM_CONTEXT=root:/tmp/ws",
		"XDG_STATE_HOME=/tmp/state",
		"LOOM_RUN_ID=",
	}
	got := stripLoomCallerEnv(in)
	want := []string{
		"PATH=/usr/bin",
		"LOOM_CONTEXT=root:/tmp/ws",
		"XDG_STATE_HOME=/tmp/state",
	}
	if len(got) != len(want) {
		t.Fatalf("stripLoomCallerEnv = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("stripLoomCallerEnv[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

func TestSpawnDaemonStripsLoomCallerEnv(t *testing.T) {
	dir := t.TempDir()
	envOut := filepath.Join(dir, "child-env.txt")
	doneOut := filepath.Join(dir, "child-env.done")
	logPath := filepath.Join(dir, "ptyd.log")
	fakeExe := filepath.Join(dir, "fake-argo")
	script := "#!/bin/sh\nprintf 'ARG1=%s\\n' \"$1\" > '" + envOut + "'\nenv >> '" + envOut + "'\n: > '" + doneOut + "'\n"
	if err := os.WriteFile(fakeExe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("LOOM_RUN_ID", "outer-run")
	t.Setenv("LOOM_TERMINAL_ID", "outer-terminal")
	t.Setenv("LOOM_TASK_ID", "outer-task")
	t.Setenv("ARGO_SPAWN_KEEP", "preserved-value")

	if err := SpawnDaemon(fakeExe, logPath); err != nil {
		t.Fatalf("SpawnDaemon: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(doneOut); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	raw, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("read child env output: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, "ARG1=ptyd\n") {
		t.Fatalf("SpawnDaemon did not invoke `ptyd` subcommand: %q", text)
	}
	if !strings.Contains(text, "ARGO_SPAWN_KEEP=preserved-value\n") {
		t.Fatalf("SpawnDaemon dropped unrelated env var: %q", text)
	}
	for _, banned := range []string{"LOOM_RUN_ID=", "LOOM_TERMINAL_ID=", "LOOM_TASK_ID="} {
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, banned) {
				t.Fatalf("SpawnDaemon leaked caller identity env %q", line)
			}
		}
	}
}

func TestSpawnDaemonCallsLeaveTerminalScope(t *testing.T) {
	dir := t.TempDir()
	doneOut := filepath.Join(dir, "done")
	logPath := filepath.Join(dir, "ptyd.log")
	fakeExe := filepath.Join(dir, "fake-argo")
	if err := os.WriteFile(fakeExe, []byte("#!/bin/sh\n: > '"+doneOut+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	orig := spawnLeaveTermScope
	t.Cleanup(func() { spawnLeaveTermScope = orig })
	var gotRole string
	var gotArgs []string
	spawnLeaveTermScope = func(cmd *exec.Cmd, role string) (string, string) {
		gotRole = role
		gotArgs = append([]string(nil), cmd.Args...)
		return "", ""
	}
	if err := SpawnDaemon(fakeExe, logPath); err != nil {
		t.Fatalf("SpawnDaemon: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(doneOut); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gotRole != "ptyd" || len(gotArgs) != 2 || gotArgs[1] != "ptyd" {
		t.Fatalf("spawnLeaveTermScope called with role=%q args=%v, want role=\"ptyd\" args=[..., \"ptyd\"]", gotRole, gotArgs)
	}
}
