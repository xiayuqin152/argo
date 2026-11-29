//go:build darwin

package peercred

import (
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

// xucredVersion is XUCRED_VERSION from <sys/ucred.h> on Darwin. The kernel
// currently returns version 0; any other version is a credential shape this
// code does not understand and must be refused rather than guessed at.
const xucredVersion = 0

// peerPID reads LOCAL_PEERPID: the pid of the process that connected.
func peerPID(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid int
	var pidErr error
	if err := raw.Control(func(fd uintptr) {
		pid, pidErr = unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	}); err != nil {
		return 0, err
	}
	if pidErr != nil {
		return 0, pidErr
	}
	if pid <= 0 {
		return 0, fmt.Errorf("peercred: kernel returned no peer pid")
	}
	return pid, nil
}

// peerUID reads LOCAL_PEERCRED (an Xucred) from the socket. Darwin has no
// SO_PEERCRED; LOCAL_PEERCRED is the equivalent and is filled by the kernel.
func peerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Xucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	if err := checkXucred(cred); err != nil {
		return 0, err
	}
	return cred.Uid, nil
}

// checkXucred validates the kernel's credential shape before any caller uses
// its uid. A different version is refused, never reinterpreted.
func checkXucred(cred *unix.Xucred) error {
	if cred == nil {
		return fmt.Errorf("peercred: kernel returned no peer credential")
	}
	if cred.Version != xucredVersion {
		return fmt.Errorf("peercred: unsupported xucred version %d", cred.Version)
	}
	return nil
}

// tcpOwner fails closed: Loom's TCP port channels run on the Linux dev
// machine, and Darwin has no exact socket-owner lookup this code trusts.
func tcpOwner(src, dst *net.TCPAddr) (uid, inode uint32, err error) {
	return 0, 0, fmt.Errorf("peercred: TCP peer credentials are not implemented on darwin")
}
