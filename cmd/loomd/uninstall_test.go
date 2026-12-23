package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/herdrcore"
	"loom/internal/install"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/testisolate"
)

// fakeAutostartTools puts crontab and systemctl stand-ins first on PATH, so
// no test ever reads or writes the invoking user's crontab or systemd. The
// crontab lives in dir/crontab.txt; systemctl appends its argv to
// dir/systemctl.log.
func fakeAutostartTools(t *testing.T, dir, tab string) []string {
	t.Helper()
	bin := filepath.Join(dir, "fakebin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	crontab := "#!/bin/sh\nf='" + filepath.Join(dir, "crontab.txt") + "'\n" +
		"if [ \"$1\" = -l ]; then [ -f \"$f\" ] || { echo 'no crontab for user' >&2; exit 1; }; cat \"$f\"; exit 0; fi\n" +
		"if [ \"$1\" = - ]; then cat > \"$f\"; exit 0; fi\nexit 2\n"
	systemctl := "#!/bin/sh\necho \"$*\" >> '" + filepath.Join(dir, "systemctl.log") + "'\n"
	for name, body := range map[string]string{"crontab": crontab, "systemctl": systemctl} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if tab != "" {
		if err := os.WriteFile(filepath.Join(dir, "crontab.txt"), []byte(tab), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"PATH=" + testisolate.Path(bin)}
}

func TestUninstallListsFirstAsksAndDeletesOnlyArgoDirectories(t *testing.T) {
	testisolate.RequirePrivate(t)
	base := t.TempDir()
	home := filepath.Join(base, "home")
	env := map[string]string{
		"HOME": home, "XDG_DATA_HOME": filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME": filepath.Join(home, ".local", "state"), "XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_CACHE_HOME": filepath.Join(home, ".cache"), "XDG_RUNTIME_DIR": filepath.Join(base, "run"),
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	tab := "0 3 * * * backup.sh\n@reboot " + home + "/.local/bin/argo serve --daemon >/dev/null 2>&1 " + cronMarker + "\n"
	for _, kv := range fakeAutostartTools(t, base, tab) {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	version := filepath.Join(env["XDG_DATA_HOME"], "loom", "bin", "0.1.0-abcdef12", "argo")
	write(version, "#!/bin/sh\n")
	link := filepath.Join(home, ".local", "bin", "argo")
	os.MkdirAll(filepath.Dir(link), 0700)
	if err := os.Symlink(version, link); err != nil {
		t.Fatal(err)
	}
	owned := []string{
		filepath.Join(env["XDG_DATA_HOME"], "loom"),
		filepath.Join(env["XDG_STATE_HOME"], "loom"),
		filepath.Join(env["XDG_CONFIG_HOME"], "loom"),
		filepath.Join(env["XDG_CACHE_HOME"], "loom"),
		filepath.Join(env["XDG_RUNTIME_DIR"], "loom"),
	}
	write(filepath.Join(owned[1], "loomd.log"), strings.Repeat("log\n", 1000))
	write(filepath.Join(owned[2], "gateway", "devices.json"), "{}")
	write(filepath.Join(owned[3], "downloads", "x.tar.gz"), "x")
	write(filepath.Join(owned[4], "uploads", "a"), "a")
	unit := filepath.Join(env["XDG_CONFIG_HOME"], "systemd", "user", unitName)
	write(unit, "[Unit]\n")
	// Not Argo's: must survive.
	kept := []string{
		filepath.Join(home, ".local", "bin", "rg"),
		filepath.Join(home, "Library", "Application Support", "Argo", "runtime", "state", "loom", "serve-local.json"),
		filepath.Join(env["XDG_DATA_HOME"], "other", "keep"),
		filepath.Join(env["XDG_CONFIG_HOME"], "other.conf"),
		filepath.Join(env["XDG_CONFIG_HOME"], "Code", "User", "settings.json"),
		filepath.Join(home, ".claude", "settings.json"),
		filepath.Join(home, "repo", "main.go"),
	}
	for _, k := range kept {
		write(k, "mine")
	}
	unchanged := func(stage string) {
		t.Helper()
		for _, p := range append(append([]string{link, unit}, owned...), kept...) {
			if _, err := os.Lstat(p); err != nil {
				t.Fatalf("%s changed %s: %v", stage, p, err)
			}
		}
		if b, _ := os.ReadFile(filepath.Join(base, "crontab.txt")); string(b) != tab {
			t.Fatalf("%s changed the crontab: %q", stage, b)
		}
		if _, err := os.Stat(filepath.Join(base, "systemctl.log")); err == nil {
			t.Fatalf("%s ran systemctl", stage)
		}
	}

	var out bytes.Buffer
	if err := uninstallCommand([]string{"--dry-run"}, strings.NewReader("yes\n"), &out); err != nil {
		t.Fatal(err)
	}
	listing := out.String()
	for _, want := range []string{"~/.local/bin/argo", "~/.local/share/loom", "Argo 各版本和应用数据", "~/.local/state/loom", "~/.config/loom",
		"~/.cache/loom", filepath.Join(env["XDG_RUNTIME_DIR"], "loom"), "systemd 用户服务", "crontab 里的 @reboot 行",
		"~/.local/bin/rg：可能是你自己装的", "--dry-run：没有做任何改动"} {
		if !strings.Contains(listing, want) {
			t.Fatalf("dry run lacks %q:\n%s", want, listing)
		}
	}
	unchanged("dry run")

	out.Reset()
	if err := uninstallCommand(nil, strings.NewReader("y\n"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "已取消，没有做任何改动") {
		t.Fatalf("anything but yes must cancel:\n%s", out.String())
	}
	unchanged("cancel")

	out.Reset()
	if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, p := range append([]string{link, unit}, owned...) {
		if _, err := os.Lstat(p); err == nil {
			t.Fatalf("%s survived uninstall", p)
		}
	}
	for _, k := range kept {
		if b, err := os.ReadFile(k); err != nil || string(b) != "mine" {
			t.Fatalf("uninstall touched %s: %q %v", k, b, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(base, "crontab.txt")); string(b) != "0 3 * * * backup.sh\n" {
		t.Fatalf("crontab after uninstall: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(base, "systemctl.log")); !strings.Contains(string(b), "--user disable "+unitName) {
		t.Fatalf("systemctl calls: %q", b)
	}
	if !strings.Contains(out.String(), "已卸载 Argo") {
		t.Fatalf("output:\n%s", out.String())
	}
}

// A foreign argo and its CLI alias must survive even beside an owned loomd.
func TestUninstallKeepsAForeignLoomdLink(t *testing.T) {
	testisolate.RequirePrivate(t)
	m := newOldMachine(t, false)
	foreign := filepath.Join(m.home, "src", "loom", "argo")
	m.write(foreign, "#!/bin/sh\n", 0700)
	link := m.layout.Link
	alias := filepath.Join(filepath.Dir(link), "argo-cli")
	m.symlink(foreign, link)
	m.symlink("argo", alias)
	var out bytes.Buffer
	if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "~/.local/bin/argo：指向 "+foreign+"，不在 Argo 的目录里") {
		t.Fatalf("not listed as kept:\n%s", out.String())
	}
	if target, err := os.Readlink(link); err != nil || target != foreign {
		t.Fatalf("foreign link changed: %q %v", target, err)
	}
	if target, err := os.Readlink(alias); err != nil || target != "argo" {
		t.Fatalf("foreign alias changed: %q %v", target, err)
	}
}

func TestUninstallMacRuntimeKeepsIndependentServe(t *testing.T) {
	testisolate.RequirePrivate(t)
	m := newOldMachine(t, true)
	m.oldAutostart(false)
	m.symlink("loomd", m.layout.Link)
	publicAlias := filepath.Join(filepath.Dir(m.layout.Link), "argo-cli")
	m.symlink("argo", publicAlias)
	pairing := filepath.Join(m.home, ".config", "loom", "gateway", "devices.json")
	m.write(pairing, "{}", 0600)
	tab := m.crontab()
	bin := fakeLoomdBinary(t)
	port := strconv.Itoa(fakeLocalPort)
	other := fakeLocalStatus(startFakeLoomd(t, bin, "serve", "--port", port), nil, fakeLocalPort)
	otherPID := writeFakeServeIdentity(t, other)

	root := filepath.Join(m.home, "Library", "Application Support", "Argo", "runtime")
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	if _, err := planUninstall(); err == nil || !strings.Contains(err.Error(), "不属于同一套安装") {
		t.Fatalf("private data with public state: %v", err)
	}
	state := filepath.Join(root, "state")
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "run"))
	m.symlink(filepath.Dir(m.state), state)
	if _, err := planUninstall(); err == nil || !strings.Contains(err.Error(), "指向另一套 Argo 安装") {
		t.Fatalf("redirected state: %v", err)
	}
	if err := os.Remove(state); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := uninstallCommand([]string{"--dry-run"}, strings.NewReader(""), &out); err != nil {
		t.Fatal(err)
	}
	if exists(state) || strings.Contains(out.String(), "关闭自启动") {
		t.Fatalf("preview created state or targeted public autostart:\n%s", &out)
	}
	// A state link is also followed when reading the service PID. Removing
	// just the link must never stop the installation on its other end.
	stateLeaf := filepath.Join(state, "loom")
	m.symlink(m.state, stateLeaf)
	if _, err := planUninstall(); err == nil || !strings.Contains(err.Error(), stateLeaf) {
		t.Fatalf("redirected state leaf: %v", err)
	}
	if err := os.Remove(stateLeaf); err != nil {
		t.Fatal(err)
	}
	layout := install.Layout{Base: filepath.Join(root, "data", "loom", "bin"), Link: filepath.Join(root, "bin", "argo")}
	if _, err := layout.Install(bin, "local"); err != nil {
		t.Fatal(err)
	}
	local := fakeLocalStatus(startFakeLoomd(t, layout.Link, "serve", "--local", "--port", port), nil, fakeLocalPort)
	writeFakeServeIdentity(t, local)
	if err := writeLocalStatus(local); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(root, "cache", "loom", "loginpath.json")
	writeFile(t, cache, "{}", 0600)
	// Neither a redirected state home nor a redirected bin directory after
	// the prompt should stop a process or remove a link.
	for dir, public := range map[string]string{state: filepath.Dir(m.state), filepath.Dir(layout.Link): filepath.Dir(m.layout.Link)} {
		out.Reset()
		in := &onRead{r: strings.NewReader("yes\n"), fn: func() {
			if err := os.Rename(dir, dir+".saved"); err != nil {
				t.Fatal(err)
			}
			m.symlink(public, dir)
		}}
		if err := uninstallCommand(nil, in, &out); err == nil || !strings.Contains(err.Error(), "在确认后已变化") ||
			processGone(other.PID, other.Start) || processGone(local.PID, local.Start) {
			t.Fatalf("uninstall followed changed %s: %v\n%s", dir, err, &out)
		}
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir+".saved", dir); err != nil {
			t.Fatal(err)
		}
	}
	out.Reset()
	if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if !processGone(local.PID, local.Start) || processGone(other.PID, other.Start) {
		t.Fatalf("expected only the local serve to stop:\n%s", &out)
	}
	if _, err := os.Stat(publicAlias); err != nil || !exists(otherPID) || !exists(pairing) || m.crontab() != tab {
		t.Errorf("changed the independent install:\n%s", &out)
	}
	for _, path := range []string{layout.Link, filepath.Join(root, "bin", "argo-cli"), layout.Base, filepath.Join(root, "state", "loom"), cache} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("local runtime path %s survived: %v", path, err)
		}
	}
}

// The real daemon: serve, its supervisor and ptyd with a live terminal are
// listed, stopped, and the private install is gone afterwards.
func TestE2EUninstallStopsLoomdAndRemovesItsState(t *testing.T) {
	e := newE2E(t)
	e.env = append(e.env, fakeAutostartTools(t, e.base, "")...)
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))
	project := filepath.Join(e.base, "home", "project")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	var ws struct{ ID string }
	if c := e.project("uninstall", []string{project}, &ws); c != 200 {
		t.Fatalf("project %d", c)
	}
	var tm struct{ ID string }
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": project, "command": []string{"/bin/sh"}}, &tm); c != 200 {
		t.Fatalf("terminal %d", c)
	}
	serve, ptydPID := e.servePID(), e.ptydPID()
	if serve <= 0 || ptydPID <= 0 {
		t.Fatalf("serve %d ptyd %d", serve, ptydPID)
	}

	run := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command(e.bin, append([]string{"uninstall"}, args...)...)
		cmd.Env = e.env
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("uninstall %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	out := run("", "--dry-run")
	for _, want := range []string{"argo serve（pid ", "看护进程（pid ", "ptyd（pid ", "结束 1 个仍在运行的终端"} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry run lacks %q:\n%s", want, out)
		}
	}
	if syscall.Kill(serve, 0) != nil || syscall.Kill(ptydPID, 0) != nil {
		t.Fatal("dry run stopped a process")
	}

	out = run("yes\n")
	if !strings.Contains(out, "已卸载 Argo") {
		t.Fatalf("uninstall:\n%s", out)
	}
	for _, pid := range []int{serve, ptydPID} {
		for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("pid %d still runs after uninstall:\n%s", pid, out)
			}
		}
	}
	for _, dir := range []string{filepath.Join(e.base, "state", "loom"), filepath.Join(e.base, "config", "loom")} {
		if _, err := os.Lstat(dir); err == nil {
			t.Fatalf("%s survived:\n%s", dir, out)
		}
	}
	if _, err := os.Stat(e.bin); err != nil {
		t.Fatalf("the binary outside Argo's directories was removed: %v", err)
	}
}

