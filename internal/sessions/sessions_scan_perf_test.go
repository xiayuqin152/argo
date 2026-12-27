package sessions

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

// buildScanFixture writes n Claude transcripts of about sizeKB each into a
// fresh home and returns the index, home and cache paths. The records mix the
// bulk assistant lines (skipped after the first visible reply) with real user
// prompts so the cold scan exercises the same parse/normalize path production does.
func buildScanFixture(b testing.TB, n, sizeKB int) (*Index, string, string) {
	b.Helper()
	base := b.TempDir()
	home, cache := filepath.Join(base, "home"), filepath.Join(base, "cache")
	b.Setenv("HOME", home)
	dir := filepath.Join(home, ".claude", "projects", "-perf")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		b.Fatal(err)
	}
	pad := strings.Repeat("z", 1024)
	line := func(i int, kind string) string {
		return fmt.Sprintf(`{"type":%q,"sessionId":"s","cwd":"/perf","timestamp":"2026-11-05T10:00:%02dZ","message":{"role":"user","content":"prompt %d %s"}}`+"\n",
			kind, i%60, i, pad)
	}
	for i := 0; i < n; i++ {
		var sb strings.Builder
		sb.WriteString(line(i, "user"))
		for sb.Len() < sizeKB*1024 {
			sb.WriteString(line(i, "assistant"))
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("5f0c6a7e-0000-4000-8000-%012d.jsonl", i)), []byte(sb.String()), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	return New(Options{CacheDir: cache}), home, cache
}

// BenchmarkIndexColdScan measures a from-scratch scan that reads and parses
// every transcript (the post-upgrade path when no reusable cache exists).
func BenchmarkIndexColdScan(b *testing.B) {
	ix, _, _ := buildScanFixture(b, 200, 64)
	ctx := context.Background()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		// A fresh index over the same (but now cache-less) directory forces a
		// full re-read each iteration.
		fresh := New(Options{CacheDir: filepath.Join(ix.opts.CacheDir, fmt.Sprintf("cold-%d", n))})
		if rows, err := fresh.List(ctx, ""); err != nil || len(rows) != 200 {
			b.Fatalf("cold scan: rows=%d err=%v", len(rows), err)
		}
	}
}

// BenchmarkIndexWarmScan measures the steady-state scan: every transcript is
// unchanged, so it is stat-only and must not open a file's contents.
func BenchmarkIndexWarmScan(b *testing.B) {
	ix, _, _ := buildScanFixture(b, 200, 64)
	ctx := context.Background()
	if rows, err := ix.List(ctx, ""); err != nil || len(rows) != 200 {
		b.Fatalf("warmup: rows=%d err=%v", len(rows), err)
	}
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, err := ix.List(ctx, ""); err != nil {
			b.Fatal(err)
		}
	}
}

// TestWarmScanReadsNoFileContents is the non-flaky performance guard: once a
// cache covers the transcripts, a scan only stats them. Any regression that
// re-opens or re-parses an unchanged transcript (e.g. dropping the compatible
// cache on upgrade) trips this deterministically, independent of machine load.
func TestWarmScanReadsNoFileContents(t *testing.T) {
	ix, _, _ := buildScanFixture(t, 40, 16)
	ctx := context.Background()
	if rows, err := ix.List(ctx, ""); err != nil || len(rows) != 40 {
		t.Fatalf("warmup: rows=%d err=%v", len(rows), err)
	}
	var opens int
	orig := recordReader
	recordReader = func(f *os.File) io.Reader {
		opens++
		return orig(f)
	}
	t.Cleanup(func() { recordReader = orig })
	if _, err := ix.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if opens != 0 {
		t.Fatalf("warm scan opened %d transcript(s); unchanged files must be stat-only", opens)
	}
}

// BenchmarkOneLineBounded shows the bounded normalizer against the unbounded
// composition it replaced, on a long pasted prompt typical of real records.
func BenchmarkOneLineBounded(b *testing.B) {
	long := strings.Repeat("word ", 4000) // ~20 KB, far beyond the 500-rune store
	b.Run("bounded", func(b *testing.B) {
		for n := 0; n < b.N; n++ {
			_ = model.OneLineBounded(long, firstPromptLimit)
		}
	})
	b.Run("unbounded", func(b *testing.B) {
		for n := 0; n < b.N; n++ {
			_ = model.Clip(model.OneLine(long), firstPromptLimit)
		}
	})
}
