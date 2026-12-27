package gateway

import (
	"context"
	"net"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func tcpKeepAliveState(t *testing.T, c net.Conn) (enabled bool, idle time.Duration) {
	t.Helper()
	sc, ok := c.(syscall.Conn)
	if !ok {
		t.Fatalf("connection %T does not implement syscall.Conn", c)
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var on, idleSecs int
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		on, sockErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_KEEPALIVE)
		if sockErr != nil || runtime.GOOS != "linux" {
			return
		}
		// TCP_KEEPIDLE is option 4 on Linux; avoid a platform-specific symbol
		// so the test file still builds on other unixes.
		idleSecs, sockErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, 4)
	}); err != nil {
		t.Fatal(err)
	}
	if sockErr != nil {
		t.Fatal(sockErr)
	}
	return on != 0, time.Duration(idleSecs) * time.Second
}

func assertKeepAlive(t *testing.T, c net.Conn) {
	t.Helper()
	enabled, idle := tcpKeepAliveState(t, c)
	if !enabled {
		t.Fatal("TCP keepalive is not enabled on connection")
	}
	if runtime.GOOS == "linux" && idle != tcpKeepAlive {
		t.Fatalf("TCP keepalive idle = %s, want %s", idle, tcpKeepAlive)
	}
}

func TestStage62GatewayListenUsesTCPKeepAlive(t *testing.T) {
	g, err := New(Options{Listen: "127.0.0.1:0", Dir: t.TempDir(), API: "127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Listen(); err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	client, err := net.Dial("tcp", g.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := g.ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	assertKeepAlive(t, server)
}

func TestStage62GatewaySetTCPKeepAliveOnAcceptedConn(t *testing.T) {
	client, server := tcpConnPair(t)
	defer client.Close()
	defer server.Close()
	// A plain net.Listen connection does not have Go's 30s keepalive period.
	setTCPKeepAlive(server)
	assertKeepAlive(t, server)
}

func TestStage62GatewayDialUpstreamUsesTCPKeepAlive(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	g := &Gateway{o: Options{}, ctx: context.Background()}
	conn, err := g.dialUpstream(ln.Addr().String(), "http")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	select {
	case peer := <-accepted:
		defer peer.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("upstream dial was not accepted")
	}
	assertKeepAlive(t, conn)
}
