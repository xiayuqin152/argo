package notify

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/schedule"
	"loom/internal/statefile"
)

func ptr[T any](v T) *T { return &v }

type captured struct {
	raw  map[string]any
	body []byte
}

type fakeEndpoint struct {
	t       *testing.T
	url     string
	client  *http.Client
	mu      sync.Mutex
	reqs    []captured
	ch      chan captured
	status  int
	code    int
	failFor int // first N requests answer status
}

func newFake(t *testing.T) *fakeEndpoint {
	f := &fakeEndpoint{t: t, ch: make(chan captured, 128)}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 0, 1024)
		buf := bytes.NewBuffer(b)
		_, _ = buf.ReadFrom(r.Body)
		var m map[string]any
		_ = json.Unmarshal(buf.Bytes(), &m)
		c := captured{raw: m, body: buf.Bytes()}
		f.mu.Lock()
		f.reqs = append(f.reqs, c)
		n := len(f.reqs)
		status, code, failFor := f.status, f.code, f.failFor
		f.mu.Unlock()
		select {
		case f.ch <- c:
		default:
		}
		if failFor > 0 && n <= failFor {
			if status != 0 {
				w.WriteHeader(status)
			}
			if code != 0 {
				_, _ = w.Write([]byte(fmt.Sprintf(`{"code":%d,"msg":"boom"}`, code)))
			}
			return
		}
		if code != 0 {
			_, _ = w.Write([]byte(fmt.Sprintf(`{"code":%d,"msg":"boom"}`, code)))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	f.client = srv.Client()
	return f
}

func (f *fakeEndpoint) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func (f *fakeEndpoint) set(status, code, failFor int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.code, f.failFor = status, code, failFor
}

type harness struct {
	s     *Service
	cfg   string
	mu    sync.Mutex
	clock time.Time
	logs  bytes.Buffer
}

func fakeHarness(t *testing.T, f *fakeEndpoint, extra func(*Options)) *harness {
	return newHarness(t, func(o *Options) {
		o.Client = f.client
		if extra != nil {
			extra(o)
		}
	})
}

func newHarness(t *testing.T, extra func(*Options)) *harness {
	t.Helper()
	dir := t.TempDir()
	h := &harness{cfg: filepath.Join(dir, "notify.json"), clock: time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)}
	o := Options{
		ConfigFile:    h.cfg,
		OutboxFile:    filepath.Join(dir, "notify-outbox.json"),
		Now:           h.now,
		RetryDelays:   []time.Duration{time.Millisecond, time.Millisecond},
		MaxRetryDelay: 10 * time.Millisecond,
		OutboxPoll:    2 * time.Millisecond,
		AgentInfo: func(run string) (AgentInfo, bool) {
			return AgentInfo{WS: "ws1", WSName: "演示工作区", Run: run, Title: "完成登录页", Terminal: "term-" + run, Question: "要继续吗？"}, true
		},
		Logf: func(format string, args ...any) {
			h.mu.Lock()
			fmt.Fprintf(&h.logs, format, args...)
			h.logs.WriteByte('\n')
			h.mu.Unlock()
		},
	}
	if extra != nil {
		extra(&o)
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	h.s = s
	return h
}

func (h *harness) now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clock
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	h.clock = h.clock.Add(d)
	h.mu.Unlock()
}

// advanceUntil moves the fake clock forward until cond holds. The delivery
// worker reads the fake clock, so a retry scheduled with nextAttempt only
// becomes due when the test clock passes it; the worker's poll interval
// makes the transition observable within a few milliseconds.
func (h *harness) advanceUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		h.advance(5 * time.Millisecond)
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待超时：%s", what)
}

// waitFor waits for cond without moving the clock.
func (h *harness) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待超时：%s", what)
}

func (h *harness) logsString() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.logs.String()
}

func (h *harness) targets(t *testing.T, publicURL string, reqs ...TargetRequest) TargetsView {
	t.Helper()
	v, err := h.s.SetTargets(ptr(publicURL), reqs)
	if err != nil {
		t.Fatalf("SetTargets: %v", err)
	}
	return v
}

func target(url string, kind string, events ...string) TargetRequest {
	return TargetRequest{Name: "测试目标", Kind: kind, URL: url, Events: events,
		IncludeBody: ptr(false), OnlyWhenAway: ptr(false), Enabled: ptr(true)}
}

// bodyTarget includes the summary: its titles name the workspace and task.
func bodyTarget(url string, kind string, events ...string) TargetRequest {
	req := target(url, kind, events...)
	req.IncludeBody = ptr(true)
	return req
}

func waitOne(t *testing.T, ch <-chan captured) captured {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(2 * time.Second):
		t.Fatal("没有收到通知")
		return captured{}
	}
}

func waitNone(t *testing.T, ch <-chan captured, d time.Duration) {
	t.Helper()
	select {
	case c := <-ch:
		t.Fatalf("不该收到通知：%s", string(c.body))
	case <-time.After(d):
	}
}

func TestLarkSignOfficialVector(t *testing.T) {
	// Independently computed with Python's hmac/hashlib/base64 for
	// timestamp 1599360473 and secret test-secret.
	const want = "wSds2BzzFIIGf/WrhUO+NI1q/9j+FRJd3JNHKAq0NZY="
	if got := larkSign("1599360473", "test-secret"); got != want {
		t.Fatalf("signature = %q, want %q", got, want)
	}
}

func TestLarkPayloadCarriesSignature(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", TargetRequest{Name: "飞书", Kind: KindLark, URL: f.url + "/bot",
		Events: []string{EventAgentQuestion}, OnlyWhenAway: ptr(false), Enabled: ptr(true), Secret: ptr("s3cr3t")})
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	c := waitOne(t, f.ch)
	ts, _ := c.raw["timestamp"].(string)
	sign, _ := c.raw["sign"].(string)
	if ts == "" || sign == "" {
		t.Fatalf("缺少签名：%s", c.body)
	}
	if want := larkSign(ts, "s3cr3t"); sign != want {
		t.Fatalf("sign = %q, want %q", sign, want)
	}
	if c.raw["msg_type"] != "text" {
		t.Fatalf("msg_type = %v", c.raw["msg_type"])
	}
}

func TestEventFiltering(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", target(f.url+"/hook", KindJSON, EventAgentQuestion))
	h.s.HandleAgentState("ws1", "run-question", "working", h.now())
	h.s.HandleAgentState("ws1", "run-question", "waiting", h.now())
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventAgentQuestion {
		t.Fatalf("event = %v", c.raw["event"])
	}
	h.s.HandleAgentState("ws1", "run-error", "working", h.now())
	h.s.HandleAgentState("ws1", "run-error", "error", h.now())
	waitNone(t, f.ch, 250*time.Millisecond)
	if got := f.count(); got != 1 {
		t.Fatalf("sent %d, want 1", got)
	}
}

func TestPTYRestartErrorKeepsReasonAfterTerminalIsForgotten(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, func(o *Options) {
		o.AgentInfo = func(string) (AgentInfo, bool) { return AgentInfo{}, false }
	})
	req := target(f.url+"/hook", KindJSON, EventAgentError)
	req.IncludeBody = ptr(true)
	h.targets(t, "", req)
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "ptyd-restarted", h.now())
	h.s.HandleAgentState("ws1", "run1", "ptyd-restarted", h.now())
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventAgentError || c.raw["run"] != "run1" || c.raw["ws"] != "ws1" || c.raw["body"] != "ptyd 已重启，Agent 被中断，可在页面恢复" {
		t.Fatalf("restart message: %s", c.body)
	}
	waitNone(t, f.ch, 50*time.Millisecond)
	// A restored CLI can be interrupted in a later PTY generation too.
	h.s.HandleAgentState("ws1", "run1", "", h.now())
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "ptyd-restarted", h.now())
	waitOne(t, f.ch)
	waitNone(t, f.ch, 50*time.Millisecond)
}

func TestDedupAndFlapMerge(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", target(f.url+"/hook", KindJSON, AllEvents...))
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	waitOne(t, f.ch)
	// Same state again and a flap back within 30 s merge into the first send.
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	waitNone(t, f.ch, 250*time.Millisecond)
	if got := f.count(); got != 1 {
		t.Fatalf("flap sent %d, want 1", got)
	}
	// Outside the merge window a new transition is a new message.
	h.advance(31 * time.Second)
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	waitOne(t, f.ch)
}

// feat/notify-outbox: a burst over the rate limit is deferred, not merged
// into a summary or dropped. Every event arrives exactly once after the
// window frees room, in creation order.
func TestRateLimitDefersInsteadOfDropping(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, func(o *Options) { o.RateLimit, o.RateWindow = 2, time.Minute })
	h.targets(t, "", target(f.url+"/hook", KindJSON, AllEvents...))
	for i := 0; i < 5; i++ {
		run := fmt.Sprintf("run-%d", i)
		h.s.HandleAgentState("ws1", run, "working", h.now())
		h.s.HandleAgentState("ws1", run, "waiting", h.now())
	}
	waitOne(t, f.ch)
	waitOne(t, f.ch)
	time.Sleep(150 * time.Millisecond)
	h.waitFor(t, "前两条入账", func() bool {
		st := h.s.Status()
		return len(st.Targets) == 1 && st.Targets[0].Queued == 3
	})
	if got := f.count(); got != 2 {
		t.Fatalf("sent %d before window, want 2", got)
	}
	var runs []string
	for i := 0; i < 3; i++ {
		h.advance(61 * time.Second)
		c := waitOne(t, f.ch)
		if c.raw["event"] != EventAgentQuestion {
			t.Fatalf("event = %v, want every queued question", c.raw["event"])
		}
		runs = append(runs, fmt.Sprint(c.raw["run"]))
		h.waitFor(t, "本次投递入账", func() bool {
			return len(h.s.History("", outboxSent, 0, time.Time{}).Records) == i+3
		})
	}
	if strings.Join(runs, ",") != "run-2,run-3,run-4" {
		t.Fatalf("order = %v", runs)
	}
}

