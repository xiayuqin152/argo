package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/ptyd"
)

func TestTerminalRetryPolicy(t *testing.T) {
	for _, kind := range []string{"gateway", "stream", "rate-limit"} {
		t.Run(kind, func(t *testing.T) {
			first := 30 * time.Second
			if kind == "rate-limit" {
				first *= 2
			}
			for round := 1; round <= 6; round++ {
				want := min(first<<(round-1), 5*time.Minute)
				if got := terminalRetryDelay(kind, round); got != want {
					t.Fatalf("round %d: %v want %v", round, got, want)
				}
			}
		})
	}
	at := time.Unix(1000, 0).UTC()
	var items []terminalWake
	for i := 0; i < 20; i++ {
		slot := terminalRetrySlot(items, at)
		if want := at.Add(time.Duration(i) * terminalContinueSpacing); !slot.Equal(want) {
			t.Fatalf("slot %d: %v want %v", i, slot, want)
		}
		items = append(items, terminalWake{Source: terminalContinueSource, Status: "pending", NotBefore: slot})
	}
	if terminalRetryKind(model.Agent{Entries: []model.Entry{{Role: "error", Text: "503 upstream failed"}}}) != "gateway" {
		t.Fatal("upstream must not be misclassified as stream")
	}
	if terminalRetryKind(model.Agent{Entries: []model.Entry{{Role: "error", Text: "429 upstream"}}}) != "rate-limit" || terminalRetryKind(model.Agent{Entries: []model.Entry{{Role: "error", Text: "stream disconnected"}}}) != "stream" {
		t.Fatal("native error category lost")
	}
}

// Exercise the same local destination used by the observer without starting
// a daemon or enabling the host-wide setting.
func (h *terminalWakes) observeContinue(info ptyd.Info, u *terminalUnmanaged, native *unmanagedNative, now time.Time) error {
	return h.observeContinueAt(info, u, native, now, localRetryDestination(u, native))
}

