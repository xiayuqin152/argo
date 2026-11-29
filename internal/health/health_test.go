package health

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSource is a Source whose warnings and retry outcome the test sets. It
// records every retried key and fails a retry for a key it does not warn
// about, so a board that skipped its own check would be caught.
type fakeSource struct {
	t     *testing.T
	mu    sync.Mutex
	list  []Warning
	err   error
	tried []string
}

func (f *fakeSource) HealthWarnings() []Warning {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Warning{}, f.list...)
}

func (f *fakeSource) RetryHealth(key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tried = append(f.tried, key)
	found := false
	for _, w := range f.list {
		found = found || w.Key == key
	}
	if !found {
		f.t.Errorf("retry of %q, which has no warning", key)
	}
	if f.err == nil {
		f.list = nil
	}
	return f.err
}

func (f *fakeSource) set(list ...Warning) {
	f.mu.Lock()
	f.list = list
	f.mu.Unlock()
}

type pushed struct {
	Type     string    `json:"type"`
	Seq      int64     `json:"seq"`
	Warnings []Warning `json:"warnings"`
}

func decodeFrame(t *testing.T, b []byte) pushed {
	t.Helper()
	var p pushed
	if err := json.Unmarshal(b, &p); err != nil || p.Type != "health" {
		t.Fatalf("frame %s: %v", b, err)
	}
	return p
}

// List puts startup warnings first and marks each source's entries with its
// component and the runtime kind; Changed pushes only a different list, with
// a higher seq, and the snapshot carries the current one.
func TestListAndPush(t *testing.T) {
	b := New()
	b.SetBase(func() []Warning {
		return []Warning{{Component: "browser", Message: "标签记录已重置", Backup: "/x"}}
	})
	src := &fakeSource{t: t}
	b.Add("notify", src)
	var frames []pushed
	b.OnPush(func(f []byte) { frames = append(frames, decodeFrame(t, f)) })

	b.Changed()
	if len(frames) != 1 || len(frames[0].Warnings) != 1 || frames[0].Warnings[0].Kind != "" {
		t.Fatalf("first frame = %+v", frames)
	}
	src.set(Warning{Key: "t2", Message: "b"}, Warning{Key: "t1", Message: "a [*?] 多字节"})
	b.Changed()
	b.Changed() // unchanged: nothing pushed
	if len(frames) != 2 || frames[1].Seq <= frames[0].Seq {
		t.Fatalf("frames = %+v", frames)
	}
	got := frames[1].Warnings
	if len(got) != 3 || got[1].Component != "notify" || got[1].Kind != KindRuntime || got[1].Key != "t1" || got[2].Key != "t2" {
		t.Fatalf("list = %+v", got)
	}
	if snap := decodeFrame(t, b.Snapshot()); snap.Seq != frames[1].Seq || len(snap.Warnings) != 3 {
		t.Fatalf("snapshot = %+v", snap)
	}
}

// gatedSource holds its first HealthWarnings call after reading the list,
// so a second report can run while the first one is in flight.
type gatedSource struct {
	fakeSource
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (g *gatedSource) HealthWarnings() []Warning {
	list := g.fakeSource.HealthWarnings()
	g.once.Do(func() { close(g.entered); <-g.release })
	return list
}

// Two reports at once never leave the older list as the newest frame: the
// first one read the list before the change, the second after it.
func TestConcurrentChangedEndsOnTheCurrentList(t *testing.T) {
	b := New()
	src := &gatedSource{fakeSource: fakeSource{t: t}, entered: make(chan struct{}), release: make(chan struct{})}
	src.set(Warning{Key: "w", Message: "old"})
	b.Add("checkpoints", src)
	var mu sync.Mutex
	var last pushed
	frames := make(chan struct{}, 8)
	b.OnPush(func(f []byte) {
		p := decodeFrame(t, f)
		mu.Lock()
		if p.Seq > last.Seq {
			last = p
		}
		mu.Unlock()
		frames <- struct{}{}
	})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); b.Changed() }()
	<-src.entered
	src.set(Warning{Key: "w", Message: "new"})
	go func() { defer wg.Done(); b.Changed() }()
	// Give the second report the chance to finish first (it can only when
	// reports are not serialized), then let the first one go on.
	select {
	case <-frames:
	case <-time.After(200 * time.Millisecond):
	}
	close(src.release)
	wg.Wait()
	if len(last.Warnings) != 1 || last.Warnings[0].Message != "new" {
		t.Fatalf("newest frame = %+v", last)
	}
}

// POST /api/health/retry for each outcome. A warning that recovered between
// showing it and the click is 409 and its source is not asked to retry.
func TestRetryEndpoint(t *testing.T) {
	src := &fakeSource{t: t}
	b := New()
	b.Add("notify", src)
	pushes := 0
	b.OnPush(func([]byte) { pushes++ })
	mux := http.NewServeMux()
	b.Register(mux)
	post := func(body string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/health/retry", strings.NewReader(body)))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	if code, _ := post(`{"component":"notify","key":"t1","x":1}`); code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", code)
	}
	if code, _ := post(`{"component":"mail","key":"t1"}`); code != http.StatusNotFound {
		t.Fatalf("unknown component: %d", code)
	}
	if code, _ := post(`{"component":"notify","key":"t1"}`); code != http.StatusConflict || len(src.tried) != 0 {
		t.Fatalf("resolved: %d, tried %v", code, src.tried)
	}
	src.set(Warning{Key: "t1", Message: "连续 3 次发送失败"})
	src.err = errors.New("HTTP 500")
	code, out := post(`{"component":"notify","key":"t1"}`)
	if code != http.StatusBadGateway || out["error"] != "HTTP 500" || len(out["warnings"].([]any)) != 1 {
		t.Fatalf("failed retry: %d %v", code, out)
	}
	src.err = nil
	code, out = post(`{"component":"notify","key":"t1"}`)
	if code != http.StatusOK || out["ok"] != true || len(out["warnings"].([]any)) != 0 || pushes == 0 {
		t.Fatalf("good retry: %d %v (pushes %d)", code, out, pushes)
	}
	if strings.Join(src.tried, ",") != "t1,t1" {
		t.Fatalf("tried = %v", src.tried)
	}
}
