package notify

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The notification outbox (feat/notify-outbox) is a kind no previous release
// knows. The current writer leaves a sent and a still-pending record in
// notify-outbox.json next to notify.json; the previous release's notify storage
// must leave that file byte-for-byte intact while it edits its targets, and
// the current reader must still read the records and be able to write the
// kind again. The current installation credential stays outside the backup;
// the outbox holds only its hash and an irreversible sending-config identity.
func TestCurrentReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	release := os.Getenv("ARGO_DOWNGRADE_PREVIOUS_RELEASE")
	if root == "" || release == "" {
		t.Fatal("run scripts/test-statefile-downgrade.sh")
	}
	dir := filepath.Join(root, "notify")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "notify.json")
	out := filepath.Join(dir, "notify-outbox.json")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	defer server.Close()
	phase := os.Getenv("ARGO_DOWNGRADE_PHASE")
	if phase == "write" {
		s, err := New(Options{
			ConfigFile: cfg, OutboxFile: out, Client: server.Client(),
			// The unreachable target's first failure must not retry during
			// the downgrade: the record stays pending for the next reader.
			RetryDelays: []time.Duration{time.Hour}, OutboxPoll: 10 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		yes, no := true, false
		v, err := s.SetTargets(nil, []TargetRequest{
			{ID: "good", Name: "可用目标", Kind: KindJSON, URL: server.URL, Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: &no, Enabled: &yes},
			{ID: "bad", Name: "故障目标", Kind: KindJSON, URL: server.URL + "/fail", Events: []string{EventAgentQuestion}, IncludeBody: &no, OnlyWhenAway: &no, Enabled: &yes},
		})
		if err != nil || len(v.Targets) != 2 {
			t.Fatalf("targets: %+v %v", v, err)
		}
		s.HandleAgentState("ws-1", "run-a", "working", time.Now())
		s.HandleAgentState("ws-1", "run-a", "waiting", time.Now())
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			hist := s.History("", "", 0, time.Time{})
			sent, pending := 0, 0
			for _, r := range hist.Records {
				switch r.Status {
				case outboxSent:
					sent++
				case outboxPending:
					pending++
				}
			}
			if sent == 1 && pending == 1 && strings.Contains(string(mustRead(t, out)), "run-a") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		for i := 0; i < FailWarnAfter; i++ {
			if _, err := s.Test("bad"); err == nil {
				t.Fatal("private failing webhook returned success")
			}
		}
		if len(s.HealthWarnings()) != 1 {
			t.Fatal("missing warning before downgrade")
		}
		s.Close()
		for _, p := range []string{cfg, out} {
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p+".before", b, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if b := mustRead(t, out); bytes.Contains(b, []byte(server.URL)) || bytes.Contains(b, []byte("/hook")) ||
			bytes.Contains(b, []byte("token=")) {
			t.Fatalf("outbox stores a target address or secret: %s", b)
		}
		t.Logf("current writer saved notify-outbox.json with one sent and one pending record")
		return
	}

	// Read phase: the previous release edited the targets and saved its own
	// notify.json; the delivery records must be untouched and readable.
	before := mustRead(t, out+".before")
	if !bytes.Equal(mustRead(t, out), before) {
		t.Fatalf("previous release %s changed notify-outbox.json: %s", release, mustRead(t, out))
	}
	s, err := New(Options{
		ConfigFile: cfg, OutboxFile: out, Client: server.Client(),
		RetryDelays: []time.Duration{time.Hour}, OutboxPoll: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(s.HealthWarnings()) != 1 {
		t.Fatal("consecutive failure warning was lost across downgrade/restart")
	}
	hist := s.History("", "", 0, time.Time{})
	if len(hist.Records) != 2 || hist.HostID == "" {
		t.Fatalf("records after downgrade: %+v", hist)
	}
	sent, pending := 0, 0
	for _, r := range hist.Records {
		switch r.Status {
		case outboxSent:
			sent++
			if !strings.Contains(r.Payload.Title, "等你回答") || r.EventID == "" {
				t.Fatalf("sent record: %+v", r)
			}
		case outboxPending:
			pending++
			if r.Attempts == 0 || r.Error == "" {
				t.Fatalf("pending record: %+v", r)
			}
		}
	}
	if sent != 1 || pending != 1 {
		t.Fatalf("sent=%d pending=%d in %+v", sent, pending, hist.Records)
	}
	// This build can still write the kind: point the good target at a fresh
	// endpoint and decide another event for it.
	yes, no := true, false
	if _, err := s.SetTargets(nil, []TargetRequest{
		{ID: "good", Name: "可用目标", Kind: KindJSON, URL: server.URL, Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: &no, Enabled: &yes},
		{ID: "bad", Name: "故障目标", Kind: KindJSON, URL: server.URL + "/fail", Events: []string{EventAgentQuestion}, IncludeBody: &no, OnlyWhenAway: &no, Enabled: &yes},
	}); err != nil {
		t.Fatal(err)
	}
	s.HandleAgentState("ws-1", "run-b", "working", time.Now())
	s.HandleAgentState("ws-1", "run-b", "waiting", time.Now())
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		n := 0
		for _, r := range s.History("", "", 0, time.Time{}).Records {
			if r.Status == outboxSent && strings.Contains(r.Payload.Run, "run-b") {
				n++
			}
		}
		if n == 1 {
			t.Logf("%s left notify-outbox.json byte-for-byte intact; the current reader wrote it again", release)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("current writer could not deliver after the downgrade")
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
