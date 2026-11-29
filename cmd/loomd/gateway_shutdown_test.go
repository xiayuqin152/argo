package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/procid"
)

func TestGatewayUpgradeCancelsOpenTunnelKeepsTerminal(t *testing.T) {
	t.Parallel()
	testGatewayUpgradeWithOpenTunnel(t, "")
}

// This release check uses real package binaries only when explicitly selected.
// The old input is the released fe550 gateway.
// The legacy gateway recovers through the supported CLI stop/serve commands;
// pairMac models the protocol peer, not the native Mac client's UI or reconnect.
func TestReleasedGatewayFirstMigrationViaSupportedCommands(t *testing.T) {
	newBinary := os.Getenv("MIGRATION_NEW_BINARY")
	if newBinary == "" {
		t.Skip("set MIGRATION_NEW_BINARY and LOOM_TEST_SHARED_LOOMD to the new and released old package binaries")
	}
	for name, binary := range map[string]string{
		sharedBinEnv:           os.Getenv(sharedBinEnv),
		"MIGRATION_NEW_BINARY": newBinary,
	} {
		if !filepath.IsAbs(binary) {
			t.Fatalf("%s must name an absolute executable file: %q", name, binary)
		}
		info, err := os.Stat(binary)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			t.Fatalf("%s must name an executable regular file: %s", name, binary)
		}
	}
	t.Parallel()
	testGatewayUpgradeWithOpenTunnel(t, newBinary)
}

