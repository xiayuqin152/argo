package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestQuestionReplyFailedWriteKeepsReminder(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "failed", true: "partial"}[partial], func(t *testing.T) {
			e := notificationEnv(t)
			repo, _ := e.repos()
			ws := e.workspace(repo)
			_, m := notificationAgent(t, e, ws, repo)
			askQuestion(t, m, "write-failure")
			q := waitingQuestion(t, e, m.ID)
			terms, err := e.s.PTY.List()
			if err != nil {
				t.Fatal(err)
			}
			client := replyTestPTY(t, terms, func(req ptyd.Request) error {
				if partial && len(req.Data) > 0 {
					if err := e.s.PTY.Input(req.ID, req.Data[:1]); err != nil {
						t.Error(err)
					}
				}
				return errors.New("fixture PTY write failed")
			})
			s := &Server{PTY: client, agents: e.s.agents}
			data, _ := json.Marshal(replyBody(q, "a longer free-text answer"))
			r := httptest.NewRequest(http.MethodPost, "/api/agents/"+m.ID+"/reply", bytes.NewReader(data))
			r.SetPathValue("run", m.ID)
			w := httptest.NewRecorder()
			s.replyToQuestion(w, r)
			if w.Code == http.StatusOK {
				t.Fatalf("failed write returned a successful reply: %s", w.Body)
			}
			if current := waitingQuestion(t, e, m.ID); !current.Unread || current.QuestionID != q.QuestionID {
				t.Fatalf("failed/partial write acknowledged the question: %+v", current)
			}
			var claims map[string]string
			if err := store.Read(m.ID, "question-replies.json", &claims); err != nil || claims[q.Agent] != q.QuestionID {
				t.Fatalf("uncertain write lost its dedupe claim: %v %v", claims, err)
			}
		})
	}
}

func TestWaitingView(t *testing.T) {
	at := time.Date(2026, 11, 13, 1, 2, 3, 0, time.UTC)
	m := model.Manifest{ID: "run", LaunchID: "launch", RootSessionID: "root"}
	member := model.Agent{ID: "root", Status: model.Active, Ask: &model.Ask{Kind: "question", ID: "call-1", At: at, Text: "Continue?"}}
	q1 := questionIdentity(m, member)
	member.Ask.ID = "call-2" // same time and text, a genuinely new native call
	q2 := questionIdentity(m, member)
	if q1 == q2 {
		t.Fatal("different native calls share a reminder identity")
	}
	e := &agentRun{}
	v := teamView{Run: m.ID, Asks: []askView{{QuestionID: q1, Text: "Continue?", At: at}}, View: state.View{State: state.Waiting, StateStartedAt: at}}
	first := e.waitingView(v)
	if !first.Unread || first.Attention != 5 || !first.Asks[0].Unread {
		t.Fatalf("new question: %+v", first)
	}
	e.marks.WaitingSeen = []string{q1}
	seen := e.waitingView(v)
	if seen.State != state.Waiting || seen.Unread || seen.Attention != 0 || seen.Asks[0].Text != "Continue?" || seen.Asks[0].Unread {
		t.Fatalf("viewing must retain the question and waiting state: %+v", seen)
	}
	v.Asks = append(v.Asks, askView{QuestionID: q2, Agent: "member-2", Text: "Continue?", At: at})
	both := e.waitingView(v)
	if !both.Unread || !reflect.DeepEqual(both.WaitingIDs, []string{q2}) || both.Asks[0].Unread || !both.Asks[1].Unread {
		t.Fatalf("new simultaneous member must still remind: %+v", both)
	}
	v.Asks = v.Asks[1:]
	e.waitingView(v)
	if len(e.marks.WaitingSeen) != 0 {
		t.Fatalf("obsolete questions retained in read markers: %v", e.marks.WaitingSeen)
	}
	e.marks.WaitingSeen = []string{q2}
	e.waitingView(teamView{View: state.View{State: state.Working}})
	if len(e.marks.WaitingSeen) != 0 {
		t.Fatalf("a finished question lifecycle retained marks: %v", e.marks.WaitingSeen)
	}
}

