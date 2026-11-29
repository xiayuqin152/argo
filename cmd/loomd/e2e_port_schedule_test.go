package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// More fixtures than the ten-port assignment must be able to wait for
// t.Parallel without holding leases. Keep executable preparation before the
// pause, as the other e2e tests do, then exercise both real binds after it.
func TestE2EPortsWaitForParallel(t *testing.T) {
	for i := 0; i < 12; i++ {
		t.Run(fmt.Sprintf("fixture_%02d", i), func(t *testing.T) {
			e := newE2E(t)
			if err := os.WriteFile(filepath.Join(e.base, "bin", "fakecc"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Parallel()
			e.startDaemon()
			t.Cleanup(func() {
				if out, err := e.loomd("stop"); err != nil {
					t.Errorf("stop private daemon: %v %s", err, out)
				}
			})
			out, err := e.loomd("token")
			if err != nil {
				t.Fatal(err)
			}
			e.token = strings.TrimSpace(out)
			if status := e.api(http.MethodGet, "/api/health", nil, nil); status != http.StatusOK {
				t.Fatalf("private daemon health: %d", status)
			}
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
			if config.Tasks.MaxCPU != 1 || config.Tasks.MaxMem != 1 || strings.HasSuffix(config.Gateway.Listen, ":0") {
				t.Fatalf("factory startup config: %+v", config)
			}
			conn, err := net.DialTimeout("tcp", config.Gateway.Listen, 2*time.Second)
			if err != nil {
				t.Fatal("private gateway bind:", err)
			}
			conn.Close()
			t.Logf("factory gateway bound %s", config.Gateway.Listen)
		})
	}
}
