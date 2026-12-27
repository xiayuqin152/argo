package tpsmeter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/testisolate"
	"loom/internal/usagestats"
	"loom/internal/watch"
)

func TestMain(m *testing.M) {
	os.Exit(testisolate.Main(m.Run))
}

// clock is a settable time source.
type clock struct{ ns atomic.Int64 }

func newClock(t time.Time) *clock { c := &clock{}; c.set(t); return c }
func (c *clock) set(t time.Time)  { c.ns.Store(t.UnixNano()) }
func (c *clock) now() time.Time   { return time.Unix(0, c.ns.Load()).UTC() }

// frames collects pushed frames without blocking the sender.
type frames struct {
	mu   sync.Mutex
	list []Frame
}

func (f *frames) send(fr Frame) { f.mu.Lock(); f.list = append(f.list, fr); f.mu.Unlock() }
func (f *frames) all() []Frame {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Frame(nil), f.list...)
}

func (f *frames) waitFor(t *testing.T, what string, ok func(Frame) bool) {
	t.Helper()
	if !await(func() bool { return slices.ContainsFunc(f.all(), ok) }) {
		t.Fatalf("no frame %s; got %+v", what, f.all())
	}
}

func await(ready func() bool) bool {
	deadline := time.Now().Add(5 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

type rig struct {
	home  string // a Claude native home
	hub   *watch.Hub
	svc   *Service
	clock *clock
	// watching counts live watch subscriptions.
	watching atomic.Int32
}

func newRig(t *testing.T, tick time.Duration) *rig {
	t.Helper()
	r := &rig{home: t.TempDir(), hub: watch.NewHub(), clock: newClock(t0)}
	t.Cleanup(func() { r.hub.Close() })
	if err := os.MkdirAll(filepath.Join(r.home, "projects", "-work-a"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.svc = New(Options{
		Homes: func() []usagestats.Home {
			return []usagestats.Home{{Path: r.home, Engine: "claude", Label: "Claude Code"}}
		},
		Watch: func(roots []string, changed func([]string)) (func(), error) {
			sub, err := r.hub.SubscribePaths(roots, func(_ string, paths []string) { changed(paths) })
			if err != nil {
				return nil, err
			}
			if err := sub.Ready(context.Background()); err != nil {
				return nil, err
			}
			r.watching.Add(1)
			return func() { r.watching.Add(-1); sub.Close() }, nil
		},
		Now:  r.clock.now,
		Tick: tick,
	})
	t.Cleanup(r.svc.Close)
	return r
}

func (r *rig) path(name string) string { return filepath.Join(r.home, "projects", "-work-a", name) }

func waitStopped(t *testing.T, s *Service) {
	t.Helper()
	select {
	case <-s.Stopped():
	case <-time.After(5 * time.Second):
		t.Fatal("tail goroutine still running")
	}
}

// A subscribed page sees a write within two ticks; once the last subscriber
// leaves the tail stops: no goroutine, no watch, no read.
func TestTailFollowsWritesOnlyWhileSubscribed(t *testing.T) {
	r := newRig(t, 50*time.Millisecond)
	path := r.path("s.jsonl")
	write(t, path, user(0))
	r.clock.set(at(10))
	var got frames
	cancel := r.svc.Subscribe(got.send)
	got.waitFor(t, "for the running call", func(f Frame) bool { return f.InFlight == 1 })

	write(t, path, assistant(10, "m1", "claude-opus-5-5", 1000, 0))
	got.waitFor(t, "with the completed call", func(f Frame) bool { return f.Rate == 100 && f.InFlight == 0 })

	cancel()
	waitStopped(t, r.svc)
	if n := r.watching.Load(); n != 0 || r.hub.Watched() != 0 {
		t.Fatalf("watch still held: %d subs, %d dirs", n, r.hub.Watched())
	}
	before := r.svc.Stats()
	write(t, path, user(11), assistant(12, "m2", "claude-opus-5-5", 500, 0))
	time.Sleep(300 * time.Millisecond)
	if after := r.svc.Stats(); after.BytesRead != before.BytesRead || after.Ticks != before.Ticks {
		t.Fatalf("idle service did work: %+v → %+v", before, after)
	}
}

// New transcripts (a new session) are picked up from the watch, without a
// directory walk per tick.
func TestTailPicksUpNewTranscripts(t *testing.T) {
	r := newRig(t, 50*time.Millisecond)
	r.clock.set(at(10))
	var got frames
	cancel := r.svc.Subscribe(got.send)
	defer cancel()
	got.waitFor(t, "initial", func(Frame) bool { return true })
	watched := r.hub.Watched()
	dir := filepath.Join(r.home, "projects", "-work-new")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if !await(func() bool { return r.hub.Watched() > watched }) {
		t.Fatalf("no watch added for %s", dir)
	}
	write(t, filepath.Join(dir, "n.jsonl"), user(0), assistant(10, "n1", "claude-opus-5-5", 2000, 0))
	got.waitFor(t, "from the new transcript", func(f Frame) bool { return f.Rate == 200 })
}

// Frames go out only when a value changed: an idle meter sends one 0 and
// then nothing.
func TestFramesOnlyOnChange(t *testing.T) {
	r := newRig(t, 20*time.Millisecond)
	write(t, r.path("s.jsonl"), user(0), assistant(10, "m1", "claude-opus-5-5", 1000, 0), stop(10))
	r.clock.set(at(10))
	var got frames
	cancel := r.svc.Subscribe(got.send)
	defer cancel()
	got.waitFor(t, "100", func(f Frame) bool { return f.Rate == 100 })
	r.clock.set(at(25))
	got.waitFor(t, "0", func(f Frame) bool { return f.Rate == 0 })
	ticks := r.svc.Stats().Ticks
	if !await(func() bool { return r.svc.Stats().Ticks >= ticks+10 }) {
		t.Fatalf("tail stopped ticking: %+v", r.svc.Stats())
	}
	list := got.all()
	if len(list) != 2 {
		t.Fatalf("want two frames after ten idle ticks, got %+v", list)
	}
	b, err := json.Marshal(list[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 150 {
		t.Fatalf("frame is %d bytes: %s", len(b), b)
	}
}

// The backfill reads a large transcript's recent part only: a 50 MB file
// whose last hour is about 1 MB.
func TestBackfillReadsRecentTailOnly(t *testing.T) {
	r := newRig(t, time.Second)
	path := r.path("big.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	pad := strings.Repeat("y", 4000)
	old := line{"type": "user", "timestamp": ts(-3 * 3600), "message": line{"role": "user", "content": pad}}
	b, _ := json.Marshal(old)
	b = append(b, '\n')
	for written := 0; written < 49<<20; written += len(b) {
		f.Write(b)
	}
	f.Close()
	recent := 0
	for i := 0; recent < 1<<20; i++ {
		u := user(float64(i * 10))
		u["message"] = line{"role": "user", "content": pad}
		a := assistant(float64(i*10+5), fmt.Sprintf("r%d", i), "claude-opus-5-5", 100, 0)
		write(t, path, u, a)
		ub, _ := json.Marshal(u)
		ab, _ := json.Marshal(a)
		recent += len(ub) + len(ab) + 2
	}
	r.clock.set(at(3600))
	h := r.svc.History(t.Context(), HistoryQuery{Range: time.Hour, Step: 10 * time.Second})
	st := r.svc.Stats()
	t.Logf("50 MB file, %d recent bytes: read %d bytes, %d calls", recent, st.BytesRead, h.Stats.Requests)
	if st.BytesRead > 5<<19 { // 2.5 MiB
		t.Fatalf("read %d bytes", st.BytesRead)
	}
	if h.Stats.Requests < 200 {
		t.Fatalf("calls: %+v", h.Stats)
	}
}

type cancelAfterReadAt struct {
	*strings.Reader
	cancel context.CancelFunc
}

func (r cancelAfterReadAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.Reader.ReadAt(p, off)
	r.cancel()
	return n, err
}

func TestBackfillCancelDuringProbe(t *testing.T) {
	data := strings.Repeat("x", 2<<20) + "\n"
	for _, name := range []string{"timestamp", "model"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := cancelAfterReadAt{strings.NewReader(data), cancel}
			var n int64
			var err error
			if name == "timestamp" {
				_, n, err = recentOffset(ctx, r, r.Size(), t0)
			} else {
				_, n, err = lastCodexModelBefore(ctx, r, r.Size())
			}
			if !errors.Is(err, context.Canceled) || n != probeSize {
				t.Fatalf("read=%d err=%v", n, err)
			}
		})
	}
}

func TestBackfillLargeRecords(t *testing.T) {
	r := newRig(t, time.Second)
	r.clock.set(at(10))
	path := r.path("big.jsonl")
	q := HistoryQuery{Range: time.Minute, Step: time.Second}
	// Both timestamps follow large payloads. Samples inside those lines
	// cannot advance the start or require a second full read.
	for _, id := range []string{"first", "second"} {
		row := assistant(5, id, "A", 7, 0)
		row["message"].(line)["content"] = strings.Repeat("x", 2<<20)
		write(t, path, row)
	}
	size := fileSize(t, path)
	h := r.svc.History(t.Context(), q)
	stats := r.svc.Stats()
	if h.Stats.Requests != 2 || stats.BytesRead < size || stats.BytesRead > size+(1<<20) {
		t.Fatalf("large cold read: size=%d stats=%+v calls=%d", size, stats, h.Stats.Requests)
	}
	// A large line in the *old* part must not pull the whole suffix into
	// the forward scan when the cutoff can be found near the tail.
	old := strings.Repeat(`{"timestamp":"2026-11-01T10:00:00Z"}`+"\n", 30000)
	data := old + `{"content":"` + strings.Repeat("x", 2<<20) + `"}` + "\n" + old
	start, read, err := recentOffset(t.Context(), strings.NewReader(data), int64(len(data)), t0.Add(-Retention))
	if err != nil || start <= 0 || int64(len(data))-start+read > 1<<20 || data[start-1] != '\n' {
		t.Fatalf("old middle: start=%d read=%d err=%v", start, read, err)
	}
}

// A transcript truncated or replaced is read again; what it contributed
// before is dropped, never counted twice.
func TestResetFileRebuilds(t *testing.T) {
	r := newRig(t, time.Second)
	path := r.path("s.jsonl")
	write(t, path, user(0), assistant(10, "a", "claude-opus-5-5", 1000, 0))
	r.clock.set(at(10))
	q := HistoryQuery{Range: 15 * time.Minute, Step: time.Second}
	if h := r.svc.History(t.Context(), q); h.Stats.Output != 1000 {
		t.Fatalf("first: %+v", h.Stats)
	}
	// Replaced (a rewrite through rename): a different file at the path.
	tmp := r.path(".tmp")
	write(t, tmp, user(0), assistant(10, "b", "claude-opus-5-5", 400, 0))
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	if h := r.svc.History(t.Context(), q); h.Stats.Output != 400 || h.Stats.Requests != 1 {
		t.Fatalf("after replace: %+v", h.Stats)
	}
	// Truncated in place (shorter than what was read: the reader's only
	// signal for an in-place rewrite; transcripts are otherwise append-only).
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	write(t, path, assistant(10, "c", "claude-opus-5-5", 300, 0))
	if h := r.svc.History(t.Context(), q); h.Stats.Output != 300 || h.Stats.Requests != 1 {
		t.Fatalf("after truncate: %+v", h.Stats)
	}
}

// A copied message counts once. If its owner goes away, use the copy's
// full counters and discard the calls that only existed on the owner.
func TestHistorySurvivingFork(t *testing.T) {
	for _, mode := range []string{"discover", "watch", "truncate"} {
		t.Run(mode, func(t *testing.T) {
			r := newRig(t, 20*time.Millisecond)
			original, fork := r.path("a.jsonl"), r.path("b.jsonl")
			shared := assistant(4, "shared", "A", 100, 30)
			write(t, original, user(0), shared, user(4), assistant(8, "only-original", "A", 60, 0))
			write(t, fork, user(0), shared, assistant(4, "shared", "A", 120, 30),
				user(4), assistant(10, "only-fork", "B", 80, 10))
			r.clock.set(at(10))
			q := HistoryQuery{Range: time.Minute, Since: at(0), Step: time.Minute, Models: true}
			h := r.svc.History(t.Context(), q)
			if h.Usage.Output[0] != 240 || h.Usage.Requests[0] != 3 {
				t.Fatalf("initial fork deduplication: %+v", h.Usage)
			}
			var got frames
			if mode == "watch" {
				cancel := r.svc.Subscribe(got.send)
				defer cancel()
				got.waitFor(t, "before deletion", func(f Frame) bool { return f.Rate == 24 })
			}
			bytes := r.svc.Stats().BytesRead
			if mode == "truncate" {
				if err := os.Truncate(original, 0); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Remove(original); err != nil {
				t.Fatal(err)
			}
			if mode == "watch" {
				got.waitFor(t, "after deletion", func(f Frame) bool { return f.Rate == 20 })
			}
			h = r.svc.History(t.Context(), q)
			u := h.Usage
			if u.Requests[0] != 2 || u.Output[0] != 200 || u.Input[0] != 20 || u.CacheRead[0] != 40 || u.CacheWrite[0] != 14 || h.Rate.Rate != 20 {
				t.Fatalf("surviving fork history: %+v rate=%+v", u, h.Rate)
			}
			if h.ByModel == nil || len(*h.ByModel) != 2 || (*h.ByModel)[0].Model != "A" || (*h.ByModel)[0].Usage.Output[0] != 120 || (*h.ByModel)[1].Usage.Output[0] != 80 {
				t.Fatalf("surviving models: %+v", h.ByModel)
			}
			if got := r.svc.Sources(time.Minute); len(got) != 1 || got[0].Source != fork || got[0].Requests != 2 {
				t.Fatalf("surviving sources: %+v", got)
			}
			if after := r.svc.Stats().BytesRead; after != bytes {
				t.Fatalf("re-read %d bytes on owner loss", after-bytes)
			}
		})
	}
}

// Without a subscriber nothing runs; a history request reads once and
// answers.
func TestHistoryWithoutSubscriber(t *testing.T) {
	r := newRig(t, time.Second)
	waitStopped(t, r.svc)
	write(t, r.path("s.jsonl"), user(0), assistant(10, "a", "claude-opus-5-5", 1000, 0))
	r.clock.set(at(10))
	mux := http.NewServeMux()
	r.svc.Register(mux)
	get := func(query string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/tps/history"+query, nil))
		var body map[string]any
		json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
	for _, bad := range []string{"?range=2h", "?step=5s", "?dim=run", "?since=yesterday", "?models=profile"} {
		if code, body := get(bad); code != http.StatusBadRequest || body["error"] == "" {
			t.Fatalf("%s: %d %v", bad, code, body)
		}
	}
	code, body := get("?range=15m&dim=model")
	if code != http.StatusOK || body["step"] != 1.0 || len(body["total"].([]any)) != 901 {
		t.Fatalf("history: %d step %v len %d", code, body["step"], len(body["total"].([]any)))
	}
	lines := body["lines"].([]any)
	if len(lines) != 1 || lines[0].(map[string]any)["key"] != "claude-opus-5-5" {
		t.Fatalf("lines: %v", lines)
	}
	if rate := body["rate"].(map[string]any)["rate"]; rate != 100.0 {
		t.Fatalf("rate: %v", rate)
	}
	_, body = get("?range=1h&since=" + at(-30).Format(time.RFC3339))
	if body["step"] != 10.0 || len(body["total"].([]any)) != 5 {
		t.Fatalf("since: step %v len %d", body["step"], len(body["total"].([]any)))
	}
	// A minute step is the usage chart's bucket; the usage series carries the
	// call's native counters at its completion.
	_, body = get("?range=1h&step=60s")
	if body["step"] != 60.0 || len(body["total"].([]any)) != 61 {
		t.Fatalf("minute step: step %v len %d", body["step"], len(body["total"].([]any)))
	}
	usage := body["usage"].(map[string]any)
	last := func(key string) float64 { return usage[key].([]any)[60].(float64) }
	if last("output") != 1000 || last("input") != 10 || last("cacheRead") != 0 || last("cacheWrite") != 7 || last("requests") != 1 {
		t.Fatalf("usage: %v", usage)
	}
	if n := r.watching.Load(); n != 0 {
		t.Fatalf("history started a watch")
	}
	waitStopped(t, r.svc)
}

func TestHistoryCancelledDiscovery(t *testing.T) {
	r := newRig(t, time.Second)
	s := r.svc
	homes := s.opts.Homes
	s.opts.Homes = func() []usagestats.Home { t.Fatal("discovered homes"); return nil }
	s.opts.Agents = func(map[string]usagestats.Home) (map[string]AgentRef, error) {
		t.Fatal("looked up agents")
		return nil, nil
	}
	entry, cancel := context.WithCancel(t.Context())
	cancel()
	h := s.History(entry, HistoryQuery{Range: time.Hour, Dim: DimAgent, Models: true})
	if !reflect.DeepEqual(h, History{}) || s.Stats() != (TailStats{}) {
		t.Fatalf("cancelled query: %+v, %+v", h, s.Stats())
	}

	s.opts.Homes = homes
	r.clock.set(at(10))
	write(t, r.path("s.jsonl"), user(0), assistant(2, "one", "A", 7, 0))
	q := HistoryQuery{Range: time.Minute, Step: time.Second}
	initial, before := s.History(t.Context(), q), s.Stats()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.now = func() time.Time { cancel(); return r.clock.now() }
	s.History(ctx, q)
	s.now = r.clock.now
	if h := s.History(t.Context(), q); !reflect.DeepEqual(h, initial) || s.Stats() != before {
		t.Fatalf("cancelled discovery lost a cursor: %+v -> %+v", before, s.Stats())
	}
}

// Cancel at an observed scanner boundary without sleeps or physical IO timing.
type cancelOnProgress struct {
	context.Context
	check func()
}

func (c cancelOnProgress) Err() error {
	if c.Context.Err() == nil {
		c.check()
	}
	return c.Context.Err()
}

func TestHistoryCancelAndResume(t *testing.T) {
	for _, stage := range []string{"cold", "append", "replace"} {
		t.Run(stage, func(t *testing.T) {
			r := newRig(t, time.Second)
			r.clock.set(at(10))
			s := r.svc
			path, other := r.path("a.jsonl"), r.path("b.jsonl")
			q := HistoryQuery{Range: time.Minute, Since: at(0), Step: time.Minute, Models: true}
			if stage == "replace" {
				write(t, path, user(0), assistant(1, "old", "old", 999, 0))
				s.History(t.Context(), q)
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
			}
			write(t, path, user(-4010))
			if stage == "append" {
				s.History(t.Context(), q)
			}
			// The first split starts outside retention. Its later line moves
			// completion into the window but only the first has the maximum.
			write(t, path, assistant(-4000, "first", "A", 7, 0))
			prefix := fileSize(t, path)
			big := assistant(2, "first", "A", 5, 0)
			big["message"].(line)["content"] = strings.Repeat("x", 2<<20)
			write(t, path, big, user(3), assistant(7, "second", "B", 13, 3), stop(7))
			write(t, other, user(4), assistant(9, "last", "A", 17, 0))
			size := fileSize(t, path)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before := s.Stats()
			s.History(cancelOnProgress{ctx, func() {
				if tf := s.files[path]; tf != nil && tf.scanner != nil && tf.scanner.BytesRead() > 256<<10 {
					cancel()
				}
			}}, q)
			partial := s.Stats()
			if ctx.Err() == nil || partial.Reads != before.Reads+1 || partial.BytesRead-before.BytesRead >= size ||
				s.files[path].scanner.Offset() != prefix || s.meter.Len() != 1 {
				t.Fatalf("interrupted: %v stats=%+v file=%d prefix=%d requests=%d", ctx.Err(), partial, size, prefix, s.meter.Len())
			}
			h := s.History(t.Context(), q)
			after := s.Stats()
			if got, want := after.BytesRead-partial.BytesRead, size-prefix+fileSize(t, other); got != want || after.Reads != partial.Reads+2 {
				t.Fatalf("resume read %d, want %d bytes, stats=%+v", got, want, after)
			}
			fresh := New(s.opts)
			defer fresh.Close()
			want := fresh.History(t.Context(), q)
			if h.Usage.Output[0] != 37 || h.Usage.Requests[0] != 3 || !reflect.DeepEqual(h, want) {
				t.Fatalf("resumed history differs from full read: %+v vs %+v", h.Usage, want.Usage)
			}
			if !reflect.DeepEqual(s.History(t.Context(), q), h) || s.Stats() != after {
				t.Fatalf("unchanged query read or applied data again: %+v", s.Stats())
			}
		})
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func TestHistoryConcurrentUpdates(t *testing.T) {
	r := newRig(t, time.Second)
	r.clock.set(at(10))
	path := r.path("s.jsonl")
	q := HistoryQuery{Range: time.Minute, Step: time.Minute, Since: at(0), Models: true}
	check := func(wantOutput, wantRequests, wantBytes int64) {
		t.Helper()
		before := r.svc.Stats()
		const readers = 8
		start := make(chan struct{})
		results := make(chan History, readers)
		for range readers {
			go func() {
				<-start
				results <- r.svc.History(t.Context(), q)
			}()
		}
		close(start)
		for range readers {
			h := <-results
			if h.Usage == nil || h.Usage.Output[0] != wantOutput || h.Usage.Requests[0] != wantRequests {
				t.Errorf("concurrent query: got %+v, want %d output and %d requests", h.Usage, wantOutput, wantRequests)
			}
		}
		if got := r.svc.Stats().BytesRead - before.BytesRead; got != wantBytes {
			t.Fatalf("%d readers read %d bytes, want %d", readers, got, wantBytes)
		}
	}
	write(t, path, user(0), assistant(2, "split", "A", 7, 0))
	size := fileSize(t, path)
	check(7, 1, size)
	write(t, path, assistant(4, "split", "A", 11, 0), user(5))
	next := fileSize(t, path)
	check(11, 1, next-size)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	row, err := json.Marshal(assistant(7, "new", "B", 13, 0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(row, '\r')); err != nil {
		t.Fatal(err)
	}
	check(11, 1, int64(len(row)+1))
	check(11, 1, 0)
	if _, err := f.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	check(24, 2, int64(len(row)+2))
	check(24, 2, 0)
}

func TestHistoryCancelWaitingForReader(t *testing.T) {
	r := newRig(t, time.Second)
	s := r.svc
	s.opts.Watch = nil
	s.opts.Agents = func(map[string]usagestats.Home) (map[string]AgentRef, error) {
		t.Error("cancelled agent lookup started")
		return nil, nil
	}
	write(t, r.path("s.jsonl"), user(0), assistant(2, "one", "A", 7, 0))
	// Hold a real history reader after it has serialized transcript IO.
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var first sync.Once
	s.now = func() time.Time {
		first.Do(func() { close(started); <-release })
		return at(10)
	}
	q := HistoryQuery{Range: time.Minute, Step: time.Second}
	owner := make(chan History, 1)
	go func() { owner <- s.History(t.Context(), q) }()
	<-started
	wait := func(query HistoryQuery) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		waiter := make(chan History, 1)
		go func() { waiter <- s.History(ctx, query) }()
		select {
		case h := <-waiter:
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) || !reflect.DeepEqual(h, History{}) {
				t.Errorf("waiter: %+v err=%v", h, ctx.Err())
			}
		case <-time.After(3 * time.Second):
			t.Fatal("cancelled waiter blocked behind the owner")
		}
	}
	wait(q)
	// With a live subscriber the agent lookup also needs the file list.
	stop := s.Subscribe(func(Frame) { t.Error("cancelled tail emitted a frame") })
	wait(HistoryQuery{Dim: DimAgent})
	stop()
	waitStopped(t, s)
	unblock()
	if h := <-owner; h.Stats.Output != 7 || s.Stats().Reads != 1 {
		t.Fatalf("owner was interrupted: %+v, %+v", h.Stats, s.Stats())
	}
}

func historyHTTP(t *testing.T, mux *http.ServeMux, query string) History {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tps/history"+query, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("history %s: HTTP %d: %s", query, rec.Code, rec.Body.String())
	}
	var h History
	if err := json.Unmarshal(rec.Body.Bytes(), &h); err != nil {
		t.Fatalf("history %s: %v", query, err)
	}
	return h
}

// Drive the real scanner, meter and HTTP response together: the same native
// model can occur in different CLIs; missing identities stay separate.
func TestHistoryModelUsageHTTP(t *testing.T) {
	r := newRig(t, time.Second)
	codexHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(codexHome, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.svc.opts.Homes = func() []usagestats.Home {
		return []usagestats.Home{{Path: r.home, Engine: "claude"}, {Path: codexHome, Engine: "codex"}}
	}
	write(t, r.path("a.jsonl"), user(-10), assistant(-1, "outside", "outside-model", 9999, 0),
		user(0), assistant(10, "a", "vendor/model-a", 100, 20))
	write(t, r.path("b.jsonl"), user(55), assistant(60, "b", "vendor/model-b", 200, 40))
	write(t, r.path("unknown.jsonl"), user(61), assistant(65, "unknown", "", 50, 0))
	write(t, filepath.Join(codexHome, "sessions", "rollout-fixture.jsonl"),
		codex(0, "turn_context", line{"model": "vendor/model-a", "turn_id": "t1"}),
		codex(0, "event_msg", line{"type": "task_started", "turn_id": "t1"}),
		codex(10, "token_usage_record", line{"response_id": "cx", "turn_id": "t1", "usage": line{
			"input_tokens": 500, "cached_input_tokens": 400, "cache_write_input_tokens": 30, "output_tokens": 300}}),
		codex(11, "event_msg", line{"type": "task_complete", "turn_id": "t1", "time_to_first_token_ms": 2000}))
	r.clock.set(at(65))
	mux := http.NewServeMux()
	r.svc.Register(mux)
	get := func(models bool) History {
		t.Helper()
		query := "?range=1h&step=60s&dim=model&since=" + ts(0)
		if models {
			query += "&models=1"
		}
		return historyHTTP(t, mux, query)
	}
	h := get(true)
	if h.ByModel == nil || len(*h.ByModel) != 3 || (*h.ByModel)[0].Model != "" || (*h.ByModel)[1].Model != "vendor/model-a" || (*h.ByModel)[2].Model != "vendor/model-b" {
		t.Fatalf("native model identities: %+v", h.ByModel)
	}
	models := *h.ByModel
	a := models[1].Usage
	if !reflect.DeepEqual(a.Input, []int64{80, 0}) || !reflect.DeepEqual(a.Output, []int64{400, 0}) ||
		!reflect.DeepEqual(a.CacheRead, []int64{420, 0}) || !reflect.DeepEqual(a.CacheWrite, []int64{37, 0}) ||
		!reflect.DeepEqual(a.Requests, []int64{2, 0}) || a.TTFT[0] != 2000 || a.TTFTRequests[0] != 1 {
		t.Fatalf("same model across CLIs: %+v", a)
	}
	if models[0].Usage.Output[1] != 50 || models[2].Usage.Output[1] != 200 || models[2].Usage.Requests[0] != 0 {
		t.Fatalf("unknown and minute boundary: %+v", h.ByModel)
	}
	for i := range h.Total {
		var sum [5]int64
		for _, row := range models {
			u := row.Usage
			if len(u.Output) != len(h.Total) {
				t.Fatalf("model has a different time grid: %+v", row)
			}
			for j, n := range []int64{u.Input[i], u.Output[i], u.CacheRead[i], u.CacheWrite[i], u.Requests[i]} {
				sum[j] += n
			}
		}
		if sum != [5]int64{h.Usage.Input[i], h.Usage.Output[i], h.Usage.CacheRead[i], h.Usage.CacheWrite[i], h.Usage.Requests[i]} {
			t.Fatalf("model sums differ from all at bucket %d: %v vs %+v", i, sum, h.Usage)
		}
	}
	// Adding model buckets does not alter any pre-existing field. Omitted
	// models keeps the old status-bar request free of per-model arrays.
	all := h
	all.ByModel = nil
	if baseline := get(false); !reflect.DeepEqual(all, baseline) {
		t.Fatalf("opt-in changed all-model history: %+v vs %+v", all, baseline)
	}
	// Refresh the existing transcript rather than replacing its scanner.
	write(t, r.path("a.jsonl"), user(62), assistant(64, "a2", "vendor/model-a", 11, 0))
	if fresh := get(true); (*fresh.ByModel)[1].Usage.Output[1] != 11 || fresh.Usage.Output[1] != 261 || a.Output[1] != 0 {
		t.Fatalf("refresh: %+v; previous sample %+v", fresh.ByModel, a)
	}
	// Unlike the split chart's five-line display budget, the selector retains
	// every actual model, even the low-volume ones.
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("extra-%d", i)
		write(t, r.path(id+".jsonl"), user(62), assistant(63, id, id, 1, 0))
	}
	if fresh := get(true); len(*fresh.ByModel) != 9 {
		t.Fatalf("model selector was truncated: %+v", fresh.ByModel)
	}
	r.clock.set(at(4000))
	if empty := get(true); empty.ByModel == nil || len(*empty.ByModel) != 0 {
		t.Fatalf("empty time window must advertise model support without inventing a model: %+v", empty.ByModel)
	}
	waitStopped(t, r.svc)
	if r.watching.Load() != 0 {
		t.Fatal("history started a transcript watch")
	}
}

func TestHistoryCodexNormalizedUsageHTTP(t *testing.T) {
	for _, kind := range []string{"token_usage_record", "event_msg"} {
		t.Run(kind, func(t *testing.T) {
			r := newRig(t, time.Second)
			r.svc.opts.Homes = func() []usagestats.Home {
				return []usagestats.Home{{Path: r.home, Engine: "codex"}}
			}
			if err := os.MkdirAll(filepath.Join(r.home, "sessions"), 0700); err != nil {
				t.Fatal(err)
			}
			usage := line{"input_tokens": 500, "cached_input_tokens": 400, "output_tokens": 300, "total_tokens": 800}
			payload := line{"response_id": "response", "usage": usage}
			if kind == "event_msg" {
				payload = line{"type": "token_count", "info": line{"last_token_usage": usage, "total_token_usage": usage}}
			}
			write(t, filepath.Join(r.home, "sessions", "rollout-cache.jsonl"),
				codex(59, "turn_context", line{"model": "cache-model"}), codex(60, kind, payload))
			r.clock.set(at(65))
			mux := http.NewServeMux()
			r.svc.Register(mux)
			history := historyHTTP(t, mux, "?range=1h&step=60s&models=1")
			last := len(history.Total) - 1
			got := history.Usage
			if got.Input[last] != 100 || got.CacheRead[last] != 400 || got.Output[last] != 300 || got.Input[last]+got.CacheRead[last]+got.Output[last] != 800 {
				t.Fatalf("usage=%+v", got)
			}
			if history.ByModel == nil || len(*history.ByModel) != 1 || (*history.ByModel)[0].Model != "cache-model" || !reflect.DeepEqual((*history.ByModel)[0].Usage, got) {
				t.Fatalf("model usage differs: %+v", history.ByModel)
			}
			if history.Rate.Rate != 30 {
				t.Fatalf("output rate changed: %+v", history.Rate)
			}
			waitStopped(t, r.svc)
		})
	}
}

func TestHistoryTranscriptAliases(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	homes := []usagestats.Home{{Path: a, Engine: "codex", Label: "A"}, {Path: b, Engine: "codex", Label: "B"}}
	svc := New(Options{Homes: func() []usagestats.Home { return homes }, Now: func() time.Time { return at(20) }})
	defer svc.Close()
	for _, home := range homes {
		if err := os.Mkdir(filepath.Join(home.Path, "sessions"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	const sid = "aaaaaaaa-0000-0000-0000-000000000012"
	original := filepath.Join(a, "sessions", "rollout-"+sid+".jsonl")
	snapshot := codex(19, "event_msg", line{"type": "token_count", "info": line{
		"last_token_usage": line{"input_tokens": 10, "output_tokens": 7}, "total_token_usage": line{"total_tokens": 17}}})
	write(t, original, snapshot)
	write(t, filepath.Join(b, "sessions", "rollout-independent.jsonl"), snapshot)
	alias := filepath.Join(b, "sessions", "alias.jsonl")
	if err := os.Symlink(original, alias); err != nil {
		t.Fatal(err)
	}
	q := HistoryQuery{Range: time.Minute, Step: time.Minute}
	check := func(h History) {
		t.Helper()
		if h.Stats.Requests != 2 || h.Stats.Output != 14 || svc.Stats().Files != 2 {
			t.Errorf("aliased history: %+v, files=%d", h.Stats, svc.Stats().Files)
		}
	}
	check(svc.History(t.Context(), q))
	link := filepath.Join(b, "sessions", "link.jsonl")
	if err := os.Link(original, link); err != nil {
		t.Fatal(err)
	}
	svc.catchUp(t.Context(), homes, false, []string{alias, link})
	check(svc.meter.History(at(-40), at(20), time.Minute, "", nil))
	// A new enumeration order must not hide the native session name.
	homes[0], homes[1] = homes[1], homes[0]
	check(svc.History(t.Context(), q))
	if svc.files[original] == nil {
		t.Errorf("aliases displaced the native session path")
	}
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	svc.catchUp(t.Context(), homes, false, []string{original})
	check(svc.meter.History(at(-40), at(20), time.Minute, "", nil))
	check(svc.History(t.Context(), q))
}

func TestHistoryNamespacesNativeRequestIDs(t *testing.T) {
	home := t.TempDir()
	claudeHome := usagestats.Home{Path: home, Engine: "claude", Label: "Shared label"}
	codexHome := usagestats.Home{Path: home, Engine: "codex", Label: "Shared label"}
	forkHome := usagestats.Home{Path: t.TempDir(), Engine: "claude", Label: "Fork label"}
	for _, h := range []usagestats.Home{claudeHome, forkHome} {
		dir := filepath.Join(h.Path, "projects", "-work")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "session.jsonl"), user(10), assistant(19, "same", "C", 13, 5))
	}
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "rollout-session.jsonl"),
		codex(10, "event_msg", line{"type": "task_started", "turn_id": "one"}),
		codex(14, "token_usage_record", line{"response_id": "same", "turn_id": "one",
			"thread_token_usage": line{"total_tokens": 17},
			"usage": line{"input_tokens": 10, "cached_input_tokens": 5, "cache_write_input_tokens": 2,
				"output_tokens": 7, "total_tokens": 17}}))

	for _, homes := range [][]usagestats.Home{{claudeHome, codexHome, forkHome}, {codexHome, claudeHome, forkHome}} {
		t.Run(homes[0].Engine, func(t *testing.T) {
			svc := New(Options{Homes: func() []usagestats.Home { return homes }, Now: func() time.Time { return at(20) }})
			t.Cleanup(svc.Close)
			h := svc.History(t.Context(), HistoryQuery{Range: 20 * time.Second, Step: time.Minute})
			u := h.Usage
			if got, want := [5]int64{u.Input[0], u.Output[0], u.CacheRead[0], u.CacheWrite[0], u.Requests[0]},
				[5]int64{13, 20, 10, 9, 2}; got != want {
				t.Fatalf("usage=%v, want=%v", got, want)
			}
			if h.Stats.Output != 20 || h.Stats.Requests != 2 {
				t.Fatalf("stats=%+v, want 20 output and 2 requests", h.Stats)
			}
		})
	}
}

func TestHistoryCodexResponseKeepsLaterDispatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		replay bool
		late   bool
	}{
		{name: "exact_replay", replay: true},
		{name: "late_response_id"},
		{name: "replayed_with_new_timestamp", replay: true, late: true},
		{name: "late_id_with_new_timestamp", late: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := usagestats.Home{Path: t.TempDir(), Engine: "codex", Label: "Codex"}
			svc := New(Options{
				Homes: func() []usagestats.Home { return []usagestats.Home{home} },
				Now:   func() time.Time { return at(20) },
			})
			t.Cleanup(svc.Close)
			dir := filepath.Join(home.Path, "sessions")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "rollout-replay.jsonl")
			usage := line{"input_tokens": 10, "cached_input_tokens": 5, "cache_write_input_tokens": 2,
				"output_tokens": 7, "total_tokens": 17}
			total := line{"total_tokens": 17}
			response := codex(14, "token_usage_record", line{"response_id": "first", "turn_id": "one",
				"thread_token_usage": total, "usage": usage})
			write(t, path,
				codex(10, "turn_context", line{"model": "A"}),
				codex(10, "event_msg", line{"type": "task_started", "turn_id": "one"}))
			if tc.replay {
				write(t, path, response)
			}
			write(t, path,
				codex(14, "event_msg", line{"type": "token_count", "turn_id": "one",
					"info": line{"last_token_usage": usage, "total_token_usage": total}}),
				codex(15, "event_msg", line{"type": "thread_settings_applied", "thread_settings": line{"model": "B"}}),
				codex(16, "event_msg", line{"type": "task_started", "turn_id": "two"}))
			query := HistoryQuery{Range: 20 * time.Second, Step: time.Minute, Models: true}
			before := svc.History(t.Context(), query)
			if before.Rate.InFlight != 1 || before.Stats.Output != 7 || before.Stats.Requests != 1 {
				t.Fatalf("before response: %+v", before)
			}

			if tc.late {
				response["timestamp"] = at(18).Format(time.RFC3339Nano)
			}
			write(t, path, response)
			if after := svc.History(t.Context(), query); !reflect.DeepEqual(before, after) {
				t.Fatalf("earlier response changed history: rate=%+v stats=%+v", after.Rate, after.Stats)
			}

			write(t, path, codex(19, "event_msg", line{"type": "token_count", "turn_id": "two",
				"info": line{"last_token_usage": usage, "total_token_usage": line{"total_tokens": 34}}}))
			h := svc.History(t.Context(), query)
			if h.Rate.InFlight != 0 || h.Stats.Output != 14 || h.Stats.Requests != 2 {
				t.Fatalf("after second call: %+v", h)
			}
			for _, speed := range h.Speeds {
				if speed.Model == "B" && speed.Requests == 1 && speed.Rate == 2.3 {
					return
				}
			}
			t.Fatalf("speeds=%+v, want model B with 7 output over 3 seconds", h.Speeds)
		})
	}
}

func TestHistoryCodexTotalOnly(t *testing.T) {
	for _, firstKind := range []string{"token_usage_record", "event_msg"} {
		for _, detailKind := range []string{"", "token_usage_record", "event_msg"} {
			t.Run(firstKind+"/detail="+detailKind, func(t *testing.T) {
				r := newRig(t, time.Second)
				r.svc.opts.Homes = func() []usagestats.Home { return []usagestats.Home{{Path: r.home, Engine: "codex"}} }
				if err := os.MkdirAll(filepath.Join(r.home, "sessions"), 0700); err != nil {
					t.Fatal(err)
				}
				name := filepath.Join(r.home, "sessions", "rollout-legacy.jsonl")
				record := func(kind, response string, perCall, cumulative int) line {
					usage := line{"total_tokens": perCall}
					if response == "first" && kind == detailKind {
						usage = line{"input_tokens": 500, "cached_input_tokens": 400, "output_tokens": 300, "total_tokens": perCall}
					}
					payload := line{"response_id": response, "usage": usage, "thread_token_usage": line{"total_tokens": cumulative}}
					if kind == "event_msg" {
						payload = line{"type": "token_count", "info": line{"last_token_usage": usage, "total_token_usage": line{"total_tokens": cumulative}}}
					}
					second := float64(60)
					if response == "second" {
						second = 62
					}
					return codex(second, kind, payload)
				}
				otherKind := "event_msg"
				if firstKind == "event_msg" {
					otherKind = "token_usage_record"
				}
				write(t, name, codex(59, "turn_context", line{"model": "legacy-a"}), record(firstKind, "first", 800, 5000))
				r.clock.set(at(65))
				mux := http.NewServeMux()
				r.svc.Register(mux)
				get := func() History {
					t.Helper()
					return historyHTTP(t, mux, "?range=1h&step=60s&models=1")
				}
				checkUsage := func(usage *TokenUsage, input, read, output, requests int64) {
					t.Helper()
					last := len(usage.Input) - 1
					got := [5]int64{usage.Input[last], usage.CacheRead[last], usage.Output[last], usage.CacheWrite[last], usage.Requests[last]}
					if want := [5]int64{input, read, output, 0, requests}; got != want {
						t.Fatalf("usage=%v, want=%v", got, want)
					}
				}
				input, read, output := int64(800), int64(0), int64(0)
				if detailKind == firstKind {
					input, read, output = 100, 400, 300
				}
				checkUsage(get().Usage, input, read, output, 1)
				// Missing counters must not erase the preceding accounting.
				empty := codex(60, "token_usage_record", line{"response_id": "first", "usage": line{}, "thread_token_usage": line{"total_tokens": 5000}})
				write(t, name, empty)
				checkUsage(get().Usage, input, read, output, 1)
				write(t, name, record(otherKind, "first", 800, 5000))
				initial := get()
				if detailKind != "" {
					input, read, output = 100, 400, 300
				}
				checkUsage(initial.Usage, input, read, output, 1)
				if initial.Rate.Rate != float64(output)/10 {
					t.Fatalf("output rate=%+v", initial.Rate)
				}
				write(t, name, empty, record(firstKind, "first", 800, 5000), record(otherKind, "first", 800, 5000))
				if repeated := get(); !reflect.DeepEqual(initial, repeated) {
					t.Fatal("repeated first call changed history")
				}
				write(t, name, codex(61, "turn_context", line{"model": "legacy-b"}), record(firstKind, "second", 400, 5400), record(otherKind, "second", 400, 5400))
				current := get()
				checkUsage(current.Usage, input+400, read, output, 2)
				if current.Rate.Rate != float64(output)/10 {
					t.Fatalf("output rate after model switch=%+v", current.Rate)
				}
				if current.ByModel == nil || len(*current.ByModel) != 2 {
					t.Fatalf("models=%+v", current.ByModel)
				}
				models := *current.ByModel
				if models[0].Model != "legacy-a" || models[1].Model != "legacy-b" {
					t.Fatalf("models=%+v", models)
				}
				checkUsage(models[0].Usage, input, read, output, 1)
				checkUsage(models[1].Usage, 400, 0, 0, 1)
				write(t, name, record(firstKind, "second", 400, 5400), record(otherKind, "second", 400, 5400))
				if repeated := get(); !reflect.DeepEqual(current, repeated) {
					t.Fatal("repeated cumulative snapshot changed history")
				}
				waitStopped(t, r.svc)
			})
		}
	}
}

func TestServiceSetGatewaySettingsUpdatesGatewayAndClearsHealth(t *testing.T) {
	// Nil service and service without a Gateway are safe no-ops.
	var nilSvc *Service
	nilSvc.SetGatewaySettings(GatewaySettings{MetricsURL: "https://gw.example.com/metrics"})
	noGW := New(Options{Homes: func() []usagestats.Home { return nil }})
	defer noGW.Close()
	noGW.SetGatewaySettings(GatewaySettings{MetricsURL: "https://gw.example.com/metrics"})

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer badSrv.Close()

	clk := newClock(t0)
	gw := NewGateway(GatewaySettings{MetricsURL: badSrv.URL + "/metrics"}, badSrv.Client(), clk.now)
	healthChanges := 0
	gw.HealthChanged = func() { healthChanges++ }
	svc := New(Options{Gateway: gw, Homes: func() []usagestats.Home { return nil }, Now: clk.now})
	defer svc.Close()

	gw.Speeds(t.Context())
	if len(gw.HealthWarnings()) != 1 || healthChanges != 1 {
		t.Fatalf("expected active gateway warning before update: warnings=%+v changes=%d", gw.HealthWarnings(), healthChanges)
	}

	const nextURL = "https://gw.example.com/metrics"
	svc.SetGatewaySettings(GatewaySettings{MetricsURL: nextURL})
	if got := gw.Settings(); got.MetricsURL != nextURL {
		t.Fatalf("gateway settings = %+v, want %q", got, nextURL)
	}
	if warnings := gw.HealthWarnings(); len(warnings) != 0 {
		t.Fatalf("gateway warnings not cleared after SetGatewaySettings: %+v", warnings)
	}
	if healthChanges != 2 {
		t.Fatalf("healthChanges = %d, want 2", healthChanges)
	}
}

// TestTailPerformance measures the tail's CPU with 20 transcripts each
// written once a second (the machine's measured rate is about 24 KB/s over
// 89 files). Opt-in: TPS_PERF=<seconds>; TPS_PERF_BASE=1 runs the writer
// without a subscriber.
func TestTailPerformance(t *testing.T) {
	secs := os.Getenv("TPS_PERF")
	if secs == "" {
		t.Skip("TPS_PERF=<seconds> runs the measurement")
	}
	var n int
	fmt.Sscan(secs, &n)
	home := t.TempDir()
	hub := watch.NewHub()
	defer hub.Close()
	svc := New(Options{
		Homes: func() []usagestats.Home {
			return []usagestats.Home{{Path: home, Engine: "claude", Label: "Claude Code"}}
		},
		Watch: func(roots []string, changed func([]string)) (func(), error) {
			sub, err := hub.SubscribePaths(roots, func(_ string, paths []string) { changed(paths) })
			if err != nil {
				return nil, err
			}
			return sub.Close, sub.Ready(context.Background())
		},
	})
	defer svc.Close()
	var paths []string
	for i := 0; i < 20; i++ {
		dir := filepath.Join(home, "projects", fmt.Sprintf("-work-%d", i))
		os.MkdirAll(dir, 0o700)
		paths = append(paths, filepath.Join(dir, "s.jsonl"))
	}
	var got frames
	// TPS_PERF_BASE=1 measures the writer alone, to subtract.
	if os.Getenv("TPS_PERF_BASE") == "" {
		cancel := svc.Subscribe(got.send)
		defer cancel()
	}
	cpu0, alloc0 := cpuTime(), allocated()
	start := time.Now()
	for s := 0; s < n; s++ {
		now := time.Now()
		for i, p := range paths {
			u := line{"type": "user", "timestamp": now.Format(time.RFC3339Nano), "message": line{"content": strings.Repeat("z", 600)}}
			a := line{"type": "assistant", "timestamp": now.Format(time.RFC3339Nano), "message": line{"id": fmt.Sprintf("%d-%d", s, i), "model": "m", "usage": line{"output_tokens": 50}}}
			write(t, p, u, a)
		}
		time.Sleep(time.Until(start.Add(time.Duration(s+1) * time.Second)))
	}
	elapsed := time.Since(start)
	cpu, alloc := cpuTime()-cpu0, allocated()-alloc0
	st := svc.Stats()
	t.Logf("%v: process CPU %v (%.3f%% of one core, writer included), %d KiB allocated, %d frames, %d ticks, %d reads, %d bytes",
		elapsed.Round(time.Millisecond), cpu, 100*cpu.Seconds()/elapsed.Seconds(), alloc>>10, len(got.all()), st.Ticks, st.Reads, st.BytesRead)
}

func cpuTime() time.Duration {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func allocated() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.TotalAlloc
}

// FT162-01: a call past its estimate limit leaves the frames' estimate and
// is pushed as stalled, so the bar can say 「N 个调用超过 X 秒未完成」.
func TestFramesReportStalledCalls(t *testing.T) {
	r := newRig(t, 20*time.Millisecond)
	write(t, r.path("s.jsonl"), user(0))
	r.clock.set(at(10))
	var got frames
	cancel := r.svc.Subscribe(got.send)
	defer cancel()
	got.waitFor(t, "in flight", func(f Frame) bool { return f.InFlight == 1 && f.Stalled == 0 })
	r.clock.set(at(31)) // no samples: limit 30 s
	got.waitFor(t, "stalled", func(f Frame) bool { return f.InFlight == 0 && f.Stalled == 1 && f.StalledAfter == 30 })
}

// FT162-02: the service maps a tailed transcript through its native session
// id to the Agent; when the Agent records cannot be read the lines fall back
// to CLI and directory and the history says why.
func TestHistoryNamesAgentsBySession(t *testing.T) {
	const sid = "0f8e9a2b-1c3d-4e5f-8a9b-0c1d2e3f4a5b"
	for _, tc := range []struct {
		name    string
		agents  func(files map[string]usagestats.Home) (map[string]AgentRef, error)
		key     string
		run     string
		failure bool
	}{
		{"managed", func(files map[string]usagestats.Home) (map[string]AgentRef, error) {
			runs := usagestats.RunsForTranscripts([]usagestats.Run{{ID: "20261106-101500-a1b2c3", Title: "修复登录", Engine: "claude", Sessions: []string{sid}}}, files)
			refs := map[string]AgentRef{}
			for path, run := range runs {
				refs[path] = AgentRef{Name: run.Title, Run: run.ID}
			}
			return refs, nil
		}, "修复登录", "20261106-101500-a1b2c3", false},
		{"records unreadable", func(files map[string]usagestats.Home) (map[string]AgentRef, error) {
			return nil, errors.New("manifest 损坏")
		},
			"Claude Code · work/a", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, time.Second)
			r.svc.opts.Agents = tc.agents
			write(t, r.path(sid+".jsonl"), user(0), assistant(10, "m1", "claude-opus-5-5", 1000, 0))
			r.clock.set(at(10))
			h := r.svc.History(t.Context(), HistoryQuery{Range: 15 * time.Minute, Step: 10 * time.Second, Dim: DimAgent})
			if len(h.Lines) != 1 || h.Lines[0].Key != tc.key || h.Lines[0].Run != tc.run || (h.AgentsError != "") != tc.failure {
				t.Fatalf("lines %+v error %q", h.Lines, h.AgentsError)
			}
		})
	}
}

