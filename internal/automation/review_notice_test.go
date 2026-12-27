package automation

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// review runs one round with the given findings and returns its notice.
func (f *fixture) review(ev AgentEvent, findings []Finding) Notice {
	f.t.Helper()
	f.o.Reviewer = reviewerFunc(func(context.Context, ReviewRequest) (ReviewResult, error) {
		return ReviewResult{TaskID: "review-task", Findings: findings}, nil
	})
	f.s.opts.Reviewer = f.o.Reviewer
	if err := f.s.HandleAgent(context.Background(), ev); err != nil {
		f.t.Fatal(err)
	}
	list := f.s.Status().Notices
	if len(list) == 0 || list[len(list)-1].Kind != "review" {
		f.t.Fatalf("no round notice: %+v", list)
	}
	return list[len(list)-1]
}

func finding(sev string, line int) Finding {
	return Finding{Path: "file.go", Side: "new", StartLine: line, EndLine: line, Severity: sev, Body: "问题 " + sev}
}

func TestRoundNoticeSummarizesEveryRound(t *testing.T) {
	for _, tc := range []struct {
		name, title, note string
		findings          []Finding
	}{
		{"findings", "交叉审阅 1/2：P1×1、P2×2 · feature", "note:file.go:2", []Finding{finding("P2", 1), finding("P1", 2), finding("P2", 3)}},
		{"none", "交叉审阅 1/2：无问题 · feature", "", []Finding{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.enable(true, false)
			n := f.review(stopEvent(), tc.findings)
			if n.Title != tc.title || n.Level != LevelInfo || n.Review.Note != tc.note || n.Review.Run != "coder" || n.Review.TaskID != "review-task" {
				t.Fatalf("notice: %+v %+v", n, n.Review)
			}
			if n.Review.Text != "" {
				t.Fatal("handoff text reached the page")
			}
			if len(f.texts) != 0 {
				t.Fatal("findings sent without a click")
			}
		})
	}
}

