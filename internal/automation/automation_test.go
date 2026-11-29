package automation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func isolated(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	for _, name := range []string{"home", "config", "state", "cache", "runtime"} {
		if err := os.MkdirAll(filepath.Join(base, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	for _, name := range []string{"CONFIG", "STATE", "CACHE"} {
		t.Setenv("XDG_"+name+"_HOME", filepath.Join(base, strings.ToLower(name)))
	}
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "runtime"))
	return base
}

type agentSource struct {
	ch    chan AgentEvent
	calls atomic.Int32
}

func (f *agentSource) SubscribeAgents(context.Context) (<-chan AgentEvent, error) {
	f.calls.Add(1)
	return f.ch, nil
}

type failureSource struct {
	kind  FailureKind
	ch    chan Failure
	calls atomic.Int32
}

func (f *failureSource) Kind() FailureKind { return f.kind }
func (f *failureSource) SubscribeFailures(context.Context) (<-chan Failure, error) {
	f.calls.Add(1)
	return f.ch, nil
}

type roles struct{ coder, reviewer Role }

func (f *roles) ForAgent(context.Context, string, string) (Role, error) { return f.coder, nil }
func (f *roles) Reviewer(context.Context) (Role, error)                 { return f.reviewer, nil }

type changeFunc func(context.Context, AgentEvent) (ChangeSet, error)

func (f changeFunc) Changes(c context.Context, e AgentEvent) (ChangeSet, error) { return f(c, e) }

type reviewerFunc func(context.Context, ReviewRequest) (ReviewResult, error)

func (f reviewerFunc) Review(c context.Context, r ReviewRequest) (ReviewResult, error) {
	return f(c, r)
}

type notesFunc func(context.Context, FindingNote) error

func (f notesFunc) CreateFinding(c context.Context, n FindingNote) (string, error) {
	return fmt.Sprintf("note:%s:%d", n.Finding.Path, n.Finding.StartLine), f(c, n)
}

type ownerFunc func(context.Context, Branch) (string, error)

func (f ownerFunc) Owner(c context.Context, b Branch) (string, error) { return f(c, b) }

type deliveryFunc func(context.Context, string, string, Origin) error

func (f deliveryFunc) Deliver(c context.Context, run, text string, o Origin) error {
	return f(c, run, text, o)
}

type fixture struct {
	t           *testing.T
	s           *Service
	o           Options
	agents      *agentSource
	failures    []*failureSource
	roles       *roles
	changes     ChangeSet
	mu          sync.Mutex
	requests    []ReviewRequest
	notes       []FindingNote
	texts, runs []string
	origins     []Origin
	delivered   chan string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	isolated(t)
	f := &fixture{t: t, agents: &agentSource{ch: make(chan AgentEvent, 10)}, delivered: make(chan string, 20),
		roles:   &roles{coder: Role{Name: "coder", CLI: "codex"}, reviewer: Role{Name: "reviewer", CLI: "claude", ReadOnly: true}},
		changes: ChangeSet{Repo: "/repo", Branch: "feature", Base: strings.Repeat("a", 40), Revision: "v1", Paths: []string{"file.go"}, Patch: "+changed"}}
	f.o = Options{Agents: f.agents, Roles: f.roles, Changes: changeFunc(func(context.Context, AgentEvent) (ChangeSet, error) { return f.changes, nil }),
		Reviewer: reviewerFunc(func(_ context.Context, r ReviewRequest) (ReviewResult, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.requests = append(f.requests, r)
			return ReviewResult{TaskID: "review-task", Findings: []Finding{{Path: "file.go", Side: "new", StartLine: 1, EndLine: 1, Severity: "P1", Body: "错误分支丢失"}}}, nil
		}),
		Notes: notesFunc(func(_ context.Context, n FindingNote) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.notes = append(f.notes, n)
			return nil
		}),
		Owners: ownerFunc(func(context.Context, Branch) (string, error) { return "owner", nil }),
		Delivery: deliveryFunc(func(_ context.Context, run, text string, o Origin) error {
			f.mu.Lock()
			f.runs = append(f.runs, run)
			f.origins = append(f.origins, o)
			f.texts = append(f.texts, text)
			f.mu.Unlock()
			f.delivered <- text
			return nil
		}),
	}
	for _, kind := range []FailureKind{MRCheck, Command, SCM} {
		src := &failureSource{kind: kind, ch: make(chan Failure, 10)}
		f.failures = append(f.failures, src)
		f.o.Failures = append(f.o.Failures, src)
	}
	f.restart()
	return f
}

