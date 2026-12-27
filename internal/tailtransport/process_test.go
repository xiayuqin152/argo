package tailtransport

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/control"
)

func fakeHelper(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "helper")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return p
}
func TestChildFailureAndNoSecretInErrors(t *testing.T) {
	secret := "tcPRIVATE_PSK_must_not_leak"
	for _, exe := range []string{filepath.Join(t.TempDir(), "missing"), fakeHelper(t, "read config\nprintf '%s\\n' '{\"error\":\"tcPRIVATE_PSK_must_not_leak\"}'\n")} {
		_, _, err := Start(context.Background(), exe, Config{Mode: "forward", Address: secret, Port: 1234})
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("unsafe error: %v", err)
		}
	}
}

// A payload larger than a pipe buffer forces Encode to fail when the helper
// closes stdin without reading it. Disable automatic GC so leaked read ends
// remain observable rather than being reclaimed during the assertion.
func TestConfigWriteFailureClosesOutputWithoutGC(t *testing.T) {
	oldGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(oldGC)
	exe := fakeHelper(t, "exec 0<&-\nexit 0\n")
	cfg := Config{Mode: "forward", Address: strings.Repeat("x", 1<<20), Port: 1234}
	failStart := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		child, _, err := Start(ctx, exe, cfg)
		if child != nil {
			child.Close()
		}
		if err == nil || child != nil {
			t.Fatal("helper that closes stdin must fail startup")
		}
	}
	// Initialize runtime poll/process descriptors before taking the baseline.
	failStart()
	descriptors := func() int {
		t.Helper()
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	before := descriptors()
	for i := 0; i < 16; i++ {
		failStart()
	}
	if after := descriptors(); after != before {
		t.Fatalf("startup failure leaked file descriptors without GC: before=%d after=%d", before, after)
	}
}

func TestChildOwnsOnlyItsProcessAndStdin(t *testing.T) {
	exe := fakeHelper(t, "read config\n[ \"$#\" -eq 0 ] || exit 2\nprintf '%s\\n' '{\"port\":1234,\"path\":\"relay\"}'\nwhile read line; do :; done\n")
	a, _, err := Start(context.Background(), exe, Config{Mode: "forward", Address: "private", Port: 1234})
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := Start(context.Background(), exe, Config{Mode: "forward", Port: 1234})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	a.Close()
	select {
	case <-a.Done():
	case <-time.After(time.Second):
		t.Fatal("child not reaped")
	}
	select {
	case <-b.Done():
		t.Fatal("closed another host child")
	default:
	}
}
func TestManagerSendsGatewayListenerToHelper(t *testing.T) {
	for _, tt := range []struct {
		ip       string
		wantFlag string
	}{
		{"::1", "true"},
		{"127.0.0.1", ""},
		{"::ffff:127.0.0.1", ""},
		{"::", ""},
		{"2001:db8::1", ""},
	} {
		t.Run(tt.ip, func(t *testing.T) {
			dir := t.TempDir()
			m := New(dir, &net.TCPAddr{IP: net.ParseIP(tt.ip), Port: 4321})
			defer m.Close()
			exe := fakeHelper(t, `IFS= read -r config
printf '%s\n' "$config" > "${0%/*}/config.json"
printf '%s\n' '{"address":"fixture-relay"}'
while read line; do :; done
`)
			m.helper = func(string) (string, error) { return exe, nil }
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := m.start(ctx); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			if got := string(fields["ipv6Loopback"]); got != tt.wantFlag {
				t.Fatalf("IPv6 loopback flag = %q, want %q", got, tt.wantFlag)
			}
			var cfg Config
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			if cfg.Mode != "serve" || cfg.Port != 4321 || cfg.KeyFile != filepath.Join(dir, "tailcat", "identity.json") {
				t.Fatalf("unexpected serve config: %+v", cfg)
			}
		})
	}
}

