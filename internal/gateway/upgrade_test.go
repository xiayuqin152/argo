package gateway

import (
	"bufio"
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

	"loom/internal/preflight"
)

func fakeLoomd(version string, ptyd int) []byte {
	return fakeLoomdBuild(version, ptyd, -1)
}

// fakeLoomdBuild returns a shell script that prints `version --json`. A
// negative build omits the field, like a loomd built before build numbers.
func fakeLoomdBuild(version string, ptyd, build int) []byte {
	return fakeLoomdCommit(version, "c0ffee", ptyd, build)
}

func fakeLoomdCommit(version, commit string, ptyd, build int) []byte {
	obj := map[string]any{"version": version, "commit": commit, "ptyd": ptyd}
	if build >= 0 {
		obj["build"] = build
	}
	b, _ := json.Marshal(obj)
	return []byte("#!/bin/sh\necho '" + string(b) + "'\n")
}

func TestUpgradeInstallsVersionDirectorySwitchesLinkAndRestarts(t *testing.T) {
	base := t.TempDir()
	for key, p := range map[string]string{"HOME": base, "XDG_DATA_HOME": filepath.Join(base, ".local/share"), "XDG_STATE_HOME": filepath.Join(base, ".local/state"), "XDG_CONFIG_HOME": filepath.Join(base, ".config")} {
		t.Setenv(key, p)
	}
	root := filepath.Join(base, ".local/share/loom/bin")
	link := filepath.Join(base, ".local/bin/argo")
	restarted := make(chan string, 2)
	e := newEnv(t, func(o *Options) {
		o.InstallRoot, o.Link = root, link
		o.Restart = func(exe, _ string) { restarted <- exe }
	})
	// A make-install style plain file is kept as the previous version.
	os.MkdirAll(filepath.Dir(link), 0755)
	old := []byte("old Argo")
	os.WriteFile(link, old, 0755)
	oldSum := sha256.Sum256(old)

	c := e.pair()
	send := func(body []byte, sum string, size int, force bool) map[string]any {
		t.Helper()
		conn, err := c.dial()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		h := map[string]any{"v": 1, "device": c.device, "token": c.token, "op": "upgrade", "sha256": sum, "size": size, "force": force}
		b, _ := json.Marshal(h)
		conn.Write(append(b, '\n'))
		conn.Write(body)
		conn.CloseWrite()
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			t.Fatalf("upgrade reply: %v", err)
		}
		var reply map[string]any
		json.Unmarshal(line, &reply)
		return reply
	}
	sumOf := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

	bin := fakeLoomd("2.0.0", 1)
	if r := send(bin, sumOf([]byte("other")), len(bin), false); r["ok"] == true {
		t.Fatalf("wrong sha256 accepted: %v", r)
	}
	if r := send(bin[:10], sumOf(bin), len(bin), false); r["ok"] == true {
		t.Fatalf("short upload accepted: %v", r)
	}
	if r := send(bin, "zz", len(bin), false); r["code"] != CodeBadRequest {
		t.Fatalf("bad sha: %v", r)
	}
	if r := send(nil, sumOf(bin), MaxUpgrade+1, false); r["code"] != CodeBadRequest {
		t.Fatalf("oversize: %v", r)
	}
	notExe := []byte("not a program")
	if r := send(notExe, sumOf(notExe), len(notExe), false); r["ok"] == true {
		t.Fatalf("non-loomd accepted: %v", r)
	}
	other := fakeLoomd("3.0.0", 2)
	if r := send(other, sumOf(other), len(other), false); r["code"] != CodePTYD {
		t.Fatalf("ptyd change without force: %v", r)
	}
	select {
	case exe := <-restarted:
		t.Fatalf("restarted after a refused upgrade: %s", exe)
	default:
	}
	if fi, err := os.Lstat(link); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("link changed by a refused upgrade: %v %v", fi, err)
	}

	r := send(bin, sumOf(bin), len(bin), false)
	if r["ok"] != true || r["version"] != "2.0.0" {
		t.Fatalf("upgrade: %v", r)
	}
	want := filepath.Join(root, "2.0.0-"+sumOf(bin)[:8], "argo")
	if got := <-restarted; got != want {
		t.Fatalf("restart with %s, want %s", got, want)
	}
	if target, err := os.Readlink(link); err != nil || target != want {
		t.Fatalf("link → %s %v", target, err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "previous-"+hex.EncodeToString(oldSum[:])[:8], "argo")); err != nil || string(b) != string(old) {
		t.Fatalf("previous binary not kept: %q %v", b, err)
	}
	info, _ := os.Stat(want)
	if info.Mode().Perm() != 0755 {
		t.Fatalf("mode %v", info.Mode())
	}

	// Once an upgrade succeeded this serve is about to exec: no second one.
	if r := send(bin, sumOf(bin), len(bin), false); r["code"] != CodeBusy {
		t.Fatalf("upgrade during restart: %v", r)
	}

	// The next serve's upgrade keeps 2.0.0 for rollback and only moves the link.
	e = newEnv(t, func(o *Options) {
		o.InstallRoot, o.Link = root, link
		o.Restart = func(exe, _ string) { restarted <- exe }
	})
	c = e.pair()
	bin3 := fakeLoomd("2.1.0", 1)
	if r := send(bin3, sumOf(bin3), len(bin3), false); r["ok"] != true {
		t.Fatalf("second upgrade: %v", r)
	}
	<-restarted
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("previous version removed: %v", err)
	}
	if target, _ := os.Readlink(link); target != filepath.Join(root, "2.1.0-"+sumOf(bin3)[:8], "argo") {
		t.Fatalf("link → %s", target)
	}
	if entries, _ := filepath.Glob(filepath.Join(root, ".upload-*")); len(entries) != 0 {
		t.Fatalf("temp uploads left: %v", entries)
	}
	if entries, _ := filepath.Glob(link + ".new-*"); len(entries) != 0 {
		t.Fatalf("temp links left: %v", entries)
	}
	// A third gateway/serve uses the same installation lock and prunes the
	// first version, while keeping the second as its rollback target.
	e = newEnv(t, func(o *Options) {
		o.InstallRoot, o.Link = root, link
		o.Restart = func(exe, _ string) { restarted <- exe }
	})
	c = e.pair()
	bin4 := fakeLoomd("2.2.0", 1)
	if r := send(bin4, sumOf(bin4), len(bin4), false); r["ok"] != true {
		t.Fatalf("third upgrade: %v", r)
	}
	<-restarted
	if _, err := os.Stat(filepath.Join(root, ".install.lock")); err != nil {
		t.Fatalf("shared install lock: %v", err)
	}
	if _, err := os.Stat(want); !os.IsNotExist(err) {
		t.Fatalf("obsolete first version survived: %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, entry := range entries {
		if entry.IsDir() {
			kept = append(kept, entry.Name())
		}
	}
	if len(kept) != 2 {
		t.Fatalf("want current and previous only, got %v", kept)
	}
	if _, err := os.Stat(filepath.Join(root, "2.1.0-"+sumOf(bin3)[:8], "argo")); err != nil {
		t.Fatalf("rollback version pruned: %v", err)
	}
}

