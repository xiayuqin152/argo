package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/notify"
	"loom/internal/ptyd"
)

// Each list response waits at a barrier. Reaching the next barrier proves
// that the preceding poll finished publishing; assertions never wait for a
// quiet time window to decide whether another error was emitted.
type restartListing struct {
	pid   int
	terms []ptyd.Info
	ready chan struct{}
}

func steppedRestartPTY(t *testing.T, socket string) (func(int, []ptyd.Info), <-chan restartListing, func()) {
	t.Helper()
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	pid, terms := 100, []ptyd.Info(nil)
	lists, stop := make(chan restartListing), make(chan struct{})
	var wg sync.WaitGroup
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(10 * time.Second))
				if _, _, err := ptyd.ReadFrame(conn); err != nil {
					return
				}
				mu.Lock()
				generation := pid
				mu.Unlock()
				ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version, PID: generation})
				for {
					_, b, err := ptyd.ReadFrame(conn)
					if err != nil { // Ping ends after the handshake.
						return
					}
					var req ptyd.Request
					if err := json.Unmarshal(b, &req); err != nil {
						return
					}
					mu.Lock()
					current, snapshot := pid, append([]ptyd.Info{}, terms...)
					mu.Unlock()
					if current != generation {
						return // the old daemon's actual socket ends at restart
					}
					if req.Op == "get" {
						resp := ptyd.Response{Error: "terminal not found"}
						for _, info := range snapshot {
							if info.ID == req.ID {
								resp = ptyd.Response{OK: true, Terminal: &info}
								break
							}
						}
						if ptyd.WriteJSON(conn, resp) != nil {
							return
						}
						continue
					}
					listing := restartListing{generation, snapshot, make(chan struct{})}
					select {
					case lists <- listing:
					case <-stop:
						return
					}
					select {
					case <-listing.ready:
						if ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminals: snapshot}) != nil {
							return
						}
					case <-stop:
						return
					}
				}
			}()
		}
	}()
	var once sync.Once
	cleanup := func() { once.Do(func() { close(stop); ln.Close(); <-accepted; wg.Wait() }) }
	t.Cleanup(cleanup)
	return func(next int, infos []ptyd.Info) {
		mu.Lock()
		pid, terms = next, append([]ptyd.Info{}, infos...)
		mu.Unlock()
	}, lists, cleanup
}

