package userscope

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
