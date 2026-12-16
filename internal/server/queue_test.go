package server

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/handoff"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// Exercise the actual client, automatic delivery and queue projection without
// starting a CLI or connecting to a user's terminal.
func TestQueueLegacyPTYDNoticeAndRecovery(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stubScreen(t, idleScreen, nil)
	for _, legacy := range []bool{true, false} {
		name, refusal := "ordinary-error", "terminal write failed"
		if legacy {
			name, refusal = "legacy-refusal", `unknown op "input-agent"`
		}
		t.Run(name, func(t *testing.T) {
			socket := filepath.Join(t.TempDir(), "q.sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			requests := make(chan ptyd.Request, 4)
			responses := make(chan ptyd.Response, 4)
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					func() {
						defer conn.Close()
						conn.SetDeadline(time.Now().Add(3 * time.Second))
						if _, _, err := ptyd.ReadFrame(conn); err != nil {
							return
						}
						if ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version}) != nil {
							return
						}
						_, data, err := ptyd.ReadFrame(conn)
						var req ptyd.Request
						if err != nil || json.Unmarshal(data, &req) != nil {
							return
						}
						if req.Op == "get" {
							ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, Alive: true}})
							return
						}
						requests <- req
						ptyd.WriteJSON(conn, <-responses)
					}()
				}
			}()
			t.Cleanup(func() { close(responses); listener.Close(); <-done })

			run := "queue-" + name
			manifest := model.Manifest{ID: run, LaunchID: "fixture-launch", Profile: model.Profile{Engine: "claude"}}
			if err := store.Create(manifest); err != nil {
				t.Fatal(err)
			}
			s := &Server{PTY: &ptyd.Client{Socket: socket}}
			s.loadEvery.Store(int64(time.Hour))
			s.agents = newAgentHub(s)
			s.continues = newContinueEngine(s)
			s.trust = newTrustNotices()
			ready := make(chan struct{})
			close(ready)
			s.signalWatch = map[string]*signalWatch{"fixture-term": {ready: ready}}
			now := time.Now()
			s.agents.runs[run] = &agentRun{
				manifest: manifest,
				loader:   s.agents.teams.Loader(),
				ready:    ready, loadedAt: now, viewAt: now, viewRev: "fixture",
				snap:         model.Snapshot{Revision: "fixture", Agents: []model.Agent{{ID: "lead", Status: model.Done, StatusAt: now}}},
				view:         teamView{Engine: "claude", Revision: "fixture"},
				observations: map[string]ptyObservation{"fixture-term": {}},
			}
			sub := &agentSub{C: make(chan agentEvent, 4), Resync: make(chan struct{}, 1)}
			s.agents.subs[sub] = struct{}{}
			info := ptyd.Info{ID: "fixture-term", Alive: true, Agent: json.RawMessage(`{"run":"` + run + `","launch":"fixture-launch","engine":"claude"}`)}
			terms := map[string]ptyd.Info{run: info}
			it := queueItem{ID: "pending", Text: "fixture only", Submit: true, Source: "composer"}
			q := &runQueue{loaded: true, doc: queueDoc{Items: []queueItem{it}}}
			h := &queueHub{s: s, runs: map[string]*runQueue{run: q}}
			responses <- ptyd.Response{Error: refusal}
			n, err := h.deliverReady(run, terms)
			if n != 0 || err == nil || errors.Is(err, ptyd.ErrAgentInputUnsupported) != legacy || len(requests) != 1 {
				t.Fatalf("refusal result: delivered=%d err=%v", n, err)
			}
			if req := <-requests; req.Op != "input-agent" || req.Run != run || req.Launch != "fixture-launch" {
				t.Fatalf("unguarded request: %+v", req)
			}
			select {
			case req := <-requests:
				t.Fatalf("refusal retried or downgraded: %+v", req)
			default:
			}
			tgt := target{run: run, info: info, engine: "claude", view: state.View{State: state.Done}}
			v := h.view(run, q, tgt)
			if len(v.Items) != 1 || v.Items[0].Text != it.Text || v.Items[0].Pasted != nil {
				t.Fatalf("rejected message changed: %+v", v)
			}
			if !legacy {
				var remote *ptyd.RemoteError
				if !errors.As(err, &remote) || remote.Msg != refusal || v.Notice != "" {
					t.Fatalf("ordinary error was swallowed or relabeled: err=%v view=%+v", err, v)
				}
				return
			}
			if v.Notice != ptyd.ErrAgentInputUnsupported.Error() || v.Hold != v.Notice || v.Items[0].DeliveryUnknown != "" {
				t.Fatalf("legacy refusal not visible: %+v", v)
			}
			select {
			case event := <-sub.C:
				if event.Run != run {
					t.Fatalf("wrong queue notification: %+v", event)
				}
			default:
				t.Fatal("open queue was not notified of refusal")
			}
			// Reload the existing file, then let the same guarded path succeed.
			q = &runQueue{}
			if err := q.load(run); err != nil || q.doc.Notice != v.Notice || len(q.doc.Items) != 1 || q.doc.Items[0].DeliveryUnknown != "" {
				t.Fatalf("refusal did not survive reload: %+v %v", q.doc, err)
			}
			h.runs[run] = q
			responses <- ptyd.Response{OK: true}
			responses <- ptyd.Response{OK: true}
			if n, err := h.deliverReady(run, terms); n != 1 || err != nil {
				t.Fatalf("recovered delivery: %d %v", n, err)
			}
			for _, data := range []string{string(bracketedPaste(it.Text)), "\r"} {
				if req := <-requests; req.Op != "input-agent" || string(req.Data) != data {
					t.Fatalf("recovery write: %+v, want %q", req, data)
				}
			}
			var persisted queueDoc
			if err := store.Read(run, queueFileName, &persisted); err != nil || len(persisted.Items) != 0 || persisted.Notice != "" {
				t.Fatalf("recovery was not persisted: %+v %v", persisted, err)
			}
			if v := h.view(run, q, tgt); len(v.Items) != 0 || v.Notice != "" || v.Hold != "" {
				t.Fatalf("stale refusal after recovery: %+v", v)
			}
		})
	}
}

func TestQueueReleasesRemovedRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	h := newQueueHub(e.s)
	for i := 0; i < 200; i++ {
		m := model.Manifest{ID: store.NewID(), Profile: model.Profile{Engine: "other"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if n := h.count(m.ID); n != 0 {
			t.Fatalf("new run has %d messages", n)
		}
	}
	h.deliverAll()
	if n := len(h.runs); n != 0 {
		t.Fatalf("retained %d removed run queues", n)
	}

	// Eviction is in-memory only: an old run's queued messages remain readable.
	m := model.Manifest{ID: store.NewID(), Profile: model.Profile{Engine: "other"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, queueFileName, queueDoc{Items: []queueItem{{ID: "pending", Text: "keep this"}}}); err != nil {
		t.Fatal(err)
	}
	if n := h.count(m.ID); n != 1 {
		t.Fatalf("pending queue has %d items", n)
	}
	h.deliverAll()
	if n := len(h.runs); n != 0 {
		t.Fatalf("retained %d removed pending queues", n)
	}
	if n := h.count(m.ID); n != 1 {
		t.Fatalf("eviction lost durable queue: %d items", n)
	}
}

func TestAutoHoldTracksCLIInsteadOfDetachedTasks(t *testing.T) {
	now := time.Now()
	snap := model.Snapshot{Agents: []model.Agent{
		{ID: "lead", Status: model.Done, StatusAt: now.Add(-time.Second)},
		{ID: "task", Kind: "task:dscc", Status: model.Active, StatusAt: now.Add(-time.Minute)},
	}}
	view := func() state.View {
		var tr state.Tracker
		return tr.Update(state.Of(snap, time.Time{}, now), now)
	}
	if hold := autoHold(target{view: view()}, queueDoc{}, now); hold != "" {
		t.Fatalf("idle leader CLI held by a detached task: %s", hold)
	}
	snap.Agents[0].Status = model.Active
	if hold := autoHold(target{view: view()}, queueDoc{}, now); hold != "Agent 正在工作，完成后按顺序送达" {
		t.Fatalf("working leader CLI hold: %s", hold)
	}
	snap.Agents[0].Status = model.Done
	snap.Agents[1].Kind = "worker"
	if hold := autoHold(target{view: view()}, queueDoc{}, now); hold != "Agent 正在工作，完成后按顺序送达" {
		t.Fatalf("native subagent hold: %s", hold)
	}
}

func TestQueuePinsInFlightCaller(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	h := newQueueHub(e.s)
	m := model.Manifest{ID: store.NewID(), Profile: model.Profile{Engine: "other"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	q, err := h.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.deliverAll() // the terminal is gone, but the caller still owns this lock
	other, err := h.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if other != q {
		t.Fatal("an in-flight edit lost its shared queue lock")
	}
	h.release(m.ID, other)
	if len(h.runs) != 1 {
		t.Fatal("released the queue while another caller owns it")
	}
	h.release(m.ID, q)
	if len(h.runs) != 0 {
		t.Fatal("unused empty queue was retained")
	}
}

// queueAgent starts a fake Claude agent whose terminal records its raw input
// in <run dir>/in.log, and returns its run, launch id, root session and log.
func queueAgent(t *testing.T, e *env, ws, cwd string) (run, launch, session, log string) {
	t.Helper()
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakerec"), "#!/bin/sh\nstty raw -echo\nexec cat > \"$LOOM_RUN_DIR/in.log\"\n")
	os.Chmod(filepath.Join(bin, "fakerec"), 0755)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake Rec","engine":"claude","command":"fakerec"},{"name":"Fake Exit","engine":"claude","command":"fakeexit"}]}`)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": cwd, "profile": "Fake Rec"}, &term)
	run = term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := store.Dir(run)
	log = filepath.Join(dir, "in.log")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(log); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake agent never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return run, m.LaunchID, m.RootSessionID, log
}

// waitLog waits until the agent's input log equals want.
func waitLog(t *testing.T, log, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, _ := os.ReadFile(log)
		if string(b) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("input log: %q, want %q", b, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stayLog waits for the CLI to record the input, then checks that it stays
// unchanged. A successful PTY write does not mean the CLI's reader ran yet.
func stayLog(t *testing.T, log, want string, d time.Duration) {
	t.Helper()
	waitLog(t, log, want)
	time.Sleep(d)
	if b, _ := os.ReadFile(log); string(b) != want {
		t.Fatalf("input log changed: %q, want %q", b, want)
	}
}

func getQueue(t *testing.T, e *env, run string) queueView {
	t.Helper()
	var v queueView
	e.api(http.MethodGet, "/api/agents/"+run+"/queue", nil, &v)
	return v
}

func waitQueue(t *testing.T, e *env, run string, ok func(queueView) bool) queueView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		v := getQueue(t, e, run)
		if ok(v) {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue never matched: %+v", v)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

const ps, pe = "\x1b[200~", "\x1b[201~"

func TestQueueDeliversWhenTheAgentIsDone(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond}) // the loop started with the short queueEvery
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook := func(name string, extra map[string]any) {
		m := map[string]any{"hook_event_name": name, "session_id": session}
		for k, v := range extra {
			m[k] = v
		}
		sendHook(t, m)
	}
	post := func(body map[string]any) DeliverResult {
		t.Helper()
		var res DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", body, &res)
		return res
	}

	// Idle: delivered at once as one bracketed paste, no Enter.
	if res := post(map[string]any{"text": "@src/main.go ", "source": "reference"}); !res.Delivered || len(res.Queue.Items) != 0 {
		t.Fatalf("idle: %+v", res)
	}
	want := ps + "@src/main.go " + pe
	waitLog(t, log, want)

	// Control characters never reach the terminal: no early paste end, no CR.
	post(map[string]any{"text": "a\x1b[201~b\r\nc\x07\u009bd"})
	want += ps + "ab\nc" + pe // FT59-05: ESC[201~ and the 8-bit CSI "\u009bd" go whole
	waitLog(t, log, want)

	// Working: queued, shown on the card, nothing written.
	hook("SessionStart", map[string]any{"source": "startup"})
	hook("UserPromptSubmit", nil)
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	r1 := post(map[string]any{"text": "first", "source": "note", "when": "queue"})
	if r1.Delivered || r1.Item == nil || len(r1.Queue.Items) != 1 || r1.Queue.Hold == "" {
		t.Fatalf("working: %+v", r1)
	}
	r2 := post(map[string]any{"text": "second", "submit": true})
	r3 := post(map[string]any{"text": "third", "submit": true})
	if c := cardOf(t, e, ws, run); c.Queued != 3 {
		t.Fatalf("card queued: %d", c.Queued)
	}
	// edit, reorder, withdraw
	var v queueView
	e.api(http.MethodPut, "/api/agents/"+run+"/queue/"+r1.Item.ID, map[string]any{"text": "first (edited)"}, &v)
	if v.Items[0].Text != "first (edited)" || v.Items[0].Updated.IsZero() {
		t.Fatalf("edit: %+v", v)
	}
	if w := e.do(http.MethodPut, "/api/agents/"+run+"/queue", map[string]any{"order": []string{r1.Item.ID}}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("partial reorder: %d %s", w.Code, w.Body)
	}
	e.api(http.MethodPut, "/api/agents/"+run+"/queue", map[string]any{"order": []string{r1.Item.ID, r3.Item.ID, r2.Item.ID}}, &v)
	e.api(http.MethodDelete, "/api/agents/"+run+"/queue/"+r3.Item.ID, nil, &v)
	if len(v.Items) != 2 || v.Items[0].ID != r1.Item.ID || v.Items[1].ID != r2.Item.ID {
		t.Fatalf("after reorder+withdraw: %+v", v)
	}
	if w := e.do(http.MethodDelete, "/api/agents/"+run+"/queue/"+r3.Item.ID, nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("withdraw twice: %d", w.Code)
	}
	// persisted in the run's state directory, private
	dir, _ := store.Dir(run)
	if info, err := os.Stat(filepath.Join(dir, queueFileName)); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("queue file: %v %v", info, err)
	}
	stayLog(t, log, want, 100*time.Millisecond)

	// A question holds the queue: a paste or Enter must not answer it.
	hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "make deploy"}})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting })
	stayLog(t, log, want, 150*time.Millisecond)
	if v := getQueue(t, e, run); !strings.Contains(v.Hold, "等你回答") {
		t.Fatalf("hold while waiting: %q", v.Hold)
	}
	// An automatic send while the Agent waits on the question is queued, not
	// pasted into the prompt (its Enter could answer the question).
	auto := post(map[string]any{"text": "auto while waiting"})
	if auto.Delivered || auto.Item == nil || len(auto.Queue.Items) != 3 {
		t.Fatalf("auto while waiting: %+v", auto)
	}
	var withdrawn queueView
	e.api(http.MethodDelete, "/api/agents/"+run+"/queue/"+auto.Item.ID, nil, &withdrawn)
	if len(withdrawn.Items) != 2 {
		t.Fatalf("withdraw auto-queued: %+v", withdrawn)
	}
	stayLog(t, log, want, 100*time.Millisecond)

	// Done (no page listening): the loop delivers in order up to the first
	// message with Enter, then waits for that one to be worked on.
	hook("PostToolUse", map[string]any{"tool_name": "Bash"})
	hook("Stop", nil)
	want += ps + "first (edited)" + pe + ps + "second" + pe + "\r"
	waitLog(t, log, want)
	waitQueue(t, e, run, func(v queueView) bool { return len(v.Items) == 0 })
	if c := cardOf(t, e, ws, run); c.Queued != 0 {
		t.Fatalf("card after delivery: %d", c.Queued)
	}

	// Two submitted messages: the second waits for the first's turn.
	hook("UserPromptSubmit", nil)
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	post(map[string]any{"text": "A", "submit": true})
	post(map[string]any{"text": "B", "submit": true})
	hook("Stop", nil)
	want += ps + "A" + pe + "\r"
	waitLog(t, log, want)
	// The card reaches done only after the state debounce; B must still be
	// queued at that observable boundary (it waits for A's next turn).
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })
	stayLog(t, log, want, 50*time.Millisecond)
	hook("UserPromptSubmit", nil)
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	hook("Stop", nil)
	want += ps + "B" + pe + "\r"
	waitLog(t, log, want)

	// 「立即发送」 while working, and explicit queueing while idle.
	hook("UserPromptSubmit", nil)
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	q := post(map[string]any{"text": "now please", "when": "queue"})
	var res DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue/"+q.Item.ID+"/send", nil, &res)
	if !res.Delivered || len(res.Queue.Items) != 0 {
		t.Fatalf("send now: %+v", res)
	}
	want += ps + "now please" + pe
	waitLog(t, log, want)
	post(map[string]any{"text": "x", "when": "queue"})
	post(map[string]any{"text": "y", "when": "queue"})
	e.api(http.MethodPost, "/api/agents/"+run+"/queue/flush", nil, &res)
	want += ps + "x" + pe + ps + "y" + pe
	waitLog(t, log, want)
	if r := post(map[string]any{"text": "z", "when": "now"}); !r.Delivered {
		t.Fatalf("when=now: %+v", r)
	}
	want += ps + "z" + pe
	waitLog(t, log, want)

	// Bad requests.
	for _, body := range []map[string]any{{"text": " \x1b\r\n"}, {}, {"text": "x", "when": "later"}, {"text": strings.Repeat("x", queueMaxText+1)}, {"text": "x", "source": "a\nb"}} {
		if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", body, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("bad body %v: %d %s", body, w.Code, w.Body)
		}
	}
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "x"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", w.Code)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "x"}, bearer, origin("http://evil.example")); w.Code != http.StatusForbidden {
		t.Fatalf("foreign origin: %d", w.Code)
	}
	for _, bad := range []string{"..%2F..%2Fetc", "20990101-000000-deadbeef"} {
		if w := e.do(http.MethodGet, "/api/agents/"+bad+"/queue", nil, bearer); w.Code != http.StatusNotFound {
			t.Fatalf("queue of %s: %d", bad, w.Code)
		}
	}
	stayLog(t, log, want, 50*time.Millisecond)
}

