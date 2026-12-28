package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type driftView struct {
	Components []struct {
		Name          string `json:"name"`
		PIDs          []int  `json:"pids"`
		Current       bool   `json:"current"`
		Deleted       bool   `json:"deleted"`
		Restart       string `json:"restart"`
		Pending       bool   `json:"pending"`
		Waiting       string `json:"waiting"`
		BlockedBy     string `json:"blockedBy"`
		BlockedReason string `json:"blockedReason"`
	} `json:"components"`
	Handoff *struct {
		Status          string `json:"status"`
		BeforeTerminals int    `json:"beforeTerminals"`
		KeptTerminals   int    `json:"keptTerminals"`
		BeforeAgents    int    `json:"beforeAgents"`
		KeptAgents      int    `json:"keptAgents"`
	} `json:"handoff"`
}

func (e *e2e) components() map[string]int {
	e.t.Helper()
	var v driftView
	if c := e.api(http.MethodGet, "/api/components", nil, &v); c != 200 {
		e.t.Fatalf("components %d", c)
	}
	out := map[string]int{} // name → 1 current, 0 stale, 2 stale+pending
	for _, c := range v.Components {
		switch {
		case c.Current:
			out[c.Name] = 1
		case c.Pending:
			out[c.Name] = 2
		default:
			out[c.Name] = 0
		}
	}
	return out
}

