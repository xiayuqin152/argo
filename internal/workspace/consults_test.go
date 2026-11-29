package workspace

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestConsultRecordPersistsAndMergesOneReply(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "store", "workspaces.json")
	s := OpenAt(path)
	p, ws, err := s.CreateProject("项目", base)
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := s.Create("另一个工作区", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.CreateConsult(ws.ID, "  哪个方案更稳？\r\n", "证据：两个实现\r\n", []ConsultTarget{
		{Run: "run-a", Name: "甲", Engine: "claude", Autonomy: "readonly"},
		{Run: "run-b", Name: "乙", Engine: "codex", Autonomy: "full"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == "" || len(c.Targets) != 2 || c.Question != "哪个方案更稳？" || c.Evidence != "证据：两个实现" {
		t.Fatalf("created: %+v", c)
	}
	for _, target := range c.Targets {
		if len(target.Replies) != 1 || target.Replies[0].ID == "" || target.Replies[0].Status != ConsultSending {
			t.Fatalf("initial reply: %+v", target)
		}
	}
	if got, _ := s.Get(sibling.ID); len(got.Consults) != 0 {
		t.Fatalf("sibling received the record: %+v", got.Consults)
	}

	a := c.Targets[0].Replies[0]
	turn, prompt, answer, empty := 3, "native-a", "甲的**结论**", ""
	from, answered := turn, prompt
	got, err := s.UpdateConsultReply(ws.ID, c.ID, "run-a", a.ID, ConsultReplyPatch{Status: ConsultWaiting, FromTurn: &from, Prompt: &answered, Error: &empty})
	if err != nil || got.Targets[0].Replies[0].FromTurn != 3 || got.Targets[0].Replies[0].Prompt != "native-a" {
		t.Fatalf("waiting patch: %+v %v", got, err)
	}
	got, err = s.UpdateConsultReply(ws.ID, c.ID, "run-a", a.ID, ConsultReplyPatch{Status: ConsultAnswered, Answer: &answer, Error: &empty})
	if err != nil || got.Targets[0].Replies[0].Answer != answer || got.Targets[0].Replies[0].AnsweredAt.IsZero() {
		t.Fatalf("answer patch: %+v %v", got, err)
	}
	// Updating A leaves B and the already collected fields of A alone.
	other := got.Targets[1].Replies[0]
	if other.Status != ConsultSending || got.Targets[0].Replies[0].Prompt != prompt {
		t.Fatalf("merge clobbered another reply: %+v", got.Targets)
	}
	unchanged := got.Targets[0].Replies[0].Updated
	got, err = s.UpdateConsultReply(ws.ID, c.ID, "run-a", a.ID, ConsultReplyPatch{Status: ConsultAnswered, Answer: &answer, Error: &empty})
	if err != nil || !got.Targets[0].Replies[0].Updated.Equal(unchanged) {
		t.Fatalf("idempotent patch rewrote the record: %v %v", got.Targets[0].Replies[0].Updated, unchanged)
	}
	if _, _, err := s.AddConsultReply(ws.ID, c.ID, "run-b", "先追问"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("follow-up while the first reply is pending: %v", err)
	}
	got, follow, err := s.AddConsultReply(ws.ID, c.ID, "run-a", "再解释依据")
	if err != nil || follow.ID == "" || follow.Question != "再解释依据" || len(got.Targets[0].Replies) != 2 || len(got.Targets[1].Replies) != 1 {
		t.Fatalf("follow-up: %+v %+v %v", got, follow, err)
	}

	reopened, err := OpenAt(path).Get(ws.ID)
	if err != nil || len(reopened.Consults) != 1 || reopened.Consults[0].Targets[0].Replies[0].Answer != answer || reopened.Consults[0].Targets[0].Replies[1].Question != "再解释依据" {
		t.Fatalf("reopened: %+v %v", reopened.Consults, err)
	}
	if _, err := s.UpdateConsultReply(ws.ID, c.ID, "run-a", "missing", ConsultReplyPatch{Status: ConsultWaiting}); !errors.Is(err, ErrConsultNotFound) {
		t.Fatalf("unknown reply: %v", err)
	}
	if _, err := s.UpdateConsultReply("missing", c.ID, "run-a", a.ID, ConsultReplyPatch{Status: ConsultWaiting}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown workspace: %v", err)
	}
	// The consultation is part of the workspace backup too, not a side file.
	record, err := s.Get(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ws.ID); err != nil {
		t.Fatal(err)
	}
	restored, err := s.Restore(record)
	if err != nil || len(restored.Consults) != 1 || restored.Consults[0].Targets[0].Replies[0].Answer != answer {
		t.Fatalf("restored consultation: %+v %v", restored.Consults, err)
	}
}

// The page reads a revision and sends it back: a window whose snapshot is
// older must not overwrite a newer save, and an answered column is final even
// for a client that sends no revision at all.
func TestConsultReplyRefusesStaleAndAnsweredDowngrades(t *testing.T) {
	base := t.TempDir()
	s := OpenAt(filepath.Join(base, "workspaces.json"))
	_, ws, err := s.CreateProject("项目", base)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.CreateConsult(ws.ID, "问题", "", []ConsultTarget{
		{Run: "run-a", Name: "甲", Engine: "claude"},
		{Run: "run-b", Name: "乙", Engine: "codex"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reply := c.Targets[0].Replies[0]
	stale := reply.Updated
	answer, other, note := "甲的结论", "甲的新结论", "超时"
	got, err := s.UpdateConsultReply(ws.ID, c.ID, "run-a", reply.ID,
		ConsultReplyPatch{Status: ConsultAnswered, Answer: &answer, Updated: &stale})
	if err != nil || got.Targets[0].Replies[0].Answer != answer {
		t.Fatalf("answered with the read revision: %+v %v", got, err)
	}
	// Window B read the same revision and timed out later: refused.
	if _, err := s.UpdateConsultReply(ws.ID, c.ID, "run-a", reply.ID,
		ConsultReplyPatch{Status: ConsultTimeout, Error: &note, Updated: &stale}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale write: %v", err)
	}
	// An older client without a revision cannot downgrade either.
	if _, err := s.UpdateConsultReply(ws.ID, c.ID, "run-a", reply.ID,
		ConsultReplyPatch{Status: ConsultWaiting}); !errors.Is(err, ErrConflict) {
		t.Fatalf("answered downgrade: %v", err)
	}
	current := got.Targets[0].Replies[0].Updated
	if current.Equal(stale) {
		t.Fatal("the answered write did not move the revision")
	}
	stored, err := s.Get(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	r := stored.Consults[0].Targets[0].Replies[0]
	if r.Status != ConsultAnswered || r.Answer != answer || r.AnsweredAt.IsZero() {
		t.Fatalf("refused writes changed the answer: %+v", r)
	}
	// With the revision just read, the same window may still update it.
	got, err = s.UpdateConsultReply(ws.ID, c.ID, "run-a", reply.ID,
		ConsultReplyPatch{Status: ConsultAnswered, Answer: &other, Updated: &current})
	if err != nil || got.Targets[0].Replies[0].Answer != other {
		t.Fatalf("current revision: %+v %v", got, err)
	}
	// A stale revision is refused even when the status change itself would be
	// allowed (error → timeout): a newer window's result must not be replaced
	// by an older snapshot.
	replyB := c.Targets[1].Replies[0]
	readB := replyB.Updated
	oldNote := "旧错误"
	if _, err := s.UpdateConsultReply(ws.ID, c.ID, "run-b", replyB.ID,
		ConsultReplyPatch{Status: ConsultError, Error: &oldNote, Updated: &readB}); err != nil {
		t.Fatalf("first write on the other column: %v", err)
	}
	if _, err := s.UpdateConsultReply(ws.ID, c.ID, "run-b", replyB.ID,
		ConsultReplyPatch{Status: ConsultTimeout, Error: &note, Updated: &readB}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale non-downgrade write: %v", err)
	}
	if stored, _ := s.Get(ws.ID); stored.Consults[0].Targets[1].Replies[0].Status != ConsultError {
		t.Fatalf("the stale write overwrote the newer column: %+v", stored.Consults[0].Targets[1].Replies[0])
	}
}

// Two windows that read the same revision and save at the same time: exactly
// one write wins and the column is the winner's whole result, never a mix.
func TestConsultReplyConcurrentWindowsKeepOneWinner(t *testing.T) {
	base := t.TempDir()
	s := OpenAt(filepath.Join(base, "workspaces.json"))
	_, ws, err := s.CreateProject("项目", base)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.CreateConsult(ws.ID, "问题", "", []ConsultTarget{
		{Run: "run-a", Name: "甲", Engine: "claude"},
		{Run: "run-b", Name: "乙", Engine: "codex"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reply := c.Targets[0].Replies[0]
	read := reply.Updated
	answer, note := "并发结论", "等待回答超时"
	patches := []ConsultReplyPatch{
		{Status: ConsultAnswered, Answer: &answer, Updated: &read},
		{Status: ConsultTimeout, Error: &note, Updated: &read},
	}
	errs := make([]error, len(patches))
	var wg sync.WaitGroup
	for i := range patches {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.UpdateConsultReply(ws.ID, c.ID, "run-a", reply.ID, patches[i])
		}(i)
	}
	wg.Wait()
	winners := 0
	for _, err := range errs {
		if err == nil {
			winners++
		} else if !errors.Is(err, ErrConflict) {
			t.Fatalf("loser error = %v, want a conflict", err)
		}
	}
	if winners != 1 {
		t.Fatalf("winners = %d, want exactly one: %v", winners, errs)
	}
	stored, err := s.Get(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	r := stored.Consults[0].Targets[0].Replies[0]
	want := ConsultTimeout
	if errs[0] == nil {
		want = ConsultAnswered
	}
	if r.Status != want {
		t.Fatalf("status = %q, want the winner's %q", r.Status, want)
	}
	if want == ConsultAnswered && (r.Answer != answer || r.AnsweredAt.IsZero()) {
		t.Fatalf("the answered winner = %+v", r)
	}
	if want == ConsultTimeout && (!r.AnsweredAt.IsZero() || r.Answer != "") {
		t.Fatalf("the timeout loser left answer state = %+v", r)
	}

	// A race whose statuses the answered rule would let through either way
	// (waiting and error are both allowed from sending, in any order): only
	// the revision precondition keeps one window from overwriting the other.
	replyB := c.Targets[1].Replies[0]
	readB := replyB.Updated
	prompt, noteB := "native-b", "窗口 B 的错误"
	patches = []ConsultReplyPatch{
		{Status: ConsultWaiting, Prompt: &prompt, Updated: &readB},
		{Status: ConsultError, Error: &noteB, Updated: &readB},
	}
	errs = make([]error, len(patches))
	for i := range patches {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.UpdateConsultReply(ws.ID, c.ID, "run-b", replyB.ID, patches[i])
		}(i)
	}
	wg.Wait()
	winners = 0
	for _, err := range errs {
		if err == nil {
			winners++
		} else if !errors.Is(err, ErrConflict) {
			t.Fatalf("loser error = %v, want a conflict", err)
		}
	}
	if winners != 1 {
		t.Fatalf("winners = %d, want exactly one: %v", winners, errs)
	}
	stored, err = s.Get(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	rB := stored.Consults[0].Targets[1].Replies[0]
	if errs[0] == nil {
		if rB.Status != ConsultWaiting || rB.Prompt != prompt || rB.Error != "" {
			t.Fatalf("the waiting winner = %+v", rB)
		}
	} else if rB.Status != ConsultError || rB.Error != noteB {
		t.Fatalf("the error winner = %+v", rB)
	}
}

func TestConsultValidationAndRetention(t *testing.T) {
	base := t.TempDir()
	s := OpenAt(filepath.Join(base, "workspaces.json"))
	_, ws, err := s.CreateProject("项目", base)
	if err != nil {
		t.Fatal(err)
	}
	targets := []ConsultTarget{{Run: "a", Name: "A", Engine: "claude"}, {Run: "b", Name: "B", Engine: "codex"}}
	for _, c := range []struct {
		name     string
		question string
		evidence string
		targets  []ConsultTarget
	}{
		{"empty question", "", "", targets},
		{"control", "a\rb", "", targets},
		{"one target", "q", "", targets[:1]},
		{"duplicate", "q", "", []ConsultTarget{targets[0], targets[0]}},
		{"manual engine", "q", "", []ConsultTarget{targets[0], {Run: "c", Name: "C", Engine: "other"}}},
		{"bad autonomy", "q", "", []ConsultTarget{targets[0], {Run: "b", Name: "B", Engine: "codex", Autonomy: "root"}}},
		{"long evidence", "q", strings.Repeat("x", maxConsultEvidence+1), targets},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := s.CreateConsult(ws.ID, c.question, c.evidence, c.targets); !errors.Is(err, ErrInvalid) {
				t.Fatalf("CreateConsult: %v", err)
			}
		})
	}
	for i := 0; i < maxConsults+1; i++ {
		if _, err := s.CreateConsult(ws.ID, "问题", "", targets); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Get(ws.ID)
	if err != nil || len(got.Consults) != maxConsults {
		t.Fatalf("retention: %d %v", len(got.Consults), err)
	}
	c := got.Consults[0]
	r := c.Targets[0].Replies[0]
	bad := "bad"
	if _, err := s.UpdateConsultReply(ws.ID, c.ID, "a", r.ID, ConsultReplyPatch{Status: bad}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad status: %v", err)
	}
	if _, err := s.UpdateConsultReply(ws.ID, c.ID, "a", r.ID, ConsultReplyPatch{Status: ConsultAnswered}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("answered without text: %v", err)
	}
}
