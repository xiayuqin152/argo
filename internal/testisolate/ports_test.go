package testisolate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func assignedPorts(t *testing.T) (int, int) {
	t.Helper()
	value := os.Getenv("ARGO_PORT_RANGE")
	if value == "" {
		t.Skip("requires an assigned ARGO_PORT_RANGE")
	}
	parts := strings.Split(value, "-")
	if len(parts) != 2 {
		t.Fatalf("assigned port range: %q", value)
	}
	low, errLow := strconv.Atoi(parts[0])
	high, errHigh := strconv.Atoi(parts[1])
	if errLow != nil || errHigh != nil || low < 1 || high > 65535 || high < low {
		t.Fatalf("assigned port range: %q", value)
	}
	return low, high
}

func TestPortLockDirectory(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	var dirs []string
	for _, tmp := range []string{first, second} {
		t.Setenv("TMPDIR", tmp)
		dir, err := portLockDirectory()
		if err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, dir)
	}
	if dirs[0] != dirs[1] || dirs[0] != filepath.Join("/tmp", "loom-test-ports-"+strconv.Itoa(os.Getuid())) {
		t.Fatalf("TMPDIR split the shared lock directory: %v", dirs)
	}
	info, err := os.Lstat(dirs[0])
	if err != nil {
		t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || st.Uid != uint32(os.Getuid()) || info.Mode().Perm()&0077 != 0 {
		t.Fatalf("lock directory must be real, private and owned by uid %d: %v", os.Getuid(), info)
	}
}

func TestPort(t *testing.T) {
	t.Run("assigned_range", func(t *testing.T) {
		low, high := assignedPorts(t)
		// Also fences the old allocator: a regression must fail before binding
		// any port outside this task's assignment.
		port := Port(t, func(port int) bool { return port < low || port > high })
		if port < low || port > high {
			t.Fatalf("port %d outside %d-%d", port, low, high)
		}
	})
	t.Run("closed_probe_keeps_lease_until_cleanup", func(t *testing.T) {
		low, high := assignedPorts(t)
		var port int
		t.Run("owner", func(t *testing.T) {
			port = Port(t, func(p int) bool { return p < low || p > high })
			if _, _, release, err := listenPort(port, port, nil); err == nil {
				release()
				t.Fatal("closed probe lost its lease")
			}
			// A separately started process can now bind the socket while the
			// allocating test still holds the lease against other allocators.
			read, _ := startPortHelper(t, "bind", port, port)
			reply := read()
			if reply.Port != port || reply.Error != "" {
				t.Fatalf("child bind: %+v", reply)
			}
			conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Write([]byte("ping")); err != nil {
				t.Fatal(err)
			}
			var data [4]byte
			if _, err := io.ReadFull(conn, data[:]); err != nil || string(data[:]) != "ping" {
				t.Fatalf("child echo: %q, %v", data, err)
			}
		})
		_, reused := Listener(t, func(p int) bool { return p != port })
		if reused != port {
			t.Fatalf("cleanup did not release %d: got %d", port, reused)
		}
	})
}

func TestPortBounds(t *testing.T) {
	for _, tc := range []struct {
		value     string
		low, high int
	}{
		{"", PortLow, PortHigh - 1},
		{"25350-25359", 25350, 25359},
		{"1-65535", 1, 65535},
		{"65535-65535", 65535, 65535},
		{"1-1", 1, 1},
		{"0-10", 0, 0}, {"1-65536", 0, 0}, {"2-1", 0, 0},
		{"1", 0, 0}, {"1-", 0, 0}, {"-2", 0, 0}, {"1-2-3", 0, 0},
		{"a-b", 0, 0}, {"+1-2", 0, 0}, {" 1-2", 0, 0}, {"1-2 ", 0, 0},
		{"1-99999999999999999999999999", 0, 0},
	} {
		t.Run(tc.value, func(t *testing.T) {
			low, high, err := portBounds(tc.value)
			if tc.low == 0 {
				if err == nil || !strings.Contains(err.Error(), "ARGO_PORT_RANGE") {
					t.Fatalf("invalid range %q: %d-%d, %v", tc.value, low, high, err)
				}
			} else if err != nil || low != tc.low || high != tc.high {
				t.Fatalf("range %q: %d-%d, %v; want %d-%d", tc.value, low, high, err, tc.low, tc.high)
			}
		})
	}
}