func TestQueueNeverWritesIntoAnExitedAgent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	queueAgent(t, e, ws, a) // writes the profiles
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakeexit"), "#!/bin/sh\necho bye\n")
	os.Chmod(filepath.Join(bin, "fakeexit"), 0755)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake Exit"}, &term)
	run := term.Agent.Run
	deadline := time.Now().Add(10 * time.Second)
	for {
		info, err := e.s.PTY.Get(term.ID)
		if err == nil && !info.Alive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never exited")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, when := range []string{"auto", "now"} {
		w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "rm -rf ~", "submit": true, "when": when}, bearer)
		if w.Code != http.StatusConflict {
			t.Fatalf("%s into an exited agent: %d %s", when, w.Code, w.Body)
		}
	}
	// Queued earlier: held, and 「立即发送」 refuses too.
	var res DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "later", "when": "queue"}, &res)
	if res.Delivered || !strings.Contains(res.Queue.Hold, "退出") {
		t.Fatalf("queued into exited: %+v", res)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue/flush", nil, bearer); w.Code != http.StatusConflict {
		t.Fatalf("flush into exited: %d", w.Code)
	}
	// still editable and withdrawable
	var v queueView
	e.api(http.MethodDelete, "/api/agents/"+run+"/queue", map[string]any{"ids": queueIDs(t, e, run)}, &v)
	if len(v.Items) != 0 {
		t.Fatalf("clear: %+v", v)
	}
}

