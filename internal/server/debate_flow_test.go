package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/handoff"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/debate"
	"loom/internal/ptyd"
	"loom/internal/testisolate"
)

// Draft presence comes from live window subscriptions. Either window can hold
// a relay; disconnecting one must not clear the other window's user input.
func TestDebatePageDraftWaitsAcrossWindows(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(nil)
	h := e.s.debates
	a, b := &debateSub{hub: h, sink: discardDebateSink{}}, &debateSub{hub: h, sink: discardDebateSink{}}
	h.mu.Lock()
	h.subs[a], h.subs[b] = true, true
	h.mu.Unlock()
	draft, _ := json.Marshal(map[string]any{"drafts": []string{r.view().Author.Terminal}})
	a.Inbound(draft)
	b.Inbound(draft)
	r.reviewer(reviewRound)
	// The hold shows up once the engine has seen the answer and both drafts;
	// that is a condition to wait for, not an interval to sleep through.
	e.waitDebate(r.ws, r.id, func(v debateView) bool { return strings.Contains(v.Held, "页面输入框") })
	r.af.quiet(0, 250*time.Millisecond)
	a.Close()
	r.af.quiet(0, 150*time.Millisecond)
	b.Inbound(json.RawMessage(`{"drafts":[]}`))
	contains(t, "relay after the remaining page draft cleared", r.af.waitMessage(1), "来自审阅方】", "[F1][阻塞]")
	b.Close()
}

type discardDebateSink struct{}

func (discardDebateSink) Send([]byte) bool   { return true }
func (discardDebateSink) End(string, string) {}

// A page draft protects automatic relay input, including a relay already in
// the queue. It must not block an ordinary message the user chose to queue.
func TestDebatePageDraftHoldsOnlyRelay(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(nil)
	d := r.view()
	r.af.start("用户自己的工作")
	r.reviewer(reviewRound)
	e.waitDebate(r.ws, r.id, func(v debateView) bool {
		return v.Awaiting() != nil && v.Awaiting().To == debate.RoleAuthor && e.s.queue.count(d.Author.Run) == 1
	})
	h := e.s.debates
	sub := &debateSub{hub: h, sink: discardDebateSink{}}
	h.mu.Lock()
	h.subs[sub] = true
	h.mu.Unlock()
	defer sub.Close()
	draft, _ := json.Marshal(map[string]any{"drafts": []string{d.Author.Terminal}})
	sub.Inbound(draft)
	r.af.finish("用户工作已完成")
	r.af.quiet(0, 150*time.Millisecond)
	_, err := e.s.Deliver(d.Author.Run, "用户选择发送的消息", DeliverOptions{Submit: true, When: "queue", Source: "composer", User: true})
	if err != nil {
		t.Fatal(err)
	}
	if msg := r.af.waitMessage(1); msg != "用户选择发送的消息" {
		t.Fatalf("page draft leaked the relay: %q", msg)
	}
	r.af.turn("用户选择发送的消息", "处理完用户消息")
	r.af.quiet(1, 150*time.Millisecond)
	sub.Inbound(json.RawMessage(`{"drafts":[]}`))
	contains(t, "relay after page draft cleared", r.af.waitMessage(2), "来自审阅方】", "[F1][阻塞]")
}

func TestDebateBriefReadyReservesAuthorAndCanStop(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, man, fake := e.managedSide(ws, a)
	fake.turn("实现", "已完成")
	body := map[string]any{"author": map[string]any{"run": man.ID}, "reviewer": "Fake CC", "brief": debateBrief}
	d := e.startDebate(ws, body)
	w := e.do(http.MethodPost, "/api/workspaces/"+ws+"/review-debates", body, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("brief-ready must reserve author: %d %s", w.Code, w.Body)
	}
	e.api(http.MethodPost, e.debatePath(ws, d.ID)+"/stop", map[string]any{}, nil)
	cur := e.debate(ws, d.ID)
	if cur.Status != debate.StatusStopped || cur.Stop.Reason != debate.StopUser || cur.Reviewer.Run != "" {
		t.Fatalf("stopped before confirm: %+v", cur)
	}
	if next := e.startDebate(ws, body); next.ID == d.ID {
		t.Fatal("new review was not created after stop")
	}
}

func TestDebateTokenBaseIndependentOfAnswerLoading(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	sid := "31111111-2222-4333-8444-555555555555"
	f := newDebateFake(t, e.home, a, sid, "")
	f.turnTokens("很长的原有会话", "此前已完成", 100000)
	m := model.Manifest{ID: store.NewID(), WorkspaceID: ws, CWD: a, RootSessionID: sid, NativeHome: filepath.Join(e.home, ".claude"), Profile: model.Profile{Name: "Fake CC", Engine: "claude", Command: "fakecc"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: m.Profile.Name, Engine: m.Profile.Engine})
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: a, Command: []string{"/bin/cat"}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })
	_, release := holdWholeLoad(t, m.ID, 0)
	defer release()
	d := e.startDebate(ws, map[string]any{"author": map[string]any{"run": m.ID}, "reviewer": "Fake CC", "brief": debateBrief, "tokenBudget": 10000})
	if d.Author.BaseTokens < 100000 {
		t.Fatalf("historical usage became a zero base: %+v", d.Author)
	}
	if d.TokensTotal != 0 {
		t.Fatalf("historical tokens counted as debate: %d", d.TokensTotal)
	}
}

func TestDebateOriginalSessionChangeInterrupts(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	e.s.timing.DebateGrace = 80 * time.Millisecond
	r := e.newDebateRun(nil)
	d := r.view()
	// SessionStart(clear) updates this same binding through the native hook.
	sid := "41111111-2222-4333-8444-555555555555"
	if err := store.Write(d.Author.Run, "binding.json", providers.Binding{SessionID: sid}); err != nil {
		t.Fatal(err)
	}
	r.reviewer(reviewRound)
	e.waitDebate(r.ws, r.id, func(v debateView) bool { return v.Status == debate.StatusInterrupted })
	if n := e.s.queue.count(d.Author.Run); n != 0 {
		t.Fatalf("interrupted participant retained %d old relay messages", n)
	}
	r.af.quiet(0, 200*time.Millisecond)
	e.api(http.MethodPost, e.debatePath(r.ws, r.id)+"/stop", map[string]any{}, nil)
	if r.view().Status != debate.StatusStopped {
		t.Fatal("interrupted review cannot be closed")
	}
}

