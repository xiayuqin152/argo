package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestVaultColdPublishScaling(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			const count = 10000
			ix := New(Options{})
			ix.states = make(map[string]*fileState)
			states := make(map[string]*fileState, count)
			for number := 1; number <= count; number++ {
				id := fmt.Sprintf("session-%05d", number)
				states[id] = &fileState{ID: id, Engine: "claude", Root: true, FirstPrompt: "fresh"}
				if cached {
					ix.states[id] = &fileState{ID: id, Engine: "claude", Root: true, FirstPrompt: "cached"}
				}
			}
			ix.beginVaultScan()
			ix.vaultTotal(count)
			ix.publishVault(ix.states)
			initial, status := ix.Snapshot()
			wantInitial := 0
			if cached {
				wantInitial = count
			}
			if len(initial) != wantInitial || status.Generation != 1 || !status.Scanning {
				t.Fatalf("initial rows=%d status=%+v", len(initial), status)
			}
			next := make(map[string]*fileState, count)
			var thresholds []int
			projected := 0
			for number := 1; number <= count; number++ {
				id := fmt.Sprintf("session-%05d", number)
				next[id] = states[id]
				before := ix.SnapshotGeneration()
				ix.vaultScanned(next)
				generation := ix.SnapshotGeneration()
				if ix.vaultStatus.Scanned != number || ix.vaultStatus.Total != count {
					t.Fatalf("progress at %d: %+v", number, ix.vaultStatus)
				}
				if generation == before {
					continue
				}
				if generation != before+1 {
					t.Fatalf("generation at %d: %d -> %d", number, before, generation)
				}
				thresholds = append(thresholds, number)
				list, status := ix.Snapshot()
				wantRows := number
				if cached {
					wantRows = count
				}
				if len(list) != wantRows || status.Generation != generation || !status.Updated.IsZero() {
					t.Fatalf("partial at %d: rows=%d status=%+v", number, len(list), status)
				}
				projected += wantRows
				for position, session := range list {
					wantPrompt := "fresh"
					if cached && position >= number {
						wantPrompt = "cached"
					}
					if session.ID != fmt.Sprintf("session-%05d", position+1) || session.FirstPrompt != wantPrompt {
						t.Fatalf("partial at %d row %d: %+v", number, position, session)
					}
				}
			}
			wantThresholds := []int{32, 64, 128, 256, 512, 1024, 2048, 4096, 8192}
			if !reflect.DeepEqual(thresholds, wantThresholds) {
				t.Fatalf("partial thresholds=%v, want %v", thresholds, wantThresholds)
			}
			wantProjected := 16352
			if cached {
				wantProjected = 90000
			}
			if projected != wantProjected {
				t.Fatalf("partial projection inputs=%d, want %d", projected, wantProjected)
			}
			ix.states = next
			ix.publishVault(next)
			ix.endVaultScan(nil)
			list, status := ix.Snapshot()
			if len(list) != count || status.Scanned != count || status.Generation != 11 || status.Scanning || status.Updated.IsZero() {
				t.Fatalf("final rows=%d status=%+v", len(list), status)
			}
			for _, session := range list {
				if session.FirstPrompt != "fresh" {
					t.Fatalf("final cached row: %+v", session)
				}
			}
			t.Logf("measured partial publishes=%d thresholds=%v; derived partial projection inputs=%d (all states unique valid roots)", len(thresholds), thresholds, projected)
			ix.beginVaultScan()
			ix.publishVault(ix.states)
			for number := 0; number < count; number++ {
				ix.vaultScanned(next)
			}
			if ix.SnapshotGeneration() != 12 || ix.vaultStatus.Scanned != count {
				t.Fatalf("warm partial publish: %+v", ix.vaultStatus)
			}
			ix.publishVault(next)
			ix.endVaultScan(nil)
			if ix.SnapshotGeneration() != 13 {
				t.Fatalf("warm final generation=%d", ix.SnapshotGeneration())
			}
		})
	}
}

func TestVaultColdPublishCancelRetry(t *testing.T) {
	ix, home, _ := newIndex(t)
	const count = 70
	for number := 0; number < count; number++ {
		id := fmt.Sprintf("retry-%03d", number)
		writeFile(t, filepath.Join(home, ".claude", "projects", "-work", id+".jsonl"), `{"type":"user","sessionId":"`+id+`","message":{"role":"user","content":"prompt"}}`+"\n")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	saved := recordReader
	defer func() { recordReader = saved }()
	reads := 0
	recordReader = func(file *os.File) io.Reader {
		reads++
		if reads == 33 {
			list, status := ix.Snapshot()
			if len(list) != 32 || status.Scanned != 32 || status.Generation != 2 {
				t.Fatalf("first 32: rows=%d status=%+v", len(list), status)
			}
		}
		if reads == 41 {
			cancel()
		}
		return file
	}
	if err := ix.Scan(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled scan: %v", err)
	}
	list, status := ix.Snapshot()
	if len(list) != 32 || status.Scanned != 40 || status.Generation != 2 || status.Scanning || !status.Updated.IsZero() || status.Error != context.Canceled.Error() {
		t.Fatalf("canceled rows=%d status=%+v", len(list), status)
	}
	recordReader = func(file *os.File) io.Reader { return file }
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, status = ix.Snapshot()
	if len(list) != count || status.Scanned != count || status.Generation != 6 || status.Scanning || status.Updated.IsZero() || status.Error != "" {
		t.Fatalf("retry rows=%d status=%+v", len(list), status)
	}
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ix.SnapshotGeneration() != 8 {
		t.Fatalf("warm generation=%d", ix.SnapshotGeneration())
	}
}

func TestVaultColdPublishFailureRetry(t *testing.T) {
	ix, home, cache := newIndex(t)
	writeFile(t, filepath.Join(home, ".claude", "projects", "-work", "failure.jsonl"), `{"type":"user","sessionId":"failure","message":{"role":"user","content":"prompt"}}`+"\n")
	ix.opts.CacheDir = ""
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	if err := ix.Scan(context.Background()); err == nil {
		t.Fatal("missing cache location must fail")
	}
	_, status := ix.Snapshot()
	if status.Error == "" || status.Scanning || !status.Updated.IsZero() || status.Generation != 0 {
		t.Fatalf("failed scan: %+v", status)
	}
	t.Setenv("HOME", home)
	ix.opts.CacheDir = cache
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, status := ix.Snapshot()
	if len(list) != 1 || status.Scanned != 1 || status.Total != 1 || status.Generation != 2 || status.Scanning || status.Updated.IsZero() || status.Error != "" {
		t.Fatalf("failure retry rows=%d status=%+v", len(list), status)
	}
}
