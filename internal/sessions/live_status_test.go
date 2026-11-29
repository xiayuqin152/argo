package sessions

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"loom/internal/procid"
)

func TestCurrentStatusUsesTheBoundNativeRegistry(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cwd := t.TempDir()
	child := exec.Command("sleep", "60")
	child.Env = append(os.Environ(), "HOME="+home, "CLAUDE_CONFIG_DIR="+home)
	child.Dir = cwd
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Process.Kill(); child.Wait() })
	pid := child.Process.Pid
	start := procid.Start(pid)
	if start == "" {
		t.Fatal("test process has no kernel start token")
	}
	ready := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		env, ok := procid.Env(pid, start, "CLAUDE_CONFIG_DIR")
		if ok && env["CLAUDE_CONFIG_DIR"] == home {
			ready = true
			break
		}
	}
	if !ready {
		t.Fatal("private process launch environment not ready")
	}
	sess := Session{Engine: "claude", ID: "11111111-2222-4333-8444-555555555555", Home: home, CWD: cwd}
	file := filepath.Join(home, "sessions", strconv.Itoa(pid)+".json")
	at := time.Now().UTC().Truncate(time.Millisecond)
	for _, status := range []string{"busy", "shell", "waiting", "idle"} {
		record := map[string]any{"pid": pid, "procStart": start, "sessionId": sess.ID, "cwd": cwd, "kind": "interactive", "status": status, "statusUpdatedAt": at.UnixMilli()}
		for _, bad := range []string{"", "pid", "procStart", "sessionId", "cwd", "kind", "status", "json"} {
			t.Run(status+"/"+bad, func(t *testing.T) {
				copy := map[string]any{}
				for key, value := range record {
					copy[key] = value
				}
				switch bad {
				case "pid":
					copy[bad] = pid + 1
				case "procStart":
					copy[bad] = "stale-start"
				case "sessionId":
					copy[bad] = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
				case "cwd":
					copy[bad] = home
				case "kind", "status":
					copy[bad] = "unrecognised"
				}
				b, _ := json.Marshal(copy)
				if bad == "json" {
					b = []byte("{")
				}
				writeFile(t, file, string(b))
				got, when, err := CurrentStatus(sess, pid, start)
				if bad != "" {
					if err == nil || got != "" || !when.IsZero() {
						t.Fatalf("unproved registration accepted: %q %s %v", got, when, err)
					}
					return
				}
				if err != nil || got != status || !when.Equal(at) {
					t.Fatalf("registry: %q %s %v", got, when, err)
				}
			})
		}
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if status, _, err := CurrentStatus(sess, pid, start); err != nil || status != "" {
		t.Fatalf("FD-bound CLI without registry: %q %v", status, err)
	}
}
