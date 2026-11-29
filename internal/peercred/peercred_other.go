//go:build !linux && !darwin

package peercred

import (
	"fmt"
	"net"
	"runtime"
)

// peerUID fails closed on platforms where Loom has no peer-credential
// implementation. A local socket must never become reachable merely because
// the check is unavailable.
func peerUID(*net.UnixConn) (uint32, error) {
	return 0, fmt.Errorf("peercred: peer credentials are not implemented on %s", runtime.GOOS)
}

func peerPID(*net.UnixConn) (int, error) {
	return 0, fmt.Errorf("peercred: peer pids are not implemented on %s", runtime.GOOS)
}

func tcpOwner(src, dst *net.TCPAddr) (uid, inode uint32, err error) {
	return 0, 0, fmt.Errorf("peercred: TCP peer credentials are not implemented on %s", runtime.GOOS)
}
