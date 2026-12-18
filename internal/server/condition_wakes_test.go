package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/auth"
	"loom/internal/ptyd"
	"loom/internal/statefile"
)

func conditionalFixture(t *testing.T) (*env, terminalView, string, string) {
	t.Helper()
	e := newEnvWith(t, Timing{QueueEvery: time.Hour, KnownEnterDelay: 5 * time.Millisecond})
	root, _ := e.repos()
	source, log := wakeTerminal(t, e, e.workspace(root), root, "codex")
	return e, source, log, root
}
func postCondition(t *testing.T, e *env, source terminalView, target, kind string, maxMS int64) terminalWake {
	t.Helper()
	caller := cliCaller{Terminal: source.ID, Workspace: source.WS, Agent: true, Peer: wakeOrigin(t, e, source.ID).PID}
	r := agentCLI(t, e, caller, "POST", "/api/terminals/"+source.ID+"/wakes", map[string]any{"text": "复查结果", "condition": conditionRequest{Terminal: target, Kind: kind, MaxWaitMS: maxMS}})
	var it terminalWake
	decodeAgentResponse(t, r, &it)
	if r.Status != 200 {
		t.Fatalf("post condition: %d %s", r.Status, r.Body)
	}
	return it
}
func finishCondition(t *testing.T, e *env, source terminalView, at time.Time, outcome string) terminalWake {
	t.Helper()
	e.s.wakes.advanceConditions(at)
	items := e.s.wakes.list(source.ID)
	it := items[len(items)-1]
	if it.Status != "pending" || it.Condition.Outcome != outcome {
		t.Fatalf("outcome: %+v", it)
	}
	return it
}

func TestConditionalWakeLifecycle(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"exit", "idle", "timeout", "cancel", "source-session", "target-session", "restart", "draft", "question", "source-question", "retention", "dispatching", "dispatch-storage"} {
		t.Run(mode, func(t *testing.T) {
			e, source, log, root := conditionalFixture(t)
			var target string
			if mode == "idle" || mode == "question" || mode == "target-session" {
				var term terminalView
				e.api("POST", "/api/terminals", map[string]any{"ws": source.WS, "cwd": root}, &term)
				startWakeCLI(t, e, term.ID, root, "claude", "33333333-4444-4555-8666-777777777777")
				target = term.ID
				wakeCommand(t, e, target, "work")
				waitUnmanaged(t, e, target, func(u *terminalUnmanaged) bool { return u.State == "working" })
			} else {
				target = readTerm(t, e, source.WS, "echo READY; read x; exit 7")
				waitScreen(t, e, target, "READY")
			}
			kind := "exit"
			if mode == "idle" || mode == "question" {
				kind = "idle"
			}
			it := postCondition(t, e, source, target, kind, 3600000)
			if it.Status != "observing" || it.Condition.Deadline.IsZero() || !it.Origin.Valid() {
				t.Fatalf("not durably registered: %+v", it)
			}
			e.s.wakes.deliverDue(time.Now())
			assertWakeAbsent(t, log, "[Argo 条件]")
			switch mode {
			case "cancel":
				if err := e.s.wakes.cancel(source.ID, it.ID); err != nil {
					t.Fatal(err)
				}
				e.s.wakes.reload()
				e.s.wakes.advanceConditions(it.Condition.Deadline)
				e.s.wakes.deliverDue(it.Condition.Deadline)
				if e.s.wakes.list(source.ID)[0].Status != "cancelled" {
					t.Fatal("cancel rearmed")
				}
				return
			case "source-session":
				wakeCommand(t, e, source.ID, "session-next")
				waitUnmanaged(t, e, source.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Session.ID != it.Origin.Session })
				e.s.wakes.advanceConditions(time.Now())
				e.s.wakes.deliverDue(it.Condition.Deadline)
				got := e.s.wakes.list(source.ID)[0]
				if got.Status != "discarded" {
					t.Fatalf("wrong native session: %+v", got)
				}
				assertWakeAbsent(t, log, "[Argo 条件]")
				return
			case "target-session":
				wakeCommand(t, e, target, "session-next")
				waitUnmanaged(t, e, target, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Session.ID != it.Condition.Agent.Session })
				finishCondition(t, e, source, time.Now(), "replaced")
			case "question":
				wakeCommand(t, e, target, "ask")
				waitUnmanaged(t, e, target, func(u *terminalUnmanaged) bool { return u.State == "waiting" })
				e.s.wakes.advanceConditions(time.Now())
				if e.s.wakes.list(source.ID)[0].Status != "observing" {
					t.Fatal("question incorrectly counted as idle")
				}
				finishCondition(t, e, source, it.Condition.Deadline, "timeout")
			case "idle":
				wakeCommand(t, e, target, "done")
				waitUnmanaged(t, e, target, func(u *terminalUnmanaged) bool { return u.State == "done" })
				finishCondition(t, e, source, time.Now(), "met")
			case "timeout":
				finishCondition(t, e, source, it.Condition.Deadline, "timeout")
			case "dispatching":
				h := e.s.wakes
				h.writeMu.Lock()
				items, _ := h.snapshot()
				items[0].Status = "dispatching"
				if err := h.save(items, time.Now()); err != nil {
					t.Fatal(err)
				}
				h.writeMu.Unlock()
				h.reload()
				h.advanceConditions(time.Now())
				h.deliverDue(it.Condition.Deadline)
				if got := h.list(source.ID)[0]; got.Status != "discarded" || !strings.Contains(got.Reason, "未自动重发") {
					t.Fatalf("uncertain dispatch replayed: %+v", got)
				}
				assertWakeAbsent(t, log, "[Argo 条件]")
				return
			default:
				if mode == "restart" {
					e.s.wakes.reload()
				}
				if err := e.s.PTY.Input(target, []byte("done\n")); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(5 * time.Second)
				for {
					info, err := e.s.PTY.Get(target)
					if err == nil && !info.Alive {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("target did not exit")
					}
					time.Sleep(10 * time.Millisecond)
				}
				finishCondition(t, e, source, time.Now(), "met")
			}
			if mode == "retention" {
				resolved := e.s.wakes.list(source.ID)[0].Condition.ResolvedAt
				wakeCommand(t, e, source.ID, "work")
				waitUnmanaged(t, e, source.ID, func(u *terminalUnmanaged) bool { return u.State == "working" })
				if err := e.s.conditionSource(&e.s.wakes.list(source.ID)[0]); err == nil {
					t.Fatal("busy source accepted for automatic input")
				}
				e.s.wakes.deliverDue(resolved.Add(terminalWakeHistoryTTL - time.Second))
				if got := e.s.wakes.list(source.ID)[0]; got.Status != "pending" {
					t.Fatalf("busy source lost result early: %+v", got)
				}
				e.s.wakes.advanceConditions(resolved.Add(terminalWakeHistoryTTL))
				if got := e.s.wakes.list(source.ID)[0]; got.Status != "discarded" || !strings.Contains(got.Reason, "7 天") {
					t.Fatalf("result did not expire: %+v", got)
				}
				assertWakeAbsent(t, log, "[Argo 条件]")
				return
			}
			if mode == "draft" {
				saved := resumeScreen
				resumeScreen = func(s *Server, id string) (ptyd.Screen, error) {
					sc, err := s.PTY.Screen(id)
					if id == source.ID {
						sc.Lines[sc.CursorY] += "user draft"
						sc.CursorX += 10
					}
					return sc, err
				}
				e.s.wakes.deliverDue(time.Now())
				resumeScreen = saved
				if e.s.wakes.list(source.ID)[0].Status != "pending" {
					t.Fatal("draft was overwritten / result discarded")
				}
				assertWakeAbsent(t, log, "[Argo 条件]")
			}
			if mode == "dispatch-storage" {
				path := e.s.wakes.path
				e.s.wakes.path = t.TempDir() // rename over a directory must fail
				e.s.wakes.deliverDue(time.Now())
				e.s.wakes.path = path
				assertWakeAbsent(t, log, "[Argo 条件]")
				if got := e.s.wakes.list(source.ID)[0]; got.Status != "pending" {
					t.Fatalf("input began without a durable dispatch: %+v", got)
				}
			}
			if mode == "source-question" {
				wakeCommand(t, e, source.ID, "ask")
				waitUnmanaged(t, e, source.ID, func(u *terminalUnmanaged) bool { return u.State == "waiting" })
				if err := e.s.conditionSource(&e.s.wakes.list(source.ID)[0]); err == nil {
					t.Fatal("question accepted for automatic input")
				}
				e.s.wakes.deliverDue(time.Now())
				if got := e.s.wakes.list(source.ID)[0]; got.Status != "pending" {
					t.Fatalf("question lost result: %+v", got)
				}
				assertWakeAbsent(t, log, "[Argo 条件]")
				wakeCommand(t, e, source.ID, "done")
				waitUnmanaged(t, e, source.ID, func(u *terminalUnmanaged) bool { return u.State == "done" })
			}
			e.s.wakes.reload()
			e.s.wakes.deliverDue(maxTime(time.Now(), e.s.wakes.list(source.ID)[0].NotBefore))
			waitWakeText(t, log, "[Argo 条件]")
			if got := e.s.wakes.list(source.ID)[0]; got.Status != "delivered" {
				t.Fatalf("did not deliver: %+v", got)
			}
			e.s.wakes.reload()
			e.s.wakes.advanceConditions(time.Now())
			e.s.wakes.deliverDue(time.Now().Add(time.Minute))
			b, _ := os.ReadFile(log)
			if strings.Count(string(b), "[Argo 条件]") != 1 {
				t.Fatalf("duplicate outcome: %s", b)
			}
		})
	}
}