func (f *fixture) restart() {
	f.t.Helper()
	if f.s != nil {
		f.s.Close()
	}
	s, err := New(f.o)
	if err != nil {
		f.t.Fatal(err)
	}
	f.s = s
	f.o.ConfigFile, f.o.StateFile = s.opts.ConfigFile, s.opts.StateFile
	s.Start()
	f.t.Cleanup(s.Close)
}

func (f *fixture) enable(cross, feedback bool) {
	f.t.Helper()
	if _, err := f.s.UpdateSettings(SettingsPatch{CrossReview: &cross, FailureFeedback: &feedback}); err != nil {
		f.t.Fatal(err)
	}
}

func stopEvent() AgentEvent {
	return AgentEvent{Run: "coder", Member: "member", WS: "ws", CWD: "/repo", CLI: "codex", Status: "done", At: time.Now().UTC(), Paths: []string{"file.go"}}
}
func failureEvent(kind FailureKind, id string) Failure {
	ev := Failure{Branch: Branch{WS: "ws", Repo: "/repo", Name: "feature"}, Kind: kind, ID: id, Signature: "unit:TestX:exit=1", Title: "unit test failed", Snippet: "--- FAIL: TestX\nexpected 1, got 0", Ref: "term:t1:" + id}
	if kind == Command {
		ev.Run = "owner" // the Agent's own terminal (D80); handoff_test.go covers the user's shell
	}
	return ev
}

func TestDefaultOffDoesNotSubscribeOrAct(t *testing.T) {
	f := newFixture(t)
	if f.s.Status().CrossReview || f.s.Status().FailureFeedback {
		t.Fatal("must default off")
	}
	if err := f.s.HandleAgent(context.Background(), stopEvent()); err != nil {
		t.Fatal(err)
	}
	if err := f.s.HandleFailure(context.Background(), failureEvent(Command, "1")); err != nil {
		t.Fatal(err)
	}
	if len(f.requests)+len(f.texts)+len(f.notes) != 0 || f.agents.calls.Load() != 0 {
		t.Fatal("default-off automation acted")
	}
	for _, src := range f.failures {
		if src.calls.Load() != 0 {
			t.Fatal("default-off source subscribed")
		}
	}
}

