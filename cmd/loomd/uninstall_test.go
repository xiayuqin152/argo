package main

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/install"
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
