package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/testisolate"
	"loom/internal/worktreesetup"
)

// launchEnv holds initialisation at an owned blocking gate before running init.
func launchEnv(t *testing.T, init string) (e *env, ws, repo, wt string, gate *testisolate.Gate) {
	t.Helper()
	e, ws, repo = setupTestEnv(t)
	gate = testisolate.NewGate(t)
	fakeAgent(t, e)
	init = "echo started > started.txt; " + gate.Command() + " || exit $?; " + init
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Init: init, TimeoutSeconds: 30}); err != nil {
		t.Fatal(err)
	}
	wt = e.createSetupTask(ws, "slow")
	// Resolved path: the one the init command runs in.
	st, _ := worktreesetup.StatusForDir(wt)
	wt = st.Worktree
	return e, ws, repo, wt, gate
}

const readyInit = "echo ready > ready.txt"

func waitStarted(t *testing.T, wt string) {
	t.Helper()
	eventually(t, "init started", func() bool {
		_, err := os.Stat(filepath.Join(wt, "started.txt"))
		return err == nil
	})
}

func (e *env) launches(ws string) []launchView {
	e.t.Helper()
	var out []launchView
	e.api(http.MethodGet, "/api/launches?ws="+ws, nil, &out)
	return out
}

func readPending(t *testing.T, id string) (pendingLaunch, error) {
	t.Helper()
	dir, err := store.Dir(id)
	if err != nil {
		t.Fatal(err)
	}
	var rec pendingLaunch
	b, err := os.ReadFile(filepath.Join(dir, pendingLaunchFile))
	if err == nil {
		err = json.Unmarshal(b, &rec)
	}
	return rec, err
}