// A failed attempt is retried with backoff until it succeeds; attempts and
// nextAttempt are persisted on the way (see outbox_test.go for the restart
// and expiry cases).
func TestRetryThenSuccess(t *testing.T) {
	f := newFake(t)
	f.set(http.StatusInternalServerError, 0, 2)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", target(f.url+"/hook", KindJSON, AllEvents...))
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	h.advanceUntil(t, "三次尝试", func() bool { return f.count() >= 3 })
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := h.s.Status()
		if len(st.Targets) == 1 && st.Targets[0].LastOK {
			if st.Targets[0].Attempts != 3 || st.Targets[0].Queued != 0 {
				t.Fatalf("status = %+v", st.Targets[0])
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("delivery never succeeded: %+v", h.s.Status())
}

// feat/notify-outbox: the old three-attempt abandonment is gone. A target
// that stays down keeps the record until its TTL, then fails it with the
// last reason; the history keeps that reason.
func TestRetryUntilExpiryThenRecordsReason(t *testing.T) {
	f := newFake(t)
	f.set(http.StatusInternalServerError, 0, 1000)
	h := fakeHarness(t, f, func(o *Options) {
		o.OutboxTTL = 300 * time.Millisecond
		o.RetryDelays = []time.Duration{time.Millisecond}
		o.MaxRetryDelay = 2 * time.Millisecond
	})
	h.targets(t, "", target(f.url+"/hook", KindJSON, AllEvents...))
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	h.waitFor(t, "第一次尝试", func() bool {
		hv := h.s.History("", "", 0, time.Time{})
		return len(hv.Records) == 1 && hv.Records[0].Attempts >= 1
	})
	h.advanceUntil(t, "记录失败", func() bool {
		return len(h.s.History("", outboxFailed, 0, time.Time{}).Records) == 1
	})
	r := h.s.History("", outboxFailed, 0, time.Time{}).Records[0]
	if !strings.Contains(r.Error, "HTTP 500") || r.StatusCode != http.StatusInternalServerError {
		t.Fatalf("failed record = %+v", r)
	}
	if r.Attempts <= 3 {
		t.Fatalf("attempts = %d, want retries past the old three-attempt limit: %+v", r.Attempts, r)
	}
}

func TestAwaySuppressesAndThenSends(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	req := target(f.url+"/hook", KindJSON, AllEvents...)
	req.OnlyWhenAway = ptr(true)
	h.targets(t, "", req)
	// The page reported presence: nothing is sent while the user is here.
	h.s.Present()
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	waitNone(t, f.ch, 250*time.Millisecond)
	// Two minutes without a report is away.
	h.advance(2*time.Minute + time.Second)
	h.s.HandleAgentState("ws1", "run2", "working", h.now())
	h.s.HandleAgentState("ws1", "run2", "waiting", h.now())
	waitOne(t, f.ch)
	if count := f.count(); count != 1 {
		t.Fatalf("sent %d, want 1", count)
	}
}

// FT23-01: 「我先走了」 is away at once, not two minutes later; the next
// presence report (the user is back) ends it.
func TestLeaveIsAwayAtOnceUntilTheNextPresence(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	req := target(f.url+"/hook", KindJSON, AllEvents...)
	req.OnlyWhenAway = ptr(true)
	h.targets(t, "", req)
	h.s.Present()
	h.s.Leave()
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	waitOne(t, f.ch)
	if st := h.s.Status(); !st.Away {
		t.Fatalf("left: %+v", st)
	}
	h.s.Present()
	h.s.HandleAgentState("ws1", "run2", "working", h.now())
	h.s.HandleAgentState("ws1", "run2", "waiting", h.now())
	waitNone(t, f.ch, 250*time.Millisecond)
}

func TestOnlyWhenAwayOffSendsWhilePresent(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	req := target(f.url+"/hook", KindJSON, AllEvents...)
	req.OnlyWhenAway = ptr(false)
	h.targets(t, "", req)
	h.s.Present()
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	waitOne(t, f.ch)
}

func TestPresenceDefaultsToAway(t *testing.T) {
	h := newHarness(t, nil)
	st := h.s.Status()
	if !st.Away || st.Present {
		t.Fatalf("a fresh daemon must be away: %+v", st)
	}
	h.s.Present()
	st = h.s.Status()
	if st.Away || !st.Present || st.LastPresent == nil {
		t.Fatalf("present: %+v", st)
	}
	h.advance(2*time.Minute + time.Second)
	if !h.s.Status().Away {
		t.Fatal("stale presence must be away")
	}
}

func TestSecretNeverReturnedAndNeverLogged(t *testing.T) {
	f := newFake(t)
	f.set(http.StatusBadGateway, 0, 99)
	h := fakeHarness(t, f, nil)
	const secret = "lark-secret-XYZ"
	const query = "query-token-ABC"
	h.targets(t, "", TargetRequest{Name: "飞书", Kind: KindLark,
		URL:    f.url + "/bot/TOKEN-ABC?" + query + "=1",
		Events: []string{EventAgentQuestion}, Secret: ptr(secret),
		OnlyWhenAway: ptr(false), Enabled: ptr(true)})
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	// Wait for the retries to finish so the log has the failure line.
	time.Sleep(150 * time.Millisecond)
	logs := h.logsString()
	for _, bad := range []string{secret, query, "TOKEN-ABC"} {
		if strings.Contains(logs, bad) {
			t.Fatalf("日志泄露了 %q：%s", bad, logs)
		}
	}
	view, _ := json.Marshal(h.s.view())
	if bytes.Contains(view, []byte(secret)) {
		t.Fatalf("GET 响应泄露了密文：%s", view)
	}
	if !bytes.Contains(view, []byte(`"hasSecret":true`)) {
		t.Fatalf("hasSecret 缺失：%s", view)
	}
}

func TestTestEndpointRedactsNetworkError(t *testing.T) {
	h := newHarness(t, nil)
	h.targets(t, "", TargetRequest{Name: "坏地址", Kind: KindJSON,
		URL: "http://127.0.0.1:1/hook?secret=querysecret", Events: []string{EventAgentQuestion},
		Secret: ptr("lark-secret"), OnlyWhenAway: ptr(false), Enabled: ptr(true)})
	id := h.s.view().Targets[0].ID
	res, err := h.s.Test(id)
	if err == nil {
		t.Fatal("expected failure")
	}
	for _, bad := range []string{"querysecret", "lark-secret"} {
		if strings.Contains(res.Reason, bad) || strings.Contains(h.logsString(), bad) {
			t.Fatalf("错误或日志泄露了 %q：reason=%q logs=%q", bad, res.Reason, h.logsString())
		}
	}
}

func TestIncludeBodyDefaultsOff(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	// No includeBody field in the request: off.
	req := target(f.url+"/hook", KindJSON, AllEvents...)
	req.IncludeBody = nil
	v := h.targets(t, "", req)
	if v.Targets[0].IncludeBody {
		t.Fatal("includeBody 必须默认关闭")
	}
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	c := waitOne(t, f.ch)
	if body := fmt.Sprint(c.raw["body"]); body != "" {
		t.Fatalf("includeBody 关闭时不应带正文：%q", body)
	}
	// FT14-01: nor the workspace and Agent names in the title.
	if title := c.raw["title"]; title != "Argo · Agent 等你回答" {
		t.Fatalf("includeBody 关闭时标题 = %q", title)
	}
	// Turn it on: the question summary is present, clean and capped.
	req.IncludeBody = ptr(true)
	h.targets(t, "", req)
	long := strings.Repeat("\x1b[31m秘密\x1b[0m\n", 200)
	h.s.opts.AgentInfo = func(run string) (AgentInfo, bool) {
		return AgentInfo{WS: "ws1", WSName: "演示工作区", Run: run, Title: "完成登录页", Terminal: "t", Question: long}, true
	}
	h.s.HandleAgentState("ws1", "run2", "working", h.now())
	h.s.HandleAgentState("ws1", "run2", "waiting", h.now())
	c = waitOne(t, f.ch)
	body := fmt.Sprint(c.raw["body"])
	if body == "" || strings.ContainsRune(body, '\x1b') || len([]rune(body)) > MaxBodyRunes {
		t.Fatalf("正文不合规：%q", body)
	}
	if !strings.HasSuffix(body, "…") {
		t.Fatalf("长正文没有截断标记：%q", body)
	}
	if title := c.raw["title"]; title != "Argo · 演示工作区 · 完成登录页 等你回答" {
		t.Fatalf("includeBody 开启时标题 = %q", title)
	}
	// The summary is masked before it is clipped: a token at the cut is gone.
	h.s.opts.AgentInfo = func(run string) (AgentInfo, bool) {
		return AgentInfo{WS: "ws1", Run: run, Title: "登录 ?t=title-secret", Question: strings.Repeat("问", 290) + " Bearer abcdefghijklmnop"}, true
	}
	h.s.HandleAgentState("ws1", "run3", "working", h.now())
	h.s.HandleAgentState("ws1", "run3", "waiting", h.now())
	c = waitOne(t, f.ch)
	if strings.Contains(string(c.body), "Bearer a") || strings.Contains(string(c.body), "title-secret") || !strings.Contains(fmt.Sprint(c.raw["body"]), "Bearer *") {
		t.Fatalf("摘要或标题没有脱敏：%s", c.body)
	}
}

func TestURLValidation(t *testing.T) {
	h := newHarness(t, nil)
	cases := []struct {
		url  string
		ok   bool
		name string
	}{
		{"https://example.com/hook", true, "https"},
		{"http://127.0.0.1:1234/hook", true, "loopback v4"},
		{"http://[::1]:1234/hook", true, "loopback v6"},
		{"http://localhost:1234/hook", true, "localhost"},
		{"http://example.com/hook", false, "plain http off-machine"},
		{"ftp://example.com/hook", false, "scheme"},
	}
	for _, c := range cases {
		_, err := h.s.SetTargets(nil, []TargetRequest{{
			Name: c.name, Kind: KindJSON, URL: c.url, Events: []string{EventAgentQuestion},
			OnlyWhenAway: ptr(false), Enabled: ptr(true),
		}})
		if c.ok && err != nil {
			t.Fatalf("%s: unexpected error: %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Fatalf("%s: accepted %s", c.name, c.url)
		}
	}
	if _, err := h.s.SetTargets(ptr("https://argo.example.com/?x=1"), nil); err == nil {
		t.Fatal("publicUrl with a query was accepted")
	}
}

func TestConfigFileIsPrivate(t *testing.T) {
	h := newHarness(t, nil)
	h.targets(t, "", target("https://example.com/hook", KindJSON, EventAgentQuestion))
	info, err := os.Stat(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode = %04o, want 0600", info.Mode().Perm())
	}
}

func TestTestMessageAndErrorCode(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", TargetRequest{Name: "飞书", Kind: KindLark, URL: f.url + "/bot",
		Events: []string{EventAgentQuestion}, OnlyWhenAway: ptr(false), Enabled: ptr(true)})
	id := h.s.view().Targets[0].ID
	res, err := h.s.Test(id)
	if err != nil || !res.OK || res.Status != 200 {
		t.Fatalf("test = %+v, %v", res, err)
	}
	c := waitOne(t, f.ch)
	if c.raw["msg_type"] != "text" || !strings.Contains(fmt.Sprint(c.raw["content"]), "测试消息") {
		t.Fatalf("payload = %s", c.body)
	}
	f.set(200, 19021, 99)
	res, err = h.s.Test(id)
	if err == nil || res.OK || res.Code != 19021 || !strings.Contains(res.Reason, "19021") {
		t.Fatalf("feishu error = %+v, %v", res, err)
	}
}

func TestTaskDoneAndFailedTransitions(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	req := target(f.url+"/hook", KindJSON, EventTaskDone, EventTaskFailed)
	req.IncludeBody = ptr(true)
	h.targets(t, "", req)
	tasks := []providers.TaskMeta{{ID: "t1", Name: "写周报", Run: "run1", Status: providers.TaskRunning}}
	h.s.opts.Tasks = func() ([]providers.TaskMeta, error) { return append([]providers.TaskMeta(nil), tasks...), nil }
	h.s.PollTasksOnce()
	waitNone(t, f.ch, 100*time.Millisecond)
	tasks[0].Status = providers.TaskDone
	tasks[0].Report = &providers.TaskReport{Status: "done", Summary: "周报已写入 notes.md"}
	h.s.PollTasksOnce()
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventTaskDone || !strings.Contains(fmt.Sprint(c.raw["title"]), "写周报") {
		t.Fatalf("done payload = %s", c.body)
	}
	if !strings.Contains(fmt.Sprint(c.raw["body"]), "notes.md") {
		t.Fatalf("body = %v", c.raw["body"])
	}
	// A task first seen as failed is only seeded; a later crash is an event.
	tasks = append(tasks, providers.TaskMeta{ID: "t2", Name: "坏任务", Run: "run1", Status: providers.TaskFailed})
	h.s.PollTasksOnce()
	waitNone(t, f.ch, 100*time.Millisecond)
	tasks[1].Status = providers.TaskCrashed
	tasks[1].Error = "进程消失"
	h.s.PollTasksOnce()
	c = waitOne(t, f.ch)
	if c.raw["event"] != EventTaskFailed {
		t.Fatalf("crashed event = %v", c.raw["event"])
	}
}

// FT20-05: a task without a leader that ends its round with a question
// sends only the blocked status to opted-in targets. A led task keeps task.done.
func TestTaskQuestionWithoutALead(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	req := target(f.url+"/hook", KindJSON, EventTaskDone, EventTaskQuestion)
	req.IncludeBody = ptr(true)
	h.targets(t, "", req)
	ask := &providers.TaskCoordination{Messages: []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Kind: "question", Question: &providers.TaskQuestion{Text: "要不要改公共接口？", Blocking: true}}}}}
	tasks := []providers.TaskMeta{
		{ID: "solo", Name: "夜间任务", Team: "nightly", Status: providers.TaskRunning, Coordination: ask},
		{ID: "led", Name: "Lead 的任务", Run: "run1", Status: providers.TaskRunning, Coordination: ask},
	}
	h.s.opts.Tasks = func() ([]providers.TaskMeta, error) { return append([]providers.TaskMeta(nil), tasks...), nil }
	h.s.PollTasksOnce()
	for i := range tasks {
		tasks[i].Status, tasks[i].Outcome = providers.TaskDone, providers.OutcomeBlocked
	}
	h.s.PollTasksOnce()
	got := map[string]string{}
	for range tasks {
		c := waitOne(t, f.ch)
		got[fmt.Sprint(c.raw["event"])] = fmt.Sprint(c.raw["title"]) + " | " + fmt.Sprint(c.raw["body"])
	}
	if q := got[EventTaskQuestion]; !strings.Contains(q, "夜间任务") || !strings.Contains(q, "受阻") || strings.Contains(q, "要不要改公共接口？") || strings.Contains(q, "task answer") {
		t.Fatalf("task.question: %q (all %v)", q, got)
	}
	if d := got[EventTaskDone]; !strings.Contains(d, "Lead 的任务") {
		t.Fatalf("a led task keeps task.done: %v", got)
	}
	// A protocol error retains the question as evidence. A different
	// question already got a reply before the next poll.
	at := h.now().Add(time.Second)
	tasks = append(tasks,
		providers.TaskMeta{ID: "invalid", Status: providers.TaskDone, Finished: &at,
			Outcome: providers.OutcomeProtocolError, Coordination: &providers.TaskCoordination{Messages: ask.Messages, Error: "invalid frame"}},
		providers.TaskMeta{ID: "answered", Status: providers.TaskDone, Finished: &at, Outcome: providers.OutcomeBlocked, Coordination: ask},
		providers.TaskMeta{ID: "reply", TaskID: "answered", Prev: "answered", Created: at, Status: providers.TaskQueued})
	h.s.PollTasksOnce()
	h.s.PollTasksOnce()
	if c := waitOne(t, f.ch); c.raw["event"] != EventTaskDone || strings.Contains(fmt.Sprint(c.raw["body"]), "task answer") {
		t.Fatalf("protocol error announced as a question: %s", c.body)
	}
	if total := h.s.History("", "", 0, time.Time{}).Total; total != 3 {
		t.Fatalf("got %d notifications, want only solo, led and invalid", total)
	}
}

