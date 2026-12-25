package providers

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/procid"
	"loom/internal/userscope"
)

// ProcessStart identifies a process across PID reuse without inspecting its
// environment or command line. Linux reads the start tick from
// /proc/<pid>/stat; Darwin reads kern.proc.pid's start time (sec/usec).
func ProcessStart(pid int) string { return procid.Start(pid) }

// ProcessCWDForStart reads cwd from one observation and returns it only when
// the process is still the same incarnation as start. It never mixes a cwd
// read with a different pid/start observation.
func ProcessCWDForStart(pid int, start string) string {
	observed, cwd, _, ok := procid.Observe(pid)
	if !ok || (start != "" && observed != start) {
		return ""
	}
	return cwd
}

func processTree(pid int) []int { return procid.Tree(pid) }

// HasChildStartedAfter reports a live process under pid that started after
// since: work the agent began after its last record, such as a long command
// whose output the CLI writes only when it ends. Processes that predate since
// (the CLI itself, its wrappers, MCP servers) do not count.
func HasChildStartedAfter(pid int, since time.Time) bool {
	return HasChildStartedAfterInTree(pid, since, procid.TakeTreeSnapshot())
}

// HasChildStartedAfterInTree is HasChildStartedAfter reusing one TreeSnapshot
// across multiple roots in the same scan.
func HasChildStartedAfterInTree(pid int, since time.Time, tree procid.TreeSnapshot) bool {
	for _, p := range tree.Tree(pid) {
		if p == pid {
			continue
		}
		info, ok := procid.StatMeta(p)
		if !ok || info.Zombie {
			continue
		}
		if at, ok := procid.StartedAtToken(info.Start); ok && at.After(since) {
			return true
		}
	}
	return false
}

func processFDs(pid int) []string { return procid.FDs(pid) }

// processExited reports whether pid is a zombie (exited, not reaped yet).
func processExited(pid int) bool { return procid.Zombie(pid) }

// ForegroundProcesses describes the processes that belong to the terminal's
// current foreground job: the foreground process group (tpgid) of the shell
// whose PID is pid, restricted to the shell's own session where the platform
// exposes a numeric session id. The shell's descendants are followed through
// the process tree rather than by name, so a CLI behind a node/python/shell
// wrapper is still recognised by its own process.
//
// Only process metadata (name, argv and later cwd) is read. Environments and
// file contents are never touched here. An empty result means the process
// table was unreadable; at an idle shell the result is the shell itself,
// which no engine recognises.
func ForegroundProcesses(pid int) []ForegroundProcess {
	return ForegroundProcessesInTree(pid, procid.TakeTreeSnapshot())
}

// ForegroundProcessesInTree is ForegroundProcesses reusing one TreeSnapshot
// across multiple terminal shells in the same scan.
func ForegroundProcessesInTree(pid int, tree procid.TreeSnapshot) []ForegroundProcess {
	shell, ok := procid.StatMeta(pid)
	if !ok || shell.TPGID <= 0 {
		return nil
	}
	seen := map[int]bool{}
	out := make([]ForegroundProcess, 0, 4)
	add := func(p int) {
		if p <= 0 || seen[p] {
			return
		}
		meta, ok := procid.StatMeta(p)
		if !ok || meta.PGID != shell.TPGID {
			return
		}
		if shell.Session != 0 && meta.Session != 0 && meta.Session != shell.Session {
			return
		}
		// Only read Argv (cmdline / KERN_PROCARGS2) for processes that actually
		// belong to the terminal's foreground group.
		st, ok := procid.Stat(p)
		if !ok || st.PGID != shell.TPGID {
			return
		}
		if shell.Session != 0 && st.Session != 0 && st.Session != shell.Session {
			return
		}
		seen[p] = true
		name := st.Name
		if name == "" && len(st.Argv) > 0 {
			name = filepath.Base(st.Argv[0])
		}
		out = append(out, ForegroundProcess{PID: st.PID, PPID: st.PPID, Name: name, Argv: st.Argv, Start: st.Start})
	}
	for _, p := range tree.Tree(pid) {
		add(p)
	}
	add(shell.TPGID)
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].PID == shell.TPGID) != (out[j].PID == shell.TPGID) {
			return out[i].PID == shell.TPGID
		}
		return out[i].PID < out[j].PID
	})
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