// FollowsLegacy upgrades keep ~/.local/bin/loomd pointing into the version store
// and point ~/.local/bin/argo at loomd (with argo-cli -> argo or -> loomd).
// Uninstall must remove all three instead of leaving dangling aliases behind.
func TestUninstallRemovesFollowsLegacyArgoAlias(t *testing.T) {
	testisolate.RequirePrivate(t)
	for _, cliTarget := range []string{"argo", "loomd"} {
		t.Run("argo-cli->"+cliTarget, func(t *testing.T) {
			m := newOldMachine(t, false)
			binDir := filepath.Dir(m.layout.Link)
			version := filepath.Join(m.home, ".local", "share", "loom", "bin", "0.1.0-abcdef12", "argo")
			m.write(version, "#!/bin/sh\n", 0700)
			m.symlink(version, m.layout.LegacyLink())
			m.symlink("loomd", m.layout.Link)
			cliAlias := filepath.Join(binDir, "argo-cli")
			m.symlink(cliTarget, cliAlias)

			var out bytes.Buffer
			if err := uninstallCommand([]string{"--dry-run"}, strings.NewReader(""), &out); err != nil {
				t.Fatalf("dry-run: %v\n%s", err, out.String())
			}
			listing := out.String()
			for _, want := range []string{"~/.local/bin/argo", "~/.local/bin/loomd", "~/.local/bin/argo-cli"} {
				if !strings.Contains(listing, want) {
					t.Fatalf("dry-run lacks %q:\n%s", want, listing)
				}
			}
			if strings.Contains(listing, "不在 Argo 的目录里") {
				t.Fatalf("owned FollowsLegacy alias was marked as foreign:\n%s", listing)
			}

			out.Reset()
			if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
				t.Fatalf("%v\n%s", err, out.String())
			}
			for _, p := range []string{m.layout.Link, m.layout.LegacyLink(), cliAlias, filepath.Join(m.home, ".local", "share", "loom")} {
				if _, err := os.Lstat(p); !os.IsNotExist(err) {
					t.Fatalf("%s survived uninstall (err=%v):\n%s", p, err, out.String())
				}
			}
		})
	}
}

