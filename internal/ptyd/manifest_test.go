package ptyd

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// daemonAt runs a daemon process (this test binary) on a given socket.
func daemonAt(t *testing.T, socket string, env ...string) (*Client, *exec.Cmd) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	home := filepath.Join(filepath.Dir(filepath.Dir(socket)), "home")
	hcSocket := filepath.Join(filepath.Dir(socket), "hc.sock")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(os.Environ(), "LOOM_PTYD_TEST_SOCKET="+socket, "ARGO_HC_SOCKET="+hcSocket, "HOME="+home, "XDG_STATE_HOME="+home+"/.state", "XDG_CONFIG_HOME="+home+"/.config", "XDG_CACHE_HOME="+home+"/.cache")
	cmd.Env = append(cmd.Env, env...)
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Signal(syscall.SIGKILL)
		cmd.Wait()
		stopTestHCSocket(hcSocket)
	})
	c := &Client{Socket: socket}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if pid, err := c.Ping(); err == nil && pid == cmd.Process.Pid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon did not start")
		}
	}
	return c, cmd
}

// waitManifest polls the live list until cond holds.
func waitManifest(t *testing.T, p RestorePaths, what string, cond func([]ManifestEntry) bool) []ManifestEntry {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f, err := readManifest(p.Manifest)
		if err == nil && cond(f.Terminals) {
			return f.Terminals
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal list never got %s: %+v (%v)", what, f.Terminals, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func ids(list []ManifestEntry) string {
	var out []string
	for _, e := range list {
		out = append(out, e.ID)
	}
	return strings.Join(out, ",")
}

func compact(raw json.RawMessage) string {
	var b strings.Builder
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return "invalid"
	}
	out, _ := json.Marshal(v)
	b.Write(out)
	return b.String()
}

func gone(pid int) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if !alive(pid) {
			return true
		}
	}
	return false
}

