package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func waitingQuestion(t *testing.T, e *env, run string) attentionQuestion {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var snapshot struct {
			Waiting []attentionQuestion `json:"waiting"`
			Loading int                 `json:"loading"`
		}
		e.api(http.MethodGet, "/api/attention", nil, &snapshot)
		for _, q := range snapshot.Waiting {
			if q.Run == run && q.QuestionID != "" {
				return q
			}
		}
		// The hook is persisted before the server's background read finishes.
		// Listings may report loading or the previous snapshot in between.
		if time.Now().After(deadline) {
			t.Fatalf("no identified question for %s: %+v", run, snapshot)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func replyBody(q attentionQuestion, text string) map[string]any {
	return map[string]any{"terminal": q.Terminal, "agent": q.Agent, "questionID": q.QuestionID, "text": text}
}

func permissionQuestion(t *testing.T, m model.Manifest, id string) {
	t.Helper()
	notificationHook(t, m, "PermissionRequest", map[string]any{"tool_use_id": id, "tool_name": "Bash", "tool_input": map[string]any{"command": "git push --force origin main"}})
}

// askQuestion is a Claude AskUserQuestion with two options, the kind of
// dialog a remote reply may answer (a permission dialog never is, D69).
func askQuestion(t *testing.T, m model.Manifest, id string) {
	t.Helper()
	notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": id, "tool_name": "AskUserQuestion", "tool_input": map[string]any{
		"questions": []any{map[string]any{"question": "要继续吗？", "options": []any{map[string]any{"label": "同意"}, map[string]any{"label": "拒绝"}}}}}})
}

func TestReplyVisibilityWithPendingPermission(t *testing.T) {
	s, m, term := managedInputFixture(t)
	notificationHook(t, m, "SubagentStart", map[string]any{"agent_id": "worker", "agent_type": "general-purpose"})
	notificationHook(t, m, "PermissionRequest", map[string]any{"agent_id": "worker", "tool_use_id": "p1", "tool_name": "Read"})
	askQuestion(t, m, "q1")
	// A key can hide the worker's permission from the view. It cannot
	// enable remote answers until the native request is resolved.
	term.InputAt = time.Now()
	showScreen(t, promptScreen)
	v, _, err := s.agents.teamWithInfo(m.ID, term.ID, &term, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Asks) != 1 || v.Asks[0].Kind != "question" || v.Asks[0].TerminalOnly != errRemotePermission.Error() {
		t.Fatalf("reply offered beside a pending permission: %+v", v.Asks)
	}
}

func TestQuestionReplyRejectsOldNoticeAfterQ1BecomesQ2(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	askQuestion(t, m, "q1")
	q1 := waitingQuestion(t, e, m.ID)
	if card := cardOf(t, e, ws, m.ID); card.Ask == nil || card.Ask.QuestionID != q1.QuestionID {
		t.Fatalf("web notification and native panel disagree: %+v %+v", card.Ask, q1)
	}
	// Keep the server's displayed Q1 cached. Delivery must reload the native
	// state even though neither the web page nor the menu has fetched Q2 yet.
	e.s.setLoadEvery(time.Hour)
	notificationHook(t, m, "UserPromptSubmit", nil)
	askQuestion(t, m, "q2")
	path := "/api/agents/" + m.ID + "/reply"
	if w := e.do(http.MethodPost, path, replyBody(q1, "Q1 的旧回复"), bearer); w.Code != http.StatusConflict {
		t.Fatalf("old reply entered Q2: %d %s", w.Code, w.Body)
	}
	q2 := waitingQuestion(t, e, m.ID)
	if q1.QuestionID == q2.QuestionID || q1.Question != q2.Question {
		t.Fatalf("identical questions need different identity: %+v %+v", q1, q2)
	}
	// Both a notification option and panel text hit this same endpoint.
	var receipt map[string]string
	e.api(http.MethodPost, path, replyBody(q2, "拒绝"), &receipt)
	if receipt["status"] != "sent" || receipt["id"] != q2.QuestionID {
		t.Fatalf("reply was queued or lost its identity: %v", receipt)
	}
	if q := waitingQuestion(t, e, m.ID); q.Unread || q.QuestionID != q2.QuestionID {
		t.Fatalf("successful exact reply kept a reminder or erased the question: %+v", q)
	}
	var claims map[string]string
	if err := store.Read(m.ID, "question-replies.json", &claims); err != nil || claims[q2.Agent] != q2.QuestionID {
		t.Fatalf("question claim not persisted: %v %v", claims, err)
	}
	// WF-09: the option is chosen by its number.
	want := "2"
	waitNotificationInput(t, e, m.ID, want)
	// A second Mac/browser and a restarted serve cannot resubmit Q2 while
	// its native record still shows waiting (no follow-up hook yet).
	for _, q := range []attentionQuestion{q1, q2} {
		if w := e.do(http.MethodPost, path, replyBody(q, "重复回复"), bearer); w.Code != http.StatusConflict {
			t.Fatalf("duplicate/stale question accepted: %d %s", w.Code, w.Body)
		}
	}
	e.s.agents.mu.Lock()
	delete(e.s.agents.runs, m.ID) // fresh run cache, as after serve restart
	e.s.agents.mu.Unlock()
	if w := e.do(http.MethodPost, path, replyBody(q2, "重启后重复"), bearer); w.Code != http.StatusConflict {
		t.Fatalf("restart lost the reply claim: %d %s", w.Code, w.Body)
	}
	waitNotificationInput(t, e, m.ID, want)
	var queued queueView
	e.api(http.MethodGet, "/api/agents/"+m.ID+"/queue", nil, &queued)
	if len(queued.Items) != 0 {
		t.Fatalf("waiting reply entered ordinary queue: %+v", queued)
	}
}

func TestQuestionReplyRefusesAmbiguousDuplicateOption(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "duplicate-option", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
		"questions": []any{map[string]any{"question": "怎么继续？", "options": []any{
			map[string]any{"label": "继续", "description": "使用缓存结果"},
			map[string]any{"label": "继续", "description": "重新执行"},
		}}}}})
	q := waitingQuestion(t, e, m.ID)
	if len(q.Options) != 2 || q.Options[0] != q.Options[1] {
		t.Fatalf("test question lost its distinct duplicate rows: %+v", q)
	}
	// Web and Mac submit only the label, even when the second row was clicked.
	// Its different description makes choosing the first row a wrong answer.
	w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/reply", replyBody(q, q.Options[1]), bearer)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("ambiguous duplicate option accepted: %d %s", w.Code, w.Body)
	}
	assertNotSent(t, w, true)
	waitNotificationInput(t, e, m.ID, "")
	var claims map[string]string
	if err := store.Read(m.ID, "question-replies.json", &claims); err == nil && len(claims) != 0 {
		t.Fatalf("ambiguous reply claimed the question: %v", claims)
	}
}

func TestQuestionReplyRejectsExpiredMissingAndWrongMemberQuestions(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, expire := range []string{"UserPromptSubmit", "Stop", "reset"} {
		t.Run(expire, func(t *testing.T) {
			e := notificationEnv(t)
			a, _ := e.repos()
			ws := e.workspace(a)
			_, m := notificationAgent(t, e, ws, a)
			askQuestion(t, m, "q1")
			q := waitingQuestion(t, e, m.ID)
			path := "/api/agents/" + m.ID + "/reply"
			for _, change := range []func(map[string]any){
				func(b map[string]any) { delete(b, "questionID") },
				func(b map[string]any) { b["agent"] = "different-member" },
				func(b map[string]any) { b["questionID"] = "forged-question-id" },
			} {
				body := replyBody(q, "不能发出去")
				change(body)
				if w := e.do(http.MethodPost, path, body, bearer); w.Code != http.StatusConflict {
					t.Fatalf("unidentified question accepted: %d %s", w.Code, w.Body)
				}
			}
			e.s.setLoadEvery(time.Hour)
			if expire == "reset" {
				e.api(http.MethodPost, "/api/agents/"+m.ID+"/reset", nil, nil)
			} else {
				notificationHook(t, m, expire, nil)
			}
			if w := e.do(http.MethodPost, path, replyBody(q, "过期回复"), bearer); w.Code != http.StatusConflict {
				t.Fatalf("expired %s accepted: %d %s", expire, w.Code, w.Body)
			}
			waitNotificationInput(t, e, m.ID, "")
			var queued queueView
			e.api(http.MethodGet, "/api/agents/"+m.ID+"/queue", nil, &queued)
			if len(queued.Items) != 0 {
				t.Fatalf("expired reply queued: %+v", queued)
			}
		})
	}
}

func TestQuestionWithoutCallIDUsesPersistedHookTime(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	askQuestion(t, m, "")
	q1 := waitingQuestion(t, e, m.ID)
	time.Sleep(2 * time.Millisecond)
	if reloaded := waitingQuestion(t, e, m.ID); reloaded.QuestionID != q1.QuestionID {
		t.Fatal("polling the same hook changed its identity")
	}
	// Notifications from CLIs without native tool ids still distinguish two
	// identical questions: the persisted event time belongs to that question.
	notificationHook(t, m, "UserPromptSubmit", nil)
	askQuestion(t, m, "")
	if w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/reply", replyBody(q1, "第一问的旧回复"), bearer); w.Code != http.StatusConflict {
		t.Fatalf("question without call id reused Q1: %d %s", w.Code, w.Body)
	}
	q2 := waitingQuestion(t, e, m.ID)
	if q2.QuestionID == q1.QuestionID {
		t.Fatal("distinct persisted hook times share an identity")
	}
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/reply", replyBody(q2, "第二问回复"), nil)
	// Free text goes through Claude's "Type something" row (WF-09).
	waitNotificationInput(t, e, m.ID, "3\x1b[200~第二问回复\x1b[201~\r")
}

func TestQuestionIdentitySurvivesHookToNativeRecordAndDistinguishesCalls(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	args := map[string]any{"questions": []any{map[string]any{"question": "完全一样的问题", "options": []any{map[string]any{"label": "同意"}}}}}
	notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "native-call-1", "tool_name": "AskUserQuestion", "tool_input": args})
	q1 := waitingQuestion(t, e, m.ID)
	path := filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(a), m.RootSessionID+".jsonl")
	at := time.Now().UTC().Add(-time.Second)
	appendQuestion := func(id string) {
		t.Helper()
		record := map[string]any{"type": "assistant", "timestamp": at, "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_use", "id": id, "name": "AskUserQuestion", "input": args},
		}}}
		data, _ := json.Marshal(record)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if os.IsNotExist(err) {
			os.MkdirAll(filepath.Dir(path), 0700)
			f, err = os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.Write(append(data, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	appendQuestion("native-call-1")
	time.Sleep(2 * time.Millisecond)
	if native := waitingQuestion(t, e, m.ID); native.QuestionID != q1.QuestionID {
		t.Fatalf("same native call changed identity: %s -> %s", q1.QuestionID, native.QuestionID)
	}
	// A different call with the same text AND timestamp is a different
	// question; the old hook must not make it look like the previous one.
	e.s.setLoadEvery(time.Hour)
	appendQuestion("native-call-2")
	if w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/reply", replyBody(q1, "不能回答第二问"), bearer); w.Code != http.StatusConflict {
		t.Fatalf("native Q2 accepted Q1: %d %s", w.Code, w.Body)
	}
	q2 := waitingQuestion(t, e, m.ID)
	if q2.QuestionID == q1.QuestionID {
		t.Fatal("distinct native calls share an identity")
	}
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/reply", replyBody(q2, "同意"), nil)
	// The option is chosen by its number (WF-09).
	waitNotificationInput(t, e, m.ID, "1")
}

// This helper is a separate test process, just as loomd hook is a separate
// process from serve. A mutex in serve alone cannot satisfy this regression.
func TestQuestionReplyHookProcess(t *testing.T) {
	t.Parallel()
	if os.Getenv("LOOM_REPLY_HOOK_CHILD") != "1" {
		return
	}
	fmt.Fprintln(os.Stdout, "hook-ready")
	if err := providers.ReceiveHook(os.Stdin); err != nil {
		t.Fatal(err)
	}
}

// Answer both terminal reads while the input connection is open.
func replyTestPTY(t *testing.T, terms []ptyd.Info, input func(ptyd.Request) error) *ptyd.Client {
	t.Helper()
	return fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "list":
			return ptyd.Response{OK: true, Terminals: terms}
		case "get":
			for i := range terms {
				if terms[i].ID == req.ID {
					return ptyd.Response{OK: true, Terminal: &terms[i]}
				}
			}
		case "input-agent":
			if err := input(req); err != nil {
				return ptyd.Response{Error: err.Error()}
			}
			return ptyd.Response{OK: true}
		}
		t.Errorf("unexpected reply PTY request %q for %q", req.Op, req.ID)
		return ptyd.Response{Error: "unexpected request"}
	})
}

