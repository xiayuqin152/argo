package channel

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestForwardCanonicalMacPortAndNumericDeviceClassification(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost", "::1"} {
		for _, raw := range []string{"05037", "+5037", "08710", "+8710", "00080"} {
			target := net.JoinHostPort(host, raw)
			if err := CheckMacTarget(target); err == nil {
				t.Errorf("accepted noncanonical target %s", target)
			}
			if raw != "00080" && !deviceSpec(Spec{Kind: FromMac, Target: target}) {
				t.Errorf("numeric device classification missed %s", target)
			}
		}
		for _, raw := range []string{"1", "80", "5037", "8710", "65535"} {
			if err := CheckMacTarget(net.JoinHostPort(host, raw)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestForwardLegacyADBSpellingsStillFilterHostKill(t *testing.T) {
	for _, target := range []string{"127.0.0.1:05037", "localhost:+5037", "[::1]:05037"} {
		e := newTestEnv(t, 41)
		// Bypass admission deliberately: even a legacy in-memory entry must use
		// numeric device classification, independently of canonical validation.
		live := &live{info: Info{Spec: Spec{Name: "legacy-adb", Kind: FromMac, Target: target}}, stop: make(chan struct{})}
		client, server := net.Pipe()
		done := make(chan struct{})
		go func() { e.m.handle(live, server); server.Close(); close(done) }()
		client.SetDeadline(time.Now().Add(time.Second))
		if _, err := client.Write(encodeRequest("host:kill")); err != nil {
			t.Fatal(err)
		}
		reply, err := io.ReadAll(client)
		client.Close()
		<-done
		if err != nil || !strings.HasPrefix(string(reply), "FAIL") || !strings.Contains(string(reply), "host:kill") {
			t.Fatalf("%s: %q %v", target, reply, err)
		}
		if len(e.rev.opened) != 0 {
			t.Fatalf("host:kill reached reverse stream for %s", target)
		}
	}
}

func TestForwardLabelEditPreservesConnectionAndMacConsent(t *testing.T) {
	e := newTestEnv(t, 41)
	e.rev.set("labels", echoServer(t))
	info, err := e.m.Open(context.Background(), Spec{Name: "labels", Kind: FromMac, Target: "localhost:3000", TCP: freePort(t), Label: "old"})
	if err != nil {
		t.Fatal(err)
	}
	conn := dialUnix(t, info.Socket)
	defer conn.Close()
	echo := func() {
		t.Helper()
		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
			t.Fatalf("echo %q %v", buf, err)
		}
	}
	echo()
	before := len(e.mac.seen())
	spec := info.Spec
	spec.Label = "new"
	updated, err := e.m.Update(context.Background(), spec.Name, spec)
	if err != nil || updated.Label != "new" || updated.TCP != info.TCP || updated.Created != info.Created {
		t.Fatalf("label update: %+v %v", updated, err)
	}
	if len(e.mac.seen()) != before {
		t.Fatalf("label edit contacted Mac: %v", e.mac.seen()[before:])
	}
	echo()
	body, err := os.ReadFile(e.m.stateFile())
	if err != nil {
		t.Fatal(err)
	}
	var saved []Info
	if err := json.Unmarshal(body, &saved); err != nil || len(saved) != 1 || saved[0].Label != "new" {
		t.Fatalf("not persisted: %s %v", body, err)
	}
	e.mac.deny = io.ErrClosedPipe
	if _, err := e.m.Update(context.Background(), spec.Name, spec); err != nil {
		t.Fatalf("unchanged edit required Mac: %v", err)
	}
	if len(e.mac.seen()) != before {
		t.Fatal("unchanged edit contacted Mac")
	}
}

func TestForwardBusyEditKeepsOriginalWithoutMacOperations(t *testing.T) {
	e := newTestEnv(t, 41)
	e.rev.set("prebind", echoServer(t))
	info, err := e.m.Open(context.Background(), Spec{Name: "prebind", Kind: FromMac, Target: "localhost:3000", TCP: freePort(t)})
	if err != nil {
		t.Fatal(err)
	}
	conn := dialUnix(t, info.Socket)
	defer conn.Close()
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	before := len(e.mac.seen())
	spec := info.Spec
	spec.TCP = busy.Addr().(*net.TCPAddr).Port
	if _, err := e.m.Update(context.Background(), spec.Name, spec); err == nil {
		t.Fatal("busy port accepted")
	}
	if len(e.mac.seen()) != before {
		t.Fatalf("busy edit contacted Mac: %v", e.mac.seen()[before:])
	}
	if _, err := conn.Write([]byte("kept")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "kept" {
		t.Fatalf("original connection lost: %q %v", buf, err)
	}
}

func TestForwardEditReservesNewTCPBeforeClosingMac(t *testing.T) {
	e := newTestEnv(t, 41)
	info, err := e.m.Open(context.Background(), Spec{Name: "reserved", Kind: FromMac, Target: "localhost:3000"})
	if err != nil {
		t.Fatal(err)
	}
	spec := info.Spec
	spec.TCP = freePort(t)
	probed := false
	e.mac.onClose = func(name string) {
		if name != spec.Name {
			return
		}
		probed = true
		probe, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(spec.TCP)))
		if err == nil {
			probe.Close()
			t.Error("new listener was free when Mac close was sent")
		}
	}
	if _, err := e.m.Update(context.Background(), spec.Name, spec); err != nil {
		t.Fatal(err)
	}
	if !probed {
		t.Fatal("no Mac close")
	}
}

func TestForwardUpdateAfterShutdownHasNoSideEffects(t *testing.T) {
	e := newTestEnv(t, 41)
	info, err := e.m.Open(context.Background(), Spec{Name: "stopped", Kind: FromMac, Target: "localhost:3000", TCP: freePort(t)})
	if err != nil {
		t.Fatal(err)
	}
	e.m.Shutdown()
	before := len(e.mac.seen())
	for _, labelOnly := range []bool{false, true} {
		spec := info.Spec
		if labelOnly {
			spec.Label = "late"
		} else {
			spec.Target = "localhost:3100"
		}
		if _, err := e.m.Update(context.Background(), spec.Name, spec); err == nil || !strings.Contains(err.Error(), "停止") {
			t.Fatalf("update after shutdown: %v", err)
		}
	}
	if len(e.mac.seen()) != before {
		t.Fatalf("stopped update contacted Mac: %v", e.mac.seen()[before:])
	}
	probe, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(info.TCP)))
	if err != nil {
		t.Fatalf("stopped manager reopened port: %v", err)
	}
	probe.Close()
}

