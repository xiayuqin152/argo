package server

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestDesktopNamespaceIsAbsentFromRemoteServe(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for _, path := range []string{"/api/hosts", "/api/hosts/", "/api/hosts/register", "/api/hosts/self/projects", "/api/hosts/id/editor"} {
		for _, method := range []string{"GET", "POST"} {
			for _, opts := range [][]reqOpt{nil, {bearer}} {
				w := e.do(method, path, nil, opts...)
				if w.Code != 404 {
					t.Errorf("remote %s %s: %d %s", method, path, w.Code, w.Body)
				}
			}
		}
	}
	if w := e.do("GET", "/api/projects", nil, bearer); w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("self leaf API changed: %d %s", w.Code, w.Body)
	}
	w := e.do("GET", "/", nil, bearer)
	// The page's CSP also lets its inline import map through, by hash; nothing else differs.
	got := regexp.MustCompile(` 'sha256-[A-Za-z0-9+/=]+'`).ReplaceAllString(w.Header().Get("Content-Security-Policy"), "")
	if w.Code != 200 || got != csp(e.host) || strings.Contains(got, "127.0.0.1:*") {
		t.Fatalf("remote CSP changed: %d %s", w.Code, w.Header().Get("Content-Security-Policy"))
	}
}

// The page reads the host directory only from a daemon that says it is the
// desktop router; an ordinary serve must not be asked.
func TestHealthSaysWhetherTheServeIsTheDesktopRouter(t *testing.T) {
	if isolate(t) {
		return
	}
	caps := func(e *env) []string {
		var h struct {
			Capabilities []string `json:"capabilities"`
		}
		e.api("GET", "/api/health", nil, &h)
		return h.Capabilities
	}
	if slices.Contains(caps(newEnv(t)), CapDesktopRouter) {
		t.Fatal("an ordinary serve advertises the desktop router it does not have")
	}
	if !slices.Contains(caps(newEnvUsing(t, NewLocal)), CapDesktopRouter) {
		t.Fatal("the local serve does not say it is the desktop router")
	}
	if slices.Contains(CurrentCapabilities(), CapDesktopRouter) {
		t.Fatal("the process-wide list (also sent to registered hosts) must not carry a per-server capability")
	}
}

func TestLocalDesktopIntegrationAndCSP(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvUsing(t, NewLocal)
	var hosts []struct{ ID, Kind, State string }
	e.api("GET", "/api/hosts", nil, &hosts)
	if len(hosts) != 1 || hosts[0].ID != "self" || hosts[0].Kind != "local" || hosts[0].State != "online" {
		t.Fatalf("local initial directory: %+v", hosts)
	}
	w := e.do("GET", "/", nil, bearer)
	policy := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(policy, "frame-src 'self' http://127.0.0.1:*") || !strings.Contains(policy, "connect-src 'self' ws://"+e.host+";") || strings.Contains(policy, "connect-src 'self' http://127.0.0.1:*") {
		t.Fatalf("local framing broadened network access or disallowed editor: %s", policy)
	}
	c, resp, err := e.dial("/api/hosts/register", http.Header{"Authorization": {"Bearer " + testToken}, "Origin": {e.srv.URL}})
	if err != nil {
		t.Fatalf("native register: %v %v", err, resp)
	}
	defer c.CloseNow()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const id = "00000000-0000-0000-0000-000000000001"
	b, _ := json.Marshal(map[string]any{"op": "register", "kind": "local", "hostID": id, "name": "本地", "endpoint": e.host, "bearer": testToken})
	if err := c.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
	_, b, err = c.Read(ctx)
	if err != nil || !strings.Contains(string(b), `"ok":true`) {
		t.Fatalf("declaration: %s %v", b, err)
	}
	root := e.home
	w = e.do("POST", "/api/hosts/"+id+"/projects", map[string]any{"name": "local project", "path": root}, bearer)
	if w.Code != 200 {
		t.Fatalf("in-process local mutation: %d %s", w.Code, w.Body)
	}
	w = e.do("GET", "/api/projects", nil, bearer)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "local project") {
		t.Fatalf("local alias did not reach authoritative leaf store: %d %s", w.Code, w.Body)
	}
	w = e.do("POST", "/api/hosts/"+id+"/projects", map[string]any{"name": "bad", "path": root}, e.pageCookie(), origin("http://evil.example"))
	if w.Code != 403 {
		t.Fatal("local alias bypassed Origin authentication")
	}
	// Server.Close owns the router, including native upgraded connections.
	if err := e.s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Read(ctx); err == nil {
		t.Fatal("Server.Close leaked native registration WebSocket")
	}
	if w := e.do("GET", "/api/hosts/"+id+"/projects", nil, bearer); w.Code != 404 {
		t.Fatal("closed server retained local host registration")
	}
}
