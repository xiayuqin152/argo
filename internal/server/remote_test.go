package server

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/procid"
)

func TestParseRemote(t *testing.T) {
	r := func(via, host, target, jump string) *terminalRemote {
		return &terminalRemote{Via: via, Host: host, Target: target, Jump: jump}
	}
	f := strings.Fields
	for _, c := range []struct {
		argv []string
		want *terminalRemote
	}{
		{f("ssh ppe-1"), r("ssh", "ppe-1", "ppe-1", "")},
		{f("/usr/bin/ssh -p 2222 -i ~/.ssh/k deploy@192.0.2.5"), r("ssh", "192.0.2.5", "deploy@192.0.2.5:2222", "")},
		{f("ssh -J me@bastion:2200 -l root -tt host tail -f /var/log/app.log"), r("ssh", "host", "root@host", "me@bastion:2200")},
		{f("ssh -vp2222 -iKEY -oUser=u -o ProxyJump=b h"), r("ssh", "h", "u@h:2222", "b")},
		{f("ssh -o Port=22 -- user@h -- rm -rf build"), r("ssh", "h", "user@h", "")},
		{f("ssh ssh://u@[::1]:2201"), r("ssh", "::1", "u@[::1]:2201", "")},
		// The -J transport child OpenSSH spawns (probed from /usr/bin/ssh).
		{f("ssh -l me -p 10099 -F /dev/null -W [ppe-host]:2200 127.0.0.1"), nil},
		{f("ssh -V"), nil},
		{f("/usr/bin/perl /usr/bin/mosh --ssh sshx -p 60001 u@dev"), r("mosh", "dev", "u@dev", "")},
		{[]string{"mosh-client", "-#", "u@dev |", "192.0.2.11", "60001"}, r("mosh", "dev", "u@dev", "")},
		{f("mosh-client 192.0.2.11 60001"), r("mosh", "192.0.2.11", "192.0.2.11", "")},
		{f("kubectl --context prod exec -it -nads deploy/api -c app -- bash"), r("kubectl", "api", "deploy/api -n ads -c app --context prod", "")},
		{f("kubectl exec --namespace=x web-0 -- sh"), r("kubectl", "web-0", "web-0 -n x", "")},
		{f("kubectl logs -f web-0"), nil},
		{f("docker -H tcp://m:2375 exec -itu root -e A=1 api bash"), r("docker", "api", "api -H tcp://m:2375", "")},
		{f("docker container exec -it db psql"), r("docker", "db", "db", "")},
		{f("docker run -it ubuntu"), nil},
		{f("git push"), nil},
	} {
		got := parseRemote(c.argv)
		if got != nil && c.want != nil && *got == *c.want || got == nil && c.want == nil {
			continue
		}
		t.Errorf("%s\n got %+v\nwant %+v", c.argv, got, c.want)
	}
}