func TestTerminalContinueObserve(t *testing.T) {
	if isolate(t) {
		return
	}
	s := newContinueServer(t)
	now := time.Now().UTC()
	origin := storedWakeOrigin()
	u := &terminalUnmanaged{identity: origin, Engine: "codex", State: "error"}
	native := &unmanagedNative{Snap: &model.Snapshot{Agents: []model.Agent{{ID: origin.Session, Status: model.Failed, StatusAt: now, Upstream: true}}}}
	info := ptyd.Info{ID: "observed", Alive: true}
	observe := func() {
		t.Helper()
		if err := s.wakes.observeContinue(info, u, native, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []string{"business", "quota", "working", "unbound"} {
		t.Run(tc, func(t *testing.T) {
			oldU, oldA := *u, native.Snap.Agents[0]
			switch tc {
			case "business":
				native.Snap.Agents[0].Upstream = false
			case "quota":
				native.Snap.Agents[0].Quota = true
			case "working":
				u.State = "working"
			case "unbound":
				u.identity = terminalAgentIdentity{}
			}
			observe()
			if len(s.wakes.list(info.ID)) != 0 {
				t.Fatal("scheduled without both Error and bound native upstream evidence")
			}
			*u, native.Snap.Agents[0] = oldU, oldA
		})
	}
	observe()
	observe()
	items := s.wakes.list(info.ID)
	if len(items) != 1 || items[0].Retry.AutoRound != 1 || items[0].Retry.AutoLimit != autoResumeLimit || items[0].Source != terminalContinueSource || !items[0].NotBefore.Equal(now.Add(30*time.Second)) {
		t.Fatalf("initial schedule / dedupe: %+v", items)
	}
	// A cancellation is a durable claim for this error, never rearmed by a poll.
	if err := s.wakes.cancel(info.ID, items[0].ID); err != nil {
		t.Fatal(err)
	}
	s.wakes.reload()
	observe()
	if len(s.wakes.list(info.ID)) != 1 || s.wakes.list(info.ID)[0].Status != "cancelled" {
		t.Fatal("restart rearmed cancelled error")
	}
	for round := 2; round <= 5; round++ {
		native.Snap.Agents[0].StatusAt = native.Snap.Agents[0].StatusAt.Add(time.Second)
		observe()
		items = s.wakes.list(info.ID)
		latest := items[len(items)-1]
		if round <= autoResumeLimit && (latest.Status != "pending" || latest.Retry.AutoRound != round) {
			t.Fatalf("round %d: %+v", round, latest)
		}
		if round > autoResumeLimit && (latest.Status != "discarded" || !strings.Contains(latest.Reason, "上限")) {
			t.Fatalf("uncapped round %d: %+v", round, latest)
		}
	}
	// Only genuine new progress resets the episode, not a new failure timestamp.
	native.Snap.Agents[0].StatusAt = native.Snap.Agents[0].StatusAt.Add(time.Second)
	native.Snap.Agents[0].Status = model.Complete
	u.State = "done"
	observe()
	if s.wakes.continueView(info.ID, origin, deliveryDestination{}) != nil {
		t.Fatal("completed turn kept old retry warning")
	}
	native.Snap.Agents[0].StatusAt = native.Snap.Agents[0].StatusAt.Add(time.Second)
	native.Snap.Agents[0].Status = model.Failed
	u.State = "error"
	observe()
	items = s.wakes.list(info.ID)
	if items[len(items)-1].Retry.AutoRound != 1 {
		t.Fatal("new episode did not reset budget")
	}
	// A new native conversation cancels the old retry and hides its state.
	u.identity.Session = "replacement"
	native.Snap.Agents[0].ID = "replacement"
	observe()
	items = s.wakes.list(info.ID)
	if items[len(items)-2].Status != "discarded" || items[len(items)-1].Retry.AutoRound != 1 || s.wakes.continueView(info.ID, origin, deliveryDestination{}).Status != "discarded" {
		t.Fatalf("session change: %+v", items)
	}
}

func TestTerminalContinueAfterCLIRestart(t *testing.T) {
	s := newContinueServer(t)
	s.external = &externalWatch{}
	u := &terminalUnmanaged{identity: storedWakeOrigin(), State: "error"}
	info := ptyd.Info{ID: externalRun(u.identity.Engine, u.identity.Session), Alive: true}
	dest := deliveryDestination{Kind: "tmux", SessionSource: "A", Native: "1:2"}
	now := time.Now().UTC()
	observe := func(at time.Time) []terminalWake {
		t.Helper()
		lead := model.Agent{Status: model.Failed, Upstream: true, StatusAt: at}
		native := &unmanagedNative{Snap: &model.Snapshot{Agents: []model.Agent{lead}}}
		if err := s.wakes.observeContinueAt(info, u, native, now, dest); err != nil {
			t.Fatal(err)
		}
		return s.wakes.list(info.ID)
	}
	first := now.Add(-time.Minute)
	items := observe(first)
	if len(items) != 1 || items[0].Status != "pending" {
		t.Fatal(items)
	}
	if err := s.wakes.cancelAt(info.ID, items[0].ID, dest); err != nil {
		t.Fatal(err)
	}
	s.wakes.reload()
	u.identity.PID++
	u.identity.Start, u.identity.Started = "restarted", now
	if got := observe(first); len(got) != 1 || got[0].Status != "cancelled" {
		t.Fatalf("CLI restart rearmed a cancelled error: %+v", got)
	}
	if got := observe(now); len(got) != 2 || got[1].Status != "pending" || got[1].Origin != u.identity || got[1].Retry.AutoRound != 2 {
		t.Fatalf("new failure lost its process or retry budget: %+v", got)
	}
	if got := observe(first); len(got) != 2 || got[1].Status != "pending" {
		t.Fatalf("stale failure superseded a newer retry: %+v", got)
	}
	u.identity.PID++
	if got := observe(now); len(got) != 2 || got[1].Status != "discarded" {
		t.Fatalf("pending retry followed a replacement CLI: %+v", got)
	}
}

func appendTerminalFailure(t *testing.T, e *env, root, engine, message string) time.Time {
	t.Helper()
	at := time.Now().UTC()
	var event any
	if engine == "claude" {
		event = map[string]any{"type": "assistant", "timestamp": at, "isApiErrorMessage": true, "error": "server_error", "message": map[string]any{"role": "assistant", "model": "<synthetic>", "content": []any{map[string]any{"type": "text", "text": message}}}}
	} else {
		event = map[string]any{"type": "event_msg", "timestamp": at, "payload": map[string]any{"type": "task_complete", "error": map[string]any{"message": message}}}
	}
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.home, "transcripts", engine, "11111111-2222-4333-8444-555555555555.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = f.Write(append(data, '\n')); err != nil {
		t.Fatal(err)
	}
	return at
}

func terminalContinueFixture(t *testing.T, engine string) (*env, terminalView, string, string) {
	t.Helper()
	e := newEnvWith(t, Timing{QueueEvery: time.Hour, PollEvery: time.Hour, KnownEnterDelay: 5 * time.Millisecond})
	root, _ := e.repos()
	term, log := wakeTerminal(t, e, e.workspace(root), root, engine)
	appendTerminalFailure(t, e, root, engine, "503 no eligible upstream account")
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "error" })
	return e, term, log, root
}