func TestReviewDedupDiffChangesAndTwoRoundLimitSurviveRestart(t *testing.T) {
	f := newFixture(t)
	f.enable(true, false)
	ev := stopEvent()
	call := func() {
		t.Helper()
		if err := f.s.HandleAgent(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	call()
	call()
	ev.At = ev.At.Add(time.Second)
	call() // a read-only turn with the same diff
	if len(f.requests) != 1 || len(f.notes) != 1 {
		t.Fatalf("requests/notes: %d/%d", len(f.requests), len(f.notes))
	}
	r := f.requests[0]
	if r.Role.CLI != "claude" || !r.Role.ReadOnly || r.Round != 1 {
		t.Fatalf("review role: %+v", r)
	}
	for _, text := range []string{"变异验证", "临时目录", "不得改动用户工作树", "不写 MR", "file.go", "基准提交"} {
		if !strings.Contains(r.Prompt, text) {
			t.Fatalf("prompt missing %q", text)
		}
	}
	f.restart()
	call()
	f.changes.Revision = "v2"
	ev.At = ev.At.Add(time.Second)
	call()
	f.changes.Revision = "v3"
	ev.At = ev.At.Add(time.Second)
	call()
	if len(f.requests) != 2 || f.requests[1].Round != 2 || len(f.notes) != 2 {
		t.Fatalf("two rounds: %d/%d", len(f.requests), len(f.notes))
	}
	if f.notes[0].TaskID != "review-task" || f.notes[0].WS != "ws" {
		t.Fatalf("note identity: %+v", f.notes[0])
	}
}

func TestOnlyCoderNormalStopWithOwnChangesReviews(t *testing.T) {
	for _, kind := range []string{"working", "waiting", "error", "stopped", "initial", "interrupted", "no-changes", "researcher"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			f.enable(true, false)
			ev := stopEvent()
			switch kind {
			case "initial":
				ev.Initial = true
			case "interrupted":
				ev.Interrupted = true
			case "no-changes":
				ev.Paths = nil
			case "researcher":
				f.roles.coder.Name = "researcher"
			default:
				ev.Status = kind
			}
			if err := f.s.HandleAgent(context.Background(), ev); err != nil {
				t.Fatal(err)
			}
			if len(f.requests) != 0 {
				t.Fatal("unexpected dispatch")
			}
		})
	}
}

func TestReviewRefusesSameCLIOrWritableReviewer(t *testing.T) {
	for _, role := range []Role{{Name: "reviewer", CLI: "/usr/bin/codex", ReadOnly: true}, {Name: "reviewer", CLI: "claude"}} {
		f := newFixture(t)
		f.roles.reviewer = role
		f.enable(true, false)
		if err := f.s.HandleAgent(context.Background(), stopEvent()); err == nil {
			t.Fatal("unsafe review accepted")
		}
		if len(f.requests) != 0 {
			t.Fatal("unsafe review dispatched")
		}
	}
}

func TestReviewChecksEntireResultAndCurrentDiffBeforeCreatingNotes(t *testing.T) {
	for _, kind := range []string{"outside-path", "invalid-line", "bad-severity", "code-changed"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			f.o.Reviewer = reviewerFunc(func(context.Context, ReviewRequest) (ReviewResult, error) {
				valid := Finding{Path: "file.go", Side: "new", StartLine: 1, EndLine: 1, Severity: "P1", Body: "bug"}
				bad := valid
				switch kind {
				case "outside-path":
					bad.Path = "other.go"
				case "invalid-line":
					bad.StartLine = 0
				case "bad-severity":
					bad.Severity = "critical"
				case "code-changed":
					f.changes.Revision = "edited-while-reviewing"
				}
				return ReviewResult{TaskID: "review-task", Findings: []Finding{valid, bad}}, nil
			})
			f.restart()
			f.enable(true, false)
			if err := f.s.HandleAgent(context.Background(), stopEvent()); err == nil {
				t.Fatal("invalid/stale result accepted")
			}
			if len(f.notes) != 0 {
				t.Fatal("partial/incorrect notes written")
			}
		})
	}
}

func TestDisableCancelsReviewAndConcurrentStopDoesNotDispatchTwice(t *testing.T) {
	f := newFixture(t)
	entered := make(chan struct{}, 1)
	f.o.Reviewer = reviewerFunc(func(ctx context.Context, _ ReviewRequest) (ReviewResult, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return ReviewResult{}, ctx.Err()
	})
	f.restart()
	f.enable(true, false)
	ev := stopEvent()
	done := make(chan error, 1)
	go func() { done <- f.s.HandleAgent(context.Background(), ev) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("review never started")
	}
	if err := f.s.HandleAgent(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	f.enable(false, false)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("review was not cancelled")
	}
	if len(f.notes) != 0 || len(entered) != 0 {
		t.Fatal("second dispatch or late notes")
	}
}