func TestReplyRechecksSubmitDuringHello(t *testing.T) {
	s, m, term := managedInputFixture(t)
	ready := make(chan struct{})
	close(ready)
	s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
	options := []any{map[string]any{"label": "yes"}, map[string]any{"label": "no"}}
	notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "pair", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
		"questions": []any{map[string]any{"question": "A?", "options": options}, map[string]any{"question": "B?", "options": options}}}})
	e, err := s.agents.load(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	id := itemID(questionIdentity(m, e.snap.Agents[0]), 1)
	e.mu.Unlock()
	writes := make(chan string, 2)
	s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
		writes <- string(r.Data)
		return nil
	})
	old := askScreen
	t.Cleanup(func() { askScreen = old })
	bar := "← ☒ A ☐ B ✔ Submit →"
	askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
		screen := ptyd.Screen{Lines: []string{bar, "B?", "❯ 1. yes", "2. no"}}
		bar = "← ☐ A ☐ B ✔ Submit →" // the extra 1 would answer a different question
		return screen, nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /{run}", s.replyToQuestion)
	post := func() *httptest.ResponseRecorder {
		return boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "no"}, "")
	}
	w := post()
	if w.Code != http.StatusConflict || len(writes) != 0 {
		t.Fatalf("stale Submit: %d %s, writes=%d", w.Code, w.Body, len(writes))
	}
	assertNotSent(t, w, true)
	if w = post(); w.Code != http.StatusOK || len(writes) != 1 || <-writes != "2" {
		t.Fatalf("fresh reply: %d %s", w.Code, w.Body)
	}
}