func TestConditionalWakePermissionsAndLimit(t *testing.T) {
	if isolate(t) {
		return
	}
	e, source, _, root := conditionalFixture(t)
	target := readTerm(t, e, source.WS, "read x")
	foreignRoot := filepath.Join(root, "elsewhere")
	if err := os.MkdirAll(foreignRoot, 0700); err != nil {
		t.Fatal(err)
	}
	foreign := readTerm(t, e, e.workspace(foreignRoot), "read x")
	own := cliCaller{Terminal: source.ID, Workspace: source.WS, Agent: true, Peer: wakeOrigin(t, e, source.ID).PID}
	path := "/api/terminals/" + source.ID + "/wakes"
	for _, tc := range []struct {
		target, kind string
		ms           int64
		code         int
	}{{target, "exit", 0, 400}, {target, "exit", 999, 400}, {target, "exit", int64(laterMax/time.Millisecond) + 1, 400}, {target, "shell:true", 1000, 400}, {foreign, "exit", 1000, 403}, {"other-host:t1", "exit", 1000, 403}, {target, "idle", 1000, 400}} {
		r := agentCLI(t, e, own, "POST", path, map[string]any{"text": "x", "condition": conditionRequest{Terminal: tc.target, Kind: tc.kind, MaxWaitMS: tc.ms}})
		if r.Status != tc.code {
			t.Fatalf("%+v: %d %s", tc, r.Status, r.Body)
		}
	}
	for _, caller := range []cliCaller{{Terminal: "other", Workspace: source.WS, Agent: true}, {Run: "other", Workspace: source.WS, Agent: true}, {Workspace: source.WS, Agent: true}} {
		r := agentCLI(t, e, caller, "POST", path, map[string]any{"text": "x", "condition": conditionRequest{Terminal: target, Kind: "exit", MaxWaitMS: 1000}})
		if r.Status != 403 {
			t.Fatalf("foreign source: %d %s", r.Status, r.Body)
		}
	}
	origin := wakeOrigin(t, e, source.ID)
	if _, err := e.s.wakes.add(source.ID, origin, "timer", "wake", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	postCondition(t, e, source, target, "exit", 3600000)
	postCondition(t, e, source, target, "exit", 3600000)
	r := agentCLI(t, e, own, "POST", path, map[string]any{"text": "x", "condition": conditionRequest{Terminal: target, Kind: "exit", MaxWaitMS: 1000}})
	if r.Status != 400 || !strings.Contains(string(r.Body), "3 条") {
		t.Fatalf("combined limit: %d %s", r.Status, r.Body)
	}
	if _, err := e.s.wakes.add(source.ID, origin, "fourth", "wake", time.Now().Add(time.Hour)); err == nil {
		t.Fatal("timed addition bypassed combined limit")
	}
}

func TestConditionalWakeV3Storage(t *testing.T) {
	if isolate(t) {
		return
	}
	e, source, _, _ := conditionalFixture(t)
	original := []byte(`{"version":2,"items":[{"id":"ordinary","terminal":"t","source":"wake","status":"pending","text":"keep","origin":{"engine":"codex","pid":42,"start":"s","started":"2026-11-11T00:00:00Z","session":"native"}}]}`)
	if err := os.WriteFile(e.s.wakes.path, original, 0600); err != nil {
		t.Fatal(err)
	}
	e.s.wakes.reload()
	if err := e.s.wakes.loadErr; err != nil {
		t.Fatal(err)
	}
	got := e.s.wakes.list("t")
	if len(got) != 1 || got[0].Status != "pending" || got[0].Text != "keep" {
		t.Fatal(got)
	}
	target := readTerm(t, e, source.WS, "read x")
	it := postCondition(t, e, source, target, "exit", 3600000)
	data, err := os.ReadFile(e.s.wakes.path)
	var doc terminalWakesFile
	if err != nil || json.Unmarshal(data, &doc) != nil || doc.Version != 3 {
		t.Fatalf("not v3: %s %v", data, err)
	}
	// A real v2 Kind refuses both load-for-delivery and overwrite of observing.
	old := *terminalWakesState
	old.Current = 2
	old.Steps = old.Steps[:1]
	d, err := old.Load(e.s.wakes.path)
	if err != nil || !d.ReadOnly {
		t.Fatalf("v2 accepted observing: %+v %v", d, err)
	}
	var ro *statefile.ReadOnlyError
	if err := old.Write(e.s.wakes.path, terminalWakesFile{Version: 2}); !errors.As(err, &ro) {
		t.Fatalf("v2 overwrote condition: %v", err)
	}
	e.s.wakes.reload()
	if latest := e.s.wakes.list(source.ID)[0]; latest.ID != it.ID || latest.Condition.Terminal != target {
		t.Fatal("restart lost condition")
	}
}

func TestConditionalWakeManaged(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"deliver", "session", "limit"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnvWith(t, Timing{QueueEvery: time.Hour, KnownEnterDelay: 5 * time.Millisecond})
			fakeAgent(t, e)
			writeExec(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), draftClaudeCLI)
			root, _ := e.repos()
			ws := e.workspace(root)
			source, m := notificationAgent(t, e, ws, root)
			notificationHook(t, m, "SessionStart", map[string]any{"source": "startup"})
			notificationHook(t, m, "UserPromptSubmit", nil)
			notificationHook(t, m, "Stop", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })
			target := readTerm(t, e, ws, "echo READY; read x; exit 0")
			waitScreen(t, e, target, "READY")
			caller := cliCaller{Run: m.ID, Terminal: source.ID, Workspace: ws, Agent: true}
			r := agentCLI(t, e, caller, "POST", "/api/terminals/"+source.ID+"/wakes", map[string]any{"text": "managed conditional outcome", "condition": conditionRequest{Terminal: target, Kind: "exit", MaxWaitMS: 3600000}})
			var it terminalWake
			decodeAgentResponse(t, r, &it)
			if r.Status != 200 || it.Origin.Run != m.ID {
				t.Fatalf("managed create: %d %s", r.Status, r.Body)
			}
			if mode == "limit" {
				for range 2 {
					r := agentCLI(t, e, caller, "POST", "/api/agents/"+m.ID+"/queue", map[string]any{"text": "timer", "notBefore": time.Now().Add(time.Hour)})
					if r.Status != 200 {
						t.Fatalf("managed timer: %d %s", r.Status, r.Body)
					}
				}
				for _, path := range []string{"/api/agents/" + m.ID + "/queue", "/api/terminals/" + source.ID + "/wakes"} {
					body := map[string]any{"text": "fourth", "notBefore": time.Now().Add(time.Hour)}
					if strings.Contains(path, "/wakes") {
						body = map[string]any{"text": "fourth", "condition": conditionRequest{Terminal: target, Kind: "exit", MaxWaitMS: 3600000}}
					}
					r := agentCLI(t, e, caller, "POST", path, body)
					if r.Status != 400 || !strings.Contains(string(r.Body), "3 条") {
						t.Fatalf("managed combined budget: %d %s", r.Status, r.Body)
					}
				}
				return
			}
			if err := e.s.PTY.Input(target, []byte("done\n")); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				info, _ := e.s.PTY.Get(target)
				if !info.Alive {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("target exit")
				}
				time.Sleep(10 * time.Millisecond)
			}
			e.s.wakes.advanceConditions(time.Now())
			dir, _ := store.Dir(m.ID)
			submitted := filepath.Join(dir, "draft-submitted.log")
			if mode == "session" {
				notificationHook(t, m, "SessionStart", map[string]any{"source": "clear", "session_id": "99999999-2222-4333-8444-555555555555", "transcript_path": filepath.Join(e.home, ".claude", "projects", "p", "99999999-2222-4333-8444-555555555555.jsonl")})
				e.s.wakes.advanceConditions(time.Now())
				e.s.wakes.deliverDue(time.Now())
				if got := e.s.wakes.list(source.ID)[0]; got.Status != "discarded" {
					t.Fatalf("managed changed session: %+v", got)
				}
				assertWakeAbsent(t, submitted, "[Argo 条件]")
				return
			}
			e.api("POST", "/api/terminals/"+source.ID+"/input", map[string]any{"data": "user draft"}, nil)
			waitScreen(t, e, source.ID, "❯ user draft")
			e.s.wakes.deliverDue(time.Now())
			assertWakeAbsent(t, submitted, "[Argo 条件]")
			if got := e.s.wakes.list(source.ID)[0]; got.Status != "pending" {
				t.Fatalf("managed draft lost outcome: %+v", got)
			}
			e.api("POST", "/api/terminals/"+source.ID+"/input", map[string]any{"data": "\x15"}, nil)
			waitLog(t, filepath.Join(dir, "draft-buffer"), "")
			// The fixture records its buffer before ptyd has consumed the
			// redraw. With a manual delivery clock, wait for the real screen.
			deadline = time.Now().Add(5 * time.Second)
			for !e.s.composerIdle(source.ID, m.Profile) {
				if time.Now().After(deadline) {
					t.Fatal("cleared draft did not reach the terminal screen")
				}
				time.Sleep(10 * time.Millisecond)
			}
			e.s.wakes.deliverDue(time.Now())
			waitWakeText(t, submitted, "[Argo 条件]")
			if e.s.wakes.list(source.ID)[0].Status != "delivered" {
				t.Fatal("managed conditional not delivered")
			}
		})
	}
}

