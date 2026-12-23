package server

import (
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/procid"
)

// terminalRemote says that what the user types in a plain terminal goes to
// another machine (FT66-01): the terminal's foreground job is an ssh / mosh /
// kubectl exec / docker exec session. It is read from the process argv only,
// never from command-block text a remote shell could forge. Display only.
type terminalRemote struct {
	Via string `json:"via"` // ssh | mosh | kubectl | docker
	// Host is the short name for the tab mark: the ssh destination host, the
	// pod or the container.
	Host string `json:"host"`
	// Target is the full destination in the tool's own syntax, for the hover:
	// user@host:port, pod/x -n ns -c c --context k, container -H tcp://….
	Target string `json:"target"`
	// Jump is the ssh -J / ProxyJump chain, when given on the command line.
	Jump string `json:"jump,omitempty"`
	// Line opens the same session again (FT66-02 reconnect, FT66-03 split):
	// the session process's own argv, quoted for the terminal's shell. Empty
	// when the argv cannot be typed back safely (a control character) or
	// does not open the session by itself (mosh-client without its -# line).
	Line string `json:"line,omitempty"`
}

// terminalRemoteEnded is the last session a plain terminal had, once its
// process is gone (FT66-02). The page offers 「重新连接」 only when the
// command block that ran it ended with ssh's 255 around SeenAt; nothing here
// is acted on without a click.
type terminalRemoteEnded struct {
	terminalRemote
	// SeenAt is when loomd last saw the session process alive.
	SeenAt time.Time `json:"seenAt"`
}

// remoteMemo remembers each terminal's last session process, so the view can
// say that it ended even after a page reload. One entry per live terminal;
// listings prune the rest.
type remoteMemo struct {
	mu sync.Mutex
	m  map[string]remoteSeen
}

type remoteSeen struct {
	r     terminalRemote
	pid   int
	start string
	at    time.Time
}

// observe records a live session (r != nil) or reports the remembered one
// whose process has since gone.
func (m *remoteMemo) observe(id string, r *terminalRemote, proc providers.ForegroundProcess, now time.Time) *terminalRemoteEnded {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r != nil {
		if m.m == nil {
			m.m = map[string]remoteSeen{}
		}
		m.m[id] = remoteSeen{r: *r, pid: proc.PID, start: proc.Start, at: now}
		return nil
	}
	seen, ok := m.m[id]
	if !ok || (seen.start != "" && providers.ProcessStart(seen.pid) == seen.start) {
		return nil // never had one, or it is alive outside the foreground (^Z)
	}
	return &terminalRemoteEnded{terminalRemote: seen.r, SeenAt: seen.at}
}

// keep drops the terminals that are gone or no longer alive.
func (m *remoteMemo) keep(alive map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range m.m {
		if !alive[id] {
			delete(m.m, id)
		}
	}
}

func (m *remoteMemo) remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.m, id)
}

// remoteWrappers may own the foreground job and run the session as a child:
// a shell script, a password feeder, a reconnect loop or a plain prefix. Any
// other process (git, scp, rsync, gcloud…) runs ssh as its own transport, and
// typing does not reach a remote shell, so an ssh it started is never the target.
var remoteWrappers = map[string]bool{
	"sh": true, "bash": true, "dash": true, "zsh": true, "fish": true, "ksh": true,
	"sshpass": true, "autossh": true, "env": true, "sudo": true, "nice": true,
	"nohup": true, "timeout": true, "caffeinate": true, "time": true,
}