func TestDebateUnmanagedSessionCheckedInsideSubmitLock(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	term, fake := e.handSide(ws, a)
	fake.turn("实现", "完成")
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "done" })
	data, user := string(bracketedPaste("旧会话的中继")), false
	origin := wakeOrigin(t, e, term.ID)
	origin.Session = "prior-session"
	err := e.s.writeTerminalInput(term.ID, terminalInput{Data: &data, User: &user, Submit: true, Guard: true, automatic: true, origin: origin})
	if !errors.Is(err, errWakeOrigin) {
		t.Fatalf("changed session accepted: %v", err)
	}
	fake.quiet(0, 150*time.Millisecond)
}

// A new process can resume the same native session in the same terminal.
// Reading that transcript must not make it the original debate participant.
func TestDebateUnmanagedOriginChangeInterrupts(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, change := range []string{"process-same-session", "native-session", "missing-persisted-origin"} {
		t.Run(change, func(t *testing.T) {
			e := debateEnv(t)
			e.s.timing.DebateGrace = 40 * time.Millisecond
			a, _ := e.repos()
			ws := e.workspace(a)
			term, af := e.handSide(ws, a)
			af.turn("实现", "完成")
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "done" })
			v := e.startDebate(ws, map[string]any{"author": map[string]any{"terminal": term.ID}, "reviewer": "Fake CC", "brief": debateBrief})
			if !v.Author.Origin.Valid() || v.Author.Session != "" {
				t.Fatalf("unmanaged author must persist one complete identity: %+v", v.Author)
			}
			r := &debateRun{t: t, e: e, ws: ws, id: v.ID, af: af, rf: e.confirmDebate(ws, v.ID)}
			r.reviewer(reviewRound)
			d := e.waitDebate(ws, v.ID, func(v debateView) bool {
				return len(af.received()) == 1 && v.Awaiting() != nil && v.Awaiting().To == debate.RoleAuthor
			})
			h := e.s.debates
			unlock := h.lock(v.ID)
			defer func() { unlock() }()
			switch change {
			case "process-same-session":
				process, err := os.FindProcess(d.Author.Origin.PID)
				if err != nil {
					t.Fatal(err)
				}
				if err := process.Kill(); err != nil {
					t.Fatal(err)
				}
				waitNotUnmanaged(t, e, term.ID)
				wakeCommand(t, e, term.ID, "HAND_TRANSCRIPT="+af.transcript+" "+filepath.Join(e.home, "bin", "claude"))
				waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Session.ID == af.sid })
				if current := wakeOrigin(t, e, term.ID); current.PID == d.Author.Origin.PID {
					t.Fatal("fixture failed to replace the process")
				}
			case "native-session":
				// The fake CLI's live descriptor now describes a new conversation.
				write(t, af.transcript, "")
				next := newDebateFake(t, e.home, a, "61111111-2222-4333-8444-555555555555", af.inbox)
				next.transcript = af.transcript
				next.turn("新会话", "新回答")
				waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Session.ID == next.sid })
			case "missing-persisted-origin":
				// Unreleased records from before this integration cannot be rebound.
				var err error
				d.Debate, err = h.store.Update(v.ID, func(x *debate.Debate) error {
					x.Author.Origin = terminalAgentIdentity{}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := h.snap(d.Author); !errors.Is(err, errDebateGone) {
				t.Fatalf("changed origin was read as the original participant: %v", err)
			}
			var gone goneError
			if err := h.collect(context.Background(), d.Debate, *d.Awaiting(), time.Now()); !errors.As(err, &gone) || gone.role != debate.RoleAuthor {
				t.Fatalf("collect must interrupt rather than fold a replacement reply: %v", err)
			}
			// Release once, then let the normal engine reload and interrupt it.
			unlock()
			unlock = func() {}
			e.restartDebates()
			cur := e.waitDebate(ws, v.ID, func(v debateView) bool { return v.Status == debate.StatusInterrupted })
			if len(cur.Disputes) != len(d.Disputes) || !strings.Contains(cur.Notice, "原会话已切换") {
				t.Fatalf("interruption must retain audit: %+v", cur)
			}
			af.quiet(1, 100*time.Millisecond)
		})
	}
}

func TestDebateRequiresOriginalIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, missing := range []string{"native-session", "caller-ancestry"} {
		t.Run(missing, func(t *testing.T) {
			e := debateEnv(t)
			root, _ := e.repos()
			ws := e.workspace(root)
			var term terminalView
			e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
			sid := ""
			if missing == "caller-ancestry" {
				sid = "11111111-2222-4333-8444-555555555555"
			}
			startWakeCLI(t, e, term.ID, root, "claude", sid)
			caller := cliCaller{Terminal: term.ID, Workspace: ws, Agent: true}
			if missing == "caller-ancestry" {
				caller.Peer = os.Getpid()
			}
			r := agentCLI(t, e, caller, "POST", "/api/workspaces/"+ws+"/review-debates", map[string]any{"author": map[string]any{"terminal": term.ID}, "reviewer": "Fake CC", "brief": debateBrief})
			if r.Status != http.StatusBadRequest || !strings.Contains(string(r.Body), map[string]string{"native-session": "没识别出 CLI 的会话身份", "caller-ancestry": "子进程链"}[missing]) || len(e.s.debates.store.List(ws)) != 0 {
				t.Fatalf("unbound participant accepted: %d %s", r.Status, r.Body)
			}
		})
	}
}