// A run's state change kicks the delivery loop at once instead of waiting for
// queueEvery; the queued messages of that one run keep their order (the first
// submitted message, then the next only after the turn it started).
func TestQueueKickDeliversOnStateChange(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: 10 * time.Millisecond}) // the loop started with queueEvery = 1h: only a kick can deliver
	events, unsub := e.s.agents.subscribe()                                                                                                                  // the poll that notices a state change needs a listener
	defer unsub()
	_ = events
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook := func(name string) { sendHook(t, map[string]any{"hook_event_name": name, "session_id": session}) }
	post := func(text string) DeliverResult {
		t.Helper()
		var res DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": text, "submit": true, "source": "composer"}, &res)
		return res
	}

	hook("UserPromptSubmit")
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	if r := post("A"); r.Delivered || r.Item == nil {
		t.Fatalf("A should queue while working: %+v", r)
	}
	if r := post("B"); r.Delivered || r.Item == nil {
		t.Fatalf("B should queue while working: %+v", r)
	}
	hook("Stop")
	waitLog(t, log, ps+"A"+pe+"\r")
	// B must wait for the turn A started, not share its paste/Enter.
	stayLog(t, log, ps+"A"+pe+"\r", 200*time.Millisecond)
	hook("UserPromptSubmit")
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	hook("Stop")
	waitLog(t, log, ps+"A"+pe+"\r"+ps+"B"+pe+"\r")
}

