package providers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// Keep a real process with the wrapper/runner's positional argv alive on stdin.
// argv can only cause refusal; test identities still require its real PID/start.
func callerFixtureProcess(t *testing.T, args ...string) model.Runtime {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, args[0]), []byte("read line\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", args...)
	cmd.Dir = dir
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); cmd.Wait() })
	rt := model.Runtime{PID: cmd.Process.Pid, ProcessStart: ProcessStart(cmd.Process.Pid), Started: time.Now()}
	if rt.ProcessStart == "" {
		t.Fatal("fixture has no process start identity")
	}
	return rt
}

func callerFixtureRun(t *testing.T, id string, rt model.Runtime) {
	t.Helper()
	m := model.Manifest{Version: 1, ID: id, CWD: t.TempDir(), Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(id, "runtime.json", rt); err != nil {
		t.Fatal(err)
	}
}

func corruptCallerFile(t *testing.T, path string) {
	t.Helper()
	const broken = "{truncated"
	if err := os.WriteFile(path, []byte(broken), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(path); err != nil || string(b) != broken {
			t.Errorf("caller lookup changed corrupt record %s: %q %v", path, b, err)
		}
	})
}

func TestCallerUnrelatedCorruptRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, file := range []string{"manifest.json", "runtime.json"} {
		for _, live := range []bool{false, true} {
			t.Run(file+map[bool]string{false: "/ended", true: "/live"}[live], func(t *testing.T) {
				taskTestEnvironment(t)
				rt := callerFixtureProcess(t, "_agent", "unrelated", "--")
				if !live {
					now := time.Now()
					rt.Exited = &now
				}
				callerFixtureRun(t, "unrelated", rt)
				dir, _ := store.Dir("unrelated")
				corruptCallerFile(t, filepath.Join(dir, file))
				if run, err := AgentRunFromPeer(os.Getpid()); err != nil || run != "" {
					t.Fatalf("unrelated run blocked caller: %q %v", run, err)
				}
				if run, err := TaskRunIdentity(os.Getpid(), "manual-team", ""); err != nil || run != "manual-team" {
					t.Fatalf("manual caller: %q %v", run, err)
				}
				if _, err := TaskRunIdentity(os.Getpid(), "", "unrelated"); err == nil {
					t.Fatal("environment claim established identity")
				}
			})
		}
	}
}

func TestCallerRelatedCorruptRunRefused(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, file := range []string{"manifest.json", "runtime.json"} {
		t.Run(file, func(t *testing.T) {
			taskTestEnvironment(t)
			rt := callerFixtureProcess(t, "_agent", "caller", "--")
			callerFixtureRun(t, "caller", rt)
			dir, _ := store.Dir("caller")
			path := filepath.Join(dir, file)
			corruptCallerFile(t, path)
			for _, identity := range []func() (string, error){
				func() (string, error) { return AgentRunFromPeer(rt.PID) },
				func() (string, error) { return TaskRunIdentity(rt.PID, "manual-team", "") },
			} {
				_, err := identity()
				var corrupt *store.CorruptError
				if !errors.As(err, &corrupt) || corrupt.Path != path {
					t.Fatalf("related error lost diagnostic or became manual: %v", err)
				}
			}
		})
	}
}

func TestCallerRuntimePublicationKeepsIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	rt := callerFixtureProcess(t, "_agent", "caller", "--")
	callerFixtureRun(t, "caller", rt)
	dir, _ := store.Dir("caller")
	path := filepath.Join(dir, "runtime.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	// The first read sees damaged data; publish a valid runtime before that
	// read finishes. The wrapper's second, verified read must retain identity.
	published := make(chan error, 1)
	go func() {
		var writer *os.File
		var err error
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			writer, err = os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0600)
			if !errors.Is(err, syscall.ENXIO) || time.Now().After(deadline) {
				break
			}
		}
		if err != nil {
			published <- err
			return
		}
		if _, err = writer.Write([]byte("{truncated")); err == nil {
			err = store.Write("caller", "runtime.json", rt)
		}
		if err != nil {
			os.Remove(path) // release a subsequent reader even if publication failed
		}
		published <- errors.Join(err, writer.Close())
	}()
	run, err := AgentRunFromPeer(rt.PID)
	if publishErr := <-published; publishErr != nil {
		t.Fatal(publishErr)
	}
	if err != nil || run != "caller" {
		t.Fatalf("verified wrapper became manual during runtime publication: %q %v", run, err)
	}
}

