//go:build linux

package peercred

import (
	"fmt"
	"net"
	"syscall"
)

// peerPID reads the peer's pid from SO_PEERCRED: the process that connected,
// filled in by the kernel.
func peerPID(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	if cred == nil || cred.Pid <= 0 {
		return 0, fmt.Errorf("peercred: kernel returned no peer pid")
	}
	return int(cred.Pid), nil
}

// peerUID reads SO_PEERCRED. The kernel fills in the effective uid of the
// peer; it cannot be supplied by the peer itself.
func peerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	if cred == nil {
		return 0, fmt.Errorf("peercred: kernel returned no peer credential")
	}
	return cred.Uid, nil
}
