package server

import (
	"fmt"
	"net/http"
	"os/exec"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// UD02-2: ptyd stays resident across loomd upgrades (D56), so the ptyd that
// replaces a crashed one is started by the newer serve and runs another
// binary. That is a ptyd restart, not an upgrade.
func TestPTYDCrashAfterAnUpgradeIsARestart(t *testing.T) {
	e := newEnv(t)
	r := e.s.ends
	// ptyd 100 was started by the old serve, 101 by the upgraded one.
	endRun(t, "crashed", model.EndHangup)
	r.observePTYD(100, map[string]string{"crashed": "L-crashed"}, time.Now())
	r.observePTYD(101, map[string]string{}, time.Now())
	if got := waitEnd(t, r, "crashed").EndReason; got != model.EndPTYDRestart {
		t.Fatalf("end_reason %q, want ptyd_restart", got)
	}
}

// UD02-3 (D69): a wrapper still running under another ptyd (an upgrade to
// another ptyd protocol) is lost: serve notes it, and the session library
// shows ptyd_lost. A wrapper under this ptyd, an orphan with no ptyd parent,
// a listed terminal and an exited launch are not lost.
func TestWrapperUnderAnotherPTYDIsLost(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	r := e.s.ends
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	type parent struct {
		ppid int
		ptyd bool
	}
	parents := map[int]parent{}
	r.parent = func(pid int) (int, bool) { p := parents[pid]; return p.ppid, p.ptyd }
	cases := []struct {
		run  string
		p    parent
		lost bool
	}{
		{"other-ptyd", parent{900, true}, true},
		{"this-ptyd", parent{200, true}, false},
		{"orphan", parent{0, false}, false},
		{"listed", parent{900, true}, false},
		{"exited", parent{900, true}, false},
	}
	for i, c := range cases {
		// A live stand-in for the wrapper: its own PID and start ticks.
		proc := exec.Command("sleep", "60")
		if err := proc.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { proc.Process.Kill(); proc.Wait() })
		pid := proc.Process.Pid
		parents[pid] = c.p
		sid := fmt.Sprintf("5f0c6a7e-8888-4000-8000-00000000000%d", i)
		writeClaudeSession(t, e.home, root, sid, "任务", "任务 "+c.run)
		m := model.Manifest{Version: 1, ID: c.run, WorkspaceID: ws, CWD: root, LaunchID: "L-" + c.run, RootSessionID: sid, Created: time.Now(), Profile: model.Profile{Name: "Claude Code", Engine: "claude"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		rt := model.Runtime{LaunchID: m.LaunchID, PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now().UTC()}
		if c.run == "exited" {
			now := time.Now().UTC()
			rt.Exited = &now
		}
		if err := store.Write(c.run, "runtime.json", rt); err != nil {
			t.Fatal(err)
		}
	}
	r.observePTYD(200, map[string]string{"listed": "L-listed"}, time.Now())
	for _, c := range cases {
		m, _ := store.Manifest(c.run)
		n, err := store.ReadEndNote(m)
		if err != nil || (n.LostAt != nil) != c.lost {
			t.Errorf("%s: note %+v %v, lost want %v", c.run, n, err, c.lost)
		}
	}
	var list []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &list)
	got := map[string]string{}
	for _, v := range list {
		got[v.Run] = v.EndReason
	}
	if got["other-ptyd"] != model.EndPTYDLost || got["this-ptyd"] != "" || got["orphan"] != "" {
		t.Fatalf("session rows: %+v", got)
	}
}