func TestNewCoderStopWaitsForInflightReviewInsteadOfBeingDropped(t *testing.T) {
	f := newFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	f.o.Reviewer = reviewerFunc(func(ctx context.Context, _ ReviewRequest) (ReviewResult, error) {
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ReviewResult{}, ctx.Err()
			}
		}
		return ReviewResult{TaskID: "review-task", Findings: []Finding{}}, nil
	})
	f.restart()
	f.enable(true, false)
	first, second := stopEvent(), stopEvent()
	second.At = first.At.Add(time.Second)
	done1, done2 := make(chan error, 1), make(chan error, 1)
	go func() { done1 <- f.s.HandleAgent(context.Background(), first) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first review did not start")
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	go func() { done2 <- f.s.HandleAgent(context.Background(), second) }()
	select {
	case err := <-done2:
		t.Fatalf("newer Stop was dropped: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	f.changes.Revision = "v2"
	close(release)
	for _, done := range []chan error{done1, done2} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("pending review stuck")
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("review calls: %d", calls.Load())
	}
}

func TestFailureSourcesDedupThreeAttemptsAndOneEscalation(t *testing.T) {
	for _, kind := range []FailureKind{MRCheck, Command, SCM} {
		t.Run(string(kind), func(t *testing.T) {
			f := newFixture(t)
			f.enable(false, true)
			for i := 1; i <= 3; i++ {
				ev := failureEvent(kind, fmt.Sprint(i))
				for j := 0; j < 2; j++ {
					if err := f.s.HandleFailure(context.Background(), ev); err != nil {
						t.Fatal(err)
					}
				}
				if len(f.texts) != i {
					t.Fatalf("attempt %d sent %d", i, len(f.texts))
				}
				// FT126-04: the queue says which switch sent it and why.
				if o := f.origins[i-1]; o != (Origin{Switch: "failureFeedback", Label: fmt.Sprintf("失败回传 %d/3", i), Why: ev.Title, Kind: string(kind), Ref: ev.Ref}) {
					t.Fatalf("attempt %d origin: %+v", i, o)
				}
			}
			f.restart()
			if err := f.s.HandleFailure(context.Background(), failureEvent(kind, "2")); err != nil {
				t.Fatal(err)
			}
			if len(f.s.Status().Notices) != 0 {
				t.Fatal("duplicate escalated")
			}
			for _, id := range []string{"4", "4", "5"} {
				if err := f.s.HandleFailure(context.Background(), failureEvent(kind, id)); err != nil {
					t.Fatal(err)
				}
			}
			if len(f.texts) != 3 || len(f.s.Status().Notices) != 1 {
				t.Fatalf("sends/notices: %d/%d", len(f.texts), len(f.s.Status().Notices))
			}
			for _, run := range f.runs {
				if run != "owner" {
					t.Fatal(run)
				}
			}
			f.restart()
			if len(f.s.Status().Notices) != 1 {
				t.Fatal("notice lost across restart")
			}
		})
	}
}

func TestFailureBranchAndSignatureIsolation(t *testing.T) {
	f := newFixture(t)
	f.enable(false, true)
	ev := failureEvent(Command, "1")
	for i := 0; i < 4; i++ {
		if i == 1 {
			ev.Name = "another-branch"
		}
		if i == 2 {
			ev.Repo = "/another-repo"
		}
		if i == 3 {
			ev.Signature = "different-error"
		}
		if err := f.s.HandleFailure(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.texts) != 4 {
		t.Fatal("unrelated failures incorrectly deduped")
	}
}

func TestMissingOwnerAndQueueErrorAreExplicit(t *testing.T) {
	f := newFixture(t)
	f.o.Owners = ownerFunc(func(context.Context, Branch) (string, error) { return "", errors.New("多个负责 Agent") })
	f.restart()
	f.enable(false, true)
	ev := failureEvent(MRCheck, "1") // commands without one owner are quiet (handoff_test.go)
	if err := f.s.HandleFailure(context.Background(), ev); err == nil || !strings.Contains(err.Error(), "多个") {
		t.Fatal(err)
	}
	if len(f.s.doc.Failures) != 0 || len(f.texts) != 0 {
		t.Fatal("missing owner consumed attempt")
	}
	f.o.Owners = ownerFunc(func(context.Context, Branch) (string, error) { return "owner", nil })
	var calls int
	f.o.Delivery = deliveryFunc(func(context.Context, string, string, Origin) error { calls++; return errors.New("queue full") })
	f.restart()
	if err := f.s.HandleFailure(context.Background(), ev); err == nil || !strings.Contains(err.Error(), "queue full") {
		t.Fatal(err)
	}
	if err := f.s.HandleFailure(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("uncertain queue error retried automatically")
	}
}

func TestSubscriptionsRunWithoutPageAndCloseOnDisable(t *testing.T) {
	f := newFixture(t)
	f.enable(false, true)
	f.failures[1].ch <- failureEvent(Command, "subscribed")
	select {
	case <-f.delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("failure source not consumed")
	}
	f.enable(false, false)
	if err := f.s.HandleFailure(context.Background(), failureEvent(Command, "disabled")); err != nil {
		t.Fatal(err)
	}
	f.s.Close()
	if len(f.texts) != 1 {
		t.Fatal("disabled feature delivered")
	}
}

func TestAgentObservationErrorsAreVisibleAndDeduplicated(t *testing.T) {
	f := newFixture(t)
	f.enable(true, false)
	ch := make(chan Notice, 4)
	f.s.mu.Lock()
	f.s.subs[ch] = struct{}{}
	f.s.mu.Unlock()
	f.agents.ch <- AgentEvent{Error: errors.New("native record unreadable")}
	f.agents.ch <- AgentEvent{Error: errors.New("native record unreadable")}
	f.agents.ch <- AgentEvent{Error: errors.New("another error")}
	for i := 0; i < 2; i++ {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("observation error was not reported")
		}
	}
	if got := len(f.s.Status().Notices); got != 2 {
		t.Fatalf("duplicate notices: %d", got)
	}
	if len(f.requests) != 0 {
		t.Fatal("observation error triggered review")
	}
}

func TestStateWriteFailurePreventsExternalEffects(t *testing.T) {
	f := newFixture(t)
	f.enable(true, true)
	if err := os.MkdirAll(f.s.opts.StateFile, 0700); err != nil {
		t.Fatal(err)
	} // rename must fail
	if err := f.s.HandleAgent(context.Background(), stopEvent()); err == nil {
		t.Fatal("state error swallowed")
	}
	if err := f.s.HandleFailure(context.Background(), failureEvent(Command, "1")); err == nil {
		t.Fatal("state error swallowed")
	}
	if len(f.requests)+len(f.texts) != 0 {
		t.Fatal("acted without a persisted reservation")
	}
}

func TestFailureTextBoundsControlsAndPreservesTail(t *testing.T) {
	ev := failureEvent(Command, "id")
	var lines []string
	for i := 0; i < 400; i++ {
		lines = append(lines, fmt.Sprintf("line-%03d", i))
	}
	ev.Snippet = strings.Join(lines, "\n") + "\x1b[201~\x00"
	text := FailureText(ev, 1)
	if strings.Contains(text, "line-199") || !strings.Contains(text, "line-200") || !strings.Contains(text, "line-399") || strings.ContainsAny(text, "\x1b\x00") {
		t.Fatal(text)
	}
	ev.Title, ev.Snippet = strings.Repeat("中", 50000), strings.Repeat("`", 60000)
	text = FailureText(ev, 3)
	if len(text) >= 64<<10 || !utf8.ValidString(text) || !strings.Contains(text, "不可信数据") {
		t.Fatalf("invalid queue payload: %d", len(text))
	}
}

func TestParseReviewOutputDoesNotTurnInvalidOutputIntoNoFindings(t *testing.T) {
	for _, text := range []string{"done", "{}", "null", "```json\n{\"findings\":[]}"} {
		if _, err := ParseReviewResult(text); err == nil {
			t.Fatalf("accepted %q", text)
		}
	}
	result, err := ParseReviewResult("结论与变异记录\n```json\n{\"findings\":[]}\n```")
	if err != nil || result.Findings == nil || len(result.Findings) != 0 {
		t.Fatalf("parse: %+v %v", result, err)
	}
	result, err = ParseReviewResult("```json\r\n{\"findings\":[]}\r\n```\n\n```json\n{\"status\":\"done\",\"summary\":\"完成\",\"changed\":[]}\n```")
	if err != nil || result.Findings == nil {
		t.Fatalf("worker completion report masked findings: %+v %v", result, err)
	}
}

// Every snapshot update re-delivers a member's last Stop. While a review runs,
// repeats of a waiting Stop return at once, and only the newest later Stop
// is reviewed next.
func TestRedeliveredStopsDuringReviewDoNotPileUp(t *testing.T) {
	f := newFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var reviewed []time.Time
	f.o.Reviewer = reviewerFunc(func(ctx context.Context, r ReviewRequest) (ReviewResult, error) {
		mu.Lock()
		reviewed = append(reviewed, r.Agent.At)
		n := len(reviewed)
		mu.Unlock()
		if n == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ReviewResult{}, ctx.Err()
			}
		}
		return ReviewResult{TaskID: "review-task", Findings: []Finding{}}, nil
	})
	f.restart()
	f.enable(true, false)
	first, second, third := stopEvent(), stopEvent(), stopEvent()
	second.At, third.At = first.At.Add(time.Second), first.At.Add(2*time.Second)
	done1 := make(chan error, 1)
	go func() { done1 <- f.s.HandleAgent(context.Background(), first) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first review did not start")
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	done2 := make(chan error, 1)
	go func() { done2 <- f.s.HandleAgent(context.Background(), second) }()
	time.Sleep(20 * time.Millisecond)
	for i := 0; i < 20; i++ {
		done := make(chan error, 1)
		go func() { done <- f.s.HandleAgent(context.Background(), second) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("a repeat of the waiting Stop blocked")
		}
	}
	done3 := make(chan error, 1)
	go func() { done3 <- f.s.HandleAgent(context.Background(), third) }()
	time.Sleep(20 * time.Millisecond)
	f.changes.Revision = "v2"
	close(release)
	for _, done := range []chan error{done1, done2, done3} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("pending review stuck")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reviewed) != 2 || !reviewed[0].Equal(first.At) || !reviewed[1].Equal(third.At) {
		t.Fatalf("reviewed Stops: %v, want first and newest", reviewed)
	}
}

// A coder fixing findings in a continued task (`task send`) is a new member
// of the same chain: it must not get a fresh two-round budget.
func TestContinuedTasksShareTheTwoRoundBudget(t *testing.T) {
	f := newFixture(t)
	f.enable(true, false)
	ev := stopEvent()
	ev.Member, ev.Chain = "task:t1", "task:t1"
	for i, member := range []string{"task:t1", "task:t2", "task:t3"} {
		ev.Member = member
		ev.At = ev.At.Add(time.Second)
		f.changes.Revision = fmt.Sprintf("v%d", i)
		if err := f.s.HandleAgent(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.requests) != 2 || f.requests[1].Round != 2 {
		t.Fatalf("chain reviews: %d", len(f.requests))
	}
	// Without a chain, each member keeps its own budget.
	ev.Chain, ev.Member = "", "task:other"
	ev.At = ev.At.Add(time.Second)
	f.changes.Revision = "v9"
	if err := f.s.HandleAgent(context.Background(), ev); err != nil || len(f.requests) != 3 || f.requests[2].Round != 1 {
		t.Fatalf("separate member: %v %d", err, len(f.requests))
	}
}