func TestConditionHubWithoutPage(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	root, _ := e.repos()
	source, log := wakeTerminal(t, e, e.workspace(root), root, "codex")
	target := readTerm(t, e, source.WS, "echo READY; read x; exit 0")
	waitScreen(t, e, target, "READY")
	it := postCondition(t, e, source, target, "exit", 3000)
	if err := e.s.PTY.Input(target, []byte("done\n")); err != nil {
		t.Fatal(err)
	}
	waitWakeText(t, log, "[Argo 条件]")
	deadline := time.Now().Add(5 * time.Second)
	for e.s.wakes.list(source.ID)[0].Status == "dispatching" {
		if time.Now().After(deadline) {
			t.Fatal("receipt not committed")
		}
		time.Sleep(time.Millisecond)
	}
	got := e.s.wakes.list(source.ID)[0]
	if got.ID != it.ID || got.Status != "delivered" || got.Condition.Outcome != "met" {
		t.Fatalf("shared observer: %+v", got)
	}
}

func TestConditionalWakeSharedTarget(t *testing.T) {
	if isolate(t) {
		return
	}
	e, source, _, root := conditionalFixture(t)
	var target terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": source.WS, "cwd": root}, &target)
	startWakeCLI(t, e, target.ID, root, "claude", "33333333-4444-4555-8666-777777777777")
	exit := postCondition(t, e, source, target.ID, "exit", 3600000)
	idle := postCondition(t, e, source, target.ID, "idle", 3600000)
	e.s.wakes.advanceConditions(time.Now())
	items := e.s.wakes.list(source.ID)
	if items[0].ID != exit.ID || items[0].Status != "observing" || items[1].ID != idle.ID || items[1].Condition.Outcome != "met" {
		t.Fatalf("mixed conditions on one subscription: %+v", items)
	}
}

func TestConditionWakeIdleFastPath(t *testing.T) {
	// With nil PTY, any IPC call inside advanceConditions would panic.
	// Idle fast-path returns nil immediately when there are no pending conditions.
	h := &terminalWakes{s: &Server{}, path: filepath.Join(t.TempDir(), "wakes.json")}
	if got := h.advanceConditions(time.Now()); got != nil {
		t.Fatalf("empty store: got %v, want nil", got)
	}
	now := time.Now().UTC()
	h.mu.Lock()
	h.setItemsLocked([]terminalWake{
		{ID: "w1", Terminal: "t1", Source: "wake", Status: "pending", NotBefore: now.Add(time.Hour)},
		{ID: "c1", Terminal: "t1", Source: conditionSource, Status: "delivered", FinishedAt: now},
		{ID: "c2", Terminal: "t1", Source: conditionSource, Status: "cancelled", FinishedAt: now},
	}, false, now)
	h.mu.Unlock()
	if h.hasPendingCondition {
		t.Fatalf("hasPendingCondition = true for non-pending items")
	}
	if got := h.advanceConditions(now); got != nil {
		t.Fatalf("non-pending conditions: got %v, want nil", got)
	}
}

