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

func (f *frames) waitFor(t *testing.T, what string, ok func(Frame) bool) Frame {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, fr := range f.all() {
			if ok(fr) {
				return fr
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no frame %s; got %+v", what, f.all())
	return Frame{}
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
	if n := len(got.all()); n == 0 {
		t.Fatal("no frames")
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
	dir := filepath.Join(r.home, "projects", "-work-new")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // the hub adds the new directory's watch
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
	n := len(got.all())
	time.Sleep(200 * time.Millisecond) // about 10 more ticks
	if list := got.all(); len(list) != n {
		t.Fatalf("frames while idle: %+v", list[n:])
	}
	if list := got.all(); len(list) != 2 {
		t.Fatalf("frames: %+v", list)
	}
	b, _ := json.Marshal(got.all()[0])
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
		rec := httptest.NewRecorder()
		query := "/api/tps/history?range=1h&step=60s&dim=model&since=" + ts(0)
		if models {
			query += "&models=1"
		}
		mux.ServeHTTP(rec, httptest.NewRequest("GET", query, nil))
		var h History
		if rec.Code != http.StatusOK {
			t.Fatalf("history HTTP %d: %s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &h); err != nil {
			t.Fatal(err)
		}
		return h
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
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, httptest.NewRequest("GET", "/api/tps/history?range=1h&step=60s&models=1", nil))
			var history History
			if response.Code != http.StatusOK {
				t.Fatalf("HTTP %d: %s", response.Code, response.Body.String())
			}
			if err := json.Unmarshal(response.Body.Bytes(), &history); err != nil {
				t.Fatal(err)
			}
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
					response := httptest.NewRecorder()
					mux.ServeHTTP(response, httptest.NewRequest("GET", "/api/tps/history?range=1h&step=60s&models=1", nil))
					var history History
					if response.Code != 200 {
						t.Fatalf("HTTP %d: %s", response.Code, response.Body.String())
					}
					if err := json.Unmarshal(response.Body.Bytes(), &history); err != nil {
						t.Fatal(err)
					}
					return history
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
		agents  func() (map[string]AgentRef, error)
		key     string
		run     string
		failure bool
	}{
		{"managed", func() (map[string]AgentRef, error) {
			return map[string]AgentRef{AgentKey("claude", sid): {Name: "修复登录", Run: "20261106-101500-a1b2c3"}}, nil
		}, "修复登录", "20261106-101500-a1b2c3", false},
		{"records unreadable", func() (map[string]AgentRef, error) { return nil, errors.New("manifest 损坏") },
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
			rec := httptest.NewRecorder()
			url := "/api/tps/history?range=1h&step=" + tc.step + "&models=1&since=" + tc.since.Format(time.RFC3339Nano)
			mux.ServeHTTP(rec, httptest.NewRequest("GET", url, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
			}
			var h History
			if err := json.Unmarshal(rec.Body.Bytes(), &h); err != nil {
				t.Fatal(err)
			}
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