// FT66-02/03: the line typed back is the session's argv, quoted so that the
// local shell runs exactly that argv. Real bash and dash read it back (zsh and
// fish are not installed here; fish's backslash rule is asserted literally).
func TestShellLineRoundTrip(t *testing.T) {
	argvs := [][]string{
		{"ssh", "-p", "2222", "deploy@192.0.2.5"},
		{"ssh", "-o", "ProxyCommand=nc -X 5 %h %p", "h", "tail -f '/var/log/a b.log'"},
		{"ssh", "h", "ls *.log ?x [ab] $HOME `id` ; rm -rf /"},
		{"ssh", "主机-一", "echo 你好", `back\slash`},
		{"ssh", `a\'b`, `trail\`, `\\`},
		{"kubectl", "exec", "-it", "-n", "ads", "deploy/api", "--", "bash"},
	}
	for _, sh := range []string{"bash", "dash"} {
		if _, err := exec.LookPath(sh); err != nil {
			continue
		}
		for _, argv := range argvs {
			line := shellLine(argv, false)
			out, err := exec.Command(sh, "-c", `printf '%s\n' `+line).Output()
			if err != nil {
				t.Fatalf("%s %q: %v", sh, line, err)
			}
			if got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"); strings.Join(got, "\x00") != strings.Join(argv, "\x00") {
				t.Errorf("%s read %q back as %q", sh, line, got)
			}
		}
	}
	// fish reads \\ and \' as escapes inside single quotes: a\'b → 'a\\'\''b'.
	for in, want := range map[string]string{`a\b`: `'a\\b'`, "it's": `'it'\''s'`, `a\'b`: `'a\\'\''b'`, `trail\`: `'trail\\'`} {
		if got := shellLine([]string{"ssh", in}, true); got != "ssh "+want {
			t.Errorf("fish %q = %s, want ssh %s", in, got, want)
		}
	}
	for _, bad := range []string{"a\nrm -rf ~", "a\rb", "a\x1b[2J", "a\u009bc"} {
		if got := shellLine([]string{"ssh", bad}, false); got != "" {
			t.Errorf("control character typed back: %q", got)
		}
	}
}

// BG145-02: the line is quoted for the shell that will read it, the job
// leader's parent (`bash` → `fish` → `ssh`), not the terminal's start command.
// A real process tree: a bash binary named fish runs the job.
func TestTypingShell(t *testing.T) {
	dir := t.TempDir()
	fish := filepath.Join(dir, "fish")
	if err := os.Symlink("/bin/bash", fish); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(fish, "-c", "sleep 30; true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	var job providers.ForegroundProcess
	deadline := time.Now().Add(5 * time.Second)
	for job.PID == 0 {
		for _, pid := range procid.Tree(cmd.Process.Pid) {
			if st, ok := procid.Stat(pid); ok && st.PPID == cmd.Process.Pid {
				job = providers.ForegroundProcess{PID: st.PID, PPID: st.PPID, Argv: st.Argv}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no child of the fake fish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := typingShell(job, []string{"/bin/bash", "-i"}); got != "fish" {
		t.Errorf("typing shell = %q, want fish (the parent, not the start command)", got)
	}
	if got := typingShell(providers.ForegroundProcess{PID: 1 << 30, PPID: 1 << 30}, []string{"-zsh"}); got != "zsh" {
		t.Errorf("unreadable parent falls back to the start command: %q", got)
	}
}

// BG145-01: only an interactive session is typed back (reconnect, split to
// the host): a remote command (`ssh prod ./migrate.sh`) would run again, and
// -N/-f/-O/-s are no login shell. exec tools need -i -t and a shell.
func TestReopenArgv(t *testing.T) {
	f := strings.Fields
	same := func(s string) []string { return f(s) }
	for _, c := range []struct {
		argv, want []string
	}{
		{f("ssh ppe"), same("ssh ppe")},
		{f("/usr/bin/ssh -p 2222 -J b -tt deploy@h"), same("/usr/bin/ssh -p 2222 -J b -tt deploy@h")},
		{f("ssh -- user@h"), same("ssh -- user@h")},
		{f("ssh prod ./migrate.sh"), nil},
		{f("ssh -tt host tail -f /var/log/app.log"), nil},
		{f("ssh -- user@h -- rm -rf build"), nil},
		{f("ssh -N -L 8080:x:80 h"), nil},
		{f("ssh -fN h"), nil},
		{f("ssh -vf h"), nil},
		{f("ssh -s h sftp"), nil},
		{f("ssh -O exit h"), nil},
		{f("/usr/bin/perl /usr/bin/mosh --ssh sshx u@dev"), same("/usr/bin/mosh --ssh sshx u@dev")},
		{f("mosh u@dev -- htop"), nil},
		{f("mosh u@dev tmux a"), nil},
		{[]string{"mosh-client", "-#", "u@dev |", "192.0.2.11", "60001"}, same("mosh u@dev")},
		{[]string{"mosh-client", "-#", "u@dev -- top |", "192.0.2.11", "60001"}, nil},
		{f("mosh-client 192.0.2.11 60001"), nil}, // needs MOSH_KEY: no line
		{f("kubectl --context prod exec -it -nads deploy/api -c app -- bash"), same("kubectl --context prod exec -it -nads deploy/api -c app -- bash")},
		{f("kubectl exec --stdin --tty web-0 -- bash -l"), same("kubectl exec --stdin --tty web-0 -- bash -l")},
		{f("kubectl exec web-0 -- bash"), nil},
		{f("kubectl exec -it web-0 -- ./migrate"), nil},
		{f("kubectl exec -it web-0 -- sh -c reset"), nil},
		{f("docker -H tcp://m:2375 exec -itu root api sh"), same("docker -H tcp://m:2375 exec -itu root api sh")},
		{f("docker exec -it db psql"), nil},
		{f("docker exec api bash"), nil},
	} {
		got := reopenArgv(c.argv)
		if strings.Join(got, "\x00") != strings.Join(c.want, "\x00") || (got == nil) != (c.want == nil) {
			t.Errorf("%q: got %q want %q", c.argv, got, c.want)
		}
	}
}

// Only the job leader, or a session the user's wrapper runs itself, is the
// target. ssh that git/rsync start as their transport is not a remote shell,
// also when a script leads the job (BG96-01) or git goes through `sh -c`.
func TestRemoteOfForegroundJob(t *testing.T) {
	// p(pid, ppid, argv...): ForegroundProcesses lists the leader first.
	p := func(pid, ppid int, argv ...string) providers.ForegroundProcess {
		return providers.ForegroundProcess{PID: pid, PPID: ppid, Name: filepath.Base(argv[0]), Argv: argv}
	}
	script := p(10, 1, "bash", "./deploy.sh")
	for _, c := range []struct {
		name  string
		procs []providers.ForegroundProcess
		want  bool
	}{
		{"leader", []providers.ForegroundProcess{p(10, 1, "ssh", "ppe"), p(11, 10, "ssh", "-W", "[ppe]:22", "bastion")}, true},
		{"script runs ssh", []providers.ForegroundProcess{script, p(11, 10, "ssh", "ppe")}, true},
		{"sshpass", []providers.ForegroundProcess{p(10, 1, "sshpass", "-p", "x", "ssh", "ppe"), p(11, 10, "ssh", "ppe")}, true},
		{"script > sudo > ssh", []providers.ForegroundProcess{script, p(11, 10, "sudo", "ssh", "ppe"), p(12, 11, "ssh", "ppe")}, true},
		{"git leader", []providers.ForegroundProcess{p(10, 1, "git", "push"), p(11, 10, "ssh", "git@github.com", "git-receive-pack 'a'")}, false},
		{"script > git > ssh", []providers.ForegroundProcess{script, p(11, 10, "git", "push"), p(12, 11, "ssh", "git@github.com", "git-receive-pack 'a'")}, false},
		{"script > rsync > ssh", []providers.ForegroundProcess{script, p(11, 10, "rsync", "-a", "out/", "ppe:/srv"), p(12, 11, "ssh", "-l", "u", "ppe", "rsync", "--server")}, false},
		{"script > git > sh -c ssh", []providers.ForegroundProcess{script, p(11, 10, "git", "fetch"), p(12, 11, "/bin/sh", "-c", "ssh -i k \"$@\"", "ssh"), p(13, 12, "ssh", "-i", "k", "git@gh")}, false},
		{"parent outside the job", []providers.ForegroundProcess{script, p(12, 99, "ssh", "ppe")}, false},
		{"shell", []providers.ForegroundProcess{p(10, 1, "bash")}, false},
	} {
		if got, _ := remoteOf(c.procs); (got != nil) != c.want {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
}

// Real /usr/bin/ssh in a real terminal: the view reports the session read
// from the process table while it runs and drops it once ssh ends. The
// listener accepts and never speaks, so ssh stays in its handshake. (The -J
// transport child's argv in TestParseRemote was probed from the same binary.)
func TestTerminalRemoteRealSSH(t *testing.T) {
	if isolate(t) {
		return
	}
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh binary")
	}
	l := holdListener(t)
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	host, port, _ := net.SplitHostPort(l.Addr().String())
	view := func() (v terminalView) { e.api(http.MethodGet, "/api/terminals/"+term.ID, nil, &v); return }
	ssh := sshBin + " -F /dev/null -o BatchMode=yes -tt -p " + port + " deploy@" + host
	// BG145-01: a remote command is marked but never typed back.
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": ssh + " ./migrate.sh\n"}, nil)
	withCmd := terminalRemote{Via: "ssh", Host: host, Target: "deploy@" + host + ":" + port}
	waitRemote(t, e, term.ID, func(r *terminalRemote) bool { return r != nil && *r == withCmd })
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "\x03"}, nil)
	if v := waitRemoteGone(t, e, term.ID); v.RemoteEnded.Line != "" {
		t.Fatalf("remote-command session offers a line: %+v", v.RemoteEnded)
	}
	// An interactive session: its line is the argv, typed back as is.
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": ssh + "\n"}, nil)
	line := ssh
	want := terminalRemote{Via: "ssh", Host: host, Target: "deploy@" + host + ":" + port, Line: line}
	waitRemote(t, e, term.ID, func(r *terminalRemote) bool { return r != nil && *r == want })
	if v := view(); v.RemoteEnded != nil {
		t.Fatalf("ended while alive: %+v", v.RemoteEnded)
	}
	// ^Z: ssh is stopped, not gone. The shell has the foreground; nothing ended.
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "\x1a"}, nil)
	waitRemote(t, e, term.ID, func(r *terminalRemote) bool { return r == nil })
	if v := view(); v.RemoteEnded != nil {
		t.Fatalf("stopped ssh reported as ended: %+v", v.RemoteEnded)
	}
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "fg\n"}, nil)
	waitRemote(t, e, term.ID, func(r *terminalRemote) bool { return r != nil && *r == want })
	// The process goes: the last session is reported with its line, until a
	// new session replaces it.
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "\x03"}, nil)
	if v := waitRemoteGone(t, e, term.ID); v.RemoteEnded.terminalRemote != want || v.RemoteEnded.SeenAt.IsZero() {
		t.Fatalf("remoteEnded = %+v", v.RemoteEnded)
	}
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": line + "\n"}, nil)
	waitRemote(t, e, term.ID, func(r *terminalRemote) bool { return r != nil && *r == want })
	if v := view(); v.RemoteEnded != nil {
		t.Fatalf("ended kept beside a live session: %+v", v.RemoteEnded)
	}
}

