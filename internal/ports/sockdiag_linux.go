//go:build linux

package ports

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// SOCK_DIAG_BY_FAMILY: one dump of the kernel's inet_diag table per address
// family. It returns the same listening sockets as /proc/net/tcp{,6}, but as
// binary records instead of a text dump of the whole namespace.
const (
	sockDiagByFamily = 20
	tcpListenState   = 10 // TCP_LISTEN
	inetDiagReqV2Len = 56
	inetDiagMsgLen   = 72
)

// sockDiagFamilyFn dumps one address family over NETLINK_SOCK_DIAG. Tests
// replace it to exercise error-handling paths such as IPv6 disabled.
var sockDiagFamilyFn = sockDiagFamily

// sockDiagListeners returns every TCP listener of this user in the current
// network namespace, keyed by socket inode.
//
// Why not /proc: that file is a text rendering of the whole namespace, and on
// a shared development host it costs 10-25 ms per read (plus a second file for
// IPv6) every time the status bar polls. The same data over netlink is a
// single sub-millisecond dump per family. The attribution to a terminal's
// process tree still happens in scanPlatform through /proc/<pid>/fd, which is
// cheap (one directory per candidate process).
func sockDiagListeners() (map[uint64]Listen, error) {
	out := map[uint64]Listen{}
	if err := sockDiagFamilyFn(unix.AF_INET, out); err != nil {
		return nil, err
	}
	if err := sockDiagFamilyFn(unix.AF_INET6, out); err != nil {
		if !errors.Is(err, unix.EAFNOSUPPORT) && !errors.Is(err, unix.EPROTONOSUPPORT) && !errors.Is(err, unix.ENOENT) {
			return nil, err
		}
	}
	return out, nil
}

func sockDiagFamily(family uint8, out map[uint64]Listen) error {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		interrupted, err := sockDiagFamilyOnce(family, out)
		if err != nil {
			return err
		}
		if !interrupted {
			return nil
		}
		lastErr = errors.New("sock_diag: dump interrupted (NLM_F_DUMP_INTR)")
	}
	return lastErr
}

func sockDiagFamilyOnce(family uint8, out map[uint64]Listen) (interrupted bool, err error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_SOCK_DIAG)
	if err != nil {
		return false, fmt.Errorf("sock_diag socket: %w", err)
	}
	defer unix.Close(fd)
	// A dump that never ends must not hold the request open.
	tv := unix.Timeval{Sec: 2}
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		return false, fmt.Errorf("sock_diag timeout: %w", err)
	}
	sa := &unix.SockaddrNetlink{Family: unix.AF_NETLINK}
	if err := unix.Bind(fd, sa); err != nil {
		return false, fmt.Errorf("sock_diag bind: %w", err)
	}

	msg := make([]byte, unix.NLMSG_HDRLEN+inetDiagReqV2Len)
	binary.NativeEndian.PutUint32(msg[0:], uint32(len(msg)))
	binary.NativeEndian.PutUint16(msg[4:], sockDiagByFamily)
	binary.NativeEndian.PutUint16(msg[6:], unix.NLM_F_REQUEST|unix.NLM_F_DUMP)
	binary.NativeEndian.PutUint32(msg[8:], 1) // sequence
	binary.NativeEndian.PutUint32(msg[12:], uint32(os.Getpid()))
	req := msg[unix.NLMSG_HDRLEN:]
	req[0] = family
	req[1] = unix.IPPROTO_TCP
	// idiag_states: only LISTEN. The kernel filters, so established sockets
	// (the overwhelming majority on a busy host) are never sent to us.
	binary.NativeEndian.PutUint32(req[4:], 1<<tcpListenState)
	if err := unix.Sendto(fd, msg, 0, sa); err != nil {
		return false, fmt.Errorf("sock_diag dump: %w", err)
	}

	stage := map[uint64]Listen{}
	buf := make([]byte, 1<<16)
	for {
		n, _, err := unix.Recvfrom(fd, buf, 0)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return false, fmt.Errorf("sock_diag recv: %w", err)
		}
		done, err := parseSockDiagPackets(buf[:n], family, stage, &interrupted)
		if err != nil {
			return false, err
		}
		if done {
			if !interrupted {
				for k, v := range stage {
					out[k] = v
				}
			}
			return interrupted, nil
		}
	}
}

// parseSockDiagPackets decodes one Recvfrom buffer of netlink messages into
// stage. It returns done=true on NLMSG_DONE or an NLMSG_ERROR ACK (code == 0).
func parseSockDiagPackets(pkt []byte, family uint8, stage map[uint64]Listen, interrupted *bool) (done bool, err error) {
	for off := 0; off+unix.NLMSG_HDRLEN <= len(pkt); {
		length := int(binary.NativeEndian.Uint32(pkt[off:]))
		kind := binary.NativeEndian.Uint16(pkt[off+4:])
		flags := binary.NativeEndian.Uint16(pkt[off+6:])
		if flags&unix.NLM_F_DUMP_INTR != 0 {
			*interrupted = true
		}
		if length < unix.NLMSG_HDRLEN || length > len(pkt)-off {
			return false, fmt.Errorf("sock_diag: 无效的 netlink 消息长度 %d", length)
		}
		switch kind {
		case unix.NLMSG_DONE:
			return true, nil
		case unix.NLMSG_ERROR:
			if length < unix.NLMSG_HDRLEN+4 {
				return false, errors.New("sock_diag: 过短的错误消息")
			}
			code := int32(binary.NativeEndian.Uint32(pkt[off+unix.NLMSG_HDRLEN:]))
			if code == 0 {
				return true, nil
			}
			return false, fmt.Errorf("sock_diag: %w", unix.Errno(-code))
		default:
			decodeSockDiagMsg(pkt[off+unix.NLMSG_HDRLEN:off+length], family, stage)
		}
		off += (length + 3) &^ 3 // NLMSG_ALIGN to 4 bytes
	}
	return false, nil
}

// decodeSockDiagMsg reads the fixed inet_diag_msg prefix: family, state,
// inet_diag_sockid (sport, dport, src, dst, if, cookie), expires, rqueue,
// wqueue, uid, inode. It ignores the trailing attributes.
func decodeSockDiagMsg(body []byte, family uint8, out map[uint64]Listen) {
	if len(body) < inetDiagMsgLen || body[0] != family || body[1] != tcpListenState {
		return
	}
	uid := binary.NativeEndian.Uint32(body[64:])
	inode := binary.NativeEndian.Uint32(body[68:])
	if int(uid) != os.Getuid() || inode == 0 {
		return
	}
	var ip net.IP
	if family == unix.AF_INET6 {
		ip = net.IP(append([]byte(nil), body[8:24]...))
	} else {
		ip = net.IP(append([]byte(nil), body[8:12]...))
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	out[uint64(inode)] = Listen{
		Port:     int(binary.BigEndian.Uint16(body[4:6])),
		Address:  ip.String(),
		Loopback: ip.IsLoopback(),
	}
}
