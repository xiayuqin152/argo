package main

// Tests use ARGO_PORT_RANGE when assigned, otherwise disjoint 400-port
// process chunks below the local kernel's ephemeral range. Per-port leases
// remain held until test cleanup, including while a probe is closed for the
// daemon's later bind.

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/gateway"
	"loom/internal/testisolate"
)

const (
	testPortLow  = testisolate.PortLow
	testPortHigh = testisolate.PortHigh
	testPortStep = testisolate.PortStep
)

// testPortDefaults are the TCP ports the product opens unless configured
// otherwise: `loomd serve` (serve.go) and the built-in gateway
// (gateway.DefaultListen). A test daemon must never propose one of them, or a
// restart of the user's live install could bind the test's port (and the Mac
// app could connect to the wrong daemon).
func testPortDefaults() []int {
	_, gatewayPort, err := net.SplitHostPort(gateway.DefaultListen)
	if err != nil {
		panic("gateway.DefaultListen: " + err.Error())
	}
	port, err := strconv.Atoi(gatewayPort)
	if err != nil {
		panic("gateway.DefaultListen port: " + err.Error())
	}
	return []int{defaultPort, port}
}

// testPortAllowed reports whether a candidate may be handed to a test.
func testPortAllowed(port, avoid int) bool {
	if port == avoid {
		return false
	}
	for _, reserved := range testPortDefaults() {
		if port == reserved {
			return false
		}
	}
	return true
}

// testPort returns a unique loopback port from the assigned/default range. The
// port stays reserved for this test until it ends (testisolate.Listener), so
// another test cannot take it between the probe and the daemon's bind.
func testPort(t *testing.T, avoid int) int {
	t.Helper()
	return testisolate.Port(t, func(port int) bool { return !testPortAllowed(port, avoid) })
}

// testListener binds a unique loopback port from the assigned/default range and
// keeps it bound. Callers that must own the port use it directly.
func testListener(t *testing.T, avoid int) (net.Listener, int) {
	t.Helper()
	return testisolate.Listener(t, func(port int) bool { return !testPortAllowed(port, avoid) })
}

// TestTestPortsSkipArgoDefaults keeps the allocator off every port the product
// uses by default. Mutation: make testPortAllowed return true → red.
func TestTestPortsSkipArgoDefaults(t *testing.T) {
	t.Parallel()
	defaults := testPortDefaults()
	if len(defaults) < 2 {
		t.Fatalf("production defaults discovered: %v", defaults)
	}
	for _, port := range defaults {
		if port < testPortLow || port >= testPortHigh {
			continue // outside the test range: nothing to skip
		}
		if testPortAllowed(port, 0) {
			t.Fatalf("test port allocator can hand out the production default %d", port)
		}
	}
	// The default ports are skipped for every chunk, not only the first.
	for lo := testPortLow; lo < testPortHigh; lo += testPortStep {
		for port := lo; port < lo+testPortStep && port < testPortHigh; port++ {
			for _, reserved := range defaults {
				if port == reserved && testPortAllowed(port, 0) {
					t.Fatalf("chunk %d can hand out the production default %d", lo, port)
				}
			}
		}
	}
}

// A freePort lease prevents other allocator callers from taking a closed
// probe before the daemon binds. Assigned ranges may overlap the kernel's
// ephemeral range; the unassigned default retains its original boundary.
func TestFreePortOwnership(t *testing.T) {
	t.Parallel()
	if value := os.Getenv("ARGO_PORT_RANGE"); value != "" {
		parts := strings.Split(value, "-")
		if len(parts) != 2 {
			t.Fatalf("ARGO_PORT_RANGE: %q", value)
		}
		low, errLow := strconv.Atoi(parts[0])
		high, errHigh := strconv.Atoi(parts[1])
		if errLow != nil || errHigh != nil || low < 1 || high > 65535 || high < low {
			t.Fatalf("ARGO_PORT_RANGE: %q", value)
		}
		// More rounds than the assignment's capacity proves test cleanup
		// returns leases rather than consuming a process-lifetime chunk.
		for i := 0; i < high-low+2; i++ {
			t.Run(fmt.Sprintf("assigned_round_%d", i), func(t *testing.T) {
				port := freePort(t)
				if port < low || port > high || !testPortAllowed(port, 0) {
					t.Fatalf("freePort %d outside allowed assignment %s", port, value)
				}
				other := freePort(t)
				if other == port {
					t.Fatalf("closed probe %d was allocated twice before cleanup", port)
				}
				listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
				if err != nil {
					t.Fatal("bind after closed probe:", err)
				}
				if err := listener.Close(); err != nil {
					t.Fatal(err)
				}
			})
		}
		return
	}
	b, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		t.Skip("kernel ephemeral range is not readable")
	}
	fields := strings.Fields(string(b))
	if len(fields) != 2 {
		t.Fatalf("ip_local_port_range: %q", b)
	}
	low, errLow := strconv.Atoi(fields[0])
	high, errHigh := strconv.Atoi(fields[1])
	if errLow != nil || errHigh != nil {
		t.Fatalf("ip_local_port_range: %q", b)
	}
	for i := 0; i < 50; i++ {
		if port := freePort(t); port >= low && port <= high {
			t.Fatalf("freePort returned %d, inside the kernel ephemeral range %d-%d", port, low, high)
		}
	}
}

// Exercise the real binary's two binds with the same closed-probe leases
// used by the existing integration fixtures. All state and processes belong
// to newE2E's private Scope; no installed daemon is involved.
func TestTestPortsStartDaemonAndGateway(t *testing.T) {
	e := newE2E(t)
	e.startDaemon()
	data, err := os.ReadFile(filepath.Join(e.base, "config", "loom", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Gateway struct{ Listen string }
		Tasks   struct{ MaxCPU, MaxMem float64 }
	}
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	_, value, err := net.SplitHostPort(config.Gateway.Listen)
	if err != nil {
		t.Fatal(err)
	}
	gatewayPort, err := strconv.Atoi(value)
	if err != nil || gatewayPort == 0 || gatewayPort == e.port() || !testPortAllowed(gatewayPort, 0) {
		t.Fatalf("factory gateway port %q: %v", value, err)
	}
	if config.Tasks.MaxCPU != 1 || config.Tasks.MaxMem != 1 {
		t.Fatalf("factory dispatch limits changed: %+v", config.Tasks)
	}
	t.Cleanup(func() {
		if out, err := e.loomd("stop"); err != nil {
			t.Errorf("stop private daemon: %v %s", err, out)
		}
	})
	token, err := e.loomd("token")
	if err != nil {
		t.Fatal("private daemon token command:", err)
	}
	e.token = strings.TrimSpace(token)
	if status := e.api(http.MethodGet, "/api/health", nil, nil); status != http.StatusOK {
		t.Fatalf("private daemon health: %d", status)
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", gatewayPort), 2*time.Second)
	if err != nil {
		t.Fatal("private gateway bind:", err)
	}
	conn.Close()
	t.Logf("private daemon/gateway bound leased ports %d/%d", e.port(), gatewayPort)
}