// remoteOf finds the session among the foreground processes. ForegroundProcesses
// lists the job's group leader first. The leader itself counts; a later process
// counts only when every process between it and the leader, the leader
// included, is a wrapper (BG96-01: in `./deploy.sh` the ssh that git or rsync
// start is theirs, not the user's). An ssh child started for ProxyJump (-W) is
// a transport, not the session.
func remoteOf(procs []providers.ForegroundProcess) (*terminalRemote, providers.ForegroundProcess) {
	if len(procs) == 0 {
		return nil, providers.ForegroundProcess{}
	}
	if r := parseRemote(procs[0].Argv); r != nil {
		return r, procs[0]
	}
	byPID := make(map[int]providers.ForegroundProcess, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	for _, p := range procs[1:] {
		if startedByWrappers(p, procs[0].PID, byPID) {
			if r := parseRemote(p.Argv); r != nil {
				return r, p
			}
		}
	}
	return nil, providers.ForegroundProcess{}
}

// reopenArgv is the command that opens the same session again (reconnect,
// split to the host), or nil. Only an interactive session qualifies
// (BG145-01): ssh/mosh with nothing after the destination and no -N/-f/-O/-s
// (a remote command such as `ssh prod ./migrate.sh` would run a second time),
// kubectl/docker exec with -i, -t and a shell. mosh's Perl shebang form drops
// the interpreter; mosh-client (it needs the key mosh passed in its
// environment) becomes `mosh <the arguments its -# line recorded>`.
func reopenArgv(argv []string) []string {
	if len(argv) > 1 && strings.HasPrefix(filepath.Base(argv[0]), "perl") {
		argv = argv[1:]
	}
	if len(argv) > 0 && filepath.Base(argv[0]) == "mosh-client" {
		if len(argv) < 3 || argv[1] != "-#" {
			return nil
		}
		argv = append([]string{"mosh"}, strings.Fields(strings.TrimSuffix(strings.TrimSpace(argv[2]), "|"))...)
	}
	_, reopen := parseSession(argv)
	return reopen
}

// typingShell names the shell that reads a line typed into the terminal now:
// the parent of the foreground job's leader (`bash`, then `fish` by hand,
// then `ssh`: fish, BG145-02). A login shell's "-zsh" counts as zsh. The
// terminal's start command is the fallback when that parent is unreadable.
func typingShell(leader providers.ForegroundProcess, command []string) string {
	name := ""
	if st, ok := procid.Stat(leader.PPID); ok && leader.PPID > 0 {
		name = st.Name
		if len(st.Argv) > 0 {
			name = st.Argv[0]
		}
	} else if len(command) > 0 {
		name = command[0]
	}
	return strings.TrimPrefix(filepath.Base(name), "-")
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellLine quotes argv as one line for bash, zsh, sh or (fish) fish. Words
// outside the safe set are single-quoted; an embedded quote closes the
// quotes, adds an escaped quote and reopens them, which all of these shells
// read the same way. fish also treats a backslash inside single quotes as an
// escape, so it is doubled there. A control character (a newline would
// submit half a line) makes the line unusable: "".
func shellLine(argv []string, fish bool) string {
	words := make([]string, 0, len(argv))
	for _, a := range argv {
		for _, r := range a {
			if r < 0x20 || (r >= 0x7f && r < 0xa0) {
				return ""
			}
		}
		if shellSafe.MatchString(a) {
			words = append(words, a)
			continue
		}
		if fish {
			a = strings.ReplaceAll(a, `\`, `\\`)
		}
		words = append(words, "'"+strings.ReplaceAll(a, "'", `'\''`)+"'")
	}
	return strings.Join(words, " ")
}

// startedByWrappers walks p's parents inside the job up to the leader. A
// parent outside the job, or any non-wrapper on the way, means the user did
// not run p directly.
func startedByWrappers(p providers.ForegroundProcess, leader int, byPID map[int]providers.ForegroundProcess) bool {
	for range len(byPID) { // a parent cycle (PID reuse between reads) ends here
		parent, ok := byPID[p.PPID]
		if !ok || !remoteWrappers[procBase(parent)] {
			return false
		}
		if parent.PID == leader {
			return true
		}
		p = parent
	}
	return false
}

func procBase(p providers.ForegroundProcess) string {
	if len(p.Argv) > 0 {
		return filepath.Base(p.Argv[0])
	}
	return p.Name
}

// parseRemote recognises one session command line.
func parseRemote(argv []string) *terminalRemote {
	r, _ := parseSession(argv)
	return r
}

// parseSession also says which prefix of argv reopens the session: the
// parsers return how many of their arguments to keep, -1 when the session
// is not interactive (see reopenArgv).
func parseSession(argv []string) (*terminalRemote, []string) {
	if len(argv) == 0 {
		return nil, nil
	}
	// mosh is a Perl script: a shebang exec gives [perl, /usr/bin/mosh, …].
	if b := filepath.Base(argv[0]); strings.HasPrefix(b, "perl") && len(argv) > 1 {
		argv = argv[1:]
	}
	var r *terminalRemote
	keep := -1
	switch filepath.Base(argv[0]) {
	case "ssh":
		r, keep = parseSSH(argv[1:])
	case "mosh":
		r, keep = parseMosh(argv[1:])
	case "mosh-client":
		r = parseMoshClient(argv[1:])
	case "kubectl":
		r, keep = parseKubectlExec(argv[1:])
	case "docker":
		r, keep = parseDockerExec(argv[1:])
	}
	if r == nil || keep < 0 {
		return r, nil
	}
	return r, argv[:1+keep]
}

// loginShells are what an exec session must run to be typed back.
var loginShells = map[string]bool{"sh": true, "bash": true, "zsh": true, "fish": true, "ash": true, "dash": true, "ksh": true}

// isShellOnly: a shell with nothing but options (bash -l), not a script or -c.
func isShellOnly(cmd []string) bool {
	if len(cmd) == 0 || !loginShells[filepath.Base(cmd[0])] {
		return false
	}
	for _, a := range cmd[1:] {
		if !strings.HasPrefix(a, "-") || a == "-c" || strings.HasPrefix(a, "-c") && !strings.HasPrefix(a, "--") {
			return false
		}
	}
	return true
}

// sshValueFlags are OpenSSH's options that take an argument (ssh(1) SYNOPSIS).
const sshValueFlags = "BbcDEeFIiJLlmOoPpQRSWw"

// sshNoShell are flags under which ssh opens no login shell: no command
// (-N), background (-f), a control command (-O, a value flag) or a
// subsystem (-s).
const sshNoShell = "NfOs"

func parseSSH(args []string) (*terminalRemote, int) {
	var user, port, jump, dest string
	proxy, noShell, destAt := false, false, -1
	for i := 0; i < len(args) && dest == ""; i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				dest, destAt = args[i+1], i+1
			}
			break
		}
		if len(a) < 2 || a[0] != '-' {
			dest, destAt = a, i
			break
		}
		// getopt: -tt, -vp2222, -vp 2222, -i~/.ssh/k
		for j := 1; j < len(a); j++ {
			f := a[j]
			if strings.ContainsRune(sshNoShell, rune(f)) {
				noShell = true
			}
			if !strings.ContainsRune(sshValueFlags, rune(f)) {
				continue
			}
			val := a[j+1:]
			if val == "" && i+1 < len(args) {
				i++
				val = args[i]
			}
			switch f {
			case 'l':
				user = val
			case 'p':
				port = val
			case 'J':
				jump = val
			case 'W':
				proxy = true
			case 'o':
				k, v, _ := strings.Cut(val, "=")
				if v == "" { // -o "Port 2222"
					k, v, _ = strings.Cut(strings.TrimSpace(val), " ")
				}
				switch strings.ToLower(strings.TrimSpace(k)) {
				case "user":
					user = strings.TrimSpace(v)
				case "port":
					port = strings.TrimSpace(v)
				case "proxyjump":
					jump = strings.TrimSpace(v)
				}
			}
			break
		}
	}
	if proxy || dest == "" {
		return nil, -1
	}
	keep := -1
	if !noShell && destAt == len(args)-1 { // nothing after the destination
		keep = len(args)
	}
	if u, err := url.Parse(dest); err == nil && u.Scheme == "ssh" && u.Hostname() != "" {
		if u.User != nil {
			user = u.User.Username()
		}
		if u.Port() != "" {
			port = u.Port()
		}
		dest = u.Hostname()
	} else if at := strings.LastIndex(dest, "@"); at >= 0 {
		user, dest = dest[:at], dest[at+1:]
	}
	if dest == "" {
		return nil, -1
	}
	return &terminalRemote{Via: "ssh", Host: dest, Target: userHostPort(user, dest, port), Jump: jump}, keep
}

func userHostPort(user, host, port string) string {
	t := host
	if strings.Contains(host, ":") && port != "" { // IPv6 literal
		t = "[" + host + "]"
	}
	if user != "" {
		t = user + "@" + t
	}
	if port != "" && port != "22" {
		t += ":" + port
	}
	return t
}

// moshValueFlags are mosh(1)'s options that take a value; Getopt::Long also
// accepts it as the next argument.
var moshValueFlags = map[string]bool{
	"-p": true, "--port": true, "--ssh": true, "--server": true, "--client": true,
	"--predict": true, "--family": true, "--bind-server": true, "--experimental-remote-ip": true,
}

func parseMosh(args []string) (*terminalRemote, int) {
	at := func(i int) (*terminalRemote, int) {
		r := moshTarget(args[i])
		if r == nil || i != len(args)-1 { // a remote command after the host
			return r, -1
		}
		return r, len(args)
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				return at(i + 1)
			}
			return nil, -1
		}
		if strings.HasPrefix(a, "-") {
			if moshValueFlags[a] {
				i++
			}
			continue
		}
		return at(i)
	}
	return nil, -1
}

func moshTarget(dest string) *terminalRemote {
	host := dest[strings.LastIndex(dest, "@")+1:]
	if host == "" {
		return nil
	}
	return &terminalRemote{Via: "mosh", Host: host, Target: dest}
}

// parseMoshClient reads what the mosh script exec'd after connecting:
// mosh-client -# '<original mosh arguments> |' IP PORT. Without the -# line
// only the server address is known.
func parseMoshClient(args []string) *terminalRemote {
	if len(args) >= 2 && args[0] == "-#" {
		line := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(args[1]), "|"))
		if r, _ := parseMosh(strings.Fields(line)); r != nil {
			return r
		}
		args = args[2:]
	}
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return &terminalRemote{Via: "mosh", Host: a, Target: a}
		}
	}
	return nil
}

// kubectlValueFlags take a separate value (kubectl options + kubectl exec -h).
// An unknown flag without "=" is taken as a boolean.
var kubectlValueFlags = map[string]bool{
	"-n": true, "--namespace": true, "--context": true, "--kubeconfig": true, "--cluster": true,
	"--user": true, "-s": true, "--server": true, "--token": true, "--as": true, "--as-group": true,
	"--as-uid": true, "--request-timeout": true, "--cache-dir": true, "--certificate-authority": true,
	"--client-certificate": true, "--client-key": true, "--tls-server-name": true, "--profile": true,
	"-c": true, "--container": true, "-f": true, "--filename": true, "--pod-running-timeout": true,
	"-v": true, "--v": true,
}

func parseKubectlExec(args []string) (*terminalRemote, int) {
	var ns, kctx, container, pod string
	var cmd []string
	exec, stdin, tty := false, false, false
	// pflag intersperses flags: -c may follow the pod, up to "--".
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			cmd = args[i+1:]
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			if !exec {
				if a != "exec" {
					return nil, -1 // another subcommand
				}
				exec = true
			} else if pod == "" {
				pod = a
			} else if cmd == nil {
				cmd = args[i:] // the deprecated `exec POD COMMAND` form
				break
			}
			continue
		}
		name, val, hasVal := strings.Cut(a, "=")
		if !hasVal && !strings.HasPrefix(name, "--") && !kubectlValueFlags[name[:2]] {
			stdin = stdin || strings.ContainsRune(name, 'i') // -it, -ti
			tty = tty || strings.ContainsRune(name, 't')
		}
		if !hasVal && !strings.HasPrefix(name, "--") && len(name) > 2 && kubectlValueFlags[name[:2]] {
			name, val, hasVal = name[:2], name[2:], true // pflag -nprod
		}
		if !hasVal && kubectlValueFlags[name] && i+1 < len(args) {
			i++
			val = args[i]
		}
		switch name {
		case "-n", "--namespace":
			ns = val
		case "--context":
			kctx = val
		case "-c", "--container":
			container = val
		case "--stdin":
			stdin = val != "false"
		case "--tty":
			tty = val != "false"
		}
	}
	if !exec || pod == "" {
		return nil, -1
	}
	keep := -1
	if stdin && tty && isShellOnly(cmd) {
		keep = len(args)
	}
	host := pod[strings.LastIndex(pod, "/")+1:]
	target := pod
	for _, kv := range [][2]string{{"-n", ns}, {"-c", container}, {"--context", kctx}} {
		if kv[1] != "" {
			target += " " + kv[0] + " " + kv[1]
		}
	}
	return &terminalRemote{Via: "kubectl", Host: host, Target: target}, keep
}

// dockerValueFlags take a separate value (docker global options + docker exec -h).
var dockerValueFlags = map[string]bool{
	"-H": true, "--host": true, "-c": true, "--context": true, "--config": true, "-l": true,
	"--log-level": true, "--tlscacert": true, "--tlscert": true, "--tlskey": true,
	"-e": true, "--env": true, "--env-file": true, "-u": true, "--user": true,
	"-w": true, "--workdir": true, "--detach-keys": true,
}

func parseDockerExec(args []string) (*terminalRemote, int) {
	var dhost, dctx, container string
	var cmd []string
	exec, stdin, tty := false, false, false
	for i := 0; i < len(args) && container == ""; i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			if !exec {
				switch a {
				case "exec":
					exec = true
					continue
				case "container": // docker container exec
					continue
				}
				return nil, -1
			}
			container, cmd = a, args[i+1:]
			break
		}
		name, val, hasVal := strings.Cut(a, "=")
		if exec && !strings.HasPrefix(name, "--") {
			stdin = stdin || strings.ContainsRune(name, 'i') // -it, -itu root
			tty = tty || strings.ContainsRune(name, 't')
		}
		if exec && (name == "--interactive" || name == "--tty") {
			on := val != "false"
			stdin, tty = stdin || name == "--interactive" && on, tty || name == "--tty" && on
		}
		// Combined short booleans (-it, -itd) carry no value; a trailing value
		// flag (-itu root) takes the next argument.
		if !hasVal && !strings.HasPrefix(name, "--") && len(name) > 2 {
			name = "-" + name[len(name)-1:]
		}
		if !hasVal && dockerValueFlags[name] && i+1 < len(args) {
			i++
			val = args[i]
		}
		if exec {
			continue // exec's own -c/-u/-e are not the daemon
		}
		switch name {
		case "-H", "--host":
			dhost = val
		case "-c", "--context":
			dctx = val
		}
	}
	if !exec || container == "" {
		return nil, -1
	}
	keep := -1
	if stdin && tty && isShellOnly(cmd) {
		keep = len(args)
	}
	target := container
	if dhost != "" {
		target += " -H " + dhost
	}
	if dctx != "" {
		target += " --context " + dctx
	}
	return &terminalRemote{Via: "docker", Host: container, Target: target}, keep
}