func TestReserveChunk(t *testing.T) {
	// Reserving default chunks does not bind any unassigned TCP port. It
	// verifies the no-range process-lifetime contract under Argo as well.
	readFirst, releaseFirst := startPortHelper(t, "default", 0, 0)
	readSecond, releaseSecond := startPortHelper(t, "default", 0, 0)
	first, second := readFirst(), readSecond()
	releaseFirst()
	releaseSecond()
	for _, reply := range []portHelperReply{first, second} {
		if reply.Error != "" || reply.Port < PortLow || reply.Port+PortStep > PortHigh || (reply.Port-PortLow)%PortStep != 0 {
			t.Fatalf("default chunk: %+v", reply)
		}
	}
	if first.Port == second.Port {
		t.Fatalf("separate processes share default chunk %d", first.Port)
	}
}

func TestListener(t *testing.T) {
	low, high := assignedPorts(t)
	var port int
	var listener net.Listener
	t.Run("automatic_cleanup", func(t *testing.T) {
		listener, port = Listener(t, func(p int) bool { return p < low || p > high })
		if port < low || port > high {
			t.Fatalf("listener port %d outside %d-%d", port, low, high)
		}
		if other, err := net.Listen("tcp", listener.Addr().String()); err == nil {
			other.Close()
			t.Fatal("live listener did not own its TCP socket")
		}
	})
	if conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second); err == nil {
		conn.Close()
		t.Fatal("test cleanup left its listener open")
	}
	_, reused := Listener(t, func(p int) bool { return p != port })
	if reused != port {
		t.Fatalf("cleanup did not release listener lease %d: got %d", port, reused)
	}
	t.Run("invalid_assignment_fails_without_fallback", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPortHelper$", "-test.timeout=8s")
		cmd.WaitDelay = time.Second
		receipt := filepath.Join(t.TempDir(), "resource-exit.json")
		cmd.Env = append(os.Environ(), "ARGO_TEST_PORT_HELPER=invalid", "ARGO_PORT_RANGE=25359-25350", resourceReceiptEnv+"="+receipt)
		out, err := cmd.CombinedOutput()
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || !bytes.Contains(out, []byte("无效的 ARGO_PORT_RANGE")) {
			t.Fatalf("invalid assignment must fail before allocation: %v\n%s", err, out)
		}
	})
}