func TestBlockedTaskRequiresExplicitSubscription(t *testing.T) {
	tgt := Target{Events: []string{EventTaskDone}}
	if tgt.HasEvent(EventTaskQuestion) {
		t.Fatal("completion-only target subscribed to worker questions")
	}
}

func TestTaskPollConvergesACrashedRunner(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	taskDir := filepath.Join(state, "loom", "tasks", "t-crash")
	if err := os.MkdirAll(taskDir, 0700); err != nil {
		t.Fatal(err)
	}
	meta := providers.TaskMeta{
		ID: "t-crash", Name: "坏任务", Status: providers.TaskRunning, Created: time.Now().UTC(),
		RunnerPID: os.Getpid(), RunnerStart: providers.ProcessStart(os.Getpid()),
	}
	write := func() {
		b, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "meta.json"), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", bodyTarget(f.url+"/hook", KindJSON, EventTaskFailed))
	h.s.started = time.Now().Add(-time.Hour)
	// Seen while its runner is alive: only seeds the cursor.
	h.s.PollTasksOnce()
	waitNone(t, f.ch, 100*time.Millisecond)
	// The runner dies without recording an end. The notifier must converge the
	// record like task list/wait do, otherwise task.failed never fires.
	meta.RunnerPID, meta.RunnerStart = 1<<30, "dead"
	write()
	h.s.PollTasksOnce()
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventTaskFailed || !strings.Contains(fmt.Sprint(c.raw["title"]), "坏任务") {
		t.Fatalf("crashed task payload = %s", c.body)
	}
}

func TestManyTaskRecordsDoNotRepeatOldCompletions(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", bodyTarget(f.url+"/hook", KindJSON, EventTaskDone, EventTaskFailed))
	old := h.now().Add(-time.Hour)
	tasks := make([]providers.TaskMeta, 0, 6001)
	for i := 0; i < 6000; i++ {
		tasks = append(tasks, providers.TaskMeta{
			ID: fmt.Sprintf("old-%04d", i), Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone,
			Created: old.Add(-time.Duration(i) * time.Second), Finished: &old,
		})
	}
	hot := providers.TaskMeta{ID: "hot", Name: "刚完成", Status: providers.TaskRunning, Created: h.now()}
	tasks = append(tasks, hot)
	h.s.opts.Tasks = func() ([]providers.TaskMeta, error) {
		return append([]providers.TaskMeta(nil), tasks...), nil
	}

	// The first scan only seeds the cursor: nothing has changed yet.
	h.s.PollTasksOnce()
	waitNone(t, f.ch, 100*time.Millisecond)
	// With more than 5000 records the old code cleared taskSeen mid-scan, so
	// the map no longer described every record. Rebuilding it from the current
	// list keeps every id.
	h.s.taskMu.Lock()
	seen := len(h.s.taskSeen)
	h.s.taskMu.Unlock()
	if seen != len(tasks) {
		t.Fatalf("taskSeen has %d ids, want %d", seen, len(tasks))
	}

	at := h.now().Add(time.Second)
	tasks[len(tasks)-1].Status = providers.TaskDone
	tasks[len(tasks)-1].Finished = &at
	h.s.PollTasksOnce()
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventTaskDone || !strings.Contains(fmt.Sprint(c.raw["title"]), "刚完成") {
		t.Fatalf("done payload = %s", c.body)
	}
	// The completion is not re-announced by later scans, and the cursor still
	// covers every record instead of collapsing to the last one.
	for i := 0; i < 3; i++ {
		h.s.PollTasksOnce()
	}
	waitNone(t, f.ch, 200*time.Millisecond)
	h.s.taskMu.Lock()
	seen = len(h.s.taskSeen)
	h.s.taskMu.Unlock()
	if seen != len(tasks) {
		t.Fatalf("taskSeen after rescans has %d ids, want %d", seen, len(tasks))
	}
}

func TestManyRacesDoNotRepeatTheirSummary(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", bodyTarget(f.url+"/hook", KindJSON, EventTaskDone, EventTaskFailed))
	old := h.now().Add(-time.Hour)
	tasks := make([]providers.TaskMeta, 0, 4202)
	addRace := func(id string, finished *time.Time) {
		members := []string{"a", "b"}
		for _, m := range members {
			tasks = append(tasks, providers.TaskMeta{
				ID: id + "-" + m, Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone,
				Created: old, Finished: finished,
				Race: &providers.TaskRace{ID: id, Member: m, Members: members},
			})
		}
	}
	for i := 0; i < 2100; i++ {
		addRace(fmt.Sprintf("race-%04d", i), &old)
	}
	hotAt := h.now().Add(time.Second)
	for _, m := range []string{"a", "b"} {
		tasks = append(tasks, providers.TaskMeta{
			ID: "race-hot-" + m, Status: providers.TaskRunning, Created: old,
			Race: &providers.TaskRace{ID: "race-hot", Member: m, Members: []string{"a", "b"}},
		})
	}
	h.s.opts.Tasks = func() ([]providers.TaskMeta, error) {
		return append([]providers.TaskMeta(nil), tasks...), nil
	}

	// Every completed race is history on the first scan; all of them must stay
	// remembered even though there are more than the old 2000-entry cap.
	h.s.PollTasksOnce()
	waitNone(t, f.ch, 100*time.Millisecond)
	h.s.raceMu.Lock()
	seen := len(h.s.raceSeen)
	h.s.raceMu.Unlock()
	if seen != 2100 {
		t.Fatalf("raceSeen has %d ids, want 2100", seen)
	}
	// The race whose last member only arrives now is announced once...
	at := hotAt
	for i := len(tasks) - 2; i < len(tasks); i++ {
		tasks[i].Status = providers.TaskDone
		tasks[i].Outcome = providers.OutcomeReportedDone
		tasks[i].Finished = &at
	}
	h.s.PollTasksOnce()
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventTaskDone || !strings.Contains(fmt.Sprint(c.raw["title"]), "同题对比 race-hot：2 个都做完了") {
		t.Fatalf("race payload = %s", c.body)
	}
	for i := 0; i < 3; i++ {
		h.s.PollTasksOnce()
	}
	waitNone(t, f.ch, 200*time.Millisecond)
	h.s.raceMu.Lock()
	seen = len(h.s.raceSeen)
	h.s.raceMu.Unlock()
	if seen != 2101 {
		t.Fatalf("raceSeen after rescans has %d ids, want 2101", seen)
	}
}

func TestTaskSourceLogsABrokenRecordOncePerVersion(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	taskDir := filepath.Join(state, "loom", "tasks", "t-broken")
	if err := os.MkdirAll(taskDir, 0700); err != nil {
		t.Fatal(err)
	}
	meta := filepath.Join(taskDir, "meta.json")
	if err := os.WriteFile(meta, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, nil)
	for i := 0; i < 3; i++ {
		h.s.PollTasksOnce()
	}
	if n := strings.Count(h.logsString(), "任务记录损坏"); n != 1 {
		t.Fatalf("broken record logged %d times:\n%s", n, h.logsString())
	}
	// A new version of the same broken file is a new problem worth logging.
	if err := os.WriteFile(meta, []byte("{broken again"), 0600); err != nil {
		t.Fatal(err)
	}
	h.s.PollTasksOnce()
	if n := strings.Count(h.logsString(), "任务记录损坏"); n != 2 {
		t.Fatalf("changed record logged %d times:\n%s", n, h.logsString())
	}
	// Repairing it clears the memory of the problem.
	if err := os.WriteFile(meta, []byte(`{"id":"t-broken","status":"running"}`), 0600); err != nil {
		t.Fatal(err)
	}
	h.s.PollTasksOnce()
	if err := os.WriteFile(meta, []byte("{broken yet again"), 0600); err != nil {
		t.Fatal(err)
	}
	h.s.PollTasksOnce()
	if n := strings.Count(h.logsString(), "任务记录损坏"); n != 3 {
		t.Fatalf("repaired then broken record logged %d times:\n%s", n, h.logsString())
	}
}

func TestTaskSourceDoesNotRereadAnUnchangedFinishedRecord(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a 0000 file")
	}
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	taskDir := filepath.Join(state, "loom", "tasks", "t-done")
	if err := os.MkdirAll(taskDir, 0700); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	b, _ := json.Marshal(providers.TaskMeta{ID: "t-done", Name: "完成的任务", Status: providers.TaskDone, Created: at, Finished: &at})
	meta := filepath.Join(taskDir, "meta.json")
	if err := os.WriteFile(meta, b, 0600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, nil)
	h.s.PollTasksOnce()
	info, err := os.Stat(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(meta, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(meta, 0600) })
	// Same size and mtime: the record is unchanged, so a finished one is
	// served from the cache instead of being read (and failing).
	h.s.PollTasksOnce()
	if strings.Contains(h.logsString(), "任务记录损坏") {
		t.Fatalf("unchanged record was re-read:\n%s", h.logsString())
	}
	// Its version changed: now it must be read, and the error reported.
	later := info.ModTime().Add(time.Second)
	if err := os.Chtimes(meta, later, later); err != nil {
		t.Fatal(err)
	}
	h.s.PollTasksOnce()
	if !strings.Contains(h.logsString(), "任务记录损坏") {
		t.Fatalf("changed record was not re-read:\n%s", h.logsString())
	}
}

