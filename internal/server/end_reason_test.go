package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// endRun records a run whose launch L-<id> ended with the wrapper's reason
// (empty: an older wrapper).
func endRun(t *testing.T, id, reason string) {
	t.Helper()
	m := model.Manifest{Version: 1, ID: id, WorkspaceID: "ws", LaunchID: "L-" + id, Created: time.Now(), Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	code := 129
	if err := store.Write(id, "runtime.json", model.Runtime{LaunchID: m.LaunchID, PID: 1, Started: now, Exited: &now, ExitCode: &code, EndReason: reason}); err != nil {
		t.Fatal(err)
	}
}

func readEnd(t *testing.T, id string) model.Runtime {
	t.Helper()
	var rt model.Runtime
	if err := store.Read(id, "runtime.json", &rt); err != nil {
		t.Fatal(err)
	}
	return rt
}

// waitEnd waits until the recorder has nothing pending, then returns the
// run's record.
func waitEnd(t *testing.T, r *endRecorder, id string) model.Runtime {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		r.mu.Lock()
		busy := len(r.pending) > 0 || r.applying
		r.mu.Unlock()
		if !busy {
			return readEnd(t, id)
		}
		if time.Now().After(deadline) {
			t.Fatalf("verdicts still pending: %+v", r.pending)
		}
	}
}

// A new ptyd PID ends the launches the old one had alive with ptyd_restart. A
// reason the CLI gave itself (exit, signal) stays; a hangup or no recorded
// reason is refined.
func TestNewPTYDRecordsWhyItsAgentsEnded(t *testing.T) {
	e := newEnv(t)
	r := e.s.ends
	endRun(t, "hup", model.EndHangup)
	endRun(t, "unrecorded", "")
	endRun(t, "exit", model.EndExit)
	endRun(t, "crash", model.EndSignal(6))
	endRun(t, "gone", model.EndPTYDRestart) // the wrapper saw its master close
	alive := map[string]string{"hup": "L-hup", "unrecorded": "L-unrecorded", "exit": "L-exit", "crash": "L-crash", "gone": "L-gone"}
	r.observePTYD(100, alive, time.Now())
	r.observePTYD(101, map[string]string{}, time.Now())
	waitEnd(t, r, "hup")
	for run, want := range map[string]string{"hup": model.EndPTYDRestart, "unrecorded": model.EndPTYDRestart, "exit": model.EndExit, "crash": "signal:6", "gone": model.EndPTYDRestart} {
		if got := readEnd(t, run).EndReason; got != want {
			t.Errorf("%s: end_reason %q, want %q", run, got, want)
		}
	}
	// The same PID again is not a restart.
	endRun(t, "same", model.EndHangup)
	r.observePTYD(102, map[string]string{"same": "L-same"}, time.Now())
	r.observePTYD(102, map[string]string{}, time.Now())
	if got := waitEnd(t, r, "same").EndReason; got != model.EndHangup {
		t.Fatalf("unchanged ptyd: end_reason %q", got)
	}
}

// The verdict belongs to one launch: once the run is relaunched (the new
// launch id is in the manifest before its wrapper writes anything), the
// previous launch's verdict is dropped; a verdict for the new launch never
// lands on the previous launch's record either.
func TestEndVerdictSkipsARelaunchedRun(t *testing.T) {
	e := newEnv(t)
	r := e.s.ends
	for _, c := range []struct{ name, verdict string }{{"old-verdict", "L-re"}, {"new-verdict", "L-next"}} {
		t.Run(c.name, func(t *testing.T) {
			endRun(t, "re-"+c.name, model.EndHangup)
			run := "re-" + c.name
			m, _ := store.Manifest(run)
			m.LaunchID = "L-next" // restore wrote the manifest; the new wrapper has not started
			store.Write(run, "manifest.json", m)
			launch := c.verdict
			if launch == "L-re" {
				launch = "L-" + run
			}
			r.mu.Lock()
			r.addLocked(run, launch, model.EndPTYDRestart, time.Now())
			r.mu.Unlock()
			r.kick()
			if rt := waitEnd(t, r, run); rt.EndReason != model.EndHangup {
				t.Fatalf("record changed across launches: %+v", rt)
			}
		})
	}
}