func TestHistoryFutureSinceHTTPAndNoDeadlock(t *testing.T) {
	r := newRig(t, time.Second)
	write(t, r.path("s.jsonl"), user(50), assistant(59, "m1", "claude-opus-5-5", 900, 0))
	now := at(59)
	r.clock.set(now)

	mux := http.NewServeMux()
	r.svc.Register(mux)

	for _, tc := range []struct {
		name  string
		since time.Time
		step  string
	}{
		{"plus2s_across_minute_1s", now.Add(2 * time.Second), "1s"},
		{"plus2s_across_minute_10s", now.Add(2 * time.Second), "10s"},
		{"plus2s_across_minute_60s", now.Add(2 * time.Second), "60s"},
		{"plus1h_1s", now.Add(time.Hour), "1s"},
		{"plus1h_10s", now.Add(time.Hour), "10s"},
		{"plus1h_60s", now.Add(time.Hour), "60s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := "?range=1h&step=" + tc.step + "&models=1&since=" + tc.since.Format(time.RFC3339Nano)
			h := historyHTTP(t, mux, query)
			if len(h.Total) != 1 || h.Usage == nil || len(h.Usage.Output) != 1 {
				t.Fatalf("len(total)=%d usage=%+v, want 1 bucket", len(h.Total), h.Usage)
			}
			if h.ByModel == nil {
				t.Fatal("expected non-nil ByModel")
			}
		})
	}

	// Verify Service.mu is unlocked on panic inside the critical section (no deadlock).
	var boom atomic.Bool
	boom.Store(true)
	origNow := r.svc.now
	r.svc.now = func() time.Time {
		if r.svc.mu.TryLock() {
			r.svc.mu.Unlock()
		} else if boom.Swap(false) {
			panic("injected clock panic while mu held")
		}
		return origNow()
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected injected panic")
			}
		}()
		r.svc.History(t.Context(), HistoryQuery{Range: time.Hour, Step: time.Second})
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		h := r.svc.History(t.Context(), HistoryQuery{Range: time.Hour, Step: time.Second, Models: true})
		if len(h.Total) == 0 {
			t.Errorf("empty history after panic recovery")
		}
		_ = r.svc.Sources(time.Hour)
		r.svc.Close()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Service.mu deadlocked after History panic")
	}
}

