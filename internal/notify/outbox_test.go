package notify

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/statefile"
)

// blockingEndpoint answers only after unblock, so a test can inspect the
// outbox between the decision and the first HTTP attempt. Cleanup unblocks
// a handler even when the test fails before its own unblock.
func blockingEndpoint(t *testing.T) (*httptest.Server, *http.Client, <-chan struct{}, func()) {
	t.Helper()
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	t.Cleanup(func() {
		unblock()
		srv.Close()
	})
	return srv, srv.Client(), started, unblock
}

// A directory at the document path deterministically rejects every atomic
// write, including when tests run as root. Only this test's private file moves.
func blockOutboxWrites(t *testing.T, path string) func() {
	t.Helper()
	saved := path + ".write-test"
	existed := true
	if err := os.Rename(path, saved); os.IsNotExist(err) {
		existed = false
	} else if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	restore := func() {
		once.Do(func() {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if existed {
				if err := os.Rename(saved, path); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	t.Cleanup(restore)
	return restore
}

func outboxWriteService(t *testing.T, f *fakeEndpoint) (*Service, Options, Target) {
	t.Helper()
	o := outboxOptions(t.TempDir(), f.client)
	o.OutboxPerTarget = 3
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := s.SetTargets(nil, []TargetRequest{target(f.url, KindJSON, EventAgentQuestion)}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	tg := s.cfg.Targets[0]
	done := s.stopWorkerLocked(tg.ID)
	s.mu.Unlock()
	if done != nil {
		<-done
	}
	return s, o, tg
}

func waitOutbox(t *testing.T, s *Service, count int, status string) []OutboxRecord {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		h := s.History("", status, 0, time.Time{})
		if len(h.Records) == count {
			return h.Records
		}
	}
	t.Fatalf("want %d %s records, got %+v", count, status, s.History("", "", 0, time.Time{}))
	return nil
}

func TestOutboxWriteFailures(t *testing.T) {
	t.Run("enqueue remains bounded and waits for disk recovery", func(t *testing.T) {
		f := newFake(t)
		s, o, tg := outboxWriteService(t, f)
		recoverDisk := blockOutboxWrites(t, o.OutboxFile)
		for i := 0; i < o.OutboxPerTarget+2; i++ {
			if err := s.enqueue(tg, Message{Event: EventAgentQuestion, Title: "等你回答"}); err == nil {
				t.Fatal("enqueue reported success after a failed write")
			}
		}
		s.mu.Lock()
		s.startWorkerLocked(tg.ID)
		s.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		if f.count() != 0 {
			t.Fatalf("disk failure sent %d requests", f.count())
		}
		h := s.History("", "", 0, time.Time{})
		if h.Total != o.OutboxPerTarget {
			t.Fatalf("failed writes exceeded the queue cap: %+v", h)
		}
		for _, r := range h.Records {
			if r.Attempts != 0 || r.Status != outboxPending {
				t.Fatalf("failed persistence consumed an attempt: %+v", r)
			}
		}
		recoverDisk()
		waitOutbox(t, s, o.OutboxPerTarget, outboxSent)
		if f.count() != o.OutboxPerTarget {
			t.Fatalf("recovery sent %d requests", f.count())
		}
	})
	t.Run("attempt must persist before HTTP", func(t *testing.T) {
		f := newFake(t)
		s, o, tg := outboxWriteService(t, f)
		s.enqueue(tg, Message{Event: EventAgentQuestion, Title: "等你回答"})
		r := s.History("", "", 0, time.Time{}).Records[0]
		recoverDisk := blockOutboxWrites(t, o.OutboxFile)
		if err := s.deliverRecord(tg.ID, r.ID); err == nil {
			t.Fatal("unpersisted attempt reported success")
		}
		if f.count() != 0 {
			t.Fatalf("unpersisted attempt sent %d requests", f.count())
		}
		if got := s.History("", "", 0, time.Time{}).Records[0]; got.Attempts != 0 || got.Status != outboxPending {
			t.Fatalf("failed attempt changed delivery state: %+v", got)
		}
		recoverDisk()
		s.deliverRecord(tg.ID, r.ID)
		got := waitOutbox(t, s, 1, outboxSent)[0]
		if f.count() != 1 || got.EventID != r.EventID || got.Attempts != 1 {
			t.Fatalf("recovery: calls=%d record=%+v", f.count(), got)
		}
	})
	t.Run("manual retry returns the write failure and keeps the old state", func(t *testing.T) {
		f := newFake(t)
		s, o, tg := outboxWriteService(t, f)
		s.enqueue(tg, Message{Event: EventAgentQuestion, Title: "等你回答"})
		s.outboxMu.Lock()
		r := s.outbox.Records[0]
		r.Status, r.Error = outboxFailed, "HTTP 500"
		before := *r
		s.persistOutboxLocked()
		s.outboxMu.Unlock()
		recoverDisk := blockOutboxWrites(t, o.OutboxFile)
		if got, err := s.Retry(before.ID); err == nil || got.ID != "" {
			t.Fatalf("retry reported success after a failed write: %+v %v", got, err)
		}
		if got := s.History("", "", 0, time.Time{}).Records[0]; got != before {
			t.Fatalf("failed retry changed the record: %+v, want %+v", got, before)
		}
		s.deliverRecord(tg.ID, before.ID)
		if f.count() != 0 {
			t.Fatalf("failed manual retry sent %d requests", f.count())
		}
		recoverDisk()
		if _, err := s.Retry(before.ID); err != nil {
			t.Fatal(err)
		}
		s.deliverRecord(tg.ID, before.ID)
		if got := waitOutbox(t, s, 1, outboxSent)[0]; got.EventID != before.EventID {
			t.Fatalf("manual retry changed eventID: %+v", got)
		}
	})
	t.Run("failed deletion must persist before restoring or reusing the target", func(t *testing.T) {
		f := newFake(t)
		s, o, tg := outboxWriteService(t, f)
		if err := s.enqueue(tg, Message{Event: EventAgentQuestion, Title: "旧目标的问题"}); err != nil {
			t.Fatal(err)
		}
		recoverDisk := blockOutboxWrites(t, o.OutboxFile)
		if _, err := s.SetTargets(nil, nil); err == nil {
			t.Fatal("deleting undurable records reported success")
		}
		if _, err := s.RestoreTarget(tg.ID); err == nil {
			t.Fatal("restoring a target before its old records were durably removed reported success")
		}
		req := target(f.url, KindJSON, EventAgentQuestion)
		req.ID, req.Name = tg.ID, "新的目标"
		if _, err := s.SetTargets(nil, []TargetRequest{req}); err == nil {
			t.Fatal("reusing an ID before its old records were durably removed reported success")
		}
		recoverDisk()
		if _, err := s.SetTargets(nil, []TargetRequest{req}); err != nil {
			t.Fatal(err)
		}
		s.Close()
		restarted, err := New(o)
		if err != nil {
			t.Fatal(err)
		}
		defer restarted.Close()
		time.Sleep(30 * time.Millisecond)
		if h := restarted.History("", "", 0, time.Time{}); h.Total != 0 || f.count() != 0 {
			t.Fatalf("new target replayed a deleted delivery: %+v, requests=%d", h, f.count())
		}
	})
}

func TestOutboxSentWritebackFailure(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(map[bool]string{false: "disk recovers", true: "restart before writeback"}[crash], func(t *testing.T) {
			ids := make(chan string, 4)
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			t.Cleanup(unblock)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var p jsonPayload
				_ = json.NewDecoder(r.Body).Decode(&p)
				ids <- p.EventID
				<-release
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(srv.Close)
			// Cleanup must release a blocked handler before the server closes.
			t.Cleanup(unblock)
			f := &fakeEndpoint{url: srv.URL, client: srv.Client()}
			s, o, tg := outboxWriteService(t, f)
			if err := s.enqueue(tg, Message{Event: EventAgentQuestion, Title: "等你回答"}); err != nil {
				t.Fatal(err)
			}
			before := s.History("", "", 0, time.Time{}).Records[0]
			done := make(chan error, 1)
			go func() { done <- s.deliverRecord(tg.ID, before.ID) }()
			select {
			case id := <-ids:
				if id != before.EventID {
					t.Fatalf("receiver saw %s, want %s", id, before.EventID)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("HTTP attempt did not start")
			}
			recoverDisk := blockOutboxWrites(t, o.OutboxFile)
			unblock()
			if err := <-done; err == nil {
				t.Fatal("sent-result write failure was swallowed")
			}
			if got := s.History("", "", 0, time.Time{}).Records[0]; got.Status != outboxSent {
				t.Fatalf("accepted HTTP result must remain sent in memory: %+v", got)
			}
			recoverDisk()
			if !crash {
				if id, _, _ := s.nextDelivery(tg.ID); id != "" {
					t.Fatalf("recovery should flush sent status without another send: %s", id)
				}
			}
			s.Close()
			restarted, err := New(o)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			r := waitOutbox(t, restarted, 1, outboxSent)[0]
			if r.EventID != before.EventID || r.ID != before.ID || r.Attempts != 1+map[bool]int{false: 0, true: 1}[crash] {
				t.Fatalf("at-least-once record identity changed: %+v", r)
			}
			if crash {
				select {
				case id := <-ids:
					if id != before.EventID {
						t.Fatalf("replayed HTTP changed eventID to %s", id)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("durable pending record did not resume after restart")
				}
			}
			select {
			case id := <-ids:
				t.Fatalf("unexpected extra HTTP delivery %s", id)
			case <-time.After(30 * time.Millisecond):
			}
		})
	}
}

func TestOutboxTextRewriteReloadsBeforeNextSave(t *testing.T) {
	f := newFake(t)
	s, o, tg := outboxWriteService(t, f)
	const privateText = "PRIVATE_MESSAGE_BODY"
	if err := s.enqueue(tg, Message{Event: EventAgentQuestion, Title: privateText, Body: privateText}); err != nil {
		t.Fatal(err)
	}
	if outboxKind.Text != statefile.UserText || outboxKind.Cache {
		t.Fatal("delivery records are user message state")
	}
	err := outboxKind.WithTextLock(o.OutboxFile, func() error {
		raw, err := os.ReadFile(o.OutboxFile)
		if err != nil {
			return err
		}
		rewritten, changed := statefile.RedactStrings(raw, func(s string) string {
			return strings.ReplaceAll(s, privateText, "已清理")
		})
		if !changed {
			t.Error("message body was not found by the common text rewrite")
		}
		return outboxKind.WriteRaw(o.OutboxFile, rewritten)
	})
	if err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()
	if r := s.History("", "", 0, time.Time{}).Records[0]; r.Payload.Title != "已清理" || r.Payload.Body != "已清理" {
		t.Fatalf("in-memory history kept old text: %+v", r)
	}
	if err := s.enqueue(tg, Message{Event: EventAgentQuestion, Title: "新的问题"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(o.OutboxFile)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(privateText)) {
		t.Fatal("next save restored text removed by the common purge")
	}
}

func copySnapshotFixture(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOutboxBackupRestoreAcrossInstallations(t *testing.T) {
	f := newFake(t)
	makeHost := func() (statefile.Dirs, Options, *Service) {
		dir := t.TempDir()
		d := statefile.Dirs{Config: filepath.Join(dir, "config"), State: filepath.Join(dir, "state")}
		o := outboxOptions(d.Config, f.client)
		o.OutboxFile = filepath.Join(d.State, "notify-outbox.json")
		s, err := New(o)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return d, o, s
	}
	da, _, a := makeHost()
	if _, err := a.SetTargets(nil, []TargetRequest{target(f.url, KindJSON, EventAgentQuestion)}); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	tg := a.cfg.Targets[0]
	done := a.stopWorkerLocked(tg.ID)
	a.mu.Unlock()
	if done != nil {
		<-done
	}
	a.enqueue(tg, Message{Event: EventAgentQuestion, Title: "主机 A 的问题"})
	old := a.History("", "", 0, time.Time{})
	a.Close()
	snap, err := statefile.TakeSnapshot(da, statefile.ReasonManual, "fixture-a", false)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, file := range snap.Files {
		kinds = append(kinds, file.Kind)
		if file.Rel == "token" {
			t.Fatal("installation credential was backed up")
		}
	}
	if !strings.Contains(strings.Join(kinds, ","), "notify-outbox") {
		t.Fatalf("user delivery history must stay in the snapshot: %v", kinds)
	}
	db, ob, b := makeHost()
	hostB := b.History("", "", 0, time.Time{}).HostID
	b.Close()
	copySnapshotFixture(t, snap.Dir, filepath.Join(db.BackupRoot(), snap.ID))
	if _, err := statefile.Restore(db, "notify", time.Time{}, "fixture-b"); err != nil {
		t.Fatal(err)
	}
	b, err = New(ob)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	time.Sleep(75 * time.Millisecond)
	if f.count() != 0 {
		t.Fatalf("B replayed %d of A's notifications", f.count())
	}
	if h := b.History("", "", 0, time.Time{}); h.HostID != hostB || h.HostID == old.HostID || h.Total != 0 {
		t.Fatalf("foreign history became B's: %+v, A=%+v B=%s", h, old, hostB)
	}
	b.dispatch(Message{Event: EventAgentQuestion, Title: "主机 B 的问题"})
	r := waitOutbox(t, b, 1, outboxSent)[0]
	if !strings.HasPrefix(r.EventID, hostB+"/") || r.EventID == old.Records[0].EventID || f.count() != 1 {
		t.Fatalf("B's new notification: %+v calls=%d", r, f.count())
	}
}

func outboxOptions(dir string, client *http.Client) Options {
	return Options{
		ConfigFile:  filepath.Join(dir, "notify.json"),
		OutboxFile:  filepath.Join(dir, "notify-outbox.json"),
		Client:      client,
		RetryDelays: []time.Duration{time.Hour},
		OutboxPoll:  2 * time.Millisecond,
		OutboxTTL:   24 * time.Hour,
		AgentInfo: func(run string) (AgentInfo, bool) {
			return AgentInfo{WS: "ws1", WSName: "演示工作区", Run: run, Title: "完成登录页", Terminal: "term-" + run, Question: "要继续吗？"}, true
		},
		External: nil,
	}
}

type agentNoticeTransport func(*http.Request) (*http.Response, error)

func (f agentNoticeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAgentWaitingHistoryDoesNotNotifyAfterRestart(t *testing.T) {
	var deliveries atomic.Int32
	client := &http.Client{Transport: agentNoticeTransport(func(*http.Request) (*http.Response, error) {
		deliveries.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}
	first := newHarness(t, func(o *Options) { o.Client = client })
	first.targets(t, "", target("http://127.0.0.1/hook", KindJSON, EventAgentQuestion))
	q1 := first.now()
	first.s.HandleAgentState("ws", "agent-a", "waiting", q1)
	original := waitOutbox(t, first.s, 1, outboxSent)[0]
	first.s.Close()

	first.advance(time.Minute)
	restarted, err := New(first.s.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	for _, tc := range []struct {
		run string
		at  time.Time
	}{
		{"agent-a", q1}, // already delivered before shutdown
		{"agent-b", restarted.started.Add(-time.Second)}, // started during the outage
	} {
		restarted.HandleAgentState("ws", tc.run, "working", tc.at.Add(-time.Second))
		restarted.HandleAgentState("ws", tc.run, "waiting", tc.at)
	}
	if got := restarted.History("", "", 0, time.Time{}); got.Total != 1 || got.Records[0].EventID != original.EventID {
		t.Fatalf("historical waits created %d new outbox records, want 0", got.Total-1)
	}

	first.advance(time.Second)
	activeAt := first.now()
	for _, run := range []string{"agent-a", "agent-b"} {
		restarted.HandleAgentState("ws", run, "working", restarted.started)
		restarted.HandleAgentState("ws", run, "waiting", activeAt)
		restarted.HandleAgentState("ws", run, "waiting", activeAt)
	}
	records := waitOutbox(t, restarted, 3, outboxSent)
	counts := map[string]int{}
	for _, r := range records {
		counts[r.Payload.Run]++
	}
	if counts["agent-a"] != 2 || counts["agent-b"] != 1 || deliveries.Load() != 3 {
		t.Fatalf("fresh waits did not deliver once per agent: records=%v deliveries=%d", counts, deliveries.Load())
	}
	// A late startup observation cannot rearm a duplicate after the time
	// window. A real transition with current evidence still rearms it.
	first.advance(restarted.opts.DedupWindow + time.Second)
	restarted.HandleAgentState("ws", "agent-a", "working", q1)
	restarted.HandleAgentState("ws", "agent-a", "waiting", activeAt)
	// Observing a live timestamp in the baseline state also ends startup.
	restarted.HandleAgentState("ws", "agent-c", "waiting", q1)
	restarted.HandleAgentState("ws", "agent-c", "waiting", activeAt)
	restarted.HandleAgentState("ws", "agent-c", "working", q1)
	restarted.HandleAgentState("ws", "agent-c", "waiting", activeAt)
	if got := restarted.History("", "", 0, time.Time{}); got.Total != 3 {
		t.Fatalf("late startup snapshot created %d new outbox records, want 0", got.Total-3)
	}
	restarted.HandleAgentState("ws", "agent-a", "working", first.now())
	restarted.HandleAgentState("ws", "agent-a", "waiting", first.now())
	waitOutbox(t, restarted, 4, outboxSent)
	if got := deliveries.Load(); got != 4 {
		t.Fatalf("webhook received %d deliveries, want 4", got)
	}
}

// TestOutboxPersistsBeforeSending is the core durability contract: the
// decision reaches disk before the first HTTP attempt.
func TestOutboxPersistsBeforeSending(t *testing.T) {
	dir := t.TempDir()
	srv, client, started, unblock := blockingEndpoint(t)
	o := outboxOptions(dir, client)
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	yes := true
	if _, err := s.SetTargets(nil, []TargetRequest{{ID: "t1", Name: "群", Kind: KindJSON, URL: srv.URL,
		Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes}}); err != nil {
		t.Fatal(err)
	}
	s.HandleAgentState("ws1", "run1", "working", time.Now())
	s.HandleAgentState("ws1", "run1", "waiting", time.Now())
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("没有开始发送")
	}
	raw, err := os.ReadFile(o.OutboxFile)
	if err != nil {
		t.Fatal(err)
	}
	var f outboxFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Records) != 1 {
		t.Fatalf("records before the response: %s", raw)
	}
	r := f.Records[0]
	if r.Status != outboxPending || r.Attempts != 1 {
		t.Fatalf("record before the response: %+v", r)
	}
	if r.EventID == "" || r.Payload.Event != EventAgentQuestion || !strings.Contains(r.Payload.Title, "等你回答") {
		t.Fatalf("payload not durable: %+v", r)
	}
	unblock()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h := s.History("", outboxSent, 0, time.Time{}); len(h.Records) == 1 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("record never became sent: %+v", s.History("", "", 0, time.Time{}))
}

// A restart resumes the pending records it had already decided and never
// re-decides what it already delivered.
func TestOutboxResumesPendingAfterRestart(t *testing.T) {
	dir := t.TempDir()
	dead := newFake(t)
	dead.set(http.StatusInternalServerError, 0, 1000)
	o := outboxOptions(dir, dead.client)
	o.RetryDelays = []time.Duration{20 * time.Millisecond}
	a, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := a.SetTargets(nil, []TargetRequest{{ID: "t1", Name: "群", Kind: KindJSON, URL: dead.url,
		Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes}}); err != nil {
		t.Fatal(err)
	}
	a.HandleAgentState("ws1", "run1", "working", time.Now())
	a.HandleAgentState("ws1", "run1", "waiting", time.Now())
	deadline := time.Now().Add(2 * time.Second)
	var before OutboxRecord
	for time.Now().Before(deadline) {
		h := a.History("", "", 0, time.Time{})
		if len(h.Records) == 1 && h.Records[0].Attempts >= 1 {
			before = h.Records[0]
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if before.EventID == "" {
		t.Fatal("no pending record before the restart")
	}
	a.Close()

	live := newFake(t)
	o2 := outboxOptions(dir, live.client)
	o2.RetryDelays = []time.Duration{20 * time.Millisecond}
	b, err := New(o2)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	yes = true
	if _, err := b.SetTargets(nil, []TargetRequest{{ID: "t1", Name: "群", Kind: KindJSON, URL: live.url,
		Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes}}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h := b.History("", "", 0, time.Time{})
		if len(h.Records) == 1 && h.Records[0].Status == outboxSent {
			r := h.Records[0]
			if r.EventID != before.EventID || r.ID != before.ID || r.Attempts <= before.Attempts {
				t.Fatalf("resumed record %+v, before %+v", r, before)
			}
			if got := live.count(); got != 1 {
				t.Fatalf("requests after restart = %d, want 1", got)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("pending record was not resumed: %+v", b.History("", "", 0, time.Time{}))
}

// Records that expired while no daemon was running are history, never a
// burst of old messages at boot; a delivered record is not sent again.
func TestOutboxBootDoesNotReplayOldRecords(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "notify.json")
	outPath := filepath.Join(dir, "notify-outbox.json")
	installationKey := strings.Repeat("b", 64)
	hostID := eventIdentity("notify-outbox-installation", installationKey)
	now := time.Now().UTC()
	if err := writeConfig(cfgPath, config{Version: configVersion, Targets: []Target{{
		ID: "t1", Name: "群", Kind: KindJSON, URL: "http://127.0.0.1:1/hook",
		Events: []string{EventAgentQuestion}, Enabled: true,
	}}}); err != nil {
		t.Fatal(err)
	}
	records := []*OutboxRecord{
		{ID: "t1-1", EventID: hostID + "/1-a", Target: "t1", TargetName: "群", Status: outboxPending,
			Created: now.Add(-2 * time.Hour), Expires: now.Add(-time.Hour), NextAttempt: now.Add(-2 * time.Hour),
			Payload: OutboxPayload{Event: EventAgentQuestion, Title: "旧消息", WS: "ws1", Run: "old"}},
		{ID: "t1-2", EventID: hostID + "/2-b", Target: "t1", TargetName: "群", Status: outboxSent,
			Created: now.Add(-time.Hour), Expires: now.Add(23 * time.Hour), StatusAt: now.Add(-time.Hour),
			Payload: OutboxPayload{Event: EventAgentQuestion, Title: "已送达", WS: "ws1", Run: "done"}},
	}
	if err := outboxKind.Write(outPath, outboxFile{Version: outboxVersion, HostID: hostID, Seq: 2, Records: records, Targets: map[string]outboxTarget{}}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	defer srv.Close()
	o := outboxOptions(dir, srv.Client())
	o.InstallationKey = installationKey
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	time.Sleep(150 * time.Millisecond)
	if calls != 0 {
		t.Fatalf("boot replayed %d old records", calls)
	}
	h := s.History("", "", 0, time.Time{})
	if len(h.Records) != 2 {
		t.Fatalf("history: %+v", h)
	}
	byID := map[string]OutboxRecord{}
	for _, r := range h.Records {
		byID[r.ID] = r
	}
	if byID["t1-1"].Status != outboxExpired || byID["t1-1"].Error == "" {
		t.Fatalf("expired record: %+v", byID["t1-1"])
	}
	if byID["t1-2"].Status != outboxSent || byID["t1-2"].Attempts != 0 {
		t.Fatalf("sent record changed: %+v", byID["t1-2"])
	}
}

// Both caps bound the file and the history; the newest records survive.
func TestOutboxIsBoundedPerTargetAndTotally(t *testing.T) {
	f := newFake(t)
	f.set(http.StatusInternalServerError, 0, 100000)
	dir := t.TempDir()
	o := outboxOptions(dir, f.client)
	o.OutboxPerTarget, o.OutboxTotal = 3, 5
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	yes := true
	if _, err := s.SetTargets(nil, []TargetRequest{{ID: "t1", Name: "群", Kind: KindJSON, URL: f.url,
		Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		run := "run-" + string(rune('0'+i))
		s.HandleAgentState("ws1", run, "working", time.Now())
		s.HandleAgentState("ws1", run, "waiting", time.Now())
	}
	h := s.History("", "", 0, time.Time{})
	if h.Total != 3 || len(h.Records) != 3 {
		t.Fatalf("per-target cap: total=%d records=%d", h.Total, len(h.Records))
	}
	raw, err := os.ReadFile(o.OutboxFile)
	if err != nil {
		t.Fatal(err)
	}
	var doc outboxFile
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Records) != 3 {
		t.Fatalf("file records: %d %v", len(doc.Records), err)
	}
	// A second target doubles the pressure; the total cap keeps the newest.
	if _, err := s.SetTargets(nil, []TargetRequest{
		{ID: "t1", Name: "群", Kind: KindJSON, URL: f.url, Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes},
		{ID: "t2", Name: "另一个群", Kind: KindJSON, URL: f.url, Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes},
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		run := "two-" + string(rune('0'+i))
		s.HandleAgentState("ws1", run, "working", time.Now())
		s.HandleAgentState("ws1", run, "waiting", time.Now())
	}
	h = s.History("", "", 0, time.Time{})
	if h.Total > 5 || len(h.Records) > 5 {
		t.Fatalf("total cap: total=%d records=%d", h.Total, len(h.Records))
	}
}

// eventID is stable across attempts and the generic webhook carries it; two
// hosts namespace the same event differently, and no target address or
// secret is ever stored with the record.
func TestOutboxEventIDIsStableHostScopedAndSecretFree(t *testing.T) {
	dirA, dirB := t.TempDir(), t.TempDir()
	f := newFake(t)
	f.set(http.StatusInternalServerError, 0, 100000)
	o := outboxOptions(dirA, f.client)
	secret := "SIGNING-SECRET"
	yes := true
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.SetTargets(nil, []TargetRequest{{ID: "t1", Name: "群", Kind: KindLark, URL: f.url + "/hook?token=HOOKTOKEN",
		Secret: &secret, Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes}}); err != nil {
		t.Fatal(err)
	}
	// Same event on another host.
	o2 := outboxOptions(dirB, f.client)
	other, err := New(o2)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.SetTargets(nil, []TargetRequest{{ID: "t1", Name: "群", Kind: KindLark, URL: f.url + "/hook?token=HOOKTOKEN",
		Secret: &secret, Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes}}); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	s.HandleAgentState("ws1", "run1", "working", at)
	s.HandleAgentState("ws1", "run1", "waiting", at)
	other.HandleAgentState("ws1", "run1", "working", at)
	other.HandleAgentState("ws1", "run1", "waiting", at)
	ha := s.History("", "", 0, time.Time{})
	hb := other.History("", "", 0, time.Time{})
	if len(ha.Records) != 1 || len(hb.Records) != 1 {
		t.Fatalf("records: %+v / %+v", ha, hb)
	}
	ra, rb := ha.Records[0], hb.Records[0]
	if ra.EventID == "" || rb.EventID == "" || ra.EventID == rb.EventID {
		t.Fatalf("eventID not host-scoped: %q / %q", ra.EventID, rb.EventID)
	}
	if !strings.HasPrefix(ra.EventID, ha.HostID+"/") || !strings.HasPrefix(rb.EventID, hb.HostID+"/") {
		t.Fatalf("eventID not namespaced: %q (%s) / %q (%s)", ra.EventID, ha.HostID, rb.EventID, hb.HostID)
	}
	// A later attempt keeps both ids.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h := s.History("", "", 0, time.Time{})
		if h.Records[0].Attempts >= 2 {
			if h.Records[0].EventID != ra.EventID || h.Records[0].ID != ra.ID {
				t.Fatalf("retry changed the identity: %+v", h.Records[0])
			}
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	raw, err := os.ReadFile(o.OutboxFile)
	if err != nil {
		t.Fatal(err)
	}
	// The masked error keeps only scheme://host/… (the same redaction the
	// logs use); the path, query, token and signing secret never reach disk.
	for _, forbidden := range []string{"HOOKTOKEN", secret, f.url + "/hook", "token="} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Fatalf("outbox stores target address or secret (%q): %s", forbidden, raw)
		}
	}
	// The generic webhook payload carries the same identifier. A Feishu
	// target has no such field (documented duplicate risk).
	payloads := make(chan captured, 4)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		payloads <- captured{raw: m}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	o3 := outboxOptions(t.TempDir(), srv.Client())
	third, err := New(o3)
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	if _, err := third.SetTargets(nil, []TargetRequest{{ID: "j", Name: "webhook", Kind: KindJSON, URL: srv.URL,
		Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes}}); err != nil {
		t.Fatal(err)
	}
	at = time.Now()
	third.HandleAgentState("ws1", "run9", "working", at)
	third.HandleAgentState("ws1", "run9", "waiting", at)
	select {
	case c := <-payloads:
		want := third.History("", "", 0, time.Time{}).Records[0].EventID
		if c.raw["eventID"] != want {
			t.Fatalf("payload eventID = %v, want %s", c.raw["eventID"], want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no webhook")
	}
}

// Manual retry requeues a failed record; an unknown id is 404 and a delivered
// one is 409 (mapped by the HTTP handler).
func TestOutboxManualRetry(t *testing.T) {
	f := newFake(t)
	f.set(http.StatusInternalServerError, 0, 1000)
	h := fakeHarness(t, f, func(o *Options) {
		o.OutboxTTL = time.Hour
		o.RetryDelays = []time.Duration{time.Hour}
	})
	s := h.s
	yes := true
	if _, err := s.SetTargets(nil, []TargetRequest{{ID: "t1", Name: "群", Kind: KindJSON, URL: f.url,
		Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes}}); err != nil {
		t.Fatal(err)
	}
	s.HandleAgentState("ws1", "run1", "working", h.now())
	s.HandleAgentState("ws1", "run1", "waiting", h.now())
	// Advance the existing fake clock only after an HTTP failure completed.
	// A 20 ms wall-clock TTL can expire during the required durable write.
	failedOnce := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h := s.History("", "", 0, time.Time{})
		if len(h.Records) == 1 && h.Records[0].Attempts == 1 && h.Records[0].Error != "" {
			failedOnce = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !failedOnce {
		t.Fatalf("no HTTP failure before expiry: %+v", s.History("", "", 0, time.Time{}))
	}
	h.advance(2 * time.Hour)
	rec := waitOutbox(t, s, 1, outboxFailed)[0]
	f.set(0, 0, 0) // the channel recovers; the manual retry is what sends again
	if _, err := s.Retry(rec.ID); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h := s.History("", outboxSent, 0, time.Time{})
		if len(h.Records) == 1 {
			if h.Records[0].EventID != rec.EventID {
				t.Fatalf("retry changed the identity: %+v", h.Records[0])
			}
			if _, err := s.Retry(rec.ID); err != errHistorySent {
				t.Fatalf("retry of a sent record: %v", err)
			}
			if _, err := s.Retry("nope"); err != errHistoryNotFound {
				t.Fatalf("unknown record: %v", err)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("manual retry did not deliver: %+v", s.History("", "", 0, time.Time{}))
}

// A removed target loses its pending records; a later target that reuses the
// id never receives them.
func TestOutboxDoesNotReplayToAReusedTargetID(t *testing.T) {
	dir := t.TempDir()
	f := newFake(t)
	f.set(http.StatusInternalServerError, 0, 100000)
	o := outboxOptions(dir, f.client)
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	yes := true
	if _, err := s.SetTargets(nil, []TargetRequest{{ID: "same", Name: "旧目标", Kind: KindJSON, URL: f.url,
		Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes}}); err != nil {
		t.Fatal(err)
	}
	s.HandleAgentState("ws1", "run1", "working", time.Now())
	s.HandleAgentState("ws1", "run1", "waiting", time.Now())
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(s.History("", "", 0, time.Time{}).Records) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := s.SetTargets(nil, []TargetRequest{}); err != nil {
		t.Fatal(err)
	}
	if h := s.History("", "", 0, time.Time{}); h.Total != 0 {
		t.Fatalf("removed target kept records: %+v", h)
	}
	good := newFake(t)
	if _, err := s.SetTargets(nil, []TargetRequest{{ID: "same", Name: "新目标", Kind: KindJSON, URL: good.url,
		Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if got := good.count(); got != 0 {
		t.Fatalf("an old message was replayed to the new target: %d requests", got)
	}
}

// The host id is persisted with the records, so the same event keeps its
// eventID after a restart (the receiver can still deduplicate a repeat).
func TestOutboxHostIDPersists(t *testing.T) {
	dir := t.TempDir()
	f := newFake(t)
	o := outboxOptions(dir, f.client)
	a, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := a.SetTargets(nil, []TargetRequest{{ID: "t1", Name: "群", Kind: KindJSON, URL: f.url,
		Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: ptr(false), Enabled: &yes}}); err != nil {
		t.Fatal(err)
	}
	a.HandleAgentState("ws1", "run1", "working", time.Now())
	a.HandleAgentState("ws1", "run1", "waiting", time.Now())
	hostA := a.History("", "", 0, time.Time{}).HostID
	a.Close()
	b, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if hostB := b.History("", "", 0, time.Time{}).HostID; hostB != hostA || hostA == "" {
		t.Fatalf("host id changed: %q → %q", hostA, hostB)
	}
}

func TestOutboxIdleWorkerParksWithoutPolling(t *testing.T) {
	f := newFake(t)
	var nowCalls atomic.Int64
	base := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	o := outboxOptions(t.TempDir(), f.client)
	o.OutboxPoll = 2 * time.Millisecond
	o.Now = func() time.Time {
		nowCalls.Add(1)
		return base
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	yes, no := true, false
	if _, err := s.SetTargets(nil, []TargetRequest{
		{ID: "t-on", Name: "启用", Kind: KindJSON, URL: f.url, Events: []string{EventAgentQuestion}, OnlyWhenAway: &no, Enabled: &yes},
		{ID: "t-off", Name: "停用", Kind: KindJSON, URL: f.url, Events: []string{EventAgentQuestion}, OnlyWhenAway: &no, Enabled: &no},
	}); err != nil {
		t.Fatal(err)
	}
	// Let both workers run their initial nextDelivery and park.
	time.Sleep(25 * time.Millisecond)
	nowCalls.Store(0)
	time.Sleep(40 * time.Millisecond)
	if got := nowCalls.Load(); got != 0 {
		t.Fatalf("idle workers polled %d times in 40ms (OutboxPoll=%v)", got, o.OutboxPoll)
	}
	// Verify nextDelivery contract directly for idle, disabled, and missing targets.
	if rec, wait, active := s.nextDelivery("t-on"); rec != "" || wait != 0 || !active {
		t.Fatalf("idle enabled nextDelivery = (%q, %v, %v), want (\"\", 0, true)", rec, wait, active)
	}
	if rec, wait, active := s.nextDelivery("t-off"); rec != "" || wait != 0 || active {
		t.Fatalf("idle disabled nextDelivery = (%q, %v, %v), want (\"\", 0, false)", rec, wait, active)
	}
	if rec, wait, active := s.nextDelivery("missing"); rec != "" || wait != 0 || active {
		t.Fatalf("missing nextDelivery = (%q, %v, %v), want (\"\", 0, false)", rec, wait, active)
	}
	// Dispatch wakes the parked enabled worker immediately, delivers, and re-parks.
	if err := s.dispatch(Message{Event: EventAgentQuestion, Title: "唤醒测试", WS: "ws1", Run: "r1"}); err != nil {
		t.Fatal(err)
	}
	waitOutbox(t, s, 1, outboxSent)
	time.Sleep(25 * time.Millisecond)
	nowCalls.Store(0)
	time.Sleep(40 * time.Millisecond)
	if got := nowCalls.Load(); got != 0 {
		t.Fatalf("worker did not re-park after delivery: %d polls", got)
	}
	// A disabled target with an unexpired pending record still polls at OutboxPoll so expiry runs.
	s.outboxMu.Lock()
	s.outbox.Records = append(s.outbox.Records, &OutboxRecord{
		ID: "t-off-99", EventID: s.outbox.HostID + "/99-x", Target: "t-off", Status: outboxPending,
		Created: base, Expires: base.Add(time.Hour), NextAttempt: base,
		Payload: OutboxPayload{Event: EventAgentQuestion, Title: "待过期"},
	})
	s.outboxMu.Unlock()
	if rec, wait, active := s.nextDelivery("t-off"); rec != "" || wait != o.OutboxPoll || active {
		t.Fatalf("disabled target with pending record = (%q, %v, %v), want (\"\", %v, false)", rec, wait, active, o.OutboxPoll)
	}
}

func TestOutboxParkedWorkerWakesOnDirtyPersistRecovery(t *testing.T) {
	f := newFake(t)
	o := outboxOptions(t.TempDir(), f.client)
	o.OutboxPoll = 2 * time.Millisecond
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.SetTargets(nil, []TargetRequest{target(f.url, KindJSON, EventAgentQuestion)}); err != nil {
		t.Fatal(err)
	}
	tgID := s.view().Targets[0].ID
	// Allow worker to park completely.
	time.Sleep(25 * time.Millisecond)
	recoverDisk := blockOutboxWrites(t, o.OutboxFile)
	if _, err := s.Test(tgID); err == nil {
		t.Fatal("Test succeeded while outbox writes were blocked")
	}
	s.outboxMu.Lock()
	dirty := s.outboxDirty
	s.outboxMu.Unlock()
	if !dirty {
		t.Fatal("expected outboxDirty=true after failed persist")
	}
	recoverDisk()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.outboxMu.Lock()
		d := s.outboxDirty
		s.outboxMu.Unlock()
		if !d {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("parked worker never woke to flush outboxDirty after disk recovery")
}

func TestOutboxBatchedDispatchIsolatesPushAndWebhookAndCompactJSON(t *testing.T) {
	f := newFake(t)
	s, o, tg := outboxWriteService(t, f)
	// Add a push target directly under s.mu without starting its worker so we can inspect queued records.
	s.mu.Lock()
	pushT := Target{
		ID: "apns-reg1", Name: "Argo iOS", Kind: KindAPNS,
		Events: []string{EventAgentQuestion}, Enabled: true,
		Push: &PushDevice{DeviceID: "dev1", HostID: "11111111-1111-1111-1111-111111111111", RegistrationID: "reg1", Token: strings.Repeat("a", 64), Environment: "sandbox", Topic: "dev.argo"},
	}
	// Put push target BEFORE webhook target to prove push payload fields never mutate m for later targets.
	s.cfg.Targets = []Target{pushT, tg}
	s.mu.Unlock()

	msg := Message{
		Event: EventAgentQuestion, Title: "定制标题", Short: "短标题", Body: "详细正文",
		URL: "https://argo.example/?ws=ws1", WS: "ws1", Run: "run1",
	}
	if err := s.dispatch(msg); err != nil {
		t.Fatal(err)
	}
	h := s.History("", outboxPending, 10, time.Time{})
	if len(h.Records) != 2 {
		t.Fatalf("want 2 batched records, got %+v", h.Records)
	}
	byTarget := map[string]OutboxRecord{}
	for _, r := range h.Records {
		byTarget[r.Target] = r
	}
	pr := byTarget[pushT.ID]
	if pr.Payload.Title != "Argo" || pr.Payload.Short != pushBody(EventAgentQuestion) || pr.Payload.Body != "" || pr.Payload.URL != "" {
		t.Fatalf("push payload wrong: %+v", pr.Payload)
	}
	wr := byTarget[tg.ID]
	if wr.Payload.Title != msg.Title || wr.Payload.Short != msg.Short || wr.Payload.Body != msg.Body || wr.Payload.URL != msg.URL {
		t.Fatalf("webhook payload mutated by push target: %+v", wr.Payload)
	}
	raw, err := os.ReadFile(o.OutboxFile)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("\n  ")) {
		t.Fatalf("expected compact JSON in outbox file, got indented:\n%s", raw)
	}
}

func TestTrimOutboxFastPathAndCaps(t *testing.T) {
	base := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	mk := func(target string, seq int, offset time.Duration) *OutboxRecord {
		return &OutboxRecord{
			ID:      target + "-" + string(rune('0'+seq)),
			Target:  target,
			Created: base.Add(offset),
		}
	}
	// Nil records becomes non-nil empty slice.
	st := outboxFile{}
	trimOutbox(&st, 10, 50)
	if st.Records == nil || len(st.Records) != 0 {
		t.Fatalf("nil records: %#v", st.Records)
	}
	// Unsorted under caps gets sorted by Created then seq.
	st.Records = []*OutboxRecord{mk("a", 3, 2*time.Second), mk("a", 1, 0), mk("a", 2, 0)}
	trimOutbox(&st, 10, 50)
	if st.Records[0].ID != "a-1" || st.Records[1].ID != "a-2" || st.Records[2].ID != "a-3" {
		t.Fatalf("unsorted order: %+v", st.Records)
	}
	// Per-target and total caps applied together.
	st.Records = []*OutboxRecord{
		mk("a", 1, 1*time.Second),
		mk("a", 2, 2*time.Second),
		mk("a", 3, 3*time.Second),
		mk("b", 4, 4*time.Second),
		mk("b", 5, 5*time.Second),
		mk("b", 6, 6*time.Second),
	}
	trimOutbox(&st, 2, 3)
	if len(st.Records) != 3 || st.Records[0].ID != "a-3" || st.Records[1].ID != "b-5" || st.Records[2].ID != "b-6" {
		t.Fatalf("trimmed records = %v, want [a-3 b-5 b-6]", st.Records)
	}
}

func TestStatusAndHealthWarningsRaceWithTargetDeletionNoZombie(t *testing.T) {
	f := newFake(t)
	o := Options{
		ConfigFile: filepath.Join(t.TempDir(), "notify.json"),
		OutboxFile: filepath.Join(t.TempDir(), "outbox.json"),
		Client:     f.client,
		OutboxPoll: 5 * time.Millisecond,
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const targetID = "reused-target-id"
	req := target(f.url, KindJSON, EventAgentQuestion)
	req.ID = targetID
	if _, err := s.SetTargets(nil, []TargetRequest{req}); err != nil {
		t.Fatal(err)
	}

	// Race Status() and HealthWarnings() concurrently with target deletion.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = s.Status()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = s.HealthWarnings()
			}
		}
	}()
	for i := 0; i < 30; i++ {
		if _, err := s.SetTargets(nil, []TargetRequest{}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetTargets(nil, []TargetRequest{req}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetTargets(nil, []TargetRequest{}); err != nil {
		t.Fatal(err)
	}
	close(stop)
	wg.Wait()

	// After deletion, Status() and HealthWarnings() must not recreate a zombie runtime.
	_ = s.Status()
	_ = s.HealthWarnings()
	s.mu.RLock()
	_, zombie := s.runtime[targetID]
	s.mu.RUnlock()
	if zombie {
		t.Fatalf("zombie runtime entry recreated for deleted target %s", targetID)
	}

	// Even if a workerless entry existed, re-adding targetID via SetTargets must start a worker.
	s.mu.Lock()
	s.runtime[targetID] = &targetRuntime{}
	s.mu.Unlock()
	if _, err := s.SetTargets(nil, []TargetRequest{req}); err != nil {
		t.Fatal(err)
	}
	if err := s.dispatch(Message{Event: EventAgentQuestion, Title: "hello", Short: "hello"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if f.count() > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("notification stranded after re-adding target with same ID")
}

func TestStopAndRestartWorkerIsolatesInstances(t *testing.T) {
	srv, client, started, unblock := blockingEndpoint(t)
	o := outboxOptions(t.TempDir(), client)
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	yes, no := true, false
	if _, err := s.SetTargets(nil, []TargetRequest{{
		ID: "t1", Name: "群", Kind: KindJSON, URL: srv.URL,
		Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: &no, Enabled: &yes,
	}}); err != nil {
		t.Fatal(err)
	}

	if err := s.dispatch(Message{Event: EventAgentQuestion, Title: "msg1", WS: "ws1", Run: "run1"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first worker did not start delivery")
	}

	// Stop worker 1 while it is mid-request and immediately start worker 2 on
	// the same target ID before worker 1 exits.
	s.mu.Lock()
	rt := s.runtime["t1"]
	done1 := s.stopWorkerLocked("t1")
	s.startWorkerLocked("t1")
	done2 := rt.done
	s.mu.Unlock()
	if done1 == nil || done2 == nil || done1 == done2 {
		t.Fatalf("workers did not get distinct done channels: done1=%v done2=%v", done1, done2)
	}
	select {
	case <-done1:
		t.Fatal("worker 1 closed done while still in-flight")
	default:
	}

	unblock()
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("worker 1 did not exit after unblock")
	}
	select {
	case <-done2:
		t.Fatal("stopping worker 1 closed replacement worker 2's done channel")
	default:
	}

	waitOutbox(t, s, 1, outboxSent)
	// Replacement worker 2 must not duplicate msg1 and must deliver msg2.
	if err := s.dispatch(Message{Event: EventAgentQuestion, Title: "msg2", WS: "ws1", Run: "run2"}); err != nil {
		t.Fatal(err)
	}
	waitOutbox(t, s, 2, outboxSent)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("replacement worker 2 did not deliver msg2")
	}
	select {
	case <-started:
		t.Fatal("duplicate delivery observed across worker replacement")
	case <-time.After(25 * time.Millisecond):
	}

	// Stopping worker 2 and waiting on done2 guarantees it cannot deliver msg3
	// until a fresh worker is explicitly started.
	s.mu.Lock()
	stopped2 := s.stopWorkerLocked("t1")
	s.mu.Unlock()
	if stopped2 != done2 {
		t.Fatalf("stopWorkerLocked returned unexpected channel: got=%v want=%v", stopped2, done2)
	}
	select {
	case <-stopped2:
	case <-time.After(2 * time.Second):
		t.Fatal("worker 2 did not exit after stop")
	}
	if err := s.dispatch(Message{Event: EventAgentQuestion, Title: "msg3", WS: "ws1", Run: "run3"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
		t.Fatal("stopped worker delivered msg3")
	case <-time.After(25 * time.Millisecond):
	}
	s.mu.Lock()
	s.startWorkerLocked("t1")
	s.mu.Unlock()
	waitOutbox(t, s, 3, outboxSent)
}
