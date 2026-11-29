//go:build linux

package peercred

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// sock_diag (linux/inet_diag.h) sizes and offsets.
const (
	diagReqLen   = 56 // struct inet_diag_req_v2
	diagMsgLen   = 72 // struct inet_diag_msg
	diagUIDAt    = 64 // inet_diag_msg.idiag_uid
	diagInodeAt  = 68 // inet_diag_msg.idiag_inode
	diagNoCookie = 0xFFFFFFFF
)

// tcpOwner asks the kernel (NETLINK_SOCK_DIAG, one exact lookup rather than
// a /proc/net/tcp scan) for the IPv4 TCP socket whose local end is src and
// remote end is dst, and returns its owner uid and inode. The uid is the
// socket creator's, in this process's user namespace; the peer cannot set it.
func tcpOwner(src, dst *net.TCPAddr) (uid, inode uint32, err error) {
	s4, d4 := src.IP.To4(), dst.IP.To4()
	if s4 == nil || d4 == nil {
		return 0, 0, fmt.Errorf("peercred: TCP peer %v is not IPv4", src)
	}
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, unix.NETLINK_SOCK_DIAG)
	if err != nil {
		return 0, 0, fmt.Errorf("peercred: sock_diag: %w", err)
	}
	defer unix.Close(fd)

	req := make([]byte, unix.NLMSG_HDRLEN+diagReqLen)
	ne := binary.NativeEndian
	ne.PutUint32(req[0:], uint32(len(req)))
	ne.PutUint16(req[4:], unix.SOCK_DIAG_BY_FAMILY)
	ne.PutUint16(req[6:], unix.NLM_F_REQUEST) // no NLM_F_DUMP: exact lookup
	ne.PutUint32(req[8:], 1)
	r := req[unix.NLMSG_HDRLEN:]
	r[0] = unix.AF_INET
	r[1] = unix.IPPROTO_TCP
	ne.PutUint32(r[4:], 0xFFFFFFFF) // every state
	id := r[8:]
	binary.BigEndian.PutUint16(id[0:], uint16(src.Port))
	binary.BigEndian.PutUint16(id[2:], uint16(dst.Port))
	copy(id[4:8], s4)
	copy(id[20:24], d4)
	ne.PutUint32(id[40:], diagNoCookie)
	ne.PutUint32(id[44:], diagNoCookie)
	if err := unix.Sendto(fd, req, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return 0, 0, fmt.Errorf("peercred: sock_diag: %w", err)
	}
	buf := make([]byte, 4096)
	n, _, err := unix.Recvfrom(fd, buf, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("peercred: sock_diag: %w", err)
	}
	msgs, err := syscall.ParseNetlinkMessage(buf[:n])
	if err != nil {
		return 0, 0, fmt.Errorf("peercred: sock_diag: %w", err)
	}
	for _, m := range msgs {
		switch m.Header.Type {
		case unix.NLMSG_ERROR:
			if len(m.Data) >= 4 {
				if errno := int32(ne.Uint32(m.Data)); errno != 0 {
					return 0, 0, fmt.Errorf("peercred: sock_diag: %w", syscall.Errno(-errno))
				}
			}
			return 0, 0, errors.New("peercred: sock_diag: no socket in the reply")
		case unix.SOCK_DIAG_BY_FAMILY:
			d := m.Data
			if len(d) < diagMsgLen || d[0] != unix.AF_INET ||
				binary.BigEndian.Uint16(d[4:]) != uint16(src.Port) || binary.BigEndian.Uint16(d[6:]) != uint16(dst.Port) ||
				!net.IP(d[8:12]).Equal(s4) || !net.IP(d[24:28]).Equal(d4) {
				return 0, 0, errors.New("peercred: sock_diag: reply names another socket")
			}
			return ne.Uint32(d[diagUIDAt:]), ne.Uint32(d[diagInodeAt:]), nil
		}
	}
	return 0, 0, errors.New("peercred: sock_diag: no socket in the reply")
}