// replyProbe records what Upgrading reports at the moment a reply is handed
// to the wire: nothing the client does after reading it can be earlier.
type replyProbe struct {
	net.Conn
	g           *Gateway
	upgradingAt []bool
}

func (c *replyProbe) Write(p []byte) (int, error) {
	c.upgradingAt = append(c.upgradingAt, c.g.Upgrading())
	return c.Conn.Write(p)
}

// A client retries the moment it reads a refusal, so by then the upgrade it
// lost must no longer hold the claim (otherwise the retry is answered busy
// by the very upload that was just refused). A success keeps the claim: this
// serve is about to exec the new binary and takes no second upgrade.
func TestUpgradeAnswersOnlyAfterTheClaimIsSettled(t *testing.T) {
	base := t.TempDir()
	for key, p := range map[string]string{"HOME": base, "XDG_DATA_HOME": filepath.Join(base, ".local/share"), "XDG_STATE_HOME": filepath.Join(base, ".local/state"), "XDG_CONFIG_HOME": filepath.Join(base, ".config")} {
		t.Setenv(key, p)
	}
	root := filepath.Join(base, ".local/share/loom/bin")
	link := filepath.Join(base, ".local/bin/argo")
	file := filepath.Join(base, "a-file")
	os.WriteFile(file, nil, 0644)
	good := fakeLoomd("2.0.0", 1)
	for _, tc := range []struct {
		name     string
		body     []byte
		opt      func(*Options)
		code     string // "" = accepted
		retained bool
	}{
		{name: "local update pending", body: good, code: CodeBusy, retained: true},
		{name: "not a loomd", body: []byte("not a program"), code: CodeBadRequest},
		{name: "ptyd cannot attach", body: fakeLoomd("3.0.0", 2), code: CodePTYD},
		{name: "terminals would be stranded", body: good, code: CodePTYD, opt: func(o *Options) {
			o.Preflight = func(t preflight.Target, confirm string) error {
				return preflight.Report{Stranded: []preflight.Terminal{{ID: "t1", Title: "vim", CWD: "/a", PTYD: 1}}, Confirm: "c0de"}.Err(t, confirm)
			}
		}},
		{name: "state unreadable", body: good, code: CodeState, opt: func(o *Options) {
			o.Preflight = func(preflight.Target, string) error { return &preflight.Error{Code: "state", Msg: "读不了"} }
		}},
		{name: "install root unusable", body: good, code: CodeFailed, opt: func(o *Options) { o.InstallRoot = filepath.Join(file, "bin") }},
		{name: "installed", body: good, retained: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &Gateway{o: Options{InstallRoot: root, Link: link, PTYD: 1,
				Restart: func(string, string) {}, Logf: t.Logf}}
			if tc.opt != nil {
				tc.opt(&g.o)
			}
			if tc.code == CodeBusy && !g.BeginUpgrade() {
				t.Fatal("local update could not claim the gateway")
			}
			sum := sha256.Sum256(tc.body)
			srv, cli := net.Pipe()
			defer cli.Close()
			probe := &replyProbe{Conn: srv, g: g}
			s := &stream{Conn: probe, r: bufio.NewReader(srv), g: g, device: "d"}
			done := make(chan struct{})
			go func() {
				g.handleUpgrade(s, header{Op: "upgrade", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(tc.body))})
				close(done)
			}()
			cli.SetDeadline(time.Now().Add(10 * time.Second))
			go cli.Write(tc.body) // a refusal before the body is read never takes it
			line, err := bufio.NewReader(cli).ReadBytes('\n')
			if err != nil {
				t.Fatalf("upgrade reply: %v", err)
			}
			<-done
			var reply map[string]any
			json.Unmarshal(line, &reply)
			if tc.code == "" && reply["ok"] != true || tc.code != "" && reply["code"] != tc.code {
				t.Fatalf("reply %v, want code %q", reply, tc.code)
			}
			if len(probe.upgradingAt) != 1 || probe.upgradingAt[0] != tc.retained {
				t.Fatalf("Upgrading() when the reply was written = %v, want [%v]", probe.upgradingAt, tc.retained)
			}
			if tc.code != "" {
				if _, err := os.Lstat(link); !os.IsNotExist(err) {
					t.Fatalf("refusal switched link: %v", err)
				}
			}
			if g.Upgrading() != tc.retained {
				t.Fatalf("Upgrading() after the handler = %v, want %v", g.Upgrading(), tc.retained)
			}
		})
	}
}

