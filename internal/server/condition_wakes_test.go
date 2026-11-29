package server

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/store"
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
				if err := e.s.conditionSource(e.s.wakes.list(source.ID)[0], true); err == nil {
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
					sc, err := saved(s, id)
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
				if err := e.s.conditionSource(e.s.wakes.list(source.ID)[0], true); err == nil {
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
