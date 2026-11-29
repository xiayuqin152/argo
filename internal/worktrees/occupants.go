package worktrees

// Read-only observation of the processes working inside a worktree, including
// the ones Argo did not start (a CLI typed by hand, a script, another terminal
// multiplexer). The process table is the authority: only the current user's
// live processes are read, each cwd is tied to the process's start identity,
// and nothing is written or signalled.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/procid"
)

// Occupant is one live process whose working directory is inside a worktree
// but that is not an Argo terminal or task record.
type Occupant struct {
	PID int `json:"pid"`
	// start distinguishes two incarnations of one pid in the existing delete
	// confirmation fingerprint. It is observation data, never persisted.
	start string
	// Command is the process's command name: the classified CLI name for an
	// agent (claude, codex, gemini, ...), otherwise the kernel's comm.
	Command string `json:"command"`
	// Agent marks a recognized agent CLI. A live Agent always refuses a
	// removal; any other occupant only requires an explicit confirmation.
	Agent bool `json:"agent,omitempty"`
	// Engine is the agent's provider engine ("claude", "codex", "other").
	Engine string `json:"engine,omitempty"`
	// Host says where the process was started. Values: "terminal", "tmux",
	// "screen", "script", "background", or a terminal program id ("vscode",
	// "iterm", "wezterm", "warp", "hyper", "tabby", "ghostty", "kitty",
	// "alacritty"). The page turns them into words.
	Host string `json:"host"`
	// IdleSeconds is how long the process has shown no CPU use. -1 means this
	// is the first observation of the process: its earlier activity is
	// unknown, and the page says so instead of guessing.
	IdleSeconds int64 `json:"idleSeconds"`
}

// Text names the process for people, without the host or idle time.
func (o Occupant) Text() string {
	name := o.Command
	if name == "" {
		name = "进程"
	}
	return name + "（pid " + strconv.Itoa(o.PID) + "）"
}

// OccupantScanner observes the processes inside worktree directories. It
// remembers CPU samples between scans so a row can say how long a process has
// been idle; the first scan of a process reports IdleSeconds -1 because the
// time before it is unknown.
type OccupantScanner struct {
	// snapshot, args, startOf, env and now are replaced by tests; nil means
	// the real ones.
	snapshot func(context.Context) (procid.Snapshot, error)
	args     func(int) []string
	startOf  func(int) string
	env      func(int, string, ...string) (map[string]string, bool)
	now      func() time.Time

	mu   sync.Mutex
	seen map[procKey]cpuSample
}

type procKey struct {
	pid   int
	start string
}

type cpuSample struct {
	ticks uint64
	since time.Time
}

// NewOccupantScanner returns a scanner that keeps its activity samples for
// the lifetime of the process. A daemon keeps one; a CLI invocation makes one
// and reports the first-scan idle time as unknown.
func NewOccupantScanner() *OccupantScanner {
	return &OccupantScanner{seen: map[procKey]cpuSample{}}
}

var errOccupantsUnsupported = errors.New("这个平台不能读取本地进程")

const occupantScanTimeout = 2 * time.Second