// An argo -> loomd alias whose loomd is foreign must not be removed.
func TestUninstallKeepsArgoAliasToForeignLoomd(t *testing.T) {
	testisolate.RequirePrivate(t)
	for _, kind := range []string{"symlink", "regular"} {
		t.Run(kind, func(t *testing.T) {
			m := newOldMachine(t, false)
			binDir := filepath.Dir(m.layout.Link)
			foreign := filepath.Join(m.home, "src", "other", "loomd")
			m.write(foreign, "#!/bin/sh\n", 0700)
			if kind == "symlink" {
				m.symlink(foreign, m.layout.LegacyLink())
			} else {
				os.Remove(m.layout.LegacyLink())
				m.write(m.layout.LegacyLink(), "#!/bin/sh\necho mine\n", 0700)
			}
			m.symlink("loomd", m.layout.Link)
			cliAlias := filepath.Join(binDir, "argo-cli")
			m.symlink("argo", cliAlias)

			var out bytes.Buffer
			if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
				t.Fatalf("%v\n%s", err, out.String())
			}
			if kind == "symlink" {
				if got, err := os.Readlink(m.layout.LegacyLink()); err != nil || got != foreign {
					t.Fatalf("foreign loomd link changed: %q (%v)", got, err)
				}
			} else {
				if b, err := os.ReadFile(m.layout.LegacyLink()); err != nil || string(b) != "#!/bin/sh\necho mine\n" {
					t.Fatalf("foreign loomd file changed: %q (%v)", b, err)
				}
			}
			if got, err := os.Readlink(m.layout.Link); err != nil || got != "loomd" {
				t.Fatalf("argo alias to foreign loomd changed: %q (%v)", got, err)
			}
			if got, err := os.Readlink(cliAlias); err != nil || got != "argo" {
				t.Fatalf("argo-cli alias to foreign chain changed: %q (%v)", got, err)
			}
		})
	}
}

func buildFakeHerdrCoreBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	writeFile(t, src, `package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type req struct {
	ID     json.RawMessage `+"`json:\"id\"`"+`
	Method string          `+"`json:\"method\"`"+`
}

func main() {
	holderChild := flag.Bool("holder-child", false, "")
	sock := flag.String("socket", "", "")
	live := flag.Uint("live", 0, "")
	terminalsJSON := flag.String("terminals", "[]", "")
	stopDelay := flag.Duration("stop-delay", 0, "")
	withHolder := flag.Bool("with-holder", false, "")
	flag.Parse()

	if *holderChild {
		time.Sleep(24 * time.Hour)
		return
	}

	var holderCmd *exec.Cmd
	var holderPID int
	if *withHolder {
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		holderCmd = exec.Command(exe, "--holder-child")
		if err := holderCmd.Start(); err != nil {
			os.Exit(3)
		}
		holderPID = holderCmd.Process.Pid
	}

	_ = os.Remove(*sock)
	ln, err := net.Listen("unix", *sock)
	if err != nil {
		if holderCmd != nil {
			_ = holderCmd.Process.Kill()
			_ = holderCmd.Wait()
		}
		os.Exit(4)
	}

	var stopOnce sync.Once
	triggerStop := func() {
		stopOnce.Do(func() {
			go func() {
				_ = ln.Close()
				_ = os.Remove(*sock)
				if *stopDelay > 0 {
					time.Sleep(*stopDelay)
				}
				if holderCmd != nil {
					_ = syscall.Kill(holderCmd.Process.Pid, syscall.SIGKILL)
					_ = holderCmd.Wait()
				}
				os.Exit(0)
			}()
		})
	}

	for {
		conn, err := ln.Accept()
		if err != nil {
			time.Sleep(24 * time.Hour)
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			br := bufio.NewReader(c)
			for {
				line, err := br.ReadBytes('\n')
				if err != nil {
					return
				}
				var r req
				if json.Unmarshal(line, &r) != nil {
					return
				}
				id := string(r.ID)
				if id == "" {
					id = "1"
				}
				switch r.Method {
				case "hello":
					fmt.Fprintf(c, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"generation\":1,\"version\":\"0.1.22\",\"core\":{\"id\":\"c1\",\"name\":\"default\"},\"framed\":false,\"methods\":[\"hello\",\"server.status\",\"server.stop\",\"terminal.list\"],\"features\":[]}}\n", id)
				case "server.status":
					holders := "[]"
					if holderPID > 0 {
						holders = fmt.Sprintf("[{\"pid\":%d,\"instance\":\"h1\",\"current\":true,\"terminals\":%d}]", holderPID, *live)
					}
					fmt.Fprintf(c, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"core\":{\"id\":\"c1\",\"name\":\"default\"},\"version\":\"0.1.22\",\"pid\":%d,\"holders\":%s,\"live\":%d,\"finished\":0}}\n", id, os.Getpid(), holders, *live)
				case "terminal.list":
					fmt.Fprintf(c, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"terminals\":%s,\"hidden_finished\":0,\"machines\":[]}}\n", id, *terminalsJSON)
				case "server.stop":
					fmt.Fprintf(c, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"stopped\":true}}\n", id)
					triggerStop()
					return
				default:
					fmt.Fprintf(c, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"error\":{\"code\":-32601,\"message\":\"unknown\"}}\n", id)
				}
			}
		}(conn)
	}
}
`, 0600)
	bin := filepath.Join(dir, "herdr-core")
	if out, err := exec.Command(goTool(t), "build", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("build fake herdr-core: %v %s", err, out)
	}
	return bin
}