func TestForwardHTTPUpdateUsesPathNameWhenOmitted(t *testing.T) {
	e := newTestEnv(t, 41)
	if rr := forwardHTTP(t, e.m, "POST", "/api/channels/open", `{"name":"path-name","fromMac":"localhost:3000"}`); rr.Code != 200 {
		t.Fatal(rr.Body)
	}
	if rr := forwardHTTP(t, e.m, "PUT", "/api/channels/path-name", `{"fromMac":"localhost:3000","label":"updated"}`); rr.Code != 200 {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	info, _ := e.m.Get("path-name")
	if info.Label != "updated" || info.TCP != 0 {
		t.Fatalf("update changed listener: %+v", info)
	}
}

func TestForwardLegacyDeviceSpellingsAreRevoked(t *testing.T) {
	e := newTestEnv(t, 41)
	for i, target := range []string{"127.0.0.1:05037", "localhost:+5037", "[::1]:08710", "localhost:+8710"} {
		name := "legacy-" + strconv.Itoa(i)
		item := &live{info: Info{Spec: Spec{Name: name, Kind: FromMac, Target: target}}, conns: map[net.Conn]struct{}{}, stop: make(chan struct{})}
		e.m.mu.Lock()
		e.m.open[name] = item
		e.m.mu.Unlock()
	}
	e.m.Revoke(true)
	if list := e.m.List(); len(list) != 0 {
		t.Fatalf("device-only revoke retained aliases: %+v", list)
	}
}

func TestForwardConcurrentLabelEditsAndConnections(t *testing.T) {
	e := newTestEnv(t, 41)
	e.rev.set("concurrent-label", echoServer(t))
	info, err := e.m.Open(context.Background(), Spec{Name: "concurrent-label", Kind: FromMac, Target: "localhost:3000"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		for i := 0; i < 100; i++ {
			spec := info.Spec
			spec.Label = strconv.Itoa(i)
			if _, err := e.m.Update(context.Background(), spec.Name, spec); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for i := 0; i < 100; i++ {
		c := dialUnix(t, info.Socket)
		if _, err := c.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 1)
		if _, err := io.ReadFull(c, b); err != nil {
			t.Fatal(err)
		}
		c.Close()
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
