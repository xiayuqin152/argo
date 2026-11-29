package tailtransport

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"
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
func TestManagerSavedIntentAndRedactedStatus(t *testing.T) {
	dir := t.TempDir()
	m := New(dir, 4321)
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
	n := New(dir, 4321)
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
