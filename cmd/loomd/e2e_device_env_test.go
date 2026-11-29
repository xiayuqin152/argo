package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestE2EDeviceBridgeRefreshesAlreadyOpenTerminal(t *testing.T) {
	e := newE2E(t)
	e.env = append(e.env, "SHELL=/bin/bash")
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	origin := fmt.Sprintf("http://127.0.0.1:%d", e.port())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	host, _, err := websocket.Dial(ctx, strings.Replace(origin, "http:", "ws:", 1)+"/api/mac/host", &websocket.DialOptions{HTTPClient: client, HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {origin}}})
	if err != nil {
		t.Fatal(err)
	}
	defer host.CloseNow()
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			_, b, e := host.Read(context.Background())
			if e != nil {
				return
			}
			var req struct {
				ID int
				Op string
			}
			json.Unmarshal(b, &req)
			if req.ID == 0 {
				continue
			}
			rep, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}, "effect": "L0"})
			if host.Write(context.Background(), websocket.MessageText, rep) != nil {
				return
			}
		}
	}()
	defer func() { host.CloseNow(); <-readerDone }()
	project := filepath.Join(e.base, "home", "project")
	if err = os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	var ws struct{ ID string }
	if c := e.project("devices", []string{project}, &ws); c != 200 {
		t.Fatalf("project %d", c)
	}
	var tm term
	if c := e.api("POST", "/api/terminals", map[string]any{"ws": ws.ID, "cwd": project, "cols": 100, "rows": 30}, &tm); c != 200 {
		t.Fatalf("terminal %d", c)
	}
	stream := e.attach(tm.ID)
	defer stream.CloseNow()
	// Bash shell integration emits OSC 133;A on every managed prompt.
	screenUntil(t, stream, "\x1b]133;A")
	// A user export survives subsequent prompts, enable and disable.
	if c := e.api("POST", "/api/terminals/"+tm.ID+"/input", map[string]string{"data": "export ANDROID_ADB_SERVER_PORT=5038\n"}, nil); c != 200 {
		t.Fatal(c)
	}
	screenUntil(t, stream, "\x1b]133;A")
	if out, err = e.loomd("device", "bridge", "enable", "usbmux"); err != nil {
		t.Fatalf("enable %v %s", err, out)
	}
	// Trigger the next prompt without injecting an environment command.
	if c := e.api("POST", "/api/terminals/"+tm.ID+"/input", map[string]string{"data": "\n"}, nil); c != 200 {
		t.Fatal(c)
	}
	time.Sleep(100 * time.Millisecond)
	if c := e.api("POST", "/api/terminals/"+tm.ID+"/input", map[string]string{"data": "printf 'bridge=[%s] port=[%s]\\n' \"$USBMUXD_SOCKET_ADDRESS\" \"$ANDROID_ADB_SERVER_PORT\"\n"}, nil); c != 200 {
		t.Fatal(c)
	}
	screenUntil(t, stream, "bridge=[UNIX:"+e.channelSocket("usbmux")+"] port=[5038]")
	if out, err = e.loomd("device", "bridge", "disable", "usbmux"); err != nil {
		t.Fatalf("disable %v %s", err, out)
	}
	e.api("POST", "/api/terminals/"+tm.ID+"/input", map[string]string{"data": "\n"}, nil)
	time.Sleep(100 * time.Millisecond)
	e.api("POST", "/api/terminals/"+tm.ID+"/input", map[string]string{"data": "printf 'off=[%s] port=[%s]\\n' \"${USBMUXD_SOCKET_ADDRESS:-}\" \"$ANDROID_ADB_SERVER_PORT\"\n"}, nil)
	screenUntil(t, stream, "off=[] port=[5038]")
	// A user override of a value previously owned by Argo stays owned by them.
	if out, err = e.loomd("device", "bridge", "enable", "usbmux"); err != nil {
		t.Fatalf("reenable %v %s", err, out)
	}
	e.api("POST", "/api/terminals/"+tm.ID+"/input", map[string]string{"data": "\n"}, nil)
	time.Sleep(100 * time.Millisecond)
	e.api("POST", "/api/terminals/"+tm.ID+"/input", map[string]string{"data": "export USBMUXD_SOCKET_ADDRESS=UNIX:/user/device.sock\n"}, nil)
	screenUntil(t, stream, "\x1b]133;A")
	if out, err = e.loomd("device", "bridge", "disable", "usbmux"); err != nil {
		t.Fatalf("disable override %v %s", err, out)
	}
	e.api("POST", "/api/terminals/"+tm.ID+"/input", map[string]string{"data": "\n"}, nil)
	time.Sleep(100 * time.Millisecond)
	e.api("POST", "/api/terminals/"+tm.ID+"/input", map[string]string{"data": "printf 'user=[%s] port=[%s]\\n' \"$USBMUXD_SOCKET_ADDRESS\" \"$ANDROID_ADB_SERVER_PORT\"\n"}, nil)
	screenUntil(t, stream, "user=[UNIX:/user/device.sock] port=[5038]")
}
