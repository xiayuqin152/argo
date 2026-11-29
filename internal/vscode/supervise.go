package vscode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"loom/internal/hostenv"
	"loom/internal/logrotate"
	"loom/internal/procsig"
	vscodeext "loom/vscode-ext"
)

// ErrSupervisorRunning is returned by Supervise when another supervisor
// holds the pid lock.
var ErrSupervisorRunning = errors.New("VS Code 守护进程已在运行")

// Restart backoff of a server that exits on its own.
const (
	backoffMin    = time.Second
	backoffMax    = 30 * time.Second
	healthyUptime = time.Minute
	stopGrace     = 5 * time.Second
)

// Default settings come from loom-bridge's contributes.configurationDefaults
// (api.md v1.10): no settings file is written, so whatever the user sets wins.

// serverArgs is the one authoritative Linux openvscode-server argv.
func serverArgs(l Layout) []string {
	return []string{
		"--socket-path", l.ServerSocket,
		"--without-connection-token",
		"--server-base-path", "/vscode",
		"--server-data-dir", l.ServerData,
		"--user-data-dir", l.UserData,
		"--extensions-dir", l.Extensions,
		"--accept-server-license-terms",
		"--telemetry-level", "off",
		"--disable-workspace-trust",
	}
}

// serverCommand returns the executable and argv. Linux runs node with
// out/server-main.js.
func serverCommand(l Layout) (string, []string) {
	return filepath.Join(l.Install, "node"), append([]string{filepath.Join(l.Install, "out", "server-main.js")}, serverArgs(l)...)
}

// serverEnv is this process's environment without what launched loomd
// (hostenv: the terminal, including VSCODE_* that would make the server
// think it runs inside another VS Code, ELECTRON_*, the agent session) and
// NODE_OPTIONS, plus the bridge.
func serverEnv(l Layout) []string {
	var env []string
	for _, kv := range hostenv.Strip(os.Environ()) {
		name, _, _ := strings.Cut(kv, "=")
		if name == "NODE_OPTIONS" ||
			name == "LOOM_BRIDGE_SOCKET" || name == "LOOM_PTYD_SOCKET" || name == "LOOM_CONTROL_SOCKET" || name == supervisorTestEnv {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "LOOM_BRIDGE_SOCKET="+l.BridgeSocket,
		"LOOM_PTYD_SOCKET="+l.PTYDSocket,
		"LOOM_CONTROL_SOCKET="+l.ControlSocket)
}

// supervisorTestEnv lets the package tests run Supervise in a child.
const supervisorTestEnv = "LOOM_VSCODE_TEST_SUPERVISE"

// lockPIDFile takes the supervisor lock without waiting and records pid.
func lockPIDFile(l Layout) (*os.File, error) {
	f, err := os.OpenFile(l.PIDFile, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, ErrSupervisorRunning
	}
	if err := f.Truncate(0); err != nil {
		f.Close()
		return nil, err
	}
	if _, err := f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// supervisorPID returns the pid of the running supervisor, or 0.
func supervisorPID(l Layout) int {
	f, err := os.OpenFile(l.PIDFile, os.O_RDONLY, 0)
	if err != nil {
		return 0
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err == nil {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return 0 // nobody holds it
	}
	b := make([]byte, 32)
	n, _ := f.ReadAt(b, 0)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b[:n])))
	return pid
}

// SupervisorPID reports the pid of the running supervisor (0 when it is not
// running) without the socket probes GetStatus does. Callers use it to read
// the process tree's RSS (docs/api.md v1.26).
func SupervisorPID(l Layout) int { return supervisorPID(l) }

// bridgeManifest is the parsed loom-bridge package.json.
type bridgeManifest struct {
	Name      string `json:"name"`
	Publisher string `json:"publisher"`
	Version   string `json:"version"`
}

func (m bridgeManifest) id() string { return m.Publisher + "." + m.Name }

// installExtension copies the embedded loom-bridge into the extensions
// directory and registers it in extensions.json, replacing older versions.
// With the same manifest, extensions.json stays untouched even while the
// server runs; a startup upgrade reloads the extension hosts afterwards.
func installExtension(l Layout) error {
	return installExtensionFS(l.Extensions, embeddedBridge(), "loom-bridge")
}

