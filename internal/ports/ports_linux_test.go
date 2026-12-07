//go:build linux

package ports

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/ptyd/ptydtest"
	"loom/internal/userscope"
)

// TestPortHelperProcess is re-executed as a real child process by the tests:
// it opens one TCP listener and blocks. It never runs as part of a normal
// package test.
func TestPortHelperProcess(t *testing.T) {
	if os.Getenv("LOOM_PORT_HELPER") != "1" {
		return
	}
	args := flagArgs()
	if len(args) != 2 {
		t.Fatalf("helper args: %v", args)
	}
	ln, err := net.Listen("tcp4", args[0]+":0")
	if err != nil {
		t.Fatalf("listen %s: %v", args[0], err)
	}
	fmt.Printf("PORT:%s:%d\n", args[1], ln.Addr().(*net.TCPAddr).Port)
	select {}
}

// flagArgs returns the helper arguments after `--` without importing the
// testing flag package's global state.
func flagArgs() []string {
	args := os.Args[1:]
	for i, a := range args {
		if a == "--" {
			return args[i+1:]
		}
	}
	return nil
}

// startTerminal runs one /bin/sh whose children are real helper processes.
// The shell pid is the terminal's PID; each helper listener is one descendant.
func startTerminal(t *testing.T, specs ...[2]string) (*exec.Cmd, map[string]int) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var script strings.Builder
	for _, s := range specs {
		fmt.Fprintf(&script, `"$0" -test.run=^TestPortHelperProcess$ -- %s %s & echo PID:$!;`, s[0], s[1])
	}
	script.WriteString(" wait")
	cmd := exec.Command("/bin/sh", "-c", script.String(), exe)
	cmd.Env = append(os.Environ(), "LOOM_PORT_HELPER=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	ports := map[string]int{}
	sc := bufio.NewScanner(stdout)
	for len(ports) < len(specs) {
		if !sc.Scan() {
			t.Fatalf("helper output ended early: %q", stderr.String())
		}
		line := sc.Text()
		if !strings.HasPrefix(line, "PORT:") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) != 3 {
			t.Fatalf("bad helper line %q", line)
		}
		port, err := strconv.Atoi(parts[2])
		if err != nil {
			t.Fatalf("bad helper port %q", line)
		}
		ports[parts[1]] = port
	}
	return cmd, ports
}

