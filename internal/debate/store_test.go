package debate

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/statefile"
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

func TestStoreQuarantinesSchemaCorruptV1OnBootAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review-debates.json")
	payload := `{"version":1,"items":"corrupt"}`
	if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenAt(path, nil)
	if err != nil {
		t.Fatalf("OpenAt on schema-corrupt v1 failed: %v", err)
	}
	defer s.Close()

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt file remained at %s: %v", path, err)
	}
	matches, err := filepath.Glob(path + ".invalid-*")
	if err != nil || len(matches) != 1 {
		t.Fatalf("quarantine backups = %v, %v; want 1", matches, err)
	}
	if got, err := os.ReadFile(matches[0]); err != nil || string(got) != payload {
		t.Fatalf("quarantined bytes = %q, %v; want %q", got, err, payload)
	}
	if len(s.List("")) != 0 || s.Settings() != DefaultConfig() {
		t.Fatalf("store did not start empty after quarantine: items=%d settings=%+v", len(s.List("")), s.Settings())
	}

	// Subsequent writes succeed cleanly after quarantine.
	d, err := s.Create(Debate{WS: "w1", Status: StatusRunning, Config: DefaultConfig()})
	if err != nil {
		t.Fatalf("Create after quarantine failed: %v", err)
	}
	if len(s.List("w1")) != 1 || len(s.BusyIDs()) != 1 {
		t.Fatalf("created debate missing: list=%d busy=%v", len(s.List("w1")), s.BusyIDs())
	}

	// Runtime OnTextRewritten reload on a schema-corrupt file quarantines it,
	// clears stale items and loadErr, and allows subsequent writes.
	corruptReload := `{"version":1,"items":"corrupt-reload"}`
	if err := os.WriteFile(path, []byte(corruptReload), 0600); err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()
	if len(s.List("")) != 0 {
		t.Fatalf("stale debate survived corrupt reload: %+v", s.List(""))
	}
	if _, ok := s.Get(d.ID); ok {
		t.Fatalf("stale debate %s still retrievable after corrupt reload", d.ID)
	}
	matches, err = filepath.Glob(path + ".invalid-*")
	if err != nil || len(matches) != 2 {
		t.Fatalf("quarantine backups after reload = %v, %v; want 2", matches, err)
	}
	if _, err := s.Create(Debate{WS: "w1", Status: StatusRunning, Config: DefaultConfig()}); err != nil {
		t.Fatalf("Create after corrupt runtime reload failed: %v", err)
	}
}

