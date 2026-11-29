//go:build linux

package ports

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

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
	for _, pid := range candidates {
		entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
		if err != nil {
			continue // exited between the tree walk and this read
		}
		seen := map[uint64]bool{}
		for _, entry := range entries {
			target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, entry.Name()))
			if err != nil || !strings.HasPrefix(target, "socket:[") || !strings.HasSuffix(target, "]") {
				continue
			}
			inode, err := strconv.ParseUint(target[len("socket:["):len(target)-1], 10, 64)
			if err != nil || seen[inode] {
				continue
			}
			l, ok := listeners[inode]
			if !ok {
				continue
			}
			seen[inode] = true
			out[pid] = append(out[pid], l)
		}
	}
	return out, nil
}

// scanAll is scanPlatform over every process in /proc; another user's fd
// directory is unreadable and skipped like an exited process.
func scanAll([]int) (map[int][]Listen, error) {
	all, ok := procid.PIDs()
	if !ok {
		return nil, fmt.Errorf("端口扫描失败：读不到 /proc 进程列表")
	}
	return scanPlatform(all.PIDs)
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
