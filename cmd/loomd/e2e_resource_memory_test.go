//go:build linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"loom/internal/procid"
	"loom/internal/ptyd"
)

type lifecycleMemory struct {
	Round                                                int
	Role                                                 string
	PID                                                  int
	Start                                                string
	PSSKiB, USSKiB, RSSKiB                               int64
	FDs, Threads, Descendants, SocketFDs, EstablishedTCP int
	TerminalIndex, SessionIndex, AttachedClients         int
	Goroutines                                           int
	HeapAlloc, Sys                                       uint64
}

func privateMemorySample(t *testing.T, p procid.Info) lifecycleMemory {
	t.Helper()
	if procid.Start(p.PID) != p.Start {
		t.Fatal("private daemon identity changed during memory experiment")
	}
	row := lifecycleMemory{PID: p.PID, Start: p.Start, Role: p.Argv[1]}
	base := fmt.Sprintf("/proc/%d", p.PID)
	b, err := os.ReadFile(filepath.Join(base, "smaps_rollup"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		v, _ := strconv.ParseInt(fields[1], 10, 64)
		switch fields[0] {
		case "Pss:":
			row.PSSKiB = v
		case "Rss:":
			row.RSSKiB = v
		case "Private_Clean:", "Private_Dirty:", "Private_Hugetlb:":
			row.USSKiB += v
		}
	}
	b, err = os.ReadFile(filepath.Join(base, "status"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "Threads:") {
			row.Threads, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "Threads:")))
		}
	}
	fds, err := os.ReadDir(filepath.Join(base, "fd"))
	if err != nil {
		t.Fatal(err)
	}
	row.FDs = len(fds)
	sockets := map[string]bool{}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join(base, "fd", fd.Name()))
		if err == nil && strings.HasPrefix(target, "socket:[") {
			sockets[strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")] = true
		}
	}
	row.SocketFDs = len(sockets)
	for _, name := range []string{"tcp", "tcp6"} {
		b, err = os.ReadFile(filepath.Join(base, "net", name))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) > 9 && f[3] == "01" && sockets[f[9]] {
				row.EstablishedTCP++
			}
		}
	}
	row.Descendants = max(0, len(procid.Tree(p.PID))-1)
	if procid.Start(p.PID) != p.Start {
		t.Fatal("private daemon replaced while sampling")
	}
	return row
}

// Fixed input, 20 open/close cycles, and the same 500 ms idle interval. This
// records memory rather than turning scheduler/GC variation into a leak test.
func TestE2EResourceLifecycleTwentyRounds(t *testing.T) {
	e := newE2E(t)
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))
	project := filepath.Join(e.base, "home", "resource-project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	var ws struct{ ID string }
	if code := e.project("resource experiment", []string{project}, &ws); code != http.StatusOK {
		t.Fatal("workspace", code)
	}
	listing, ok := procid.PIDs()
	if !ok {
		t.Fatal("process listing unavailable")
	}
	var daemons []procid.Info
	for _, pid := range listing.PIDs {
		p, ok := procid.Stat(pid)
		if !ok || len(p.Argv) < 2 {
			continue
		}
		env, ok := procid.Env(pid, p.Start, "ARGO_GO_TEST_SCOPE")
		if !ok || env["ARGO_GO_TEST_SCOPE"] != e.base {
			continue
		}
		if p.Argv[1] == "serve" || p.Argv[1] == "_supervise" || p.Argv[1] == "ptyd" {
			daemons = append(daemons, p)
		}
	}
	if len(daemons) != 3 {
		t.Fatalf("private daemon topology: %+v", daemons)
	}
	var samples []lifecycleMemory
	pty := &ptyd.Client{Socket: e.socketPath("ptyd-v1.sock")}
	sample := func(round int) {
		var terminals []struct {
			ID      string
			Clients int
		}
		if e.api("GET", "/api/terminals?ws="+ws.ID, nil, &terminals) != 200 {
			t.Fatal("terminal index")
		}
		var sessions []json.RawMessage
		if e.api("GET", "/api/sessions?ws="+ws.ID, nil, &sessions) != 200 {
			t.Fatal("session index")
		}
		var perf struct{ Text string }
		if e.api("POST", "/api/diag/perf", map[string]any{"resourceLifecycle": true}, &perf) != 200 {
			t.Fatal("private performance snapshot")
		}
		var data struct {
			Server struct {
				Goroutines     int
				HeapAlloc, Sys uint64
			}
		}
		if err := json.Unmarshal([]byte(perf.Text), &data); err != nil {
			t.Fatal(err)
		}
		for _, p := range daemons {
			row := privateMemorySample(t, p)
			row.Round = round
			row.TerminalIndex = len(terminals)
			row.SessionIndex = len(sessions)
			for _, term := range terminals {
				row.AttachedClients += term.Clients
			}
			if p.PID == e.servePID() {
				row.Goroutines = data.Server.Goroutines
				row.HeapAlloc = data.Server.HeapAlloc
				row.Sys = data.Server.Sys
			}
			infos, err := pty.List()
			if err != nil {
				t.Fatal(err)
			}
			row.AttachedClients = 0
			for _, info := range infos {
				row.AttachedClients += info.Clients
			}
			samples = append(samples, row)
		}
		if len(terminals) != 0 {
			t.Fatalf("closed terminals remained indexed at round %d: %+v", round, terminals)
		}
	}
	time.Sleep(500 * time.Millisecond)
	sample(0)
	for round := 1; round <= 20; round++ {
		var tm term
		if e.api("POST", "/api/terminals", map[string]any{"ws": ws.ID, "cwd": project, "command": []string{"/bin/sh"}}, &tm) != 200 {
			t.Fatal("create terminal")
		}
		conn := e.attach(tm.ID)
		if err := conn.Write(context.Background(), websocket.MessageBinary, []byte("printf 'resource-loop-%s\\n' \"$((6*7))\"\n")); err != nil {
			t.Fatal(err)
		}
		screenUntil(t, conn, "resource-loop-42")
		if err := conn.CloseNow(); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			current, err := pty.Get(tm.ID)
			if err == nil && current.Clients == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("terminal attachment did not close")
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		origin := fmt.Sprintf("http://127.0.0.1:%d", e.port())
		events, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(origin, "http")+"/api/events", &websocket.DialOptions{HTTPClient: client, HTTPHeader: http.Header{"Origin": {origin}, "Authorization": {"Bearer " + e.token}}})
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if err := events.CloseNow(); err != nil {
			t.Fatal(err)
		}
		if e.api("DELETE", "/api/terminals/"+tm.ID, nil, nil) != 200 {
			t.Fatal("delete terminal")
		}
		time.Sleep(500 * time.Millisecond)
		sample(round)
	}
	if file := os.Getenv("ARGO_RESOURCE_MEMORY_REPORT"); file != "" {
		b, err := json.MarshalIndent(samples, "", "  ")
		if err == nil {
			err = os.WriteFile(file, b, 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("recorded %d samples from %d exact private daemon identities", len(samples), len(daemons))
	if err := e.resources.Close(); err != nil {
		t.Fatal(err)
	}
	for _, p := range daemons {
		if procid.Start(p.PID) == p.Start {
			t.Errorf("registered daemon remained after experiment: %d/%s", p.PID, p.Start)
		}
	}
}
