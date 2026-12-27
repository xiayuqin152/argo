package testisolate

// Resource ownership lives in the test harness, never in production daemon
// signal/session behaviour. The short-lived re-exec watcher survives its
// owner's process group and sees EOF when even SIGKILL closes the owner pipe.
import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/procid"
)

const maxTestHCSocketLen = 70

const resourceOwnerEnv = "ARGO_GO_TEST_OWNER"
const resourceScopeEnv = "ARGO_GO_TEST_SCOPE"
const resourceWatcherEnv = "ARGO_GO_TEST_WATCHER"
const resourceReceiptEnv = "ARGO_TEST_RESOURCE_RECEIPT"

type processIdentity struct {
	PID   int
	UID   uint32
	Start string
	Boot  string
}

var bootIdentity = sync.OnceValue(func() string {
	if runtime.GOOS != "linux" {
		// Darwin's native start token is an absolute timeval. This watcher
		// never resumes a journal across a machine restart.
		return ""
	}
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
})

func identify(pid int) processIdentity {
	var p procid.Info
	var ok bool
	if runtime.GOOS == "linux" {
		p, ok = procid.Read(pid, nil)
	} else {
		p, ok = procid.Stat(pid)
	}
	if !ok || p.Zombie || p.UID != uint32(os.Getuid()) || p.Start == "" {
		return processIdentity{}
	}
	return processIdentity{PID: pid, UID: p.UID, Start: p.Start, Boot: bootIdentity()}
}

func signalProcess(p processIdentity, sig syscall.Signal) error {
	if p.Start == "" || p != identify(p.PID) {
		return nil // exited or reused; never signal its replacement
	}
	if err := syscall.Kill(p.PID, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("signal owned pid %d/%s: %w", p.PID, p.Start, err)
	}
	return nil
}

func resourcePIDs() ([]int, error) {
	if runtime.GOOS == "linux" {
		list, ok := procid.PIDs()
		if !ok {
			return nil, errors.New("list test resource processes")
		}
		return list.PIDs, nil
	}
	// procid's optimized procfs listing is Linux-only; Darwin still exposes
	// identity and selected environment through its native APIs.
	b, err := exec.Command("/bin/ps", "-axo", "pid=").Output()
	if err != nil {
		return nil, err
	}
	var result []int
	for _, field := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			return nil, err
		}
		result = append(result, pid)
	}
	return result, nil
}

type procMeta struct {
	id   processIdentity
	ppid int
	pgid int
}

func readProcMeta(pid int) (procMeta, bool) {
	var p procid.Info
	var ok bool
	if runtime.GOOS == "linux" {
		p, ok = procid.Read(pid, nil)
	} else {
		p, ok = procid.Stat(pid)
	}
	if !ok || p.Zombie || p.UID != uint32(os.Getuid()) || p.Start == "" {
		return procMeta{}, false
	}
	return procMeta{
		id:   processIdentity{PID: pid, UID: p.UID, Start: p.Start, Boot: bootIdentity()},
		ppid: p.PPID,
		pgid: p.PGID,
	}, true
}

// During live observation a process started before the test cannot have
// inherited its private environment. Keep same-tick processes and recheck
// every newer process. An exec can change markers without changing the PID.
type liveProcessScan struct {
	ownerStart uint64
	lastPID    int
	older      map[int]bool
}

func newLiveProcessScan(owner processIdentity) *liveProcessScan {
	if runtime.GOOS != "linux" {
		return nil
	}
	start, err := strconv.ParseUint(owner.Start, 10, 64)
	if err != nil {
		return nil
	}
	return &liveProcessScan{ownerStart: start, older: map[int]bool{}}
}

func (s *liveProcessScan) advance(last int, ok bool) {
	// Linux allocates PIDs cyclically. Only remember slots behind the
	// allocation cursor, and forget them on wrap or loss of the cursor.
	if !ok {
		last = 0
	}
	if last < s.lastPID {
		clear(s.older)
	}
	s.lastPID = last
}

