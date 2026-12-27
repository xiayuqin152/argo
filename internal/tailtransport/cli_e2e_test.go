package tailtransport_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/gateway"
	"loom/internal/ptyd"
	"loom/internal/tailtransport"
)

// Tests the actual embedded-helper distribution and user CLI/control-socket
// wiring, separate from the transport-level TLS test. No live daemon involved.
func TestTailcatBundledCLI(t *testing.T) {
	exe, seed := os.Getenv("TAILCAT_LOOMD_BINARY"), os.Getenv("TAILCAT_TEST_IDENTITY")
	helper := os.Getenv("TAILCAT_HELPER_BINARY")
	if exe == "" || seed == "" || helper == "" {
		t.Skip("scripts/test-tailcat.sh fixture")
	}
	root := t.TempDir()
	for key, sub := range map[string]string{"HOME": "home", "XDG_CONFIG_HOME": "config", "XDG_STATE_HOME": "state", "XDG_DATA_HOME": "data", "XDG_CACHE_HOME": "cache"} {
		p := filepath.Join(root, sub)
		os.MkdirAll(p, 0700)
		t.Setenv(key, p)
	}
	dir := filepath.Join(root, "config", "loom", "gateway", "tailcat")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(seed)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "identity.json"), data, 0600)
	if err = os.WriteFile(filepath.Join(root, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"[::1]:0"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	// Use an available private API port (the gateway itself binds :0).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	apiAddress := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	// A retained telemetry port can equal the requested API port. The API
	// must be bound first so telemetry chooses another port on restart.
	otelPath := filepath.Join(root, "state", "loom", "otel-listen")
	if err = os.MkdirAll(filepath.Dir(otelPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(otelPath, []byte(apiAddress+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "serve", "--port", strconv.Itoa(port))
	stderr, err := os.Create(filepath.Join(root, "serve.stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	cmd.Stderr = stderr
	t.Cleanup(func() {
		if t.Failed() {
			b, err := os.ReadFile(stderr.Name())
			if err != nil {
				t.Error(err)
			} else {
				t.Logf("isolated daemon stderr:\n%s", b)
			}
		}
	})
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		// Production intentionally preserves ptyd/PTYs on serve exit. This
		// fixture owns an empty private ptyd and must also end it explicitly.
		socket, _ := ptyd.SocketPath()
		privatePTYD := &ptyd.Client{Socket: socket}
		pid, _ := privatePTYD.Ping()
		defer func() {
			if pid <= 0 {
				return
			}
			argv, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
			if err != nil {
				return
			}
			if !bytes.Equal(argv, []byte(exe+"\x00ptyd\x00")) {
				t.Error("private ptyd ownership mismatch")
				return
			}
			syscall.Kill(pid, syscall.SIGTERM)
			for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				if _, err := privatePTYD.Ping(); err != nil {
					return
				}
			}
			syscall.Kill(pid, syscall.SIGKILL)
			t.Error("private ptyd needed forced cleanup")
		}()
		cmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	}()
	call := func(args ...string) (string, error) {
		c := exec.CommandContext(ctx, exe, args...)
		b, e := c.CombinedOutput()
		return string(b), e
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		if out, err := call("tailcat", "status"); err == nil && strings.Contains(out, "enabled=false") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("isolated daemon did not start")
		}
		time.Sleep(40 * time.Millisecond)
	}
	otelAddress, err := os.ReadFile(otelPath)
	if err != nil || strings.TrimSpace(string(otelAddress)) == apiAddress {
		t.Fatalf("telemetry did not release the API port: %v %q", err, otelAddress)
	}
	t.Log("API listener held before telemetry; retained conflicting port reassigned")
	if out, err := call("tailcat", "enable"); err != nil || !strings.Contains(out, "running=true") {
		t.Fatal("embedded helper enable failed")
	}
	decode := func(out string) tailtransport.Code {
		t.Helper()
		for _, w := range strings.Fields(out) {
			if strings.HasPrefix(w, "argotc1:") {
				b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(w, "argotc1:"))
				var c tailtransport.Code
				if err != nil || json.Unmarshal(b, &c) != nil || c.Address == "" {
					t.Fatal("invalid connection code")
				}
				return c
			}
		}
		t.Fatal("no connection code")
		return tailtransport.Code{}
	}
	out, err := call("tailcat", "code")
	if err != nil {
		t.Fatal("code command failed")
	}
	code := decode(out)
	if code.Pair != "" || code.Port < 1 || code.Fingerprint == "" {
		t.Fatal("switch code fields")
	}
	out, err = call("pair", "--transport", "tailcat", "--host", "dev.example", "--no-qr")
	if err != nil {
		t.Fatal("Tailcat pair command failed")
	}
	paired := decode(out)
	pair, err := gateway.ParseCode(paired.Pair)
	if err != nil || pair.Host != "dev.example" || pair.Port != code.Port || pair.Fingerprint != code.Fingerprint || paired.Address != code.Address {
		t.Fatal("pair code mismatch")
	}
	// Reach the daemon's IPv6-only TLS gateway through the bundled server helper.
	forward, ready, err := tailtransport.Start(ctx, helper, tailtransport.Config{Mode: "forward", Address: paired.Address, Port: pair.Port})
	if err != nil {
		t.Fatal(err)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := tls.DialWithDialer(dialer, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(ready.Port)), &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true})
	forward.Close()
	if err != nil {
		t.Fatalf("TLS through Tailcat to the IPv6 gateway: %v", err)
	}
	defer conn.Close()
	if got := gateway.Fingerprint(conn.ConnectionState().PeerCertificates[0].Raw); got != pair.Fingerprint {
		t.Fatalf("Tailcat reached gateway with unexpected fingerprint %q", got)
	}
	out, err = call("tailcat", "status")
	if err != nil || strings.Contains(out, code.Address) || strings.Contains(out, "argotc1:") {
		t.Fatal("status disclosed credential")
	}
	for _, name := range []string{"identity.json", "enabled"} {
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil || st.Mode().Perm()&0077 != 0 {
			t.Fatal("credential/intent permission")
		}
	}
	if out, err = call("tailcat", "disable"); err != nil || !strings.Contains(out, "running=false") {
		t.Fatal("disable command failed")
	}
	if out, err = call("tailcat", "enable"); err != nil || !strings.Contains(out, "running=true") {
		t.Fatal("explicit restart failed")
	}
	out, err = call("tailcat", "code")
	if err != nil || decode(out).Address != code.Address {
		t.Fatal("restart changed identity")
	}
	if _, err = call("tailcat", "disable"); err != nil {
		t.Fatal("final disable failed")
	}
	if out, err = call("stop"); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	ln, err = net.Listen("tcp", apiAddress)
	if err != nil {
		t.Fatalf("API listener survived stop: %v", err)
	}
	// An occupied API port must fail explicitly and leave its owner alone.
	out, err = call("serve", "--port", strconv.Itoa(port))
	ln.Close()
	if err == nil || !strings.Contains(out, "已被占用") {
		t.Fatalf("occupied API port: %v %s", err, out)
	}
	if out, err = call("serve", "--port", "0"); err == nil || !strings.Contains(out, "invalid port 0") {
		t.Fatalf("API port zero contract: %v %s", err, out)
	}
	// A failure after binding the API must release it too.
	if err = os.WriteFile(otelPath, []byte("not-a-loopback-address\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err = call("serve", "--port", strconv.Itoa(port)); err == nil || !strings.Contains(out, "invalid OTel loopback listener state") {
		t.Fatalf("feature startup failure: %v %s", err, out)
	}
	ln, err = net.Listen("tcp", apiAddress)
	if err != nil {
		t.Fatalf("API listener survived startup failure: %v", err)
	}
	ln.Close()
	t.Log("stop, occupied API port, rejected port zero and startup-error cleanup verified")
}
