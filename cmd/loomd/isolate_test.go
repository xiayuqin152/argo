package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/procid"
	"loom/internal/testisolate"
	"loom/internal/userscope"
)

func init() {
	operatorAncestorBoundary = func(pid int, start string) bool {
		testOwner := os.Getenv("ARGO_GO_TEST_OWNER")
		testScope := os.Getenv("ARGO_GO_TEST_SCOPE")
		testHome := os.Getenv("LOOM_TEST_HOME")
		if testOwner == "" && testScope == "" && testHome == "" {
			return false
		}
		env, ok := procid.Env(pid, start, "ARGO_GO_TEST_OWNER", "ARGO_GO_TEST_SCOPE", "LOOM_TEST_HOME")
		if !ok {
			return false
		}
		if testOwner != "" && env["ARGO_GO_TEST_OWNER"] != testOwner {
			return false
		}
		if testScope != "" && env["ARGO_GO_TEST_SCOPE"] != testScope {
			return false
		}
		if testHome != "" && env["LOOM_TEST_HOME"] != testHome {
			return false
		}
		return true
	}
}

// isolate runs a test that mutates process-wide environment in its own test
// process; see internal/testisolate. The test body itself is unchanged. The
// parent builds the shared loomd binary first so the child inherits it instead
// of rebuilding it.
func isolate(t *testing.T) bool {
	t.Helper()
	if os.Getenv("LOOM_TEST_ISOLATED_CHILD") != "1" && !testing.Short() {
		prepareSharedBuild()
	}
	return testisolate.Run(t)
}

// runOutsideInheritedTermScopeForTest moves a test's production-binary child
// command out of an inherited outer argo-term-*/loom-term-* (or task/runner)
// scope and outer Agent CLI process ancestry when `go test` itself runs inside
// an Argo terminal or Agent session. Production binaries ignore test env vars
// and enforce both terminal-scope and ControlGate PPID-ancestry authority
// checks against the host state directory, so a test executing an un-tagged
// production binary must run via a transient systemd user service spawned by
// `systemd --user` rather than only a child `--scope`.
func runOutsideInheritedTermScopeForTest(cmd *exec.Cmd) {
	if runtime.GOOS != "linux" {
		return
	}
	curUnit := userscope.CurrentUnit()
	inOuterScope := userscope.IsTerminalScopeUnit(curUnit) ||
		strings.HasPrefix(curUnit, "argo-runner-") ||
		strings.HasPrefix(curUnit, "loom-runner-") ||
		strings.HasPrefix(curUnit, "argo-task-") ||
		strings.HasPrefix(curUnit, "loom-task-")
	if !inOuterScope && !hasOuterAgentAncestorForTest() {
		return
	}
	bin, err := exec.LookPath("systemd-run")
	if err != nil {
		if _, serr := os.Stat("/usr/bin/systemd-run"); serr == nil {
			bin = "/usr/bin/systemd-run"
		} else {
			return
		}
	}
	clientEnv := systemdRunClientEnvForTest()
	if envBin := findEnvBinForTest(); envBin != "" {
		probe := exec.Command(bin, "--user", "--wait", "--pipe", "--quiet", "--collect", "--", "true")
		probe.Env = clientEnv
		if err := probe.Run(); err == nil {
			wd := cmd.Dir
			if wd == "" {
				wd, err = os.Getwd()
			} else {
				wd, err = filepath.Abs(wd)
			}
			if err == nil && wd != "" {
				targetPath := cmd.Path
				if !filepath.IsAbs(targetPath) {
					if resolved, lerr := exec.LookPath(targetPath); lerr == nil {
						if abs, aerr := filepath.Abs(resolved); aerr == nil {
							targetPath = abs
						}
					} else {
						targetPath = filepath.Join(wd, targetPath)
					}
				}
				if !strings.Contains(targetPath, "=") {
					targetEnv := dedupEnvForTest(cmd.Env)
					unit := strings.TrimSuffix(userscope.DaemonUnit("test"), ".scope") + ".service"
					args := make([]string, 0, 12+len(targetEnv)+len(cmd.Args))
					args = append(args,
						bin, "--user", "--wait", "--pipe", "--quiet", "--collect",
						"--unit="+unit,
						"--working-directory="+wd,
						"--",
						envBin, "-i",
					)
					args = append(args, targetEnv...)
					args = append(args, targetPath)
					if len(cmd.Args) > 1 {
						args = append(args, cmd.Args[1:]...)
					}
					cmd.Path = bin
					cmd.Args = args
					cmd.Env = clientEnv
					return
				}
			}
		}
	}
	scopeProbe := exec.Command(bin, "--user", "--scope", "--quiet", "--collect", "--", "true")
	scopeProbe.Env = clientEnv
	if err := scopeProbe.Run(); err != nil {
		return
	}
	unit := userscope.DaemonUnit("test")
	args := []string{bin, "--user", "--scope", "--quiet", "--collect", "--unit=" + unit, "--", cmd.Path}
	cmd.Args = append(args, cmd.Args[1:]...)
	cmd.Path = bin
	if bus := hostDBusAddressForTest(); bus != "" {
		if cmd.Env == nil {
			cmd.Env = clientEnv
		} else if !hasEnvKeyForTest(cmd.Env, "DBUS_SESSION_BUS_ADDRESS") {
			cmd.Env = append(cmd.Env, "DBUS_SESSION_BUS_ADDRESS="+bus)
		}
	}
}

