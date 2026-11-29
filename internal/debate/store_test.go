package debate

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestStorePersistsAndRestores(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review-debates.json")
	var seen []string
	s, err := OpenAt(path, func(d Debate) { seen = append(seen, d.Status) })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.Settings(); got != DefaultConfig() {
		t.Fatalf("settings default %+v", got)
	}
	d, err := s.Create(Debate{WS: "w1", Status: StatusBriefing, Config: DefaultConfig(), Author: Side{Role: RoleAuthor, Terminal: "t1"}})
	if err != nil || d.ID == "" {
		t.Fatalf("create: %+v %v", d, err)
	}
	if _, err := s.Update(d.ID, func(x *Debate) error {
		x.Status, x.Round = StatusRunning, 2
		x.Enqueue(RoleReviewer, OutReview, "hello", true)
		x.ApplyTurn(RoleReviewer, "[F1][阻塞] a", t0)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A refused change leaves memory and disk as they were.
	boom := errors.New("boom")
	if _, err := s.Update(d.ID, func(x *Debate) error { x.Status = StatusStopped; return boom }); !errors.Is(err, boom) {
		t.Fatalf("err %v", err)
	}
	if got, _ := s.Get(d.ID); got.Status != StatusRunning {
		t.Fatalf("rolled back status %q", got.Status)
	}
	// SetTokens only updates memory (the engine measures them again after a restart).
	s.SetTokens(d.ID, 10, 20)
	if got, _ := s.Get(d.ID); got.Tokens() != 30 {
		t.Fatalf("tokens %d", got.Tokens())
	}
	if err := s.SetSettings(Config{MaxRounds: 5, QuietRounds: 2, ArgueSuggestions: true, TokenBudget: 50000}); err != nil {
		t.Fatal(err)
	}
	if s.SetSettings(Config{MaxRounds: 0, QuietRounds: 1}) == nil {
		t.Fatal("invalid settings accepted")
	}

	again, err := OpenAt(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	got, ok := again.Get(d.ID)
	if !ok || got.Status != StatusRunning || got.Round != 2 || got.Author.Terminal != "t1" {
		t.Fatalf("restored %+v", got)
	}
	if len(got.Outs) != 1 || got.Outs[0].Text != "hello" || len(got.Disputes) != 1 || got.Disputes[0].ID != "F1" {
		t.Fatalf("restored outs/disputes %+v", got)
	}
	if c := again.Settings(); c.MaxRounds != 5 || !c.ArgueSuggestions || c.TokenBudget != 50000 {
		t.Fatalf("settings %+v", c)
	}
	if ids := again.ActiveIDs(); len(ids) != 1 || ids[0] != d.ID {
		t.Fatalf("active %v", ids)
	}
	if len(again.List("w1")) != 1 || len(again.List("w2")) != 0 {
		t.Fatal("list is per workspace")
	}
	if len(seen) == 0 {
		t.Fatal("changes must be published")
	}
}

func TestStoreKeepsAtMostMaxFinishedFirst(t *testing.T) {
	s, err := OpenAt(filepath.Join(t.TempDir(), "r.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	live, _ := s.Create(Debate{WS: "w", Status: StatusRunning, Config: DefaultConfig()})
	for i := 0; i < maxKept+5; i++ {
		if _, err := s.Create(Debate{WS: "w", Status: StatusStopped, Config: DefaultConfig()}); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(s.List("")); n != maxKept {
		t.Fatalf("kept %d", n)
	}
	if _, ok := s.Get(live.ID); !ok {
		t.Fatal("an active debate must never be pruned")
	}
}