// BG96-01 with the real binaries: a script that runs git or rsync over ssh
// leads the job, and their ssh child (same process group) must not mark the
// terminal; the same script running ssh itself does. The view is read only
// once that ssh is seen running.
func TestTerminalRemoteScriptChild(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, bin := range []string{"ssh", "git", "rsync"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip("no " + bin)
		}
	}
	l := holdListener(t)
	host, port, _ := net.SplitHostPort(l.Addr().String())
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	sshCmd := "ssh -F /dev/null -o BatchMode=yes"
	for name, c := range map[string]struct {
		line   string
		remote bool
	}{
		"git":   {"GIT_SSH_COMMAND='" + sshCmd + "' git ls-remote ssh://deploy@" + host + ":" + port + "/srv/x.git", false},
		"rsync": {"rsync -e '" + sshCmd + " -p " + port + "' /etc/hostname deploy@" + host + ":/tmp/x", false},
		"ssh":   {sshCmd + " -p " + port + " deploy@" + host, true},
	} {
		script := filepath.Join(e.home, name+"-deploy.sh")
		writeExec(t, script, "#!/bin/bash\n"+c.line+"\n")
		var term terminalView
		e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
		e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": script + "\n"}, nil)
		info, err := e.s.PTY.Get(term.ID)
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for !hasProc(providers.ForegroundProcesses(info.PID), "ssh") {
			if time.Now().After(deadline) {
				t.Fatalf("%s: ssh never ran: %+v", name, providers.ForegroundProcesses(info.PID))
			}
			time.Sleep(50 * time.Millisecond)
		}
		var v terminalView
		e.api(http.MethodGet, "/api/terminals/"+term.ID, nil, &v)
		if (v.Remote != nil) != c.remote || !hasProc(providers.ForegroundProcesses(info.PID), "ssh") {
			t.Fatalf("%s: remote = %+v (ssh still running: %v)", name, v.Remote, hasProc(providers.ForegroundProcesses(info.PID), "ssh"))
		}
	}
}

