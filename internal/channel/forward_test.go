package channel

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func portRef(port int) *int { return &port }

func forwardHTTP(t *testing.T, m *Manager, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	m.Register(mux)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rr
}

type allocatingMac struct {
	*fakeMac
	port int
}

func (f *allocatingMac) RequestResult(ctx context.Context, op string, args any) (json.RawMessage, error) {
	if err := f.Request(ctx, op, args); err != nil {
		return nil, err
	}
	s, ok := args.(Spec)
	if !ok || s.Kind != ToMac {
		return json.RawMessage(`{}`), nil
	}
	port := s.LocalPort
	if port == -1 {
		port = f.port
	}
	return json.Marshal(map[string]int{"localPort": port})
}

func TestForwardParametersAndTrustBoundary(t *testing.T) {
	for _, p := range []OpenParams{
		{ToMac: 3000, Host: "dev.internal", LocalPort: portRef(9000), Label: "控制台"},
		{ToMac: 3000, Host: "::1", LocalPort: portRef(0)},
		{FromMac: "[::1]:3000", LocalPort: portRef(0)},
	} {
		if _, err := SpecFor(p); err != nil {
			t.Fatalf("%+v: %v", p, err)
		}
	}
	for _, p := range []OpenParams{
		{FromMac: "192.0.2.1:8080"}, {ToMac: 3000, Host: "https://evil/path"},
		{ToMac: 3000, LocalPort: portRef(-1)}, {ToMac: 3000, LocalPort: portRef(80)},
		{ToMac: 3000, LocalPort: portRef(65536)}, {ToMac: 3000, Label: "bad\nlabel"},
		{ToMac: 3000, Label: strings.Repeat("x", 161)}, {FromMac: "localhost:3000", Host: "another"},
	} {
		if _, err := SpecFor(p); err == nil {
			t.Fatalf("accepted %+v", p)
		}
	}
}

