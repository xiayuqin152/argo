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

func nlmsgErrorPacket(code int32) []byte {
	pkt := make([]byte, unix.NLMSG_HDRLEN+4)
	binary.NativeEndian.PutUint32(pkt[0:], uint32(len(pkt)))
	binary.NativeEndian.PutUint16(pkt[4:], unix.NLMSG_ERROR)
	binary.NativeEndian.PutUint32(pkt[8:], 1)
	binary.NativeEndian.PutUint32(pkt[unix.NLMSG_HDRLEN:], uint32(code))
	return pkt
}

// TestParseSockDiagPacketsWrapsNLMSGError ensures NLMSG_ERROR errnos are
// wrapped with %w so callers can match them via errors.Is.
func TestParseSockDiagPacketsWrapsNLMSGError(t *testing.T) {
	for _, want := range []unix.Errno{unix.EAFNOSUPPORT, unix.EPROTONOSUPPORT, unix.ENOENT, unix.EPERM} {
		var interrupted bool
		done, err := parseSockDiagPackets(nlmsgErrorPacket(-int32(want)), unix.AF_INET6, map[uint64]Listen{}, &interrupted)
		if done || err == nil {
			t.Fatalf("errno %v: done=%v err=%v, want wrapped error", want, done, err)
		}
		if !errors.Is(err, want) {
			t.Fatalf("errno %v: errors.Is(%v, %v) = false", want, err, want)
		}
	}

	var interrupted bool
	done, err := parseSockDiagPackets(nlmsgErrorPacket(0), unix.AF_INET6, map[uint64]Listen{}, &interrupted)
	if !done || err != nil {
		t.Fatalf("ACK: done=%v err=%v, want done=true err=nil", done, err)
	}

	short := make([]byte, unix.NLMSG_HDRLEN)
	binary.NativeEndian.PutUint32(short[0:], uint32(len(short)))
	binary.NativeEndian.PutUint16(short[4:], unix.NLMSG_ERROR)
	if done, err := parseSockDiagPackets(short, unix.AF_INET6, map[uint64]Listen{}, &interrupted); done || err == nil {
		t.Fatalf("short NLMSG_ERROR: done=%v err=%v, want error", done, err)
	}
}

// TestSockDiagListenersIgnoresIPv6UnsupportedNLMSGError verifies that on
// IPv6-disabled Linux hosts, AF_INET6 NLMSG_ERROR replies for EAFNOSUPPORT,
// EPROTONOSUPPORT, and ENOENT keep the AF_INET listeners without falling back
// to /proc/net/tcp, while unexpected errors such as EPERM still fail.
func TestSockDiagListenersIgnoresIPv6UnsupportedNLMSGError(t *testing.T) {
	oldDiag, oldFallback, oldFamily := sockDiagFn, readProcNetFn, sockDiagFamilyFn
	t.Cleanup(func() {
		sockDiagFn = oldDiag
		readProcNetFn = oldFallback
		sockDiagFamilyFn = oldFamily
	})

	sockDiagFn = sockDiagListeners
	v4 := Listen{Port: 8080, Address: "127.0.0.1", Loopback: true}

	for _, ignored := range []unix.Errno{unix.EAFNOSUPPORT, unix.EPROTONOSUPPORT, unix.ENOENT} {
		t.Run("ipv6_"+ignored.Error(), func(t *testing.T) {
			fallbackCalls := 0
			readProcNetFn = func() (map[uint64]Listen, error) {
				fallbackCalls++
				return map[uint64]Listen{99: {Port: 9999}}, nil
			}
			sockDiagFamilyFn = func(family uint8, out map[uint64]Listen) error {
				if family == unix.AF_INET {
					out[42] = v4
					return nil
				}
				var interrupted bool
				_, err := parseSockDiagPackets(nlmsgErrorPacket(-int32(ignored)), family, map[uint64]Listen{}, &interrupted)
				return err
			}

			got, err := listeningSockets()
			if err != nil {
				t.Fatalf("listeningSockets failed: %v", err)
			}
			if fallbackCalls != 0 {
				t.Fatalf("procfs fallback calls=%d, want 0", fallbackCalls)
			}
			if len(got) != 1 || got[42] != v4 {
				t.Fatalf("got %+v, want only AF_INET listener %+v", got, v4)
			}
		})
	}

	t.Run("ipv6_eperm_fails_and_falls_back", func(t *testing.T) {
		fallbackCalls := 0
		readProcNetFn = func() (map[uint64]Listen, error) {
			fallbackCalls++
			return map[uint64]Listen{99: {Port: 9999, Address: "127.0.0.1", Loopback: true}}, nil
		}
		sockDiagFamilyFn = func(family uint8, out map[uint64]Listen) error {
			if family == unix.AF_INET {
				out[42] = v4
				return nil
			}
			var interrupted bool
			_, err := parseSockDiagPackets(nlmsgErrorPacket(-int32(unix.EPERM)), family, map[uint64]Listen{}, &interrupted)
			return err
		}

		if _, err := sockDiagListeners(); !errors.Is(err, unix.EPERM) {
			t.Fatalf("sockDiagListeners err=%v, want EPERM", err)
		}
		got, err := listeningSockets()
		if err != nil {
			t.Fatalf("listeningSockets fallback failed: %v", err)
		}
		if fallbackCalls != 1 {
			t.Fatalf("procfs fallback calls=%d, want 1", fallbackCalls)
		}
		if l, ok := got[99]; !ok || l.Port != 9999 {
			t.Fatalf("fallback result=%+v", got)
		}
	})

	t.Run("ipv4_eafnosupport_not_ignored", func(t *testing.T) {
		sockDiagFamilyFn = func(family uint8, out map[uint64]Listen) error {
			var interrupted bool
			_, err := parseSockDiagPackets(nlmsgErrorPacket(-int32(unix.EAFNOSUPPORT)), family, map[uint64]Listen{}, &interrupted)
			return err
		}
		if _, err := sockDiagListeners(); !errors.Is(err, unix.EAFNOSUPPORT) {
			t.Fatalf("sockDiagListeners err=%v, want EAFNOSUPPORT", err)
		}
	})
}
