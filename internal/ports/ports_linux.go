//go:build linux

package ports

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"loom/internal/procid"
)

// scanPlatform lists this namespace's LISTEN sockets and resolves their
// socket inodes to candidate pids through /proc/<pid>/fd. Only sockets owned
// by the current user are considered. The listener table comes from sock_diag
// when the kernel has it (see sockdiag_linux.go), else from /proc/net/tcp{,6}.
func scanPlatform(candidates []int) (map[int][]Listen, error) {
	listeners, err := listeningSockets()
	if err != nil {
		return nil, err
	}
	out := make(map[int][]Listen)
	if len(listeners) == 0 {
		return out, nil
	}
	dirBuf := make([]byte, 16<<10)
	var seen map[uint64]bool
	for _, pid := range candidates {
		if pid <= 0 {
			continue
		}
		seen = scanPIDFDs(pid, listeners, dirBuf, seen, out)
	}
	return out, nil
}

// scanPIDFDs walks /proc/<pid>/fd using raw getdents64 + readlinkat syscalls
// with zero per-FD heap allocations and lazily reuses seen only when a
// listener inode actually matches.
func scanPIDFDs(pid int, listeners map[uint64]Listen, dirBuf []byte, seen map[uint64]bool, out map[int][]Listen) map[uint64]bool {
	var pathBuf [32]byte
	p := append(pathBuf[:0], "/proc/"...)
	p = strconv.AppendInt(p, int64(pid), 10)
	p = append(p, "/fd"...)
	dirfd, err := openDirNoIntr(string(p))
	if err != nil {
		return seen // exited between the tree walk and this read, or another user's process
	}
	defer unix.Close(dirfd)
	if len(seen) > 0 {
		clear(seen)
	}
	var linkBuf [64]byte
	for {
		n, err := getdentsNoIntr(dirfd, dirBuf)
		if err != nil || n <= 0 {
			break
		}
		// struct linux_dirent64: ino u64, off s64, reclen u16, type u8, name.
		for b := dirBuf[:n]; len(b) >= 19; {
			reclen := int(binary.NativeEndian.Uint16(b[16:18]))
			if reclen < 19 || reclen > len(b) {
				return seen
			}
			name := b[19:reclen]
			b = b[reclen:]
			if !isDigitDirentName(name) {
				continue
			}
			ln, rerr := readlinkatRaw(dirfd, name, linkBuf[:])
			if rerr != nil || ln <= 0 || ln >= len(linkBuf) {
				continue
			}
			inode, ok := parseSocketInode(linkBuf[:ln])
			if !ok {
				continue
			}
			l, ok := listeners[inode]
			if !ok {
				continue
			}
			if seen == nil {
				seen = make(map[uint64]bool)
			}
			if seen[inode] {
				continue
			}
			seen[inode] = true
			out[pid] = append(out[pid], l)
		}
	}
	return seen
}

