//go:build linux

package procid

import (
	"os/exec"
	"testing"
)

// A pid is visible and its executable is already the new one before the
// kernel publishes the new cmdline; a caller that just spawned a process must
// still see its argv. This is the window loomd serve --local hits when it
// verifies the serve it just started (and the e2e fake-loomd tests hit it).
func TestArgsSeesAProcessRightAfterStart(t *testing.T) {
	for i := 0; i < 50; i++ {
		cmd := exec.Command("/bin/sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		args := Args(cmd.Process.Pid)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if len(args) != 2 || args[0] != "/bin/sleep" || args[1] != "30" {
			t.Fatalf("iteration %d: argv right after Start = %q", i, args)
		}
	}
}