type fakeHC struct {
	sock        string
	pid         int
	start       string
	holderPID   int
	holderStart string
	done        chan error
}

func startFakeHerdrCore(t *testing.T, templateBin, destBin string, owned bool, extraArgs ...string) *fakeHC {
	t.Helper()
	raw, err := os.ReadFile(templateBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(destBin), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destBin, raw, 0700); err != nil {
		t.Fatal(err)
	}
	sockDir, err := os.MkdirTemp("/tmp", "hc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "hc.sock")

	args := append([]string{"--socket", sock}, extraArgs...)
	cmd := exec.Command(destBin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
	})

	ownedCopy := owned
	cl, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: sock, Owned: &ownedCopy, AutoStart: false})
	if err != nil {
		t.Fatal(err)
	}
	var st *herdrcore.StatusResult
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		st, err = cl.ServerStatus(ctx)
		cancel()
		if err == nil && st != nil && st.PID > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil || st == nil || st.PID == 0 {
		t.Fatalf("fake herdr-core did not become ready on %s: %v", sock, err)
	}
	fh := &fakeHC{
		sock:  sock,
		pid:   int(st.PID),
		start: procid.Start(int(st.PID)),
		done:  done,
	}
	if len(st.Holders) > 0 && st.Holders[0].PID > 0 {
		fh.holderPID = int(st.Holders[0].PID)
		fh.holderStart = procid.Start(fh.holderPID)
	}
	t.Setenv("ARGO_HC_DISABLED", "")
	if owned {
		t.Setenv("ARGO_HC_SOCKET", sock)
		t.Setenv("HC_SOCKET", "")
	} else {
		t.Setenv("ARGO_HC_SOCKET", "")
		t.Setenv("HC_SOCKET", sock)
	}
	return fh
}

func startFakePTYDServer(t *testing.T, stateHome string, daemonPID int, terms []ptyd.Info) string {
	t.Helper()
	dir := filepath.Join(stateHome, "loom")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, ptyd.SocketName)
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				for {
					kind, payload, err := ptyd.ReadFrame(c)
					if err != nil || kind != ptyd.FrameJSON {
						return
					}
					var req ptyd.Request
					if json.Unmarshal(payload, &req) != nil {
						return
					}
					switch req.Op {
					case "hello":
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Version: ptyd.Version, PID: daemonPID})
					case "list":
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Terminals: terms})
					default:
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: false, Error: "unsupported"})
					}
				}
			}(conn)
		}
	}()
	return sock
}

func TestUninstallWaitsForDataDirHerdrCoreStop(t *testing.T) {
	testisolate.RequirePrivate(t)
	templateBin := buildFakeHerdrCoreBinary(t)

	for _, tc := range []struct {
		name  string
		owned bool
	}{
		{"owned delayed exit with holder", true},
		{"shared idle delayed exit with holder", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, data := privateHome(t)
			hcBin := filepath.Join(data, "herdr-core", "herdr-core")
			fh := startFakeHerdrCore(t, templateBin, hcBin, tc.owned, "--live", "0", "--with-holder", "--stop-delay", "250ms")

			var out bytes.Buffer
			if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
				t.Fatalf("uninstall failed while waiting for herdr-core stop: %v\n%s", err, out.String())
			}
			if !strings.Contains(out.String(), "已卸载 Argo") {
				t.Fatalf("unexpected output:\n%s", out.String())
			}
			if !processGone(fh.pid, fh.start) {
				t.Fatalf("herdr-core pid %d still running after uninstall", fh.pid)
			}
			if fh.holderPID > 0 && !processGone(fh.holderPID, fh.holderStart) {
				t.Fatalf("herdr-core holder pid %d still running after uninstall", fh.holderPID)
			}
			if _, err := os.Lstat(data); !os.IsNotExist(err) {
				t.Fatalf("data dir %s survived uninstall: %v", data, err)
			}
		})
	}

	t.Run("owned already unlinked socket waits for priorProcs", func(t *testing.T) {
		_, data := privateHome(t)
		hcBin := filepath.Join(data, "herdr-core", "herdr-core")
		fh := startFakeHerdrCore(t, templateBin, hcBin, true, "--live", "0", "--with-holder", "--stop-delay", "250ms")

		plan, err := planUninstall()
		if err != nil {
			t.Fatal(err)
		}
		priorProcs, err := plan.checkRemoval(true)
		if err != nil {
			t.Fatalf("checkRemoval(true): %v", err)
		}
		if len(priorProcs) < 2 {
			t.Fatalf("expected server + holder in priorProcs, got %+v", priorProcs)
		}
		// Simulate ptyd's releaseOwnedSocket having already stopped herdr-core
		// and unlinked its socket while the daemon & holder are still exiting.
		ownedTrue := true
		cl, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: fh.sock, Owned: &ownedTrue, AutoStart: false})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := cl.ServerStop(ctx); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(time.Second); exists(fh.sock) && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		}

		stopOwnedOrIdleDataDirHerdrCore(plan.dirs, priorProcs)
		if _, err := plan.checkRemoval(false); err != nil {
			t.Fatalf("checkRemoval(false) after ErrNoSocket wait: %v", err)
		}
		if !processGone(fh.pid, fh.start) || !processGone(fh.holderPID, fh.holderStart) {
			t.Fatal("expected both server and holder to have exited")
		}
	})
}