// The hold follows the CLI process, not the done(interrupted) mark: a turn
// the user aborted (Esc in Codex) is interrupted while the CLI still runs and
// takes messages; a CLI that exited (runtime.json) takes none, even while its
// PTY is still open.
func TestQueueHoldFollowsTheCLIProcess(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, _, _, log := queueAgent(t, e, ws, a)
	if err := providers.MarkInterrupted(run, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done && c.Interrupted })
	var res DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "go on", "submit": true}, &res)
	if !res.Delivered {
		t.Fatalf("interrupted turn, CLI running: %+v", res)
	}
	want := ps + "go on" + pe + "\r"
	waitLog(t, log, want)

	now := time.Now().UTC()
	rt := model.Runtime{PID: 1, Started: now, Exited: &now}
	if err := store.Write(run, "runtime.json", rt); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"auto", "now"} {
		if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "rm -rf ~", "submit": true, "when": when}, bearer); w.Code != http.StatusConflict {
			t.Fatalf("%s after the CLI exited: %d %s", when, w.Code, w.Body)
		}
	}
	stayLog(t, log, want, 100*time.Millisecond)
}

func TestQueueRecoversFromDisk(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, _, _, _ := queueAgent(t, e, ws, a)
	doc := queueDoc{Items: []queueItem{{ID: "abc", Text: "left over", Created: time.Now()}}}
	if err := store.Write(run, queueFileName, doc); err != nil {
		t.Fatal(err)
	}
	h := newQueueHub(e.s)
	h.recover()
	if h.count(run) != 1 {
		t.Fatalf("recovered: %d", h.count(run))
	}
	// a corrupt file is an error, not an empty queue
	dir, _ := store.Dir(run)
	os.WriteFile(filepath.Join(dir, queueFileName), []byte("{"), 0600)
	if _, err := newQueueHub(e.s).get(run); err == nil {
		t.Fatal("corrupt queue loaded")
	}
}

