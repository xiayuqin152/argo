package vscode

import (
	"strings"
	"testing"
)

func TestRestartIfIdleWaitsForTheEditorWindowsToClose(t *testing.T) {
	l := testEnv(t)
	fakeInstall(t, l)
	ts := newTestServer(t, Options{Roots: rootsOf(nil)})
	fakePID(t, ts)
	sup := supervisorPID(l)
	w := &extWindow{}
	ts.m.hub.addWindow(w)
	if err := ts.m.RestartIfIdle(); err == nil || !strings.Contains(err.Error(), "1 个编辑器窗口") || supervisorPID(l) != sup {
		t.Fatalf("restart with an open window: %v (supervisor %d→%d)", err, sup, supervisorPID(l))
	}
	ts.m.hub.removeWindow(w)
	if err := ts.m.RestartIfIdle(); err != nil {
		t.Fatal(err)
	}
	if supervisorPID(l) != 0 {
		t.Fatal("supervisor still running")
	}
	// The next editor request starts a new supervisor.
	fakePID(t, ts)
	if now := supervisorPID(l); now == 0 || now == sup {
		t.Fatalf("supervisor after restart: %d (was %d)", now, sup)
	}
}