var (
	outerAgentBoundaryMu     sync.RWMutex
	outerStartupAncestors    = captureSelfAncestorBoundary()
	outerInheritedScopeProcs = captureInheritedOuterScopeProcs()
)

func captureSelfAncestorBoundary() map[int]string {
	out := map[int]string{}
	pid := os.Getpid()
	for n := 0; pid > 1 && n < maxAncestors; n++ {
		if _, seen := out[pid]; seen {
			break
		}
		info, ok := procid.StatMeta(pid)
		if !ok {
			break
		}
		out[pid] = info.Start
		if info.PPID <= 1 || info.PPID == pid {
			break
		}
		pid = info.PPID
	}
	return out
}

func captureInheritedOuterScopeProcs() map[int]string {
	unit, pids, err := userscope.Members(os.Getpid())
	if err != nil || unit == "" {
		return nil
	}
	if !isTerminalScopeUnit(unit) && !strings.HasPrefix(unit, "argo-runner-") && !strings.HasPrefix(unit, "loom-runner-") {
		return nil
	}
	out := make(map[int]string, len(pids))
	for _, p := range pids {
		if p <= 1 {
			continue
		}
		if st, ok := procid.StatMeta(p); ok && !st.Zombie && st.Start != "" {
			out[p] = st.Start
		}
	}
	return out
}

func isOuterAgentBoundaryProc(pid int, start string) bool {
	if pid <= 1 || start == "" {
		return false
	}
	outerAgentBoundaryMu.RLock()
	defer outerAgentBoundaryMu.RUnlock()
	if want, ok := outerStartupAncestors[pid]; ok && want == start {
		return true
	}
	if want, ok := outerInheritedScopeProcs[pid]; ok && want == start {
		return true
	}
	return false
}

func classifyAgentProcess(classify ProcessClassifier, st procid.Info) (string, bool) {
	if st.Zombie || st.PID <= 1 {
		return "", false
	}
	name := st.Name
	if name == "" && len(st.Argv) > 0 {
		name = filepath.Base(st.Argv[0])
	}
	eng, _ := classify.Engine(ForegroundProcess{
		PID:   st.PID,
		PPID:  st.PPID,
		Name:  name,
		Argv:  st.Argv,
		Start: st.Start,
	})
	return eng, eng != ""
}

// AnyAgentProcessInTree reports whether rootPID or any live (running, stopped,
// or backgrounded) descendant in its process subtree — or its foreground job
// leader — classifies as an Agent CLI. Because it scans downward from rootPID,
// it catches stopped (SIGTSTP/SIGSTOP) and backgrounded (&) CLIs without ever
// walking above rootPID into an enclosing host session.
func AnyAgentProcessInTree(rootPID int) (string, bool) {
	if rootPID <= 1 {
		return "", false
	}
	return AnyAgentProcessInTreeSnapshot(rootPID, procid.TakeTreeSnapshot())
}

