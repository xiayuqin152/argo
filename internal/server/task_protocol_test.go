package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/sessions"
)

func protocolTaskFixture(t *testing.T, meta providers.TaskMeta, events string) string {
	t.Helper()
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(dir, meta.ID)
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "meta.json"), string(b))
	write(t, filepath.Join(dir, "events.jsonl"), events)
	write(t, filepath.Join(dir, "prompt.md"), "fixture")
	return dir
}

func TestResumeConflictsWithBackgroundSession(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, status := range []string{providers.TaskQueued, providers.TaskRunning} {
		t.Run(status, func(t *testing.T) {
			e := newEnv(t)
			fakeAgent(t, e)
			root := sessionRoot(t, e, "bg")
			ws := e.workspace(root)
			id := "5f0c6a7e-2222-4000-8000-000000000002"
			writeClaudeSession(t, e.home, root, id, "fixture", "fixture")
			protocolTaskFixture(t, providers.TaskMeta{ID: "background", ProtocolVersion: 1, Engine: "claude", CLI: "fakecc", Profile: "Fake CC", SessionID: id, NativeHome: filepath.Join(e.home, ".claude"), Autonomy: providers.AutonomyReadonly, Workdir: root, Status: status, PID: os.Getpid(), Created: time.Now()}, "")
			w := e.do(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, bearer)
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "background") {
				t.Fatalf("resume while %s: %d %s", status, w.Code, w.Body)
			}
		})
	}
}

func TestConcurrentInteractiveResumeHasOneOwner(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root := sessionRoot(t, e, "concurrent")
	ws := e.workspace(root)
	id := "5f0c6a7e-2222-4000-8000-000000000002"
	writeClaudeSession(t, e.home, root, id, "fixture", "fixture")
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	bodies := make(chan string, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := e.do(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, bearer)
			codes <- w.Code
			bodies <- w.Body.String()
		}()
	}
	wg.Wait()
	close(codes)
	close(bodies)
	var seen []string
	for b := range bodies {
		seen = append(seen, b)
	}
	ok, conflict := 0, 0
	for code := range codes {
		if code == http.StatusOK {
			ok++
		}
		if code == http.StatusConflict {
			conflict++
		}
	}
	if ok != 1 || conflict != 1 {
		t.Fatalf("owners: success=%d conflict=%d: %q", ok, conflict, seen)
	}
	if running, err := e.s.runningSession(sessions.Session{Engine: "claude", Home: filepath.Join(e.home, "other-home"), ID: id}); err != nil || running != "" {
		t.Fatalf("different home conflicted: %s %v", running, err)
	}
}

