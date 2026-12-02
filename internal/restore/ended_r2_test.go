package restore

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func postEnded(t *testing.T, f *endedFixture, body any) result {
	t.Helper()
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	f.s.reopenEnded(w, httptest.NewRequest(http.MethodPost, "/api/restore/ended", bytes.NewReader(b)))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var res result
	json.Unmarshal(w.Body.Bytes(), &res)
	return res
}

// UD02-4: a launch that fails leaves the run as it was — its launch id, its
// end reason and its place in 「全部续接」 — so the user can retry.
func TestFailedResumeKeepsTheRunOffered(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-restart", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 1)
	fail := true
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		if fail {
			return ptyd.Info{}, errors.New("ptyd 没有响应")
		}
		return ptyd.Info{ID: "new-" + m.ID}, nil
	}
	res := postEnded(t, f, map[string]any{"ws": f.ws.ID})
	if len(res.Failed) != 1 || len(res.Restored) != 0 {
		t.Fatalf("first attempt: %+v", res)
	}
	if m, _ := store.Manifest("a-restart"); m.LaunchID != "L-a-restart" {
		t.Fatalf("launch id after a failed launch: %q", m.LaunchID)
	}
	list, err := endedRuns(f.ws.ID, map[string]bool{}, time.Now())
	if err != nil || len(list) != 1 || list[0].Run != "a-restart" {
		t.Fatalf("offered after a failed launch: %+v %v", list, err)
	}
	fail = false
	if res := postEnded(t, f, map[string]any{"ws": f.ws.ID}); len(res.Restored) != 1 {
		t.Fatalf("retry: %+v", res)
	}
}

// UD02-1 (D69): an Agent the user dismissed in the restore bar is not
// offered by 「全部续接」.
func TestDismissedAgentsAreNotOffered(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-kept", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 1)
	f.run(t, "b-dismissed", f.ws.ID, "claude", "sid-b", model.EndPTYDRestart, time.Hour, 2)
	metaB, _ := json.Marshal(agentMeta{Run: "b-dismissed", Engine: "claude"})
	if err := ptyd.UpdateRestorable(f.s.o.Paths, func([]ptyd.ManifestEntry) []ptyd.ManifestEntry {
		return []ptyd.ManifestEntry{{ID: "old-b", WS: f.ws.ID, CWD: f.root, Agent: metaB, Created: f.now}}
	}); err != nil {
		t.Fatal(err)
	}
	if w := do(t, f.s, bytes.NewReader([]byte(`{"ws":"`+f.ws.ID+`","ids":["old-b"],"dismiss":true}`))); w.Code != http.StatusOK {
		t.Fatalf("dismiss: %d %s", w.Code, w.Body)
	}
	list, err := endedRuns(f.ws.ID, map[string]bool{}, time.Now())
	if err != nil || len(list) != 1 || list[0].Run != "a-kept" {
		t.Fatalf("offered after dismiss: %+v %v", list, err)
	}
}

// liveWrapper makes run's launch look running: a real child process with its
// own PID and start ticks stands in for the wrapper.
func liveWrapper(t *testing.T, run string) {
	t.Helper()
	proc := exec.Command("sleep", "60")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { proc.Process.Kill(); proc.Wait() })
	m, _ := store.Manifest(run)
	pid := proc.Process.Pid
	if err := store.Write(run, "runtime.json", model.Runtime{LaunchID: m.LaunchID, PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

// UD02-3 (D69): an Agent lost on another ptyd is offered with ptyd_lost, and
// resuming it is refused with a hint to fork while its CLI still writes the
// session; nothing is launched.
func TestLostAgentIsOfferedButNotResumedWhileItRuns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "lost", f.ws.ID, "claude", "sid-l", "", time.Hour, 1)
	liveWrapper(t, "lost")
	at := time.Now().Add(-time.Minute).UTC()
	if err := store.UpdateEndNote("lost", "L-lost", func(n *model.EndNote) { n.LostAt = &at }); err != nil {
		t.Fatal(err)
	}
	list, err := endedRuns(f.ws.ID, map[string]bool{}, time.Now())
	if err != nil || len(list) != 1 || list[0].Reason != model.EndPTYDLost || !list[0].Ended.Equal(at) {
		t.Fatalf("offered: %+v %v", list, err)
	}
	launched := 0
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		launched++
		return ptyd.Info{ID: "new"}, nil
	}
	res := postEnded(t, f, map[string]any{"ws": f.ws.ID})
	if launched != 0 || len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Error, "分叉") {
		t.Fatalf("lost Agent resumed: launched %d, %+v", launched, res)
	}
	if list, _ := endedRuns(f.ws.ID, map[string]bool{}, time.Now()); len(list) != 1 {
		t.Fatalf("refused Agent left the list: %+v", list)
	}
}