func TestUpgradeRefusesLowerBuildUnlessAllowed(t *testing.T) {
	// A Mac running the old app carries the old loomd: build 0 here, or a
	// smaller build from another build sequence. It must not silently replace
	// the newer daemon; equal and greater builds keep the existing behaviour.
	// IN-05: the same numbered build from another commit (two Macs built
	// from different branches at the same depth) is refused unless the Mac
	// confirmed replacing exactly the running commit; a confirmation for a
	// commit that has since been replaced (another Mac pushed in between) is
	// refused too. The same commit is a plain reinstall.
	cases := []struct {
		name           string
		newBuild       int // -1: field absent, an old binary
		commit         string
		allowDowngrade bool
		replaceCommit  string // the running commit the user confirmed replacing
		ok             bool
		refusal        string
	}{
		{"lower refused", 49, "c0ffee", false, "", false, "拒绝降级"},
		{"lower allowed", 49, "c0ffee", true, "", true, ""},
		{"build zero refused", 0, "c0ffee", false, "", false, "拒绝降级"},
		{"equal build same commit allowed", 50, "abc", false, "", true, ""},
		{"equal build other commit refused", 50, "c0ffee", false, "", false, "拒绝替换"},
		{"equal build other commit refused with only allowDowngrade", 50, "c0ffee", true, "", false, "拒绝替换"},
		{"equal build other commit allowed", 50, "c0ffee", false, "abc", true, ""},
		{"confirmation for a commit replaced since is refused", 50, "c0ffee", false, "0ld0ne", false, "拒绝替换"},
		{"greater allowed", 51, "c0ffee", false, "", true, ""},
		{"old binary refused", -1, "c0ffee", false, "", false, "拒绝降级"},
		{"old binary allowed", -1, "c0ffee", true, "", true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			for key, p := range map[string]string{"HOME": base, "XDG_DATA_HOME": filepath.Join(base, ".local/share"), "XDG_STATE_HOME": filepath.Join(base, ".local/state"), "XDG_CONFIG_HOME": filepath.Join(base, ".config")} {
				t.Setenv(key, p)
			}
			root := filepath.Join(base, ".local/share/loom/bin")
			link := filepath.Join(base, ".local/bin/argo")
			restarted := make(chan string, 1)
			e := newEnv(t, func(o *Options) {
				o.Build = 50
				o.InstallRoot, o.Link = root, link
				o.Restart = func(exe, _ string) { restarted <- exe }
			})
			c2 := e.pair()
			conn, err := c2.dial()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			bin := fakeLoomdCommit("2.0.0", c.commit, 1, c.newBuild)
			sum := sha256.Sum256(bin)
			h := map[string]any{"v": 1, "device": c2.device, "token": c2.token, "op": "upgrade",
				"sha256": hex.EncodeToString(sum[:]), "size": len(bin), "allowDowngrade": c.allowDowngrade,
				// The earlier boolean form is sent too: it must not count.
				"replaceCommit": c.replaceCommit, "allowReplace": c.replaceCommit != ""}
			line, _ := json.Marshal(h)
			conn.SetDeadline(time.Now().Add(10 * time.Second))
			conn.Write(append(line, '\n'))
			conn.Write(bin)
			conn.CloseWrite()
			replyLine, err := bufio.NewReader(conn).ReadBytes('\n')
			if err != nil {
				t.Fatalf("upgrade reply: %v", err)
			}
			var reply map[string]any
			json.Unmarshal(replyLine, &reply)
			if reply["ok"] == true != c.ok {
				t.Fatalf("reply = %s", replyLine)
			}
			if !c.ok {
				if reply["code"] != CodeFailed {
					t.Fatalf("code = %v, want %s: %s", reply["code"], CodeFailed, replyLine)
				}
				if msg, _ := reply["error"].(string); !strings.Contains(msg, c.refusal) ||
					!strings.Contains(msg, "build 50") || !strings.Contains(msg, fmt.Sprintf("build %d", max(c.newBuild, 0))) {
					t.Fatalf("rejection text = %q", msg)
				}
				if msg, _ := reply["error"].(string); c.refusal == "拒绝替换" && !strings.Contains(msg, "abc → c0ffee") {
					t.Fatalf("replace refusal does not name both commits: %q", msg)
				}
				select {
				case exe := <-restarted:
					t.Fatalf("restarted after a refused downgrade: %s", exe)
				default:
				}
				if _, err := os.Lstat(link); !os.IsNotExist(err) {
					t.Fatalf("link created by a refused downgrade: %v", err)
				}
				return
			}
			select {
			case <-restarted:
			case <-time.After(5 * time.Second):
				t.Fatal("accepted upgrade did not restart")
			}
			if got, _ := reply["build"].(float64); int(got) != max(c.newBuild, 0) {
				t.Fatalf("reply build = %v, want %d", reply["build"], max(c.newBuild, 0))
			}
		})
	}
}