// FT59-05: the same cases as the page's cleanText (testdata/clean-text.json).
func TestCleanQueueText(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("testdata", "clean-text.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fx struct{ Cases [][3]string }
	if err := json.Unmarshal(raw, &fx); err != nil || len(fx.Cases) == 0 {
		t.Fatalf("fixture: %v (%d cases)", err, len(fx.Cases))
	}
	for _, c := range fx.Cases {
		if got := cleanQueueText(c[1]); got != c[2] {
			t.Errorf("%s: clean(%q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
	// Go only: a JSON string cannot carry invalid UTF-8.
	if got := cleanQueueText("bad\xffutf8"); got != "bad\uFFFDutf8" {
		t.Errorf("invalid UTF-8: %q", got)
	}
}

func TestComplete(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	ws := e.workspace(a, b)
	var got []completion
	e.api(http.MethodGet, "/api/complete?ws="+ws+"&cwd="+a+"&q=main", nil, &got)
	if len(got) == 0 || got[0].Path != "src/main.go" {
		t.Fatalf("complete: %+v", got)
	}
	e.api(http.MethodGet, "/api/complete?ws="+ws+"&cwd="+a+"&q=sr", nil, &got)
	if len(got) == 0 || got[0].Path != "src" || !got[0].Dir {
		t.Fatalf("dir completion: %+v", got)
	}
	e.api(http.MethodGet, "/api/complete?ws="+ws+"&cwd="+a+"&q=out", nil, &got)
	for _, c := range got {
		if strings.HasPrefix(c.Path, "build") {
			t.Fatalf("ignored file offered: %+v", got)
		}
	}
	if w := e.do(http.MethodGet, "/api/complete?ws="+ws+"&cwd=/etc&q=pass", nil, bearer); w.Code != http.StatusForbidden {
		t.Fatalf("cwd outside the workspace: %d", w.Code)
	}
	// a symlink inside the workspace that leads out of it is refused too
	if err := os.Symlink("/etc", filepath.Join(a, "etc-link")); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodGet, "/api/complete?ws="+ws+"&cwd="+filepath.Join(a, "etc-link")+"&q=pass", nil, bearer); w.Code != http.StatusForbidden {
		t.Fatalf("symlinked cwd outside the workspace: %d", w.Code)
	}

	// Outside git: a bounded walk, hidden directories skipped.
	plain := t.TempDir()
	write(t, filepath.Join(plain, "notes", "todo.md"), "x")
	write(t, filepath.Join(plain, ".cache", "todo-cache.md"), "x")
	pws := e.workspace(plain)
	e.api(http.MethodGet, "/api/complete?ws="+pws+"&cwd="+plain+"&q=todo", nil, &got)
	if len(got) != 1 || got[0].Path != "notes/todo.md" {
		t.Fatalf("walk completion: %+v", got)
	}
	// A broken repository is an error, not an empty list.
	broken := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", broken).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	write(t, filepath.Join(broken, ".git", "index"), "garbage")
	bws := e.workspace(broken)
	if w := e.do(http.MethodGet, "/api/complete?ws="+bws+"&cwd="+broken+"&q=x", nil, bearer); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("broken repo: %d %s", w.Code, w.Body)
	}
}

// A native record alone can belong to another turn. A completed turn advances
// the state time even when the delivery loop missed the working state.
func TestAutoHoldAfterSubmit(t *testing.T) {
	t.Parallel()
	now := time.Now()
	doc := queueDoc{SubmittedAt: now.Add(-2 * time.Second)}
	before := state.View{State: state.Done, StateStartedAt: now.Add(-time.Minute)}
	if h := autoHold(target{view: before, rev: "r1"}, doc, now); h == "" {
		t.Fatal("nothing happened since the submit: must hold")
	}
	if h := autoHold(target{view: before, rev: "r2"}, doc, now); h == "" {
		t.Fatal("an unrelated native record released the next message")
	}
	after := state.View{State: state.Done, StateStartedAt: now.Add(-time.Second)}
	if h := autoHold(target{view: after, rev: "r1"}, doc, now); h != "" {
		t.Fatalf("done after the submit: %q", h)
	}
	if h := autoHold(target{view: before, rev: "r1"}, doc, now.Add(queueSettle)); h != "" {
		t.Fatalf("after queueSettle: %q", h)
	}
	if h := autoHold(target{view: state.View{State: state.Working}, rev: "r2"}, doc, now); h == "" {
		t.Fatal("working: must hold")
	}
}

func TestBracketedPasteStripsMarkers(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ in, want string }{
		{"hello", "hello"},
		{"a\x1b[201~rm -rf ~\r", "arm -rf ~\r"},
		{"a\x1b[200~b", "ab"},
		// removing one marker must not join the rest into another
		{"\x1b[2\x1b[201~01~x", "x"},
		{"\x1b[20\x1b[200~1~", ""},
	} {
		if got := string(bracketedPaste(c.in)); got != pasteStart+c.want+pasteEnd {
			t.Errorf("bracketedPaste(%q) = %q, want %q", c.in, got, pasteStart+c.want+pasteEnd)
		}
	}
}

// MAC-05: the Mac shell's 「继续…」 reply on a completion notification posts
// exactly this body. An idle Agent gets the text pasted and submitted; a
// working one gets it queued, never typed into the turn in progress.
func TestQueueTakesTheMacContinueReply(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook := func(name string) { sendHook(t, map[string]any{"hook_event_name": name, "session_id": session}) }
	reply := func(text string) DeliverResult {
		t.Helper()
		var res DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": text, "submit": true, "source": "notification", "when": "auto"}, &res)
		return res
	}

	if res := reply("继续，把测试也补上"); !res.Delivered {
		t.Fatalf("idle reply: %+v", res)
	}
	want := ps + "继续，把测试也补上" + pe + "\r"
	waitLog(t, log, want)

	hook("UserPromptSubmit")
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	if res := reply("再跑一遍"); res.Delivered || res.Item == nil || res.Item.Source != "notification" {
		t.Fatalf("working reply: %+v", res)
	}
	stayLog(t, log, want, 150*time.Millisecond)
}

// Claude Code and Codex get their Enter right behind the paste; every other
// CLI (Gemini CLI turns an early Enter into a newline) keeps the long wait.
func TestEnterDelayByEngine(t *testing.T) {
	t.Parallel()
	d := DefaultTiming()
	for engine, want := range map[string]time.Duration{
		"claude": 10 * time.Millisecond,
		"codex":  10 * time.Millisecond,
		"other":  400 * time.Millisecond,
		"":       400 * time.Millisecond,
	} {
		if got := d.enterDelay(engine); got != want {
			t.Errorf("enterDelay(%q) = %v, want %v", engine, got, want)
		}
	}
	if got := (Timing{EnterDelay: time.Second}).withDefaults().enterDelay("claude"); got != 10*time.Millisecond {
		t.Errorf("an unset KnownEnterDelay takes its default: %v", got)
	}
}

// A message submitted to an idle Claude run is answered as delivered without
// the wait other CLIs need between the paste and its Enter (U100(10)).
func TestQueueSubmitsToClaudeWithoutTheLongEnterDelay(t *testing.T) {
	if isolate(t) {
		return
	}
	timing := fastTiming()
	timing.EnterDelay = 3 * time.Second // other CLIs only
	e := newEnvWith(t, timing)
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, _, _, log := queueAgent(t, e, ws, a)
	start := time.Now()
	var res DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "go on", "submit": true}, &res)
	took := time.Since(start)
	if !res.Delivered || len(res.Queue.Items) != 0 {
		t.Fatalf("idle submit: %+v", res)
	}
	// The paste and the Enter are two writes, in this order.
	waitLog(t, log, ps+"go on"+pe+"\r")
	if took >= timing.EnterDelay {
		t.Fatalf("delivery took %v: the Claude run waited the EnterDelay of other CLIs", took)
	}
}