func TestScheduleNoticeIsReusedOnce(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", bodyTarget(f.url+"/hook", KindJSON, EventScheduleResult))
	n := schedule.Notice{ID: "n1", Title: "定时任务「巡检」完成", Body: "ok", WS: "ws1", TaskID: "t1", At: h.now()}
	h.s.onScheduleNotice(n)
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventScheduleResult || c.raw["title"] != n.Title {
		t.Fatalf("schedule payload = %s", c.body)
	}
	h.s.onScheduleNotice(n)
	waitNone(t, f.ch, 200*time.Millisecond)
}

func TestPublicURLLinksBackToTerminal(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "https://argo.example.com/", target(f.url+"/hook", KindJSON, EventAgentQuestion))
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	c := waitOne(t, f.ch)
	if got := fmt.Sprint(c.raw["url"]); got != "https://argo.example.com/?ws=ws1&terminal=term-run1" {
		t.Fatalf("url = %q", got)
	}
}

func TestHTTPPutGetAndStatus(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	mux := http.NewServeMux()
	h.s.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	body := fmt.Sprintf(`{"publicUrl":"https://argo.example.com","targets":[{"name":"群机器人","kind":"json","url":%q,"events":["agent.question"],"secret":"topsecret"}]}`, f.url+"/hook")
	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/notify/targets", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw := new(bytes.Buffer)
	_, _ = raw.ReadFrom(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("PUT = %d %s", res.StatusCode, raw)
	}
	if bytes.Contains(raw.Bytes(), []byte("topsecret")) {
		t.Fatalf("PUT response leaked the secret: %s", raw)
	}
	if !bytes.Contains(raw.Bytes(), []byte(`"onlyWhenAway":true`)) || !bytes.Contains(raw.Bytes(), []byte(`"includeBody":false`)) {
		t.Fatalf("defaults wrong: %s", raw)
	}
	res, err = http.Get(srv.URL + "/api/notify/targets")
	if err != nil {
		t.Fatal(err)
	}
	raw.Reset()
	_, _ = raw.ReadFrom(res.Body)
	res.Body.Close()
	if bytes.Contains(raw.Bytes(), []byte("topsecret")) || !bytes.Contains(raw.Bytes(), []byte(`"hasSecret":true`)) {
		t.Fatalf("GET: %s", raw)
	}
	// Unknown fields are an explicit 400.
	res, _ = http.Post(srv.URL+"/api/notify/targets/nope/test", "application/json", strings.NewReader(`{"x":1}`))
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("test missing id = %d", res.StatusCode)
	}
	res.Body.Close()
	// Omitting the target list must not wipe it.
	req, _ = http.NewRequest(http.MethodPut, srv.URL+"/api/notify/targets", strings.NewReader(`{"publicUrl":"https://argo.example.com"}`))
	req.Header.Set("Content-Type", "application/json")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT without targets = %d, want 400", res.StatusCode)
	}
	res, err = http.Get(srv.URL + "/api/notify/status")
	if err != nil {
		t.Fatal(err)
	}
	raw.Reset()
	_, _ = raw.ReadFrom(res.Body)
	res.Body.Close()
	if !bytes.Contains(raw.Bytes(), []byte(`"away":true`)) {
		t.Fatalf("status = %s", raw)
	}
}

func TestRemovedAgentIsForgotten(t *testing.T) {
	h := newHarness(t, nil)
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	h.s.agentMu.Lock()
	if _, ok := h.s.agents["run1"]; !ok {
		h.s.agentMu.Unlock()
		t.Fatal("live run was not tracked")
	}
	h.s.agentMu.Unlock()
	// The hub reports a vanished Agent terminal as state "".
	h.s.HandleAgentState("ws1", "run1", "", h.now())
	h.s.agentMu.Lock()
	_, ok := h.s.agents["run1"]
	h.s.agentMu.Unlock()
	if ok {
		t.Fatal("a removed Agent stayed in the notification state map forever")
	}
}

func TestFirstObservationAfterStartIsNotResent(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", target(f.url+"/hook", KindJSON, AllEvents...))
	// A run that was already waiting before this daemon started: the hub's
	// first poll is a snapshot, not a transition. Nothing is sent.
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now().Add(-time.Hour))
	// Same for a run that was already in error.
	h.s.HandleAgentState("ws1", "run2", "error", h.now().Add(-time.Hour))
	// Restore can replay the prompt first and the failed runtime a poll later.
	h.s.HandleAgentState("ws1", "restored", "working", h.now().Add(-2*time.Hour))
	h.s.HandleAgentState("ws1", "restored", "error", h.now().Add(-time.Hour))
	if got := h.s.History("", "", 0, time.Time{}).Total; got != 0 {
		t.Fatalf("startup snapshots queued %d notifications, want 0", got)
	}
	waitNone(t, f.ch, 150*time.Millisecond)
	if got := f.count(); got != 0 {
		t.Fatalf("startup snapshot resent %d notifications, want 0", got)
	}
	// A brand-new Agent whose first observed state happens after startup is
	// a real event: a run created while the daemon runs must still notify.
	h.s.HandleAgentState("ws1", "run3", "error", h.now())
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventAgentError || c.raw["run"] != "run3" {
		t.Fatalf("new-run error: %s", c.body)
	}
	// A waiting entered after the baseline is a real event and is sent once.
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	c = waitOne(t, f.ch)
	if c.raw["event"] != EventAgentQuestion || c.raw["run"] != "run1" {
		t.Fatalf("later waiting: %s", c.body)
	}
	waitNone(t, f.ch, 100*time.Millisecond)
	if got := f.count(); got != 2 {
		t.Fatalf("sent %d, want 2", got)
	}
	// An error that happens after the baseline is sent as well.
	h.s.HandleAgentState("ws1", "run2", "working", h.now())
	h.s.HandleAgentState("ws1", "run2", "error", h.now())
	c = waitOne(t, f.ch)
	if c.raw["event"] != EventAgentError || c.raw["run"] != "run2" {
		t.Fatalf("later error: %s", c.body)
	}
	if got := f.count(); got != 3 {
		t.Fatalf("sent %d, want 2", got)
	}
}

// FT14-01: the per-Agent review Markdown goes only to targets that include
// the summary; the others get the title and the counts.
func TestSendDigestFollowsIncludeBody(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	view := h.targets(t, "", bodyTarget(f.url, KindLark, EventTaskDone), bodyTarget(f.url, KindJSON, EventTaskDone),
		target(f.url, KindLark, EventTaskDone), target(f.url, KindJSON, EventTaskDone))
	ids := []string{}
	for _, v := range view.Targets {
		ids = append(ids, v.ID)
	}
	results := h.s.SendDigest(ids, DigestMessage{Title: "Argo 每日回顾 · 2026-11-02", Markdown: "# 等你处理\n- **修复登录** ?t=abc", Plain: "等你 1"})
	for _, r := range results {
		if !r.OK {
			t.Fatalf("results = %#v", results)
		}
	}
	card := waitOne(t, f.ch)
	if card.raw["msg_type"] != "interactive" || !strings.Contains(string(card.body), `**等你处理**\n- **修复登录** ?t=***`) {
		t.Fatalf("lark card = %s", card.body)
	}
	if full := waitOne(t, f.ch); full.raw["markdown"] != "# 等你处理\n- **修复登录** ?t=***" || full.raw["body"] != "等你 1" {
		t.Fatalf("webhook with summary = %s", full.body)
	}
	if text := waitOne(t, f.ch); text.raw["msg_type"] != "text" || strings.Contains(string(text.body), "修复登录") ||
		!strings.Contains(string(text.body), "Argo 每日回顾 · 2026-11-02\\n等你 1") {
		t.Fatalf("lark without summary = %s", text.body)
	}
	if bare := waitOne(t, f.ch); bare.raw["markdown"] != nil || bare.raw["body"] != "等你 1" {
		t.Fatalf("webhook without summary = %s", bare.body)
	}
}

func TestSendDigestReportsUnknownDisabledAndFailure(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	req := target(f.url, KindJSON, EventTaskDone)
	h.targets(t, "", req)
	results := h.s.SendDigest([]string{"missing"}, DigestMessage{Title: "T", Markdown: "m", Plain: "p"})
	if len(results) != 1 || results[0].OK || !strings.Contains(results[0].Error, "不存在") {
		t.Fatalf("unknown target result = %#v", results[0])
	}
	// Disable it through the public API. Target updates assign a fresh id.
	req.Enabled = ptr(false)
	view := h.targets(t, "", req)
	id := view.Targets[0].ID
	results = h.s.SendDigest([]string{id}, DigestMessage{Title: "T", Markdown: "m", Plain: "p"})
	if len(results) != 1 || results[0].OK || !strings.Contains(results[0].Error, "停用") {
		t.Fatalf("disabled target result = %#v", results[0])
	}
	// Re-enable, then force the endpoint to stay failed.
	req.Enabled = ptr(true)
	view = h.targets(t, "", req)
	id = view.Targets[0].ID
	f.set(http.StatusInternalServerError, 0, 100)
	results = h.s.SendDigest([]string{id}, DigestMessage{Title: "T", Markdown: "m", Plain: "p"})
	if len(results) != 1 || results[0].OK || results[0].Status != http.StatusInternalServerError {
		t.Fatalf("failure result = %#v", results)
	}
	if st := h.s.Status(); len(st.Targets) != 1 || st.Targets[0].LastOK || st.Targets[0].LastStatus != http.StatusInternalServerError {
		t.Fatalf("status = %#v", st)
	}
}

func TestScheduledOriginTaskDoesNotSendTaskEvent(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", target(f.url+"/hook", KindJSON, EventTaskDone, EventTaskFailed))
	at := h.now().Add(time.Second)
	tasks := []providers.TaskMeta{{ID: "s1", Name: "定时 · 巡检", Status: providers.TaskDone,
		Outcome: providers.OutcomeReportedDone, Origin: providers.TaskOriginSchedule, Finished: &at}}
	h.s.opts.Tasks = func() ([]providers.TaskMeta, error) { return tasks, nil }
	h.s.PollTasksOnce()
	waitNone(t, f.ch, 150*time.Millisecond)
}

func TestRaceMessageKeepsSelectedWorkspace(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Service{opts: Options{
		Now:           time.Now,
		WorkspaceName: func(id string) string { return "default" },
		WorkspaceOf:   func(string) (string, string) { return "first", "other" },
	}}
	s.cfg.PublicURL = "https://argo.example"
	m, ok := s.raceMessage(providers.RaceTally{ID: "batch", WorkspaceID: "selected", Repo: "shared", Members: 2, Success: 2})
	if !ok || m.WS != "selected" || m.URL != "https://argo.example/?ws=selected&race=batch" || !strings.Contains(m.Title, "default") {
		t.Fatalf("race message: %+v", m)
	}
}