func observeTerminalFailure(t *testing.T, e *env) terminalWake {
	t.Helper()
	list, err := e.s.PTY.List()
	if err != nil {
		t.Fatal(err)
	}
	e.s.continues.observeTerminalErrors(list)
	items, _ := e.s.wakes.snapshot()
	if len(items) != 1 {
		t.Fatalf("expected one retry: %+v", items)
	}
	return items[0]
}

func enableTerminalRetry(t *testing.T, e *env) {
	t.Helper()
	on := true
	if _, err := e.s.continues.updateSettings(nil, nil, &on); err != nil {
		t.Fatal(err)
	}
}

func TestTerminalContinueDelivery(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		for _, mode := range []string{"deliver", "draft", "page-draft", "dialog", "busy", "session-change", "stale-error", "closed", "disabled"} {
			t.Run(engine+"/"+mode, func(t *testing.T) {
				e, term, log, root := terminalContinueFixture(t, engine)
				// The feature is off on a fresh host even for a proven upstream error.
				list, _ := e.s.PTY.List()
				e.s.continues.observeTerminalErrors(list)
				if got := e.s.wakes.list(term.ID); len(got) != 0 {
					t.Fatalf("default must be off: %+v", got)
				}
				enableTerminalRetry(t, e)
				it := observeTerminalFailure(t, e)
				if it.Origin != wakeOrigin(t, e, term.ID) {
					t.Fatal("retry was not bound to failing native session")
				}
				e.s.wakes.deliverDue(it.NotBefore.Add(-time.Nanosecond))
				assertWakeAbsent(t, log, "[Argo 自动续跑]")
				// Reopen storage, retaining the exact error identity and capped budget.
				e.s.wakes.reload()
				switch mode {
				case "draft":
					sc, err := e.s.PTY.Screen(term.ID)
					if err != nil {
						t.Fatal(err)
					}
					sc.Lines[sc.CursorY] += "user draft"
					sc.CursorX += 10
					saved := resumeScreen
					resumeScreen = func(*Server, string) (ptyd.Screen, error) { return sc, nil }
					defer func() { resumeScreen = saved }()
				case "page-draft":
					pageDraft(t, e.s, term.ID)
				case "dialog":
					wakeCommand(t, e, term.ID, "permission")
					waitScreen(t, e, term.ID, "Do you want to proceed?")
				case "busy":
					wakeCommand(t, e, term.ID, "work-silent")
					waitScreen(t, e, term.ID, "Working")
				case "session-change":
					wakeCommand(t, e, term.ID, "session-next")
					waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Session.ID != it.Origin.Session })
					// Even an identical error timestamp in a replacement native
					// conversation must not accept the previous one's input.
					oldPath := filepath.Join(e.home, "transcripts", engine, it.Origin.Session+".jsonl")
					data, err := os.ReadFile(oldPath)
					if err != nil {
						t.Fatal(err)
					}
					lines := strings.Split(strings.TrimSpace(string(data)), "\n")
					nextPath := filepath.Join(e.home, "transcripts", engine, "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee.jsonl")
					f, err := os.OpenFile(nextPath, os.O_APPEND|os.O_WRONLY, 0600)
					if err != nil {
						t.Fatal(err)
					}
					_, err = f.WriteString(lines[len(lines)-1] + "\n")
					f.Close()
					if err != nil {
						t.Fatal(err)
					}
					waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
						return u.State == "error" && u.Session != nil && u.Session.ID != it.Origin.Session
					})
				case "stale-error":
					appendTerminalFailure(t, e, root, engine, "429 upstream rate limit")
					waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "error" && u.StateAt.After(it.Retry.ErrorAt) })
				case "closed":
					e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
				case "disabled":
					off := false
					if _, err := e.s.continues.updateSettings(nil, nil, &off); err != nil {
						t.Fatal(err)
					}
				}
				e.s.wakes.deliverDue(it.NotBefore)
				got := e.s.wakes.list(term.ID)[0]
				want := "discarded"
				if mode == "deliver" {
					want = "delivered"
				}
				if mode == "disabled" {
					want = "cancelled"
				}
				if got.Status != want {
					t.Fatalf("%s: %+v", mode, got)
				}
				if mode == "deliver" {
					waitWakeText(t, log, "[Argo 自动续跑]")
				} else {
					assertWakeAbsent(t, log, "[Argo 自动续跑]")
					if mode == "page-draft" && got.Reason != automaticInputUnavailable {
						t.Fatalf("page draft must explain the same stop as a terminal draft: %q", got.Reason)
					}
					if got.Reason == "" {
						t.Fatal("refusal must retain a visible notification reason")
					}
				}
				e.s.wakes.reload()
				e.s.wakes.deliverDue(it.NotBefore.Add(time.Minute))
				if e.s.wakes.list(term.ID)[0].Status != want {
					t.Fatal("reopened retry was sent twice")
				}
				var att struct {
					Agents  []attentionAgent
					Working int
				}
				e.api("GET", "/api/attention", nil, &att)
				if mode == "deliver" || mode == "draft" {
					if att.Working != 0 {
						t.Fatal("pending/stopped retry incorrectly keeps Mac awake")
					}
				}
			})
		}
	}
}