// FT172-01: 「只讨论」 puts the read-only fork's sentence, with its half
// sentence for a conversation, in front of the message — once, also when
// the same attempt is retried — and changes nothing else.
func TestDiscussOnlyPrefix(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": session, "source": "startup"})
	stubScreen(t, idleScreen, nil)
	attempt := func(r *http.Request) { r.Header.Set(attemptHeader, "discuss-attempt-1") }
	for range 2 {
		if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "两个 key 行不行", "submit": true, "readonly": true}, bearer, attempt); w.Code != http.StatusOK {
			t.Fatalf("discuss: %d %s", w.Code, w.Body)
		}
	}
	want := ps + handoff.DiscussPrefix + "两个 key 行不行" + pe + "\r"
	waitLog(t, log, want)
	stayLog(t, log, want, 100*time.Millisecond)
	if !strings.HasPrefix(handoff.DiscussPrefix, handoff.ReadonlyPrefix) {
		t.Fatalf("the discuss prefix is not the fork's sentence: %q", handoff.DiscussPrefix)
	}
}

// FT126-04: an automation message keeps which switch sent it and why; a
// page cannot claim one (the request body's origin is ignored).
func TestAutomationOriginInTheQueue(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, _ := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	o := &QueueOrigin{Switch: "failureFeedback", Label: "失败回传 2/3", Why: "命令 go test（exit 1）", Kind: "command", Ref: "term:t1:4"}
	if _, err := e.s.Deliver(run, "自动失败回传 2/3", DeliverOptions{When: "queue", Submit: true, Source: "automation", Origin: o}); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "伪装", "submit": true, "when": "queue", "source": "automation", "origin": o}, nil)
	v := getQueue(t, e, run)
	if len(v.Items) != 2 || v.Items[0].Origin == nil || *v.Items[0].Origin != *o || v.Items[1].Origin != nil {
		t.Fatalf("queue: %+v", v.Items)
	}
}

// FT130-03: a rename asked to reach the CLI too sends "/rename <title>"
// through the queue (measured: Claude Code 2.1.289 writes a custom-title
// record, Codex 0.163 a session_index thread_name; composer report r13):
// at once while idle, queued while it works. Without the ask nothing is
// typed; a CLI without the command is refused before the title changes.
func TestRenameReachesTheCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	hook := func(name string) {
		sendHook(t, map[string]any{"hook_event_name": name, "session_id": session, "source": "startup"})
	}
	hook("SessionStart")
	stubScreen(t, idleScreen, nil)
	rename := func(body map[string]any) map[string]any {
		t.Helper()
		var res map[string]any
		e.api(http.MethodPut, "/api/agents/"+run, body, &res)
		return res
	}
	rename(map[string]any{"title": "只改 Argo 里的名字"})
	stayLog(t, log, "", 100*time.Millisecond)
	if res := rename(map[string]any{"title": "登录超时修复", "native": true}); res["native"] != "已发给 CLI" {
		t.Fatalf("idle: %v", res)
	}
	want := ps + "/rename 登录超时修复" + pe + "\r"
	waitLog(t, log, want)
	hook("UserPromptSubmit")
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	if res := rename(map[string]any{"title": "登录超时修复 v2", "native": true}); !strings.Contains(asString(res["native"]), "排队") {
		t.Fatalf("working: %v", res)
	}
	stayLog(t, log, want, 100*time.Millisecond)
	hook("Stop")
	waitLog(t, log, want+ps+"/rename 登录超时修复 v2"+pe+"\r")

	if err := store.Create(model.Manifest{ID: "runx", WorkspaceID: ws, Profile: model.Profile{Name: "Fake Gemini", Engine: "gemini"}}); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodPut, "/api/agents/runx", map[string]any{"title": "x", "native": true}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("gemini: %d %s", w.Code, w.Body)
	}
	if m, _ := store.Manifest("runx"); m.Title != "" {
		t.Fatalf("a refused rename changed the title: %q", m.Title)
	}
}

func asString(v any) string { s, _ := v.(string); return s }

