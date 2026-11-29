package ptyd

import (
	"strings"
	"testing"
	"time"
)

func TestFileGrantTracksRealOutputTimeAndTokenBoundaries(t *testing.T) {
	t.Parallel()
	r := newRing(ReplaySize)
	var times outputTimes
	now := time.Now()
	put := func(text string, at time.Time) {
		start := r.End()
		r.Write([]byte(text))
		times.record(start, r.End(), at)
	}
	put("saved '/tmp/report final.log'\r\n/tmp/prefix-more\r\n\x1b[32m/tmp/colored.txt\x1b[0m\n\x1b[32m/tmp/part\x1b[0m-suffix\n", now)
	for path, want := range map[string]bool{"/tmp/report final.log": true, "/tmp/prefix": false, "/tmp/prefix-more": true, "/tmp/missing": false, "final.log": false, "/tmp/colored.txt": true, "/tmp/part": false} {
		if got := times.contains(r, path, now); got != want {
			t.Errorf("%q: %v, want %v", path, got, want)
		}
	}
	if times.contains(r, "/tmp/report final.log", now.Add(fileGrantTTL)) {
		t.Fatal("grant did not expire")
	}
	// New output must not refresh old paths still in the replay buffer.
	put("new output\n", now.Add(fileGrantTTL+time.Second))
	if times.contains(r, "/tmp/report final.log", now.Add(fileGrantTTL+time.Second)) {
		t.Fatal("unrelated output refreshed a grant")
	}
	put("/tmp/report final.log\n", now.Add(fileGrantTTL+2*time.Second))
	if !times.contains(r, "/tmp/report final.log", now.Add(fileGrantTTL+2*time.Second)) {
		t.Fatal("a new occurrence did not authorize the path")
	}
}

func TestFileGrantSplitOutputAndReplayEviction(t *testing.T) {
	t.Parallel()
	r := newRing(ReplaySize)
	var times outputTimes
	now := time.Now()
	r.Write([]byte("saved /tmp/rep"))
	times.record(0, r.End(), now)
	start := r.End()
	r.Write([]byte("ort.txt\n"))
	times.record(start, r.End(), now.Add(time.Second))
	if !times.contains(r, "/tmp/report.txt", now.Add(time.Second)) {
		t.Fatal("path split between reads lost")
	}
	if times.contains(r, "/tmp/report.txt", now.Add(fileGrantTTL)) {
		t.Fatal("final chunk renewed the first chunk's grant")
	}
	start = r.End()
	r.Write([]byte(strings.Repeat("x", ReplaySize)))
	times.record(start, r.End(), now.Add(2*time.Second))
	if times.contains(r, "/tmp/report.txt", now.Add(2*time.Second)) {
		t.Fatal("evicted path still authorized")
	}
}

func TestFileGrantMetadataIsBounded(t *testing.T) {
	t.Parallel()
	var times outputTimes
	now := time.Now()
	for i := 0; i < 100000; i++ {
		times.record(int64(i), int64(i+1), now.Add(time.Duration(i)*time.Millisecond))
	}
	if len(times) > 102 {
		t.Fatalf("%d stamps for 100 seconds of tiny output", len(times))
	}
}