func TestUpgradeUnavailableWithoutInstallPaths(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	if o, _ := c.open(map[string]any{"op": "upgrade", "sha256": hex.EncodeToString(make([]byte, 32)), "size": 1}); o == nil || o.reply["code"] != CodeUnavailable {
		t.Fatalf("upgrade without install paths: %v", o)
	}
}

// IN-06: a sha the supervisor rolled back is named in the hello and refused
// from the header alone, before any byte of the upload is read; other
// binaries are still installed.
func TestUpgradeRefusesRolledBackSHA(t *testing.T) {
	base := t.TempDir()
	for key, p := range map[string]string{"HOME": base, "XDG_DATA_HOME": filepath.Join(base, ".local/share"), "XDG_STATE_HOME": filepath.Join(base, ".local/state"), "XDG_CONFIG_HOME": filepath.Join(base, ".config")} {
		t.Setenv(key, p)
	}
	bad := fakeLoomd("2.0.0", 1)
	badSum := sha256.Sum256(bad)
	badHex := hex.EncodeToString(badSum[:])
	restarted := make(chan string, 1)
	e := newEnv(t, func(o *Options) {
		o.InstallRoot, o.Link = filepath.Join(base, ".local/share/loom/bin"), filepath.Join(base, ".local/bin/argo")
		o.Restart = func(exe, confirm string) { restarted <- exe }
		o.RolledBack = func() []RolledBack {
			return []RolledBack{{SHA256: badHex, Reason: "没有在时限内通过健康检查"}}
		}
	})
	c := e.pair()
	ctl := c.mustOpen(map[string]any{"op": "control"})
	hello := readMsg(t, ctl)
	if fmt.Sprint(hello["rolledBack"]) != fmt.Sprintf("[map[reason:没有在时限内通过健康检查 sha256:%s]]", badHex) {
		t.Fatalf("hello rolledBack: %v", hello["rolledBack"])
	}
	ctl.conn.Close()

	// No body at all: the refusal must come from the header.
	o, err := c.open(map[string]any{"op": "upgrade", "sha256": badHex, "size": len(bad)})
	if err != nil || o == nil {
		t.Fatalf("upgrade: %v", err)
	}
	if o.reply["ok"] == true || o.reply["code"] != CodeFailed {
		t.Fatalf("rolled-back sha accepted: %v", o.reply)
	}
	if msg, _ := o.reply["error"].(string); !strings.Contains(msg, "已回滚") || !strings.Contains(msg, badHex[:8]) ||
		!strings.Contains(msg, "没有在时限内通过健康检查") || !strings.Contains(msg, "argo rollbacks clear") {
		t.Fatalf("refusal text %q", msg)
	}
	select {
	case exe := <-restarted:
		t.Fatalf("restarted for a rolled-back sha: %s", exe)
	default:
	}
}