// A session another live Agent run already continues is not resumed a
// second time, from the restore bar either.
func TestRestoreRefusesASessionAnotherRunWrites(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "b-owner", f.ws.ID, "claude", "sid-x", model.EndPTYDRestart, time.Hour, 1)
	liveWrapper(t, "b-owner")
	f.run(t, "a-ended", f.ws.ID, "claude", "sid-x", model.EndPTYDRestart, time.Hour, 0)
	metaA, _ := json.Marshal(agentMeta{Run: "a-ended", Engine: "claude"})
	if err := ptyd.UpdateRestorable(f.s.o.Paths, func([]ptyd.ManifestEntry) []ptyd.ManifestEntry {
		return []ptyd.ManifestEntry{{ID: "old-a", WS: f.ws.ID, CWD: f.root, Agent: metaA, Created: f.now}}
	}); err != nil {
		t.Fatal(err)
	}
	launched := 0
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		launched++
		return ptyd.Info{ID: "new"}, nil
	}
	w := do(t, f.s, bytes.NewReader([]byte(`{"ws":"`+f.ws.ID+`"}`)))
	var res result
	json.Unmarshal(w.Body.Bytes(), &res)
	if launched != 0 || len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Error, "b-owner") {
		t.Fatalf("second CLI on a written session: launched %d, %s", launched, w.Body)
	}
	if m, _ := store.Manifest("a-ended"); m.LaunchID != "L-a-ended" {
		t.Fatalf("refused run's launch changed: %q", m.LaunchID)
	}
}

// The run being reopened is not another writer of its own session, even
// while its record looks like a launch that is just starting.
func TestReopenDoesNotCountTheRunItselfAsTheSessionOwner(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-self", f.ws.ID, "claude", "sid-s", model.EndPTYDRestart, time.Hour, 1)
	m, _ := store.Manifest("a-self")
	m.Created = time.Now() // a fresh manifest without a runtime reads as starting
	store.Write("a-self", "manifest.json", m)
	dir, _ := store.Dir("a-self")
	if err := os.Remove(filepath.Join(dir, "runtime.json")); err != nil {
		t.Fatal(err)
	}
	metaA, _ := json.Marshal(agentMeta{Run: "a-self", Engine: "claude"})
	ptyd.UpdateRestorable(f.s.o.Paths, func([]ptyd.ManifestEntry) []ptyd.ManifestEntry {
		return []ptyd.ManifestEntry{{ID: "old-a", WS: f.ws.ID, CWD: f.root, Agent: metaA, Created: f.now}}
	})
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		return ptyd.Info{ID: "new"}, nil
	}
	w := do(t, f.s, bytes.NewReader([]byte(`{"ws":"`+f.ws.ID+`"}`)))
	var res result
	json.Unmarshal(w.Body.Bytes(), &res)
	if len(res.Restored) != 1 || len(res.Failed) != 0 {
		t.Fatalf("own run counted as the owner: %s", w.Body)
	}
}

// A run record on the same session whose CLI never started (a re-offered
// entry of a crash) does not write the session: the restore goes ahead.
func TestRestoreIgnoresARunThatNeverStarted(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-ended", f.ws.ID, "claude", "sid-n", model.EndPTYDRestart, time.Hour, 1)
	f.run(t, "b-clone", f.ws.ID, "claude", "sid-n", "", time.Hour, 0)
	dir, _ := store.Dir("b-clone")
	if err := os.Remove(filepath.Join(dir, "runtime.json")); err != nil {
		t.Fatal(err)
	}
	m, _ := store.Manifest("b-clone")
	m.Created = time.Now()
	store.Write("b-clone", "manifest.json", m)
	metaA, _ := json.Marshal(agentMeta{Run: "a-ended", Engine: "claude"})
	ptyd.UpdateRestorable(f.s.o.Paths, func([]ptyd.ManifestEntry) []ptyd.ManifestEntry {
		return []ptyd.ManifestEntry{{ID: "old-a", WS: f.ws.ID, CWD: f.root, Agent: metaA, Created: f.now}}
	})
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		return ptyd.Info{ID: "new"}, nil
	}
	w := do(t, f.s, bytes.NewReader([]byte(`{"ws":"`+f.ws.ID+`"}`)))
	var res result
	json.Unmarshal(w.Body.Bytes(), &res)
	if len(res.Restored) != 1 || len(res.Failed) != 0 {
		t.Fatalf("a never-started record blocked the restore: %s", w.Body)
	}
}

