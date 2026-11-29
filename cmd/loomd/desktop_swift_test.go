package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// swiftRegistrationFixture is asserted byte-for-byte against the Swift session
// layer by DesktopRegistrationWireTests.
const swiftRegistrationFixture = "../../mac/Tests/LoomKitTests/Fixtures/desktop-registration.json"

// TestSwiftRegistrationFixtureAgainstRealLocalLoomd replays the registration
// messages the Mac app emits against a real `loomd serve --local` process,
// over the handshake the native transport sends: Bearer plus the exact
// Origin, no cookie and no ?t=; cookie-only and ?t= handshakes are refused.
// The in-process router test covers the same
// messages without the daemon; this one adds the serve wiring and its guard.
func TestSwiftRegistrationFixtureAgainstRealLocalLoomd(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(swiftRegistrationFixture)
	if err != nil {
		t.Fatalf("read Swift fixture: %v", err)
	}
	var messages []map[string]any
	if err := json.Unmarshal(raw, &messages); err != nil {
		t.Fatalf("decode Swift fixture: %v", err)
	}
	if len(messages) != 5 {
		t.Fatalf("fixture has %d messages, want 5", len(messages))
	}

	e := newE2E(t)
	startLocal(t, e)

	remoteToken := strings.Repeat("b", 64)
	var remoteHits atomic.Int64
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+remoteToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		remoteHits.Add(1)
		json.NewEncoder(w).Encode(map[string]string{"owner": "remote", "path": r.URL.Path})
	}))
	defer remote.Close()

	registerURL := fmt.Sprintf("ws://127.0.0.1:%d/api/hosts/register", e.port())
	origin := fmt.Sprintf("http://127.0.0.1:%d", e.port())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// The guard refuses every handshake the native transport must never send.
	for name, opts := range map[string]*websocket.DialOptions{
		"wrong origin": {HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {"http://127.0.0.1:1"}}},
		"no origin":    {HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}}},
		"no bearer":    {HTTPHeader: http.Header{"Origin": {origin}}},
	} {
		if c, _, err := websocket.Dial(ctx, registerURL, opts); err == nil {
			c.CloseNow()
			t.Fatalf("%s: handshake opened", name)
		}
	}
	// A page cookie passes the main guard, but only the local Bearer may
	// register routes.
	noRedirect := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	page, err := noRedirect.Get(fmt.Sprintf("http://127.0.0.1:%d/?t=%s", e.port(), e.token))
	if err != nil {
		t.Fatalf("open the page for a cookie: %v", err)
	}
	page.Body.Close()
	if len(page.Cookies()) == 0 {
		t.Fatal("the page did not set a session cookie")
	}
	cookieHeader := http.Header{"Origin": {origin}}
	for _, ck := range page.Cookies() {
		cookieHeader.Add("Cookie", ck.Name+"="+ck.Value)
	}
	if c, _, err := websocket.Dial(ctx, registerURL, &websocket.DialOptions{HTTPHeader: cookieHeader}); err == nil {
		c.CloseNow()
		t.Fatal("a cookie-only handshake opened")
	}
	if c, _, err := websocket.Dial(ctx, registerURL+"?t="+e.token, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {origin}}}); err == nil {
		c.CloseNow()
		t.Fatal("?t= handshake opened")
	}

	c, _, err := websocket.Dial(ctx, registerURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {origin}}})
	if err != nil {
		t.Fatalf("native handshake: %v", err)
	}
	defer c.CloseNow()

	var hosts []struct{ ID, Kind, State string }
	directory := func() map[string]string {
		t.Helper()
		hosts = nil
		if status := e.api(http.MethodGet, "/api/hosts", nil, &hosts); status != http.StatusOK {
			t.Fatalf("directory status %d", status)
		}
		out := map[string]string{}
		for _, h := range hosts {
			out[h.ID] = h.Kind + "/" + h.State
		}
		return out
	}
	const localID = "11111111-1111-1111-1111-111111111111"
	const remoteID = "22222222-2222-2222-2222-222222222222"

	// Replay the Swift messages unchanged except the loopback endpoints and
	// tokens, which the fixture can only carry as canonical placeholders.
	for i, m := range messages {
		if m["op"] == "register" {
			if m["kind"] == "local" {
				m["endpoint"] = fmt.Sprintf("127.0.0.1:%d", e.port())
				m["bearer"] = e.token
			} else {
				m["endpoint"] = strings.TrimPrefix(remote.URL, "http://")
				m["bearer"] = remoteToken
			}
		}
		body, _ := json.Marshal(m)
		if err := c.Write(ctx, websocket.MessageText, body); err != nil {
			t.Fatalf("message %d (%v): %v", i+1, m["op"], err)
		}
		_, replyBody, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("reply %d: %v", i+1, err)
		}
		var out struct {
			OK        bool   `json:"ok"`
			RequestID string `json:"requestID"`
			Message   string `json:"message"`
		}
		if err := json.Unmarshal(replyBody, &out); err != nil || !out.OK || out.RequestID != m["requestID"] {
			t.Fatalf("message %d (%v) rejected: %s", i+1, m["op"], replyBody)
		}

		switch i + 1 {
		case 2: // remote registered: routed to the upstream with its own token
			if got := directory()[remoteID]; got != "remote/online" {
				t.Fatalf("remote after register: %q", got)
			}
			var routed struct{ Owner, Path string }
			if status := e.api(http.MethodGet, "/api/hosts/"+remoteID+"/projects", nil, &routed); status != http.StatusOK ||
				routed.Owner != "remote" || routed.Path != "/api/projects" {
				t.Fatalf("remote route: status=%d %+v", status, routed)
			}
		case 3: // offline keeps the entry but revokes the route
			if got := directory()[remoteID]; got != "remote/offline" {
				t.Fatalf("remote after offline: %q", got)
			}
			if status := e.api(http.MethodGet, "/api/hosts/"+remoteID+"/projects", nil, nil); status != http.StatusServiceUnavailable {
				t.Fatalf("offline remote route status %d, want 503", status)
			}
		case 4: // registered again
			if got := directory()[remoteID]; got != "remote/online" {
				t.Fatalf("remote after re-register: %q", got)
			}
		}
	}

	// unregister was the last message: only the local declaration remains,
	// and the upstream saw exactly the one request made while it was online.
	got := directory()
	if got[localID] != "local/online" {
		t.Fatalf("local declaration missing: %v", got)
	}
	if _, ok := got[remoteID]; ok {
		t.Fatalf("unregistered remote still listed: %v", got)
	}
	if remoteHits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1", remoteHits.Load())
	}

	// Closing the native channel revokes the local declaration too.
	c.Close(websocket.StatusNormalClosure, "")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := directory()[localID]; !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("local declaration survived the channel: %v", directory())
		}
		time.Sleep(50 * time.Millisecond)
	}
}