func TestCallerUnknownWrapperCannotBecomeManual(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, state := range []string{"missing-manifest", "missing-runtime", "stale-start", "wrong-pid", "exited"} {
		t.Run(state, func(t *testing.T) {
			taskTestEnvironment(t)
			rt := callerFixtureProcess(t, "_agent", "caller", "--")
			if state != "missing-manifest" {
				callerFixtureRun(t, "caller", rt)
			}
			switch state {
			case "missing-runtime":
				dir, _ := store.Dir("caller")
				if err := os.Remove(filepath.Join(dir, "runtime.json")); err != nil {
					t.Fatal(err)
				}
			case "stale-start", "wrong-pid", "exited":
				changed := rt
				switch state {
				case "stale-start":
					changed.ProcessStart = "stale"
				case "wrong-pid":
					changed.PID, changed.ProcessStart = os.Getpid(), ProcessStart(os.Getpid())
				case "exited":
					now := time.Now()
					changed.Exited = &now
				}
				if err := store.Write("caller", "runtime.json", changed); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := TaskRunIdentity(rt.PID, "manual-team", ""); err == nil {
				t.Fatal("unverified wrapper became manual")
			}
		})
	}
}

func TestCallerTrustedIdentityPrecedesDamagedOuterRun(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	// A damaged outer Agent is irrelevant to the nearer verified Agent.
	callerFixtureRun(t, "outer", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())})
	dir, _ := store.Dir("outer")
	corruptCallerFile(t, filepath.Join(dir, "manifest.json"))
	rt := callerFixtureProcess(t, "_agent", "inner", "--")
	callerFixtureRun(t, "inner", rt)
	if run, err := TaskRunIdentity(rt.PID, "", ""); err != nil || run != "inner" {
		t.Fatalf("nearer verified Agent: %q %v", run, err)
	}
	// A worker wins over its enclosing Agent even if that Agent is damaged.
	dir, _ = store.Dir("inner")
	corruptCallerFile(t, filepath.Join(dir, "runtime.json"))
	writeTaskFixture(t, TaskMeta{ID: "worker", Run: "worker-team", Status: TaskRunning, PID: rt.PID, ProcessStart: rt.ProcessStart}, "")
	if run, err := TaskRunIdentity(rt.PID, "", ""); err != nil || run != "worker-team" {
		t.Fatalf("verified task caller: %q %v", run, err)
	}
	if _, err := TaskRunIdentity(rt.PID, "inner", ""); err == nil {
		t.Fatal("worker impersonated Lead")
	}
}

func TestCallerDamagedTaskRefusesScopeAndRunner(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, source := range []string{"scope", "runner"} {
		t.Run(source, func(t *testing.T) {
			taskTestEnvironment(t)
			var rt model.Runtime
			if source == "scope" {
				rt = callerFixtureProcess(t, "_agent", "lead", "--")
				standInCgroups(t, map[int]string{rt.PID: cgroupV2(taskScopeUnit("damaged", "r0"))})
			} else {
				rt = callerFixtureProcess(t, "task", "_run", "damaged")
			}
			// A readable Lead must not replace an unreadable task caller.
			callerFixtureRun(t, "lead", rt)
			dir := mustTaskDir(t, "damaged")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "meta.json")
			corruptCallerFile(t, path)
			if _, err := TaskRunIdentity(rt.PID, "lead", ""); err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("damaged task became Lead/manual: %v", err)
			}
			// The same damaged task is irrelevant to an unrelated process.
			if run, err := TaskRunIdentity(os.Getpid(), "manual-team", ""); err != nil || run != "manual-team" {
				t.Fatalf("unrelated damaged task: %q %v", run, err)
			}
		})
	}
}