// AnyAgentProcessInTreeSnapshot is AnyAgentProcessInTree reusing one TreeSnapshot.
func AnyAgentProcessInTreeSnapshot(rootPID int, tree procid.TreeSnapshot) (string, bool) {
	if rootPID <= 1 {
		return "", false
	}
	classify := NewProcessClassifier()
	seen := map[int]bool{}
	checkPID := func(p int) (string, bool) {
		if p <= 1 || seen[p] {
			return "", false
		}
		seen[p] = true
		st, ok := procid.Stat(p)
		if !ok || st.Zombie {
			return "", false
		}
		return classifyAgentProcess(classify, st)
	}
	if eng, ok := checkPID(rootPID); ok {
		return eng, true
	}
	for _, p := range tree.Tree(rootPID) {
		if eng, ok := checkPID(p); ok {
			return eng, true
		}
	}
	if shell, ok := procid.StatMeta(rootPID); ok && !shell.Zombie && shell.TPGID > 1 && !seen[shell.TPGID] {
		if meta, mok := procid.StatMeta(shell.TPGID); mok && !meta.Zombie &&
			(shell.Session == 0 || meta.Session == 0 || meta.Session == shell.Session) &&
			!isOuterAgentBoundaryProc(shell.TPGID, meta.Start) {
			if eng, ok := checkPID(shell.TPGID); ok {
				return eng, true
			}
		}
	}
	return "", false
}

// AnyAgentProcessInPIDs reports whether any live process in pids (excluding
// outer inherited daemon/test boundary processes) classifies as an Agent CLI.
// Used to catch reparented (setsid) Agent CLIs still residing in a terminal's
// systemd user scope.
func AnyAgentProcessInPIDs(pids []int) (string, bool) {
	if len(pids) == 0 {
		return "", false
	}
	classify := NewProcessClassifier()
	seen := make(map[int]bool, len(pids))
	for _, p := range pids {
		if p <= 1 || seen[p] {
			continue
		}
		seen[p] = true
		st, ok := procid.Stat(p)
		if !ok || st.Zombie || isOuterAgentBoundaryProc(st.PID, st.Start) {
			continue
		}
		if eng, ok := classifyAgentProcess(classify, st); ok {
			return eng, true
		}
	}
	return "", false
}

// PeerDescendsFromAgentCLI reports whether peerPID or any of its live ancestors
// (stopping before PID 1 and before any inherited outer daemon/test-runner
// boundary process captured at startup) classifies as an Agent CLI.
func PeerDescendsFromAgentCLI(peerPID int) (string, bool) {
	if peerPID <= 1 {
		return "", false
	}
	classify := NewProcessClassifier()
	seen := map[int]bool{}
	pid := peerPID
	for n := 0; pid > 1 && n < maxAncestors; n++ {
		if seen[pid] {
			break
		}
		seen[pid] = true
		st, ok := procid.Stat(pid)
		if !ok || st.Zombie {
			break
		}
		if isOuterAgentBoundaryProc(st.PID, st.Start) {
			break
		}
		if eng, ok := classifyAgentProcess(classify, st); ok {
			return eng, true
		}
		if st.PPID <= 1 || st.PPID == pid {
			break
		}
		pid = st.PPID
	}
	return "", false
}

const codexHomeCacheCap = 256

type codexHomeResolution struct {
	stamp    string
	link     string
	resolved string
}

var codexHomeCache = struct {
	sync.Mutex
	byPath map[string]codexHomeResolution
}{byPath: map[string]codexHomeResolution{}}

// resolvedCodexHome returns filepath.EvalSymlinks(home), reusing the resolved
// spelling while home's own Lstat stamp, its symlink target, and the final
// target directory's Stat stamp are all unchanged. Retargeting any link in the
// chain changes the final target's dev/ino stamp, so it is resolved again.
func resolvedCodexHome(home string) string {
	if home == "" {
		return ""
	}
	info, lerr := os.Lstat(home)
	target, terr := os.Stat(home)
	if lerr != nil || terr != nil {
		resolved, err := filepath.EvalSymlinks(home)
		if err != nil {
			return ""
		}
		return resolved
	}
	link := ""
	if info.Mode()&os.ModeSymlink != 0 {
		var err error
		link, err = os.Readlink(home)
		if err != nil {
			link = ""
		}
	}
	stamp := taskFileStamp(info) + "|" + taskFileStamp(target)
	if link != "" {
		stamp += "|" + link
	}
	codexHomeCache.Lock()
	if ent, ok := codexHomeCache.byPath[home]; ok && ent.stamp == stamp && ent.link == link {
		resolved := ent.resolved
		codexHomeCache.Unlock()
		return resolved
	}
	codexHomeCache.Unlock()
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		return ""
	}
	codexHomeCache.Lock()
	if len(codexHomeCache.byPath) >= codexHomeCacheCap {
		clear(codexHomeCache.byPath)
	}
	codexHomeCache.byPath[home] = codexHomeResolution{stamp: stamp, link: link, resolved: resolved}
	codexHomeCache.Unlock()
	return resolved
}