func embeddedBridge() fs.FS { return vscodeext.LoomBridge }

func installExtensionFS(extDir string, src fs.FS, root string) error {
	m, err := extensionManifest(src, root)
	if err != nil {
		return err
	}
	folder := m.id() + "-" + m.Version
	dest := filepath.Join(extDir, folder)
	// Remove other versions of this extension.
	entries, err := os.ReadDir(extDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), m.id()+"-") && e.Name() != folder {
			if err := os.RemoveAll(filepath.Join(extDir, e.Name())); err != nil {
				return err
			}
		}
	}
	files, err := extensionFiles(src, root)
	if err != nil {
		return err
	}
	// Remove stale files at any depth, empty obsolete directories and old
	// symlinks before copying. Never traverse a destination symlink when a
	// new module needs a directory at that path.
	if info, err := os.Lstat(dest); err == nil && !info.IsDir() {
		if err := os.RemoveAll(dest); err != nil {
			return err
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(dest, 0700); err != nil {
		return err
	}
	wanted := map[string]bool{".": true} // true = directory; false = file
	for _, name := range files {
		wanted[name] = false
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			wanted[dir] = true
		}
	}
	if err := fs.WalkDir(os.DirFS(dest), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if dir, ok := wanted[name]; ok && dir == d.IsDir() && (dir || d.Type().IsRegular()) {
			return nil
		}
		if err := os.RemoveAll(filepath.Join(dest, filepath.FromSlash(name))); err != nil {
			return err
		}
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	}); err != nil {
		return err
	}
	for _, name := range files {
		b, err := fs.ReadFile(src, path.Join(root, name))
		if err != nil {
			return err
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		if old, err := os.ReadFile(target); err == nil && bytes.Equal(old, b) {
			continue
		}
		if err := writeFileAtomic(target, b, 0600); err != nil {
			return err
		}
	}
	return registerExtension(extDir, m, folder, dest)
}

