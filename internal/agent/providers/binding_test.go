package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"loom/internal/agent/store"
)

func TestReadBindingConcurrentGrowthAndSizeLimit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const runID = "binding-toctou-run"
	dir, err := store.Dir(runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bindingPath := filepath.Join(dir, "binding.json")
	t.Cleanup(func() {
		explicitBindingCache.Lock()
		delete(explicitBindingCache.byPath, bindingPath)
		explicitBindingCache.Unlock()
	})

	small := Binding{SessionID: "s1"}
	large := Binding{
		SessionID:  "session-after-clear-0123456789",
		Transcript: filepath.Join(t.TempDir(), strings.Repeat("nested/", 40)+"transcript.jsonl"),
	}
	if err := store.Write(runID, "binding.json", small); err != nil {
		t.Fatal(err)
	}

	var stop atomic.Bool
	var writerErr atomic.Value
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			b := small
			if i%2 == 1 {
				b = large
			}
			if err := store.Write(runID, "binding.json", b); err != nil {
				writerErr.Store(err)
				return
			}
		}
	}()

	for i := range 600 {
		got, err := ReadBinding(runID)
		if err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("ReadBinding iteration %d failed under concurrent growth: %v", i, err)
		}
		if got != small && got != large {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("ReadBinding iteration %d returned unexpected binding %+v", i, got)
		}
	}
	stop.Store(true)
	wg.Wait()
	if err, ok := writerErr.Load().(error); ok && err != nil {
		t.Fatalf("concurrent store.Write failed: %v", err)
	}

	// Verify final stable binding is returned and cached accurately.
	finalBinding := Binding{SessionID: "s-final", Transcript: filepath.Join(t.TempDir(), "final.jsonl")}
	if err := store.Write(runID, "binding.json", finalBinding); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadBinding(runID); err != nil || got != finalBinding {
		t.Fatalf("ReadBinding final = (%+v, %v), want %+v", got, err, finalBinding)
	}
	explicitBindingCache.Lock()
	ent, cached := explicitBindingCache.byPath[bindingPath]
	explicitBindingCache.Unlock()
	if !cached || ent.binding != finalBinding {
		t.Fatalf("expected final binding cached, got cached=%v ent=%+v", cached, ent)
	}

	// Reject oversized binding.json (> 1 MiB) with *store.CorruptError without caching.
	oversized := `{"session_id":"big","transcript":"` + strings.Repeat("a", maxBindingBytes+64) + `"}`
	if err := os.WriteFile(bindingPath, []byte(oversized), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = ReadBinding(runID)
	var corrupt *store.CorruptError
	if !errors.As(err, &corrupt) {
		t.Fatalf("ReadBinding(>1 MiB) err = %v, want *store.CorruptError", err)
	}
	explicitBindingCache.Lock()
	_, cachedOversized := explicitBindingCache.byPath[bindingPath]
	explicitBindingCache.Unlock()
	if cachedOversized {
		t.Fatal("oversized binding must not remain in explicitBindingCache")
	}

	// Replacing oversized file with valid small binding recovers cleanly.
	if err := store.Write(runID, "binding.json", small); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadBinding(runID); err != nil || got != small {
		t.Fatalf("ReadBinding after recovery = (%+v, %v), want %+v", got, err, small)
	}
}