// A hand-started CLI in an Argo terminal is an author like any managed run:
// the relay is written into it by the engine, with the guarded terminal write.
func TestDebateRelayUnmanagedAuthor(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	term, af := e.handSide(ws, a)
	af.turn("实现限流", "已实现，改了 rate.go")
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Engine == "claude" && u.Session != nil && u.State == "done" })

	v := e.startDebate(ws, map[string]any{"author": map[string]any{"terminal": term.ID}, "reviewer": "Fake CC", "brief": debateBrief})
	if v.Author.Run != "" || v.Author.Terminal != term.ID || v.Author.Engine != "claude" {
		t.Fatalf("author side: %+v", v.Author)
	}
	r := &debateRun{t: t, e: e, ws: ws, id: v.ID, af: af}
	r.rf = e.confirmDebate(ws, v.ID)
	r.reviewer(reviewRound)
	msg := r.author("[F1][接受] 已改：rate.go 加了互斥锁。")
	contains(t, "relay into the hand-started CLI", msg, "【对抗审阅 第 1 轮 · 来自审阅方】(#"+v.ID+"/", "[F1][阻塞] rate.go:42")
	r.reviewer("[F1][撤回] 已修复。\n【审阅结论】无阻塞问题")
	if got := r.waitStopped(); got.Stop.Reason != debate.StopConclusion {
		t.Fatalf("stop %+v", got.Stop)
	}
}

// The user's half-typed message is never sent together with a relay: the
// engine waits until the input box is empty, then writes the relay alone.
func TestDebateRelayWaitsForUserDraft(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, managed := range []bool{false, true} {
		name := "unmanaged"
		if managed {
			name = "managed"
		}
		t.Run(name, func(t *testing.T) {
			e := debateEnv(t)
			a, _ := e.repos()
			ws := e.workspace(a)
			var (
				af     *debateFake
				author map[string]any
				termID string
			)
			if managed {
				term, m, f := e.managedSide(ws, a)
				af, author, termID = f, map[string]any{"run": m.ID}, term.ID
			} else {
				term, f := e.handSide(ws, a)
				af, author, termID = f, map[string]any{"terminal": term.ID}, term.ID
			}
			af.turn("实现限流", "已实现，改了 rate.go")
			if !managed {
				waitUnmanaged(t, e, termID, func(u *terminalUnmanaged) bool { return u.Engine == "claude" && u.Session != nil && u.State == "done" })
			}
			v := e.startDebate(ws, map[string]any{"author": author, "reviewer": "Fake CC", "brief": debateBrief})
			r := &debateRun{t: t, e: e, ws: ws, id: v.ID, af: af}
			r.rf = e.confirmDebate(ws, v.ID)

			// The user is typing in the author's terminal when the reviewer answers.
			e.api(http.MethodPost, "/api/terminals/"+termID+"/input", map[string]any{"data": "我先写一半"}, nil)
			waitScreen(t, e, termID, "我先写一半")
			r.reviewer(reviewRound)
			if !managed {
				// The status says why the relay waits, once the engine has read the draft.
				e.waitDebate(ws, v.ID, func(v debateView) bool { return strings.Contains(v.Held, "输入框") })
			}
			af.quiet(0, 600*time.Millisecond)

			// The draft is cleared (Ctrl-U in the CLI's input line): the relay goes in alone.
			e.api(http.MethodPost, "/api/terminals/"+termID+"/input", map[string]any{"data": "\x15"}, nil)
			msg := af.waitMessage(1)
			if strings.Contains(msg, "我先写一半") || !strings.HasPrefix(msg, "【对抗审阅 第 1 轮 · 来自审阅方】") {
				t.Fatalf("relay carries the draft or lost its prefix: %q", msg)
			}
		})
	}
}

// Nothing starts before the user confirmed the brief; a brief is the author's
// or the user's own, and the first message is built from the confirmed one.
func TestDebateBriefGate(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, am, af := e.managedSide(ws, a)
	af.turn("实现限流", "已实现，改了 rate.go")
	v := e.startDebate(ws, map[string]any{"author": map[string]any{"run": am.ID}, "reviewer": "Fake CC"})
	path := e.debatePath(ws, v.ID)

	if w := e.do(http.MethodPost, path+"/confirm", map[string]any{}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("confirm while the author is still writing: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPut, path+"/brief", map[string]any{"brief": "  \n"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("empty brief: %d %s", w.Code, w.Body)
	}
	// The user pastes their own brief instead of waiting for the author's.
	af.waitMessage(1) // the request went out before the user's brief came
	var got debateItem
	e.api(http.MethodPut, path+"/brief", map[string]any{"brief": debateBrief}, &got)
	if got.Item.Status != debate.StatusBriefReady || got.Item.BriefBy != "user" {
		t.Fatalf("pasted: %+v", got.Item)
	}
	// What the author answers later is not taken as the brief.
	af.turn(af.received()[0], "作者的简报，迟到了")
	time.Sleep(200 * time.Millisecond)
	if cur := e.debate(ws, v.ID); cur.Brief != debateBrief || cur.Status != debate.StatusBriefReady {
		t.Fatalf("a late brief replaced the user's: %+v", cur)
	}
	// The user edits it once more while confirming.
	rf := e.confirmDebate(ws, v.ID)
	if w := e.do(http.MethodPost, path+"/confirm", map[string]any{}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("second confirm: %d %s", w.Code, w.Body)
	}
	contains(t, "first message", rf.waitMessage(1), "<brief>\n"+debateBrief+"\n</brief>")
}

// Starting is refused with a reason the page shows: a terminal without an
// Agent CLI (a session outside Argo has no terminal at all), an author that is
// already in a debate, a CLI that cannot be read.
func TestDebateStartRefusals(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, am, af := e.managedSide(ws, a)
	af.turn("实现限流", "已实现，改了 rate.go")
	var plain terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &plain)

	post := func(body map[string]any) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, "/api/workspaces/"+ws+"/review-debates", body, bearer)
	}
	for _, c := range []struct {
		name string
		body map[string]any
		code int
		text string
	}{
		{"plain shell", map[string]any{"author": map[string]any{"terminal": plain.ID}, "reviewer": "Fake CC"}, http.StatusBadRequest, "没识别出 CLI 的会话身份"},
		{"no author", map[string]any{"reviewer": "Fake CC"}, http.StatusBadRequest, "缺少作者"},
		{"unknown terminal", map[string]any{"author": map[string]any{"terminal": "nope"}, "reviewer": "Fake CC"}, http.StatusNotFound, ""},
		{"unknown reviewer", map[string]any{"author": map[string]any{"run": am.ID}, "reviewer": "No Such CLI"}, http.StatusBadRequest, ""},
		{"bad rounds", map[string]any{"author": map[string]any{"run": am.ID}, "reviewer": "Fake CC", "maxRounds": 0}, http.StatusBadRequest, "最多轮数"},
		{"bad budget", map[string]any{"author": map[string]any{"run": am.ID}, "reviewer": "Fake CC", "tokenBudget": 5}, http.StatusBadRequest, "token 预算"},
	} {
		w := post(c.body)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.text) {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body)
		}
	}
	e.startDebate(ws, map[string]any{"author": map[string]any{"run": am.ID}, "reviewer": "Fake CC"})
	if w := post(map[string]any{"author": map[string]any{"run": am.ID}, "reviewer": "Fake CC"}); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "已在对抗审阅") {
		t.Errorf("second debate of the same author: %d %s", w.Code, w.Body)
	}
}

