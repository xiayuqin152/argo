//go:build linux

package ports

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// listenerInode returns the socket inode of a listening *net.TCPListener.
func listenerInode(t *testing.T, ln *net.TCPListener) uint64 {
	t.Helper()
	raw, err := ln.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var target string
	var readErr error
	if err := raw.Control(func(fd uintptr) {
		target, readErr = os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
	}); err != nil {
		t.Fatalf("control listener: %v", err)
	}
	if readErr != nil {
		t.Fatalf("readlink listener: %v", readErr)
	}
	inode, ok := strings.CutPrefix(target, "socket:[")
	if !ok || !strings.HasSuffix(inode, "]") {
		t.Fatalf("listener fd target %q is not a socket", target)
	}
	inode = strings.TrimSuffix(inode, "]")
	var n uint64
	if _, err := fmt.Sscanf(inode, "%d", &n); err != nil {
		t.Fatalf("socket inode %q: %v", inode, err)
	}
	return n
}

// TestSockDiagListsThisProcessListener pins the netlink decode against a real
// listener: the inode, port and address must be exactly what the kernel has.
func TestSockDiagListsThisProcessListener(t *testing.T) {
	loop, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	defer loop.Close()
	wild, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Skipf("cannot listen on 0.0.0.0: %v", err)
	}
	defer wild.Close()

	got, err := sockDiagListeners()
	if err != nil {
		t.Skipf("sock_diag is unavailable here: %v", err)
	}
	for _, tc := range []struct {
		name     string
		ln       *net.TCPListener
		address  string
		loopback bool
	}{
		{"loopback", loop, "127.0.0.1", true},
		{"wildcard", wild, "0.0.0.0", false},
	} {
		inode := listenerInode(t, tc.ln)
		l, ok := got[inode]
		if !ok {
			t.Fatalf("%s listener inode %d missing from sock_diag (got %d entries)", tc.name, inode, len(got))
		}
		port := tc.ln.Addr().(*net.TCPAddr).Port
		if l.Port != port || l.Address != tc.address || l.Loopback != tc.loopback {
			t.Fatalf("%s: got %+v, want port %d address %s loopback %v", tc.name, l, port, tc.address, tc.loopback)
		}
	}
}

// TestListeningSocketsPrefersSockDiag counts fallback /proc reads. The status
// bar polls this endpoint every 10 s; the procfs text dump must not be on that
// path.
func TestListeningSocketsPrefersSockDiag(t *testing.T) {
	diagCalls, fallbackCalls := 0, 0
	oldDiag, oldFallback := sockDiagFn, readProcNetFn
	defer func() { sockDiagFn, readProcNetFn = oldDiag, oldFallback }()
	sockDiagFn = func() (map[uint64]Listen, error) {
		diagCalls++
		return map[uint64]Listen{7: {Port: 8080, Address: "127.0.0.1", Loopback: true}}, nil
	}
	readProcNetFn = func() (map[uint64]Listen, error) {
		fallbackCalls++
		return map[uint64]Listen{9: {Port: 90}}, nil
	}

	got, err := listeningSockets()
	if err != nil {
		t.Fatal(err)
	}
	if diagCalls != 1 || fallbackCalls != 0 {
		t.Fatalf("sock_diag=%d procfs=%d, want 1/0", diagCalls, fallbackCalls)
	}
	if _, ok := got[7]; !ok || len(got) != 1 {
		t.Fatalf("result: %+v", got)
	}
}

// TestListeningSocketsFallsBackToProcNet keeps the older kernels working and
// pins that the fallback is used only when the netlink dump fails.
func TestListeningSocketsFallsBackToProcNet(t *testing.T) {
	fallbackCalls := 0
	oldDiag, oldFallback := sockDiagFn, readProcNetFn
	defer func() { sockDiagFn, readProcNetFn = oldDiag, oldFallback }()
	sockDiagFn = func() (map[uint64]Listen, error) { return nil, errors.New("no inet_diag") }
	readProcNetFn = func() (map[uint64]Listen, error) {
		fallbackCalls++
		return map[uint64]Listen{9: {Port: 90, Address: "0.0.0.0"}}, nil
	}

	got, err := listeningSockets()
	if err != nil {
		t.Fatal(err)
	}
	if fallbackCalls != 1 {
		t.Fatalf("procfs fallback calls=%d, want 1", fallbackCalls)
	}
	if l, ok := got[9]; !ok || l.Port != 90 {
		t.Fatalf("result: %+v", got)
	}
}

// TestDecodeSockDiagMsg pins the inet_diag_msg field offsets (they are a stable
// kernel ABI, but a silent shift would attribute the wrong port to a terminal).
func TestDecodeSockDiagMsg(t *testing.T) {
	body := make([]byte, inetDiagMsgLen)
	body[0], body[1] = unix.AF_INET, tcpListenState
	binary.BigEndian.PutUint16(body[4:], 8443)     // sport
	copy(body[8:12], net.IPv4(127, 0, 0, 1).To4()) // src
	binary.NativeEndian.PutUint32(body[64:], uint32(os.Getuid()))
	binary.NativeEndian.PutUint32(body[68:], 424242)
	out := map[uint64]Listen{}
	decodeSockDiagMsg(body, unix.AF_INET, out)
	l, ok := out[424242]
	if !ok || l.Port != 8443 || l.Address != "127.0.0.1" || !l.Loopback {
		t.Fatalf("decoded: %+v (ok=%v)", l, ok)
	}

	// A non-LISTEN record is never a candidate.
	body[1] = 1 // ESTABLISHED
	out = map[uint64]Listen{}
	decodeSockDiagMsg(body, unix.AF_INET, out)
	if len(out) != 0 {
		t.Fatalf("non-listener decoded: %+v", out)
	}
}
