package herdrcore

import (
	"context"
	"testing"
	"time"
)

type competingPlacement struct {
	*FramedClient
	beforeSave func()
}

func (c *competingPlacement) DocSet(ctx context.Context, name string, value any, version uint64) (*DocSetResult, error) {
	if f := c.beforeSave; f != nil {
		c.beforeSave = nil
		f()
	}
	return c.FramedClient.DocSet(ctx, name, value, version)
}

// A second app recognizes the same shell while our first placement is in
// flight. Use a real server so the conflict, labels and document have to agree.
func TestLiveSharedPlacement(t *testing.T) {
	iso := newIsolatedHC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	first := newLiveViewer(t, iso, true)
	term, err := first.TerminalRun(ctx, RunParams{Argv: []string{"/bin/cat"}, NoParent: true})
	if err != nil {
		t.Fatal(err)
	}
	defer first.TerminalKill(ctx, term.Address)
	peer := newLiveViewer(t, iso, false)
	var peerVersion uint64
	contender := &competingPlacement{FramedClient: first, beforeSave: func() {
		if err := SyncHerdrAppPlacement(ctx, peer, iso.root, "Project", "Peer title", term.Address); err != nil {
			t.Fatal(err)
		}
		if _, err := peer.TerminalLabel(ctx, term.Address, map[string]string{LabelHerdrSeen: "1"}); err != nil {
			t.Fatal(err)
		}
		doc, err := peer.DocGet(ctx, HerdrAppDocName)
		if err != nil {
			t.Fatal(err)
		}
		peerVersion = doc.Version
	}}
	if err := SyncHerdrAppPlacement(ctx, contender, iso.root, "Project", "Stale title", term.Address); err != nil {
		t.Fatal(err)
	}
	doc, err := peer.DocGet(ctx, HerdrAppDocName)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Version != peerVersion || ExtractHerdrAppTabTitles(doc.Value)[term.Address] != "Peer title" {
		t.Fatalf("concurrent placement was overwritten (v%d -> v%d): %s", peerVersion, doc.Version, doc.Value)
	}
	got, err := peer.TerminalGet(ctx, term.Address)
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels[LabelHerdrSeen] != "1" || got.Labels[LabelWhere] != "Project / Peer title" {
		t.Fatalf("stale labels after placement conflict: %v", got.Labels)
	}
}