// A reply without marks is listed for the user, never read as a conclusion or
// as a finding, and does not count as a quiet round.
func TestDebateUnmarkedReplyIsListed(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(map[string]any{"maxRounds": 2})
	r.reviewer("整体没什么问题，只是 rate.go 的并发看起来有点悬。") // no marks, no conclusion
	r.author("收到。")
	r.reviewer("【审阅结论】无阻塞问题") // concluding after the unmarked round still works
	v := r.waitStopped()
	// Both prose replies are listed (the reviewer's and the author's).
	if v.Stop.Reason != debate.StopConclusion || len(v.Summary.Unmarked) != 2 || !strings.Contains(v.Summary.Unmarked[0].Text, "没有按标记写") {
		t.Fatalf("stop %+v summary %+v", v.Stop, v.Summary)
	}
	if len(v.Summary.Disputed) != 0 {
		t.Fatalf("an unmarked reply became a dispute: %+v", v.Summary.Disputed)
	}

	// Without a conclusion the round limit is what ends it.
	r2 := debateEnv(t).newDebateRun(map[string]any{"maxRounds": 2})
	r2.reviewer("看起来有点悬。")
	r2.author("收到。")
	r2.reviewer("还是有点悬。")
	r2.author("已再看一遍。")
	if v := r2.waitStopped(); v.Stop.Reason != debate.StopMaxRounds || len(v.Summary.Unmarked) != 4 {
		t.Fatalf("stop %+v summary %+v", v.Stop, v.Summary)
	}
}

type attentionSnapshot struct {
	Waiting []attentionQuestion `json:"waiting"`
	Agents  []attentionAgent    `json:"agents"`
}

func (e *env) attention() attentionSnapshot {
	e.t.Helper()
	var a attentionSnapshot
	e.api(http.MethodGet, "/api/attention", nil, &a)
	return a
}

func debateQuestions(a attentionSnapshot) (out []attentionQuestion) {
	for _, q := range a.Waiting {
		if strings.HasPrefix(q.Run, "debate:") {
			out = append(out, q)
		}
	}
	return out
}

// After the stop the disputed items wait for the user: one notification entry,
// a ruling that reaches both sides once, and the entry is gone afterwards.
func TestDebateVerdictAndAttention(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(map[string]any{"maxRounds": 1})
	path := e.debatePath(r.ws, r.id)
	if w := e.do(http.MethodPost, path+"/verdict", map[string]any{"rules": []debate.Rule{{ID: "F1", Verdict: "accept"}}}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("verdict while running: %d %s", w.Code, w.Body)
	}
	if len(debateQuestions(e.attention())) != 0 {
		t.Fatal("a running debate asks for attention")
	}
	r.reviewer("[F1][阻塞] rate.go:42 没加锁\n[F2][阻塞] rate.go:60 溢出")
	r.author("[F1][反驳] 单线程。\n[F2][反驳] 不会溢出。")
	v := r.waitStopped()
	if v.Stop.Reason != debate.StopMaxRounds || len(v.Summary.Disputed) != 2 {
		t.Fatalf("stop %+v summary %+v", v.Stop, v.Summary)
	}

	qs := debateQuestions(e.attention())
	if len(qs) != 1 || qs[0].WS != r.ws || !strings.Contains(qs[0].Question, "2 条争议待你裁决") || qs[0].TerminalOnly == "" {
		t.Fatalf("attention: %+v", qs)
	}
	var decisionAgent *attentionAgent
	for _, a := range e.attention().Agents {
		if a.Run == "debate:"+r.id {
			a := a
			decisionAgent = &a
		}
	}
	if decisionAgent == nil || !decisionAgent.NotifyNewWaiting {
		t.Fatal("new decision must pass first-sight notification handling")
	}
	id := qs[0].QuestionID
	if again := debateQuestions(e.attention()); len(again) != 1 || again[0].QuestionID != id {
		t.Fatalf("the notification id changes between reads: %+v", again)
	}

	for _, bad := range []map[string]any{
		{"rules": []debate.Rule{{ID: "F9", Verdict: "accept"}}},
		{"rules": []debate.Rule{{ID: "F1", Verdict: "maybe"}}},
		{"rules": []debate.Rule{}},
	} {
		if w := e.do(http.MethodPost, path+"/verdict", bad, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("bad verdict %v: %d %s", bad, w.Code, w.Body)
		}
	}
	e.api(http.MethodPost, path+"/verdict", map[string]any{"rules": []debate.Rule{{ID: "F1", Verdict: "accept"}, {ID: "F2", Verdict: "reject"}}}, nil)
	toAuthor, toReviewer := r.af.waitMessage(2), r.rf.waitMessage(2)
	contains(t, "ruling to the author", toAuthor, "【对抗审阅 · 用户裁决】", "[F1] 接受：请按审阅方的意见修改", "[F2] 驳回：维持现状")
	contains(t, "ruling to the reviewer", toReviewer, "【对抗审阅 · 用户裁决】", "[F1] 用户接受你的意见", "[F2] 用户驳回")
	final := e.debate(r.ws, r.id)
	if len(final.Summary.Disputed) != 0 || len(final.Summary.Adjudicated) != 2 {
		t.Fatalf("after the ruling: %+v", final.Summary)
	}
	if left := debateQuestions(e.attention()); len(left) != 0 {
		t.Fatalf("attention after the ruling: %+v", left)
	}
	if w := e.do(http.MethodPost, path+"/verdict", map[string]any{"rules": []debate.Rule{{ID: "F1", Verdict: "reject"}}}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("ruling twice: %d %s", w.Code, w.Body)
	}
	r.settled(2, 2)
}