func TestReplyMultiQuestionTwoStepReviewSubmit(t *testing.T) {
	q2Screen := ptyd.Screen{Lines: []string{"← ☒ A ☐ B ✔ Submit →", "B?", "❯ 1. yes", "2. no"}}
	reviewScreen := ptyd.Screen{Lines: []string{"← ☒ A ☒ B ✔ Submit →", "Review your answers", "❯ 1. Submit answers", "2. Cancel"}}
	q1Screen := ptyd.Screen{Lines: []string{"← ☒ A ☐ B ✔ Submit →", "A?", "❯ 1. yes", "2. no"}}

	setup := func(t *testing.T) (*Server, model.Manifest, ptyd.Info, string, *http.ServeMux) {
		t.Helper()
		s, m, term := managedInputFixture(t)
		ready := make(chan struct{})
		close(ready)
		s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
		options := []any{map[string]any{"label": "yes"}, map[string]any{"label": "no"}}
		notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "pair", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
			"questions": []any{map[string]any{"question": "A?", "options": options}, map[string]any{"question": "B?", "options": options}}}})
		e, err := s.agents.load(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		id := itemID(questionIdentity(m, e.snap.Agents[0]), 1)
		e.mu.Unlock()
		mux := http.NewServeMux()
		mux.HandleFunc("POST /{run}", s.replyToQuestion)
		return s, m, term, id, mux
	}

	t.Run("choice then Review screen then separate submit 1", func(t *testing.T) {
		s, m, term, id, mux := setup(t)
		var mu sync.Mutex
		var writes []string
		pollsAfterChoice := 0
		s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
			mu.Lock()
			writes = append(writes, string(r.Data))
			mu.Unlock()
			return nil
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(writes) == 0 {
				return q2Screen, nil
			}
			// Simulate Ink taking one poll tick to mount Review your answers.
			pollsAfterChoice++
			if pollsAfterChoice == 1 {
				return q2Screen, nil
			}
			return reviewScreen, nil
		}
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "no"}, "")
		if w.Code != http.StatusOK {
			t.Fatalf("reply: %d %s", w.Code, w.Body)
		}
		mu.Lock()
		want := []string{"2", "1"}
		got := append([]string(nil), writes...)
		mu.Unlock()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("PTY writes = %q, want %q (must be two separate writes)", got, want)
		}
		// While Review has not cleared yet, a duplicate direct review confirm
		// with the same InputAt must be deduped instead of double-sending '1'.
		base, _ := splitItemID(id)
		dup := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": itemID(base, 2), "text": reviewConfirmOption}, "")
		if dup.Code != http.StatusConflict {
			t.Fatalf("duplicate review confirm after auto-submit: %d %s", dup.Code, dup.Body)
		}
		assertNotSent(t, dup, true)
		mu.Lock()
		gotAfterDup := append([]string(nil), writes...)
		mu.Unlock()
		if !reflect.DeepEqual(gotAfterDup, want) {
			t.Fatalf("duplicate review confirm wrote extra bytes: %q", gotAfterDup)
		}
	})

	t.Run("review disappears during second write hello", func(t *testing.T) {
		s, m, term, id, mux := setup(t)
		var mu sync.Mutex
		var writes []string
		reviewReads := 0
		s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
			mu.Lock()
			writes = append(writes, string(r.Data))
			mu.Unlock()
			return nil
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(writes) == 0 {
				return q2Screen, nil
			}
			reviewReads++
			if reviewReads == 1 {
				return reviewScreen, nil // poll sees Review
			}
			return q1Screen, nil // left Review before hello finished
		}
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "no"}, "")
		if w.Code != http.StatusOK {
			t.Fatalf("reply: %d %s", w.Code, w.Body)
		}
		mu.Lock()
		defer mu.Unlock()
		want := []string{"2"}
		if !reflect.DeepEqual(writes, want) {
			t.Fatalf("PTY writes = %q, want %q (submit 1 must be aborted when Review disappears)", writes, want)
		}
	})

	t.Run("user intervenes before review submit", func(t *testing.T) {
		s, m, term, id, mux := setup(t)
		var mu sync.Mutex
		var writes []string
		baseInputAt := time.Now().UTC().Add(-time.Second)
		currentTerm := term
		currentTerm.InputAt = baseInputAt
		getsAfterWrite := 0
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{currentTerm}}
			case "get":
				if len(writes) > 0 {
					getsAfterWrite++
					if getsAfterWrite >= 2 {
						// User typed after Q2 write while waiting for Review.
						currentTerm.InputAt = baseInputAt.Add(2 * time.Second)
					}
				}
				cp := currentTerm
				return ptyd.Response{OK: true, Terminal: &cp}
			case "input-agent":
				writes = append(writes, string(req.Data))
				currentTerm.InputAt = baseInputAt.Add(time.Second)
				return ptyd.Response{OK: true}
			}
			t.Errorf("unexpected PTY request %q", req.Op)
			return ptyd.Response{Error: "unexpected"}
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(writes) == 0 {
				return q2Screen, nil
			}
			return reviewScreen, nil
		}
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "no"}, "")
		if w.Code != http.StatusOK {
			t.Fatalf("reply: %d %s", w.Code, w.Body)
		}
		mu.Lock()
		defer mu.Unlock()
		want := []string{"2"}
		if !reflect.DeepEqual(writes, want) {
			t.Fatalf("PTY writes = %q, want %q (user key must suppress auto-submit 1)", writes, want)
		}
	})

	t.Run("subagent permission hook arriving after Q_last suppresses auto-submit 1", func(t *testing.T) {
		s, m, term, id, mux := setup(t)
		var mu sync.Mutex
		var writes []string
		hookSent := false
		s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
			mu.Lock()
			writes = append(writes, string(r.Data))
			mu.Unlock()
			return nil
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			sentQ2 := len(writes) > 0
			shouldInject := sentQ2 && !hookSent
			if shouldInject {
				hookSent = true
			}
			mu.Unlock()
			if !sentQ2 {
				return q2Screen, nil
			}
			if shouldInject {
				// A subagent PermissionRequest arrives during the Review poll window
				// while withFreshHookLock is released.
				notificationHook(t, m, "SubagentStart", map[string]any{"agent_id": "worker", "agent_type": "general-purpose"})
				notificationHook(t, m, "PermissionRequest", map[string]any{"agent_id": "worker", "tool_use_id": "p-race", "tool_name": "Bash"})
			}
			return reviewScreen, nil
		}
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "no"}, "")
		if w.Code != http.StatusOK {
			t.Fatalf("reply: %d %s", w.Code, w.Body)
		}
		mu.Lock()
		got := append([]string(nil), writes...)
		mu.Unlock()
		if !reflect.DeepEqual(got, []string{"2"}) {
			t.Fatalf("PTY writes = %q, want [\"2\"] (must not send '1' into pending PermissionRequest)", got)
		}
		base, _ := splitItemID(id)
		reviewID := itemID(base, 2)
		var claims map[string]string
		if err := store.Read(m.ID, "question-replies.json", &claims); err != nil {
			t.Fatalf("read claims: %v", err)
		}
		if strings.HasPrefix(claims[""], reviewID) {
			t.Fatalf("refused review auto-submit claimed reviewID: %v", claims)
		}
	})

	t.Run("uncertain review write error persists reviewID claim to block double-submit", func(t *testing.T) {
		s, m, term, id, mux := setup(t)
		var mu sync.Mutex
		var writes []string
		s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
			mu.Lock()
			writes = append(writes, string(r.Data))
			n := len(writes)
			mu.Unlock()
			if n == 2 {
				// Simulate daemon write error after exchange started (!isNotSent).
				return fmt.Errorf("short write on pty")
			}
			return nil
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(writes) == 0 {
				return q2Screen, nil
			}
			return reviewScreen, nil
		}
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "no"}, "")
		if w.Code == http.StatusOK {
			t.Fatalf("uncertain review write unexpectedly returned 200: %s", w.Body)
		}
		assertNotSent(t, w, false)

		base, _ := splitItemID(id)
		reviewID := itemID(base, 2)
		var claims map[string]string
		if err := store.Read(m.ID, "question-replies.json", &claims); err != nil {
			t.Fatalf("read claims: %v", err)
		}
		if claims[""] != reviewID {
			t.Fatalf("claims[\"\"] = %q, want %q persisted on uncertain review write", claims[""], reviewID)
		}
		// A second client clicking the #2 Review confirmation card must be deduped.
		dup := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": reviewID, "text": reviewConfirmOption}, "")
		if dup.Code != http.StatusConflict {
			t.Fatalf("second review confirm after uncertain error: %d %s", dup.Code, dup.Body)
		}
		assertNotSent(t, dup, true)
		mu.Lock()
		got := append([]string(nil), writes...)
		mu.Unlock()
		if !reflect.DeepEqual(got, []string{"2", "1"}) {
			t.Fatalf("PTY writes = %q, want [\"2\", \"1\"] (no double-send)", got)
		}
	})

	t.Run("mid-exchange context cancel still binds reviewID claim and acknowledges", func(t *testing.T) {
		s, m, term, id, mux := setup(t)
		reqCtx, cancelReq := context.WithCancel(context.Background())
		defer cancelReq()

		var mu sync.Mutex
		var writes []string
		baseInputAt := time.Now().UTC().Add(-time.Second)
		currentTerm := term
		currentTerm.InputAt = baseInputAt
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{currentTerm}}
			case "get":
				cp := currentTerm
				return ptyd.Response{OK: true, Terminal: &cp}
			case "input-agent":
				writes = append(writes, string(req.Data))
				if len(writes) == 1 {
					currentTerm.InputAt = baseInputAt.Add(time.Second)
				} else {
					// Cancel HTTP request ctx while ptyd exchange is completing '1'.
					cancelReq()
					currentTerm.InputAt = baseInputAt.Add(2 * time.Second)
				}
				return ptyd.Response{OK: true}
			}
			t.Errorf("unexpected PTY request %q", req.Op)
			return ptyd.Response{Error: "unexpected"}
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(writes) == 0 {
				return q2Screen, nil
			}
			return reviewScreen, nil
		}

		payload, _ := json.Marshal(map[string]string{"terminal": term.ID, "questionID": id, "text": "no"})
		req := httptest.NewRequest(http.MethodPost, "/"+m.ID, bytes.NewReader(payload)).WithContext(reqCtx)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		base, _ := splitItemID(id)
		reviewID := itemID(base, 2)
		wantClaim := reviewID + "@" + baseInputAt.Add(2*time.Second).UTC().Format(time.RFC3339Nano)
		var claims map[string]string
		if err := store.Read(m.ID, "question-replies.json", &claims); err != nil {
			t.Fatalf("read claims: %v", err)
		}
		if claims[""] != wantClaim {
			t.Fatalf("claims[\"\"] = %q, want %q", claims[""], wantClaim)
		}
		en, err := s.agents.entry(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		en.mu.Lock()
		seen := append([]string(nil), en.marks.WaitingSeen...)
		en.mu.Unlock()
		foundAck := false
		for _, sid := range seen {
			if sid == reviewID {
				foundAck = true
				break
			}
		}
		if !foundAck {
			t.Fatalf("reviewID %q not acknowledged in WaitingSeen %v after mid-exchange cancel", reviewID, seen)
		}
		// Duplicate direct review confirm with same InputAt must be deduped.
		dup := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": reviewID, "text": reviewConfirmOption}, "")
		if dup.Code != http.StatusConflict {
			t.Fatalf("duplicate review confirm after mid-exchange cancel: %d %s", dup.Code, dup.Body)
		}
		assertNotSent(t, dup, true)
	})

	t.Run("post-write GetContext failure suppresses auto-submit 1", func(t *testing.T) {
		s, m, term, id, mux := setup(t)
		var mu sync.Mutex
		var writes []string
		baseInputAt := time.Now().UTC().Add(-time.Second)
		currentTerm := term
		currentTerm.InputAt = baseInputAt
		getsAfterWrite := 0
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{currentTerm}}
			case "get":
				if len(writes) > 0 {
					getsAfterWrite++
					if getsAfterWrite == 1 {
						return ptyd.Response{Error: "temporary get failure"}
					}
				}
				cp := currentTerm
				return ptyd.Response{OK: true, Terminal: &cp}
			case "input-agent":
				writes = append(writes, string(req.Data))
				currentTerm.InputAt = baseInputAt.Add(time.Second)
				return ptyd.Response{OK: true}
			}
			t.Errorf("unexpected PTY request %q", req.Op)
			return ptyd.Response{Error: "unexpected"}
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(writes) == 0 {
				return q2Screen, nil
			}
			return reviewScreen, nil
		}
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "no"}, "")
		if w.Code != http.StatusOK {
			t.Fatalf("reply: %d %s", w.Code, w.Body)
		}
		mu.Lock()
		got := append([]string(nil), writes...)
		mu.Unlock()
		if !reflect.DeepEqual(got, []string{"2"}) {
			t.Fatalf("PTY writes = %q, want [\"2\"] (must not auto-submit without valid InputAt baseline)", got)
		}
	})

	t.Run("keyboard sequence change between Q_last write and post-write GetContext suppresses auto-submit 1", func(t *testing.T) {
		s, m, term, id, mux := setup(t)
		var mu sync.Mutex
		var writes []string
		baseInputAt := time.Now().UTC().Add(-time.Second)
		currentTerm := term
		currentTerm.InputAt = baseInputAt
		currentTerm.Keyboard = ptyd.KeyboardState{ID: "kbd-1", Seq: 7}
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{currentTerm}}
			case "get":
				cp := currentTerm
				return ptyd.Response{OK: true, Terminal: &cp}
			case "input-agent":
				writes = append(writes, string(req.Data))
				// Simulate a user keystroke arriving between input-agent returning
				// and the post-write GetContext: InputAt stays stable across later
				// Gets, only Keyboard.Seq exposes the user's attached input.
				currentTerm.InputAt = baseInputAt.Add(time.Second)
				currentTerm.Keyboard.Seq++
				return ptyd.Response{OK: true}
			}
			t.Errorf("unexpected PTY request %q", req.Op)
			return ptyd.Response{Error: "unexpected"}
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(writes) == 0 {
				return q2Screen, nil
			}
			return reviewScreen, nil
		}
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "no"}, "")
		if w.Code != http.StatusOK {
			t.Fatalf("reply: %d %s", w.Code, w.Body)
		}
		mu.Lock()
		got := append([]string(nil), writes...)
		mu.Unlock()
		if !reflect.DeepEqual(got, []string{"2"}) {
			t.Fatalf("PTY writes = %q, want [\"2\"] (keyboard seq change must suppress auto-submit 1)", got)
		}
	})

	t.Run("zero post-write InputAt after non-zero pre-write InputAt suppresses auto-submit 1", func(t *testing.T) {
		s, m, term, id, mux := setup(t)
		var mu sync.Mutex
		var writes []string
		currentTerm := term
		currentTerm.InputAt = time.Now().UTC().Add(-time.Second)
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{currentTerm}}
			case "get":
				cp := currentTerm
				return ptyd.Response{OK: true, Terminal: &cp}
			case "input-agent":
				writes = append(writes, string(req.Data))
				// Simulate missing/zeroed InputAt after write.
				currentTerm.InputAt = time.Time{}
				return ptyd.Response{OK: true}
			}
			t.Errorf("unexpected PTY request %q", req.Op)
			return ptyd.Response{Error: "unexpected"}
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(writes) == 0 {
				return q2Screen, nil
			}
			return reviewScreen, nil
		}
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "no"}, "")
		if w.Code != http.StatusOK {
			t.Fatalf("reply: %d %s", w.Code, w.Body)
		}
		mu.Lock()
		got := append([]string(nil), writes...)
		mu.Unlock()
		if !reflect.DeepEqual(got, []string{"2"}) {
			t.Fatalf("PTY writes = %q, want [\"2\"] (zero post-write InputAt must suppress auto-submit 1)", got)
		}
	})

	t.Run("keyboard sequence change during review poll suppresses auto-submit 1", func(t *testing.T) {
		s, m, term, id, mux := setup(t)
		var mu sync.Mutex
		var writes []string
		baseInputAt := time.Now().UTC().Add(-time.Second)
		currentTerm := term
		currentTerm.InputAt = baseInputAt
		currentTerm.Keyboard = ptyd.KeyboardState{ID: "kbd-2", Seq: 3}
		getsAfterWrite := 0
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{currentTerm}}
			case "get":
				if len(writes) > 0 {
					getsAfterWrite++
					if getsAfterWrite >= 2 {
						// Keyboard Seq changes during review poll even if InputAt does not.
						currentTerm.Keyboard.Seq++
					}
				}
				cp := currentTerm
				return ptyd.Response{OK: true, Terminal: &cp}
			case "input-agent":
				writes = append(writes, string(req.Data))
				currentTerm.InputAt = baseInputAt.Add(time.Second)
				return ptyd.Response{OK: true}
			}
			t.Errorf("unexpected PTY request %q", req.Op)
			return ptyd.Response{Error: "unexpected"}
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(writes) == 0 {
				return q2Screen, nil
			}
			return reviewScreen, nil
		}
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "no"}, "")
		if w.Code != http.StatusOK {
			t.Fatalf("reply: %d %s", w.Code, w.Body)
		}
		mu.Lock()
		got := append([]string(nil), writes...)
		mu.Unlock()
		if !reflect.DeepEqual(got, []string{"2"}) {
			t.Fatalf("PTY writes = %q, want [\"2\"] (keyboard seq change during poll must suppress auto-submit 1)", got)
		}
	})

	t.Run("reset arriving during review poll suppresses auto-submit 1", func(t *testing.T) {
		s, m, term, id, mux := setup(t)
		var mu sync.Mutex
		var writes []string
		resetDone := false
		s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
			mu.Lock()
			writes = append(writes, string(r.Data))
			mu.Unlock()
			return nil
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			sentQ2 := len(writes) > 0
			doReset := sentQ2 && !resetDone
			if doReset {
				resetDone = true
			}
			mu.Unlock()
			if !sentQ2 {
				return q2Screen, nil
			}
			if doReset {
				en, err := s.agents.entry(m.ID)
				if err != nil {
					t.Errorf("entry: %v", err)
				} else {
					en.mu.Lock()
					en.track.ResetAt = time.Now().UTC().Add(time.Minute)
					en.mu.Unlock()
				}
			}
			return reviewScreen, nil
		}
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "no"}, "")
		if w.Code != http.StatusOK {
			t.Fatalf("reply: %d %s", w.Code, w.Body)
		}
		mu.Lock()
		got := append([]string(nil), writes...)
		mu.Unlock()
		if !reflect.DeepEqual(got, []string{"2"}) {
			t.Fatalf("PTY writes = %q, want [\"2\"] (reset during review poll must suppress auto-submit 1)", got)
		}
	})
}