func openDirNoIntr(path string) (int, error) {
	for {
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

func getdentsNoIntr(dirfd int, buf []byte) (int, error) {
	for {
		n, err := unix.Getdents(dirfd, buf)
		if err != unix.EINTR {
			return n, err
		}
	}
}

func isDigitDirentName(raw []byte) bool {
	if len(raw) == 0 || raw[0] < '0' || raw[0] > '9' {
		return false
	}
	for _, c := range raw {
		if c == 0 {
			return true
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return false
}

func readlinkatRaw(dirfd int, name, buf []byte) (int, error) {
	for {
		n, _, errno := syscall.Syscall6(
			unix.SYS_READLINKAT,
			uintptr(dirfd),
			uintptr(unsafe.Pointer(&name[0])),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			0, 0,
		)
		runtime.KeepAlive(name)
		runtime.KeepAlive(buf)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return 0, errno
		}
		return int(n), nil
	}
}

// parseSocketInode parses a Linux /proc/<pid>/fd symlink target of the form
// "socket:[<uint64>]" without allocating.
func parseSocketInode(b []byte) (uint64, bool) {
	const prefix = "socket:["
	if len(b) < len(prefix)+2 || b[len(b)-1] != ']' {
		return 0, false
	}
	for i := 0; i < len(prefix); i++ {
		if b[i] != prefix[i] {
			return 0, false
		}
	}
	digits := b[len(prefix) : len(b)-1]
	const maxUint64 = ^uint64(0)
	var n uint64
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if n > (maxUint64-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

// scanAll is scanPlatform over every process from tree's /proc snapshot;
// another user's fd directory is unreadable and skipped like an exited process.
func scanAll(tree procid.TreeSnapshot) (map[int][]Listen, error) {
	pids, ok := tree.PIDs()
	if !ok {
		return nil, fmt.Errorf("端口扫描失败：读不到 /proc 进程列表")
	}
	return scanPlatform(pids)
}

// readProcNetFn is the procfs fallback. Tests replace it to count fallback
// reads; production never changes it.
var readProcNetFn = readProcNet

// sockDiagFn is the preferred netlink reader. Tests replace it to exercise the
// fallback path.
var sockDiagFn = sockDiagListeners

// listeningSockets reads the namespace's LISTEN sockets, preferring the
// sock_diag netlink dump. Reading /proc/net/tcp{,6} costs 10-25 ms per poll on
// a shared host because it renders every socket in the namespace as text; the
// netlink dump returns only listeners and is sub-millisecond. The procfs path
// stays as the fallback for kernels built without inet_diag (CONFIG_INET_DIAG)
// or sandboxes that forbid the netlink family.
func listeningSockets() (map[uint64]Listen, error) {
	listeners, err := sockDiagFn()
	if err == nil {
		return listeners, nil
	}
	listeners, fallbackErr := readProcNetFn()
	if fallbackErr != nil {
		return nil, fmt.Errorf("sock_diag 不可用（%v），读取 /proc/net/tcp 也失败：%w", err, fallbackErr)
	}
	return listeners, nil
}

func readProcNet() (map[uint64]Listen, error) {
	out := map[uint64]Listen{}
	read := 0
	var errs []error
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		err := parseProcNet(path, out)
		switch {
		case err == nil:
			read++
		case errors.Is(err, os.ErrNotExist):
			// IPv6 can be disabled; the other table is still authoritative.
		default:
			errs = append(errs, err)
		}
	}
	if read == 0 {
		if len(errs) > 0 {
			return nil, fmt.Errorf("读取监听端口失败：%v", errors.Join(errs...))
		}
		return nil, fmt.Errorf("读取监听端口失败：/proc/net/tcp 不可用")
	}
	return out, nil
}

// parseProcNet parses one /proc/net/tcp table. The local address is
// "HEXADDR:HEXPORT"; LISTEN is state 0A; field 9 is the socket inode. The uid
// column is checked against the current user as a second fence.
func parseProcNet(path string, out map[uint64]Listen) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	first := true
	for scanner.Scan() {
		if first {
			first = false
			continue
		}
		fields := strings.Fields(scanner.Text())
		if len(fields) < 10 || fields[3] != "0A" {
			continue
		}
		uid, err := strconv.ParseUint(fields[7], 10, 32)
		if err != nil || int(uid) != os.Getuid() {
			continue
		}
		port, address, loopback, ok := parseProcAddress(fields[1])
		if !ok {
			continue
		}
		inode, err := strconv.ParseUint(fields[9], 10, 64)
		if err != nil || inode == 0 {
			continue
		}
		out[inode] = Listen{Port: port, Address: address, Loopback: loopback}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("读取 %s 失败：%w", path, err)
	}
	return nil
}

// parseProcAddress decodes the kernel's local_address field. IPv4 is 8 hex
// digits in little-endian byte order; IPv6 is four little-endian 32-bit words.
func parseProcAddress(field string) (int, string, bool, bool) {
	addr, portHex, ok := strings.Cut(field, ":")
	if !ok || len(portHex) != 4 {
		return 0, "", false, false
	}
	port, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil || port == 0 {
		return 0, "", false, false
	}
	var ip net.IP
	switch len(addr) {
	case 8:
		v, err := strconv.ParseUint(addr, 16, 32)
		if err != nil {
			return 0, "", false, false
		}
		ip = net.IPv4(byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
	case 32:
		b := make([]byte, 16)
		for i := 0; i < 4; i++ {
			v, err := strconv.ParseUint(addr[i*8:(i+1)*8], 16, 32)
			if err != nil {
				return 0, "", false, false
			}
			b[i*4] = byte(v)
			b[i*4+1] = byte(v >> 8)
			b[i*4+2] = byte(v >> 16)
			b[i*4+3] = byte(v >> 24)
		}
		ip = net.IP(b)
	default:
		return 0, "", false, false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	return int(port), ip.String(), ip.IsLoopback(), true
}
