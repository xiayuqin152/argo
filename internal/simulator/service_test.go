package simulator

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

const lease = "00000000-0000-4000-8000-000000000001"

func TestRejectInputBeforeMac(t *testing.T) {
	called := false
	s := &Service{Connected: func() bool { return true }, Request: func(context.Context, string, any) (json.RawMessage, error) {
		called = true
		return json.RawMessage(`{}`), nil
	}}
	for _, args := range []map[string]any{
		{"session": lease, "kind": "tap", "x": -0.1, "y": 0.5},
		{"session": lease, "kind": "tap", "x": math.NaN(), "y": 0.5},
		{"session": lease, "kind": "tap", "x": true, "y": 0.5},
		{"session": lease, "kind": "tap", "x": .5, "y": .5, "udid": lease},
		{"session": lease, "kind": "swipe", "x": .5, "y": .5, "x2": .2, "y2": .2, "duration": 49.0},
		{"session": lease, "kind": "text", "text": strings.Repeat("a", 4097)},
		{"session": "booted", "kind": "button", "button": "home"},
		{"session": lease, "kind": "shell", "command": "anything"},
	} {
		if _, err := s.Call(context.Background(), "input", "ws-a", args); err == nil {
			t.Errorf("accepted %#v", args)
		}
	}
	if called {
		t.Fatal("invalid input reached Mac")
	}
}

func TestMacRouteAndDisconnected(t *testing.T) {
	s := &Service{Connected: func() bool { return false }}
	for _, op := range []string{"devices", "status"} {
		raw, err := s.Call(context.Background(), op, "ws-a", nil)
		if err != nil || !strings.Contains(string(raw), "mac_disconnected") {
			t.Fatalf("%s: %s %v", op, raw, err)
		}
	}
	if _, err := s.Call(context.Background(), "connect", "ws-a", map[string]any{"udid": lease}); err == nil {
		t.Fatal("connect while offline")
	}
	s.Connected = func() bool { return true }
	s.Request = func(_ context.Context, op string, input any) (json.RawMessage, error) {
		if op != "simulator.connect" || input.(map[string]any)["workspace"] != "ws-a" {
			t.Fatalf("misrouted: %s %#v", op, input)
		}
		return json.RawMessage(`{"session":{"id":"` + lease + `"}}`), nil
	}
	if _, err := s.Call(context.Background(), "connect", "ws-a", map[string]any{"udid": lease}); err != nil {
		t.Fatal(err)
	}
}

func TestFrameIdentityAndPayload(t *testing.T) {
	s := &Service{Connected: func() bool { return true }}
	for _, body := range []string{
		`{"session":"other","udid":"` + lease + `","png":"AA==","width":1,"height":1}`,
		`{"session":"` + lease + `","udid":"` + lease + `","png":"AA==","width":1,"height":1}`,
	} {
		s.Request = func(context.Context, string, any) (json.RawMessage, error) { return json.RawMessage(body), nil }
		if _, err := s.Call(context.Background(), "screenshot", "ws-a", map[string]any{"session": lease}); err == nil {
			t.Fatal("invalid frame accepted")
		}
	}
}