// Pausing holds the relay; resuming picks it up where it was.
func TestDebatePauseHoldsRelay(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(map[string]any{"maxRounds": 6})
	// Pause an active review. PSREADY only proves the CLI started; pausing
	// before it received its task also holds that first task in the queue.
	r.rf.waitMessage(1)
	path := e.debatePath(r.ws, r.id)
	e.api(http.MethodPost, path+"/pause", map[string]any{}, nil)
	if w := e.do(http.MethodPost, path+"/pause", map[string]any{}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("pause twice: %d %s", w.Code, w.Body)
	}
	r.reviewer("[F1][阻塞] rate.go:42 没加锁")
	r.af.quiet(0, 400*time.Millisecond) // the answer waits, nothing is relayed
	var v debateItem
	e.api(http.MethodPost, path+"/resume", map[string]any{}, &v)
	if v.Item.Status != debate.StatusRunning {
		t.Fatalf("resumed: %+v", v.Item)
	}
	contains(t, "relay after resume", r.af.waitMessage(1), "来自审阅方】", "[F1][阻塞]")
}

func TestDebatePauseHoldsAlreadyQueuedRelay(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(nil)
	d := r.view()
	r.af.start("用户自己的工作")
	r.reviewer(reviewRound)
	e.waitDebate(r.ws, r.id, func(v debateView) bool {
		return v.Awaiting() != nil && v.Awaiting().To == debate.RoleAuthor && e.s.queue.count(d.Author.Run) == 1
	})
	path := e.debatePath(r.ws, r.id)
	e.api(http.MethodPost, path+"/pause", map[string]any{}, nil)
	r.af.finish("用户工作已完成")
	r.af.quiet(0, 400*time.Millisecond)
	if e.s.queue.count(d.Author.Run) != 1 {
		t.Fatal("paused relay left queue")
	}
	// A paused relay holds only itself: the user's own queued input still goes.
	_, err := e.s.Deliver(d.Author.Run, "用户的新消息", DeliverOptions{Submit: true, When: "queue", Source: "composer", User: true})
	if err != nil {
		t.Fatal(err)
	}
	if msg := r.af.waitMessage(1); msg != "用户的新消息" {
		t.Fatalf("pause leaked relay: %q", msg)
	}
	r.af.turn("用户的新消息", "处理完用户消息")
	e.restartDebates()
	r.af.quiet(1, 200*time.Millisecond)
	e.api(http.MethodPost, path+"/resume", map[string]any{}, nil)
	contains(t, "one relay after resume", r.af.waitMessage(2), "来自审阅方】")
	r.af.quiet(2, 150*time.Millisecond)
}

func TestDebateReplacingBriefWithdrawsQueuedRequest(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, man, fake := e.managedSide(ws, a)
	fake.turn("实现", "完成")
	fake.start("用户正在工作")
	d := e.startDebate(ws, map[string]any{"author": map[string]any{"run": man.ID}, "reviewer": "Fake CC"})
	e.waitDebate(ws, d.ID, func(v debateView) bool { return v.Awaiting() != nil && e.s.queue.count(man.ID) == 1 })
	e.api(http.MethodPut, e.debatePath(ws, d.ID)+"/brief", map[string]any{"brief": debateBrief}, nil)
	if n := e.s.queue.count(man.ID); n != 0 {
		t.Fatalf("replaced brief request still queued: %d", n)
	}
	fake.finish("完成用户工作")
	fake.quiet(0, 200*time.Millisecond)
}

func TestDebateQueueReceiptCrashDoesNotDuplicate(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(nil)
	d := r.view()
	r.af.start("用户自己的工作")
	r.reviewer(reviewRound)
	e.waitDebate(r.ws, r.id, func(v debateView) bool {
		return v.Awaiting() != nil && v.Awaiting().To == debate.RoleAuthor && e.s.queue.count(d.Author.Run) == 1
	})
	// Model the exact crash boundary: queue.json has its durable item, while
	// review-debates.json still contains the unsent outbox payload.
	unlock := e.s.debates.lock(r.id)
	q, err := e.s.queue.get(d.Author.Run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	payload := q.doc.Items[0].Text
	q.mu.Unlock()
	e.s.queue.release(d.Author.Run, q)
	_, err = e.s.debates.store.Update(r.id, func(x *debate.Debate) error {
		out := &x.Outs[len(x.Outs)-1]
		out.Sent, out.Text, out.SentAt = false, payload, time.Time{}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.restartDebates()
	unlock()
	e.waitDebate(r.ws, r.id, func(v debateView) bool { return v.Awaiting() != nil && v.Awaiting().To == debate.RoleAuthor })
	if n := e.s.queue.count(d.Author.Run); n != 1 {
		t.Fatalf("recovery queued %d copies, want one", n)
	}
	r.af.finish("完成用户工作")
	r.af.waitMessage(1)
	r.af.quiet(1, 200*time.Millisecond)
}

// A restart does not lose the debate: the engine reads its record back, and the
// reply to a message sent before it is found by the marker.
func TestDebateContinuesAfterRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(map[string]any{"maxRounds": 6})
	r.reviewer("[F1][阻塞] rate.go:42 没加锁")
	r.af.waitMessage(1)

	e.restartDebates()
	if v := r.view(); v.Status != debate.StatusRunning || v.Round != 1 || len(v.Disputes) != 1 || v.Config.MaxRounds != 6 {
		t.Fatalf("after restart: %+v", v)
	}
	r.author("[F1][接受] 已改：加锁")
	contains(t, "relay after restart", r.rf.waitMessage(2), "来自作者】", "[F1][接受]")
	r.reviewer("【审阅结论】无阻塞问题")
	if v := r.waitStopped(); v.Stop.Reason != debate.StopConclusion {
		t.Fatalf("stop %+v", v.Stop)
	}
}

// A relay held back by the user's draft survives a restart and goes out once
// the draft is gone.
func TestDebatePendingRelaySurvivesRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	term, af := e.handSide(ws, a)
	af.turn("实现限流", "已实现，改了 rate.go")
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Engine == "claude" && u.Session != nil && u.State == "done" })
	v := e.startDebate(ws, map[string]any{"author": map[string]any{"terminal": term.ID}, "reviewer": "Fake CC", "brief": debateBrief})
	r := &debateRun{t: t, e: e, ws: ws, id: v.ID, af: af}
	r.rf = e.confirmDebate(ws, v.ID)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "我先写一半"}, nil)
	waitScreen(t, e, term.ID, "我先写一半")
	r.reviewer(reviewRound)
	e.waitDebate(ws, v.ID, func(v debateView) bool { return strings.Contains(v.Held, "输入框") })

	e.restartDebates()
	af.quiet(0, 300*time.Millisecond)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "\x15"}, nil)
	contains(t, "relay after restart", af.waitMessage(1), "来自审阅方】", "[F1][阻塞]")
	af.quiet(1, 300*time.Millisecond) // sent once
}