// The whole-machine restart: ptyd is killed with SIGKILL and every process
// it started is gone too. The next ptyd offers exactly the terminals that
// had not ended by themselves, with what is needed to reopen them.
func TestTerminalsLeftOpenByAKilledPtydAreOffered(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	socket := filepath.Join(dir, "state", SocketName)
	p := PathsFor(socket)
	work := filepath.Join(dir, "work")
	sub := filepath.Join(work, "sub")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is needed for the OSC 7 cwd")
	}
	c, daemon := daemonAt(t, socket, "LOOM_PTYD_TEST_SHELL="+bash)

	shell, err := c.Create(CreateSpec{WS: "w1", CWD: work, Context: "root:/w", Title: "build"})
	if err != nil {
		t.Fatal(err)
	}
	agentMeta := json.RawMessage(`{"run":"20261031-120000-abcd","profile":"Claude","engine":"claude"}`)
	agent, err := c.Create(CreateSpec{WS: "w1", CWD: work, Command: []string{"sleep", "600"}, Agent: agentMeta, Context: "task:x"})
	if err != nil {
		t.Fatal(err)
	}
	exited, err := c.Create(CreateSpec{WS: "w1", CWD: work, Command: []string{"sh", "-c", "exit 0"}})
	if err != nil {
		t.Fatal(err)
	}
	closed, err := c.Create(CreateSpec{WS: "w1", CWD: work, Command: []string{"sleep", "600"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Kill(closed.ID); err != nil {
		t.Fatal(err)
	}
	// cd in the shell: the list follows the shell's OSC 7 directory.
	if err := c.Input(shell.ID, []byte("cd sub\n")); err != nil {
		t.Fatal(err)
	}
	live := waitManifest(t, p, "the two open terminals with the new cwd", func(list []ManifestEntry) bool {
		return ids(list) == shell.ID+","+agent.ID && list[0].CwdNow == sub
	})
	for _, e := range live {
		if e.ID == exited.ID || e.ID == closed.ID {
			t.Fatalf("a terminal that ended normally is listed: %+v", e)
		}
	}
	if info, err := os.Stat(p.Manifest); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("terminal list mode: %v %v", info, err)
	}

	// Power cut: SIGKILL ptyd, then everything it started.
	if err := daemon.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	daemon.Wait()
	for _, pid := range []int{shell.PID, agent.PID} {
		syscall.Kill(-pid, syscall.SIGKILL)
		if !gone(pid) {
			t.Fatalf("process %d survived", pid)
		}
	}

	c2, second := daemonAt(t, socket)
	list, err := c2.List()
	if err != nil || len(list) != 0 {
		t.Fatalf("the new ptyd must start empty: %v %v", list, err)
	}
	pending, err := Restorable(p)
	if err != nil {
		t.Fatal(err)
	}
	if ids(pending) != shell.ID+","+agent.ID {
		t.Fatalf("offered %s, want %s,%s", ids(pending), shell.ID, agent.ID)
	}
	s, a := pending[0], pending[1]
	if s.WS != "w1" || s.Context != "root:/w" || s.CWD != work || s.CwdNow != sub || s.Title != "build" || !s.Pinned || len(s.Agent) != 0 {
		t.Fatalf("shell entry: %+v", s)
	}
	if a.Context != "task:x" || compact(a.Agent) != compact(agentMeta) || a.Pinned {
		t.Fatalf("agent entry: %+v", a)
	}
	if _, err := os.Stat(p.Manifest); !os.IsNotExist(err) {
		t.Fatalf("the claimed list must be gone: %v", err)
	}
	if info, err := os.Stat(p.Restore); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("restore list mode: %v %v", info, err)
	}

	// Another crash before the user acted: still offered once, not twice.
	second.Process.Signal(syscall.SIGKILL)
	second.Wait()
	daemonAt(t, socket)
	if pending, err = Restorable(p); err != nil || ids(pending) != shell.ID+","+agent.ID {
		t.Fatalf("after a second crash: %s %v", ids(pending), err)
	}

	if err := UpdateRestorable(p, func([]ManifestEntry) []ManifestEntry { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.Restore); !os.IsNotExist(err) {
		t.Fatalf("an empty restore list removes the file: %v", err)
	}
}

// A shutdown of ptyd (SIGTERM at reboot, Close) ends its terminals but does
// not count as them ending: the list stays for the next start.
func TestShutdownKeepsTheList(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	socket := filepath.Join(dir, "state", SocketName)
	p := PathsFor(socket)
	s := NewServer()
	s.loginArgv = []string{"/bin/sh"}
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	term, err := s.create(CreateSpec{WS: "w1", CWD: dir, Command: []string{"sleep", "600"}})
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	waitManifest(t, p, "the terminal", func(list []ManifestEntry) bool { return ids(list) == term.meta.ID })
	s.Close()
	// Close stops the manifest writer; the last write already holds the list.
	f, err := readManifest(p.Manifest)
	if err != nil || ids(f.Terminals) != term.meta.ID {
		t.Fatalf("after shutdown the list is %+v (%v)", f.Terminals, err)
	}

	s2 := NewServer()
	if err := s2.Listen(socket); err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	pending, err := Restorable(p)
	if err != nil || ids(pending) != term.meta.ID {
		t.Fatalf("offered %s (%v)", ids(pending), err)
	}
}

// A child forked while the daemon lock is open inherits its open file
// description until it execs (O_CLOEXEC closes it then). That transient
// reference must not make a restarted daemon think another one still serves
// the socket after the previous daemon closed its own descriptor.
func TestListenWaitsForAnInheritedLockDescriptor(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	socket := filepath.Join(dir, "state", SocketName)
	s := NewServer()
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	child := exec.Command("/bin/sh", "-c", "sleep 0.3")
	child.ExtraFiles = []*os.File{s.lockFile} // same description; no CLOEXEC on the child's copy
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Wait()
	s.Close()
	s2 := NewServer()
	if err := s2.Listen(socket); err != nil {
		t.Fatalf("restart while an inherited lock descriptor is alive: %v", err)
	}
	s2.Close()
}

func TestBrokenListIsSetAsideNotOffered(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	socket := filepath.Join(dir, "state", SocketName)
	p := PathsFor(socket)
	if err := os.MkdirAll(filepath.Dir(socket), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.Manifest, []byte(`{"version":1,"terminals":[{"id":`), 0600); err != nil {
		t.Fatal(err)
	}
	s := NewServer()
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if pending, err := Restorable(p); err != nil || len(pending) != 0 {
		t.Fatalf("offered %+v (%v)", pending, err)
	}
	if _, err := os.Stat(p.Manifest + ".bad"); err != nil {
		t.Fatalf("broken list not kept aside: %v", err)
	}
}

func TestPathsFor(t *testing.T) {
	t.Parallel()
	p := PathsFor("/s/loom/ptyd-v1.sock")
	if p.Manifest != "/s/loom/ptyd-v1-terminals.json" || p.Restore != "/s/loom/ptyd-v1-restore.json" || p.Lock != "/s/loom/ptyd-v1-restore.lock" {
		t.Fatalf("%+v", p)
	}
}

func TestWriteManifestSkipsUnchangedAndTieBreaksDeterministically(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	paths := PathsFor(filepath.Join(dir, SocketName))
	s := NewServer()
	p := &persister{paths: paths, kick: make(chan struct{}, 1)}

	created := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	t1 := &terminal{
		server: s,
		meta:   Info{ID: "t-b", WS: "w1", CWD: dir, Title: "one", Alive: true, Created: created},
		cwd:    cwdLookup{proc: func(int) string { return dir }},
	}
	t2 := &terminal{
		server: s,
		meta:   Info{ID: "t-a", WS: "w1", CWD: dir, Title: "two", Alive: true, Created: created},
		cwd:    cwdLookup{proc: func(int) string { return dir }},
	}
	s.terms[t1.meta.ID] = t1
	s.terms[t2.meta.ID] = t2

	if err := s.writeManifest(p); err != nil {
		t.Fatalf("first writeManifest: %v", err)
	}
	f, err := readManifest(paths.Manifest)
	if err != nil {
		t.Fatalf("readManifest: %v", err)
	}
	if ids(f.Terminals) != "t-a,t-b" {
		t.Fatalf("order = %s, want t-a,t-b", ids(f.Terminals))
	}

	oldTime := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(paths.Manifest, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(paths.Manifest)
	if err != nil {
		t.Fatal(err)
	}

	// Repeated writes with identical entries (including equal Created timestamps)
	// must skip writeAtomic completely.
	for i := 0; i < 20; i++ {
		if err := s.writeManifest(p); err != nil {
			t.Fatalf("repeat %d: %v", i, err)
		}
	}
	after, err := os.Stat(paths.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || !after.ModTime().Equal(oldTime) {
		t.Fatalf("unchanged manifest was rewritten: same=%v mtime=%v want %v", os.SameFile(before, after), after.ModTime(), oldTime)
	}

	// Mutating a terminal causes the next writeManifest to rewrite disk.
	t1.mu.Lock()
	t1.meta.Title = "updated"
	t1.mu.Unlock()
	if err := s.writeManifest(p); err != nil {
		t.Fatalf("changed writeManifest: %v", err)
	}
	rewritten, err := os.Stat(paths.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, rewritten) {
		t.Fatal("changed manifest was not rewritten")
	}
	f, err = readManifest(paths.Manifest)
	if err != nil || len(f.Terminals) != 2 || f.Terminals[1].Title != "updated" {
		t.Fatalf("rewritten manifest: %+v (%v)", f.Terminals, err)
	}
}

func TestLiveEntriesSkipsExternalAndDeadTerminalCwdProbes(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	s := NewServer()

	var skippedProbes atomic.Int32
	ext := &terminal{
		server: s,
		meta:   Info{ID: "ext-1", WS: "w1", CWD: dir, Alive: true, External: true, Created: time.Now().UTC()},
		cwd: cwdLookup{proc: func(int) string {
			skippedProbes.Add(1)
			return dir
		}},
	}
	dead := &terminal{
		server: s,
		meta:   Info{ID: "dead-1", WS: "w1", CWD: dir, Alive: false, Created: time.Now().UTC()},
		cwd: cwdLookup{proc: func(int) string {
			skippedProbes.Add(1)
			return dir
		}},
	}
	live := &terminal{
		server: s,
		meta:   Info{ID: "live-1", WS: "w1", CWD: dir, Alive: true, Created: time.Now().UTC()},
		cwd:    cwdLookup{proc: func(int) string { return dir }},
	}
	s.terms[ext.meta.ID] = ext
	s.terms[dead.meta.ID] = dead
	s.terms[live.meta.ID] = live

	entries, ok := s.liveEntries()
	if !ok {
		t.Fatal("liveEntries returned ok=false")
	}
	if ids(entries) != "live-1" {
		t.Fatalf("entries = %s, want live-1", ids(entries))
	}
	if n := skippedProbes.Load(); n != 0 {
		t.Fatalf("external/dead terminals probed cwd %d times, want 0", n)
	}
}

func TestWriteManifestErrorResetsDedupAndRetries(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	paths := PathsFor(filepath.Join(dir, SocketName))
	s := NewServer()
	p := &persister{paths: paths, kick: make(chan struct{}, 1)}

	term := &terminal{
		server: s,
		meta:   Info{ID: "t1", WS: "w1", CWD: dir, Title: "v1", Alive: true, Created: time.Now().UTC()},
		cwd:    cwdLookup{proc: func(int) string { return dir }},
	}
	s.terms[term.meta.ID] = term

	if err := s.writeManifest(p); err != nil {
		t.Fatalf("initial writeManifest: %v", err)
	}

	// Block rename by replacing the target path with a directory.
	if err := os.Remove(paths.Manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(paths.Manifest, 0700); err != nil {
		t.Fatal(err)
	}

	term.mu.Lock()
	term.meta.Title = "v2"
	term.mu.Unlock()

	if err := s.writeManifest(p); err == nil {
		t.Fatal("expected writeManifest to fail when target is a directory")
	}
	if p.written || p.lastEntries != nil {
		t.Fatalf("failed write must reset dedup state: written=%v lastEntries=%v", p.written, p.lastEntries)
	}

	// Subsequent retry with unchanged entries must still attempt write and surface error.
	if err := s.writeManifest(p); err == nil {
		t.Fatal("expected retry writeManifest to fail while target is still blocked")
	}

	// Once unblocked, retry with the same entries succeeds and persists v2.
	if err := os.Remove(paths.Manifest); err != nil {
		t.Fatal(err)
	}
	if err := s.writeManifest(p); err != nil {
		t.Fatalf("retry writeManifest after unblock: %v", err)
	}
	f, err := readManifest(paths.Manifest)
	if err != nil || len(f.Terminals) != 1 || f.Terminals[0].Title != "v2" {
		t.Fatalf("persisted after retry: %+v (%v)", f.Terminals, err)
	}
}

func TestPublishCommandFailedDoesNotKickPersist(t *testing.T) {
	t.Parallel()
	s := NewServer()
	p := &persister{kick: make(chan struct{}, 1)}
	s.persist = p

	s.publish(Event{Type: "command_failed", ID: "t1"})
	select {
	case <-p.kick:
		t.Fatal("command_failed must not kick manifest persistence")
	default:
	}

	s.publish(Event{Type: "title", ID: "t1", Title: "hi"})
	select {
	case <-p.kick:
	default:
		t.Fatal("title event must kick manifest persistence")
	}
}

func TestCreateFlushesManifestSynchronously(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	sock := filepath.Join(dir, SocketName)
	srv := NewServer()
	srv.backend = &detachTestBackend{}
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	servedDone := make(chan struct{})
	go func() {
		defer close(servedDone)
		_ = srv.Serve()
	}()
	t.Cleanup(func() {
		srv.Close()
		<-servedDone
	})

	cl := &Client{Socket: sock}
	info, err := cl.Create(CreateSpec{WS: "w1", CWD: dir, Title: "sync-create", Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// Without waiting for manifestDelay, ptyd-v1-terminals.json must already record
	// the newly created terminal with this daemon's PID.
	f, err := readManifest(PathsFor(sock).Manifest)
	if err != nil {
		t.Fatalf("readManifest immediately after Create: %v", err)
	}
	if f.PID != os.Getpid() {
		t.Fatalf("manifest PID = %d, want %d", f.PID, os.Getpid())
	}
	if ids(f.Terminals) != info.ID {
		t.Fatalf("manifest terminals = %q, want %q", ids(f.Terminals), info.ID)
	}
}

