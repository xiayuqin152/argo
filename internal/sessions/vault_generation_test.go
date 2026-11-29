package sessions

import (
	"context"
	"path/filepath"
	"testing"
)

// SnapshotGeneration moves on every published snapshot, including a
// content-unchanged rescan, so the Vault's body-search cache reruns a
// polled query after any index republish rather than serving stale hits.
func TestSnapshotGenerationBumpsOnPublish(t *testing.T) {
	ix, home, _ := newIndex(t)
	if gen := ix.SnapshotGeneration(); gen != 0 {
		t.Fatalf("generation before any publish = %d, want 0", gen)
	}
	path := filepath.Join(home, ".claude", "projects", "-work", "gen.jsonl")
	writeFile(t, path, `{"type":"user","sessionId":"gen","cwd":"/work","message":{"role":"user","content":"first"}}`+"\n")
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := ix.SnapshotGeneration()
	if first == 0 {
		t.Fatal("first scan did not publish a generation")
	}
	// An unchanged rescan republishes (scanLocked always publishes); the
	// generation must still move, because the Vault cannot distinguish a
	// no-op republish from one that changed rows.
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if second := ix.SnapshotGeneration(); second <= first {
		t.Fatalf("generation after rescan = %d, want > %d", second, first)
	}
}