func TestUninstallRefusesBusySharedDataDirHerdrCoreBeforeStop(t *testing.T) {
	testisolate.RequirePrivate(t)
	hcTemplate := buildFakeHerdrCoreBinary(t)
	fakeServeBin := fakeLoomdBinary(t)

	t.Run("no argo terminals refuses before stopping serve", func(t *testing.T) {
		_, data := privateHome(t)
		serveCmd := startFakeLoomd(t, fakeServeBin, "serve", "--port", strconv.Itoa(fakeLocalPort))
		serve := fakeLocalStatus(serveCmd, nil, fakeLocalPort)
		writeFakeServeIdentity(t, serve)

		hcBin := filepath.Join(data, "herdr-core", "herdr-core")
		fh := startFakeHerdrCore(t, hcTemplate, hcBin, false,
			"--live", "1",
			"--with-holder",
			"--terminals", `[{"address":"t9","state":"live","labels":{}}]`,
		)

		var out bytes.Buffer
		err := uninstallCommand(nil, strings.NewReader("yes\n"), &out)
		if err == nil || !strings.Contains(err.Error(), "没有停止任何进程") {
			t.Fatalf("expected pre-stop refusal, got err=%v\n%s", err, out.String())
		}
		if processGone(serve.PID, serve.Start) {
			t.Fatal("serve was stopped although shared data-dir herdr-core had non-Argo live terminals")
		}
		if processGone(fh.pid, fh.start) {
			t.Fatal("busy shared herdr-core was stopped")
		}
		if _, statErr := os.Stat(data); statErr != nil {
			t.Fatalf("data dir was removed despite refusal: %v", statErr)
		}
	})

	for _, tc := range []struct {
		name          string
		live          string
		terminalsJSON string
		wantAccept    bool
	}{
		{
			name:          "all live terminals belong to this ptyd",
			live:          "1",
			terminalsJSON: `[{"address":"t1","state":"live","labels":{"argo.owned":"1"}}]`,
			wantAccept:    true,
		},
		{
			name:          "live argo.owned terminal belongs to another instance",
			live:          "1",
			terminalsJSON: `[{"address":"t9","state":"live","labels":{"argo.owned":"1"}}]`,
			wantAccept:    false,
		},
		{
			name:          "extra non-argo live terminal alongside ptyd terminal",
			live:          "2",
			terminalsJSON: `[{"address":"t1","state":"live","labels":{"argo.owned":"1"}},{"address":"t9","state":"live","labels":{}}]`,
			wantAccept:    false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, data := privateHome(t)
			stateHome, err := os.MkdirTemp("/tmp", "ag-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(stateHome) })
			t.Setenv("XDG_STATE_HOME", stateHome)

			serveCmd := startFakeLoomd(t, fakeServeBin, "serve", "--port", strconv.Itoa(fakeLocalPort))
			serve := fakeLocalStatus(serveCmd, nil, fakeLocalPort)
			writeFakeServeIdentity(t, serve)

			ptydCmd := exec.Command(fakeServeBin, "ptyd")
			ptydCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := ptydCmd.Start(); err != nil {
				t.Fatal(err)
			}
			ptydDone := make(chan error, 1)
			go func() { ptydDone <- ptydCmd.Wait() }()
			t.Cleanup(func() {
				_ = syscall.Kill(-ptydCmd.Process.Pid, syscall.SIGKILL)
				<-ptydDone
			})

			startFakePTYDServer(t, stateHome, ptydCmd.Process.Pid, []ptyd.Info{
				{ID: "term-1", Title: "shell", Alive: true, External: false, HCAddr: "t1"},
			})

			hcBin := filepath.Join(data, "herdr-core", "herdr-core")
			fh := startFakeHerdrCore(t, hcTemplate, hcBin, false,
				"--live", tc.live,
				"--with-holder",
				"--terminals", tc.terminalsJSON,
			)

			plan, err := planUninstall()
			if err != nil {
				t.Fatal(err)
			}
			hcProcs, err := plan.checkRemoval(true)
			if tc.wantAccept {
				if err != nil {
					t.Fatalf("expected checkRemoval(true) to accept, got: %v", err)
				}
				if len(hcProcs) < 2 {
					t.Fatalf("expected server+holder procs captured, got %+v", hcProcs)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "没有停止任何进程") {
				t.Fatalf("expected pre-stop refusal, got procs=%+v err=%v", hcProcs, err)
			}
			if processGone(serve.PID, serve.Start) || processGone(fh.pid, fh.start) {
				t.Fatal("processes should remain untouched on pre-stop refusal")
			}
		})
	}
}

func TestUninstallSymlinkedHomeLinksAndSocketAliases(t *testing.T) {
	testisolate.RequirePrivate(t)

	setupEnv := func(t *testing.T, base, home string) {
		t.Helper()
		t.Setenv("HOME", home)
		for _, k := range []string{"XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
			t.Setenv(k, "")
		}
		for _, kv := range fakeAutostartTools(t, base, "") {
			k, v, _ := strings.Cut(kv, "=")
			t.Setenv(k, v)
		}
	}
	write := func(t *testing.T, path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	mkAlias := func(t *testing.T, target string) string {
		t.Helper()
		alias := filepath.Join(os.TempDir(), "loom-"+strconv.Itoa(os.Getuid())+"-test-"+strconv.FormatInt(time.Now().UnixNano(), 36)+"-"+filepath.Base(t.TempDir()))
		if err := os.Symlink(target, alias); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(alias) })
		return alias
	}

	t.Run("symlinked-home-canonical-targets", func(t *testing.T) {
		base := t.TempDir()
		realHome := filepath.Join(base, "real", "home")
		linkHome := filepath.Join(base, "link", "home")
		if err := os.MkdirAll(realHome, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(linkHome), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realHome, linkHome); err != nil {
			t.Fatal(err)
		}
		canonHome := paths.Canonical(realHome)
		setupEnv(t, base, linkHome)

		version := filepath.Join(canonHome, ".local", "share", "loom", "bin", "0.1.0-abcdef12", "argo")
		write(t, version, "#!/bin/sh\n")
		stateReal := filepath.Join(canonHome, ".local", "state", "loom")
		write(t, filepath.Join(stateReal, "loomd.log"), "ok\n")
		binDir := filepath.Join(linkHome, ".local", "bin")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		argoLink := filepath.Join(binDir, "argo")
		cliLink := filepath.Join(binDir, "argo-cli")
		if err := os.Symlink(version, argoLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("argo", cliLink); err != nil {
			t.Fatal(err)
		}
		sockAlias := mkAlias(t, stateReal)

		var out bytes.Buffer
		if err := uninstallCommand([]string{"--dry-run"}, strings.NewReader(""), &out); err != nil {
			t.Fatalf("dry-run: %v\n%s", err, out.String())
		}
		listing := out.String()
		for _, want := range []string{"~/.local/bin/argo", "~/.local/bin/argo-cli", sockAlias} {
			if !strings.Contains(listing, want) {
				t.Fatalf("dry-run lacks %q:\n%s", want, listing)
			}
		}
		if strings.Contains(listing, "不在 Argo 的目录里") {
			t.Fatalf("canonical install link classified as foreign:\n%s", listing)
		}

		out.Reset()
		if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
			t.Fatalf("uninstall: %v\n%s", err, out.String())
		}
		for _, p := range []string{argoLink, cliLink, sockAlias, filepath.Join(linkHome, ".local", "share", "loom"), filepath.Join(linkHome, ".local", "state", "loom")} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Fatalf("%s survived uninstall (err=%v):\n%s", p, err, out.String())
			}
		}
	})

	t.Run("symlinked-home-follows-legacy", func(t *testing.T) {
		base := t.TempDir()
		realHome := filepath.Join(base, "real", "home")
		linkHome := filepath.Join(base, "link", "home")
		if err := os.MkdirAll(realHome, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(linkHome), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realHome, linkHome); err != nil {
			t.Fatal(err)
		}
		canonHome := paths.Canonical(realHome)
		setupEnv(t, base, linkHome)

		version := filepath.Join(canonHome, ".local", "share", "loom", "bin", "0.1.0-abcdef12", "argo")
		write(t, version, "#!/bin/sh\n")
		binDir := filepath.Join(linkHome, ".local", "bin")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		loomdLink := filepath.Join(binDir, "loomd")
		argoLink := filepath.Join(binDir, "argo")
		cliLink := filepath.Join(binDir, "argo-cli")
		if err := os.Symlink(version, loomdLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("loomd", argoLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("argo", cliLink); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
			t.Fatalf("uninstall: %v\n%s", err, out.String())
		}
		for _, p := range []string{loomdLink, argoLink, cliLink} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Fatalf("%s survived uninstall (err=%v):\n%s", p, err, out.String())
			}
		}
	})

	t.Run("reverse-canonical-home-cleans-symlinked-targets", func(t *testing.T) {
		base := t.TempDir()
		realHome := filepath.Join(base, "real", "home")
		linkHome := filepath.Join(base, "link", "home")
		if err := os.MkdirAll(realHome, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(linkHome), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realHome, linkHome); err != nil {
			t.Fatal(err)
		}
		canonHome := paths.Canonical(realHome)
		setupEnv(t, base, canonHome)

		version := filepath.Join(linkHome, ".local", "share", "loom", "bin", "0.1.0-abcdef12", "argo")
		write(t, version, "#!/bin/sh\n")
		stateLink := filepath.Join(linkHome, ".local", "state", "loom")
		write(t, filepath.Join(stateLink, "loomd.log"), "ok\n")
		binDir := filepath.Join(canonHome, ".local", "bin")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		argoLink := filepath.Join(binDir, "argo")
		cliLink := filepath.Join(binDir, "argo-cli")
		if err := os.Symlink(version, argoLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("argo", cliLink); err != nil {
			t.Fatal(err)
		}
		sockAlias := mkAlias(t, stateLink)

		var out bytes.Buffer
		if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
			t.Fatalf("uninstall: %v\n%s", err, out.String())
		}
		for _, p := range []string{argoLink, cliLink, sockAlias} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Fatalf("%s survived uninstall (err=%v):\n%s", p, err, out.String())
			}
		}
	})

	t.Run("long-path-ptyd-socket-via-real-state-alias", func(t *testing.T) {
		base := t.TempDir()
		longSeg := strings.Repeat("s", 70)
		realHome := filepath.Join(base, "real", longSeg, "home")
		linkHome := filepath.Join(base, "link", longSeg, "home")
		if err := os.MkdirAll(realHome, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(linkHome), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realHome, linkHome); err != nil {
			t.Fatal(err)
		}
		canonHome := paths.Canonical(realHome)
		setupEnv(t, base, linkHome)

		realState := filepath.Join(canonHome, ".local", "state", "loom")
		rawRealSock := filepath.Join(realState, ptyd.SocketName)
		if len(rawRealSock) <= paths.SocketPathLimit() {
			t.Fatalf("test fixture socket path too short (%d <= %d): %s", len(rawRealSock), paths.SocketPathLimit(), rawRealSock)
		}
		resolvedSock, err := paths.EnsureSocketPath(rawRealSock)
		if err != nil {
			t.Fatalf("EnsureSocketPath(%s): %v", rawRealSock, err)
		}
		aliasDir := filepath.Dir(resolvedSock)
		t.Cleanup(func() { _ = os.Remove(aliasDir) })

		ln, err := net.Listen("unix", resolvedSock)
		if err != nil {
			t.Fatalf("listen %s: %v", resolvedSock, err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					for {
						kind, payload, err := ptyd.ReadFrame(c)
						if err != nil || kind != ptyd.FrameJSON {
							return
						}
						var req ptyd.Request
						if json.Unmarshal(payload, &req) != nil {
							return
						}
						switch req.Op {
						case "hello":
							_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Version: ptyd.Version, PID: os.Getpid()})
						case "list":
							_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, Terminals: []ptyd.Info{{ID: "t1", Title: "shell", Alive: true}}})
						default:
							_ = ptyd.WriteJSON(c, ptyd.Response{OK: false, Error: "unsupported"})
						}
					}
				}(conn)
			}
		}()

		plan, err := planUninstall()
		if err != nil {
			t.Fatalf("planUninstall with long-path symlinked state: %v", err)
		}
		if plan.ptydPID != os.Getpid() || plan.ptydSocket != resolvedSock {
			t.Fatalf("ptyd resolution: pid=%d socket=%q, want pid=%d socket=%q", plan.ptydPID, plan.ptydSocket, os.Getpid(), resolvedSock)
		}
		if len(plan.terminals) != 1 || plan.terminals[0] != "shell" {
			t.Fatalf("terminals = %v, want [shell]", plan.terminals)
		}
		foundAlias := false
		for _, a := range plan.aliases {
			if a == aliasDir {
				foundAlias = true
				break
			}
		}
		if !foundAlias {
			t.Fatalf("aliases = %v, want %q included", plan.aliases, aliasDir)
		}
	})

	t.Run("preserves-links-and-aliases-into-leaf-symlinked-root-target", func(t *testing.T) {
		base := t.TempDir()
		realHome := filepath.Join(base, "real", "home")
		linkHome := filepath.Join(base, "link", "home")
		if err := os.MkdirAll(realHome, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(linkHome), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realHome, linkHome); err != nil {
			t.Fatal(err)
		}
		extData := filepath.Join(base, "external", "loom")
		extConfig := filepath.Join(base, "external", "custom-config")
		setupEnv(t, base, linkHome)

		version := filepath.Join(extData, "bin", "0.1.0-abcdef12", "argo")
		write(t, version, "#!/bin/sh\n")
		write(t, filepath.Join(extConfig, "config.json"), "{}\n")

		dataLeaf := filepath.Join(linkHome, ".local", "share", "loom")
		configLeaf := filepath.Join(linkHome, ".config", "loom")
		if err := os.MkdirAll(filepath.Dir(dataLeaf), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(configLeaf), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extData, dataLeaf); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extConfig, configLeaf); err != nil {
			t.Fatal(err)
		}

		binDir := filepath.Join(linkHome, ".local", "bin")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		argoLink := filepath.Join(binDir, "argo")
		cliLink := filepath.Join(binDir, "argo-cli")
		if err := os.Symlink(version, argoLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("argo", cliLink); err != nil {
			t.Fatal(err)
		}
		sockAliasData := mkAlias(t, extData)
		sockAliasConfig := mkAlias(t, extConfig)

		var out bytes.Buffer
		if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
			t.Fatalf("uninstall: %v\n%s", err, out.String())
		}
		for _, removed := range []string{dataLeaf, configLeaf} {
			if _, err := os.Lstat(removed); !os.IsNotExist(err) {
				t.Fatalf("leaf symlink %s survived uninstall (err=%v)", removed, err)
			}
		}
		for _, preserved := range []string{extData, extConfig, version, argoLink, cliLink, sockAliasData, sockAliasConfig} {
			if _, err := os.Lstat(preserved); err != nil {
				t.Fatalf("target/link %s should be preserved, got err=%v\n%s", preserved, err, out.String())
			}
		}
		// Direct check: a leaf-symlinked state entry (d.real == "") never matches
		// an alias pointing into its target.
		if got := socketAliases([]ownedDir{{path: filepath.Join(linkHome, ".local", "state", "loom"), link: extData}}); len(got) != 0 {
			t.Fatalf("socketAliases matched leaf-symlinked root target: %v", got)
		}
	})
}