// While the wrapper still runs (it is writing its exit), the verdict waits;
// a wrapper killed with its terminal never writes Exited, and the record
// still gets the reason and when it was recorded.
func TestEndVerdictWaitsForTheWrapper(t *testing.T) {
	e := newEnv(t)
	r := e.s.ends
	m := model.Manifest{Version: 1, ID: "live", WorkspaceID: "ws", LaunchID: "L-live", Created: time.Now(), Profile: model.Profile{Engine: "claude"}}
	store.Create(m)
	now := time.Now().UTC()
	self := model.Runtime{LaunchID: "L-live", PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: now}
	store.Write("live", "runtime.json", self)
	r.mu.Lock()
	r.addLocked("live", "L-live", model.EndUserClose, time.Now())
	r.mu.Unlock()
	r.kick()
	time.Sleep(3 * endApplyEvery)
	if rt := readEnd(t, "live"); rt.EndReason != "" {
		t.Fatalf("written while the wrapper runs: %+v", rt)
	}
	// The wrapper is gone without an exit record (its PID start no longer matches).
	self.ProcessStart = "0"
	store.Write("live", "runtime.json", self)
	rt := waitEnd(t, r, "live")
	if rt.EndReason != model.EndUserClose || rt.EndedAt == nil || rt.Exited != nil {
		t.Fatalf("killed wrapper: %+v", rt)
	}
}

// A ptyd that died while serve was down left its open terminals in the
// restore list: serve's first listing of the new ptyd records them.
func TestRestoreListRunsEndedWithPTYD(t *testing.T) {
	e := newEnv(t)
	r := e.s.ends
	endRun(t, "left", model.EndHangup)
	meta, _ := json.Marshal(agentMeta{Run: "left", Engine: "claude"})
	paths := ptyd.PathsFor(e.s.PTY.Socket)
	if err := ptyd.UpdateRestorable(paths, func([]ptyd.ManifestEntry) []ptyd.ManifestEntry {
		return []ptyd.ManifestEntry{{ID: "t-left", WS: "ws", Agent: meta, Created: time.Now()}}
	}); err != nil {
		t.Fatal(err)
	}
	r.observePTYD(200, map[string]string{}, time.Now())
	if got := waitEnd(t, r, "left").EndReason; got != model.EndPTYDRestart {
		t.Fatalf("end_reason %q", got)
	}
}

// Closing a live Agent's terminal is the user's close; closing the tab of an
// Agent that had already exited keeps what it recorded.
func TestDeleteTerminalRecordsUserClose(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		run, cmd, want string
	}{
		{"closed", "sleep 30", model.EndUserClose},
		{"exited", "true", ""},
	} {
		endRun(t, c.run, "")
		meta, _ := json.Marshal(agentMeta{Run: c.run, Engine: "claude"})
		info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: "ws", CWD: t.TempDir(), Command: []string{"/bin/sh", "-c", c.cmd}, Agent: meta})
		if err != nil {
			t.Fatal(err)
		}
		if c.want == "" {
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if got, err := e.s.PTY.Get(info.ID); err == nil && !got.Alive {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("terminal did not exit")
				}
			}
		}
		e.api(http.MethodDelete, "/api/terminals/"+info.ID, nil, nil)
		if got := waitEnd(t, e.s.ends, c.run).EndReason; got != c.want {
			t.Errorf("%s: end_reason %q, want %q", c.run, got, c.want)
		}
	}
}