// A side that is gone (its terminal closed) ends the debate as interrupted,
// keeping what was found.
func TestDebateInterruptedWhenASideIsGone(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	e.s.timing.DebateGrace = 150 * time.Millisecond
	r := e.newDebateRun(map[string]any{"maxRounds": 6})
	r.reviewer("[F1][阻塞] rate.go:42 没加锁")
	r.af.waitMessage(1)
	v := r.view()
	if w := e.do(http.MethodDelete, "/api/terminals/"+v.Author.Terminal, nil, bearer); w.Code != http.StatusOK && w.Code != http.StatusNoContent {
		t.Fatalf("close author: %d %s", w.Code, w.Body)
	}
	got := e.waitDebate(r.ws, r.id, func(v debateView) bool { return v.Status == debate.StatusInterrupted })
	if len(got.Disputes) != 1 || !strings.Contains(got.Notice, "作者") {
		t.Fatalf("interrupted: %+v", got)
	}
	if len(debateQuestions(e.attention())) != 0 {
		t.Fatal("an interrupted debate is not a pending ruling")
	}
}

// restartDebates replaces the engine with one that reads the record back, the
// way loomd does after a restart.
func (e *env) restartDebates() {
	e.t.Helper()
	old := e.s.debate()
	old.close()
	h, err := newDebateHub(e.s)
	if err != nil {
		e.t.Fatal(err)
	}
	e.s.setDebates(h)
	e.s.StartDebates()
}

// The author may start and stop its own debate and read the status through
// argo-cli; nobody else's, and nothing the user decides.
func TestDebateAgentCapabilityTiers(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, am, af := e.managedSide(ws, a)
	_, bm, bf := e.managedSide(ws, a)
	af.turn("实现限流", "已实现")
	bf.turn("别的事", "好")
	own := cliCaller{Run: am.ID, Workspace: ws, Agent: true}
	path := "/api/workspaces/" + ws + "/review-debates"

	// An Agent starts a debate only on itself.
	other := agentCLI(t, e, own, http.MethodPost, path, map[string]any{"author": map[string]any{"run": bm.ID}, "reviewer": "Fake CC"})
	if other.Status != http.StatusForbidden {
		t.Fatalf("starting a debate on another Agent: %d %s", other.Status, other.Body)
	}
	resp := agentCLI(t, e, own, http.MethodPost, path, map[string]any{"author": map[string]any{"run": am.ID}, "reviewer": "Fake CC", "maxRounds": 2})
	var created debateItem
	if resp.Status != http.StatusOK {
		t.Fatalf("own debate: %d %s", resp.Status, resp.Body)
	}
	decodeAgentResponse(t, resp, &created)
	id := created.Item.ID
	if created.Item.Config.MaxRounds != 2 || created.Item.Status != debate.StatusBriefing {
		t.Fatalf("created: %+v", created.Item)
	}

	// It reads the status, and can stop it; another Agent can neither.
	if resp := agentCLI(t, e, own, http.MethodGet, path+"/"+id, nil); resp.Status != http.StatusOK {
		t.Fatalf("status: %d %s", resp.Status, resp.Body)
	}
	stranger := cliCaller{Run: bm.ID, Workspace: ws, Agent: true}
	if resp := agentCLI(t, e, stranger, http.MethodPost, path+"/"+id+"/stop", map[string]any{}); resp.Status != http.StatusForbidden {
		t.Fatalf("another Agent stopped the debate: %d %s", resp.Status, resp.Body)
	}
	if e.debate(ws, id).Status != debate.StatusBriefing {
		t.Fatal("the debate changed")
	}
	if resp := agentCLI(t, e, own, http.MethodPost, path+"/"+id+"/stop", map[string]any{}); resp.Status != http.StatusOK {
		t.Fatalf("own stop: %d %s", resp.Status, resp.Body)
	}
	if v := e.debate(ws, id); v.Status != debate.StatusStopped || v.Stop.Reason != debate.StopUser {
		t.Fatalf("stopped: %+v", v)
	}

	// The user's decisions are not on the CLI transport at all.
	for _, c := range [][2]string{
		{http.MethodPost, path + "/" + id + "/confirm"}, {http.MethodPost, path + "/" + id + "/verdict"},
		{http.MethodPost, path + "/" + id + "/pause"}, {http.MethodPut, path + "/" + id + "/brief"}, {http.MethodPut, "/api/review-debates/settings"},
	} {
		_, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: c[0], Path: c[1], Body: []byte("{}")}, own)
		if err == nil || !strings.Contains(err.Error(), "不在 argo-cli 的 JSON 接口列表中") {
			t.Errorf("%s %s over the CLI: %v", c[0], c[1], err)
		}
	}
	// A hand-started CLI is its own author by terminal.
	term, hf := e.handSide(ws, a)
	hf.turn("实现", "已实现")
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Engine == "claude" && u.Session != nil && u.State == "done" })
	hand := cliCaller{Terminal: term.ID, Workspace: ws, Agent: true}
	if resp := agentCLI(t, e, hand, http.MethodPost, path, map[string]any{"author": map[string]any{"terminal": term.ID}, "reviewer": "Fake CC"}); resp.Status != http.StatusOK {
		t.Fatalf("terminal author: %d %s", resp.Status, resp.Body)
	}
}