// FT56-03: the members' completions merge into one summary that links to the
// comparison; a member that fails still notifies on its own.
func TestRaceMembersMergeIntoOneSummaryButAFailureStillNotifies(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	races := filepath.Join(state, "loom", "races")
	if err := os.MkdirAll(races, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(races, "r1.json"), []byte(`{"id":"r1","winner":"beta"}`), 0600); err != nil {
		t.Fatal(err)
	}
	f := newFake(t)
	var asked []string
	h := fakeHarness(t, f, func(o *Options) {
		o.WorkspaceOf = func(path string) (string, string) { asked = append(asked, path); return "ws-1", "支付" }
	})
	req := target(f.url+"/hook", KindJSON, EventTaskDone, EventTaskFailed)
	req.IncludeBody = ptr(true)
	h.targets(t, "https://argo.example", req)
	at := h.now().Add(time.Second)
	check := providers.TaskCheck{State: providers.CheckStatePassed, Command: "make test"}
	members := []string{"alpha", "beta", "gamma"}
	tasks := []providers.TaskMeta{
		{ID: "t-alpha", Name: "r1/alpha", Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone,
			Finished: &at, Check: &check, Worktree: &providers.TaskWorktree{Repo: "/repo"}, Race: &providers.TaskRace{ID: "r1", Member: "alpha", Members: members, Check: "make test"}},
		{ID: "t-beta", Name: "r1/beta", Status: providers.TaskFailed, Outcome: providers.OutcomeFailed,
			Finished: &at, Race: &providers.TaskRace{ID: "r1", Member: "beta", Members: members, Check: "make test"}},
		{ID: "t-gamma", Name: "r1/gamma", Status: providers.TaskRunning,
			Race: &providers.TaskRace{ID: "r1", Member: "gamma", Members: members, Check: "make test"}},
	}
	h.s.opts.Tasks = func() ([]providers.TaskMeta, error) { return append([]providers.TaskMeta(nil), tasks...), nil }
	h.s.PollTasksOnce()
	failed := waitOne(t, f.ch)
	if failed.raw["event"] != EventTaskFailed || failed.raw["taskId"] != "t-beta" {
		t.Fatalf("the failing member did not notify on its own: %s", failed.body)
	}
	waitNone(t, f.ch, 150*time.Millisecond) // gamma still runs: no summary yet

	done := at.Add(time.Second)
	tasks[2].Status, tasks[2].Outcome, tasks[2].Finished, tasks[2].Check = providers.TaskDone, providers.OutcomeReportedDone, &done, &check
	h.s.PollTasksOnce()
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventTaskDone || c.raw["title"] != "Argo · 支付 · 同题对比 r1：3 个都结束了：2 个完成，1 个失败，2 个检查通过" {
		t.Fatalf("summary = %s", c.body)
	}
	body := fmt.Sprint(c.raw["body"])
	if !strings.Contains(body, "未运行 1") || !strings.Contains(body, "胜者：beta") {
		t.Fatalf("body = %q", body)
	}
	if c.raw["url"] != "https://argo.example/?ws=ws-1&race=r1" || len(asked) != 1 || asked[0] != "/repo" {
		t.Fatalf("url = %v (asked %v), want a link to the comparison", c.raw["url"], asked)
	}
	// One summary for the whole race, never one per member, and never twice.
	waitNone(t, f.ch, 150*time.Millisecond)
	h.s.PollTasksOnce()
	waitNone(t, f.ch, 150*time.Millisecond)
}

func TestAllCancelledRaceStaysSilent(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", target(f.url+"/hook", KindJSON, EventTaskDone, EventTaskFailed))
	at := h.now().Add(time.Second)
	tasks := []providers.TaskMeta{
		{ID: "t-a", Status: providers.TaskCancelled, Outcome: providers.OutcomeCancelled, Finished: &at,
			Race: &providers.TaskRace{ID: "r2", Member: "a", Members: []string{"a", "b"}}},
		{ID: "t-b", Status: providers.TaskCancelled, Outcome: providers.OutcomeCancelled, Finished: &at,
			Race: &providers.TaskRace{ID: "r2", Member: "b", Members: []string{"a", "b"}}},
	}
	h.s.opts.Tasks = func() ([]providers.TaskMeta, error) { return tasks, nil }
	h.s.PollTasksOnce()
	waitNone(t, f.ch, 150*time.Millisecond)
}

func TestTargetFlusherStopsWhenTargetIsRemovedOrClosed(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	first := h.targets(t, "", target(f.url+"/hook", KindJSON, EventTaskDone))
	id := first.Targets[0].ID
	h.s.mu.RLock()
	rt := h.s.runtime[id]
	var stop chan struct{}
	if rt != nil {
		stop = rt.stop
	}
	h.s.mu.RUnlock()
	if stop == nil {
		t.Fatal("a target did not get a persistent summary flusher")
	}
	// Replacing the list removes the target; its goroutine must exit.
	h.targets(t, "", target(f.url+"/hook", KindJSON, EventTaskDone))
	select {
	case <-stop:
	case <-time.After(time.Second):
		t.Fatal("removed target's flusher is still running")
	}
	h.s.mu.RLock()
	_, still := h.s.runtime[id]
	h.s.mu.RUnlock()
	if still {
		t.Fatal("removed target kept its runtime")
	}
	// Close stops every remaining flusher.
	second := h.s.view().Targets[0].ID
	h.s.mu.RLock()
	stop2 := h.s.runtime[second].stop
	h.s.mu.RUnlock()
	h.s.Close()
	select {
	case <-stop2:
	case <-time.After(time.Second):
		t.Fatal("Close left a target flusher running")
	}
}

func TestOneCorruptTaskDoesNotStopNotifications(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	tasksDir := filepath.Join(state, "loom", "tasks")
	good := filepath.Join(tasksDir, "t-good")
	broken := filepath.Join(tasksDir, "t-broken")
	for _, dir := range []string{good, broken} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	meta := providers.TaskMeta{ID: "t-good", Name: "好任务", Status: providers.TaskDone,
		Outcome: providers.OutcomeReportedDone, Created: time.Now().UTC(), Finished: ptr(time.Now().UTC())}
	raw, _ := json.Marshal(meta)
	if err := os.WriteFile(filepath.Join(good, "meta.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "meta.json"), []byte(`{"id":`), 0600); err != nil {
		t.Fatal(err)
	}
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", bodyTarget(f.url+"/hook", KindJSON, EventTaskDone))
	h.s.started = time.Now().Add(-time.Hour)
	h.s.PollTasksOnce()
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventTaskDone || !strings.Contains(fmt.Sprint(c.raw["title"]), "好任务") {
		t.Fatalf("valid task notification lost: %s", c.body)
	}
}

// fakeAgentSource stands in for server.OnAgentNotification: it keeps the handler the
// Service subscribes with, so a test can deliver the hub's snapshot.
type fakeAgentSource struct {
	mu      sync.Mutex
	handler func(ws, run, state string, at time.Time, evidence AgentStateEvidence)
	subs    int
}

func (f *fakeAgentSource) OnAgentNotification(fn func(ws, run, state string, at time.Time, evidence AgentStateEvidence)) func() {
	f.mu.Lock()
	f.handler = fn
	f.subs++
	f.mu.Unlock()
	return func() {}
}

func (f *fakeAgentSource) deliver(ws, run, state string, at time.Time) {
	f.mu.Lock()
	fn := f.handler
	f.mu.Unlock()
	fn(ws, run, state, at, AgentStateEvidence{})
}

// The Agent stream is only subscribed once a target exists. A daemon that ran
// for days without one must treat the states already there when the first
// target is configured as the baseline, not as events that just happened.
func TestFirstTargetDoesNotReceiveStatesThatAlreadyExisted(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	src := &fakeAgentSource{}
	h.s.Start(src, nil)
	if src.subs != 0 {
		t.Fatal("subscribed without any target")
	}
	// Three days pass without a target; an Agent has been waiting since the
	// first of them.
	waitingSince := h.now().Add(24 * time.Hour)
	h.advance(72 * time.Hour)
	h.targets(t, "", target(f.url+"/hook", KindJSON, AllEvents...))
	if src.subs != 1 {
		t.Fatalf("the first target did not subscribe: %d", src.subs)
	}
	// The hub's snapshot for the new subscriber.
	src.deliver("ws1", "run1", "waiting", waitingSince)
	src.deliver("ws1", "run2", "error", waitingSince)
	waitNone(t, f.ch, 150*time.Millisecond)
	if got := f.count(); got != 0 {
		t.Fatalf("the first target received %d states that existed before it was configured", got)
	}
	// What happens after the configuration is sent.
	h.advance(time.Minute)
	src.deliver("ws1", "run1", "working", h.now())
	src.deliver("ws1", "run1", "waiting", h.now())
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventAgentQuestion || c.raw["run"] != "run1" {
		t.Fatalf("a question after the configuration: %s", c.body)
	}
	src.deliver("ws1", "run3", "error", h.now()) // a new Agent failing is an event too
	c = waitOne(t, f.ch)
	if c.raw["event"] != EventAgentError || c.raw["run"] != "run3" {
		t.Fatalf("an error after the configuration: %s", c.body)
	}
}

// Review L2: an Agent waiting without a structured question (a permission
// prompt) must not send its state label as the body under a title that
// already says 「等你回答」.
func TestQuestionWithoutTextDoesNotRepeatTheStateLabel(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, func(o *Options) {
		o.AgentInfo = func(run string) (AgentInfo, bool) {
			return AgentInfo{WS: "ws1", WSName: "演示工作区", Run: run, Title: "完成登录页", Terminal: "term-" + run, Text: "等你回答"}, true
		}
	})
	req := target(f.url+"/hook", KindJSON, EventAgentQuestion)
	req.IncludeBody = ptr(true)
	h.targets(t, "", req)
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "waiting", h.now())
	c := waitOne(t, f.ch)
	title, _ := c.raw["title"].(string)
	if !strings.Contains(title, "等你回答") || c.raw["body"] != "问题内容见终端" {
		t.Fatalf("title %q body %q", title, c.raw["body"])
	}
}

// FT139-02: a clicked SCM build that ends is pushed off the machine by loomd
// itself (the page may be closed): failures and timeouts under scm.result,
// a pass only to targets that chose scm.passed. The text is masked before it
// is cut, a build is sent once, and one failed post is retried.
func TestSCMResultIsPushedOnceMaskedAndRetried(t *testing.T) {
	f := newFake(t)
	f.mu.Lock()
	f.status, f.failFor = http.StatusBadGateway, 1 // the first post fails
	f.mu.Unlock()
	h := fakeHarness(t, f, nil)
	failed := target(f.url+"/failed", KindJSON, EventSCMResult)
	failed.IncludeBody = ptr(true)
	h.targets(t, "", failed, target(f.url+"/passed", KindJSON, EventSCMPassed))
	b := func(id, state, source, err string) SCMBuild {
		return SCMBuild{ID: id, WS: "ws1", Repo: "ad/pack", Branch: "fix-card", Version: "1.0.0.7", State: state, Source: source, Error: err}
	}
	// The first snapshot (a loomd restart) says nothing about what already ended.
	h.s.HandleSCMBuilds([]SCMBuild{b("old", "failed", "", "x"), b("b1", "building", "", ""), b("a1", "building", "agent", ""), b("b2", "building", "", "")})
	waitNone(t, f.ch, 100*time.Millisecond)
	secret := "SCM 编译失败（build_failed）：拉取 https://x.test/a?token=abcdef0123456789 失败\n第二行"
	end := []SCMBuild{b("old", "failed", "", "x"), b("b1", "failed", "", secret), b("a1", "failed", "agent", "y"), b("b2", "building", "", "")}
	h.s.HandleSCMBuilds(end)
	h.s.HandleSCMBuilds(end) // the same state again
	first := waitOne(t, f.ch)
	h.advanceUntil(t, "SCM 重试", func() bool { return f.count() >= 2 })
	retry := waitOne(t, f.ch)
	if first.raw["event"] != EventSCMResult || retry.raw["event"] != EventSCMResult || fmt.Sprint(retry.raw["title"]) != "Argo · SCM ad/pack · fix-card 编译失败" {
		t.Fatalf("failure payloads: %s / %s", first.body, retry.body)
	}
	if body := fmt.Sprint(retry.raw["body"]); !strings.Contains(body, "1.0.0.7") || strings.Contains(body, "abcdef0123456789") || strings.Contains(body, "第二行") {
		t.Fatalf("body not masked to its first line: %q", body)
	}
	waitNone(t, f.ch, 200*time.Millisecond) // once; the Agent's own build is not this event
	h.s.HandleSCMBuilds([]SCMBuild{b("b2", "ok", "", "")})
	if c := waitOne(t, f.ch); c.raw["event"] != EventSCMPassed || !strings.HasSuffix(fmt.Sprint(c.raw["title"]), "编译通过") {
		t.Fatalf("pass payload: %s", c.body)
	}
	waitNone(t, f.ch, 100*time.Millisecond)
}

