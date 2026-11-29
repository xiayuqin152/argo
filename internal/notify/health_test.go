package notify

import (
	"bytes"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHealthWarningsSurviveRestart(t *testing.T) {
	for _, change := range []string{"none", "success", "url", "secret", "kind", "disabled", "rename"} {
		t.Run(change, func(t *testing.T) {
			f := newFake(t)
			f.set(http.StatusInternalServerError, 0, 10000)
			o := outboxOptions(t.TempDir(), f.client)
			o.RetryDelays = []time.Duration{}
			s, err := New(o)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			req := target(f.url+"/hook?token=PRIVATE_TOKEN", KindJSON, EventTaskDone)
			req.Secret = ptr("PRIVATE_SIGNING_SECRET")
			view, err := s.SetTargets(nil, []TargetRequest{req})
			if err != nil {
				t.Fatal(err)
			}
			req.ID = view.Targets[0].ID
			for i := 0; i < FailWarnAfter; i++ {
				if _, err := s.Test(req.ID); err == nil {
					t.Fatal("fake endpoint should fail")
				}
			}
			if len(s.HealthWarnings()) != 1 {
				t.Fatal("missing warning before restart")
			}
			switch change {
			case "success":
				f.set(0, 0, 0)
				if _, err := s.Test(req.ID); err != nil {
					t.Fatal(err)
				}
			case "url":
				req.URL = f.url + "/changed"
			case "secret":
				req.Secret = ptr("ANOTHER_SECRET")
			case "kind":
				req.Kind = KindLark
			case "disabled":
				req.Enabled = ptr(false)
			case "rename":
				req.Name = "改名后"
			}
			if change != "none" && change != "success" {
				if _, err := s.SetTargets(nil, []TargetRequest{req}); err != nil {
					t.Fatal(err)
				}
			}
			s.Close()
			raw, err := os.ReadFile(o.OutboxFile)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{req.URL, "PRIVATE_TOKEN", "PRIVATE_SIGNING_SECRET", "ANOTHER_SECRET", s.opts.InstallationKey} {
				if bytes.Contains(raw, []byte(secret)) {
					t.Fatalf("persisted delivery identity leaks a credential: %s", raw)
				}
			}
			s, err = New(o)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			want := 0
			if change == "none" || change == "rename" {
				want = 1
			}
			if warnings := s.HealthWarnings(); len(warnings) != want || (want == 1 && !strings.Contains(warnings[0].Message, "连续 3 次")) {
				t.Fatalf("%s: warnings after restart=%+v, want %d", change, warnings, want)
			}
			// Once a configuration edit ended a failure episode, restoring the
			// former address must not revive it on another restart.
			if change != "none" && change != "rename" && change != "success" {
				req.URL, req.Kind, req.Secret, req.Enabled = f.url+"/hook?token=PRIVATE_TOKEN", KindJSON, ptr("PRIVATE_SIGNING_SECRET"), ptr(true)
				if _, err := s.SetTargets(nil, []TargetRequest{req}); err != nil {
					t.Fatal(err)
				}
				s.Close()
				s, err = New(o)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if warnings := s.HealthWarnings(); len(warnings) != 0 {
					t.Fatalf("old configuration revived an ended failure episode: %+v", warnings)
				}
			}
		})
	}
}

func digestOnce(h *harness, id string) {
	h.s.SendDigest([]string{id}, DigestMessage{Title: "T", Markdown: "m", Plain: "p"})
}

func waitChanged(t *testing.T, n *atomic.Int32, want int32) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if n.Load() >= want {
			return
		}
	}
	t.Fatalf("HealthChanged calls = %d, want ≥ %d", n.Load(), want)
}