func TestConditionWakeConcurrentCancelAndAddRace(t *testing.T) {
	if isolate(t) {
		return
	}
	e, source, _, _ := conditionalFixture(t)
	target1 := readTerm(t, e, source.WS, "echo R1; read x; exit 0")
	waitScreen(t, e, target1, "R1")
	target2 := readTerm(t, e, source.WS, "echo R2; read x; exit 0")
	waitScreen(t, e, target2, "R2")

	w1 := postCondition(t, e, source, target1, "exit", 3600000)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 8 {
			e.s.wakes.advanceConditions(time.Now())
		}
	}()
	go func() {
		defer wg.Done()
		_ = e.s.wakes.cancel(source.ID, w1.ID)
	}()
	var w2 terminalWake
	go func() {
		defer wg.Done()
		w2 = postCondition(t, e, source, target2, "exit", 3600000)
	}()
	wg.Wait()

	// Cancelled wake must remain cancelled; concurrently added wake must still observe and resolve.
	if err := e.s.PTY.Input(target2, []byte("done\n")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.s.wakes.advanceConditions(time.Now())
		items := e.s.wakes.list(source.ID)
		var got1, got2 terminalWake
		for _, it := range items {
			if it.ID == w1.ID {
				got1 = it
			}
			if it.ID == w2.ID {
				got2 = it
			}
		}
		if got1.Status != "cancelled" {
			t.Fatalf("cancelled wake resurrected: %+v", got1)
		}
		if got2.Status == "pending" && got2.Condition.Outcome == "met" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("concurrently added wake did not resolve: %+v", got2)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestConditionHubFiltersUnrelatedEventsAndReconnects(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "ptyd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var (
		subCount      atomic.Int32
		targetGets    atomic.Int32
		titleGets     atomic.Int32
		unrelatedGets atomic.Int32
		eventConn     = make(chan net.Conn, 4)
		wg            sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				for {
					_, data, err := ptyd.ReadFrame(c)
					if err != nil {
						return
					}
					var req ptyd.Request
					if err := json.Unmarshal(data, &req); err != nil {
						return
					}
					switch req.Op {
					case "hello":
						b, _ := json.Marshal(ptyd.Response{OK: true, Version: ptyd.Version, PID: os.Getpid(), DocEvents: true})
						_ = ptyd.WriteFrame(c, ptyd.FrameJSON, b)
					case "get":
						switch req.ID {
						case "tgt-1":
							targetGets.Add(1)
						case "title-term":
							titleGets.Add(1)
						default:
							unrelatedGets.Add(1)
						}
						b, _ := json.Marshal(ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, WS: "ws1", Alive: true}})
						_ = ptyd.WriteFrame(c, ptyd.FrameJSON, b)
					case "subscribe":
						b, _ := json.Marshal(ptyd.Response{OK: true})
						if err := ptyd.WriteFrame(c, ptyd.FrameJSON, b); err != nil {
							return
						}
						subCount.Add(1)
						eventConn <- c
						// Hold connection open until test closes it or client disconnects.
						buf := make([]byte, 1)
						_, _ = c.Read(buf)
						return
					default:
						b, _ := json.Marshal(ptyd.Response{OK: true})
						_ = ptyd.WriteFrame(c, ptyd.FrameJSON, b)
					}
				}
			}(conn)
		}
	}()

	client := &ptyd.Client{Socket: sock}
	closeObs, err := client.Observe()
	if err != nil {
		t.Fatal(err)
	}
	defer closeObs()
	if !client.SupportsDocEvents() {
		t.Fatal("fake ptyd did not advertise DocEvents")
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{ctx: ctx, cancel: cancel, PTY: client}
	s.agents = newAgentHub(s)
	s.wakes = &terminalWakes{s: s, path: filepath.Join(t.TempDir(), "wakes.json")}
	s.conditions = newConditionHub(s)

	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		s.conditions.loop()
	}()
	t.Cleanup(func() {
		cancel()
		ln.Close()
		<-loopDone
		wg.Wait()
	})

	// 1. Wait for first subscribe connection even with !hasPending (DocEvents).
	var conn1 net.Conn
	select {
	case conn1 = <-eventConn:
	case <-time.After(2 * time.Second):
		t.Fatal("conditionHub did not subscribe")
	}

	// Send herdr-app title event and unrelated PTY events while !hasPending.
	for _, ev := range []ptyd.Event{
		{Type: "title", Source: "herdr-app", ID: "title-term", Title: "New Title"},
		{Type: "exit", ID: "unrelated-1"},
		{Type: "exit", ID: "unrelated-2"},
	} {
		b, _ := json.Marshal(ev)
		if err := ptyd.WriteFrame(conn1, ptyd.FrameJSON, b); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "herdr-app title event applied", func() bool { return titleGets.Load() == 1 })
	time.Sleep(50 * time.Millisecond)
	if got := targetGets.Load() + unrelatedGets.Load(); got != 0 {
		t.Fatalf("unrelated events triggered %d unexpected PTY Get probes", got)
	}

	// 2. Close events stream while !hasPending: inner loop MUST break so outer
	// loop arms the 250ms subRetryAfter timer and reconnects.
	_ = conn1.Close()
	select {
	case conn2 := <-eventConn:
		defer conn2.Close()
		if subCount.Load() < 2 {
			t.Fatalf("expected reconnect subCount >= 2, got %d", subCount.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("conditionHub did not reconnect after closed events channel with !hasPending")
	}
}

func TestConditionWakeAgentReleasedEventAndPageEncoding(t *testing.T) {
	// pageEvent must emit explicit non-omitempty pinned:false for agent-released.
	pinnedFalse := false
	ev := pageEvent(&ptyd.Event{
		Type:    "agent-released",
		ID:      "t-rel",
		Title:   "zsh",
		Pinned:  &pinnedFalse,
		Command: []string{"/bin/zsh"},
	})
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["type"] != "agent-released" || m["title"] != "zsh" {
		t.Fatalf("agent-released pageEvent = %s", raw)
	}
	pinnedVal, hasPinned := m["pinned"]
	if !hasPinned || pinnedVal != false {
		t.Fatalf("agent-released must include explicit pinned:false, got %s", raw)
	}
}

func TestConditionalWakeConsecutivePrePasteHoldsStayPending(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour, KnownEnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	writeExec(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), draftClaudeCLI)
	root, _ := e.repos()
	ws := e.workspace(root)
	source, m := notificationAgent(t, e, ws, root)
	notificationHook(t, m, "SessionStart", map[string]any{"source": "startup"})
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })

	target := readTerm(t, e, ws, "echo READY; read x; exit 0")
	waitScreen(t, e, target, "READY")
	caller := cliCaller{Run: m.ID, Terminal: source.ID, Workspace: ws, Agent: true}
	r := agentCLI(t, e, caller, "POST", "/api/terminals/"+source.ID+"/wakes", map[string]any{
		"text":      "managed conditional outcome",
		"condition": conditionRequest{Terminal: target, Kind: "exit", MaxWaitMS: 3600000},
	})
	var it terminalWake
	decodeAgentResponse(t, r, &it)
	if r.Status != 200 || it.Origin.Run != m.ID || it.Destination.Kind != "" {
		t.Fatalf("managed create: status=%d wake=%+v", r.Status, it)
	}

	if err := e.s.PTY.Input(target, []byte("go\n")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, err := e.s.PTY.Get(target)
		if err == nil && !info.Alive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("target did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	finishCondition(t, e, source, time.Now(), "met")
	dir, _ := store.Dir(m.ID)
	submitted := filepath.Join(dir, "draft-submitted.log")

	// Hold input pre-paste via pageDraftHold (which conditionSource does not
	// check) across two consecutive deliverDue ticks. On tick 2, before.Reason
	// already matches errHeld.Error() and it.Destination.Kind == "", so
	// reverting "dispatching" -> "pending" must still overwrite the persisted
	// "dispatching" state.
	dh := e.s.debate()
	sub := &debateSub{hub: dh, drafts: map[string]bool{source.ID: true}}
	dh.mu.Lock()
	dh.subs[sub] = true
	dh.mu.Unlock()
	defer sub.Close()

	e.s.wakes.deliverDue(time.Now())
	if got := e.s.wakes.list(source.ID)[0]; got.Status != "pending" || got.Reason == "" {
		t.Fatalf("after hold tick 1: %+v, want pending with hold reason", got)
	}
	firstReason := e.s.wakes.list(source.ID)[0].Reason

	e.s.wakes.deliverDue(time.Now())
	if got := e.s.wakes.list(source.ID)[0]; got.Status != "pending" || got.Reason != firstReason {
		t.Fatalf("after hold tick 2: %+v, want pending with reason %q", got, firstReason)
	}

	// Reload from terminal-wakes.json to confirm "dispatching" was overwritten
	// on disk, then run advanceConditions and verify the wake is NOT discarded.
	e.s.wakes.reload()
	if got := e.s.wakes.list(source.ID)[0]; got.Status != "pending" {
		t.Fatalf("after reload from disk: %+v, want pending (not dispatching)", got)
	}
	e.s.wakes.advanceConditions(time.Now())
	if got := e.s.wakes.list(source.ID)[0]; got.Status != "pending" {
		t.Fatalf("after advanceConditions: %+v, want pending (not discarded)", got)
	}
	assertWakeAbsent(t, submitted, "[Argo 条件]")

	// Once the page draft clears, the next tick delivers the wake normally.
	sub.Close()
	e.s.wakes.deliverDue(time.Now())
	waitWakeText(t, submitted, "[Argo 条件]")
	if got := e.s.wakes.list(source.ID)[0]; got.Status != "delivered" {
		t.Fatalf("after clearing hold: %+v, want delivered", got)
	}
}

func newFakeConditionPTY(t *testing.T, handler func(conn net.Conn, req ptyd.Request)) *ptyd.Client {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "ptyd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				for {
					_, data, err := ptyd.ReadFrame(c)
					if err != nil {
						return
					}
					var req ptyd.Request
					if err := json.Unmarshal(data, &req); err != nil {
						return
					}
					if req.Op == "hello" {
						b, _ := json.Marshal(ptyd.Response{OK: true, Version: ptyd.Version, PID: os.Getpid()})
						if err := ptyd.WriteFrame(c, ptyd.FrameJSON, b); err != nil {
							return
						}
						continue
					}
					handler(c, req)
				}
			}(conn)
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		wg.Wait()
	})
	return &ptyd.Client{Socket: sock}
}

