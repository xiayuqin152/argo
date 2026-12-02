package hostres

import (
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"loom/internal/binname"
)

// FT25-03: every minute point names its top CPU users, so a peak on the
// chart can be explained after it is over. Inside the minute sample that
// already runs (no new timer): one full process scan, CPU ticks since the
// previous minute's scan, grouped by owner the same way as the 资源 tab
// (ptyd terminal trees, tasks, VS Code, ptyd, loomd); a process outside them
// is named after the workspace its working directory is in, else by its
// process name. Shares are of the whole machine, like the CPU chart.
const topCount = 3

// TopUse is one name and its share of all CPUs in the minute (percent).
type TopUse struct {
	Name string  `json:"name"`
	CPU  float64 `json:"cpu"`
}

// topUsers runs once per minute tick. It keeps the previous scan's ticks;
// the first scan, or a platform without process CPU, names nobody.
func (m *Module) topUsers(now time.Time) []TopUse {
	if slices.Contains(procUnsupported, "processCPU") {
		return nil
	}
	procs, err := scanProcs(m.o.Proc)
	if err != nil {
		return nil
	}
	m.topMu.Lock()
	prev, prevAt := m.topPrev, m.topPrevAt
	next := make(map[procKey]uint64, len(procs))
	for pid, p := range procs {
		if p.hasTicks {
			next[procKey{pid, p.start}] = p.ticks
		}
	}
	m.topPrev, m.topPrevAt = next, now
	m.topMu.Unlock()
	span := now.Sub(prevAt).Seconds()
	cpus := m.o.CPUs()
	if prev == nil || span <= 0 || cpus <= 0 {
		return nil
	}
	var owners ProcOwners
	if m.o.Owners != nil {
		owners, _ = m.o.Owners() // without owners the names are process names
	}
	label := m.ownerLabels(procs, owners)
	sums := map[string]float64{}
	for pid, p := range procs {
		if !p.hasTicks {
			continue
		}
		before := prev[procKey{pid, p.start}] // new since the last scan: all its ticks
		if p.ticks <= before {
			continue
		}
		sums[label(pid)] += float64(p.ticks - before)
	}
	out := make([]TopUse, 0, len(sums))
	for name, ticks := range sums {
		if share := round(ticks/userHZ/span/float64(cpus)*100, 0); share >= 1 {
			out = append(out, TopUse{Name: name, CPU: share})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CPU != out[j].CPU {
			return out[i].CPU > out[j].CPU
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > topCount {
		out = out[:topCount]
	}
	return out
}

// ownerLabels returns pid → name: the nearest ancestor (or itself) that a
// Loom owner started, else the workspace of the process's working
// directory with its name, else its name.
func (m *Module) ownerLabels(procs map[int]procSample, o ProcOwners) func(int) string {
	wsName := map[string]string{}
	type root struct{ path, name string }
	var roots []root
	for _, w := range o.Workspaces {
		wsName[w.ID] = w.Name
		for _, r := range w.Roots {
			for _, form := range rootForms(r) {
				roots = append(roots, root{form, w.Name})
			}
		}
	}
	owned := map[int]string{}
	in := func(ws, what string) string {
		if n := wsName[ws]; n != "" {
			return n + " · " + what
		}
		return what
	}
	for _, t := range o.Terminals {
		owned[t.PID] = in(t.WS, t.Title)
	}
	for _, t := range o.Tasks {
		for _, id := range []struct {
			pid   int
			start string
		}{{t.RunnerPID, t.RunnerStart}, {t.PID, t.Start}} {
			if p, ok := procs[id.pid]; ok && (id.start == "" || p.start == id.start) {
				owned[id.pid] = in(t.WS, t.Name)
			}
		}
	}
	if pid := pidOf(m.o.VSCode); pid > 0 {
		owned[pid] = "VS Code"
	}
	if pid := pidOf(m.o.PTYD); pid > 0 {
		owned[pid] = "ptyd"
	}
	owned[m.o.LoomdPID] = binname.Name
	return func(pid int) string {
		p := procs[pid]
		for cur, hops := pid, 0; cur > 1 && hops < 64; hops++ {
			if name, ok := owned[cur]; ok {
				return name
			}
			parent, ok := procs[cur]
			if !ok {
				break
			}
			cur = parent.ppid
		}
		if dir := procCwd(m.o.Proc, pid); dir != "" {
			best, depth := "", -1
			for _, r := range roots {
				if (dir == r.path || strings.HasPrefix(dir, r.path+string(filepath.Separator))) && len(r.path) > depth {
					best, depth = r.name, len(r.path)
				}
			}
			if best != "" {
				return best + " · " + p.comm
			}
		}
		return p.comm
	}
}

// rootForms is a root cleaned and, when it exists, with symlinks resolved
// (a process's cwd is always the resolved path).
func rootForms(p string) []string {
	clean := filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(clean); err == nil && real != clean {
		return []string{clean, real}
	}
	return []string{clean}
}