func TestCallerStoreFailureAndUnknownProcessRefused(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, kind := range []string{"tasks", "runs"} {
		t.Run(kind, func(t *testing.T) {
			taskTestEnvironment(t)
			root, err := TasksDir()
			if kind == "runs" {
				root, err = store.Root()
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(root, []byte("not a directory"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := TaskRunIdentity(os.Getpid(), "manual-team", ""); err == nil || !strings.Contains(err.Error(), root) {
				t.Fatalf("store read error ignored: %v", err)
			}
		})
	}
	taskTestEnvironment(t)
	if _, err := TaskRunIdentity(-1, "manual-team", ""); err == nil {
		t.Fatal("unknown peer became manual")
	}
}

func TestAgentWrapperRunArgv(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		argv []string
		want string
		ok   bool
	}{
		{"plain", []string{"/bin/argo", "_agent", "run-1", "--"}, "run-1", true},
		{"plain-with-cli", []string{"/bin/argo", "_agent", "run-1", "--", "claude"}, "run-1", true},
		{"await-viewer", []string{"/bin/argo", "_agent", "run-1", "--await-viewer", "--"}, "run-1", true},
		{"await-viewer-with-cli", []string{"/bin/argo", "_agent", "run-1", "--await-viewer", "--", "codex"}, "run-1", true},
		{"empty-run-plain", []string{"/bin/argo", "_agent", "", "--"}, "", false},
		{"empty-run-await-viewer", []string{"/bin/argo", "_agent", "", "--await-viewer", "--"}, "", false},
		{"await-viewer-missing-sep", []string{"/bin/argo", "_agent", "run-1", "--await-viewer"}, "", false},
		{"await-viewer-bad-sep", []string{"/bin/argo", "_agent", "run-1", "--await-viewer", "codex"}, "", false},
		{"unknown-flag", []string{"/bin/argo", "_agent", "run-1", "--other", "--"}, "", false},
		{"not-agent", []string{"/bin/argo", "task", "run-1", "--"}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := agentWrapperRun(tc.argv)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("agentWrapperRun(%q) = (%q, %v), want (%q, %v)", tc.argv, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestCallerAwaitViewerWrapperRefused(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("valid", func(t *testing.T) {
		taskTestEnvironment(t)
		rt := callerFixtureProcess(t, "_agent", "caller", "--await-viewer", "--")
		callerFixtureRun(t, "caller", rt)
		for _, fn := range []func() (string, error){
			func() (string, error) { return AgentRunFromPeer(rt.PID) },
			func() (string, error) { return AgentRunFromPeerReadOnly(rt.PID) },
			func() (string, error) { return TaskRunIdentity(rt.PID, "", "") },
		} {
			if run, err := fn(); err != nil || run != "caller" {
				t.Fatalf("valid --await-viewer wrapper = (%q, %v), want (\"caller\", nil)", run, err)
			}
		}
	})
	for _, tc := range []struct {
		name          string
		corruptFile   string
		removeRuntime bool
	}{
		{"corrupt-runtime", "runtime.json", false},
		{"corrupt-manifest", "manifest.json", false},
		{"corrupt-manifest-missing-runtime", "manifest.json", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskTestEnvironment(t)
			rt := callerFixtureProcess(t, "_agent", "caller", "--await-viewer", "--")
			callerFixtureRun(t, "caller", rt)
			dir, _ := store.Dir("caller")
			path := filepath.Join(dir, tc.corruptFile)
			corruptCallerFile(t, path)
			if tc.removeRuntime {
				if err := os.Remove(filepath.Join(dir, "runtime.json")); err != nil {
					t.Fatal(err)
				}
			}
			for _, identity := range []func() (string, error){
				func() (string, error) { return AgentRunFromPeer(rt.PID) },
				func() (string, error) { return AgentRunFromPeerReadOnly(rt.PID) },
				func() (string, error) { return TaskRunIdentity(rt.PID, "manual-team", "") },
			} {
				_, err := identity()
				var corrupt *store.CorruptError
				if !errors.As(err, &corrupt) || corrupt.Path != path {
					t.Fatalf("corrupt --await-viewer wrapper error lost diagnostic or became manual: %v", err)
				}
			}
		})
	}
	for _, state := range []string{"missing-manifest", "missing-runtime", "stale-start", "wrong-pid", "exited"} {
		t.Run(state, func(t *testing.T) {
			taskTestEnvironment(t)
			rt := callerFixtureProcess(t, "_agent", "caller", "--await-viewer", "--")
			if state != "missing-manifest" {
				callerFixtureRun(t, "caller", rt)
			}
			switch state {
			case "missing-runtime":
				dir, _ := store.Dir("caller")
				if err := os.Remove(filepath.Join(dir, "runtime.json")); err != nil {
					t.Fatal(err)
				}
			case "stale-start", "wrong-pid", "exited":
				changed := rt
				switch state {
				case "stale-start":
					changed.ProcessStart = "stale"
				case "wrong-pid":
					changed.PID, changed.ProcessStart = os.Getpid(), ProcessStart(os.Getpid())
				case "exited":
					now := time.Now()
					changed.Exited = &now
				}
				if err := store.Write("caller", "runtime.json", changed); err != nil {
					t.Fatal(err)
				}
			}
			for _, identity := range []func() (string, error){
				func() (string, error) { return AgentRunFromPeer(rt.PID) },
				func() (string, error) { return AgentRunFromPeerReadOnly(rt.PID) },
				func() (string, error) { return TaskRunIdentity(rt.PID, "manual-team", "") },
			} {
				if run, err := identity(); err == nil {
					t.Fatalf("unverified --await-viewer wrapper (%s) became manual: %q", state, run)
				}
			}
		})
	}
}
