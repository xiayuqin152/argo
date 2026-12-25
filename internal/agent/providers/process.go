package providers

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	home, err := filepath.EvalSymlinks(codexHome(m))
	if err != nil {
		return nil, false, nil
	}
	prefix := filepath.Join(home, "sessions") + string(filepath.Separator)
	roots = map[string]Binding{}
	seen := map[string]bool{}
	for _, pid := range processTree(runtime.PID) {
		for _, path := range processFDs(pid) {
			if !strings.HasSuffix(path, ".jsonl") {
				continue
			}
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

// discoverCodexProcess finds the Codex root rollout file held open by the
// agent process tree. It is shared by Linux and Darwin; the platform only
// supplies Tree/FDs/Start.
func discoverCodexProcess(m model.Manifest) (Binding, error) {
	candidates, mismatchedFork, err := codexRootsOfProcess(m, true)
	if err != nil {
		return Binding{}, err
	}
	if len(candidates) > 1 {
		return Binding{}, fmt.Errorf("进程中有多个根会话，请用 --transcript 指定其一")
	}
	if mismatchedFork {
		return Binding{}, fmt.Errorf("原生新会话的分叉来源尚未确认，请查看对应聊天窗口")
	}
	for _, b := range candidates {
		if err := store.Write(m.ID, "binding.json", b); err != nil {
			return Binding{}, err
		}
		return b, nil
	}
	return Binding{}, nil
}

// Readers keep the saved binding unless a single open root in the launch
// home confirms the transition, including a new path with the same ID.
func rebindCodexProcess(m model.Manifest, bound Binding) (Binding, bool) {
	next, confirmed := liveCodexThread(m, bound)
	if !confirmed || next == bound {
		return bound, false
	}
	return next, true
}

// LiveCodexBinding returns the thread and rollout for native delivery from
// the same observation. An ambiguous process falls back to the terminal.
func LiveCodexBinding(m model.Manifest) Binding {
	return LiveCodexBindingFor(m, BindExplicit(m))
}

// LiveCodexBindingFor observes the live thread using an already-read binding.
func LiveCodexBindingFor(m model.Manifest, bound Binding) Binding {
	b, confirmed := liveCodexThread(m, bound)
	return codexBindingInHome(m, b, confirmed)
}

// ObserveCodexBinding checks the current thread without changing the saved
// binding. A read or a refused input must not move the run to another thread.
func ObserveCodexBinding(m model.Manifest, bound Binding) Binding {
	b, confirmed := observeCodexThread(m, bound)
	return codexBindingInHome(m, b, confirmed)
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
