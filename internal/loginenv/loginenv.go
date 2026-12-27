// Package loginenv reads what a fresh login shell of the user exports, so a
// new Agent gets the user's current rc files (FT64-03) instead of the
// environment ptyd was started with days ago.
//
// The shell starts from a minimal environment (env -i HOME USER LOGNAME SHELL
// TERM PATH), interactive and login like a terminal's (`-i -l -c`), so the
// user's profile and rc files run as they do in a new terminal; its last
// command is `loomd _env`, which prints the environment after a marker, so
// whatever the rc files print themselves is ignored. Snapshots are reused
// while no rc file changed and for at most MaxAge (rc files source others).
package loginenv

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// marker starts the dump of `loomd _env`.
const marker = "\x00LOOM_LOGIN_ENV\x00"

// Dump writes this process's environment for Snapshot to read.
func Dump(w io.Writer) error {
	var b bytes.Buffer
	b.WriteString(marker)
	for _, e := range os.Environ() {
		b.WriteString(e)
		b.WriteByte(0)
	}
	_, err := w.Write(b.Bytes())
	return err
}

// volatile are the shell's own per-process variables, not the user's. The
// login session's agent, display and bus are ptyd's (BG146-02): a rc that
// starts a fresh ssh-agent must not replace the forwarded or loaded one an
// Agent's git push needs.
var volatile = map[string]bool{"PWD": true, "OLDPWD": true, "SHLVL": true, "_": true, "TERM": true, "COLUMNS": true, "LINES": true, "PS1": true, "PS2": true, "PS4": true,
	"SSH_AUTH_SOCK": true, "SSH_AGENT_PID": true, "DISPLAY": true, "WAYLAND_DISPLAY": true, "XDG_RUNTIME_DIR": true, "DBUS_SESSION_BUS_ADDRESS": true}

// rcFiles are the startup files whose change invalidates a snapshot at once.
var rcFiles = []string{".profile", ".bash_profile", ".bash_login", ".bashrc", ".zshenv", ".zprofile", ".zshrc", ".zlogin"}

var systemFiles = []string{"/etc/profile", "/etc/bash.bashrc", "/etc/zshenv", "/etc/zprofile", "/etc/zshrc", "/etc/zsh/zshenv", "/etc/zsh/zprofile", "/etc/zsh/zshrc"}

// Snapshot is a cached login-shell environment.
type Snapshot struct {
	Shell   string        // the user's login shell
	Exe     string        // a loomd that answers `_env`
	Timeout time.Duration // default 3 s
	MaxAge  time.Duration // default 60 s
	// OnEnv, when set, receives each environment a capture produced (successful
	// only), from the goroutine that ran it, before any Get returns that
	// environment, so it must not call Get on this Snapshot. Set it before the
	// first Get: a caller that starts the shell anyway (an Agent launch, a
	// stale Last) can hand the result on without running one itself.
	OnEnv func([]string)
	now   func() time.Time

	mu      sync.Mutex
	key     string
	at      time.Time
	env     []string
	err     error
	last    []string // the latest environment a run produced, for Last
	running *run     // the capture in flight; concurrent callers wait for it
}

type run struct {
	done chan struct{}
	env  []string
	err  error
}

// Get returns the login shell's exported variables (volatile ones left out).
// An error means the shell did not finish or printed no environment; the
// caller keeps its own environment then. Either result is reused while no
// startup file changed, for at most MaxAge, and callers that arrive while
// the shell runs share that run (BG146-01): a hanging rc costs one timeout
// a minute, not one per Agent.
func (s *Snapshot) Get() ([]string, error) {
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	maxAge := s.MaxAge
	if maxAge <= 0 {
		maxAge = 60 * time.Second
	}
	key := s.stamp()
	s.mu.Lock()
	if (s.env != nil || s.err != nil) && key == s.key && now().Sub(s.at) < maxAge {
		env, err := s.env, s.err
		s.mu.Unlock()
		return env, err
	}
	if r := s.running; r != nil {
		s.mu.Unlock()
		<-r.done
		return r.env, r.err
	}
	r := &run{done: make(chan struct{})}
	s.running = r
	s.mu.Unlock()
	r.env, r.err = s.capture()
	// OnEnv sees the result before anyone else can: a caller that gets it
	// back, from the cache or by sharing this run, finds what OnEnv updates
	// (the process PATH) already following it.
	if r.env != nil && s.OnEnv != nil {
		s.OnEnv(r.env)
	}
	s.mu.Lock()
	s.env, s.err, s.key, s.at, s.running = r.env, r.err, key, now(), nil
	if r.env != nil {
		s.last = r.env
	}
	s.mu.Unlock()
	close(r.done)
	return r.env, r.err
}

// Changed reports whether a startup file differs from the one the last
// capture ran with, successful or not, or no capture ran yet. Like Get's
// cache key it only stats the files, so a watcher can ask every few seconds
// without running the shell; a snapshot merely older than MaxAge is not a
// change, and an rc that hangs or prints nothing is tried again only after
// it is edited (an Agent launch still retries through Get).
func (s *Snapshot) Changed() bool {
	key := s.stamp()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.key == "" || key != s.key
}

// Stamp returns the current startup-file fingerprint used to validate cached
// login-shell PATH metadata without persisting raw environment variables.
func (s *Snapshot) Stamp() string {
	return s.stamp()
}

// stamp identifies the startup files' current versions.
func (s *Snapshot) stamp() string {
	var b strings.Builder
	home, _ := os.UserHomeDir()
	// Two logins can share the cache without having any user rc files.
	// A stable HOME spelling can also point at a different account.
	real, _ := filepath.EvalSymlinks(home)
	fmt.Fprintf(&b, "%q|HOME=%q|%q", s.Shell, home, real)
	files := append([]string(nil), systemFiles...)
	for _, f := range rcFiles {
		files = append(files, filepath.Join(home, f))
	}
	for _, f := range files {
		if info, err := os.Stat(f); err == nil {
			fmt.Fprintf(&b, "|%s %d %d", f, info.Size(), info.ModTime().UnixNano())
		}
	}
	return b.String()
}