func conditionWakeTestServer(t *testing.T, client *ptyd.Client) (*Server, model.Manifest, string, terminalAgentIdentity) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	man := model.Manifest{
		Version:       1,
		ID:            "run-cond-src",
		Created:       time.Now().UTC(),
		WorkspaceID:   "ws-cond",
		LaunchID:      "launch-cond",
		RootSessionID: "sess-cond",
		Profile:       model.Profile{Name: "claude", Engine: "claude"},
	}
	if err := store.Create(man); err != nil {
		t.Fatal(err)
	}
	agentBytes, _ := json.Marshal(agentMeta{Run: man.ID, Launch: man.LaunchID, Profile: man.Profile.Name, Engine: man.Profile.Engine})
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{ctx: ctx, cancel: cancel, PTY: client}
	s.agents = newAgentHub(s)
	s.wakes = &terminalWakes{s: s, path: filepath.Join(t.TempDir(), "terminal-wakes.json")}
	s.conditions = newConditionHub(s)
	t.Cleanup(cancel)
	return s, man, string(agentBytes), managedOrigin(man)
}

func makeConditionWakeItem(id, sourceTerm, targetTerm, ws string, origin terminalAgentIdentity, status string, deadline, resolvedAt time.Time) terminalWake {
	it := terminalWake{
		ID:        id,
		Terminal:  sourceTerm,
		Origin:    origin,
		Text:      "check target",
		Source:    conditionSource,
		CreatedAt: deadline.Add(-time.Hour),
		NotBefore: resolvedAt,
		Status:    status,
		Condition: wakeCondition{
			Terminal:   targetTerm,
			Workspace:  ws,
			Created:    deadline.Add(-time.Hour).UTC(),
			PID:        12345,
			Kind:       "exit",
			Deadline:   deadline.UTC(),
			ResolvedAt: resolvedAt.UTC(),
		},
	}
	if status == "pending" {
		it.Condition.Outcome = "met"
	}
	it.Condition.Content = conditionContent(it)
	return it
}

func TestConditionWakeTransientPTYErrorInAdvanceConditions(t *testing.T) {
	const (
		modeTransientRemote int32 = iota
		modeTransientEOF
		modeAliveTargetExited
		modeNotFound
		modeDead
		modeWrongWS
		modeWrongIdentity
	)

	now := time.Now().UTC().Truncate(time.Second)

	t.Run("transient-errors-preserve-unexpired-and-pending-and-timeout-expired", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			mode    int32
			missing bool
		}{
			{name: "remote-error", mode: modeTransientRemote},
			{name: "eof", mode: modeTransientEOF},
			{name: "missing-socket", missing: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var mode atomic.Int32
				mode.Store(tc.mode)
				var agentJSON atomic.Value

				var client *ptyd.Client
				if tc.missing {
					client = &ptyd.Client{Socket: filepath.Join(t.TempDir(), "down.sock")}
				} else {
					client = newFakeConditionPTY(t, func(conn net.Conn, req ptyd.Request) {
						if req.Op != "get" {
							b, _ := json.Marshal(ptyd.Response{OK: true})
							_ = ptyd.WriteFrame(conn, ptyd.FrameJSON, b)
							return
						}
						switch mode.Load() {
						case modeTransientRemote:
							b, _ := json.Marshal(ptyd.Response{OK: false, Error: "ptyd temporarily overloaded"})
							_ = ptyd.WriteFrame(conn, ptyd.FrameJSON, b)
						case modeTransientEOF:
							_ = conn.Close()
						case modeAliveTargetExited:
							if req.ID == "src-1" {
								b, _ := json.Marshal(ptyd.Response{OK: true, Terminal: &ptyd.Info{
									ID: "src-1", WS: "ws-cond", Alive: true, Agent: json.RawMessage(agentJSON.Load().(string)),
								}})
								_ = ptyd.WriteFrame(conn, ptyd.FrameJSON, b)
								return
							}
							b, _ := json.Marshal(ptyd.Response{OK: true, Terminal: &ptyd.Info{
								ID: req.ID, WS: "ws-cond", Created: now.Add(time.Hour).Add(-time.Hour), PID: 12345, Alive: false,
							}})
							_ = ptyd.WriteFrame(conn, ptyd.FrameJSON, b)
						}
					})
				}

				s, man, rawAgent, origin := conditionWakeTestServer(t, client)
				agentJSON.Store(rawAgent)

				obsLive := makeConditionWakeItem("cw-obs-live", "src-1", "tgt-1", man.WorkspaceID, origin, "observing", now.Add(time.Hour), time.Time{})
				obsExpired := makeConditionWakeItem("cw-obs-exp", "src-1", "tgt-1", man.WorkspaceID, origin, "observing", now.Add(-time.Second), time.Time{})
				pendLive := makeConditionWakeItem("cw-pend", "src-1", "tgt-1", man.WorkspaceID, origin, "pending", now.Add(time.Hour), now.Add(-time.Minute))

				s.wakes.writeMu.Lock()
				if err := s.wakes.save([]terminalWake{obsLive, obsExpired, pendLive}, now); err != nil {
					s.wakes.writeMu.Unlock()
					t.Fatal(err)
				}
				s.wakes.writeMu.Unlock()
				// Drain any kick produced by initial setup.
				select {
				case <-s.conditions.kickCh:
				default:
				}

				// Pass 1 under transient error: expired observing resolves to timeout;
				// unexpired observing and pending stay intact (not discarded).
				s.wakes.advanceConditions(now)
				byID := map[string]terminalWake{}
				for _, it := range s.wakes.list("src-1") {
					byID[it.ID] = it
				}
				if got := byID["cw-obs-live"]; got.Status != "observing" {
					t.Fatalf("unexpired observing wake was changed under transient error: %+v", got)
				}
				if got := byID["cw-obs-exp"]; got.Status != "pending" || got.Condition.Outcome != "timeout" || !got.Condition.ResolvedAt.Equal(now) {
					t.Fatalf("expired observing wake did not timeout under transient error: %+v", got)
				}
				if got := byID["cw-pend"]; got.Status != "pending" || got.Condition.Outcome != "met" {
					t.Fatalf("pending wake was changed under transient error: %+v", got)
				}

				// Drain kick from cw-obs-exp transition, then re-run advanceConditions
				// while ptyd remains down: must NOT set skippedUnprobed / kick again.
				select {
				case <-s.conditions.kickCh:
				default:
				}
				s.wakes.advanceConditions(now.Add(500 * time.Millisecond))
				select {
				case <-s.conditions.kickCh:
					t.Fatal("transient source error caused spurious kick (skippedUnprobed spin)")
				default:
				}
				for _, it := range s.wakes.list("src-1") {
					if it.Status == "discarded" {
						t.Fatalf("second transient pass discarded wake: %+v", it)
					}
				}

				// Once ptyd recovers, unexpired observing wake evaluates target normally.
				if !tc.missing {
					mode.Store(modeAliveTargetExited)
					s.wakes.advanceConditions(now.Add(time.Second))
					for _, it := range s.wakes.list("src-1") {
						if it.ID == "cw-obs-live" && (it.Status != "pending" || it.Condition.Outcome != "met") {
							t.Fatalf("after recovery, unexpired observing wake = %+v, want pending/met", it)
						}
					}
				}
			})
		}
	})

	t.Run("confirmed-source-failures-still-discard-with-errWakeOrigin", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			mode int32
		}{
			{name: "not-found", mode: modeNotFound},
			{name: "not-alive", mode: modeDead},
			{name: "workspace-mismatch", mode: modeWrongWS},
			{name: "identity-mismatch", mode: modeWrongIdentity},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var agentJSON atomic.Value
				client := newFakeConditionPTY(t, func(conn net.Conn, req ptyd.Request) {
					if req.Op != "get" {
						b, _ := json.Marshal(ptyd.Response{OK: true})
						_ = ptyd.WriteFrame(conn, ptyd.FrameJSON, b)
						return
					}
					switch tc.mode {
					case modeNotFound:
						b, _ := json.Marshal(ptyd.Response{OK: false, Error: "terminal not found"})
						_ = ptyd.WriteFrame(conn, ptyd.FrameJSON, b)
					case modeDead:
						b, _ := json.Marshal(ptyd.Response{OK: true, Terminal: &ptyd.Info{
							ID: "src-1", WS: "ws-cond", Alive: false, Agent: json.RawMessage(agentJSON.Load().(string)),
						}})
						_ = ptyd.WriteFrame(conn, ptyd.FrameJSON, b)
					case modeWrongWS:
						b, _ := json.Marshal(ptyd.Response{OK: true, Terminal: &ptyd.Info{
							ID: "src-1", WS: "ws-different", Alive: true, Agent: json.RawMessage(agentJSON.Load().(string)),
						}})
						_ = ptyd.WriteFrame(conn, ptyd.FrameJSON, b)
					case modeWrongIdentity:
						b, _ := json.Marshal(ptyd.Response{OK: true, Terminal: &ptyd.Info{
							ID: "src-1", WS: "ws-cond", Alive: true,
						}})
						_ = ptyd.WriteFrame(conn, ptyd.FrameJSON, b)
					}
				})

				s, man, rawAgent, origin := conditionWakeTestServer(t, client)
				agentJSON.Store(rawAgent)

				obs := makeConditionWakeItem("cw-obs", "src-1", "tgt-1", man.WorkspaceID, origin, "observing", now.Add(time.Hour), time.Time{})
				pend := makeConditionWakeItem("cw-pend", "src-1", "tgt-1", man.WorkspaceID, origin, "pending", now.Add(time.Hour), now.Add(-time.Minute))
				s.wakes.writeMu.Lock()
				if err := s.wakes.save([]terminalWake{obs, pend}, now); err != nil {
					s.wakes.writeMu.Unlock()
					t.Fatal(err)
				}
				s.wakes.writeMu.Unlock()

				s.wakes.advanceConditions(now)
				for _, it := range s.wakes.list("src-1") {
					if it.Status != "discarded" || it.Reason != errWakeOrigin.Error() {
						t.Fatalf("%s: wake %s = status:%q reason:%q, want discarded / %q", tc.name, it.ID, it.Status, it.Reason, errWakeOrigin.Error())
					}
				}
			})
		}
	})
}