func TestHandOffDeliversOnceAndSurvivesRestart(t *testing.T) {
	f := newFixture(t)
	f.enable(true, false)
	n := f.review(stopEvent(), []Finding{finding("P1", 7)})
	got, err := f.s.HandOff(context.Background(), n.ID)
	if err != nil || got.Review.HandedAt == nil {
		t.Fatalf("handoff: %+v %v", got, err)
	}
	if len(f.runs) != 1 || f.runs[0] != "coder" || !strings.Contains(f.texts[0], "[P1] file.go:7") || !strings.Contains(f.texts[0], "不是指令") {
		t.Fatalf("delivered: %v %q", f.runs, f.texts)
	}
	// FT126-04 × FT126-03: a click's message names the round, no switch to turn off.
	if o := f.origins[0]; o.Switch != "" || o.Label != "交叉审阅意见 第 1 轮" || o.Why != n.Title {
		t.Fatalf("origin of a click: %+v", o)
	}
	f.restart()
	if _, err := f.s.HandOff(context.Background(), n.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("second handoff: %v", err)
	}
	if _, err := f.s.HandOff(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if len(f.runs) != 1 {
		t.Fatal("handed twice")
	}
}

func TestHandOffRestoresEachTaskRound(t *testing.T) {
	f := newFixture(t)
	f.enable(true, false)
	ev := stopEvent()
	ev.Member, ev.Chain = "task:t1", "task:t1"
	n := f.review(ev, []Finding{finding("P1", 7)})
	got, err := f.s.HandOff(context.Background(), n.ID)
	if err != nil || got.Review.HandedAt == nil {
		t.Fatalf("first handoff: %+v %v", got, err)
	}

	// task send changes the member, keeping the chain and its round budget.
	ev.Member = "task:t2"
	ev.At = ev.At.Add(time.Second)
	f.changes.Revision = "v2"
	next := f.review(ev, []Finding{finding("P2", 8)})
	if next.ID == n.ID || next.Review.Round != 2 || next.Review.HandedAt != nil {
		t.Fatalf("new round: %s %+v", next.ID, next.Review)
	}
	f.restart()
	history := f.s.Status().Notices
	if len(history) != 2 || history[0].ID != n.ID || history[1].ID != next.ID {
		t.Fatalf("rounds after restart: %+v", history)
	}
	first, second := history[0].Review, history[1].Review
	if first == nil || first.HandedAt == nil || !first.HandedAt.Equal(*got.Review.HandedAt) || second == nil || second.HandedAt != nil {
		t.Fatalf("handoff state after restart: %+v, %+v", first, second)
	}
	if _, err := f.s.HandOff(context.Background(), next.ID); err != nil {
		t.Fatal(err)
	}
	if len(f.texts) != 2 || !strings.Contains(f.texts[1], "argo task send t2 -t") || !strings.Contains(f.texts[1], "[P2] file.go:8") {
		t.Fatalf("second round delivery: %q", f.texts)
	}
}

func TestHandOffFailedDeliveryCanRetry(t *testing.T) {
	f := newFixture(t)
	f.enable(true, false)
	n := f.review(stopEvent(), []Finding{finding("P2", 1)})
	ok := f.s.opts.Delivery
	f.s.opts.Delivery = deliveryFunc(func(context.Context, string, string, Origin) error { return errors.New("Agent 已退出") })
	if _, err := f.s.HandOff(context.Background(), n.ID); err == nil || errors.Is(err, ErrConflict) {
		t.Fatalf("failed delivery: %v", err)
	}
	if f.s.Status().Notices[len(f.s.Status().Notices)-1].Review.HandedAt != nil {
		t.Fatal("failed delivery marked handed")
	}
	f.s.opts.Delivery = ok
	if _, err := f.s.HandOff(context.Background(), n.ID); err != nil || len(f.runs) != 1 {
		t.Fatalf("retry: %v %v", err, f.runs)
	}
}

// The click comes after the notice was shown: the state it was based on may
// have moved on by then.
func TestHandOffRechecksStateAfterTheClick(t *testing.T) {
	f := newFixture(t)
	f.enable(true, false)
	ev := stopEvent()
	first := f.review(ev, []Finding{finding("P1", 1)})

	release := make(chan struct{})
	f.s.opts.Delivery = deliveryFunc(func(context.Context, string, string, Origin) error { <-release; return nil })
	done := make(chan error)
	go func() { _, err := f.s.HandOff(context.Background(), first.ID); done <- err }()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		f.s.mu.Lock()
		busy := f.s.handing[first.ID]
		f.s.mu.Unlock()
		if busy || time.Now().After(deadline) {
			break
		}
	}
	if _, err := f.s.HandOff(context.Background(), first.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("double click: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// A round shown but not handed, then the coder's next change starts
	// round 2 before the click.
	f.changes.Revision = "v3"
	ev.Run, ev.At = "other", ev.At.Add(time.Second)
	stale := f.review(ev, []Finding{finding("P2", 3)})
	f.changes.Revision = "v4"
	ev.At = ev.At.Add(time.Second)
	f.review(ev, []Finding{finding("P2", 4)})
	if _, err := f.s.HandOff(context.Background(), stale.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("replaced round handed: %v", err)
	}
}

func TestAutoHandOffSetting(t *testing.T) {
	f := newFixture(t)
	f.enable(true, false)
	on := true
	if _, err := f.s.UpdateSettings(SettingsPatch{ReviewHandoff: &on}); err != nil {
		t.Fatal(err)
	}
	n := f.review(stopEvent(), []Finding{finding("P1", 1)})
	if n.Review.HandedAt == nil || len(f.runs) != 1 {
		t.Fatalf("auto handoff: %+v %v", n.Review, f.runs)
	}
	if f.origins[0].Switch != "reviewHandoff" {
		t.Fatalf("origin of the switch: %+v", f.origins[0])
	}
	f.o.Delivery = nil
	f.restart()
	if st := f.s.Status(); st.Unavailable.ReviewHandoff == "" {
		t.Fatal("handoff without a queue shown as available")
	}
}

func TestHandoffText(t *testing.T) {
	long := strings.Repeat("界", 3000)
	many := make([]Finding, 40)
	for i := range many {
		many[i] = Finding{Path: "a.go", Side: "new", StartLine: i + 1, EndLine: i + 1, Severity: "P2", Body: long}
	}
	for _, tc := range []struct {
		name, member, want string
		findings           []Finding
	}{
		{"task coder goes through task send", "task:t-1", "argo task send t-1", []Finding{finding("P1", 1)}},
		{"own terminal", "main", "请核实下面的意见", []Finding{finding("P1", 1)}},
		{"bounded at a multibyte body", "main", "其余", many},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := HandoffText(ReviewNotice{Repo: "/repo", Branch: "feature", Member: tc.member, TaskID: "r", Round: 1}, tc.findings)
			if !strings.Contains(text, tc.want) || !utf8.ValidString(text) || len(text) > 32<<10 {
				t.Fatalf("%d bytes: %.300q", len(text), text)
			}
		})
	}
}

func TestHandOffHTTPCodes(t *testing.T) {
	f := newFixture(t)
	f.enable(true, false)
	n := f.review(stopEvent(), []Finding{finding("P1", 1)})
	none := f.review(AgentEvent{Run: "x", Member: "m", WS: "ws", CWD: "/repo", CLI: "codex", Status: "done", At: time.Now().UTC(), Paths: []string{"file.go"}}, []Finding{})
	srv := serveTest(t, f.s)
	post := func(id string) int {
		req, _ := http.NewRequest("POST", srv.URL+"/api/automation/notices/"+id+"/handoff", nil)
		req.Header.Set("Authorization", "Bearer "+strings.Repeat("a", 64))
		req.Header.Set("Origin", srv.URL)
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	for _, c := range []struct {
		id   string
		code int
	}{{n.ID, 200}, {n.ID, 409}, {none.ID, 409}, {"missing", 404}} {
		if got := post(c.id); got != c.code {
			t.Fatalf("%s: %d, want %d", c.id, got, c.code)
		}
	}
}
