package providers

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/procid"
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
		return nil, false, fmt.Errorf("无法再观察 Codex 进程，请查看对应聊天窗口")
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
	if err != nil || mismatched && bound == (Binding{}) {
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