func TestStoreReadOnlyNewerVersionsPreserveDiskAndSuppressEngine(t *testing.T) {
	t.Run("incompatible-v2", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "review-debates.json")
		original := []byte(`{"version":2,"items":{"v2":true}}`)
		if err := os.WriteFile(path, original, 0600); err != nil {
			t.Fatal(err)
		}
		s, err := OpenAt(path, nil)
		if err != nil {
			t.Fatalf("OpenAt on incompatible v2 failed: %v", err)
		}
		defer s.Close()

		if matches, _ := filepath.Glob(path + ".invalid-*"); len(matches) != 0 {
			t.Fatalf("newer-version file must not be quarantined: %v", matches)
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
			t.Fatalf("disk file changed: %q %v", got, err)
		}
		if len(s.List("")) != 0 || len(s.BusyIDs()) != 0 || len(s.ActiveIDs()) != 0 {
			t.Fatalf("incompatible v2 store unexpectedly populated: list=%d busy=%v active=%v", len(s.List("")), s.BusyIDs(), s.ActiveIDs())
		}
		var ro *statefile.ReadOnlyError
		if _, err := s.Create(Debate{WS: "w1", Status: StatusRunning, Config: DefaultConfig()}); !errors.As(err, &ro) {
			t.Fatalf("Create err = %v, want *statefile.ReadOnlyError", err)
		}
		if err := s.SetSettings(DefaultConfig()); !errors.As(err, &ro) {
			t.Fatalf("SetSettings err = %v, want *statefile.ReadOnlyError", err)
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
			t.Fatalf("disk file modified after refused writes: %q %v", got, err)
		}
	})

	t.Run("compatible-v2-readable-and-non-busy", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "review-debates.json")
		original := []byte(`{"version":2,"settings":{"maxRounds":5,"quietRounds":2},"items":[{"id":"d-future","ws":"w1","status":"running","round":1,"outs":[{"seq":1,"to":"reviewer","kind":"review","text":"pending","expect":true,"sent":false}]}]}`)
		if err := os.WriteFile(path, original, 0600); err != nil {
			t.Fatal(err)
		}
		s, err := OpenAt(path, nil)
		if err != nil {
			t.Fatalf("OpenAt on compatible v2 failed: %v", err)
		}
		defer s.Close()

		got, ok := s.Get("d-future")
		if !ok || got.Status != StatusRunning || got.WS != "w1" {
			t.Fatalf("compatible v2 debate must stay readable: ok=%v got=%+v", ok, got)
		}
		if len(s.List("w1")) != 1 || s.Settings().MaxRounds != 5 {
			t.Fatalf("compatible v2 list/settings unreadable: list=%d settings=%+v", len(s.List("w1")), s.Settings())
		}
		if ids := s.BusyIDs(); len(ids) != 0 {
			t.Fatalf("read-only store returned BusyIDs %v, want empty", ids)
		}
		if ids := s.ActiveIDs(); len(ids) != 0 {
			t.Fatalf("read-only store returned ActiveIDs %v, want empty", ids)
		}
		var ro *statefile.ReadOnlyError
		if _, err := s.Update("d-future", func(d *Debate) error { d.Status = StatusStopped; return nil }); !errors.As(err, &ro) {
			t.Fatalf("Update err = %v, want *statefile.ReadOnlyError", err)
		}
		if _, err := s.Create(Debate{WS: "w1", Status: StatusRunning, Config: DefaultConfig()}); !errors.As(err, &ro) {
			t.Fatalf("Create err = %v, want *statefile.ReadOnlyError", err)
		}
		if after, _ := s.Get("d-future"); after.Status != StatusRunning {
			t.Fatalf("failed Update mutated in-memory debate: %+v", after)
		}
		if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, original) {
			t.Fatalf("disk file changed: %q %v", raw, err)
		}
		// OnTextRewritten remains wired even when OpenAt tolerated ReadOnlyError.
		if err := os.WriteFile(path, []byte(`{"version":1,"items":[]}`), 0600); err != nil {
			t.Fatal(err)
		}
		statefile.TextRewritten()
		if _, err := s.Create(Debate{WS: "w1", Status: StatusRunning, Config: DefaultConfig()}); err != nil {
			t.Fatalf("Create after text rewrite back to v1 failed: %v", err)
		}
	})

	t.Run("too-old-v0-readonly", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "review-debates.json")
		original := []byte(`{"version":0,"items":[]}`)
		if err := os.WriteFile(path, original, 0600); err != nil {
			t.Fatal(err)
		}
		s, err := OpenAt(path, nil)
		if err != nil {
			t.Fatalf("OpenAt on v0 failed: %v", err)
		}
		defer s.Close()
		var ro *statefile.ReadOnlyError
		if _, err := s.Create(Debate{WS: "w1", Status: StatusRunning, Config: DefaultConfig()}); !errors.As(err, &ro) {
			t.Fatalf("Create on v0 err = %v, want *statefile.ReadOnlyError", err)
		}
		if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, original) {
			t.Fatalf("v0 disk file changed: %q %v", raw, err)
		}
	})
}

func TestStorePropagatesQuarantineFailure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.json")
	if err := os.WriteFile(target, []byte(`{"version":1,"items":"corrupt"}`), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "review-debates.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if s, err := OpenAt(link, nil); err == nil {
		s.Close()
		t.Fatal("OpenAt must fail when Reject/Quarantine cannot preserve a non-regular file")
	}
}