// BG225-01: SubscribeBuilds merges changes, so a clicked build can start
// and end between two snapshots (a trigger that fails at once). It is new
// to this service, ended, and started after the subscription: sent once.
// A build that ended before the subscription started is still not replayed.
func TestSCMResultForABuildThatEndedBetweenSnapshots(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", target(f.url+"/failed", KindJSON, EventSCMResult))
	b := func(id, state string, started time.Time) SCMBuild {
		return SCMBuild{ID: id, WS: "ws1", Repo: "ad/pack", Branch: "f", State: state, Error: "SCM 触发失败", Started: started}
	}
	before := h.now().Add(-time.Minute)
	h.s.HandleSCMBuilds([]SCMBuild{b("old", "failed", before)}) // primes
	h.s.HandleSCMBuilds([]SCMBuild{b("old", "failed", before), b("quick", "failed", h.now()), b("stale", "failed", before)})
	if c := waitOne(t, f.ch); !strings.Contains(fmt.Sprint(c.raw["title"]), "编译失败") {
		t.Fatalf("payload %s", c.body)
	}
	h.s.HandleSCMBuilds([]SCMBuild{b("old", "failed", before), b("quick", "failed", h.now()), b("stale", "failed", before)})
	waitNone(t, f.ch, 200*time.Millisecond) // once; the one started before the subscription is not sent
}

// FT14-01: the preview is the payload a target with these choices receives.
func TestPreview(t *testing.T) {
	h := newHarness(t, nil)
	for _, c := range []struct {
		name string
		req  PreviewRequest
		want []string
		not  []string
	}{
		{"lark bare", PreviewRequest{Kind: KindLark, Event: EventAgentQuestion}, []string{"Argo · Agent 等你回答"}, []string{"示例工作区", "token"}},
		{"lark body", PreviewRequest{Kind: KindLark, IncludeBody: true, Event: EventAgentQuestion}, []string{"Argo · 示例工作区 · 修复登录页报错 等你回答\n", "token=***"}, []string{"abc123"}},
		{"json error", PreviewRequest{Kind: KindJSON, IncludeBody: true, Event: EventAgentError}, []string{`"event": "agent.error"`, "Authorization: Bearer ***"}, []string{"abc123"}},
		{"stuck bare", PreviewRequest{Kind: KindLark, Event: EventAgentStuck}, []string{"Argo · Agent 疑似卡住"}, []string{"示例工作区", "go test"}},
		{"done body", PreviewRequest{Kind: KindJSON, IncludeBody: true, Event: EventAgentDone}, []string{"示例工作区 · 修复登录页报错 做完了", "token=***"}, []string{"abc123"}},
		{"task bare", PreviewRequest{Kind: KindJSON, Event: EventTaskDone}, []string{`"title": "Argo · 后台任务 完成了"`, `"body": ""`}, []string{"修复登录页报错"}},
		{"task question bare", PreviewRequest{Kind: KindLark, Event: EventTaskQuestion}, []string{"Argo · 后台任务 受阻"}, []string{"修复登录页报错", "token", "abc123", "等你回答"}},
		{"task question body", PreviewRequest{Kind: KindJSON, IncludeBody: true, Event: EventTaskQuestion}, []string{`"event": "task.question"`, "Argo · 修复登录页报错 受阻"}, []string{"示例工作区", "abc123", "task answer", "等你回答"}},
		{"scm result bare", PreviewRequest{Kind: KindLark, Event: EventSCMResult}, []string{"Argo · SCM example/app · fix-login 编译失败"}, []string{"1.0.0.1", "token", "abc123"}},
		{"scm result body", PreviewRequest{Kind: KindJSON, IncludeBody: true, Event: EventSCMResult}, []string{`"event": "scm.result"`, "Argo · SCM example/app · fix-login 编译失败", "1.0.0.1：拉取 https://scm.example.com?token=*** 失败"}, []string{"abc123"}},
		{"scm passed bare", PreviewRequest{Kind: KindLark, Event: EventSCMPassed}, []string{"Argo · SCM example/app · fix-login 编译通过"}, []string{"1.0.0.1", "："}},
		{"scm passed body", PreviewRequest{Kind: KindJSON, IncludeBody: true, Event: EventSCMPassed}, []string{`"event": "scm.passed"`, "Argo · SCM example/app · fix-login 编译通过", `"body": "1.0.0.1"`}, []string{"1.0.0.1："}},
		{"digest bare", PreviewRequest{Kind: KindLark, Event: EventDigest}, []string{"Argo 每日回顾 · ", "\n完成 1"}, []string{"修复登录页报错"}},
		{"digest card", PreviewRequest{Kind: KindLark, IncludeBody: true, Event: EventDigest}, []string{"**修复登录页报错**"}, nil},
	} {
		v, err := h.s.Preview(c.req)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		for _, w := range c.want {
			if !strings.Contains(v.Text, w) {
				t.Errorf("%s: text lacks %q:\n%s", c.name, w, v.Text)
			}
		}
		for _, n := range c.not {
			if strings.Contains(v.Text, n) {
				t.Errorf("%s: text has %q:\n%s", c.name, n, v.Text)
			}
		}
	}
	// Exhaustive check: every selectable event in AllEvents + EventDigest must
	// render cleanly across both KindLark/KindJSON and IncludeBody false/true.
	allPreviewEvents := append(append([]string(nil), AllEvents...), EventDigest)
	for _, ev := range allPreviewEvents {
		for _, kind := range []string{KindLark, KindJSON} {
			for _, inc := range []bool{false, true} {
				v, err := h.s.Preview(PreviewRequest{Kind: kind, IncludeBody: inc, Event: ev})
				if err != nil {
					t.Fatalf("Preview(%s, %s, includeBody=%v): %v", ev, kind, inc, err)
				}
				if v.Event != ev || strings.TrimSpace(v.Text) == "" || v.Payload == nil {
					t.Fatalf("Preview(%s, %s, includeBody=%v) empty result: %+v", ev, kind, inc, v)
				}
			}
		}
	}
	// Signing is named, never computed; bad input is a 400.
	v, _ := h.s.Preview(PreviewRequest{Kind: KindLark, Signed: true, Event: EventTaskFailed})
	if p := v.Payload.(map[string]any); p["sign"] != "（发送时按签名密钥计算）" {
		t.Fatalf("signed preview = %#v", p)
	}
	mux := http.NewServeMux()
	h.s.Register(mux)
	for _, body := range []string{`{"kind":"lark","event":"nope"}`, `{"kind":"x","event":"task.done"}`, `{"kind":"json","event":"task.done","url":"https://x"}`} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/notify/preview", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s → %d", body, rec.Code)
		}
	}
}

// FT18-01: a per-Agent level only narrows a shared target. 「只在需要我时通知」
// drops the run's task.done and keeps failures; 「做完也通知我」 adds nothing to
// a target that did not choose task.done.
func TestAgentLevelNarrowsSharedTargets(t *testing.T) {
	level := ""
	f := newFake(t)
	h := fakeHarness(t, f, func(o *Options) {
		o.AgentInfo = func(run string) (AgentInfo, bool) { return AgentInfo{WS: "ws1", Run: run, Notify: level}, true }
	})
	h.targets(t, "", target(f.url, KindJSON, EventTaskDone, EventTaskFailed), target(f.url, KindJSON, EventTaskFailed))
	task := providers.TaskMeta{ID: "t1", Run: "run1", Name: "x"}
	for _, c := range []struct {
		level, event string
		want         int
	}{
		{"", EventTaskDone, 1}, {model.NotifyNeeds, EventTaskDone, 0}, {model.NotifyNeeds, EventTaskFailed, 2}, {model.NotifyAll, EventTaskDone, 1},
	} {
		level = c.level
		h.s.onTask(task, c.event)
		for i := 0; i < c.want; i++ {
			if got := waitOne(t, f.ch); got.raw["event"] != c.event {
				t.Fatalf("%q/%s: got %s", c.level, c.event, got.body)
			}
		}
		waitNone(t, f.ch, 100*time.Millisecond)
	}
}

// FT132-01 ③: an Agent waiting in the Mac's browser is not a question the
// webhook's reader can answer: the title says where it waits and the body
// sends the user back to the Mac, with only the Agent's own request.
func TestBrowserAskSendsTheUserBackToTheMac(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, func(o *Options) {
		o.AgentInfo = func(run string) (AgentInfo, bool) {
			return AgentInfo{WS: "ws1", WSName: "支付", Run: run, Title: "修复登录", Question: "等你在浏览器里操作：请完成登录", Browser: run == "run-browser"}, true
		}
	})
	req := target(f.url+"/hook", KindJSON, EventAgentQuestion)
	req.IncludeBody = ptr(true)
	h.targets(t, "", req)
	h.s.HandleAgentState("ws1", "run-browser", "working", h.now())
	h.s.HandleAgentState("ws1", "run-browser", "waiting", h.now())
	c := waitOne(t, f.ch)
	if title, _ := c.raw["title"].(string); !strings.Contains(title, "在浏览器里等你") || strings.Contains(title, "等你回答") {
		t.Fatalf("title %q", title)
	}
	if body, _ := c.raw["body"].(string); !strings.Contains(body, "请完成登录") || !strings.Contains(body, "回到 Mac") {
		t.Fatalf("body %q", body)
	}
	h.s.HandleAgentState("ws1", "run-plain", "working", h.now())
	h.s.HandleAgentState("ws1", "run-plain", "waiting", h.now())
	if title, _ := waitOne(t, f.ch).raw["title"].(string); !strings.Contains(title, "等你回答") {
		t.Fatalf("an ordinary question changed: %q", title)
	}
}

// FT104-03 ①: an Agent that asked without stopping is still working. The
// title says so, and it is pushed only while the user is away, even to a
// target that also sends while the user is here (the lower level).
func TestAsyncQuestionSaysTheAgentKeepsWorkingAndWaitsForAway(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, func(o *Options) {
		o.AgentInfo = func(run string) (AgentInfo, bool) {
			return AgentInfo{WS: "ws1", WSName: "支付", Run: run, Title: "修模板", Question: "421 对应的模板 ID 是多少？", Async: strings.HasPrefix(run, "async")}, true
		}
	})
	h.targets(t, "", target(f.url+"/hook", KindJSON, EventAgentQuestion)) // onlyWhenAway off
	ask := func(run string) {
		h.s.HandleAgentState("ws1", run, "working", h.now())
		h.s.HandleAgentState("ws1", run, "waiting", h.now())
	}
	h.s.Present()
	ask("async-here")
	waitNone(t, f.ch, 150*time.Millisecond)
	ask("sync-here")
	if title, _ := waitOne(t, f.ch).raw["title"].(string); !strings.Contains(title, "等你回答") {
		t.Fatalf("an ordinary question changed: %q", title)
	}
	h.s.Leave()
	ask("async-away")
	if title, _ := waitOne(t, f.ch).raw["title"].(string); !strings.Contains(title, "问了一个问题，但没停下，还在继续做") || strings.Contains(title, "等你回答") {
		t.Fatalf("title %q", title)
	}
}

