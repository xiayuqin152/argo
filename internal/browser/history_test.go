package browser

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestHistory(t *testing.T) {
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a/", false)
	f.send(map[string]any{"type": "ui", "requestId": "take", "ws": "w1", "tab": tab.ID, "action": "takeover", "active": true})
	f.readType("uiResult")
	done := make(chan error, 1)
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "history", Tab: tab.ID, Args: json.RawMessage(`{"limit":7}`)})
		done <- err
	}()
	m := f.readType("command")
	if m.Op != "history" || m.Args["limit"] != float64(7) {
		t.Fatalf("command %+v", m)
	}
	f.reply(f.commandID(m), map[string]any{"entries": []any{map[string]any{"op": "fill", "ok": true}}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"limit":0}`, `{"limit":201}`, `{"limit":1.5}`, `{"limit":"2"}`} {
		if _, err := checkArgs("history", ops["history"], json.RawMessage(raw)); err == nil || exitCode(err) != 2 {
			t.Fatalf("bad history limit accepted: %s %v", raw, err)
		}
	}
	// The rejected write's attempted password must never enter the wire log.
	_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "fill", Tab: tab.ID, Args: json.RawMessage(`{"ref":"e1","text":"private-password"}`)})
	if err == nil {
		t.Fatal("takeover allowed fill")
	}
	var rejected map[string]any
	for {
		msg := f.read()
		if msg.Type == "historyRejected" {
			b, _ := json.Marshal(msg)
			_ = json.Unmarshal(b, &rejected)
			if strings.Contains(string(b), "private-password") {
				t.Fatal("rejected value leaked")
			}
			break
		}
	}
	if rejected["op"] != "fill" || rejected["token"] != "g_test" {
		t.Fatal(rejected)
	}
	e.h.mu.Lock()
	hs := e.h.host
	e.h.mu.Unlock()
	hs.wmu.Lock()
	finished := make(chan error, 1)
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "ask-user", Tab: tab.ID, Args: json.RawMessage(`{"message":"请登录"}`)})
		finished <- err
	}()
	select {
	case err := <-finished:
		if err == nil {
			hs.wmu.Unlock()
			t.Fatal("expected takeover rejection")
		}
	case <-time.After(time.Second):
		hs.wmu.Unlock()
		t.Fatal("rejection waited for the host writer")
	}
	hs.wmu.Unlock()

}
func TestHistoryReplayCommands(t *testing.T) {
	target := &DemoTarget{Role: "button", Name: "保存", CSS: "#save", FramePath: []int{1}}
	for _, s := range []DemoStep{
		{Action: "command", Op: "hover", Target: target},
		{Action: "command", Op: "scroll", Target: target, Args: map[string]any{"dx": float64(0), "dy": float64(200)}},
		{Action: "command", Op: "ask-user", Args: map[string]any{"message": "请登录"}},
		{Action: "command", Op: "eval", Args: map[string]any{"script": "{{script}}"}},
		{Action: "drag", Target: target, By: []float64{20, 30}},
	} {
		a := ReplayArgs{Demo: Demo{Version: 1, URL: "https://a/", Steps: []DemoStep{s}}, Vars: map[string]string{"script": "1"}}
		if err := a.Validate(); err != nil {
			t.Fatalf("%+v: %v", s, err)
		}
	}
	for _, s := range []DemoStep{
		{Action: "command", Op: "close"}, {Action: "command", Op: "hover"},
		{Action: "command", Op: "scroll", Args: map[string]any{"ref": "e1", "dx": float64(0), "dy": float64(1)}},
		{Action: "drag", Target: target, By: []float64{1}},
		{Action: "drag", Target: target, By: []float64{1, 2}, Offset: []float64{1, 2}},
	} {
		a := ReplayArgs{Demo: Demo{Version: 1, URL: "https://a/", Steps: []DemoStep{s}}}
		if err := a.Validate(); err == nil {
			t.Fatalf("accepted %+v", s)
		}
	}
}
