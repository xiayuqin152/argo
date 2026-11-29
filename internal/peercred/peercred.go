// Package peercred checks the credential of the process on the other end of
// a Unix-domain socket, or of a loopback TCP connection (CheckTCP). Loom's local control surfaces (control, channel,
// ptyd and the VS Code bridge) are reachable by any process of the same user
// and by nobody else; the socket's 0700 directory is the first fence and this
// check is the second.
package peercred

import (
	"errors"
	"net"
)

// ErrForeign is returned when the peer is not the expected user.
var ErrForeign = errors.New("peer is another user")

// SameUID reports whether a peer uid is the expected user id. A negative
// expected uid never matches; callers pass os.Getuid().
func SameUID(uid uint32, want int) bool {
	return want >= 0 && uid == uint32(want)
}

// Check reads the peer's uid from conn and requires it to be uid. It fails
// closed: a missing credential, a malformed platform credential or any error
// from the kernel is returned to the caller, never treated as allowed.
func Check(conn *net.UnixConn, uid int) error {
	if conn == nil {
		return ErrForeign
	}
	got, err := peerUID(conn)
	if err != nil {
		return err
	}
	if !SameUID(got, uid) {
		return ErrForeign
	}
	return nil
}

// PeerPID is the pid of the process that connected to conn, as the kernel
// recorded it. Callers use it to decide who a request comes from; it fails
// closed like Check.
func PeerPID(conn *net.UnixConn) (int, error) {
	if conn == nil {
		return 0, ErrForeign
	}
	return peerPID(conn)
}

// CheckTCP requires the process that owns the client end of a loopback TCP
// connection to be uid. TCP has no peer credential, so the kernel's socket
// table is asked for the owner of the exact (peer address, local address)
// socket. Like Check it fails closed: a peer that is not on loopback, a
// socket the kernel no longer knows, or any lookup error is refused.
func CheckTCP(conn *net.TCPConn, uid int) error {
	got, _, err := tcpPeer(conn)
	if err != nil {
		return err
	}
	if !SameUID(got, uid) {
		return ErrForeign
	}
	return nil
}

// tcpPeer returns the owner uid and inode of the client socket of conn: the
// one whose local end is conn's remote address, and whose remote end is
// conn's local address.
func tcpPeer(conn *net.TCPConn) (uid, inode uint32, err error) {
	if conn == nil {
		return 0, 0, ErrForeign
	}
	local, lok := conn.LocalAddr().(*net.TCPAddr)
	remote, rok := conn.RemoteAddr().(*net.TCPAddr)
	if !lok || !rok || !remote.IP.IsLoopback() {
		return 0, 0, ErrForeign
	}
	return tcpOwner(remote, local)
}