func (s *liveProcessScan) predatesOwner(p processIdentity) bool {
	start, err := strconv.ParseUint(p.Start, 10, 64)
	if err != nil || start >= s.ownerStart {
		return false
	}
	if p.PID <= s.lastPID {
		s.older[p.PID] = true
	}
	return true
}

func ownedProcesses(key, value string, excluded map[int]bool) (map[int]processIdentity, error) {
	return collectOwnedProcesses(key, value, nil, nil, excluded, nil)
}

func collectOwnedProcesses(key, value string, hcSockets []string, known map[int]processIdentity, excluded map[int]bool, live *liveProcessScan) (map[int]processIdentity, error) {
	pids, err := resourcePIDs()
	if err != nil {
		return nil, err
	}
	size := len(pids)
	if live != nil {
		live.advance(procid.LastPID())
		size = 0 // Most processes predate the owner.
	}
	snapshot := make(map[int]procMeta, size)
	for _, pid := range pids {
		if excluded[pid] || (live != nil && live.older[pid]) {
			continue
		}
		if m, ok := readProcMeta(pid); ok && (live == nil || !live.predatesOwner(m.id)) {
			snapshot[pid] = m
		}
	}

	isWatcher := func(id processIdentity) bool {
		env, ok := procid.Env(id.PID, id.Start, resourceWatcherEnv)
		return ok && env[resourceWatcherEnv] != ""
	}

	result := map[int]processIdentity{}
	for pid, p := range known {
		if excluded[pid] {
			continue
		}
		if m, ok := snapshot[pid]; ok && m.id == p && !isWatcher(p) {
			result[pid] = p
		}
	}

	for pid, m := range snapshot {
		if _, already := result[pid]; already {
			continue
		}
		env, ok := procid.Env(pid, m.id.Start, key, resourceWatcherEnv, "HC_SOCKET", "ARGO_HC_SOCKET")
		if !ok || env[resourceWatcherEnv] != "" {
			continue
		}
		matched := (key != "" && value != "" && env[key] == value)
		if !matched && len(hcSockets) > 0 {
			if (env["HC_SOCKET"] != "" && slices.Contains(hcSockets, env["HC_SOCKET"])) ||
				(env["ARGO_HC_SOCKET"] != "" && slices.Contains(hcSockets, env["ARGO_HC_SOCKET"])) {
				matched = true
			}
		}
		if matched && m.id == identify(pid) {
			result[pid] = m.id
		}
	}

	// Transitively include child processes and members of private process groups
	// whose group leader is already owned, so children that scrub their environment
	// or herdr-core serve/hold descendants in the test scope can never leak.
	for {
		changed := false
		privateGroups := map[int]processIdentity{}
		for pid, p := range result {
			if m, ok := snapshot[pid]; ok && m.pgid == pid {
				privateGroups[pid] = p
			}
		}
		for pid, m := range snapshot {
			if _, already := result[pid]; already {
				continue
			}
			parentOwned := false
			if parent, ok := result[m.ppid]; ok && parent == identify(m.ppid) {
				parentOwned = true
			}
			groupOwned := false
			if leader, ok := privateGroups[m.pgid]; ok && leader == identify(m.pgid) {
				groupOwned = true
			}
			if (parentOwned || groupOwned) && !isWatcher(m.id) && m.id == identify(pid) {
				result[pid] = m.id
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return result, nil
}

func stopProcesses(key, value string, known map[int]processIdentity, excluded map[int]bool) error {
	return stopProcessesWithSockets(key, value, nil, known, excluded)
}

func stopProcessesWithSockets(key, value string, hcSockets []string, known map[int]processIdentity, excluded map[int]bool) error {
	if known == nil {
		known = map[int]processIdentity{}
	}
	var failures []error
	start := time.Now()
	empty := 0
	for {
		found, err := collectOwnedProcesses(key, value, hcSockets, known, excluded, nil)
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		for pid, p := range found {
			known[pid] = p
		}
		for pid, p := range known {
			if p != identify(pid) {
				delete(known, pid)
			}
		}
		if len(known) == 0 {
			empty++
			if empty == 2 {
				return errors.Join(failures...)
			}
		} else {
			empty = 0
		}
		if time.Since(start) > 5*time.Second {
			return errors.Join(append(failures, fmt.Errorf("owned processes did not exit: %+v", known))...)
		}
		sig := syscall.SIGTERM
		if time.Since(start) >= 500*time.Millisecond {
			sig = syscall.SIGKILL
		}
		for _, p := range known {
			if err := signalProcess(p, sig); err != nil {
				failures = append(failures, err)
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func allocShortHCSocket(preferDir string) (sockPath string, extraDir string, err error) {
	if preferDir != "" {
		cand := filepath.Join(preferDir, "hc.sock")
		if len(cand) <= maxTestHCSocketLen {
			return cand, "", nil
		}
	}
	for _, base := range []string{os.TempDir(), "/tmp"} {
		if base == "" {
			continue
		}
		realBase, rerr := filepath.EvalSymlinks(base)
		if rerr != nil {
			continue
		}
		dir, merr := os.MkdirTemp(realBase, "ahc-")
		if merr != nil {
			continue
		}
		canonical, cerr := filepath.EvalSymlinks(dir)
		if cerr != nil {
			_ = os.RemoveAll(dir)
			continue
		}
		_ = os.Chmod(canonical, 0700)
		cand := filepath.Join(canonical, "hc.sock")
		if len(cand) <= maxTestHCSocketLen {
			return cand, canonical, nil
		}
		_ = os.RemoveAll(canonical)
	}
	return "", "", fmt.Errorf("cannot allocate short ARGO_HC_SOCKET (<= %d bytes)", maxTestHCSocketLen)
}

func stopHerdrCoreSocket(sockPath string, timeout time.Duration) {
	if sockPath == "" {
		return
	}
	if _, err := os.Lstat(sockPath); err != nil {
		return
	}
	deadline := time.Now().Add(timeout)
	conn, err := net.DialTimeout("unix", sockPath, timeout)
	if err == nil {
		_ = conn.SetDeadline(deadline)
		_, _ = conn.Write([]byte("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"server.stop\",\"params\":{}}\n"))
		_, _ = bufio.NewReader(conn).ReadBytes('\n')
		_ = conn.Close()
	}
	waitEnd := time.Now().Add(500 * time.Millisecond)
	if waitEnd.After(deadline) {
		waitEnd = deadline
	}
	for time.Now().Before(waitEnd) {
		if _, err := os.Lstat(sockPath); errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
}

type resourceJournal struct {
	Owner   processIdentity
	Root    string
	Paths   []string
	Sockets []string `json:"Sockets,omitempty"`
}

type resourceReport struct {
	Owner     processIdentity
	Watcher   processIdentity
	Processes []processIdentity
	Errors    []string
}

type nestedWatcher struct {
	Process processIdentity
	Journal resourceJournal
}

func nestedWatchers(parent string) ([]nestedWatcher, error) {
	pids, err := resourcePIDs()
	if err != nil {
		return nil, err
	}
	var watchers []nestedWatcher
	for _, pid := range pids {
		p := identify(pid)
		if p.Start == "" || pid == os.Getpid() {
			continue
		}
		env, ok := procid.Env(pid, p.Start, resourceOwnerEnv, resourceWatcherEnv)
		if !ok || env[resourceOwnerEnv] != parent || env[resourceWatcherEnv] == "" {
			continue
		}
		root := env[resourceWatcherEnv]
		if err := privateResourcePath(root); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		b, err := os.ReadFile(filepath.Join(root, "owner.json"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var journal resourceJournal
		if err := json.Unmarshal(b, &journal); err != nil {
			return nil, err
		}
		if journal.Owner.UID != uint32(os.Getuid()) || journal.Owner.Boot != bootIdentity() || p != identify(pid) {
			continue
		}
		watchers = append(watchers, nestedWatcher{Process: p, Journal: journal})
	}
	return watchers, nil
}

type resourceOwner struct {
	mu      sync.Mutex
	root    string
	journal resourceJournal
	cmd     *exec.Cmd
	pipe    *os.File
	once    sync.Once
	err     error
	closing bool
	doneCh  chan struct{}
}

var activeResources *resourceOwner

func insideAllowedTemp(real string) bool {
	for _, base := range []string{os.TempDir(), "/tmp"} {
		if base == "" {
			continue
		}
		tmp, err := filepath.EvalSymlinks(base)
		if err == nil && real != tmp && inside(tmp, real) {
			return true
		}
	}
	return false
}

func privateResourcePath(root string) error {
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	if real != filepath.Clean(root) || !insideAllowedTemp(real) {
		return fmt.Errorf("resource owner is not an exact private temp directory: %q", root)
	}
	info, err := os.Stat(real)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Getuid()) || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("resource owner directory is not private: %q", root)
	}
	return nil
}

func writeJSON(path string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", b, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func startResourceOwner(root, hcSock, hcExtraDir string) (*resourceOwner, error) {
	if err := privateResourcePath(root); err != nil {
		return nil, err
	}
	if hcExtraDir != "" {
		if err := privateResourcePath(hcExtraDir); err != nil {
			return nil, err
		}
	}
	if runtime.GOOS == "linux" && bootIdentity() == "" {
		return nil, errors.New("test resource boot identity unavailable")
	}
	dir, err := os.MkdirTemp("", "argo-go-resources-")
	if err != nil {
		return nil, err
	}
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	dir = canonical
	started := false
	defer func() {
		if !started {
			os.RemoveAll(dir)
		}
	}()
	pathsList := []string{root}
	if hcExtraDir != "" {
		pathsList = append(pathsList, hcExtraDir)
	}
	var socketsList []string
	if hcSock != "" {
		socketsList = append(socketsList, hcSock)
	}
	o := &resourceOwner{
		root:    dir,
		doneCh:  make(chan struct{}),
		journal: resourceJournal{Owner: identify(os.Getpid()), Root: root, Paths: pathsList, Sockets: socketsList},
	}
	if o.journal.Owner.Start == "" {
		return nil, errors.New("test resource owner identity unavailable")
	}
	if err := writeJSON(filepath.Join(dir, "owner.json"), o.journal); err != nil {
		return nil, err
	}
	read, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	o.pipe = write
	o.cmd = exec.Command(os.Args[0])
	o.cmd.Env = append(os.Environ(), resourceWatcherEnv+"="+dir)
	o.cmd.ExtraFiles = []*os.File{read}
	o.cmd.Stderr = os.Stderr
	o.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = o.cmd.Start()
	read.Close()
	if err != nil {
		write.Close()
		os.RemoveAll(dir)
		return nil, err
	}
	if err := os.Setenv(resourceOwnerEnv, root); err != nil {
		return nil, errors.Join(err, o.close())
	}
	activeResources = o
	started = true
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		select {
		case sig := <-sigs:
			code := 128 + int(sig.(syscall.Signal))
			if err := o.close(); err != nil {
				fmt.Fprintln(os.Stderr, "test resource cleanup:", err)
				code = 1
			}
			// Processes have been stopped. Their direct parents own Cmd.Wait;
			// an interrupted parent transfers orphan Wait to the outer owner.
			os.Exit(code)
		case <-o.doneCh:
		}
		signal.Stop(sigs)
	}()
	return o, nil
}

func (o *resourceOwner) close() error {
	o.once.Do(func() {
		o.mu.Lock()
		o.closing = true
		o.mu.Unlock()
		defer close(o.doneCh)
		var failures []error
		if err := o.pipe.Close(); err != nil {
			failures = append(failures, err)
		}
		if err := o.cmd.Wait(); err != nil {
			failures = append(failures, fmt.Errorf("test resource watcher: %w", err))
		}
		var report resourceReport
		b, err := os.ReadFile(filepath.Join(o.root, "result.json"))
		if err == nil {
			err = json.Unmarshal(b, &report)
		}
		if err != nil {
			failures = append(failures, err)
		}
		for _, detail := range report.Errors {
			failures = append(failures, errors.New(detail))
		}
		if err := os.RemoveAll(o.root); err != nil {
			failures = append(failures, err)
		}
		o.err = errors.Join(failures...)
	})
	return o.err
}

// Scope is an exact fixture boundary registered before a daemon can start.
// It stops live processes; it does not replace their parents' Cmd.Wait.
// The TestMain watcher also stops them when t.Cleanup cannot run. An outer
// subreaper owns Wait for adopted descendants after a parent is killed.
type Scope struct {
	root     string
	extraDir string
	hcSocket string
}

func envLookup(env []string, key string) (string, bool) {
	prefix := key + "="
	var found string
	var ok bool
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			found = kv[len(prefix):]
			ok = true
		}
	}
	return found, ok
}

func envWithKV(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			if !replaced {
				out = append(out, prefix+value)
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

func TrackEnv(env []string, root string) ([]string, *Scope, error) {
	var err error
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, nil, err
	}
	if err := privateResourcePath(root); err != nil {
		return nil, nil, err
	}
	o := activeResources
	if o == nil {
		return nil, nil, errors.New("testisolate.Main did not establish resource ownership")
	}

	var scopeSock, extraDir string
	if cur, ok := envLookup(env, "ARGO_HC_SOCKET"); ok && cur != "" && cur != os.Getenv("ARGO_HC_SOCKET") {
		scopeSock = cur
	} else {
		scopeSock, extraDir, err = allocShortHCSocket(root)
		if err != nil {
			return nil, nil, err
		}
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closing {
		if extraDir != "" {
			_ = os.RemoveAll(extraDir)
		}
		return nil, nil, errors.New("test resource owner is closing")
	}
	o.journal.Paths = append(o.journal.Paths, root)
	if extraDir != "" {
		o.journal.Paths = append(o.journal.Paths, extraDir)
	}
	if scopeSock != "" && !slices.Contains(o.journal.Sockets, scopeSock) {
		o.journal.Sockets = append(o.journal.Sockets, scopeSock)
	}
	if err := writeJSON(filepath.Join(o.root, "owner.json"), o.journal); err != nil {
		if extraDir != "" {
			_ = os.RemoveAll(extraDir)
		}
		return nil, nil, err
	}
	if runDir, ok := envLookup(env, "XDG_RUNTIME_DIR"); !ok || strings.TrimSpace(runDir) == "" {
		defaultRun := filepath.Join(root, "run")
		if mkErr := os.MkdirAll(defaultRun, 0700); mkErr == nil {
			env = envWithKV(env, "XDG_RUNTIME_DIR", defaultRun)
		}
	}
	env = envWithKV(env, "ARGO_HC_SOCKET", scopeSock)
	env = envWithKV(env, "HC_LAUNCHD_DIRECT", "1")
	env = append(env, resourceOwnerEnv+"="+o.journal.Root, resourceScopeEnv+"="+root)
	return env, &Scope{root: root, extraDir: extraDir, hcSocket: scopeSock}, nil
}

func (s *Scope) Close() error {
	if s == nil {
		return nil
	}
	stopHerdrCoreSocket(s.hcSocket, 2*time.Second)
	var sockets []string
	if s.hcSocket != "" {
		sockets = []string{s.hcSocket}
	}
	if err := stopProcessesWithSockets(resourceScopeEnv, s.root, sockets, nil, map[int]bool{os.Getpid(): true}); err != nil {
		return err
	}
	var errs []error
	if err := os.RemoveAll(s.root); err != nil {
		errs = append(errs, err)
	}
	if s.extraDir != "" {
		if err := os.RemoveAll(s.extraDir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func runResourceWatcher(root string) int {
	if err := privateResourcePath(root); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var journal resourceJournal
	read := func() error {
		b, err := os.ReadFile(filepath.Join(root, "owner.json"))
		if err == nil {
			err = json.Unmarshal(b, &journal)
		}
		return err
	}
	if err := read(); err != nil || journal.Owner.UID != uint32(os.Getuid()) || journal.Owner.Boot != bootIdentity() {
		fmt.Fprintln(os.Stderr, "invalid resource watcher owner", err)
		return 1
	}
	excluded := map[int]bool{os.Getpid(): true, journal.Owner.PID: true}
	known := map[int]processIdentity{}
	observed := map[processIdentity]bool{}
	var failures []error
	observe := func(live *liveProcessScan) {
		found, err := collectOwnedProcesses(resourceOwnerEnv, journal.Root, journal.Sockets, known, excluded, live)
		if err != nil {
			failures = append(failures, err)
		}
		for pid, p := range found {
			known[pid], observed[p] = p, true
		}
	}
	closed := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, os.NewFile(3, "test owner lifeline"))
		closed <- err
	}()
	live := newLiveProcessScan(journal.Owner)
	for running := true; running; {
		observe(live)
		select {
		case err := <-closed:
			if err != nil {
				failures = append(failures, err)
			}
			running = false
		// Wait after the scan. A slow scan must not leave a tick pending.
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err := read(); err != nil {
		failures = append(failures, err)
	}
	observe(nil) // Always rescan the full table with the final journal.
	// Nested isolated tests have the same pipe watcher. Adopt their explicit
	// private journals before ending the owner, then await each watcher too.
	var nested []nestedWatcher
	for roots, seen := []string{journal.Root}, map[string]bool{}; len(roots) > 0; {
		current := roots[0]
		roots = roots[1:]
		if seen[current] {
			continue
		}
		seen[current] = true
		children, err := nestedWatchers(current)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		for _, child := range children {
			nested = append(nested, child)
			roots = append(roots, child.Journal.Root)
		}
	}
	for _, sock := range journal.Sockets {
		stopHerdrCoreSocket(sock, 2*time.Second)
	}
	for _, child := range nested {
		for _, sock := range child.Journal.Sockets {
			stopHerdrCoreSocket(sock, 2*time.Second)
		}
	}
	if err := stopProcessesWithSockets(resourceOwnerEnv, journal.Root, journal.Sockets, known, excluded); err != nil {
		failures = append(failures, err)
	} else {
		for _, dir := range journal.Paths {
			if err := os.RemoveAll(dir); err != nil {
				failures = append(failures, err)
			}
		}
	}
	nestedSockets := map[string][]string{}
	for _, child := range nested {
		nestedSockets[child.Journal.Root] = child.Journal.Sockets
	}
	failures = append(failures, cleanupNested(nested, nestedCleanupOps{
		stop:   func(root string) error { return stopProcessesWithSockets(resourceOwnerEnv, root, nestedSockets[root], nil, excluded) },
		wait:   waitNestedWatcher,
		remove: os.RemoveAll,
	})...)
	report := resourceReport{Owner: journal.Owner, Watcher: identify(os.Getpid())}
	for p := range observed {
		report.Processes = append(report.Processes, p)
	}
	for _, err := range failures {
		report.Errors = append(report.Errors, err.Error())
	}
	if err := writeJSON(filepath.Join(root, "result.json"), report); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if receipt := os.Getenv(resourceReceiptEnv); receipt != "" {
		if err := writeJSON(receipt, report); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	if len(failures) > 0 {
		fmt.Fprintln(os.Stderr, errors.Join(failures...))
		return 1
	}
	return 0
}

// The operations are explicit so failure branches can be verified without
// creating uninterruptible processes on the host.
type nestedCleanupOps struct {
	stop   func(string) error
	wait   func(processIdentity) error
	remove func(string) error
}

func waitNestedWatcher(p processIdentity) error {
	for deadline := time.Now().Add(10 * time.Second); identify(p.PID) == p; time.Sleep(25 * time.Millisecond) {
		if time.Now().After(deadline) {
			return fmt.Errorf("nested resource watcher did not exit: %d", p.PID)
		}
	}
	return nil
}

func cleanupNested(nested []nestedWatcher, ops nestedCleanupOps) []error {
	var failures []error
	for _, child := range nested {
		stopped, exited := true, true
		if err := ops.stop(child.Journal.Root); err != nil {
			stopped = false
			failures = append(failures, err)
		}
		if err := ops.wait(child.Process); err != nil {
			exited = false
			failures = append(failures, err)
		}
		if !stopped || !exited {
			continue
		}
		for _, dir := range child.Journal.Paths {
			if err := ops.remove(dir); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return failures
}