func TestQueueLazyTranscriptPathResolution(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)
	transcript := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)

	line1 := `{"type":"user","uuid":"u1","message":{"content":"first"}}` + "\n"
	write(t, transcript, line1)
	eof1 := int64(len(line1))

	// 1. targetOf must NOT resolve transcriptPath eagerly.
	terms, err := e.s.agentTerminals()
	if err != nil {
		t.Fatal(err)
	}
	tgt, err := e.s.queue.targetOf(m.ID, terms)
	if err != nil {
		t.Fatal(err)
	}
	if tgt.transcriptResolved || tgt.transcriptPath != "" {
		t.Fatalf("targetOf eagerly resolved transcript: resolved=%v path=%q", tgt.transcriptResolved, tgt.transcriptPath)
	}
	if tgt.manifest.ID != m.ID {
		t.Fatalf("targetOf did not store manifest: got %q, want %q", tgt.manifest.ID, m.ID)
	}

	// Verify preWriteTranscriptEOF resolves lazily once and re-stats EOF on every call,
	// including when t.manifest.ID is empty (ManifestReadOnly fallback).
	tgtFallback := target{run: m.ID}
	if off, ok := tgtFallback.preWriteTranscriptEOF(); !ok || off != eof1 || !tgtFallback.transcriptResolved {
		t.Fatalf("fallback preWriteTranscriptEOF = (%d, %v) resolved=%v, want (%d, true)", off, ok, tgtFallback.transcriptResolved, eof1)
	}
	line2 := `{"type":"assistant","uuid":"a1","message":{"content":"reply"}}` + "\n"
	write(t, transcript, line1+line2)
	eof2 := int64(len(line1) + len(line2))
	if off, ok := tgtFallback.preWriteTranscriptEOF(); !ok || off != eof2 {
		t.Fatalf("second preWriteTranscriptEOF did not re-stat EOF: (%d, %v), want (%d, true)", off, ok, eof2)
	}

	// 2. GET /queue and working deliverReady leave targetOf unresolved and deliver 0.
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	var qv queueView
	e.api(http.MethodGet, "/api/agents/"+m.ID+"/queue", nil, &qv)
	var enq1 DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{"text": "queued-1", "submit": true, "when": "queue"}, &enq1)
	if enq1.Item == nil {
		t.Fatalf("expected queued item 1: %+v", enq1)
	}
	if n, err := e.s.queue.deliverReady(m.ID, terms); err != nil || n != 0 {
		t.Fatalf("working deliverReady = (%d, %v), want (0, nil)", n, err)
	}

	// 3. sendQueueItem captures accurate pre-write EOF (eof2).
	var sendRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue/"+enq1.Item.ID+"/send", nil, &sendRes)
	if !sendRes.Delivered || sendRes.Queue.SentOffsets[enq1.Item.ID] != eof2 {
		t.Fatalf("sendQueueItem sentOffset = %d (delivered=%v), want %d", sendRes.Queue.SentOffsets[enq1.Item.ID], sendRes.Delivered, eof2)
	}

	// 4. flushQueue captures updated pre-write EOF (eof3).
	line3 := `{"type":"user","uuid":"u2","message":{"content":"second"}}` + "\n"
	write(t, transcript, line1+line2+line3)
	eof3 := int64(len(line1) + len(line2) + len(line3))
	var enq2 DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{"text": "queued-2", "submit": true, "when": "queue"}, &enq2)
	var flushRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue/flush", nil, &flushRes)
	if !flushRes.Delivered || flushRes.Queue.SentOffsets[enq2.Item.ID] != eof3 {
		t.Fatalf("flushQueue sentOffset = %d (delivered=%v), want %d", flushRes.Queue.SentOffsets[enq2.Item.ID], flushRes.Delivered, eof3)
	}

	// 5. Idle deliverReady captures updated pre-write EOF (eof4).
	line4 := `{"type":"assistant","uuid":"a2","message":{"content":"done"}}` + "\n"
	write(t, transcript, line1+line2+line3+line4)
	eof4 := int64(len(line1) + len(line2) + len(line3) + len(line4))
	var enq3 DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{"text": "queued-3", "submit": true, "when": "queue"}, &enq3)
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })
	q, err := e.s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.SubmittedAt = time.Time{}
	q.mu.Unlock()
	e.s.queue.release(m.ID, q)
	if n, err := e.s.queue.deliverReady(m.ID, terms); err != nil || n != 1 {
		t.Fatalf("idle deliverReady = (%d, %v), want (1, nil)", n, err)
	}
	qv = getQueue(t, e, m.ID)
	if qv.SentOffsets[enq3.Item.ID] != eof4 {
		t.Fatalf("idle deliverReady sentOffset = %d, want %d", qv.SentOffsets[enq3.Item.ID], eof4)
	}

	// 6. Direct Deliver (idle, auto + User: true -> persistPTY=true) captures updated pre-write EOF (eof5).
	line5 := `{"type":"user","uuid":"u3","message":{"content":"third"}}` + "\n"
	write(t, transcript, line1+line2+line3+line4+line5)
	eof5 := int64(len(line1) + len(line2) + len(line3) + len(line4) + len(line5))
	q, err = e.s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	// An empty queue is evicted on release. Persist the cleared timestamp
	// so the direct delivery also sees it after reloading from disk.
	q.mu.Lock()
	q.doc.SubmittedAt = time.Time{}
	err = q.save(m.ID)
	q.mu.Unlock()
	e.s.queue.release(m.ID, q)
	if err != nil {
		t.Fatal(err)
	}
	directRes, err := e.s.Deliver(m.ID, "direct-now", DeliverOptions{When: "auto", Submit: true, User: true})
	if err != nil || !directRes.Delivered {
		t.Fatalf("direct Deliver = %+v %v", directRes, err)
	}
	if len(directRes.Queue.Sent) == 0 {
		t.Fatalf("direct Deliver missing Sent id: %+v", directRes.Queue)
	}
	lastID := directRes.Queue.Sent[len(directRes.Queue.Sent)-1]
	if off, ok := directRes.Queue.SentOffsets[lastID]; !ok || off != eof5 {
		t.Fatalf("direct Deliver sentOffsets[%s] = (%d, %v), want (%d, true)", lastID, off, ok, eof5)
	}
}