func hasOuterAgentAncestorForTest() bool {
	classify := providers.NewProcessClassifier()
	seen := map[int]bool{}
	pid := os.Getppid()
	for n := 0; pid > 1 && n < 64; n++ {
		if seen[pid] {
			break
		}
		seen[pid] = true
		st, ok := procid.Stat(pid)
		if !ok || st.Zombie {
			break
		}
		name := st.Name
		if name == "" && len(st.Argv) > 0 {
			name = filepath.Base(st.Argv[0])
		}
		if eng, _ := classify.Engine(providers.ForegroundProcess{
			PID:   st.PID,
			PPID:  st.PPID,
			Name:  name,
			Argv:  st.Argv,
			Start: st.Start,
		}); eng != "" {
			return true
		}
		if st.PPID <= 1 || st.PPID == pid {
			break
		}
		pid = st.PPID
	}
	return false
}

func hostDBusAddressForTest() string {
	if addr := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); addr != "" {
		return addr
	}
	bus := fmt.Sprintf("/run/user/%d/bus", os.Getuid())
	if _, err := os.Stat(bus); err == nil {
		return "unix:path=" + bus
	}
	return ""
}

func systemdRunClientEnvForTest() []string {
	env := append([]string(nil), os.Environ()...)
	if !hasEnvKeyForTest(env, "DBUS_SESSION_BUS_ADDRESS") {
		if bus := hostDBusAddressForTest(); bus != "" {
			env = append(env, "DBUS_SESSION_BUS_ADDRESS="+bus)
		}
	}
	return env
}

func hasEnvKeyForTest(env []string, want string) bool {
	for _, kv := range env {
		if key, val, ok := strings.Cut(kv, "="); ok && key == want && val != "" {
			return true
		}
	}
	return false
}

func findEnvBinForTest() string {
	for _, cand := range []string{"/usr/bin/env", "/bin/env"} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	if p, err := exec.LookPath("env"); err == nil {
		return p
	}
	return ""
}

func dedupEnvForTest(raw []string) []string {
	if raw == nil {
		raw = os.Environ()
	}
	last := make(map[string]int, len(raw))
	for i, kv := range raw {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || key == "" || strings.HasPrefix(key, "-") {
			continue
		}
		last[key] = i
	}
	out := make([]string, 0, len(last))
	for i, kv := range raw {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || key == "" || strings.HasPrefix(key, "-") {
			continue
		}
		if last[key] == i {
			out = append(out, kv)
		}
	}
	return out
}
