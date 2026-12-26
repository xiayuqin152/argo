// Package ports discovers TCP ports listening inside a workspace terminal's
// processes. It never uses a working directory or command line to guess
// ownership: a listener belongs to a terminal when its process, or one of
// its ancestors, is that terminal's shell, or when it is in the terminal's
// own systemd user scope (FT57-03: ptyd starts every terminal in
// argo-term-<id>.scope, or loom-term-<id>.scope from a 1.0.9 ptyd, which a
// process keeps after `nohup … &`, setsid or an exited subshell had init
// adopt it). Only the current user's processes
// are observed and only the executable name (comm) is returned, never argv.
package ports

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"sync"
	"time"

	"loom/internal/procid"
	"loom/internal/userscope"
)

// ErrUnsupported is returned on a platform without process observation.
var ErrUnsupported = errors.New("当前平台不支持端口发现")

// Terminal is the minimum identity of one workspace terminal. PID is the
// shell process that ptyd started.
type Terminal struct {
	ID    string
	WS    string
	Title string
	PID   int
}

// Port is one listening TCP socket attributed to a terminal.
type Port struct {
	Port     int    `json:"port"`
	Address  string `json:"address"`
	Loopback bool   `json:"loopback"`
	PID      int    `json:"pid"`
	Process  string `json:"process"`
	Terminal string `json:"terminal"`
	Title    string `json:"title,omitempty"`
}

// Unowned is a listener of this user that no terminal could be found for.
// Only the port and the process name are reported: nothing acts on it.
type Unowned struct {
	Port     int    `json:"port"`
	Address  string `json:"address"`
	Loopback bool   `json:"loopback"`
	Process  string `json:"process"`
}

// Result is one scan. Unowned is filled only when asked for and this host
// has no systemd user scopes (no user manager, no lingering, macOS): there a
// backgrounded process looks like any other process of the user, and the
// page says how many there are instead of hiding them. At most MaxUnowned
// rows are kept; UnownedTotal counts them all.
type Result struct {
	Ports        []Port
	Unowned      []Unowned
	UnownedTotal int
}

// MaxUnowned bounds Result.Unowned: a shared host can have hundreds.
const MaxUnowned = 50

// Listen is one platform-observed listening socket.
type Listen struct {
	Port     int
	Address  string
	Loopback bool
}

// Hooks a test replaces: the host's scope probe, a terminal's scope members,
// and this process (whose own tree, loomd's helpers, is never "unowned").
var (
	scopeUnavailable = userscope.Unavailable
	scopeMembers     = userscope.Members
	scopeUnitOf      = userscope.UnitOf
	selfPID          = os.Getpid
)

// scopeMembersOverridden reports whether a test replaced scopeMembers; its
// fake scope table is then authoritative and the /proc cgroup prefilter is
// skipped.
func scopeMembersOverridden() bool {
	return reflect.ValueOf(scopeMembers).Pointer() != reflect.ValueOf(userscope.Members).Pointer()
}

// Scan attributes the user's TCP listeners to terminals, sorted by port. A
// terminal without listeners contributes nothing. withUnowned also lists
// the rest where scopes cannot vouch (Result); it reads every process's fds,
// so only the open popover asks. Errors are explicit: an unreadable process
// table must not look like "no ports".
func Scan(terminals []Terminal, withUnowned bool) (Result, error) {
	if !procid.Supported() {
		return Result{}, ErrUnsupported
	}
	shells := make(map[int]Terminal, len(terminals))
	for _, t := range terminals {
		if t.PID > 0 {
			shells[t.PID] = t
		}
	}
	candidates := map[int]bool{}
	scoped := map[int]Terminal{} // pid -> the terminal whose scope it is in
	listLoose := withUnowned && scopeUnavailable() != ""
	var tree procid.TreeSnapshot
	if len(shells) > 0 || listLoose {
		tree = procid.TakeTreeSnapshot()
	}
	prefilter := !scopeMembersOverridden()
	for pid, t := range shells {
		for _, p := range tree.Tree(pid) {
			candidates[p] = true
		}
		if prefilter {
			// Skip mountinfo and cgroup.procs reads for shells outside
			// their terminal's own scope.
			if unit, ok := scopeUnitOf(pid); !ok || !userscope.IsTerminalUnit(unit, t.ID) {
				continue
			}
		}
		unit, members, err := scopeMembers(pid)
		if err != nil || !userscope.IsTerminalUnit(unit, t.ID) {
			continue // started unscoped, e.g. by an older ptyd
		}
		for _, p := range members {
			candidates[p], scoped[p] = true, t
		}
	}
	var byPID map[int][]Listen
	var err error
	switch {
	case listLoose:
		byPID, err = scanAll(tree)
	case len(candidates) > 0:
		byPID, err = scanPlatform(candidatePIDs(candidates))
	}
	if err != nil {
		return Result{}, err
	}

	best := map[string]ranked{}
	stats := map[int]procid.Info{}
	stat := func(pid int) (procid.Info, bool) {
		if s, ok := stats[pid]; ok {
			return s, s.PID > 0
		}
		s, ok := procid.StatMeta(pid)
		if !ok || s.UID != uint32(os.Getuid()) {
			stats[pid] = procid.Info{}
			return procid.Info{}, false
		}
		stats[pid] = s
		return s, true
	}
	var loose []Unowned
	self := map[int]bool{}
	if listLoose {
		for _, p := range tree.Tree(selfPID()) {
			self[p] = true
		}
	}
	for pid, listeners := range byPID {
		st, ok := stat(pid)
		if !ok {
			continue
		}
		term, depth, ok := owner(pid, shells, scoped, stat)
		if !ok {
			if listLoose && !self[pid] {
				for _, l := range listeners {
					loose = append(loose, Unowned{Port: l.Port, Address: l.Address, Loopback: l.Loopback, Process: st.Name})
				}
			}
			continue
		}
		for _, l := range listeners {
			// One row per port and terminal. A wildcard listener wins over a
			// loopback listener of the same port, and a deeper process wins
			// over a parent that merely inherited the socket.
			key := fmt.Sprintf("%d|%s", l.Port, term.ID)
			c := ranked{depth: depth, port: Port{Port: l.Port, Address: l.Address, Loopback: l.Loopback, PID: pid, Process: st.Name, Terminal: term.ID, Title: term.Title}}
			prev, seen := best[key]
			if !seen || better(c, prev) {
				best[key] = c
			}
		}
	}
	out := Result{Ports: make([]Port, 0, len(best))}
	out.Unowned, out.UnownedTotal = unownedRows(loose)
	for _, c := range best {
		out.Ports = append(out.Ports, c.port)
	}
	sort.Slice(out.Ports, func(i, j int) bool {
		a, b := out.Ports[i], out.Ports[j]
		if a.Port != b.Port {
			return a.Port < b.Port
		}
		if a.Terminal != b.Terminal {
			return a.Terminal < b.Terminal
		}
		return a.Address < b.Address
	})
	return out, nil
}