func hasProc(procs []providers.ForegroundProcess, name string) bool {
	for _, p := range procs {
		if procBase(p) == name {
			return true
		}
	}
	return false
}

// holdListener accepts and never speaks, so a real ssh stays in its handshake.
func holdListener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	held := make(chan net.Conn, 16)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			held <- c
		}
	}()
	t.Cleanup(func() {
		l.Close()
		for len(held) > 0 {
			(<-held).Close()
		}
	})
	return l
}

// BG145-02 wiring: in a terminal started with bash, the user runs fish by
// hand and ssh from there; the line is quoted for fish. (A bash binary named
// fish stands in; the quoting itself is TestShellLineRoundTrip's.)
func TestTerminalRemoteFishLine(t *testing.T) {
	if isolate(t) {
		return
	}
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh binary")
	}
	l := holdListener(t)
	host, port, _ := net.SplitHostPort(l.Addr().String())
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	fish := filepath.Join(e.home, "bin", "fish")
	if err := os.MkdirAll(filepath.Dir(fish), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/bash", fish); err != nil {
		t.Fatal(err)
	}
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": fish + " --norc -i\n" + sshBin + ` -F /dev/null -o BatchMode=yes -o 'SetEnv=K=a\b' -p ` + port + " deploy@" + host + "\n",
	}, nil)
	want := sshBin + ` -F /dev/null -o BatchMode=yes -o 'SetEnv=K=a\\b' -p ` + port + " deploy@" + host
	waitRemote(t, e, term.ID, func(r *terminalRemote) bool { return r != nil && r.Line == want })
}

// waitRemoteGone waits until the terminal reports no session and the one that
// ended. ssh leaves the foreground the moment it dies, but it is reported as
// ended only once its shell has reaped it: until then the process still
// exists, exactly as after ^Z, and counts as alive.
func waitRemoteGone(t *testing.T, e *env, id string) terminalView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var v terminalView
		e.api(http.MethodGet, "/api/terminals/"+id, nil, &v)
		if v.Remote == nil && v.RemoteEnded != nil {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal %s remote = %+v, ended = %+v", id, v.Remote, v.RemoteEnded)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func waitRemote(t *testing.T, e *env, id string, ok func(*terminalRemote) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var v terminalView
		e.api(http.MethodGet, "/api/terminals/"+id, nil, &v)
		if ok(v.Remote) {
			return
		}
		if time.Now().After(deadline) {
			if infos, err := e.s.PTY.List(); err == nil {
				for _, i := range infos {
					t.Logf("terminal pid=%d foreground=%+v", i.PID, providers.ForegroundProcesses(i.PID))
				}
			}
			t.Fatalf("terminal %s remote = %+v", id, v.Remote)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