func TestPTYRestartRestoreIgnoresPreviousRuntimeAndNotifiesNewFailure(t *testing.T) {
	e := newEnv(t)
	run := "restored-run"
	m := model.Manifest{ID: run, WorkspaceID: "ws", LaunchID: "old", RootSessionID: "root", Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	// The original prompt and exit predate the notification subscription.
	// Rewriting this record after restore must preserve its evidence time.
	promptAt := time.Now().Add(-2 * time.Minute)
	oldExit, code := promptAt.Add(time.Minute), 129
	old := model.Runtime{LaunchID: m.LaunchID, Started: promptAt.Add(-time.Minute), Exited: &oldExit, ExitCode: &code}
	b, _ := json.Marshal(providers.HookEvent{Event: "UserPromptSubmit", Received: promptAt, SessionID: "root"})
	if err := store.WriteFile(run, "events.jsonl", append(b, '\n')); err != nil {
		t.Fatal(err)
	}
	writeRuntime := func(rt model.Runtime) {
		t.Helper()
		if err := store.Write(run, "runtime.json", rt); err != nil {
			t.Fatal(err)
		}
	}
	socket := filepath.Join(filepath.Dir(e.home), "stepped.sock")
	setPTY, lists, closePTY := steppedRestartPTY(t, socket)
	meta, _ := json.Marshal(agentMeta{Run: run, Engine: "claude"})
	oldTerm := ptyd.Info{ID: "old-terminal", WS: "ws", Alive: true, Agent: meta}
	setPTY(100, []ptyd.Info{oldTerm})
	s := &Server{PTY: &ptyd.Client{Socket: socket}, WS: e.s.WS, ctx: e.s.ctx, timing: Timing{PollEvery: time.Millisecond}}
	closeObservation, err := s.PTY.Observe()
	if err != nil {
		t.Fatal(err)
	}
	s.loadEvery.Store(int64(time.Nanosecond))
	s.agents, s.queue, s.continues, s.ends = newAgentHub(s), newQueueHub(s), newContinueEngine(s), newEndRecorder(s)
	s.trust = newTrustNotices()
	// The mock's stop barrier must release poll before joining it.
	t.Cleanup(func() { s.agents.close(); closeObservation(); closePTY(); s.bg.Wait() })
	requests := make(chan notify.Message, 8)
	endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message notify.Message
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			t.Error(err)
		}
		requests <- message
		w.Write([]byte(`{}`))
	}))
	defer endpoint.Close()
	notices, err := notify.New(notify.Options{
		ConfigFile: filepath.Join(t.TempDir(), "notify.json"), Client: endpoint.Client(),
		AgentInfo: func(string) (notify.AgentInfo, bool) {
			return notify.AgentInfo{WS: "ws", Run: run, Title: "Agent", Text: "出错"}, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer notices.Close()
	include := true
	if _, err := notices.SetTargets(nil, []notify.TargetRequest{{Name: "local", Kind: notify.KindJSON, URL: endpoint.URL, Events: []string{notify.EventAgentError}, IncludeBody: &include}}); err != nil {
		t.Fatal(err)
	}
	sub, cancel := s.agents.subscribe()
	defer cancel()
	next := func() restartListing {
		t.Helper()
		select {
		case listing := <-lists:
			return listing
		case <-time.After(5 * time.Second):
			t.Fatal("poll did not reach its next list barrier")
			return restartListing{}
		}
	}
	blocked := next()
	var errorAt time.Time
	// Each step that expects a run's first state waits for its first read
	// before releasing the listing (waitFirstRead).
	advance := func() []string {
		t.Helper()
		close(blocked.ready)
		blocked = next()
		var states []string
		for {
			select {
			case ev := <-sub.C:
				value := ev.State
				if ev.ptyRestarted {
					value = "ptyd-restarted"
				} else if ev.Removed {
					value = ""
				} else if value == "error" {
					errorAt = ev.at
				}
				notices.HandleAgentState(ev.WS, ev.Run, value, ev.at)
				states = append(states, value)
			default:
				return states
			}
		}
	}
	waitFirstRead(t, s.agents, run)
	if got := advance(); !reflect.DeepEqual(got, []string{"working"}) {
		t.Fatalf("initial states: %v", got)
	}
	// The old list has completed its handshake, but the old wrapper exits
	// and ptyd restarts before that list returns.
	writeRuntime(old)
	setPTY(101, nil)
	if got := advance(); len(got) != 0 {
		t.Fatalf("old PTY listing published after restart: %v", got)
	}
	if got := advance(); !reflect.DeepEqual(got, []string{"ptyd-restarted", ""}) {
		t.Fatalf("restart must precede Removed: %v", got)
	}
	expectNotice := func(body string) {
		t.Helper()
		select {
		case message := <-requests:
			if message.Event != notify.EventAgentError || message.Run != run || message.Body != body {
				t.Fatalf("notification: %+v, want body %q", message, body)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing notification")
		}
	}
	expectNotice("ptyd 已重启，Agent 被中断，可在页面恢复")
	// Restore the SAME run, leaving the old failed runtime on disk until
	// the new wrapper gets CPU and writes its startup record.
	m.LaunchID = "new"
	if err := store.Write(run, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	newTerm := oldTerm
	newTerm.ID = "new-terminal"
	setPTY(101, []ptyd.Info{newTerm})
	advance() // the already captured empty listing
	waitFirstRead(t, s.agents, run)
	if got := advance(); !reflect.DeepEqual(got, []string{"working"}) {
		t.Fatalf("restored CLI consumed the previous launch's failed runtime: %v", got)
	}
	restored := model.Runtime{LaunchID: m.LaunchID, Started: time.Now()}
	writeRuntime(restored)
	advance()
	// Even a late exit write AFTER the new startup record remains old.
	writeRuntime(old)
	for _, value := range advance() {
		if value == "error" {
			t.Fatal("late previous-launch exit produced an error")
		}
	}
	if got := notices.History("", "", 0, time.Time{}).Total; got != 1 {
		t.Fatalf("before new failure: %d notifications, want just the PTY restart", got)
	}
	// Date the failure at this barrier, after the subscription and restore.
	newExit := time.Now()
	restored.Exited, restored.ExitCode = &newExit, &code
	writeRuntime(restored)
	if got := advance(); !reflect.DeepEqual(got, []string{"error"}) || !errorAt.Equal(newExit) {
		t.Fatalf("new CLI failure: %v at %v, want error at %v", got, errorAt, newExit)
	}
	if got := advance(); len(got) != 0 {
		t.Fatalf("unchanged failed launch emitted again: %v", got)
	}
	if got := notices.History("", "", 0, time.Time{}).Total; got != 2 {
		t.Fatalf("after new failure: %d notifications, want the PTY restart and one error", got)
	}
	expectNotice("出错")
}

// Exercise the wire handshake, hub polling, state stream and removal order.
// The barrier returns one old listing after the wrappers write their exit,
// reproducing the race without timing a real OS process exit.
func TestPTYRestartNotifiesWorkingAgentsOnceBeforeForgetting(t *testing.T) {
	for _, mode := range []string{"no-exit-write", "exit-races-list", "restored-before-poll", "working-observed-between-polls"} {
		t.Run(mode, func(t *testing.T) {
			exitBeforeListReturns := mode != "no-exit-write"
			restored := mode == "restored-before-poll"
			e := newEnvWith(t, Timing{PollEvery: 10 * time.Millisecond, LoadEvery: time.Nanosecond})
			var terms []ptyd.Info
			for _, run := range []string{"working-a", "working-b", "idle"} {
				m := model.Manifest{Version: 1, ID: run, WorkspaceID: "ws", Profile: model.Profile{Engine: "claude"}, RootSessionID: "root"}
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
				if run != "idle" && mode != "working-observed-between-polls" {
					b, _ := json.Marshal(providers.HookEvent{Event: "UserPromptSubmit", Received: time.Now(), SessionID: "root"})
					if err := store.WriteFile(run, "events.jsonl", append(b, '\n')); err != nil {
						t.Fatal(err)
					}
				}
				meta, _ := json.Marshal(agentMeta{Run: run, Engine: "claude"})
				terms = append(terms, ptyd.Info{ID: "term-" + run, WS: "ws", Alive: true, Agent: meta})
			}
			socket := filepath.Join(filepath.Dir(e.home), "restart.sock")
			ln, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			pid := 100
			blockNext := false
			blocked, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			var wg sync.WaitGroup
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					wg.Add(1)
					go func() {
						defer wg.Done()
						defer conn.Close()
						conn.SetDeadline(time.Now().Add(5 * time.Second))
						if _, _, err := ptyd.ReadFrame(conn); err != nil {
							return
						}
						mu.Lock()
						generation := pid
						mu.Unlock()
						ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version, PID: generation})
						_, data, err := ptyd.ReadFrame(conn)
						if err != nil {
							return
						} // Ping only consumes hello
						var req ptyd.Request
						json.Unmarshal(data, &req)
						if req.Op == "get" {
							mu.Lock()
							var found *ptyd.Info
							for _, term := range terms {
								if term.ID == req.ID {
									copy := term
									found = &copy
									break
								}
							}
							mu.Unlock()
							if found != nil {
								ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminal: found})
							} else {
								ptyd.WriteJSON(conn, ptyd.Response{Error: "terminal not found"})
							}
							return
						}
						mu.Lock()
						snapshot := append([]ptyd.Info{}, terms...)
						block := blockNext
						blockNext = false
						mu.Unlock()
						if block {
							close(blocked)
							<-release
						}
						ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminals: snapshot})
					}()
				}
			}()
			t.Cleanup(func() { unblock(); ln.Close(); <-done; wg.Wait() })
			s := &Server{PTY: &ptyd.Client{Socket: socket}, WS: e.s.WS, ctx: e.s.ctx, timing: Timing{PollEvery: 10 * time.Millisecond}}
			s.loadEvery.Store(int64(time.Nanosecond))
			s.agents, s.queue, s.continues, s.ends = newAgentHub(s), newQueueHub(s), newContinueEngine(s), newEndRecorder(s)
			s.trust = newTrustNotices()
			t.Cleanup(func() { s.agents.close(); s.bg.Wait() })
			type event struct{ run, state string }
			events := make(chan event, 128)
			stop := s.OnAgentState(func(ws, run, state string, _ time.Time) { events <- event{run, state} })
			defer stop()
			seen := map[string]bool{}
			for len(seen) < 3 {
				select {
				case ev := <-events:
					seen[ev.run] = true
				case <-time.After(3 * time.Second):
					t.Fatal("initial states missing")
				}
			}
			if exitBeforeListReturns {
				mu.Lock()
				blockNext = true
				mu.Unlock()
				select {
				case <-blocked:
				case <-time.After(3 * time.Second):
					t.Fatal("listing barrier missing")
				}
				if mode == "working-observed-between-polls" {
					for _, run := range []string{"working-a", "working-b"} {
						b, _ := json.Marshal(providers.HookEvent{Event: "UserPromptSubmit", Received: time.Now(), SessionID: "root"})
						if err := store.WriteFile(run, "events.jsonl", append(b, '\n')); err != nil {
							t.Fatal(err)
						}
						v, err := s.agents.team(run, "term-"+run)
						if err != nil || v.State != "working" {
							t.Fatalf("API did not observe work: %+v %v", v, err)
						}
					}
				}
				at, code := time.Now(), 129
				for _, term := range terms {
					if err := store.Write(agentOf(term).Run, "runtime.json", model.Runtime{Exited: &at, ExitCode: &code}); err != nil {
						t.Fatal(err)
					}
				}
			}
			mu.Lock()
			pid = 101
			if restored {
				for i := range terms {
					terms[i].ID += "-new"
					m, err := store.Manifest(agentOf(terms[i]).Run)
					if err != nil {
						t.Fatal(err)
					}
					m.Title = "恢复后的新 CLI"
					if err := store.Write(m.ID, "manifest.json", m); err != nil {
						t.Fatal(err)
					}
					if err := store.Write(m.ID, "runtime.json", model.Runtime{Started: time.Now()}); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				terms = nil
			}
			mu.Unlock()
			unblock()
			errors, removed := map[string]int{}, map[string]bool{}
			for len(removed) < 3 {
				select {
				case ev := <-events:
					switch ev.state {
					case "ptyd-restarted":
						errors[ev.run]++
					case "error":
						t.Fatalf("generic exit error raced restart: %+v", ev)
					case "":
						if ev.run != "idle" && errors[ev.run] != 1 {
							t.Fatalf("forgot %s before its one interruption notice: %v", ev.run, errors)
						}
						removed[ev.run] = true
					}
				case <-time.After(3 * time.Second):
					t.Fatalf("restart events missing: errors=%v removed=%v", errors, removed)
				}
			}
			if errors["idle"] != 0 || errors["working-a"] != 1 || errors["working-b"] != 1 {
				t.Fatalf("notifications: %v", errors)
			}
			if restored {
				for _, run := range []string{"working-a", "working-b", "idle"} {
					v, err := s.agents.team(run, "term-"+run+"-new")
					if err != nil || v.Title != "恢复后的新 CLI" || v.State != "done" {
						t.Fatalf("restored run reused old manifest/snapshot: %+v %v", v, err)
					}
				}
				return
			}
			select {
			case ev := <-events:
				t.Fatalf("duplicate event after removal: %+v", ev)
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

// A reader can observe a run through the restarted ptyd while the poll is
// still deciding whether to notify about the old one. The old pid's working
// turn must survive that observation: otherwise the restart notification is
// lost and only the removal is sent.
func TestObservedAtPTYKeepsTheOldPidsWorkingTurn(t *testing.T) {
	h := &agentHub{runs: map[string]*agentRun{
		"working": {
			manifest:     model.Manifest{ID: "working", WorkspaceID: "ws"},
			observations: map[string]ptyObservation{"term": {pid: 101, working: true}},
			workingAt:    map[int]bool{100: true, 101: true},
		},
	}}
	got := h.observedAtPTY(100)
	if !got["working"].working {
		t.Fatalf("old ptyd's working turn lost after observing the new pid: %+v", got)
	}
	if h.observedAtPTY(102)["working"].working {
		t.Fatal("unknown pid reported as working")
	}
}