func TestTaskTranscriptGenerationAndCardMessages(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	meta := providers.TaskMeta{ID: "round", TaskID: "family", ProtocolVersion: 1, Run: "lead", Engine: "claude", CLI: "claude", Status: providers.TaskRunning, PID: os.Getpid(), Created: time.Now(), Attempts: 1, Coordination: &providers.TaskCoordination{Sequence: 2, Progress: &providers.TaskMessage{TaskFrame: providers.TaskFrame{Kind: "progress", Summary: "checking"}}, Messages: []providers.TaskMessage{{ID: "round:r1:2", Seq: 2, Source: providers.TaskSource{Retry: 1}, TaskFrame: providers.TaskFrame{Kind: "question", Summary: "needs input", Question: &providers.TaskQuestion{Text: "format?", Blocking: true}, Artifacts: []providers.TaskArtifact{{Path: "notes.md", Label: "<img onerror=alert(1)>"}}}}}}}
	text := "new generation " + strings.Repeat("x", 300)
	event, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}})
	protocolTaskFixture(t, meta, string(event)+"\n")
	var tr transcriptView
	e.api(http.MethodGet, "/api/tasks/round/transcript?since=80&generation=0", nil, &tr)
	if tr.Generation != 1 || !strings.Contains(tr.Text, text) || tr.Next <= 80 {
		t.Fatalf("cursor was applied across generations: %+v", tr)
	}
	e.api(http.MethodGet, fmt.Sprintf("/api/tasks/round/transcript?since=%d&generation=1", tr.Next), nil, &tr)
	if tr.Text != "" {
		t.Fatalf("same generation repeated: %+v", tr)
	}
	if w := e.do(http.MethodGet, "/api/tasks/round/transcript?generation=-1", nil, bearer); w.Code != http.StatusBadRequest {
		t.Fatal(w.Code)
	}
	cards := taskCards(model.Snapshot{Agents: []model.Agent{{ID: "task:round"}}})
	c := cards["round"]
	if c == nil || c.TaskID != "family" || c.Outcome != providers.OutcomeBlocked || c.Progress != "checking" || c.Unacked != 1 || c.Question.ID != "round:r1:2" || len(c.Artifacts) != 1 {
		t.Fatalf("card projection: %+v", c)
	}
	if _, err := providers.AckTask("round", "round:r1:2", "lead"); err != nil {
		t.Fatal(err)
	}
	c = taskCards(model.Snapshot{Agents: []model.Agent{{ID: "task:round"}}})["round"]
	if c.Unacked != 0 || c.Outcome != providers.OutcomeBlocked {
		t.Fatalf("ack changed acceptance: %+v", c)
	}
}

// FT29-01/02/04 on the card: the check in the comparison's shape, its
// source, the per-verified crosscheck, the count of contradicted ✓, and the
// guard findings with their summary.
func TestTaskCardCarriesCheckAndCrosscheck(t *testing.T) {
	if isolate(t) {
		return
	}
	taskMetadataEnv(t)
	code, done := 3, time.Now()
	protocolTaskFixture(t, providers.TaskMeta{
		ID: "chk", ProtocolVersion: 1, Engine: "claude", CLI: "claude", Status: providers.TaskDone, Created: done, Finished: &done,
		Report:     &providers.TaskReport{Status: "done", Summary: "ok", Verified: []providers.VerifiedStep{{Cmd: "go build ./...", OK: true}, {Cmd: "go test ./...", OK: true}}},
		CheckSpec:  &providers.TaskCheckSpec{Command: "make test", Source: providers.CheckSourceRepo},
		Check:      &providers.TaskCheck{Command: "make test", State: providers.CheckStateFailed, ExitCode: &code, Tail: []string{"FAIL"}},
		Crosscheck: []providers.VerifiedCrosscheck{{Cmd: "go build ./...", Found: providers.CrossOK}, {Cmd: "go test ./...", Found: providers.CrossMissing}},
		Guard:      &providers.TaskGuard{Hits: []providers.GuardHit{{Rule: providers.GuardSkip, Path: "x_test.go", Line: 3, Text: "t.Skip()"}}, Total: 3},
	}, "")
	c := taskCards(model.Snapshot{Agents: []model.Agent{{ID: "task:chk"}}})["chk"]
	if c.Check.State != providers.CheckStateFailed || *c.Check.ExitCode != 3 || c.Check.Tail[0] != "FAIL" || c.CheckSource != providers.CheckSourceRepo {
		t.Fatalf("check: %+v %q", c.Check, c.CheckSource)
	}
	if len(c.Crosscheck) != 2 || c.Crosscheck[1].Found != providers.CrossMissing || c.VerifyMismatch != 1 {
		t.Fatalf("crosscheck: %+v %d", c.Crosscheck, c.VerifyMismatch)
	}
	if g := c.Guard; g == nil || g.Summary != "新增 1 处跳过测试" || len(g.Hits) != 1 || g.More != 2 {
		t.Fatalf("guard: %+v", c.Guard)
	}
}