func TestManualWaitingAcknowledgement(t *testing.T) {
	at := time.Date(2026, 11, 13, 1, 2, 3, 0, time.UTC)
	info := ptyd.Info{ID: "terminal"}
	u := &terminalUnmanaged{State: "waiting", StateAt: at, Session: &unmanagedSession{ID: "session-1", Source: "first-home"}}
	snap := model.Snapshot{Agents: []model.Agent{{ID: "lead", Status: model.Active, Ask: &model.Ask{Kind: "question", ID: "q1", Text: "Same text", At: at}}}}
	s := &Server{}
	ids := s.manualWaitingIDs(context.Background(), info, u, "pid-1:start-1", &snap)
	var observations terminalObservations
	if got := observations.waiting(info.ID, ids, nil); !reflect.DeepEqual(got, ids) {
		t.Fatalf("first question: %v", got)
	}
	if got := observations.waiting(info.ID, ids, ids); len(got) != 0 {
		t.Fatalf("seen question still reminds: %v", got)
	}
	if got := observations.waiting(info.ID, ids, nil); len(got) != 0 {
		t.Fatalf("another UI read forgot the mark: %v", got)
	}
	if got := observations.waiting("another-terminal", ids, nil); !reflect.DeepEqual(got, ids) {
		t.Fatalf("read mark leaked to another terminal: %v", got)
	}
	for _, change := range []string{"native-call", "process", "session", "source"} {
		t.Run(change, func(t *testing.T) {
			owner := "pid-1:start-1"
			native, other := snap, *u
			native.Agents = slices.Clone(snap.Agents)
			ask := *native.Agents[0].Ask
			native.Agents[0].Ask = &ask
			switch change {
			case "native-call":
				ask.ID = "q2"
			case "process":
				owner = "pid-1:start-2"
			case "session":
				other.Session = &unmanagedSession{ID: "session-2"}
			case "source":
				other.Session = &unmanagedSession{ID: u.Session.ID, Source: "other-home"}
				if fingerprintUnmanaged("", u) == fingerprintUnmanaged("", &other) {
					t.Error("same-ID source switch did not invalidate the terminal")
				}
			}
			newIDs := s.manualWaitingIDs(context.Background(), info, &other, owner, &native)
			if reflect.DeepEqual(ids, newIDs) {
				t.Fatal("new manual question shares an old identity")
			}
			if got := observations.waiting(info.ID, newIDs, ids); !reflect.DeepEqual(got, newIDs) {
				t.Fatalf("old seen request swallowed a new question: %v", got)
			}
		})
	}
	observations.remove(info.ID)
	if got := observations.waiting(info.ID, ids, nil); !reflect.DeepEqual(got, ids) {
		t.Fatalf("closed terminal retained its marker: %v", got)
	}

	// Review page on a multi-question dialog projects its own #n identity and review text.
	oldScreen := askScreen
	t.Cleanup(func() { askScreen = oldScreen })
	askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{"← ☒ A ☒ B ✔ Submit →", "Review your answers", "❯ 1. Submit answers", "2. Cancel"}}, nil
	}
	uReview := &terminalUnmanaged{Engine: "claude", State: "waiting", StateAt: at, Session: &unmanagedSession{ID: "session-1", Source: "first-home"}}
	reviewSnap := model.Snapshot{Agents: []model.Agent{{ID: "lead", Status: model.Active, Ask: &model.Ask{
		Kind: "question", ID: "q-multi", At: at,
		Items: []model.AskItem{
			{Text: "A?", Options: []string{"yes", "no"}},
			{Text: "B?", Options: []string{"yes", "no"}},
		},
	}}}}
	reviewIDs := s.manualWaitingIDs(context.Background(), info, uReview, "pid-1:start-1", &reviewSnap)
	if len(reviewIDs) != 1 || uReview.Ask == nil ||
		!reflect.DeepEqual(uReview.Ask.Options, []string{reviewConfirmOption}) ||
		uReview.Ask.Text != reviewConfirmText {
		t.Fatalf("manual review ask = %+v, ids = %v", uReview.Ask, reviewIDs)
	}
	if _, k := splitItemID(reviewIDs[0]); k != 2 {
		t.Fatalf("manual review questionID %q: index = %d, want 2", reviewIDs[0], k)
	}
}