func TestTerminalContinueActions(t *testing.T) {
	if isolate(t) {
		return
	}
	e, term, log, _ := terminalContinueFixture(t, "codex")
	enableTerminalRetry(t, e)
	it := observeTerminalFailure(t, e)
	own := cliCaller{Workspace: term.WS, Terminal: term.ID, Agent: true, Peer: it.Origin.PID}
	paths := []struct{ method, path string }{{"GET", "/api/terminals/" + term.ID + "/continue"}, {"POST", "/api/terminals/" + term.ID + "/wakes/" + it.ID + "/continue"}, {"DELETE", "/api/terminals/" + term.ID + "/wakes/" + it.ID}}
	for _, tc := range paths {
		for _, caller := range []cliCaller{{Workspace: term.WS, Terminal: "other", Agent: true}, {Workspace: term.WS, Run: "foreign-run", Agent: true}, {Workspace: term.WS, Agent: true}} {
			res := agentCLI(t, e, caller, tc.method, tc.path, nil)
			if res.Status != http.StatusForbidden {
				t.Fatalf("foreign %s: %d %s", tc.path, res.Status, res.Body)
			}
		}
	}
	res := agentCLI(t, e, own, "GET", paths[0].path, nil)
	var v terminalContinueView
	decodeAgentResponse(t, res, &v)
	if res.Status != 200 || v.ID != it.ID || v.AutoRound != 1 || v.WakeAt.IsZero() {
		t.Fatalf("card state: %d %+v", res.Status, v)
	}

	// An own-terminal click must not dispatch other overdue terminal entries.
	h := e.s.wakes
	h.writeMu.Lock()
	items, _ := h.snapshot()
	other := it
	other.ID, other.Terminal, other.NotBefore = "other-due", "other-terminal", time.Now().Add(-time.Minute)
	if err := h.save(append(items, other), time.Now()); err != nil {
		t.Fatal(err)
	}
	h.writeMu.Unlock()
	res = agentCLI(t, e, own, "POST", paths[1].path, nil)
	if res.Status != 200 {
		t.Fatalf("continue now: %d %s", res.Status, res.Body)
	}
	waitWakeText(t, log, "[Argo 自动续跑]")
	if e.s.wakes.list("other-terminal")[0].Status != "pending" {
		t.Fatal("continue-now dispatched a foreign terminal")
	}
	if e.s.wakes.list(term.ID)[0].Status != "delivered" {
		t.Fatal("now did not use shared terminal-wakes delivery")
	}
	res = agentCLI(t, e, own, "POST", paths[1].path, nil)
	if res.Status != 409 {
		t.Fatalf("stale click must not replay: %d", res.Status)
	}
}