// BG20-01: 「全部续接」 does not resume a session a CLI outside Argo (an Orca
// pane) runs; it says so and points to a fork. Once that CLI exits it goes
// ahead.
func TestResumeAllRefusesASessionRunningOutsideArgo(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-outside", f.ws.ID, "claude", "sid-o", model.EndPTYDRestart, time.Hour, 1)
	held := true
	old := providers.RegisterExternalSessionOwner(func(engine, home, session string, _ func(int) bool) (providers.ExternalSessionError, bool) {
		if engine != "claude" || session != "sid-o" || home != filepath.Join(os.Getenv("HOME"), ".claude") {
			t.Errorf("owner asked for %s %s %s", engine, home, session)
		}
		return providers.ExternalSessionError{PID: 4242, Where: providers.OwnerExternal, Evidence: "claude-registry"}, held
	})
	t.Cleanup(func() { providers.RegisterExternalSessionOwner(old) })
	launched := 0
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		launched++
		return ptyd.Info{ID: "new-" + m.ID}, nil
	}
	res := postEnded(t, f, map[string]any{"ws": f.ws.ID})
	if len(res.Failed) != 1 || launched != 0 || res.Failed[0].Error != "这个会话正在别的程序里运行（进程 4242），请先在那边退出，或改用分叉" {
		t.Fatalf("resume of an outside-held session: %+v launched=%d", res, launched)
	}
	held = false
	if res := postEnded(t, f, map[string]any{"ws": f.ws.ID}); len(res.Restored) != 1 || launched != 1 {
		t.Fatalf("after the outside CLI exited: %+v", res)
	}
}

// BG44-01: a session open in one of Argo's own terminals is not "outside
// Argo": 「全部续接」 says so and names that terminal for the page to jump to.
func TestResumeAllPointsToTheArgoTerminalHoldingTheSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-held", f.ws.ID, "claude", "sid-t", model.EndPTYDRestart, time.Hour, 1)
	term, err := f.s.o.PTY().Create(ptyd.CreateSpec{WS: f.ws.ID, CWD: f.root, Command: []string{"/bin/sh", "-c", "sleep 60"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.s.o.PTY().Kill(term.ID) })
	old := providers.RegisterExternalSessionOwner(func(engine, home, session string, _ func(int) bool) (providers.ExternalSessionError, bool) {
		return providers.ExternalSessionError{PID: 4243, Where: providers.OwnerArgoTerminal, Shell: term.PID, Evidence: "argv-session"}, session == "sid-t"
	})
	t.Cleanup(func() { providers.RegisterExternalSessionOwner(old) })
	res := postEnded(t, f, map[string]any{"ws": f.ws.ID})
	if len(res.Failed) != 1 || res.Failed[0].Terminal != term.ID || !strings.HasPrefix(res.Failed[0].Error, "这个会话已在 Argo 的某个终端里打开（进程 4243）") {
		t.Fatalf("resume of a session open in an Argo terminal: %+v", res)
	}
}

// BG491-01: a record that cannot be read between the list being drawn and
// 「全部续接」 is reported failed, not silently left out (it stays offered).
// A listing whose stat still matches serves the cached manifest; the re-read
// before the launch is the one that fails. A deleted record leaves the
// listing itself, so nothing is offered or reported for it.
func TestResumeReportsARecordItCannotRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(t *testing.T, path string)
		failed bool
	}{
		{"permission", func(t *testing.T, path string) {
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"corrupt, same stat", func(t *testing.T, path string) {
			info, _ := os.Stat(path)
			if err := os.WriteFile(path, bytes.Repeat([]byte("x"), int(info.Size())), 0600); err != nil {
				t.Fatal(err)
			}
			os.Chtimes(path, info.ModTime(), info.ModTime())
		}, true},
		{"corrupt, different size", func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("{corrupt"), 0600); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"deleted", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			f := newEndedFixture(t)
			f.run(t, "a-ok", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 1)
			f.run(t, "b-gone", f.ws.ID, "claude", "sid-b", model.EndPTYDRestart, time.Hour, 2)
			var launched []string
			f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
				launched = append(launched, m.ID)
				return ptyd.Info{ID: "new-" + m.ID}, nil
			}
			w := httptest.NewRecorder() // the list the user confirms
			f.s.listEnded(w, httptest.NewRequest(http.MethodGet, "/api/restore/ended?ws="+f.ws.ID, nil))
			if !strings.Contains(w.Body.String(), `"b-gone"`) {
				t.Fatalf("list: %d %s", w.Code, w.Body)
			}
			dir, _ := store.Dir("b-gone")
			tc.break_(t, filepath.Join(dir, "manifest.json"))
			res := postEnded(t, f, map[string]any{"ws": f.ws.ID})
			if strings.Join(launched, ",") != "a-ok" || len(res.Restored) != 1 {
				t.Fatalf("launched %v, %+v", launched, res)
			}
			if !tc.failed {
				if len(res.Failed) != 0 {
					t.Fatalf("failed: %+v", res.Failed)
				}
				return
			}
			if len(res.Failed) != 1 || res.Failed[0].From != "run:b-gone" || !strings.HasPrefix(res.Failed[0].Error, "读不到这个 Agent 的记录：") {
				t.Fatalf("failed: %+v", res.Failed)
			}
			if list, _ := endedRuns(f.ws.ID, map[string]bool{}, time.Now()); len(list) != 1 || list[0].Run != "b-gone" {
				t.Fatalf("offered after: %+v", list)
			}
		})
	}
}