func postPending(t *testing.T, e *env, body map[string]any) (int, map[string]any) {
	t.Helper()
	body["afterSetup"] = true
	w := e.do(http.MethodPost, "/api/agents", body, bearer)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestPendingLaunchStartsWhenInitialisationSucceeds(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, wt, gate := launchEnv(t, readyInit)
	waitStarted(t, wt)
	sub, unsub := e.s.agents.subscribe()
	defer unsub()
	code, out := postPending(t, e, map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC", "context": "task:slow", "prompt": "line one\nline two", "autonomy": "readonly"})
	if code != http.StatusAccepted || out["pending"] == "" {
		t.Fatalf("pending launch: %d %v", code, out)
	}
	id := out["pending"].(string)
	// The record holds everything the launch needs, beside the future manifest.
	rec, err := readPending(t, id)
	if err != nil || rec.Request.Profile != "Fake CC" || rec.Request.CWD != wt || rec.Request.Context != "task:slow" || rec.Request.Prompt != "line one\nline two" || rec.Request.Autonomy != "readonly" || rec.State != launchWaiting {
		t.Fatalf("record: %+v %v", rec, err)
	}
	if n := len(e.terminals(t)); n != 0 {
		t.Fatalf("Agent started during initialisation: %d terminals", n)
	}
	// One waiting launch per worktree: a second ＋ names the first.
	code, dup := postPending(t, e, map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC"})
	if code != http.StatusConflict || dup["error"] != launchDuplicateText || dup["pending"] != id {
		t.Fatalf("duplicate: %d %v", code, dup)
	}
	gate.Release()
	var started launchView
	eventually(t, "launch started", func() bool {
		for _, v := range e.launches(ws) {
			if v.ID == id && v.State == launchStarted {
				started = v
				return true
			}
		}
		return false
	})
	if started.Terminal == nil || started.Terminal.Agent == nil || started.Terminal.Agent.Run != id || started.Terminal.Launch != id {
		t.Fatalf("started view: %+v", started.Terminal)
	}
	if _, err := readPending(t, id); !os.IsNotExist(err) {
		t.Fatalf("record left after start: %v", err)
	}
	// The ＋ menu's permission level outlives the wait (FT8-03 + FT72-02).
	if m, err := store.Manifest(id); err != nil || m.CWD != wt || m.Autonomy != "readonly" {
		t.Fatalf("run manifest: %+v %v", m, err)
	}
	if n := len(e.terminals(t)); n != 1 {
		t.Fatalf("terminals after start: %d", n)
	}
	// The terminal list names the launch too, so a reloaded page can put the
	// terminal into the placeholder's slot.
	var tv terminalView
	e.api(http.MethodGet, "/api/terminals/"+started.Terminal.ID, nil, &tv)
	if tv.Launch != id {
		t.Fatalf("terminal view launch: %q", tv.Launch)
	}
	// Pages heard about it on the agents socket (no run, launch:true).
	deadline := time.After(5 * time.Second)
	for seen := 0; seen < 2; {
		select {
		case ev := <-sub.C:
			if ev.Launch && ev.WS == ws && ev.Run == "" {
				seen++
			}
		case <-deadline:
			t.Fatalf("launch events: %d of created+started", seen)
		}
	}
}

// Core: a failure in the middle keeps the record (and the prompt) and the
// user can retry; the retried launch starts once and leaves nothing behind.
func TestPendingLaunchBlockedByFailureThenRetried(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, repo, wt, gate := launchEnv(t, "echo broken; exit 3")
	waitStarted(t, wt)
	code, out := postPending(t, e, map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC", "prompt": "keep me"})
	if code != http.StatusAccepted {
		t.Fatalf("pending: %d %v", code, out)
	}
	id := out["pending"].(string)
	gate.Release()
	var blocked launchView
	eventually(t, "blocked by failure", func() bool {
		l := e.launches(ws)
		if len(l) == 1 && l[0].State == launchBlocked {
			blocked = l[0]
			return true
		}
		return false
	})
	if blocked.Error != "" || blocked.Setup == nil || blocked.Setup.State != worktreesetup.StateFailed || !strings.Contains(blocked.Setup.LogTail, "broken") || blocked.Prompt != "keep me" {
		t.Fatalf("blocked view: %+v %+v", blocked, blocked.Setup)
	}
	if rec, err := readPending(t, id); err != nil || rec.State != launchBlocked {
		t.Fatalf("blocked record on disk: %+v %v", rec, err)
	}
	if n := len(e.terminals(t)); n != 0 {
		t.Fatalf("Agent started after a failed initialisation: %d", n)
	}
	// Fix the command and retry from the launch.
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Init: "echo fixed > fixed.txt"}); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodPost, "/api/launches/"+id+"/retry", nil, bearer); w.Code != http.StatusAccepted {
		t.Fatalf("retry: %d %s", w.Code, w.Body)
	}
	eventually(t, "retried launch started", func() bool {
		l := e.launches(ws)
		return len(l) == 1 && l[0].State == launchStarted
	})
	if _, err := os.Stat(filepath.Join(wt, "fixed.txt")); err != nil {
		t.Fatalf("retry did not rerun the initialisation: %v", err)
	}
	if n := len(e.terminals(t)); n != 1 {
		t.Fatalf("terminals after retry: %d", n)
	}
	if _, err := readPending(t, id); !os.IsNotExist(err) {
		t.Fatalf("record left: %v", err)
	}
}

// The launch itself can fail after a good initialisation (the CLI went
// away); the record keeps the reason and retrying starts it.
func TestPendingLaunchKeepsLaunchFailure(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, wt, gate := launchEnv(t, readyInit)
	waitStarted(t, wt)
	_, out := postPending(t, e, map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC"})
	id := out["pending"].(string)
	bin := filepath.Dir(e.s.Exe)
	os.Rename(filepath.Join(bin, "fakecc"), filepath.Join(bin, "fakecc.off"))
	gate.Release()
	var blocked launchView
	eventually(t, "launch failure recorded", func() bool {
		l := e.launches(ws)
		if len(l) == 1 && l[0].State == launchBlocked {
			blocked = l[0]
			return true
		}
		return false
	})
	if !strings.Contains(blocked.Error, "未安装") || blocked.Setup.State != worktreesetup.StateSucceeded {
		t.Fatalf("launch failure: %+v", blocked)
	}
	os.Rename(filepath.Join(bin, "fakecc.off"), filepath.Join(bin, "fakecc"))
	if w := e.do(http.MethodPost, "/api/launches/"+id+"/retry", nil, bearer); w.Code != http.StatusAccepted {
		t.Fatalf("retry: %d %s", w.Code, w.Body)
	}
	eventually(t, "started after retry", func() bool {
		l := e.launches(ws)
		return len(l) == 1 && l[0].State == launchStarted
	})
}

// Skipping while the initialisation runs stops it first; the Agent never
// runs beside it.
func TestPendingLaunchSkipStopsRunningInitialisation(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, wt, gate := launchEnv(t, readyInit)
	waitStarted(t, wt)
	_, out := postPending(t, e, map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC"})
	id := out["pending"].(string)
	w := e.do(http.MethodPost, "/api/launches/"+id+"/skip", nil, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("skip: %d %s", w.Code, w.Body)
	}
	var tv terminalView
	json.Unmarshal(w.Body.Bytes(), &tv)
	if tv.Agent == nil || tv.Agent.Run != id || tv.Launch != id {
		t.Fatalf("skip result: %+v", tv)
	}
	st, _ := worktreesetup.StatusForDir(wt)
	if st.State != worktreesetup.StateFailed || st.Error != worktreesetup.ErrCancelled.Error() {
		t.Fatalf("initialisation after skip: %+v", st)
	}
	// The killed command never reaches its last line.
	gate.Release()
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(wt, "ready.txt")); !os.IsNotExist(err) {
		t.Fatalf("initialisation kept running after skip: %v", err)
	}
	if n := len(e.terminals(t)); n != 1 {
		t.Fatalf("terminals: %d", n)
	}
}

// Core: confirm-then-act with the state changing in between. The user's
// button arrives after loomd claimed the launch: it is refused instead of
// deleting the record or rerunning the initialisation beside a starting
// Agent, and every action after the start finds nothing to do.
func TestPendingLaunchActionsAfterStateChanged(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, wt, gate := launchEnv(t, readyInit)
	waitStarted(t, wt)
	_, out := postPending(t, e, map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC"})
	id := out["pending"].(string)
	h := e.s.launches
	h.mu.Lock()
	err := h.setStateLocked(h.recs[id], launchLaunching, "")
	rec := h.recs[id]
	h.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"cancel", "retry", "skip"} {
		// The page (and its e2e stub) relies on the code, not the text.
		if w := e.do(http.MethodPost, "/api/launches/"+id+"/"+action, nil, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"launch_launching"`) {
			t.Fatalf("%s while launching: %d %s", action, w.Code, w.Body)
		}
	}
	gate.Release()
	if st := waitSetup(t, e, wt); st.State != worktreesetup.StateSucceeded {
		t.Fatalf("setup: %+v", st)
	}
	if _, err := h.launch(t.Context(), rec, false); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"cancel", "skip", "retry"} {
		if w := e.do(http.MethodPost, "/api/launches/"+id+"/"+action, nil, bearer); w.Code != http.StatusNotFound {
			t.Fatalf("%s after start: %d %s", action, w.Code, w.Body)
		}
	}
	if n := len(e.terminals(t)); n != 1 {
		t.Fatalf("terminals: %d", n)
	}
}

func TestPendingLaunchCancelLeavesInitialisationAndNoRecord(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, wt, gate := launchEnv(t, readyInit)
	waitStarted(t, wt)
	_, out := postPending(t, e, map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC"})
	id := out["pending"].(string)
	if w := e.do(http.MethodPost, "/api/launches/"+id+"/cancel", nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	dir, _ := store.Dir(id)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("pending run directory left: %v", err)
	}
	gate.Release()
	if st := waitSetup(t, e, wt); st.State != worktreesetup.StateSucceeded {
		t.Fatalf("cancel stopped the initialisation: %+v", st)
	}
	time.Sleep(3 * launchPoll)
	if n := len(e.terminals(t)); n != 0 || len(e.launches(ws)) != 0 {
		t.Fatalf("cancelled launch started: %d terminals", n)
	}
}

// A loomd restart keeps waiting launches; an attempt that was under way is
// not started a second time behind the user's back.
func TestPendingLaunchSurvivesRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, wt, _ := launchEnv(t, readyInit)
	waitStarted(t, wt)
	_, out := postPending(t, e, map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC", "prompt": "需求"})
	id := out["pending"].(string)
	// A second record, interrupted mid-launch by the "crash".
	interrupted := pendingLaunch{Version: pendingLaunchVersion, ID: store.NewID(), Worktree: "/elsewhere", Request: agentRequest{WS: ws, CWD: wt, Profile: "Fake CC"}, State: launchLaunching}
	if err := store.CreatePending(interrupted.ID); err != nil {
		t.Fatal(err)
	}
	if err := writePending(&interrupted); err != nil {
		t.Fatal(err)
	}
	fresh := newLaunchHub(e.s)
	fresh.ensureLoaded()
	fresh.mu.Lock()
	got, again := fresh.recs[id], fresh.recs[interrupted.ID]
	fresh.mu.Unlock()
	if got == nil || got.State != launchWaiting || got.Request.Prompt != "需求" {
		t.Fatalf("waiting record after restart: %+v", got)
	}
	if again == nil || again.State != launchBlocked || !strings.Contains(again.Error, "没有完成") {
		t.Fatalf("interrupted record after restart: %+v", again)
	}
	if n := len(e.terminals(t)); n != 0 {
		t.Fatalf("restart started an Agent: %d", n)
	}
}

// BG88-01: an unreadable initialisation state is not "no initialisation".
// A waiting launch is held (blocked, shown as unknown) instead of started
// beside the running command, a plain launch is refused, and once the file
// is readable again a retry carries on.
func TestUnreadableSetupStateHoldsLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, wt, gate := launchEnv(t, readyInit)
	waitStarted(t, wt)
	_, out := postPending(t, e, map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC", "prompt": "需求"})
	id := out["pending"].(string)
	statePath, err := paths.State("worktree-setup.json")
	if err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, good[:len(good)/2], 0600); err != nil {
		t.Fatal(err)
	}
	var held launchView
	eventually(t, "launch held while the state is unreadable", func() bool {
		l := e.launches(ws)
		if len(l) == 1 && l[0].State == launchBlocked {
			held = l[0]
			return true
		}
		return len(l) == 0 || l[0].State == launchStarted
	})
	if held.Setup == nil || held.Setup.State != worktreesetup.StateUnknown || held.Prompt != "需求" {
		t.Fatalf("held view: %+v %+v", held, held.Setup)
	}
	time.Sleep(3 * launchPoll)
	if n := len(e.terminals(t)); n != 0 {
		t.Fatalf("Agent started with an unreadable state: %d terminals", n)
	}
	w := e.do(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC"}, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "状态未知") {
		t.Fatalf("plain launch with unknown state: %d %s", w.Code, w.Body)
	}
	if err := os.WriteFile(statePath, good, 0600); err != nil {
		t.Fatal(err)
	}
	gate.Release()
	if st := waitSetup(t, e, wt); st.State != worktreesetup.StateSucceeded {
		t.Fatalf("setup after repair: %+v", st)
	}
	if w := e.do(http.MethodPost, "/api/launches/"+id+"/retry", nil, bearer); w.Code != http.StatusAccepted {
		t.Fatalf("retry: %d %s", w.Code, w.Body)
	}
	eventually(t, "started after repair", func() bool {
		l := e.launches(ws)
		return len(l) == 1 && l[0].State == launchStarted
	})
	if n := len(e.terminals(t)); n != 1 {
		t.Fatalf("terminals: %d", n)
	}
}

// A started launch is visible for startedKeep, then forgotten by every reader
// (the watch loop sleeps once nothing waits, so it cannot be the only pruner).
func TestStartedLaunchIsForgottenAfterKeep(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, _, wt, gate := launchEnv(t, readyInit)
	waitStarted(t, wt)
	_, out := postPending(t, e, map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC"})
	id := out["pending"].(string)
	gate.Release()
	var term string
	eventually(t, "started", func() bool {
		l := e.launches(ws)
		if len(l) == 1 && l[0].State == launchStarted {
			term = l[0].Terminal.ID
			return true
		}
		return false
	})
	h := e.s.launches
	h.mu.Lock() // every read of startedKeep is under h.mu
	old := startedKeep
	startedKeep = 50 * time.Millisecond
	h.mu.Unlock()
	t.Cleanup(func() { h.mu.Lock(); startedKeep = old; h.mu.Unlock() })
	time.Sleep(4 * launchPoll) // the loop is idle: nothing waits any more
	h.mu.Lock()
	stale := h.started[id]
	h.mu.Unlock()
	// Each reader prunes on its own: check the list, put the same stale entry
	// back, then check the terminal view.
	if l := e.launches(ws); len(l) != 0 {
		t.Fatalf("started launch listed after the keep window: %+v", l)
	}
	h.mu.Lock()
	h.started[id], h.byTerminal[term] = stale, id
	h.mu.Unlock()
	var tv terminalView
	e.api(http.MethodGet, "/api/terminals/"+term, nil, &tv)
	if tv.Launch != "" {
		t.Fatalf("terminal still names launch %s after the keep window", id)
	}
}

// FT150-02 × FT72-02: both launch paths of a Leader (direct, and a pending
// launch that starts after initialisation) record the lead prompt hash.
func TestLeaderLaunchesRecordLeadPromptHash(t *testing.T) {
	if isolate(t) {
		return
	}
	e, ws, repo, wt, gate := launchEnv(t, readyInit)
	cur, err := providers.LeadPromptHash()
	if err != nil {
		t.Fatal(err)
	}
	var direct terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": repo, "profile": "Fake CC", "leader": true}, &direct)
	waitStarted(t, wt)
	code, out := postPending(t, e, map[string]any{"ws": ws, "cwd": wt, "profile": "Fake CC", "leader": true})
	if code != http.StatusAccepted {
		t.Fatalf("pending launch: %d %v", code, out)
	}
	pending := out["pending"].(string)
	gate.Release()
	eventually(t, "pending launch started", func() bool {
		m, err := store.Manifest(pending)
		return err == nil && m.ID == pending
	})
	for name, id := range map[string]string{"direct": direct.Agent.Run, "pending": pending} {
		if m, err := store.Manifest(id); err != nil || !m.Leader || m.LeadPromptHash != cur {
			t.Fatalf("%s: leader=%v hash=%q want %q (%v)", name, m.Leader, m.LeadPromptHash, cur, err)
		}
	}
}