// Scan groups this user's live processes by the worktree they work in. roots
// are the worktree paths to attribute processes to; the result uses those
// exact strings as keys. exclude lists process ids whose trees are Argo's own
// (the live terminals, whose shells and CLIs are already reported as that
// terminal); the scanner's own tree is always excluded. The read is bounded
// (one process-table pass, no waiting, no signals) and an error means the
// occupancy is unknown: callers must not read it as "no occupants".
func (o *OccupantScanner) Scan(ctx context.Context, roots []string, exclude []int) (map[string][]Occupant, error) {
	if len(roots) == 0 {
		return map[string][]Occupant{}, nil
	}
	if !procid.Supported() {
		return nil, errOccupantsUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, occupantScanTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A kernel read can outlive context cancellation. Keep at most one read
	// in flight per scanner, so a slow process cannot stall the page or grow
	// an unbounded queue of blocked readers.
	if !o.mu.TryLock() {
		return nil, errors.New("进程读取尚未结束，暂时无法判断占用")
	}
	// Keep part of the existing total deadline for classifying a partial
	// snapshot. In particular, lsof can return known cwds together with a read
	// timeout; consuming the outer deadline there would discard those Agents.
	deadline, _ := ctx.Deadline() // WithTimeout above always sets one.
	readCtx, cancelRead := context.WithDeadline(ctx, time.Now().Add(time.Until(deadline)/2))
	defer cancelRead()
	type result struct {
		rows map[string][]Occupant
		err  error
	}
	done := make(chan result, 1)
	go func() {
		rows, err := o.scan(ctx, readCtx, roots, exclude)
		o.mu.Unlock()
		done <- result{rows, err}
	}()
	select {
	case r := <-done:
		return r.rows, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (o *OccupantScanner) scan(ctx, readCtx context.Context, roots []string, exclude []int) (map[string][]Occupant, error) {
	out := make(map[string][]Occupant, len(roots))
	snapshot := o.snapshot
	if snapshot == nil {
		snapshot = procid.SnapshotProcesses
	}
	snap, scanErr := snapshot(readCtx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now
	if o.now != nil {
		now = o.now
	}
	envOf := o.env
	if envOf == nil {
		envOf = procid.Env
	}
	argsOf := o.args
	if argsOf == nil {
		argsOf = procid.Args
	}
	startOf := o.startOf
	if startOf == nil {
		startOf = procid.Start
	}

	byRoot := make(map[string]string, len(roots))
	for _, root := range roots {
		if key := paths.Canonical(root); key != "" {
			if _, seen := byRoot[key]; !seen {
				byRoot[key] = root
			}
		}
	}
	if len(byRoot) == 0 {
		return out, nil
	}
	byPID := make(map[int]procid.Info, len(snap.Processes))
	for _, p := range snap.Processes {
		byPID[p.PID] = p
	}
	// Argo's own helpers (git status, the setup command, ptyd's terminals)
	// run in a worktree too. They are the scanner's descendants or the
	// callers' named roots; nothing here may report them as outside
	// occupants. The parent chain comes from this one snapshot, so no extra
	// process-table read is needed.
	rootsExcluded := append([]int{os.Getpid()}, exclude...)
	own := map[int]bool{}
	for pid := range byPID {
		for p, depth := pid, 0; p > 0 && depth < 64; depth++ {
			for _, root := range rootsExcluded {
				if p == root {
					own[pid] = true
				}
			}
			if own[pid] {
				break
			}
			parent, ok := byPID[p]
			if !ok || parent.PPID == p {
				break
			}
			p = parent.PPID
		}
	}

	uid := uint32(os.Getuid())
	classify := providers.NewProcessClassifier()
	matchCache := map[string][]string{} // cwd → containing roots, many processes share one
	seenNow := map[procKey]bool{}

	if o.seen == nil {
		o.seen = map[procKey]cpuSample{}
	}
	for i := range snap.Processes {
		if err := ctx.Err(); err != nil {
			return out, errors.Join(scanErr, err)
		}
		p := &snap.Processes[i]
		if p.UID != uid || p.Start == "" || own[p.PID] {
			continue
		}
		cwd := snap.Cwds[p.PID]
		if cwd == "" {
			continue
		}
		matched, cached := matchCache[cwd]
		if !cached {
			matched = worktreeRootsOf(cwd, byRoot)
			matchCache[cwd] = matched
		}
		if len(matched) == 0 {
			continue
		}

		command := p.Name
		agent, engine := false, ""
		if classify.MayBeAgent(p.Name) {
			// The snapshot deliberately skips argv (reading it takes the
			// target's mm lock). A catalog command is classified from its
			// name alone; only an interpreter needs its command line.
			e, process := classify.Engine(providers.ForegroundProcess{PID: p.PID, Name: p.Name, Argv: p.Argv})
			if e == "" && p.Argv == nil {
				argv := argsOf(p.PID)
				if startOf(p.PID) != p.Start {
					continue // the pid was reused while it was read
				}
				e, process = classify.Engine(providers.ForegroundProcess{PID: p.PID, Name: p.Name, Argv: argv})
			}
			if e != "" {
				agent, engine = true, e
				if process != "" {
					command = process
				}
			}
		}
		if command == "" {
			command = "进程"
		}

		key := procKey{pid: p.PID, start: p.Start}
		seenNow[key] = true
		idle := int64(-1)
		t := now()
		prev, known := o.seen[key]
		switch {
		case !known:
			o.seen[key] = cpuSample{ticks: p.CPUTicks, since: t}
		case prev.ticks != p.CPUTicks:
			o.seen[key] = cpuSample{ticks: p.CPUTicks, since: t}
			idle = 0
		default:
			idle = int64(t.Sub(prev.since) / time.Second)
			if idle < 0 {
				idle = 0
			}
		}

		host := occupantHost(p, byPID[p.PPID].Name, envOf)
		occupant := Occupant{PID: p.PID, start: p.Start, Command: command, Agent: agent, Engine: engine, Host: host, IdleSeconds: idle}
		// A process inside a nested worktree is an occupant of every worktree
		// that contains it: deleting the outer checkout would remove the inner
		// directory too. Each root gets the pid once; the process itself is
		// sampled once.
		for _, root := range matched {
			out[root] = append(out[root], occupant)
		}
	}
	for key := range o.seen {
		if !seenNow[key] {
			delete(o.seen, key)
		}
	}
	dropHostsAboveAgents(out, byPID)

	for root := range out {
		rows := out[root]
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].Agent != rows[j].Agent {
				return rows[i].Agent
			}
			if rows[i].Command != rows[j].Command {
				return rows[i].Command < rows[j].Command
			}
			return rows[i].PID < rows[j].PID
		})
		out[root] = rows
	}
	return out, scanErr
}

// Only identity and Agent classification affect confirmation. Idle time and
// host labels may change while the user reads the same list.
func occupancyRevision(list []Occupant, unknown bool) string {
	parts := make([]string, len(list))
	for i, o := range list {
		parts[i] = fmt.Sprintf("%d/%s/%t/%q", o.PID, o.start, o.Agent, o.Command)
	}
	sort.Strings(parts)
	return fmt.Sprint(unknown) + ";" + strings.Join(parts, ",")
}

// dropHostsAboveAgents removes an occupant that is only the host of another
// occupant in the same worktree: the shell or terminal wrapper above an Agent
// CLI, and pure wrappers (script, setsid, tmux) above any process. The Agent
// is what the user has running; listing its shell adds noise, not information.
// A shell with no Agent below it stays, because it is the thing occupying the
// directory.
func dropHostsAboveAgents(byRoot map[string][]Occupant, byPID map[int]procid.Info) {
	drop := map[int]bool{}
	for _, rows := range byRoot {
		inRoot := make(map[int]Occupant, len(rows))
		for _, o := range rows {
			inRoot[o.PID] = o
		}
		for _, o := range rows {
			for p, depth := byPID[o.PID].PPID, 0; p > 0 && depth < 64; depth++ {
				if ancestor, ok := inRoot[p]; ok {
					// The shell or wrapper above an Agent, and a pure wrapper
					// above anything, is not what the user has running.
					if o.Agent || wrapperHost(ancestor.Command) {
						drop[ancestor.PID] = true
					}
				}
				parent, ok := byPID[p]
				if !ok || parent.PPID == p {
					break
				}
				p = parent.PPID
			}
		}
	}
	for root, rows := range byRoot {
		kept := rows[:0]
		for _, o := range rows {
			if !drop[o.PID] {
				kept = append(kept, o)
			}
		}
		byRoot[root] = kept
	}
}

// wrapperHost is a process whose only job is to start another one; it is
// never the thing a user thinks of as occupying a directory.
func wrapperHost(command string) bool {
	switch strings.ToLower(strings.TrimSpace(command)) {
	case "script", "setsid", "tmux", "screen", "env", "nohup":
		return true
	}
	return false
}

// worktreeRootsOf returns every worktree path containing cwd, deepest first.
// The outer worktrees are included because deleting one removes a nested
// checkout below it; a sibling worktree is never matched.
func worktreeRootsOf(cwd string, byRoot map[string]string) []string {
	p := paths.Canonical(cwd)
	if p == "" {
		return nil
	}
	var roots []string
	for {
		if root, ok := byRoot[p]; ok {
			roots = append(roots, root)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return roots
		}
		p = parent
	}
}

// occupantHost names where a process was started when its own environment
// does not name a multiplexer or a terminal program.
func occupantHost(p *procid.Info, parentName string, envOf func(int, string, ...string) (map[string]string, bool)) string {
	env, _ := envOf(p.PID, p.Start, "TMUX", "STY", "TERM_PROGRAM")
	switch {
	case env["TMUX"] != "":
		return "tmux"
	case env["STY"] != "":
		return "screen"
	case env["TERM_PROGRAM"] != "":
		return termProgramHost(env["TERM_PROGRAM"])
	case scriptInterpreter(parentName):
		return "script"
	case p.TTY == 0:
		return "background"
	default:
		return "terminal"
	}
}

// termProgramHost maps the common terminal programs to one id; an unknown
// program is still a terminal.
func termProgramHost(program string) string {
	switch strings.ToLower(strings.TrimSpace(program)) {
	case "orca":
		return "orca"
	case "vscode", "cursor":
		return "vscode"
	case "iterm.app":
		return "iterm"
	case "apple_terminal":
		return "terminal"
	case "wezterm":
		return "wezterm"
	case "warpterminal", "warp":
		return "warp"
	case "hyper":
		return "hyper"
	case "tabby":
		return "tabby"
	case "ghostty":
		return "ghostty"
	case "kitty":
		return "kitty"
	case "alacritty":
		return "alacritty"
	}
	return "terminal"
}

// scriptInterpreter reports a process started by a script host rather than by
// an interactive shell.
func scriptInterpreter(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, host := range []string{"python", "node", "nodejs", "ruby", "perl", "php", "bun", "deno", "java"} {
		if name == host || strings.HasPrefix(name, host+"3") || strings.HasPrefix(name, host+"2") || strings.HasPrefix(name, host+"-") {
			return true
		}
	}
	return false
}