func TestTerminalContinueDaemonObservation(t *testing.T) {
	if isolate(t) {
		return
	}
	e, term, _, _ := terminalContinueFixture(t, "claude")
	enableTerminalRetry(t, e)
	// No page subscriber or API read drives discovery: the daemon listener starts it.
	e.s.StartAutoContinue()
	until := time.Now().Add(10 * time.Second)
	for len(e.s.wakes.list(term.ID)) == 0 {
		if time.Now().After(until) {
			t.Fatal("daemon did not observe unmanaged upstream failure without a page")
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := e.s.wakes.list(term.ID)[0]
	if got.Source != terminalContinueSource || got.Retry.AutoRound != 1 {
		t.Fatalf("%+v", got)
	}
}

func TestTerminalContinueOverdueSpacing(t *testing.T) {
	if isolate(t) {
		return
	}
	e, first, log, root := terminalContinueFixture(t, "codex")
	enableTerminalRetry(t, e)
	observeTerminalFailure(t, e)
	var second terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": first.WS, "cwd": root}, &second)
	startWakeCLI(t, e, second.ID, root, "codex", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
	// The second terminal has its own transcript identity and same category.
	origin := wakeOrigin(t, e, second.ID)
	at := time.Now().Add(time.Minute)
	u := &terminalUnmanaged{identity: origin, Engine: "codex", State: string(state.Error)}
	native := &unmanagedNative{Snap: &model.Snapshot{Agents: []model.Agent{{ID: origin.Session, Status: model.Failed, StatusAt: at, Upstream: true}}}}
	info, _ := e.s.PTY.Get(second.ID)
	if err := e.s.wakes.observeContinue(info, u, native, at); err != nil {
		t.Fatal(err)
	}
	items, _ := e.s.wakes.snapshot()
	if len(items) != 2 {
		t.Fatal(items)
	}
	// Both are overdue after sleep. Only the first may reach the input guard.
	e.s.wakes.deliverDue(at.Add(time.Hour))
	items, _ = e.s.wakes.snapshot()
	if items[0].Status != "delivered" || items[1].Status != "pending" {
		t.Fatalf("host burst after sleep: %+v", items)
	}
	waitWakeText(t, log, "[Argo 自动续跑]")
	e.s.wakes.reload()
	e.s.wakes.deliverDue(at.Add(time.Hour + time.Second))
	if e.s.wakes.list(second.ID)[0].Status != "pending" {
		t.Fatal("restart lost host submit spacing")
	}
}

func TestRetainTerminalRetryBudget(t *testing.T) {
	now := time.Now().UTC()
	retry := terminalWake{ID: "retry-budget", Terminal: "failed-terminal", Source: terminalContinueSource, Status: "cancelled", CreatedAt: now.Add(-time.Hour), FinishedAt: now.Add(-time.Hour), Retry: terminalRetry{ErrorAt: now.Add(-time.Hour), AutoRound: 3, AutoLimit: 3}}
	items := []terminalWake{retry}
	for i := 0; i < terminalWakeHistoryMax+20; i++ {
		items = append(items, terminalWake{ID: fmt.Sprint(i), Source: "wake", Status: "cancelled", CreatedAt: now, FinishedAt: now})
	}
	retained := retainTerminalWakes(items, now)
	if retained[0] != retry || len(retained) != terminalWakeHistoryMax {
		t.Fatal("history pressure erased cancelled error / retry limit")
	}
	items[0].Retry.Settled = true
	retained = retainTerminalWakes(items, now)
	if retained[0].ID == retry.ID {
		t.Fatal("settled budget needlessly pinned old history")
	}
	items[0].Retry.Settled = false
	items[0].FinishedAt = now.Add(-terminalWakeHistoryTTL - time.Second)
	retained = retainTerminalWakes(items, now)
	if retained[0].ID == retry.ID {
		t.Fatal("retry audit exceeded seven-day retention")
	}
}

func TestTerminalContinueCurrent(t *testing.T) {
	at := time.Now().UTC()
	u := &terminalUnmanaged{State: "error"}
	native := &unmanagedNative{Snap: &model.Snapshot{Agents: []model.Agent{{Status: model.Failed, Upstream: true, StatusAt: at}}}}
	if !terminalContinueCurrent(u, native, at) {
		t.Fatal("current upstream error cannot resume")
	}
	for _, state := range []string{"working", "waiting", "done", "unknown"} {
		u.State = state
		if terminalContinueCurrent(u, native, at) {
			t.Fatalf("must not resume terminal state %s even with stale native failure and idle-looking composer", state)
		}
	}
	u.State = "error"
	u.Ask = &unmanagedAsk{Kind: "question"}
	if terminalContinueCurrent(u, native, at) {
		t.Fatal("pending native question cannot receive resume")
	}
	u.Ask = nil
	if terminalContinueCurrent(u, native, at.Add(-time.Second)) {
		t.Fatal("new error consumed an old retry")
	}
	native.Snap.Agents[0].Upstream = false
	if terminalContinueCurrent(u, native, at) {
		t.Fatal("business error cannot receive automatic continue")
	}
	native.Snap.Agents[0].Upstream = true
	native.Snap.Agents[0].Quota = true
	if terminalContinueCurrent(u, native, at) {
		t.Fatal("quota error cannot receive automatic continue")
	}
	if terminalContinueCurrent(u, nil, at) {
		t.Fatal("unknown native evidence cannot resume")
	}
}
