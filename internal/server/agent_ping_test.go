package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/testisolate"
)

// usePingTestToolpath limits lookup to the fake CLI and the two core tools its
// scripts need. No inherited agent CLI or tool directory can be selected.
func usePingTestToolpath(t *testing.T, bin string) {
	t.Helper()
	for _, name := range []string{"cat", "sleep"} {
		real, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	t.Setenv("LOOM_CLI_PATH", bin)
}

// A CLI check spends the user's quota. A person's own call (a terminal that is
// no Agent's) runs at once; an Agent's waits for the user's approval, whose
// card says what it costs, and runs the CLI only after that.
func TestAgentPingWaitsForUser(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	bin := t.TempDir()
	ran := filepath.Join(bin, "ran")
	write(t, filepath.Join(bin, "fake-cc"), "#!/bin/sh\ncat > /dev/null\necho run >> "+ran+"\necho '{\"type\":\"result\",\"is_error\":false,\"result\":\"pong\"}'\n")
	if err := os.Chmod(filepath.Join(bin, "fake-cc"), 0755); err != nil {
		t.Fatal(err)
	}
	usePingTestToolpath(t, bin)
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, `{"profiles":[{"name":"Fake CC","command":"fake-cc","engine":"claude"}]}`)
	runs := func() int {
		b, _ := os.ReadFile(ran)
		return strings.Count(string(b), "run")
	}

	agent := cliCaller{Run: "agent-ping", Agent: true}
	response := agentCLI(t, e, agent, "POST", "/api/agents/ping", map[string]string{"cli": "Fake CC"})
	if response.Status != http.StatusAccepted {
		t.Fatalf("an Agent's check bypassed approval: %d %s", response.Status, response.Body)
	}
	var pending struct{ ID, StatusUrl string }
	decodeAgentResponse(t, response, &pending)
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the CLI ran before the user approved: %v", err)
	}
	var view agentApprovalView
	decodeAgentResponse(t, agentCLI(t, e, agent, "GET", pending.StatusUrl, nil), &view)
	if view.Status != approvalPending || view.Capability != "write-global" || !strings.Contains(view.Summary, "Fake CC") || !strings.Contains(view.Summary, "消耗一次额度") {
		t.Fatalf("approval card: %+v", view)
	}

	approved := approveAgentResponse(t, e, response)
	var result providers.PingResult
	if approved.HTTPStatus != http.StatusOK || json.Unmarshal(approved.Result, &result) != nil || !result.OK || result.Kind != providers.PingOK || result.Reply != "pong" {
		t.Fatalf("approved check: %+v %s", approved, approved.Result)
	}
	if runs() != 1 {
		t.Fatalf("the CLI ran %d times for one approval", runs())
	}

	person := agentCLI(t, e, cliCaller{}, "POST", "/api/agents/ping", map[string]string{"cli": "Fake CC"})
	if person.Status != http.StatusOK || runs() != 2 {
		t.Fatalf("a person's own check: %d %s (CLI ran %d times)", person.Status, person.Body, runs())
	}
}

// A CLI that hangs is cut off at pingTimeout and reported as such; the check
// does not outlive its limit.
func TestPingCLITimesOut(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fake-cc"), `#!/bin/sh
echo $$ > "$HOME/ping-pid"
cat > /dev/null
sleep 30
`)
	if err := os.Chmod(filepath.Join(bin, "fake-cc"), 0755); err != nil {
		t.Fatal(err)
	}
	usePingTestToolpath(t, bin)
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, `{"profiles":[{"name":"Fake CC","command":"fake-cc","engine":"claude"}]}`)
	old := pingTimeout
	pingTimeout = 500 * time.Millisecond
	t.Cleanup(func() { pingTimeout = old })

	start := time.Now()
	response := agentCLI(t, e, cliCaller{}, "POST", "/api/agents/ping", map[string]string{"cli": "Fake CC"})
	var result providers.PingResult
	decodeAgentResponse(t, response, &result)
	if response.Status != http.StatusOK || result.OK || result.Kind != providers.PingTimeout || time.Since(start) > 10*time.Second {
		t.Fatalf("hung CLI: %d %+v after %v", response.Status, result, time.Since(start))
	}
	b, err := os.ReadFile(filepath.Join(e.home, "ping-pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("the timed-out CLI (pid %d) is still running", pid)
	}
}

// A same-named executable in the inherited PATH must never be the probe's
// fallback when the private fixture is missing.
func TestPingCLIDoesNotFallBackToParentPATH(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	parent := t.TempDir()
	write(t, filepath.Join(parent, "fake-cc"), `#!/bin/sh
cat > /dev/null
echo run > "$HOME/parent-ran"
echo '{"type":"result","is_error":false,"result":"parent-sentinel"}'
`)
	if err := os.Chmod(filepath.Join(parent, "fake-cc"), 0755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", testisolate.Path(parent))
	usePingTestToolpath(t, bin)
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, `{"profiles":[{"name":"Fake CC","command":"fake-cc","engine":"claude"}]}`)
	response := agentCLI(t, e, cliCaller{}, "POST", "/api/agents/ping", map[string]string{"cli": "Fake CC"})
	var result providers.PingResult
	decodeAgentResponse(t, response, &result)
	if result.Kind != providers.PingStart || result.OK {
		t.Fatalf("missing private fake fell through to the parent PATH: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(e.home, "parent-ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the parent PATH sentinel ran: %v", err)
	}
}