// errCodexProcessUnobservable reports that the run's recorded Codex wrapper
// process is no longer alive (or its PID was reused), so the live thread
// cannot be inspected. It is not evidence that the saved binding changed:
// callers keep the last proven binding instead of dropping it.
var errCodexProcessUnobservable = errors.New("无法再观察 Codex 进程，请查看对应聊天窗口")

// codexRootsOfProcess lists the Codex root rollout files the run's agent
// process tree holds open, by thread ID. A previous wrapper can still own
// a session, but it cannot supply a binding for the current launch.
func codexRootsOfProcess(m model.Manifest, currentLaunch bool) (roots map[string]Binding, mismatchedFork bool, err error) {
	if !procid.Supported() {
		return nil, false, fmt.Errorf("Codex process binding requires Linux or Darwin; provide --transcript explicitly on this platform")
	}
	runtime, err := store.ReadWrapperProcess(m.ID)
	if err != nil {
		return nil, false, nil
	}
	if runtime.Exited != nil || runtime.PID < 1 || currentLaunch && (runtime.LaunchID != m.LaunchID || runtime.EndedAt != nil) {
		return nil, false, nil
	}
	if !wrapperProcessAlive(runtime) {
		return nil, false, errCodexProcessUnobservable
	}
	home := resolvedCodexHome(codexHome(m))
	if home == "" {
		return nil, false, nil
	}
	prefix := filepath.Join(home, "sessions") + string(filepath.Separator)
	roots = map[string]Binding{}
	seen := map[string]bool{}
	seenFD := map[string]bool{}
	for _, pid := range processTree(runtime.PID) {
		for _, path := range processFDs(pid) {
			if !strings.HasSuffix(path, ".jsonl") {
				continue
			}
			// Parent/child processes and threads commonly share the same open
			// rollout descriptor; drop duplicate spellings before resolving.
			if seenFD[path] {
				continue
			}
			seenFD[path] = true
			// lsof (Darwin) can report the resolved /private/var spelling of
			// a path whose command-line spelling went through /var. Compare
			// the canonical spelling with the canonical Codex home.
			if real, err := filepath.EvalSymlinks(path); err == nil {
				path = real
			}
			if seen[path] {
				continue
			}
			seen[path] = true
			if !strings.HasPrefix(path, prefix) {
				continue
			}
			meta, ok := readCodexRoot(path)
			if !ok {
				continue
			}
			id := meta.ID
			if m.ForkSourceID != "" && (id == m.ForkSourceID || meta.ForkedFromID != m.ForkSourceID) {
				mismatchedFork = true
			}
			if _, duplicate := roots[id]; duplicate {
				return nil, false, fmt.Errorf("同一 Codex 会话 ID 对应多个打开的根会话记录")
			}
			roots[id] = Binding{SessionID: id, Transcript: path}
		}
	}
	return roots, mismatchedFork, nil
}

const (
	codexLiveBindingTTLLinux  = 500 * time.Millisecond
	codexLiveBindingTTLDarwin = 2 * time.Second
	codexLiveBindingCacheCap  = 1024
)

func codexLiveBindingTTLFor(goos string) time.Duration {
	if goos == "darwin" {
		return codexLiveBindingTTLDarwin
	}
	return codexLiveBindingTTLLinux
}

// codexLiveBindingTTL bounds how long an already-resolved live Codex binding
// may answer repeated read checks without re-walking the process FDs.
// Explicit rebind/discovery paths bypass and refresh it.
var codexLiveBindingTTL = codexLiveBindingTTLFor(runtime.GOOS)