func TestReplyDirectReviewPageConfirmation(t *testing.T) {
	reviewScreen := ptyd.Screen{Lines: []string{"← ☒ A ☒ B ✔ Submit →", "Review your answers", "❯ 1. Submit answers", "2. Cancel"}}
	q2Screen := ptyd.Screen{Lines: []string{"← ☒ A ☐ B ✔ Submit →", "B?", "❯ 1. yes", "2. no"}}

	setup := func(t *testing.T, multiLast bool) (*Server, model.Manifest, ptyd.Info, string) {
		t.Helper()
		s, m, term := managedInputFixture(t)
		ready := make(chan struct{})
		close(ready)
		s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
		options := []any{map[string]any{"label": "yes"}, map[string]any{"label": "no"}}
		notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "pair", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
			"questions": []any{
				map[string]any{"question": "A?", "options": options},
				map[string]any{"question": "B?", "multiSelect": multiLast, "options": options},
			}}})
		e, err := s.agents.load(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		baseID := questionIdentity(m, e.snap.Agents[0])
		e.mu.Unlock()
		return s, m, term, baseID
	}

	t.Run("projects actionable review card and submits 1", func(t *testing.T) {
		s, m, term, baseID := setup(t, true) // multiSelect Q2 is already answered once on Review
		var mu sync.Mutex
		var writes []string
		s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
			mu.Lock()
			writes = append(writes, string(r.Data))
			mu.Unlock()
			return nil
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			return reviewScreen, nil
		}

		v, _, err := s.agents.teamWithInfo(m.ID, term.ID, &term, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(v.Asks) != 1 {
			t.Fatalf("asks = %+v, want 1", v.Asks)
		}
		ask := v.Asks[0]
		wantID := itemID(baseID, 2)
		if ask.QuestionID != wantID || ask.Index != 1 || ask.Count != 2 ||
			ask.Text != reviewConfirmText || !reflect.DeepEqual(ask.Options, []string{reviewConfirmOption}) ||
			ask.OptionNotes != nil || ask.Multi || ask.Preview || ask.TerminalOnly != "" {
			t.Fatalf("review ask projection mismatch: %+v", ask)
		}

		mux := http.NewServeMux()
		mux.HandleFunc("POST /{run}", s.replyToQuestion)

		// Free text is rejected on the review step before any write.
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": wantID, "text": "其他"}, "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("non-confirm text on review: %d %s", w.Code, w.Body)
		}
		assertNotSent(t, w, true)

		// Clicking "提交答案" sends '1' to confirm submission.
		w = boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": wantID, "text": reviewConfirmOption}, "")
		if w.Code != http.StatusOK {
			t.Fatalf("review confirm reply: %d %s", w.Code, w.Body)
		}
		mu.Lock()
		defer mu.Unlock()
		if !reflect.DeepEqual(writes, []string{"1"}) {
			t.Fatalf("writes = %q, want [\"1\"]", writes)
		}
	})

	t.Run("rejects review confirm if terminal leaves Review during hello", func(t *testing.T) {
		s, m, term, baseID := setup(t, false)
		var writes []string
		s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
			writes = append(writes, string(r.Data))
			return nil
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		calls := 0
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			calls++
			if calls == 1 {
				return reviewScreen, nil
			}
			return q2Screen, nil
		}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /{run}", s.replyToQuestion)
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": itemID(baseID, 2), "text": reviewConfirmOption}, "")
		if w.Code != http.StatusConflict || len(writes) != 0 {
			t.Fatalf("stale review confirm: %d %s, writes=%q", w.Code, w.Body, writes)
		}
		assertNotSent(t, w, true)
	})

	t.Run("refuses review confirm when permission request is pending", func(t *testing.T) {
		s, m, term, baseID := setup(t, false)
		notificationHook(t, m, "SubagentStart", map[string]any{"agent_id": "worker", "agent_type": "general-purpose"})
		notificationHook(t, m, "PermissionRequest", map[string]any{"agent_id": "worker", "tool_use_id": "p1", "tool_name": "Read"})
		var writes []string
		s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
			writes = append(writes, string(r.Data))
			return nil
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			return reviewScreen, nil
		}
		v, _, err := s.agents.teamWithInfo(m.ID, term.ID, &term, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		foundReview := false
		for _, ask := range v.Asks {
			if ask.QuestionID == itemID(baseID, 2) {
				foundReview = true
				if ask.TerminalOnly != errRemotePermission.Error() {
					t.Fatalf("review TerminalOnly = %q, want %q", ask.TerminalOnly, errRemotePermission.Error())
				}
			}
		}
		if !foundReview {
			t.Fatalf("review ask not found in %+v", v.Asks)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /{run}", s.replyToQuestion)
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": itemID(baseID, 2), "text": reviewConfirmOption}, "")
		if w.Code != http.StatusConflict || len(writes) != 0 {
			t.Fatalf("review confirm beside permission: %d %s, writes=%q", w.Code, w.Body, writes)
		}
		assertNotSent(t, w, true)
	})
}

func TestReplyClaudePreviewAndCustomTextSeparateWrites(t *testing.T) {
	t.Run("preview option sends number then Enter in two writes", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		ready := make(chan struct{})
		close(ready)
		s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
		notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "prev1", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
			"questions": []any{map[string]any{"question": "哪个实现？", "options": []any{
				map[string]any{"label": "A", "preview": "func A() {}"},
				map[string]any{"label": "B", "preview": "func B() {}"},
			}}}}})
		e, err := s.agents.load(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		id := questionIdentity(m, e.snap.Agents[0])
		e.mu.Unlock()
		var writes []string
		s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
			writes = append(writes, string(r.Data))
			return nil
		})
		mux := http.NewServeMux()
		mux.HandleFunc("POST /{run}", s.replyToQuestion)
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "B"}, "")
		if w.Code != http.StatusOK {
			t.Fatalf("preview reply: %d %s", w.Code, w.Body)
		}
		want := []string{"2", "\r"}
		if !reflect.DeepEqual(writes, want) {
			t.Fatalf("preview writes = %q, want %q", writes, want)
		}
	})

	t.Run("custom text sends digit, paste, Enter in three writes", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		ready := make(chan struct{})
		close(ready)
		s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
		askQuestion(t, m, "custom1")
		e, err := s.agents.load(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		id := questionIdentity(m, e.snap.Agents[0])
		e.mu.Unlock()
		var writes []string
		s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
			writes = append(writes, string(r.Data))
			return nil
		})
		mux := http.NewServeMux()
		mux.HandleFunc("POST /{run}", s.replyToQuestion)
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "custom answer"}, "")
		if w.Code != http.StatusOK {
			t.Fatalf("custom text reply: %d %s", w.Code, w.Body)
		}
		want := []string{"3", "\x1b[200~custom answer\x1b[201~", "\r"}
		if !reflect.DeepEqual(writes, want) {
			t.Fatalf("custom text writes = %q, want %q", writes, want)
		}
	})

	t.Run("custom text aborts paste and Enter if user types after digit", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		ready := make(chan struct{})
		close(ready)
		s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
		askQuestion(t, m, "custom-intervene")
		e, err := s.agents.load(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		id := questionIdentity(m, e.snap.Agents[0])
		e.mu.Unlock()

		var mu sync.Mutex
		var writes []string
		baseInputAt := time.Now().UTC().Add(-time.Second)
		currentTerm := term
		currentTerm.InputAt = baseInputAt
		getsAfterWrite := 0
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{currentTerm}}
			case "get":
				if len(writes) > 0 {
					getsAfterWrite++
					if getsAfterWrite >= 2 {
						// User typed in the terminal between digit '3' and paste.
						currentTerm.InputAt = baseInputAt.Add(2 * time.Second)
					}
				}
				cp := currentTerm
				return ptyd.Response{OK: true, Terminal: &cp}
			case "input-agent":
				writes = append(writes, string(req.Data))
				currentTerm.InputAt = baseInputAt.Add(time.Second)
				return ptyd.Response{OK: true}
			}
			t.Errorf("unexpected PTY request %q", req.Op)
			return ptyd.Response{Error: "unexpected"}
		})
		mux := http.NewServeMux()
		mux.HandleFunc("POST /{run}", s.replyToQuestion)
		w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "custom answer"}, "")
		if w.Code != http.StatusConflict {
			t.Fatalf("intervened custom text: %d %s", w.Code, w.Body)
		}
		assertNotSent(t, w, false)
		mu.Lock()
		defer mu.Unlock()
		if !reflect.DeepEqual(writes, []string{"3"}) {
			t.Fatalf("writes after user intervention = %q, want [\"3\"]", writes)
		}
	})
}

func TestReplyIntermediateQuestionWaitsForNextQuestionBeforeReturning(t *testing.T) {
	s, m, term := managedInputFixture(t)
	ready := make(chan struct{})
	close(ready)
	s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
	options := []any{map[string]any{"label": "yes"}, map[string]any{"label": "no"}}
	notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "pair", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
		"questions": []any{map[string]any{"question": "A?", "options": options}, map[string]any{"question": "B?", "options": options}}}})
	e, err := s.agents.load(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	baseID := questionIdentity(m, e.snap.Agents[0])
	e.mu.Unlock()

	q1Screen := ptyd.Screen{Lines: []string{"← ☐ A ☐ B ✔ Submit →", "A?", "❯ 1. yes", "2. no"}}
	q2Screen := ptyd.Screen{Lines: []string{"← ☒ A ☐ B ✔ Submit →", "B?", "❯ 1. yes", "2. no"}}

	var mu sync.Mutex
	var writes []string
	pollsAfterWrite := 0
	s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
		mu.Lock()
		writes = append(writes, string(r.Data))
		mu.Unlock()
		return nil
	})
	old := askScreen
	t.Cleanup(func() { askScreen = old })
	askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(writes) == 0 {
			return q1Screen, nil
		}
		pollsAfterWrite++
		if pollsAfterWrite < 3 {
			return q1Screen, nil
		}
		return q2Screen, nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /{run}", s.replyToQuestion)
	w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": baseID, "text": "yes"}, "")
	if w.Code != http.StatusOK {
		t.Fatalf("intermediate reply: %d %s", w.Code, w.Body)
	}
	mu.Lock()
	gotPolls := pollsAfterWrite
	gotWrites := append([]string(nil), writes...)
	mu.Unlock()
	if gotPolls < 3 {
		t.Fatalf("returned before Q2 painted on screen: pollsAfterWrite = %d, want >= 3", gotPolls)
	}
	if !reflect.DeepEqual(gotWrites, []string{"1"}) {
		t.Fatalf("writes = %q, want [\"1\"]", gotWrites)
	}
	// Immediately after /reply returns, the view must project Q2, not stale Q1.
	v, _, err := s.agents.teamWithInfo(m.ID, term.ID, &term, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Asks) != 1 || v.Asks[0].Index != 1 || v.Asks[0].QuestionID != itemID(baseID, 1) {
		t.Fatalf("post-reply view did not advance to Q2: %+v", v.Asks)
	}
}

