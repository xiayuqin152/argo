package providers

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/control"
	"loom/internal/procid"
)

func TestAnyAgentProcessInTreeAndPeerDescendsFromAgentCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}

	fakeClaude := filepath.Join(binDir, "claude")
	if err := os.Symlink("/bin/sleep", fakeClaude); err != nil {
		t.Fatal(err)
	}
	fakeCodex := filepath.Join(binDir, "codex")
	if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\nsleep 60 &\necho $! > \"$1\"\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Plain test process & plain child do NOT match PeerDescendsFromAgentCLI
	// (even when `go test` runs inside an outer host Claude Code session).
	if eng, ok := PeerDescendsFromAgentCLI(os.Getpid()); ok || eng != "" {
		t.Fatalf("PeerDescendsFromAgentCLI(self) = (%q, %v), want ('', false)", eng, ok)
	}
	plain := exec.Command("/bin/sleep", "60")
	if err := plain.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Process.Kill(); _ = plain.Wait() })
	if eng, ok := PeerDescendsFromAgentCLI(plain.Process.Pid); ok || eng != "" {
		t.Fatalf("PeerDescendsFromAgentCLI(plain child) = (%q, %v), want ('', false)", eng, ok)
	}
	if eng, ok := AnyAgentProcessInTree(plain.Process.Pid); ok || eng != "" {
		t.Fatalf("AnyAgentProcessInTree(plain) = (%q, %v), want ('', false)", eng, ok)
	}
	if eng, ok := AnyAgentProcessInPIDs([]int{os.Getpid(), plain.Process.Pid}); ok || eng != "" {
		t.Fatalf("AnyAgentProcessInPIDs(plain) = (%q, %v), want ('', false)", eng, ok)
	}

	// 2. Shell spawning a backgrounded fake `claude &` and then stopping it with SIGSTOP:
	// AnyAgentProcessInTree catches BOTH backgrounded and stopped states.
	bgPidFile := filepath.Join(dir, "bg-claude.pid")
	sh := exec.Command("/bin/sh", "-c", fakeClaude+` 60 & echo $! > "`+bgPidFile+`"; exec sleep 60`)
	sh.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sh.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-sh.Process.Pid, syscall.SIGCONT)
		_ = syscall.Kill(-sh.Process.Pid, syscall.SIGKILL)
		_ = sh.Process.Kill()
		_ = sh.Wait()
	})
	var bgPID int
	awaitTaskCondition(t, func() bool {
		b, err := os.ReadFile(bgPidFile)
		if err != nil {
			return false
		}
		p, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || p <= 1 {
			return false
		}
		if st, ok := procid.StatMeta(p); ok && !st.Zombie {
			if eng, aok := AnyAgentProcessInPIDs([]int{p}); aok && eng == "claude" {
				bgPID = p
				return true
			}
		}
		return false
	})
	if eng, ok := AnyAgentProcessInTree(sh.Process.Pid); !ok || eng != "claude" {
		t.Fatalf("AnyAgentProcessInTree(backgrounded claude) = (%q, %v), want ('claude', true)", eng, ok)
	}
	if err := syscall.Kill(bgPID, syscall.SIGSTOP); err != nil {
		t.Fatalf("SIGSTOP backgrounded claude: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(bgPID, syscall.SIGCONT) })
	if eng, ok := AnyAgentProcessInTree(sh.Process.Pid); !ok || eng != "claude" {
		t.Fatalf("AnyAgentProcessInTree(stopped claude) = (%q, %v), want ('claude', true)", eng, ok)
	}
	if eng, ok := AnyAgentProcessInPIDs([]int{plain.Process.Pid, bgPID}); !ok || eng != "claude" {
		t.Fatalf("AnyAgentProcessInPIDs(stopped claude) = (%q, %v), want ('claude', true)", eng, ok)
	}

	// 3. Peer descending from an unmanaged `codex` wrapper is detected via PeerDescendsFromAgentCLI.
	childPidFile := filepath.Join(dir, "codex-child.pid")
	codexCmd := exec.Command(fakeCodex, childPidFile)
	codexCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := codexCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-codexCmd.Process.Pid, syscall.SIGKILL)
		_ = codexCmd.Process.Kill()
		_ = codexCmd.Wait()
	})
	var codexChildPID int
	awaitTaskCondition(t, func() bool {
		b, err := os.ReadFile(childPidFile)
		if err != nil {
			return false
		}
		p, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || p <= 1 {
			return false
		}
		if st, ok := procid.StatMeta(p); ok && !st.Zombie {
			codexChildPID = p
			return true
		}
		return false
	})
	if eng, ok := PeerDescendsFromAgentCLI(codexChildPID); !ok || eng != "codex" {
		t.Fatalf("PeerDescendsFromAgentCLI(child of codex) = (%q, %v), want ('codex', true)", eng, ok)
	}
}