// Without a supervisor record the hello still carries an empty list, so
// the Mac can tell "none" from an old gateway.
func TestHelloRolledBackDefaultsToEmpty(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	ctl := c.mustOpen(map[string]any{"op": "control"})
	defer ctl.conn.Close()
	hello := readMsg(t, ctl)
	if v, ok := hello["rolledBack"].([]any); !ok || len(v) != 0 {
		t.Fatalf("hello rolledBack: %#v", hello["rolledBack"])
	}
}

// D68: the gateway asks Preflight before installing. A ptyd refusal carries
// the terminals and their confirmation code; force alone is no confirmation;
// the confirmed retry installs and hands the code on to the restart.
func TestUpgradePreflightListsTerminalsAndNeedsTheirCode(t *testing.T) {
	base := t.TempDir()
	for key, p := range map[string]string{"HOME": base, "XDG_DATA_HOME": filepath.Join(base, ".local/share"), "XDG_STATE_HOME": filepath.Join(base, ".local/state"), "XDG_CONFIG_HOME": filepath.Join(base, ".config")} {
		t.Setenv(key, p)
	}
	root := filepath.Join(base, ".local/share/loom/bin")
	link := filepath.Join(base, ".local/bin/argo")
	type restart struct{ exe, confirm string }
	restarted := make(chan restart, 1)
	var seen []string
	e := newEnv(t, func(o *Options) {
		o.InstallRoot, o.Link = root, link
		o.Restart = func(exe, confirm string) { restarted <- restart{exe, confirm} }
		o.Preflight = func(target preflight.Target, confirm string) error {
			seen = append(seen, target.Version+"/"+confirm)
			stranded := []preflight.Terminal{{ID: "t1", Title: "vim", CWD: "/a", PTYD: 1}}
			r := preflight.Report{Stranded: stranded, Confirm: "c0de"}
			return r.Err(target, confirm)
		}
	})
	c := e.pair()
	bin := fakeLoomd("3.0.0", 2)
	sum := sha256.Sum256(bin)
	send := func(h map[string]any) map[string]any {
		t.Helper()
		conn, err := c.dial()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		for k, v := range map[string]any{"v": 1, "device": c.device, "token": c.token, "op": "upgrade", "sha256": hex.EncodeToString(sum[:]), "size": len(bin)} {
			h[k] = v
		}
		b, _ := json.Marshal(h)
		conn.Write(append(b, '\n'))
		conn.Write(bin)
		conn.CloseWrite()
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			t.Fatalf("upgrade reply: %v", err)
		}
		var reply map[string]any
		json.Unmarshal(line, &reply)
		return reply
	}
	for _, h := range []map[string]any{{}, {"force": true}} {
		r := send(h)
		terms, _ := r["terminals"].([]any)
		if r["code"] != CodePTYD || r["confirm"] != "c0de" || len(terms) != 1 || !strings.Contains(r["error"].(string), "「vim」（/a）") {
			t.Fatalf("refusal %v", r)
		}
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatal("a refused upgrade installed")
	}
	if r := send(map[string]any{"confirmTerminals": "c0de"}); r["ok"] != true {
		t.Fatalf("confirmed upgrade: %v", r)
	}
	if got := <-restarted; got.confirm != "c0de" || !strings.HasSuffix(got.exe, "/argo") {
		t.Fatalf("restart %+v", got)
	}
	if strings.Join(seen, ",") != "3.0.0/,3.0.0/,3.0.0/c0de" {
		t.Fatalf("preflight calls %v", seen)
	}
}