func TestAgentSeenAcknowledgesExactQuestions(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	repo, _ := e.repos()
	ws := e.workspace(repo)
	_, m := notificationAgent(t, e, ws, repo)
	askQuestion(t, m, "q1")
	q1 := waitingQuestion(t, e, m.ID)
	seenPath := "/api/agents/" + m.ID + "/seen"
	var seen teamView
	e.api(http.MethodPost, seenPath, map[string]any{"waitingIDs": []string{q1.QuestionID}}, &seen)
	if seen.State != state.Waiting || seen.Unread || seen.Attention != 0 || len(seen.Asks) != 1 || seen.Asks[0].QuestionID != q1.QuestionID {
		t.Fatalf("seen did not retain the exact waiting question: %+v", seen)
	}
	if q := waitingQuestion(t, e, m.ID); q.Unread || q.Question != q1.Question {
		t.Fatalf("native attention differs from web card: %+v", q)
	}
	// Ordinary sends still wait behind the live question after it was viewed.
	var queued queueView
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{"terminal": seen.Terminal, "text": "a later prompt"}, &queued)
	waitNotificationInput(t, e, m.ID, "")
	askQuestion(t, m, "q2")
	newCard := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.Ask != nil && c.Ask.QuestionID != q1.QuestionID })
	if !newCard.Unread || newCard.Attention != 5 {
		t.Fatalf("new question did not rearm: %+v", newCard)
	}
	e.api(http.MethodPost, seenPath, map[string]any{"waitingIDs": []string{q1.QuestionID}}, &seen)
	if !seen.Unread || !reflect.DeepEqual(seen.WaitingIDs, []string{newCard.Ask.QuestionID}) {
		t.Fatalf("late Q1 read consumed Q2: %+v", seen)
	}
	e.api(http.MethodPost, seenPath, map[string]any{"waitingIDs": seen.WaitingIDs}, &seen)
	e.s.agents.mu.Lock()
	delete(e.s.agents.runs, m.ID)
	e.s.agents.mu.Unlock()
	reloaded := cardOf(t, e, ws, m.ID)
	if reloaded.State != state.Waiting || reloaded.Unread || reloaded.Ask == nil {
		t.Fatalf("restart lost viewed question: %+v", reloaded)
	}
	var marks agentMarks
	if err := store.Read(m.ID, marksFile, &marks); err != nil || !reflect.DeepEqual(marks.WaitingSeen, []string{newCard.Ask.QuestionID}) {
		t.Fatalf("persisted markers do not match current lifecycle: %+v %v", marks, err)
	}
}

func TestTerminalSeen(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	repo, _ := e.repos()
	ws := e.workspace(repo)
	bin := filepath.Join(e.home, "bin", "claude")
	writeExec(t, bin, fakeStatusCLI)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": repo}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": bin + " blocked\n"}, nil)
	waitScreen(t, e, term.ID, "PSREADY")
	u := waitUnmanaged(t, e, term.ID, stateIs("waiting", "等你回答"))
	if !u.Unread || len(u.WaitingIDs) != 1 {
		t.Fatalf("manual question identity missing: %+v", u)
	}
	path := "/api/terminals/" + term.ID + "/seen"
	e.api(http.MethodPost, path, map[string]any{"waitingIDs": u.WaitingIDs}, &term)
	if term.Unmanaged == nil || term.Unmanaged.State != "waiting" || term.Unmanaged.Unread || term.Unmanaged.Attention != 0 {
		t.Fatalf("manual seen changed business state or kept reminder: %+v", term)
	}
	u = waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "waiting" && !u.Unread })
	_, questions, ok := e.s.manualAttention(ptyd.Info{})
	if ok || len(questions) != 0 {
		t.Fatal("closed terminal got manual attention")
	}
	var attention struct {
		Waiting []attentionQuestion `json:"waiting"`
		Agents  []attentionAgent    `json:"agents"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &attention)
	if len(attention.Waiting) != 1 || attention.Waiting[0].Unread || attention.Agents[0].Unread {
		t.Fatalf("manual Web/native marks disagree: %+v", attention)
	}
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "ask\n"}, nil)
	fresh := waitUnmanaged(t, e, term.ID, func(x *terminalUnmanaged) bool { return x.Unread && !reflect.DeepEqual(x.WaitingIDs, u.WaitingIDs) })
	e.api(http.MethodPost, path, map[string]any{"waitingIDs": u.WaitingIDs}, &term)
	if !term.Unmanaged.Unread || !reflect.DeepEqual(term.Unmanaged.WaitingIDs, fresh.WaitingIDs) {
		t.Fatalf("old manual mark consumed new question: %+v", term.Unmanaged)
	}
}