// FT16-01: a target warns from its third failed message in a row, a retry
// that fails again keeps counting, and one that succeeds ends the warning.
func TestHealthWarnsAfterThreeFailuresAndRetryClears(t *testing.T) {
	f := newFake(t)
	f.set(http.StatusInternalServerError, 0, 1<<20)
	var changed atomic.Int32
	var h *harness
	// Like the board: the hook reads the warnings back.
	h = fakeHarness(t, f, func(o *Options) { o.HealthChanged = func() { h.s.HealthWarnings(); changed.Add(1) } })
	req := target(f.url, KindJSON, EventTaskDone)
	req.Name = "飞书[群]*?机器人"
	id := h.targets(t, "", req).Targets[0].ID

	for i := 0; i < FailWarnAfter-1; i++ {
		digestOnce(h, id)
	}
	if w := h.s.HealthWarnings(); len(w) != 0 {
		t.Fatalf("warned after %d failures: %+v", FailWarnAfter-1, w)
	}
	before := changed.Load()
	digestOnce(h, id)
	waitChanged(t, &changed, before+1)
	w := h.s.HealthWarnings()
	if len(w) != 1 || w[0].Key != id || w[0].Settings != "notify" || w[0].Retry == "" ||
		!strings.Contains(w[0].Message, "「飞书[群]*?机器人」连续 3 次") || !strings.Contains(w[0].Message, "HTTP 500") {
		t.Fatalf("warning = %+v", w)
	}

	// The endpoint is still down: the retry fails and the run goes on.
	if err := h.s.RetryHealth(id); err == nil {
		t.Fatal("retry against a failing endpoint succeeded")
	}
	if w := h.s.HealthWarnings(); len(w) != 1 || !strings.Contains(w[0].Message, "连续 4 次") {
		t.Fatalf("after failed retry = %+v", w)
	}

	f.set(0, 0, 0)
	sent := f.count()
	before = changed.Load()
	if err := h.s.RetryHealth(id); err != nil {
		t.Fatal(err)
	}
	waitChanged(t, &changed, before+1)
	if w := h.s.HealthWarnings(); len(w) != 0 {
		t.Fatalf("still warned after a successful retry: %+v", w)
	}
	f.mu.Lock()
	last := f.reqs[len(f.reqs)-1]
	f.mu.Unlock()
	if f.count() != sent+1 || last.raw["event"] != EventTest {
		t.Fatalf("retry sent %d requests, last %s", f.count()-sent, last.body)
	}
}

// Editing where a target sends, or disabling it, ends its warning without a
// new message; Argo's own rate limit is not a failure.
func TestHealthWarningFollowsTargetSettings(t *testing.T) {
	f := newFake(t)
	f.set(http.StatusInternalServerError, 0, 1<<20)
	var changed atomic.Int32
	var h *harness
	// Like the board: the hook reads the warnings back.
	h = fakeHarness(t, f, func(o *Options) { o.HealthChanged = func() { h.s.HealthWarnings(); changed.Add(1) } })
	req := target(f.url+"/a", KindJSON, EventTaskDone)
	id := h.targets(t, "", req).Targets[0].ID
	for i := 0; i < FailWarnAfter; i++ {
		digestOnce(h, id)
	}
	if len(h.s.HealthWarnings()) != 1 {
		t.Fatal("no warning after three failures")
	}
	req.ID = id
	for name, edit := range map[string]func(*TargetRequest){
		"re-pointed": func(r *TargetRequest) { r.URL = f.url + "/b" },
		"disabled":   func(r *TargetRequest) { r.Enabled = ptr(false) },
	} {
		r := req
		edit(&r)
		before := changed.Load()
		h.targets(t, "", r)
		waitChanged(t, &changed, before+1)
		if w := h.s.HealthWarnings(); len(w) != 0 {
			t.Fatalf("%s: still warned: %+v", name, w)
		}
		h.targets(t, "", req) // restoring old settings starts a fresh episode
		if w := h.s.HealthWarnings(); len(w) != 0 {
			t.Fatalf("%s: restoring the settings revived an ended count: %+v", name, w)
		}
		for i := 0; i < FailWarnAfter; i++ {
			digestOnce(h, id)
		}
	}

	lf := newFake(t)
	limited := fakeHarness(t, lf, func(o *Options) { o.RateLimit = 1 })
	lid := limited.targets(t, "", target(lf.url, KindJSON, EventTaskDone)).Targets[0].ID
	for i := 0; i < FailWarnAfter+1; i++ {
		digestOnce(limited, lid) // the first is sent, the rest exceed the budget
	}
	if w := limited.s.HealthWarnings(); len(w) != 0 {
		t.Fatalf("rate limit counted as failures: %+v", w)
	}
}
