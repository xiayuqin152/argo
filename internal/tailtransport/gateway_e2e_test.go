package tailtransport_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/gateway"
	"loom/internal/tailtransport"
)

func TestTailcatGatewayE2E(t *testing.T) {
	exe, seed := os.Getenv("TAILCAT_HELPER_BINARY"), os.Getenv("TAILCAT_TEST_IDENTITY")
	if exe == "" || seed == "" {
		t.Skip("private relay fixture: scripts/test-tailcat.sh")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Second)
	defer cancel()
	// Private fake API, dev egress destination, real TLS gateway. No Agent CLI.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "private-loom-api") }))
	defer api.Close()
	g, err := gateway.New(gateway.Options{Listen: "127.0.0.1:0", Dir: t.TempDir(), API: strings.TrimPrefix(api.URL, "http://"), Token: strings.Repeat("a", 64), Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err = g.Start(); err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	port := g.Addr().(*net.TCPAddr).Port
	key := filepath.Join(t.TempDir(), "identity.json")
	data, err := os.ReadFile(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(key, data, 0600); err != nil {
		t.Fatal(err)
	}
	startServer := func() (*tailtransport.Child, string) {
		t.Helper()
		c, r, err := tailtransport.Start(ctx, exe, tailtransport.Config{Mode: "serve", Port: port, KeyFile: key})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		return c, r.Address
	}
	server, address := startServer()
	startForward := func(remotePort int) (*tailtransport.Child, string) {
		t.Helper()
		c, r, err := tailtransport.Start(ctx, exe, tailtransport.Config{Mode: "forward", Address: address, Port: remotePort})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		t.Logf("actual Tailcat path=%s; local listener only", r.Path)
		return c, net.JoinHostPort("127.0.0.1", fmt.Sprint(r.Port))
	}
	forward, local := startForward(port)
	dial := func(addr, fp string) (*tls.Conn, error) {
		return tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 || gateway.Fingerprint(raw[0]) != fp {
				return errors.New("pin mismatch")
			}
			return nil
		}})
	}
	if c, err := dial(local, strings.Repeat("x", 43)); err == nil {
		c.Close()
		t.Fatal("wrong pin accepted")
	}
	device, token := "", ""
	open := func(addr string, header map[string]any) (*tls.Conn, *bufio.Reader, map[string]any) {
		t.Helper()
		c, err := dial(addr, g.Fingerprint())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(8 * time.Second))
		header["v"] = 1
		header["device"] = device
		if _, ok := header["token"]; !ok {
			header["token"] = token
		}
		if err = json.NewEncoder(c).Encode(header); err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReader(c)
		line, err := r.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var reply map[string]any
		if err = json.Unmarshal(line, &reply); err != nil {
			t.Fatal(err)
		}
		return c, r, reply
	}
	info, err := g.NewPairing("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	pair, err := gateway.ParseCode(info.Code)
	if err != nil {
		t.Fatal(err)
	}
	p, _, reply := open(local, map[string]any{"op": "pair", "secret": pair.Secret, "name": "private test"})
	p.Close()
	if reply["ok"] != true {
		t.Fatal("pair refused")
	}
	device = reply["device"].(string)
	token = reply["token"].(string)
	refused, _, reply := open(local, map[string]any{"op": "token", "token": strings.Repeat("b", 43)})
	refused.Close()
	if reply["ok"] == true {
		t.Fatal("wrong token accepted")
	}
	control, cr, reply := open(local, map[string]any{"op": "control"})
	if reply["ok"] != true {
		t.Fatal("control refused")
	}
	line, err := cr.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var hello map[string]any
	json.Unmarshal(line, &hello)
	if hello["type"] != "hello" {
		t.Fatal("missing hello")
	}
	h, hr, reply := open(local, map[string]any{"op": "http"})
	if reply["ok"] != true {
		t.Fatal("http refused")
	}
	fmt.Fprint(h, "GET /api/health HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
	response, err := http.ReadResponse(hr, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if string(body) != "private-loom-api" {
		t.Fatal("HTTP did not reach dev API")
	}
	// Same authenticated gateway connect op used by the Mac's SOCKS egress.
	dev, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	go func() {
		c, err := dev.Accept()
		if err == nil {
			defer c.Close()
			b := make([]byte, 4)
			io.ReadFull(c, b)
			c.Write(append([]byte("dev:"), b...))
		}
	}()
	egress, er, reply := open(local, map[string]any{"op": "connect", "host": "localhost", "port": dev.Addr().(*net.TCPAddr).Port})
	if reply["ok"] != true {
		t.Fatal("connect refused")
	}
	egress.Write([]byte("ping"))
	got := make([]byte, 8)
	if _, err = io.ReadFull(er, got); err != nil || string(got) != "dev:ping" {
		t.Fatal("dev egress round trip failed")
	}
	// Reverse opening/attach reuses this same forward and device credential.
	rev := make(chan io.ReadWriteCloser, 1)
	revErr := make(chan error, 1)
	go func() {
		c, err := g.OpenReverse(ctx, "test-channel")
		if err != nil {
			revErr <- err
		} else {
			rev <- c
		}
	}()
	line, err = cr.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var notice map[string]any
	json.Unmarshal(line, &notice)
	at, ar, reply := open(local, map[string]any{"op": "attach", "stream": notice["stream"]})
	if reply["ok"] != true {
		t.Fatal("attach refused")
	}
	var reverse io.ReadWriteCloser
	select {
	case reverse = <-rev:
	case err = <-revErr:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("reverse timed out")
	}
	defer reverse.Close()
	go reverse.Write([]byte("attached"))
	got = make([]byte, 8)
	if _, err = io.ReadFull(ar, got); err != nil || string(got) != "attached" {
		t.Fatal("reverse attach round trip")
	}
	at.Close()
	// Only the configured gateway port is served, even with the valid PSK.
	denied, deniedLocal := startForward(dev.Addr().(*net.TCPAddr).Port)
	c, err := net.DialTimeout("tcp", deniedLocal, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(12 * time.Second))
	c.Write([]byte("ping"))
	b := make([]byte, 1)
	if n, _ := c.Read(b); n != 0 {
		t.Fatal("exposed a second port")
	}
	c.Close()
	denied.Close()
	// Independent host helper/listener survives shutting the first one down.
	second, secondLocal := startForward(port)
	defer second.Close()
	forward.Close()
	control.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err = cr.ReadByte(); err == nil {
		t.Fatal("close kept existing flow alive")
	}
	if c, err := net.DialTimeout("tcp", local, 100*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("forward listener survived close")
	}
	alive, _, reply := open(secondLocal, map[string]any{"op": "token"})
	alive.Close()
	if reply["ok"] != true {
		t.Fatal("second helper was affected")
	}
	second.Close()
	server.Close()
	// Ordinary loomd/helper restart retains the identity and accepted device.
	_, restored := startServer()
	if restored != address {
		t.Fatal("Tailcat credential changed across server restart")
	}
	_, restoredLocal := startForward(port)
	alive, _, reply = open(restoredLocal, map[string]any{"op": "token"})
	alive.Close()
	if reply["ok"] != true {
		t.Fatal("existing credential failed after restart")
	}
}
