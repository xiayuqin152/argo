//go:build linux || darwin

package procid

import (
	"os"
	"os/exec"
	"reflect"
	"testing"
	"time"
)

func TestEnvSelectsPrivateHostKeysAndRejectsStaleIdentity(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	cmd.Env = []string{"HOME=" + t.TempDir(), "TMUX=/private/socket,42,3", "TMUX_PANE=%7", "STY=123.review", "UNREQUESTED_SECRET=private"}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	start := Start(pid)
	want := map[string]string{"TMUX": "/private/socket,42,3", "TMUX_PANE": "%7", "STY": "123.review"}
	waitFor(t, 3*time.Second, "private launch environment", func() bool {
		env, ok := Env(pid, start, "TMUX", "TMUX_PANE", "STY", "ORCA_TERMINAL_HANDLE")
		return ok && reflect.DeepEqual(env, want)
	})
	if env, ok := Env(pid, start+"-stale", "TMUX"); ok || env != nil {
		t.Fatalf("stale identity: %v %v", env, ok)
	}
	if env, ok := Env(os.Getpid(), "", "HOME"); ok || env != nil {
		t.Fatal("missing identity read an environment")
	}
}