// Test hooks for verifying that login-shell process-group signals are never
// sent concurrently with or after cmd.Wait reaps the session leader PID.
var (
	killLoginEnvProcessGroup = func(pid int, sig syscall.Signal) error {
		return syscall.Kill(-pid, sig)
	}
	waitLoginEnvCmd = func(cmd *exec.Cmd) error {
		return cmd.Wait()
	}
)

type loginEnvGroup struct {
	mu     sync.Mutex
	pid    int
	reaped bool
}

func (g *loginEnvGroup) signal(sig syscall.Signal) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped || g.pid <= 0 {
		return
	}
	_ = killLoginEnvProcessGroup(g.pid, sig)
}

func (g *loginEnvGroup) signalIfAlive(p *os.Process, sig syscall.Signal) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped || g.pid <= 0 {
		return
	}
	if p != nil && errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone) {
		return
	}
	_ = killLoginEnvProcessGroup(g.pid, sig)
}

func (g *loginEnvGroup) finishAndRelease(sendSignal bool, sig syscall.Signal) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.reaped {
		if sendSignal && g.pid > 0 {
			_ = killLoginEnvProcessGroup(g.pid, sig)
		}
		g.reaped = true
	}
}

func (s *Snapshot) capture() ([]string, error) {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	user := os.Getenv("USER")
	if user == "" {
		user = os.Getenv("LOGNAME")
	}
	path := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	if runtime.GOOS == "darwin" {
		path = "/usr/bin:/bin:/usr/sbin:/sbin" // /etc/zprofile's path_helper adds the rest
	}
	quoted := "'" + strings.ReplaceAll(s.Exe, "'", `'\''`) + "'"
	cmd := exec.Command(s.Shell, "-i", "-l", "-c", "exec "+quoted+" _env")
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "USER=" + user, "LOGNAME=" + user, "SHELL=" + s.Shell, "TERM=xterm-256color", "PATH=" + path}
	var out bytes.Buffer
	cmd.Stdout = &out
	// Its own session: no controlling terminal to read from, and the whole
	// group (what the rc files started in the foreground) ends on a timeout.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// A job the rc files left in the background keeps stdout open; the dump
	// is complete when the shell exits.
	cmd.WaitDelay = 200 * time.Millisecond
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	group := &loginEnvGroup{pid: cmd.Process.Pid}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	if hasWaitLoginEnvChildExitNoReap {
		exited := make(chan error, 1)
		go func() {
			exited <- waitLoginEnvChildExitNoReap(group.pid)
		}()
		timedOut := false
		var waitNoReapErr error
		select {
		case waitNoReapErr = <-exited:
			// What the rc files left in the background of the shell's own group
			// (`cmd &`, nohup) ends with the snapshot while the leader zombie
			// still pins PGID pid; a daemon in its own session is outside it.
			group.finishAndRelease(waitNoReapErr == nil, syscall.SIGTERM)
		case <-timer.C:
			timedOut = true
			group.signal(syscall.SIGKILL)
			waitNoReapErr = <-exited
			group.finishAndRelease(waitNoReapErr == nil, syscall.SIGKILL)
		}
		err = waitLoginEnvCmd(cmd)
		if timedOut {
			return nil, fmt.Errorf("登录 shell %s 在 %s 内没有结束", filepath.Base(s.Shell), timeout)
		}
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil
		}
	} else {
		done := make(chan error, 1)
		go func() {
			werr := waitLoginEnvCmd(cmd)
			group.finishAndRelease(false, 0)
			done <- werr
		}()
		select {
		case err = <-done:
			group.finishAndRelease(false, 0)
			if errors.Is(err, exec.ErrWaitDelay) {
				err = nil
			}
		case <-timer.C:
			group.signalIfAlive(cmd.Process, syscall.SIGKILL)
			<-done
			group.finishAndRelease(false, 0)
			return nil, fmt.Errorf("登录 shell %s 在 %s 内没有结束", filepath.Base(s.Shell), timeout)
		}
	}
	i := bytes.LastIndex(out.Bytes(), []byte(marker))
	if i < 0 {
		if err == nil {
			err = errors.New("没有输出环境")
		}
		return nil, fmt.Errorf("登录 shell %s：%w", filepath.Base(s.Shell), err)
	}
	var env []string
	for _, e := range strings.Split(out.String()[i+len(marker):], "\x00") {
		key, _, ok := strings.Cut(e, "=")
		if ok && key != "" && !volatile[key] {
			env = append(env, e)
		}
	}
	return env, nil
}

// Peek copies the latest successful capture, even when stale, without
// refreshing it or calling OnEnv. A cold snapshot stays unavailable.
func (s *Snapshot) Peek() ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.last...), s.last != nil
}

// Last is the latest environment Get produced, without running the shell;
// false when there is none. A later failed run (a slow rc under load) does
// not erase it. Readers on a request path use it; when the
// result is older than MaxAge or a startup file changed, a refresh starts in
// the background for the next reader.
func (s *Snapshot) Last() ([]string, bool) {
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	maxAge := s.MaxAge
	if maxAge <= 0 {
		maxAge = 60 * time.Second
	}
	key := s.stamp()
	s.mu.Lock()
	env, stale := s.last, s.running == nil && (key != s.key || now().Sub(s.at) >= maxAge)
	s.mu.Unlock()
	if stale {
		go s.Get()
	}
	return env, env != nil
}
