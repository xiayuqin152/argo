//go:build linux || darwin

package providers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// These are real wrapper processes, not the test process: only the sleep
// child holds the rollout FD, and Wait establishes its exit without a sleep.
func TestWrapperIdentityOwnsNativeSessionAcrossLaunches(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		for _, launch := range []string{"", "previous"} {
			for _, phase := range []string{"live", "exited-process", "exited-record", "different-start", "missing-start"} {
				t.Run(engine+"/launch="+launch+"/"+phase, func(t *testing.T) {
					dir := taskTestEnvironment(t)
					home := filepath.Join(dir, "native")
					rootPath := filepath.Join(home, "sessions", "2026", "11", "03", "rollout-owned.jsonl")
					writeLines(t, rootPath, codexMeta("owned-session", "", ""))
					file, err := os.Open(rootPath)
					if err != nil {
						t.Fatal(err)
					}
					cmd := exec.Command("sleep", "60")
					cmd.ExtraFiles = []*os.File{file}
					startErr := cmd.Start()
					file.Close()
					if startErr != nil {
						t.Fatal(startErr)
					}
					var once sync.Once
					stop := func() {
						once.Do(func() {
							if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
								t.Error(err)
							}
							cmd.Wait() // the expected SIGKILL is cleanup, and reaps this exact child
						})
					}
					t.Cleanup(stop)
					identity := ProcessStart(cmd.Process.Pid)
					if identity == "" {
						t.Fatal("sleep child has no kernel start identity")
					}
					// A live record is older than the startup grace, so a false
					// missing-runtime result cannot pass via the startup guard.
					started := time.Now().Add(-2 * StartTimeout)
					m := model.Manifest{ID: "wrapper-run", Created: started, LaunchID: "current", NativeHome: home, RootSessionID: "owned-session", Profile: model.Profile{Engine: engine}}
					if phase == "exited-record" {
						// A recorded exit is not a missing startup record, even
						// while the new manifest is inside the startup grace.
						m.Created = time.Now()
					}
					if err := store.Create(m); err != nil {
						t.Fatal(err)
					}
					rt := model.Runtime{LaunchID: launch, PID: cmd.Process.Pid, ProcessStart: identity, Started: started}
					switch phase {
					case "exited-process", "exited-record":
						stop()
						if phase == "exited-record" {
							at, code := time.Now(), 129
							rt.Exited, rt.ExitCode = &at, &code
						}
					case "different-start":
						rt.ProcessStart = "another-incarnation"
					case "missing-start":
						rt.ProcessStart = ""
					}
					if err := store.Write(m.ID, "runtime.json", rt); err != nil {
						t.Fatal(err)
					}
					wantAlive := phase == "live"
					if alive := RunProcessAlive(m.ID); alive != wantAlive {
						t.Errorf("wrapper alive=%v, want %v (runtime launch %q, manifest %q)", alive, wantAlive, launch, m.LaunchID)
					}
					err = checkInteractiveSession(engine, home, m.RootSessionID)
					if wantAlive && !errors.Is(err, ErrTaskSessionBusy) || !wantAlive && err != nil {
						t.Errorf("session ownership: %v, want busy=%v", err, wantAlive)
					}
					if engine == "codex" {
						roots, _, err := codexRootsOfProcess(m, false)
						if wantAlive {
							path, pathErr := filepath.EvalSymlinks(rootPath)
							if pathErr != nil || err != nil || len(roots) != 1 || roots[m.RootSessionID].Transcript != path {
								t.Errorf("live sleep process binding: %+v, err=%v pathErr=%v", roots, err, pathErr)
							}
						} else if len(roots) != 0 {
							t.Errorf("non-live process still bound a session: %+v", roots)
						}
					}
				})
			}
		}
	}
}

func TestCodexBindingUsesOnlyCurrentProcessUniqueRoot(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	m := model.Manifest{ID: "process-run", NativeHome: home, Profile: model.Profile{Engine: "codex"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	rootPath := filepath.Join(home, "sessions", "2026", "01", "01", "rollout-root.jsonl")
	childPath := filepath.Join(home, "sessions", "2026", "01", "01", "rollout-child.jsonl")
	otherPath := filepath.Join(home, "sessions", "2026", "01", "01", "rollout-unrelated.jsonl")
	writeLines(t, rootPath, codexMeta("root", "", ""))
	writeLines(t, childPath, codexMeta("child", "root", "/root/worker"))
	writeLines(t, otherPath, codexMeta("unrelated", "", ""))
	root, err := os.Open(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	child, err := os.Open(childPath)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	wantTranscript, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	if b := ObserveCodexBinding(m, Binding{SessionID: "previous"}); b.SessionID != "root" || b.Transcript != wantTranscript {
		t.Fatalf("read-only process binding: %+v", b)
	}
	if _, err := ReadBinding(m.ID); !os.IsNotExist(err) {
		t.Fatalf("observing the current thread wrote a binding: %v", err)
	}
	b, err := discoverCodexProcess(m)
	if err != nil || b.SessionID != "root" || b.Transcript != wantTranscript {
		t.Fatalf("exact process binding failed: %v %v", b, err)
	}
	// An unrelated log exists at the same location and is newer; it is ignored
	// until it is actually opened by this process, when ambiguity is explicit.
	other, err := os.Open(otherPath)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := discoverCodexProcess(m); err == nil {
		t.Fatal("multiple open roots were silently guessed")
	}
	if err := store.Write(m.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: "not-this-process"}); err != nil {
		t.Fatal(err)
	}
	if _, err := discoverCodexProcess(m); err == nil {
		t.Fatal("PID reuse was accepted")
	}
}