// registerExtension updates extensions.json, the list the server loads
// extensions from, keeping every other entry as it is.
func registerExtension(extDir string, m bridgeManifest, folder, dest string) error {
	file := filepath.Join(extDir, "extensions.json")
	var list []map[string]any
	if b, err := os.ReadFile(file); err == nil {
		if err := json.Unmarshal(b, &list); err != nil {
			return fmt.Errorf("%s 不是合法的 JSON：%w", file, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	kept := list[:0]
	for _, e := range list {
		if ident, ok := e["identifier"].(map[string]any); ok {
			if id, _ := ident["id"].(string); strings.EqualFold(id, m.id()) {
				continue
			}
		}
		kept = append(kept, e)
	}
	kept = append(kept, map[string]any{
		"identifier":       map[string]any{"id": m.id()},
		"version":          m.Version,
		"location":         map[string]any{"$mid": 1, "path": dest, "scheme": "file"},
		"relativeLocation": folder,
		"metadata":         map[string]any{"source": "resource", "installedTimestamp": time.Now().UnixMilli()},
	})
	b, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(file); err == nil && registeredSame(old, m, dest) {
		return nil
	}
	return writeFileAtomic(file, b, 0600)
}

// registeredSame reports whether extensions.json already registers this
// version at dest, so an unchanged install leaves the file alone.
func registeredSame(raw []byte, m bridgeManifest, dest string) bool {
	var list []struct {
		Identifier struct {
			ID string `json:"id"`
		} `json:"identifier"`
		Version  string `json:"version"`
		Location struct {
			Path string `json:"path"`
		} `json:"location"`
	}
	if json.Unmarshal(raw, &list) != nil {
		return false
	}
	n := 0
	ok := false
	for _, e := range list {
		if strings.EqualFold(e.Identifier.ID, m.id()) {
			n++
			ok = e.Version == m.Version && e.Location.Path == dest
		}
	}
	return n == 1 && ok
}

// writeFileAtomic writes via a temporary file in the same directory and
// renames it over path.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// Supervise runs openvscode-server in the foreground until SIGTERM/SIGINT
// and restarts it with backoff when it exits on its own. It holds the
// supervisor pid lock for its whole life; with another supervisor running
// it returns ErrSupervisorRunning. Manager starts it detached (setsid) as
// `loomd vscode _supervise`, so it outlives loomd restarts.
func Supervise(l Layout) error {
	if !l.Ready() {
		return fmt.Errorf("%s 尚未安装或不完整：%s", l.ServerName(), l.InstallHint())
	}
	if err := l.prepareState(); err != nil {
		return err
	}
	if err := l.prepareData(); err != nil {
		return err
	}
	if !l.Ready() {
		return fmt.Errorf("%s 尚未完成安装：%s", l.ServerName(), l.InstallHint())
	}
	lock, err := lockPIDFile(l)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := installExtension(l); err != nil {
		return fmt.Errorf("安装 loom-bridge：%w", err)
	}
	// The official Simplified Chinese pack is mandatory before the server starts.
	if _, err := EnsureLocale(context.Background(), l, nil); err != nil {
		return fmt.Errorf("准备简体中文语言包：%w", err)
	}
	// vscode.log rotates by size (api.md v1.22 #15): the supervisor's own
	// output follows the log, and node writes through a pipe into it.
	var out io.Writer = os.Stdout
	if w, err := logrotate.TakeOverIfStderr(l.LogFile, logrotate.Options{}); err != nil {
		return err
	} else if w != nil {
		defer w.Close()
		out = w.Sink()
	}
	procsig.Absorb(syscall.SIGHUP, syscall.SIGPIPE)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(stop)

	backoff := backoffMin
	for {
		// Holding the lock, any socket file left is stale.
		if err := os.Remove(l.ServerSocket); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		// Run node directly (what the official launcher does) so the process
		// group is the server itself, not a wrapping shell.
		bin, args := serverCommand(l)
		cmd := exec.Command(bin, args...)
		cmd.Env = serverEnv(l)
		if home, err := os.UserHomeDir(); err == nil {
			cmd.Dir = home
		}
		cmd.Stdout, cmd.Stderr = out, out
		// Leftover children that keep the pipe must not hold up Wait (the
		// group is killed after it returns).
		cmd.WaitDelay = 2 * time.Second
		// Own process group so the whole server tree can be stopped; the
		// server also dies with this supervisor.
		cmd.SysProcAttr = serverProcAttr()
		started := time.Now()
		if err := cmd.Start(); err != nil {
			return err
		}
		pid := cmd.Process.Pid
		log.Printf("%s %d started", l.ServerName(), pid)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		go restrictSocket(l.ServerSocket, started)
		select {
		case <-stop:
			stopGroup(pid, done)
			os.Remove(l.ServerSocket)
			return nil
		case err := <-done:
			log.Printf("%s exited: %v", l.ServerName(), err)
			syscall.Kill(-pid, syscall.SIGKILL) // leftover children
		}
		if time.Since(started) >= healthyUptime {
			backoff = backoffMin
		}
		log.Printf("restarting in %s", backoff)
		select {
		case <-stop:
			os.Remove(l.ServerSocket)
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, backoffMax)
	}
}

// restrictSocket makes the server socket 0600 once node has created it
// (node uses the umask). The 0700 directory already keeps other users
// out; this is a second fence.
func restrictSocket(socket string, since time.Time) {
	for time.Since(since) < time.Minute {
		if info, err := os.Lstat(socket); err == nil && info.Mode()&os.ModeSocket != 0 && info.ModTime().After(since.Add(-time.Second)) {
			os.Chmod(socket, 0600)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// stopGroup ends the server's process group: SIGTERM, then SIGKILL.
func stopGroup(pgid int, done <-chan error) {
	syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(stopGrace):
		syscall.Kill(-pgid, syscall.SIGKILL)
		<-done
	}
	syscall.Kill(-pgid, syscall.SIGKILL)
}

// StopServer stops the running supervisor (and with it the server) and
// waits until it has exited. It is a no-op when none runs.
func StopServer(l Layout, timeout time.Duration) error {
	pid := supervisorPID(l)
	if pid <= 0 {
		return nil
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if supervisorPID(l) == 0 {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("VS Code 守护进程 %d 未在 %s 内退出", pid, timeout)
}
