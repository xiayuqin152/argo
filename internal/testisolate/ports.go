package testisolate

// ARGO_PORT_RANGE, when set, is the inclusive worktree assignment. Each port
// has a flock lease until the calling test ends, including after its probe
// listener closes. All participating test processes share these leases.
// Without an assignment, retain the disjoint process chunks below the local
// kernel's ephemeral range. Listener also holds the actual TCP socket; Port
// releases that socket for a later bind, retaining only the test lease.

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

const (
	// PortLow (inclusive) and PortHigh (exclusive) bound the unassigned
	// default. Explicit worktree assignments can be in the ephemeral range.
	PortLow  = 2000
	PortHigh = 9900
	// PortStep is one process's chunk.
	PortStep = 400
)

var portChunk struct {
	once sync.Once
	lo   int
	err  string
	file *os.File // holds the chunk flock for the process lifetime
}

func portLockDirectory() (string, error) {
	// Test processes can have different TMPDIR, HOME and XDG roots. Leases
	// must still refer to the same inode on this Unix host.
	dir := filepath.Join("/tmp", "loom-test-ports-"+strconv.Itoa(os.Getuid()))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || st.Uid != uint32(os.Getuid()) || info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("test port lock directory is not private to this uid: %q", dir)
	}
	return dir, nil
}

// portBounds uses an inclusive upper bound, matching worktreesetup.PortRange.
func portBounds(value string) (int, int, error) {
	if value == "" {
		return PortLow, PortHigh - 1, nil
	}
	parts := strings.Split(value, "-")
	if len(parts) == 2 {
		low, errLow := strconv.Atoi(parts[0])
		high, errHigh := strconv.Atoi(parts[1])
		if errLow == nil && errHigh == nil && low > 0 && high >= low && high <= 65535 &&
			strings.Trim(parts[0], "0123456789") == "" && strings.Trim(parts[1], "0123456789") == "" {
			return low, high, nil
		}
	}
	return 0, 0, fmt.Errorf("无效的 ARGO_PORT_RANGE %q（要求 1-65535 内的 start-end，含首尾）", value)
}

func reserveChunk() {
	dir, err := portLockDirectory()
	if err != nil {
		portChunk.err = err.Error()
		return
	}
	for lo := PortLow; lo+PortStep <= PortHigh; lo += PortStep {
		file, err := os.OpenFile(filepath.Join(dir, "chunk-"+strconv.Itoa(lo)), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			portChunk.err = err.Error()
			return
		}
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			file.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				continue
			}
			portChunk.err = err.Error()
			return
		}
		portChunk.file = file
		portChunk.lo = lo
		return
	}
	portChunk.err = "没有可用的测试端口段"
}

// Listener binds a unique loopback port and keeps it bound. Its flock lease
// stays reserved for this test even after the caller closes the listener, so
// another participating test cannot take it before the daemon binds.
// skip, when non-nil, reports ports the caller must avoid (product defaults).
func Listener(t testing.TB, skip func(port int) bool) (net.Listener, int) {
	t.Helper()
	value := os.Getenv("ARGO_PORT_RANGE")
	low, high, err := portBounds(value)
	if err != nil {
		t.Fatal(err)
	}
	if value == "" {
		portChunk.once.Do(reserveChunk)
		if portChunk.err != "" {
			t.Fatal(portChunk.err)
		}
		low, high = portChunk.lo, portChunk.lo+PortStep-1
	}
	ln, port, release, err := listenPort(low, high, skip)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Error("release test port:", err)
		}
	})
	return ln, port
}

func listenPort(low, high int, skip func(port int) bool) (net.Listener, int, func() error, error) {
	dir, err := portLockDirectory()
	if err != nil {
		return nil, 0, nil, err
	}
	for port := low; port <= high; port++ {
		if skip != nil && skip(port) {
			continue
		}
		file, err := os.OpenFile(filepath.Join(dir, "port-"+strconv.Itoa(port)), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, 0, nil, err
		}
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			file.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				continue
			}
			return nil, 0, nil, err
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			file.Close()
			if errors.Is(err, syscall.EADDRINUSE) {
				continue
			}
			return nil, 0, nil, err
		}
		release := sync.OnceValue(func() error {
			err := ln.Close()
			if errors.Is(err, net.ErrClosed) {
				err = nil
			}
			return errors.Join(err, file.Close())
		})
		return ln, port, release, nil
	}
	return nil, 0, nil, fmt.Errorf("没有可用的测试端口（%d-%d，容量 %d；释放 lease 或顺序运行测试）", low, high, high-low+1)
}

// Port returns a port from Listener with the probe listener closed; the
// port remains reserved for this test until it ends.
func Port(t testing.TB, skip func(port int) bool) int {
	t.Helper()
	ln, port := Listener(t, skip)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}