func portOf(t *testing.T, ln net.Listener) int {
	t.Helper()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestScanAttributesRealListenersToTheirTerminal(t *testing.T) {
	if _, err := os.Stat("/proc/net/tcp"); err != nil {
		t.Skip("procfs is unavailable")
	}
	a, aPorts := startTerminal(t, [2]string{"127.0.0.1", "loop"}, [2]string{"0.0.0.0", "wild"})
	b, bPorts := startTerminal(t, [2]string{"127.0.0.1", "b-only"})

	// A listener in the test process itself is not in any terminal's tree.
	outside, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer outside.Close()
	outsidePort := portOf(t, outside)

	res, err := Scan([]Terminal{{ID: "ta", WS: "w", Title: "dev", PID: a.Process.Pid}}, false)
	if err != nil {
		t.Fatal(err)
	}
	got := res.Ports
	byPort := map[int]Port{}
	for _, p := range got {
		byPort[p.Port] = p
	}
	loop := byPort[aPorts["loop"]]
	if loop.Port != aPorts["loop"] || !loop.Loopback || loop.Address != "127.0.0.1" {
		t.Fatalf("loopback listener: %+v (want port %d)", loop, aPorts["loop"])
	}
	wild := byPort[aPorts["wild"]]
	if wild.Port != aPorts["wild"] || wild.Loopback || wild.Address != "0.0.0.0" {
		t.Fatalf("wildcard listener: %+v (want port %d)", wild, aPorts["wild"])
	}
	for _, p := range []Port{loop, wild} {
		if p.Terminal != "ta" || p.Title != "dev" || p.PID <= 0 || p.Process == "" {
			t.Fatalf("attribution: %+v", p)
		}
	}
	if _, ok := byPort[bPorts["b-only"]]; ok {
		t.Fatalf("listener of another terminal appeared: %+v", got)
	}
	if _, ok := byPort[outsidePort]; ok {
		t.Fatalf("listener outside every terminal appeared: %+v", got)
	}

	// Both terminals are attributed once both are in scope.
	res, err = Scan([]Terminal{
		{ID: "ta", WS: "w", Title: "dev", PID: a.Process.Pid},
		{ID: "tb", WS: "w", Title: "other", PID: b.Process.Pid},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	got = res.Ports
	seenB := false
	for _, p := range got {
		if p.Port == bPorts["b-only"] {
			seenB = p.Terminal == "tb" && p.Title == "other"
		}
		if p.Port == outsidePort {
			t.Fatalf("listener outside every terminal appeared: %+v", p)
		}
	}
	if !seenB {
		t.Fatalf("second terminal listener missing: %+v (want %d)", got, bPorts["b-only"])
	}
}

func TestScanWithoutTerminalsIsEmptyAndExplicit(t *testing.T) {
	res, err := Scan(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Ports; got == nil || len(got) != 0 {
		t.Fatalf("empty scan: %#v", got)
	}
}

func TestParseProcAddress(t *testing.T) {
	cases := []struct {
		in       string
		port     int
		address  string
		loopback bool
		ok       bool
	}{
		{"0100007F:1F90", 8080, "127.0.0.1", true, true},
		{"00000000:0050", 80, "0.0.0.0", false, true},
		// ::1 (four little-endian words, last word 01000000).
		{"00000000000000000000000001000000:1F90", 8080, "::1", true, true},
		// :: (unspecified)
		{"00000000000000000000000000000000:0050", 80, "::", false, true},
		{"bad", 0, "", false, false},
	}
	for _, c := range cases {
		port, address, loopback, ok := parseProcAddress(c.in)
		if ok != c.ok || port != c.port || address != c.address || loopback != c.loopback {
			t.Errorf("%s: got (%d,%q,%v,%v), want (%d,%q,%v,%v)", c.in, port, address, loopback, ok, c.port, c.address, c.loopback, c.ok)
		}
	}
}

// startAdopted runs one helper listener the way `nohup … &` or setsid
// leaves it: its parent shell has exited, so no terminal shell is among its
// ancestors. It returns the helper's pid and port.
func startAdopted(t *testing.T, name string) (int, int) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `setsid "$0" -test.run=^TestPortHelperProcess$ -- 127.0.0.1 "$1" & echo PID:$!`, exe, name)
	cmd.Env = append(os.Environ(), "LOOM_PORT_HELPER=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid, port := 0, 0
	sc := bufio.NewScanner(stdout)
	for (pid == 0 || port == 0) && sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "PID:"); ok {
			pid, _ = strconv.Atoi(v)
		} else if v, ok := strings.CutPrefix(sc.Text(), "PORT:"+name+":"); ok {
			port, _ = strconv.Atoi(v)
		}
	}
	if err := cmd.Wait(); err != nil || pid == 0 || port == 0 {
		t.Fatalf("adopted helper: pid %d port %d %v", pid, port, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid, port
}

// FT57-03: a listener the terminal's shell lost (adopted) belongs to the
// terminal by its scope; on a host without systemd user scopes it is listed
// as nobody's instead of hidden, when asked for, and loomd's own listeners
// never are.
func TestScanAttributesAdoptedListenersByScope(t *testing.T) {
	shell := exec.Command("sleep", "60")
	if err := shell.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shell.Process.Kill(); shell.Wait() })
	adopted, adoptedPort := startAdopted(t, "adopted")
	_, strangerPort := startAdopted(t, "stranger")
	own, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	// Keep real sockets/process attribution while isolating this fixture's
	// listener set from the shared host's capped Unowned list.
	listeners, err := listeningSockets()
	if err != nil {
		t.Fatal(err)
	}
	for inode, l := range listeners {
		if l.Port != adoptedPort && l.Port != strangerPort && l.Port != portOf(t, own) {
			delete(listeners, inode)
		}
	}
	realDiag := sockDiagFn
	sockDiagFn = func() (map[uint64]Listen, error) { return listeners, nil }
	t.Cleanup(func() { sockDiagFn = realDiag })
	term := Terminal{ID: "t1", WS: "w", Title: "dev", PID: shell.Process.Pid}
	pair := []int{adoptedPort, strangerPort}
	sort.Ints(pair)
	realUnavailable, realMembers := scopeUnavailable, scopeMembers

	for _, c := range []struct {
		name        string
		unavailable string
		unit        string
		ask         bool
		owned       bool  // adopted is t1's port
		unowned     []int // ports in Unowned, among the three
	}{
		{"scoped", "", "loom-term-t1.scope", true, true, nil},
		// The host has scopes; this terminal does not (an older ptyd).
		{"terminal outside its scope", "", "orca-daemon-1.scope", true, false, nil},
		{"no systemd user", "没有 systemd-run", "", true, false, pair},
		{"no systemd user, not asked", "没有 systemd-run", "", false, false, nil},
		// loomd's probe decides: the scope still names the terminal, but
		// the host cannot vouch for every process.
		{"no lingering", "没有开启 lingering", "loom-term-t1.scope", true, true, []int{strangerPort}},
	} {
		t.Run(c.name, func(t *testing.T) {
			scopeUnavailable = func() string { return c.unavailable }
			scopeMembers = func(pid int) (string, []int, error) {
				if pid != shell.Process.Pid {
					t.Errorf("scope asked for pid %d, want the shell %d", pid, shell.Process.Pid)
				}
				if c.unit == "" {
					return "", nil, fmt.Errorf("no systemd cgroup")
				}
				return c.unit, []int{shell.Process.Pid, adopted}, nil
			}
			t.Cleanup(func() { scopeUnavailable, scopeMembers = realUnavailable, realMembers })
			res, err := Scan([]Terminal{term}, c.ask)
			if err != nil {
				t.Fatal(err)
			}
			owned := false
			for _, p := range res.Ports {
				owned = owned || p.Port == adoptedPort && p.Terminal == "t1" && p.PID == adopted && p.Process != ""
			}
			if owned != c.owned || len(res.Ports) != map[bool]int{true: 1}[c.owned] {
				t.Errorf("ports: %+v (adopted %d owned %v)", res.Ports, adoptedPort, c.owned)
			}
			var unowned []int
			for _, u := range res.Unowned {
				if u.Port == portOf(t, own) {
					t.Errorf("Argo's own listener listed as nobody's: %+v", u)
				}
				if (u.Port == adoptedPort || u.Port == strangerPort) && u.Process != "" {
					unowned = append(unowned, u.Port)
				}
			}
			sort.Ints(unowned)
			if fmt.Sprint(unowned) != fmt.Sprint(c.unowned) {
				t.Errorf("unowned: %v, want %v (all %+v)", unowned, c.unowned, res.Unowned)
			}
		})
	}
}

// The real chain, against this host's systemd user manager: ptyd starts the
// terminal in loom-term-<id>.scope, the terminal backgrounds a listener the
// way an Agent's Bash tool does (`(setsid … &)`, the subshell exits), and
// Scan, reading the real /proc/<pid>/cgroup, mountinfo and cgroup.procs,
// still gives the port to that terminal. Opt-in (LOOM_TEST_REAL_SYSTEMD=1):
// it starts real transient scopes, which a PID namespace (sandbox.sh)
// cannot.
func TestRealScopeKeepsAdoptedListener(t *testing.T) {
	if os.Getenv("LOOM_TEST_REAL_SYSTEMD") != "1" {
		t.Skip("LOOM_TEST_REAL_SYSTEMD=1 runs it against the real systemd user manager")
	}
	if why := userscope.Unavailable(); why != "" {
		t.Fatal(why)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "loom-ports-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	client := ptydtest.Start(t, filepath.Join(dir, "ptyd.sock"))
	out := filepath.Join(dir, "helper.out")
	info, err := client.Create(ptyd.CreateSpec{WS: "w", CWD: dir, Cols: 80, Rows: 24, Env: []string{"LOOM_PORT_HELPER=1"},
		Command: []string{"/bin/sh", "-c", `(setsid "$0" -test.run=^TestPortHelperProcess$ -- 127.0.0.1 bg >"$1" 2>&1 & echo $! >"$1.pid"); exec sleep 60`, exe, out}})
	if err != nil {
		t.Fatal(err)
	}
	var port, pid int
	for deadline := time.Now().Add(10 * time.Second); port == 0; time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(out)
		if v, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "PORT:bg:"); ok {
			port, _ = strconv.Atoi(v)
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper did not listen: %q", b)
		}
	}
	b, _ := os.ReadFile(out + ".pid")
	pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	cg, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	st, _ := procid.Stat(pid)
	if !strings.Contains(string(cg), "/"+userscope.TerminalUnit(info.ID)+"\n") || st.PPID == info.PID {
		t.Fatalf("helper %d (ppid %d) is not an adopted member of the terminal's scope:\n%s", pid, st.PPID, cg)
	}
	res, err := Scan([]Terminal{{ID: info.ID, WS: "w", PID: info.PID}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Ports) != 1 || res.Ports[0].Port != port || res.Ports[0].PID != pid || res.Ports[0].Terminal != info.ID || res.Unowned != nil {
		t.Fatalf("scan: %+v (want :%d pid %d of %s)", res, port, pid, info.ID)
	}
}

func TestUnownedRowsDedupeSortAndCap(t *testing.T) {
	var in []Unowned
	for p := MaxUnowned + 9; p > 0; p-- {
		in = append(in, Unowned{Port: 1000 + p, Address: "0.0.0.0", Process: "node"}, Unowned{Port: 1000 + p, Address: "::", Process: "node"})
	}
	in = append(in, Unowned{Port: 1001, Process: "gunicorn"})
	rows, total := unownedRows(in)
	if total != MaxUnowned+10 || len(rows) != MaxUnowned || rows[0] != (Unowned{Port: 1001, Address: "", Process: "gunicorn"}) || rows[1].Process != "node" || rows[2].Port != 1002 {
		t.Fatalf("total %d rows %d: %+v", total, len(rows), rows[:3])
	}
}

func TestParseSocketInodeEdgeCases(t *testing.T) {
	cases := []struct {
		in   string
		want uint64
		ok   bool
	}{
		{"socket:[0]", 0, true},
		{"socket:[123456]", 123456, true},
		{"socket:[18446744073709551615]", ^uint64(0), true}, // max uint64
		{"socket:[18446744073709551616]", 0, false},         // overflow by 1
		{"socket:[18446744073709551620]", 0, false},         // overflow on *10
		{"socket:[999999999999999999999]", 0, false},        // huge overflow
		{"socket:[]", 0, false},                             // empty digits
		{"socket:[123", 0, false},                           // truncated
		{"socket:[123]extra", 0, false},                     // trailing bytes
		{"socket:[12a4]", 0, false},                         // non-digit
		{"pipe:[12345]", 0, false},                          // wrong prefix
		{"/dev/null", 0, false},                             // regular path
		{"", 0, false},                                      // empty
	}
	for _, tc := range cases {
		got, ok := parseSocketInode([]byte(tc.in))
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseSocketInode(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
	sample := []byte("socket:[987654321]")
	if allocs := testing.AllocsPerRun(100, func() {
		if v, ok := parseSocketInode(sample); !ok || v != 987654321 {
			t.Fatalf("got %d %v", v, ok)
		}
	}); allocs != 0 {
		t.Fatalf("parseSocketInode allocs = %v, want 0", allocs)
	}
}

func TestScanPlatformDupSocketAndManyNonSocketFDs(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("procfs is unavailable")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	wantPort := portOf(t, ln)

	// Dup the listening socket FD so the same socket inode appears on two FDs.
	tcpLn := ln.(*net.TCPListener)
	rawConn, err := tcpLn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var dupFD int = -1
	var dupErr error
	if err := rawConn.Control(func(fd uintptr) {
		dupFD, dupErr = syscall.Dup(int(fd))
	}); err != nil {
		t.Fatal(err)
	}
	if dupErr != nil {
		t.Fatal(dupErr)
	}
	defer syscall.Close(dupFD)

	// Open many non-socket FDs (regular files and pipes) to exercise multi-dirent walking
	// and ensure non-socket FDs do not break attribution or cause false matches.
	tmp := t.TempDir()
	var opened []*os.File
	defer func() {
		for _, f := range opened {
			_ = f.Close()
		}
	}()
	for i := 0; i < 40; i++ {
		f, err := os.Create(filepath.Join(tmp, fmt.Sprintf("f-%02d.txt", i)))
		if err != nil {
			t.Fatal(err)
		}
		opened = append(opened, f)
	}
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	opened = append(opened, rPipe, wPipe)

	got, err := scanPlatform([]int{os.Getpid()})
	if err != nil {
		t.Fatalf("scanPlatform(self): %v", err)
	}
	matches := 0
	for _, l := range got[os.Getpid()] {
		if l.Port == wantPort {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("dup'd listening socket on port %d reported %d times, want 1 (rows=%+v)", wantPort, matches, got[os.Getpid()])
	}

	// scanAll with an invalid TreeSnapshot must preserve the explicit error.
	if _, err := scanAll(procid.TreeSnapshot{}); err == nil {
		t.Fatal("scanAll with invalid TreeSnapshot succeeded, want error")
	}
}