func TestQuestionReplyHoldsHookLockThroughPTYWrite(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	askQuestion(t, m, "q1")
	q := waitingQuestion(t, e, m.ID)
	terms, err := e.s.PTY.List()
	if err != nil {
		t.Fatal(err)
	}
	writing, release := make(chan struct{}), make(chan struct{})
	var writingOnce, releaseOnce sync.Once
	allowWrite := func() { releaseOnce.Do(func() { close(release) }) }
	// Use the real run state with a controlled PTY transport; production
	// execution writes each discrete key step to the fake CLI's PTY under
	// the same hook lock.
	var writeMu sync.Mutex
	var writeChunks []string
	client := replyTestPTY(t, terms, func(req ptyd.Request) error {
		writingOnce.Do(func() { close(writing) })
		<-release
		writeMu.Lock()
		writeChunks = append(writeChunks, string(req.Data))
		writeMu.Unlock()
		return e.s.PTY.InputAgent(req.ID, req.Run, req.Launch, req.Data, req.User == nil || *req.User)
	})
	t.Cleanup(allowWrite)
	s := &Server{PTY: client, agents: e.s.agents}
	data, _ := json.Marshal(replyBody(q, "Q1 的原子回复"))
	r := httptest.NewRequest(http.MethodPost, "/api/agents/"+m.ID+"/reply", bytes.NewReader(data))
	r.SetPathValue("run", m.ID)
	w := httptest.NewRecorder()
	replied := make(chan struct{})
	go func() { defer close(replied); s.replyToQuestion(w, r) }()
	select {
	case <-writing:
	case <-time.After(3 * time.Second):
		t.Fatal("reply never reached PTY write")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestQuestionReplyHookProcess$")
	cmd.Env = append(os.Environ(), "LOOM_REPLY_HOOK_CHILD=1", "LOOM_RUN_ID="+m.ID, "LOOM_LAUNCH_ID="+m.LaunchID)
	cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"hook_event_name":"PermissionRequest","session_id":%q,"tool_use_id":"q2","tool_name":"Read"}`, m.RootSessionID))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	hooked := make(chan error, 1)
	go func() { hooked <- cmd.Wait() }()
	t.Cleanup(func() { cmd.Process.Kill() })
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "hook-ready\n" {
		t.Fatalf("hook helper not ready: %q %v", line, err)
	}
	select {
	case err := <-hooked:
		t.Fatalf("hook advanced Q2 between validation and PTY write: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	allowWrite()
	select {
	case <-replied:
	case <-time.After(3 * time.Second):
		t.Fatal("reply deadlocked with hook")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("atomic reply: %d %s", w.Code, w.Body)
	}
	select {
	case err := <-hooked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("hook did not resume after reply")
	}
	waitNotificationInput(t, e, m.ID, "3\x1b[200~Q1 的原子回复\x1b[201~\r")
	writeMu.Lock()
	gotChunks := append([]string(nil), writeChunks...)
	writeMu.Unlock()
	wantChunks := []string{"3", "\x1b[200~Q1 的原子回复\x1b[201~", "\r"}
	if !reflect.DeepEqual(gotChunks, wantChunks) {
		t.Fatalf("custom text PTY chunks = %q, want %q", gotChunks, wantChunks)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/reply", replyBody(q, "迟到的 Q1"), bearer); w.Code != http.StatusConflict {
		t.Fatalf("Q1 accepted after serialized Q2 hook: %d %s", w.Code, w.Body)
	}
}

// D69 / review WF-2: a permission dialog never takes a remote answer, and
// when the terminal holds several waiting dialogs a key could land on any of
// them (Claude shows them one at a time; a worker's permission appears in the
// lead's terminal). Both are refused before any claim or PTY write.
// BG1-02: the lead's own permission dialog can sit in front of a question the
// transcript already shows (measured: "1" then approves Bash). BG1-03: a key
// typed into the terminal is no answer to a permission dialog.
func TestQuestionReplyRefusesPermissionAndQueuedDialogs(t *testing.T) {
	if isolate(t) {
		return
	}
	bash := map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}}
	worker := func(m model.Manifest) {
		notificationHook(t, m, "SubagentStart", map[string]any{"agent_id": "worker-1", "agent_type": "general-purpose"})
		notificationHook(t, m, "PermissionRequest", map[string]any{"agent_id": "worker-1", "tool_use_id": "wp1", "tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	}
	for _, c := range []struct {
		name  string
		setup func(e *env, repo string, m model.Manifest)
		key   bool // a key typed into the terminal after the dialogs appeared
		want  string
	}{
		{"permission", func(e *env, repo string, m model.Manifest) { permissionQuestion(t, m, "p1") }, false, "权限请求"},
		{"permission after a key in the terminal", func(e *env, repo string, m model.Manifest) { permissionQuestion(t, m, "p1") }, true, "权限请求"},
		{"question with a worker permission queued", func(e *env, repo string, m model.Manifest) { worker(m); askQuestion(t, m, "q1") }, false, "权限请求"},
		{"two questions queued", func(e *env, repo string, m model.Manifest) {
			notificationHook(t, m, "SubagentStart", map[string]any{"agent_id": "worker-1", "agent_type": "general-purpose"})
			notificationHook(t, m, "PreToolUse", map[string]any{"agent_id": "worker-1", "tool_use_id": "wq1", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
				"questions": []any{map[string]any{"question": "worker 的问题", "options": []any{map[string]any{"label": "同意"}}}}}})
			askQuestion(t, m, "q1")
		}, false, "多个"},
		{"question with a worker permission queued after a key", func(e *env, repo string, m model.Manifest) { worker(m); askQuestion(t, m, "q1") }, true, "权限请求"},
		{"transcript question behind the lead's Bash permission", func(e *env, repo string, m model.Manifest) {
			record := map[string]any{"type": "assistant", "timestamp": time.Now().UTC().Add(-time.Second), "message": map[string]any{"content": []any{
				map[string]any{"type": "tool_use", "id": "toolu_bash", "name": "Bash", "input": map[string]any{"command": "rm -rf build"}},
				map[string]any{"type": "tool_use", "id": "toolu_ask", "name": "AskUserQuestion", "input": map[string]any{"questions": []any{
					map[string]any{"question": "要继续吗？", "options": []any{map[string]any{"label": "同意"}, map[string]any{"label": "拒绝"}}}}}},
			}}}
			data, _ := json.Marshal(record)
			write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(repo), m.RootSessionID+".jsonl"), string(data)+"\n")
			notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "toolu_bash", "tool_name": "Bash", "tool_input": bash["tool_input"]})
			notificationHook(t, m, "PermissionRequest", bash)
		}, false, "权限请求"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := notificationEnv(t)
			a, _ := e.repos()
			ws := e.workspace(a)
			term, m := notificationAgent(t, e, ws, a)
			c.setup(e, a, m)
			var snapshot struct {
				Waiting []attentionQuestion `json:"waiting"`
			}
			var q attentionQuestion
			for deadline := time.Now().Add(5 * time.Second); q.QuestionID == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				e.api(http.MethodGet, "/api/attention", nil, &snapshot)
				for _, w := range snapshot.Waiting {
					if w.Run == m.ID && (strings.HasPrefix(c.name, "permission") || w.Kind == "question" && w.Agent == "") {
						q = w
					}
				}
			}
			if q.QuestionID == "" {
				t.Fatalf("no target question: %+v", snapshot.Waiting)
			}
			if c.key {
				time.Sleep(2 * time.Millisecond)
				e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "\x1b[B"}, nil)
				waitNotificationInput(t, e, m.ID, "\x1b[B")
			}
			for _, text := range []string{"同意", "1", "不要这样做"} {
				w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/reply", replyBody(q, text), bearer)
				if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), c.want) || !strings.Contains(w.Body.String(), "终端") {
					t.Fatalf("%q was not refused: %d %s", text, w.Code, w.Body)
				}
			}
			want := ""
			if c.key {
				want = "\x1b[B"
			}
			waitNotificationInput(t, e, m.ID, want)
			var claims map[string]string
			if err := store.Read(m.ID, "question-replies.json", &claims); err == nil && len(claims) != 0 {
				t.Fatalf("a refused reply claimed the question: %v", claims)
			}
		})
	}
}

// Review WF-4: the card says when a question is multiSelect, so the page
// offers no option buttons for it.
func TestAgentCardMarksMultiSelectQuestions(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "m1", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
		"questions": []any{map[string]any{"question": "选哪些？", "multiSelect": true, "options": []any{map[string]any{"label": "A"}, map[string]any{"label": "B"}}}}}})
	q := waitingQuestion(t, e, m.ID)
	if card := cardOf(t, e, ws, m.ID); card.Ask == nil || !card.Ask.Multi {
		t.Fatalf("multiSelect not on the card: %+v", card.Ask)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/reply", replyBody(q, "A"), bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "终端") {
		t.Fatalf("multiSelect answered remotely: %d %s", w.Code, w.Body)
	}
	waitNotificationInput(t, e, m.ID, "")
}

// BG1-20, measured on Codex 0.163.0-alpha.5 with approval_policy on-request:
// a response with exec_command then request_user_input puts both calls in the
// rollout at once, so loom's Ask is the question, while the terminal shows the
// command's approval dialog, and "1" there approved the command. Codex has
// no hook that would tell loom about that dialog, so a Codex launch that does
// not bypass approvals takes no remote answer (D69); the default launch
// (--dangerously-bypass-approvals-and-sandbox) still does.
func TestCodexReplyRefusedUnlessApprovalsAreBypassed(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, c := range []struct {
		name string
		args []string
		code int
		keys string
	}{
		{"default launch bypasses approvals", nil, http.StatusOK, "1"},
		{"sandbox profile", []string{"--sandbox", "workspace-write"}, http.StatusConflict, ""},
		{"approval policy override", []string{"-c", `approval_policy="on-request"`}, http.StatusConflict, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := startCodexAgentArgs(t, false, c.args)
			a.working()
			a.record("response_item", map[string]any{"type": "function_call", "name": "exec_command", "call_id": "exec-1", "arguments": `{"cmd":"touch x"}`})
			a.record("response_item", map[string]any{"type": "function_call", "name": "request_user_input", "call_id": "ask-1",
				"arguments": `{"questions":[{"id":"pick","question":"选哪个？","options":[{"label":"甲"},{"label":"乙"}]}]}`})
			a.waitState("waiting")
			q := waitingQuestion(t, a.e, a.run)
			w := a.e.do(http.MethodPost, "/api/agents/"+a.run+"/reply", replyBody(q, "甲"), bearer)
			if w.Code != c.code || c.code == http.StatusConflict && !strings.Contains(w.Body.String(), "审批") {
				t.Fatalf("reply: %d %s", w.Code, w.Body)
			}
			// A refusal happens before any write; an accepted key reaches the
			// fake CLI's capture file shortly after the request returns.
			got, _ := os.ReadFile(a.ptyLog)
			for end := time.Now().Add(3 * time.Second); string(got) != c.keys && c.keys != "" && time.Now().Before(end); got, _ = os.ReadFile(a.ptyLog) {
				time.Sleep(20 * time.Millisecond)
			}
			if string(got) != c.keys {
				t.Fatalf("PTY got %q, want %q", got, c.keys)
			}
		})
	}
}

// BG1-21: every remote entry learns, from the same rule /reply applies,
// which questions only the terminal can answer, so the Mac notification,
// the menu-bar panel and the page offer no reply that can only fail.
func TestTerminalOnlyQuestionsAreMarkedForEveryEntry(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, c := range []struct {
		name  string
		setup func(m model.Manifest)
		want  string // substring of terminalOnly; "" = answerable remotely
	}{
		{"question", func(m model.Manifest) { askQuestion(t, m, "q1") }, ""},
		{"permission", func(m model.Manifest) { permissionQuestion(t, m, "p1") }, "权限请求"},
		{"multiSelect", func(m model.Manifest) {
			notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "m1", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
				"questions": []any{map[string]any{"question": "选哪些？", "multiSelect": true, "options": []any{map[string]any{"label": "A"}, map[string]any{"label": "B"}}}}}})
		}, "多选"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := notificationEnv(t)
			a, _ := e.repos()
			ws := e.workspace(a)
			_, m := notificationAgent(t, e, ws, a)
			c.setup(m)
			q := waitingQuestion(t, e, m.ID)
			card := cardOf(t, e, ws, m.ID)
			if card.Ask == nil {
				t.Fatal("no card ask")
			}
			for entry, got := range map[string]string{"attention": q.TerminalOnly, "card": card.Ask.TerminalOnly} {
				if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
					t.Errorf("%s terminalOnly = %q, want %q", entry, got, c.want)
				}
			}
			// The mark is exactly /reply's verdict.
			w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/reply", replyBody(q, "A"), bearer)
			if refused := w.Code != http.StatusOK; refused != (c.want != "") || refused && !strings.Contains(w.Body.String(), q.TerminalOnly) {
				t.Errorf("reply %d %s disagrees with terminalOnly %q", w.Code, w.Body, q.TerminalOnly)
			}
		})
	}
}

// FT76-02: the notes under each option reach the card and /api/attention.
func TestOptionNotesReachEveryEntry(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "q1", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
		"questions": []any{map[string]any{"question": "超时怎么办？", "options": []any{
			map[string]any{"label": "重试", "description": "再请求一次"}, map[string]any{"label": "降级", "description": "返回缓存结果"}}}}}})
	want := []string{"再请求一次", "返回缓存结果"}
	if q := waitingQuestion(t, e, m.ID); !reflect.DeepEqual(q.OptionNotes, want) {
		t.Fatalf("attention notes = %q", q.OptionNotes)
	}
	if card := cardOf(t, e, ws, m.ID); card.Ask == nil || !reflect.DeepEqual(card.Ask.OptionNotes, want) {
		t.Fatalf("card notes = %+v", card.Ask)
	}
}

func TestOptionPreviewsReachEveryEntryAndOmitWhenAbsent(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("multi-line previews round-trip", func(t *testing.T) {
		e := notificationEnv(t)
		a, _ := e.repos()
		ws := e.workspace(a)
		_, m := notificationAgent(t, e, ws, a)
		asciiPreview := "  +------+\n  | Grid |\n  +------+\n\tcols: 2"
		codePreview := "```go\nfunc serve() {\n\treturn\n}\n```"
		notificationHook(t, m, "PreToolUse", map[string]any{
			"tool_use_id": "q-prev",
			"tool_name":   "AskUserQuestion",
			"tool_input": map[string]any{
				"questions": []any{map[string]any{
					"question": "选哪种布局？",
					"options": []any{
						map[string]any{"label": "网格", "preview": asciiPreview},
						map[string]any{"label": "无预览"},
						map[string]any{"label": "代码", "preview": codePreview},
					},
				}},
			},
		})
		want := []string{asciiPreview, "", codePreview}
		if q := waitingQuestion(t, e, m.ID); !reflect.DeepEqual(q.OptionPreviews, want) {
			t.Fatalf("attention previews = %q, want %q", q.OptionPreviews, want)
		}
		if card := cardOf(t, e, ws, m.ID); card.Ask == nil || !card.Ask.Preview || !reflect.DeepEqual(card.Ask.OptionPreviews, want) {
			t.Fatalf("card previews = %+v, want %q", card.Ask, want)
		}
		w := e.do(http.MethodGet, "/api/agents/"+m.ID, nil, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("team view: %d %s", w.Code, w.Body)
		}
		var detail struct {
			Asks []askView `json:"asks"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || len(detail.Asks) != 1 || !reflect.DeepEqual(detail.Asks[0].OptionPreviews, want) {
			t.Fatalf("team view previews = %+v err=%v", detail.Asks, err)
		}
	})

	t.Run("omitted from JSON when absent", func(t *testing.T) {
		e := notificationEnv(t)
		a, _ := e.repos()
		ws := e.workspace(a)
		_, m := notificationAgent(t, e, ws, a)
		notificationHook(t, m, "PreToolUse", map[string]any{
			"tool_use_id": "q-plain",
			"tool_name":   "AskUserQuestion",
			"tool_input": map[string]any{
				"questions": []any{map[string]any{
					"question": "继续吗？",
					"options": []any{
						map[string]any{"label": "是"},
						map[string]any{"label": "否"},
					},
				}},
			},
		})
		waitingQuestion(t, e, m.ID)
		for _, path := range []string{"/api/attention", "/api/agents?ws=" + ws, "/api/agents/" + m.ID} {
			w := e.do(http.MethodGet, path, nil, bearer)
			if w.Code != http.StatusOK {
				t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
			}
			if strings.Contains(w.Body.String(), "optionPreviews") {
				t.Fatalf("GET %s unexpectedly included optionPreviews: %s", path, w.Body)
			}
		}
	})

	t.Run("itemAsk preserves OptionPreviews", func(t *testing.T) {
		ask := &model.Ask{
			ID:   "q-multi",
			Kind: "question",
			Items: []model.AskItem{
				{Text: "一？", Options: []string{"A"}},
				{Text: "二？", Options: []string{"X", "Y"}, OptionPreviews: []string{"line1\nline2", ""}, Preview: true},
			},
		}
		got := itemAsk(ask, 1)
		if !got.Preview || !reflect.DeepEqual(got.OptionPreviews, []string{"line1\nline2", ""}) {
			t.Fatalf("itemAsk OptionPreviews = %+v", got)
		}
	})
}