func TestManagerSavedIntentAndRedactedStatus(t *testing.T) {
	dir := t.TempDir()
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4321}
	m := New(dir, addr)
	defer m.Close()
	exe := fakeHelper(t, "read config\nprintf '%s\\n' '{\"address\":\"tcPRIVATE_PSK_must_not_leak\"}'\nwhile read line; do :; done\n")
	m.helper = func(string) (string, error) { return exe, nil }
	if err := m.start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.dir, "enabled"), []byte("enabled"), 0600); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(m.status())
	if strings.Contains(string(data), "PRIVATE") || !m.status().Running {
		t.Fatalf("status %s", data)
	}
	m.Close()
	n := New(dir, addr)
	n.helper = m.helper
	defer n.Close()
	n.StartSaved()
	if !n.status().Running {
		t.Fatal("saved intent did not restart")
	}
	n.child.Close()
	if n.status().Running || n.status().Error == "" {
		t.Fatal("exit not surfaced")
	}
	// An exited helper never respawns by status polling.
	for i := 0; i < 5; i++ {
		if n.status().Running {
			t.Fatal("unexpected automatic restart")
		}
	}
}
func TestCodeEnvelope(t *testing.T) {
	c := Code{Address: "secret", Host: "127.0.0.1", Port: 23, Fingerprint: "pin"}
	raw := c.Encode()
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(raw, "argotc1:"))
	if err != nil {
		t.Fatal(err)
	}
	var got Code
	if err = json.Unmarshal(b, &got); err != nil || got != c {
		t.Fatal("envelope round trip")
	}
}

func waitForPIDFile(t *testing.T, path string, within time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil {
			pid, perr := strconv.Atoi(strings.TrimSpace(string(b)))
			if perr == nil && pid > 0 {
				t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for helper pid file %s", path)
	return 0
}

func waitForProcessGone(t *testing.T, pid int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("helper process %d still alive after %v", pid, within)
}

func TestManagerCloseCancelsBlockedStartSaved(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "helper.pid")
	m := New(dir, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4321})
	if err := os.MkdirAll(m.dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.dir, "enabled"), []byte("enabled\n"), 0600); err != nil {
		t.Fatal(err)
	}
	exe := fakeHelper(t, fmt.Sprintf("IFS= read -r config\nprintf '%%d\\n' \"$$\" > %q.tmp && mv %q.tmp %q\nexec sleep 60\n", pidFile, pidFile, pidFile))
	m.helper = func(string) (string, error) { return exe, nil }

	done := make(chan struct{})
	go func() {
		defer close(done)
		m.StartSaved()
	}()
	pid := waitForPIDFile(t, pidFile, 2*time.Second)

	start := time.Now()
	m.Close()
	if elapsed := time.Since(start); elapsed >= 3*time.Second {
		t.Fatalf("Close blocked for %v while StartSaved was waiting for readiness, want < 3s", elapsed)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("StartSaved did not return after Manager.Close")
	}
	waitForProcessGone(t, pid, time.Second)
}

func TestManagerCloseCancelsBlockedEnableRPC(t *testing.T) {
	ctlState, err := os.MkdirTemp("", "tc-ctl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(ctlState) })
	t.Setenv("XDG_STATE_HOME", ctlState)

	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	ctl := control.NewServer()
	if err := ctl.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctl.Close() })

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "helper.pid")
	m := New(dir, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4321})
	exe := fakeHelper(t, fmt.Sprintf("IFS= read -r config\nprintf '%%d\\n' \"$$\" > %q.tmp && mv %q.tmp %q\nexec sleep 60\n", pidFile, pidFile, pidFile))
	m.helper = func(string) (string, error) { return exe, nil }
	m.Register(ctl)

	callErr := make(chan error, 1)
	go func() {
		var st Status
		callErr <- control.Call(context.Background(), "gateway.tailcat", map[string]string{"action": "enable"}, &st)
	}()
	pid := waitForPIDFile(t, pidFile, 2*time.Second)

	start := time.Now()
	m.Close()
	if elapsed := time.Since(start); elapsed >= 3*time.Second {
		t.Fatalf("Close blocked for %v while gateway.tailcat enable was waiting for readiness, want < 3s", elapsed)
	}
	select {
	case err := <-callErr:
		if err == nil {
			t.Fatal("gateway.tailcat enable succeeded despite Manager.Close")
		}
	case <-time.After(time.Second):
		t.Fatal("gateway.tailcat enable RPC did not return after Manager.Close")
	}
	if _, err := os.Stat(filepath.Join(m.dir, "enabled")); !os.IsNotExist(err) {
		t.Fatalf("enabled marker should not exist after canceled enable: %v", err)
	}
	waitForProcessGone(t, pid, time.Second)

	// Calling StartSaved after Close must not spawn the helper.
	called := false
	m.helper = func(string) (string, error) {
		called = true
		return exe, nil
	}
	if err := os.MkdirAll(m.dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.dir, "enabled"), []byte("enabled\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m.StartSaved()
	if called {
		t.Fatal("StartSaved spawned helper after Manager.Close")
	}
}