// The Agent hub's own poll feeds the recorder: a new ptyd PID in its listing
// records ptyd_restart for the Agent that was alive in the previous one.
func TestHubPollRecordsPTYDRestart(t *testing.T) {
	e := newEnv(t)
	run := "polled"
	endRun(t, run, model.EndHangup)
	socket := filepath.Join(filepath.Dir(e.home), "stepped-end.sock")
	setPTY, lists, closePTY := steppedRestartPTY(t, socket)
	meta, _ := json.Marshal(agentMeta{Run: run, Engine: "claude"})
	// Alive in ptyd 100: the wrapper's exit is on disk but the hub reads the
	// launch as running until its record says so; start it running.
	now := time.Now().UTC()
	store.Write(run, "runtime.json", model.Runtime{LaunchID: "L-" + run, PID: 1, Started: now})
	setPTY(100, []ptyd.Info{{ID: "t1", WS: "ws", Alive: true, Agent: meta}})
	s := &Server{PTY: &ptyd.Client{Socket: socket}, WS: e.s.WS, ctx: e.s.ctx, timing: Timing{PollEvery: time.Millisecond}}
	s.loadEvery.Store(int64(time.Nanosecond))
	s.agents, s.queue, s.continues, s.ends = newAgentHub(s), newQueueHub(s), newContinueEngine(s), newEndRecorder(s)
	s.trust = newTrustNotices()
	t.Cleanup(func() { s.agents.close(); closePTY(); s.bg.Wait() })
	_, cancel := s.agents.subscribe()
	defer cancel()
	next := func() restartListing {
		t.Helper()
		select {
		case l := <-lists:
			return l
		case <-time.After(5 * time.Second):
			t.Fatal("poll did not reach its next list barrier")
			return restartListing{}
		}
	}
	blocked := next()
	// ptyd 100 lists the live Agent until the hub has read it (its first
	// read runs in the background).
	for deadline := time.Now().Add(5 * time.Second); ; {
		close(blocked.ready)
		blocked = next()
		s.ends.mu.Lock()
		seen := s.ends.alive[run] == "L-"+run
		s.ends.mu.Unlock()
		if seen {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the hub never saw the Agent alive")
		}
	}
	// ptyd dies; the wrapper records its hangup; a new ptyd answers.
	store.Write(run, "runtime.json", model.Runtime{LaunchID: "L-" + run, PID: 1, Started: now, Exited: &now, EndReason: model.EndHangup})
	setPTY(101, nil)
	close(blocked.ready) // the listing captured before the restart, still 100
	blocked = next()
	close(blocked.ready) // 101
	next()
	if got := waitEnd(t, s.ends, run).EndReason; got != model.EndPTYDRestart {
		t.Fatalf("end_reason %q, want ptyd_restart", got)
	}
}

// The session library row says how the session's newest run ended; a newer
// run that is still running has no end yet.
func TestSessionLibraryShowsTheNewestRunsEnd(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-7777-4000-8000-000000000001"
	writeClaudeSession(t, e.home, root, id, "排查登录失败", "登录失败排查")
	m := model.Manifest{Version: 1, ID: "20261101-191800-aaaaaaaa", WorkspaceID: ws, CWD: root, LaunchID: "L1", RootSessionID: id, Created: time.Now().Add(-time.Hour), Profile: model.Profile{Name: "Claude Code", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	ended := time.Date(2026, 11, 1, 11, 18, 44, 0, time.UTC)
	code := 134
	store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", PID: 1, Started: ended.Add(-6 * time.Hour), Exited: &ended, ExitCode: &code, EndReason: model.EndPTYDRestart})
	var list []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &list)
	if len(list) != 1 || list[0].Run != m.ID || list[0].EndReason != model.EndPTYDRestart || list[0].ExitCode == nil || *list[0].ExitCode != 134 || !list[0].Ended.Equal(ended) {
		t.Fatalf("history row: %+v", list)
	}
	// Resumed: the newer run is running, so the row shows no end.
	m2 := m
	m2.ID, m2.LaunchID, m2.Created = "20261101-192000-bbbbbbbb", "L2", time.Now()
	if err := store.Create(m2); err != nil {
		t.Fatal(err)
	}
	store.Write(m2.ID, "runtime.json", model.Runtime{LaunchID: "L2", PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: time.Now()})
	list = nil
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &list)
	if len(list) != 1 || list[0].Run != "" || list[0].EndReason != "" || list[0].ExitCode != nil {
		t.Fatalf("running newest run still shows an end: %+v", list)
	}
}