// codexLiveBindingNow is a test seam for the cache clock.
var codexLiveBindingNow = time.Now

type codexLiveBindingKey struct {
	runID        string
	wrapperPID   int
	runtimeStart string
	codexHome    string
	bindingStamp string
}

type codexLiveBindingEntry struct {
	input     Binding
	binding   Binding
	expiresAt time.Time
}

var codexLiveBindingCache = struct {
	sync.Mutex
	byKey map[codexLiveBindingKey]codexLiveBindingEntry
}{byKey: map[codexLiveBindingKey]codexLiveBindingEntry{}}

func bindingFileStamp(run string) string {
	if run == "" {
		return ""
	}
	dir, err := store.Dir(run)
	if err != nil {
		return ""
	}
	info, err := os.Lstat(filepath.Join(dir, "binding.json"))
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return taskFileStamp(info)
}

// codexLiveBindingKeyFor validates the current launch's live wrapper and
// returns the cache key. ok is false when the wrapper is gone/replaced, the
// launch changed, or binding.json has no regular file stamp.
func codexLiveBindingKeyFor(m model.Manifest) (codexLiveBindingKey, bool) {
	if m.ID == "" {
		return codexLiveBindingKey{}, false
	}
	rt, err := store.ReadWrapperProcess(m.ID)
	if err != nil || rt.Exited != nil || rt.PID < 1 || rt.LaunchID != m.LaunchID || rt.EndedAt != nil {
		return codexLiveBindingKey{}, false
	}
	if !wrapperProcessAlive(rt) {
		return codexLiveBindingKey{}, false
	}
	home := resolvedCodexHome(codexHome(m))
	if home == "" {
		return codexLiveBindingKey{}, false
	}
	stamp := bindingFileStamp(m.ID)
	if stamp == "" {
		return codexLiveBindingKey{}, false
	}
	return codexLiveBindingKey{
		runID:        m.ID,
		wrapperPID:   rt.PID,
		runtimeStart: rt.ProcessStart,
		codexHome:    home,
		bindingStamp: stamp,
	}, true
}

func cachedCodexLiveBinding(m model.Manifest, bound Binding) (Binding, bool) {
	// An unbound run must always observe live changes immediately.
	if bound.SessionID == "" || bound.Transcript == "" {
		return Binding{}, false
	}
	key, ok := codexLiveBindingKeyFor(m)
	if !ok {
		return Binding{}, false
	}
	now := codexLiveBindingNow()
	codexLiveBindingCache.Lock()
	defer codexLiveBindingCache.Unlock()
	ent, ok := codexLiveBindingCache.byKey[key]
	if !ok {
		return Binding{}, false
	}
	if !now.Before(ent.expiresAt) || ent.input != bound || ent.binding.SessionID == "" || ent.binding.Transcript == "" {
		delete(codexLiveBindingCache.byKey, key)
		return Binding{}, false
	}
	return ent.binding, true
}

func storeCodexLiveBinding(key codexLiveBindingKey, input, binding Binding) {
	if binding.SessionID == "" || binding.Transcript == "" || codexLiveBindingTTL <= 0 {
		forgetCodexLiveBindings(key.runID)
		return
	}
	now := codexLiveBindingNow()
	codexLiveBindingCache.Lock()
	if len(codexLiveBindingCache.byKey) >= codexLiveBindingCacheCap {
		for k, e := range codexLiveBindingCache.byKey {
			if !now.Before(e.expiresAt) {
				delete(codexLiveBindingCache.byKey, k)
			}
		}
		if len(codexLiveBindingCache.byKey) >= codexLiveBindingCacheCap {
			clear(codexLiveBindingCache.byKey)
		}
	}
	codexLiveBindingCache.byKey[key] = codexLiveBindingEntry{
		input:     input,
		binding:   binding,
		expiresAt: now.Add(codexLiveBindingTTL),
	}
	codexLiveBindingCache.Unlock()
}