// The budget guard's crossing event uses the same fan-out as every Agent
// notice; a needs-only level never mutes it (it may need the user's hand).
func TestAgentBudgetEventReachesTargets(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", target(f.url+"/hook", KindJSON, EventAgentBudget))
	h.s.AgentBudget("ws1", "run1", "已运行 31 分钟，超过 30 分钟预算")
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventAgentBudget || c.raw["run"] != "run1" || c.raw["ws"] != "ws1" {
		t.Fatalf("budget message: %s", c.body)
	}
	if title, _ := c.raw["title"].(string); !strings.Contains(title, "超出预算") {
		t.Fatalf("title = %q", title)
	}
	if !SharedAllows(model.NotifyNeeds, EventAgentBudget) {
		t.Fatal("只在需要我时通知 muted a budget crossing")
	}
}

func TestTaskSourceFastPathPendingAndInvalidation(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	tasksDir := filepath.Join(state, "loom", "tasks")
	doneDir := filepath.Join(tasksDir, "t-done")
	if err := os.MkdirAll(doneDir, 0700); err != nil {
		t.Fatal(err)
	}
	oldAt := time.Now().UTC().Add(-2 * time.Hour)
	b, _ := json.Marshal(providers.TaskMeta{
		ID: "t-done", Name: "旧任务", Status: providers.TaskDone,
		Outcome: providers.OutcomeReportedDone, Created: oldAt, Finished: &oldAt,
	})
	if err := os.WriteFile(filepath.Join(doneDir, "meta.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	// Also prepare an empty task directory without meta.json yet (pending).
	pendDir := filepath.Join(tasksDir, "t-pend")
	if err := os.MkdirAll(pendDir, 0700); err != nil {
		t.Fatal(err)
	}
	// Backdate tasksDir mtime past taskDirMtimeGuard so subsequent polls enter the fast path.
	past := time.Now().Add(-5 * time.Second)
	if err := os.Chtimes(tasksDir, past, past); err != nil {
		t.Fatal(err)
	}

	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", bodyTarget(f.url+"/hook", KindJSON, EventTaskDone))
	h.s.started = time.Now().Add(-time.Minute)
	if h.s.opts.Tasks != nil {
		t.Fatal("expected default s.opts.Tasks to stay nil")
	}

	h.s.PollTasksOnce()
	waitNone(t, f.ch, 80*time.Millisecond)
	h.s.taskMu.Lock()
	gen1, set1 := h.s.taskGen, h.s.taskGenSet
	h.s.taskMu.Unlock()
	if !set1 {
		t.Fatal("expected taskGenSet after first poll")
	}

	// Publish meta.json inside the already-tracked pending directory without touching tasksDir mtime.
	nowAt := time.Now().UTC()
	pb, _ := json.Marshal(providers.TaskMeta{
		ID: "t-pend", Name: "新落盘任务", Status: providers.TaskDone,
		Outcome: providers.OutcomeReportedDone, Created: nowAt, Finished: &nowAt,
	})
	if err := os.WriteFile(filepath.Join(pendDir, "meta.json"), pb, 0600); err != nil {
		t.Fatal(err)
	}
	h.s.PollTasksOnce()
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventTaskDone || !strings.Contains(fmt.Sprint(c.raw["title"]), "新落盘任务") {
		t.Fatalf("pending task did not trigger after meta.json publication: %s", c.body)
	}

	// Now active, broken, and pending are all empty: idle fast path should do zero allocs and keep generation stable.
	h.s.taskMu.Lock()
	gen2 := h.s.taskGen
	h.s.taskMu.Unlock()
	if gen2 <= gen1 {
		t.Fatalf("expected gen to advance: %d -> %d", gen1, gen2)
	}
	h.s.PollTasksOnce()
	h.s.taskMu.Lock()
	gen3 := h.s.taskGen
	h.s.taskMu.Unlock()
	if gen3 != gen2 {
		t.Fatalf("idle fast path changed gen: %d -> %d", gen2, gen3)
	}

	// statefile.TextRewritten must invalidate taskSrc so the next poll forces a full scan.
	statefile.TextRewritten()
	h.s.taskSrc.mu.Lock()
	forced := h.s.taskSrc.forceFull
	h.s.taskSrc.mu.Unlock()
	if !forced {
		t.Fatal("statefile.TextRewritten did not set forceFull on taskSrc")
	}
	h.s.PollTasksOnce()
	h.s.taskSrc.mu.Lock()
	forcedAfter := h.s.taskSrc.forceFull
	h.s.taskSrc.mu.Unlock()
	if forcedAfter {
		t.Fatal("forceFull was not cleared after full scan")
	}
}

func TestTaskSourceConvergesEndedRaceCheckWhenRunnerExitsWithoutTouchingMeta(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	tasksDir := filepath.Join(state, "loom", "tasks")
	dirA := filepath.Join(tasksDir, "r-die-a")
	dirB := filepath.Join(tasksDir, "r-die-b")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}

	cmd := exec.Command("sh", "-c", "read _")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	start := providers.ProcessStart(pid)
	if start == "" {
		t.Skip("ProcessStart unavailable on this platform")
	}

	now := time.Now().UTC()
	members := []string{"a", "b"}
	metaA := providers.TaskMeta{
		ID: "r-die-a", Name: "r-die/a", Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone,
		ProtocolVersion: providers.TaskProtocolVersion,
		Created:         now, Finished: &now,
		Coordination: &providers.TaskCoordination{NativeComplete: true},
		Report:       &providers.TaskReport{Status: "done", Summary: "ok", Verified: []providers.VerifiedStep{{Cmd: "go test", OK: true}}},
		Check:        &providers.TaskCheck{State: providers.CheckStatePassed, Command: "go test"},
		Race:         &providers.TaskRace{ID: "r-die", Member: "a", Members: members, Check: "go test"},
	}
	metaB := providers.TaskMeta{
		ID: "r-die-b", Name: "r-die/b", Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone,
		ProtocolVersion: providers.TaskProtocolVersion,
		Created:         now, Finished: &now,
		Coordination: &providers.TaskCoordination{NativeComplete: true},
		Report:       &providers.TaskReport{Status: "done", Summary: "ok", Verified: []providers.VerifiedStep{{Cmd: "go test", OK: true}}},
		RunnerPID:    pid, RunnerStart: start,
		Check: &providers.TaskCheck{State: providers.CheckStateRunning, Command: "go test"},
		Race:  &providers.TaskRace{ID: "r-die", Member: "b", Members: members, Check: "go test"},
	}
	rawA, _ := json.Marshal(metaA)
	rawB, _ := json.Marshal(metaB)
	if err := os.WriteFile(filepath.Join(dirA, "meta.json"), rawA, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "meta.json"), rawB, 0600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-5 * time.Second)
	if err := os.Chtimes(tasksDir, past, past); err != nil {
		t.Fatal(err)
	}

	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", bodyTarget(f.url+"/hook", KindJSON, EventTaskDone, EventTaskFailed))
	h.s.started = time.Now().Add(-time.Hour)

	// While runner is alive, member b's check is still running: no race summary yet.
	h.s.PollTasksOnce()
	waitNone(t, f.ch, 100*time.Millisecond)
	h.s.taskSrc.mu.Lock()
	_, activeB := h.s.taskSrc.active["r-die-b"]
	h.s.taskSrc.mu.Unlock()
	if !activeB {
		t.Fatal("expected ended race task with unsettled check to stay in taskSrc.active")
	}

	// Runner exits without touching meta.json: fast path must detect CheckSettled flip and emit summary.
	_ = stdin.Close()
	_ = cmd.Wait()
	h.s.PollTasksOnce()
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventTaskDone || !strings.Contains(fmt.Sprint(c.raw["title"]), "同题对比 r-die") {
		t.Fatalf("race summary after runner exit: %s", c.body)
	}
	h.s.taskSrc.mu.Lock()
	_, activeAfter := h.s.taskSrc.active["r-die-b"]
	h.s.taskSrc.mu.Unlock()
	if activeAfter {
		t.Fatal("settled race task remained in taskSrc.active")
	}
}

func TestWebhookClientDoesNotFollowRedirects(t *testing.T) {
	t.Run("default client rejects 301 and 302 without following GET or marking sent", func(t *testing.T) {
		var destHits atomic.Int32
		dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			destHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer dest.Close()

		var status atomic.Int32
		status.Store(http.StatusFound)
		src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, dest.URL+"/login", int(status.Load()))
		}))
		defer src.Close()

		// Leave o.Client == nil to exercise notify.New's default client.
		h := newHarness(t, func(o *Options) {
			o.OutboxTTL = 80 * time.Millisecond
			o.RetryDelays = []time.Duration{time.Millisecond}
			o.MaxRetryDelay = 2 * time.Millisecond
		})
		view := h.targets(t, "", target(src.URL+"/hook", KindJSON, EventAgentQuestion))
		id := view.Targets[0].ID

		for _, code := range []int{http.StatusMovedPermanently, http.StatusFound} {
			status.Store(int32(code))
			res, err := h.s.Test(id)
			if err == nil || res.OK || res.Status != code {
				t.Fatalf("HTTP %d Test = (%+v, %v), want failure with status %d", code, res, err, code)
			}
			if destHits.Load() != 0 {
				t.Fatalf("HTTP %d followed redirect to destination (%d hits)", code, destHits.Load())
			}
		}

		// Outbox delivery must never mark a redirected POST as sent.
		status.Store(http.StatusFound)
		h.s.HandleAgentState("ws1", "run-redir", "working", h.now())
		h.s.HandleAgentState("ws1", "run-redir", "waiting", h.now())
		h.advanceUntil(t, "重定向投递超时失败", func() bool {
			return len(h.s.History("", outboxFailed, 0, time.Time{}).Records) == 1
		})
		if sent := h.s.History("", outboxSent, 0, time.Time{}).Records; len(sent) != 0 {
			t.Fatalf("redirected outbox delivery marked sent: %+v", sent)
		}
		if failed := h.s.History("", outboxFailed, 0, time.Time{}).Records; len(failed) != 1 || failed[0].StatusCode != http.StatusFound {
			t.Fatalf("failed record = %+v, want status 302", failed)
		}
		if destHits.Load() != 0 {
			t.Fatalf("outbox delivery followed redirect (%d hits)", destHits.Load())
		}
	})

	t.Run("custom TLS client rejects 307 and 308 HTTPS-to-HTTP downgrade without mutating caller", func(t *testing.T) {
		var destHits atomic.Int32
		plainDest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			destHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
		}))
		defer plainDest.Close()

		var status atomic.Int32
		status.Store(http.StatusTemporaryRedirect)
		tlsSrc := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", plainDest.URL+"/steal")
			w.WriteHeader(int(status.Load()))
		}))
		defer tlsSrc.Close()

		callerClient := tlsSrc.Client()
		if callerClient.CheckRedirect != nil {
			t.Fatal("expected httptest TLS client to start with nil CheckRedirect")
		}
		h := newHarness(t, func(o *Options) {
			o.Client = callerClient
			o.OutboxTTL = 80 * time.Millisecond
			o.RetryDelays = []time.Duration{time.Millisecond}
			o.MaxRetryDelay = 2 * time.Millisecond
		})
		if callerClient.CheckRedirect != nil {
			t.Fatal("notify.New mutated caller's *http.Client.CheckRedirect")
		}

		view := h.targets(t, "",
			TargetRequest{
				Name: "飞书", Kind: KindLark, URL: tlsSrc.URL + "/open-apis/bot/v2/hook/tok",
				Secret: ptr("signing-secret"), Events: []string{EventAgentQuestion},
				IncludeBody: ptr(true), OnlyWhenAway: ptr(false), Enabled: ptr(true),
			},
			target(tlsSrc.URL+"/hook", KindJSON, EventAgentQuestion),
		)

		for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			status.Store(int32(code))
			for _, tgt := range view.Targets {
				res, err := h.s.Test(tgt.ID)
				if err == nil || res.OK || res.Status != code {
					t.Fatalf("kind=%s HTTP %d Test = (%+v, %v), want failure with status %d", tgt.Kind, code, res, err, code)
				}
			}
			if destHits.Load() != 0 {
				t.Fatalf("HTTP %d downgraded HTTPS POST to plaintext HTTP (%d hits)", code, destHits.Load())
			}
		}

		status.Store(http.StatusTemporaryRedirect)
		h.s.HandleAgentState("ws1", "run-downgrade", "working", h.now())
		h.s.HandleAgentState("ws1", "run-downgrade", "waiting", h.now())
		h.advanceUntil(t, "307 投递超时失败", func() bool {
			return len(h.s.History("", outboxFailed, 0, time.Time{}).Records) == 2
		})
		if sent := h.s.History("", outboxSent, 0, time.Time{}).Records; len(sent) != 0 {
			t.Fatalf("307 outbox delivery marked sent: %+v", sent)
		}
		if destHits.Load() != 0 {
			t.Fatalf("307 outbox delivery hit plaintext destination (%d hits)", destHits.Load())
		}
	})
}