func TestHistoryDropsRetiredHomes(t *testing.T) {
	for _, mode := range []string{"removed", "expired"} {
		t.Run(mode, func(t *testing.T) {
			homes := []usagestats.Home{{Path: t.TempDir(), Engine: "claude", Label: "A"}, {Path: t.TempDir(), Engine: "claude", Label: "B"}}
			var paths []string
			for _, h := range homes {
				dir := filepath.Join(h.Path, "projects", "-w")
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, "s.jsonl")
				write(t, path, user(0), assistant(5, "shared", "M", 100, 0), user(5), assistant(10, h.Label, "M", 50, 0))
				paths = append(paths, path)
			}
			svc := New(Options{Now: func() time.Time { return at(10) }, Homes: func() []usagestats.Home { return homes }})
			defer svc.Close()
			q := HistoryQuery{Range: time.Minute, Step: time.Second, Dim: DimCLI}
			if h := svc.History(t.Context(), q); h.Stats.Output != 200 || h.Stats.Requests != 3 {
				t.Fatalf("both homes: %+v", h.Stats)
			}
			before := svc.Stats().BytesRead
			if mode == "removed" {
				homes = homes[1:]
			} else {
				old := at(10).Add(-2 * Retention)
				if err := os.Chtimes(paths[0], old, old); err != nil {
					t.Fatal(err)
				}
			}
			h := svc.History(t.Context(), q)
			if h.Stats.Output != 150 || h.Stats.Requests != 2 || len(h.Lines) != 1 || h.Lines[0].Key != "B" || svc.Stats().BytesRead != before {
				t.Fatalf("retired home still billed: %+v, lines=%+v", h.Stats, h.Lines)
			}
			homes[len(homes)-1].Label = "renamed"
			if h := svc.History(t.Context(), q); len(h.Lines) != 1 || h.Lines[0].Key != "renamed" || svc.Stats().BytesRead != before {
				t.Errorf("stale CLI label or reread after rename: %+v", h.Lines)
			}
			homes = nil
			if h := svc.History(t.Context(), q); h.Stats.Requests != 0 || svc.Stats().Files != 0 {
				t.Fatalf("empty home list: %+v, files=%d", h.Stats, svc.Stats().Files)
			}
		})
	}
}