func TestForwardAutomaticMacPortPersistsAndRestores(t *testing.T) {
	e := newTestEnv(t, 41)
	e.m.opts.Mac = &allocatingMac{fakeMac: e.mac, port: 43210}
	s, err := SpecFor(OpenParams{Name: "dashboard", ToMac: 3000, Host: "dev.internal", LocalPort: portRef(0), Label: "仪表盘"})
	if err != nil {
		t.Fatal(err)
	}
	info, err := e.m.Open(context.Background(), s)
	if err != nil || info.LocalPort != 43210 || info.Target != "dev.internal:3000" || info.Label != "仪表盘" {
		t.Fatalf("open: %+v %v", info, err)
	}
	again, err := e.m.Open(context.Background(), s)
	if err != nil || again.LocalPort != 43210 {
		t.Fatalf("idempotence: %+v %v", again, err)
	}
	e.m.Shutdown()
	restored, err := New(e.m.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Shutdown()
	if err := restored.Start(); err != nil {
		t.Fatal(err)
	}
	c, ok := restored.Get("dashboard")
	if !ok || c.LocalPort != 43210 || c.Label != info.Label || c.Target != info.Target {
		t.Fatalf("restore: %+v", c)
	}
	if err := restored.Close(context.Background(), c.Name); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(restored.stateFile())
	if err != nil || strings.TrimSpace(string(b)) != "[]" {
		t.Fatalf("close persisted %s (%v)", b, err)
	}
}

func TestForwardMissingMacAllocationFailsWithoutSavedIntent(t *testing.T) {
	e := newTestEnv(t, 41)
	for _, port := range []int{0, 43210} {
		s, err := SpecFor(OpenParams{Name: "old-client", ToMac: 3000, LocalPort: portRef(port)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = e.m.Open(context.Background(), s); err == nil || !strings.Contains(err.Error(), "Mac") {
			t.Fatalf("missing allocation: %v", err)
		}
		if len(e.m.List()) != 0 {
			t.Fatal("failed allocation left an intent")
		}
	}
}

func TestForwardEditCollisionAndDenialRestoreOriginal(t *testing.T) {
	e := newTestEnv(t, 41)
	first := forwardHTTP(t, e.m, "POST", "/api/channels/open", `{"name":"web","fromMac":"localhost:3000","localPort":0,"label":"原标签"}`)
	if first.Code != 200 {
		t.Fatal(first.Body)
	}
	original, _ := e.m.Get("web")
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port
	rr := forwardHTTP(t, e.m, "PUT", "/api/channels/web", fmt.Sprintf(`{"name":"web","fromMac":"localhost:3001","localPort":%d}`, port))
	if rr.Code != 400 || !strings.Contains(rr.Body.String(), "已被占用") {
		t.Fatalf("collision %d %s", rr.Code, rr.Body)
	}
	c, _ := e.m.Get("web")
	if c.Spec != original.Spec || c.State != "ready" {
		t.Fatalf("lost original: %+v", c)
	}
	e.mac.deny = fmt.Errorf("Mac 拒绝")
	rr = forwardHTTP(t, e.m, "PUT", "/api/channels/web", `{"name":"web","fromMac":"localhost:3002","localPort":0}`)
	if rr.Code != 502 {
		t.Fatalf("denial: %d %s", rr.Code, rr.Body)
	}
	c, _ = e.m.Get("web")
	if c.Spec != original.Spec || c.State != "error" || !strings.Contains(c.LastError, "拒绝") {
		t.Fatalf("denial lost saved intent: %+v", c)
	}
	e.mac.deny = nil
	rr = forwardHTTP(t, e.m, "PUT", "/api/channels/web", `{"name":"web","fromMac":"localhost:3100","localPort":0,"label":"新标签"}`)
	if rr.Code != 200 {
		t.Fatalf("edit: %d %s", rr.Code, rr.Body)
	}
	c, _ = e.m.Get("web")
	if c.Label != "新标签" || c.Target != "localhost:3100" || c.TCP == 0 {
		t.Fatalf("edit not applied: %+v", c)
	}
}

func TestForwardHTTPRejectsDeviceAndMalformedRequests(t *testing.T) {
	e := newTestEnv(t, 41)
	for _, body := range []string{`{`, `{"phone":1234}`, `{"toMac":3000,"extra":true}`, `{"toMac":3000,"localPort":-5}`, `{"fromMac":"evil:3000","localPort":0}`} {
		rr := forwardHTTP(t, e.m, "POST", "/api/channels/open", body)
		if rr.Code != 400 || len(e.m.List()) != 0 {
			t.Fatalf("accepted %s: %d %s", body, rr.Code, rr.Body)
		}
	}
}

func TestForwardEditRetriesFailedRestoredListener(t *testing.T) {
	e := newTestEnv(t, 41)
	s, err := SpecFor(OpenParams{Name: "retry", FromMac: "localhost:3000", LocalPort: portRef(freePort(t))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Open(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	e.m.Shutdown()
	busy, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s.TCP))
	if err != nil {
		t.Fatal(err)
	}
	restored, err := New(e.m.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Shutdown()
	if err := restored.Start(); err != nil {
		t.Fatal(err)
	}
	failed, _ := restored.Get(s.Name)
	if failed.Error == "" {
		t.Fatal("busy listener was not reported")
	}
	busy.Close()
	info, err := restored.Update(context.Background(), s.Name, s)
	if err != nil || info.State != "ready" || info.TCP != s.TCP {
		t.Fatalf("retry same mapping: %+v %v", info, err)
	}
}

type editWaitMac struct {
	*fakeMac
	entered, proceed chan struct{}
	target           string
}

func (f *editWaitMac) RequestResult(ctx context.Context, op string, args any) (json.RawMessage, error) {
	if s, ok := args.(Spec); ok && s.Target == f.target {
		close(f.entered)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.proceed:
		}
	}
	return f.fakeMac.RequestResult(ctx, op, args)
}

func TestForwardPendingEditRespectsFullAndNarrowRevocation(t *testing.T) {
	for _, phoneOnly := range []bool{false, true} {
		t.Run(fmt.Sprint(phoneOnly), func(t *testing.T) {
			e := newTestEnv(t, 41)
			s := Spec{Name: "editing", Kind: FromMac, Target: "localhost:3000"}
			if _, err := e.m.Open(context.Background(), s); err != nil {
				t.Fatal(err)
			}
			peer := &editWaitMac{fakeMac: e.mac, entered: make(chan struct{}), proceed: make(chan struct{}), target: "localhost:3100"}
			e.m.opts.Mac = peer
			s.Target = peer.target
			done := make(chan error, 1)
			go func() { _, err := e.m.Update(context.Background(), s.Name, s); done <- err }()
			select {
			case <-peer.entered:
			case <-time.After(time.Second):
				t.Fatal("edit not awaiting Mac")
			}
			revoked := make(chan struct{})
			go func() { e.m.Revoke(phoneOnly); close(revoked) }()
			if phoneOnly {
				// Revoke publishes the narrowed revision before taking opMu.
				deadline := time.Now().Add(time.Second)
				for {
					e.m.mu.Lock()
					revised := e.m.phoneRevision > 0
					e.m.mu.Unlock()
					if revised {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("narrow revoke not published")
					}
					time.Sleep(time.Millisecond)
				}
				close(peer.proceed)
			}
			select {
			case err := <-done:
				if phoneOnly && err != nil {
					t.Fatal(err)
				}
				if !phoneOnly && err == nil {
					t.Fatal("revoked edit succeeded")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("pending edit did not finish")
			}
			<-revoked
			list := e.m.List()
			if phoneOnly {
				if len(list) != 1 || list[0].Target != peer.target {
					t.Fatalf("phone-only revoke changed generic forward: %+v", list)
				}
			} else if len(list) != 0 {
				t.Fatalf("revoked edit restored a channel: %+v", list)
			}
		})
	}
}