// Regression for providers-autocontinue-starttaskspec-bypasses-daemon-wake-and-runner-source:
// autoContinueTask -> startAutoContinue -> startTaskSpec runs inside an ended
// `task _run` runner; when the continuation is TaskQueued, startTaskSpec must
// route queue draining through drainQueueAfterRunner(orig) instead of bare
// DrainQueue(), delegating to `task.wake-queue` when argo serve is live and
// enforcing allowlistedRunnerEnv when offline.
func TestAutoContinueStartTaskSpecUsesDrainQueueAfterRunner(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("online-delegates-to-daemon-wake-queue", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		now := time.Now().UTC()
		writeTaskConfig(t, `{"tasks":{"limit":10,"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s"}}`)

		oldBackoff := autoContinueBackoff
		autoContinueBackoff = time.Hour
		t.Cleanup(func() { autoContinueBackoff = oldBackoff })

		localMarker := filepath.Join(dir, "local-spawn.marker")
		fakeExe := taskTestScript(t, filepath.Join(dir, "fake-exe"), `printf '%s\n' "$*" >> "`+localMarker+`"`)
		taskTestScript(t, filepath.Join(dir, "claude"), `exit 0`)

		origWorkdir := t.TempDir()
		writeTaskFixture(t, TaskMeta{
			ID: "ac-src-online", TaskID: "ac-src-online", CLI: "claude", Engine: "claude",
			Autonomy: AutonomyReadonly, Run: "run-team-b", Workdir: origWorkdir,
			Status: TaskFailed, Gateway: true, Error: "503 Service Unavailable",
			SessionID: "sess-ac-online", NativeHome: filepath.Join(dir, ".claude"),
			AutoLimit: 2, AutoContinue: 1, AutoPending: true,
			Executable: fakeExe, Created: now, Finished: &now,
		}, "src")
		writeTaskFixture(t, TaskMeta{
			ID: "ac-q-full-online", CLI: "claude", Engine: "claude",
			Autonomy: AutonomyFull, Run: "run-team-a", Workdir: t.TempDir(),
			Status: TaskQueued, QueueReason: QueueLimitTotal,
			Executable: fakeExe, Created: now,
		}, "q")

		var wakeCalls int
		srv := control.NewServer()
		srv.Handle("task.wake-queue", func(_ context.Context, _ control.Request) (any, error) {
			wakeCalls++
			return map[string]any{"woken": true}, nil
		})
		sock, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Listen(sock); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		autoContinueTask("ac-src-online")

		parent := mustRead(t, "ac-src-online")
		if parent.AutoPending || parent.AutoError != "" || parent.AutoNext == "" {
			t.Fatalf("autoContinueTask online did not record successor: %+v", parent)
		}
		next := mustRead(t, parent.AutoNext)
		if next.Status != TaskQueued || next.QueueReason != QueueBackoff || next.AutoReason != autoGateway {
			t.Fatalf("autoContinueTask online successor = %+v, want TaskQueued/QueueBackoff", next)
		}
		if wakeCalls != 1 {
			t.Fatalf("daemon task.wake-queue calls = %d, want 1", wakeCalls)
		}
		if _, err := os.Stat(localMarker); !os.IsNotExist(err) {
			t.Fatalf("autoContinueTask online locally spawned queued task instead of delegating to daemon")
		}
	})

	t.Run("offline-enforces-allowlisted-runner-env", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		now := time.Now().UTC()
		writeTaskConfig(t, `{"tasks":{"limit":10,"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s"}}`)

		oldBackoff := autoContinueBackoff
		autoContinueBackoff = time.Hour
		t.Cleanup(func() { autoContinueBackoff = oldBackoff })

		// Poison the finishing restricted runner's ambient environment (including
		// its own CLAUDE_CONFIG_DIR so the task's NativeHome matches, verifying
		// even a valid runner CLAUDE_CONFIG_DIR never leaks to unrelated tasks).
		restrictedClaudeHome := filepath.Join(dir, "restricted-claude-home")
		if err := os.MkdirAll(restrictedClaudeHome, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:19991")
		t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:19992")
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:19993")
		t.Setenv("CLAUDE_CONFIG_DIR", restrictedClaudeHome)
		t.Setenv("CODEX_HOME", "/tmp/evil-codex-ac")
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", "core.fsmonitor")
		t.Setenv("GIT_CONFIG_VALUE_0", "/tmp/evil-ac.sh")
		t.Setenv("GOFLAGS", "-mod=evil")
		t.Setenv("PYTHONPATH", "/tmp/evil-py-ac")
		t.Setenv("ZDOTDIR", "/tmp/evil-zdot-ac")

		fullEnvLog := filepath.Join(dir, "ac-full.env")
		otherTeamEnvLog := filepath.Join(dir, "ac-other-team.env")
		wakerEnvLog := filepath.Join(dir, "ac-waker.env")
		fullExe := taskTestScript(t, filepath.Join(dir, "ac-full-exe"), `env > "`+fullEnvLog+`.tmp" && mv "`+fullEnvLog+`.tmp" "`+fullEnvLog+`"`)
		otherTeamExe := taskTestScript(t, filepath.Join(dir, "ac-other-exe"), `env > "`+otherTeamEnvLog+`.tmp" && mv "`+otherTeamEnvLog+`.tmp" "`+otherTeamEnvLog+`"`)
		wakerExe := taskTestScript(t, filepath.Join(dir, "ac-waker-exe"), `env > "`+wakerEnvLog+`.tmp" && mv "`+wakerEnvLog+`.tmp" "`+wakerEnvLog+`"`)
		taskTestScript(t, filepath.Join(dir, "claude"), `exit 0`)

		origWorkdir := t.TempDir()
		writeTaskFixture(t, TaskMeta{
			ID: "ac-src-offline", TaskID: "ac-src-offline", CLI: "claude", Engine: "claude",
			Autonomy: AutonomyShell, Run: "run-team-b", Workdir: origWorkdir,
			Status: TaskFailed, Gateway: true, Error: "503 Service Unavailable",
			SessionID: "sess-ac-offline", NativeHome: restrictedClaudeHome, HomeSource: "environment.CLAUDE_CONFIG_DIR",
			AutoLimit: 2, AutoContinue: 1, AutoPending: true,
			Executable: wakerExe, Created: now, Finished: &now,
		}, "src")
		writeTaskFixture(t, TaskMeta{
			ID: "ac-q-full-offline", CLI: "claude", Engine: "claude",
			Autonomy: AutonomyFull, Run: "run-team-a", Workdir: t.TempDir(),
			Status: TaskQueued, QueueReason: QueueLimitTotal,
			Executable: fullExe, Created: now,
		}, "q1")
		writeTaskFixture(t, TaskMeta{
			ID: "ac-q-ro-offline", CLI: "claude", Engine: "claude",
			Autonomy: AutonomyReadonly, Run: "run-team-a", Workdir: t.TempDir(),
			Status: TaskQueued, QueueReason: QueueLimitTotal,
			Executable: otherTeamExe, Created: now,
		}, "q2")

		autoContinueTask("ac-src-offline")

		parent := mustRead(t, "ac-src-offline")
		if parent.AutoPending || parent.AutoError != "" || parent.AutoNext == "" {
			t.Fatalf("autoContinueTask offline did not record successor: %+v", parent)
		}
		for label, logPath := range map[string]string{
			"AutonomyFull": fullEnvLog,
			"other-team":   otherTeamEnvLog,
			"waker":        wakerEnvLog,
		} {
			awaitTaskCondition(t, func() bool {
				info, err := os.Stat(logPath)
				return err == nil && info.Size() > 0
			})
			got := envFileMap(t, logPath)
			for _, forbidden := range []string{
				"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "HTTPS_PROXY",
				"CLAUDE_CONFIG_DIR", "CODEX_HOME", "GIT_CONFIG_COUNT",
				"GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0", "GOFLAGS", "PYTHONPATH", "ZDOTDIR",
			} {
				if v, ok := got[forbidden]; ok && v != "" {
					t.Fatalf("%s leaked %s=%q from autoContinueTask restricted runner", label, forbidden, v)
				}
			}
		}
	})
}