// D76 over HTTP: confirming a task with nothing to confirm is a 409, an
// unknown task a 404. The success path runs `loomd task _check`, which the
// cmd/loomd e2e and the page e2e cover.
func TestConfirmTaskCheckRefusals(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	done := time.Now()
	protocolTaskFixture(t, providers.TaskMeta{ID: "plain", ProtocolVersion: 1, Engine: "claude", CLI: "claude", Autonomy: "full", Status: providers.TaskDone, Created: done, Finished: &done,
		CheckSpec: &providers.TaskCheckSpec{Command: "make test", Source: providers.CheckSourceRepo}}, "")
	if w := e.do(http.MethodPost, "/api/tasks/plain/check", map[string]string{"command": "make test"}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("full task: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/tasks/nope/check", map[string]string{"command": "x"}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown task: %d %s", w.Code, w.Body)
	}
}

// BG192-01 over HTTP: the card's 「取消复核」 cancels a check that waits for
// its slot (the view says cancelled); one that already runs is a 409, an
// unknown task a 404.
func TestCancelTaskCheckOverHTTP(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	done, queued := time.Now(), time.Now().UTC()
	for _, c := range []struct {
		id    string
		check providers.TaskCheck
	}{
		{"waits", providers.TaskCheck{Command: "make test", State: providers.CheckStateRunning, Queued: &queued, QueueMessage: "等复核名额（已运行 2/2）"}},
		{"runs", providers.TaskCheck{Command: "make test", State: providers.CheckStateRunning, Queued: &queued, Started: queued}},
	} {
		check := c.check
		protocolTaskFixture(t, providers.TaskMeta{ID: c.id, ProtocolVersion: 1, Engine: "claude", CLI: "claude", Autonomy: "full", Status: providers.TaskDone, Created: done, Finished: &done,
			CheckSpec: &providers.TaskCheckSpec{Command: "make test", Source: providers.CheckSourceTask}, Check: &check}, "")
	}
	w := e.do(http.MethodPost, "/api/tasks/waits/check/cancel", nil, bearer)
	var v providers.RaceCheckView
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.State != providers.CheckStateCancelled {
		t.Fatalf("queued: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/tasks/runs/check/cancel", nil, bearer); w.Code != http.StatusConflict {
		t.Fatalf("running: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/tasks/nope/check/cancel", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown: %d %s", w.Code, w.Body)
	}
}

// FT29-05 on the card and over HTTP: the card carries the latest mutation
// check (a dead runner's record as an error) and why 「变异验证」 is greyed
// out; the dialog's offer says the same; a start the task does not allow is
// a 409, an unknown task a 404. The success path runs `loomd task _mutate`
// (cmd/loomd TestE2ERaceHTTPAPI).
func TestTaskMutationOnTheCardAndOverHTTP(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	done := time.Now()
	protocolTaskFixture(t, providers.TaskMeta{ID: "plain", ProtocolVersion: 1, Engine: "claude", CLI: "claude", Autonomy: "full", Status: providers.TaskDone, Created: done, Finished: &done,
		CheckSpec: &providers.TaskCheckSpec{Command: "make test", Source: providers.CheckSourceTask},
		Mutation:  &providers.TaskMutation{State: providers.MutationRunning, Command: "make test", RunnerPID: 1 << 30}}, "")
	c := taskCards(model.Snapshot{Agents: []model.Agent{{ID: "task:plain"}}})["plain"]
	if c.Mutation == nil || c.Mutation.State != providers.MutationError || !strings.Contains(c.MutationOff, "没有 base") {
		t.Fatalf("card: %+v %q", c.Mutation, c.MutationOff)
	}
	var offer providers.MutationOffer
	if w := e.do(http.MethodGet, "/api/tasks/plain/mutation", nil, bearer); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &offer) != nil || offer.Reason != c.MutationOff {
		t.Fatalf("offer: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/tasks/plain/mutation", map[string]string{"command": "make test"}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("no worktree: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/tasks/nope/mutation", map[string]string{"command": "x"}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown task: %d %s", w.Code, w.Body)
	}
}