// unownedRows keeps one row per port and process name (a prefork server's
// workers share one socket), sorted by port, the first MaxUnowned of them,
// and how many there are.
func unownedRows(list []Unowned) ([]Unowned, int) {
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.Port != b.Port {
			return a.Port < b.Port
		}
		if a.Process != b.Process {
			return a.Process < b.Process
		}
		return a.Address < b.Address
	})
	out := list[:0]
	for _, u := range list {
		if n := len(out); n > 0 && out[n-1].Port == u.Port && out[n-1].Process == u.Process {
			continue
		}
		out = append(out, u)
	}
	return out[:min(len(out), MaxUnowned)], len(out)
}

type ranked struct {
	port  Port
	depth int
}

// better reports whether a should replace b for the same port and terminal.
func better(a, b ranked) bool {
	if a.port.Loopback != b.port.Loopback {
		return !a.port.Loopback
	}
	if a.depth != b.depth {
		return a.depth > b.depth
	}
	if a.port.Address != b.port.Address {
		return a.port.Address < b.port.Address
	}
	return a.port.PID < b.port.PID
}

// owner returns the terminal of pid: the nearest terminal shell on its
// parent chain, else the terminal whose scope it is in. depth is the number
// of parent hops to that shell, or, for a process the shell lost (adopted),
// to the first ancestor outside the scope, so a child that inherited the
// socket still ranks below the process that opened it the same way.
func owner(pid int, shells map[int]Terminal, scoped map[int]Terminal, stat func(int) (procid.Info, bool)) (Terminal, int, bool) {
	in, isScoped := scoped[pid]
	inDepth := -1
	for depth := 0; depth < 128 && pid > 0; depth++ {
		if t, ok := shells[pid]; ok {
			return t, depth, true
		}
		if t, ok := scoped[pid]; isScoped && inDepth < 0 && (!ok || t.ID != in.ID) {
			inDepth = depth
		}
		st, ok := stat(pid)
		if !ok {
			break
		}
		pid = st.PPID
	}
	if !isScoped {
		return Terminal{}, 0, false
	}
	return in, max(inDepth, 0), true
}

func candidatePIDs(set map[int]bool) []int {
	out := make([]int, 0, len(set))
	for pid := range set {
		if pid > 0 {
			out = append(out, pid)
		}
	}
	sort.Ints(out)
	return out
}

// Scanner caches successful scans for a short interval so the status bar's
// refresh cannot make /proc scanning continuous. One scan covers every
// terminal (a listener's owner may be in another workspace); failures are
// never cached.
type Scanner struct {
	ttl  time.Duration
	mu   sync.Mutex
	at   time.Time
	key  string
	last Result
}

// NewScanner returns a scanner with the given cache lifetime. A non-positive
// ttl disables caching.
func NewScanner(ttl time.Duration) *Scanner {
	return &Scanner{ttl: ttl}
}

// Scan is Scan with a short cache for the same terminal PID set. Dynamic
// terminal titles are omitted from the cache key and refreshed onto cached Port
// rows so CLI title updates never bust the 2 s /proc + sock_diag scan cache.
func (s *Scanner) Scan(terminals []Terminal, withUnowned bool) (Result, error) {
	var key string
	var titles map[string]string
	if s != nil && s.ttl > 0 {
		titles = make(map[string]string, len(terminals))
		pairs := make([]string, 0, len(terminals))
		for _, t := range terminals {
			titles[t.ID] = t.Title
			pairs = append(pairs, fmt.Sprintf("%s:%d", t.ID, t.PID))
		}
		sort.Strings(pairs)
		key = fmt.Sprint(withUnowned, pairs)
		s.mu.Lock()
		if s.key == key && time.Since(s.at) < s.ttl {
			out := s.last
			s.mu.Unlock()
			if len(out.Ports) > 0 {
				cloned := make([]Port, len(out.Ports))
				copy(cloned, out.Ports)
				for i := range cloned {
					if title, ok := titles[cloned[i].Terminal]; ok {
						cloned[i].Title = title
					}
				}
				out.Ports = cloned
			}
			return out, nil
		}
		s.mu.Unlock()
	}
	out, err := Scan(terminals, withUnowned)
	if err != nil {
		return Result{}, err
	}
	if s != nil && s.ttl > 0 {
		s.mu.Lock()
		s.at, s.key, s.last = time.Now(), key, out
		s.mu.Unlock()
	}
	return out, nil
}
