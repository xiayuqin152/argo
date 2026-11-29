package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/events/eventstest"
	"loom/internal/health"
)

// FT16-01 through the real daemon: a notification target that keeps failing
// shows up in GET /api/health and is pushed on the window socket's ui feed;
// 「重试」 on POST /api/health/retry sends one test message and the warning
// is withdrawn in both places.
func TestE2EHealthWarningForAFailingTarget(t *testing.T) {
	t.Parallel()
	var down atomic.Bool
	down.Store(true)
	var mu sync.Mutex
	var events []string
	mux := http.NewServeMux()
	mux.HandleFunc("/webhook", func(w http.ResponseWriter, r *http.Request) {
		var m struct{ Event string }
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&m) != nil {
			t.Errorf("webhook got %s %s", r.Method, r.URL)
		}
		mu.Lock()
		events = append(events, m.Event)
		mu.Unlock()
		if down.Load() {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	hook := httptest.NewServer(mux)
	defer hook.Close()
	// A loopback probe of / is unrelated to the configured webhook endpoint.
	probe, err := client.Get(hook.URL)
	if err != nil {
		t.Fatal(err)
	}
	probe.Body.Close()
	if probe.StatusCode != http.StatusNotFound {
		t.Fatalf("unrelated root probe: %d", probe.StatusCode)
	}

	e := newE2E(t)
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))
	dir := filepath.Join(e.base, "proj")
	os.MkdirAll(dir, 0700)
	var ws struct{ ID string }
	if code := e.project("健康", []string{dir}, &ws); code != http.StatusOK {
		t.Fatal(code)
	}
	host := fmt.Sprintf("127.0.0.1:%d", e.port())
	page := eventstest.Dial(t, host, eventstest.Header(host, e.token), client)
	page.Subscribe("ui", ws.ID, nil)
	type frame struct {
		Seq      int64
		Warnings []health.Warning
	}
	read := func() frame {
		t.Helper()
		var f frame
		if err := json.Unmarshal(page.NextData("ui", "health", 30*time.Second).Data, &f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	if f := read(); len(f.Warnings) != 0 {
		t.Fatalf("snapshot = %+v", f)
	}

	var targets struct{ Targets []struct{ ID string } }
	put := map[string]any{"targets": []map[string]any{{"name": "研发群", "kind": "json", "url": hook.URL + "/webhook", "events": []string{"task.done"}}}}
	if code := e.api(http.MethodPut, "/api/notify/targets", put, &targets); code != http.StatusOK || len(targets.Targets) != 1 {
		t.Fatalf("put targets: %d", code)
	}
	id := targets.Targets[0].ID
	for i := 0; i < 3; i++ {
		e.api(http.MethodPost, "/api/notify/targets/"+id+"/test", nil, nil)
	}
	f := read()
	if len(f.Warnings) != 1 || f.Warnings[0].Component != "notify" || f.Warnings[0].Key != id || f.Warnings[0].Kind != health.KindRuntime {
		t.Fatalf("pushed = %+v", f)
	}
	var hl struct{ Warnings []health.Warning }
	if e.api(http.MethodGet, "/api/health", nil, &hl); len(hl.Warnings) != 1 || !strings.Contains(hl.Warnings[0].Message, "「研发群」连续 3 次") {
		t.Fatalf("health = %+v", hl)
	}
	// The page's boot copy is the same list (pageBoot), so a reload does not
	// start without the warning.
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", e.port()), nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	html, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var boot struct{ Warnings []health.Warning }
	if m := regexp.MustCompile(`<script type="application/json" id="loom-boot">(.*?)</script>`).FindSubmatch(html); m == nil || json.Unmarshal(m[1], &boot) != nil ||
		len(boot.Warnings) != 1 || boot.Warnings[0].Key != id || boot.Warnings[0].Kind != health.KindRuntime {
		t.Fatalf("page boot warnings = %+v", boot)
	}

	down.Store(false)
	var res struct {
		OK       bool
		Warnings []health.Warning
	}
	if code := e.api(http.MethodPost, "/api/health/retry", map[string]string{"component": "notify", "key": id}, &res); code != http.StatusOK || !res.OK || len(res.Warnings) != 0 {
		t.Fatalf("retry: %d %+v", code, res)
	}
	if f := read(); len(f.Warnings) != 0 {
		t.Fatalf("after retry pushed = %+v", f)
	}
	if code := e.api(http.MethodPost, "/api/health/retry", map[string]string{"component": "notify", "key": id}, nil); code != http.StatusConflict {
		t.Fatalf("second retry: %d", code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 4 || events[3] != "notify.test" {
		t.Fatalf("webhook events = %v", events)
	}
}