func TestWebhookErrorResponsesScrubCredentialsAcrossOutputs(t *testing.T) {
	const (
		customPath    = "/custom-hook/path-secret-999"
		botToken      = "secret-bot-token-xyz"
		querySecret   = "qsec_short_42"
		signingSecret = "sign-secret-short"
		bearerSecret  = "abcdefghijklmnopqrstuvwxyz123456"
	)

	assertNoLeaks := func(t *testing.T, label, text string, forbidden []string) {
		t.Helper()
		for _, bad := range forbidden {
			if strings.Contains(text, bad) {
				t.Fatalf("%s leaked %q in: %q", label, bad, text)
			}
		}
	}

	t.Run("KindJSON scrubs path, query, full URL, secret, ANSI-split path, and Bearer past clip boundary", func(t *testing.T) {
		var bodyText atomic.Value
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(bodyText.Load().(string)))
		}))
		defer srv.Close()

		fullURL := srv.URL + customPath + "?sig=" + querySecret
		bodyText.Store("Cannot POST \x1b[31m/custom-hook/\x1b[0mpath-secret-999 url=" + fullURL + " q=sig=" + querySecret + " sec=" + signingSecret)

		h := newHarness(t, func(o *Options) {
			o.Client = srv.Client()
			o.OutboxTTL = 20 * time.Millisecond
			o.RetryDelays = []time.Duration{time.Millisecond}
			o.MaxRetryDelay = time.Millisecond
		})
		view := h.targets(t, "", TargetRequest{
			Name: "通用钩子", Kind: KindJSON, URL: fullURL, Secret: ptr(signingSecret),
			Events: []string{EventAgentQuestion}, IncludeBody: ptr(true), OnlyWhenAway: ptr(false), Enabled: ptr(true),
		})
		id := view.Targets[0].ID

		forbidden := []string{
			"path-secret-999",
			customPath,
			querySecret,
			signingSecret,
			bearerSecret,
			"Bearer abc",
		}

		// 1) Synchronous Test() and consecutive failures to trigger HealthWarnings().
		for i := 0; i < FailWarnAfter; i++ {
			res, err := h.s.Test(id)
			if err == nil || res.OK {
				t.Fatalf("attempt %d: expected failure, got (%+v, %v)", i, res, err)
			}
			assertNoLeaks(t, "Test().Reason", res.Reason, forbidden)
			assertNoLeaks(t, "Test() err", err.Error(), forbidden)
		}

		// 2) Mask-before-clip: Bearer token straddling the 200-rune clip boundary must be fully masked before clipping.
		bodyText.Store(strings.Repeat("a", 190) + " Bearer " + bearerSecret)
		res, err := h.s.Test(id)
		if err == nil || res.OK {
			t.Fatalf("clip boundary Test = (%+v, %v), want failure", res, err)
		}
		assertNoLeaks(t, "clip-boundary Test().Reason", res.Reason, forbidden)
		if !strings.Contains(res.Reason, "Bearer ***") {
			t.Fatalf("expected masked Bearer in clipped reason: %q", res.Reason)
		}

		// 3) Outbox delivery, History(), Status(), HealthWarnings(), and SendDigest() + logs.
		bodyText.Store("Cannot POST " + customPath + "?sig=" + querySecret + " sec=" + signingSecret + " Bearer " + bearerSecret)
		h.s.HandleAgentState("ws1", "run-json-err", "working", h.now())
		h.s.HandleAgentState("ws1", "run-json-err", "waiting", h.now())
		h.advanceUntil(t, "outbox 记录失败", func() bool {
			return len(h.s.History("", outboxFailed, 0, time.Time{}).Records) == 1
		})

		digestRes := h.s.SendDigest([]string{id}, DigestMessage{Title: "日报", Markdown: "m", Plain: "p"})
		if len(digestRes) != 1 || digestRes[0].OK {
			t.Fatalf("SendDigest = %+v, want failure", digestRes)
		}
		assertNoLeaks(t, "SendDigest().Error", digestRes[0].Error, forbidden)
		assertNoLeaks(t, "logs", h.logsString(), forbidden)

		outboxBytes, err := os.ReadFile(h.s.opts.OutboxFile)
		if err != nil {
			t.Fatal(err)
		}
		assertNoLeaks(t, "notify-outbox.json", string(outboxBytes), forbidden)

		histJSON, _ := json.Marshal(h.s.History("", "", 0, time.Time{}))
		assertNoLeaks(t, "History()", string(histJSON), forbidden)

		statusJSON, _ := json.Marshal(h.s.Status())
		assertNoLeaks(t, "Status()", string(statusJSON), forbidden)

		warnings := h.s.HealthWarnings()
		if len(warnings) != 1 {
			t.Fatalf("HealthWarnings() = %+v, want 1", warnings)
		}
		assertNoLeaks(t, "HealthWarnings()", warnings[0].Message, forbidden)
	})

	t.Run("KindLark scrubs r.Msg for code!=0 and JSON body for non-2xx without code", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "non-zero code echoes path, query, and secret in msg",
				status: http.StatusOK,
				body:   fmt.Sprintf(`{"code":19021,"msg":"bad hook /open-apis/bot/v2/hook/%s?k=%s secret=%s"}`, botToken, querySecret, signingSecret),
			},
			{
				name:   "non-2xx JSON without code echoes path, query, and secret",
				status: http.StatusNotFound,
				body:   fmt.Sprintf(`{"error":"Cannot POST /open-apis/bot/v2/hook/%s?k=%s","secret":%q}`, botToken, querySecret, signingSecret),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				h := newHarness(t, func(o *Options) {
					o.Client = srv.Client()
					o.OutboxTTL = 20 * time.Millisecond
					o.RetryDelays = []time.Duration{time.Millisecond}
					o.MaxRetryDelay = time.Millisecond
				})
				fullURL := srv.URL + "/open-apis/bot/v2/hook/" + botToken + "?k=" + querySecret
				view := h.targets(t, "", TargetRequest{
					Name: "飞书", Kind: KindLark, URL: fullURL, Secret: ptr(signingSecret),
					Events: []string{EventAgentQuestion}, IncludeBody: ptr(true), OnlyWhenAway: ptr(false), Enabled: ptr(true),
				})
				id := view.Targets[0].ID

				forbidden := []string{botToken, querySecret, signingSecret}

				for i := 0; i < FailWarnAfter; i++ {
					res, err := h.s.Test(id)
					if err == nil || res.OK {
						t.Fatalf("attempt %d: expected failure, got (%+v, %v)", i, res, err)
					}
					assertNoLeaks(t, "Test().Reason", res.Reason, forbidden)
				}

				h.s.HandleAgentState("ws1", "run-lark-err", "working", h.now())
				h.s.HandleAgentState("ws1", "run-lark-err", "waiting", h.now())
				h.advanceUntil(t, "飞书 outbox 失败", func() bool {
					return len(h.s.History("", outboxFailed, 0, time.Time{}).Records) == 1
				})

				digestRes := h.s.SendDigest([]string{id}, DigestMessage{Title: "日报", Markdown: "m", Plain: "p"})
				if len(digestRes) != 1 || digestRes[0].OK {
					t.Fatalf("SendDigest = %+v, want failure", digestRes)
				}
				assertNoLeaks(t, "SendDigest().Error", digestRes[0].Error, forbidden)
				assertNoLeaks(t, "logs", h.logsString(), forbidden)

				outboxBytes, err := os.ReadFile(h.s.opts.OutboxFile)
				if err != nil {
					t.Fatal(err)
				}
				assertNoLeaks(t, "notify-outbox.json", string(outboxBytes), forbidden)

				histJSON, _ := json.Marshal(h.s.History("", "", 0, time.Time{}))
				assertNoLeaks(t, "History()", string(histJSON), forbidden)

				statusJSON, _ := json.Marshal(h.s.Status())
				assertNoLeaks(t, "Status()", string(statusJSON), forbidden)

				warnings := h.s.HealthWarnings()
				if len(warnings) != 1 {
					t.Fatalf("HealthWarnings() = %+v, want 1", warnings)
				}
				assertNoLeaks(t, "HealthWarnings()", warnings[0].Message, forbidden)
			})
		}
	})

	t.Run("sanitizeErr and scrubTargetText scrub nested url.Error, userinfo, and encoded queries", func(t *testing.T) {
		tgt := Target{
			URL:    "https://hooks.example.com/custom-hook/path-secret-999?a=1&s=" + querySecret,
			Secret: signingSecret,
		}
		redirURL := "https://botuser:redirpass99@redir.example.com/redir-hook/rtok88?x=1&r=rsec77"
		nested := &url.Error{
			Op:  "Post",
			URL: redirURL,
			Err: errors.New("failed on " + redirURL + " path=/custom-hook/path-secret-999 sec=" + signingSecret + " pass=redirpass99 Bearer " + bearerSecret),
		}
		got := sanitizeErr(nested, tgt)
		assertNoLeaks(t, "sanitizeErr", got, []string{
			"path-secret-999",
			querySecret,
			signingSecret,
			"redirpass99",
			"rtok88",
			"rsec77",
			bearerSecret,
		})
		if !strings.Contains(got, "https://redir.example.com/…") {
			t.Fatalf("expected redacted host in sanitizeErr output: %q", got)
		}

		// JSON-escaped \/ paths, & JSON queries, and &amp; HTML queries are also scrubbed.
		jsonBody := `{"err":"\/custom-hook\/path-secret-999?a=1` + "\\u0026" + `s=` + querySecret + `","html":"a=1&amp;s=` + querySecret + `"}`
		scrubbed := scrubTargetText(jsonBody, tgt)
		assertNoLeaks(t, "scrubTargetText encoded", scrubbed, []string{"path-secret-999", querySecret})
	})
}
