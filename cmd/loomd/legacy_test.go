package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/install"
	"loom/internal/testisolate"
)

// The machine as Argo 1.0.9 left it, in a private HOME: version store with a
// loomd-named binary, the loomd link, loomd.service and the "# loom-autostart"
// crontab line, with fake systemctl/crontab/loginctl first on PATH.
type oldMachine struct {
	base, home, state string
	layout            install.Layout
	version           string // <store>/<version>-<sha8>
	unit              string // loomd.service
	argoUnit          string // argo.service
	calls             string // fake systemctl/crontab call log
	tab               string // fake crontab file
}

func newOldMachine(t *testing.T, systemd bool) *oldMachine {
	t.Helper()
	m := &oldMachine{base: t.TempDir()}
	m.home = filepath.Join(m.base, "home")
	t.Setenv("HOME", m.home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(m.home, ".local", "share"))
	// short: ptyd's socket lives in it, and a unix socket path stops at 108 bytes
	stateHome, err := os.MkdirTemp("", "ag")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(stateHome) })
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(m.home, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(m.home, ".cache"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(m.base, "run"))
	bin := filepath.Join(m.base, "tools")
	m.calls, m.tab = filepath.Join(m.base, "calls"), filepath.Join(m.base, "crontab")
	tool := func(name, script string) {
		if err := os.MkdirAll(bin, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if systemd {
		tool("systemctl", fmt.Sprintf("echo systemctl \"$@\" >> %s\n", m.calls))
	}
	linger := "no" // without lingering systemd would not start Argo after a reboot: crontab it is
	if systemd {
		linger = "yes"
	}
	tool("loginctl", "echo "+linger+"\n")
	tool("crontab", fmt.Sprintf(`echo crontab "$@" >> %[1]s
if [ "$1" = "-l" ]; then
  if [ -f %[2]s ]; then cat %[2]s; else echo "no crontab for user" >&2; exit 1; fi
elif [ "$1" = "-" ]; then cat > %[2]s
fi
`, m.calls, m.tab))
	t.Setenv("PATH", testisolate.Path(bin))

	if m.layout, err = install.DefaultLayout(); err != nil {
		t.Fatal(err)
	}
	m.state = filepath.Join(stateHome, "loom")
	body := []byte("#!/bin/sh\nexit 0\n")
	sum := sha256.Sum256(body)
	dir, err := install.DirName("1.0.9", hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	m.version = filepath.Join(m.layout.Base, dir)
	m.write(filepath.Join(m.version, "loomd"), string(body), 0755)
	m.symlink(filepath.Join(m.version, "loomd"), m.layout.LegacyLink())
	m.unit = filepath.Join(m.home, ".config", "systemd", "user", legacyUnitName)
	m.argoUnit = filepath.Join(m.home, ".config", "systemd", "user", unitName)
	return m
}

func (m *oldMachine) write(path, body string, mode os.FileMode) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		panic(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		panic(err)
	}
}

func (m *oldMachine) symlink(target, link string) {
	if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
		panic(err)
	}
	os.Remove(link)
	if err := os.Symlink(target, link); err != nil {
		panic(err)
	}
}

// oldSystemdUnit is the literal 12-line systemd user unit Argo 1.0.9 wrote.
func oldSystemdUnit(exe string) string {
	return "[Unit]\nDescription=Loom daemon (loomd serve)\nAfter=network-online.target\n\n[Service]\nType=oneshot\nRemainAfterExit=yes\nKillMode=process\nExecStart=" + exe + " serve --daemon\n\n[Install]\nWantedBy=default.target\n"
}

// oldAutostart is loomd.service (systemd) or the crontab line, as 1.0.9 wrote them.
func (m *oldMachine) oldAutostart(systemd bool) {
	if systemd {
		m.write(m.unit, oldSystemdUnit(m.layout.LegacyLink()), 0644)
		return
	}
	m.write(m.tab, "0 3 * * * backup.sh\n@reboot "+m.layout.LegacyLink()+" serve --daemon >/dev/null 2>&1 "+legacyCronMarker+"\n", 0600)
}

// installNew is the argo install that an upgrade makes.
func (m *oldMachine) installNew(t *testing.T) string {
	t.Helper()
	src := filepath.Join(m.base, "new", "argo")
	m.write(src, "#!/bin/sh\nexit 1\n", 0755)
	dir, err := m.layout.Install(src, "2.0.0")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func (m *oldMachine) systemctlCalls() string {
	b, _ := os.ReadFile(m.calls)
	return string(b)
}

func (m *oldMachine) crontab() string {
	b, _ := os.ReadFile(m.tab)
	return string(b)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// livePTYD listens on ptyd-v1.sock in the state directory and lists the
// commands of its terminals, like a running ptyd does.
func (m *oldMachine) livePTYD(t *testing.T, commands ...[]string) {
	t.Helper()
	if err := os.MkdirAll(m.state, 0700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(m.state, "ptyd-v1.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	m.listTerminals(t, commands...)
}

func (m *oldMachine) listTerminals(t *testing.T, commands ...[]string) {
	t.Helper()
	type terminal struct {
		ID      string   `json:"id"`
		Command []string `json:"command"`
	}
	list := struct {
		Terminals []terminal `json:"terminals"`
	}{}
	for i, c := range commands {
		list.Terminals = append(list.Terminals, terminal{ID: fmt.Sprintf("t%d", i), Command: c})
	}
	b, _ := json.Marshal(list)
	if err := os.WriteFile(filepath.Join(m.state, "ptyd-v1-terminals.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCanonicalLinkMapsTheOldSupervisorsLinkToArgo(t *testing.T) {
	for in, want := range map[string]string{
		"/home/u/.local/bin/loomd": "/home/u/.local/bin/argo",
		"/home/u/.local/bin/argo":  "/home/u/.local/bin/argo",
		"/opt/x/Argo":              "/opt/x/Argo",
		"":                         "",
	} {
		if got := canonicalLink(in); got != want {
			t.Errorf("canonicalLink(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCommandUsesPathFindsTheLinkInArgsAndInTheClaudeHooksFile(t *testing.T) {
	link := "/home/u/.local/bin/loomd"
	plugin := t.TempDir()
	os.MkdirAll(filepath.Join(plugin, "hooks"), 0755)
	os.WriteFile(filepath.Join(plugin, "hooks", "hooks.json"), []byte(`{"hooks":{"Stop":[{"command":"'`+link+`' hook"}]}}`), 0644)
	other := t.TempDir()
	os.MkdirAll(filepath.Join(other, "hooks"), 0755)
	os.WriteFile(filepath.Join(other, "hooks", "hooks.json"), []byte(`{"hooks":{"Stop":[{"command":"'/home/u/.local/bin/argo' hook"}]}}`), 0644)
	for name, c := range map[string]struct {
		argv []string
		want bool
	}{
		"in an argument":          {[]string{"/bin/sh", "-c", "exec " + link + " statusline"}, true},
		"the argv[0]":             {[]string{link, "agent"}, true},
		"in the plugin's hooks":   {[]string{"claude", "--plugin-dir", plugin}, true},
		"plugin without the link": {[]string{"claude", "--plugin-dir", other}, false},
		"plugin dir is missing":   {[]string{"claude", "--plugin-dir", filepath.Join(other, "gone")}, false},
		"plugin-dir is last":      {[]string{"claude", "--plugin-dir"}, false},
		"unrelated":               {[]string{"/bin/bash", "-l"}, false},
		"the new link only":       {[]string{"/home/u/.local/bin/argo", "hook"}, false},
	} {
		if got := commandUsesPath(c.argv, link); got != c.want {
			t.Errorf("%s: commandUsesPath(%v) = %v, want %v", name, c.argv, got, c.want)
		}
	}
}

func TestLegacyLinkInUseReadsTheLiveTerminalsOfPtyd(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	link := m.layout.LegacyLink()
	if legacyLinkInUse(link) {
		t.Fatal("no ptyd runs: nothing uses the link")
	}
	m.livePTYD(t, []string{"/bin/bash"}, []string{"claude", "--settings", `{"statusLine":"` + link + ` statusline"}`})
	if !legacyLinkInUse(link) {
		t.Fatal("a live terminal that was started with the link was not seen")
	}
	m.listTerminals(t, []string{"/bin/bash"})
	if legacyLinkInUse(link) {
		t.Fatal("the terminal that used it ended")
	}
	if err := os.WriteFile(filepath.Join(m.state, "ptyd-v1-terminals.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if !legacyLinkInUse(link) {
		t.Fatal("an unreadable list must count as in use: nothing is removed on a guess")
	}
}

// `argo install` of an upgrade: the link and the loomd.service of 1.0.9 are
// replaced, and nothing of the old names is left.
func TestFinishInstallRemovesTheOldLinkAndMovesSystemdAutostart(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	m.oldAutostart(true)
	m.installNew(t)
	var out bytes.Buffer
	finishInstall(m.layout, &out)
	if exists(m.layout.LegacyLink()) {
		t.Fatalf("loomd link survived:\n%s", out.String())
	}
	if exists(m.unit) {
		t.Fatalf("loomd.service survived:\n%s", out.String())
	}
	unit, err := os.ReadFile(m.argoUnit)
	if err != nil || !strings.Contains(string(unit), "ExecStart="+m.layout.Link+" serve --daemon") {
		t.Fatalf("argo.service: %v\n%s", err, unit)
	}
	calls := m.systemctlCalls()
	enable := strings.Index(calls, "systemctl --user enable argo.service")
	disable := strings.Index(calls, "systemctl --user disable loomd.service")
	if enable < 0 || disable < enable || strings.Contains(calls, "systemctl --user stop ") {
		t.Fatalf("want new autostart before retiring the old one, without stopping it:\n%s", calls)
	}
	if !strings.Contains(out.String(), "已移除旧的 "+m.layout.LegacyLink()) {
		t.Fatalf("output: %s", out.String())
	}
}

func TestFinishInstallMovesCrontabAutostartAndKeepsTheOtherLines(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, systemd := range []bool{false, true} {
		t.Run(fmt.Sprintf("systemd-%t", systemd), func(t *testing.T) {
			m := newOldMachine(t, systemd)
			const before = "0 3 * * * backup.sh\n\nEXAMPLE=first\n"
			const after = "EXAMPLE=second\n@reboot other.sh\n"
			m.write(m.tab, before+"@reboot "+m.layout.LegacyLink()+" serve --daemon >/dev/null 2>&1 "+legacyCronMarker+"\n"+after, 0600)
			m.installNew(t)
			var out bytes.Buffer
			finishInstall(m.layout, &out)
			want := before + "@reboot " + m.layout.Link + " serve --daemon >/dev/null 2>&1 " + cronMarker + "\n" + after
			if m.crontab() != want || exists(m.layout.LegacyLink()) {
				t.Fatalf("crontab:\n%s\n%s", m.crontab(), out.String())
			}
			if err := autostartEnable(&out); err != nil {
				t.Fatal(err)
			}
			if m.crontab() != want || exists(m.argoUnit) || strings.Count(m.systemctlCalls(), "crontab -\n") != 1 {
				t.Fatalf("enable changed the migrated job:\n%s\n%s", m.crontab(), m.systemctlCalls())
			}
		})
	}
}

// install, the periodic sweep and setup's subsequent autostart enable must
// all leave a custom launch usable, including the link it actually calls.
func TestLegacyAutostartPreservesCustomLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name    string
		systemd bool
		edit    func(*oldMachine)
	}{
		{"arguments", true, func(m *oldMachine) {
			m.write(m.unit, strings.Replace(oldSystemdUnit(m.layout.LegacyLink()), " serve --daemon\n", " serve --daemon --local --port 7430 --token-file /private/fixture\n", 1), 0600)
		}},
		{"default bin alias", true, func(m *oldMachine) {
			m.write(m.unit, "[Service]\nExecStart="+m.layout.LegacyLink()+" serve --daemon --port 7430\n", 0600)
			alias := filepath.Join(m.base, "bin-alias")
			m.symlink(filepath.Dir(m.layout.Link), alias)
			m.layout.Link = filepath.Join(alias, "argo")
		}},
		{"environment", true, func(m *oldMachine) {
			m.write(m.unit, strings.Replace(oldSystemdUnit(m.layout.LegacyLink()), "[Service]\n", "[Service]\nEnvironment=EXAMPLE=private-value\n", 1), 0600)
		}},
		{"truncated unit", true, func(m *oldMachine) {
			m.write(m.unit, "[Unit]\nDescription=Loom daemon\n[Service]\nExecStart="+m.layout.LegacyLink()+" serve --daemon\n", 0600)
		}},
		{"drop-in", true, func(m *oldMachine) {
			m.write(filepath.Join(m.unit+".d", "override.conf"), "[Service]\nEnvironmentFile=/private/fixture\n", 0600)
		}},
		{"unknown unit", true, func(m *oldMachine) {
			m.write(m.unit, "[Service]\nExecStart=/opt/other/loomd serve --daemon\n", 0600)
		}},
		{"symlink", true, func(m *oldMachine) {
			target := filepath.Join(m.base, "custom.service")
			m.write(target, oldSystemdUnit(m.layout.LegacyLink()), 0600)
			m.symlink(target, m.unit)
		}},
		{"custom target", true, func(m *oldMachine) {
			m.write(m.argoUnit, "[Service]\nExecStart=/opt/custom/argo serve --port 7430\n", 0600)
		}},
		{"renamed unit still uses old link", false, func(m *oldMachine) {
			m.write(m.tab, "", 0600)
			m.write(m.argoUnit, "[Service]\nExecStart="+m.layout.LegacyLink()+" serve --port 7430\n", 0600)
		}},
		{"cron", false, func(m *oldMachine) {
			m.write(m.tab, "@reboot EXAMPLE=private-value "+m.layout.LegacyLink()+" serve --daemon --port 7430 --token-file /private/fixture >/dev/null 2>&1 "+legacyCronMarker+"\n", 0600)
		}},
		{"mixed", true, func(m *oldMachine) {
			m.write(m.tab, "@reboot /opt/custom/start "+legacyCronMarker+" # custom\n", 0600)
		}},
		{"unmarked", false, func(m *oldMachine) {
			m.write(m.tab, "@reboot "+m.layout.LegacyLink()+" serve --port 7430\n", 0600)
		}},
		{"home variable", false, func(m *oldMachine) {
			m.write(m.tab, "@reboot \"$HOME/.local/bin/loomd\" serve --port 7430\n", 0600)
		}},
		{"braced home target", true, func(m *oldMachine) {
			m.write(m.tab, "@reboot \"${HOME}/.local/bin/argo\" serve --port 7430\n", 0600)
		}},
		{"unmarked target cron", true, func(m *oldMachine) {
			m.write(m.tab, "@reboot "+m.layout.Link+" serve --port 7430\n", 0600)
		}},
		{"quoted target cron", true, func(m *oldMachine) {
			m.write(m.tab, "@reboot \""+m.layout.Link+"\"\tserve --port 7430\n", 0600)
		}},
		{"custom target cron", false, func(m *oldMachine) {
			m.write(m.tab, m.crontab()+"@reboot /opt/custom/start "+cronMarker+"\n", 0600)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newOldMachine(t, tc.systemd)
			m.oldAutostart(tc.systemd)
			tc.edit(m)
			m.installNew(t)
			before := make(map[string][]byte)
			for _, path := range []string{m.unit, m.argoUnit, filepath.Join(m.unit+".d", "override.conf"), m.tab} {
				data, err := os.ReadFile(path)
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				before[path] = data
			}
			var out bytes.Buffer
			if finishInstall(m.layout, &out) {
				t.Fatal("sweep should not retry a manual migration")
			}
			err := autostartEnable(&out)
			if err == nil {
				t.Fatal("enable would replace a custom launch")
			}
			for _, msg := range []string{out.String(), err.Error()} {
				if !strings.Contains(msg, "保留") || !strings.Contains(msg, "手动") ||
					strings.Contains(msg, "/private/fixture") || strings.Contains(msg, "private-value") || strings.Contains(msg, "已启用") {
					t.Fatalf("want a manual migration notice without configuration values: %q", msg)
				}
			}
			for path, want := range before {
				got, err := os.ReadFile(path)
				if !bytes.Equal(got, want) || (want == nil) != os.IsNotExist(err) {
					t.Errorf("changed %s", path)
				}
			}
			if got, err := os.Readlink(m.layout.LegacyLink()); err != nil || got != filepath.Join(m.version, "loomd") {
				t.Fatalf("old launch lost its original executable: %q (%v)", got, err)
			}
			if calls := strings.ReplaceAll(m.systemctlCalls(), "crontab -l\n", ""); calls != "" {
				t.Fatalf("unexpected service operations: %s", calls)
			}
		})
	}
}

func TestLegacyAutostartKeepsLauncherOnFailure(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, fail string
		existing   bool
	}{
		{"missing link", "", false},
		{"not executable", "", false},
		{"directory", "", false},
		{"no systemd", "", false},
		{"unreadable cron", "crontab -l", false},
		{"enable", "systemctl --user enable argo.service", false},
		{"disable", "systemctl --user disable loomd.service", false},
		{"disable with existing unit", "systemctl --user disable loomd.service", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newOldMachine(t, tc.name != "no systemd")
			m.oldAutostart(true)
			switch tc.name {
			case "missing link":
			case "not executable":
				m.write(m.layout.Link, "not executable", 0600)
			case "directory":
				if err := os.Mkdir(m.layout.Link, 0700); err != nil {
					t.Fatal(err)
				}
			default:
				m.installNew(t)
			}
			if tc.existing {
				m.write(m.argoUnit, autostartUnit(m.layout.Link), 0644)
			}
			if tool, _, ok := strings.Cut(tc.fail, " "); ok {
				m.write(filepath.Join(m.base, "tools", tool), fmt.Sprintf(`#!/bin/sh
echo "%[1]s $*" >> "%[2]s"
[ "%[1]s $*" != "%[3]s" ]
`, tool, m.calls, tc.fail), 0755)
			}
			var out bytes.Buffer
			finishInstall(m.layout, &out)
			if !exists(m.unit) || !exists(m.layout.LegacyLink()) || exists(m.argoUnit) != tc.existing || exists(m.tab) ||
				!strings.Contains(out.String(), "没有迁移") || strings.Contains(out.String(), "已移除") {
				t.Fatalf("old launch lost or failure misreported: %s", out.String())
			}
			calls := m.systemctlCalls()
			if !strings.Contains(calls, tc.fail) || strings.Contains(calls, "stop ") ||
				strings.Contains(calls, "disable argo.service") != (tc.name == "enable" || tc.name == "disable") {
				t.Fatalf("unexpected cleanup: %s", calls)
			}
		})
	}
}

func TestAutostartRollbackReportsBothFailures(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	m.oldAutostart(true)
	m.installNew(t)
	tool := filepath.Join(m.base, "tools", "systemctl")
	m.write(tool, `#!/bin/sh
case "$*" in
  "--user disable loomd.service") exit 23;;
  "--user disable argo.service") exit 27;;
esac
`, 0755)
	var out bytes.Buffer
	finishInstall(m.layout, &out)
	if !exists(m.unit) || !exists(m.argoUnit) || !exists(m.layout.LegacyLink()) ||
		!strings.Contains(out.String(), "exit status 23") || !strings.Contains(out.String(), "exit status 27") {
		t.Fatalf("lost launch file or failure: %s", out.String())
	}
	m.write(tool, "#!/bin/sh\nexit 0\n", 0755)
	finishInstall(m.layout, &out)
	if exists(m.unit) || !exists(m.argoUnit) || exists(m.layout.LegacyLink()) {
		t.Fatalf("retry did not finish: %s", out.String())
	}
}

// A machine without autostart is not given one by an upgrade.
func TestFinishInstallDoesNotInventAutostart(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	m.installNew(t)
	var out bytes.Buffer
	finishInstall(m.layout, &out)
	if exists(m.argoUnit) || exists(m.tab) || strings.Contains(m.systemctlCalls(), "enable") {
		t.Fatalf("autostart appeared: %s\n%s", m.systemctlCalls(), out.String())
	}
}

// The Mac app's private runtime has its own link and no autostart: it never
// touches the machine's.
func TestFinishInstallLeavesTheAutostartOfAnotherLinkAlone(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	m.oldAutostart(true)
	private := install.Layout{Base: m.layout.Base, Link: filepath.Join(m.base, "private", "bin", "argo")}
	var out bytes.Buffer
	finishInstall(private, &out)
	if !exists(m.unit) || exists(m.argoUnit) {
		t.Fatalf("a private install moved the machine's autostart:\n%s", out.String())
	}
	if !exists(m.layout.LegacyLink()) {
		t.Fatalf("a private install removed the machine's loomd link:\n%s", out.String())
	}
}

func TestPrivateInstallThroughParent(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	m.oldAutostart(true)
	public := m.installNew(t)
	t.Chdir(filepath.Dir(m.layout.Link))
	if err := os.MkdirAll("private/child", 0700); err != nil {
		t.Fatal(err)
	}
	m.symlink("private/child", "step")
	if err := installCommand([]string{"--link", "step/../argo"}, new(bytes.Buffer)); err != nil {
		t.Fatal(err)
	}
	if !exists(m.unit) || exists(m.argoUnit) || m.systemctlCalls() != "" {
		t.Errorf("private install migrated public autostart: %s", m.systemctlCalls())
	}
	if !sameFile("argo", filepath.Join(public, "argo")) || !sameFile("loomd", filepath.Join(m.version, "loomd")) {
		t.Error("private install changed public links")
	}
	if !sameFile("private/argo-cli", "private/argo") {
		t.Error("missing private CLI")
	}
}

func TestFailedAdoptionKeepsOnlyLauncher(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, false)
	// A conflicting image prevents adoption. No autostart entry needs migrating.
	m.write(filepath.Join(m.version, "argo"), "#!/bin/sh\nexit 1\n", 0755)
	settleLinks(filepath.Join(m.version, "loomd"), m.layout.Link)
	if exists(m.layout.Link) {
		t.Fatal("adopted a conflicting image")
	}
	var out bytes.Buffer
	finishInstall(m.layout, &out)
	if err := exec.Command(m.layout.LegacyLink()).Run(); err != nil {
		t.Fatalf("lost only launcher after failed adoption: %v, %s", err, out.String())
	}
	m.installNew(t)
	if finishInstall(m.layout, &out) || exists(m.layout.LegacyLink()) {
		t.Fatalf("legacy launcher survived a successful install: %s", out.String())
	}
}

func TestFinishInstallLeavesAForeignLoomdAlone(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	m.installNew(t)
	os.Remove(m.layout.LegacyLink())
	m.write(m.layout.LegacyLink(), "#!/bin/sh\necho mine\n", 0755)
	var out bytes.Buffer
	finishInstall(m.layout, &out)
	if b, _ := os.ReadFile(m.layout.LegacyLink()); string(b) != "#!/bin/sh\necho mine\n" {
		t.Fatalf("the user's loomd was changed: %q", b)
	}
	if !strings.Contains(out.String(), "不是 Argo 安装的链接，已保留") {
		t.Fatalf("no notice:\n%s", out.String())
	}
}

// A live Agent has the old link in its hooks. It keeps resolving, to the new
// binary, and the sweep takes it away once that terminal is gone.
func TestFinishInstallKeepsTheLinkOfALiveAgentUntilTheSweepFindsItGone(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	m.oldAutostart(true)
	newVersion := m.installNew(t)
	m.livePTYD(t, []string{"claude", "--settings", `{"hooks":"` + m.layout.LegacyLink() + ` hook"}`})
	var out bytes.Buffer
	finishInstall(m.layout, &out)
	if got, err := os.Readlink(m.layout.LegacyLink()); err != nil || got != filepath.Join(newVersion, "argo") {
		t.Fatalf("kept link -> %q (%v), want the new binary", got, err)
	}
	if !strings.Contains(out.String(), "暂时保留") {
		t.Fatalf("no notice:\n%s", out.String())
	}
	if exists(m.unit) || !exists(m.argoUnit) {
		t.Fatal("autostart is moved whatever happens to the link")
	}

	oldEvery := legacySweepEvery
	legacySweepEvery = 20 * time.Millisecond
	t.Cleanup(func() { legacySweepEvery = oldEvery })
	stop := make(chan struct{})
	defer close(stop)
	done := make(chan struct{})
	go func() { sweepLegacy(stop); close(done) }()
	time.Sleep(150 * time.Millisecond)
	if !exists(m.layout.LegacyLink()) {
		t.Fatal("the sweep removed a link that a live Agent still calls through")
	}
	m.listTerminals(t) // the Agent ended
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep did not end after the Agent did")
	}
	if exists(m.layout.LegacyLink()) {
		t.Fatal("the link survived the sweep")
	}
}

func TestLegacySupervised(t *testing.T) {
	for link, want := range map[string]bool{
		"":                              false, // serve without a supervisor
		"/home/u/.local/bin/loomd":      true,  // the supervisor of 1.0.9
		"/home/u/.local/bin/argo":       false, // a new supervisor
		"/tmp/private-runtime/bin/argo": false,
	} {
		if got := legacySupervised(link); got != want {
			t.Errorf("legacySupervised(%q) = %v, want %v", link, got, want)
		}
	}
}

// resolves is where a link leads once every symlink on the way is followed.
func resolves(t *testing.T, path string) string {
	t.Helper()
	got, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return got
}

// rollBack is what the supervisor of 1.0.9 does when a pushed version fails
// (internal/supervise rollback): it points the loomd link back at the previous
// binary, and nothing else.
func (m *oldMachine) rollBack(t *testing.T, prev string) {
	t.Helper()
	m.symlink(prev, m.layout.LegacyLink())
}

// A serve the Mac pushed under a supervisor of 1.0.9: the loomd link stays the
// link that upgrades switch, and argo and argo-cli are aliases of it, so the
// supervisor's rollback of that one link takes the other two along. The
// rollback may go to a 1.0.9 binary that has no idea what argo is.
func TestUnderTheOldSupervisorArgoNamesFollowTheLoomdLinkIntoARollback(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	m.oldAutostart(true)
	prev := filepath.Join(m.version, "loomd")
	link := m.layout.LegacyLink()

	l, err := serveLayout(link)
	if err != nil {
		t.Fatal(err)
	}
	if l.Link != link {
		t.Fatalf("an upgrade must switch the link the supervisor rolls back: %q", l.Link)
	}
	src := filepath.Join(m.base, "new", "argo")
	m.write(src, "#!/bin/sh\nexit 1\n", 0755)
	dir, err := l.Install(src, "2.0.0")
	if err != nil {
		t.Fatal(err)
	}
	failed := filepath.Join(dir, "argo")
	if got, _ := os.Readlink(link); got != failed {
		t.Fatalf("loomd link -> %q, want the pushed binary %q", got, failed)
	}
	// The pushed binary starts from the loomd link's target and settles in.
	settleLinks(failed, link)
	bin := filepath.Dir(m.layout.Link)
	for _, name := range []string{"argo", "argo-cli"} {
		if got, err := os.Readlink(filepath.Join(bin, name)); err != nil || got != "loomd" {
			t.Fatalf("%s -> %q (%v), want an alias of loomd", name, got, err)
		}
		if got := resolves(t, filepath.Join(bin, name)); got != resolves(t, failed) {
			t.Fatalf("%s runs %s, want the new binary", name, got)
		}
	}
	if !exists(m.unit) || exists(m.argoUnit) || m.systemctlCalls() != "" {
		t.Fatalf("autostart must stay with the old supervisor: %q", m.systemctlCalls())
	}

	m.rollBack(t, prev)
	for _, name := range []string{"argo", "argo-cli", "loomd"} {
		if got := resolves(t, filepath.Join(bin, name)); got != resolves(t, prev) {
			t.Fatalf("after the rollback %s runs %s, want the previous binary %s", name, got, prev)
		}
	}
}

// The same holds for a later upgrade by a serve that is already argo.
func TestAnUpgradeUnderTheOldSupervisorSwitchesTheLoomdLinkOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	link := m.layout.LegacyLink()
	l, _ := serveLayout(link)
	install := func(version, body string) string {
		src := filepath.Join(m.base, "new-"+version, "argo")
		m.write(src, body, 0755)
		dir, err := l.Install(src, version)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, "argo")
	}
	v1 := install("2.0.0", "#!/bin/sh\nexit 1\n")
	settleLinks(v1, link)
	v2 := install("2.0.1", "#!/bin/sh\nexit 2\n")
	bin := filepath.Dir(m.layout.Link)
	if info, err := os.Lstat(m.layout.Link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("argo: %v", err)
	}
	if got, _ := os.Readlink(m.layout.Link); got != "loomd" {
		t.Fatalf("an upgrade turned the argo alias into a link of its own (-> %q): the supervisor's rollback would leave it on the failed version", got)
	}
	if got := resolves(t, filepath.Join(bin, "argo")); got != resolves(t, v2) {
		t.Fatalf("argo runs %s, want %s", got, v2)
	}
	m.rollBack(t, v1)
	for _, name := range []string{"argo", "argo-cli"} {
		if got := resolves(t, filepath.Join(bin, name)); got != resolves(t, v1) {
			t.Fatalf("after the rollback %s runs %s, want %s", name, got, v1)
		}
	}
}

// Under a new supervisor nothing rolls back to the old name any more: the
// alias becomes a link of its own and the sweep can take loomd away.
func TestUnderANewSupervisorArgoBecomesALinkOfItsOwn(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	link := m.layout.LegacyLink()
	l, _ := serveLayout(link)
	src := filepath.Join(m.base, "new", "argo")
	m.write(src, "#!/bin/sh\nexit 1\n", 0755)
	dir, err := l.Install(src, "2.0.0")
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "argo")
	settleLinks(exe, link)
	if got, _ := os.Readlink(m.layout.Link); got != "loomd" {
		t.Fatalf("setup: argo -> %q", got)
	}

	settleLinks(exe, m.layout.Link) // the daemon restarted: a new supervisor passes the argo link
	if got, err := os.Readlink(m.layout.Link); err != nil || got != exe {
		t.Fatalf("argo -> %q (%v), want %q", got, err, exe)
	}
	if got, err := os.Readlink(filepath.Join(filepath.Dir(m.layout.Link), "argo-cli")); err != nil || got != "argo" {
		t.Fatalf("argo-cli -> %q (%v)", got, err)
	}
	if got, _ := os.Readlink(link); got != exe {
		t.Fatalf("settleLinks takes nothing away, loomd -> %q", got)
	}
}

// A machine whose old supervisor is gone and that has a loomd-named binary
// only (a pushed one after the old supervisor was stopped by hand) gets argo.
func TestUnderANewSupervisorALoomdNamedBinaryGetsTheArgoLink(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	exe := filepath.Join(m.version, "loomd")
	settleLinks(exe, m.layout.Link)
	if got, err := os.Readlink(m.layout.Link); err != nil || got != filepath.Join(m.version, "argo") {
		t.Fatalf("argo -> %q (%v)", got, err)
	}
	if got, _ := os.Readlink(m.layout.LegacyLink()); got != exe {
		t.Fatalf("loomd -> %q", got)
	}
}

// An argo link that names a version is an install, not an alias: a serve
// that starts from another version does not take it over.
func TestSettleLinksNeverMovesAnInstalledArgoLink(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	installed := m.installNew(t)
	before, _ := os.Readlink(m.layout.Link)
	settleLinks(filepath.Join(m.version, "loomd"), m.layout.Link)
	if got, _ := os.Readlink(m.layout.Link); got != before || got != filepath.Join(installed, "argo") {
		t.Fatalf("argo -> %q, was %q", got, before)
	}
}

func TestSettleLinksIgnoresEveryStartOutsideTheStore(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	for _, link := range []string{m.layout.LegacyLink(), m.layout.Link, ""} {
		settleLinks(filepath.Join(m.base, "dev", "loomd"), link)
		settleLinks("/proc/self/exe", link)
	}
	if exists(m.layout.Link) || exists(filepath.Join(filepath.Dir(m.layout.Link), "argo-cli")) {
		t.Fatal("an argo name appeared for a start that is not from the store")
	}
}

// The sweep never takes loomd away while argo is still its alias.
func TestFinishInstallKeepsTheLoomdLinkWhileArgoIsItsAlias(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, spelling := range []string{"loomd", "./loomd", "absolute", "parent alias"} {
		t.Run(spelling, func(t *testing.T) {
			m := newOldMachine(t, true)
			link := m.layout.LegacyLink()
			target := spelling
			switch spelling {
			case "absolute":
				target = link
			case "parent alias":
				dir := filepath.Join(m.home, "short")
				m.symlink(filepath.Dir(link), dir)
				target = filepath.Join(dir, "loomd")
			}
			m.symlink(target, m.layout.Link)
			var out bytes.Buffer
			finishInstall(m.layout, &out)
			if !exists(link) || !exists(m.layout.Link) || !strings.Contains(out.String(), "别名") {
				t.Fatalf("legacy alias lost or unexplained: %s", out.String())
			}
			settleLinks(filepath.Join(m.version, "loomd"), m.layout.Link)
			if got, err := os.Readlink(m.layout.Link); err != nil || got != filepath.Join(m.version, "argo") {
				t.Fatalf("legacy alias not adopted: %q (%v)", got, err)
			}
		})
	}
}

// 1.0.9 → this version in one go on a machine with live terminals: the
// terminals' ptyd is never reached, and the new names are all in place.
func TestSweepLegacyEndsByItselfWhenNothingIsLeft(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	m.oldAutostart(true)
	m.installNew(t)
	oldEvery := legacySweepEvery
	legacySweepEvery = 20 * time.Millisecond
	t.Cleanup(func() { legacySweepEvery = oldEvery })
	stop := make(chan struct{})
	defer close(stop)
	done := make(chan struct{})
	go func() { sweepLegacy(stop); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep never finished")
	}
	if exists(m.layout.LegacyLink()) || exists(m.unit) || !exists(m.argoUnit) {
		t.Fatalf("link %v loomd.service %v argo.service %v", exists(m.layout.LegacyLink()), exists(m.unit), exists(m.argoUnit))
	}
}

func TestAutostartEnableReplacesTheOldUnitAndCrontabLine(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	m.oldAutostart(true)
	m.write(m.tab, "0 3 * * * backup.sh\n@reboot "+m.layout.LegacyLink()+" serve --daemon >/dev/null 2>&1 "+legacyCronMarker+"\n", 0600)
	m.installNew(t)
	if err := autostartCommand([]string{"enable"}); err != nil {
		t.Fatal(err)
	}
	if exists(m.unit) || !exists(m.argoUnit) {
		t.Fatalf("loomd.service %v argo.service %v", exists(m.unit), exists(m.argoUnit))
	}
	if tab := m.crontab(); tab != "0 3 * * * backup.sh\n" {
		t.Fatalf("crontab keeps the old line or lost another: %q", tab)
	}
	if calls := m.systemctlCalls(); !strings.Contains(calls, "enable argo.service") || !strings.Contains(calls, "disable loomd.service") {
		t.Fatalf("calls:\n%s", calls)
	}
}

func TestAutostartDisableRemovesBothNames(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	m.oldAutostart(true)
	m.write(m.argoUnit, "[Unit]\n", 0644)
	const other = "0 3 * * * backup.sh\n\n# another job\n\n"
	m.write(m.tab, "@reboot x "+legacyCronMarker+"\n@reboot y "+cronMarker+"\n"+other, 0600)
	if err := autostartCommand([]string{"disable"}); err != nil {
		t.Fatal(err)
	}
	if exists(m.unit) || exists(m.argoUnit) {
		t.Fatal("a unit survived disable")
	}
	if calls := m.systemctlCalls(); !strings.Contains(calls, "stop argo.service") || !strings.Contains(calls, "stop loomd.service") {
		t.Fatalf("explicit disable did not stop both units:\n%s", calls)
	}
	if tab := m.crontab(); tab != other {
		t.Fatalf("crontab after disable: %q", tab)
	}
}

// uninstall of a machine that was never upgraded: the 1.0.9 names go too.
func TestUninstallRemovesTheNamesOfArgo109(t *testing.T) {
	testisolate.RequirePrivate(t)
	m := newOldMachine(t, true)
	m.oldAutostart(true)
	m.write(m.tab, "0 3 * * * backup.sh\n@reboot "+m.layout.LegacyLink()+" serve --daemon >/dev/null 2>&1 "+legacyCronMarker+"\n", 0600)
	m.symlink("loomd", filepath.Join(filepath.Dir(m.layout.Link), "argo-cli"))
	var out bytes.Buffer
	if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, p := range []string{m.layout.LegacyLink(), m.unit, filepath.Join(filepath.Dir(m.layout.Link), "argo-cli"), filepath.Join(m.home, ".local", "share", "loom")} {
		if exists(p) {
			t.Fatalf("%s survived:\n%s", p, out.String())
		}
	}
	if tab := m.crontab(); tab != "0 3 * * * backup.sh\n" {
		t.Fatalf("crontab: %q", tab)
	}
	if !strings.Contains(m.systemctlCalls(), "disable loomd.service") {
		t.Fatalf("calls:\n%s", m.systemctlCalls())
	}
}

// Callers read the install's stdout ("ok <dir>"); what finishInstall says
// about the old names, including the autostart it moves, goes to stderr.
func TestInstallCommandMovesTheOldNamesAndKeepsStdoutToTheOkLine(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, true)
	m.oldAutostart(true)
	var out bytes.Buffer
	if err := installCommand(nil, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.HasPrefix(got, "ok "+m.layout.Base+"/") || strings.Count(got, "\n") != 1 {
		t.Fatalf("stdout must be the single ok line, got %q", got)
	}
	if exists(m.layout.LegacyLink()) || exists(m.unit) || !exists(m.argoUnit) {
		t.Fatalf("loomd link %v loomd.service %v argo.service %v", exists(m.layout.LegacyLink()), exists(m.unit), exists(m.argoUnit))
	}
	if got, err := os.Readlink(m.layout.Link); err != nil || !strings.HasSuffix(got, "/argo") {
		t.Fatalf("argo link -> %q (%v)", got, err)
	}
}