func testGatewayUpgradeWithOpenTunnel(t *testing.T, newBinary string) {
	t.Helper()
	e := newE2E(t)
	gwPort := freePort(t)
	config := fmt.Sprintf(`{"gateway":{"listen":"127.0.0.1:%d"},"tasks":{"maxCPU":1,"maxMem":1}}`, gwPort)
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	m := pairMac(t, e)

	proj := filepath.Join(e.base, "home", "project")
	if err := os.MkdirAll(proj, 0700); err != nil {
		t.Fatal(err)
	}
	var ws struct{ ID string }
	if status := e.project("upgrade", []string{proj}, &ws); status != http.StatusOK {
		t.Fatalf("workspace: %d", status)
	}
	var terminal term
	if status := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "command": []string{"/bin/sh"}}, &terminal); status != http.StatusOK {
		t.Fatalf("terminal: %d", status)
	}
	attached := e.attach(terminal.ID)
	defer attached.CloseNow()
	if err := attached.Write(context.Background(), websocket.MessageBinary, []byte("echo $$ > shell.pid; printf 'before-%s\\n' upgrade\n")); err != nil {
		t.Fatal(err)
	}
	screenUntil(t, attached, "before-upgrade")
	shellFile, err := os.ReadFile(filepath.Join(proj, "shell.pid"))
	if err != nil {
		t.Fatal(err)
	}
	shellPID, err := strconv.Atoi(strings.TrimSpace(string(shellFile)))
	if err != nil {
		t.Fatal(err)
	}
	oldServe, ptydPID := e.servePID(), e.ptydPID()
	oldStart, ptydStart, shellStart := procid.Start(oldServe), procid.Start(ptydPID), procid.Start(shellPID)
	if oldStart == "" || ptydStart == "" || shellStart == "" {
		t.Fatal("private processes have no start identity")
	}

	// Model a browser target that leaves its response open after a request EOF.
	// The gateway must cancel its own read; it cannot rely on this peer to exit.
	upstream, port := testListener(t, e.port())
	release := make(chan struct{})
	requestEnded := make(chan struct{})
	upstreamDone := make(chan error, 1)
	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			upstreamDone <- err
			return
		}
		defer conn.Close()
		request := make([]byte, len("request"))
		if _, err = io.ReadFull(conn, request); err == nil {
			_, err = io.WriteString(conn, "response-open")
		}
		if err == nil {
			_, err = io.Copy(io.Discard, conn)
		}
		close(requestEnded)
		<-release
		upstreamDone <- err
	}()
	defer func() {
		close(release)
		upstream.Close()
		select {
		case err := <-upstreamDone:
			if err != nil {
				t.Error("private upstream:", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("private upstream did not exit")
		}
	}()
	tunnel, reader, reply, err := m.open(map[string]any{"op": "connect", "host": "127.0.0.1", "port": port}, nil)
	if err != nil || reply["ok"] != true {
		t.Fatalf("connect: %v %v", reply, err)
	}
	defer tunnel.Close()
	if _, err := io.WriteString(tunnel, "request"); err != nil {
		t.Fatal(err)
	}
	response := make([]byte, len("response-open"))
	if _, err := io.ReadFull(reader, response); err != nil || string(response) != "response-open" {
		t.Fatalf("tunnel response: %q %v", response, err)
	}
	tunnel.SetDeadline(time.Time{}) // no client timeout may release the regression

	upgradeBinary := e.bin
	if newBinary != "" {
		upgradeBinary = newBinary
	}
	bin, err := os.ReadFile(upgradeBinary)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bin)
	hexSum := hex.EncodeToString(sum[:])
	conn, _, reply, err := m.open(map[string]any{"op": "upgrade", "sha256": hexSum, "size": len(bin)}, bin)
	if err != nil || reply["ok"] != true {
		t.Fatalf("upgrade: %v %v", reply, err)
	}
	conn.Close()
	installed, ok := reply["path"].(string)
	if !ok {
		t.Fatal("upgrade did not return its installed path")
	}
	if newBinary != "" {
		// The released old process must execute its own old deferred gateway
		// cleanup. The fake upstream acknowledges request EOF but deliberately
		// leaves its response open. No signal or timeout releases that peer.
		select {
		case <-requestEnded:
		case <-time.After(10 * time.Second):
			t.Fatal("old gateway did not half-close the fake upstream request")
		}
		if procid.Start(oldServe) != oldStart || e.servePID() != oldServe {
			t.Fatal("released serve unexpectedly exited while upstream response remained open")
		}
		if status := e.api(http.MethodGet, "/api/health", nil, nil); status != 0 {
			t.Fatalf("old API must have shut down before deferred gateway wait: %d", status)
		}
		if status, err := m.health(); err == nil || status != 0 {
			t.Fatalf("old gateway listener must have closed: %d %v", status, err)
		}
		if _, err := os.Stat(filepath.Join(e.state, "loom", "supervise", "upgrade.json")); !os.IsNotExist(err) {
			t.Fatalf("old serve must not have reached upgradeExit yet: %v", err)
		}
		if e.ptydPID() != ptydPID || procid.Start(ptydPID) != ptydStart || procid.Start(shellPID) != shellStart {
			t.Fatal("first-migration wait changed the original ptyd or shell")
		}
		t.Logf("FIRST_MIGRATION_BLOCKED: installed=%s; old serve=%d/%s remains; API/gateway closed; upgradeExit pending; original ptyd=%d/%s shell=%d/%s unchanged", installed, oldServe, oldStart, ptydPID, ptydStart, shellPID, shellStart)
		// Leave the fake response open. The supported new CLI stop command
		// stops the old supervisor through its existing path; no test signal,
		// peer release or timeout fallback may perform the migration.
		e.bin = installed
		if out, err := e.loomd("stop"); err != nil {
			t.Fatalf("supported new CLI stop: %v %s", err, out)
		} else {
			t.Logf("SUPPORTED_STOP: %s stop => %s", installed, strings.TrimSpace(out))
		}
		if e.ptydPID() != ptydPID || procid.Start(ptydPID) != ptydStart || procid.Start(shellPID) != shellStart {
			t.Fatal("supported stop changed the original ptyd or shell")
		}
		if out, err := e.loomd("serve", "--daemon", "--port", strconv.Itoa(e.port())); err != nil {
			t.Fatalf("supported new CLI serve: %v %s", err, out)
		} else {
			t.Logf("SUPPORTED_SERVE: %s serve --daemon --port %d => %s", installed, e.port(), strings.TrimSpace(out))
		}
	}
	e.waitServe(60*time.Second, func(pid int) bool {
		exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		return pid != oldServe && exe == installed
	})
	if status, err := m.health(); err != nil || status != http.StatusOK {
		t.Fatalf("gateway did not reopen: %d %v", status, err)
	}
	if procid.Start(oldServe) == oldStart {
		t.Fatal("old serve is still alive")
	}
	if e.ptydPID() != ptydPID || procid.Start(ptydPID) != ptydStart || procid.Start(shellPID) != shellStart {
		t.Fatal("upgrade replaced the original ptyd or shell")
	}
	var terminals []term
	if status := e.api(http.MethodGet, "/api/terminals?ws="+ws.ID, nil, &terminals); status != http.StatusOK || len(terminals) != 1 || terminals[0].ID != terminal.ID || !terminals[0].Alive {
		t.Fatalf("terminal after upgrade: status %d, %+v", status, terminals)
	}
	resumed := e.attach(terminal.ID)
	defer resumed.CloseNow()
	if err := resumed.Write(context.Background(), websocket.MessageBinary, []byte("printf 'after-%s\\n' upgrade\n")); err != nil {
		t.Fatal(err)
	}
	screenUntil(t, resumed, "after-upgrade")
	t.Logf("private upgrade: serve %d/%s -> %d/%s; ptyd %d/%s and shell %d/%s preserved; HTTP and gateway reopened", oldServe, oldStart, e.servePID(), procid.Start(e.servePID()), ptydPID, ptydStart, shellPID, shellStart)
}