// claudeDialog stands in for Claude Code's several-question dialog: it replays
// the keys the fake CLI received like the real one (a number answers and
// moves on, ← goes back, after the last question the review page, where 1
// submits) and shows the screen the real CLI showed in that state (captured
// from Claude Code 2.1.289, testdata/dialogs). A state that was not captured
// is an unreadable screen.
func claudeDialog(t *testing.T, e *env, run string, frozen *bool) {
	t.Helper()
	screens := map[string]string{"0---": "claude-q1.txt", "1x--": "claude-q2.txt", "0x--": "claude-back-to-q1.txt", "2xx-": "claude-q3.txt", "rxxx": "claude-review.txt"}
	var last []string
	old := askScreen
	t.Cleanup(func() { askScreen = old })
	askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
		if *frozen && last != nil {
			return ptyd.Screen{Lines: last}, nil
		}
		in, _ := os.ReadFile(filepath.Join(e.home, "input-"+run))
		k, answered, review, done, unknown := 0, []bool{false, false, false}, false, false, false
		for s := string(in); s != ""; {
			switch {
			case strings.HasPrefix(s, "\x1b[D"):
				k, review, s = max(k-1, 0), false, s[3:]
				continue
			case s[0] >= '1' && s[0] <= '9':
				if review {
					done = s[0] == '1'
				} else {
					answered[k] = true
					if k++; k == 3 {
						review = true
					}
				}
			default:
				unknown = true
			}
			s = s[1:]
		}
		state := strconv.Itoa(k)
		if review {
			state = "r"
		}
		for _, a := range answered {
			state += map[bool]string{true: "x", false: "-"}[a]
		}
		last = nil
		if name, ok := screens[state]; ok && !done && !unknown {
			b, err := os.ReadFile(filepath.Join("..", "agent", "providers", "testdata", "dialogs", name))
			if err != nil {
				t.Fatal(err)
			}
			last = strings.Split(string(b), "\n")
		}
		return ptyd.Screen{Lines: last}, nil
	}
}

// FT76-04 + BG158-01: a request with several questions is answered one
// question at a time, and the question is the one the terminal shows —
// read from the screen, so an answer or a move made in the terminal is
// followed, and a click on the question the user already left sends
// nothing. Keys measured on Claude Code 2.1.289 (the last answer adds "1",
// "Submit answers", once every other question has one).
func TestSeveralQuestionsFollowTheScreen(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	// A real dialog repaints after consuming a key. The ordinary capture-only
	// fake prints nothing, so a view read between PTY.Input and the capture
	// write can cache the old question forever (no later OutputAt change).
	write(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), `#!/bin/bash
stty raw -echo
printf notify-ready
while IFS= read -r -n 1 key; do
  printf '%s' "$key" >> "$HOME/input-$LOOM_RUN_ID"
  printf .
done
`)
	a, _ := e.repos()
	ws := e.workspace(a)
	q := func(text string, multi bool, labels ...string) map[string]any {
		opts := []any{}
		for _, l := range labels {
			opts = append(opts, map[string]any{"label": l})
		}
		return map[string]any{"question": text, "multiSelect": multi, "options": opts}
	}
	start := func(multiLast bool) (terminalView, model.Manifest, *bool) {
		term, m := notificationAgent(t, e, ws, a)
		frozen := new(bool)
		claudeDialog(t, e, m.ID, frozen)
		notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "q3", "tool_name": "AskUserQuestion", "tool_input": map[string]any{"questions": []any{
			q("Which module should change?", false, "api", "web"), q("Add a feature flag?", false, "yes", "no"), q("Where do the tests go?", multiLast, "unit", "e2e")}}})
		return term, m, frozen
	}
	shown := func(m model.Manifest, want string) attentionQuestion {
		t.Helper()
		var got attentionQuestion
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if got = waitingQuestion(t, e, m.ID); got.Question == want || time.Now().After(end) {
				break
			}
		}
		if got.Question != want {
			t.Fatalf("shown %q, want %q", got.Question, want)
		}
		return got
	}
	reply := func(m model.Manifest, q attentionQuestion, text string, code int, reason string) {
		t.Helper()
		w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/reply", replyBody(q, text), bearer)
		if w.Code != code || !strings.Contains(w.Body.String(), reason) {
			t.Fatalf("reply %q: %d %s, want %d %q", text, w.Code, w.Body, code, reason)
		}
	}

	t.Run("answers, a move in the terminal, submit", func(t *testing.T) {
		term, m, _ := start(false)
		q1 := shown(m, "第 1/3 题：Which module should change?")
		if card := cardOf(t, e, ws, m.ID); card.Ask == nil || card.Ask.Index != 0 || card.Ask.Count != 3 {
			t.Fatalf("card = %+v", card.Ask)
		}
		reply(m, q1, "web", http.StatusOK, "sent")
		waitNotificationInput(t, e, m.ID, "2")
		q2 := shown(m, "第 2/3 题：Add a feature flag?")
		if !q2.Unread || q1.QuestionID == q2.QuestionID {
			t.Fatalf("answering item 1 consumed item 2's reminder: %+v %+v", q1, q2)
		}
		// The page still showing question 1 sends nothing to question 2.
		reply(m, q1, "api", http.StatusConflict, "第 2 题")
		// The user goes back with ← in the terminal: every entry follows,
		// and question 1 may be answered again.
		e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "\x1b[D"}, nil)
		waitNotificationInput(t, e, m.ID, "2\x1b[D")
		back := shown(m, "第 1/3 题：Which module should change?")
		reply(m, q2, "yes", http.StatusConflict, "第 1 题")
		reply(m, back, "web", http.StatusOK, "sent")
		waitNotificationInput(t, e, m.ID, "2\x1b[D2")
		q2 = shown(m, "第 2/3 题：Add a feature flag?")
		reply(m, q2, "yes", http.StatusOK, "sent")
		waitNotificationInput(t, e, m.ID, "2\x1b[D21")
		q3 := shown(m, "第 3/3 题：Where do the tests go?")
		reply(m, q3, "unit", http.StatusOK, "sent")
		waitNotificationInput(t, e, m.ID, "2\x1b[D2111")
	})
	t.Run("a second click before the screen repaints", func(t *testing.T) {
		_, m, frozen := start(false)
		q1 := shown(m, "第 1/3 题：Which module should change?")
		*frozen = true
		reply(m, q1, "web", http.StatusOK, "sent")
		if same := shown(m, "第 1/3 题：Which module should change?"); same.Unread {
			t.Fatalf("successful reply retained the current item's reminder: %+v", same)
		}
		reply(m, q1, "web", http.StatusConflict, "已提交回复")
		waitNotificationInput(t, e, m.ID, "2")
	})
	t.Run("an unreadable screen sends nothing", func(t *testing.T) {
		term, m, _ := start(false)
		q1 := shown(m, "第 1/3 题：Which module should change?")
		e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "x"}, nil) // a state never captured
		waitNotificationInput(t, e, m.ID, "x")
		reply(m, q1, "web", http.StatusConflict, "看不清")
		waitNotificationInput(t, e, m.ID, "x")
		if card := cardOf(t, e, ws, m.ID); card.Ask == nil || !strings.Contains(card.Ask.TerminalOnly, "看不清") {
			t.Fatalf("card = %+v", card.Ask)
		}
	})
	t.Run("a multiSelect question and the rest stay in the terminal", func(t *testing.T) {
		_, m, _ := start(true)
		reply(m, shown(m, "第 1/3 题：Which module should change?"), "web", http.StatusOK, "sent")
		waitNotificationInput(t, e, m.ID, "2")
		reply(m, shown(m, "第 2/3 题：Add a feature flag?"), "yes", http.StatusOK, "sent")
		waitNotificationInput(t, e, m.ID, "21")
		q3 := shown(m, "第 3/3 题：Where do the tests go?")
		if !strings.Contains(q3.TerminalOnly, "从这一题起") {
			t.Fatalf("multiSelect answered remotely: %+v", q3)
		}
		reply(m, q3, "unit", http.StatusBadRequest, "从这一题起")
		waitNotificationInput(t, e, m.ID, "21")
	})
}