// IN-08: a dev machine whose install root cannot hold the upload and the
// installed copy refuses before reading the body, in Chinese, naming the
// directory, the free space and the need. The real full filesystem is a
// 1 MiB tmpfs in a private user+mount namespace (`unshare -rm`).
func TestUpgradeOnAFullDiskSaysWhereAndHowMuch(t *testing.T) {
	root := os.Getenv("LOOM_TEST_TMPFS_ROOT")
	if root == "" {
		unshare, err := exec.LookPath("unshare")
		if err != nil {
			t.Skip("unshare is not available")
		}
		dir := t.TempDir()
		cmd := exec.Command(unshare, "-rm", "sh", "-c", `mount -t tmpfs -o size=1m none "$1" && exec "$2" -test.run '^TestUpgradeOnAFullDiskSaysWhereAndHowMuch$' -test.count=1`, "sh", dir, os.Args[0])
		cmd.Env = append(os.Environ(), "LOOM_TEST_TMPFS_ROOT="+dir)
		out, err := cmd.CombinedOutput()
		if err != nil && strings.Contains(string(out), "mount") && !strings.Contains(string(out), "--- FAIL") {
			t.Skipf("no private tmpfs here: %s", out)
		}
		if err != nil || !strings.Contains(string(out), "PASS") {
			t.Fatalf("child: %v\n%s", err, out)
		}
		return
	}
	base := t.TempDir()
	for key, p := range map[string]string{"HOME": base, "XDG_DATA_HOME": filepath.Join(base, ".local/share"), "XDG_STATE_HOME": filepath.Join(base, ".local/state"), "XDG_CONFIG_HOME": filepath.Join(base, ".config")} {
		t.Setenv(key, p)
	}
	install := filepath.Join(root, "bin")
	link := filepath.Join(base, ".local/bin/argo")
	restarted := make(chan string, 1)
	e := newEnv(t, func(o *Options) {
		o.InstallRoot, o.Link = install, link
		o.Restart = func(exe, confirm string) { restarted <- exe }
	})
	c := e.pair()
	// 600 KiB: the upload fits, the upload plus its installed copy does not.
	bin := append(fakeLoomd("2.0.0", 1), []byte("# "+strings.Repeat("x", 600<<10)+"\n")...)
	sum := sha256.Sum256(bin)
	conn, err := c.dial()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	h, _ := json.Marshal(map[string]any{"v": 1, "device": c.device, "token": c.token, "op": "upgrade", "sha256": hex.EncodeToString(sum[:]), "size": len(bin)})
	conn.Write(append(h, '\n'))
	conn.Write(bin)
	conn.CloseWrite()
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatalf("upgrade reply: %v", err)
	}
	var reply map[string]any
	json.Unmarshal(line, &reply)
	msg, _ := reply["error"].(string)
	if reply["ok"] == true || reply["code"] != CodeFailed || !strings.Contains(msg, "远程磁盘空间不足") ||
		!strings.Contains(msg, install) || !strings.Contains(msg, "只剩") || !strings.Contains(msg, "需要 2 MB") {
		t.Fatalf("reply = %s", line)
	}
	if len([]rune(msg)) > 300 {
		t.Fatalf("the Mac shows only 300 characters: %d", len([]rune(msg)))
	}
	if leftovers, _ := filepath.Glob(filepath.Join(install, ".upload-*")); len(leftovers) != 0 {
		t.Fatalf("refused upload left %v", leftovers)
	}
	select {
	case exe := <-restarted:
		t.Fatalf("restarted after a refused upgrade: %s", exe)
	default:
	}
}