func TestConditionSourceAndDeliverDueTransientPTYError(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	const wantHoldReason = "终端服务暂时不可用，条件结果继续等待"

	t.Run("transient-errors-hold-pending-and-race-safe", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			missing bool
			eof     bool
		}{
			{name: "remote-error"},
			{name: "eof", eof: true},
			{name: "missing-socket", missing: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var client *ptyd.Client
				if tc.missing {
					client = &ptyd.Client{Socket: filepath.Join(t.TempDir(), "down.sock")}
				} else {
					client = newFakeConditionPTY(t, func(conn net.Conn, req ptyd.Request) {
						if tc.eof {
							_ = conn.Close()
							return
						}
						b, _ := json.Marshal(ptyd.Response{OK: false, Error: "temporary ipc failure"})
						_ = ptyd.WriteFrame(conn, ptyd.FrameJSON, b)
					})
				}

				s, man, _, origin := conditionWakeTestServer(t, client)
				pend := makeConditionWakeItem("cw-pend", "src-1", "tgt-1", man.WorkspaceID, origin, "pending", now.Add(time.Hour), now.Add(-time.Minute))

				err := s.conditionSource(&pend)
				var held errHeld
				if !errors.As(err, &held) || errors.Is(err, errWakeClosed) || held.msg != wantHoldReason {
					t.Fatalf("conditionSource(%s) = %v (%T), want errHeld{%q}", tc.name, err, err, wantHoldReason)
				}

				s.wakes.writeMu.Lock()
				if err := s.wakes.save([]terminalWake{pend}, now); err != nil {
					s.wakes.writeMu.Unlock()
					t.Fatal(err)
				}
				s.wakes.writeMu.Unlock()

				// Concurrent advanceConditions + deliverDue under -race must keep Status == "pending".
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					for range 5 {
						s.wakes.advanceConditions(now)
					}
				}()
				go func() {
					defer wg.Done()
					for range 5 {
						s.wakes.deliverDue(now)
					}
				}()
				wg.Wait()

				got := s.wakes.list("src-1")
				if len(got) != 1 || got[0].Status != "pending" || got[0].Reason != wantHoldReason {
					t.Fatalf("after transient deliverDue: %+v, want pending with reason %q", got, wantHoldReason)
				}
				s.wakes.reload()
				got = s.wakes.list("src-1")
				if len(got) != 1 || got[0].Status != "pending" || got[0].Reason != wantHoldReason {
					t.Fatalf("after reload: %+v, want pending with reason %q", got, wantHoldReason)
				}
			})
		}
	})

	t.Run("confirmed-not-found-and-not-alive-return-errWakeClosed-and-discard", func(t *testing.T) {
		for _, notFound := range []bool{true, false} {
			name := "not-alive"
			if notFound {
				name = "not-found"
			}
			t.Run(name, func(t *testing.T) {
				var agentJSON atomic.Value
				client := newFakeConditionPTY(t, func(conn net.Conn, req ptyd.Request) {
					if notFound {
						b, _ := json.Marshal(ptyd.Response{OK: false, Error: "terminal not found"})
						_ = ptyd.WriteFrame(conn, ptyd.FrameJSON, b)
						return
					}
					b, _ := json.Marshal(ptyd.Response{OK: true, Terminal: &ptyd.Info{
						ID: "src-1", WS: "ws-cond", Alive: false, Agent: json.RawMessage(agentJSON.Load().(string)),
					}})
					_ = ptyd.WriteFrame(conn, ptyd.FrameJSON, b)
				})

				s, man, rawAgent, origin := conditionWakeTestServer(t, client)
				agentJSON.Store(rawAgent)
				pend := makeConditionWakeItem("cw-pend", "src-1", "tgt-1", man.WorkspaceID, origin, "pending", now.Add(time.Hour), now.Add(-time.Minute))

				if err := s.conditionSource(&pend); !errors.Is(err, errWakeClosed) {
					t.Fatalf("conditionSource(%s) = %v, want errWakeClosed", name, err)
				}

				s.wakes.writeMu.Lock()
				if err := s.wakes.save([]terminalWake{pend}, now); err != nil {
					s.wakes.writeMu.Unlock()
					t.Fatal(err)
				}
				s.wakes.writeMu.Unlock()

				s.wakes.deliverDue(now)
				got := s.wakes.list("src-1")
				if len(got) != 1 || got[0].Status != "discarded" || got[0].Reason != errWakeClosed.Error() {
					t.Fatalf("after %s deliverDue: %+v, want discarded / %q", name, got, errWakeClosed.Error())
				}
			})
		}
	})
}