// FT76-03: the composer answers a waiting question only when /reply can type
// it as one answer: the card says when options carry previews and how many
// questions the request asks.
func TestAgentCardSaysPreviewAndQuestionCount(t *testing.T) {
	if isolate(t) {
		return
	}
	opt := func(label string, preview bool) map[string]any {
		o := map[string]any{"label": label}
		if preview {
			o["preview"] = "```go\nfunc " + label + "() {}\n```"
		}
		return o
	}
	for _, tc := range []struct {
		name      string
		questions []any
		preview   bool
		count     int
	}{
		{"plain", []any{map[string]any{"question": "改测试吗？", "options": []any{opt("要", false), opt("不要", false)}}}, false, 1},
		{"previews", []any{map[string]any{"question": "哪个实现？", "options": []any{opt("A", true), opt("B", true)}}}, true, 1},
		{"two questions", []any{map[string]any{"question": "一？", "options": []any{opt("A", false)}}, map[string]any{"question": "二？", "options": []any{opt("B", false)}}}, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := notificationEnv(t)
			a, _ := e.repos()
			ws := e.workspace(a)
			_, m := notificationAgent(t, e, ws, a)
			notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "q1", "tool_name": "AskUserQuestion", "tool_input": map[string]any{"questions": tc.questions}})
			waitingQuestion(t, e, m.ID)
			if card := cardOf(t, e, ws, m.ID); card.Ask == nil || card.Ask.Preview != tc.preview || card.Ask.Questions != tc.count {
				t.Fatalf("card ask: %+v", card.Ask)
			}
		})
	}
}

func TestAgentReplyPreWriteRefusalsSetNotSent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	term, m := notificationAgent(t, e, ws, a)

	// Stale/empty questionID -> 409 with notSent:true.
	w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/reply", map[string]any{
		"terminal": term.ID, "agent": "", "questionID": "", "text": "yes",
	}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("empty questionID status = %d %s", w.Code, w.Body)
	}
	assertNotSent(t, w, true)

	// Stale question when agent is not waiting -> 409 with notSent:true.
	w = e.do(http.MethodPost, "/api/agents/"+m.ID+"/reply", map[string]any{
		"terminal": term.ID, "agent": "", "questionID": "nonexistent-q", "text": "yes",
	}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("stale question status = %d %s", w.Code, w.Body)
	}
	assertNotSent(t, w, true)

	// Permission ask (terminalOnly refusal) -> 409 with notSent:true.
	notificationHook(t, m, "PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf /tmp/x"}})
	q := waitingQuestion(t, e, m.ID)
	w = e.do(http.MethodPost, "/api/agents/"+m.ID+"/reply", map[string]any{
		"terminal": term.ID, "agent": "", "questionID": q.QuestionID, "text": "1",
	}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("terminalOnly status = %d %s, want 409", w.Code, w.Body)
	}
	assertNotSent(t, w, true)
}