func TestBackfillCodexModelContext(t *testing.T) {
	for _, tc := range []struct {
		kind    string
		payload line
	}{
		{"session_meta", line{"model": "M"}},
		{"event_msg", line{"type": "thread_settings_applied", "thread_settings": line{"model": "M"}}},
		{"turn_context", line{"model": "M"}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			home := t.TempDir()
			if err := os.Mkdir(filepath.Join(home, "sessions"), 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(home, "sessions", "rollout.jsonl")
			meta := codex(-7200, tc.kind, tc.payload)
			if tc.kind == "session_meta" {
				// Model metadata needs no timestamp. Usage still does.
				delete(meta, "timestamp")
			}
			write(t, path, meta)
			if tc.kind == "turn_context" {
				// A later picker event can change only reasoning effort.
				write(t, path, codex(-7190, "event_msg", line{"type": "thread_settings_applied", "thread_settings": line{"effort": "high"}}))
			}
			old := codex(-7100, "response_item", line{"output": strings.Repeat("p", 8192)})
			for range 90 {
				write(t, path, old)
			}
			write(t, path, codex(0, "event_msg", line{"type": "task_started"}),
				codex(10, "token_usage_record", line{"response_id": "response", "usage": line{"output_tokens": 50}}))
			svc := New(Options{Now: func() time.Time { return at(10) }, Homes: func() []usagestats.Home {
				return []usagestats.Home{{Engine: "codex", Path: home}}
			}})
			defer svc.Close()
			h := svc.History(t.Context(), HistoryQuery{Range: time.Minute, Step: time.Second, Models: true})
			if h.ByModel == nil || len(*h.ByModel) != 1 || (*h.ByModel)[0].Model != "M" || h.Stats.Output != 50 {
				t.Fatalf("missing model after backfill: %+v", h.ByModel)
			}
		})
	}
}

