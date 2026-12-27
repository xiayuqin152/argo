package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/derp/derpserver"
	"tailscale.com/net/stun"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

func TestGatewayAddress(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input string
		want  string
	}{
		{"default", `{"port":4321}`, "127.0.0.1:4321"},
		{"IPv6", `{"port":4321,"ipv6Loopback":true}`, "[::1]:4321"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var cfg config
			if err := json.Unmarshal([]byte(tt.input), &cfg); err != nil {
				t.Fatal(err)
			}
			if got := cfg.gatewayAddress(); got != tt.want {
				t.Fatalf("gateway address = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestKeyPermissionsAndInvalidKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "identity.json")
	k, err := loadKey(path)
	if err != nil || k.Private.IsZero() {
		t.Fatal("new key")
	}
	b, _ := json.Marshal(k)
	os.WriteFile(path, b, 0644)
	if _, err = loadKey(path); err == nil {
		t.Fatal("accepted world-readable PSK")
	}
	os.Chmod(path, 0600)
	if _, err = loadKey(path); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(path, []byte(`{}`), 0600)
	if _, err = loadKey(path); err == nil {
		t.Fatal("accepted zero identity")
	}
	os.Remove(path)
	os.Symlink(filepath.Join(dir, "other"), path)
	if _, err = loadKey(path); err == nil {
		t.Fatal("accepted symlink key")
	}
}

// Runs the actual single-port helper, private DERP/STUN and the main module's
// real TLS gateway. No user service, gateway or public relay is contacted.
func TestPrivateRelayGatewayE2E(t *testing.T) {
	binary := os.Getenv("TAILCAT_GATEWAY_TEST_BINARY")
	helper := os.Getenv("TAILCAT_HELPER_BINARY")
	if binary == "" || helper == "" {
		t.Skip("run scripts/test-tailcat.sh for real private relay/gateway integration")
	}
	t.Setenv("IN_TS_TEST", "true")
	d := derpserver.New(key.NewNode(), func(string, ...any) {})
	relay := httptest.NewUnstartedServer(derpserver.Handler(d))
	relay.Config.TLSNextProto = make(map[string]func(*http.Server, *tls.Conn, http.Handler))
	relay.StartTLS()
	defer relay.Close()
	defer d.Close()
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	go func() {
		b := make([]byte, 65536)
		for {
			n, from, err := pc.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			if tx, err := stun.ParseBindingRequest(b[:n]); err == nil {
				pc.WriteToUDPAddrPort(stun.Response(tx, from), from)
			}
		}
	}()
	region := &tailcfg.DERPRegion{RegionID: 1, RegionCode: "private-test", Nodes: []*tailcfg.DERPNode{{Name: "t1", RegionID: 1, HostName: "127.0.0.1", IPv4: "127.0.0.1", IPv6: "none", DERPPort: relay.Listener.Addr().(*net.TCPAddr).Port, STUNPort: pc.LocalAddr().(*net.UDPAddr).Port, InsecureForTests: true}}}
	identity := tailcat.NewPrivateKey()
	identity.Public.RegionID = 0
	identity.Public.Region = []*tailcfg.DERPRegion{region}
	dir := t.TempDir()
	seed := filepath.Join(dir, "seed.json")
	b, _ := json.Marshal(identity)
	if err := os.WriteFile(seed, b, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestTailcat(GatewayE2E|BundledCLI)$", "-test.v", "-test.timeout=80s")
	cmd.Env = append(os.Environ(), "TAILCAT_HELPER_BINARY="+helper, "TAILCAT_TEST_IDENTITY="+seed)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("private integration failed: %v\n%s", err, out)
	}
	t.Log(string(out))
}