// rememberCodexLiveBinding stores an explicit refresh (rebind, discovery) for
// the current binding/wrapper state.
func rememberCodexLiveBinding(m model.Manifest, input, binding Binding) {
	if binding.SessionID == "" || binding.Transcript == "" || codexLiveBindingTTL <= 0 {
		forgetCodexLiveBindings(m.ID)
		return
	}
	key, ok := codexLiveBindingKeyFor(m)
	if !ok {
		forgetCodexLiveBindings(m.ID)
		return
	}
	storeCodexLiveBinding(key, input, binding)
}

func forgetCodexLiveBindings(run string) {
	if run == "" {
		return
	}
	codexLiveBindingCache.Lock()
	for k := range codexLiveBindingCache.byKey {
		if k.runID == run {
			delete(codexLiveBindingCache.byKey, k)
		}
	}
	codexLiveBindingCache.Unlock()
}

// discoverCodexProcess finds the Codex root rollout file held open by the
// agent process tree. It is shared by Linux and Darwin; the platform only
// supplies Tree/FDs/Start.
func discoverCodexProcess(m model.Manifest) (Binding, error) {
	candidates, mismatchedFork, err := codexRootsOfProcess(m, true)
	if err != nil {
		forgetCodexLiveBindings(m.ID)
		return Binding{}, err
	}
	if len(candidates) > 1 {
		forgetCodexLiveBindings(m.ID)
		return Binding{}, fmt.Errorf("进程中有多个根会话，请用 --transcript 指定其一")
	}
	if mismatchedFork {
		forgetCodexLiveBindings(m.ID)
		return Binding{}, fmt.Errorf("原生新会话的分叉来源尚未确认，请查看对应聊天窗口")
	}
	for _, b := range candidates {
		if err := store.Write(m.ID, "binding.json", b); err != nil {
			forgetCodexLiveBindings(m.ID)
			return Binding{}, err
		}
		rememberCodexLiveBinding(m, b, b)
		return b, nil
	}
	forgetCodexLiveBindings(m.ID)
	return Binding{}, nil
}

// Readers keep the saved binding unless a single open root in the launch
// home confirms the transition, including a new path with the same ID.
func rebindCodexProcess(m model.Manifest, bound Binding) (Binding, bool) {
	next, confirmed := liveCodexThread(m, bound)
	result := codexBindingInHome(m, next, confirmed)
	if !confirmed || next == bound {
		rememberCodexLiveBinding(m, bound, result)
		return bound, false
	}
	rememberCodexLiveBinding(m, next, result)
	return next, true
}

// LiveCodexBinding returns the thread and rollout for native delivery from
// the same observation. An ambiguous process falls back to the terminal.
// Write-path identity fences and queue delivery must use this realtime
// observation; read-only queries may use CachedLiveCodexBinding.
func LiveCodexBinding(m model.Manifest) Binding {
	return LiveCodexBindingFor(m, BindExplicit(m))
}

// LiveCodexBindingFor observes the live thread using an already-read binding.
// It always performs a fresh live observation and never answers from the TTL
// read cache.
func LiveCodexBindingFor(m model.Manifest, bound Binding) Binding {
	return probeLiveCodexBinding(m, bound)
}

// CachedLiveCodexBinding is the read-only query counterpart of
// LiveCodexBinding: an already-confirmed binding may be answered from a short
// process-local TTL cache.
func CachedLiveCodexBinding(m model.Manifest) Binding {
	return CachedLiveCodexBindingFor(m, BindExplicit(m))
}

// CachedLiveCodexBindingFor observes the live thread using an already-read
// binding, reusing the short read cache for an already-bound run. Unbound runs
// always probe fresh. It must not be used for write-path identity fences.
func CachedLiveCodexBindingFor(m model.Manifest, bound Binding) Binding {
	if bound.SessionID == "" || bound.Transcript == "" {
		return probeLiveCodexBinding(m, bound)
	}
	if b, ok := cachedCodexLiveBinding(m, bound); ok {
		return b
	}
	return probeLiveCodexBinding(m, bound)
}