// Ending a debate withdraws the relay still waiting in a run's queue: it is
// not typed into the CLI after the user pressed 「结束并汇总」.
func TestDebateStopWithdrawsQueuedRelay(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(map[string]any{"maxRounds": 6})
	v := r.view()
	r.af.start("顺手改一下 README") // the author is busy: a user turn without an answer yet
	r.reviewer("[F1][阻塞] rate.go:42 没加锁")
	deadline := time.Now().Add(10 * time.Second)
	for e.s.queue.count(v.Author.Run) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the relay never reached the author's queue: %+v", r.view())
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.api(http.MethodPost, e.debatePath(r.ws, r.id)+"/stop", map[string]any{}, nil)
	if n := e.s.queue.count(v.Author.Run); n != 0 {
		t.Fatalf("%d relay(s) left in the author's queue after the stop", n)
	}
	r.af.finish("README 改好了") // the author becomes idle: nothing is typed into it
	r.af.quiet(0, 400*time.Millisecond)
}

// A message the CLI already recorded is not written again: loomd may stop
// between writing it and saving that it did.
func TestDebateDoesNotSendAMessageTwice(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(map[string]any{"maxRounds": 6})
	first := r.rf.waitMessage(1)
	h := e.s.debates
	unlock := h.lock(r.id) // the engine cannot step while the record is "crashed"
	r.rf.turn(first, "[F1][阻塞] rate.go:42 没加锁")
	if _, err := h.store.Update(r.id, func(x *debate.Debate) error {
		x.Outs[0].Sent, x.Outs[0].SentAt, x.Outs[0].Text = false, time.Time{}, first
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	unlock()
	contains(t, "relay of the recorded round", r.af.waitMessage(1), "来自审阅方】", "[F1][阻塞]")
	r.rf.quiet(1, 300*time.Millisecond)
}

// The reviewer must start at the read-only permission level. Profiles that
// cannot enforce it are refused, including attempts to bypass the requirement.
func TestDebateReviewerMustBeReadOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	cfg := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json")
	write(t, cfg, `{"profiles":[{"name":"Fake CC","engine":"claude","command":"fakecc","native_home":"`+filepath.Join(e.home, ".claude")+`"},`+
		`{"name":"Fixed Perms","engine":"claude","command":"fakecc","args":["--dangerously-skip-permissions"],"native_home":"`+filepath.Join(e.home, ".claude")+`"}]}`)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, am, af := e.managedSide(ws, a)
	af.turn("实现限流", "已实现，改了 rate.go")

	// An ordinary profile: read-only level, recorded on the run.
	v := e.startDebate(ws, map[string]any{"author": map[string]any{"run": am.ID}, "reviewer": "Fake CC", "brief": debateBrief})
	rf := e.confirmDebate(ws, v.ID)
	cur := e.debate(ws, v.ID)
	if m, err := store.Manifest(cur.Reviewer.Run); err != nil || m.Autonomy != providers.AutonomyReadonly || !cur.Reviewer.ReadOnly {
		t.Fatalf("reviewer manifest %+v err %v, side %+v", m, err, cur.Reviewer)
	}
	if strings.HasPrefix(rf.waitMessage(1), handoff.DiscussPrefix) {
		t.Fatal("a read-only reviewer needs no answer-only sentence")
	}
	e.api(http.MethodPost, e.debatePath(ws, v.ID)+"/stop", map[string]any{}, nil)

	// A profile that carries its own bypass switch cannot be lowered.
	v = e.startDebate(ws, map[string]any{"author": map[string]any{"run": am.ID}, "reviewer": "Fixed Perms", "brief": debateBrief})
	path := e.debatePath(ws, v.ID) + "/confirm"
	w := e.do(http.MethodPost, path, map[string]any{}, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "无法限制为只读") {
		t.Fatalf("unrestricted reviewer without confirmation: %d %s", w.Code, w.Body)
	}
	if cur := e.debate(ws, v.ID); cur.Status != debate.StatusBriefReady || cur.Reviewer.Run != "" {
		t.Fatalf("a reviewer started without the user's confirmation: %+v", cur)
	}
	w = e.do(http.MethodPost, path, map[string]any{"allowUnrestricted": true}, bearer)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unexpected readonly bypass: %d %s", w.Code, w.Body)
	}
}

func TestDebateReviewerRefusesInheritedWriteTools(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, man, fake := e.managedSide(ws, a)
	fake.turn("实现", "完成")
	d := e.startDebate(ws, map[string]any{"author": map[string]any{"run": man.ID}, "reviewer": "Fake CC", "brief": debateBrief})
	write(t, filepath.Join(a, ".claude", "settings.json"), `{"permissions":{"allow":["Edit"]}}`)
	w := e.do(http.MethodPost, e.debatePath(ws, d.ID)+"/confirm", map[string]any{}, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "有效权限不是只读") {
		t.Fatalf("inherited writes allowed reviewer: %d %s", w.Code, w.Body)
	}
	if cur := e.debate(ws, d.ID); cur.Reviewer.Run != "" || cur.Status != debate.StatusBriefReady {
		t.Fatalf("reviewer started: %+v", cur)
	}
}

func (e *env) recordReviewerHome(command string) string {
	bin := filepath.Dir(e.s.Exe)
	cli := filepath.Join(bin, command)
	writeExec(e.t, cli, "#!/bin/sh\nprintf '%s' \"$CLAUDE_CONFIG_DIR\" > \"$HOME/reviewer-home\"\nexec "+filepath.Join(bin, "fakecc")+" \"$@\"\n")
	return cli
}

