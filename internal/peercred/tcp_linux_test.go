//go:build linux

package peercred

import (
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
)

// socketInode is the inode of conn's socket, as /proc/self/fd shows it.
func socketInode(t *testing.T, conn *net.TCPConn) uint32 {
	t.Helper()
	f, err := conn.File()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	return uint32(st.Ino)
}

func loopbackPair(t *testing.T) (client, server *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return c.(*net.TCPConn), s.(*net.TCPConn)
}

// TestTCPOwnerIsTheClientSocket: the lookup must name the peer's (client's)
// socket, not the accepted one: both are owned by this uid here, so only
// the inode tells the directions apart.
// Mutation: swap remote/local in tcpPeer → the inode is the server's → red.
func TestTCPOwnerIsTheClientSocket(t *testing.T) {
	client, server := loopbackPair(t)
	uid, inode, err := tcpPeer(server)
	if err != nil {
		t.Fatal(err)
	}
	if want := socketInode(t, client); inode != want {
		t.Fatalf("inode %d, want the client's %d (server's is %d)", inode, want, socketInode(t, server))
	}
	if int(uid) != os.Getuid() {
		t.Fatalf("uid %d, want %d", uid, os.Getuid())
	}
	if err := CheckTCP(server, os.Getuid()); err != nil {
		t.Fatalf("own connection refused: %v", err)
	}
	if err := CheckTCP(server, os.Getuid()+1); !errors.Is(err, ErrForeign) {
		t.Fatalf("other uid: %v", err)
	}
	if err := CheckTCP(nil, os.Getuid()); !errors.Is(err, ErrForeign) {
		t.Fatalf("nil connection: %v", err)
	}
}

// TestTCPOwnerFailsClosed: a socket the kernel does not have is an error,
// never uid 0 or "allowed".
func TestTCPOwnerFailsClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	// A port nobody connected from.
	_, _, err = tcpOwner(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err == nil {
		t.Fatal("lookup of a missing socket succeeded")
	}
	if !strings.Contains(err.Error(), "sock_diag") {
		t.Fatalf("error %v", err)
	}
	if _, _, err := tcpOwner(&net.TCPAddr{IP: net.ParseIP("::1"), Port: 1}, &net.TCPAddr{IP: net.ParseIP("::1"), Port: port}); err == nil {
		t.Fatal("IPv6 lookup succeeded")
	}
}