func TestListenPort(t *testing.T) {
	low, high := assignedPorts(t)
	t.Run("occupied_socket", func(t *testing.T) {
		busy, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", low))
		if err != nil {
			t.Fatal(err)
		}
		defer busy.Close()
		_, port, release, err := listenPort(low, high, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if port == low {
			t.Fatal("allocator took an occupied socket")
		}
		conn, err := net.DialTimeout("tcp", busy.Addr().String(), time.Second)
		if err != nil {
			t.Fatal("existing listener was disturbed:", err)
		}
		conn.Close()
	})
	t.Run("skip_and_inclusive_end", func(t *testing.T) {
		_, port, release, err := listenPort(low, high, func(port int) bool { return port != high })
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if port != high {
			t.Fatalf("last assigned port: got %d, want %d", port, high)
		}
		if _, _, release, err := listenPort(low, high, func(int) bool { return true }); err == nil {
			release()
			t.Fatal("all skipped ports must report exhaustion")
		}
	})
	t.Run("parallel_exhaustion_and_reuse", func(t *testing.T) {
		type result struct {
			port    int
			release func() error
			err     error
		}
		// Bound this test's simultaneous allocation to one worktree segment.
		count := min(high-low+1, 10)
		last := low + count - 1
		start := make(chan struct{})
		results := make(chan result, count)
		for i := 0; i < count; i++ {
			go func() {
				<-start
				_, port, release, err := listenPort(low, last, nil)
				results <- result{port, release, err}
			}()
		}
		close(start)
		seen := map[int]bool{}
		var releases []func() error
		for i := 0; i < count; i++ {
			r := <-results
			if r.err != nil {
				t.Error(r.err)
				continue
			}
			t.Cleanup(func() {
				if err := r.release(); err != nil {
					t.Error(err)
				}
			})
			if r.port < low || r.port > last || seen[r.port] {
				t.Errorf("non-exclusive allocation: %d, previous %v", r.port, seen)
			}
			seen[r.port] = true
			releases = append(releases, r.release)
		}
		if t.Failed() {
			t.FailNow()
		}
		if _, _, release, err := listenPort(low, last, nil); err == nil {
			release()
			t.Fatal("exhausted range allocated another port")
		} else if !strings.Contains(err.Error(), fmt.Sprintf("容量 %d", count)) {
			t.Fatal("exhaustion error lacks capacity:", err)
		}
		for _, release := range releases {
			if err := release(); err != nil {
				t.Fatal(err)
			}
			if err := release(); err != nil {
				t.Fatal("idempotent release:", err)
			}
		}
		_, port, release, err := listenPort(low, low, nil)
		if err != nil {
			t.Fatal("released range cannot be reused:", err)
		}
		defer release()
		if port != low {
			t.Fatalf("reuse %d, want %d", port, low)
		}
	})
	t.Run("cross_process_lease", func(t *testing.T) {
		// Both children start before either is allowed to release its lease.
		readFirst, releaseFirst := startPortHelper(t, "lease", low, low)
		readSecond, releaseSecond := startPortHelper(t, "lease", low, low)
		first, second := readFirst(), readSecond()
		releaseFirst()
		releaseSecond()
		winners, exhausted := 0, 0
		for _, r := range []portHelperReply{first, second} {
			if r.Port == low && r.Error == "" {
				winners++
			} else if r.Port == 0 && strings.Contains(r.Error, "没有可用的测试端口") {
				exhausted++
			} else {
				t.Errorf("child allocation: %+v", r)
			}
		}
		if winners != 1 || exhausted != 1 {
			t.Fatalf("want one lease owner and one capacity error: %+v, %+v", first, second)
		}
	})
}

type portHelperReply struct {
	Port  int    `json:"port"`
	Error string `json:"error,omitempty"`
}

func startPortHelper(t *testing.T, mode string, low, high int) (func() portHelperReply, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPortHelper$", "-test.timeout=8s")
	cmd.WaitDelay = time.Second
	receipt := filepath.Join(t.TempDir(), "resource-exit.json")
	cmd.Env = append(os.Environ(), "ARGO_TEST_PORT_HELPER="+mode,
		"TMPDIR="+t.TempDir(),
		fmt.Sprintf("ARGO_PORT_RANGE=%d-%d", low, high),
		resourceReceiptEnv+"="+receipt)
	if mode == "default" {
		cmd.Env = append(cmd.Env, "ARGO_PORT_RANGE=")
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		cancel()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		input.Close()
		output.Close()
		cancel()
		t.Fatal(err)
	}
	identity := identify(cmd.Process.Pid)
	t.Cleanup(func() {
		input.Close()
		rest, readErr := io.ReadAll(output)
		err := cmd.Wait()
		cancel()
		if readErr != nil || err != nil {
			t.Errorf("port helper: %v, read: %v\n%s%s", err, readErr, rest, stderr.String())
		}
		if err := waitResourceReport(receipt, identity); err != nil {
			t.Error("port helper resource cleanup:", err)
		}
	})
	read := func() portHelperReply {
		var reply portHelperReply
		if err := json.NewDecoder(output).Decode(&reply); err != nil {
			t.Fatal("port helper reply:", err)
		}
		return reply
	}
	return read, func() { input.Close() }
}

func TestPortHelper(t *testing.T) {
	mode := os.Getenv("ARGO_TEST_PORT_HELPER")
	if mode == "" {
		return
	}
	if mode == "invalid" {
		// Fence the old allocator too: never allow an invalid-range test to
		// bind outside the invoking task's allocation.
		Listener(t, func(int) bool { return true })
		t.Fatal("invalid assignment was accepted")
	}
	if mode == "default" {
		reserveChunk()
		if err := json.NewEncoder(os.Stdout).Encode(portHelperReply{Port: portChunk.lo, Error: portChunk.err}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}
	low, high := assignedPorts(t)
	var listener net.Listener
	var port int
	var err error
	if mode == "bind" {
		port = low
		listener, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	} else if mode == "lease" {
		var release func() error
		listener, port, release, err = listenPort(low, high, nil)
		if err == nil {
			t.Cleanup(func() {
				if err := release(); err != nil {
					t.Error(err)
				}
			})
			// Model a probe closed while a later daemon has yet to bind.
			if err := listener.Close(); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		t.Fatal("unknown port helper mode:", mode)
	}
	reply := portHelperReply{Port: port}
	if err != nil {
		reply.Error = err.Error()
	}
	if err := json.NewEncoder(os.Stdout).Encode(reply); err != nil {
		t.Fatal(err)
	}
	if reply.Error != "" {
		return
	}
	if mode == "bind" {
		defer listener.Close()
		if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var data [4]byte
		if _, err := io.ReadFull(conn, data[:]); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(data[:]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
}