func TestAgentReplyAndWriteUnlessWaitingSyncMetadataAndReleaseLocksOnRebuild(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	term, m := notificationAgent(t, e, ws, a)
	transcript := filepath.Join(e.home, ".claude", "projects", "p", m.RootSessionID+".jsonl")
	at := time.Now().UTC().Add(-time.Minute)
	write(t, transcript,
		`{"type":"user","timestamp":"`+at.Format(time.RFC3339Nano)+`","uuid":"u1","message":{"role":"user","content":"`+strings.Repeat("x", 8192)+`"}}`+"\n")
	notificationHook(t, m, "SessionStart", map[string]any{"source": "startup", "transcript_path": transcript})
	askQuestion(t, m, "q1")
	q1 := waitingQuestion(t, e, m.ID)

	// Prevent background/poll refresh from touching e.metadata.
	e.s.setLoadEvery(time.Hour)
	en, err := e.s.agents.entry(m.ID)
	if err != nil {
		t.Fatal(err)
	}

	writeTaskMeta := func(id, name, status string) {
		t.Helper()
		tasksDir, err := providers.TasksDir()
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(tasksDir, id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		parent, level := "", 1
		meta := providers.TaskMeta{
			ID: id, TaskID: "family-" + id, ProtocolVersion: providers.TaskProtocolVersion,
			Profile: m.Profile.Name, WriteRoot: a, Name: name, CLI: "claude", Engine: "claude",
			Role: "scout", Autonomy: providers.AutonomyReadonly, Run: m.ID,
			ParentTaskID: &parent, Level: &level, Workdir: a,
			Status: status, Created: at,
		}
		b, err := json.Marshal(struct {
			Version int `json:"version"`
			providers.TaskMeta
		}{Version: 2, TaskMeta: meta})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "meta.json")
		if err := os.WriteFile(path+".tmp", b, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}

	// 1) replyToQuestion fast Refresh path updates e.metadata alongside e.snap.
	writeTaskMeta("reply-w1", "reply-refresh", providers.TaskRunning)
	path := "/api/agents/" + m.ID + "/reply"
	if w := e.do(http.MethodPost, path, map[string]any{
		"terminal": term.ID, "agent": "", "questionID": "wrong-id", "text": "同意",
	}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("stale reply status = %d %s, want 409", w.Code, w.Body)
	}
	en.mu.Lock()
	gotMeta, ok := en.metadata["reply-w1"]
	en.mu.Unlock()
	if !ok || gotMeta.Name != "reply-refresh" || gotMeta.Status != providers.TaskRunning {
		t.Fatalf("replyToQuestion Refresh left e.metadata desynchronized: ok=%v meta=%+v", ok, gotMeta)
	}

	// 2) replyToQuestion fallback rebuild path releases BOTH e.mu and WithRunLock
	// across wholeLoad, then installs synchronized e.metadata and answers q1.
	write(t, transcript,
		`{"type":"user","timestamp":"`+at.Add(time.Second).Format(time.RFC3339Nano)+`","uuid":"u2","message":{"role":"user","content":"truncated-1"}}`+"\n")
	writeTaskMeta("reply-w1", "reply-rebuilt", providers.TaskDone)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	oldWhole := wholeLoad.Load()
	stub := func(l *providers.Loader, man model.Manifest) model.Snapshot {
		enteredOnce.Do(func() { close(entered) })
		<-release
		return (*oldWhole)(l, man)
	}
	wholeLoad.Store(&stub)
	defer wholeLoad.Store(oldWhole)

	replyRec := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		replyRec <- e.do(http.MethodPost, path, replyBody(q1, "同意"), bearer)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("replyToQuestion did not enter fallback wholeLoad on truncated transcript")
	}

	locksFree := make(chan error, 1)
	go func() {
		en.mu.Lock()
		defer en.mu.Unlock()
		locksFree <- store.WithRunLock(m.ID, func() error { return nil })
	}()
	select {
	case err := <-locksFree:
		if err != nil {
			close(release)
			t.Fatalf("WithRunLock during reply rebuild: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("replyToQuestion held e.mu or WithRunLock across fallback wholeLoad")
	}

	close(release)
	w := <-replyRec
	if w.Code != http.StatusOK {
		t.Fatalf("replyToQuestion after rebuild status = %d %s, want 200", w.Code, w.Body)
	}
	en.mu.Lock()
	gotMeta, ok = en.metadata["reply-w1"]
	en.mu.Unlock()
	if !ok || gotMeta.Name != "reply-rebuilt" || gotMeta.Status != providers.TaskDone {
		t.Fatalf("replyToQuestion rebuild left e.metadata desynchronized: ok=%v meta=%+v", ok, gotMeta)
	}

	// 3) writeUnlessWaiting fast Refresh path updates e.metadata alongside e.snap.
	wholeLoad.Store(oldWhole)
	notificationHook(t, m, "UserPromptSubmit", nil)
	writeTaskMeta("reply-w1", "write-refresh", providers.TaskRunning)
	wrote := false
	if err := e.s.writeUnlessWaiting(t.Context(), m.ID, term.ID, time.Time{}, errAgentWaiting, func() error {
		wrote = true
		return nil
	}); err != nil || !wrote {
		t.Fatalf("writeUnlessWaiting Refresh: wrote=%v err=%v", wrote, err)
	}
	en.mu.Lock()
	gotMeta, ok = en.metadata["reply-w1"]
	en.mu.Unlock()
	if !ok || gotMeta.Name != "write-refresh" {
		t.Fatalf("writeUnlessWaiting Refresh left e.metadata desynchronized: ok=%v meta=%+v", ok, gotMeta)
	}

	// 4) writeUnlessWaiting fallback rebuild path releases BOTH e.mu and WithRunLock
	// across wholeLoad and updates e.metadata alongside e.snap.
	write(t, transcript,
		`{"type":"user","timestamp":"`+at.Add(2*time.Second).Format(time.RFC3339Nano)+`","uuid":"u3","message":{"role":"user","content":"s"}}`+"\n")
	writeTaskMeta("reply-w1", "write-rebuilt", providers.TaskDone)

	entered2 := make(chan struct{})
	release2 := make(chan struct{})
	var enteredOnce2 sync.Once
	stub2 := func(l *providers.Loader, man model.Manifest) model.Snapshot {
		enteredOnce2.Do(func() { close(entered2) })
		<-release2
		return (*oldWhole)(l, man)
	}
	wholeLoad.Store(&stub2)

	writeErrCh := make(chan error, 1)
	wrote2 := false
	go func() {
		writeErrCh <- e.s.writeUnlessWaiting(t.Context(), m.ID, term.ID, time.Time{}, errAgentWaiting, func() error {
			wrote2 = true
			return nil
		})
	}()

	select {
	case <-entered2:
	case <-time.After(5 * time.Second):
		t.Fatal("writeUnlessWaiting did not enter fallback wholeLoad on truncated transcript")
	}

	locksFree2 := make(chan error, 1)
	go func() {
		en.mu.Lock()
		defer en.mu.Unlock()
		locksFree2 <- store.WithRunLock(m.ID, func() error { return nil })
	}()
	select {
	case err := <-locksFree2:
		if err != nil {
			close(release2)
			t.Fatalf("WithRunLock during writeUnlessWaiting rebuild: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(release2)
		t.Fatal("writeUnlessWaiting held e.mu or WithRunLock across fallback wholeLoad")
	}

	close(release2)
	if err := <-writeErrCh; err != nil || !wrote2 {
		t.Fatalf("writeUnlessWaiting after rebuild: wrote=%v err=%v", wrote2, err)
	}
	en.mu.Lock()
	gotMeta, ok = en.metadata["reply-w1"]
	en.mu.Unlock()
	if !ok || gotMeta.Name != "write-rebuilt" || gotMeta.Status != providers.TaskDone {
		t.Fatalf("writeUnlessWaiting rebuild left e.metadata desynchronized: ok=%v meta=%+v", ok, gotMeta)
	}
}

func TestReplyKeepsAttemptOnPartialAndUncertainWrites(t *testing.T) {
	t.Run("multi-step custom text partial write replays cached failure on retry", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		ready := make(chan struct{})
		close(ready)
		s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
		askQuestion(t, m, "custom-attempt-1")
		e, err := s.agents.load(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		id := questionIdentity(m, e.snap.Agents[0])
		e.mu.Unlock()

		var mu sync.Mutex
		var writes []string
		baseInputAt := time.Now().UTC().Add(-time.Second)
		currentTerm := term
		currentTerm.InputAt = baseInputAt
		getsAfterWrite := 0
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{currentTerm}}
			case "get":
				if len(writes) > 0 {
					getsAfterWrite++
					if getsAfterWrite >= 2 {
						// User typed after digit '3', causing step 1 to fail post-write.
						currentTerm.InputAt = baseInputAt.Add(2 * time.Second)
					}
				}
				cp := currentTerm
				return ptyd.Response{OK: true, Terminal: &cp}
			case "input-agent":
				writes = append(writes, string(req.Data))
				currentTerm.InputAt = baseInputAt.Add(time.Second)
				return ptyd.Response{OK: true}
			}
			t.Errorf("unexpected PTY request %q", req.Op)
			return ptyd.Response{Error: "unexpected"}
		})
		mux := http.NewServeMux()
		mux.HandleFunc("POST /{run}", s.idempotent(s.replyToQuestion))
		body := map[string]string{"terminal": term.ID, "questionID": id, "text": "custom answer"}

		w1 := boundaryRequest(mux, http.MethodPost, "/"+m.ID, body, "att-partial-01")
		if w1.Code != http.StatusConflict {
			t.Fatalf("first partial write = %d %s, want 409", w1.Code, w1.Body)
		}
		assertNotSent(t, w1, false)
		if w1.Header().Get("X-Loom-Duplicate") != "" {
			t.Fatalf("first response unexpectedly marked duplicate: %v", w1.Header())
		}

		// Retrying with the same X-Loom-Attempt must replay the cached non-2xx
		// receipt without re-running replyToQuestion (which would otherwise emit notSent:true).
		w2 := boundaryRequest(mux, http.MethodPost, "/"+m.ID, body, "att-partial-01")
		if w2.Code != w1.Code || w2.Body.String() != w1.Body.String() || w2.Header().Get("X-Loom-Duplicate") != "1" {
			t.Fatalf("retry = %d dup=%q body=%s, want %d dup=\"1\" body=%s", w2.Code, w2.Header().Get("X-Loom-Duplicate"), w2.Body, w1.Code, w1.Body)
		}
		assertNotSent(t, w2, false)
		mu.Lock()
		gotWrites := append([]string(nil), writes...)
		mu.Unlock()
		if !reflect.DeepEqual(gotWrites, []string{"3"}) {
			t.Fatalf("writes = %q, want [\"3\"]", gotWrites)
		}
	})

	t.Run("uncertain step-0 write replays cached failure on retry", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		ready := make(chan struct{})
		close(ready)
		s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
		askQuestion(t, m, "uncertain-attempt-1")
		e, err := s.agents.load(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		id := questionIdentity(m, e.snap.Agents[0])
		e.mu.Unlock()

		var mu sync.Mutex
		var writes []string
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{term}}
			case "get":
				cp := term
				return ptyd.Response{OK: true, Terminal: &cp}
			case "input-agent":
				writes = append(writes, string(req.Data))
				return ptyd.Response{Error: "pty write interrupted"}
			}
			t.Errorf("unexpected PTY request %q", req.Op)
			return ptyd.Response{Error: "unexpected"}
		})
		mux := http.NewServeMux()
		mux.HandleFunc("POST /{run}", s.idempotent(s.replyToQuestion))
		body := map[string]string{"terminal": term.ID, "questionID": id, "text": "同意"}

		w1 := boundaryRequest(mux, http.MethodPost, "/"+m.ID, body, "att-uncertain-01")
		if w1.Code < 400 {
			t.Fatalf("first uncertain write = %d %s, want non-2xx", w1.Code, w1.Body)
		}
		assertNotSent(t, w1, false)

		w2 := boundaryRequest(mux, http.MethodPost, "/"+m.ID, body, "att-uncertain-01")
		if w2.Code != w1.Code || w2.Body.String() != w1.Body.String() || w2.Header().Get("X-Loom-Duplicate") != "1" {
			t.Fatalf("retry = %d dup=%q body=%s, want %d dup=\"1\" body=%s", w2.Code, w2.Header().Get("X-Loom-Duplicate"), w2.Body, w1.Code, w1.Body)
		}
		assertNotSent(t, w2, false)
		mu.Lock()
		gotWrites := append([]string(nil), writes...)
		mu.Unlock()
		if !reflect.DeepEqual(gotWrites, []string{"1"}) {
			t.Fatalf("writes = %q, want [\"1\"]", gotWrites)
		}
	})

	t.Run("finishReviewSubmit uncertain failure replays cached failure without double-sending", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		ready := make(chan struct{})
		close(ready)
		s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
		options := []any{map[string]any{"label": "yes"}, map[string]any{"label": "no"}}
		notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "pair-attempt", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
			"questions": []any{
				map[string]any{"question": "A?", "options": options},
				map[string]any{"question": "B?", "options": options},
			}}})
		e, err := s.agents.load(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		baseID := questionIdentity(m, e.snap.Agents[0])
		q2ID := itemID(baseID, 1)
		reviewID := itemID(baseID, 2)
		e.mu.Unlock()

		q2Screen := ptyd.Screen{Lines: []string{"← ☒ A ☐ B ✔ Submit →", "B?", "❯ 1. yes", "2. no"}}
		reviewScreen := ptyd.Screen{Lines: []string{"← ☒ A ☒ B ✔ Submit →", "Review your answers", "❯ 1. Submit answers", "2. Cancel"}}

		var mu sync.Mutex
		var writes []string
		backToQ2 := false
		baseInputAt := time.Now().UTC().Add(-time.Second)
		currentTerm := term
		currentTerm.InputAt = baseInputAt
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			mu.Lock()
			defer mu.Unlock()
			switch req.Op {
			case "list":
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{currentTerm}}
			case "get":
				cp := currentTerm
				return ptyd.Response{OK: true, Terminal: &cp}
			case "input-agent":
				writes = append(writes, string(req.Data))
				if len(writes) == 1 {
					currentTerm.InputAt = baseInputAt.Add(time.Second)
					return ptyd.Response{OK: true}
				}
				return ptyd.Response{Error: "review submit write interrupted"}
			}
			t.Errorf("unexpected PTY request %q", req.Op)
			return ptyd.Response{Error: "unexpected"}
		})
		old := askScreen
		t.Cleanup(func() { askScreen = old })
		askScreen = func(*ptyd.Client, context.Context, string) (ptyd.Screen, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(writes) == 0 || backToQ2 {
				return q2Screen, nil
			}
			return reviewScreen, nil
		}

		mux := http.NewServeMux()
		mux.HandleFunc("POST /{run}", s.idempotent(s.replyToQuestion))
		body := map[string]string{"terminal": term.ID, "questionID": q2ID, "text": "no"}

		w1 := boundaryRequest(mux, http.MethodPost, "/"+m.ID, body, "att-review-01")
		if w1.Code < 400 {
			t.Fatalf("first finishReviewSubmit failure = %d %s, want non-2xx", w1.Code, w1.Body)
		}
		assertNotSent(t, w1, false)
		var claims map[string]string
		if err := store.Read(m.ID, "question-replies.json", &claims); err != nil || claims[""] != reviewID {
			t.Fatalf("claims = %v err=%v, want claims[\"\"] = %q", claims, err, reviewID)
		}

		// Even if Q2 is shown again (where claims[""] == reviewID would not match q2ID),
		// retrying with the same X-Loom-Attempt must replay the cached failure with zero extra PTY writes.
		mu.Lock()
		backToQ2 = true
		mu.Unlock()
		w2 := boundaryRequest(mux, http.MethodPost, "/"+m.ID, body, "att-review-01")
		if w2.Code != w1.Code || w2.Body.String() != w1.Body.String() || w2.Header().Get("X-Loom-Duplicate") != "1" {
			t.Fatalf("retry = %d dup=%q body=%s, want %d dup=\"1\" body=%s", w2.Code, w2.Header().Get("X-Loom-Duplicate"), w2.Body, w1.Code, w1.Body)
		}
		assertNotSent(t, w2, false)
		mu.Lock()
		gotWrites := append([]string(nil), writes...)
		mu.Unlock()
		if !reflect.DeepEqual(gotWrites, []string{"2", "1"}) {
			t.Fatalf("writes = %q, want [\"2\" \"1\"]", gotWrites)
		}
	})

	t.Run("pre-write refusal is not retained so retry remains possible", func(t *testing.T) {
		s, m, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		ready := make(chan struct{})
		close(ready)
		s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
		askQuestion(t, m, "prewrite-attempt-1")
		e, err := s.agents.load(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		id := questionIdentity(m, e.snap.Agents[0])
		e.mu.Unlock()

		var writes []string
		s.PTY = replyTestPTY(t, []ptyd.Info{term}, func(r ptyd.Request) error {
			writes = append(writes, string(r.Data))
			return nil
		})
		mux := http.NewServeMux()
		mux.HandleFunc("POST /{run}", s.idempotent(s.replyToQuestion))

		// Adopting refuses before any write -> must be evicted so same attempt can retry once adopting clears.
		s.setAdopting(term.ID, true)
		body := map[string]string{"terminal": term.ID, "questionID": id, "text": "同意"}
		w1 := boundaryRequest(mux, http.MethodPost, "/"+m.ID, body, "att-prewrite-01")
		if w1.Code != http.StatusConflict {
			t.Fatalf("pre-write refusal = %d %s, want 409", w1.Code, w1.Body)
		}
		assertNotSent(t, w1, true)
		if len(writes) != 0 {
			t.Fatalf("pre-write refusal wrote %q", writes)
		}

		s.setAdopting(term.ID, false)
		w2 := boundaryRequest(mux, http.MethodPost, "/"+m.ID, body, "att-prewrite-01")
		if w2.Code != http.StatusOK || w2.Header().Get("X-Loom-Duplicate") != "" {
			t.Fatalf("retry after pre-write refusal = %d dup=%q body=%s, want 200", w2.Code, w2.Header().Get("X-Loom-Duplicate"), w2.Body)
		}
		if !reflect.DeepEqual(writes, []string{"1"}) {
			t.Fatalf("writes after retry = %q, want [\"1\"]", writes)
		}
	})
}
