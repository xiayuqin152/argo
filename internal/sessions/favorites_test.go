package sessions

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFavoritesDurableIdentity(t *testing.T) {
	ix, home, _ := newIndex(t)
	ix.opts.FavoritesPath = filepath.Join(t.TempDir(), "favorites.json")
	p := filepath.Join(home, ".claude", "projects", "-work", "shared.jsonl")
	original := `{"type":"user","sessionId":"shared","cwd":"/work","message":{"role":"user","content":"prompt"}}` + "\n"
	writeFile(t, p, original)
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _ := ix.Snapshot()
	s := list[0]
	source := SessionSource(s)
	if err := ix.SetFavorite(context.Background(), s.Engine, s.ID, source, true); err != nil {
		t.Fatal(err)
	}
	first, err := ix.Favorites()
	if err != nil {
		t.Fatal(err)
	}
	if !first.Contains(s) {
		t.Fatal("favorite missing")
	}
	otherEngine := s
	otherEngine.Engine = "codex"
	otherSource := s
	otherSource.Home += "-other"
	if first.Contains(otherEngine) || first.Contains(otherSource) {
		t.Fatal("favorite leaked across native identity")
	}
	if err := ix.SetFavorite(context.Background(), s.Engine, s.ID, source, true); err != nil {
		t.Fatal(err)
	}
	unchanged, _ := ix.Favorites()
	if unchanged.Revision != first.Revision {
		t.Fatal("idempotent write advanced state")
	}
	appendFile(t, p, `{"type":"assistant","message":{"role":"assistant","content":"appended answer"}}`+"\n")
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _ = ix.Snapshot()
	if SessionSource(list[0]) != source || !first.Contains(list[0]) {
		t.Fatal("append changed native identity")
	}
	restart := New(ix.opts)
	durable, err := restart.Favorites()
	if err != nil || !durable.Contains(s) {
		t.Fatalf("restart lost favorite: %v", err)
	}
	if err := restart.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := restart.SetFavorite(context.Background(), s.Engine, s.ID, source, false); err != nil {
		t.Fatal(err)
	}
	removed, err := New(ix.opts).Favorites()
	if err != nil || removed.Contains(s) {
		t.Fatalf("unstar not durable: %v", err)
	}
	if first.Contains(s) != true {
		t.Fatal("mutation changed earlier request snapshot")
	}
	b, err := os.ReadFile(p)
	if err != nil || !bytes.HasPrefix(b, []byte(original)) {
		t.Fatal("native transcript changed")
	}
	if err := ix.SetFavorite(context.Background(), s.Engine, s.ID, "stale-source", true); !errors.Is(err, ErrFavoriteSourceChanged) {
		t.Fatalf("stale source: %v", err)
	}
}

func TestFavoritesRefuseUnreadableAndFailedWrites(t *testing.T) {
	for _, content := range []string{"", "{broken", `{"version":2,"sources":{"future":true}}`, `{"version":1,"sources":"invalid"}`} {
		t.Run(content, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "favorites.json")
			writeFile(t, p, content)
			ix := New(Options{FavoritesPath: p})
			if _, err := ix.Favorites(); err == nil {
				t.Fatal("unreadable state accepted")
			}
			got, _ := os.ReadFile(p)
			if string(got) != content {
				t.Fatal("unreadable state overwritten")
			}
		})
	}
	ix, home, _ := newIndex(t)
	p := filepath.Join(home, ".claude", "projects", "-work", "failure.jsonl")
	writeFile(t, p, `{"type":"user","sessionId":"failure","cwd":"/work","message":{"role":"user","content":"prompt"}}`+"\n")
	ix.opts.FavoritesPath = filepath.Join(t.TempDir(), "state", "favorites.json")
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	before, err := ix.Favorites()
	if err != nil {
		t.Fatal(err)
	}
	list, _ := ix.Snapshot()
	s := list[0]
	source := SessionSource(s)
	if err := ix.SetFavorite(context.Background(), s.Engine, s.ID, source, true); err != nil {
		t.Fatal(err)
	}
	saved, _ := os.ReadFile(ix.opts.FavoritesPath)
	before, _ = ix.Favorites()
	// Preserve an existing favorite when an on-disk state becomes unreadable.
	for _, broken := range []string{"{broken", `{"version":2,"sources":{"future":true}}`} {
		writeFile(t, ix.opts.FavoritesPath, broken)
		if err := ix.SetFavorite(context.Background(), s.Engine, s.ID, source, false); err == nil {
			t.Fatal("unreadable state overwritten")
		}
		got, _ := os.ReadFile(ix.opts.FavoritesPath)
		if string(got) != broken {
			t.Fatal("damaged state changed")
		}
		after, _ := ix.Favorites()
		if after.Revision != before.Revision || !after.Contains(s) {
			t.Fatal("failed save cleared the existing favorite")
		}
	}
	writeFile(t, ix.opts.FavoritesPath, string(saved))
	// The record stays readable while its directory refuses an atomic save.
	dir := filepath.Dir(ix.opts.FavoritesPath)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	if err := ix.SetFavorite(context.Background(), s.Engine, s.ID, source, false); err == nil {
		t.Fatal("failed save reported success")
	}
	after, _ := ix.Favorites()
	if after.Revision != before.Revision || !after.Contains(s) {
		t.Fatal("failed save committed in memory")
	}
	preserved, err := os.ReadFile(ix.opts.FavoritesPath)
	if err != nil || !bytes.Equal(saved, preserved) {
		t.Fatal("saved favorites lost")
	}

}