func writeLiveClaudeRegistry(t *testing.T, claudeHome, cwd, sessionID string) string {
	t.Helper()
	// Linux /proc still reports the original environment after t.Setenv.
	// Launch the registry owner with the fixture's Claude home.
	cmd := exec.Command("cat")
	cmd.Dir = cwd
	cmd.Env = []string{"CLAUDE_CONFIG_DIR=" + claudeHome}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	})
	pid := cmd.Process.Pid
	start := providers.ProcessStart(pid)
	if start == "" {
		t.Fatal("empty ProcessStart for registry fixture")
	}
	dir := filepath.Join(claudeHome, "sessions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%d.json", pid))
	body, err := json.Marshal(map[string]any{
		"pid":       pid,
		"sessionId": sessionID,
		"cwd":       cwd,
		"kind":      "interactive",
		"procStart": start,
		"status":    "busy",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// UX-37: a manually resumed live session must not show the ended badge from an
// earlier managed run on GET /api/sessions, while EndPTYDLost stays visible and
// live sessions in another native home do not leak across homes.
func TestSessionLibrarySuppressesEndedBadgeForLiveResumedSession(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "resumed-live")
	ws := e.workspace(root)

	sidLive := "5f0c6a7e-7777-4000-8000-000000000011"
	sidLost := "5f0c6a7e-7777-4000-8000-000000000012"
	sidCross := "5f0c6a7e-7777-4000-8000-000000000013"

	writeClaudeSession(t, e.home, root, sidLive, "手动续接会话", "手动续接")
	writeClaudeSession(t, e.home, root, sidLost, "ptyd丢失会话", "ptyd丢失")
	writeClaudeSession(t, e.home, root, sidCross, "跨目录会话", "跨目录")

	ended := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	zero := 0
	for _, tc := range []struct {
		runID, sid string
		lost       bool
	}{
		{"20261102-100000-aaaaaaaa", sidLive, false},
		{"20261102-100001-bbbbbbbb", sidLost, true},
		{"20261102-100002-cccccccc", sidCross, false},
	} {
		m := model.Manifest{
			Version: 1, ID: tc.runID, WorkspaceID: ws, CWD: root, LaunchID: "L1",
			RootSessionID: tc.sid, Created: ended.Add(-time.Hour),
			Profile: model.Profile{Name: "Claude Code", Engine: "claude"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if tc.lost {
			if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", PID: 1, Started: ended.Add(-time.Hour)}); err != nil {
				t.Fatal(err)
			}
			if err := store.Write(m.ID, "end_note.json", model.EndNote{LaunchID: "L1", LostAt: &ended}); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", PID: 1, Started: ended.Add(-time.Hour), Exited: &ended, ExitCode: &zero, EndReason: model.EndExit}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Mark sidLive as live via cached unmanaged terminal observation on an alive PTY
	// (plus Claude registry on Linux).
	info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	e.s.terminalObservations.noteManualSession(info, "claude", os.Getpid(), providers.ProcessStart(os.Getpid()), providers.ManualSession{
		Engine:       "claude",
		ID:           sidLive,
		PID:          os.Getpid(),
		ProcessStart: providers.ProcessStart(os.Getpid()),
		Transcript:   filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), sidLive+".jsonl"),
	})

	// Mark sidLost as live via an active background task: EndPTYDLost must STILL be preserved.
	// Also mark sidCross as live in a DIFFERENT native home: must NOT suppress sidCross in ~/.claude.
	otherHome := filepath.Join(t.TempDir(), ".claude-other")
	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	writeTask := func(taskID, sid, nativeHome string) {
		t.Helper()
		dir := filepath.Join(tasksDir, taskID)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		meta := providers.TaskMeta{
			ID:         taskID,
			Name:       taskID,
			Engine:     "claude",
			SessionID:  sid,
			NativeHome: nativeHome,
			Status:     providers.TaskRunning,
			Workdir:    root,
		}
		b, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeTask("task-lost", sidLost, filepath.Join(e.home, ".claude"))
	writeTask("task-cross", sidCross, otherHome)

	if runtime.GOOS == "linux" {
		// Also verify direct Claude process registry detection works without PTY observation.
		writeLiveClaudeRegistry(t, filepath.Join(e.home, ".claude"), root, sidLive)
	}

	var list []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &list)
	byID := map[string]sessionView{}
	for _, v := range list {
		byID[v.ID] = v
	}

	if v := byID[sidLive]; v.Run != "" || v.EndReason != "" || v.ExitCode != nil || !v.Ended.IsZero() {
		t.Fatalf("live resumed session still shows ended metadata: %+v", v)
	}
	if v := byID[sidLost]; v.EndReason != model.EndPTYDLost || v.Run == "" {
		t.Fatalf("EndPTYDLost was not preserved: %+v", v)
	}
	if v := byID[sidCross]; v.EndReason != model.EndExit || v.Run == "" {
		t.Fatalf("live session in another native home suppressed ended badge: %+v", v)
	}
}