// IN-05: a running numbered build without a commit cannot be matched, so an
// empty replaceCommit is no confirmation of it.
func TestReplaceNeedsANamedRunningCommit(t *testing.T) {
	base := t.TempDir()
	for key, p := range map[string]string{"HOME": base, "XDG_DATA_HOME": filepath.Join(base, ".local/share"), "XDG_STATE_HOME": filepath.Join(base, ".local/state"), "XDG_CONFIG_HOME": filepath.Join(base, ".config")} {
		t.Setenv(key, p)
	}
	e := newEnv(t, func(o *Options) {
		o.Build, o.Commit = 50, ""
		o.InstallRoot, o.Link = filepath.Join(base, ".local/share/loom/bin"), filepath.Join(base, ".local/bin/argo")
		o.Restart = func(exe, confirm string) {}
	})
	c := e.pair()
	bin := fakeLoomdCommit("2.0.0", "c0ffee", 1, 50)
	sum := sha256.Sum256(bin)
	conn, err := c.dial()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	h, _ := json.Marshal(map[string]any{"v": 1, "device": c.device, "token": c.token, "op": "upgrade",
		"sha256": hex.EncodeToString(sum[:]), "size": len(bin), "replaceCommit": ""})
	conn.Write(append(h, '\n'))
	conn.Write(bin)
	conn.CloseWrite()
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(line), "拒绝替换") {
		t.Fatalf("reply = %s", line)
	}
}