// Regression test: an unbound external herdr-core terminal in a shared-Project
// non-first workspace must resolve using preferredWS (target/source/caller) in
// postConditionWake so same-workspace condition wakes succeed symmetrically and
// complete observation/delivery, while cross-project, deeper-root, outside, and
// cross-workspace bound wakes remain strictly rejected with HTTP 403.
func TestConditionWakeExternalSourceSharedProjectPreferredWS(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour, KnownEnterDelay: 5 * time.Millisecond})
	base := t.TempDir()
	dirShared := filepath.Join(base, "repo")
	dirDeep := filepath.Join(dirShared, "sub")
	dirOther := filepath.Join(base, "other")
	dirOut := filepath.Join(base, "outside")
	for _, d := range []string{dirShared, dirDeep, dirOther, dirOut} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	wsA := e.workspace(dirShared)
	wsAObj, err := e.s.WS.Get(wsA)
	if err != nil {
		t.Fatal(err)
	}
	wsBObj, err := e.s.WS.Create("wsB", wsAObj.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	wsB := wsBObj.ID
	wsDeep := e.workspace(dirDeep)
	wsOther := e.workspace(dirOther)

	// Start real unmanaged codex CLIs and shell targets on e.s.PTY (untouched by proxy).
	realExt, extLog := wakeTerminal(t, e, wsA, dirShared, "codex")
	realWSB, _ := wakeTerminal(t, e, wsB, dirShared, "codex")
	realWSA, _ := wakeTerminal(t, e, wsA, dirShared, "codex")
	tWSB := readTerm(t, e, wsB, "echo READY; read x; exit 0")
	waitScreen(t, e, tWSB, "READY")
	tWSB2 := readTerm(t, e, wsB, "echo READY; read x; exit 0")
	waitScreen(t, e, tWSB2, "READY")
	tDeep := readTerm(t, e, wsDeep, "echo READY; read x; exit 0")
	waitScreen(t, e, tDeep, "READY")
	tOther := readTerm(t, e, wsOther, "echo READY; read x; exit 0")
	waitScreen(t, e, tOther, "READY")
	realExt2 := readTerm(t, e, wsA, "echo READY; read x; exit 0")
	waitScreen(t, e, realExt2, "READY")

	extPeer := wakeOrigin(t, e, realExt.ID).PID
	wsBPeer := wakeOrigin(t, e, realWSB.ID).PID
	wsAPeer := wakeOrigin(t, e, realWSA.ID).PID

	type extAlias struct {
		realID string
		cwd    string
	}
	aliases := map[string]extAlias{
		"hc-shared":   {realID: realExt.ID, cwd: dirShared},
		"hc-shared-2": {realID: realExt2, cwd: dirShared},
		"hc-deep":     {realID: realExt.ID, cwd: dirDeep},
		"hc-out":      {realID: realExt.ID, cwd: dirOut},
	}
	aliasOrder := []string{"hc-shared", "hc-shared-2", "hc-deep", "hc-out"}

	realPTY := e.s.PTY
	proxyPTY := fakePTYWithHello(t, func() *ptyd.Response {
		return &ptyd.Response{OK: true, Version: ptyd.Version, KeyboardGuard: true}
	}, func(req ptyd.Request) ptyd.Response {
		mapID := func(id string) string {
			if a, ok := aliases[id]; ok {
				return a.realID
			}
			return id
		}
		switch req.Op {
		case "get":
			if a, ok := aliases[req.ID]; ok {
				info, err := realPTY.Get(a.realID)
				if err != nil {
					return ptyd.Response{Error: err.Error()}
				}
				info.ID = req.ID
				info.External = true
				info.WS = ""
				info.Context = ""
				info.CWD = a.cwd
				info.CwdNow = a.cwd
				return ptyd.Response{OK: true, Terminal: &info}
			}
			info, err := realPTY.Get(req.ID)
			if err != nil {
				return ptyd.Response{Error: err.Error()}
			}
			return ptyd.Response{OK: true, Terminal: &info}
		case "list":
			list, err := realPTY.List()
			if err != nil {
				return ptyd.Response{Error: err.Error()}
			}
			for _, id := range aliasOrder {
				a := aliases[id]
				info, err := realPTY.Get(a.realID)
				if err != nil {
					continue
				}
				info.ID = id
				info.External = true
				info.WS = ""
				info.Context = ""
				info.CWD = a.cwd
				info.CwdNow = a.cwd
				list = append(list, info)
			}
			return ptyd.Response{OK: true, Terminals: list}
		case "screen":
			sc, err := realPTY.Screen(mapID(req.ID))
			if err != nil {
				return ptyd.Response{Error: err.Error()}
			}
			return ptyd.Response{OK: true, Screen: &sc}
		case "input":
			var err error
			if req.Delivery && req.User != nil && !*req.User {
				_, err = realPTY.InputDeliveryContext(context.Background(), mapID(req.ID), req.Data, nil)
			} else {
				user := req.User == nil || *req.User
				err = realPTY.InputOrigin(mapID(req.ID), req.Data, user)
			}
			if err != nil {
				return ptyd.Response{Error: err.Error()}
			}
			return ptyd.Response{OK: true}
		default:
			return ptyd.Response{Error: "unexpected op: " + req.Op}
		}
	})

	cloneSignal := func(id string) *signalWatch {
		e.s.signalMu.Lock()
		src := e.s.signalWatch[id]
		e.s.signalMu.Unlock()
		ready := make(chan struct{})
		close(ready)
		w := &signalWatch{ready: ready}
		if src != nil {
			src.mu.Lock()
			w.owner = src.owner
			w.signals = src.snapshotLocked()
			src.mu.Unlock()
		}
		return w
	}

	ctx, cancel := context.WithCancel(context.Background())
	srv := &Server{
		ctx:             ctx,
		cancel:          cancel,
		Token:           testToken,
		BrowserSessions: auth.MemorySessions(testToken),
		WS:              e.s.WS,
		PTY:             proxyPTY,
		timing:          Timing{QueueEvery: time.Hour, KnownEnterDelay: 5 * time.Millisecond},
		signalWatch: map[string]*signalWatch{
			"hc-shared": cloneSignal(realExt.ID),
			realWSB.ID:  cloneSignal(realWSB.ID),
			realWSA.ID:  cloneSignal(realWSA.ID),
		},
	}
	srv.agents = newAgentHub(srv)
	srv.wakes = &terminalWakes{s: srv, path: filepath.Join(t.TempDir(), "terminal-wakes.json")}
	srv.conditions = newConditionHub(srv)
	t.Cleanup(cancel)

	mux := http.NewServeMux()
	srv.registerRoutes(mux)
	srv.apiMux = mux

	postCLI := func(caller cliCaller, sourceID string, body map[string]any) argocli.Response {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.cliRequest(context.Background(), mux, argocli.Request{
			Method: http.MethodPost,
			Path:   "/api/terminals/" + sourceID + "/wakes",
			Body:   raw,
		}, caller)
		if err != nil {
			t.Fatalf("cliRequest(%s): %v", sourceID, err)
		}
		return resp
	}

	postHTTP := func(sourceID string, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/terminals/"+sourceID+"/wakes", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	// Confirm GET /api/terminals?ws=wsB presents both hc-shared and tWSB with WS=wsB.
	listReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/terminals?ws="+wsB, nil)
	listW := httptest.NewRecorder()
	mux.ServeHTTP(listW, listReq)
	if listW.Code != http.StatusOK {
		t.Fatalf("GET /api/terminals?ws=%s = %d %s", wsB, listW.Code, listW.Body.String())
	}
	var listed []terminalView
	if err := json.Unmarshal(listW.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	listedWS := map[string]string{}
	for _, tv := range listed {
		listedWS[tv.ID] = tv.WS
	}
	if listedWS["hc-shared"] != wsB || listedWS[tWSB] != wsB {
		t.Fatalf("GET /api/terminals?ws=%s missing hc-shared or %s: %+v", wsB, tWSB, listedWS)
	}

	// 1. CLI path: external source hc-shared (caller.Workspace resolved to first sibling wsA)
	//    watching normal Argo terminal tWSB in non-first workspace wsB must succeed and record Workspace=wsB.
	extCallerWSA := cliCaller{Terminal: "hc-shared", Workspace: wsA, Agent: true, Peer: extPeer}
	r := postCLI(extCallerWSA, "hc-shared", map[string]any{
		"text":      "watch-wsB-cli",
		"condition": conditionRequest{Terminal: tWSB, Kind: "exit", MaxWaitMS: 60000},
	})
	if r.Status != http.StatusOK {
		t.Fatalf("CLI external source hc-shared -> %s (wsB) = %d %s, want 200", tWSB, r.Status, r.Body)
	}
	var cliWake terminalWake
	decodeAgentResponse(t, r, &cliWake)
	if cliWake.Condition.Workspace != wsB || cliWake.Status != "observing" {
		t.Fatalf("CLI wake = %+v, want observing with Condition.Workspace=%s", cliWake, wsB)
	}

	// 2. Direct HTTP path: external source hc-shared watching tWSB2 in wsB must also succeed with Workspace=wsB.
	w := postHTTP("hc-shared", map[string]any{
		"text":      "watch-wsB-http",
		"condition": conditionRequest{Terminal: tWSB2, Kind: "exit", MaxWaitMS: 60000},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("HTTP external source hc-shared -> %s (wsB) = %d %s, want 200", tWSB2, w.Code, w.Body.String())
	}
	var httpWake terminalWake
	if err := json.Unmarshal(w.Body.Bytes(), &httpWake); err != nil {
		t.Fatal(err)
	}
	if httpWake.Condition.Workspace != wsB || httpWake.Status != "observing" {
		t.Fatalf("HTTP wake = %+v, want observing with Condition.Workspace=%s", httpWake, wsB)
	}

	// 3. End-to-end observation & delivery on wsB: when tWSB exits, advanceConditions resolves
	//    the wake to pending/met (not discarded) and deliverDue delivers to hc-shared via conditionSource.
	if err := realPTY.Input(tWSB, []byte("done\n")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, err := realPTY.Get(tWSB)
		if err == nil && !info.Alive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("target %s did not exit", tWSB)
		}
		time.Sleep(10 * time.Millisecond)
	}
	srv.wakes.advanceConditions(time.Now())
	var metWake terminalWake
	for _, it := range srv.wakes.list("hc-shared") {
		if it.ID == cliWake.ID {
			metWake = it
			break
		}
	}
	if metWake.Status != "pending" || metWake.Condition.Outcome != "met" {
		t.Fatalf("after %s exit, wake = %+v, want pending/met", tWSB, metWake)
	}
	if err := srv.conditionSource(&metWake); err != nil {
		t.Fatalf("conditionSource for external source in wsB: %v", err)
	}
	srv.wakes.deliverDue(maxTime(time.Now(), metWake.NotBefore))
	for _, it := range srv.wakes.list("hc-shared") {
		if it.ID == cliWake.ID && it.Status != "delivered" {
			t.Fatalf("after deliverDue, wake = %+v, want delivered", it)
		}
	}
	waitWakeText(t, extLog, "watch-wsB-cli")
	// Cancel the second wake so hc-shared has headroom for the next checks.
	if err := srv.wakes.cancel("hc-shared", httpWake.ID); err != nil {
		t.Fatal(err)
	}

	// 4. Symmetric reverse direction: normal terminal in wsB watching external hc-shared succeeds with Workspace=wsB.
	wsBCaller := cliCaller{Terminal: realWSB.ID, Workspace: wsB, Agent: true, Peer: wsBPeer}
	r = postCLI(wsBCaller, realWSB.ID, map[string]any{
		"text":      "watch-ext-from-wsB",
		"condition": conditionRequest{Terminal: "hc-shared", Kind: "exit", MaxWaitMS: 60000},
	})
	if r.Status != http.StatusOK {
		t.Fatalf("reverse wake %s (wsB) -> hc-shared = %d %s, want 200", realWSB.ID, r.Status, r.Body)
	}
	var revWake terminalWake
	decodeAgentResponse(t, r, &revWake)
	if revWake.Condition.Workspace != wsB {
		t.Fatalf("reverse wake workspace = %q, want %q", revWake.Condition.Workspace, wsB)
	}

	// 5. Both source and target unbound external terminals use caller's preferredWS (wsB).
	extCallerWSB := cliCaller{Terminal: "hc-shared", Workspace: wsB, Agent: true, Peer: extPeer}
	r = postCLI(extCallerWSB, "hc-shared", map[string]any{
		"text":      "watch-ext-to-ext",
		"condition": conditionRequest{Terminal: "hc-shared-2", Kind: "exit", MaxWaitMS: 60000},
	})
	if r.Status != http.StatusOK {
		t.Fatalf("external -> external with caller wsB = %d %s, want 200", r.Status, r.Body)
	}
	var extToExt terminalWake
	decodeAgentResponse(t, r, &extToExt)
	if extToExt.Condition.Workspace != wsB {
		t.Fatalf("external -> external workspace = %q, want %q", extToExt.Condition.Workspace, wsB)
	}

	// 6. Strict isolation boundaries must all remain HTTP 403.
	for _, tc := range []struct {
		name     string
		sourceID string
		targetID string
		caller   *cliCaller
	}{
		{name: "cross-project external to other", sourceID: "hc-shared", targetID: tOther},
		{name: "deeper-root external to shared wsB", sourceID: "hc-deep", targetID: tWSB2},
		{name: "shared external to deeper-root wsDeep", sourceID: "hc-shared", targetID: tDeep},
		{name: "outside external to wsB", sourceID: "hc-out", targetID: tWSB2},
		{name: "missing target", sourceID: "hc-shared", targetID: "other-host:t1"},
		{name: "bound wsA to bound wsB", sourceID: realWSA.ID, targetID: tWSB2, caller: &cliCaller{Terminal: realWSA.ID, Workspace: wsA, Agent: true, Peer: wsAPeer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{
				"text":      "should-reject",
				"condition": conditionRequest{Terminal: tc.targetID, Kind: "exit", MaxWaitMS: 60000},
			}
			if tc.caller != nil {
				resp := postCLI(*tc.caller, tc.sourceID, body)
				if resp.Status != http.StatusForbidden {
					t.Fatalf("%s via CLI = %d %s, want 403", tc.name, resp.Status, resp.Body)
				}
				return
			}
			rec := postHTTP(tc.sourceID, body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s via HTTP = %d %s, want 403", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

