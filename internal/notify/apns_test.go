package notify

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"loom/internal/auth"
	"loom/internal/gateway"
)

// Real HTTP/2 framing over an in-process pipe: no listener, APNs account,
// external network, running daemon or user device is involved.
func syntheticAPNS(t *testing.T, handler http.Handler) *APNSClient {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tr := &http2.Transport{DialTLSContext: func(ctx context.Context, network, address string, cfg *tls.Config) (net.Conn, error) {
		a, b := net.Pipe()
		go func() { defer b.Close(); (&http2.Server{}).ServeConn(b, &http2.ServeConnOpts{Handler: handler}) }()
		return a, nil
	}}
	t.Cleanup(tr.CloseIdleConnections)
	return &APNSClient{cfg: APNSConfig{KeyID: "TESTKEY123", TeamID: "TESTTEAM12", Topic: "dev.argo.ios", Environment: "sandbox"}, key: key, http: &http.Client{Transport: tr, Timeout: time.Second}}
}

func TestAPNSHTTP2JWTAndPrivatePayload(t *testing.T) {
	var c *APNSClient
	c = syntheticAPNS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.URL.Path != "/3/device/"+strings.Repeat("ab", 32) || r.Host != "api.sandbox.push.apple.com" {
			t.Error("wrong APNs route/protocol")
		}
		for k, v := range map[string]string{"apns-topic": "dev.argo.ios", "apns-push-type": "alert", "apns-expiration": "0", "apns-priority": "10"} {
			if r.Header.Get(k) != v {
				t.Errorf("header %s", k)
			}
		}
		parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "bearer "), ".")
		if len(parts) != 3 {
			t.Error("missing JWT")
			w.WriteHeader(400)
			return
		}
		decode := func(s string) []byte {
			b, err := base64.RawURLEncoding.DecodeString(s)
			if err != nil {
				t.Error(err)
			}
			return b
		}
		var h map[string]string
		var claims map[string]any
		json.Unmarshal(decode(parts[0]), &h)
		json.Unmarshal(decode(parts[1]), &claims)
		sig := decode(parts[2])
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if h["kid"] != "TESTKEY123" || h["alg"] != "ES256" || claims["iss"] != "TESTTEAM12" || len(sig) != 64 ||
			!ecdsa.Verify(&c.key.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
			t.Error("invalid provider JWT")
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "PRIVATE") || !strings.Contains(string(body), "Agent needs your reply.") || !strings.Contains(string(body), `"workspace":"w1"`) {
			t.Error("private text or bad route")
		}
		w.WriteHeader(200)
	}))
	d := &PushDevice{DeviceID: "dev1", HostID: "af761941-bb4e-4af8-b74b-66b4151358c0", RegistrationID: "r1", Token: strings.Repeat("ab", 32), Topic: c.cfg.Topic, Environment: c.cfg.Environment}
	status, _, err := c.send(context.Background(), d, Message{Event: EventAgentQuestion, Title: "PRIVATE", Body: "PRIVATE", WS: "w1", Run: "r1", EventID: "event1"}, time.Now())
	if err != nil || status != 200 {
		t.Fatalf("send: %d %v", status, err)
	}
	old := c.jwt
	if jwt, err := c.token(time.Unix(c.iat+1, 0)); err != nil || jwt != old {
		t.Fatal("JWT not reused")
	}
	if jwt, err := c.token(time.Unix(c.iat+41*60, 0)); err != nil || jwt == old {
		t.Fatal("JWT not rotated")
	}
	d.Environment = "production"
	if _, _, err := c.send(context.Background(), d, Message{}, time.Now()); err == nil {
		t.Fatal("accepted mismatched environment")
	}
}

func TestAPNSLoadLocalPrivateConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "apns.json")
	if c, err := LoadAPNS(path); c != nil || err != nil {
		t.Fatalf("absent: %v", err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	os.WriteFile(filepath.Join(dir, "key.p8"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600)
	cfg := APNSConfig{KeyID: "TESTKEY", TeamID: "TESTTEAM", KeyFile: "key.p8", Topic: "dev.argo.ios", Environment: "sandbox"}
	b, _ := json.Marshal(cfg)
	os.WriteFile(path, b, 0600)
	if c, err := LoadAPNS(path); err != nil || c == nil {
		t.Fatalf("load: %v", err)
	}
	os.Chmod(filepath.Join(dir, "key.p8"), 0644)
	if _, err := LoadAPNS(path); err == nil {
		t.Fatal("accepted public private key")
	}
	os.Chmod(filepath.Join(dir, "key.p8"), 0600)
	cfg.Environment = "typo"
	b, _ = json.Marshal(cfg)
	os.WriteFile(path, b, 0600)
	if _, err := LoadAPNS(path); err == nil {
		t.Fatal("guessed environment")
	}
}

func TestAPNSDeviceHandlersOutboxLifecycle(t *testing.T) {
	var responseMu sync.Mutex
	status := 503
	reason := `{"reason":"ServiceUnavailable"}`
	calls := 0
	c := syntheticAPNS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		responseMu.Lock()
		defer responseMu.Unlock()
		calls++
		w.WriteHeader(status)
		io.WriteString(w, reason)
	}))
	dir := t.TempDir()
	devices := gateway.OpenDevices(dir)
	device, token, err := devices.Add("synthetic phone", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	o := outboxOptions(dir, nil)
	o.InstallationKey = strings.Repeat("a", 64)
	o.APNS = c
	o.OutboxPoll = time.Hour
	o.VerifyDevice = func(id, token string) (bool, error) { _, ok, err := devices.Verify(id, token); return ok, err }
	o.DeviceActive = func(id string) (bool, error) {
		list, err := devices.List()
		for _, d := range list {
			if d.ID == id {
				return true, err
			}
		}
		return false, err
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mux := http.NewServeMux()
	s.Register(mux)
	guard := auth.New(o.InstallationKey, auth.MemorySessions(o.InstallationKey)).Wrap(mux)
	request := func(method, body, credential string, withBearer bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:25660/api/notify/device", strings.NewReader(body))
		if withBearer {
			r.Header.Set("Authorization", "Bearer "+o.InstallationKey)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Argo-Device-ID", device.ID)
		r.Header.Set("X-Argo-Device-Token", credential)
		w := httptest.NewRecorder()
		guard.ServeHTTP(w, r)
		return w
	}
	body := `{"token":"` + strings.Repeat("ab", 32) + `","environment":"sandbox","topic":"dev.argo.ios","hostID":"af761941-bb4e-4af8-b74b-66b4151358c0"}`
	for _, probe := range []struct {
		body, credential string
		bearer           bool
		code             int
	}{
		{body, token, false, 401}, {body, "wrong", true, 403},
		{strings.Replace(body, "sandbox", "production", 1), token, true, 400},
		{strings.Replace(body, "dev.argo.ios", "other.app", 1), token, true, 400},
		{strings.TrimSuffix(body, "}") + `,"deviceID":"other"}`, token, true, 400},
	} {
		if w := request("PUT", probe.body, probe.credential, probe.bearer); w.Code != probe.code {
			t.Fatalf("reject: %d %s", w.Code, w.Body.String())
		}
	}
	w := request("PUT", body, token, true)
	if w.Code != 200 {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	var registered map[string]any
	json.Unmarshal(w.Body.Bytes(), &registered)
	if strings.Contains(w.Body.String(), strings.Repeat("ab", 32)) || registered["deviceID"] != device.ID {
		t.Fatal("unsafe receipt")
	}
	if again := request("PUT", body, token, true); again.Body.String() != w.Body.String() {
		t.Fatal("registration not idempotent")
	}
	stop := func() Target {
		s.mu.Lock()
		tgt := s.cfg.Targets[len(s.cfg.Targets)-1]
		done := s.stopWorkerLocked(tgt.ID)
		s.mu.Unlock()
		if done != nil {
			<-done
		}
		return tgt
	}
	targetCount := func() int {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return len(s.cfg.Targets)
	}
	tgt := stop()
	if len(s.view().Targets) != 0 || len(s.ExportTargetOptions()) != 0 {
		t.Fatal("APNs leaked into generic targets")
	}
	if _, err := s.Preview(PreviewRequest{Kind: KindAPNS, Event: EventAgentQuestion}); err == nil {
		t.Fatal("generic preview accepted a private APNs target")
	}
	if _, err := s.SetTargets(nil, []TargetRequest{}); err != nil {
		t.Fatal(err)
	}
	if targetCount() != 1 {
		t.Fatal("webhook edit removed device")
	}
	s.dispatch(Message{Event: EventAgentQuestion, WS: "w1", Run: `external:["codex","session"]`})
	if len(s.History(tgt.ID, "", 10, time.Time{}).Records) != 0 {
		t.Fatal("queued an identity the phone cannot open")
	}
	m := Message{Event: EventAgentQuestion, Title: "PRIVATE", Body: "PRIVATE", WS: "w1", Run: "run1"}
	if err := s.dispatch(m); err != nil {
		t.Fatal(err)
	}
	record := s.History(tgt.ID, "", 10, time.Time{}).Records[0]
	if err := s.deliverRecord(tgt.ID, record.ID); err != nil {
		t.Fatal(err)
	}
	record = s.History(tgt.ID, "", 10, time.Time{}).Records[0]
	if record.Status != outboxPending || record.Attempts != 1 || record.NextAttempt.IsZero() {
		t.Fatal("503 was not scheduled for retry")
	}
	b, _ := os.ReadFile(o.OutboxFile)
	if strings.Contains(string(b), "PRIVATE") || strings.Contains(string(b), strings.Repeat("ab", 32)) {
		t.Fatal("outbox leaked private content")
	}
	rotated := request("PUT", strings.Replace(body, strings.Repeat("ab", 32), strings.Repeat("cd", 32), 1), token, true)
	if rotated.Code != 200 || rotated.Body.String() == w.Body.String() {
		t.Fatal("token rotation failed")
	}
	next := stop()
	if next.ID == tgt.ID || len(s.History(tgt.ID, "", 10, time.Time{}).Records) != 0 {
		t.Fatal("old token retained its queue")
	}
	if err := s.enqueue(tgt, m); err != nil {
		t.Fatal(err)
	}
	if len(s.History(tgt.ID, "", 10, time.Time{}).Records) != 0 {
		t.Fatal("stale dispatch recreated old records")
	}
	responseMu.Lock()
	status = 400
	reason = `{"reason":"BadDeviceToken"}`
	responseMu.Unlock()
	s.dispatch(m)
	record = s.History(next.ID, "", 10, time.Time{}).Records[0]
	if err := s.deliverRecord(next.ID, record.ID); err != nil {
		t.Fatal(err)
	}
	if targetCount() != 0 || len(s.History(next.ID, "", 10, time.Time{}).Records) != 0 {
		t.Fatal("invalid token was retained")
	}
	request("PUT", body, token, true)
	tgt = stop()
	s.dispatch(m)
	if err := devices.Revoke(device.ID); err != nil {
		t.Fatal(err)
	}
	record = s.History(tgt.ID, "", 10, time.Time{}).Records[0]
	responseMu.Lock()
	before := calls
	responseMu.Unlock()
	s.deliverRecord(tgt.ID, record.ID)
	responseMu.Lock()
	after := calls
	responseMu.Unlock()
	if after != before || targetCount() != 0 {
		t.Fatal("revoked pairing received a push")
	}
	device, token, err = devices.Add("new phone", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	request("PUT", body, token, true)
	stop()
	s.dispatch(m)
	if w := request("DELETE", "", token, true); w.Code != 200 {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if w := request("DELETE", "", token, true); w.Code != 200 {
		t.Fatal("delete not idempotent")
	}
	if targetCount() != 0 || len(s.History("", "", 100, time.Time{}).Records) != 0 {
		t.Fatal("unregistration left delivery state")
	}
}

func TestAPNSUnregisterWaitsForInflightAndStopsFutureDelivery(t *testing.T) {
	started, release := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	c := syntheticAPNS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { started <- struct{}{}; <-release; w.WriteHeader(200) }))
	dir := t.TempDir()
	o := outboxOptions(dir, nil)
	o.APNS = c
	o.InstallationKey = "test-installation"
	o.VerifyDevice = func(id, token string) (bool, error) { return id == "phone1" && token == "synthetic", nil }
	o.DeviceActive = func(string) (bool, error) { return true, nil }
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unblock(); s.Close() })
	mux := http.NewServeMux()
	s.Register(mux)
	request := func(method, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/notify/device", strings.NewReader(body))
		r.Header.Set("X-Argo-Device-ID", "phone1")
		r.Header.Set("X-Argo-Device-Token", "synthetic")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	body := `{"token":"` + strings.Repeat("ef", 32) + `","environment":"sandbox","topic":"dev.argo.ios","hostID":"af761941-bb4e-4af8-b74b-66b4151358c0"}`
	if w := request("PUT", body); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	m := Message{Event: EventAgentQuestion, WS: "w1", Run: "r1"}
	if err := s.dispatch(m); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("APNs did not start")
	}
	deleted := make(chan *httptest.ResponseRecorder, 1)
	go func() { deleted <- request("DELETE", "") }()
	select {
	case <-deleted:
		t.Fatal("unregister acknowledged during an in-flight send")
	case <-time.After(20 * time.Millisecond):
	}
	unblock()
	select {
	case w := <-deleted:
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unregister did not finish")
	}
	if err := s.dispatch(m); err != nil {
		t.Fatal(err)
	}
	if len(s.History("", "", 100, time.Time{}).Records) != 0 {
		t.Fatal("deleted device retained delivery state")
	}
	select {
	case <-started:
		t.Fatal("sent after unregister returned")
	default:
	}
}

func TestAPNSRotationStartsReplacementAfterOutboxWriteFailure(t *testing.T) {
	requests := make(chan string, 4)
	c := syntheticAPNS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		w.WriteHeader(200)
	}))
	dir := t.TempDir()
	o := outboxOptions(dir, nil)
	o.APNS = c
	o.InstallationKey = "test-installation"
	o.VerifyDevice = func(id, token string) (bool, error) { return id == "phone1" && token == "synthetic", nil }
	o.DeviceActive = func(string) (bool, error) { return true, nil }
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mux := http.NewServeMux()
	s.Register(mux)
	request := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPut, "/api/notify/device", strings.NewReader(body))
		r.Header.Set("X-Argo-Device-ID", "phone1")
		r.Header.Set("X-Argo-Device-Token", "synthetic")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	oldToken, newToken := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	body := `{"token":"` + oldToken + `","environment":"sandbox","topic":"dev.argo.ios","hostID":"af761941-bb4e-4af8-b74b-66b4151358c0"}`
	if w := request(body); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	s.mu.Lock()
	old := s.cfg.Targets[0]
	done := s.stopWorkerLocked(old.ID)
	s.mu.Unlock()
	if done != nil {
		<-done
	}
	if err := s.dispatch(Message{Event: EventAgentQuestion, WS: "w1", Run: "old"}); err != nil {
		t.Fatal(err)
	}

	recoverDisk := blockOutboxWrites(t, o.OutboxFile)
	rotated := strings.Replace(body, oldToken, newToken, 1)
	if w := request(rotated); w.Code != 500 {
		t.Fatalf("rotation with an undurable outbox purge = %d, want 500", w.Code)
	}
	s.mu.Lock()
	if len(s.cfg.Targets) != 1 || s.cfg.Targets[0].ID == old.ID {
		s.mu.Unlock()
		t.Fatal("config write did not install the rotated registration")
	}
	next := s.cfg.Targets[0]
	rt := s.runtime[next.ID]
	if rt == nil || rt.stop == nil {
		s.mu.Unlock()
		t.Fatal("rotation left the persisted registration without a delivery worker")
	}
	s.mu.Unlock()

	// Keep the replacement worker running. Its poll must flush the pending
	// record after recovery without another dispatch or a manual delivery.
	if err := s.dispatch(Message{Event: EventAgentQuestion, WS: "w1", Run: "new"}); err == nil {
		t.Fatal("dispatch hid the outbox write failure")
	}
	select {
	case path := <-requests:
		t.Fatalf("delivered %s while outbox persistence failed", path)
	case <-time.After(25 * time.Millisecond):
	}
	recoverDisk()
	retry := request(rotated)
	if retry.Code != 200 {
		t.Fatalf("idempotent retry = %d: %s", retry.Code, retry.Body.String())
	}
	var view struct {
		RegistrationID string `json:"registrationID"`
	}
	if err := json.Unmarshal(retry.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.RegistrationID != next.Push.RegistrationID {
		t.Fatalf("retry registration = %q, want %q", view.RegistrationID, next.Push.RegistrationID)
	}
	s.mu.Lock()
	current := s.cfg.Targets[0]
	currentRuntime := s.runtime[next.ID]
	hasWorker := currentRuntime != nil && currentRuntime.stop != nil
	s.mu.Unlock()
	if current.ID != next.ID || current.Push.RegistrationID != next.Push.RegistrationID || currentRuntime != rt || !hasWorker {
		t.Fatal("idempotent retry replaced the registration or stopped its worker")
	}

	select {
	case path := <-requests:
		if path != "/3/device/"+newToken {
			t.Fatalf("automatic delivery used stale token path %q", path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("replacement worker did not automatically deliver after disk recovery")
	}
	records := waitOutbox(t, s, 1, outboxSent)
	if records[0].Target != next.ID || records[0].Attempts != 1 {
		t.Fatalf("replacement did not send exactly once: %+v", records[0])
	}
	if len(s.History(old.ID, "", 10, time.Time{}).Records) != 0 {
		t.Fatal("old token retained delivery state")
	}
	select {
	case path := <-requests:
		t.Fatalf("stale or duplicate automatic delivery: %s", path)
	case <-time.After(25 * time.Millisecond):
	}
}

func TestAPNSPermanentErrorIsNotRetried(t *testing.T) {
	c := syntheticAPNS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		io.WriteString(w, `{"reason":"InvalidProviderToken"}`)
	}))
	dir := t.TempDir()
	o := outboxOptions(dir, nil)
	o.APNS = c
	o.DeviceActive = func(string) (bool, error) { return true, nil }
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	target := Target{ID: "apns-test", Name: "Argo iOS", Kind: KindAPNS, Enabled: true, Events: pushEvents,
		Push: &PushDevice{DeviceID: "phone1", HostID: "af761941-bb4e-4af8-b74b-66b4151358c0", RegistrationID: "r1", Token: strings.Repeat("ab", 32), Environment: "sandbox", Topic: "dev.argo.ios"}}
	s.mu.Lock()
	s.cfg.Targets = []Target{target}
	s.runtime[target.ID] = &targetRuntime{}
	s.mu.Unlock()
	s.HandleAgentState("w1", "r1", "working", s.now())
	s.HandleAgentState("w1", "r1", "waiting", s.now())
	s.HandleAgentState("w1", "r1", "waiting", s.now())
	records := s.History(target.ID, "", 100, time.Time{}).Records
	if len(records) != 1 {
		t.Fatalf("event dedup produced %d records", len(records))
	}
	if err := s.deliverRecord(target.ID, records[0].ID); err != nil {
		t.Fatal(err)
	}
	rec := s.History(target.ID, "", 100, time.Time{}).Records[0]
	if rec.Status != outboxFailed || !rec.NextAttempt.IsZero() || rec.Attempts != 1 {
		t.Fatal("permanent rejection was queued for retry")
	}
	if err := s.deliverRecord(target.ID, rec.ID); err != nil {
		t.Fatal(err)
	}
	if s.History(target.ID, "", 100, time.Time{}).Records[0].Attempts != 1 {
		t.Fatal("permanent failure retried")
	}
}
