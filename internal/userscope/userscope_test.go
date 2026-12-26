package userscope

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const user = "/user.slice/user-1001.slice/user@1001.service/app.slice/"

func TestSystemdCgroup(t *testing.T) {
	for _, c := range []struct {
		name, file, hierarchy, cgroup string
		ok                            bool
	}{
		// The shapes measured on systemd 252.
		{"v1 hybrid", "2:memory:/user.slice\n1:name=systemd:" + user + "loom-term-t1.scope\n0::/\n", "name=systemd", user + "loom-term-t1.scope", true},
		{"v2", "0::" + user + "loom-term-t1.scope\n", "", user + "loom-term-t1.scope", true},
		{"v2 root", "0::/\n", "", "", false},
		{"colon in the path", "1:name=systemd:" + user + "a:b.scope\n", "name=systemd", user + "a:b.scope", true},
		{"no systemd line", "2:memory:/x\n", "", "", false},
	} {
		h, cg, ok := SystemdCgroup([]byte(c.file))
		if h != c.hierarchy || cg != c.cgroup || ok != c.ok {
			t.Errorf("%s: %q %q %v", c.name, h, cg, ok)
		}
	}
}

// Members reads cgroup.procs where mountinfo says the hierarchy is mounted:
// through a symlinked /proc, a mount point with an escaped space, a cgroup
// namespace root, and unit names with systemd's own \x escapes, which must
// be matched literally, never unescaped.
func TestMembersFollowsMountinfo(t *testing.T) {
	const pid = 4242
	for _, c := range []struct {
		name, cgroupFile, fstype, super, root, unit string
	}{
		{"v1 hybrid", "1:name=systemd:" + user + "loom-term-t1.scope\n0::/\n", "cgroup", "rw,xattr,name=systemd", "/", "loom-term-t1.scope"},
		{"v2", "0::" + user + "loom-term-t1.scope\n", "cgroup2", "rw,nsdelegate", "/", "loom-term-t1.scope"},
		// A container's /sys/fs/cgroup bound from a subtree of the host's.
		{"mount of a subtree", "0::" + user + "loom-term-t1.scope\n", "cgroup2", "rw", "/user.slice/user-1001.slice/user@1001.service", "loom-term-t1.scope"},
		{"escaped unit name", "0::" + user + `run-r\x2dx\x20y.scope` + "\n", "cgroup2", "rw", "/", `run-r\x2dx\x20y.scope`},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			mnt := filepath.Join(base, "cg root")
			_, cg, _ := SystemdCgroup([]byte(c.cgroupFile))
			dir := filepath.Join(mnt, strings.TrimPrefix(cg, strings.TrimSuffix(c.root, "/")))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte("4242\n77\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			proc := filepath.Join(base, "proc-real")
			for _, d := range []string{fmt.Sprint(pid), "self"} {
				if err := os.MkdirAll(filepath.Join(proc, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			os.WriteFile(filepath.Join(proc, fmt.Sprint(pid), "cgroup"), []byte(c.cgroupFile), 0o644)
			escaped := filepath.Join(base, `cg\040root`)
			mountinfo := "25 30 0:23 / /sys rw - sysfs sysfs rw\n" +
				// A decoy cgroup mount of another hierarchy comes first.
				"33 29 0:29 / " + base + "/memory rw - cgroup cgroup rw,memory\n" +
				fmt.Sprintf("30 29 0:26 %s %s rw,nosuid shared:10 - %s cgroup %s\n", c.root, escaped, c.fstype, c.super)
			os.WriteFile(filepath.Join(proc, "self", "mountinfo"), []byte(mountinfo), 0o644)
			link := filepath.Join(base, "proc")
			if err := os.Symlink(proc, link); err != nil {
				t.Fatal(err)
			}
			procDir = link
			t.Cleanup(func() { procDir = "/proc" })
			unit, pids, err := Members(pid)
			if err != nil || unit != c.unit || fmt.Sprint(pids) != "[4242 77]" {
				t.Fatalf("Members: %q %v %v", unit, pids, err)
			}
		})
	}
	procDir = t.TempDir()
	t.Cleanup(func() { procDir = "/proc" })
	if _, _, err := Members(pid); err == nil {
		t.Fatal("Members of a missing process succeeded")
	}
}

// New terminals get argo-term scopes; the ptyd of Argo 1.0.9 named them
// loom-term, and its terminals live on after an upgrade.
func TestTerminalUnitNames(t *testing.T) {
	if got := TerminalUnit("t1"); got != "argo-term-t1.scope" {
		t.Fatalf("TerminalUnit = %q", got)
	}
	for unit, want := range map[string]bool{
		"argo-term-t1.scope":  true,
		"loom-term-t1.scope":  true,
		"argo-term-t10.scope": false,
		"loom-term-t10.scope": false,
		"argo-task-t1.scope":  false,
		"run-u1.scope":        false,
	} {
		if got := IsTerminalUnit(unit, "t1"); got != want {
			t.Errorf("IsTerminalUnit(%q, t1) = %v, want %v", unit, got, want)
		}
	}
	for unit, want := range map[string]bool{
		"argo-term-t1.scope":          true,
		"loom-term-t99.scope":         true,
		"argo-term-.scope":            false,
		"loom-term-.scope":            false,
		"argo-daemon-supervise.scope": false,
		"argo-task-t1-r0.scope":       false,
		"argo-runner-waker.scope":     false,
	} {
		if got := IsTerminalScopeUnit(unit); got != want {
			t.Errorf("IsTerminalScopeUnit(%q) = %v, want %v", unit, got, want)
		}
	}
}

func TestLeaveTerminalScope(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux systemd cgroup only")
	}
	setSelfCgroup := func(t *testing.T, content string) {
		t.Helper()
		proc := t.TempDir()
		if err := os.MkdirAll(filepath.Join(proc, "self"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, "self", "cgroup"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		origProc := procDir
		procDir = proc
		t.Cleanup(func() { procDir = origProc })
	}

	origProbe, origWrap := daemonScopeProbe, daemonScopeWrap
	t.Cleanup(func() {
		daemonScopeProbe, daemonScopeWrap = origProbe, origWrap
	})

	t.Run("inside terminal scope wraps into dedicated non-terminal daemon unit", func(t *testing.T) {
		setSelfCgroup(t, "0::"+user+"argo-term-t1.scope\n")
		daemonScopeProbe = func() string { return "" }
		var wrappedUnit string
		daemonScopeWrap = func(cmd *exec.Cmd, unit string) string {
			wrappedUnit = unit
			cmd.Args = append([]string{"systemd-run", "--user", "--scope", "--unit=" + unit, "--"}, cmd.Args...)
			return ""
		}
		cmd := exec.Command("/bin/true", "ptyd")
		unit, why := LeaveTerminalScope(cmd, "ptyd")
		if why != "" || unit == "" || unit != wrappedUnit {
			t.Fatalf("LeaveTerminalScope = (%q, %q), wrapped=%q", unit, why, wrappedUnit)
		}
		if !strings.HasPrefix(unit, "argo-daemon-ptyd-") || !strings.HasSuffix(unit, ".scope") || IsTerminalScopeUnit(unit) {
			t.Fatalf("unexpected daemon unit %q", unit)
		}
		if len(cmd.Args) == 0 || cmd.Args[0] != "systemd-run" {
			t.Fatalf("cmd.Args not wrapped: %v", cmd.Args)
		}
	})

	t.Run("outside terminal scope leaves cmd unchanged without probing", func(t *testing.T) {
		setSelfCgroup(t, "0::"+user+"argo-daemon-supervise-1.scope\n")
		probed := false
		daemonScopeProbe = func() string { probed = true; return "" }
		daemonScopeWrap = func(*exec.Cmd, string) string { t.Fatal("should not wrap outside terminal scope"); return "" }
		cmd := exec.Command("/bin/true", "ptyd")
		unit, why := LeaveTerminalScope(cmd, "ptyd")
		if unit != "" || why != "" || probed {
			t.Fatalf("outside term scope: unit=%q why=%q probed=%v", unit, why, probed)
		}
		if cmd.Args[0] != "/bin/true" {
			t.Fatalf("cmd mutated outside term scope: %v", cmd.Args)
		}
	})

	t.Run("unavailable systemd user scope falls back gracefully", func(t *testing.T) {
		setSelfCgroup(t, "0::"+user+"loom-term-legacy.scope\n")
		daemonScopeProbe = func() string { return "没有 systemd-run" }
		daemonScopeWrap = func(*exec.Cmd, string) string { t.Fatal("should not wrap when unavailable"); return "" }
		cmd := exec.Command("/bin/true", "ptyd")
		unit, why := LeaveTerminalScope(cmd, "ptyd")
		if unit != "" || why == "" {
			t.Fatalf("unavailable fallback = (%q, %q), want empty unit and reason", unit, why)
		}
		if cmd.Args[0] != "/bin/true" {
			t.Fatalf("cmd mutated on fallback: %v", cmd.Args)
		}
	})
}

func TestUnitOfReadsCgroupOnly(t *testing.T) {
	base := t.TempDir()
	proc := filepath.Join(base, "proc")
	write := func(pid, body string) {
		t.Helper()
		dir := filepath.Join(proc, pid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("10", "1:name=systemd:"+user+"argo-term-t1.scope\n0::/\n")
	write("11", "0::"+user+"loom-term-t2.scope\n")
	write("12", "0::/\n")
	write("13", "0::"+user+`run-r\x2dx.scope`+"\n")
	// No self/mountinfo exists: UnitOf must not need it.
	orig := procDir
	procDir = proc
	t.Cleanup(func() { procDir = orig })
	for _, tc := range []struct {
		pid  int
		unit string
		ok   bool
	}{
		{10, "argo-term-t1.scope", true},
		{11, "loom-term-t2.scope", true},
		{12, "", false},
		{13, `run-r\x2dx.scope`, true},
		{99, "", false},
		{0, "", false},
	} {
		unit, ok := UnitOf(tc.pid)
		if unit != tc.unit || ok != tc.ok {
			t.Errorf("UnitOf(%d) = (%q, %v), want (%q, %v)", tc.pid, unit, ok, tc.unit, tc.ok)
		}
	}
}

func TestMountinfoCacheSwitchesWithProcDir(t *testing.T) {
	makeFixture := func(t *testing.T, procs string) (string, string) {
		t.Helper()
		base := t.TempDir()
		mnt := filepath.Join(base, "cg")
		proc := filepath.Join(base, "proc")
		cg := user + "argo-term-t1.scope"
		dir := filepath.Join(mnt, cg)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(procs), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(proc, "4242"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(proc, "self"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, "4242", "cgroup"), []byte("0::"+cg+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mi := fmt.Sprintf("30 29 0:26 / %s rw - cgroup2 cgroup rw\n", mnt)
		if err := os.WriteFile(filepath.Join(proc, "self", "mountinfo"), []byte(mi), 0o644); err != nil {
			t.Fatal(err)
		}
		return proc, cg
	}
	proc1, _ := makeFixture(t, "101\n")
	proc2, _ := makeFixture(t, "202\n")
	orig := procDir
	t.Cleanup(func() { procDir = orig })

	procDir = proc1
	unit, pids, err := Members(4242)
	if err != nil || unit != "argo-term-t1.scope" || fmt.Sprint(pids) != "[101]" {
		t.Fatalf("first Members = %q %v %v", unit, pids, err)
	}
	// Switching procDir within the cache window must not reuse the old mount.
	procDir = proc2
	unit, pids, err = Members(4242)
	if err != nil || unit != "argo-term-t1.scope" || fmt.Sprint(pids) != "[202]" {
		t.Fatalf("second Members = %q %v %v", unit, pids, err)
	}
}

func TestProbeTimesOutOnStuckCommand(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux procfs probe")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "systemd-run")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec /bin/sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	start := time.Now()
	why, timedOut := probe()
	elapsed := time.Since(start)
	if why == "" || !timedOut || !strings.Contains(why, "探测超时") {
		t.Fatalf("Probe = (%q, %v), want timeout reason", why, timedOut)
	}
	if elapsed < probeTimeout/2 || elapsed > probeTimeout+2*time.Second {
		t.Fatalf("Probe returned after %v (timeout %v): %s", elapsed, probeTimeout, why)
	}
}

func TestLingerMissingClassifiesTimeoutAndErrors(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux probe")
	}
	writeFake := func(t *testing.T, name, body string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	t.Run("timeout", func(t *testing.T) {
		t.Setenv("PATH", writeFake(t, "loginctl", "exec /bin/sleep 60"))
		start := time.Now()
		why, timedOut := lingerMissingProbe()
		if !timedOut || why != "loginctl 查询 lingering 超时" {
			t.Fatalf("lingerMissingProbe = (%q, %v), want timeout", why, timedOut)
		}
		if elapsed := time.Since(start); elapsed < probeTimeout/2 || elapsed > probeTimeout+2*time.Second {
			t.Fatalf("lingerMissingProbe returned after %v", elapsed)
		}
	})
	t.Run("command error", func(t *testing.T) {
		t.Setenv("PATH", writeFake(t, "loginctl", "echo dbus failed >&2; exit 1"))
		why, timedOut := lingerMissingProbe()
		if timedOut || !strings.HasPrefix(why, "无法确认 lingering：") || !strings.Contains(why, "dbus failed") {
			t.Fatalf("lingerMissingProbe = (%q, %v)", why, timedOut)
		}
	})
	t.Run("not lingering", func(t *testing.T) {
		t.Setenv("PATH", writeFake(t, "loginctl", "echo no"))
		why, timedOut := lingerMissingProbe()
		if timedOut || !strings.Contains(why, "没有开启 lingering") {
			t.Fatalf("lingerMissingProbe = (%q, %v)", why, timedOut)
		}
	})
}

func TestUnavailableCachesDeterministicButRetriesTimeouts(t *testing.T) {
	origProbe, origNow := probeFn, unavailableNow
	unavailableMu.Lock()
	origWhy, origDone, origRetry := unavailableWhy, unavailableDone, unavailableRetry
	unavailableMu.Unlock()
	t.Cleanup(func() {
		unavailableMu.Lock()
		unavailableWhy, unavailableDone, unavailableRetry = origWhy, origDone, origRetry
		unavailableMu.Unlock()
		probeFn, unavailableNow = origProbe, origNow
	})
	unavailableMu.Lock()
	unavailableWhy, unavailableDone, unavailableRetry = "", false, time.Time{}
	unavailableMu.Unlock()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	unavailableNow = func() time.Time { return now }
	calls := 0
	mode := "timeout"
	probeFn = func() (string, bool) {
		calls++
		switch mode {
		case "timeout":
			return "systemd 用户实例不可用：探测超时", true
		case "unavailable":
			return "没有 systemd-run", false
		default:
			return "", false
		}
	}
	if got := Unavailable(); got != "systemd 用户实例不可用：探测超时" || calls != 1 {
		t.Fatalf("first = %q calls=%d", got, calls)
	}
	// Within the 5 s cooldown the timeout answer is cached.
	now = now.Add(4 * time.Second)
	if got := Unavailable(); got != "systemd 用户实例不可用：探测超时" || calls != 1 {
		t.Fatalf("cached timeout = %q calls=%d", got, calls)
	}
	// After the cooldown a deterministic answer replaces it and sticks.
	mode = "unavailable"
	now = now.Add(time.Second)
	if got := Unavailable(); got != "没有 systemd-run" || calls != 2 {
		t.Fatalf("after cooldown = %q calls=%d", got, calls)
	}
	now = now.Add(24 * time.Hour)
	if got := Unavailable(); got != "没有 systemd-run" || calls != 2 {
		t.Fatalf("deterministic cache = %q calls=%d", got, calls)
	}
}

func TestMountinfoNotCachedForCustomProcDir(t *testing.T) {
	base := t.TempDir()
	proc := filepath.Join(base, "proc")
	cg := user + "argo-term-t1.scope"
	makeMount := func(name, procs string) string {
		mnt := filepath.Join(base, name)
		dir := filepath.Join(mnt, cg)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(procs), 0o644); err != nil {
			t.Fatal(err)
		}
		return mnt
	}
	mnt1 := makeMount("cg1", "101\n")
	mnt2 := makeMount("cg2", "202\n")
	if err := os.MkdirAll(filepath.Join(proc, "4242"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(proc, "self"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "4242", "cgroup"), []byte("0::"+cg+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeMI := func(mnt string) {
		t.Helper()
		mi := fmt.Sprintf("30 29 0:26 / %s rw - cgroup2 cgroup rw\n", mnt)
		if err := os.WriteFile(filepath.Join(proc, "self", "mountinfo"), []byte(mi), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	orig := procDir
	procDir = proc
	t.Cleanup(func() { procDir = orig })

	writeMI(mnt1)
	unit, pids, err := Members(4242)
	if err != nil || unit != "argo-term-t1.scope" || fmt.Sprint(pids) != "[101]" {
		t.Fatalf("first Members = %q %v %v", unit, pids, err)
	}
	// Rewriting the same custom procDir immediately must be observed.
	writeMI(mnt2)
	unit, pids, err = Members(4242)
	if err != nil || unit != "argo-term-t1.scope" || fmt.Sprint(pids) != "[202]" {
		t.Fatalf("second Members = %q %v %v", unit, pids, err)
	}
}