// UD-03 on real processes: after serve moves to a new binary the
// supervisor and ptyd still run the old one. While the supervisor is stale,
// ptyd hot restart is blocked so the old supervisor cannot misreport the
// lossless handoff as terminals ending; the supervisor restarts with serve
// first, and after it is confirmed current ptyd hot restarts without closing
// the live terminal and reports the real preserved counts.
func TestE2EStaleComponentsRestartWhenIdle(t *testing.T) {
	e := newE2E(t)
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	project := filepath.Join(e.base, "home", "project")
	os.MkdirAll(project, 0700)
	var ws struct{ ID string }
	if c := e.project("drift", []string{project}, &ws); c != 200 {
		t.Fatalf("project %d", c)
	}
	var tm term
	if c := e.api("POST", "/api/terminals", map[string]any{"ws": ws.ID, "cwd": project, "command": []string{"/bin/sh"}}, &tm); c != 200 {
		t.Fatalf("terminal %d", c)
	}
	// Record stateful shell variable and shell OS PID BEFORE upgrading.
	conn := e.attach(tm.ID)
	conn.Write(context.Background(), websocket.MessageBinary, []byte("export DRIFT_STATE=LOSSLESS_OK_77; echo $$ > shell.pid; echo marker-before-upgrade\n"))
	screenUntil(t, conn, "marker-before-upgrade")
	conn.CloseNow()
	var shellPID int
	waitUntil(t, 5*time.Second, "shell.pid written", func() bool {
		raw, rerr := os.ReadFile(filepath.Join(project, "shell.pid"))
		if rerr != nil {
			return false
		}
		shellPID, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		return shellPID > 0
	})

	// An upgrade in place: a new file at the same path, then serve restarts.
	b, err := os.ReadFile(e.bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.bin+".new", b, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(e.bin+".new", e.bin); err != nil {
		t.Fatal(err)
	}
	old := e.servePID()
	syscall.Kill(old, syscall.SIGKILL)
	e.waitServe(30*time.Second, func(pid int) bool { return pid != old })
	waitUntil(t, 30*time.Second, "serve answers", func() bool { return e.api(http.MethodGet, "/api/health", nil, nil) == 200 })
	if got := e.components(); got["serve"] != 1 || got["supervise"] != 0 || got["ptyd"] != 0 {
		t.Fatalf("after the upgrade: %v", got)
	}
	var dv driftView
	if c := e.api(http.MethodGet, "/api/components", nil, &dv); c != 200 {
		t.Fatalf("get components %d", c)
	}
	sawHot, sawBlocked := false, false
	for _, comp := range dv.Components {
		if comp.Name != "ptyd" {
			continue
		}
		if comp.Restart == "hot" {
			sawHot = true
		}
		if comp.BlockedBy == "supervise" && comp.BlockedReason != "" {
			sawBlocked = true
		}
	}
	if !sawHot || !sawBlocked {
		t.Fatalf("expected ptyd restart=\"hot\" blocked by supervise, got %+v", dv.Components)
	}
	var h struct{ Components []map[string]any }
	if e.api(http.MethodGet, "/api/health", nil, &h); len(h.Components) < 3 {
		t.Fatalf("health components %v", h.Components)
	}

	// ptyd hot restart is refused while the old supervisor is still running.
	ptyd := e.ptydPID()
	if c := e.api(http.MethodPost, "/api/components/ptyd/restart", nil, nil); c != http.StatusConflict {
		t.Fatalf("restart ptyd while supervise stale: %d, want 409", c)
	}
	if got := e.ptydPID(); got != ptyd {
		t.Fatalf("blocked ptyd restart changed pid: %d -> %d", ptyd, got)
	}

	// The supervisor restarts with serve; ptyd and its terminal are untouched.
	sup := e.supervisorPID()
	if c := e.api(http.MethodPost, "/api/components/supervise/restart", nil, nil); c != 202 {
		t.Fatalf("restart supervise %d", c)
	}
	waitUntil(t, 60*time.Second, "a new supervisor", func() bool { p := e.supervisorPID(); return p > 0 && p != sup })
	waitUntil(t, 30*time.Second, "serve back", func() bool { return e.api(http.MethodGet, "/api/health", nil, nil) == 200 })
	waitUntil(t, 60*time.Second, "the restart helper exits", func() bool { return !e.running("_restart-stack") })
	if got := e.components(); got["supervise"] != 1 || got["serve"] != 1 || got["ptyd"] != 0 {
		t.Fatalf("after supervise restart: %v", got)
	}
	if got := e.ptydPID(); got != ptyd {
		t.Fatalf("supervisor restart changed ptyd pid: %d -> %d", ptyd, got)
	}
	var survived struct {
		ID    string `json:"id"`
		Alive bool   `json:"alive"`
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+tm.ID, nil, &survived); c != 200 || !survived.Alive {
		t.Fatalf("terminal did not survive supervisor restart: code=%d got=%+v", c, survived)
	}

	// Once the supervisor is confirmed current, one-click lossless hot-restart
	// upgrades ptyd WITHOUT closing the live terminal and reports N/M counts.
	ptyd = e.ptydPID()
	if c := e.api(http.MethodPost, "/api/components/ptyd/restart", nil, nil); c != 202 {
		t.Fatalf("restart ptyd %d", c)
	}
	waitUntil(t, 30*time.Second, "ptyd lossless upgrade to new binary", func() bool { return e.components()["ptyd"] == 1 })
	if e.ptydPID() == ptyd {
		t.Fatal("ptyd pid unchanged")
	}
	var after driftView
	if c := e.api(http.MethodGet, "/api/components", nil, &after); c != 200 {
		t.Fatalf("get components after handoff %d", c)
	}
	if after.Handoff == nil || after.Handoff.Status != "preserved" || after.Handoff.BeforeTerminals < 1 ||
		after.Handoff.KeptTerminals != after.Handoff.BeforeTerminals ||
		after.Handoff.KeptAgents != after.Handoff.BeforeAgents {
		t.Fatalf("handoff report = %+v", after.Handoff)
	}
	// Verify the live terminal survived with Alive=true and the EXACT same shell OS PID and env state!
	if c := e.api(http.MethodGet, "/api/terminals/"+tm.ID, nil, &survived); c != 200 || !survived.Alive {
		t.Fatalf("terminal did not survive lossless ptyd restart: code=%d got=%+v", c, survived)
	}
	afterConn := e.attach(tm.ID)
	afterConn.Write(context.Background(), websocket.MessageBinary, []byte("echo survived-$DRIFT_STATE-$$\n"))
	screenUntil(t, afterConn, "survived-LOSSLESS_OK_77-"+strconv.Itoa(shellPID))
	afterConn.CloseNow()

	if got := e.components(); got["supervise"] != 1 || got["serve"] != 1 || got["ptyd"] != 1 {
		t.Fatalf("after the restarts: %v", got)
	}
	if c := e.api(http.MethodPost, "/api/components/supervise/restart", nil, nil); c != http.StatusConflict {
		t.Fatalf("restart of a current component: %d", c)
	}
}

// Regression: when argo serve --daemon is started from a shell carrying an
// outer Argo's LOOM_TERMINAL_ID / LOOM_RUN_ID / LOOM_TASK_ID, spawnSupervisor
// and runServeOptions must strip those caller identity variables immediately
// so neither the supervisor/serve nor a subsequent daemon-spawned
// `argo _restart-stack` helper carries stale caller claims into `cli.operator`.
func TestE2EStackRestartWithInheritedOuterLoomEnv(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	cleanEnv := append([]string(nil), e.env...)
	e.env = append(append([]string(nil), cleanEnv...),
		"LOOM_TERMINAL_ID=outer-terminal",
		"LOOM_RUN_ID=outer-run",
		"LOOM_TASK_ID=outer-task",
	)
	e.startDaemon()
	e.env = cleanEnv

	assertCleanCallerEnv := func(label string, pid int) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
		if err != nil {
			return
		}
		for _, kv := range strings.Split(string(raw), "\x00") {
			key, _, _ := strings.Cut(kv, "=")
			if key == "LOOM_TERMINAL_ID" || key == "LOOM_RUN_ID" || key == "LOOM_TASK_ID" {
				t.Fatalf("%s pid %d still inherited stripped env %q", label, pid, kv)
			}
		}
	}
	assertCleanCallerEnv("initial supervisor", e.supervisorPID())
	assertCleanCallerEnv("initial serve", e.servePID())

	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)

	// Upgrade binary in place and restart serve so supervise is stale.
	b, err := os.ReadFile(e.bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.bin+".new", b, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(e.bin+".new", e.bin); err != nil {
		t.Fatal(err)
	}
	old := e.servePID()
	syscall.Kill(old, syscall.SIGKILL)
	e.waitServe(30*time.Second, func(pid int) bool { return pid != old })
	waitUntil(t, 30*time.Second, "serve answers", func() bool { return e.api(http.MethodGet, "/api/health", nil, nil) == 200 })
	if got := e.components(); got["serve"] != 1 || got["supervise"] != 0 {
		t.Fatalf("after in-place upgrade: %v", got)
	}
	assertCleanCallerEnv("restarted serve before stack restart", e.servePID())

	sup := e.supervisorPID()
	if c := e.api(http.MethodPost, "/api/components/supervise/restart", nil, nil); c != http.StatusAccepted {
		t.Fatalf("restart supervise %d", c)
	}
	waitUntil(t, 60*time.Second, "a new supervisor", func() bool { p := e.supervisorPID(); return p > 0 && p != sup })
	waitUntil(t, 30*time.Second, "serve back", func() bool { return e.api(http.MethodGet, "/api/health", nil, nil) == 200 })
	waitUntil(t, 60*time.Second, "the restart helper exits", func() bool { return !e.running("_restart-stack") })
	if got := e.components(); got["supervise"] != 1 || got["serve"] != 1 {
		t.Fatalf("after stack restart with inherited outer LOOM_* env: %v", got)
	}
	assertCleanCallerEnv("restarted supervisor", e.supervisorPID())
	assertCleanCallerEnv("restarted serve", e.servePID())
	var health struct {
		Warnings []struct {
			Component string `json:"component"`
			Message   string `json:"message"`
		} `json:"warnings"`
	}
	if c := e.api(http.MethodGet, "/api/health", nil, &health); c != http.StatusOK {
		t.Fatalf("health %d", c)
	}
	for _, w := range health.Warnings {
		if w.Component == "restart-stack" {
			t.Fatalf("unexpected restart-stack warning: %+v", w)
		}
	}
}

// running reports whether a process of this test runs `loomd <sub>`.
func (e *e2e) running(sub string) bool {
	dirs, _ := os.ReadDir("/proc")
	for _, d := range dirs {
		b, err := os.ReadFile(filepath.Join("/proc", d.Name(), "cmdline"))
		if err == nil && strings.Contains(string(b), e.base) && strings.Contains(string(b), "\x00"+sub+"\x00") {
			return true
		}
	}
	return false
}

func (e *e2e) supervisorPID() int {
	b, _ := os.ReadFile(filepath.Join(e.state, "loom", "supervise", "supervisor.pid"))
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

func waitUntil(t *testing.T, timeout time.Duration, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(timeout); !ok(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}