func TestTailSkipsNamedPipe(t *testing.T) {
	r := newRig(t, time.Second)
	r.clock.set(at(10))
	path := r.path("replaced.jsonl")
	write(t, path, user(0), assistant(4, "a", "A", 25, 0))
	s := r.svc
	s.catchUp(t.Context(), s.opts.Homes(), true, nil)
	if s.Stats().Files != 1 {
		t.Fatal("no initial transcript")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	s.catchUp(t.Context(), s.opts.Homes(), false, []string{path})
	if s.Stats().Files != 0 || s.meter.Len() != 0 {
		t.Fatalf("retained a replaced transcript: %+v", s.Stats())
	}
	s.catchUp(t.Context(), s.opts.Homes(), true, nil)
	if s.Stats().Files != 0 {
		t.Fatalf("tailing named pipe: %+v", s.Stats())
	}
}

func TestBackfillCodexModelWindow(t *testing.T) {
	first := `{"type":"session_meta","payload":{"model":"old"}}` + "\n"
	current := `{"type": "turn_context","payload":{"extra":"` + strings.Repeat("a", 150<<10) + `","model_name":"current"}}` + "\n"
	tool := `{"type":"response_item","payload":{"model":"irrelevant"}}` + "\n"
	data := first + current + tool
	check := func(want, maxRead int64) {
		t.Helper()
		r := strings.NewReader(data)
		start, read, err := lastCodexModelBefore(t.Context(), r, r.Size())
		if err != nil || start != want || read > maxRead {
			t.Fatalf("context at %d, %d bytes read, err=%v, want %d within %d bytes", start, read, err, want, maxRead)
		}
	}
	check(int64(len(first)), int64(len(data)))
	data += `{"type":"response_item","payload":{"output":"` + strings.Repeat("x", contextSearch) + `"}}` + "\n"
	check(-1, contextSearch)
	start := int64(len(data))
	data += `{"type":"turn_context","payload":{"model":"latest"}}` + "\n"
	check(start, 64<<10)
}

func TestTailLinkedStorageRoot(t *testing.T) {
	r := newRig(t, 20*time.Millisecond)
	r.clock.set(at(10))
	alias := usagestats.Home{Engine: "claude", Path: t.TempDir(), Label: "moved"}
	root := usagestats.TranscriptRoot(alias.Engine, alias.Path)
	if err := os.Symlink(usagestats.TranscriptRoot("claude", r.home), root); err != nil {
		t.Fatal(err)
	}
	r.svc.opts.Homes = func() []usagestats.Home {
		return []usagestats.Home{alias, {Engine: "claude", Path: r.home}}
	}
	watch := r.svc.opts.Watch
	var watched []string
	r.svc.opts.Watch = func(roots []string, changed func([]string)) (func(), error) {
		watched = roots
		return watch(roots, changed)
	}
	write(t, r.path("a.jsonl"), user(0))
	var got frames
	cancel := r.svc.Subscribe(got.send)
	defer cancel()
	got.waitFor(t, "initial dispatch", func(f Frame) bool { return f.InFlight == 1 })
	if len(watched) != 1 || watched[0] != root {
		t.Fatalf("watched roots = %v", watched)
	}
	write(t, r.path("a.jsonl"), assistant(10, "m1", "A", 100, 0))
	got.waitFor(t, "append through storage root", func(f Frame) bool { return f.Rate == 10 })
	if st := r.svc.Stats(); st.Files != 1 || st.Reads != 2 {
		t.Fatalf("shared storage read more than once: %+v", st)
	}
	if sources := r.svc.Sources(time.Minute); len(sources) != 1 || sources[0].Source != filepath.Join(root, "-work-a", "a.jsonl") {
		t.Fatalf("lost logical transcript path: %+v", sources)
	}
}

func TestHistoryStorageRootsMerge(t *testing.T) {
	homes := []usagestats.Home{{Path: t.TempDir(), Engine: "claude"}, {Path: t.TempDir(), Engine: "claude"}}
	roots := []string{filepath.Join(homes[0].Path, "projects"), filepath.Join(homes[1].Path, "projects")}
	for i, root := range roots {
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(root, "a.jsonl"), user(0), assistant(5, root, "A", int64(7+i), 0))
	}
	s := New(Options{Homes: func() []usagestats.Home { return homes }, Now: func() time.Time { return at(10) }})
	defer s.Close()
	q := HistoryQuery{Range: time.Minute, Step: time.Second}
	if got := s.History(t.Context(), q); got.Stats.Output != 15 {
		t.Fatalf("independent roots: %+v", got.Stats)
	}
	// A failed listing, unlike a merge, must preserve the known file.
	if err := os.Chmod(roots[1], 0100); err != nil {
		t.Fatal(err)
	}
	paused := s.History(t.Context(), q)
	if err := os.Chmod(roots[1], 0700); err != nil {
		t.Fatal(err)
	}
	if paused.Stats.Output != 15 || s.Stats().Files != 2 {
		t.Fatalf("lost unreadable root: %+v, %+v", paused.Stats, s.Stats())
	}
	if err := os.Rename(roots[1], roots[1]+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(roots[0], roots[1]); err != nil {
		t.Fatal(err)
	}
	if got := s.History(t.Context(), q); got.Stats.Output != 7 || s.Stats().Files != 1 {
		t.Fatalf("stale contribution after roots merged: %+v, %+v", got.Stats, s.Stats())
	}
}

func TestHiddenOwnerHasReadableHardlink(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	homes := []usagestats.Home{{Path: a, Engine: "codex"}, {Path: b, Engine: "codex"}}
	root, other := filepath.Join(a, "sessions"), filepath.Join(b, "sessions")
	for _, name := range []string{root, other} {
		if err := os.Mkdir(name, 0700); err != nil {
			t.Fatal(err)
		}
	}
	main := filepath.Join(root, "a.jsonl")
	write(t, main, codex(5, "event_msg", line{"type": "token_count", "info": line{
		"last_token_usage": line{"output_tokens": 7}, "total_token_usage": line{"total_tokens": 7}}}))
	if err := os.Link(main, filepath.Join(other, "b.jsonl")); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{Homes: func() []usagestats.Home { return homes }, Now: func() time.Time { return at(10) }})
	defer svc.Close()
	q := HistoryQuery{Range: time.Minute, Step: time.Second}
	if h := svc.History(t.Context(), q); h.Stats.Output != 7 {
		t.Fatal(h.Stats)
	}
	if err := os.Chmod(root, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(root, 0700)
	if h := svc.History(t.Context(), q); h.Stats.Output != 7 || svc.Stats().Files != 1 {
		t.Fatalf("unreadable alias duplicate: %+v %+v", h.Stats, svc.Stats())
	}
}

func TestNamedAliasTargetReplaced(t *testing.T) {
	for _, mode := range []string{"discovery", "link first", "target first"} {
		t.Run(mode, func(t *testing.T) {
			r := newRig(t, time.Second)
			r.clock.set(at(10))
			s := r.svc
			if mode != "discovery" {
				s.catchUp(t.Context(), s.opts.Homes(), true, nil)
			}
			// The session name wins even if the watcher reports the target first.
			alias, target := r.path("aaaaaaaa-0000-0000-0000-000000000012.jsonl"), r.path("b.jsonl")
			write(t, target, user(0), assistant(5, "old", "A", 7, 0))
			if err := os.Symlink(target, alias); err != nil {
				t.Fatal(err)
			}
			paths := []string{alias, target}
			if mode == "target first" {
				paths[0], paths[1] = target, alias
			}
			s.catchUp(t.Context(), s.opts.Homes(), mode == "discovery", paths)
			check := func(want int64) {
				t.Helper()
				got := s.meter.History(at(0), at(10), time.Minute, DimNone, nil)
				if got.Stats.Output != want || got.Stats.Requests != 1 || s.Stats().Files != 1 || s.files[alias] == nil {
					t.Fatalf("expected one session with output %d: %+v stats=%+v", want, got.Stats, s.Stats())
				}
			}
			check(7)
			// A same-length rewrite without an inode change must also reach the owner.
			if err := os.Truncate(target, 0); err != nil {
				t.Fatal(err)
			}
			write(t, target, user(0), assistant(5, "mid", "A", 6, 0))
			if err := os.Chtimes(target, at(8), at(8)); err != nil {
				t.Fatal(err)
			}
			s.catchUp(t.Context(), s.opts.Homes(), false, []string{target})
			check(6)
			// Only the target is notified, although both names change identity.
			write(t, target+".new", user(0), assistant(5, "new", "A", 5, 0))
			if err := os.Rename(target+".new", target); err != nil {
				t.Fatal(err)
			}
			s.catchUp(t.Context(), s.opts.Homes(), false, []string{target})
			check(5)
		})
	}
}