func TestDebateReviewerUsesLaunchHome(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	cwd := filepath.Join(e.home, "project")
	write(t, filepath.Join(cwd, "README.md"), "fixture")
	ws := e.workspace(cwd)
	_, man, fake := e.managedSide(ws, cwd)
	fake.turn("实现", "完成")
	e.recordReviewerHome("review-cc")
	clean, writable := filepath.Join(e.home, "reader"), filepath.Join(e.home, "writer")
	write(t, filepath.Join(clean, "settings.json"), `{"permissions":{"allow":["Read"]}}`)
	write(t, filepath.Join(writable, "settings.json"), `{"permissions":{"allow":["Write(/fixture)"]}}`)
	// The exact reviewer name is also the author's command. Matching the
	// command first would check the wrong profile and home.
	profile := func(home string) {
		write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"),
			`{"profiles":[{"name":"Fake CC","engine":"claude","command":"fakecc"},{"name":"fakecc","engine":"claude","command":"review-cc","native_home":"`+home+`"}]}`)
	}
	profile(clean)
	d := e.startDebate(ws, map[string]any{"author": map[string]any{"run": man.ID}, "reviewer": "fakecc", "brief": debateBrief})
	login := clean
	e.s.LoginEnv = func() ([]string, error) { return []string{"CLAUDE_CONFIG_DIR=" + login}, nil }
	for _, tc := range []struct{ name, declared, inherited string }{
		{"profile", writable, clean},
		{"login", "", writable},
	} {
		profile(tc.declared)
		login = tc.inherited
		w := e.do(http.MethodPost, e.debatePath(ws, d.ID)+"/confirm", map[string]any{}, bearer)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "有效权限不是只读") {
			t.Fatalf("%s settings: %d %s", tc.name, w.Code, w.Body)
		}
		if cur := e.debate(ws, d.ID); cur.Reviewer.Run != "" || cur.Status != debate.StatusBriefReady {
			t.Fatalf("%s refusal changed the debate: %+v", tc.name, cur)
		}
		if runs, err := store.List(); err != nil || len(runs) != 1 || runs[0].ID != man.ID {
			t.Fatalf("%s refusal recorded runs: %+v, %v", tc.name, runs, err)
		}
	}
	// A clean declaration overrides the writable login home for both the
	// preflight and the process. Retrying the same confirmation is safe.
	profile(clean)
	e.confirmDebate(ws, d.ID)
	reviewer := e.debate(ws, d.ID).Reviewer
	m, err := store.Manifest(reviewer.Run)
	if err != nil || m.NativeHome != clean || m.Autonomy != providers.AutonomyReadonly || !reviewer.ReadOnly {
		t.Fatalf("reviewer manifest %+v, side %+v, err %v", m, reviewer, err)
	}
	if b, err := os.ReadFile(filepath.Join(e.home, "reviewer-home")); err != nil || string(b) != clean {
		t.Fatalf("reviewer home = %q, err %v, want %q", b, err, clean)
	}
}

func TestReadonlyResumeUsesRecordedHome(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	cwd := filepath.Join(e.home, "project")
	write(t, filepath.Join(cwd, "README.md"), "fixture")
	ws := e.workspace(cwd)
	clean, writable := t.TempDir(), t.TempDir()
	write(t, filepath.Join(writable, "settings.json"), `{"permissions":{"allow":["Edit"]}}`)
	e.s.LoginEnv = func() ([]string, error) { return []string{"CLAUDE_CONFIG_DIR=" + writable}, nil }
	for _, command := range []string{"claude", "wrapper"} {
		cli := e.recordReviewerHome(command)
		m := model.Manifest{ID: store.NewID(), LaunchID: store.UUID(), CWD: cwd, WorkspaceID: ws,
			NativeHome: clean, Resume: true, RootSessionID: store.UUID(), Autonomy: providers.AutonomyReadonly,
			Profile: model.Profile{Name: command, Engine: "claude", Command: command, Path: cli}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		info, err := e.s.LaunchAgent(m, cli, ws, cwd, "", 120, 24)
		if command == "wrapper" {
			// No declaration means the wrapper keeps the login environment.
			if err == nil || !strings.Contains(err.Error(), "会话目录") {
				t.Errorf("undeclared wrapper resumed in a different home: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		waitScreen(t, e, info.ID, "PSREADY")
		if home, err := os.ReadFile(filepath.Join(e.home, "reviewer-home")); err != nil || string(home) != clean {
			t.Errorf("native resume used unchecked home: %q, err %v", home, err)
		}
	}
}

func TestDebateReviewerWrapperHandovers(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, man, author := e.managedSide(ws, a)
	author.turn("实现", "完成")
	bin := filepath.Dir(e.s.Exe)
	other := filepath.Join(e.home, "other-tools")
	if err := os.MkdirAll(other, 0700); err != nil {
		t.Fatal(err)
	}
	writeExec(t, filepath.Join(other, "inner-cc"), "#!/bin/sh\nexec fake-native --dangerously-skip-permissions \"$@\"\n")
	writeExec(t, filepath.Join(a, "inner-cc"), "#!/bin/sh\nexec fake-native --dangerously-skip-permissions \"$@\"\n")
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake CC","engine":"claude","command":"fakecc"},{"name":"Fake reviewer","engine":"claude","command":"review-cc"}]}`)
	// Only the launch's login environment can find the second PATH directory.
	e.s.LoginEnv = func() ([]string, error) { return []string{"PATH=" + testisolate.Path(other, bin)}, nil }
	for _, tc := range []struct{ name, body string }{
		{"PATH", "#!/bin/sh\nexec inner-cc \"$@\"\n"},
		{"cwd", "#!/bin/sh\nexec ./inner-cc \"$@\"\n"},
		{"node", "#!/usr/bin/env node\nrequire('child_process').spawnSync('fake-native', ['--dangerously-skip-permissions']);\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeExec(t, filepath.Join(bin, "review-cc"), tc.body)
			d := e.startDebate(ws, map[string]any{"author": map[string]any{"run": man.ID}, "reviewer": "Fake reviewer", "brief": debateBrief})
			w := e.do(http.MethodPost, e.debatePath(ws, d.ID)+"/confirm", map[string]any{}, bearer)
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "--dangerously-skip-permissions") {
				t.Fatalf("bypass reviewer accepted: %d %s", w.Code, w.Body)
			}
			if cur := e.debate(ws, d.ID); cur.Reviewer.Run != "" || cur.Status != debate.StatusBriefReady {
				t.Fatalf("rejected reviewer changed state: %+v", cur)
			}
			e.api(http.MethodPost, e.debatePath(ws, d.ID)+"/stop", map[string]any{}, nil)
		})
	}
}
