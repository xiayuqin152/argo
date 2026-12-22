package usagestats

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestUsageScanScale measures one incremental scan over a transcript tree the
// size of this machine's week (Claude 1.7 GB / 348 sessions, Codex 3.8 GB).
// It is opt-in because the synthetic files are large (sparse, so the on-disk
// cost is small but the stat/walk work is real):
//
//	LOOM_USAGE_SCALE_TEST=1 go test ./internal/usagestats -run TestUsageScanScale -v -count=1
//
// The decision F10 needs is whether the scan can run synchronously before the
// first summary after an idle period (≤300 ms).
func TestUsageScanScale(t *testing.T) {
	if os.Getenv("LOOM_USAGE_SCALE_TEST") != "1" {
		t.Skip("set LOOM_USAGE_SCALE_TEST=1 to build the 5.5 GB synthetic tree")
	}
	base := t.TempDir()
	claude := filepath.Join(base, "claude")
	codex := filepath.Join(base, "codex")
	now := time.Now().Add(-time.Hour)
	claudeSize := int64(1700 * 1024 * 1024 / 348)
	codexSize := int64(3800 * 1024 * 1024 / 600)
	state := map[string]*fileState{}
	mk := func(engine, dir, name string, size int64) string {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		// A valid first record so prefixHash has real bytes; the rest is a hole.
		line := `{"type":"user","timestamp":"2026-11-02T10:00:00+08:00"}` + "\n"
		if engine == "codex" {
			line = `{"type":"session_meta","payload":{"cwd":"/work/proj","model":"gpt-5"}}` + "\n"
		}
		if _, err := f.WriteString(line); err != nil {
			t.Fatal(err)
		}
		if os.Getenv("LOOM_USAGE_SCALE_REAL") == "1" {
			// Real bytes: the scan reads and prefilters them, as it does for a
			// real transcript tree. The sparse mode measures stat/walk only.
			block := make([]byte, 1<<20)
			for i := 0; i < len(block); i += len(line) {
				copy(block[i:], line)
			}
			for written := int64(len(line)); written < size; {
				n := int64(len(block))
				if remain := size - written; remain < n {
					n = remain
				}
				if _, err := f.Write(block[:n]); err != nil {
					t.Fatal(err)
				}
				written += n
			}
		} else if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now, now); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		head, err := prefixHash(path, headBytes)
		if err != nil {
			t.Fatal(err)
		}
		state[path] = &fileState{Path: path, Engine: engine, Label: engineLabel(engine), Home: filepath.Join(base, engine),
			Identity: identityOf(info), Head: head, Offset: info.Size(), Size: info.Size(), MTime: info.ModTime()}
		return path
	}
	for i := 0; i < 348; i++ {
		mk("claude", filepath.Join(claude, "projects", "-work-proj"), fmt.Sprintf("s%03d.jsonl", i), claudeSize)
	}
	for i := 0; i < 600; i++ {
		mk("codex", filepath.Join(codex, "sessions", "2026", "11", "02"), fmt.Sprintf("rollout-%03d.jsonl", i), codexSize)
	}
	svc, err := New(Options{
		StateFile: filepath.Join(base, "state", "usage-stats.json"),
		Location:  time.Local, Now: time.Now,
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Warm cache: every file is already fully read (actionKeep), so this
	// measures the steady-state incremental pass without reading 5.5 GB.
	svc.files, svc.loaded = state, true
	start := time.Now()
	if err := svc.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	warm := time.Since(start)

	// Post-idle growth: 100 transcripts grew by 64 KB each (6.4 MB of new
	// records), which is what the first scan after idle actually reads.
	appendLine := `{"type":"assistant","message":{"model":"claude-sonnet-4-5","usage":{"input_tokens":1,"output_tokens":1}},"timestamp":"2026-11-02T10:05:00+08:00"}` + "\n"
	n := 0
	for path := range state {
		if n >= 100 {
			break
		}
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		chunk := appendLine + string(make([]byte, 65536-len(appendLine)))
		if _, err := f.WriteString(chunk); err != nil {
			t.Fatal(err)
		}
		f.Close()
		n++
	}
	start = time.Now()
	if err := svc.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	appended := time.Since(start)

	// Worst case: nothing was cached (the tree is entirely new to this
	// process), so the scan reads every byte. This is the cost a synchronous
	// first summary would pay when loomd was not running while the tree grew.
	svc.files, svc.loaded = nil, false
	_ = os.Remove(filepath.Join(base, "state", "usage-stats.json"))
	start = time.Now()
	if err := svc.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	cold := time.Since(start)
	total := int64(0)
	for _, st := range svc.files {
		total += st.Size
	}
	t.Logf("tree files=%d bytes=%d (%.2f GB)", len(svc.files), total, float64(total)/(1<<30))
	t.Logf("incremental scan: warm=%v, with 6.4 MB appended=%v, cold full tree=%v", warm, appended, cold)
	if appended > 300*time.Millisecond {
		t.Logf("over 300 ms: the summary must return cache first and re-fetch when the scan lands")
	} else {
		t.Logf("≤300 ms: the first summary may wait for this scan")
	}
}