// codexLiveBindingAfterObserve is a test seam invoked between the live
// observation and the post-observation key validation.
var codexLiveBindingAfterObserve func()

// probeLiveCodexBinding performs a fresh live observation. It refreshes the
// read cache only when the run's binding/wrapper key was identical before and
// after the observation, so concurrent binding or wrapper changes cannot be
// cached under the wrong stamp.
func probeLiveCodexBinding(m model.Manifest, bound Binding) Binding {
	preKey, preOK := codexLiveBindingKeyFor(m)
	b, confirmed := liveCodexThread(m, bound)
	if hook := codexLiveBindingAfterObserve; hook != nil {
		hook()
	}
	result := codexBindingInHome(m, b, confirmed)
	postKey, postOK := codexLiveBindingKeyFor(m)
	if preOK && postOK && preKey == postKey {
		storeCodexLiveBinding(preKey, bound, result)
	} else if result.SessionID == "" || result.Transcript == "" {
		forgetCodexLiveBindings(m.ID)
	}
	return result
}

// ObserveCodexBinding checks the current thread without changing the saved
// binding. A read or a refused input must not move the run to another thread.
func ObserveCodexBinding(m model.Manifest, bound Binding) Binding {
	preKey, preOK := codexLiveBindingKeyFor(m)
	b, confirmed := observeCodexThread(m, bound)
	result := codexBindingInHome(m, b, confirmed)
	postKey, postOK := codexLiveBindingKeyFor(m)
	if preOK && postOK && preKey == postKey {
		storeCodexLiveBinding(preKey, bound, result)
	} else if result.SessionID == "" || result.Transcript == "" {
		forgetCodexLiveBindings(m.ID)
	}
	return result
}

func codexBindingInHome(m model.Manifest, b Binding, confirmed bool) Binding {
	// A saved ID from another home cannot address a copy in this launch.
	if !confirmed && b.Transcript != "" {
		home := manualCodexHome(SessionDir(b.Transcript))
		if home != "" && !SameSessionDir(home, codexHome(m)) {
			return Binding{}
		}
	}
	return b
}

// LiveCodexThread is the live native queue's thread ID, empty if unknown.
func LiveCodexThread(m model.Manifest) string {
	return LiveCodexBinding(m).SessionID
}

// liveCodexThread reports separately whether exactly one open root confirms
// the result. A native fork cannot use the delivery fallback while /new runs.
func liveCodexThread(m model.Manifest, bound Binding) (Binding, bool) {
	b, confirmed := observeCodexThread(m, bound)
	// Keep a confirmed path for observers and for forks after the CLI exits.
	if confirmed && b != bound && store.Write(m.ID, "binding.json", b) != nil {
		forgetCodexLiveBindings(m.ID)
		return Binding{}, false
	}
	return b, confirmed
}

func observeCodexThread(m model.Manifest, bound Binding) (Binding, bool) {
	// Only the first binding must prove the fork parent. A later /new
	// belongs to this run even though it has a different lineage.
	roots, mismatched, err := codexRootsOfProcess(m, true)
	if err != nil {
		// A terminated/unobservable process is not an ambiguous live thread:
		// keep the saved binding so ended runs still resolve their native
		// session (title sync, history). Ambiguous live roots still fail closed.
		if errors.Is(err, errCodexProcessUnobservable) {
			return bound, false
		}
		return Binding{}, false
	}
	if mismatched && bound == (Binding{}) {
		return Binding{}, false
	}
	if len(roots) == 0 {
		return bound, false
	}
	if len(roots) > 1 {
		if _, ok := roots[bound.SessionID]; ok {
			return bound, false
		}
		return Binding{}, false
	}
	for _, b := range roots {
		return b, true
	}
	return Binding{}, false
}
